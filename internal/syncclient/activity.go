package syncclient

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"connectrpc.com/connect"
	"github.com/rian/antitimely/internal/activity"
	v1 "github.com/rian/antitimely/internal/syncapi/v1"
	"google.golang.org/protobuf/proto"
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

const (
	// nextTickSQL finds the first tick in a range with one index seek on the
	// (ts, observation_id) primary key.
	nextTickSQL = `SELECT ts FROM ticks WHERE ts >= ?1 AND ts <= ?2 ORDER BY ts LIMIT 1`
	// spillSQL asks whether any tick in [?1, ?2) exists.
	spillSQL = `SELECT 1 FROM ticks WHERE ts >= ?1 AND ts < ?2 LIMIT 1`

	maxRequestBytes = 200 * 1024 // the server reads at most 256 KiB per request
	maxPending      = 10000      // Status.Pending counts hours up to this cap
)

type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// waitingHours returns up to limit of the lowest UTC hour starts that need
// (re)uploading, ascending: hours marked dirty by an edit, plus the hours of
// ticks newer than the watermark. A tick covers [ts, ts+tickSec) so it can
// spill into the next hour, which then counts as waiting too. Ticks are found
// by index seeks, one per waiting hour, not by scanning everything above the
// watermark.
func waitingHours(ctx context.Context, q queryer, watermark, tickSec int64, limit int) ([]int64, error) {
	dirty, err := queryInt64s(ctx, q, `SELECT hour_start FROM sync_dirty_hours WHERE hour_start BETWEEN ? AND ? ORDER BY hour_start LIMIT ?`,
		minTickTS, maxUnix-secondsPerHour, limit)
	if err != nil {
		return nil, err
	}
	var fromTicks []int64
	add := func(h int64) {
		if n := len(fromTicks); n == 0 || fromTicks[n-1] != h {
			fromTicks = append(fromTicks, h)
		}
	}
	for from := max(watermark+1, minTickTS); len(fromTicks) < limit; {
		var ts int64
		if err := q.QueryRowContext(ctx, nextTickSQL, from, maxTickTS).Scan(&ts); errors.Is(err, sql.ErrNoRows) {
			break
		} else if err != nil {
			return nil, err
		}
		hour := ts - ts%secondsPerHour
		add(hour)
		var one int
		err := q.QueryRowContext(ctx, spillSQL, max(hour+secondsPerHour-tickSec+1, watermark+1, hour), hour+secondsPerHour).Scan(&one)
		switch {
		case err == nil:
			add(hour + secondsPerHour)
		case !errors.Is(err, sql.ErrNoRows):
			return nil, err
		}
		from = hour + secondsPerHour
	}
	all := slices.Concat(dirty, fromTicks)
	slices.Sort(all)
	all = slices.Compact(all)
	if len(all) > limit {
		all = all[:limit]
	}
	return all, nil
}

// SetInputCompany installs the function that maps a human input's working
// directory and session to a company name. Without it inputs are not uploaded.
func (w *Worker) SetInputCompany(f func(cwd, sessionID string) string) {
	w.SetInputResolver(func() (func(cwd, sessionID string) string, error) { return f, nil })
}

// SetInputResolver installs a factory that is called once per upload request
// and returns the function that maps a human input's working directory and
// session to a company name, so the rules are read once per batch instead of
// once per input. When the factory fails the inputs wait for the next flush.
func (w *Worker) SetInputResolver(factory func() (func(cwd, sessionID string) string, error)) {
	w.mu.Lock()
	w.resolver = factory
	w.mu.Unlock()
}

// ResetInputs makes the next flush re-evaluate every human input. Call it when
// the rules that map inputs to companies changed: an input that resolved to no
// company earlier is otherwise never sent. The server keeps one row per input,
// so inputs sent twice are not counted twice. It waits for a flush in progress,
// which would otherwise move the watermark straight back.
func (w *Worker) ResetInputs(ctx context.Context) error {
	w.flushMu.Lock()
	defer w.flushMu.Unlock()
	_, err := w.db.ExecContext(ctx, `UPDATE sync_progress SET input_rowid_watermark = 0`)
	return err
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
	factory := w.resolver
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
	starts, err := waitingHours(ctx, tx, watermark, tickSec, hoursPerRequest)
	if err != nil {
		return nil, err
	}
	var rows []humanInput
	if factory != nil {
		if rows, err = readInputs(ctx, tx, inputWatermark); err != nil {
			return nil, err
		}
	}
	if len(starts) == 0 && len(rows) == 0 {
		return nil, nil
	}
	c := &claim{newWatermark: watermark, newInputRowID: inputWatermark}
	for _, h := range starts {
		hour, err := hourActivity(ctx, tx, h, tickSec)
		if err != nil {
			return nil, err
		}
		c.hours = append(c.hours, hour)
	}
	// A fragmented hour (alternating tick/no tick, two companies) is a few
	// kilobytes; 24 of them could outgrow the server's read limit. Halve the
	// request until it fits. The hours left out stay waiting.
	partial := len(starts) == hoursPerRequest
	for len(c.hours) > 1 && proto.Size(&v1.PushActivityRequest{DeviceId: w.device, Hours: c.hours}) > maxRequestBytes {
		n := len(c.hours) / 2
		c.hours, starts, partial = c.hours[:n], starts[:n], true
	}
	c.more = partial || len(rows) == inputsPerRequest
	if len(starts) > 0 {
		// Claim the hours and persist the next revision. The watermark moves
		// only after the push; claimed_through lets triggers see edits to the
		// ticks this request already covers.
		limit := maxTickTS
		if partial {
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
	resolve, err := (func(string, string) string)(nil), error(nil)
	if len(rows) > 0 {
		if resolve, err = factory(); err != nil || resolve == nil {
			// Leave the inputs for the next flush rather than dropping them.
			slog.Warn("sync input resolver unavailable", "error", err)
			c.more = partial
			return c, nil
		}
	}
	budget := maxRequestBytes - proto.Size(&v1.PushActivityRequest{DeviceId: w.device, Hours: c.hours})
	for _, in := range rows {
		company := resolve(in.cwd, in.session)
		if company != "" && len(company) <= maxCompanyBytes && in.ts > 0 && in.ts < maxUnix {
			input := &v1.HumanInput{Company: company, TsUnix: in.ts}
			cost := proto.Size(input) + 3 // tag and length prefix
			if cost > budget {
				c.more = true // this input and the rest wait for the next request
				break
			}
			budget -= cost
			c.inputs = append(c.inputs, input)
		}
		c.newInputRowID = in.rowID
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

func queryInt64s(ctx context.Context, tx queryer, query string, args ...any) ([]int64, error) {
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

// pendingHours counts the hours waiting to upload, up to maxPending: counting
// is one index seek per hour, so it stays bounded after a long outage.
func (w *Worker) pendingHours(ctx context.Context) (int64, error) {
	var watermark, tickSec int64
	if err := w.db.QueryRowContext(ctx, `SELECT tick_watermark FROM sync_progress WHERE singleton = 1`).Scan(&watermark); err != nil {
		return 0, err
	}
	if err := w.db.QueryRowContext(ctx, `SELECT interval FROM sync_state WHERE singleton = 1`).Scan(&tickSec); err != nil {
		return 0, err
	}
	hours, err := waitingHours(ctx, w.db, watermark, tickSec, maxPending)
	return int64(len(hours)), err
}
