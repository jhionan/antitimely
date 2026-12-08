package syncclient

import "context"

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
