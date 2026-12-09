package syncclient

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"time"

	"connectrpc.com/connect"
	"github.com/rian/antitimely/internal/activity"
	v1 "github.com/rian/antitimely/internal/syncapi/v1"
)

// DeviceStatus is one other device's answer to a sync request.
type DeviceStatus struct {
	DeviceID, Name string
	Connected      bool // had a live command stream when asked
	Acked          bool // pushed and acknowledged before the wait ended
	LastPushUnix   int64
}

// DeviceActivity is what another device has uploaded for a company.
type DeviceActivity struct {
	DeviceID, Name  string
	Spans           []activity.Span
	Inputs          []int64
	UntaggedSeconds int64
	LateSeconds     int64
	// Retired marks a revoked device: what it uploaded still counts.
	Retired bool
	// OtherCompanies is the device's time in the window under every other
	// company name, largest first.
	OtherCompanies []CompanySeconds
}

// CompanySeconds is time attributed to one company name.
type CompanySeconds struct {
	Company string
	Seconds int64
}

// LateQuery asks for the seconds before BeforeUnix whose hours changed on the
// server after ChangedAfterUnix. Zero BeforeUnix skips the late computation.
type LateQuery struct{ BeforeUnix, ChangedAfterUnix int64 }

// Peer is what the daemon's invoice code needs from the sync worker.
type Peer interface {
	Status(ctx context.Context) (Status, error)
	RequestSync(ctx context.Context, wait time.Duration) ([]DeviceStatus, error)
	Activity(ctx context.Context, company string, from, to, inputFrom int64, late LateQuery) ([]DeviceActivity, error)
}

var _ Peer = (*Worker)(nil)

// Command stream timing; package variables so tests can shorten them.
var (
	streamIdleLimit = 60 * time.Second // no message at all for this long means the stream is dead
	reconnectMin    = 5 * time.Second
	reconnectMax    = 60 * time.Second
)

const (
	requestSyncMargin     = 5 * time.Second  // slack over the server-side wait
	defaultActivityBudget = 60 * time.Second // when the caller sets no deadline
)

// DeviceID is this device's identifier on the server.
func (w *Worker) DeviceID() string { return w.device }

// RequestSync asks the account's other devices to push now and waits up to
// wait for the connected ones to acknowledge.
func (w *Worker) RequestSync(ctx context.Context, wait time.Duration) ([]DeviceStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, wait+requestSyncMargin)
	defer cancel()
	seconds := int32(min(max((wait+time.Second-1)/time.Second, 1), 120))
	res, err := w.stream.RequestSync(ctx, Authorize(connect.NewRequest(&v1.RequestSyncRequest{TimeoutSeconds: seconds}), w.token))
	if err != nil {
		return nil, err
	}
	out := make([]DeviceStatus, 0, len(res.Msg.Devices))
	for _, d := range res.Msg.Devices {
		out = append(out, DeviceStatus{DeviceID: d.DeviceId, Name: d.DeviceName, Connected: d.Connected, Acked: d.Acked, LastPushUnix: d.LastPushUnix})
	}
	return out, nil
}

// Activity returns what the account's other devices uploaded for company
// within [from, to). Human inputs are returned from inputFrom (0 = from) so a
// caller can look further back for them without widening the time window.
func (w *Worker) Activity(ctx context.Context, company string, from, to, inputFrom int64, late LateQuery) ([]DeviceActivity, error) {
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, defaultActivityBudget)
		defer cancel()
	}
	res, err := w.stream.CompanyActivity(ctx, Authorize(connect.NewRequest(&v1.CompanyActivityRequest{
		Company:              company,
		StartUnix:            from,
		EndUnix:              to,
		InputStartUnix:       inputFrom,
		ExcludeDeviceId:      w.device,
		LateBeforeUnix:       late.BeforeUnix,
		LateChangedAfterUnix: late.ChangedAfterUnix,
	}), w.token))
	if err != nil {
		return nil, err
	}
	out := make([]DeviceActivity, 0, len(res.Msg.Devices))
	for _, d := range res.Msg.Devices {
		a := DeviceActivity{
			DeviceID:        d.DeviceId,
			Name:            d.DeviceName,
			Inputs:          d.InputTsUnix,
			UntaggedSeconds: d.UntaggedSeconds,
			LateSeconds:     d.LateSeconds,
			Retired:         d.Retired,
		}
		for _, c := range d.OtherCompanies {
			a.OtherCompanies = append(a.OtherCompanies, CompanySeconds{Company: c.Company, Seconds: c.Seconds})
		}
		for _, s := range d.Spans {
			a.Spans = append(a.Spans, activity.Span{Start: s.StartUnix, End: s.EndUnix})
		}
		out = append(out, a)
	}
	return out, nil
}

// watchCommands holds the command stream until ctx ends, reconnecting after
// any failure with a growing delay. It returns only after every sync it
// started has finished.
func (w *Worker) watchCommands(ctx context.Context) {
	var syncs sync.WaitGroup
	defer syncs.Wait()
	backoff := reconnectMin
	for ctx.Err() == nil {
		healthy, err := w.watchOnce(ctx, &syncs)
		if ctx.Err() != nil {
			return
		}
		if healthy {
			backoff = reconnectMin
		}
		delay := backoff + time.Duration(rand.Int64N(int64(backoff/5)+1))
		backoff = min(2*backoff, reconnectMax)
		slog.Warn("sync command stream lost", "rpc_code", connect.CodeOf(err), "retry_in", delay.Round(time.Millisecond))
		if !wait(ctx, delay) {
			return
		}
	}
}

// watchOnce runs one connection of the command stream. It reports whether the
// server ever answered, and why the stream ended.
func (w *Worker) watchOnce(run context.Context, syncs *sync.WaitGroup) (bool, error) {
	ctx, cancel := context.WithCancel(run)
	defer cancel()
	// Any message, heartbeats included, proves the stream is alive; silence
	// means a half-open connection that only we can notice.
	idle := time.AfterFunc(streamIdleLimit, cancel)
	defer idle.Stop()
	stream, err := w.stream.WatchCommands(ctx, Authorize(connect.NewRequest(&v1.WatchCommandsRequest{}), w.token))
	if err != nil {
		return false, err
	}
	defer stream.Close()
	healthy := false
	for stream.Receive() {
		healthy = true
		idle.Reset(streamIdleLimit)
		if now := stream.Msg().GetSyncNow(); now != nil {
			// Flushing can outlast the idle limit; keep reading meanwhile.
			syncs.Add(1)
			go func() {
				defer syncs.Done()
				w.syncNow(run, now.RequestId)
			}()
		}
	}
	if err := stream.Err(); err != nil {
		return healthy, err
	}
	return healthy, errors.New("command stream closed by the server")
}

// syncNow answers one SyncNow: flush, and only if that succeeded acknowledge.
// The flush uses the run context, not the stream's, so a dropped stream does
// not abandon work another device is waiting for.
func (w *Worker) syncNow(ctx context.Context, requestID string) {
	if _, err := w.flushAndRecord(ctx); err != nil {
		if ctx.Err() == nil {
			slog.Warn("sync requested by another device failed", "rpc_code", connect.CodeOf(err))
		}
		return
	}
	if _, err := w.client.AckSync(ctx, Authorize(connect.NewRequest(&v1.AckSyncRequest{RequestId: requestID}), w.token)); err != nil && ctx.Err() == nil {
		slog.Warn("sync acknowledgement failed", "rpc_code", connect.CodeOf(err))
	}
}
