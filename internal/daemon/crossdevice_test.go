package daemon

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/rian/antitimely/internal/activity"
	"github.com/rian/antitimely/internal/osbridge"
	"github.com/rian/antitimely/internal/rpcapi"
	"github.com/rian/antitimely/internal/store"
	"github.com/rian/antitimely/internal/syncclient"
)

// fakePeer stands in for the sync worker.
type fakePeer struct {
	mu        sync.Mutex
	statuses  []syncclient.DeviceStatus
	syncErr   error
	syncDelay time.Duration
	acts      []syncclient.DeviceActivity
	actErr    error

	syncCalls    int
	gotWait      time.Duration
	gotCompany   string
	gotFrom      int64
	gotTo        int64
	gotInputFrom int64
	gotLate      syncclient.LateQuery
	actCalls     int
	syncDeadline time.Time
	// onSync runs inside RequestSync, to change the world while the daemon waits.
	onSync func()
}

func (f *fakePeer) Status(context.Context) (syncclient.Status, error) {
	return syncclient.Status{}, nil
}

func (f *fakePeer) RequestSync(ctx context.Context, wait time.Duration) ([]syncclient.DeviceStatus, error) {
	f.mu.Lock()
	f.syncCalls++
	f.gotWait = wait
	f.syncDeadline, _ = ctx.Deadline()
	f.mu.Unlock()
	if f.onSync != nil {
		f.onSync()
	}
	if f.syncDelay > 0 {
		select {
		case <-time.After(f.syncDelay):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return f.statuses, f.syncErr
}

func (f *fakePeer) Activity(_ context.Context, company string, from, to, inputFrom int64, late syncclient.LateQuery) ([]syncclient.DeviceActivity, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.actCalls++
	f.gotCompany, f.gotFrom, f.gotTo, f.gotInputFrom, f.gotLate = company, from, to, inputFrom, late
	return f.acts, f.actErr
}

// t0 is aligned to the 5 s grid. 2023-11-14 22:13:20 UTC = 23:13:20 in Madrid.
const t0 = int64(1700000000)

var madrid = mustLoc("Europe/Madrid")

func mustLoc(name string) *time.Location {
	l, err := time.LoadLocation(name)
	if err != nil {
		panic(err)
	}
	return l
}

type crossFixture struct {
	svc    *AntitimelyService
	db     *sql.DB
	outDir string
	// projects by name
	proj map[string]int64
	obs  map[string]int64
}

// newCrossFixture builds a real SQLite daemon service with company BClouder
// (hourly, 50.00 CAD/h) holding projects P1, P2 and a paused one, plus
// company Other.
func newCrossFixture(t *testing.T, peer syncclient.Peer) *crossFixture {
	t.Helper()
	db, err := sql.Open("sqlite", "file::memory:?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	schema, err := os.ReadFile("../../schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(string(schema)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	svc := &AntitimelyService{
		DB: db, Q: store.New(db), Cache: NewCache(), Bridge: &osbridge.FakeBridge{},
		TickIntervalSeconds: 5, BillingLoc: madrid,
	}
	if peer != nil {
		svc.Peer = peer
	}
	f := &crossFixture{svc: svc, db: db, proj: map[string]int64{}, obs: map[string]int64{}}
	exec := func(q string, args ...any) int64 {
		res, err := db.Exec(q, args...)
		if err != nil {
			t.Fatal(err)
		}
		id, _ := res.LastInsertId()
		return id
	}
	bc := exec(`INSERT INTO companies (name, created_at, billing_mode, currency, rate_cents, billed_from) VALUES ('BClouder', 1, 'hourly', 'CAD', 5000, 'br')`)
	other := exec(`INSERT INTO companies (name, created_at) VALUES ('Other', 1)`)
	for name, spec := range map[string]struct {
		company int64
		paused  int
	}{"P1": {bc, 0}, "P2": {bc, 0}, "Paused": {bc, 1}, "OtherP": {other, 0}} {
		f.proj[name] = exec(`INSERT INTO projects (name, company_id, paused, created_at) VALUES (?, ?, ?, 1)`, name, spec.company, spec.paused)
		f.obs[name] = exec(`INSERT INTO observations (source, binary_name, window_title, first_seen) VALUES ('agent', ?, '', 1)`, name)
	}
	f.outDir = t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "config.yaml")
	body := strings.Replace(senderYAMLForRPCHourly, "%s", filepath.ToSlash(f.outDir), 1)
	if err := os.WriteFile(cfgPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ANTITIMELY_CONFIG", cfgPath)
	return f
}

// run adds ticks at start, start+5, ... for n ticks to project.
func (f *crossFixture) run(t *testing.T, project string, start int64, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if _, err := f.db.Exec(`INSERT INTO ticks (ts, observation_id, project_id) VALUES (?, ?, ?)`,
			start+int64(i)*5, f.obs[project], f.proj[project]); err != nil {
			t.Fatal(err)
		}
	}
}

func (f *crossFixture) count(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var n int64
	if err := f.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f *crossFixture) generate(t *testing.T, args rpcapi.InvoiceGenerateArgs) (rpcapi.InvoiceGenerateReply, error) {
	t.Helper()
	args.CompanyName = "BClouder"
	args.NoCredit, args.NoAutoDiscount = true, true
	var reply rpcapi.InvoiceGenerateReply
	err := f.svc.InvoiceGenerate(args, &reply)
	return reply, err
}

// seedSingleDeviceHistory writes the Review Focus 4 fixture and returns the
// window. Billed ticks (offsets from t0), hand-counted:
//
//	P1 0..45 (10) and P2 25..70 (10) overlap at 25..45     -> 0..70 = 15
//	P1 200, 205 and 300                                    -> 3
//	P1 960..990 (7 ticks, the window ends mid-tick at 992) -> 7
//	paused project 100..120, other company 400, tick 995 (>= to), tick -5 (< from) are not billed.
//
// Total 25.
func seedSingleDeviceHistory(t *testing.T, f *crossFixture) (from, to int64) {
	t.Helper()
	f.run(t, "P1", t0, 10)
	f.run(t, "P2", t0+25, 10)
	f.run(t, "P1", t0+200, 2)
	f.run(t, "P1", t0+300, 1)
	f.run(t, "P1", t0+960, 7)
	f.run(t, "Paused", t0+100, 5)
	f.run(t, "OtherP", t0+400, 3)
	f.run(t, "P1", t0+995, 1)
	f.run(t, "P1", t0-5, 1)
	return t0, t0 + 992
}

func TestInvoiceSingleDeviceUnchanged(t *testing.T) {
	cases := []struct {
		name string
		peer func() syncclient.Peer
	}{
		{"no peer", func() syncclient.Peer { return nil }},
		{"peer with no devices", func() syncclient.Peer {
			return &fakePeer{}
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCrossFixture(t, tc.peer())
			from, to := seedSingleDeviceHistory(t, f)

			old, err := f.svc.Q.CountTicksForCompanyInRange(context.Background(), store.CountTicksForCompanyInRangeParams{
				CompanyID: sql.NullInt64{Int64: 1, Valid: true}, Ts: from, Ts_2: to,
			})
			if err != nil {
				t.Fatal(err)
			}
			if old != 25 {
				t.Fatalf("fixture drifted: old COUNT(DISTINCT ts) = %d, want 25", old)
			}
			reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: from, ToUnix: to})
			if err != nil {
				t.Fatal(err)
			}
			if reply.Ticks != 25 {
				t.Errorf("Ticks = %d, want 25 (old COUNT(DISTINCT ts))", reply.Ticks)
			}
			if len(reply.Devices) != 0 || reply.StaleOverridden {
				t.Errorf("devices = %+v stale = %v, want none", reply.Devices, reply.StaleOverridden)
			}
		})
	}
}

// Local ticks 0..45 (10 ticks, span [0,50)) and 100..115 (4 ticks, [100,120)).
// The other device is phase-shifted by 2 s:
//
//	[42,62)    overlaps the local tail      union [0,62)    = 62 s -> round(12.4) = 12 ticks
//	[112,132)  overlaps the second run      union [100,132) = 32 s -> round(6.4)  = 6
//	[200,203)  remote only, 3 s             -> max(1, round(0.6)) = 1
//	[300,310)  remote only, 10 s            -> 2
//	[990,1010) crosses the window end 1000  clipped [990,1000) -> 2
//	[-100,-90) before the window            dropped
//
// Ticks = 12+6+1+2+2 = 23. The device's own seconds in the window are
// 20+20+3+10+10 = 63. Local alone would be 14.
func TestInvoiceUnionsOtherDevice(t *testing.T) {
	peer := &fakePeer{
		statuses: []syncclient.DeviceStatus{{DeviceID: "d1", Name: "Davi Mac", Connected: true, Acked: true, LastPushUnix: t0 + 900}},
		acts: []syncclient.DeviceActivity{{
			DeviceID: "d1", Name: "Davi Mac",
			Spans: []activity.Span{
				{Start: t0 - 100, End: t0 - 90},
				{Start: t0 + 42, End: t0 + 62},
				{Start: t0 + 112, End: t0 + 132},
				{Start: t0 + 200, End: t0 + 203},
				{Start: t0 + 300, End: t0 + 310},
				{Start: t0 + 990, End: t0 + 1010},
			},
			UntaggedSeconds: 40, LateSeconds: 7,
		}},
	}
	f := newCrossFixture(t, peer)
	f.run(t, "P1", t0, 10)
	f.run(t, "P1", t0+100, 4)

	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 1000})
	if err != nil {
		t.Fatal(err)
	}
	if reply.Ticks != 23 {
		t.Errorf("Ticks = %d, want 23", reply.Ticks)
	}
	if len(reply.Devices) != 1 {
		t.Fatalf("devices = %+v", reply.Devices)
	}
	d := reply.Devices[0]
	want := rpcapi.DeviceHours{Name: "Davi Mac", Seconds: 63, UntaggedSeconds: 40, LateSeconds: 7}
	if d != want {
		t.Errorf("device = %+v, want %+v", d, want)
	}
	if reply.StaleOverridden {
		t.Error("StaleOverridden set for a fully synced device")
	}
	if peer.gotCompany != "BClouder" || peer.gotTo != t0+1000 || peer.gotFrom != t0 || peer.gotInputFrom != t0-overnightInputLookbackSec {
		t.Errorf("Activity asked for %q [%d,%d) inputs from %d, want BClouder [%d,%d) inputs from %d", peer.gotCompany, peer.gotFrom, peer.gotTo, peer.gotInputFrom, t0, t0+1000, t0-overnightInputLookbackSec)
	}
	if peer.gotWait != syncWait {
		t.Errorf("RequestSync wait = %v, want %v", peer.gotWait, syncWait)
	}
}

