# Multi-device billing sync Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** `atl invoice generate` and a new `atl invoice hours` count company time as the union of this Mac's ticks and the other Mac's synced time, synced every 5 minutes and on demand, with one billing timezone.

**Architecture:** Each daemon uploads, per UTC hour, merged `[start,end)` spans per company (plus untagged seconds and company-resolved human-input timestamps) to the existing `antitimely-server`, found by a high-watermark scan instead of per-tick triggers. The Mac that generates invoices hosts the server; before computing, it asks the server to make every other device flush (server-streaming `WatchCommands` + `RequestSync`/`AckSync`), fetches the other devices' spans, and unions them with its own ticks.

**Tech Stack:** Go, SQLite (`modernc.org/sqlite`, single connection), Connect RPC + protobuf (`buf generate`), `net/rpc` for the local CLI, `tailscale serve` for HTTPS.

**Spec:** `docs/superpowers/specs/2026-12-08-multi-device-billing-sync-design.md`

## Global Constraints

- Default `sync_interval` is `5m`; configurable `15s` to `1h`. Flush also runs on daemon shutdown and when the server requests it.
- No extra DB writes per tick from sync; no sync wakeups between flushes except the stream keepalive.
- Stored and compared time is UTC epoch seconds, half-open `[START, END)`. `billing_zone` default `Europe/Madrid` drives day grouping, the overnight rule and `--from/--to` parsing.
- A tick at `ts` covers `[ts, ts + tickSec)`. A single-device period must bill exactly `COUNT(DISTINCT ts)` ticks as today.
- Never upload paths, window titles, rules or code. Only company names, spans, untagged-second counts and company-resolved input timestamps leave a device.
- Company names are case-sensitive and must match across devices.
- `generate` refuses when any non-revoked other device did not ack the sync request; `--allow-stale-device` overrides. A device that is no longer used is retired with the existing `RevokeDevice`.
- Only the server-hosting Mac generates invoices. Its own ticks are read locally, never via the server.
- `queries.sql` stays ASCII-only; edit it, then `make sqlc`. Keep OS calls in `internal/osbridge` (none are needed here). CLI is stdlib `flag` with flags before positionals; update both the dispatch switch and `printUsage`.
- Commit only when the user asks (global rule); never add attribution trailers. Work on branch `feat/multi-device-sync` created from `main`; do not push.

## Review Focus

Failure modes the spec implies that a user would hit, most likely first. Each has a pinning test in the task named.

1. A long-lived stream or a 30 s `RequestSync` wait killed by the server's 15 s `WriteTimeout`/12 s `ReadTimeout` or the client's 12 s `Timeout` (Tasks 5, 7).
2. Retagging, pausing, deleting, or re-companying ticks that were already uploaded leaves stale spans on the server, over-billing (Task 6).
3. DST-change day and a window crossing midnight in both zones give wrong day totals or double-count the same instant (Task 2).
4. Two devices' differently-phased 5 s grids, adjacent or partially overlapping spans, change a single-device total (Tasks 2, 8).
5. The other device offline, the server unreachable, or sync unconfigured: the invoice must refuse, or behave exactly as today, never come out silently short (Task 8).
6. First sync after long downtime blocks the poll loop or exceeds request limits (Task 6).

## File Structure

- Create `internal/activity/activity.go` (+ `_test.go`): pure span/union/day-split math.
- Modify `api/antitimely/sync/v1/sync.proto`, `Makefile`, create `buf.yaml`; regenerate `internal/syncapi/v1/...`.
- Create `internal/syncserver/activity.go`: `PushActivity`, `CompanyActivity`. Create `internal/syncserver/commands.go`: hub, `WatchCommands`, `RequestSync`, `AckSync`. Modify `migrations.go`, `service.go` (device auth, `Close`, deadline wrapper).
- Replace `internal/syncclient/outbox.sql` with `activity.sql`; rewrite `worker.go` flush; create `internal/syncclient/activity.go` (collect/push), `commands.go` (watch, `RequestSync`, `Activity`).
- Modify `internal/daemon/config_file.go`, `daemon.go`, `rpc.go`, `rpc_invoice.go`; create `internal/daemon/crossdevice.go`, `rpc_hours.go`.
- Modify `internal/rpcapi/api.go`, `internal/cli/invoice.go`, `internal/cli/client.go`, `internal/cli/dispatch.go`, `internal/cli/sync.go`.
- Docs: `README.md`, `docs/billing-runbook.md`, `CLAUDE.md`.

---

### Task 1: Branch, proto contract and codegen

