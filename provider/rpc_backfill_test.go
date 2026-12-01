package provider

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/0xPolygon/panoptichain/blockbuffer"
)

// fullBlockMode is how fakeChain answers a full-block fetch, which only the
// backfill makes.
type fullBlockMode int

const (
	fullBlockFail     fullBlockMode = iota // HTTP 404: a hard error
	fullBlockHang                          // block until the request is cancelled
	fullBlockNotFound                      // JSON null: ethereum.NotFound
	fullBlockServe                         // a real, empty block
)

// fakeChain is a JSON-RPC server for the RPC provider's per-block scans. Header
// lookups answer at once; full-block fetches and proposer-sequence calls behave
// as configured and record the height asked for.
type fakeChain struct {
	head      uint64
	finalized uint64
	full      fullBlockMode
	// missing heights answer a full-block fetch with null, whatever full says.
	missing map[uint64]bool
	// hangBelow, when set, hangs full-block fetches below that height.
	hangBelow    uint64
	hangProposer bool

	mu            sync.Mutex
	fullAsked     []uint64
	proposerAsked []uint64
}

func testHeader(number uint64) *types.Header {
	return &types.Header{
		Number:      new(big.Int).SetUint64(number),
		Time:        number,
		Difficulty:  big.NewInt(0),
		TxHash:      types.EmptyTxsHash,
		UncleHash:   types.EmptyUncleHash,
		ReceiptHash: types.EmptyReceiptsHash,
	}
}

func (f *fakeChain) record(list *[]uint64, n uint64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	*list = append(*list, n)
}

func (f *fakeChain) asked(list *[]uint64) []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(*list)
}

func (f *fakeChain) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	var call struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params []json.RawMessage
	}
	if err := json.NewDecoder(req.Body).Decode(&call); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	reply := func(result any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": call.ID, "result": result})
	}

	switch call.Method {
	case "eth_blockNumber":
		reply(hexutil.Uint64(f.head))

	case "eth_getBlockByNumber":
		var tag string
		var full bool
		_ = json.Unmarshal(call.Params[0], &tag)
		_ = json.Unmarshal(call.Params[1], &full)

		if !full {
			number := f.finalized
			if tag != "finalized" {
				number, _ = hexutil.DecodeUint64(tag)
			}
			reply(testHeader(number))
			return
		}

		n, _ := hexutil.DecodeUint64(tag)
		f.record(&f.fullAsked, n)

		if n < f.hangBelow {
			<-req.Context().Done()
			return
		}

		if f.missing[n] {
			reply(nil)
			return
		}

		switch f.full {
		case fullBlockHang:
			<-req.Context().Done()
		case fullBlockNotFound:
			reply(nil)
		case fullBlockServe:
			body, _ := json.Marshal(testHeader(n))
			var block map[string]any
			_ = json.Unmarshal(body, &block)
			block["transactions"] = []any{}
			block["uncles"] = []any{}
			reply(block)
		default:
			http.NotFound(w, req)
		}

	case "bor_getSnapshotProposerSequence":
		var tag string
		_ = json.Unmarshal(call.Params[0], &tag)
		n, _ := hexutil.DecodeUint64(tag)
		f.record(&f.proposerAsked, n)

		if f.hangProposer {
			<-req.Context().Done()
			return
		}
		reply(SnapshotProposerSequence{Author: "0x0"})

	default:
		http.Error(w, "unexpected method "+call.Method, http.StatusBadRequest)
	}
}

func newBackfillProvider(t *testing.T, chain *fakeChain, prevHead uint64) (*RPCProvider, *ethclient.Client) {
	t.Helper()

	srv := httptest.NewServer(chain)
	t.Cleanup(srv.Close)

	c, err := ethclient.Dial(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)

	r := &RPCProvider{
		blockNumber:          prevHead,
		blockBuffer:          blockbuffer.NewBlockBuffer(rpcBlockBufferSize),
		logger:               NewLogger(nil, "test"),
		fetchMissedProposals: true,
	}
	return r, c
}

