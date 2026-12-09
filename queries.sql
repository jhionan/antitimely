-- name: UpsertObservation :one
-- The no-op update exists only so RETURNING yields the existing id (DO NOTHING
-- returns no row on conflict). It must not touch id: rewriting the primary key
-- makes SQLite check that no tick still references the old id, a full scan of
-- ticks per call (see TestUpsertObservationPlanDoesNotScanTicks).
INSERT INTO observations (source, bundle_id, window_title, binary_name, cwd, space_id, first_seen)
VALUES (?, ?, ?, ?, ?, ?, ?)
ON CONFLICT (source, bundle_id, window_title, binary_name, cwd, space_id)
DO UPDATE SET first_seen = first_seen
RETURNING id;

-- name: IsObservationIgnored :one
SELECT CAST(EXISTS(SELECT 1 FROM ignored_observations WHERE observation_id = ?) AS INTEGER) AS ignored;

-- name: InsertTick :exec
INSERT OR IGNORE INTO ticks (ts, observation_id, project_id) VALUES (?, ?, ?);

-- name: TotalsByProject :many
SELECT p.name, COUNT(DISTINCT t.ts) AS tick_count
FROM ticks t
JOIN projects p ON p.id = t.project_id
WHERE t.ts >= ? AND t.ts < ?
GROUP BY p.id;

-- name: UnassignedTicksInRange :one
SELECT COUNT(DISTINCT ts) AS tick_count
FROM ticks
WHERE project_id IS NULL AND ts >= ? AND ts < ?;

-- name: CompanyDedupTotalsInRange :many
-- Company-level deduped seconds (COUNT(DISTINCT ts)) over a report range,
-- the same convention as the Status rollup: a second worked on two projects
-- of one company is billed once. LEFT JOIN keeps projects with no company in
-- the result; their c.name comes back NULL and the caller labels the row
-- "(no company)". No paused filter: pause stops NEW ticks at write time, so
-- historical ticks here are real work.
SELECT c.id, c.name, COUNT(DISTINCT t.ts) AS tick_count
FROM ticks t
JOIN projects p ON p.id = t.project_id
LEFT JOIN companies c ON c.id = p.company_id
WHERE t.ts >= ? AND t.ts < ?
GROUP BY c.id, c.name;

-- name: PendingReviewSignatures :many
SELECT o.id, o.source, o.bundle_id, o.window_title, o.binary_name, o.cwd, o.space_id,
       COUNT(t.ts) AS ticks, COALESCE(MAX(t.ts), 0) AS last_seen
FROM observations o
JOIN ticks t ON t.observation_id = o.id
WHERE t.project_id IS NULL
  AND o.id NOT IN (SELECT observation_id FROM ignored_observations)
GROUP BY o.id
ORDER BY ticks DESC
LIMIT ?;

-- name: CountPendingReviewSignatures :one
SELECT COUNT(DISTINCT o.id) AS n
FROM observations o
JOIN ticks t ON t.observation_id = o.id
WHERE t.project_id IS NULL
  AND o.id NOT IN (SELECT observation_id FROM ignored_observations);

-- name: AddWatchedProgram :exec
INSERT INTO watched_programs (kind, identifier, created_at) VALUES (?, ?, ?);

-- name: RemoveWatchedProgram :exec
DELETE FROM watched_programs WHERE kind = ? AND identifier = ?;

-- name: ListWatchedPrograms :many
SELECT id, kind, identifier FROM watched_programs ORDER BY kind, identifier;

-- name: AddProject :one
INSERT INTO projects (name, company_id, created_at) VALUES (?, ?, ?) RETURNING id;

-- name: GetProjectByName :one
SELECT id, name FROM projects WHERE name = ?;

-- name: ListProjects :many
SELECT p.id, p.name, p.paused, c.name AS company_name
FROM projects p
LEFT JOIN companies c ON c.id = p.company_id
ORDER BY p.name;

-- name: DeleteProjectByName :exec
DELETE FROM projects WHERE name = ?;

