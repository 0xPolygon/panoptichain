package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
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
	"github.com/prometheus/client_golang/prometheus"

	"github.com/0xPolygon/panoptichain/blockbuffer"
	"github.com/0xPolygon/panoptichain/network"
	"github.com/0xPolygon/panoptichain/observer"
	"github.com/0xPolygon/panoptichain/observer/topics"
)

// fullBlockMode is how fakeChain answers a full-block fetch, which only the
// backfill makes.
type fullBlockMode int

const (
	fullBlockServe    fullBlockMode = iota // a real, empty block
	fullBlockFail                          // HTTP 404 for the whole request: a hard error
	fullBlockHang                          // block until the request is cancelled
	fullBlockNotFound                      // JSON null: ethereum.NotFound
)

// fakeChain is a JSON-RPC server, single and batched, for the RPC provider's
// per-block scans. Header lookups answer at once; full-block fetches and
// proposer-sequence calls behave as configured and record what was asked.
type fakeChain struct {
	head      uint64
	finalized uint64
	full      fullBlockMode
	// failFinalized and failLatest make those header lookups fail.
	failFinalized bool
	failLatest    bool
	// rejectBatches fails every JSON-RPC batch, as endpoints without batch
	// support do; plain calls still work.
	rejectBatches bool
	// failBatches fails that many batch requests with HTTP 502, then recovers.
	failBatches int
	// batchAsObject answers every batch with a single error object and HTTP
	// 200, as some endpoints without batch support do.
	batchAsObject bool
	// rateLimitBatches answers every batch with HTTP 429.
	rateLimitBatches bool
	// tooLargeAt answers these heights with "response too large" in a batch.
	tooLargeAt  map[uint64]bool
	singleAsked []uint64
	// missing heights answer a full-block fetch with null.
	missing map[uint64]bool
	// erroring heights answer a full-block fetch with a JSON-RPC error, as some
	// nodes do for a head they have not seen ("header not found").
	erroring map[uint64]bool
	// hangBelow, when set, hangs any request fetching a full block below it.
	hangBelow uint64
	// hangSingle hangs a plain (non-batch) full-block fetch of these heights.
	hangSingle map[uint64]bool
	// maxBatchElems, when set, answers batch elements past it with "response
	// too large", as geth does past its 25MB batch response cap.
	maxBatchElems int
	// rejectBatchOver, when set, fails a whole batch longer than it with HTTP 413.
	rejectBatchOver int
	hangProposer    bool

	mu            sync.Mutex
	fullAsked     []uint64
	batchSizes    []int // full-block elements per HTTP request
	proposerAsked []uint64
}

type rpcCall struct {
	ID     json.RawMessage   `json:"id"`
	Method string            `json:"method"`
	Params []json.RawMessage `json:"params"`
}

type rpcReply struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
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

func testBlockJSON(number uint64) map[string]any {
	body, _ := json.Marshal(testHeader(number))
	var block map[string]any
	_ = json.Unmarshal(body, &block)
	block["transactions"] = []any{}
	block["uncles"] = []any{}
	return block
}

func (f *fakeChain) asked(list *[]uint64) []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(*list)
}

func (f *fakeChain) batches() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.batchSizes)
}

func fullBlockNumber(call rpcCall) (uint64, bool) {
	if call.Method != "eth_getBlockByNumber" || len(call.Params) != 2 {
		return 0, false
	}
	var full bool
	_ = json.Unmarshal(call.Params[1], &full)
	if !full {
		return 0, false
	}
	var tag string
	_ = json.Unmarshal(call.Params[0], &tag)
	n, _ := hexutil.DecodeUint64(tag)
	return n, true
}

