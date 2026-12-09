package syncclient

import (
	"context"
	"database/sql"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/rian/antitimely/internal/syncapi/v1/syncv1connect"
)

//go:embed activity.sql
var schema string

type DeviceCredential struct {
	DeviceID string `json:"device_id"`
	Token    string `json:"token"`
}

// Config selects the sync server and credential. Interval is how often the
// worker flushes; zero means five minutes and anything outside 15 s to 1 h is
// an error.
type Config struct {
	Endpoint, TokenFile string
	Interval            time.Duration
}

const (
	defaultFlushInterval = 5 * time.Minute
	minFlushInterval     = 15 * time.Second
	maxFlushInterval     = time.Hour
)

type Worker struct {
	db     *sql.DB
	client syncv1connect.SyncServiceClient
	// stream has no total timeout; the command stream and the calls that wait
	// for other devices use it and are bounded by their contexts instead.
	stream syncv1connect.SyncServiceClient
	token  string
	device string
	// flushEvery is the configured flush cadence.
	flushEvery time.Duration
	flushMu    sync.Mutex // serializes Flush callers
	mu         sync.Mutex // guards status and resolver
	status     Status
	resolver   func() (func(cwd, sessionID string) string, error)
}

type Status struct {
	Configured bool
	// Pending is the number of UTC hours waiting to upload, counted up to 10000.
	Pending         int64
	LastSuccessUnix int64
	Error           string
}

var deviceIDPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
var tokenPattern = regexp.MustCompile(`^[A-Z2-7]{26}$`)

