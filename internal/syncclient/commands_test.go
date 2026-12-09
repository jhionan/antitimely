package syncclient_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/rian/antitimely/internal/syncapi/v1"
	"github.com/rian/antitimely/internal/syncapi/v1/syncv1connect"
	"github.com/rian/antitimely/internal/syncclient"
	"github.com/rian/antitimely/internal/syncserver"
)

// pairEnv is one account with two registered devices (laptop and desktop), a
// local database for each, and a restartable in-process server.
type pairEnv struct {
	t      *testing.T
	ctx    context.Context
	remote *sql.DB
	token  string
	addr   string
	url    string

	mu       sync.Mutex
	srv      *http.Server
	svc      *syncserver.Service
	pushAt   []time.Time
	failPush atomic.Bool
	// spansAtAck records how many of desktop's spans the server held each
	// time the desktop's AckSync arrived.
	spansAtAck []int

	a, b *pairDevice
}

type pairDevice struct {
	id, name string
	db       *sql.DB
	worker   *syncclient.Worker
}

func newPairEnv(t *testing.T) *pairEnv {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	t.Cleanup(cancel)
	e := &pairEnv{t: t, ctx: ctx}
	dir := t.TempDir()
	remote, err := syncserver.Open(ctx, filepath.Join(dir, "remote.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { remote.Close() })
	e.remote = remote
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	e.addr = ln.Addr().String()
	e.url = "http://" + e.addr
	e.serve(ln)
	t.Cleanup(e.stop)
	e.token, err = e.svc.CreateAccount(ctx, "owner")
	if err != nil {
		t.Fatal(err)
	}
	e.a = e.device(dir, "laptop")
	e.b = e.device(dir, "desktop")
	return e
}

// serve starts a fresh Service on ln.
func (e *pairEnv) serve(ln net.Listener) {
	svc := syncserver.New(e.remote)
	handler := svc.Handler()
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case syncv1connect.SyncServicePushActivityProcedure:
			e.mu.Lock()
			e.pushAt = append(e.pushAt, time.Now())
			e.mu.Unlock()
			if e.failPush.Load() {
				io.Copy(io.Discard, r.Body)
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
		case syncv1connect.SyncServiceAckSyncProcedure:
			var n int
			e.remote.QueryRow(`SELECT COUNT(*) FROM activity_spans WHERE device_id = ?`, e.b.id).Scan(&n)
			e.mu.Lock()
			e.spansAtAck = append(e.spansAtAck, n)
			e.mu.Unlock()
		}
		handler.ServeHTTP(w, r)
	})}
	e.mu.Lock()
	e.srv, e.svc = srv, svc
	e.mu.Unlock()
	go srv.Serve(ln)
}

func (e *pairEnv) stop() {
	e.mu.Lock()
	srv, svc := e.srv, e.svc
	e.mu.Unlock()
	svc.Close()
	srv.Close()
}

// restart replaces the server with a new one on the same address.
func (e *pairEnv) restart() {
	e.t.Helper()
	e.stop()
	var ln net.Listener
	var err error
	for range 100 {
		if ln, err = net.Listen("tcp", e.addr); err == nil {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err != nil {
		e.t.Fatal(err)
	}
	e.serve(ln)
}

func (e *pairEnv) pushTimes() []time.Time {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]time.Time(nil), e.pushAt...)
}