func (f *fakeChain) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	body, _ := io.ReadAll(req.Body)

	batch := len(bytes.TrimSpace(body)) > 0 && bytes.TrimSpace(body)[0] == '['
	var calls []rpcCall
	if batch {
		_ = json.Unmarshal(body, &calls)
	} else {
		var call rpcCall
		_ = json.Unmarshal(body, &call)
		calls = []rpcCall{call}
	}

	// Request-level behaviour: recorded, then hang or fail as a whole.
	fullBlocks := 0
	hang := false
	for _, call := range calls {
		if n, ok := fullBlockNumber(call); ok {
			fullBlocks++
			f.mu.Lock()
			f.fullAsked = append(f.fullAsked, n)
			f.mu.Unlock()
			if f.full == fullBlockHang || n < f.hangBelow || (!batch && f.hangSingle[n]) {
				hang = true
			}
		}
		if call.Method == "bor_getSnapshotProposerSequence" {
			var tag string
			_ = json.Unmarshal(call.Params[0], &tag)
			n, _ := hexutil.DecodeUint64(tag)
			f.mu.Lock()
			f.proposerAsked = append(f.proposerAsked, n)
			f.mu.Unlock()
			hang = hang || f.hangProposer
		}
	}
	if fullBlocks > 0 {
		f.mu.Lock()
		f.batchSizes = append(f.batchSizes, fullBlocks)
		f.mu.Unlock()
	}

	if hang {
		<-req.Context().Done()
		return
	}
	if fullBlocks > 0 && f.full == fullBlockFail {
		http.NotFound(w, req)
		return
	}
	if !batch {
		if n, ok := fullBlockNumber(calls[0]); ok {
			f.mu.Lock()
			f.singleAsked = append(f.singleAsked, n)
			f.mu.Unlock()
		}
	}
	if batch && f.batchAsObject {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":null,"error":{"code":-32600,"message":"batch requests are not supported"}}`))
		return
	}
	if batch && f.rateLimitBatches {
		http.Error(w, "too many requests", http.StatusTooManyRequests)
		return
	}
	if batch && f.failBatches > 0 {
		f.mu.Lock()
		f.failBatches--
		f.mu.Unlock()
		http.Error(w, "bad gateway", http.StatusBadGateway)
		return
	}
	if batch && (f.rejectBatches || (f.rejectBatchOver > 0 && len(calls) > f.rejectBatchOver)) {
		http.Error(w, "request entity too large", http.StatusRequestEntityTooLarge)
		return
	}

	replies := make([]rpcReply, len(calls))
	for i, call := range calls {
		replies[i] = f.answer(call, i, batch)
	}

	w.Header().Set("Content-Type", "application/json")
	if batch {
		_ = json.NewEncoder(w).Encode(replies)
	} else {
		_ = json.NewEncoder(w).Encode(replies[0])
	}
}

func (f *fakeChain) answer(call rpcCall, index int, batch bool) rpcReply {
	reply := rpcReply{JSONRPC: "2.0", ID: call.ID}

	switch call.Method {
	case "eth_blockNumber":
		reply.Result = hexutil.Uint64(f.head)

	case "eth_getBlockByNumber":
		n, full := fullBlockNumber(call)
		if !full {
			var tag string
			_ = json.Unmarshal(call.Params[0], &tag)
			if tag == "finalized" {
				if f.failFinalized {
					reply.Error = &rpcError{Code: -32000, Message: "finalized block not available"}
					return reply
				}
				reply.Result = testHeader(f.finalized)
				return reply
			}
			if tag == "latest" {
				if f.failLatest {
					reply.Error = &rpcError{Code: -32000, Message: "header not found"}
					return reply
				}
				reply.Result = testHeader(f.head)
				return reply
			}
			number, _ := hexutil.DecodeUint64(tag)
			reply.Result = testHeader(number)
			return reply
		}

		switch {
		case batch && (f.tooLargeAt[n] || (f.maxBatchElems > 0 && index >= f.maxBatchElems)):
			reply.Error = &rpcError{Code: -32003, Message: "response too large"}
		case f.erroring[n]:
			reply.Error = &rpcError{Code: -32000, Message: "header not found"}
		case f.missing[n] || f.full == fullBlockNotFound:
			reply.Result = json.RawMessage("null")
		default:
			reply.Result = testBlockJSON(n)
		}

	case "bor_getSnapshotProposerSequence":
		reply.Result = SnapshotProposerSequence{Author: "0x0"}

	default:
		reply.Error = &rpcError{Code: -32601, Message: "unexpected method " + call.Method}
	}

	return reply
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
		blockBatchSize:       10,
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

func ascending(from, to uint64) []uint64 {
	var out []uint64
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

// --- finality ---------------------------------------------------------------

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
}

// recorder is an observer that keeps every message it is sent.
type recorder struct {
	mu   sync.Mutex
	msgs []observer.Message
}

func (o *recorder) Notify(_ context.Context, m observer.Message) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.msgs = append(o.msgs, m)
}
func (o *recorder) Register(*observer.EventBus)           {}
func (o *recorder) GetCollectors() []prometheus.Collector { return nil }

