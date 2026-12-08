package syncserver

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"connectrpc.com/connect"
	v1 "github.com/rian/antitimely/internal/syncapi/v1"
)

const (
	maxActivityHours  = 200
	maxActivityInputs = 2000
	maxCompanyBytes   = 256
	secondsPerHour    = 3600
)

type activitySpan struct {
	company    string
	start, end int64
}

type activityHour struct {
	start, revision, untagged int64
	spans                     []activitySpan
}

func validCompany(name string) bool { return name != "" && len(name) <= maxCompanyBytes }

// decodeActivityHour validates one hour and returns its spans sorted and
// deduplicated by (company, start); the longest span wins a collision.
func decodeActivityHour(h *v1.HourActivity) (activityHour, error) {
	out := activityHour{start: h.GetHourStartUnix(), revision: h.GetRevision()}
	if out.start <= 0 || out.start > maxUnix || out.start%secondsPerHour != 0 {
		return out, invalid("hour start must be a positive multiple of 3600")
	}
	if out.revision <= 0 {
		return out, invalid("hour revision must be positive")
	}
	out.untagged = min(max(h.GetUntaggedSeconds(), 0), secondsPerHour)
	for _, company := range h.GetCompanies() {
		if !validCompany(company.GetCompany()) {
			return out, invalid("company must contain 1 to 256 bytes")
		}
		for _, span := range company.GetSpans() {
			if span.GetStartUnix() >= span.GetEndUnix() || span.GetStartUnix() < out.start || span.GetEndUnix() > out.start+secondsPerHour {
				return out, invalid("span must be non-empty and inside its hour")
			}
			out.spans = append(out.spans, activitySpan{company.Company, span.StartUnix, span.EndUnix})
		}
	}
	slices.SortFunc(out.spans, func(a, b activitySpan) int {
		if a.company != b.company {
			if a.company < b.company {
				return -1
			}
			return 1
		}
		if a.start != b.start {
			if a.start < b.start {
				return -1
			}
			return 1
		}
		return int(b.end - a.end) // longest first within a (company, start) collision
	})
	out.spans = slices.CompactFunc(out.spans, func(a, b activitySpan) bool {
		return a.company == b.company && a.start == b.start
	})
	return out, nil
}

func (s *Service) PushActivity(ctx context.Context, req *connect.Request[v1.PushActivityRequest]) (*connect.Response[v1.PushActivityResponse], error) {
	device, _, err := s.device(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	if req.Msg.DeviceId != device {
		return nil, connect.NewError(connect.CodeUnauthenticated, errors.New("valid device token required"))
	}
	if len(req.Msg.Hours) > maxActivityHours || len(req.Msg.Inputs) > maxActivityInputs {
		return nil, invalid("too many hours or inputs in one request")
	}
	hours := make([]activityHour, len(req.Msg.Hours))
	for i, h := range req.Msg.Hours {
		if hours[i], err = decodeActivityHour(h); err != nil {
			return nil, err
		}
	}
	for _, in := range req.Msg.Inputs {
		if !validCompany(in.GetCompany()) || in.GetTsUnix() <= 0 || in.GetTsUnix() >= maxUnix {
			return nil, invalid("invalid human input")
		}
	}
	now := s.now().Unix()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, storageError(err)
	}
	defer tx.Rollback()
	for _, h := range hours {
		if err := storeActivityHour(ctx, tx, device, h, now); err != nil {
			return nil, storageError(err)
		}
	}
	for _, in := range req.Msg.Inputs {
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO activity_inputs (device_id, company, ts) VALUES (?, ?, ?)`,
			device, in.Company, in.TsUnix); err != nil {
			return nil, storageError(err)
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO device_sync (device_id, last_push_unix) VALUES (?, ?)
		ON CONFLICT (device_id) DO UPDATE SET last_push_unix = excluded.last_push_unix`, device, now); err != nil {
		return nil, storageError(err)
	}
	if err := tx.Commit(); err != nil {
		return nil, storageError(err)
	}
	return connect.NewResponse(&v1.PushActivityResponse{}), nil
}

// storeActivityHour replaces one device-hour when the revision is newer. It
// bumps changed_unix only when the set of spans differs from what was stored.
func storeActivityHour(ctx context.Context, tx *sql.Tx, device string, h activityHour, now int64) error {
	var storedRevision, changed int64
	err := tx.QueryRowContext(ctx, `SELECT revision, changed_unix FROM activity_hours WHERE device_id = ? AND hour_start = ?`,
		device, h.start).Scan(&storedRevision, &changed)
	exists := true
	if errors.Is(err, sql.ErrNoRows) {
		exists, changed = false, now
	} else if err != nil {
		return err
	}
	if exists && h.revision <= storedRevision {
		return nil
	}
	if exists {
		old, err := loadActivitySpans(ctx, tx, device, h.start)
		if err != nil {
			return err
		}
		if !slices.Equal(old, h.spans) {
			changed = now
		}
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO activity_hours (device_id, hour_start, revision, untagged_seconds, changed_unix)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (device_id, hour_start) DO UPDATE SET
			revision = excluded.revision, untagged_seconds = excluded.untagged_seconds, changed_unix = excluded.changed_unix`,
		device, h.start, h.revision, h.untagged, changed); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM activity_spans WHERE device_id = ? AND hour_start = ?`, device, h.start); err != nil {
		return err
	}
	for _, span := range h.spans {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO activity_spans (device_id, hour_start, company, start_unix, end_unix) VALUES (?, ?, ?, ?, ?)`,
			device, h.start, span.company, span.start, span.end); err != nil {
			return err
		}
	}
	return nil
}

func loadActivitySpans(ctx context.Context, tx *sql.Tx, device string, hour int64) ([]activitySpan, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT company, start_unix, end_unix FROM activity_spans
		WHERE device_id = ? AND hour_start = ? ORDER BY company, start_unix`, device, hour)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []activitySpan
	for rows.Next() {
		var s activitySpan
		if err := rows.Scan(&s.company, &s.start, &s.end); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