func TestInvoiceLateQueryOnlyAfterEarlierInvoice(t *testing.T) {
	peer := &fakePeer{statuses: []syncclient.DeviceStatus{{DeviceID: "d1", Name: "Davi Mac", Connected: true, Acked: true}}}
	f := newCrossFixture(t, peer)
	f.run(t, "P1", t0, 10)
	f.run(t, "P1", t0+1000, 10)

	if _, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 500}); err != nil {
		t.Fatal(err)
	}
	if peer.gotLate != (syncclient.LateQuery{}) {
		t.Errorf("first invoice: late query = %+v, want zero", peer.gotLate)
	}
	created := f.count(t, `SELECT created_at FROM invoices WHERE kind <> 'advance'`)
	// An advance must not become the reference invoice.
	if _, err := f.db.Exec(`INSERT INTO invoices (company_id, sent_at, created_at, kind, total_cents, currency) VALUES (1, ?, ?, 'advance', 100, 'CAD')`, t0+2000, created+99999); err != nil {
		t.Fatal(err)
	}
	if _, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0 + 500, ToUnix: t0 + 1500}); err != nil {
		t.Fatal(err)
	}
	if want := (syncclient.LateQuery{BeforeUnix: t0 + 500, ChangedAfterUnix: created}); peer.gotLate != want {
		t.Errorf("second invoice: late query = %+v, want %+v", peer.gotLate, want)
	}
}

