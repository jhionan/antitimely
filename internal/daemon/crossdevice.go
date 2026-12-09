package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/rian/antitimely/internal/activity"
	"github.com/rian/antitimely/internal/rpcapi"
	"github.com/rian/antitimely/internal/store"
	"github.com/rian/antitimely/internal/syncclient"
)

const (
	// gatherBudget bounds the whole cross-device gather (local read, the wait
	// for the other devices to sync, and the activity query). It is its own
	// budget because the sync wait alone can exceed rpcHandlerDeadline.
	gatherBudget = 60 * time.Second
	// unreachableLabel names the "device" in the stale list when the sync
	// server could not be asked at all.
	unreachableLabel = "sync server unreachable"
)

// syncWait is how long invoice generation waits for the other devices to
// acknowledge an on-demand sync. A variable so tests can shorten it.
var syncWait = 30 * time.Second

// companyTime is a company's billed time in a window, merged across devices.
type companyTime struct {
	Ticks        []int64 // union on the local tick grid (activity.GridTicks); sorted
	RemoteInputs []int64 // human inputs of the other devices, window widened by the overnight lookback
	Devices      []rpcapi.DeviceHours
	StaleNames   []string // devices (or the server) that could not be brought up to date

	// Local is this machine's own ticks in the window (read-only reports split
	// them per day); DeviceSpans holds each Devices entry's own clipped,
	// merged spans, index for index (nil for a device with nothing uploaded).
	Local       []int64
	DeviceSpans [][]activity.Span
}

// gatherCompanyTime returns the company's billed ticks in [from, to): this
// machine's own ticks, always fresh, unioned with what the account's other
// devices uploaded. Without a Peer it is exactly the local, deduplicated tick
// list. A device that did not acknowledge the on-demand sync (or an
// unreachable server) is an error naming it unless allowStale is set.
func (s *AntitimelyService) gatherCompanyTime(ctx context.Context, companyID int64, companyName string, from, to int64, allowStale bool) (companyTime, error) {
	local, err := s.Q.CompanyTickTimesInRange(ctx, store.CompanyTickTimesInRangeParams{
		CompanyID: sql.NullInt64{Int64: companyID, Valid: true}, Ts: from, Ts_2: to,
	})
	if err != nil {
		return companyTime{}, err
	}
	if s.Peer == nil {
		return companyTime{Ticks: local, Local: local}, nil
	}

	var out companyTime
	statuses, syncErr := s.Peer.RequestSync(ctx, syncWait)
	var acts []syncclient.DeviceActivity
	if syncErr == nil {
		for _, d := range statuses {
			if !d.Acked {
				out.StaleNames = append(out.StaleNames, s.describeStale(d))
			}
		}
		if len(out.StaleNames) > 0 && !allowStale {
			return companyTime{}, staleError(out.StaleNames)
		}
		late, err := s.lateQuery(ctx, companyID, from)
		if err != nil {
			return companyTime{}, err
		}
		acts, syncErr = s.Peer.Activity(ctx, companyName, from-overnightInputLookbackSec, to, late)
	}
	if syncErr != nil {
		// Without the server's answer nothing is known about the other
		// devices' hours. Devices already known from RequestSync stay listed,
		// all stale, so the caller still sees whose hours may be missing.
		var known []string
		stale := []string{unreachableLabel}
		for _, d := range statuses {
			known = append(known, s.describeStale(d))
			out.Devices = append(out.Devices, rpcapi.DeviceHours{Name: deviceName(d), Stale: true})
		}
		if !allowStale {
			msg := fmt.Sprintf("%s (%v): other devices' hours cannot be included", unreachableLabel, syncErr)
			if len(known) > 0 {
				msg += " (devices: " + strings.Join(known, ", ") + ")"
			}
			return companyTime{}, errors.New(msg + "; pass --allow-stale-device to bill this machine's time only")
		}
		return companyTime{Ticks: local, Local: local, Devices: out.Devices, DeviceSpans: make([][]activity.Span, len(out.Devices)),
			StaleNames: append(known, stale...)}, nil
	}

	tickSec := s.TickIntervalSeconds
	// Local ticks are in the window already and are not clipped: clipping
	// would shorten the last span and could drop a tick the old count kept.
	sets := [][]activity.Span{activity.FromTicks(local, tickSec)}
	byID := map[string]syncclient.DeviceActivity{}
	for _, a := range acts {
		byID[a.DeviceID] = a
		sets = append(sets, activity.Clip(a.Spans, from, to))
		for _, ts := range a.Inputs {
			if ts >= from-overnightInputLookbackSec && ts < to {
				out.RemoteInputs = append(out.RemoteInputs, ts)
			}
		}
	}
	slices.Sort(out.RemoteInputs)

	out.Local = local
	addDevice := func(id, name string, stale bool) {
		a := byID[id]
		delete(byID, id)
		if name == "" {
			name = a.Name
		}
		own := activity.Union(activity.Clip(a.Spans, from, to))
		out.Devices = append(out.Devices, rpcapi.DeviceHours{
			Name:            name,
			Seconds:         activity.Seconds(own),
			UntaggedSeconds: a.UntaggedSeconds,
			LateSeconds:     a.LateSeconds,
			Stale:           stale,
		})
		out.DeviceSpans = append(out.DeviceSpans, own)
	}
	for _, d := range statuses {
		addDevice(d.DeviceID, d.Name, !d.Acked)
	}
	for _, a := range acts {
		if _, ok := byID[a.DeviceID]; ok { // reported activity without a sync status
			addDevice(a.DeviceID, a.Name, false)
		}
	}

	for _, ts := range activity.GridTicks(activity.Union(sets...), tickSec) {
		if ts < to { // a rounded-up final tick can land past the window
			out.Ticks = append(out.Ticks, ts)
		}
	}
	return out, nil
}

// lateQuery asks for synced time before the window that changed after the
// last invoice was created; with no earlier invoice there is nothing late.
func (s *AntitimelyService) lateQuery(ctx context.Context, companyID, from int64) (syncclient.LateQuery, error) {
	last, err := s.Q.LastInvoiceForCompany(ctx, companyID)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return syncclient.LateQuery{}, nil
	case err != nil:
		return syncclient.LateQuery{}, err
	}
	return syncclient.LateQuery{BeforeUnix: from, ChangedAfterUnix: last.CreatedAt}, nil
}

// describeStale names a device with the time of its last upload in the billing
// zone.
func (s *AntitimelyService) describeStale(d syncclient.DeviceStatus) string {
	last := "never"
	if d.LastPushUnix > 0 {
		last = time.Unix(d.LastPushUnix, 0).In(s.billingLoc()).Format(time.RFC3339)
	}
	return fmt.Sprintf("%s (last sync %s)", deviceName(d), last)
}

func deviceName(d syncclient.DeviceStatus) string {
	if d.Name == "" {
		return d.DeviceID
	}
	return d.Name
}

func staleError(stale []string) error {
	return fmt.Errorf("not billing: %d device(s) did not sync in time: %s; their latest hours may be missing. "+
		"Wake them and retry, or pass --allow-stale-device to bill without them",
		len(stale), strings.Join(stale, ", "))
}
