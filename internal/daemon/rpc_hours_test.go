package daemon

import (
	"strings"
	"testing"
	"time"

	"github.com/rian/antitimely/internal/activity"
	"github.com/rian/antitimely/internal/rpcapi"
	"github.com/rian/antitimely/internal/syncclient"
)

func (f *crossFixture) hours(t *testing.T, args rpcapi.CompanyHoursArgs) (rpcapi.CompanyHoursReply, error) {
	t.Helper()
	if args.Company == "" {
		args.Company = "BClouder"
	}
	var reply rpcapi.CompanyHoursReply
	err := f.svc.CompanyHours(args, &reply)
	return reply, err
}

func at(t *testing.T, layout, value, zone string) int64 {
	t.Helper()
	ts, err := time.ParseInLocation(layout, value, mustLoc(zone))
	if err != nil {
		t.Fatal(err)
	}
	return ts.Unix()
}

func TestCompanyHoursSplitsDaysInBillingZone(t *testing.T) {
	const layout = "2006-01-02 15:04"
	// Canada 15:00-15:30 is Madrid 21:00 the same evening; Canada 18:30-18:40
	// is already Madrid 00:30 the next day.
	canada1 := at(t, layout, "2026-12-01 15:00", "America/Toronto")
	canada2 := at(t, layout, "2026-12-01 18:30", "America/Toronto")
	peer := &fakePeer{
		statuses: []syncclient.DeviceStatus{{DeviceID: "d1", Name: "Canada Mac", Connected: true, Acked: true}},
		acts: []syncclient.DeviceActivity{{DeviceID: "d1", Name: "Canada Mac", Spans: []activity.Span{
			{Start: canada1, End: canada1 + 1800},
			{Start: canada2, End: canada2 + 600},
		}}},
	}
	f := newCrossFixture(t, peer)
	evening := at(t, layout, "2026-12-01 22:30", "Europe/Madrid")
	f.run(t, "P1", evening, 120) // 10 min
	midnight := at(t, layout, "2026-12-01 23:59", "Europe/Madrid")
	f.run(t, "P1", midnight, 24) // 2 min straddling Madrid midnight

	from := at(t, layout, "2026-12-01 00:00", "Europe/Madrid")
	to := at(t, layout, "2026-12-03 00:00", "Europe/Madrid")
	got, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: from, ToUnix: to})
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalSeconds != 3120 || got.LocalSeconds != 720 {
		t.Errorf("total/local = %d/%d, want 3120/720", got.TotalSeconds, got.LocalSeconds)
	}
	want := []rpcapi.DayHours{
		{Date: "2026-12-01", Seconds: 2460, ByDevice: map[string]int64{rpcapi.LocalDeviceKey: 660, "Canada Mac": 1800}},
		{Date: "2026-12-02", Seconds: 660, ByDevice: map[string]int64{rpcapi.LocalDeviceKey: 60, "Canada Mac": 600}},
	}
	if len(got.Days) != len(want) {
		t.Fatalf("days = %+v, want %+v", got.Days, want)
	}
	var sum int64
	for i, d := range got.Days {
		sum += d.Seconds
		if d.Date != want[i].Date || d.Seconds != want[i].Seconds || len(d.ByDevice) != len(want[i].ByDevice) {
			t.Errorf("day %d = %+v, want %+v", i, d, want[i])
			continue
		}
		for k, v := range want[i].ByDevice {
			if d.ByDevice[k] != v {
				t.Errorf("day %s ByDevice[%q] = %d, want %d", d.Date, k, d.ByDevice[k], v)
			}
		}
	}
	if sum != got.TotalSeconds {
		t.Errorf("days sum to %d, total %d", sum, got.TotalSeconds)
	}
	if len(got.Devices) != 1 || got.Devices[0].Name != "Canada Mac" || got.Devices[0].Seconds != 2400 {
		t.Errorf("devices = %+v", got.Devices)
	}
}

func TestCompanyHoursDSTDayIs23Hours(t *testing.T) {
	const layout = "2006-01-02 15:04"
	// Madrid springs forward on 2027-03-28: the day has 23 hours.
	from := at(t, layout, "2027-03-28 00:00", "Europe/Madrid")
	to := at(t, layout, "2027-03-29 00:00", "Europe/Madrid")
	peer := &fakePeer{
		statuses: []syncclient.DeviceStatus{{DeviceID: "d1", Name: "Canada Mac", Acked: true}},
		acts:     []syncclient.DeviceActivity{{DeviceID: "d1", Name: "Canada Mac", Spans: []activity.Span{{Start: from, End: to}}}},
	}
	f := newCrossFixture(t, peer)
	got, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: from, ToUnix: to})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Days) != 1 || got.Days[0].Date != "2027-03-28" || got.Days[0].Seconds != 23*3600 {
		t.Errorf("days = %+v, want one 23 h day", got.Days)
	}
	if got.TotalSeconds != 23*3600 {
		t.Errorf("total = %d", got.TotalSeconds)
	}
}

