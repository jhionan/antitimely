package daemon

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"sort"
	"sync"
	"time"

	"github.com/rian/antitimely/internal/domain"
	"github.com/rian/antitimely/internal/osbridge"
	"github.com/rian/antitimely/internal/rpcapi"
	"github.com/rian/antitimely/internal/store"
	"github.com/rian/antitimely/internal/syncclient"
	"github.com/rian/antitimely/internal/tasktimer"
)

// AntitimelyService exposes all daemon operations over net/rpc.
type AntitimelyService struct {
	Tasks      *tasktimer.Store
	ClickUp    *tasktimer.Remote
	SyncWorker *syncclient.Worker
	// Peer answers invoice-time questions about the other devices. nil means
	// sync is off; assign it only from a non-nil worker (a nil *Worker in the
	// interface would not compare equal to nil).
	Peer      syncclient.Peer
	SyncError error

	inputRulesMu        sync.Mutex
	inputRulesSum       [32]byte // fingerprint of what maps inputs to companies at the last reload
	DB                  *sql.DB
	Q                   *store.Queries
	Cache               *Cache
	Bridge              osbridge.Bridge
	TickIntervalSeconds int
	Perm                *PermissionTracker
	StartedAtUnix       int64 // set when the daemon boots; used to report uptime
	TranscriptRoots     []string
	TranscriptGraceSec  int
	CodexRoot           string
	// BillingLoc is the zone that groups invoice days and defines the
	// overnight window. nil falls back to time.Local.
	BillingLoc *time.Location
}

// billingLoc returns the configured billing zone, or the machine's own when
// none is set.
func (s *AntitimelyService) billingLoc() *time.Location {
	if s.BillingLoc != nil {
		return s.BillingLoc
	}
	return time.Local
}

// rpcHandlerDeadline bounds any single RPC handler. SQLite on a slow filesystem
// or under contention can stall arbitrary queries; without a per-handler cap
// a hung query would pin the connection (which is also the only DB connection
// — see SetMaxOpenConns(1) in openDB).
//
// A variable only so tests can shorten it.
var rpcHandlerDeadline = 10 * time.Second

// handlerCtx returns a context bounded by rpcHandlerDeadline. Callers must
// defer the returned cancel.
func handlerCtx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), rpcHandlerDeadline)
}

// asInt64 coerces an interface value returned by sqlc for aggregate columns
// (which can be int64, int32, or float64 depending on the driver) into int64.
// Returns 0 if the value is nil or an unsupported type.
func asInt64(v interface{}) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int32:
		return int64(x)
	case float64:
		return int64(x)
	case nil:
		return 0
	default:
		return 0
	}
}

// LatestTick is a cheap probe for the live status view. It returns the newest
// tick timestamp plus the cheap-to-compute live fields (idle, uptime,
// permission), so the view refreshes its header every cycle but only calls the
// expensive Status when LatestTickUnix advances (a new tick was recorded).
func (s *AntitimelyService) LatestTick(args rpcapi.LatestTickArgs, reply *rpcapi.LatestTickReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()

	ts, err := s.Q.MaxTickTs(ctx)
	if err != nil {
		return err
	}
	reply.LatestTickUnix = ts

	if idle, err := s.Bridge.IdleSeconds(ctx); err != nil {
		log.Printf("latesttick idle: %v", err)
	} else {
		reply.UserIdleSeconds = idle
	}
	if s.StartedAtUnix > 0 {
		reply.DaemonUptimeSeconds = time.Now().Unix() - s.StartedAtUnix
	}
	if s.Perm != nil {
		reply.PermissionState = s.Perm.Get(time.Now().Unix())
	} else {
		reply.PermissionState = "unknown"
	}
	return nil
}

// SyncStatus reports optional remote sync without requiring network access.
func (s *AntitimelyService) SyncStatus(_ rpcapi.SyncStatusArgs, reply *rpcapi.SyncStatusReply) error {
	if s.SyncError != nil {
		reply.Error = s.SyncError.Error()
	}
	if s.SyncWorker == nil {
		return nil
	}
	ctx, cancel := handlerCtx()
	defer cancel()
	status, err := s.SyncWorker.Status(ctx)
	*reply = rpcapi.SyncStatusReply{
		Configured: status.Configured, Pending: status.Pending,
		LastSuccessUnix: status.LastSuccessUnix, Error: status.Error,
	}
	return err
}