func staleFixture(t *testing.T, peer *fakePeer) *crossFixture {
	t.Helper()
	f := newCrossFixture(t, peer)
	f.run(t, "P1", t0, 10) // [0,50) = 10 ticks
	return f
}

func TestInvoiceRefusesStaleDevice(t *testing.T) {
	peer := &fakePeer{statuses: []syncclient.DeviceStatus{
		{DeviceID: "d1", Name: "Davi Mac", Connected: false, Acked: false, LastPushUnix: t0},
		{DeviceID: "d2", Name: "Old Laptop", Connected: false, Acked: false},
		{DeviceID: "d3", Name: "Fine Mac", Connected: true, Acked: true},
	}}
	f := staleFixture(t, peer)
	_, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100})
	if err == nil {
		t.Fatal("expected a refusal")
	}
	msg := err.Error()
	for _, want := range []string{
		"Davi Mac", "2023-11-14T23:13:20+01:00", // last sync, rendered in the billing zone
		"Old Laptop", "never",
		"--allow-stale-device",
	} {
		if !strings.Contains(msg, want) {
			t.Errorf("error %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "Fine Mac") {
		t.Errorf("error names an up-to-date device: %q", msg)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM invoices`); n != 0 {
		t.Errorf("%d invoice rows written on refusal", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM sender_state`); n != 0 {
		t.Errorf("an invoice number was consumed on refusal")
	}
	if entries, _ := os.ReadDir(f.outDir); len(entries) != 0 {
		t.Errorf("output dir not empty after refusal: %v", entries)
	}
}

func TestInvoiceAllowStaleDevice(t *testing.T) {
	peer := &fakePeer{
		statuses: []syncclient.DeviceStatus{
			{DeviceID: "d1", Name: "Davi Mac", Connected: false, Acked: false, LastPushUnix: t0},
			{DeviceID: "d3", Name: "Fine Mac", Connected: true, Acked: true},
		},
		// What the stale device managed to upload still counts: [100,110) = 2 ticks.
		acts: []syncclient.DeviceActivity{{DeviceID: "d1", Name: "Davi Mac", Spans: []activity.Span{{Start: t0 + 100, End: t0 + 110}}}},
	}
	f := staleFixture(t, peer)
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 200, AllowStaleDevice: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reply.StaleOverridden {
		t.Error("StaleOverridden = false")
	}
	if reply.Ticks != 12 {
		t.Errorf("Ticks = %d, want 12 (10 local + 2 from the stale device's earlier upload)", reply.Ticks)
	}
	var stale []string
	for _, d := range reply.Devices {
		if d.Stale {
			stale = append(stale, d.Name)
		}
	}
	if len(stale) != 1 || stale[0] != "Davi Mac" {
		t.Errorf("stale devices = %v, want [Davi Mac]", stale)
	}
	if f.count(t, `SELECT COUNT(*) FROM invoices`) != 1 {
		t.Error("override did not write the invoice")
	}
}

func TestInvoiceRefusesWhenServerUnreachable(t *testing.T) {
	peer := &fakePeer{syncErr: context.DeadlineExceeded}
	f := staleFixture(t, peer)
	_, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100})
	if err == nil {
		t.Fatal("expected a refusal")
	}
	for _, want := range []string{"unreachable", "--allow-stale-device"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if f.count(t, `SELECT COUNT(*) FROM invoices`) != 0 || f.count(t, `SELECT COUNT(*) FROM sender_state`) != 0 {
		t.Error("refusal left an invoice row or consumed a number")
	}

	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100, AllowStaleDevice: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reply.StaleOverridden || reply.Ticks != 10 {
		t.Errorf("override: StaleOverridden=%v Ticks=%d, want true/10 (local time only)", reply.StaleOverridden, reply.Ticks)
	}
	if peer.actCalls != 0 {
		t.Errorf("Activity queried %d times although the server was unreachable", peer.actCalls)
	}
}

