package provider

import (
	"context"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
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
// set, requests block until cancelled; otherwise they fail at once.
type tendermintRecorder struct {
	hang bool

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
	return h
}

func ascending(from, to uint64) []uint64 {
	var out []uint64
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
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
