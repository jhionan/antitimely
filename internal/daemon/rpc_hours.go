package daemon

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/rian/antitimely/internal/activity"
	"github.com/rian/antitimely/internal/rpcapi"
)

// CompanyHours reports a company's tracked hours in a window, merged across
// devices exactly as InvoiceGenerate would bill them, split per day in the
// billing zone and per device. It is read-only: no invoice, number or PDF.
func (s *AntitimelyService) CompanyHours(args rpcapi.CompanyHoursArgs, reply *rpcapi.CompanyHoursReply) error {
	if args.FromUnix <= 0 || args.ToUnix <= args.FromUnix {
		return errors.New("both a start and an end are required, with the end after the start")
	}

	// The company lookup is the only handler-bounded DB read; the gather can
	// outlast rpcHandlerDeadline (it waits for the other devices to sync) and
	// so gets its own budget, as in InvoiceGenerate.
	ctx, cancel := handlerCtx()
	co, err := s.Q.GetCompanyForInvoice(ctx, args.Company)
	cancel()
	if err != nil {
		return fmt.Errorf("company %q not found: %w", args.Company, err)
	}

	gctx, gcancel := context.WithTimeout(context.Background(), gatherBudget)
	defer gcancel()
	billed, err := s.gatherCompanyTime(gctx, co.ID, co.Name, args.FromUnix, args.ToUnix, args.AllowStaleDevice)
	if err != nil {
		return err
	}

	tickSec := s.TickIntervalSeconds
	loc := s.billingLoc()
	union := activity.FromTicks(billed.Ticks, tickSec)

	// Each source's own days. Devices that share a name are merged so a day is
	// not counted twice.
	perSource := map[string][]activity.Span{
		rpcapi.LocalDeviceKey: activity.FromTicks(billed.Local, tickSec),
	}
	for i, d := range billed.Devices {
		perSource[d.Name] = append(perSource[d.Name], billed.DeviceSpans[i]...)
	}
	byDay := map[string]*rpcapi.DayHours{}
	for date, secs := range activity.SplitByDay(union, loc) {
		byDay[date] = &rpcapi.DayHours{Date: date, Seconds: secs, ByDevice: map[string]int64{}}
	}
	for name, spans := range perSource {
		for date, secs := range activity.SplitByDay(activity.Union(spans), loc) {
			if day, ok := byDay[date]; ok && secs > 0 {
				day.ByDevice[name] = secs
			}
		}
	}
	reply.Days = nil
	for _, date := range slices.Sorted(maps.Keys(byDay)) {
		reply.Days = append(reply.Days, *byDay[date])
	}
	reply.TotalSeconds = activity.Seconds(union)
	reply.LocalSeconds = int64(len(billed.Local)) * int64(tickSec)
	reply.Devices = billed.Devices
	reply.StaleOverridden = len(billed.StaleNames) > 0
	reply.StaleNotes = billed.StaleNotes
	reply.SyncNotes = billed.SyncNotes
	return nil
}