// A remote input at 23:40 Madrid on 14 Nov 2023 moves that night's cut.
// Ticks (Madrid): 23:30, 23:50, 00:10, 00:30, 06:00.
//
//	Madrid, with the input:    cut 23:40, window [23:40, 07:00)  -> 23:50, 00:10, 00:30, 06:00 = 4
//	Madrid, without any input: cut = midnight                    -> 00:10, 00:30, 06:00 = 3
//	Toronto (UTC-5, Madrid-6h) sees the input at 17:40, before the 18:00
//	evening mark, so the cut is Toronto midnight (= 06:00 Madrid) -> 1 tick.
func TestOvernightUsesRemoteInputs(t *testing.T) {
	at := func(d, h, m int) int64 { return time.Date(2023, 11, d, h, m, 0, 0, madrid).Unix() }
	ticks := []int64{at(14, 23, 30), at(14, 23, 50), at(15, 0, 10), at(15, 0, 30), at(15, 6, 0)}
	remote := []int64{at(14, 23, 40)}
	from, to := at(14, 12, 0), at(15, 12, 0)

	f := newCrossFixture(t, nil)
	ctx := context.Background()
	got := func(loc *time.Location, inputs []int64) int64 {
		f.svc.BillingLoc = loc
		n, err := f.svc.unattendedOvernightTicks(ctx, 1, from, to, ticks, inputs)
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if n := got(madrid, remote); n != 4 {
		t.Errorf("Madrid with remote input: %d, want 4", n)
	}
	if n := got(madrid, nil); n != 3 {
		t.Errorf("Madrid without inputs: %d, want 3", n)
	}
	if n := got(mustLoc("America/Toronto"), remote); n != 1 {
		t.Errorf("Toronto with the same input: %d, want 1 (zone applied)", n)
	}

	// Local company-matched inputs and remote ones merge: a local 23:55 input
	// with the remote 23:40 one leaves 23:55 as the last input -> cut 23:55.
	f.svc.BillingLoc = madrid
	if _, err := f.db.Exec(`INSERT INTO human_inputs (ts, session_id, cwd) VALUES (?, 's', '/w/bc')`, at(14, 23, 55)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`INSERT INTO rules (project_id, priority, match_cwd_prefix, created_at) VALUES (?, 100, '/w/bc', 1)`, f.proj["P1"]); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.ReloadCache(); err != nil {
		t.Fatal(err)
	}
	if n := got(madrid, remote); n != 3 {
		t.Errorf("merged inputs (cut 23:55): %d, want 3 (00:10, 00:30, 06:00)", n)
	}
}

// The same night end to end: the other device's input reaches the discount.
func TestInvoiceOvernightDiscountUsesRemoteInputs(t *testing.T) {
	at := func(d, h, m int) int64 { return time.Date(2023, 11, d, h, m, 0, 0, madrid).Unix() }
	peer := &fakePeer{
		statuses: []syncclient.DeviceStatus{{DeviceID: "d1", Name: "Davi Mac", Connected: true, Acked: true}},
		acts:     []syncclient.DeviceActivity{{DeviceID: "d1", Name: "Davi Mac", Inputs: []int64{at(14, 23, 40)}}},
	}
	f := newCrossFixture(t, peer)
	for _, ts := range []int64{at(14, 23, 30), at(14, 23, 50), at(15, 0, 10), at(15, 0, 30), at(15, 6, 0)} {
		f.run(t, "P1", ts, 1)
	}
	var reply rpcapi.InvoiceGenerateReply
	err := f.svc.InvoiceGenerate(rpcapi.InvoiceGenerateArgs{
		CompanyName: "BClouder", NoCredit: true,
		FromUnix: at(14, 12, 0), ToUnix: at(15, 12, 0),
	}, &reply)
	if err != nil {
		t.Fatal(err)
	}
	if reply.AutoDiscountSeconds != 20 { // 4 ticks x 5 s
		t.Errorf("AutoDiscountSeconds = %d, want 20 (cut at the remote 23:40 input)", reply.AutoDiscountSeconds)
	}
}

// RequestSync may wait far longer than the 10 s handler deadline. The wait runs
// on its own context and the writes that follow get a fresh one.
func TestGenerateSyncWaitDoesNotUseHandlerDeadline(t *testing.T) {
	oldDeadline, oldWait := rpcHandlerDeadline, syncWait
	t.Cleanup(func() { rpcHandlerDeadline, syncWait = oldDeadline, oldWait })
	rpcHandlerDeadline, syncWait = 300*time.Millisecond, 2*time.Second

	peer := &fakePeer{
		syncDelay: 800 * time.Millisecond, // 12 s against a 10 s deadline, scaled 1:15
		statuses:  []syncclient.DeviceStatus{{DeviceID: "d1", Name: "Davi Mac", Connected: true, Acked: true}},
	}
	f := staleFixture(t, peer)
	start := time.Now()
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100})
	if err != nil {
		t.Fatalf("generate failed after %v: %v", time.Since(start), err)
	}
	if time.Since(start) < 800*time.Millisecond {
		t.Fatal("the fake peer was never waited on")
	}
	if reply.Ticks != 10 || reply.InvoiceID == 0 {
		t.Errorf("Ticks=%d InvoiceID=%d, want 10 and a stored invoice", reply.Ticks, reply.InvoiceID)
	}
	if peer.gotWait != 2*time.Second {
		t.Errorf("RequestSync wait = %v, want the syncWait variable", peer.gotWait)
	}
	if left := time.Until(peer.syncDeadline); left < 5*time.Second {
		t.Errorf("RequestSync ran under a %v budget, want the 60 s gather budget", left)
	}
}