func (o *recorder) count() int {
	o.mu.Lock()
	defer o.mu.Unlock()
	return len(o.msgs)
}

// finalityPublishes runs one refresh and publish and reports how many
// FinalizedHeight and TimeToFinalized messages went out.
func finalityPublishes(t *testing.T, r *RPCProvider, c *ethclient.Client) (heights, times int) {
	t.Helper()

	bus := observer.NewEventBus()
	h, tt := new(recorder), new(recorder)
	bus.Subscribe(topics.FinalizedHeight, h)
	bus.Subscribe(topics.TimeToFinalized, tt)
	r.bus = bus
	r.network = &network.PolygonAmoy
	r.refreshStateTime = new(time.Duration)

	if c == nil {
		// Exercise the real cycle, whose dial fails for this URL.
		_ = r.RefreshState(context.Background())
	} else {
		_ = r.refreshBlockBuffer(context.Background(), c)
	}
	if err := r.PublishEvents(context.Background()); err != nil {
		t.Fatalf("PublishEvents: %v", err)
	}

	deadline := time.Now().Add(time.Second)
	for bus.Jobs() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	return h.count(), tt.count()
}

// A failed finality read must not republish the previous value: a stale
// finalized height published as current is exactly what paged on 2026-12-01.
func TestPublishEvents_StaleFinalityNotPublished(t *testing.T) {
	chain := &fakeChain{head: 1000, finalized: 990}
	r, c := newBackfillProvider(t, chain, 1000)

	if heights, times := finalityPublishes(t, r, c); heights != 1 || times != 1 {
		t.Fatalf("fresh read: published %d heights, %d times; want 1 and 1", heights, times)
	}

	chain.failFinalized = true
	if heights, times := finalityPublishes(t, r, c); heights != 0 || times != 0 {
		t.Fatalf("failed read: published %d heights, %d times; want none", heights, times)
	}
	if r.finalizedHeight != 990 {
		t.Fatalf("finalizedHeight = %d, want the last good 990 kept", r.finalizedHeight)
	}
}

// --- backfill bounds --------------------------------------------------------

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
// newest first in batches.
func TestRPCFillRange_ClampsToBufferCapacityNewestFirst(t *testing.T) {
	chain := &fakeChain{}
	r, c := newBackfillProvider(t, chain, 10_000)

	r.fillRange(context.Background(), 10_000-330, c)

	want := descending(10_000, 10_000-(rpcBlockBufferSize-1))
	if got := chain.asked(&chain.fullAsked); !slices.Equal(got, want) {
		t.Fatalf("requested %d blocks, want %d from %d down to %d", len(got), len(want), want[0], want[len(want)-1])
	}
	if got := len(buffered(r, 0, 10_000)); got != rpcBlockBufferSize {
		t.Fatalf("buffered %d blocks, want %d", got, rpcBlockBufferSize)
	}
	// 128 blocks at 10 per batch.
	if got := chain.batches(); len(got) != 13 || got[0] != 10 || got[12] != 8 {
		t.Fatalf("batch sizes = %v, want twelve of 10 then 8", got)
	}
}

// A range that fits in the buffer covers exactly the blocks after the previous
// head, newest first, in one request.
func TestRPCFillRange_SmallRangeNewestFirst(t *testing.T) {
	chain := &fakeChain{}
	r, c := newBackfillProvider(t, chain, 1000)

	r.fillRange(context.Background(), 995, c)

	if got, want := chain.asked(&chain.fullAsked), descending(1000, 996); !slices.Equal(got, want) {
		t.Fatalf("requested %v, want %v", got, want)
	}
	if got := chain.batches(); !slices.Equal(got, []int{5}) {
		t.Fatalf("batch sizes = %v, want one batch of 5", got)
	}
	if got, want := buffered(r, 990, 1000), ascending(996, 1000); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
}

// When the budget runs out, the gap falls on the oldest blocks, so the head
// is still published and the height gauge keeps up.
func TestRPCFillRange_BudgetGapFallsOnOldestBlocks(t *testing.T) {
	chain := &fakeChain{hangBelow: 998}
	r, c := newBackfillProvider(t, chain, 1000)
	r.blockBatchSize = 3

	ctx := cycleContext(t, time.Second)
	r.fillRange(ctx, 990, c)

	assertBudgetLeft(t, ctx, 300*time.Millisecond)
	if got, want := buffered(r, 991, 1000), ascending(998, 1000); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want the newest blocks %v", got, want)
	}
}

