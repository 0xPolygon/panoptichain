package provider

import (
	"context"
	"time"
)

// Per-block scans walk every height since the last cycle, one request per
// height. Under heavy blocks, a slow upstream or after an outage that range is
// large, and an unbounded scan spends the cycle deadline and starves every
// refresh step after it: a failed read keeps its last value, so the starved
// gauges freeze and read as chain stalls. Every per-block scan is therefore
// bounded twice: by the buffer window (scanWindowStart) and by a share of the
// time left in the cycle (scanBudget).

// maxConsecutiveFetchErrors is how many failed fetches in a row end a
// backfill. A single failure is skipped: newest-first, one bad head (a
// load-balanced node that has not seen it yet) must not cost every older
// block. A run of them means the endpoint is down, and the rest would fail too.
const maxConsecutiveFetchErrors = 3

// scanWindowStart returns the first height of (prev, head] to scan so that at
// most window heights are covered, and how many older heights that skips.
// Heights older than the block buffer window are evicted before anything reads
// them. The caller guarantees head > prev.
func scanWindowStart(prev, head, window uint64) (first, skipped uint64) {
	first = prev + 1
	if head-prev > window {
		first = head - (window - 1)
		skipped = first - prev - 1
	}
	return first, skipped
}

// scanBudget bounds a per-block scan to half of the time left in the cycle, so
// the refresh steps after it always keep the other half. Without a deadline the
// scan is bounded only by its window.
func scanBudget(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline, ok := ctx.Deadline()
	if !ok {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, time.Until(deadline)/2)
}