// The sync worker labels uploaded inputs with the company name; it must use
// the same rule and parent-folder matching as the local overnight filter.
func TestCompanyForInput(t *testing.T) {
	f := newCrossFixture(t, nil)
	for _, prefix := range []string{"/w/bc/daas", "/w/bc/rumo"} {
		if _, err := f.db.Exec(`INSERT INTO rules (project_id, priority, match_cwd_prefix, created_at) VALUES (?, 100, ?, 1)`, f.proj["P1"], prefix); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.db.Exec(`INSERT INTO rules (project_id, priority, match_cwd_prefix, created_at) VALUES (?, 100, '/w/other', 1)`, f.proj["OtherP"]); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.ReloadCache(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ cwd, want string }{
		{"/w/bc/daas/api", "BClouder"}, // a rule
		{"/w/other/x", "Other"},        // a rule of another company
		{"/w/bc", "BClouder"},          // parent folder holding only BClouder's folders
		{"/w", ""},                     // parent folder shared by two companies
		{"/elsewhere", ""},             // nothing matches
	} {
		if got := f.svc.companyForInput(c.cwd, "s"); got != c.want {
			t.Errorf("companyForInput(%q) = %q, want %q", c.cwd, got, c.want)
		}
	}
}

// Ticks at or past the window end belong to the next invoice. Local ticks at
// 985 and 990 with a window ending at 992, and a remote span [982,1010)
// clipped to [982,992): the union [982,995) rounds to 3 grid ticks (982, 987,
// 992), and the one at 992 must not be billed here. Correct count: 2.
func TestInvoiceDropsGridTicksPastTheWindowEnd(t *testing.T) {
	peer := &fakePeer{
		statuses: []syncclient.DeviceStatus{{DeviceID: "d1", Name: "Davi Mac", Connected: true, Acked: true}},
		acts:     []syncclient.DeviceActivity{{DeviceID: "d1", Name: "Davi Mac", Spans: []activity.Span{{Start: t0 + 982, End: t0 + 1010}}}},
	}
	f := newCrossFixture(t, peer)
	f.run(t, "P1", t0+985, 2)
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 992})
	if err != nil {
		t.Fatal(err)
	}
	if reply.Ticks != 2 {
		t.Errorf("Ticks = %d, want 2 (the grid tick at 992 is outside [from, to))", reply.Ticks)
	}
}

