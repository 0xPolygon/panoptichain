package provider

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/rpc"

	"github.com/0xPolygon/panoptichain/blockbuffer"
)

func TestScanWindowStart(t *testing.T) {
	tests := []struct {
		name               string
		prev, head, window uint64
		first, skipped     uint64
	}{
		{"fits", 995, 1000, 128, 996, 0},
		{"exactly the window", 872, 1000, 128, 873, 0},
		{"one past the window", 871, 1000, 128, 873, 1},
		{"after an outage", 670, 1000, 128, 873, 202},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			first, skipped := scanWindowStart(tt.prev, tt.head, tt.window)
			if first != tt.first || skipped != tt.skipped {
				t.Fatalf("scanWindowStart(%d, %d, %d) = (%d, %d), want (%d, %d)",
					tt.prev, tt.head, tt.window, first, skipped, tt.first, tt.skipped)
			}
			if covered := tt.head - first + 1; covered > tt.window {
				t.Fatalf("covers %d heights, more than the window %d", covered, tt.window)
			}
		})
	}
}

func TestScanBudget_HalfOfRemainingCycle(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	budget, stop := scanBudget(ctx)
	defer stop()

	deadline, ok := budget.Deadline()
	if !ok {
		t.Fatal("budget has no deadline")
	}
	if got := time.Until(deadline); got > 1100*time.Millisecond || got < 800*time.Millisecond {
		t.Fatalf("budget = %v, want about half of the 2s cycle", got)
	}
}

func TestScanBudget_NoDeadlineStaysUnbounded(t *testing.T) {
	budget, stop := scanBudget(context.Background())
	defer stop()

	if _, ok := budget.Deadline(); ok {
		t.Fatal("budget invented a deadline the cycle does not have")
	}
}

// tendermintRecorder records the height of every Tendermint request. With hang
// set, requests block until cancelled; with serve set, /block answers with a
// block for every height not in failing; otherwise requests fail at once.
type tendermintRecorder struct {
	hang    bool
	serve   bool
	failing map[uint64]bool

	mu      sync.Mutex
	heights []uint64
}

