package provider

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"syscall"
	"time"

	"github.com/ethereum/go-ethereum/rpc"
	"github.com/rs/zerolog"
)

// Per-block scans walk every height since the last cycle, one request per
// height. Under heavy blocks, a slow upstream or after an outage that range is
// large, and an unbounded scan spends the cycle deadline and starves every
// refresh step after it: a failed read keeps its last value, so the starved
// gauges freeze and read as chain stalls. Every per-block scan is therefore
// bounded twice: by the buffer window (scanWindowStart) and by a share of the
// time left in the cycle (scanBudget).

// maxConsecutiveFetchErrors is how many failed fetches in a row end a
// backfill once a fetch has succeeded: a run of them means the endpoint is down,
// and the rest would fail too.
const maxConsecutiveFetchErrors = 3

// maxLeadingFetchErrors is how many failures a backfill tolerates before its
// first success. Newest-first, the first fetches are at the head, and a
// load-balanced node a few blocks behind the one that reported it fails all of
// them; stopping there would cost every older block in the window.
const maxLeadingFetchErrors = 10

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

// scanDeadlineReached reports whether the scan's deadline has been hit,
// logging the skipped [from, to] range: a hole in this cycle's per-block data.
func scanDeadlineReached(logger zerolog.Logger, ctx context.Context, from, to uint64, scan string) bool {
	if ctx.Err() == nil {
		return false
	}

	logger.Warn().
		Err(ctx.Err()).
		Uint64("from", from).
		Uint64("to", to).
		Str("scan", scan).
		Msg("Scan deadline reached; skipping remaining")

	return true
}

// fetchErrors counts a backfill's consecutive failed fetches.
type fetchErrors struct {
	n         int
	succeeded bool
}

func (f *fetchErrors) ok() {
	f.n = 0
	f.succeeded = true
}

// fail records a failed fetch of block number, which is skipped and not
// retried (the next cycle starts after this head), and reports whether the
// backfill should stop.
func (f *fetchErrors) fail(logger zerolog.Logger, number, first uint64, err error) bool {
	logger.Warn().Err(err).Uint64("block_number", number).Msg("Failed to get block; skipping")
	return f.exceeded(logger, first, number)
}

// failBatch records a whole batch [lo, hi] that failed transiently and will be
// retried as is, and reports whether the backfill should stop.
func (f *fetchErrors) failBatch(logger zerolog.Logger, hi, lo, first uint64, err error) bool {
	logger.Warn().Err(err).Uint64("from", lo).Uint64("to", hi).Msg("Block batch failed; retrying")
	return f.exceeded(logger, first, hi)
}

// exceeded counts one failure and reports whether the run has reached the
// limit: maxConsecutiveFetchErrors in a row once a fetch has succeeded (the
// endpoint is down), or maxLeadingFetchErrors before any has (usually a
// load-balanced node that has not reached the head yet).
func (f *fetchErrors) exceeded(logger zerolog.Logger, first, at uint64) bool {
	f.n++
	limit := maxConsecutiveFetchErrors
	if !f.succeeded {
		limit = maxLeadingFetchErrors
	}
	if f.n < limit {
		return false
	}

	logger.Warn().
		Uint64("from", first).
		Uint64("to", at).
		Msg("Block backfill stopped after consecutive fetch errors")
	return true
}

// gethResponseTooLarge is the JSON-RPC error code geth returns for batch
// elements past its response size cap.
const gethResponseTooLarge = -32003

// isResponseTooLarge reports whether a batch element failed because the
// node's batch response cap was reached, which a smaller batch fixes. Other
// per-element failures, like a not-found head, say nothing about batch size.
func isResponseTooLarge(err error) bool {
	if err == nil {
		return false
	}
	var rpcErr rpc.Error
	if errors.As(err, &rpcErr) && rpcErr.ErrorCode() == gethResponseTooLarge {
		return true
	}
	var httpErr rpc.HTTPError
	if errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusRequestEntityTooLarge {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "response too large")
}

// isRateLimited reports whether the endpoint refused the request for rate.
// Retrying at once makes it worse, so the backfill stops for this cycle.
func isRateLimited(err error) bool {
	var httpErr rpc.HTTPError
	return errors.As(err, &httpErr) && httpErr.StatusCode == http.StatusTooManyRequests
}

// isTransient reports whether a whole batch failed in a way that says nothing
// about the batch: a 5xx, a dropped connection, a timeout. Anything else (a
// 4xx, "too large", or a response that is not a batch at all, which is how
// some endpoints without batch support answer) is a rejection that a smaller
// batch, down to a plain call, fixes.
func isTransient(err error) bool {
	var httpErr rpc.HTTPError
	if errors.As(err, &httpErr) {
		return httpErr.StatusCode >= 500
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}
