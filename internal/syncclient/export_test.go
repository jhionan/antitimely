package syncclient

import (
	"context"
	"testing"
	"time"
)

// NextTickSQL is the query that selects the next tick above a bound.
const NextTickSQL = nextTickSQL

// WaitingHours returns up to limit hours waiting to upload.
func (w *Worker) WaitingHours(ctx context.Context, limit int) ([]int64, error) {
	var watermark, tickSec int64
	if err := w.db.QueryRowContext(ctx, `SELECT tick_watermark FROM sync_progress`).Scan(&watermark); err != nil {
		return nil, err
	}
	if err := w.db.QueryRowContext(ctx, `SELECT interval FROM sync_state`).Scan(&tickSec); err != nil {
		return nil, err
	}
	return waitingHours(ctx, w.db, watermark, tickSec, limit)
}

// Timings overrides the package's timing variables for one test; zero fields
// are left unchanged. The previous values come back at cleanup, so tests that
// use it must stop their workers before they finish.
type Timings struct {
	FirstFlush, StreamIdle, ReconnectMin, ReconnectMax, ErrBackoff, UnaryTimeout, FinalFlush time.Duration
}

func SetTimings(t *testing.T, o Timings) {
	t.Helper()
	for p, v := range map[*time.Duration]time.Duration{
		&firstFlushDelay:   o.FirstFlush,
		&streamIdleLimit:   o.StreamIdle,
		&reconnectMin:      o.ReconnectMin,
		&reconnectMax:      o.ReconnectMax,
		&errorBackoffStart: o.ErrBackoff,
		&unaryTimeout:      o.UnaryTimeout,
		&finalFlushTimeout: o.FinalFlush,
	} {
		if v == 0 {
			continue
		}
		old := *p
		*p = v
		t.Cleanup(func() { *p = old })
	}
}

// SetFlushEvery replaces the flush cadence, bypassing the 15 s minimum that
// Configure enforces.
func (w *Worker) SetFlushEvery(d time.Duration) { w.flushEvery = d }