// Status returns a live snapshot of daemon state.
func (s *AntitimelyService) Status(args rpcapi.StatusArgs, reply *rpcapi.StatusReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	now := time.Now()
	startOfDay := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	endOfDay := startOfDay + 86400
	tickSec := int64(s.TickIntervalSeconds)

	// --- Legacy fields ---

	todayTotals, err := s.Q.TotalsByProject(ctx, store.TotalsByProjectParams{Ts: startOfDay, Ts_2: endOfDay})
	if err != nil {
		return err
	}
	reply.TodayTotalsSeconds = make(map[string]int64, len(todayTotals))
	for _, r := range todayTotals {
		reply.TodayTotalsSeconds[r.Name] = r.TickCount * tickSec
	}

	unassignedToday, err := s.Q.UnassignedTicksInRange(ctx, store.UnassignedTicksInRangeParams{Ts: startOfDay, Ts_2: endOfDay})
	if err != nil {
		return err
	}
	reply.UnassignedTodaySeconds = unassignedToday * tickSec

	pending, err := s.Q.CountPendingReviewSignatures(ctx)
	if err != nil {
		return err
	}
	reply.UnassignedSignaturesCount = int(pending)

	if idle, err := s.Bridge.IdleSeconds(ctx); err != nil {
		log.Printf("status idle: %v", err)
	} else {
		reply.UserIdleSeconds = idle
	}
	reply.TickIntervalSeconds = s.TickIntervalSeconds
	if s.Perm != nil {
		reply.PermissionState = s.Perm.Get(time.Now().Unix())
	} else {
		reply.PermissionState = "unknown"
	}
	if s.StartedAtUnix > 0 {
		reply.DaemonUptimeSeconds = time.Now().Unix() - s.StartedAtUnix
	}

	// --- New grouped fields ---

	// Today's grand total: COUNT(DISTINCT ts) of assigned ticks in the day
	// range. Computed via a dedicated query rather than summing per-project
	// counts because a single ts can produce ticks for multiple projects
	// (e.g. simultaneous focus + agent signals) and summation overcounts
	// those collisions.
	todayAssigned, err := s.Q.AssignedDistinctTicksInRange(ctx, store.AssignedDistinctTicksInRangeParams{Ts: startOfDay, Ts_2: endOfDay})
	if err != nil {
		return err
	}
	reply.TodayTotalSeconds = todayAssigned * tickSec

	// Last invoice timestamps per company_id.
	lastInvoiceRows, err := s.Q.LastInvoicePerCompany(ctx)
	if err != nil {
		return err
	}
	lastInvoice := map[int64]int64{} // company_id -> unix ts
	for _, r := range lastInvoiceRows {
		if r.LastSent != nil {
			lastInvoice[r.CompanyID] = asInt64(r.LastSent)
		}
	}

	// Projects with their company info.
	projRows, err := s.Q.ListProjectsWithCompany(ctx)
	if err != nil {
		return err
	}

	// Per-project today ticks (map project_id -> ticks).
	// TotalsByProjectSince(startOfDay) has no upper bound, but since we're running this
	// during "today", anything since startOfDay is today's ticks.
	todayByProjectID := map[int64]int64{}
	todaySinceRows, err := s.Q.TotalsByProjectSince(ctx, startOfDay)
	if err != nil {
		return err
	}
	for _, r := range todaySinceRows {
		todayByProjectID[r.ProjectID] = r.TickCount
	}

	// Per-project billable ticks (since company's last invoice, or all-time).
	// We need to call this per-project; since scale is small, do it simply.
	// Build a set of unique "since" timestamps needed.
	sinceNeeded := map[int64]bool{0: true}
	for _, pr := range projRows {
		if pr.CompanyID.Valid {
			since := lastInvoice[pr.CompanyID.Int64]
			sinceNeeded[since] = true
		}
	}
	// Fetch billable per project for each since value.
	billableByProjAndSince := map[int64]map[int64]int64{} // since -> project_id -> ticks
	for since := range sinceNeeded {
		rows, err := s.Q.TotalsByProjectSince(ctx, since)
		if err != nil {
			return err
		}
		m := map[int64]int64{}
		for _, r := range rows {
			m[r.ProjectID] = r.TickCount
		}
		billableByProjAndSince[since] = m
	}

	// Group projects under companies.
	type compKey struct {
		id   int64
		name string
	}
	compMap := map[compKey]*rpcapi.CompanyTotals{}
	var noCompany *rpcapi.CompanyTotals

	suppressedByProject := s.Cache.SuppressedAll()

	for _, pr := range projRows {
		since := int64(0)
		lastInvUnix := int64(0)
		if pr.CompanyID.Valid {
			lastInvUnix = lastInvoice[pr.CompanyID.Int64]
			since = lastInvUnix
		}

		billableTicks := billableByProjAndSince[since][pr.ID]
		todayTicks := todayByProjectID[pr.ID]
		isPaused := pr.Paused != 0

		pt := rpcapi.ProjectTotals{
			Name:              pr.Name,
			BillableSeconds:   billableTicks * tickSec,
			TodaySeconds:      todayTicks * tickSec,
			Paused:            isPaused,
			Armed:             s.Cache.Snapshot().ArmedProjects[pr.ID],
			SuppressedSeconds: int64(suppressedByProject[pr.ID]) * tickSec,
		}

		// Company-level Billable/Today are NOT the sum of per-project counts:
		// a second worked across two projects of the same company would then
		// be counted twice. They're set below via COUNT(DISTINCT ts) per
		// company. Per-project rows keep their own counts (informational).
		if !pr.CompanyID.Valid {
			if noCompany == nil {
				noCompany = &rpcapi.CompanyTotals{Name: "(no company)"}
			}
			noCompany.Projects = append(noCompany.Projects, pt)
		} else {
			ck := compKey{id: pr.CompanyID.Int64, name: pr.CompanyName.String}
			ct := compMap[ck]
			if ct == nil {
				ct = &rpcapi.CompanyTotals{
					Name:            pr.CompanyName.String,
					LastInvoiceUnix: lastInvUnix,
				}
				compMap[ck] = ct
			}
			ct.Projects = append(ct.Projects, pt)
		}
	}

	// Company-level Billable/Today via COUNT(DISTINCT ts) so seconds worked
	// across multiple projects of one company are billed once. `since` is the
	// company's last-invoice anchor (0 = all-time); today is since startOfDay.
	dedupSince := func(companyID sql.NullInt64, since int64) (int64, error) {
		n, err := s.Q.CountDistinctCompanyTicksSince(ctx, store.CountDistinctCompanyTicksSinceParams{
			CompanyID: companyID, Ts: since,
		})
		return n * tickSec, err
	}
	for k, ct := range compMap {
		cid := sql.NullInt64{Int64: k.id, Valid: true}
		if ct.BillableSeconds, err = dedupSince(cid, lastInvoice[k.id]); err != nil {
			return err
		}
		if ct.TodaySeconds, err = dedupSince(cid, startOfDay); err != nil {
			return err
		}
	}
	if noCompany != nil {
		if noCompany.BillableSeconds, err = dedupSince(sql.NullInt64{}, 0); err != nil {
			return err
		}
		if noCompany.TodaySeconds, err = dedupSince(sql.NullInt64{}, startOfDay); err != nil {
			return err
		}
	}

	// Sort companies by name.
	compKeys := make([]compKey, 0, len(compMap))
	for k := range compMap {
		compKeys = append(compKeys, k)
	}
	sort.Slice(compKeys, func(i, j int) bool {
		return compKeys[i].name < compKeys[j].name
	})
	for _, k := range compKeys {
		reply.Companies = append(reply.Companies, *compMap[k])
	}
	if noCompany != nil {
		reply.Companies = append(reply.Companies, *noCompany)
	}

	// Unassigned all-time.
	unassignedAll, err := s.Q.UnassignedTicksAllTime(ctx)
	if err != nil {
		return err
	}
	reply.UnassignedBillableSeconds = unassignedAll * tickSec

	return nil
}

