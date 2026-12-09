package syncserver

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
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

func (e *activityEnv) registerExtra(name string) *v1.RegisterDeviceResponse {
	e.t.Helper()
	owner, err := e.svc.CreateAccount(e.ctx, "extra-"+name)
	if err != nil {
		e.t.Fatal(err)
	}
	res, err := e.client.RegisterDevice(e.ctx, authorized(&v1.RegisterDeviceRequest{Name: name}, owner))
	if err != nil {
		e.t.Fatal(err)
	}
	return res.Msg
}

// registerSibling adds a device to the same account as a and b.
func (e *activityEnv) registerSibling(name string) *v1.RegisterDeviceResponse {
	e.t.Helper()
	var account string
	if err := e.db.QueryRow(`SELECT account_id FROM devices WHERE id = ?`, e.a.DeviceId).Scan(&account); err != nil {
		e.t.Fatal(err)
	}
	id, token := newID(), rand.Text()
	hash := sha256.Sum256([]byte(token))
	if _, err := e.db.Exec(`INSERT INTO devices (id, account_id, name, token_hash) VALUES (?, ?, ?, ?)`, id, account, name, hash[:]); err != nil {
		e.t.Fatal(err)
	}
	return &v1.RegisterDeviceResponse{DeviceId: id, Token: token}
}

func (e *activityEnv) activity(caller *v1.RegisterDeviceResponse, req *v1.CompanyActivityRequest) (*v1.CompanyActivityResponse, error) {
	e.t.Helper()
	res, err := e.client.CompanyActivity(e.ctx, authorized(req, caller.Token))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func (e *activityEnv) mustActivity(caller *v1.RegisterDeviceResponse, req *v1.CompanyActivityRequest) *v1.CompanyActivityResponse {
	e.t.Helper()
	res, err := e.activity(caller, req)
	if err != nil {
		e.t.Fatal(err)
	}
	return res
}

func deviceByID(res *v1.CompanyActivityResponse, id string) *v1.DeviceActivity {
	for _, d := range res.Devices {
		if d.DeviceId == id {
			return d
		}
	}
	return nil
}

func spanPairs(d *v1.DeviceActivity) []int64 {
	var out []int64
	for _, s := range d.Spans {
		out = append(out, s.StartUnix, s.EndUnix)
	}
	return out
}

func TestCompanyActivityExcludesCallerAndRevoked(t *testing.T) {
	e := newActivityEnv(t)
	c := e.registerSibling("c")
	h := testHour
	e.push(e.a, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h, h+60))}})
	e.push(e.b, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h+100, h+160))}})
	if _, err := e.client.PushActivity(e.ctx, authorized(&v1.PushActivityRequest{DeviceId: c.DeviceId,
		Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h+200, h+260))}}, c.Token)); err != nil {
		t.Fatal(err)
	}
	req := &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h, EndUnix: h + 3600, ExcludeDeviceId: e.a.DeviceId}
	res := e.mustActivity(e.a, req)
	if len(res.Devices) != 2 || deviceByID(res, e.a.DeviceId) != nil {
		t.Fatalf("devices = %v, want b and c only", res.Devices)
	}
	if d := deviceByID(res, e.b.DeviceId); d == nil || d.DeviceName != "b" {
		t.Fatalf("device b = %v", d)
	}
	if _, err := e.db.Exec(`UPDATE devices SET revoked = 1 WHERE id = ?`, c.DeviceId); err != nil {
		t.Fatal(err)
	}
	res = e.mustActivity(e.a, req)
	if len(res.Devices) != 2 || deviceByID(res, e.a.DeviceId) != nil {
		t.Fatalf("devices after revoke = %v, want b and the retired c", res.Devices)
	}
	if d := deviceByID(res, e.b.DeviceId); d == nil || d.Retired {
		t.Fatalf("device b = %v, want not retired", d)
	}
	// A revoked device's already-uploaded hours stay in the union, flagged.
	if d := deviceByID(res, c.DeviceId); d == nil || !d.Retired || len(d.Spans) != 1 || d.Spans[0].StartUnix != h+200 || d.Spans[0].EndUnix != h+260 {
		t.Fatalf("retired device c = %v, want its span [%d,%d) flagged retired", d, h+200, h+260)
	}
	// A device with no data in the window is still listed, with no spans.
	empty := e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h + 7200, EndUnix: h + 10800, ExcludeDeviceId: e.a.DeviceId})
	if len(empty.Devices) != 2 || len(empty.Devices[0].Spans) != 0 || len(empty.Devices[1].Spans) != 0 {
		t.Fatalf("empty window = %v", empty.Devices)
	}
	// A revoked caller is rejected.
	if _, err := e.activity(c, req); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("revoked caller code = %v", connect.CodeOf(err))
	}
}

