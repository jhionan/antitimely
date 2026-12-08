package syncserver

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/rian/antitimely/internal/syncapi/v1"
	"github.com/rian/antitimely/internal/syncapi/v1/syncv1connect"
)

func setHeartbeat(t *testing.T, d time.Duration) {
	t.Helper()
	old := heartbeatEvery
	heartbeatEvery = d
	t.Cleanup(func() { heartbeatEvery = old })
}

// watcher is a live WatchCommands stream whose messages are pumped into a channel.
type watcher struct {
	msgs   chan *v1.Command
	closed chan error
	cancel context.CancelFunc
}

func watch(t *testing.T, client syncv1connect.SyncServiceClient, device *v1.RegisterDeviceResponse) *watcher {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	stream, err := client.WatchCommands(ctx, authorized(&v1.WatchCommandsRequest{}, device.Token))
	if err != nil {
		t.Fatal(err)
	}
	w := &watcher{msgs: make(chan *v1.Command, 256), closed: make(chan error, 1), cancel: cancel}
	go func() {
		defer stream.Close()
		for stream.Receive() {
			w.msgs <- stream.Msg()
		}
		w.closed <- stream.Err()
	}()
	// The first message proves the server registered the stream.
	select {
	case <-w.msgs:
	case err := <-w.closed:
		t.Fatalf("stream ended before first message: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("no initial message on command stream")
	}
	return w
}

func (w *watcher) nextSyncNow(t *testing.T) string {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case m := <-w.msgs:
			if s := m.GetSyncNow(); s != nil {
				return s.RequestId
			}
		case <-deadline:
			t.Fatal("no SyncNow received")
		}
	}
}

func (e *activityEnv) ack(client syncv1connect.SyncServiceClient, device *v1.RegisterDeviceResponse, id string) error {
	_, err := client.AckSync(e.ctx, authorized(&v1.AckSyncRequest{RequestId: id}, device.Token))
	return err
}

func (e *activityEnv) request(client syncv1connect.SyncServiceClient, device *v1.RegisterDeviceResponse, timeout int32) (*v1.RequestSyncResponse, error) {
	res, err := client.RequestSync(e.ctx, authorized(&v1.RequestSyncRequest{TimeoutSeconds: timeout}, device.Token))
	if err != nil {
		return nil, err
	}
	return res.Msg, nil
}

func statusOf(t *testing.T, res *v1.RequestSyncResponse, device string) *v1.DeviceSyncStatus {
	t.Helper()
	for _, d := range res.Devices {
		if d.DeviceId == device {
			return d
		}
	}
	t.Fatalf("no status for device %s in %v", device, res.Devices)
	return nil
}

// limitedClient serves svc behind http.Server timeouts like the production server.
func limitedClient(t *testing.T, svc *Service, limit time.Duration) syncv1connect.SyncServiceClient {
	t.Helper()
	host := limitedHost(t, svc, limit)
	return syncv1connect.NewSyncServiceClient(host.Client(), host.URL)
}

func limitedHost(t *testing.T, svc *Service, limit time.Duration) *httptest.Server {
	t.Helper()
	host := httptest.NewUnstartedServer(svc.Handler())
	host.Config.WriteTimeout = limit
	host.Config.ReadTimeout = limit
	host.Start()
	t.Cleanup(host.Close)
	return host
}

