package cli

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/rian/antitimely/internal/rpcapi"
)

// captureStderr returns what fn wrote to os.Stderr.
func captureStderr(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stderr
	os.Stderr = w
	done := make(chan string)
	go func() {
		b, _ := io.ReadAll(r)
		done <- string(b)
	}()
	fn()
	os.Stderr = orig
	w.Close()
	return <-done
}

// Both bounds are required: a hours report without them would silently mean
// "since the beginning of time".
func TestInvoiceHoursRequiresBounds(t *testing.T) {
	for name, args := range map[string][]string{
		"no bounds":  {"BClouder"},
		"no to":      {"--from=2026-12-01", "BClouder"},
		"no from":    {"--to=2026-12-08", "BClouder"},
		"no company": {"--from=2026-12-01", "--to=2026-12-08"},
	} {
		var code int
		out := captureStderr(t, func() { code = invoiceHours(args) })
		if code != 64 {
			t.Errorf("%s: exit = %d, want 64", name, code)
		}
		if !strings.Contains(out, "usage: antitimely invoice hours") || !strings.Contains(out, "--allow-stale-device") {
			t.Errorf("%s: stderr lacks the usage text: %q", name, out)
		}
	}
}

func TestInvoiceUsageListsHours(t *testing.T) {
	var code int
	out := captureStderr(t, func() { code = cmdInvoice(nil) })
	if code != 64 || !strings.Contains(out, "hours") {
		t.Errorf("exit %d, usage %q", code, out)
	}
}

func TestGenerateOutputListsDevicesAndStaleWarning(t *testing.T) {
	reply := rpcapi.InvoiceGenerateReply{
		Number:  "ES-0012",
		PDFPath: "/tmp/ES-0012.pdf",
		Devices: []rpcapi.DeviceHours{
			{Name: "Davi Mac", Seconds: 45000, UntaggedSeconds: 1080},
			{Name: "Old Laptop", Seconds: 900, LateSeconds: 3600, Stale: true},
			{Name: "Taken Back", Seconds: 1800, Retired: true},
		},
		StaleOverridden: true,
		StaleNotes:      []string{"Old Laptop (last sync never) did not sync in time; its latest hours may be missing"},
		SyncNotes: []string{
			`WARNING: Davi Mac uploaded 1.50 h under company "Bclouder", which does not exist on this machine (names are case-sensitive)`,
			"NOTE: Davi Mac has 0.30 h untagged time in this period",
		},
	}
	want := "Generated ES-0012 (dry-run) — /tmp/ES-0012.pdf\n" +
		"  Davi Mac: 12.50 h (untagged 0.30 h, late 0.00 h)\n" +
		"  Old Laptop: 0.25 h (untagged 0.00 h, late 1.00 h)\n" +
		"  Taken Back (retired): 0.50 h (untagged 0.00 h, late 0.00 h)\n" +
		"WARNING: Old Laptop (last sync never) did not sync in time; its latest hours may be missing\n" +
		"WARNING: Davi Mac uploaded 1.50 h under company \"Bclouder\", which does not exist on this machine (names are case-sensitive)\n" +
		"NOTE: Davi Mac has 0.30 h untagged time in this period\n"
	if got := formatGenerateOutput(reply, true); got != want {
		t.Errorf("output:\n%s\nwant:\n%s", got, want)
	}

	// Without sync there are no device lines at all.
	reply.Devices, reply.StaleOverridden, reply.StaleNotes, reply.SyncNotes = nil, false, nil, nil
	if got, want := formatGenerateOutput(reply, false), "Generated ES-0012 — /tmp/ES-0012.pdf\n"; got != want {
		t.Errorf("single device output = %q, want %q", got, want)
	}
}