// ReloadCache rebuilds the cache snapshot from the DB and atomically swaps it.
// Called on daemon startup and after every mutation handler.
func (s *AntitimelyService) ReloadCache() error {
	ctx, cancel := handlerCtx()
	defer cancel()
	watched, err := s.Q.ListWatchedPrograms(ctx)
	if err != nil {
		return err
	}
	snap := &CacheSnapshot{
		AllowedBundles:  map[string]bool{},
		AllowedBinaries: map[string]bool{},
		BoundSpaceIDs:   map[string]bool{},
	}
	for _, w := range watched {
		switch w.Kind {
		case "bundle":
			snap.AllowedBundles[w.Identifier] = true
		case "binary":
			snap.AllowedBinaries[w.Identifier] = true
		}
	}
	rules, err := s.Q.ListRulesForCache(ctx)
	if err != nil {
		return err
	}
	for _, r := range rules {
		spec := domain.RuleSpec{
			ID:        r.ID,
			ProjectID: r.ProjectID,
			Priority:  r.Priority,
		}
		if r.MatchBundleID.Valid {
			v := r.MatchBundleID.String
			spec.MatchBundleID = &v
		}
		if r.MatchTitleSubstr.Valid {
			v := r.MatchTitleSubstr.String
			spec.MatchTitleSubstr = &v
		}
		if r.MatchBinaryName.Valid {
			v := r.MatchBinaryName.String
			spec.MatchBinaryName = &v
		}
		if r.MatchCwdPrefix.Valid {
			v := r.MatchCwdPrefix.String
			spec.MatchCwdPrefix = &v
		}
		if r.MatchSpaceID.Valid {
			v := r.MatchSpaceID.String
			spec.MatchSpaceID = &v
		}
		snap.Rules = append(snap.Rules, spec)
	}
	pausedIDs, err := s.Q.ListPausedProjectIDs(ctx)
	if err != nil {
		return err
	}
	snap.PausedProjectIDs = make(map[int64]bool, len(pausedIDs))
	for _, id := range pausedIDs {
		snap.PausedProjectIDs[id] = true
	}
	// Distinct cwd match values (literal prefixes and globs alike, stored
	// verbatim — domain.MatchesCwd handles trailing slashes) for the agent
	// pipeline's directory-widening fast check.
	seenPattern := map[string]struct{}{}
	for _, r := range snap.Rules {
		if r.MatchCwdPrefix == nil {
			continue
		}
		p := *r.MatchCwdPrefix
		if p == "" {
			continue
		}
		if _, ok := seenPattern[p]; ok {
			continue
		}
		seenPattern[p] = struct{}{}
		snap.CwdPatterns = append(snap.CwdPatterns, p)
	}
	// Set of herdr workspace ids referenced by any rule, so the agent
	// pipeline can track a process in a rule-bound space even when its cwd
	// matches no pattern.
	for _, r := range snap.Rules {
		if r.MatchSpaceID == nil || *r.MatchSpaceID == "" {
			continue
		}
		snap.BoundSpaceIDs[*r.MatchSpaceID] = true
	}
	s.Cache.StorePreservingRuntime(snap)
	s.noteInputRulesChange(ctx, snap.Rules)
	return nil
}

// noteInputRulesChange makes the sync worker re-evaluate every human input
// when the rules or the project-to-company mapping that attribute inputs to
// companies changed since the last reload. An input that resolved to no
// company earlier (sync enabled before the rules existed) would otherwise
// never be uploaded. The first reload only records a baseline.
func (s *AntitimelyService) noteInputRulesChange(ctx context.Context, rules []domain.RuleSpec) {
	if s.SyncWorker == nil {
		return
	}
	projects, err := s.Q.ListProjectsWithCompany(ctx)
	if err != nil {
		return
	}
	body, err := json.Marshal(struct {
		Rules    []domain.RuleSpec
		Projects any
	}{rules, projects})
	if err != nil {
		return
	}
	sum := sha256.Sum256(body)
	s.inputRulesMu.Lock()
	changed := s.inputRulesSum != ([32]byte{}) && s.inputRulesSum != sum
	s.inputRulesSum = sum
	s.inputRulesMu.Unlock()
	if !changed {
		return
	}
	// ResetInputs waits for a flush in progress, which can take a while on a
	// bad network; the RPC handler that changed the rules must not.
	go func() {
		rctx, rcancel := context.WithTimeout(context.Background(), time.Minute)
		defer rcancel()
		if err := s.SyncWorker.ResetInputs(rctx); err != nil {
			log.Printf("sync: could not re-evaluate human inputs after a rules change: %v", err)
		}
	}()
}