func (rec *tendermintRecorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if h, err := strconv.ParseUint(r.URL.Query().Get("height"), 10, 64); err == nil {
		rec.mu.Lock()
		rec.heights = append(rec.heights, h)
		rec.mu.Unlock()
	}
	if rec.hang {
		<-r.Context().Done()
		return
	}
	h, err := strconv.ParseUint(r.URL.Query().Get("height"), 10, 64)
	if rec.serve && err == nil && !rec.failing[h] && strings.HasSuffix(r.URL.Path, "/block") {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"result":{"block":{"header":{"height":"%d","time":"2026-12-01T00:00:00Z"}}}}`, h)
		return
	}
	http.NotFound(w, r)
}

// distinct returns the distinct recorded heights in request order. A height
// can be asked more than once (paged validators, then the commit).
func (rec *tendermintRecorder) distinct() []uint64 {
	rec.mu.Lock()
	defer rec.mu.Unlock()

	var out []uint64
	for _, h := range rec.heights {
		if !slices.Contains(out, h) {
			out = append(out, h)
		}
	}
	return out
}

func newHeimdallScanProvider(t *testing.T, rec *tendermintRecorder, prev, head uint64) *HeimdallProvider {
	t.Helper()

	srv := httptest.NewServer(rec)
	t.Cleanup(srv.Close)

	h := newFillProvider(srv.URL, head)
	h.prevBlockNumber = prev
	h.blockBuffer = blockbuffer.NewBlockBuffer(heimdallBlockBufferSize)
	return h
}

func heimdallBuffered(h *HeimdallProvider, from, to uint64) []uint64 {
	var got []uint64
	for i := from; i <= to; i++ {
		if _, err := h.blockBuffer.GetBlock(i); err == nil {
			got = append(got, i)
		}
	}
	return got
}

// The August 2026 case: a slow Tendermint API must not let the backfill spend
// the cycle before the milestone refresh, which runs after it.
func TestHeimdallFillRange_LeavesCycleBudget(t *testing.T) {
	rec := &tendermintRecorder{hang: true}
	h := newHeimdallScanProvider(t, rec, 990, 1000)

	ctx := cycleContext(t, time.Second)
	h.fillRange(ctx, 990)

	assertBudgetLeft(t, ctx, 300*time.Millisecond)
}

// The per-height commit scan runs ahead of the span refresh, so after an
// outage it must stay inside the buffer window.
func TestHeimdallMissedBlockProposal_ClampsToBufferWindow(t *testing.T) {
	rec := &tendermintRecorder{}
	h := newHeimdallScanProvider(t, rec, 10_000-330, 10_000)

	if err := h.refreshMissedBlockProposal(context.Background()); err != nil {
		t.Fatalf("refreshMissedBlockProposal: %v", err)
	}

	want := ascending(10_000-(heimdallBlockBufferSize-1), 10_000)
	if got := rec.distinct(); !slices.Equal(got, want) {
		t.Fatalf("asked %d heights %d..%d, want %d heights %d..%d",
			len(got), got[0], got[len(got)-1], len(want), want[0], want[len(want)-1])
	}
}

// A slow commit endpoint must not let the proposal scan starve the span
// refresh after it.
func TestHeimdallMissedBlockProposal_LeavesCycleBudget(t *testing.T) {
	rec := &tendermintRecorder{hang: true}
	h := newHeimdallScanProvider(t, rec, 990, 1000)

	ctx := cycleContext(t, time.Second)
	_ = h.refreshMissedBlockProposal(ctx)

	assertBudgetLeft(t, ctx, 300*time.Millisecond)
}

// No previous height (first cycle) or no new height: nothing to scan, and the
// published map is still empty rather than a previous cycle's.
func TestHeimdallMissedBlockProposal_NothingToScan(t *testing.T) {
	for _, tc := range []struct{ prev, head uint64 }{{0, 1000}, {1000, 1000}, {1200, 1000}} {
		rec := &tendermintRecorder{}
		h := newHeimdallScanProvider(t, rec, tc.prev, tc.head)

		if err := h.refreshMissedBlockProposal(context.Background()); err != nil {
			t.Fatalf("prev=%d head=%d: %v", tc.prev, tc.head, err)
		}
		if got := rec.distinct(); len(got) != 0 {
			t.Fatalf("prev=%d head=%d: asked %v, want nothing", tc.prev, tc.head, got)
		}
		if h.missedBlockProposal == nil || len(h.missedBlockProposal) != 0 {
			t.Fatalf("prev=%d head=%d: missedBlockProposal = %v, want empty", tc.prev, tc.head, h.missedBlockProposal)
		}
	}
}

// Missed votes reads blocks through bufferedBlock, which refetches anything the
// buffer evicted; after an outage it must stay inside the buffer window.
func TestHeimdallMissedVotes_ClampsToBufferWindow(t *testing.T) {
	rec := &tendermintRecorder{}
	h := newHeimdallScanProvider(t, rec, 10_000-330, 10_000)
	h.validatorIDMap = map[string]uint64{}

	h.refreshMissedVotes(context.Background())

	want := ascending(10_000-(heimdallBlockBufferSize-1), 10_000)
	if got := rec.distinct(); !slices.Equal(got, want) {
		t.Fatalf("asked %d heights %d..%d, want %d heights %d..%d",
			len(got), got[0], got[len(got)-1], len(want), want[0], want[len(want)-1])
	}
}

// A range larger than the buffer is clamped to the newest window and fetched
// newest first, starting after the previous head rather than refetching it.
func TestHeimdallFillRange_ClampsNewestFirst(t *testing.T) {
	rec := &tendermintRecorder{serve: true}
	h := newHeimdallScanProvider(t, rec, 0, 10_000)

	h.fillRange(context.Background(), 10_000-330)

	want := descending(10_000, 10_000-(heimdallBlockBufferSize-1))
	if got := rec.distinct(); !slices.Equal(got, want) {
		t.Fatalf("asked %d heights, want %d from %d down to %d", len(got), len(want), want[0], want[len(want)-1])
	}
}

// A range that fits starts after the previous head: refetching it re-put a
// block the buffer already held.
func TestHeimdallFillRange_StartsAfterPreviousHead(t *testing.T) {
	rec := &tendermintRecorder{serve: true}
	h := newHeimdallScanProvider(t, rec, 0, 1000)

	h.fillRange(context.Background(), 995)

	if got, want := rec.distinct(), descending(1000, 996); !slices.Equal(got, want) {
		t.Fatalf("asked %v, want %v", got, want)
	}
	if got, want := heimdallBuffered(h, 990, 1000), ascending(996, 1000); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
}

// A head the load-balanced node has not seen yet must not cost the older
// blocks.
func TestHeimdallFillRange_HeadFailureStillFillsOlderBlocks(t *testing.T) {
	rec := &tendermintRecorder{serve: true, failing: map[uint64]bool{1005: true}}
	h := newHeimdallScanProvider(t, rec, 0, 1005)

	h.fillRange(context.Background(), 1000)

	if got, want := heimdallBuffered(h, 1000, 1005), ascending(1001, 1004); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
}

// Nothing succeeding means the endpoint is down: stop at the leading-miss cap.
func TestHeimdallFillRange_StopsAfterConsecutiveErrors(t *testing.T) {
	rec := &tendermintRecorder{}
	h := newHeimdallScanProvider(t, rec, 0, 1100)

	h.fillRange(context.Background(), 1000)

	if got, want := rec.distinct(), descending(1100, 1100-(maxLeadingFetchErrors-1)); !slices.Equal(got, want) {
		t.Fatalf("asked %v, want only %v", got, want)
	}
}

// A Tendermint node a few heights behind the one that served the head must not
// cost the rest of the window.
func TestHeimdallFillRange_LaggingNodeStillFillsWindow(t *testing.T) {
	rec := &tendermintRecorder{serve: true, failing: map[uint64]bool{1030: true, 1029: true, 1028: true, 1027: true}}
	h := newHeimdallScanProvider(t, rec, 0, 1030)

	h.fillRange(context.Background(), 1000)

	if got, want := heimdallBuffered(h, 1000, 1030), ascending(1001, 1026); !slices.Equal(got, want) {
		t.Fatalf("buffered %v, want %v", got, want)
	}
}

// A node reporting a height below the last one seen must not underflow the
// range into a huge fetch loop.
func TestHeimdallFillRange_StartAboveLatestFetchesNothing(t *testing.T) {
	rec := &tendermintRecorder{serve: true}
	h := newHeimdallScanProvider(t, rec, 0, 1000)

	h.fillRange(context.Background(), 1200)

	if got := rec.distinct(); len(got) != 0 {
		t.Fatalf("expected no requests, got %v", got)
	}
}

// Missed votes costs up to 11 requests per height and the fee balance refresh
// runs after it, so it must leave the rest of the cycle.
func TestHeimdallMissedVotes_LeavesCycleBudget(t *testing.T) {
	rec := &tendermintRecorder{hang: true}
	h := newHeimdallScanProvider(t, rec, 990, 1000)
	h.validatorIDMap = map[string]uint64{}

	ctx := cycleContext(t, time.Second)
	h.refreshMissedVotes(ctx)

	assertBudgetLeft(t, ctx, 300*time.Millisecond)
}

// refreshBlockBuffer buffers the head it fetched, so the backfill must not ask
// for it again.
func TestHeimdallFillRange_SkipsBufferedHead(t *testing.T) {
	rec := &tendermintRecorder{serve: true}
	h := newHeimdallScanProvider(t, rec, 0, 1000)
	h.blockBuffer.PutBlock(h.getBlock(context.Background(), 1000))
	rec.mu.Lock()
	rec.heights = nil
	rec.mu.Unlock()

	h.fillRange(context.Background(), 995)

	if got, want := rec.distinct(), descending(999, 996); !slices.Equal(got, want) {
		t.Fatalf("asked %v, want %v (the head is already buffered)", got, want)
	}
}

func TestIsResponseTooLarge(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want bool
	}{
		{errors.New("response too large"), true},
		{errors.New("Response Too Large"), true},
		{errors.New("header not found"), false},
		{nil, false},
	} {
		if got := isResponseTooLarge(tc.err); got != tc.want {
			t.Errorf("isResponseTooLarge(%v) = %v, want %v", tc.err, got, tc.want)
		}
	}
}

func TestBatchErrorClassification(t *testing.T) {
	tooLarge := rpcCodeError{code: gethResponseTooLarge, msg: "response too large"}
	for _, tc := range []struct {
		name                           string
		err                            error
		tooLarge, transient, rateLimit bool
	}{
		{"geth -32003", tooLarge, true, false, false},
		{"413", rpc.HTTPError{StatusCode: http.StatusRequestEntityTooLarge}, true, false, false},
		{"other 4xx", rpc.HTTPError{StatusCode: http.StatusBadRequest}, false, false, false},
		{"429", rpc.HTTPError{StatusCode: http.StatusTooManyRequests}, false, false, true},
		{"502", rpc.HTTPError{StatusCode: http.StatusBadGateway}, false, true, false},
		{"reset", syscall.ECONNRESET, false, true, false},
		{"eof", io.ErrUnexpectedEOF, false, true, false},
		{"not a batch response", errors.New("json: cannot unmarshal object into Go value of type []*rpc.jsonrpcMessage"), false, false, false},
		{"unrelated 'too large' text", errors.New("block range too large"), false, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := isResponseTooLarge(tc.err); got != tc.tooLarge {
				t.Errorf("isResponseTooLarge = %v, want %v", got, tc.tooLarge)
			}
			if got := isTransient(tc.err); got != tc.transient {
				t.Errorf("isTransient = %v, want %v", got, tc.transient)
			}
			if got := isRateLimited(tc.err); got != tc.rateLimit {
				t.Errorf("isRateLimited = %v, want %v", got, tc.rateLimit)
			}
		})
	}
}

type rpcCodeError struct {
	code int
	msg  string
}

func (e rpcCodeError) Error() string  { return e.msg }
func (e rpcCodeError) ErrorCode() int { return e.code }