**Files:**
- Create: `buf.yaml`; Modify: `Makefile`, `api/antitimely/sync/v1/sync.proto`; Regenerate: `internal/syncapi/v1/sync.pb.go`, `internal/syncapi/v1/syncv1connect/sync.connect.go`

**Interfaces:**
- Produces (Go, package `syncv1`): `Span{StartUnix,EndUnix int64}`, `CompanySpans{Company string; Spans []*Span}`, `HourActivity{HourStartUnix, Revision, UntaggedSeconds int64; Companies []*CompanySpans}`, `HumanInput{Company string; TsUnix int64}`, `PushActivityRequest{DeviceId string; Hours []*HourActivity; Inputs []*HumanInput}`, `CompanyActivityRequest{Company string; StartUnix, EndUnix int64; ExcludeDeviceId string; LateBeforeUnix, LateChangedAfterUnix int64}`, `DeviceActivity{DeviceId, DeviceName string; Spans []*Span; InputTsUnix []int64; UntaggedSeconds, LateSeconds int64}`, `Command` (oneof `SyncNow{RequestId string}` / `Heartbeat`), `RequestSyncRequest{TimeoutSeconds int32}`, `DeviceSyncStatus{DeviceId, DeviceName string; Connected, Acked bool; LastPushUnix int64}`, `AckSyncRequest{RequestId string}`. RPCs on `SyncService`: `PushActivity`, `CompanyActivity`, `WatchCommands` (server stream of `Command`), `RequestSync`, `AckSync`.

- [ ] **Step 1: `git switch -c feat/multi-device-sync`** (from `main`, no upstream). Verify `git rev-parse --abbrev-ref @{u}` errors (no upstream).
- [ ] **Step 2: Extend `sync.proto`** with exactly the messages/RPCs in Interfaces. All new RPCs authenticate with a device token except as noted in Tasks 3-5. Leave existing messages untouched.
- [ ] **Step 3: Add `buf.yaml`** (`version: v2`, `modules: [{path: api}]`) and a Makefile target `proto: go run github.com/bufbuild/buf/cmd/buf@v1.50.0 generate`; add it to `.PHONY` and `help`.
- [ ] **Step 4: Run `make proto`.** Expected: regenerated files differ only by the new symbols; `go build ./...` passes. If `buf` cannot be fetched, stop and ask.
- [ ] **Step 5: Commit** `feat(sync): activity, company query and command RPC contract`.

---

### Task 2: `internal/activity` span math

**Files:** Create `internal/activity/activity.go`, `internal/activity/activity_test.go`

**Interfaces (produces, all pure, no deps beyond stdlib):**
```go
type Span struct{ Start, End int64 } // [Start, End), Start < End
func FromTicks(ticks []int64, tickSec int) []Span   // unsorted/dup ok; adjacent ticks merge
func Union(sets ...[]Span) []Span                    // sorted; overlapping AND touching merge
func Seconds(spans []Span) int64
func Clip(spans []Span, from, to int64) []Span
func GridTicks(spans []Span, tickSec int) []int64    // per span: n = max(1, round-half-up(L/tickSec)); Start+k*tickSec
func SplitHours(spans []Span) map[int64][]Span       // key = UTC hour start; spans clipped at hour edges
func SplitByDay(spans []Span, loc *time.Location) map[string]int64 // "2006-01-02" -> seconds, DST-aware
```

- [ ] **Step 1: Write failing tests** (table tests, exact values):
  - `TestFromTicksMergesAdjacent`: ticks `{100,105,110,200}`, tickSec 5 → `{100,115},{200,205}`.
  - `TestUnionOverlapAndTouch`: `{0,10},{10,20}` ∪ `{15,30}` → `{0,30}`; `Seconds`=30.
  - `TestGridTicksSingleDeviceIdentity`: for any ticks on a 5 s grid, `GridTicks(FromTicks(t,5),5)` equals sorted unique `t` (property test over 200 random sets).
  - `TestGridTicksPhaseShift`: local `{0,5}` ∪ remote `{2,7}` → union `{0,7}`, L=7, 1 tick (`round(1.4)`); local `{0,5}` ∪ remote `{4,9}` → L=9, 2 ticks.
  - `TestSplitHoursClipsAtBoundary`: span `{3590,3620}` → hours `0:{3590,3600}`, `3600:{3600,3620}`.
  - `TestSplitByDayDST`: `Europe/Madrid`, span covering all of 2027-03-28 (23-hour day) = 82800 s, and 2027-10-31 (25-hour day) = 90000 s.
  - `TestSplitByDayCrossesMidnightBothZones`: the instant 2026-12-08 22:30 UTC-... use one span `2026-12-08T22:00Z..2026-12-08T23:30Z`; in `Europe/Madrid` it falls on 12-08 (1h) and 12-09 (0.5h); in `America/Toronto` entirely 12-08; total identical in both zones.