// An override with no device line at all (the server was unreachable) must
// still say that other devices' hours are missing.
func TestGenerateOutputWarnsWhenServerUnreachable(t *testing.T) {
	reply := rpcapi.InvoiceGenerateReply{
		Number: "ES-0012", PDFPath: "/tmp/ES-0012.pdf",
		StaleOverridden: true,
		StaleNotes:      []string{"sync server unreachable; ALL hours of other devices are missing from this result"},
	}
	want := "Generated ES-0012 — /tmp/ES-0012.pdf\n" +
		"WARNING: sync server unreachable; ALL hours of other devices are missing from this result\n"
	if got := formatGenerateOutput(reply, false); got != want {
		t.Errorf("output:\n%s\nwant:\n%s", got, want)
	}
	// Notes about a stale override are only printed when the override is set.
	reply.StaleOverridden = false
	if got, want := formatGenerateOutput(reply, false), "Generated ES-0012 — /tmp/ES-0012.pdf\n"; got != want {
		t.Errorf("without override: %q, want %q", got, want)
	}
}

func TestHoursTableWarnsWhenServerUnreachable(t *testing.T) {
	reply := rpcapi.CompanyHoursReply{
		TotalSeconds: 1800, LocalSeconds: 1800,
		Days:            []rpcapi.DayHours{{Date: "2026-12-01", Seconds: 1800, ByDevice: map[string]int64{rpcapi.LocalDeviceKey: 1800}}},
		StaleOverridden: true,
		StaleNotes:      []string{"sync server unreachable (sync failed to start: no such file); ALL hours of other devices are missing from this result"},
		SyncNotes:       []string{"NOTE: Davi Mac has 1.00 h untagged time in this period"},
	}
	want := "date        total  this machine\n" +
		"2026-12-01   0.50          0.50\n" +
		"TOTAL        0.50          0.50\n" +
		"WARNING: sync server unreachable (sync failed to start: no such file); ALL hours of other devices are missing from this result\n" +
		"NOTE: Davi Mac has 1.00 h untagged time in this period\n"
	if got := formatHoursTable(reply); got != want {
		t.Errorf("table:\n%s\nwant:\n%s", got, want)
	}
}

func TestFormatHoursTable(t *testing.T) {
	reply := rpcapi.CompanyHoursReply{
		TotalSeconds: 10800,
		LocalSeconds: 5400,
		Days: []rpcapi.DayHours{
			{Date: "2026-12-01", Seconds: 9000, ByDevice: map[string]int64{rpcapi.LocalDeviceKey: 3600, "Canada Mac": 7200}},
			{Date: "2026-12-02", Seconds: 1800, ByDevice: map[string]int64{rpcapi.LocalDeviceKey: 1800}},
		},
		Devices: []rpcapi.DeviceHours{
			{Name: "Canada Mac", Seconds: 7200, UntaggedSeconds: 360},
			{Name: "Old Laptop", Stale: true},
		},
		StaleOverridden: true,
		StaleNotes:      []string{"Old Laptop (last sync never) did not sync in time; its latest hours may be missing"},
	}
	want := "date        total  this machine  Canada Mac  Old Laptop\n" +
		"2026-12-01   2.50          1.00        2.00        0.00\n" +
		"2026-12-02   0.50          0.50        0.00        0.00\n" +
		"TOTAL        3.00          1.50        2.00        0.00\n" +
		"  Canada Mac: 2.00 h (untagged 0.10 h, late 0.00 h)\n" +
		"  Old Laptop: 0.00 h (untagged 0.00 h, late 0.00 h)\n" +
		"WARNING: Old Laptop (last sync never) did not sync in time; its latest hours may be missing\n"
	if got := formatHoursTable(reply); got != want {
		t.Errorf("table:\n%s\nwant:\n%s", got, want)
	}

	// No other devices: just this machine.
	solo := rpcapi.CompanyHoursReply{TotalSeconds: 1800, LocalSeconds: 1800, Days: []rpcapi.DayHours{
		{Date: "2026-12-01", Seconds: 1800, ByDevice: map[string]int64{rpcapi.LocalDeviceKey: 1800}},
	}}
	want = "date        total  this machine\n" +
		"2026-12-01   0.50          0.50\n" +
		"TOTAL        0.50          0.50\n"
	if got := formatHoursTable(solo); got != want {
		t.Errorf("solo table:\n%s\nwant:\n%s", got, want)
	}
}