-- name: AddRule :one
INSERT INTO rules (project_id, priority, match_bundle_id, match_title_substr, match_binary_name, match_cwd_prefix, match_space_id, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: ListRules :many
SELECT r.id, p.name AS project_name, r.priority,
       r.match_bundle_id, r.match_title_substr, r.match_binary_name, r.match_cwd_prefix, r.match_space_id
FROM rules r
JOIN projects p ON p.id = r.project_id
ORDER BY r.priority, r.id;

-- name: ListRulesForCache :many
SELECT id, project_id, priority,
       match_bundle_id, match_title_substr, match_binary_name, match_cwd_prefix, match_space_id
FROM rules
ORDER BY priority, id;

-- name: DeleteRule :exec
DELETE FROM rules WHERE id = ?;

-- name: IgnoreObservation :exec
INSERT INTO ignored_observations (observation_id, ignored_at)
VALUES (?, ?)
ON CONFLICT (observation_id) DO NOTHING;

-- name: GetObservation :one
SELECT id, source, bundle_id, window_title, binary_name, cwd, space_id, first_seen
FROM observations
WHERE id = ?;

-- name: ApplyRuleRetroactivelyCounted :execrows
UPDATE ticks
SET project_id = ?
WHERE project_id IS NULL
  AND observation_id IN (
      SELECT id FROM observations
      WHERE (? IS NULL OR bundle_id = ?)
        AND (? IS NULL OR window_title LIKE '%' || ? || '%')
        AND (? IS NULL OR binary_name = ?)
        AND (? IS NULL OR space_id = ?)
        AND (CAST(sqlc.narg(cwd_pattern) AS TEXT) IS NULL OR
             antitimely_cwd_matches(CAST(sqlc.narg(cwd_pattern) AS TEXT), cwd) = 1)
  );

-- name: RetagSingleObservation :exec
UPDATE ticks
SET project_id = ?
WHERE project_id IS NULL AND observation_id = ?;

-- name: AddCompany :one
INSERT INTO companies (name, created_at) VALUES (?, ?) RETURNING id;

-- name: GetCompanyByName :one
SELECT id, name FROM companies WHERE name = ?;

-- name: ListCompanies :many
SELECT id, name FROM companies ORDER BY name;

-- name: DeleteCompanyByName :exec
DELETE FROM companies WHERE name = ?;

-- name: SetProjectCompany :exec
UPDATE projects SET company_id = ? WHERE name = ?;

-- name: ListProjectsWithCompany :many
SELECT p.id, p.name, p.company_id, p.paused, c.name AS company_name
FROM projects p
LEFT JOIN companies c ON c.id = p.company_id
ORDER BY c.name, p.name;

-- name: ListPausedProjectIDs :many
SELECT id FROM projects WHERE paused = 1;

-- name: SetProjectPaused :exec
UPDATE projects SET paused = ? WHERE name = ?;

-- name: ResumeProjectByID :exec
UPDATE projects SET paused = 0 WHERE id = ?;

-- name: PauseAllProjects :execrows
UPDATE projects SET paused = 1;

-- name: ResumeAllProjects :execrows
UPDATE projects SET paused = 0;

-- name: AddInvoice :one
INSERT INTO invoices (company_id, sent_at, note, created_at) VALUES (?, ?, ?, ?) RETURNING id;

-- name: ListInvoicesByCompany :many
SELECT i.id, c.name AS company_name, i.sent_at, i.note,
       i.number, i.kind, i.total_cents, i.credit_applied_cents, i.currency
FROM invoices i
JOIN companies c ON c.id = i.company_id
WHERE i.company_id = ?
ORDER BY i.sent_at DESC, i.id DESC;

-- name: ListAllInvoices :many
SELECT i.id, c.name AS company_name, i.sent_at, i.note,
       i.number, i.kind, i.total_cents, i.credit_applied_cents, i.currency
FROM invoices i
JOIN companies c ON c.id = i.company_id
ORDER BY i.sent_at DESC, i.id DESC;

-- name: DeleteInvoice :exec
DELETE FROM invoices WHERE id = ?;

-- name: GetInvoiceByID :one
-- Used by the InvoiceDelete guard: an invoice that is kind='advance' or has
-- drawn down credit (credit_applied_cents > 0) must not be deleted without
-- --force, since the balance is derived from these rows and the client's PDF
-- already reflects the credit as consumed.
SELECT id, company_id, sent_at, note, created_at, number, pdf_path,
       total_cents, currency, sender_key, kind, credit_applied_cents, discount_cents
FROM invoices WHERE id = ?;

-- name: CountInvoicesByCompanyID :one
-- Used by the CompanyDelete guard: invoices.company_id is ON DELETE CASCADE,
-- so an unguarded delete of a company with any invoices would silently
-- vaporise advance credit along with the row history.
SELECT COUNT(*) AS invoice_count FROM invoices WHERE company_id = ?;

-- name: LastInvoicePerCompany :many
-- Per-company billing anchor used by Status for the "(since: ...)" column.
-- Excludes kind='advance' for the same reason LastInvoiceSentForCompany
-- does: an advance closes no billing period. Without the filter, issuing an
-- advance would reset a company's unbilled figure in `atl status` to ~0h
-- while `atl invoice generate` still bills from the last real invoice: the
-- dashboard and the document would disagree in the direction of
-- "nothing to bill".
-- NOTE: keep every comment in this file pure ASCII. sqlc tracks query text
-- by byte offset but counts comment length in runes, so a multi-byte
-- character anywhere above shifts every generated query string after it.
SELECT company_id, MAX(sent_at) AS last_sent
FROM invoices WHERE kind <> 'advance' GROUP BY company_id;

-- name: UnassignedTicksAllTime :one
SELECT COUNT(DISTINCT ts) AS tick_count FROM ticks WHERE project_id IS NULL;

-- name: TotalsByProjectSince :many
-- Distinct billable seconds per project since a cutoff.
-- Deliberately does NOT join projects: the join forced the planner onto the
-- (ts, observation_id) primary key plus a temp b-tree for both the GROUP BY
-- and the COUNT(DISTINCT), i.e. a full scan of every tick ever recorded. Read
-- straight off idx_ticks_project_ts (project_id, ts) it is a covering,
-- already-grouped, already-sorted scan: measured 0.99s -> 0.10s over 1.05M
-- ticks with the pure-Go driver. The name column went with the join; every
-- caller keys by project_id anyway. Orphan project ids (ticks whose project
-- row was deleted) are reported here and dropped by the caller's lookup,
-- matching the old join's behaviour.
SELECT CAST(project_id AS INTEGER) AS project_id, COUNT(DISTINCT ts) AS tick_count
FROM ticks
WHERE project_id IS NOT NULL AND ts >= ?
GROUP BY project_id;

-- name: AssignedDistinctTicksInRange :one
-- COUNT(DISTINCT ts) of project-assigned ticks in a half-open range.
-- Used by Status to compute today's total without double-counting
-- timestamps that have ticks for multiple projects (the sum-of-per-project
-- counts overcounts those collisions).
SELECT COUNT(DISTINCT ts) AS tick_count
FROM ticks
WHERE project_id IS NOT NULL AND ts >= ? AND ts < ?;

-- name: CountDistinctCompanyTicksSince :one
-- Company-level billable seconds (as distinct ts) since a cutoff, for the
-- Status rollup. `company_id IS ?` is null-safe, so passing NULL counts the
-- "(no company)" bucket. No paused filter: pause stops NEW ticks at write
-- time, so historical ticks here are real work (see commit 9b6359b).
SELECT COUNT(DISTINCT t.ts) AS tick_count
FROM ticks t
JOIN projects p ON p.id = t.project_id
WHERE p.company_id IS ? AND t.ts >= ?;

-- name: GetCompanyForInvoice :one
SELECT id, name, created_at, billing_mode, currency, rate_cents, billed_from
FROM companies WHERE name = ?;

-- name: SetCompanyBilling :exec
UPDATE companies
SET billing_mode = ?, currency = ?, rate_cents = ?, billed_from = ?
WHERE name = ?;

-- name: LastInvoiceSentForCompany :one
-- Advance invoices close no billing period, so they must not move the
-- anchor: an hour worked between the last real invoice and an advance
-- would otherwise be silently dropped from every future invoice.
SELECT sent_at FROM invoices
WHERE company_id = ? AND kind <> 'advance'
ORDER BY sent_at DESC, id DESC LIMIT 1;

-- name: LastInvoiceForCompany :one
-- The latest non-advance invoice with both its anchor and the moment it was
-- created; generate uses created_at to find hours synced after that invoice.
SELECT sent_at, created_at FROM invoices
WHERE company_id = ? AND kind <> 'advance'
ORDER BY sent_at DESC, id DESC LIMIT 1;

-- name: CompanyCreditBalance :one
-- Remaining prepaid credit for a company in one currency: total advanced
-- minus total drawn down. discount_cents (goodwill) never enters this sum.
SELECT COALESCE(SUM(CASE WHEN kind = 'advance' THEN total_cents ELSE 0 END), 0)
     - COALESCE(SUM(credit_applied_cents), 0) AS remaining_cents
FROM invoices
WHERE company_id = ? AND currency = ?;

-- name: CompanyCreditRows :many
-- Rows that make up a company's credit ledger in one currency: advances
-- (credits) and any invoice that drew down credit (debits).
SELECT number, kind, total_cents, credit_applied_cents, sent_at
FROM invoices
WHERE company_id = ? AND currency = ?
  AND (kind = 'advance' OR credit_applied_cents > 0)
ORDER BY sent_at DESC, id DESC;

-- name: CountTicksForCompanyInRange :one
-- COUNT(DISTINCT ts) so a second worked across multiple projects of the same
-- company (or multiple windows of one project) bills once, not once per row.
SELECT COUNT(DISTINCT t.ts) FROM ticks t
JOIN projects p ON p.id = t.project_id
WHERE p.company_id = ? AND p.paused = 0
  AND t.ts >= ? AND t.ts < ?;

-- name: SeedSenderState :exec
INSERT OR IGNORE INTO sender_state (sender_key, next_invoice_number) VALUES (?, ?);

-- name: AllocateNextInvoiceNumber :one
UPDATE sender_state
SET next_invoice_number = next_invoice_number + 1
WHERE sender_key = ?
RETURNING next_invoice_number - 1 AS allocated;

-- name: InsertInvoiceFull :one
INSERT INTO invoices (
    company_id, sent_at, note, created_at,
    number, pdf_path, total_cents, currency, sender_key,
    kind, credit_applied_cents, discount_cents, fx_rate
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
RETURNING id;

-- name: MaxTickTs :one
-- Cheap "has anything changed?" probe for the live status view: the newest
-- tick timestamp (0 when there are no ticks). Indexed, ~instant.
SELECT CAST(COALESCE(MAX(ts), 0) AS INTEGER) AS max_ts FROM ticks;

-- name: InsertHumanInput :exec
INSERT OR IGNORE INTO human_inputs (ts, session_id, cwd) VALUES (?, ?, ?);

-- name: HumanInputsInRange :many
SELECT ts, session_id, cwd FROM human_inputs
WHERE ts >= ? AND ts < ?
ORDER BY ts;

-- name: CompanyTickTimesInRange :many
-- Distinct billed tick timestamps of a company, same filter as
-- CountTicksForCompanyInRange.
SELECT DISTINCT t.ts FROM ticks t
JOIN projects p ON p.id = t.project_id
WHERE p.company_id = ? AND p.paused = 0
  AND t.ts >= ? AND t.ts < ?
ORDER BY t.ts;