- [ ] **Step 2: Run `go test ./internal/activity/ -count=1`.** Expected: FAIL (undefined).
- [ ] **Step 3: Implement** the functions above. `SplitByDay` iterates local day boundaries with `time.Date(y,m,d+1,0,0,0,0,loc)` (never adds 86400).
- [ ] **Step 4: Run tests.** Expected: PASS. **Step 5: Commit** `feat(activity): span union and day-split math`.

---

### Task 3: Server storage and `PushActivity`

**Files:** Modify `internal/syncserver/migrations.go` (append migration 6), `service.go`; Create `internal/syncserver/activity.go`; Test `internal/syncserver/activity_test.go`

**Interfaces:**
- Consumes: Task 1 messages.
- Produces: `func (s *Service) device(ctx context.Context, h http.Header) (deviceID, accountID string, err error)` (non-revoked device token; `CodeUnauthenticated` otherwise); `func (s *Service) PushActivity(ctx, *connect.Request[v1.PushActivityRequest]) (*connect.Response[v1.PushActivityResponse], error)`.
- Migration 6 tables (STRICT): `activity_hours(device_id, hour_start, revision, untagged_seconds, changed_unix, PRIMARY KEY(device_id,hour_start))`; `activity_spans(device_id, hour_start, company, start_unix, end_unix, PRIMARY KEY(device_id,hour_start,company,start_unix))` + index on `(company,start_unix)`; `activity_inputs(device_id, company, ts, PRIMARY KEY(device_id,company,ts))`; `device_sync(device_id PRIMARY KEY, last_push_unix)`.

- [ ] **Step 1: Write failing tests** (in-process `httptest` server + `syncclient`-style helper from `service_test.go`):
  - `TestPushActivityReplacesHour`: push hour H with spans A, then revision+1 with spans B → only B rows remain; `changed_unix` bumped; pushing identical content again leaves `changed_unix` unchanged.
  - `TestPushActivityIgnoresOlderRevision`: revision 5 then revision 3 for same hour → rows unchanged.
  - `TestPushActivityEmptyHourClears`: second push with no companies deletes the hour's spans.
  - `TestPushActivityValidation`: rejects `hour_start % 3600 != 0`, span outside its hour, `start >= end`, company empty or >256 bytes, >200 hours, >2000 inputs, device token for another device.
  - `TestPushActivityIdempotentInputs`: same input twice stores once.
- [ ] **Step 2: Run** `go test ./internal/syncserver/ -run 'Activity' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** migration + handlers in one transaction per request; compare old vs new spans to decide `changed_unix`; upsert `device_sync.last_push_unix = now`.
- [ ] **Step 4: Run full `go test ./internal/syncserver/ -count=1`.** Expected: PASS (existing tests unaffected). **Step 5: Commit** `feat(syncserver): store per-hour company activity`.

---

### Task 4: Server `CompanyActivity`

**Files:** Modify `internal/syncserver/activity.go`; Test `activity_test.go`

**Interfaces:**
- Consumes: `device()` from Task 3.
- Produces: `func (s *Service) CompanyActivity(ctx, *connect.Request[v1.CompanyActivityRequest]) (*connect.Response[v1.CompanyActivityResponse], error)`. For every non-revoked device in the caller's account except `ExcludeDeviceId`: spans overlapping `[start,end)` for that exact company string (clipped), input timestamps in `[start,end)`, `UntaggedSeconds` = sum over hours with `hour_start` in `[start,end)`, `LateSeconds` = total length of that company's spans with `start_unix < LateBeforeUnix` in hours whose `changed_unix > LateChangedAfterUnix` (0 when `LateBeforeUnix == 0`). Reject windows over 366 days.

- [ ] **Step 1: Write failing tests:**
  - `TestCompanyActivityExcludesCallerAndRevoked`: three devices; caller excluded via `ExcludeDeviceId`; revoked device absent.
  - `TestCompanyActivityIsolatesAccountsAndCompanies`: other account's data and a company differing only by case (`bclouder` vs `BClouder`) are not returned.
  - `TestCompanyActivityClipsToWindow`: span `{90,130}`, window `[100,120)` → `{100,120}`.
  - `TestCompanyActivityLateSeconds`: hour changed after the cutoff, spans before `LateBeforeUnix` → counted; unchanged old hour → 0.
- [ ] **Step 2: Run** them; Expected FAIL. **Step 3: Implement.** **Step 4: Run** `go test ./internal/syncserver/ -count=1`; PASS. **Step 5: Commit** `feat(syncserver): query other devices' company activity`.