func ValidateEndpoint(endpoint string) (string, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", errors.New("expected a sync server URL without credentials, query, or fragment")
	}
	if u.Scheme != "https" && !(u.Scheme == "http" && net.ParseIP(u.Hostname()).IsLoopback()) {
		return "", errors.New("sync requires HTTPS except for a literal loopback address")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func ReadCredential(filename string) (DeviceCredential, error) {
	var cred DeviceCredential
	body, err := os.ReadFile(filename)
	if err != nil {
		return cred, fmt.Errorf("read device credential: %w", err)
	}
	if err := json.Unmarshal(body, &cred); err != nil || !deviceIDPattern.MatchString(cred.DeviceID) || !tokenPattern.MatchString(cred.Token) {
		return DeviceCredential{}, errors.New("invalid device credential file")
	}
	return cred, nil
}

// Configure installs the sync bookkeeping in the same database as ticks, so
// an edit to an uploaded tick marks its hour dirty in the same transaction. The database remembers its
// original destination and device to prevent accidentally uploading to another
// account after a configuration edit.
func Configure(ctx context.Context, db *sql.DB, cfg Config, interval int) (*Worker, error) {
	if cfg.Endpoint == "" && cfg.TokenFile == "" {
		return nil, disable(ctx, db)
	}
	endpoint, err := ValidateEndpoint(cfg.Endpoint)
	if err != nil {
		return nil, errors.Join(err, disable(ctx, db))
	}
	if interval <= 0 || interval > 3600 {
		return nil, errors.Join(errors.New("sync interval must be between 1 and 3600 seconds"), disable(ctx, db))
	}
	flushEvery := cfg.Interval
	if flushEvery == 0 {
		flushEvery = defaultFlushInterval
	}
	if flushEvery < minFlushInterval || flushEvery > maxFlushInterval {
		return nil, errors.Join(errors.New("sync flush interval must be between 15s and 1h"), disable(ctx, db))
	}
	cred, err := ReadCredential(cfg.TokenFile)
	if err != nil {
		return nil, errors.Join(err, disable(ctx, db))
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, schema); err != nil {
		return nil, err
	}
	var boundEndpoint, boundDevice string
	err = tx.QueryRowContext(ctx, `SELECT endpoint, device_id FROM sync_state WHERE singleton = 1`).Scan(&boundEndpoint, &boundDevice)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		_, err = tx.ExecContext(ctx, `INSERT INTO sync_state VALUES (1, ?, ?, 1, ?)`, endpoint, cred.DeviceID, interval)
	case err != nil:
		return nil, err
	case boundDevice != cred.DeviceID || boundEndpoint != endpoint:
		if _, err := tx.ExecContext(ctx, `UPDATE sync_state SET enabled = 0`); err != nil {
			return nil, err
		}
		return nil, errors.Join(errors.New("local history is already bound to another sync endpoint or device"), tx.Commit())
	default:
		_, err = tx.ExecContext(ctx, `UPDATE sync_state SET enabled = 1, interval = ?`, interval)
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &Worker{db: db, client: NewClient(endpoint), stream: NewStreamClient(endpoint), token: cred.Token, device: cred.DeviceID, flushEvery: flushEvery, status: Status{Configured: true}}, nil
}

func disable(ctx context.Context, db *sql.DB) error {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name = 'sync_state' AND type = 'table')`).Scan(&exists); err != nil || !exists {
		return err
	}
	_, err := db.ExecContext(ctx, `UPDATE sync_state SET enabled = 0`)
	return err
}

// unaryTimeout is the total timeout of the regular client; tests shorten it.
var unaryTimeout = 12 * time.Second

func NewClient(endpoint string) syncv1connect.SyncServiceClient {
	return syncv1connect.NewSyncServiceClient(HTTPClient(), endpoint, connect.WithReadMaxBytes(1024*1024))
}

// NewStreamClient returns a client without an overall HTTP timeout, for the
// long-lived command stream and for calls that wait on other devices. Callers
// bound each call with its context.
func NewStreamClient(endpoint string) syncv1connect.SyncServiceClient {
	return syncv1connect.NewSyncServiceClient(newHTTPClient(0), endpoint, connect.WithReadMaxBytes(1024*1024))
}

func HTTPClient() *http.Client { return newHTTPClient(unaryTimeout) }

func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

func Authorize[T any](req *connect.Request[T], token string) *connect.Request[T] {
	req.Header().Set("Authorization", "Bearer "+token)
	return req
}

func (w *Worker) Status(ctx context.Context) (Status, error) {
	w.mu.Lock()
	status := w.status
	w.mu.Unlock()
	var err error
	status.Pending, err = w.pendingHours(ctx)
	return status, err
}

// Timing of the run loop; package variables so tests can shorten them.
var (
	firstFlushDelay   = 10 * time.Second // first flush after Run starts
	errorBackoffStart = 15 * time.Second // first retry delay after a failed flush
	finalFlushTimeout = 3 * time.Second  // deadline of the flush at shutdown
)

// Run keeps this device's activity on the server until ctx is cancelled: a
// timer flushes every flushEvery (the first flush comes shortly after start,
// retries back off with jitter), while a second goroutine holds the command
// stream so other devices can ask for an immediate flush. When ctx ends Run
// waits for that goroutine, then makes one last flush with a fresh deadline.
func (w *Worker) Run(ctx context.Context) {
	var watching sync.WaitGroup
	watching.Add(1)
	go func() {
		defer watching.Done()
		w.watchCommands(ctx)
	}()

	delay, backoff := firstFlushDelay, errorBackoffStart
	for wait(ctx, delay) {
		_, err := w.flushAndRecord(ctx)
		if ctx.Err() != nil {
			break
		}
		if err != nil {
			base := min(backoff, w.flushEvery)
			delay = base + time.Duration(rand.Int64N(int64(base/5)+1))
			backoff = min(2*backoff, w.flushEvery)
			slog.Warn("sync batch retained", "rpc_code", connect.CodeOf(err), "retry_in", delay.Round(time.Second))
			continue
		}
		delay, backoff = w.flushEvery, errorBackoffStart
	}
	watching.Wait()
	final, cancel := context.WithTimeout(context.WithoutCancel(ctx), finalFlushTimeout)
	defer cancel()
	if _, err := w.flushAndRecord(final); err != nil {
		slog.Warn("final sync flush failed", "rpc_code", connect.CodeOf(err))
	}
}

// wait sleeps for d and reports whether ctx is still live.
func wait(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// flushAndRecord is Flush plus the bookkeeping behind Status. A flush that
// finds nothing to send is a success.
func (w *Worker) flushAndRecord(ctx context.Context) (int, error) {
	sent, err := w.Flush(ctx)
	w.mu.Lock()
	defer w.mu.Unlock()
	if err != nil {
		w.status.Error = err.Error()
	} else {
		w.status.Error = ""
		w.status.LastSuccessUnix = time.Now().Unix()
	}
	return sent, err
}