func (e *pairEnv) device(dir, name string) *pairDevice {
	e.t.Helper()
	reg, err := syncclient.NewClient(e.url).RegisterDevice(e.ctx, syncclient.Authorize(connect.NewRequest(&v1.RegisterDeviceRequest{Name: name}), e.token))
	if err != nil {
		e.t.Fatal(err)
	}
	credential, err := json.Marshal(syncclient.DeviceCredential{DeviceID: reg.Msg.DeviceId, Token: reg.Msg.Token})
	if err != nil {
		e.t.Fatal(err)
	}
	tokFile := filepath.Join(dir, name+".json")
	if err := os.WriteFile(tokFile, credential, 0o600); err != nil {
		e.t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, name+".sqlite"))
	if err != nil {
		e.t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	e.t.Cleanup(func() { db.Close() })
	schema, err := os.ReadFile("../../schema.sql")
	if err != nil {
		e.t.Fatal(err)
	}
	d := &pairDevice{id: reg.Msg.DeviceId, name: name, db: db}
	d.exec(e, string(schema))
	d.exec(e, `
		INSERT INTO companies (id, name, created_at) VALUES (1, 'BClouder', 1);
		INSERT INTO projects (id, name, company_id, created_at) VALUES (1, 'P1', 1, 1);
		INSERT INTO observations (id, source, cwd, window_title, first_seen) VALUES (1, 'focus', 'x', 'y', 1)`)
	d.worker, err = syncclient.Configure(e.ctx, db, syncclient.Config{Endpoint: e.url, TokenFile: tokFile}, 5)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

func (d *pairDevice) exec(e *pairEnv, q string, args ...any) {
	e.t.Helper()
	if _, err := d.db.ExecContext(e.ctx, q, args...); err != nil {
		e.t.Fatal(err)
	}
}

// tick adds one BClouder tick at hour0+offset.
func (d *pairDevice) tick(e *pairEnv, offset int64) {
	e.t.Helper()
	d.exec(e, `INSERT INTO ticks VALUES (?, 1, 1)`, hour0+offset)
}

// run starts the worker's Run and returns a function that cancels it and waits.
func (e *pairEnv) run(d *pairDevice) (stop func()) {
	ctx, cancel := context.WithCancel(e.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		d.worker.Run(ctx)
	}()
	var once sync.Once
	stop = func() {
		once.Do(func() {
			cancel()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				e.t.Error("Run did not return after cancel")
			}
		})
	}
	e.t.Cleanup(stop)
	return stop
}