---

### Task 5: Server commands hub (`WatchCommands`, `RequestSync`, `AckSync`)

**Files:** Create `internal/syncserver/commands.go`; Modify `service.go` (hub field, `Close()`, deadline wrapper in `Handler()`), `cmd/antitimely-server/main.go` (call `srv.RegisterOnShutdown(service.Close)`); Test `commands_test.go`

**Interfaces:**
- Produces: `func (s *Service) WatchCommands(ctx, *connect.Request[v1.WatchCommandsRequest], *connect.ServerStream[v1.Command]) error` (device-auth; one live stream per device, a new connection replaces the old; sends `Heartbeat` every `heartbeatEvery` (package var, default 20 s); returns on ctx done); `RequestSync` (device-auth; targets = other non-revoked devices of the account; sends `SyncNow{RequestId}` to connected ones; waits until all connected targets ack or `TimeoutSeconds` (clamp 1-120, default 30); returns `DeviceSyncStatus` for every target, `Acked` false for unconnected/timeouts, `LastPushUnix` from `device_sync`); `AckSync` (device-auth; marks ack, sets `device_sync.last_push_unix = now`); `func (s *Service) Close()` ends all streams.
- `Handler()` wraps the `WatchCommands` and `RequestSync` procedure paths so each request clears its write/read deadlines via `http.NewResponseController(w).SetWriteDeadline(time.Time{})` / `SetReadDeadline(time.Time{})` (ignore `ErrNotSupported`).

- [ ] **Step 1: Write failing tests:**
  - `TestWatchCommandsReceivesSyncNowAndHeartbeat` (`heartbeatEvery = 50ms`): connect as device B; A calls `RequestSync`; B gets `SyncNow`, calls `AckSync`; A's response has B `Connected && Acked`.
  - `TestRequestSyncOfflineDevice`: B never connects → `Connected=false, Acked=false`, `LastPushUnix` from its last push; returns after the targets resolve without waiting the full timeout.
  - `TestRequestSyncTimeout`: B connected but never acks, `TimeoutSeconds=1` → `Connected=true, Acked=false` after ~1 s.
  - `TestStreamSurvivesServerWriteTimeout` (**Review Focus 1**): serve via `http.Server{WriteTimeout: 300ms, ReadTimeout: 300ms}`, `heartbeatEvery=100ms`; stream stays open and receives >=8 heartbeats over 1 s.
  - `TestRequestSyncSurvivesWriteTimeout`: same server limits; B acks after 700 ms; A's call succeeds.
  - `TestWatchReplacedConnection`: second `WatchCommands` for the same device ends the first.
- [ ] **Step 2: Run** `go test ./internal/syncserver/ -run 'Watch|RequestSync|Stream' -count=1`. Expected FAIL.
- [ ] **Step 3: Implement** the hub (mutex, `map[deviceID]*conn`, pending acks keyed by request id). **Step 4: Run** `go test ./internal/syncserver/ ./cmd/antitimely-server/ -count=1 -race`; PASS. **Step 5: Commit** `feat(syncserver): on-demand sync commands`.

---

### Task 6: Client collection and upload (watermark scan)

**Files:** Delete `internal/syncclient/outbox.sql`; Create `internal/syncclient/activity.sql` (embedded as `schema`), `internal/syncclient/activity.go`; Modify `worker.go` (`Configure`, `Flush`, `Status`), Test `internal/syncclient/worker_test.go` (rewrite `TestOutageReplayAndProjectEdits`), new `activity_test.go`

