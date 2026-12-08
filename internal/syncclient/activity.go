package syncclient

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/rian/antitimely/internal/activity"
	v1 "github.com/rian/antitimely/internal/syncapi/v1"
)

const (
	hoursPerRequest  = 24   // keeps a request well under the server's 256 KiB read limit
	inputsPerRequest = 2000 // matches the server's per-request cap
	secondsPerHour   = 3600
	minTickTS        = secondsPerHour             // hour 0 is rejected by the server
	maxUnix          = int64(253402300799)        // server's upper bound for any timestamp
	maxTickTS        = maxUnix - 2*secondsPerHour // leaves room for the hour a tick can spill into
	maxCompanyBytes  = 256
	finishTimeout    = 10 * time.Second
)

// hoursWaitingSQL lists, unordered and without duplicates, the UTC hours that
// need (re)uploading: hours marked dirty by an edit, plus the hours of ticks
// newer than the watermark. A tick covers [ts, ts+interval) so it can spill
// into the next hour, which therefore counts as waiting too. Arguments: the
// lower and upper bound of valid hour starts, then the same bounds for ticks.
const hoursWaitingSQL = `
	SELECT hour_start FROM sync_dirty_hours WHERE hour_start BETWEEN ?1 AND ?2
	UNION
	SELECT ts - ts % 3600 FROM ticks, sync_progress p
	WHERE ts > p.tick_watermark AND ts BETWEEN ?1 AND ?3
	UNION
	SELECT (ts + s.interval - 1) - (ts + s.interval - 1) % 3600
	FROM ticks, sync_progress p, sync_state s
	WHERE ts > p.tick_watermark AND ts BETWEEN ?1 AND ?3`

// SetInputCompany installs the function that maps a human input's working
// directory and session to a company name. Without it inputs are not uploaded.
func (w *Worker) SetInputCompany(f func(cwd, sessionID string) string) {
	w.mu.Lock()
	w.resolver = f
	w.mu.Unlock()
}

// Flush uploads everything that changed since the last successful flush, in
// requests of at most 24 hours and 2000 inputs, and returns how many hours
// plus inputs the server accepted. Concurrent callers are serialized.
func (w *Worker) Flush(ctx context.Context) (int, error) {
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	sent := 0
	for {
		n, more, err := w.flushChunk(ctx)
		sent += n
		if err != nil || !more {
			return sent, err
		}
	}
}

type humanInput struct {
	rowID, ts    int64
	cwd, session string
}

// claim is one request's worth of work, taken out of the local database.
type claim struct {
	hours         []*v1.HourActivity
	dirty         []int64 // claimed dirty hours, restored if the push fails
	newWatermark  int64
	newInputRowID int64
	inputs        []*v1.HumanInput
	more          bool
}

func (w *Worker) flushChunk(ctx context.Context) (sent int, more bool, err error) {
	c, err := w.claim(ctx)
	if err != nil || c == nil {
		return 0, false, err
	}
	if len(c.hours) == 0 && len(c.inputs) == 0 {
		// Nothing to upload, but dropped inputs still move the watermark.
		return 0, c.more, w.finish(ctx, c, nil)
	}
	req := &v1.PushActivityRequest{DeviceId: w.device, Hours: c.hours, Inputs: c.inputs}
	// The database connection was released at the end of claim: new ticks
	// can commit while this request is in flight or the server is down.
	_, err = w.client.PushActivity(ctx, Authorize(connect.NewRequest(req), w.token))
	if err != nil {
		return 0, false, errors.Join(err, w.finish(ctx, c, err))
	}
	if err := w.finish(ctx, c, nil); err != nil {
		return 0, false, err
	}
	return len(c.hours) + len(c.inputs), c.more, nil
}