var errBadKind = errors.New("kind must be 'bundle' or 'binary'")

// WatchAdd adds a program to the allowlist and refreshes the cache.
func (s *AntitimelyService) WatchAdd(args rpcapi.WatchAddArgs, reply *rpcapi.WatchAddReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	if args.Kind != "bundle" && args.Kind != "binary" {
		return errBadKind
	}
	if err := s.Q.AddWatchedProgram(ctx, store.AddWatchedProgramParams{
		Kind: args.Kind, Identifier: args.Identifier, CreatedAt: time.Now().Unix(),
	}); err != nil {
		return err
	}
	return s.ReloadCache()
}

// WatchRemove removes a program from the allowlist and refreshes the cache.
func (s *AntitimelyService) WatchRemove(args rpcapi.WatchRemoveArgs, reply *rpcapi.WatchRemoveReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	if err := s.Q.RemoveWatchedProgram(ctx, store.RemoveWatchedProgramParams{
		Kind: args.Kind, Identifier: args.Identifier,
	}); err != nil {
		return err
	}
	return s.ReloadCache()
}

// WatchList returns all currently watched programs.
func (s *AntitimelyService) WatchList(args rpcapi.WatchListArgs, reply *rpcapi.WatchListReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	rows, err := s.Q.ListWatchedPrograms(ctx)
	if err != nil {
		return err
	}
	reply.Items = make([]rpcapi.WatchedItem, 0, len(rows))
	for _, r := range rows {
		reply.Items = append(reply.Items, rpcapi.WatchedItem{Kind: r.Kind, Identifier: r.Identifier})
	}
	return nil
}