func TestCompanyActivityIsolatesAccountsAndCompanies(t *testing.T) {
	e := newActivityEnv(t)
	other := e.registerExtra("stranger")
	h := testHour
	e.push(e.b, &v1.PushActivityRequest{
		Hours:  []*v1.HourActivity{hourOf(1, h, spans("BClouder", h, h+60), spans("bclouder", h+100, h+160), spans("Rumo", h+200, h+260))},
		Inputs: []*v1.HumanInput{{Company: "BClouder", TsUnix: h + 5}, {Company: "bclouder", TsUnix: h + 6}},
	})
	if _, err := e.client.PushActivity(e.ctx, authorized(&v1.PushActivityRequest{DeviceId: other.DeviceId,
		Hours: []*v1.HourActivity{hourOf(1, h, spans("BClouder", h+300, h+360))}}, other.Token)); err != nil {
		t.Fatal(err)
	}
	res := e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "BClouder", StartUnix: h, EndUnix: h + 3600})
	b := deviceByID(res, e.b.DeviceId)
	if len(res.Devices) != 2 || b == nil || deviceByID(res, other.DeviceId) != nil {
		t.Fatalf("devices = %v", res.Devices)
	}
	if got := spanPairs(b); len(got) != 2 || got[0] != h || got[1] != h+60 {
		t.Fatalf("spans = %v, want only the exact-case BClouder span", got)
	}
	if len(b.InputTsUnix) != 1 || b.InputTsUnix[0] != h+5 {
		t.Fatalf("inputs = %v", b.InputTsUnix)
	}
}

func TestCompanyActivityClipsToWindow(t *testing.T) {
	e := newActivityEnv(t)
	h := testHour
	e.push(e.b, &v1.PushActivityRequest{
		Hours: []*v1.HourActivity{
			{HourStartUnix: h, Revision: 1, UntaggedSeconds: 30, Companies: []*v1.CompanySpans{spans("Rumo", h+90, h+130, h+500, h+560, h+10, h+20)}},
			{HourStartUnix: h + 3600, Revision: 1, UntaggedSeconds: 7},
		},
		Inputs: []*v1.HumanInput{{Company: "Rumo", TsUnix: h + 130}, {Company: "Rumo", TsUnix: h + 100}, {Company: "Rumo", TsUnix: h + 99}, {Company: "Rumo", TsUnix: h + 120}},
	})
	res := e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h + 100, EndUnix: h + 120})
	b := deviceByID(res, e.b.DeviceId)
	if b == nil {
		t.Fatal("device b missing")
	}
	if got := spanPairs(b); len(got) != 2 || got[0] != h+100 || got[1] != h+120 {
		t.Fatalf("spans = %v, want [%d %d]", got, h+100, h+120)
	}
	if len(b.InputTsUnix) != 1 || b.InputTsUnix[0] != h+100 {
		t.Fatalf("inputs = %v, want [%d]", b.InputTsUnix, h+100)
	}
	// Spans sort by start; untagged counts hours whose start lies in the window.
	res = e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h, EndUnix: h + 7200})
	b = deviceByID(res, e.b.DeviceId)
	want := []int64{h + 10, h + 20, h + 90, h + 130, h + 500, h + 560}
	got := spanPairs(b)
	if len(got) != len(want) {
		t.Fatalf("spans = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("spans = %v, want %v", got, want)
		}
	}
	if b.UntaggedSeconds != 37 {
		t.Fatalf("untagged = %d, want 37", b.UntaggedSeconds)
	}
	if b := deviceByID(e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h + 1, EndUnix: h + 7200}), e.b.DeviceId); b.UntaggedSeconds != 7 {
		t.Fatalf("untagged excluding first hour = %d, want 7", b.UntaggedSeconds)
	}
	// Spans touching the window only at a boundary are excluded.
	res = e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h + 130, EndUnix: h + 500})
	if b := deviceByID(res, e.b.DeviceId); len(b.Spans) != 0 {
		t.Fatalf("boundary spans = %v", b.Spans)
	}
}