// A load-balanced node that has not seen the head yet answers it with null;
// the older blocks must still be filled.
func TestRPCFillRange_HeadNotFoundStillFillsOlderBlocks(t *testing.T) {
	chain := &fakeChain{missing: map[uint64]bool{1005: true}}
	r, c := newBackfillProvider(t, chain, 1005)

	r.fillRange(context.Background(), 1000, c)

	if got, want := buffered(r, 1000, 1005), ascending(1001, 1004); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
}

// Some nodes answer an unseen head with an error rather than null; that must
// not cost the older blocks either.
func TestRPCFillRange_HeadErrorStillFillsOlderBlocks(t *testing.T) {
	chain := &fakeChain{erroring: map[uint64]bool{1005: true}}
	r, c := newBackfillProvider(t, chain, 1005)

	r.fillRange(context.Background(), 1000, c)

	if got, want := buffered(r, 1000, 1005), ascending(1001, 1004); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
}

// A run of failures means the endpoint is down: stop rather than spend the
// budget on fetches that will fail too.
func TestRPCFillRange_StopsAfterConsecutiveErrors(t *testing.T) {
	chain := &fakeChain{full: fullBlockFail}
	r, c := newBackfillProvider(t, chain, 1100)

	r.fillRange(context.Background(), 1000, c)

	if got := buffered(r, 1000, 1100); len(got) != 0 {
		t.Fatalf("buffered %v, want nothing", got)
	}
	// Whole batches fail and halve (10, 5, 2), then plain calls fail until the
	// leading-miss allowance runs out: far fewer requests than the 100 blocks.
	got := chain.batches()
	want := []int{10, 5, 2}
	for range maxLeadingFetchErrors {
		want = append(want, 1)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("batch sizes = %v, want %v", got, want)
	}
}

// Past geth's batch response cap the tail of a batch comes back as "response
// too large". Those blocks are retried alone, and the batch shrinks.
func TestRPCFillRange_ResponseTooLargeRetriesAndShrinks(t *testing.T) {
	chain := &fakeChain{maxBatchElems: 4}
	r, c := newBackfillProvider(t, chain, 1030)

	r.fillRange(context.Background(), 1000, c)

	if got, want := buffered(r, 1000, 1030), ascending(1001, 1030); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want every block %v", got, want)
	}
	// The failed tail is refetched as smaller batches, never one block at a time.
	got := chain.batches()
	if !slices.Equal(got[:3], []int{10, 5, 2}) || slices.Contains(got, 1) {
		t.Fatalf("batch sizes = %v, want 10, 5, 2, ... and no single-block refetches", got)
	}
}

// A gateway that rejects a large batch outright: halve and retry the same
// blocks until a batch goes through.
func TestRPCFillRange_RejectedBatchShrinks(t *testing.T) {
	chain := &fakeChain{rejectBatchOver: 3}
	r, c := newBackfillProvider(t, chain, 1020)

	r.fillRange(context.Background(), 1000, c)

	if got, want := buffered(r, 1000, 1020), ascending(1001, 1020); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want every block %v", got, want)
	}
	if got := chain.batches(); got[0] != 10 || got[1] != 5 || got[2] != 2 {
		t.Fatalf("batch sizes = %v, want 10, 5, then 2", got)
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

// --- missed block proposals -------------------------------------------------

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

// The time-to-finalized lookup failing must not cost the finalized height,
// which was read successfully.
func TestPublishEvents_LatestFailureKeepsFinalizedHeight(t *testing.T) {
	chain := &fakeChain{head: 1000, finalized: 990, failLatest: true}
	r, c := newBackfillProvider(t, chain, 1000)

	if heights, times := finalityPublishes(t, r, c); heights != 1 || times != 0 {
		t.Fatalf("published %d heights, %d times; want the height only", heights, times)
	}
}

// A cycle whose dial fails returns before any refresh, but PublishEvents still
// runs: it must not republish the last cycle's finality as a fresh read, or its
// missed proposals for the observer to count again. The reset is at the top of
// RefreshState, so every cycle, failed or not, starts with none.
func TestRefreshState_DialFailureRepublishesNothing(t *testing.T) {
	chain := &fakeChain{head: 1000, finalized: 990}
	r, c := newBackfillProvider(t, chain, 1000)
	if heights, _ := finalityPublishes(t, r, c); heights != 1 {
		t.Fatalf("setup: published %d heights, want 1", heights)
	}

	r.url = "unsupported://endpoint"
	r.missedBlockProposal = observer.MissedBlockProposal{900: {"0xabc"}}

	if heights, times := finalityPublishes(t, r, nil); heights != 0 || times != 0 {
		t.Fatalf("after a failed dial: published %d heights, %d times; want none", heights, times)
	}
	if len(r.missedBlockProposal) != 0 {
		t.Fatalf("missedBlockProposal kept %v across a failed dial", r.missedBlockProposal)
	}
}

// An endpoint that rejects every batch must still be filled: the batch halves
// down to plain single calls.
func TestRPCFillRange_BatchesRejectedFallsBackToSingleCalls(t *testing.T) {
	chain := &fakeChain{rejectBatches: true}
	r, c := newBackfillProvider(t, chain, 1020)

	r.fillRange(context.Background(), 1000, c)

	if got, want := buffered(r, 1000, 1020), ascending(1001, 1020); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want every block %v", got, want)
	}
}

