# Multi-device billing sync (invoice + timesheet across two Macs)

Status: draft for approval, 2026-12-08.

## Intent

Antitimely runs on two Macs on the same Tailscale network: Rian's own Mac (Spain) and a work Mac bought by Davi, who is Rian's boss. Davi could not deliver it, so it sits in Davi's house (Canada) and Rian uses it from there. It is one person, Rian, working on both; Davi does not bill time on it. (Confirmed 2026-12-08.) When an invoice or timesheet is generated, company hours must be the **union of both machines' time** counted once per second, correct across timezones (Spain at 23:00 is Canada at ~17:00; the same instant must not be counted twice or fall on the wrong day), without making the always-busy laptops any busier.

## Goals

1. `atl invoice generate` and the timesheet hour columns use the union of local ticks and the other device's time, per company, for any window.
2. Sync is **batched every 5 minutes** (decided 2026-12-08) and **on demand** at invoice time. No real-time streaming of ticks. Five minutes caps how much time can be stranded on a machine that is lost, wiped, or taken back; benchmarks showed CPU cost is negligible at any cadence down to 15 s.
3. Sync adds no meaningful steady-state load (see Performance budget).
4. An invoice is never silently short: if a device could not be brought up to date, generation stops unless explicitly overridden.
5. Timezone-safe: storage and comparison in UTC epoch seconds; one configured billing zone for day grouping and the overnight rule.

## Non-goals

- Real-time sync, live dashboards across devices.
- Syncing observations, window titles, file paths or rules (stays local, as the README promises).
- Module/submodule classification evidence (Claude/Codex transcripts, git) from the other machine. Phase 2: hours merge first.
- More than one account, or conflict resolution of rules/projects between machines.

## Anti-goals (failure even if it works)

- Raising the daemon's CPU, wakeups or DB write rate in steady state.
- Two people's simultaneous work being merged into one without the user choosing it. This design is for **one person on two machines** (confirmed): an hour on either counts once, as overlapping projects already do. If a second person ever bills on the same invoice, the union rule is wrong and must be revisited.
- Sending anything from Davi's machine beyond company-level time spans, untagged-seconds counts and human-input timestamps (no paths, titles, rules or code). The machine belongs to Davi's company.
- Billing short because a device was offline.

## Constraints from the existing code

- A sync layer already exists: `cmd/antitimely-server`, `internal/syncserver`, `internal/syncclient`, `api/antitimely/sync/v1/sync.proto` (Connect RPC, per-device tokens, interval union in `Totals`). Extend it, do not replace it.
- Today the client uploads one record per 5 s tick via SQL triggers into `sync_outbox`, and its worker wakes every 10 s. This design replaces that cadence.
- SQLite is single-connection (`SetMaxOpenConns(1)`); anything holding the connection blocks the poll loop.
- The client rejects non-HTTPS endpoints except loopback, so the tailnet endpoint must be HTTPS.
- `Totals` caps a range at 31 days and buckets by project; invoices need company buckets over arbitrary windows.
- The overnight discount (`internal/invoice/overnight.go`) uses `human_inputs` and a location; `human_inputs` are local only today.

## Approaches considered

- **A. Existing server, hosted on the Mac that generates invoices (chosen).** Davi's outbox queues while the host is off; data is already on the server when he is offline at invoice time.
- B. Pull from the other machine at invoice time over the tailnet. No server, but fails when his laptop is asleep. Rejected.
- C. Manual export/import file. Offline and auditable, but easy to forget. Rejected, though a snapshot export may be added later for audit.

## Design

### 1. Five-minute batching with near-zero per-tick cost