// ProjectAdd creates a new project and returns its ID.
func (s *AntitimelyService) ProjectAdd(args rpcapi.ProjectAddArgs, reply *rpcapi.ProjectAddReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	var companyID sql.NullInt64
	if args.CompanyName != "" {
		c, err := s.Q.GetCompanyByName(ctx, args.CompanyName)
		if err != nil {
			return fmt.Errorf("company %q not found: %w", args.CompanyName, err)
		}
		companyID = sql.NullInt64{Int64: c.ID, Valid: true}
	}
	id, err := s.Q.AddProject(ctx, store.AddProjectParams{
		Name:      args.Name,
		CompanyID: companyID,
		CreatedAt: time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	s.Cache.ArmProject(id)
	reply.ID = id
	return nil
}

// ProjectList returns all projects ordered by name.
func (s *AntitimelyService) ProjectList(args rpcapi.ProjectListArgs, reply *rpcapi.ProjectListReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	rows, err := s.Q.ListProjects(ctx)
	if err != nil {
		return err
	}
	reply.Items = make([]rpcapi.Project, 0, len(rows))
	for _, r := range rows {
		reply.Items = append(reply.Items, rpcapi.Project{
			ID:          r.ID,
			Name:        r.Name,
			CompanyName: r.CompanyName.String, // zero value of NullString is ""
			Paused:      r.Paused != 0,
		})
	}
	return nil
}

// ProjectDelete removes a project by name and refreshes the cache.
func (s *AntitimelyService) ProjectDelete(args rpcapi.ProjectDeleteArgs, reply *rpcapi.ProjectDeleteReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	if err := s.Q.DeleteProjectByName(ctx, args.Name); err != nil {
		return err
	}
	return s.ReloadCache()
}

// ProjectPause marks a project as paused so the pipeline does not credit it
// any ticks even when its rules match. Calling pause on an already-paused
// project is a no-op success.
func (s *AntitimelyService) ProjectPause(args rpcapi.ProjectPauseArgs, reply *rpcapi.ProjectPauseReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	if err := s.Q.SetProjectPaused(ctx, store.SetProjectPausedParams{
		Paused: 1, Name: args.Name,
	}); err != nil {
		return err
	}
	return s.ReloadCache()
}

// ProjectResume clears the paused flag on a project so the pipeline resumes
// crediting ticks. Calling resume on an already-active project is a no-op
// success.
func (s *AntitimelyService) ProjectResume(args rpcapi.ProjectResumeArgs, reply *rpcapi.ProjectResumeReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	if err := s.Q.SetProjectPaused(ctx, store.SetProjectPausedParams{
		Paused: 0, Name: args.Name,
	}); err != nil {
		return err
	}
	return s.ReloadCache()
}

// ProjectPauseAll marks every project as paused. The reply.Count is the number
// of rows the UPDATE touched (i.e., total project count) — not the number that
// changed state, because SQLite's RowsAffected for UPDATE returns matched, not
// modified, rows.
func (s *AntitimelyService) ProjectPauseAll(args rpcapi.ProjectPauseAllArgs, reply *rpcapi.ProjectPauseAllReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	n, err := s.Q.PauseAllProjects(ctx)
	if err != nil {
		return err
	}
	reply.Count = n
	return s.ReloadCache()
}

// ProjectResumeAll clears the paused flag on every project.
func (s *AntitimelyService) ProjectResumeAll(args rpcapi.ProjectResumeAllArgs, reply *rpcapi.ProjectResumeAllReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	n, err := s.Q.ResumeAllProjects(ctx)
	if err != nil {
		return err
	}
	reply.Count = n
	if err := s.ReloadCache(); err != nil {
		return err
	}
	rows, err := s.Q.ListProjects(ctx)
	if err != nil {
		return err
	}
	ids := make([]int64, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.ID)
	}
	s.Cache.ArmAllProjects(ids)
	return nil
}

// PendingReview returns observations that have unassigned ticks and need tagging.
func (s *AntitimelyService) PendingReview(args rpcapi.PendingReviewArgs, reply *rpcapi.PendingReviewReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	limit := args.Limit
	if limit <= 0 {
		limit = 50
	}
	rows, err := s.Q.PendingReviewSignatures(ctx, int64(limit))
	if err != nil {
		return err
	}
	reply.Signatures = make([]rpcapi.Signature, 0, len(rows))
	for _, r := range rows {
		lastSeen := asInt64(r.LastSeen)
		reply.Signatures = append(reply.Signatures, rpcapi.Signature{
			ObservationID: r.ID,
			Source:        r.Source,
			BundleID:      r.BundleID,
			WindowTitle:   r.WindowTitle,
			BinaryName:    r.BinaryName,
			CWD:           r.Cwd,
			SpaceID:       r.SpaceID,
			Ticks:         r.Ticks,
			LastSeenUnix:  lastSeen,
		})
	}
	return nil
}

// TagSignature assigns ticks for an observation to a project, optionally
// creating a rule to retag all matching unassigned ticks retroactively.
//
// When a rule is created, the rule insert + retroactive retag run inside
// a single transaction: if either fails, neither commits. Without this,
// a crash between the two would leave an orphan rule with no historical
// ticks attributed, or — worse — a concurrent poll tick arriving between
// the two steps could insert new matching ticks that the retag would miss.
func (s *AntitimelyService) TagSignature(args rpcapi.TagSignatureArgs, reply *rpcapi.TagSignatureReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	now := time.Now().Unix()

	proj, err := s.Q.GetProjectByName(ctx, args.ProjectName)
	if err != nil {
		if !args.CreateProject {
			return err
		}
		id, err2 := s.Q.AddProject(ctx, store.AddProjectParams{Name: args.ProjectName, CreatedAt: now})
		if err2 != nil {
			return err2
		}
		s.Cache.ArmProject(id)
		proj.ID = id
		proj.Name = args.ProjectName
	}

	if args.Rule == nil {
		if err := s.Q.RetagSingleObservation(ctx, store.RetagSingleObservationParams{
			ProjectID:     sql.NullInt64{Int64: proj.ID, Valid: true},
			ObservationID: args.ObservationID,
		}); err != nil {
			return err
		}
		reply.RuleCreated = false
		reply.TicksRetagged = -1
		return nil
	}

	if args.Rule.MatchCWDPrefix != "" {
		if err := domain.ValidateCwdPattern(args.Rule.MatchCWDPrefix); err != nil {
			return err
		}
	}

	// Read the observation being tagged before opening the transaction: its
	// space_id scopes the retroactive sweep below.
	obs, err := s.Q.GetObservation(ctx, args.ObservationID)
	if err != nil {
		return fmt.Errorf("observation %d: %w", args.ObservationID, err)
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback()
		}
	}()
	qtx := s.Q.WithTx(tx)

	rid, err := qtx.AddRule(ctx, store.AddRuleParams{
		ProjectID:        proj.ID,
		Priority:         args.Rule.Priority,
		MatchBundleID:    nullStr(args.Rule.MatchBundleID),
		MatchTitleSubstr: nullStr(args.Rule.MatchTitleSubstr),
		MatchBinaryName:  nullStr(args.Rule.MatchBinaryName),
		MatchCwdPrefix:   nullStr(args.Rule.MatchCWDPrefix),
		CreatedAt:        now,
	})
	if err != nil {
		return err
	}

	// The space sentinel is the tagged OBSERVATION's space, not anything the
	// client sent: observations fork by space, so two visually identical
	// review rows can exist for the same cwd in different spaces, and a
	// cwd-only rule swept with a don't-care space clause would retag BOTH
	// spaces' unassigned ticks into one project — silently undoing the
	// separation this feature exists to create. An observation with no space
	// (focus signals, and any work outside herdr) keeps the clause
	// don't-care, preserving the pre-space behaviour exactly.
	bundleNull := nullStr(args.Rule.MatchBundleID)
	titleNull := nullStr(args.Rule.MatchTitleSubstr)
	binaryNull := nullStr(args.Rule.MatchBinaryName)
	spaceNull := nullStr(obs.SpaceID)

	var bundleCol2 interface{}
	if bundleNull.Valid {
		bundleCol2 = bundleNull.String
	}
	var titleCol4 interface{}
	if titleNull.Valid {
		titleCol4 = titleNull.String
	}
	var binaryCol6 interface{}
	if binaryNull.Valid {
		binaryCol6 = binaryNull.String
	}
	var spaceCol8 interface{}
	if spaceNull.Valid {
		spaceCol8 = spaceNull.String
	}
	count, err := qtx.ApplyRuleRetroactivelyCounted(ctx, store.ApplyRuleRetroactivelyCountedParams{
		ProjectID:  sql.NullInt64{Int64: proj.ID, Valid: true},
		Column2:    bundleCol2,
		BundleID:   args.Rule.MatchBundleID,
		Column4:    titleCol4,
		Column5:    titleNull,
		Column6:    binaryCol6,
		BinaryName: args.Rule.MatchBinaryName,
		Column8:    spaceCol8,
		SpaceID:    spaceNull.String,
		CwdPattern: nullStr(args.Rule.MatchCWDPrefix),
	})
	if err != nil {
		return err
	}

	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	committed = true

	reply.RuleCreated = true
	reply.RuleID = rid
	reply.TicksRetagged = count
	return s.ReloadCache()
}