// cycleContext stands in for the runner's per-cycle deadline.
func cycleContext(t *testing.T, d time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// assertBudgetLeft fails if a step left less than min of the cycle for the
// steps after it.
func assertBudgetLeft(t *testing.T, ctx context.Context, min time.Duration) {
	t.Helper()
	if ctx.Err() != nil {
		t.Fatal("the step spent the whole cycle deadline")
	}
	deadline, _ := ctx.Deadline()
	if left := time.Until(deadline); left < min {
		t.Fatalf("only %v of the cycle left, want at least %v", left, min)
	}
}

func buffered(r *RPCProvider, from, to uint64) []uint64 {
	var got []uint64
	for i := from; i <= to; i++ {
		if _, err := r.blockBuffer.GetBlock(i); err == nil {
			got = append(got, i)
		}
	}
	return got
}

func descending(from, to uint64) []uint64 {
	var out []uint64
	for i := from; i >= to; i-- {
		out = append(out, i)
	}
	return out
}

// The 2026-12-01 Amoy case: a backfill that spends the whole cycle deadline
// must not cost the finality reading, because a stale finalized height reads as
// a growing finality gap.
func TestRefreshBlockBuffer_FinalityBeforeSlowBackfill(t *testing.T) {
	chain := &fakeChain{head: 1100, finalized: 1090, full: fullBlockHang}
	r, c := newBackfillProvider(t, chain, 1000)
	r.finalizedHeight = 900

	if err := r.refreshBlockBuffer(cycleContext(t, 500*time.Millisecond), c); err != nil {
		t.Fatalf("refreshBlockBuffer: %v", err)
	}

	if r.finalizedHeight != 1090 {
		t.Fatalf("finalizedHeight = %d, want 1090", r.finalizedHeight)
	}
	if r.timeToFinalized == nil || *r.timeToFinalized != 10 {
		t.Fatalf("timeToFinalized = %v, want 10", r.timeToFinalized)
	}
}

// The backfill must stop at its share of the cycle, leaving the rest for the
// refresh steps after it.
func TestRefreshBlockBuffer_BackfillLeavesCycleBudget(t *testing.T) {
	chain := &fakeChain{head: 1100, finalized: 1090, full: fullBlockHang}
	r, c := newBackfillProvider(t, chain, 1000)

	ctx := cycleContext(t, time.Second)
	_ = r.refreshBlockBuffer(ctx, c)

	assertBudgetLeft(t, ctx, 300*time.Millisecond)
}

// A range larger than the buffer is clamped to the newest window, fetched
// newest first.
func TestRPCFillRange_ClampsToBufferCapacityNewestFirst(t *testing.T) {
	chain := &fakeChain{full: fullBlockNotFound}
	r, c := newBackfillProvider(t, chain, 10_000)

	r.fillRange(context.Background(), 10_000-330, c)

	want := descending(10_000, 10_000-(rpcBlockBufferSize-1))
	if got := chain.asked(&chain.fullAsked); !slices.Equal(got, want) {
		t.Fatalf("requested %d blocks %v..%v, want %d blocks %v..%v",
			len(got), got[0], got[len(got)-1], len(want), want[0], want[len(want)-1])
	}
}

// A range that fits in the buffer covers exactly the blocks after the previous
// head, newest first.
func TestRPCFillRange_SmallRangeNewestFirst(t *testing.T) {
	chain := &fakeChain{full: fullBlockServe}
	r, c := newBackfillProvider(t, chain, 1000)

	r.fillRange(context.Background(), 995, c)

	if got, want := chain.asked(&chain.fullAsked), descending(1000, 996); !slices.Equal(got, want) {
		t.Fatalf("requested %v, want %v", got, want)
	}
	if got, want := buffered(r, 990, 1000), []uint64{996, 997, 998, 999, 1000}; !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
}

// When the budget runs out, the gap falls on the oldest blocks, so the head
// is still published and the height gauge keeps up.
func TestRPCFillRange_BudgetGapFallsOnOldestBlocks(t *testing.T) {
	chain := &fakeChain{full: fullBlockServe, hangBelow: 998}
	r, c := newBackfillProvider(t, chain, 1000)

	ctx := cycleContext(t, time.Second)
	r.fillRange(ctx, 990, c)

	assertBudgetLeft(t, ctx, 300*time.Millisecond)
	if got, want := buffered(r, 991, 1000), []uint64{998, 999, 1000}; !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want the newest blocks %v", got, want)
	}
}

// A load-balanced node that has not seen the head yet answers it with null;
// the older blocks must still be filled.
func TestRPCFillRange_HeadNotFoundStillFillsOlderBlocks(t *testing.T) {
	chain := &fakeChain{full: fullBlockServe, missing: map[uint64]bool{1005: true}}
	r, c := newBackfillProvider(t, chain, 1005)

	r.fillRange(context.Background(), 1000, c)

	if got, want := buffered(r, 1000, 1005), []uint64{1001, 1002, 1003, 1004}; !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
}

// A hard error stops the backfill instead of hammering a failing endpoint.
func TestRPCFillRange_HardErrorStops(t *testing.T) {
	chain := &fakeChain{full: fullBlockFail}
	r, c := newBackfillProvider(t, chain, 1005)

	r.fillRange(context.Background(), 1000, c)

	if got := chain.asked(&chain.fullAsked); !slices.Equal(got, []uint64{1005}) {
		t.Fatalf("requested %v, want only the head", got)
	}
}

// A node reporting a height below the last one seen must not underflow the
// range into a huge fetch loop.
func TestRPCFillRange_StartAboveLatestFetchesNothing(t *testing.T) {
	chain := &fakeChain{}
	r, c := newBackfillProvider(t, chain, 1000)

	r.fillRange(context.Background(), 1200, c)

	if got := chain.asked(&chain.fullAsked); len(got) != 0 {
		t.Fatalf("expected no requests, got %v", got)
	}
}

// The proposer scan makes one request per block, so it may only ask about
// blocks the backfill buffered: never the ones the window or budget skipped.
func TestRPCMissedBlockProposal_OnlyBufferedBlocks(t *testing.T) {
	chain := &fakeChain{}
	r, c := newBackfillProvider(t, chain, 10_000)
	r.prevBlockNumber = 10_000 - 330
	r.blockBuffer.PutBlock(types.NewBlockWithHeader(testHeader(9_999)))
	r.blockBuffer.PutBlock(types.NewBlockWithHeader(testHeader(10_000)))

	if err := r.refreshMissedBlockProposal(context.Background(), c); err != nil {
		t.Fatalf("refreshMissedBlockProposal: %v", err)
	}

	if got, want := chain.asked(&chain.proposerAsked), []uint64{9_999, 10_000}; !slices.Equal(got, want) {
		t.Fatalf("asked about %v, want only the buffered %v", got, want)
	}
}

// A slow proposer-sequence endpoint must not spend the whole cycle.
func TestRPCMissedBlockProposal_LeavesCycleBudget(t *testing.T) {
	chain := &fakeChain{hangProposer: true}
	r, c := newBackfillProvider(t, chain, 1010)
	r.prevBlockNumber = 1000
	for i := uint64(1001); i <= 1010; i++ {
		r.blockBuffer.PutBlock(types.NewBlockWithHeader(testHeader(i)))
	}

	ctx := cycleContext(t, time.Second)
	_ = r.refreshMissedBlockProposal(ctx, c)

	assertBudgetLeft(t, ctx, 300*time.Millisecond)
}