- New config `sync_interval` (default `5m`, user's decision; configurable from 15 s to 1 h). The worker sleeps on a timer until the next flush; no 10 s polling. A flush also runs on daemon shutdown and when the server requests one.
- Replace the per-tick `sync_tick_insert` trigger (three extra writes per tick) with a **high-watermark scan at flush time**: one indexed range query over `ticks` for `ts > watermark`.
- Keep the cheap triggers for **retag and delete** of already-uploaded ticks (rare, user-initiated): they mark the affected hours dirty.
- Upload **company spans, not per-tick records**: contiguous ticks of a company (deduped across its projects, as the company rule already does) merge into `[start, end)` spans. Suggested record shape: one record per `(company, UTC hour)` holding that hour's spans, replaced wholesale when re-sent, so retag/delete and retries are idempotent. Exact schema is the builder's.
- Ticks without a project/company are not uploaded.
- `human_inputs` ride the same batch (needed for the overnight rule across devices).
- Flushes are chunked (about 200 records per transaction) with a short yield between chunks, so the single DB connection is never held for long. The network call happens with the connection released, as today.

### 2. On-demand sync (server-streaming, my call)

- Each device holds one outbound long-lived **server-streaming** call (`WatchCommands`, device-authenticated). Idle cost: one parked goroutine and a keepalive.
- Bidirectional streaming adds nothing here (the device answers with the ordinary `Push`) and needs end-to-end HTTP/2, which `tailscale serve` may not give a backend. Fall back to a 50 s long-poll if streaming is unreliable through the proxy; verify early.
- `atl invoice generate` / timesheet calls account-authenticated `RequestSync`. The server sends `SyncNow{request_id}` to each connected device; the device flushes, then `AckSync{request_id, synced_through_unix}`. `RequestSync` returns per-device status: connected, acked, last sync time. It waits up to a short deadline (about 30 s).

### 3. Stale-device policy (my call; user did not object)

- Generation **refuses** if any registered, non-revoked device did not ack the request, printing the device name and its last sync time.
- `--allow-stale-device` proceeds and prints which device's hours may be missing.
- Devices should be markable inactive so an old retired machine never blocks billing (builder: command/flag shape).

### 4. Union computation

- The generating machine unions its **own local ticks** (always fresh, never stale) with the **other devices' spans** from the server (excluding its own device id to avoid double-processing).
- New account-authenticated RPC returns, for a company and arbitrary window, the union seconds plus per-day and per-device contributions (for the timesheet and for transparency). Lift or page the 31-day cap for this RPC.
- Window bounds remain integer epoch, half-open `[START, END)`, as in the billing runbook.

### 5. Timezone

- Everything stored and compared is UTC epoch seconds. This already makes the union immune to the machines' zones.
- New config `billing_zone` (default `Europe/Madrid`). It drives day grouping, the overnight window (21:00 to 07:00), and parsing of `--from`/`--to` local dates, replacing `time.Local`/`now.Location()` in those paths. A machine's own zone is for display only.
- The overnight cut uses the last human input across **all** devices.

### 6. Tailscale hosting

- Server binds `127.0.0.1:<port>`; `tailscale serve` publishes it as `https://<host>.<tailnet>.ts.net`; each device uses that as `sync_endpoint` with its own device credential. Optionally restrict by Tailscale ACL.
- Run `antitimely-server serve` under launchd on the generating Mac.

### 7. Timesheets

- Phase 1: daily Invoice hours and per-module hour columns use the same union; the per-device split is available for review.
- Phase 2 (separate design): ship session summaries (session id, cwd, first/last time) so module classification can see the other machine's agent work.

## Performance budget (acceptance criteria)

- No extra DB writes per tick from sync.
- No sync wakeups between flushes other than the keepalive.
- A typical flush holds the DB connection for milliseconds per chunk (measure; record the figure).
- Compare daemon CPU and wakeups with sync on versus off over a representative hour; sync-on must be indistinguishable from noise.
- A first sync after long downtime is chunked and may take longer, but never blocks the poll loop.

## Testing

- Span merge and company dedup; retag and delete resend; idempotent re-push.
- Union across devices with overlapping and adjacent intervals, across a DST change and a window crossing midnight in both zones.
- Overnight rule with inputs from two devices.
- Stale-device refusal, override, and revoked/inactive devices.
- `RequestSync` with a connected, an offline, and a slow device.
- Server-streaming through `tailscale serve` (spike).

## Calls made after the builder check (mine; review these)

- **Topology.** Only the Mac that hosts the server generates invoices and timesheets. The other Mac only pushes. The host's own ticks are read locally, so a down server never blocks the host's own hours; it only counts as a stale/offline remote device.
- **Span semantics.** A tick at `ts` covers `[ts, ts + interval)`. Adjacent ticks merge into one span; a gap of even one missing tick is a gap. A single-device period must produce exactly today's hours (`COUNT(DISTINCT ts) x interval`); a regression test over real data pins this. Across two devices the union is computed in seconds, so differently phased 5 s grids may differ from a naive tick count by under one tick per boundary; that is acceptable and not rounded away.
- **Module columns before phase 2.** Hours that exist only on the other device count in Invoice hours and, in the module columns, under Shared - Unallocated, so the runbook identity (total module hours minus Invoice hours = overlap) still holds.
- **Hours that arrive after a period is closed.** They are never auto-billed. `generate` reports, per device, any synced time dated before the company's last billing anchor that was not part of an earlier invoice, so the user decides whether to add it by hand. Retags or deletes inside an already-invoiced window are allowed locally but are reported the same way.
- **Existing server data.** The old per-tick records and the old `Totals` project view are not authoritative history. Nothing in the repo shows sync was enabled on the host Mac, so no backfill or dual-protocol period is planned. The old `Totals` stays for compatibility; the new company-union RPC is additive.
- **Company alignment on the Canada Mac (unconfirmed; my default).** Rules are not synced. The plan includes a one-time setup step to give the Canada Mac the same company names (case-sensitive) and the cwd/app rules it needs, and `generate` warns on untagged time so a mismatch cannot hide. Nothing about its current configuration is assumed.
- **Unmatched company time.** Each device's batch also reports its untagged seconds per day. `generate` warns when a device has untagged time in the window, since time that never receives a company is never uploaded.

## Benchmark evidence (2026-12-08, Apple M5, loopback HTTP, no TLS)

One simulated hour (2,160 ticks, 3 parallel agents), client process only: upload CPU 43 ms/h at 15 s, 14 ms at 1 min, 9 ms at 1 h. The existing per-tick triggers cost 86 ms CPU/h at any cadence, which the watermark design removes. Estimated for an M1 Pro at roughly 2x: about 0.005-0.007% of a core. Not measured: TLS, tailscaled, Wi-Fi wakeups, a real-size database, server-side cost. The acceptance benchmark in Performance budget must be run on the user's M1 Pro.

### Overhead guard (Task 10, 2026-12-08, Apple M5)

Measured on this machine (not the M1 Pro) by `make bench-sync` (`TestSyncOverheadBudget`): one simulated hour of 720 slots x 3 observations, one transaction per slot, three projects in two companies, with a flush every 5 minutes of slots. The sync server runs in the same process over loopback HTTP without TLS, so the flush figure includes server cost and is an upper bound for the client alone. Best of 7 rounds, three runs:

- Insert CPU for the hour: sync off 35.4-35.9 ms, sync on 56.8-57.0 ms (1.58-1.60x, about 21 ms or 10 microseconds per insert more). The only per-insert sync cost is the `sync_tick_backfill` trigger evaluating its WHEN test; it writes nothing for in-order ticks. A control with `WHEN 0` costs about the same, so the cost is SQLite's per-trigger overhead, not the test. On a base this small the planned 1.25x limit cannot be met by any AFTER INSERT trigger, so the guard asserts `on <= 1.25 x off + 30 ms`; the old per-tick outbox design added about 86 ms and would fail it.
- Total flush CPU for the hour (12 flushes): 13.7-14.5 ms best, 16-17 ms worst, against a 100 ms limit (`ANTITIMELY_SYNC_BENCH_MAX_MS`).
- Longest single database-connection hold in a flush chunk (claim or finish transaction): 1.36 ms best round, 1.4-1.7 ms worst.

Still to measure on the user's M1 Pro and tailnet: the figures above, and daemon CPU over an hour with sync on versus off.

## Left to the builder

Record and proto shapes, migration of already-queued outbox rows, command names and flags, keepalive and deadline values, the chunk size, and how an inactive device is marked.
