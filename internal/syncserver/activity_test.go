package syncserver

import (
	"context"
	"database/sql"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/rian/antitimely/internal/syncapi/v1"
	"github.com/rian/antitimely/internal/syncapi/v1/syncv1connect"
)

const testHour = int64(1_700_002_800) // divisible by 3600

type activityEnv struct {
	t      *testing.T
	ctx    context.Context
	db     *sql.DB
	svc    *Service
	client syncv1connect.SyncServiceClient
	a, b   *v1.RegisterDeviceResponse
	now    int64
}

func newActivityEnv(t *testing.T) *activityEnv {
	t.Helper()
	ctx := context.Background()
	db, err := Open(ctx, filepath.Join(t.TempDir(), "sync.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := New(db)
	env := &activityEnv{t: t, ctx: ctx, db: db, svc: svc, now: 5000}
	svc.clock = func() time.Time { return time.Unix(env.now, 0) }
	host := httptest.NewServer(svc.Handler())
	t.Cleanup(host.Close)
	env.client = syncv1connect.NewSyncServiceClient(host.Client(), host.URL)
	owner, err := svc.CreateAccount(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	reg := func(name string) *v1.RegisterDeviceResponse {
		res, err := env.client.RegisterDevice(ctx, authorized(&v1.RegisterDeviceRequest{Name: name}, owner))
		if err != nil {
			t.Fatal(err)
		}
		return res.Msg
	}
	env.a, env.b = reg("a"), reg("b")
	return env
}

func (e *activityEnv) push(device *v1.RegisterDeviceResponse, req *v1.PushActivityRequest) error {
	e.t.Helper()
	req.DeviceId = device.DeviceId
	_, err := e.client.PushActivity(e.ctx, authorized(req, device.Token))
	return err
}

func hourOf(rev, hour int64, companies ...*v1.CompanySpans) *v1.HourActivity {
	return &v1.HourActivity{HourStartUnix: hour, Revision: rev, Companies: companies}
}

func spans(company string, pairs ...int64) *v1.CompanySpans {
	out := &v1.CompanySpans{Company: company}
	for i := 0; i < len(pairs); i += 2 {
		out.Spans = append(out.Spans, &v1.Span{StartUnix: pairs[i], EndUnix: pairs[i+1]})
	}
	return out
}

type spanRow struct {
	company    string
	start, end int64
}

func (e *activityEnv) spanRows(device *v1.RegisterDeviceResponse) []spanRow {
	e.t.Helper()
	rows, err := e.db.QueryContext(e.ctx, `SELECT company, start_unix, end_unix FROM activity_spans WHERE device_id = ? ORDER BY company, start_unix`, device.DeviceId)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []spanRow
	for rows.Next() {
		var r spanRow
		if err := rows.Scan(&r.company, &r.start, &r.end); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (e *activityEnv) hourRow(device *v1.RegisterDeviceResponse, hour int64) (revision, untagged, changed int64) {
	e.t.Helper()
	err := e.db.QueryRowContext(e.ctx, `SELECT revision, untagged_seconds, changed_unix FROM activity_hours WHERE device_id = ? AND hour_start = ?`,
		device.DeviceId, hour).Scan(&revision, &untagged, &changed)
	if err != nil {
		e.t.Fatal(err)
	}
	return
}

func sameSpans(got, want []spanRow) bool {
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

func TestPushActivityReplacesHour(t *testing.T) {
	e := newActivityEnv(t)
	h := testHour
	if err := e.push(e.a, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h, h+60, h+120, h+180))}}); err != nil {
		t.Fatal(err)
	}
	if rev, _, changed := e.hourRow(e.a, h); rev != 1 || changed != 5000 {
		t.Fatalf("after first push revision=%d changed=%d", rev, changed)
	}
	e.now = 6000
	if err := e.push(e.a, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(2, h, spans("VCNA", h+600, h+900))}}); err != nil {
		t.Fatal(err)
	}
	if got, want := e.spanRows(e.a), []spanRow{{"VCNA", h + 600, h + 900}}; !sameSpans(got, want) {
		t.Fatalf("spans = %v, want %v", got, want)
	}
	if rev, _, changed := e.hourRow(e.a, h); rev != 2 || changed != 6000 {
		t.Fatalf("after replace revision=%d changed=%d", rev, changed)
	}
	e.now = 7000
	if err := e.push(e.a, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(3, h, spans("VCNA", h+600, h+900))}}); err != nil {
		t.Fatal(err)
	}
	if rev, _, changed := e.hourRow(e.a, h); rev != 3 || changed != 6000 {
		t.Fatalf("identical content moved changed_unix: revision=%d changed=%d", rev, changed)
	}
	if got, want := e.spanRows(e.a), []spanRow{{"VCNA", h + 600, h + 900}}; !sameSpans(got, want) {
		t.Fatalf("spans = %v, want %v", got, want)
	}
}

func TestPushActivityIgnoresOlderRevision(t *testing.T) {
	e := newActivityEnv(t)
	h := testHour
	e.push(e.a, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(5, h, spans("Rumo", h, h+60))}})
	e.now = 9000
	for _, rev := range []int64{3, 5} {
		if err := e.push(e.a, &v1.PushActivityRequest{Hours: []*v1.HourActivity{{HourStartUnix: h, Revision: rev, UntaggedSeconds: 99, Companies: []*v1.CompanySpans{spans("VCNA", h+10, h+20)}}}}); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := e.spanRows(e.a), []spanRow{{"Rumo", h, h + 60}}; !sameSpans(got, want) {
		t.Fatalf("spans = %v, want %v", got, want)
	}
	if rev, untagged, changed := e.hourRow(e.a, h); rev != 5 || untagged != 0 || changed != 5000 {
		t.Fatalf("row changed: revision=%d untagged=%d changed=%d", rev, untagged, changed)
	}
}

