package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/rian/antitimely/internal/activity"
	"github.com/rian/antitimely/internal/rpcapi"
	"github.com/rian/antitimely/internal/syncclient"
)

const unreachableNote = "sync server unreachable; ALL hours of other devices are missing from this result"

// A revoked device's already-uploaded hours stay in the union, flagged retired,
// and a retired device is never stale.
func TestInvoiceBillsRetiredDevice(t *testing.T) {
	peer := &fakePeer{
		statuses: []syncclient.DeviceStatus{{DeviceID: "d3", Name: "Fine Mac", Connected: true, Acked: true}},
		acts: []syncclient.DeviceActivity{{
			DeviceID: "d9", Name: "Taken back", Retired: true,
			Spans: []activity.Span{{Start: t0 + 100, End: t0 + 110}},
		}},
	}
	f := staleFixture(t, peer)
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 200})
	if err != nil {
		t.Fatalf("a retired device must not cause a stale refusal: %v", err)
	}
	if reply.Ticks != 12 {
		t.Errorf("Ticks = %d, want 12 (10 local + 2 from the retired device)", reply.Ticks)
	}
	if reply.StaleOverridden {
		t.Error("StaleOverridden set for a retired device")
	}
	var retired *rpcapi.DeviceHours
	for i := range reply.Devices {
		if reply.Devices[i].Name == "Taken back" {
			retired = &reply.Devices[i]
		}
	}
	if retired == nil || !retired.Retired || retired.Stale || retired.Seconds != 10 {
		t.Errorf("retired device = %+v, want Retired, not Stale, 10 s", retired)
	}
}

func TestCompanyHoursShowsRetiredDevice(t *testing.T) {
	peer := &fakePeer{acts: []syncclient.DeviceActivity{{
		DeviceID: "d9", Name: "Taken back", Retired: true, Spans: []activity.Span{{Start: t0 + 100, End: t0 + 110}},
	}}}
	f := staleFixture(t, peer)
	got, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: t0, ToUnix: t0 + 200})
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalSeconds != 60 || len(got.Devices) != 1 || !got.Devices[0].Retired || got.Devices[0].Stale || got.StaleOverridden {
		t.Errorf("reply = %+v", got)
	}
}

// The stale override must be visible even when no device line exists.
func TestInvoiceCarriesStaleNotesWhenServerUnreachable(t *testing.T) {
	peer := &fakePeer{syncErr: context.DeadlineExceeded}
	f := staleFixture(t, peer)
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100, AllowStaleDevice: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reply.StaleOverridden || !slices.Equal(reply.StaleNotes, []string{unreachableNote}) {
		t.Errorf("StaleOverridden=%v StaleNotes=%q, want true / [%q]", reply.StaleOverridden, reply.StaleNotes, unreachableNote)
	}
	hours, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: t0, ToUnix: t0 + 100, AllowStaleDevice: true})
	if err != nil {
		t.Fatal(err)
	}
	if !hours.StaleOverridden || !slices.Equal(hours.StaleNotes, []string{unreachableNote}) {
		t.Errorf("hours: StaleOverridden=%v StaleNotes=%q", hours.StaleOverridden, hours.StaleNotes)
	}
}

func TestInvoiceCarriesStaleNotesForStaleDevice(t *testing.T) {
	peer := &fakePeer{statuses: []syncclient.DeviceStatus{
		{DeviceID: "d1", Name: "Davi Mac", Acked: false, LastPushUnix: t0},
		{DeviceID: "d3", Name: "Fine Mac", Connected: true, Acked: true},
	}}
	f := staleFixture(t, peer)
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100, AllowStaleDevice: true})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"Davi Mac (last sync 2023-11-14T23:13:20+01:00) did not sync in time; its latest hours may be missing"}
	if !slices.Equal(reply.StaleNotes, want) {
		t.Errorf("StaleNotes = %q, want %q", reply.StaleNotes, want)
	}
}

// Sync configured but failed to start: bill like an unreachable server.
func TestInvoiceRefusesWhenSyncFailedToStart(t *testing.T) {
	f := newCrossFixture(t, nil)
	f.svc.SyncError = errors.New("read device credential: no such file")
	f.run(t, "P1", t0, 10)
	_, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100})
	if err == nil {
		t.Fatal("expected a refusal")
	}
	for _, want := range []string{"sync server unreachable", "read device credential: no such file", "--allow-stale-device"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if f.count(t, `SELECT COUNT(*) FROM invoices`) != 0 || f.count(t, `SELECT COUNT(*) FROM sender_state`) != 0 {
		t.Error("refusal left an invoice row or consumed a number")
	}
	if _, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: t0, ToUnix: t0 + 100}); err == nil {
		t.Error("hours did not refuse")
	}

	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100, AllowStaleDevice: true})
	if err != nil {
		t.Fatal(err)
	}
	if !reply.StaleOverridden || reply.Ticks != 10 || len(reply.StaleNotes) != 1 ||
		!strings.HasPrefix(reply.StaleNotes[0], "sync server unreachable (") ||
		!strings.Contains(reply.StaleNotes[0], "read device credential: no such file") ||
		!strings.HasSuffix(reply.StaleNotes[0], "ALL hours of other devices are missing from this result") {
		t.Errorf("StaleOverridden=%v Ticks=%d StaleNotes=%q", reply.StaleOverridden, reply.Ticks, reply.StaleNotes)
	}
	hours, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: t0, ToUnix: t0 + 100, AllowStaleDevice: true})
	if err != nil || !hours.StaleOverridden || len(hours.StaleNotes) != 1 {
		t.Errorf("hours reply %+v, err %v", hours, err)
	}
}