**Interfaces:**
- Consumes: Task 2 `activity`, Task 1 messages, Task 3 server.
- Produces: `Config{Endpoint, TokenFile string; Interval time.Duration}` (zero `Interval` means 5 m; outside 15 s-1 h is an error that disables sync like other config errors); `func (w *Worker) SetInputCompany(f func(cwd, sessionID string) string)`; `func (w *Worker) Flush(ctx context.Context) (sent int, err error)` (sent = hours + inputs uploaded; safe for concurrent callers via a mutex); `Status.Pending` = hours waiting to upload.
- `activity.sql`: keep `sync_state`; add `sync_progress(singleton=1, tick_watermark, input_rowid_watermark, revision)` and `sync_dirty_hours(hour_start PRIMARY KEY)`; `DROP TRIGGER IF EXISTS` for all seven old triggers; keep the old tables untouched; triggers (only these) `sync_tick_retag` (AFTER UPDATE OF project_id ON ticks, `WHEN NEW.project_id IS NOT OLD.project_id AND OLD.ts <= watermark`), `sync_tick_delete` (AFTER DELETE ON ticks, same guard), `sync_project_changed` (AFTER UPDATE OF company_id, paused ON projects: marks hours of that project's ticks with `ts <= watermark`). No `AFTER INSERT ON ticks` trigger.
- Collection rule: hours to send = `sync_dirty_hours` ∪ hours of ticks with `ts > tick_watermark`, ascending, 24 hours per request. A company's spans in an hour come from ticks joined to projects with `company_id IS NOT NULL AND paused = 0`, spans via `activity.FromTicks` using the stored tick interval, clipped to the hour. `UntaggedSeconds` = distinct ticks in the hour with `project_id IS NULL` or a project without company, excluding observations in `ignored_observations`, times tickSec. Inputs: `human_inputs` rows with `rowid > input_rowid_watermark`, company from the resolver (unresolved are dropped but advance the watermark; with no resolver set, inputs are not sent and the watermark does not move), 2000 per request. Claim dirty hours by deleting them before computing and re-insert on failure; advance `tick_watermark` to the max tick `ts` read, only after a successful push; increment `revision` once per request.

- [ ] **Step 1: Write failing tests:**
  - `TestFlushUploadsCompanySpansNotTicks`: 3 ticks at 100,105,110 (project of company `BClouder`) → one `PushActivity` with hour 0, company `BClouder`, span `{100,115}`; none of the observation `cwd`/`window_title` strings (`PRIVATE ...`) appear anywhere in the server DB.
  - `TestFlushOnlyResendsNewHours`: second `Flush` with no new ticks sends nothing (`sent == 0`, no request).
  - `TestRetagDeleteAndCompanyChangeResendHour` (**Review Focus 2**): after upload, (a) `UPDATE ticks SET project_id` to a project of another company, (b) `DELETE` a tick, (c) `UPDATE projects SET paused=1`, (d) `UPDATE projects SET company_id` → each followed by `Flush`; the server's spans for that hour match the local company query each time.
  - `TestFlushOutageKeepsDirtyAndWatermark`: server returns 503 → `Flush` errors; dirty hours and watermark unchanged; next successful `Flush` sends them; a lost ack (commit then drop reply) resends idempotently with no double count.
  - `TestFlushChunksHistory` (**Review Focus 6**): 100 hours of ticks → exactly 5 requests of at most 24 hours; and a push handler that blocks while the test inserts a tick on the local DB shows the insert succeeds (connection not held during the network call).
  - `TestFlushSendsUntaggedAndResolvedInputs`: untagged and ignored ticks counted correctly; inputs only for companies the resolver returns; backfilled input with an old `ts` but new rowid is sent.
  - `TestConfigureRejectsBadInterval`: `Interval: 5*time.Second` and `2*time.Hour` disable sync with an error.
- [ ] **Step 2: Run** `go test ./internal/syncclient/ -count=1`. Expected FAIL.
- [ ] **Step 3: Implement** per Interfaces. `Worker.Run` is rewritten in Task 7; here keep it compiling by leaving the old loop calling the new `Flush`.
- [ ] **Step 4: Run** `go test ./internal/syncclient/ -count=1 -race`; PASS. **Step 5: Commit** `feat(syncclient): upload company spans by watermark`.

---

### Task 7: Client run loop, stream and cross-device queries

**Files:** Modify `internal/syncclient/worker.go` (`Run`), Create `internal/syncclient/commands.go`; Test `commands_test.go`

**Interfaces:**
- Produces:
```go
type DeviceStatus struct{ DeviceID, Name string; Connected, Acked bool; LastPushUnix int64 }
type DeviceActivity struct{ DeviceID, Name string; Spans []activity.Span; Inputs []int64; UntaggedSeconds, LateSeconds int64 }
type LateQuery struct{ BeforeUnix, ChangedAfterUnix int64 }
type Peer interface { // what the daemon's invoice code needs; *Worker implements it
    Status(ctx context.Context) (Status, error)
    RequestSync(ctx context.Context, wait time.Duration) ([]DeviceStatus, error)
    Activity(ctx context.Context, company string, from, to int64, late LateQuery) ([]DeviceActivity, error)
}
func NewStreamClient(endpoint string) syncv1connect.SyncServiceClient // no overall http Timeout, same redirect policy
func (w *Worker) DeviceID() string
```
- `Run(ctx)`: timer loop flushing every `Interval` (first flush 10 s after start, error backoff 15 s doubling to the interval with jitter); a watch goroutine holding `WatchCommands`: on `SyncNow` run `Flush` then `AckSync{RequestId}` (ack only after a successful flush); on 60 s of silence (no command or heartbeat) cancel and reconnect with 5 s-60 s backoff; on `ctx.Done` do a final `Flush` with a fresh 3 s deadline. `RequestSync`/`Activity` use device auth and the stream client's no-timeout transport with the caller's context deadline.

- [ ] **Step 1: Write failing tests** (real `syncserver` + `httptest`):
  - `TestRunFlushesOnInterval`: `Interval=15s` is too slow for tests; expose an unexported `interval` override via `export_test.go`; assert two flushes ~150 ms apart and none in between.
  - `TestSyncNowFlushesThenAcks`: device B (worker running, new ticks present); device A's `RequestSync(ctx, 5s)` returns B `Acked`, and B's new ticks are already on the server before the ack.
  - `TestStreamReconnectsAfterServerRestart`; `TestSilentStreamIsDroppedAfterIdle` (idle limit via `export_test.go`, 200 ms).
  - `TestWatchSurvivesLongerThanHTTPClientTimeout` (**Review Focus 1**): make the regular client's timeout a package var `unaryTimeout` (default 12 s, used by `HTTPClient()`), set it to 300 ms in the test; the watch stream built with `NewStreamClient` still receives heartbeats after 1 s, while a unary call that outlasts 300 ms fails.
  - `TestRunFinalFlushOnShutdown`: cancel context with pending ticks → they reach the server.
  - `TestActivityReturnsOtherDevicesOnly`.
- [ ] **Step 2: Run** expected FAIL. **Step 3: Implement.** **Step 4: Run** `go test ./internal/syncclient/ -count=1 -race`; PASS. **Step 5: Commit** `feat(syncclient): timer, command stream and peer queries`.

---

### Task 8: Billing zone, config, and cross-device invoice hours

**Files:** Modify `internal/daemon/config_file.go`, `daemon.go` (Config, `AntitimelyService` field `Peer syncclient.Peer` replacing `SyncWorker` for invoicing; keep `SyncWorker` for `SyncStatus` via the same value), `rpc.go`, `rpc_invoice.go`, `internal/rpcapi/api.go`, `internal/invoice/period.go` callers; Create `internal/daemon/crossdevice.go`; Test `crossdevice_test.go`, `rpc_invoice_test.go`, `config_file_test.go`; queries: add `LastInvoiceForCompany` to `queries.sql` (`sent_at, created_at` of the latest non-advance invoice) then `make sqlc`.

**Interfaces:**
- Config: `FileConfig.SyncInterval string yaml:"sync_interval"`, `FileConfig.BillingZone string yaml:"billing_zone"`; `Config.BillingZone string` (default `Europe/Madrid`); `func (c Config) Location() (*time.Location, error)`; `ApplyTo` validates both (`billing_zone: unknown time zone ...`); import `_ "time/tzdata"` in `internal/daemon`; uncomment-style docs in `DefaultConfigYAML`. `AntitimelyService.BillingLoc *time.Location` (nil falls back to `time.Local` so existing tests are unchanged) with `billingLoc()`.
- `rpcapi.InvoiceGenerateArgs.AllowStaleDevice bool`; `InvoiceGenerateReply.Devices []DeviceHours` and `StaleOverridden bool`; `type DeviceHours struct{ Name string; Seconds, UntaggedSeconds, LateSeconds int64; Stale bool }` (`Seconds` = that device's own time in the window).
- `crossdevice.go`:
```go
type companyTime struct {
    Ticks        []int64            // union on the local tick grid (activity.GridTicks); sorted
    RemoteInputs []int64
    Devices      []rpcapi.DeviceHours
    StaleNames   []string
}
func (s *AntitimelyService) gatherCompanyTime(ctx context.Context, companyID int64, companyName string, from, to int64, allowStale bool) (companyTime, error)
```
  It reads local `CompanyTickTimesInRange`; if `s.Peer == nil` returns only local (behaviour identical to today). Otherwise `RequestSync` (30 s) then `Activity` (window widened by `overnightInputLookbackSec` for inputs, late query from `LastInvoiceForCompany`). Any non-acked device, or an unreachable server, is an error naming the device and its last sync time unless `allowStale`, in which case it is listed `Stale` and the invoice proceeds. `Ticks = activity.GridTicks(activity.Union(local spans, remote spans...), tickSec)` clipped to `[from,to)`.
- `InvoiceGenerate`: call `gatherCompanyTime` **before** opening the 10 s `handlerCtx` used for DB writes (re-create the context after the call, since the wait can take 30 s); `ticks = len(companyTime.Ticks)`; `unattendedOvernightTicks(ctx, companyID, from, to, ticks, remoteInputs)` uses the union ticks, local-resolved inputs plus `RemoteInputs`, and `s.billingLoc()`; replace every `.Local()` with `.In(s.billingLoc())`.

- [ ] **Step 1: Write failing tests:**
  - `TestConfigBillingZoneAndSyncInterval`: parses; default zone `Europe/Madrid`; bad zone errors; `sync_interval: 10s` rejected by the client (Task 6) but parsed here.
  - `TestInvoiceSingleDeviceUnchanged` (**Review Focus 4**): with `Peer == nil` and with a fake peer returning no devices, `Ticks` equals the old `COUNT(DISTINCT ts)` on a fixture with multi-project overlaps, a paused project and gaps.
  - `TestInvoiceUnionsOtherDevice`: fake peer returns overlapping and phase-shifted spans; `reply.Ticks` equals the expected union (hand-computed in the test) and `Devices[0].Seconds` is the device's own seconds.
  - `TestInvoiceRefusesStaleDevice` / `TestInvoiceAllowStaleDevice` / `TestInvoiceRefusesWhenServerUnreachable` (**Review Focus 5**): refusal names the device and last-sync time and writes no invoice row or PDF; override proceeds, `StaleOverridden=true`.
  - `TestOvernightUsesRemoteInputs`: night cut taken from a remote input at 23:40 Madrid; and a window evaluated in `America/Toronto` vs `Europe/Madrid` gives different cuts, proving the zone is applied.
  - `TestGenerateSyncWaitDoesNotUseHandlerDeadline`: fake peer sleeping 12 s (test-scaled via a package var) does not hit `rpcHandlerDeadline`.
- [ ] **Step 2: Run** `go test ./internal/daemon/ -run 'Config|Invoice|Overnight|Generate' -count=1`. Expected FAIL.
- [ ] **Step 3: Implement** as above; in `daemon.go` assign `Peer` only when `syncWorker != nil` (avoid the typed-nil interface trap) and call `syncWorker.SetInputCompany(svc.companyForInput)`, a method extracted from the matching logic now inlined in `unattendedOvernightTicks` (`MatchRules`, `companyParentFolder`) returning the company **name** or `""`. Add `SyncInterval` into `Config.Sync.Interval`.
- [ ] **Step 4: Run** `go test ./... -count=1`. Expected PASS. **Step 5: Commit** `feat(invoice): union company time across synced devices`.

---

### Task 9: CLI and `atl invoice hours`

**Files:** Modify `internal/cli/invoice.go`, `internal/cli/client.go`, `internal/cli/dispatch.go`, `internal/cli/sync.go`, `internal/rpcapi/api.go`; Create `internal/daemon/rpc_hours.go`; Test `internal/cli/invoice_test.go`, `internal/daemon/rpc_hours_test.go`

**Interfaces:**
- `rpcapi.CompanyHoursArgs{Company string; FromUnix, ToUnix int64; AllowStaleDevice bool}`, `CompanyHoursReply{TotalSeconds, LocalSeconds int64; Days []DayHours; Devices []DeviceHours; StaleOverridden bool}`, `DayHours{Date string; Seconds int64; ByDevice map[string]int64}` (`"this machine"` is the local key); service method `CompanyHours` (uses `gatherCompanyTime`, `activity.SplitByDay` in the billing zone, same stale rules).
- CLI: `parseOptionalDate(s string, loc *time.Location)` and `invoiceSend --at` use the billing zone from `configuredDaemon()` (`cfg.Location()`); `invoice generate --allow-stale-device`; `invoice hours [--from=] [--to=] [--allow-stale-device] <company>` (both bounds required; usage exit 64); generate output adds one line per device (`  <name>: 12.50 h (untagged 0.30 h, late 0.00 h)`) and `WARNING: <name> did not sync; its latest hours may be missing` for stale devices; `sync status` text becomes `Hours waiting to upload: N`.

- [ ] **Step 1: Write failing tests:** `TestCompanyHoursSplitsDaysInBillingZone` (Spain evening / Canada afternoon spans land on the right Madrid days; DST day = 23 h); `TestInvoiceHoursRequiresBounds` (exit 64, usage text); `TestParseOptionalDateUsesBillingZone` (`2026-12-01T10:00` in Madrid = `09:00Z`); `TestGenerateOutputListsDevicesAndStaleWarning` (golden string).
- [ ] **Step 2: Run** `go test ./internal/cli/ ./internal/daemon/ -run 'Hours|Date|Generate' -count=1`; FAIL. **Step 3: Implement**, updating the dispatch switch **and** `printUsage`. **Step 4: Run** `go test ./... -count=1`; PASS. **Step 5: Commit** `feat(cli): invoice hours and stale-device flag`.

---

### Task 10: Overhead guard, documentation and tailnet verification

**Files:** Create `internal/syncclient/bench_test.go`; Modify `README.md` (Optional device sync), `docs/billing-runbook.md` (Steps 1-3), `CLAUDE.md` (Non-obvious gotchas), `Makefile` (`bench-sync`)

- [ ] **Step 1: Write `TestSyncOverheadBudget`**, skipped unless `ANTITIMELY_SYNC_BENCH=1`: simulates one hour (720 slots x 3 observations, one transaction per slot) with sync off and on; asserts `on <= 1.25 x off` insert CPU (no per-tick trigger) and total flush CPU for the hour `<= ANTITIMELY_SYNC_BENCH_MAX_MS` (default 100); prints both figures and the DB connection hold time of the longest flush chunk. Add `make bench-sync`.
- [ ] **Step 2: Run** `ANTITIMELY_SYNC_BENCH=1 go test ./internal/syncclient/ -run Budget -v -count=1`; record the figures in the spec's benchmark section.
- [ ] **Step 3: Update docs.** README: 5-minute batching, company spans, on-demand sync, `sync_interval`, `billing_zone`, `--allow-stale-device`, `atl invoice hours`, revoking a retired device. Runbook: Step 1 uses the union and reads the per-device lines; Step 2 groups days in the billing zone; new reconciliation using `atl invoice hours`; late-hours line; module columns put other-device-only hours under Shared - Unallocated until session evidence is synced (phase 2). CLAUDE.md: new gotcha bullet for the sync design (company names must match across devices; untagged time never uploads).
- [ ] **Step 4: Write the setup section** in the README: on the host Mac `antitimely-server create-account`, `serve -listen 127.0.0.1:8080` under launchd, `tailscale serve --bg --https=443 http://127.0.0.1:8080`; `register-device` for **each** Mac (host included, because the host needs credentials to call `RequestSync`); copy `device.json` and set `sync_endpoint: https://<host>.<tailnet>.ts.net`, `sync_token_file`, `sync_interval: 5m` on each; copy the company names, billing settings and cwd rules to the other Mac so `Rumo`/`VCNA`/`BClouder` match exactly.
- [ ] **Step 5: Manual verification on the tailnet** (cannot be automated; do it with the user): (a) `curl -sN https://<host>.<tailnet>.ts.net/antitimely.sync.v1.SyncService/WatchCommands` equivalent via `atl sync status` shows the stream connected and a heartbeat is received every ~20 s for 5 minutes through `tailscale serve`; if the proxy buffers or drops it, switch the watch loop to a 50 s long-poll (stop and ask first); (b) run `atl invoice generate --dry-run BClouder` with the other Mac awake, then asleep, and confirm refusal then `--allow-stale-device`; (c) record daemon CPU for an hour sync on vs off on the M1 Pro.
- [ ] **Step 6: Run** `go vet ./... && go test ./... -count=1 -race`; PASS. **Step 7: Commit** `docs(sync): setup, runbook and overhead guard`.

---

## Self-review

- **Spec coverage:** union per company (T8), 5-minute batching and no per-tick cost (T6, T10), on-demand streaming sync with ack (T5, T7), stale policy and override (T8), billing zone and DST (T2, T8, T9), overnight rule with cross-device inputs (T6, T8), server on tailnet (T10), single-device invariance (T8), late-arriving hours report (T4, T8 `LateSeconds`), untagged warning (T6, T9), module-column fallback and phase 2 note (T10 docs), performance budget (T10), Review Focus 1-6 (T2, T5-T8). Hours in `atl invoice hours` provide the timesheet hour columns; module classification remains the manual runbook step as before.
- **Narrowings to confirm with the user:** (1) retag/delete of already-invoiced time is reported only for remote devices (`LateSeconds`), not for this Mac's own ticks; (2) the first sync of the other Mac uploads all its history, which will show as late hours until reviewed; (3) human inputs are resolved to a company name on the sending device (the spec said "timestamps"), because the overnight rule must not let one client's prompt cut another client's night.
- **Type consistency:** `Peer`, `DeviceStatus`, `DeviceActivity`, `LateQuery` (T7) are the types consumed by `crossdevice.go` (T8); `activity.Span` (T2) is used in T6-T8; `Config.Interval` (T6) is set from `sync_interval` in T8.