// IgnoreSignature marks an observation so it won't appear in the review queue.
func (s *AntitimelyService) IgnoreSignature(args rpcapi.IgnoreSignatureArgs, reply *rpcapi.IgnoreSignatureReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	return s.Q.IgnoreObservation(ctx, store.IgnoreObservationParams{
		ObservationID: args.ObservationID,
		IgnoredAt:     time.Now().Unix(),
	})
}

// RulesList returns all rules joined with their project name.
func (s *AntitimelyService) RulesList(args rpcapi.RulesListArgs, reply *rpcapi.RulesListReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	rows, err := s.Q.ListRules(ctx)
	if err != nil {
		return err
	}
	reply.Items = make([]rpcapi.Rule, 0, len(rows))
	for _, r := range rows {
		reply.Items = append(reply.Items, rpcapi.Rule{
			ID:               r.ID,
			ProjectName:      r.ProjectName,
			Priority:         r.Priority,
			MatchBundleID:    r.MatchBundleID.String,
			MatchTitleSubstr: r.MatchTitleSubstr.String,
			MatchBinaryName:  r.MatchBinaryName.String,
			MatchCWDPrefix:   r.MatchCwdPrefix.String,
			MatchSpaceID:     r.MatchSpaceID.String,
		})
	}
	return nil
}

// RuleDelete removes a rule by ID and refreshes the cache.
func (s *AntitimelyService) RuleDelete(args rpcapi.RuleDeleteArgs, reply *rpcapi.RuleDeleteReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	if err := s.Q.DeleteRule(ctx, args.ID); err != nil {
		return err
	}
	return s.ReloadCache()
}