// A device that is connected but did not acknowledge in time is stale:
// Connected says nothing about whether its latest hours arrived.
func TestInvoiceRefusesConnectedDeviceThatDidNotAck(t *testing.T) {
	peer := &fakePeer{statuses: []syncclient.DeviceStatus{
		{DeviceID: "d1", Name: "Slow Mac", Connected: true, Acked: false, LastPushUnix: t0},
	}}
	f := staleFixture(t, peer)
	_, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100})
	if err == nil || !strings.Contains(err.Error(), "Slow Mac") || !strings.Contains(err.Error(), "--allow-stale-device") {
		t.Fatalf("error = %v, want a refusal naming Slow Mac", err)
	}
	if f.count(t, `SELECT COUNT(*) FROM invoices`) != 0 {
		t.Error("refusal wrote an invoice")
	}
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100, AllowStaleDevice: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reply.StaleOverridden || len(reply.Devices) != 1 || !reply.Devices[0].Stale || reply.Devices[0].Name != "Slow Mac" {
		t.Errorf("override: StaleOverridden=%v devices=%+v, want Slow Mac flagged stale", reply.StaleOverridden, reply.Devices)
	}
}

// RequestSync succeeded but the activity query failed: the other devices'
// hours are unknown, so this is refused too, and the override keeps the
// devices RequestSync reported, all stale.
func TestInvoiceRefusesWhenActivityQueryFails(t *testing.T) {
	peer := &fakePeer{
		statuses: []syncclient.DeviceStatus{{DeviceID: "d1", Name: "Davi Mac", Connected: true, Acked: true}},
		actErr:   context.DeadlineExceeded,
	}
	f := staleFixture(t, peer)
	_, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100})
	if err == nil {
		t.Fatal("expected a refusal")
	}
	for _, want := range []string{"unreachable", "context deadline exceeded", "Davi Mac", "--allow-stale-device"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if f.count(t, `SELECT COUNT(*) FROM invoices`) != 0 || f.count(t, `SELECT COUNT(*) FROM sender_state`) != 0 {
		t.Error("refusal left an invoice row or consumed a number")
	}
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100, AllowStaleDevice: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reply.StaleOverridden || reply.Ticks != 10 {
		t.Errorf("override: StaleOverridden=%v Ticks=%d, want true/10 (local ticks only)", reply.StaleOverridden, reply.Ticks)
	}
	if want := []rpcapi.DeviceHours{{Name: "Davi Mac", Stale: true}}; !slices.Equal(reply.Devices, want) {
		t.Errorf("devices = %+v, want %+v", reply.Devices, want)
	}
}