// claim reads one chunk of work. Dirty hours are deleted from the table as they
// are claimed (finish puts them back on failure) so an edit that lands while
// the request is in flight re-marks its hour instead of being erased.
func (w *Worker) claim(ctx context.Context) (*claim, error) {
	w.mu.Lock()
	resolve := w.resolver
	w.mu.Unlock()

	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	var watermark, inputWatermark, tickSec int64
	if err := tx.QueryRowContext(ctx, `SELECT tick_watermark, input_rowid_watermark FROM sync_progress WHERE singleton = 1`).Scan(&watermark, &inputWatermark); err != nil {
		return nil, err
	}
	if err := tx.QueryRowContext(ctx, `SELECT interval FROM sync_state WHERE singleton = 1`).Scan(&tickSec); err != nil {
		return nil, err
	}
	starts, err := queryInt64s(ctx, tx, `SELECT hour_start FROM (`+hoursWaitingSQL+`) ORDER BY hour_start LIMIT ?4`,
		minTickTS, maxUnix-secondsPerHour, maxTickTS, hoursPerRequest)
	if err != nil {
		return nil, err
	}
	var rows []humanInput
	if resolve != nil {
		if rows, err = readInputs(ctx, tx, inputWatermark); err != nil {
			return nil, err
		}
	}
	if len(starts) == 0 && len(rows) == 0 {
		return nil, nil
	}
	c := &claim{newWatermark: watermark, newInputRowID: inputWatermark,
		more: len(starts) == hoursPerRequest || len(rows) == inputsPerRequest}
	for _, h := range starts {
		hour, err := hourActivity(ctx, tx, h, tickSec)
		if err != nil {
			return nil, err
		}
		c.hours = append(c.hours, hour)
	}
	if len(starts) > 0 {
		// Claim the hours and persist the next revision. The watermark moves
		// only after the push; claimed_through lets triggers see edits to the
		// ticks this request already covers.
		limit := maxTickTS
		if len(starts) == hoursPerRequest {
			// The last hour may hold ticks that spill into an hour that was
			// not claimed; leave those above the watermark for the next round.
			limit = starts[len(starts)-1] + secondsPerHour - tickSec
		}
		if err := tx.QueryRowContext(ctx, `SELECT coalesce(max(ts), ?) FROM ticks WHERE ts > ? AND ts BETWEEN ? AND ?`,
			watermark, watermark, minTickTS, limit).Scan(&c.newWatermark); err != nil {
			return nil, err
		}
		for _, h := range starts {
			res, err := tx.ExecContext(ctx, `DELETE FROM sync_dirty_hours WHERE hour_start = ?`, h)
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				c.dirty = append(c.dirty, h)
			}
		}
		var revision int64
		if err := tx.QueryRowContext(ctx, `
			UPDATE sync_progress SET revision = revision + 1, claimed_through = max(claimed_through, ?)
			RETURNING revision`, c.newWatermark).Scan(&revision); err != nil {
			return nil, err
		}
		for _, h := range c.hours {
			h.Revision = revision
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	// Resolve companies only after the connection is back in the pool: the
	// resolver is free to read the database.
	for _, in := range rows {
		c.newInputRowID = max(c.newInputRowID, in.rowID)
		company := resolve(in.cwd, in.session)
		if company == "" || len(company) > maxCompanyBytes || in.ts <= 0 || in.ts >= maxUnix {
			continue
		}
		c.inputs = append(c.inputs, &v1.HumanInput{Company: company, TsUnix: in.ts})
	}
	return c, nil
}

func readInputs(ctx context.Context, tx *sql.Tx, after int64) ([]humanInput, error) {
	r, err := tx.QueryContext(ctx, `SELECT rowid, ts, cwd, session_id FROM human_inputs WHERE rowid > ? ORDER BY rowid LIMIT ?`, after, inputsPerRequest)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var out []humanInput
	for r.Next() {
		var in humanInput
		if err := r.Scan(&in.rowID, &in.ts, &in.cwd, &in.session); err != nil {
			return nil, err
		}
		out = append(out, in)
	}
	return out, r.Err()
}

// hourActivity builds one hour from the local tables. Only company-level
// spans and the untagged seconds leave the device.
func hourActivity(ctx context.Context, tx *sql.Tx, hour, tickSec int64) (*v1.HourActivity, error) {
	// A tick that starts up to tickSec-1 seconds before the hour can reach into it.
	r, err := tx.QueryContext(ctx, `
		SELECT c.name, t.ts FROM ticks t
		JOIN projects p ON p.id = t.project_id
		JOIN companies c ON c.id = p.company_id
		WHERE t.ts >= ? AND t.ts < ? AND p.paused = 0
			AND length(CAST(c.name AS BLOB)) BETWEEN 1 AND ?`,
		hour-tickSec+1, hour+secondsPerHour, maxCompanyBytes)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	byCompany := map[string][]int64{}
	for r.Next() {
		var name string
		var ts int64
		if err := r.Scan(&name, &ts); err != nil {
			return nil, err
		}
		byCompany[name] = append(byCompany[name], ts)
	}
	if err := r.Err(); err != nil {
		return nil, err
	}
	out := &v1.HourActivity{HourStartUnix: hour}
	names := make([]string, 0, len(byCompany))
	for name := range byCompany {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		spans := activity.Clip(activity.FromTicks(byCompany[name], int(tickSec)), hour, hour+secondsPerHour)
		if len(spans) == 0 {
			continue
		}
		cs := &v1.CompanySpans{Company: name}
		for _, s := range spans {
			cs.Spans = append(cs.Spans, &v1.Span{StartUnix: s.Start, EndUnix: s.End})
		}
		out.Companies = append(out.Companies, cs)
	}
	var untagged int64
	if err := tx.QueryRowContext(ctx, `
		SELECT count(DISTINCT t.ts) FROM ticks t LEFT JOIN projects p ON p.id = t.project_id
		WHERE t.ts >= ? AND t.ts < ? AND (t.project_id IS NULL OR p.company_id IS NULL)
			AND NOT EXISTS (SELECT 1 FROM ignored_observations i WHERE i.observation_id = t.observation_id)`,
		hour, hour+secondsPerHour).Scan(&untagged); err != nil {
		return nil, err
	}
	out.UntaggedSeconds = untagged * tickSec
	return out, nil
}

// finish settles a claim. On success the watermarks advance; on failure the
// claimed dirty hours are marked again and the watermarks stay where they
// were. It runs even if ctx was cancelled, so a shutdown cannot lose work.
func (w *Worker) finish(ctx context.Context, c *claim, pushErr error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	tx, err := w.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if pushErr != nil {
		for _, h := range c.dirty {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO sync_dirty_hours VALUES (?)`, h); err != nil {
				return fmt.Errorf("restore dirty hour: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE sync_progress SET claimed_through = 0`); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE sync_progress SET tick_watermark = max(tick_watermark, ?),
			input_rowid_watermark = max(input_rowid_watermark, ?), claimed_through = 0`,
		c.newWatermark, c.newInputRowID); err != nil {
		return err
	}
	return tx.Commit()
}

func queryInt64s(ctx context.Context, tx *sql.Tx, query string, args ...any) ([]int64, error) {
	r, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	var out []int64
	for r.Next() {
		var v int64
		if err := r.Scan(&v); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, r.Err()
}

// pendingHours counts the hours waiting to upload.
func (w *Worker) pendingHours(ctx context.Context) (n int64, err error) {
	err = w.db.QueryRowContext(ctx, `SELECT count(*) FROM (`+hoursWaitingSQL+`)`,
		minTickTS, maxUnix-secondsPerHour, maxTickTS).Scan(&n)
	return n, err
}
