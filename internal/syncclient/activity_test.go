package syncclient_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/rian/antitimely/internal/syncapi/v1"
	"github.com/rian/antitimely/internal/syncapi/v1/syncv1connect"
	"github.com/rian/antitimely/internal/syncclient"
	"github.com/rian/antitimely/internal/syncserver"
	"google.golang.org/protobuf/proto"
)

// hour0 is a UTC hour start (multiple of 3600) used as the base for ticks.
const hour0 = int64(1_699_999_200)

type syncEnv struct {
	t        *testing.T
	ctx      context.Context
	dir      string
	remote   *sql.DB
	db       *sql.DB
	token    string
	device   string
	tokFile  string
	cfg      syncclient.Config
	worker   *syncclient.Worker
	mode     atomic.Int32 // 0 serve, 1 reject, 2 commit then drop the reply
	onPush   atomic.Pointer[func()]
	mu       sync.Mutex
	requests []*v1.PushActivityRequest
	raw      [][]byte
}

func newSyncEnv(t *testing.T) *syncEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	e := &syncEnv{t: t, ctx: ctx, dir: t.TempDir()}
	remote, err := syncserver.Open(ctx, filepath.Join(e.dir, "remote.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { remote.Close() })
	e.remote = remote
	svc := syncserver.New(remote)
	e.token, err = svc.CreateAccount(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	handler := svc.Handler()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != syncv1connect.SyncServicePushActivityProcedure {
			handler.ServeHTTP(w, r)
			return
		}
		body, _ := io.ReadAll(r.Body)
		req := &v1.PushActivityRequest{}
		if err := proto.Unmarshal(body, req); err != nil {
			t.Errorf("unreadable PushActivity body: %v", err)
		}
		e.mu.Lock()
		e.requests = append(e.requests, req)
		e.raw = append(e.raw, body)
		e.mu.Unlock()
		if f := e.onPush.Load(); f != nil {
			(*f)()
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		switch e.mode.Load() {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			handler.ServeHTTP(httptest.NewRecorder(), r)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(server.Close)
	client := syncclient.NewClient(server.URL)
	reg, err := client.RegisterDevice(ctx, syncclient.Authorize(connect.NewRequest(&v1.RegisterDeviceRequest{Name: "laptop"}), e.token))
	if err != nil {
		t.Fatal(err)
	}
	e.device = reg.Msg.DeviceId
	credential, err := json.Marshal(syncclient.DeviceCredential{DeviceID: reg.Msg.DeviceId, Token: reg.Msg.Token})
	if err != nil {
		t.Fatal(err)
	}
	e.tokFile = filepath.Join(e.dir, "device.json")
	if err := os.WriteFile(e.tokFile, credential, 0o600); err != nil {
		t.Fatal(err)
	}
	e.cfg = syncclient.Config{Endpoint: server.URL, TokenFile: e.tokFile}
	db, err := sql.Open("sqlite", filepath.Join(e.dir, "local.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	e.db = db
	schema, err := os.ReadFile("../../schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	e.exec(string(schema))
	e.exec(`
		INSERT INTO companies (id, name, created_at) VALUES (1, 'BClouder', 1), (2, 'Other', 1);
		INSERT INTO projects (id, name, company_id, created_at) VALUES
			(1, 'P1', 1, 1), (2, 'P2', 2, 1), (3, 'NoCompany', NULL, 1);
		INSERT INTO observations (id, source, cwd, window_title, first_seen) VALUES
			(1, 'focus', 'PRIVATE DIRECTORY', 'PRIVATE TITLE', 1),
			(2, 'agent', 'PRIVATE DIRECTORY', 'PRIVATE TITLE', 1),
			(3, 'transcript', 'PRIVATE OTHER', 'PRIVATE TITLE 3', 1)`)
	return e
}

func (e *syncEnv) configure() {
	e.t.Helper()
	w, err := syncclient.Configure(e.ctx, e.db, e.cfg, 5)
	if err != nil {
		e.t.Fatal(err)
	}
	e.worker = w
}

func (e *syncEnv) exec(q string, args ...any) {
	e.t.Helper()
	if _, err := e.db.ExecContext(e.ctx, q, args...); err != nil {
		e.t.Fatal(err)
	}
}

// tick inserts one tick per offset (seconds from hour0) for observation/project.
func (e *syncEnv) ticks(obs int, project any, offsets ...int64) {
	e.t.Helper()
	for _, o := range offsets {
		e.exec(`INSERT INTO ticks VALUES (?, ?, ?)`, hour0+o, obs, project)
	}
}

func (e *syncEnv) flush() int {
	e.t.Helper()
	n, err := e.worker.Flush(e.ctx)
	if err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *syncEnv) pushes() []*v1.PushActivityRequest {
	e.mu.Lock()
	defer e.mu.Unlock()
	return slices.Clone(e.requests)
}

type span struct{ start, end int64 }

// remoteSpans returns the server's spans for this device and hour.
func (e *syncEnv) remoteSpans(hour int64) map[string][]span {
	e.t.Helper()
	rows, err := e.remote.QueryContext(e.ctx, `SELECT company, start_unix, end_unix FROM activity_spans WHERE device_id = ? AND hour_start = ? ORDER BY company, start_unix`, e.device, hour)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]span{}
	for rows.Next() {
		var c string
		var s span
		if err := rows.Scan(&c, &s.start, &s.end); err != nil {
			e.t.Fatal(err)
		}
		out[c] = append(out[c], s)
	}
	return out
}

// localSpans is the oracle: the company's spans in one hour straight from the
// local tables, merging 5 s ticks by hand.
func (e *syncEnv) localSpans(hour int64) map[string][]span {
	e.t.Helper()
	rows, err := e.db.QueryContext(e.ctx, `
		SELECT DISTINCT c.name, t.ts FROM ticks t
		JOIN projects p ON p.id = t.project_id AND p.paused = 0
		JOIN companies c ON c.id = p.company_id
		WHERE t.ts >= ? AND t.ts < ? ORDER BY c.name, t.ts`, hour, hour+3600)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	out := map[string][]span{}
	for rows.Next() {
		var c string
		var ts int64
		if err := rows.Scan(&c, &ts); err != nil {
			e.t.Fatal(err)
		}
		s := out[c]
		if n := len(s); n > 0 && ts <= s[n-1].end {
			s[n-1].end = ts + 5
		} else {
			s = append(s, span{ts, ts + 5})
		}
		out[c] = s
	}
	return out
}

func (e *syncEnv) requireInSync(hour int64) {
	e.t.Helper()
	got, want := e.remoteSpans(hour), e.localSpans(hour)
	if fmt.Sprint(got) != fmt.Sprint(want) {
		e.t.Fatalf("server spans %v, local query %v", got, want)
	}
}

func (e *syncEnv) progress() (watermark, inputs, revision int64) {
	e.t.Helper()
	if err := e.db.QueryRowContext(e.ctx, `SELECT tick_watermark, input_rowid_watermark, revision FROM sync_progress`).Scan(&watermark, &inputs, &revision); err != nil {
		e.t.Fatal(err)
	}
	return
}

func (e *syncEnv) dirty() []int64 {
	e.t.Helper()
	rows, err := e.db.QueryContext(e.ctx, `SELECT hour_start FROM sync_dirty_hours ORDER BY 1`)
	if err != nil {
		e.t.Fatal(err)
	}
	defer rows.Close()
	var out []int64
	for rows.Next() {
		var h int64
		if err := rows.Scan(&h); err != nil {
			e.t.Fatal(err)
		}
		out = append(out, h)
	}
	return out
}

func TestFlushUploadsCompanySpansNotTicks(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.ticks(1, 1, 100, 105, 110)
	if st, err := e.worker.Status(e.ctx); err != nil || st.Pending != 1 {
		t.Fatalf("pending %d, err %v; want 1 hour waiting", st.Pending, err)
	}
	if n := e.flush(); n != 1 {
		t.Fatalf("sent %d, want 1 hour", n)
	}
	reqs := e.pushes()
	if len(reqs) != 1 || len(reqs[0].Hours) != 1 || reqs[0].DeviceId != e.device {
		t.Fatalf("unexpected requests %v", reqs)
	}
	h := reqs[0].Hours[0]
	if h.HourStartUnix != hour0 || h.Revision <= 0 || len(h.Companies) != 1 || h.Companies[0].Company != "BClouder" {
		t.Fatalf("unexpected hour %v", h)
	}
	sp := h.Companies[0].Spans
	if len(sp) != 1 || sp[0].StartUnix != hour0+100 || sp[0].EndUnix != hour0+115 {
		t.Fatalf("spans %v, want one span [100,115)", sp)
	}
	e.requireInSync(hour0)
	if st, err := e.worker.Status(e.ctx); err != nil || st.Pending != 0 {
		t.Fatalf("pending %d, err %v; want 0 after flush", st.Pending, err)
	}
	// Nothing identifying left the device: not in any request, not in the server files.
	files, _ := filepath.Glob(filepath.Join(e.dir, "remote.sqlite*"))
	if len(files) == 0 {
		t.Fatal("no server database files found")
	}
	e.mu.Lock()
	bodies := slices.Clone(e.raw)
	e.mu.Unlock()
	for _, body := range bodies {
		if bytes.Contains(body, []byte("PRIVATE")) {
			t.Fatal("request body leaked an observation string")
		}
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(b, []byte("PRIVATE")) {
			t.Fatalf("%s contains an observation string", f)
		}
	}
}

func TestFlushOnlyResendsNewHours(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.ticks(1, 1, 100, 105)
	e.flush()
	if n := e.flush(); n != 0 {
		t.Fatalf("second flush sent %d, want 0", n)
	}
	if got := len(e.pushes()); got != 1 {
		t.Fatalf("%d requests, want 1", got)
	}
	e.ticks(1, 1, 3600+10)
	if n := e.flush(); n != 1 || len(e.pushes()) != 2 {
		t.Fatalf("sent %d, requests %d; want only the new hour", n, len(e.pushes()))
	}
	if hs := e.pushes()[1].Hours; len(hs) != 1 || hs[0].HourStartUnix != hour0+3600 {
		t.Fatalf("second request %v", hs)
	}
}

func TestRetagDeleteAndCompanyChangeResendHour(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.ticks(1, 1, 100, 105, 110, 115, 120)
	e.flush()
	e.requireInSync(hour0)
	steps := []struct{ name, sql string }{
		{"retag to another company", `UPDATE ticks SET project_id = 2 WHERE ts = ` + fmt.Sprint(hour0+110)},
		{"delete a tick", `DELETE FROM ticks WHERE ts = ` + fmt.Sprint(hour0+105)},
		{"pause project", `UPDATE projects SET paused = 1 WHERE id = 1`},
		{"unpause project", `UPDATE projects SET paused = 0 WHERE id = 1`},
		{"move project to another company", `UPDATE projects SET company_id = 2 WHERE id = 1`},
		{"project loses its company", `UPDATE projects SET company_id = NULL WHERE id = 1`},
	}
	for _, s := range steps {
		before := len(e.pushes())
		e.exec(s.sql)
		if st, err := e.worker.Status(e.ctx); err != nil || st.Pending != 1 {
			t.Fatalf("%s: pending %d (%v), want 1", s.name, st.Pending, err)
		}
		if n := e.flush(); n != 1 {
			t.Fatalf("%s: sent %d, want 1", s.name, n)
		}
		if got := len(e.pushes()); got != before+1 {
			t.Fatalf("%s: %d new requests", s.name, got-before)
		}
		e.requireInSync(hour0)
	}
	// A project edit that changes neither column must not dirty anything.
	e.exec(`UPDATE projects SET name = 'Renamed' WHERE id = 1`)
	if n := e.flush(); n != 0 {
		t.Fatalf("rename resent %d hours", n)
	}
}

func TestFlushOutageKeepsDirtyAndWatermark(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.ticks(1, 1, 100, 105, 110)
	e.flush()
	wm, _, rev := e.progress()
	if wm != hour0+110 {
		t.Fatalf("watermark %d, want %d", wm, hour0+110)
	}
	e.exec(`UPDATE ticks SET project_id = 2 WHERE ts = ?`, hour0+105)
	e.ticks(1, 1, 3600+20)
	e.mode.Store(1)
	if n, err := e.worker.Flush(e.ctx); err == nil || n != 0 {
		t.Fatalf("outage: sent %d, err %v", n, err)
	}
	if got := e.dirty(); !slices.Equal(got, []int64{hour0}) {
		t.Fatalf("dirty hours %v after outage, want [%d]", got, hour0)
	}
	if wm2, _, _ := e.progress(); wm2 != wm {
		t.Fatalf("watermark moved to %d during outage", wm2)
	}
	if st, _ := e.worker.Status(e.ctx); st.Pending != 2 {
		t.Fatalf("pending %d, want 2 hours waiting", st.Pending)
	}
	e.mode.Store(0)
	if n := e.flush(); n != 2 {
		t.Fatalf("recovery sent %d, want 2", n)
	}
	if len(e.dirty()) != 0 {
		t.Fatalf("dirty hours left: %v", e.dirty())
	}
	if wm3, _, rev3 := e.progress(); wm3 != hour0+3600+20 || rev3 <= rev {
		t.Fatalf("watermark %d, revision %d (was %d)", wm3, rev3, rev)
	}
	e.requireInSync(hour0)
	e.requireInSync(hour0 + 3600)
}

func TestFlushLostAckResendsIdempotentlyAndSeesLaterEdits(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.ticks(1, 1, 100, 105, 110)
	e.mode.Store(2) // server commits, client sees a 503
	if _, err := e.worker.Flush(e.ctx); err == nil {
		t.Fatal("lost ack should fail")
	}
	e.requireInSync(hour0)
	// The same data again: no double count, still one span.
	e.mode.Store(0)
	if n := e.flush(); n != 1 {
		t.Fatalf("resend sent %d", n)
	}
	e.requireInSync(hour0)
	if got := e.remoteSpans(hour0)["BClouder"]; len(got) != 1 || got[0].end-got[0].start != 15 {
		t.Fatalf("spans after resend %v", got)
	}
	// Lost ack, then the data changes before the retry: the retry must win.
	e.exec(`UPDATE ticks SET project_id = 2 WHERE ts = ?`, hour0+110)
	e.mode.Store(2)
	if _, err := e.worker.Flush(e.ctx); err == nil {
		t.Fatal("lost ack should fail")
	}
	e.exec(`DELETE FROM ticks WHERE ts = ?`, hour0+100)
	e.mode.Store(0)
	e.flush()
	e.requireInSync(hour0)
	if got := e.remoteSpans(hour0); fmt.Sprint(got) != fmt.Sprint(map[string][]span{
		"BClouder": {{hour0 + 105, hour0 + 110}}, "Other": {{hour0 + 110, hour0 + 115}}}) {
		t.Fatalf("server spans %v", got)
	}
}

func TestFlushChunksHistory(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.exec(`WITH RECURSIVE h(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM h WHERE i < 99)
		INSERT INTO ticks SELECT ? + i * 3600 + 10, 1, 1 FROM h`, hour0)
	if n := e.flush(); n != 100 {
		t.Fatalf("sent %d hours, want 100", n)
	}
	reqs := e.pushes()
	if len(reqs) != 5 {
		t.Fatalf("%d requests, want 5", len(reqs))
	}
	var total int
	var last int64
	for _, r := range reqs {
		if len(r.Hours) > 24 {
			t.Fatalf("request with %d hours", len(r.Hours))
		}
		for _, h := range r.Hours {
			if h.HourStartUnix <= last {
				t.Fatal("hours must be sent in ascending order without repeats")
			}
			last = h.HourStartUnix
		}
		total += len(r.Hours)
	}
	if total != 100 {
		t.Fatalf("%d hours across requests", total)
	}
	if wm, _, _ := e.progress(); wm != hour0+99*3600+10 {
		t.Fatalf("watermark %d", wm)
	}
}

func TestFlushReleasesDatabaseDuringPush(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.ticks(1, 1, 100)
	inHandler, release := make(chan struct{}), make(chan struct{})
	hook := func() {
		close(inHandler)
		<-release
	}
	e.onPush.Store(&hook)
	done := make(chan error, 1)
	go func() {
		_, err := e.worker.Flush(e.ctx)
		done <- err
	}()
	select {
	case <-inHandler:
	case <-time.After(10 * time.Second):
		t.Fatal("push never started")
	}
	ctx, cancel := context.WithTimeout(e.ctx, 3*time.Second)
	defer cancel()
	if _, err := e.db.ExecContext(ctx, `INSERT INTO ticks VALUES (?, 1, 1)`, hour0+500); err != nil {
		t.Fatalf("daemon write blocked during the network call: %v", err)
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	// The tick written mid-push is still waiting.
	e.onPush.Store(nil)
	if n := e.flush(); n != 1 {
		t.Fatalf("mid-push tick not picked up, sent %d", n)
	}
	e.requireInSync(hour0)
}

func TestEditDuringPushOfNewTickIsNotLost(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.ticks(1, 1, 100, 105)
	inHandler, release := make(chan struct{}), make(chan struct{})
	hook := func() {
		close(inHandler)
		<-release
	}
	e.onPush.Store(&hook)
	done := make(chan error, 1)
	go func() {
		_, err := e.worker.Flush(e.ctx)
		done <- err
	}()
	<-inHandler
	// The tick is newer than the persisted watermark but is in the request.
	e.exec(`UPDATE ticks SET project_id = 2 WHERE ts = ?`, hour0+105)
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	e.onPush.Store(nil)
	e.flush()
	e.requireInSync(hour0)
}

func TestTickStraddlingHourBoundaryIsSplit(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.ticks(1, 1, 3598, 3602)
	e.flush()
	got := e.remoteSpans(hour0)
	if fmt.Sprint(got) != fmt.Sprint(map[string][]span{"BClouder": {{hour0 + 3598, hour0 + 3600}}}) {
		t.Fatalf("hour 0 spans %v", got)
	}
	got = e.remoteSpans(hour0 + 3600)
	if fmt.Sprint(got) != fmt.Sprint(map[string][]span{"BClouder": {{hour0 + 3600, hour0 + 3607}}}) {
		t.Fatalf("hour 1 spans %v", got)
	}
}

func TestFlushSendsUntaggedAndResolvedInputs(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.worker.SetInputCompany(func(cwd, session string) string {
		switch cwd {
		case "/bclouder":
			return "BClouder"
		case "/other":
			return "Other"
		}
		return ""
	})
	e.exec(`INSERT INTO ignored_observations VALUES (2, 1)`)
	e.ticks(1, nil, 0, 5, 10) // untagged
	e.ticks(3, nil, 0)        // same instant from another observation: one tick
	e.ticks(2, nil, 20, 25)   // ignored observation
	e.ticks(1, 3, 30)         // project without a company
	e.ticks(1, 1, 40, 45)     // tagged: not untagged
	e.ticks(1, 1, 3600+15)    // next hour: nothing untagged
	e.exec(`INSERT INTO human_inputs VALUES (?, 's1', '/bclouder'), (?, 's2', '/nowhere'), (?, 's3', '/other')`,
		hour0+50, hour0+51, hour0+52)
	if n := e.flush(); n != 2+2 {
		t.Fatalf("sent %d, want 2 hours + 2 resolved inputs", n)
	}
	var untagged int64
	if err := e.remote.QueryRowContext(e.ctx, `SELECT untagged_seconds FROM activity_hours WHERE device_id = ? AND hour_start = ?`, e.device, hour0).Scan(&untagged); err != nil || untagged != 20 {
		t.Fatalf("untagged %d (%v), want 20", untagged, err)
	}
	if err := e.remote.QueryRowContext(e.ctx, `SELECT untagged_seconds FROM activity_hours WHERE device_id = ? AND hour_start = ?`, e.device, hour0+3600).Scan(&untagged); err != nil || untagged != 0 {
		t.Fatalf("untagged %d (%v), want 0", untagged, err)
	}
	inputs := func() string {
		rows, err := e.remote.QueryContext(e.ctx, `SELECT company, ts FROM activity_inputs WHERE device_id = ? ORDER BY ts`, e.device)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var c string
			var ts int64
			if err := rows.Scan(&c, &ts); err != nil {
				t.Fatal(err)
			}
			out = append(out, fmt.Sprint(c, ":", ts-hour0))
		}
		return strings.Join(out, ",")
	}
	if got := inputs(); got != "BClouder:50,Other:52" {
		t.Fatalf("inputs %q", got)
	}
	// The unresolved row still advanced the watermark.
	var maxRowID int64
	e.db.QueryRowContext(e.ctx, `SELECT max(rowid) FROM human_inputs`).Scan(&maxRowID)
	if _, w, _ := e.progress(); w != maxRowID {
		t.Fatalf("input watermark %d, want %d", w, maxRowID)
	}
	if n := e.flush(); n != 0 {
		t.Fatalf("resent %d", n)
	}
	// A backfilled input with an old timestamp but a new rowid is still sent.
	e.exec(`INSERT INTO human_inputs VALUES (?, 's4', '/bclouder')`, hour0-86400)
	if n := e.flush(); n != 1 {
		t.Fatalf("backfilled input sent %d, want 1", n)
	}
	if got := inputs(); got != "BClouder:-86400,BClouder:50,Other:52" {
		t.Fatalf("inputs %q", got)
	}
}

func TestInputsAreNotSentWithoutResolver(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.exec(`INSERT INTO human_inputs VALUES (?, 's1', '/bclouder')`, hour0+50)
	if n := e.flush(); n != 0 || len(e.pushes()) != 0 {
		t.Fatalf("sent %d, %d requests", n, len(e.pushes()))
	}
	if _, w, _ := e.progress(); w != 0 {
		t.Fatalf("input watermark moved to %d without a resolver", w)
	}
	e.worker.SetInputCompany(func(string, string) string { return "BClouder" })
	if n := e.flush(); n != 1 {
		t.Fatalf("sent %d after resolver set, want 1", n)
	}
}

func TestInputsChunkAt2000(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.worker.SetInputCompany(func(string, string) string { return "BClouder" })
	e.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 4500)
		INSERT INTO human_inputs SELECT ? + i, 's', '/x' FROM n`, hour0)
	if n := e.flush(); n != 4500 {
		t.Fatalf("sent %d", n)
	}
	reqs := e.pushes()
	if len(reqs) != 3 || len(reqs[0].Inputs) != 2000 || len(reqs[2].Inputs) != 500 {
		t.Fatalf("%d requests", len(reqs))
	}
}

func TestConcurrentFlushesSerialize(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	e.ticks(1, 1, 100, 105)
	var wg sync.WaitGroup
	var sent atomic.Int32
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			n, err := e.worker.Flush(e.ctx)
			if err != nil {
				t.Error(err)
			}
			sent.Add(int32(n))
		}()
	}
	wg.Wait()
	if sent.Load() != 1 || len(e.pushes()) != 1 {
		t.Fatalf("sent %d hours in %d requests, want 1 and 1", sent.Load(), len(e.pushes()))
	}
}

func TestConfigureRejectsBadInterval(t *testing.T) {
	e := newSyncEnv(t)
	e.configure()
	for _, d := range []time.Duration{5 * time.Second, 14 * time.Second, 2 * time.Hour, -time.Minute} {
		cfg := e.cfg
		cfg.Interval = d
		w, err := syncclient.Configure(e.ctx, e.db, cfg, 5)
		if err == nil || w != nil {
			t.Fatalf("interval %v accepted", d)
		}
		var enabled int
		if err := e.db.QueryRowContext(e.ctx, `SELECT enabled FROM sync_state`).Scan(&enabled); err != nil || enabled != 0 {
			t.Fatalf("interval %v: enabled %d (%v), want sync disabled", d, enabled, err)
		}
	}
	for _, d := range []time.Duration{0, 15 * time.Second, time.Hour} {
		cfg := e.cfg
		cfg.Interval = d
		if w, err := syncclient.Configure(e.ctx, e.db, cfg, 5); err != nil || w == nil {
			t.Fatalf("interval %v rejected: %v", d, err)
		}
	}
}

func objects(t *testing.T, e *syncEnv, kind string) []string {
	t.Helper()
	rows, err := e.db.QueryContext(e.ctx, `SELECT name FROM sqlite_schema WHERE type = ? AND name LIKE 'sync\_%' ESCAPE '\' ORDER BY name`, kind)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		out = append(out, n)
	}
	return out
}

func TestConfigureMigratesOldOutboxAndIsIdempotent(t *testing.T) {
	e := newSyncEnv(t)
	// The old per-tick design left these behind.
	e.exec(`
		CREATE TABLE sync_projects (local_id INTEGER PRIMARY KEY, record_id TEXT NOT NULL UNIQUE) STRICT;
		CREATE TABLE sync_ticks (ts INTEGER NOT NULL, observation_id INTEGER NOT NULL, record_id TEXT NOT NULL UNIQUE,
			duration INTEGER NOT NULL, PRIMARY KEY (ts, observation_id)) STRICT;
		CREATE TABLE sync_outbox (seq INTEGER PRIMARY KEY AUTOINCREMENT, record_id TEXT NOT NULL, kind TEXT NOT NULL) STRICT;
		INSERT INTO sync_outbox (record_id, kind) VALUES ('r', 'time');
		CREATE TRIGGER sync_project_create AFTER INSERT ON sync_projects BEGIN SELECT 1; END;
		CREATE TRIGGER sync_project_rename AFTER UPDATE OF name ON projects BEGIN SELECT 1; END;
		CREATE TRIGGER sync_project_delete AFTER DELETE ON projects BEGIN SELECT 1; END;
		CREATE TRIGGER sync_tick_insert AFTER INSERT ON ticks BEGIN INSERT INTO sync_outbox (record_id, kind) VALUES ('t', 'time'); END;
		CREATE TRIGGER sync_tick_retag AFTER UPDATE OF project_id ON ticks BEGIN SELECT 1; END;
		CREATE TRIGGER sync_tick_delete AFTER DELETE ON ticks BEGIN SELECT 1; END`)
	e.configure()
	want := []string{"sync_project_changed", "sync_tick_delete", "sync_tick_retag"}
	if got := objects(t, e, "trigger"); !slices.Equal(got, want) {
		t.Fatalf("triggers %v, want %v", got, want)
	}
	var outbox int
	if err := e.db.QueryRowContext(e.ctx, `SELECT count(*) FROM sync_outbox`).Scan(&outbox); err != nil || outbox != 1 {
		t.Fatalf("old outbox table touched: %d, %v", outbox, err)
	}
	// An insert no longer writes anything extra.
	e.ticks(1, 1, 100)
	if err := e.db.QueryRowContext(e.ctx, `SELECT count(*) FROM sync_outbox`).Scan(&outbox); err != nil || outbox != 1 {
		t.Fatalf("tick insert still queues an outbox row: %d, %v", outbox, err)
	}
	e.flush()
	e.exec(`UPDATE ticks SET project_id = 2`)
	e.exec(`INSERT INTO human_inputs VALUES (?, 's', '/x')`, hour0)
	wm, in, rev := e.progress()
	dirty := e.dirty()
	if len(dirty) != 1 || wm == 0 || rev == 0 {
		t.Fatalf("setup: dirty %v wm %d rev %d", dirty, wm, rev)
	}
	e.configure() // again, as on every daemon start
	wm2, in2, rev2 := e.progress()
	if wm2 != wm || in2 != in || rev2 != rev || !slices.Equal(e.dirty(), dirty) {
		t.Fatalf("reconfigure changed state: %d/%d/%d dirty %v", wm2, in2, rev2, e.dirty())
	}
	if got := objects(t, e, "trigger"); !slices.Equal(got, want) {
		t.Fatalf("triggers after reconfigure %v", got)
	}
	if n := e.flush(); n != 1 {
		t.Fatalf("dirty hour lost across restart, sent %d", n)
	}
}
