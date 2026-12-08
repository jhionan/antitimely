package syncserver

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"connectrpc.com/connect"
	v1 "github.com/rian/antitimely/internal/syncapi/v1"
)

// heartbeatEvery is how often an idle command stream is pinged; tests shorten it.
var heartbeatEvery = 20 * time.Second

const (
	defaultSyncTimeout = 30
	maxSyncTimeout     = 120
	// streamBuffer bounds commands queued for one slow stream. A full queue
	// means the device is stuck; the request stops waiting for it.
	streamBuffer = 8
)

// hub tracks the live command stream of each device and the sync requests
// currently waiting for acknowledgements. The zero value is ready to use.
type hub struct {
	mu       sync.Mutex
	closed   bool
	conns    map[string]*streamConn
	requests map[string]*syncRequest
}

// streamConn is one live WatchCommands stream.
type streamConn struct {
	device string
	ch     chan *v1.Command
	done   chan struct{}
	once   sync.Once
}

func (c *streamConn) end() { c.once.Do(func() { close(c.done) }) }

// syncRequest is one RequestSync call. All fields are guarded by hub.mu.
type syncRequest struct {
	awaiting  map[string]*streamConn // targets that still owe an ack
	acked     map[string]bool
	connected map[string]bool // targets with a live stream when requested
	done      chan struct{}   // closed once nothing is awaited
	finished  bool
}

func (r *syncRequest) settle() {
	if len(r.awaiting) == 0 && !r.finished {
		r.finished = true
		close(r.done)
	}
}

// register installs c as the device's stream, ending any previous one. It
// reports false when the service is closed.
func (h *hub) register(c *streamConn) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	if h.conns == nil {
		h.conns = map[string]*streamConn{}
	}
	if old := h.conns[c.device]; old != nil {
		old.end()
	}
	h.conns[c.device] = c
	return true
}

// unregister removes c and stops requests from waiting on it.
func (h *hub) unregister(c *streamConn) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conns[c.device] == c {
		delete(h.conns, c.device)
	}
	for _, r := range h.requests {
		if r.awaiting[c.device] == c {
			delete(r.awaiting, c.device)
			r.settle()
		}
	}
}

// Close ends every command stream and refuses new ones. It is safe to call more than once.
func (s *Service) Close() {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	s.hub.closed = true
	for _, c := range s.hub.conns {
		c.end()
	}
}

// WatchCommands holds a device's command stream open. A newer stream for the
// same device replaces this one. An initial heartbeat confirms registration.
func (s *Service) WatchCommands(ctx context.Context, req *connect.Request[v1.WatchCommandsRequest], stream *connect.ServerStream[v1.Command]) error {
	device, _, err := s.device(ctx, req.Header())
	if err != nil {
		return err
	}
	setDeadlines(ctx, time.Time{}) // authenticated and long-lived by design
	c := &streamConn{device: device, ch: make(chan *v1.Command, streamBuffer), done: make(chan struct{})}
	if !s.hub.register(c) {
		return connect.NewError(connect.CodeUnavailable, errors.New("server shutting down"))
	}
	defer s.hub.unregister(c)
	heartbeat := &v1.Command{Kind: &v1.Command_Heartbeat{Heartbeat: &v1.Heartbeat{}}}
	if err := stream.Send(heartbeat); err != nil {
		return err
	}
	ticker := time.NewTicker(heartbeatEvery)
	defer ticker.Stop()
	for {
		var cmd *v1.Command
		select {
		case <-ctx.Done():
			return nil
		case <-c.done:
			return nil
		case <-ticker.C:
			cmd = heartbeat
		case cmd = <-c.ch:
		}
		if err := stream.Send(cmd); err != nil {
			return err
		}
	}
}

type syncTarget struct {
	id, name string
	lastPush int64
}

