package syncclient

import (
	"context"
	"errors"
	"testing"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/rian/antitimely/internal/syncapi/v1"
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

// FlushTimed flushes like Flush, one chunk at a time, and returns the longest
// time the local database connection was held by a single claim or finish
// transaction. The push in between holds no connection.
func (w *Worker) FlushTimed(ctx context.Context) (longestHold time.Duration, err error) {
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	for {
		start := time.Now()
		c, err := w.claim(ctx)
		longestHold = max(longestHold, time.Since(start))
		if err != nil || c == nil {
			return longestHold, err
		}
		if len(c.hours) > 0 || len(c.inputs) > 0 {
			req := &v1.PushActivityRequest{DeviceId: w.device, Hours: c.hours, Inputs: c.inputs}
			if _, err := w.client.PushActivity(ctx, Authorize(connect.NewRequest(req), w.token)); err != nil {
				return longestHold, errors.Join(err, w.finish(ctx, c, err))
			}
		}
		start = time.Now()
		err = w.finish(ctx, c, nil)
		longestHold = max(longestHold, time.Since(start))
		if err != nil || !c.more {
			return longestHold, err
		}
	}
}
