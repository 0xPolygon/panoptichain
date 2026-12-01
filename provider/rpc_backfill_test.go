package provider

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"

	"github.com/0xPolygon/panoptichain/blockbuffer"
)

// fakeChain is a JSON-RPC server for the block buffer refresh. Header lookups
// (eth_getBlockByNumber without transactions) answer at once; full-block
// fetches, which only the backfill makes, either hang until the request is
// cancelled or fail, and record the height asked for.
type fakeChain struct {
	head      uint64
	finalized uint64
	hangFull  bool

	mu        sync.Mutex
	fullAsked []uint64
}

func (f *fakeChain) header(number uint64) *types.Header {
	return &types.Header{
		Number:     new(big.Int).SetUint64(number),
		Time:       number,
		Difficulty: big.NewInt(0),
	}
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
				n, _ := hexutil.DecodeUint64(tag)
				number = n
			}
			reply(f.header(number))
			return
		}

		n, _ := hexutil.DecodeUint64(tag)
		f.mu.Lock()
		f.fullAsked = append(f.fullAsked, n)
		f.mu.Unlock()

		if f.hangFull {
			<-req.Context().Done()
			return
		}
		http.NotFound(w, req)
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
		blockNumber: prevHead,
		blockBuffer: blockbuffer.NewBlockBuffer(rpcBlockBufferSize),
		logger:      NewLogger(nil, "test"),
	}
	return r, c
}

// A backfill that spends the whole cycle deadline must not cost the finality
// reading: a stale finalized height reads as a growing finality gap.
func TestRefreshBlockBuffer_FinalityBeforeSlowBackfill(t *testing.T) {
	chain := &fakeChain{head: 1100, finalized: 1090, hangFull: true}
	r, c := newBackfillProvider(t, chain, 1000)
	r.finalizedHeight = 900

	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()

	if err := r.refreshBlockBuffer(ctx, c); err != nil {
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
	chain := &fakeChain{head: 1100, finalized: 1090, hangFull: true}
	r, c := newBackfillProvider(t, chain, 1000)

	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	_ = r.refreshBlockBuffer(ctx, c)

	if ctx.Err() != nil {
		t.Fatal("backfill spent the whole cycle deadline")
	}
	if remaining := time.Until(mustDeadline(t, ctx)); remaining < 300*time.Millisecond {
		t.Fatalf("only %v of the cycle left after the backfill", remaining)
	}
}

func mustDeadline(t *testing.T, ctx context.Context) time.Time {
	t.Helper()
	d, ok := ctx.Deadline()
	if !ok {
		t.Fatal("context has no deadline")
	}
	return d
}

// A range larger than the buffer must skip to the newest window rather than
// fetch blocks that get evicted unread.
func TestRPCFillRange_ClampsToBufferCapacity(t *testing.T) {
	chain := &fakeChain{}
	r, c := newBackfillProvider(t, chain, 10_000)

	r.fillRange(context.Background(), 10_000-330, c)

	if len(chain.fullAsked) == 0 {
		t.Fatal("expected at least one block request")
	}
	if got, want := chain.fullAsked[0], uint64(10_000-(rpcBlockBufferSize-1)); got != want {
		t.Fatalf("first requested block = %d, want %d", got, want)
	}
}

// A range that fits in the buffer starts right after the previous head.
func TestRPCFillRange_SmallRangeUnchanged(t *testing.T) {
	chain := &fakeChain{}
	r, c := newBackfillProvider(t, chain, 1000)

	r.fillRange(context.Background(), 995, c)

	if len(chain.fullAsked) == 0 {
		t.Fatal("expected at least one block request")
	}
	if got := chain.fullAsked[0]; got != 996 {
		t.Fatalf("first requested block = %d, want 996", got)
	}
}

// A node reporting a height below the last one seen must not underflow the
// range into a huge fetch loop.
func TestRPCFillRange_StartAboveLatestFetchesNothing(t *testing.T) {
	chain := &fakeChain{}
	r, c := newBackfillProvider(t, chain, 1000)

	r.fillRange(context.Background(), 1200, c)

	if len(chain.fullAsked) != 0 {
		t.Fatalf("expected no requests, got %v", chain.fullAsked)
	}
}