// A not-found head says nothing about batch size: it is retried alone, and the
// rest of the window keeps full batches.
func TestRPCFillRange_NotFoundHeadKeepsBatchSize(t *testing.T) {
	chain := &fakeChain{missing: map[uint64]bool{1030: true}}
	r, c := newBackfillProvider(t, chain, 1030)

	r.fillRange(context.Background(), 1000, c)

	// 1030..1021 (head missing), the head alone, then 1020..1011, 1010..1001.
	if got, want := chain.batches(), []int{10, 1, 10, 10}; !slices.Equal(got, want) {
		t.Fatalf("batch sizes = %v, want %v", got, want)
	}
	if got, want := buffered(r, 1000, 1030), ascending(1001, 1029); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
}

// A load-balanced node a few blocks behind the one that reported the head
// fails the newest fetches; the rest of the window must still fill.
func TestRPCFillRange_LaggingNodeStillFillsWindow(t *testing.T) {
	chain := &fakeChain{missing: map[uint64]bool{1030: true, 1029: true, 1028: true, 1027: true}}
	r, c := newBackfillProvider(t, chain, 1030)

	r.fillRange(context.Background(), 1000, c)

	if got, want := buffered(r, 1000, 1030), ascending(1001, 1026); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
}

// Once a fetch has succeeded, a run of failures means the endpoint went down.
func TestRPCFillRange_StopsOnFailuresAfterSuccess(t *testing.T) {
	missing := map[uint64]bool{}
	for i := uint64(1001); i <= 1027; i++ {
		missing[i] = true
	}
	chain := &fakeChain{missing: missing}
	r, c := newBackfillProvider(t, chain, 1030)
	r.blockBatchSize = 1

	r.fillRange(context.Background(), 1000, c)

	if got, want := chain.asked(&chain.fullAsked), descending(1030, 1030-2-maxConsecutiveFetchErrors); !slices.Equal(got, want) {
		t.Fatalf("asked %v, want %v", got, want)
	}
}

// Blocks a batch already returned are buffered even if the budget runs out
// while a failed one is being retried.
func TestRPCFillRange_DeadlineKeepsReturnedBlocks(t *testing.T) {
	chain := &fakeChain{missing: map[uint64]bool{1010: true}, hangSingle: map[uint64]bool{1010: true}}
	r, c := newBackfillProvider(t, chain, 1010)

	r.fillRange(cycleContext(t, time.Second), 1000, c)

	if got, want := buffered(r, 1000, 1010), ascending(1001, 1009); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
}

// A transient gateway failure (5xx) says nothing about batch size: the batch is
// retried as is, not halved toward one round trip per block.
func TestRPCFillRange_TransientBatchFailureKeepsSize(t *testing.T) {
	chain := &fakeChain{failBatches: 2}
	r, c := newBackfillProvider(t, chain, 1020)

	r.fillRange(context.Background(), 1000, c)

	if got, want := buffered(r, 1000, 1020), ascending(1001, 1020); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want every block %v", got, want)
	}
	if got := chain.batches(); !slices.Equal(got, []int{10, 10, 10, 10}) {
		t.Fatalf("batch sizes = %v, want 10 throughout (two failed, then two good)", got)
	}
}