func TestCompanyHoursUnionDoesNotDoubleCount(t *testing.T) {
	peer := &fakePeer{
		statuses: []syncclient.DeviceStatus{{DeviceID: "d1", Name: "Davi Mac", Acked: true}},
		acts:     []syncclient.DeviceActivity{{DeviceID: "d1", Name: "Davi Mac", Spans: []activity.Span{{Start: t0 + 25, End: t0 + 75}}}},
	}
	f := newCrossFixture(t, peer)
	f.run(t, "P1", t0, 10) // [0,50)
	got, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: t0, ToUnix: t0 + 200})
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalSeconds != 75 || got.LocalSeconds != 50 {
		t.Errorf("total/local = %d/%d, want 75/50", got.TotalSeconds, got.LocalSeconds)
	}
	if len(got.Days) != 1 || got.Days[0].Seconds != 75 ||
		got.Days[0].ByDevice[rpcapi.LocalDeviceKey] != 50 || got.Days[0].ByDevice["Davi Mac"] != 50 {
		t.Errorf("days = %+v", got.Days)
	}
	if len(got.Devices) != 1 || got.Devices[0].Seconds != 50 {
		t.Errorf("devices = %+v", got.Devices)
	}
}

func TestCompanyHoursWithoutSyncIsLocalOnly(t *testing.T) {
	f := newCrossFixture(t, nil)
	f.run(t, "P1", t0, 10)
	got, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: t0, ToUnix: t0 + 200})
	if err != nil {
		t.Fatal(err)
	}
	if got.TotalSeconds != 50 || got.LocalSeconds != 50 || len(got.Devices) != 0 ||
		len(got.Days) != 1 || got.Days[0].ByDevice[rpcapi.LocalDeviceKey] != 50 {
		t.Errorf("reply = %+v", got)
	}
}

func TestCompanyHoursRefusesStaleDevice(t *testing.T) {
	peer := &fakePeer{
		statuses: []syncclient.DeviceStatus{{DeviceID: "d1", Name: "Davi Mac", Acked: false, LastPushUnix: t0}},
		acts:     []syncclient.DeviceActivity{{DeviceID: "d1", Name: "Davi Mac", Spans: []activity.Span{{Start: t0 + 100, End: t0 + 110}}}},
	}
	f := staleFixture(t, peer)
	_, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: t0, ToUnix: t0 + 200})
	if err == nil || !strings.Contains(err.Error(), "Davi Mac") || !strings.Contains(err.Error(), "--allow-stale-device") {
		t.Fatalf("err = %v, want a refusal naming Davi Mac", err)
	}

	got, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: t0, ToUnix: t0 + 200, AllowStaleDevice: true})
	if err != nil {
		t.Fatal(err)
	}
	if !got.StaleOverridden || got.TotalSeconds != 60 || len(got.Devices) != 1 || !got.Devices[0].Stale {
		t.Errorf("override reply = %+v", got)
	}
}

func TestCompanyHoursIsReadOnly(t *testing.T) {
	f := staleFixture(t, &fakePeer{})
	if _, err := f.hours(t, rpcapi.CompanyHoursArgs{FromUnix: t0, ToUnix: t0 + 200}); err != nil {
		t.Fatal(err)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM invoices`); n != 0 {
		t.Errorf("%d invoice rows", n)
	}
	if n := f.count(t, `SELECT COUNT(*) FROM sender_state`); n != 0 {
		t.Error("an invoice number was consumed")
	}
}

func TestCompanyHoursValidatesArguments(t *testing.T) {
	f := staleFixture(t, nil)
	for name, args := range map[string]rpcapi.CompanyHoursArgs{
		"no from":  {ToUnix: t0 + 100},
		"no to":    {FromUnix: t0},
		"inverted": {FromUnix: t0 + 100, ToUnix: t0},
		"empty":    {FromUnix: t0, ToUnix: t0},
		"unknown":  {Company: "Nope", FromUnix: t0, ToUnix: t0 + 100},
	} {
		if _, err := f.hours(t, args); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