// RuleAdd creates a rule directly (no retroactive retag — unlike
// TagSignature, this is not tied to a specific observation). It reloads the
// cache so the rule takes effect immediately, without requiring a SIGHUP.
func (s *AntitimelyService) RuleAdd(args rpcapi.RuleAddArgs, reply *rpcapi.RuleAddReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	// Validate here, not only in the CLI: this handler is the RPC boundary,
	// so any other caller (a script, a future menu path, a retry of an old
	// client) would otherwise be able to store a pattern whose live matcher
	// (path.Match) and retroactive SQL (SQLite GLOB) disagree.
	if args.MatchCWDPrefix != "" {
		if err := domain.ValidateCwdPattern(args.MatchCWDPrefix); err != nil {
			return err
		}
	}
	proj, err := s.Q.GetProjectByName(ctx, args.ProjectName)
	if err != nil {
		return fmt.Errorf("project %q: %w", args.ProjectName, err)
	}
	id, err := s.Q.AddRule(ctx, store.AddRuleParams{
		ProjectID:        proj.ID,
		Priority:         args.Priority,
		MatchBundleID:    nullStr(args.MatchBundleID),
		MatchTitleSubstr: nullStr(args.MatchTitleSubstr),
		MatchBinaryName:  nullStr(args.MatchBinaryName),
		MatchCwdPrefix:   nullStr(args.MatchCWDPrefix),
		MatchSpaceID:     nullStr(args.MatchSpaceID),
		CreatedAt:        time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	reply.ID = id
	return s.ReloadCache()
}

// Report returns per-project tick totals and unassigned tick count for a time range.
func (s *AntitimelyService) Report(args rpcapi.ReportArgs, reply *rpcapi.ReportReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	rows, err := s.Q.TotalsByProject(ctx, store.TotalsByProjectParams{Ts: args.FromUnix, Ts_2: args.ToUnix})
	if err != nil {
		return err
	}
	reply.Totals = make(map[string]int64, len(rows))
	for _, r := range rows {
		reply.Totals[r.Name] = r.TickCount * int64(s.TickIntervalSeconds)
	}
	unassigned, err := s.Q.UnassignedTicksInRange(ctx, store.UnassignedTicksInRangeParams{Ts: args.FromUnix, Ts_2: args.ToUnix})
	if err != nil {
		return err
	}
	reply.Unassigned = unassigned * int64(s.TickIntervalSeconds)

	// Per-company deduped seconds, same COUNT(DISTINCT ts) convention as the
	// Status rollup (a second worked on two projects of one company bills
	// once). Projects with no company roll into one "(no company)" row,
	// sorted last to match Status.
	coRows, err := s.Q.CompanyDedupTotalsInRange(ctx, store.CompanyDedupTotalsInRangeParams{Ts: args.FromUnix, Ts_2: args.ToUnix})
	if err != nil {
		return err
	}
	var noCompany *rpcapi.CompanyTotals
	var companies []*rpcapi.CompanyTotals
	for _, r := range coRows {
		ct := &rpcapi.CompanyTotals{
			BillableSeconds: r.TickCount * int64(s.TickIntervalSeconds),
		}
		if !r.Name.Valid {
			ct.Name = "(no company)"
			noCompany = ct
		} else {
			ct.Name = r.Name.String
			companies = append(companies, ct)
		}
	}
	sort.Slice(companies, func(i, j int) bool { return companies[i].Name < companies[j].Name })
	if noCompany != nil {
		companies = append(companies, noCompany)
	}
	reply.Companies = make([]rpcapi.CompanyTotals, len(companies))
	for i, ct := range companies {
		reply.Companies[i] = *ct
	}
	return nil
}

// Summary returns per-project tracked hours grouped by company for an arbitrary
// date range, along with unassigned seconds and the cwd prefixes known for each
// project (derived from its match_cwd_prefix rules).
func (s *AntitimelyService) Summary(args rpcapi.SummaryArgs, reply *rpcapi.SummaryReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	tickSec := int64(s.TickIntervalSeconds)

	// Per-project tick totals in range.
	totalRows, err := s.Q.TotalsByProject(ctx, store.TotalsByProjectParams{Ts: args.FromUnix, Ts_2: args.ToUnix})
	if err != nil {
		return err
	}
	secondsByName := map[string]int64{}
	for _, r := range totalRows {
		secondsByName[r.Name] = r.TickCount * tickSec
	}

	// Projects with company info.
	projRows, err := s.Q.ListProjectsWithCompany(ctx)
	if err != nil {
		return err
	}

	// Collect cwd prefixes per project ID from rules.
	ruleRows, err := s.Q.ListRulesForCache(ctx)
	if err != nil {
		return err
	}
	cwdByProjectID := map[int64][]string{}
	seen := map[int64]map[string]bool{}
	for _, r := range ruleRows {
		if !r.MatchCwdPrefix.Valid || r.MatchCwdPrefix.String == "" {
			continue
		}
		if seen[r.ProjectID] == nil {
			seen[r.ProjectID] = map[string]bool{}
		}
		prefix := r.MatchCwdPrefix.String
		if !seen[r.ProjectID][prefix] {
			seen[r.ProjectID][prefix] = true
			cwdByProjectID[r.ProjectID] = append(cwdByProjectID[r.ProjectID], prefix)
		}
	}

	// Group projects by company, applying optional filters.
	type compKey struct {
		id   int64
		name string
	}
	compMap := map[compKey]*rpcapi.SummaryCompany{}
	var noCompany *rpcapi.SummaryCompany

	for _, pr := range projRows {
		// Optional project / company filters.
		if args.ProjectName != "" && pr.Name != args.ProjectName {
			continue
		}
		if args.CompanyName != "" {
			if !pr.CompanyID.Valid || pr.CompanyName.String != args.CompanyName {
				continue
			}
		}

		sp := rpcapi.SummaryProject{
			Name:        pr.Name,
			Seconds:     secondsByName[pr.Name],
			CwdPrefixes: cwdByProjectID[pr.ID],
		}

		if !pr.CompanyID.Valid {
			if noCompany == nil {
				noCompany = &rpcapi.SummaryCompany{Name: "(unassigned)"}
			}
			noCompany.Projects = append(noCompany.Projects, sp)
		} else {
			ck := compKey{id: pr.CompanyID.Int64, name: pr.CompanyName.String}
			ct := compMap[ck]
			if ct == nil {
				ct = &rpcapi.SummaryCompany{Name: pr.CompanyName.String}
				compMap[ck] = ct
			}
			ct.Projects = append(ct.Projects, sp)
		}
	}

	// Sort companies by name.
	compKeys := make([]compKey, 0, len(compMap))
	for k := range compMap {
		compKeys = append(compKeys, k)
	}
	sort.Slice(compKeys, func(i, j int) bool {
		return compKeys[i].name < compKeys[j].name
	})
	for _, k := range compKeys {
		reply.Companies = append(reply.Companies, *compMap[k])
	}
	if noCompany != nil {
		reply.Companies = append(reply.Companies, *noCompany)
	}

	// Unassigned ticks in range.
	unassigned, err := s.Q.UnassignedTicksInRange(ctx, store.UnassignedTicksInRangeParams{Ts: args.FromUnix, Ts_2: args.ToUnix})
	if err != nil {
		return err
	}
	reply.UnassignedSeconds = unassigned * tickSec
	return nil
}

// CompanyAdd creates a new company and returns its ID.
func (s *AntitimelyService) CompanyAdd(args rpcapi.CompanyAddArgs, reply *rpcapi.CompanyAddReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	id, err := s.Q.AddCompany(ctx, store.AddCompanyParams{
		Name: args.Name, CreatedAt: time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	reply.ID = id
	return nil
}

// CompanyList returns all companies ordered by name.
func (s *AntitimelyService) CompanyList(args rpcapi.CompanyListArgs, reply *rpcapi.CompanyListReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	rows, err := s.Q.ListCompanies(ctx)
	if err != nil {
		return err
	}
	reply.Items = make([]rpcapi.Company, 0, len(rows))
	for _, r := range rows {
		reply.Items = append(reply.Items, rpcapi.Company{ID: r.ID, Name: r.Name})
	}
	return nil
}

// CompanyDelete removes a company by name. companies.id -> invoices.company_id
// is ON DELETE CASCADE, so deleting a company with any invoices would
// silently vaporise their history — including any advance credit the
// company's balance is derived from. Refuse unless --force is passed.
func (s *AntitimelyService) CompanyDelete(args rpcapi.CompanyDeleteArgs, reply *rpcapi.CompanyDeleteReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	if !args.Force {
		c, err := s.Q.GetCompanyByName(ctx, args.Name)
		if err != nil {
			return fmt.Errorf("company %q not found: %w", args.Name, err)
		}
		count, err := s.Q.CountInvoicesByCompanyID(ctx, c.ID)
		if err != nil {
			return err
		}
		if count > 0 {
			return fmt.Errorf(
				"company %q has %d invoice(s); deleting it cascades to them (ON DELETE CASCADE) and would "+
					"vaporise any advance credit along with the row history — pass --force if that is intended",
				args.Name, count)
		}
	}
	return s.Q.DeleteCompanyByName(ctx, args.Name)
}

// ProjectSetCompany assigns or unassigns a company from a project.
func (s *AntitimelyService) ProjectSetCompany(args rpcapi.ProjectSetCompanyArgs, reply *rpcapi.ProjectSetCompanyReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	var companyID sql.NullInt64
	if args.CompanyName != "" {
		c, err := s.Q.GetCompanyByName(ctx, args.CompanyName)
		if err != nil {
			return fmt.Errorf("company %q not found: %w", args.CompanyName, err)
		}
		companyID = sql.NullInt64{Int64: c.ID, Valid: true}
	}
	return s.Q.SetProjectCompany(ctx, store.SetProjectCompanyParams{
		CompanyID: companyID,
		Name:      args.ProjectName,
	})
}

// InvoiceSend records that an invoice was sent to a company.
func (s *AntitimelyService) InvoiceSend(args rpcapi.InvoiceSendArgs, reply *rpcapi.InvoiceSendReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	c, err := s.Q.GetCompanyByName(ctx, args.CompanyName)
	if err != nil {
		return fmt.Errorf("company %q not found: %w", args.CompanyName, err)
	}
	sentAt := args.SentAtUnix
	if sentAt == 0 {
		sentAt = time.Now().Unix()
	}
	id, err := s.Q.AddInvoice(ctx, store.AddInvoiceParams{
		CompanyID: c.ID,
		SentAt:    sentAt,
		Note:      args.Note,
		CreatedAt: time.Now().Unix(),
	})
	if err != nil {
		return err
	}
	reply.ID = id
	return nil
}

// InvoiceList returns invoices, optionally filtered to a single company.
func (s *AntitimelyService) InvoiceList(args rpcapi.InvoiceListArgs, reply *rpcapi.InvoiceListReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	if args.CompanyName == "" {
		rows, err := s.Q.ListAllInvoices(ctx)
		if err != nil {
			return err
		}
		for _, r := range rows {
			reply.Items = append(reply.Items, rpcapi.InvoiceEntry{
				ID: r.ID, CompanyName: r.CompanyName, SentAtUnix: r.SentAt, Note: r.Note,
				Number: r.Number.String, Kind: r.Kind, TotalCents: r.TotalCents.Int64,
				CreditAppliedCents: r.CreditAppliedCents, Currency: r.Currency.String,
			})
		}
		return nil
	}
	c, err := s.Q.GetCompanyByName(ctx, args.CompanyName)
	if err != nil {
		return fmt.Errorf("company %q not found: %w", args.CompanyName, err)
	}
	rows, err := s.Q.ListInvoicesByCompany(ctx, c.ID)
	if err != nil {
		return err
	}
	for _, r := range rows {
		reply.Items = append(reply.Items, rpcapi.InvoiceEntry{
			ID: r.ID, CompanyName: r.CompanyName, SentAtUnix: r.SentAt, Note: r.Note,
			Number: r.Number.String, Kind: r.Kind, TotalCents: r.TotalCents.Int64,
			CreditAppliedCents: r.CreditAppliedCents, Currency: r.Currency.String,
		})
	}
	return nil
}

// InvoiceDelete removes an invoice by ID. The credit balance is derived from
// invoice rows (SUM(advance totals) - SUM(credit_applied_cents)), so
// deleting a row that carries advance credit re-issues money the client
// already saw consumed on a PDF that is still sitting on disk / in their
// inbox. Refuse those deletes unless --force is passed.
func (s *AntitimelyService) InvoiceDelete(args rpcapi.InvoiceDeleteArgs, reply *rpcapi.InvoiceDeleteReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	if !args.Force {
		inv, err := s.Q.GetInvoiceByID(ctx, args.ID)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("invoice %d not found", args.ID)
			}
			return err
		}
		if inv.Kind == "advance" || inv.CreditAppliedCents > 0 {
			return fmt.Errorf(
				"invoice %s carries advance credit (kind=%s, applied=%d cents); deleting it changes the credit "+
					"balance while the client still holds the PDF at %s — pass --force if that is intended",
				inv.Number.String, inv.Kind, inv.CreditAppliedCents, inv.PdfPath.String)
		}
	}
	return s.Q.DeleteInvoice(ctx, args.ID)
}

// SetCompanyBilling updates a company's billing configuration.
func (s *AntitimelyService) SetCompanyBilling(args rpcapi.SetCompanyBillingArgs, reply *rpcapi.SetCompanyBillingReply) error {
	ctx, cancel := handlerCtx()
	defer cancel()
	return s.Q.SetCompanyBilling(ctx, store.SetCompanyBillingParams{
		Name:        args.Name,
		BillingMode: args.BillingMode,
		Currency:    nullStr(args.Currency),
		RateCents:   nullInt(args.RateCents),
		BilledFrom:  nullStr(args.BilledFrom),
	})
}

// nullStr converts a non-empty string to a valid NullString; empty -> invalid.
func nullStr(s string) sql.NullString {
	if s == "" {
		return sql.NullString{}
	}
	return sql.NullString{String: s, Valid: true}
}

// nullInt returns sql.NullInt64 with Valid=true iff n != 0.
func nullInt(n int64) sql.NullInt64 {
	if n == 0 {
		return sql.NullInt64{}
	}
	return sql.NullInt64{Int64: n, Valid: true}
}