func (e *pairEnv) spanCount(d *pairDevice) int {
	e.t.Helper()
	var n int
	if err := e.remote.QueryRow(`SELECT COUNT(*) FROM activity_spans WHERE device_id = ?`, d.id).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

// untilAcked asks a for a sync until b acknowledges, tolerating the moment
// before b's stream is registered.
func (e *pairEnv) untilAcked(a, b *pairDevice) []syncclient.DeviceStatus {
	e.t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		got, err := a.worker.RequestSync(e.ctx, time.Second)
		if err == nil {
			for _, s := range got {
				if s.DeviceID == b.id && s.Acked {
					return got
				}
			}
		}
		if time.Now().After(deadline) {
			e.t.Fatalf("device %s never acked; last result %v, err %v", b.name, got, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

var _ syncclient.Peer = (*syncclient.Worker)(nil)

func TestRunFlushesOnInterval(t *testing.T) {
	syncclient.SetTimings(t, syncclient.Timings{FirstFlush: 50 * time.Millisecond})
	e := newPairEnv(t)
	e.b.worker.SetFlushEvery(300 * time.Millisecond)
	e.b.tick(e, 0)
	e.run(e.b)

	waitPushes := func(n int) time.Time {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for {
			if ts := e.pushTimes(); len(ts) >= n {
				return ts[n-1]
			}
			if time.Now().After(deadline) {
				t.Fatalf("push %d never arrived", n)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	first := waitPushes(1)
	e.b.tick(e, 7200) // a new hour, so the next flush has something to send
	second := waitPushes(2)
	if gap := second.Sub(first); gap < 200*time.Millisecond || gap > 1500*time.Millisecond {
		t.Fatalf("second flush came %v after the first, want about 300ms", gap)
	}
	if n := len(e.pushTimes()); n != 2 {
		t.Fatalf("%d pushes, want 2", n)
	}
}

func TestSyncNowFlushesThenAcks(t *testing.T) {
	syncclient.SetTimings(t, syncclient.Timings{FirstFlush: time.Hour})
	e := newPairEnv(t)
	e.b.tick(e, 0)
	e.b.tick(e, 5)
	e.run(e.b)
	got := e.untilAcked(e.a, e.b)
	if len(got) != 1 || got[0].DeviceID != e.b.id || got[0].Name != "desktop" || !got[0].Connected || got[0].LastPushUnix == 0 {
		t.Fatalf("status %+v", got)
	}
	e.mu.Lock()
	acks := append([]int(nil), e.spansAtAck...)
	e.mu.Unlock()
	if len(acks) == 0 || acks[0] == 0 {
		t.Fatalf("server held %v of the desktop's spans when it acked, want its new ticks first", acks)
	}
}

func TestSyncNowWithNothingToSendStillAcks(t *testing.T) {
	syncclient.SetTimings(t, syncclient.Timings{FirstFlush: time.Hour})
	e := newPairEnv(t)
	e.run(e.b)
	e.untilAcked(e.a, e.b)
}

func TestSyncNowDoesNotAckFailedFlush(t *testing.T) {
	syncclient.SetTimings(t, syncclient.Timings{FirstFlush: time.Hour})
	e := newPairEnv(t)
	e.b.tick(e, 0)
	e.failPush.Store(true)
	e.run(e.b)
	deadline := time.Now().Add(10 * time.Second)
	for {
		got, err := e.a.worker.RequestSync(e.ctx, time.Second)
		if err != nil {
			t.Fatal(err)
		}
		if got[0].Acked {
			t.Fatalf("desktop acked although its push failed: %+v", got)
		}
		if got[0].Connected {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("desktop never connected")
		}
		time.Sleep(20 * time.Millisecond)
	}
	e.mu.Lock()
	acks := len(e.spansAtAck)
	e.mu.Unlock()
	if acks != 0 {
		t.Fatalf("%d acks sent after failed flushes", acks)
	}
	e.failPush.Store(false)
	e.untilAcked(e.a, e.b)
	if e.spanCount(e.b) == 0 {
		t.Fatal("ticks never reached the server")
	}
}

func TestStreamReconnectsAfterServerRestart(t *testing.T) {
	syncclient.SetTimings(t, syncclient.Timings{FirstFlush: time.Hour, ReconnectMin: 20 * time.Millisecond, ReconnectMax: 100 * time.Millisecond})
	e := newPairEnv(t)
	e.run(e.b)
	e.untilAcked(e.a, e.b)
	e.restart()
	e.b.tick(e, 0)
	e.untilAcked(e.a, e.b)
	if e.spanCount(e.b) == 0 {
		t.Fatal("sync after restart did not upload the new tick")
	}
}

// fakeServer is a SyncService whose command stream the test scripts.
type fakeServer struct {
	syncv1connect.UnimplementedSyncServiceHandler
	connects  atomic.Int32
	cancelled atomic.Int32
	heartbeat time.Duration // 0: one initial message, then silence
	delay     time.Duration // added to RequestSync
}

func (f *fakeServer) WatchCommands(ctx context.Context, _ *connect.Request[v1.WatchCommandsRequest], stream *connect.ServerStream[v1.Command]) error {
	f.connects.Add(1)
	defer f.cancelled.Add(1)
	hb := &v1.Command{Kind: &v1.Command_Heartbeat{Heartbeat: &v1.Heartbeat{}}}
	if err := stream.Send(hb); err != nil {
		return err
	}
	var tick <-chan time.Time
	if f.heartbeat > 0 {
		t := time.NewTicker(f.heartbeat)
		defer t.Stop()
		tick = t.C
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-tick:
			if err := stream.Send(hb); err != nil {
				return err
			}
		}
	}
}

func (f *fakeServer) RequestSync(ctx context.Context, _ *connect.Request[v1.RequestSyncRequest]) (*connect.Response[v1.RequestSyncResponse], error) {
	select {
	case <-time.After(f.delay):
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return connect.NewResponse(&v1.RequestSyncResponse{Devices: []*v1.DeviceSyncStatus{{DeviceId: "x", DeviceName: "x", Connected: true, Acked: true}}}), nil
}

func (f *fakeServer) Health(ctx context.Context, _ *connect.Request[v1.HealthRequest]) (*connect.Response[v1.HealthResponse], error) {
	time.Sleep(f.delay)
	return connect.NewResponse(&v1.HealthResponse{}), nil
}

func serveFake(t *testing.T, f *fakeServer) string {
	t.Helper()
	path, h := syncv1connect.NewSyncServiceHandler(f)
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewServer(mux)
	t.Cleanup(func() { srv.CloseClientConnections(); srv.Close() })
	return srv.URL
}

// fakeWorker configures a worker (with its own empty database) against url.
func fakeWorker(t *testing.T, url string) *syncclient.Worker {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	cred, _ := json.Marshal(syncclient.DeviceCredential{DeviceID: "0123456789abcdef0123456789abcdef", Token: "ABCDEFGHIJKLMNOPQRSTUVWXYZ"})
	tokFile := filepath.Join(dir, "d.json")
	if err := os.WriteFile(tokFile, cred, 0o600); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(dir, "l.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	schema, err := os.ReadFile("../../schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, string(schema)); err != nil {
		t.Fatal(err)
	}
	w, err := syncclient.Configure(ctx, db, syncclient.Config{Endpoint: url, TokenFile: tokFile}, 5)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func runWorker(t *testing.T, w *syncclient.Worker) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { defer close(done); w.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("Run did not return after cancel")
		}
	})
}

func waitFor(t *testing.T, what string, within time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestSilentStreamIsDroppedAfterIdle(t *testing.T) {
	syncclient.SetTimings(t, syncclient.Timings{FirstFlush: time.Hour, StreamIdle: 200 * time.Millisecond, ReconnectMin: 10 * time.Millisecond, ReconnectMax: 50 * time.Millisecond})
	f := &fakeServer{}
	runWorker(t, fakeWorker(t, serveFake(t, f)))
	waitFor(t, "a second connection after the silent one was dropped", 5*time.Second, func() bool { return f.connects.Load() >= 2 })
	if f.cancelled.Load() < 1 {
		t.Fatal("the silent stream was never closed")
	}
}

func TestHeartbeatsKeepStreamAlive(t *testing.T) {
	syncclient.SetTimings(t, syncclient.Timings{FirstFlush: time.Hour, StreamIdle: 300 * time.Millisecond, ReconnectMin: 10 * time.Millisecond, ReconnectMax: 50 * time.Millisecond})
	f := &fakeServer{heartbeat: 50 * time.Millisecond}
	runWorker(t, fakeWorker(t, serveFake(t, f)))
	waitFor(t, "first connection", 5*time.Second, func() bool { return f.connects.Load() == 1 })
	time.Sleep(900 * time.Millisecond)
	if n := f.connects.Load(); n != 1 {
		t.Fatalf("%d connections, want the one stream kept alive by heartbeats", n)
	}
}

func TestWatchSurvivesLongerThanHTTPClientTimeout(t *testing.T) {
	syncclient.SetTimings(t, syncclient.Timings{UnaryTimeout: 300 * time.Millisecond})
	f := &fakeServer{heartbeat: 100 * time.Millisecond, delay: 700 * time.Millisecond}
	url := serveFake(t, f)

	// The stream client has no overall timeout: heartbeats still arrive after 1 s.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stream, err := syncclient.NewStreamClient(url).WatchCommands(ctx, connect.NewRequest(&v1.WatchCommandsRequest{}))
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	received := 0
	for stream.Receive() {
		received++
		if time.Since(start) > 1200*time.Millisecond {
			break
		}
	}
	if time.Since(start) <= 1200*time.Millisecond {
		t.Fatalf("stream ended after %v with %d messages: %v", time.Since(start), received, stream.Err())
	}
	stream.Close()

	// The regular client keeps the short total timeout, for streams and unary calls alike.
	if _, err := syncclient.NewClient(url).Health(context.Background(), connect.NewRequest(&v1.HealthRequest{})); err == nil {
		t.Fatal("a unary call outlasting the client timeout succeeded")
	}
	short, err := syncclient.NewClient(url).WatchCommands(context.Background(), connect.NewRequest(&v1.WatchCommandsRequest{}))
	if err == nil {
		defer short.Close()
		for short.Receive() {
		}
		err = short.Err()
	}
	if err == nil {
		t.Fatal("regular client held a stream open past its timeout")
	}

	// RequestSync rides the no-timeout transport, bounded by the caller's context instead.
	w := fakeWorker(t, url)
	rctx, rcancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer rcancel()
	got, err := w.RequestSync(rctx, time.Second)
	if err != nil || len(got) != 1 || !got[0].Acked {
		t.Fatalf("RequestSync = %+v, %v", got, err)
	}
	cctx, ccancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer ccancel()
	if _, err := w.RequestSync(cctx, time.Second); err == nil || !errors.Is(err, context.DeadlineExceeded) && connect.CodeOf(err) != connect.CodeDeadlineExceeded && connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("RequestSync ignored the caller's deadline: %v", err)
	}
}

func TestRunFinalFlushOnShutdown(t *testing.T) {
	syncclient.SetTimings(t, syncclient.Timings{FirstFlush: time.Hour})
	e := newPairEnv(t)
	e.b.tick(e, 0)
	stop := e.run(e.b)
	time.Sleep(100 * time.Millisecond)
	if n := e.spanCount(e.b); n != 0 {
		t.Fatalf("%d spans before shutdown, want none", n)
	}
	stop()
	if e.spanCount(e.b) == 0 {
		t.Fatal("pending ticks did not reach the server on shutdown")
	}
}

func TestActivityReturnsOtherDevicesOnly(t *testing.T) {
	e := newPairEnv(t)
	for _, off := range []int64{0, 5, 10, 600} {
		e.a.tick(e, off)
		e.b.tick(e, off+1000)
	}
	e.a.exec(e, `INSERT INTO observations (id, source, cwd, window_title, first_seen) VALUES (2, 'focus', 'z', 'z', 1)`)
	e.b.exec(e, `INSERT INTO observations (id, source, cwd, window_title, first_seen) VALUES (2, 'focus', 'z', 'z', 1)`)
	e.b.exec(e, `INSERT INTO ticks VALUES (?, 2, NULL)`, hour0+3000)
	for _, d := range []*pairDevice{e.a, e.b} {
		if _, err := d.worker.Flush(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	got, err := e.a.worker.Activity(e.ctx, "BClouder", hour0, hour0+3600, hour0, syncclient.LateQuery{BeforeUnix: hour0 + 3600, ChangedAfterUnix: 0})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("%d devices, want only the other one: %+v", len(got), got)
	}
	d := got[0]
	if d.DeviceID != e.b.id || d.Name != "desktop" {
		t.Fatalf("device %+v", d)
	}
	if len(d.Spans) != 2 || d.Spans[0].Start != hour0+1000 || d.Spans[0].End != hour0+1015 || d.Spans[1].Start != hour0+1600 || d.Spans[1].End != hour0+1605 {
		t.Fatalf("spans %+v", d.Spans)
	}
	if d.UntaggedSeconds != 5 {
		t.Fatalf("untagged %d, want 5", d.UntaggedSeconds)
	}
	if d.LateSeconds != 20 {
		t.Fatalf("late %d, want 20 (every span was uploaded after changed_unix 0)", d.LateSeconds)
	}
	if got[0].Inputs != nil && len(got[0].Inputs) != 0 {
		t.Fatalf("inputs %v", got[0].Inputs)
	}
}

func TestActivityCarriesRetiredOtherCompaniesAndInputWindow(t *testing.T) {
	e := newPairEnv(t)
	e.b.exec(e, `INSERT INTO companies (id, name, created_at) VALUES (2, 'Other', 1)`)
	e.b.exec(e, `INSERT INTO projects (id, name, company_id, created_at) VALUES (2, 'p2', 2, 1)`)
	e.b.tick(e, 1000)
	e.b.exec(e, `INSERT INTO ticks VALUES (?, 1, 2)`, hour0+2000)
	e.b.exec(e, `INSERT INTO ticks VALUES (?, 1, 2)`, hour0+2005)
	e.b.worker.SetInputCompany(func(string, string) string { return "BClouder" })
	e.b.exec(e, `INSERT INTO human_inputs VALUES (?, 's1', '/x'), (?, 's2', '/x')`, hour0-100, hour0+100)
	if _, err := e.b.worker.Flush(e.ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := e.remote.ExecContext(e.ctx, `UPDATE devices SET revoked = 1 WHERE id = ?`, e.b.id); err != nil {
		t.Fatal(err)
	}
	got, err := e.a.worker.Activity(e.ctx, "BClouder", hour0, hour0+3600, hour0-3600, syncclient.LateQuery{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || !got[0].Retired {
		t.Fatalf("devices %+v, want the revoked device flagged retired", got)
	}
	if len(got[0].Inputs) != 2 || got[0].Inputs[0] != hour0-100 {
		t.Fatalf("inputs %v, want both (input window widened)", got[0].Inputs)
	}
	if len(got[0].OtherCompanies) != 1 || got[0].OtherCompanies[0] != (syncclient.CompanySeconds{Company: "Other", Seconds: 10}) {
		t.Fatalf("other companies %+v", got[0].OtherCompanies)
	}
	got, err = e.a.worker.Activity(e.ctx, "BClouder", hour0, hour0+3600, hour0, syncclient.LateQuery{})
	if err != nil || len(got[0].Inputs) != 1 {
		t.Fatalf("inputs %v (%v), want only the one inside the window", got[0].Inputs, err)
	}
}

func TestDeviceID(t *testing.T) {
	e := newPairEnv(t)
	if e.a.worker.DeviceID() != e.a.id {
		t.Fatalf("DeviceID %q, want %q", e.a.worker.DeviceID(), e.a.id)
	}
}
