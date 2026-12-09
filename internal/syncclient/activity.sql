CREATE TABLE IF NOT EXISTS sync_state (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    endpoint TEXT NOT NULL, device_id TEXT NOT NULL,
    enabled INTEGER NOT NULL, interval INTEGER NOT NULL
) STRICT;

-- tick_watermark: highest tick ts already folded into an uploaded hour.
-- input_rowid_watermark: highest human_inputs rowid already handled.
-- revision: bumped once per upload request so a retry always supersedes a
-- lost-ack copy of the same hour. claimed_through: the watermark an in-flight
-- request will advance to, so edits made while it is on the wire are not lost.
CREATE TABLE IF NOT EXISTS sync_progress (
    singleton INTEGER PRIMARY KEY CHECK (singleton = 1),
    tick_watermark INTEGER NOT NULL,
    input_rowid_watermark INTEGER NOT NULL,
    revision INTEGER NOT NULL,
    claimed_through INTEGER NOT NULL DEFAULT 0
) STRICT;
INSERT OR IGNORE INTO sync_progress VALUES (1, 0, 0, 0, 0);

-- UTC hour starts whose uploaded copy is stale (an already-uploaded tick was
-- retagged or deleted, or its project changed company).
CREATE TABLE IF NOT EXISTS sync_dirty_hours (
    hour_start INTEGER PRIMARY KEY
) STRICT;

-- The per-tick outbox design is gone. Its tables are left in place.
DROP TRIGGER IF EXISTS sync_project_create;
DROP TRIGGER IF EXISTS sync_project_rename;
DROP TRIGGER IF EXISTS sync_project_delete;
DROP TRIGGER IF EXISTS sync_tick_insert;
DROP TRIGGER IF EXISTS sync_tick_retag;
DROP TRIGGER IF EXISTS sync_tick_delete;
DROP TRIGGER IF EXISTS sync_project_changed;
DROP TRIGGER IF EXISTS sync_tick_backfill;
DROP TRIGGER IF EXISTS sync_company_renamed;

-- A tick covers [ts, ts+interval), so it can reach into the next UTC hour;
-- both hours are marked.
CREATE TRIGGER sync_tick_retag AFTER UPDATE OF project_id ON ticks
WHEN NEW.project_id IS NOT OLD.project_id
    AND OLD.ts <= (SELECT max(tick_watermark, claimed_through) FROM sync_progress)
BEGIN
    INSERT OR IGNORE INTO sync_dirty_hours VALUES (OLD.ts - OLD.ts % 3600);
    INSERT OR IGNORE INTO sync_dirty_hours
    SELECT (OLD.ts + interval - 1) - (OLD.ts + interval - 1) % 3600 FROM sync_state;
END;

CREATE TRIGGER sync_tick_delete AFTER DELETE ON ticks
WHEN OLD.ts <= (SELECT max(tick_watermark, claimed_through) FROM sync_progress)
BEGIN
    INSERT OR IGNORE INTO sync_dirty_hours VALUES (OLD.ts - OLD.ts % 3600);
    INSERT OR IGNORE INTO sync_dirty_hours
    SELECT (OLD.ts + interval - 1) - (OLD.ts + interval - 1) % 3600 FROM sync_state;
END;

CREATE TRIGGER sync_project_changed AFTER UPDATE OF company_id, paused ON projects
WHEN NEW.company_id IS NOT OLD.company_id OR NEW.paused <> OLD.paused
BEGIN
    INSERT OR IGNORE INTO sync_dirty_hours
    SELECT DISTINCT ts - ts % 3600 FROM ticks
    WHERE project_id = NEW.id
        AND ts <= (SELECT max(tick_watermark, claimed_through) FROM sync_progress);
    INSERT OR IGNORE INTO sync_dirty_hours
    SELECT DISTINCT (ts + s.interval - 1) - (ts + s.interval - 1) % 3600
    FROM ticks, sync_state s
    WHERE project_id = NEW.id
        AND ts <= (SELECT max(tick_watermark, claimed_through) FROM sync_progress);
END;

-- A tick inserted at or below the watermark (the daemon writes catch-up slots
-- after the newest tick; transcript import backfills old time) would never be
-- seen by the watermark scan. In-order ticks fail the WHEN test after a
-- one-row read and write nothing.
CREATE TRIGGER sync_tick_backfill AFTER INSERT ON ticks
WHEN NEW.ts <= (SELECT max(tick_watermark, claimed_through) FROM sync_progress)
BEGIN
    INSERT OR IGNORE INTO sync_dirty_hours VALUES (NEW.ts - NEW.ts % 3600);
    INSERT OR IGNORE INTO sync_dirty_hours
    SELECT (NEW.ts + interval - 1) - (NEW.ts + interval - 1) % 3600 FROM sync_state;
END;

-- Spans are keyed by company name, so a rename invalidates every uploaded
-- hour in which the company has time.
CREATE TRIGGER sync_company_renamed AFTER UPDATE OF name ON companies
WHEN NEW.name <> OLD.name
BEGIN
    -- Human inputs are keyed by company name too, and the server keeps the old
    -- name's rows: send every input again under the new one.
    UPDATE sync_progress SET input_rowid_watermark = 0;
    INSERT OR IGNORE INTO sync_dirty_hours
    SELECT DISTINCT t.ts - t.ts % 3600 FROM ticks t JOIN projects p ON p.id = t.project_id
    WHERE p.company_id = NEW.id
        AND t.ts <= (SELECT max(tick_watermark, claimed_through) FROM sync_progress);
    INSERT OR IGNORE INTO sync_dirty_hours
    SELECT DISTINCT (t.ts + s.interval - 1) - (t.ts + s.interval - 1) % 3600
    FROM ticks t JOIN projects p ON p.id = t.project_id, sync_state s
    WHERE p.company_id = NEW.id
        AND t.ts <= (SELECT max(tick_watermark, claimed_through) FROM sync_progress);
END;
