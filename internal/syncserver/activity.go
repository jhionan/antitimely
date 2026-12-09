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

const maxActivityWindowSeconds = 366 * 24 * secondsPerHour

// maxOtherCompanies bounds the per-device list of other company names.
const maxOtherCompanies = 50

// CompanyActivity returns, for every other device of the caller's account,
// that device's spans for one company clipped to [start, end). Revoked devices
// stay in the result, flagged retired: what they already uploaded is billable
// history that revoking a machine must not erase.
func (s *Service) CompanyActivity(ctx context.Context, req *connect.Request[v1.CompanyActivityRequest]) (*connect.Response[v1.CompanyActivityResponse], error) {
	_, account, err := s.device(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	m := req.Msg
	if !validCompany(m.Company) {
		return nil, invalid("company must contain 1 to 256 bytes")
	}
	if m.StartUnix <= 0 || m.EndUnix <= m.StartUnix || m.EndUnix > maxUnix || m.EndUnix-m.StartUnix > maxActivityWindowSeconds {
		return nil, invalid("window must satisfy 0 < start < end and span at most 366 days")
	}
	if m.InputStartUnix != 0 && (m.InputStartUnix < 0 || m.InputStartUnix > m.StartUnix || m.StartUnix-m.InputStartUnix > maxActivityWindowSeconds) {
		return nil, invalid("input_start_unix must lie in [start - 366 days, start]")
	}
	devices, err := s.activityDevices(ctx, account, m.ExcludeDeviceId)
	if err != nil {
		return nil, err
	}
	for _, d := range devices {
		if err := s.fillDeviceActivity(ctx, d, m); err != nil {
			return nil, storageError(err)
		}
	}
	return connect.NewResponse(&v1.CompanyActivityResponse{Devices: devices}), nil
}

func (s *Service) activityDevices(ctx context.Context, account, exclude string) ([]*v1.DeviceActivity, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, name, revoked <> 0 FROM devices WHERE account_id = ? AND id <> ? ORDER BY name, id`, account, exclude)
	if err != nil {
		return nil, storageError(err)
	}
	defer rows.Close()
	var out []*v1.DeviceActivity
	for rows.Next() {
		d := &v1.DeviceActivity{}
		if err := rows.Scan(&d.DeviceId, &d.DeviceName, &d.Retired); err != nil {
			return nil, storageError(err)
		}
		out = append(out, d)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError(err)
	}
	return out, nil
}

func (s *Service) fillDeviceActivity(ctx context.Context, d *v1.DeviceActivity, m *v1.CompanyActivityRequest) error {
	spanRows, err := s.db.QueryContext(ctx, `
		SELECT start_unix, end_unix FROM activity_spans
		WHERE device_id = ? AND company = ? AND end_unix > ? AND start_unix < ?
		ORDER BY start_unix`, d.DeviceId, m.Company, m.StartUnix, m.EndUnix)
	if err != nil {
		return err
	}
	defer spanRows.Close()
	for spanRows.Next() {
		var start, end int64
		if err := spanRows.Scan(&start, &end); err != nil {
			return err
		}
		d.Spans = append(d.Spans, &v1.Span{StartUnix: max(start, m.StartUnix), EndUnix: min(end, m.EndUnix)})
	}
	if err := spanRows.Err(); err != nil {
		return err
	}
	inputStart := m.StartUnix
	if m.InputStartUnix != 0 {
		inputStart = m.InputStartUnix
	}
	inputRows, err := s.db.QueryContext(ctx, `
		SELECT ts FROM activity_inputs WHERE device_id = ? AND company = ? AND ts >= ? AND ts < ? ORDER BY ts`,
		d.DeviceId, m.Company, inputStart, m.EndUnix)
	if err != nil {
		return err
	}
	defer inputRows.Close()
	for inputRows.Next() {
		var ts int64
		if err := inputRows.Scan(&ts); err != nil {
			return err
		}
		d.InputTsUnix = append(d.InputTsUnix, ts)
	}
	if err := inputRows.Err(); err != nil {
		return err
	}
	if err := s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(untagged_seconds), 0) FROM activity_hours WHERE device_id = ? AND hour_start >= ? AND hour_start < ?`,
		d.DeviceId, m.StartUnix, m.EndUnix).Scan(&d.UntaggedSeconds); err != nil {
		return err
	}
	if err := s.fillOtherCompanies(ctx, d, m); err != nil {
		return err
	}
	if m.LateBeforeUnix == 0 {
		return nil
	}
	// Late time is only counted in hours that end at or before the cutoff: the
	// hour holding the cutoff is re-pushed whenever the device keeps working
	// after it, which would otherwise report pre-cutoff time as late.
	return s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(sp.end_unix - sp.start_unix), 0)
		FROM activity_spans sp
		JOIN activity_hours h ON h.device_id = sp.device_id AND h.hour_start = sp.hour_start
		WHERE sp.device_id = ? AND sp.company = ? AND sp.hour_start + 3600 <= ? AND h.changed_unix > ?`,
		d.DeviceId, m.Company, m.LateBeforeUnix, m.LateChangedAfterUnix).Scan(&d.LateSeconds)
}

// fillOtherCompanies lists the device's seconds in [start, end) under every
// company name except the requested one, so a name that differs only by case
// is visible to the caller.
func (s *Service) fillOtherCompanies(ctx context.Context, d *v1.DeviceActivity, m *v1.CompanyActivityRequest) error {
	rows, err := s.db.QueryContext(ctx, `
		SELECT company, SUM(MIN(end_unix, ?2) - MAX(start_unix, ?1)) AS secs
		FROM activity_spans
		WHERE device_id = ?3 AND company <> ?4 AND end_unix > ?1 AND start_unix < ?2
		GROUP BY company ORDER BY secs DESC, company LIMIT ?5`,
		m.StartUnix, m.EndUnix, d.DeviceId, m.Company, maxOtherCompanies)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		c := &v1.CompanySeconds{}
		if err := rows.Scan(&c.Company, &c.Seconds); err != nil {
			return err
		}
		d.OtherCompanies = append(d.OtherCompanies, c)
	}
	return rows.Err()
}
