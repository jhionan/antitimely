package syncclient_test

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"
)

const (
	benchSlots  = 720 // one hour of 5 s slots
	benchRounds = 7   // the best round of each side is compared, to shed noise
	// Five minutes of slots between flushes, the default sync_interval.
	benchSlotsPerFlush = 60
	// SQLite charges roughly 10 microseconds per insert just for a trigger to
	// exist on the table, even when its WHEN test fails, so on a base this
	// small the 1.25x limit alone cannot be met. This fixed allowance covers
	// that; the per-tick writes the guard exists to catch cost far more (the
	// old outbox triggers added about 86 ms per hour).
	insertAllowance = 30 * time.Millisecond
)

// benchDB opens a database with the daemon's pragmas.
func benchDB(t *testing.T, filename string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", fmt.Sprintf("file:%s?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=busy_timeout(2000)", filename))
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { db.Close() })
	return db
}

// seedBench creates three projects in two companies and one observation each.
func seedBench(t *testing.T, ctx context.Context, db *sql.DB) {
	t.Helper()
	schema, err := os.ReadFile("../../schema.sql")
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{string(schema), `
		INSERT OR IGNORE INTO companies (id, name, created_at) VALUES (1, 'BClouder', 1), (2, 'Other', 1);
		INSERT OR IGNORE INTO projects (id, name, company_id, created_at) VALUES (1, 'P1', 1, 1), (2, 'P2', 2, 1), (4, 'P4', 1, 1);
		INSERT OR IGNORE INTO observations (id, source, cwd, window_title, first_seen) VALUES
			(1, 'focus', 'a', 't', 1), (2, 'agent', 'b', 't', 1), (3, 'transcript', 'c', 't', 1)`} {
		if _, err := db.ExecContext(ctx, q); err != nil {
			t.Fatal(err)
		}
	}
}

// insertSlots writes slots [from, to) the way the daemon does: one
// transaction per 5 s slot, one tick per observation.
func insertSlots(ctx context.Context, db *sql.DB, from, to int) error {
	projects := [3]int{1, 4, 2}
	for slot := from; slot < to; slot++ {
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		for obs := 1; obs <= 3; obs++ {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO ticks (ts, observation_id, project_id) VALUES (?, ?, ?)`,
				hour0+int64(slot)*5, obs, projects[obs-1]); err != nil {
				tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func cpuOf(f func()) time.Duration {
	start := processCPU()
	f()
	return processCPU() - start
}

// TestSyncOverheadBudget guards the cost of sync: it simulates one hour of
// tracking (720 slots x 3 observations, one transaction per slot) with sync
// off and on and checks that sync does not slow the inserts and that the whole
// hour of flushes stays small. Run it with ANTITIMELY_SYNC_BENCH=1.
//
// The server runs inside this process, so the flush figure includes the
// server's cost and over-states what the daemon alone spends.
func TestSyncOverheadBudget(t *testing.T) {
	if os.Getenv("ANTITIMELY_SYNC_BENCH") != "1" {
		t.Skip("set ANTITIMELY_SYNC_BENCH=1 to run the overhead benchmark")
	}
	if !cpuMeasurable {
		t.Skip("CPU time is not measurable on this platform")
	}
	maxFlush := 100 * time.Millisecond
	if v := os.Getenv("ANTITIMELY_SYNC_BENCH_MAX_MS"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms <= 0 {
			t.Fatalf("ANTITIMELY_SYNC_BENCH_MAX_MS=%q: want a positive number of milliseconds", v)
		}
		maxFlush = time.Duration(ms) * time.Millisecond
	}

	var off, on, flush, hold []time.Duration
	for round := 0; round < benchRounds; round++ {
		// Sync off: the plain schema, no sync tables or triggers.
		offDB := benchDB(t, filepath.Join(t.TempDir(), "off.sqlite"))
		seedBench(t, context.Background(), offDB)
		ctx := context.Background()
		var err error
		off = append(off, cpuOf(func() { err = insertSlots(ctx, offDB, 0, benchSlots) }))
		if err != nil {
			t.Fatal(err)
		}

		// Sync on: same inserts, with a flush every five minutes of slots.
		e := newSyncEnv(t)
		e.db = benchDB(t, filepath.Join(t.TempDir(), "on.sqlite"))
		seedBench(t, ctx, e.db)
		e.configure()
		var onCPU, flushCPU, longest time.Duration
		for from := 0; from < benchSlots; from += benchSlotsPerFlush {
			onCPU += cpuOf(func() { err = insertSlots(ctx, e.db, from, from+benchSlotsPerFlush) })
			if err != nil {
				t.Fatal(err)
			}
			flushCPU += cpuOf(func() {
				var h time.Duration
				h, err = e.worker.FlushTimed(ctx)
				longest = max(longest, h)
			})
			if err != nil {
				t.Fatal(err)
			}
		}
		on, flush, hold = append(on, onCPU), append(flush, flushCPU), append(hold, longest)
		e.requireInSync(hour0)
	}

	best := func(d []time.Duration) time.Duration { return slices.Min(d) }
	ratio := float64(best(on)) / float64(best(off))
	insertLimit := best(off)*5/4 + insertAllowance
	t.Logf("insert CPU for 720 slots x 3 ticks, best of %d: sync off %v, sync on %v, ratio %.2f (limit 1.25x + %v = %v)", benchRounds, best(off), best(on), ratio, insertAllowance, insertLimit)
	t.Logf("flush CPU for one hour (12 flushes, client + in-process server), best of %d: %v, worst %v (limit %v)", benchRounds, best(flush), slices.Max(flush), maxFlush)
	t.Logf("longest single database-connection hold in a flush chunk: best round %v, worst %v", best(hold), slices.Max(hold))
	if best(on) > insertLimit {
		t.Errorf("sync-on insert CPU %v exceeds %v (1.25x sync-off %v plus %v)", best(on), insertLimit, best(off), insertAllowance)
	}
	if best(flush) > maxFlush {
		t.Errorf("flush CPU for one hour is %v, want <= %v", best(flush), maxFlush)
	}
}