func TestCompanyActivityLateSeconds(t *testing.T) {
	e := newActivityEnv(t)
	h := testHour
	e.now = 1000
	e.push(e.b, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h, h+60), spans("VCNA", h+100, h+700))}})
	e.now = 2000
	e.push(e.b, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h+3600, spans("Rumo", h+3600, h+3700, h+3800, h+3900))}})
	late := func(before, changedAfter int64) int64 {
		res := e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h, EndUnix: h + 7200, LateBeforeUnix: before, LateChangedAfterUnix: changedAfter})
		return deviceByID(res, e.b.DeviceId).LateSeconds
	}
	// Only hours that end at or before the cutoff count.
	if got := late(h+3600, 500); got != 60 {
		t.Fatalf("wholly earlier hour = %d, want 60", got)
	}
	if got := late(h+3600, 1000); got != 0 {
		t.Fatalf("changed_unix equal to the invoice time = %d, want 0", got)
	}
	if got := late(h+3750, 500); got != 60 {
		t.Fatalf("hour straddling the cutoff must be excluded = %d, want 60", got)
	}
	if got := late(h+7200, 500); got != 260 {
		t.Fatalf("both hours wholly before the cutoff = %d, want 260", got)
	}
	if got := late(h+7200, 2000); got != 0 {
		t.Fatalf("changed_unix equal to cutoff = %d, want 0", got)
	}
	if got := late(0, 500); got != 0 {
		t.Fatalf("zero LateBeforeUnix = %d, want 0", got)
	}
}

// The other Mac keeps working after the invoice cutoff in the same UTC hour:
// the boundary hour is re-pushed, but its pre-cutoff time is not late.
func TestCompanyActivityLateIgnoresBoundaryHour(t *testing.T) {
	e := newActivityEnv(t)
	h := testHour
	e.now = 1000
	e.push(e.b, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h, spans("Rumo", h, h+1200))}})
	e.now = 2000 // the invoice is cut 20 minutes into the hour
	e.now = 3000
	e.push(e.b, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(2, h, spans("Rumo", h, h+3000))}})
	res := e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h, EndUnix: h + 3600,
		LateBeforeUnix: h + 1200, LateChangedAfterUnix: 2000})
	if got := deviceByID(res, e.b.DeviceId).LateSeconds; got != 0 {
		t.Fatalf("boundary hour late = %d, want 0", got)
	}
	// A wholly earlier hour that changed after the invoice does count.
	e.now = 3500
	e.push(e.b, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h-3600, spans("Rumo", h-3600, h-3000))}})
	res = e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h - 7200, EndUnix: h + 3600,
		LateBeforeUnix: h + 1200, LateChangedAfterUnix: 2000})
	if got := deviceByID(res, e.b.DeviceId).LateSeconds; got != 600 {
		t.Fatalf("earlier changed hour late = %d, want 600", got)
	}
}

func TestCompanyActivityOtherCompanies(t *testing.T) {
	e := newActivityEnv(t)
	h := testHour
	e.push(e.b, &v1.PushActivityRequest{Hours: []*v1.HourActivity{
		hourOf(1, h, spans("Rumo", h, h+60), spans("Bclouder", h+100, h+700, h+800, h+900), spans("VCNA", h+1000, h+1100)),
		hourOf(1, h+3600, spans("Bclouder", h+3600, h+3700), spans("Outside", h+7100, h+7200)),
	}})
	res := e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h + 50, EndUnix: h + 7000})
	b := deviceByID(res, e.b.DeviceId)
	want := []*v1.CompanySeconds{{Company: "Bclouder", Seconds: 800}, {Company: "VCNA", Seconds: 100}}
	if len(b.OtherCompanies) != len(want) {
		t.Fatalf("other companies = %v, want %v", b.OtherCompanies, want)
	}
	for i, w := range want {
		if b.OtherCompanies[i].Company != w.Company || b.OtherCompanies[i].Seconds != w.Seconds {
			t.Fatalf("other companies = %v, want %v", b.OtherCompanies, want)
		}
	}
	// Clipped to the window and ties broken by name.
	res = e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "VCNA", StartUnix: h + 150, EndUnix: h + 160})
	b = deviceByID(res, e.b.DeviceId)
	if len(b.OtherCompanies) != 1 || b.OtherCompanies[0].Company != "Bclouder" || b.OtherCompanies[0].Seconds != 10 {
		t.Fatalf("clipped other companies = %v", b.OtherCompanies)
	}
}

