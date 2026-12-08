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
	token  string
	device string
	// flushEvery is the configured flush cadence; the scheduling loop that
	// uses it replaces Run.
	flushEvery time.Duration
	flushMu    sync.Mutex // serializes Flush callers
	mu         sync.Mutex // guards status and resolver
	status     Status
	resolver   func(cwd, sessionID string) string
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
	return &Worker{db: db, client: NewClient(endpoint), token: cred.Token, device: cred.DeviceID, flushEvery: flushEvery, status: Status{Configured: true}}, nil
}

func disable(ctx context.Context, db *sql.DB) error {
	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name = 'sync_state' AND type = 'table')`).Scan(&exists); err != nil || !exists {
		return err
	}
	_, err := db.ExecContext(ctx, `UPDATE sync_state SET enabled = 0`)
	return err
}

func NewClient(endpoint string) syncv1connect.SyncServiceClient {
	return syncv1connect.NewSyncServiceClient(HTTPClient(), endpoint, connect.WithReadMaxBytes(1024*1024))
}

func HTTPClient() *http.Client {
	return &http.Client{
		Timeout:       12 * time.Second,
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

func (w *Worker) Run(ctx context.Context) {
	const idle = 10 * time.Second
	backoff := idle
	for ctx.Err() == nil {
		sent, err := w.Flush(ctx)
		if ctx.Err() != nil {
			return
		}
		delay := idle
		w.mu.Lock()
		switch {
		case err != nil:
			w.status.Error = err.Error()
			delay = backoff + time.Duration(rand.Int64N(int64(backoff/5)+1))
			backoff = min(2*backoff, 5*time.Minute)
		case sent != 0:
			w.status.LastSuccessUnix = time.Now().Unix()
			w.status.Error = ""
			delay = 0
			backoff = idle
		default:
			w.status.Error = ""
			backoff = idle
		}
		w.mu.Unlock()
		if err != nil {
			slog.Warn("sync batch retained", "rpc_code", connect.CodeOf(err), "retry_in", delay.Round(time.Second))
		}
		if delay == 0 {
			continue
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
	}
}