func TestPushActivityEmptyHourClears(t *testing.T) {
	e := newActivityEnv(t)
	h := testHour
	e.push(e.a, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h, h+60))}})
	e.now = 8000
	if err := e.push(e.a, &v1.PushActivityRequest{Hours: []*v1.HourActivity{{HourStartUnix: h, Revision: 2, UntaggedSeconds: 30}}}); err != nil {
		t.Fatal(err)
	}
	if got := e.spanRows(e.a); len(got) != 0 {
		t.Fatalf("spans not cleared: %v", got)
	}
	if rev, untagged, changed := e.hourRow(e.a, h); rev != 2 || untagged != 30 || changed != 8000 {
		t.Fatalf("revision=%d untagged=%d changed=%d", rev, untagged, changed)
	}
}

func TestPushActivityKeepsDevicesSeparate(t *testing.T) {
	e := newActivityEnv(t)
	h := testHour
	e.push(e.a, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h, h+60))}})
	e.push(e.b, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h, h+90))}})
	if got, want := e.spanRows(e.a), []spanRow{{"Rumo", h, h + 60}}; !sameSpans(got, want) {
		t.Fatalf("a spans = %v", got)
	}
	if got, want := e.spanRows(e.b), []spanRow{{"Rumo", h, h + 90}}; !sameSpans(got, want) {
		t.Fatalf("b spans = %v", got)
	}
	var last int64
	if err := e.db.QueryRow(`SELECT last_push_unix FROM device_sync WHERE device_id = ?`, e.a.DeviceId).Scan(&last); err != nil || last != 5000 {
		t.Fatalf("last_push_unix = %d (%v)", last, err)
	}
}

func TestPushActivityValidation(t *testing.T) {
	e := newActivityEnv(t)
	h := testHour
	longName := strings.Repeat("c", 257)
	manyHours := make([]*v1.HourActivity, 201)
	for i := range manyHours {
		manyHours[i] = hourOf(1, h+int64(i)*3600)
	}
	manyInputs := make([]*v1.HumanInput, 2001)
	for i := range manyInputs {
		manyInputs[i] = &v1.HumanInput{Company: "Rumo", TsUnix: h + int64(i)}
	}
	cases := map[string]*v1.PushActivityRequest{
		"hour not aligned":       {Hours: []*v1.HourActivity{hourOf(1, h+1, spans("Rumo", h+1, h+2))}},
		"span before hour":       {Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h-1, h+5))}},
		"span after hour":        {Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h+3590, h+3601))}},
		"start equals end":       {Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h+5, h+5))}},
		"start after end":        {Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h+9, h+5))}},
		"empty company":          {Hours: []*v1.HourActivity{hourOf(1, h, spans("", h, h+5))}},
		"company too long":       {Hours: []*v1.HourActivity{hourOf(1, h, spans(longName, h, h+5))}},
		"too many hours":         {Hours: manyHours},
		"too many inputs":        {Inputs: manyInputs},
		"input empty company":    {Inputs: []*v1.HumanInput{{Company: "", TsUnix: h}}},
		"input company too long": {Inputs: []*v1.HumanInput{{Company: longName, TsUnix: h}}},
		"input bad timestamp":    {Inputs: []*v1.HumanInput{{Company: "Rumo", TsUnix: 0}}},
		"input timestamp huge":   {Inputs: []*v1.HumanInput{{Company: "Rumo", TsUnix: 253402300799}}},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			if err := e.push(e.a, req); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("code = %v (%v)", connect.CodeOf(err), err)
			}
		})
	}
	// An invalid hour anywhere in the request rejects the whole request.
	err := e.push(e.a, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h, h+5)), hourOf(1, h+3600+1)}})
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("code = %v (%v)", connect.CodeOf(err), err)
	}
	if got := e.spanRows(e.a); len(got) != 0 {
		t.Fatalf("rejected request stored spans: %v", got)
	}
	// Device token used for another device ID.
	req := &v1.PushActivityRequest{DeviceId: e.b.DeviceId}
	if _, err := e.client.PushActivity(e.ctx, authorized(req, e.a.Token)); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("mismatched device accepted: %v", err)
	}
	// Account tokens are not device tokens.
	if _, err := e.client.PushActivity(e.ctx, authorized(&v1.PushActivityRequest{DeviceId: e.a.DeviceId}, "0123456789abcdefghijklmnop")); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unknown token accepted: %v", err)
	}
	// Boundary values are accepted.
	ok := &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h, spans(strings.Repeat("c", 256), h, h+3600))}}
	if err := e.push(e.a, ok); err != nil {
		t.Fatalf("boundary request rejected: %v", err)
	}
}

func TestPushActivityRevokedDevice(t *testing.T) {
	e := newActivityEnv(t)
	if _, err := e.db.Exec(`UPDATE devices SET revoked = 1 WHERE id = ?`, e.a.DeviceId); err != nil {
		t.Fatal(err)
	}
	if err := e.push(e.a, &v1.PushActivityRequest{}); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("revoked device accepted: %v", err)
	}
}

func TestPushActivityIdempotentInputs(t *testing.T) {
	e := newActivityEnv(t)
	req := &v1.PushActivityRequest{Inputs: []*v1.HumanInput{{Company: "Rumo", TsUnix: 1234}, {Company: "Rumo", TsUnix: 1234}}}
	for range 2 {
		if err := e.push(e.a, req); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM activity_inputs WHERE device_id = ? AND company = 'Rumo' AND ts = 1234`, e.a.DeviceId).Scan(&n); err != nil || n != 1 {
		t.Fatalf("stored %d inputs (%v)", n, err)
	}
}