// Sync not configured (no Peer, no error) stays exactly as before.
func TestInvoiceWithoutSyncConfiguredIsLocalWithoutNotes(t *testing.T) {
	f := newCrossFixture(t, nil)
	f.run(t, "P1", t0, 10)
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 100})
	if err != nil {
		t.Fatal(err)
	}
	if reply.StaleOverridden || len(reply.StaleNotes) != 0 || len(reply.SyncNotes) != 0 || reply.Ticks != 10 {
		t.Errorf("reply = %+v", reply)
	}
}

func TestSyncNotesFlagUnknownCompanyNames(t *testing.T) {
	peer := &fakePeer{acts: []syncclient.DeviceActivity{{
		DeviceID: "d1", Name: "Davi Mac",
		Spans: []activity.Span{{Start: t0 + 100, End: t0 + 110}},
		OtherCompanies: []syncclient.CompanySeconds{
			{Company: "Bclouder", Seconds: 5400}, // unknown here: case differs
			{Company: "Other", Seconds: 3600},    // exists locally
		},
		UntaggedSeconds: 900,
	}}}
	f := staleFixture(t, peer)
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 200})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		`WARNING: Davi Mac uploaded 1.50 h under company "Bclouder", which does not exist on this machine (names are case-sensitive)`,
		`NOTE: Davi Mac has 0.25 h untagged time in this period`,
	}
	if !slices.Equal(reply.SyncNotes, want) {
		t.Errorf("SyncNotes = %q, want %q", reply.SyncNotes, want)
	}
	hours, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: t0, ToUnix: t0 + 200})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(hours.SyncNotes, want) {
		t.Errorf("hours SyncNotes = %q, want %q", hours.SyncNotes, want)
	}
}

func TestSyncNotesQuietWhenNothingToReport(t *testing.T) {
	peer := &fakePeer{acts: []syncclient.DeviceActivity{{
		DeviceID: "d1", Name: "Davi Mac", UntaggedSeconds: 899,
		OtherCompanies: []syncclient.CompanySeconds{{Company: "Other", Seconds: 3600}},
	}}}
	f := staleFixture(t, peer)
	reply, err := f.generate(t, rpcapi.InvoiceGenerateArgs{FromUnix: t0, ToUnix: t0 + 200})
	if err != nil {
		t.Fatal(err)
	}
	if len(reply.SyncNotes) != 0 {
		t.Errorf("SyncNotes = %q, want none (known company, untagged below 15 min)", reply.SyncNotes)
	}
}

// Enabling sync before the rules exist uploads inputs with no company; they
// must be re-evaluated whenever the rules or company mapping change.
func TestRulesChangeResetsSyncInputs(t *testing.T) {
	f := newCrossFixture(t, nil)
	dir := t.TempDir()
	token := filepath.Join(dir, "device.json")
	if err := os.WriteFile(token, []byte(`{"device_id":"0123456789abcdef0123456789abcdef","token":"ABCDEFGHIJKLMNOPQRSTUVWXYZ"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	worker, err := syncclient.Configure(context.Background(), f.db, syncclient.Config{Endpoint: "http://127.0.0.1:1", TokenFile: token}, 5)
	if err != nil {
		t.Fatal(err)
	}
	f.svc.SyncWorker = worker
	watermark := func() int64 { return f.count(t, `SELECT input_rowid_watermark FROM sync_progress`) }

	if err := f.svc.ReloadCache(); err != nil { // startup: the baseline, no reset
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`UPDATE sync_progress SET input_rowid_watermark = 7`); err != nil {
		t.Fatal(err)
	}
	if err := f.svc.ReloadCache(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(100 * time.Millisecond)
	if got := watermark(); got != 7 {
		t.Fatalf("a reload that changed nothing reset the watermark to %d", got)
	}

	var reply rpcapi.RuleAddReply
	if err := f.svc.RuleAdd(rpcapi.RuleAddArgs{ProjectName: "P1", MatchCWDPrefix: "/work/p1"}, &reply); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for watermark() != 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := watermark(); got != 0 {
		t.Fatalf("watermark %d after a rule was added, want 0", got)
	}
}