// insertNewerInvoice simulates another generate finishing while this one waits.
func insertNewerInvoice(t *testing.T, f *crossFixture) func() {
	return func() {
		if _, err := f.db.Exec(`INSERT INTO invoices (company_id, sent_at, created_at, kind, total_cents, currency) VALUES (1, ?, ?, 'hourly', 100, 'CAD')`, t0+5000, t0+5000); err != nil {
			t.Error(err)
		}
	}
}

func TestInvoiceAbortsWhenAnchorMovedDuringSync(t *testing.T) {
	peer := &fakePeer{}
	f := staleFixture(t, peer)
	peer.onSync = insertNewerInvoice(t, f)

	// Default period: derived from the anchor read before the wait.
	_, err := f.generate(t, rpcapi.InvoiceGenerateArgs{})
	if err == nil || !strings.Contains(err.Error(), "billing anchor moved") {
		t.Fatalf("error = %v, want the anchor-moved abort", err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM invoices`); n != 1 {
		t.Errorf("%d invoice rows, want only the one inserted during the wait", n)
	}
	if n := f.count(t, `SELECT COALESCE(MAX(next_invoice_number), 8) FROM sender_state`); n != 8 {
		t.Errorf("next invoice number = %d, want 8 (none consumed)", n)
	}
	if entries, _ := os.ReadDir(f.outDir); len(entries) != 0 {
		t.Errorf("output dir not empty after the abort: %v", entries)
	}
}

func TestInvoiceExplicitPeriodIgnoresAnchorMove(t *testing.T) {
	peer := &fakePeer{}
	f := staleFixture(t, peer)
	peer.onSync = insertNewerInvoice(t, f)
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100})
	if err != nil {
		t.Fatalf("explicit --from/--to must not depend on the anchor: %v", err)
	}
	if reply.Ticks != 10 || f.count(t, `SELECT COUNT(*) FROM invoices`) != 2 {
		t.Errorf("Ticks=%d invoices=%d, want 10 and 2", reply.Ticks, f.count(t, `SELECT COUNT(*) FROM invoices`))
	}
}

func TestInvoiceDefaultPeriodUnaffectedWhenAnchorStable(t *testing.T) {
	f := staleFixture(t, &fakePeer{})
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{})
	if err != nil {
		t.Fatal(err)
	}
	if reply.Ticks != 10 || reply.InvoiceID == 0 {
		t.Errorf("Ticks=%d InvoiceID=%d, want 10 and a stored invoice", reply.Ticks, reply.InvoiceID)
	}
}