func (s *Service) syncTargets(ctx context.Context, device, account string) ([]syncTarget, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT d.id, d.name, COALESCE(p.last_push_unix, 0)
		FROM devices d LEFT JOIN device_sync p ON p.device_id = d.id
		WHERE d.account_id = ? AND d.id <> ? AND d.revoked = 0
		ORDER BY d.name, d.id`, account, device)
	if err != nil {
		return nil, storageError(err)
	}
	defer rows.Close()
	var targets []syncTarget
	for rows.Next() {
		var t syncTarget
		if err := rows.Scan(&t.id, &t.name, &t.lastPush); err != nil {
			return nil, storageError(err)
		}
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		return nil, storageError(err)
	}
	return targets, nil
}

// RequestSync asks the caller's other devices to push now and waits for the
// connected ones to acknowledge, up to the timeout.
func (s *Service) RequestSync(ctx context.Context, req *connect.Request[v1.RequestSyncRequest]) (*connect.Response[v1.RequestSyncResponse], error) {
	device, account, err := s.device(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	timeout := clampSyncTimeout(req.Msg.TimeoutSeconds)
	// The body is fully read; bound the connection by this call's own wait.
	setDeadlines(ctx, time.Now().Add(timeout+syncDeadlineMargin))
	targets, err := s.syncTargets(ctx, device, account)
	if err != nil {
		return nil, err
	}

	id := newID()
	r := &syncRequest{
		awaiting:  map[string]*streamConn{},
		acked:     map[string]bool{},
		connected: map[string]bool{},
		done:      make(chan struct{}),
	}
	command := &v1.Command{Kind: &v1.Command_SyncNow{SyncNow: &v1.SyncNow{RequestId: id}}}
	s.hub.mu.Lock()
	for _, t := range targets {
		c := s.hub.conns[t.id]
		if c == nil {
			continue
		}
		r.connected[t.id] = true
		select {
		case c.ch <- command:
			r.awaiting[t.id] = c
		default: // stuck stream: report connected but do not wait for it
		}
	}
	if s.hub.requests == nil {
		s.hub.requests = map[string]*syncRequest{}
	}
	s.hub.requests[id] = r
	r.settle()
	s.hub.mu.Unlock()
	defer func() {
		s.hub.mu.Lock()
		delete(s.hub.requests, id)
		s.hub.mu.Unlock()
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-r.done:
	case <-timer.C:
	case <-ctx.Done():
		return nil, connect.NewError(connect.CodeCanceled, ctx.Err())
	}

	// Acks write device_sync before they count, so read last pushes afterwards.
	fresh, err := s.syncTargets(ctx, device, account)
	if err != nil {
		return nil, err
	}
	lastPush := make(map[string]int64, len(fresh))
	for _, t := range fresh {
		lastPush[t.id] = t.lastPush
	}
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	res := &v1.RequestSyncResponse{}
	for _, t := range targets {
		last, ok := lastPush[t.id]
		if !ok {
			last = t.lastPush
		}
		res.Devices = append(res.Devices, &v1.DeviceSyncStatus{
			DeviceId:     t.id,
			DeviceName:   t.name,
			Connected:    r.connected[t.id],
			Acked:        r.acked[t.id],
			LastPushUnix: last,
		})
	}
	return connect.NewResponse(res), nil
}

// AckSync records that the device finished pushing for a request. Unknown
// requests, and requests that never targeted this device, are ignored.
func (s *Service) AckSync(ctx context.Context, req *connect.Request[v1.AckSyncRequest]) (*connect.Response[v1.AckSyncResponse], error) {
	device, _, err := s.device(ctx, req.Header())
	if err != nil {
		return nil, err
	}
	id := req.Msg.RequestId
	if !s.awaitingAck(id, device) {
		return connect.NewResponse(&v1.AckSyncResponse{}), nil
	}
	if _, err := s.db.ExecContext(ctx, `
		INSERT INTO device_sync (device_id, last_push_unix) VALUES (?, ?)
		ON CONFLICT (device_id) DO UPDATE SET last_push_unix = excluded.last_push_unix`,
		device, s.now().Unix()); err != nil {
		return nil, storageError(err)
	}
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	if r := s.hub.requests[id]; r != nil && r.awaiting[device] != nil {
		r.acked[device] = true
		delete(r.awaiting, device)
		r.settle()
	}
	return connect.NewResponse(&v1.AckSyncResponse{}), nil
}

func (s *Service) awaitingAck(request, device string) bool {
	s.hub.mu.Lock()
	defer s.hub.mu.Unlock()
	r := s.hub.requests[request]
	return r != nil && r.awaiting[device] != nil
}

type writerKey struct{}

// syncDeadlineMargin is slack added to a RequestSync's own timeout before the
// connection deadline; tests shorten it.
var syncDeadlineMargin = 10 * time.Second

// withWriter makes the response writer reachable from handlers, which have no
// ResponseWriter of their own. It changes no deadline: the server's read and
// write timeouts keep guarding unauthenticated requests.
func withWriter(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), writerKey{}, w)))
	})
}

// setDeadlines sets the connection's read and write deadlines for the request
// in ctx; the zero time clears them. It is best effort: writers that cannot
// move deadlines (http.ErrNotSupported) keep the server's own.
func setDeadlines(ctx context.Context, deadline time.Time) {
	w, ok := ctx.Value(writerKey{}).(http.ResponseWriter)
	if !ok {
		return
	}
	rc := http.NewResponseController(w)
	for _, set := range []func(time.Time) error{rc.SetReadDeadline, rc.SetWriteDeadline} {
		if err := set(deadline); err != nil && !errors.Is(err, http.ErrNotSupported) {
			slog.Warn("could not set connection deadline", "error", err)
		}
	}
}

// clampSyncTimeout maps a requested RequestSync timeout in seconds to the wait
// used: 0 means 30 s, anything else is limited to 1..120 s.
func clampSyncTimeout(seconds int32) time.Duration {
	if seconds == 0 {
		seconds = defaultSyncTimeout
	}
	return time.Duration(min(max(seconds, 1), maxSyncTimeout)) * time.Second
}