// Blocks below a too-large element are refetched with the tail, so a failure
// among them is neither retried alone nor counted until that refetch.
func TestRPCFillRange_TooLargeRefetchDoesNotDoubleCount(t *testing.T) {
	chain := &fakeChain{tooLargeAt: map[uint64]bool{1025: true}, missing: map[uint64]bool{1023: true}}
	r, c := newBackfillProvider(t, chain, 1030)

	r.fillRange(context.Background(), 1000, c)

	want := ascending(1001, 1030)
	want = slices.DeleteFunc(want, func(n uint64) bool { return n == 1023 })
	if got := buffered(r, 1000, 1030); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
	retries := 0
	for _, n := range chain.asked(&chain.singleAsked) {
		if n == 1023 {
			retries++
		}
	}
	if retries != 1 {
		t.Fatalf("block 1023 retried alone %d times, want once (after the refetch)", retries)
	}
}

// An endpoint that rejects batches still gets its proposer sequences, one
// plain call per block as before batching.
func TestRPCMissedBlockProposal_BatchesRejectedFallsBack(t *testing.T) {
	chain := &fakeChain{rejectBatches: true}
	r, c := newBackfillProvider(t, chain, 1003)
	r.prevBlockNumber = 1000
	for i := uint64(1001); i <= 1003; i++ {
		r.blockBuffer.PutBlock(types.NewBlockWithHeader(testHeader(i)))
	}

	if err := r.refreshMissedBlockProposal(context.Background(), c); err != nil {
		t.Fatalf("refreshMissedBlockProposal: %v", err)
	}

	// The rejected batch is recorded once per element, then each plain call.
	got := chain.asked(&chain.proposerAsked)
	if want := []uint64{1001, 1002, 1003, 1001, 1002, 1003}; !slices.Equal(got, want) {
		t.Fatalf("proposer requests %v, want the batch then %v alone", got, want[3:])
	}
}

// An endpoint that answers a batch with one error object (HTTP 200) has no
// batch support: the backfill must shrink to plain calls, not retry forever.
func TestRPCFillRange_NonBatchResponseFallsBackToSingleCalls(t *testing.T) {
	chain := &fakeChain{batchAsObject: true}
	r, c := newBackfillProvider(t, chain, 1020)

	r.fillRange(context.Background(), 1000, c)

	if got, want := buffered(r, 1000, 1020), ascending(1001, 1020); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want every block %v", got, want)
	}
}

// A rate-limited endpoint is not retried in a loop: the backfill stops for
// this cycle after the first 429.
func TestRPCFillRange_RateLimitedStops(t *testing.T) {
	chain := &fakeChain{rateLimitBatches: true}
	r, c := newBackfillProvider(t, chain, 1020)

	r.fillRange(context.Background(), 1000, c)

	if got := chain.batches(); !slices.Equal(got, []int{10}) {
		t.Fatalf("batch sizes = %v, want one batch and then stop", got)
	}
}

// Blocks already buffered from the cycle before (a lagging node briefly
// reported a lower head) are not fetched again, wherever they fall.
func TestRPCFillRange_SkipsBufferedBlocks(t *testing.T) {
	chain := &fakeChain{}
	r, c := newBackfillProvider(t, chain, 1005)
	for i := uint64(991); i <= 1000; i++ {
		r.blockBuffer.PutBlock(types.NewBlockWithHeader(testHeader(i)))
	}

	r.fillRange(context.Background(), 990, c)

	if got, want := chain.asked(&chain.fullAsked), descending(1005, 1001); !slices.Equal(got, want) {
		t.Fatalf("requested %v, want only the unbuffered %v", got, want)
	}
}

// Once batches are rejected, the rest of the scan uses plain calls rather
// than trying (and failing) a batch for every chunk.
func TestRPCMissedBlockProposal_RemembersRejectedBatches(t *testing.T) {
	chain := &fakeChain{rejectBatches: true}
	r, c := newBackfillProvider(t, chain, 1040)
	r.prevBlockNumber = 1000
	for i := uint64(1001); i <= 1040; i++ {
		r.blockBuffer.PutBlock(types.NewBlockWithHeader(testHeader(i)))
	}

	if err := r.refreshMissedBlockProposal(context.Background(), c); err != nil {
		t.Fatalf("refreshMissedBlockProposal: %v", err)
	}

	// One rejected batch of 32, then 40 plain calls.
	if got := len(chain.asked(&chain.proposerAsked)); got != proposerBatchSize+40 {
		t.Fatalf("proposer requests = %d, want %d (one batch, then plain calls)", got, proposerBatchSize+40)
	}
}