func TestWatchCommandsReceivesSyncNowAndHeartbeat(t *testing.T) {
	setHeartbeat(t, 50*time.Millisecond)
	e := newActivityEnv(t)
	w := watch(t, e.client, e.b)
	select {
	case m := <-w.msgs:
		if m.GetHeartbeat() == nil {
			t.Fatalf("expected heartbeat, got %v", m)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no heartbeat")
	}
	go func() {
		id := w.nextSyncNow(t)
		if err := e.ack(e.client, e.b, id); err != nil {
			t.Error(err)
		}
	}()
	res, err := e.request(e.client, e.a, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Devices) != 1 {
		t.Fatalf("devices = %v", res.Devices)
	}
	st := statusOf(t, res, e.b.DeviceId)
	if !st.Connected || !st.Acked || st.DeviceName != "b" || st.LastPushUnix != 5000 {
		t.Fatalf("status = %v", st)
	}
}

func TestRequestSyncOfflineDevice(t *testing.T) {
	e := newActivityEnv(t)
	if err := e.push(e.b, &v1.PushActivityRequest{}); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res, err := e.request(e.client, e.a, 30)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 2*time.Second {
		t.Fatalf("waited %v for an offline device", time.Since(start))
	}
	st := statusOf(t, res, e.b.DeviceId)
	if st.Connected || st.Acked || st.LastPushUnix != 5000 {
		t.Fatalf("status = %v", st)
	}
}

func TestRequestSyncNeverPushedDevice(t *testing.T) {
	e := newActivityEnv(t)
	res, err := e.request(e.client, e.a, 0)
	if err != nil {
		t.Fatal(err)
	}
	if st := statusOf(t, res, e.b.DeviceId); st.LastPushUnix != 0 {
		t.Fatalf("status = %v", st)
	}
}

func TestRequestSyncTimeout(t *testing.T) {
	e := newActivityEnv(t)
	watch(t, e.client, e.b)
	start := time.Now()
	res, err := e.request(e.client, e.a, 1)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 900*time.Millisecond || d > 3*time.Second {
		t.Fatalf("waited %v", d)
	}
	st := statusOf(t, res, e.b.DeviceId)
	if !st.Connected || st.Acked {
		t.Fatalf("status = %v", st)
	}
}

func TestStreamSurvivesServerWriteTimeout(t *testing.T) {
	setHeartbeat(t, 100*time.Millisecond)
	e := newActivityEnv(t)
	client := limitedClient(t, e.svc, 300*time.Millisecond)
	w := watch(t, client, e.b)
	beats := 0
	deadline := time.After(1 * time.Second)
loop:
	for {
		select {
		case m := <-w.msgs:
			if m.GetHeartbeat() != nil {
				beats++
			}
		case err := <-w.closed:
			t.Fatalf("stream ended after %d beats: %v", beats, err)
		case <-deadline:
			break loop
		}
	}
	if beats < 8 {
		t.Fatalf("heartbeats = %d", beats)
	}
}

func TestRequestSyncSurvivesWriteTimeout(t *testing.T) {
	e := newActivityEnv(t)
	client := limitedClient(t, e.svc, 300*time.Millisecond)
	w := watch(t, client, e.b)
	go func() {
		id := w.nextSyncNow(t)
		time.Sleep(700 * time.Millisecond)
		if err := e.ack(client, e.b, id); err != nil {
			t.Error(err)
		}
	}()
	res, err := e.request(client, e.a, 5)
	if err != nil {
		t.Fatal(err)
	}
	if st := statusOf(t, res, e.b.DeviceId); !st.Connected || !st.Acked {
		t.Fatalf("status = %v", st)
	}
}

func TestWatchReplacedConnection(t *testing.T) {
	e := newActivityEnv(t)
	first := watch(t, e.client, e.b)
	second := watch(t, e.client, e.b)
	select {
	case <-first.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("first stream was not ended by replacement")
	}
	// The replacement is the live one.
	go func() {
		id := second.nextSyncNow(t)
		_ = e.ack(e.client, e.b, id)
	}()
	res, err := e.request(e.client, e.a, 5)
	if err != nil {
		t.Fatal(err)
	}
	if st := statusOf(t, res, e.b.DeviceId); !st.Acked {
		t.Fatalf("status = %v", st)
	}
}

func TestRequestSyncReturnsEarlyWhenTargetDisconnects(t *testing.T) {
	e := newActivityEnv(t)
	w := watch(t, e.client, e.b)
	go func() {
		w.nextSyncNow(t)
		w.cancel()
	}()
	start := time.Now()
	res, err := e.request(e.client, e.a, 30)
	if err != nil {
		t.Fatal(err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatalf("waited %v after target disconnected", time.Since(start))
	}
	if st := statusOf(t, res, e.b.DeviceId); st.Acked {
		t.Fatalf("status = %v", st)
	}
}

func TestAckSyncIgnoresUnknownAndForeignRequests(t *testing.T) {
	e := newActivityEnv(t)
	// Unknown id is accepted silently and does not touch device_sync.
	if err := e.ack(e.client, e.b, "nope"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM device_sync`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("device_sync rows = %d, %v", n, err)
	}
	// A request's initiator is not a target: its own ack must not count.
	wb := watch(t, e.client, e.b)
	done := make(chan *v1.RequestSyncResponse, 1)
	go func() {
		res, err := e.request(e.client, e.a, 1)
		if err != nil {
			t.Error(err)
		}
		done <- res
	}()
	id := wb.nextSyncNow(t)
	if err := e.ack(e.client, e.a, id); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if st := statusOf(t, res, e.b.DeviceId); st.Acked {
		t.Fatalf("foreign ack counted: %v", st)
	}
	if err := e.db.QueryRow(`SELECT COUNT(*) FROM device_sync WHERE device_id = ?`, e.a.DeviceId).Scan(&n); err != nil || n != 0 {
		t.Fatalf("foreign ack wrote device_sync: %d, %v", n, err)
	}
}

func TestCommandsRequireDeviceToken(t *testing.T) {
	e := newActivityEnv(t)
	bad := &v1.RegisterDeviceResponse{Token: "0123456789012345678901234x"}
	if _, err := e.request(e.client, bad, 1); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("RequestSync err = %v", err)
	}
	if err := e.ack(e.client, bad, "x"); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("AckSync err = %v", err)
	}
	stream, err := e.client.WatchCommands(e.ctx, authorized(&v1.WatchCommandsRequest{}, bad.Token))
	if err == nil {
		for stream.Receive() {
		}
		err = stream.Err()
	}
	if connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("WatchCommands err = %v", err)
	}
}

func TestCloseEndsStreams(t *testing.T) {
	e := newActivityEnv(t)
	w := watch(t, e.client, e.b)
	e.svc.Close()
	select {
	case <-w.closed:
	case <-time.After(3 * time.Second):
		t.Fatal("stream survived Close")
	}
}

func TestRequestSyncTargetsOnlyOwnLiveDevices(t *testing.T) {
	e := newActivityEnv(t)
	stranger, err := e.svc.CreateAccount(e.ctx, "stranger")
	if err != nil {
		t.Fatal(err)
	}
	other, err := e.client.RegisterDevice(e.ctx, authorized(&v1.RegisterDeviceRequest{Name: "other"}, stranger))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.db.Exec(`UPDATE devices SET revoked = 1 WHERE id = ?`, e.b.DeviceId); err != nil {
		t.Fatal(err)
	}
	res, err := e.request(e.client, e.a, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Devices) != 0 {
		t.Fatalf("devices = %v (stranger %s)", res.Devices, other.Msg.DeviceId)
	}
}

// An unauthenticated client that trickles a request body must be cut off by
// the server's own timeouts: the deadlines are only cleared after auth.
func TestUnauthenticatedLongLivedRequestsHitServerTimeouts(t *testing.T) {
	e := newActivityEnv(t)
	host := limitedHost(t, e.svc, 300*time.Millisecond)
	for _, procedure := range []string{syncv1connect.SyncServiceWatchCommandsProcedure, syncv1connect.SyncServiceRequestSyncProcedure} {
		t.Run(strings.TrimPrefix(procedure, "/antitimely.sync.v1.SyncService/"), func(t *testing.T) {
			conn, err := net.Dial("tcp", host.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer conn.Close()
			// Headers promise a 100-byte body; only one byte ever arrives.
			if _, err := io.WriteString(conn, "POST "+procedure+" HTTP/1.1\r\nHost: x\r\nContent-Type: application/connect+json\r\nContent-Length: 100\r\n\r\n{"); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			conn.SetReadDeadline(start.Add(5 * time.Second))
			_, err = io.Copy(io.Discard, conn)
			if ne, ok := err.(net.Error); ok && ne.Timeout() {
				t.Fatalf("connection still open after %v", time.Since(start))
			}
			if d := time.Since(start); d > 2*time.Second {
				t.Fatalf("server took %v to cut the connection", d)
			}
		})
	}
}

func TestRequestSyncBoundedByTimeoutPlusMargin(t *testing.T) {
	old := syncDeadlineMargin
	syncDeadlineMargin = 300 * time.Millisecond
	t.Cleanup(func() { syncDeadlineMargin = old })
	e := newActivityEnv(t)
	client := limitedClient(t, e.svc, 300*time.Millisecond)
	watch(t, client, e.b) // connected, never acks
	start := time.Now()
	res, err := e.request(client, e.a, 1)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d < 900*time.Millisecond || d > 2*time.Second {
		t.Fatalf("waited %v", d)
	}
	if st := statusOf(t, res, e.b.DeviceId); !st.Connected || st.Acked {
		t.Fatalf("status = %v", st)
	}
}

type deadlineRecorder struct {
	http.ResponseWriter
	read, write []time.Time
}

func (d *deadlineRecorder) SetReadDeadline(t time.Time) error { d.read = append(d.read, t); return nil }
func (d *deadlineRecorder) SetWriteDeadline(t time.Time) error {
	d.write = append(d.write, t)
	return nil
}

func TestDeadlinesMovedOnlyByHandlersAfterAuth(t *testing.T) {
	rec := &deadlineRecorder{ResponseWriter: httptest.NewRecorder()}
	var seen context.Context
	withWriter(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) { seen = r.Context() })).
		ServeHTTP(rec, httptest.NewRequest("POST", syncv1connect.SyncServiceWatchCommandsProcedure, nil))
	if len(rec.read)+len(rec.write) != 0 {
		t.Fatalf("wrapper moved deadlines: %v %v", rec.read, rec.write)
	}
	limit := time.Now().Add(time.Minute)
	setDeadlines(seen, limit)
	setDeadlines(seen, time.Time{})
	if len(rec.read) != 2 || len(rec.write) != 2 || !rec.read[0].Equal(limit) || !rec.write[0].Equal(limit) || !rec.read[1].IsZero() || !rec.write[1].IsZero() {
		t.Fatalf("deadlines = %v %v", rec.read, rec.write)
	}
	setDeadlines(context.Background(), limit) // no writer in context: no-op
}

func TestClampSyncTimeout(t *testing.T) {
	for _, tc := range []struct {
		in   int32
		want time.Duration
	}{
		{0, 30 * time.Second},
		{-5, time.Second},
		{1, time.Second},
		{45, 45 * time.Second},
		{120, 120 * time.Second},
		{121, 120 * time.Second},
		{1 << 30, 120 * time.Second},
	} {
		if got := clampSyncTimeout(tc.in); got != tc.want {
			t.Errorf("clampSyncTimeout(%d) = %v, want %v", tc.in, got, tc.want)
		}
	}
}