func TestCompanyActivityOtherCompaniesCapsAtFifty(t *testing.T) {
	e := newActivityEnv(t)
	h := testHour
	var cs []*v1.CompanySpans
	for i := range 60 {
		name := "C" + string(rune('A'+i/26)) + string(rune('a'+i%26))
		cs = append(cs, spans(name, h+int64(i)*10, h+int64(i)*10+int64(i)+1))
	}
	e.push(e.b, &v1.PushActivityRequest{Hours: []*v1.HourActivity{hourOf(1, h, cs...)}})
	res := e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h, EndUnix: h + 3600})
	b := deviceByID(res, e.b.DeviceId)
	if len(b.OtherCompanies) != 50 || b.OtherCompanies[0].Seconds != 60 || b.OtherCompanies[49].Seconds != 11 {
		t.Fatalf("other companies = %d entries, first %v, last %v", len(b.OtherCompanies), b.OtherCompanies[0], b.OtherCompanies[len(b.OtherCompanies)-1])
	}
}

func TestCompanyActivityInputStart(t *testing.T) {
	e := newActivityEnv(t)
	h := testHour
	e.push(e.b, &v1.PushActivityRequest{
		Hours:  []*v1.HourActivity{{HourStartUnix: h - 3600, Revision: 1, UntaggedSeconds: 50, Companies: []*v1.CompanySpans{spans("Rumo", h-100, h-50)}}, {HourStartUnix: h, Revision: 1, UntaggedSeconds: 7, Companies: []*v1.CompanySpans{spans("Rumo", h+10, h+20)}}},
		Inputs: []*v1.HumanInput{{Company: "Rumo", TsUnix: h - 500}, {Company: "Rumo", TsUnix: h + 5}},
	})
	res := e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h, EndUnix: h + 3600, InputStartUnix: h - 3600})
	b := deviceByID(res, e.b.DeviceId)
	if len(b.InputTsUnix) != 2 || b.InputTsUnix[0] != h-500 || b.InputTsUnix[1] != h+5 {
		t.Fatalf("inputs = %v, want the widened input window", b.InputTsUnix)
	}
	// Spans and untagged still use [start, end).
	if got := spanPairs(b); len(got) != 2 || got[0] != h+10 || got[1] != h+20 {
		t.Fatalf("spans = %v", got)
	}
	if b.UntaggedSeconds != 7 {
		t.Fatalf("untagged = %d, want 7", b.UntaggedSeconds)
	}
	res = e.mustActivity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h, EndUnix: h + 3600})
	if b := deviceByID(res, e.b.DeviceId); len(b.InputTsUnix) != 1 || b.InputTsUnix[0] != h+5 {
		t.Fatalf("inputs without input_start = %v", b.InputTsUnix)
	}
	// A 366-day window is allowed with a one-day input lookback.
	day := int64(86400)
	if _, err := e.activity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: 100 + day, EndUnix: 100 + day + 366*day, InputStartUnix: 100}); err != nil {
		t.Fatalf("366 day window with lookback rejected: %v", err)
	}
	for name, in := range map[string]int64{"after start": h + 1, "negative": -5, "lookback too wide": h - 367*day} {
		if _, err := e.activity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: h, EndUnix: h + 3600, InputStartUnix: in}); connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("%s: code = %v", name, connect.CodeOf(err))
		}
	}
}

func TestCompanyActivityValidation(t *testing.T) {
	e := newActivityEnv(t)
	day := int64(86400)
	cases := map[string]*v1.CompanyActivityRequest{
		"empty company": {Company: "", StartUnix: 100, EndUnix: 200},
		"zero start":    {Company: "Rumo", StartUnix: 0, EndUnix: 200},
		"end = start":   {Company: "Rumo", StartUnix: 100, EndUnix: 100},
		"end < start":   {Company: "Rumo", StartUnix: 200, EndUnix: 100},
		"too wide":      {Company: "Rumo", StartUnix: 100, EndUnix: 100 + 366*day + 1},
	}
	for name, req := range cases {
		t.Run(name, func(t *testing.T) {
			if _, err := e.activity(e.a, req); connect.CodeOf(err) != connect.CodeInvalidArgument {
				t.Fatalf("code = %v (%v)", connect.CodeOf(err), err)
			}
		})
	}
	if _, err := e.activity(e.a, &v1.CompanyActivityRequest{Company: "Rumo", StartUnix: 100, EndUnix: 100 + 366*day}); err != nil {
		t.Fatalf("366 day window rejected: %v", err)
	}
	if _, err := e.client.CompanyActivity(e.ctx, authorized(&v1.CompanyActivityRequest{Company: "Rumo", StartUnix: 1, EndUnix: 2}, "0123456789abcdefghijklmnop")); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("unknown token accepted: %v", err)
	}
}
