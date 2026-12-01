package daemon

import (
	"context"
	"testing"

	"github.com/rian/antitimely/internal/osbridge"
)

// A tick that overruns the poll interval makes time.Ticker drop the next fire,
// so one 5s slot is never written. Measured 2026-12-01: ~6h of BClouder work
// lost over two weeks to osascript/ps stalls. The pipeline must credit the
// skipped slots to whatever was ticking on both sides of the gap.

func newCatchUpPipeline(t *testing.T) (*Pipeline, *osbridge.FakeBridge, *Cache, func(string) []int64) {
	t.Helper()
	p, br, cache, db := newTestPipelineWithCfg(t, PipelineConfig{
		IdleThresholdSec:   120,
		CPUDeltaThresh:     5,
		CPUDeltaThreshIdle: 5,
		TickIntervalSec:    5,
	})
	t.Cleanup(func() { db.Close() })
	cache.Store(&CacheSnapshot{
		AllowedBundles: map[string]bool{"com.a": true, "com.b": true},
	})
	br.IdleSecondsVal = 5
	tsFor := func(bundle string) []int64 {
		rows, err := db.Query(`SELECT t.ts FROM ticks t JOIN observations o ON o.id=t.observation_id WHERE o.bundle_id=? ORDER BY t.ts`, bundle)
		if err != nil {
			t.Fatalf("query: %v", err)
		}
		defer rows.Close()
		var out []int64
		for rows.Next() {
			var ts int64
			if err := rows.Scan(&ts); err != nil {
				t.Fatalf("scan: %v", err)
			}
			out = append(out, ts)
		}
		return out
	}
	return p, br, cache, tsFor
}

func focusOn(br *osbridge.FakeBridge, bundle string) {
	br.FrontmostInfoVal = osbridge.FrontmostInfo{BundleID: bundle, PID: 42}
	br.FocusedTitle = "work"
}

func equalTs(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestCatchUp_FillsSlotSkippedBySlowTick(t *testing.T) {
	p, br, _, tsFor := newCatchUpPipeline(t)
	ctx := context.Background()
	focusOn(br, "com.a")
	for _, now := range []int64{1000, 1005, 1015, 1020} { // 1010 dropped by the ticker
		if err := p.RunTick(ctx, now); err != nil {
			t.Fatalf("RunTick(%d): %v", now, err)
		}
	}
	if got, want := tsFor("com.a"), []int64{1000, 1005, 1010, 1015, 1020}; !equalTs(got, want) {
		t.Errorf("ticks = %v, want %v", got, want)
	}
}

func TestCatchUp_FillsSeveralSkippedSlots(t *testing.T) {
	p, br, _, tsFor := newCatchUpPipeline(t)
	ctx := context.Background()
	focusOn(br, "com.a")
	for _, now := range []int64{1000, 1020} {
		if err := p.RunTick(ctx, now); err != nil {
			t.Fatalf("RunTick: %v", err)
		}
	}
	if got, want := tsFor("com.a"), []int64{1000, 1005, 1010, 1015, 1020}; !equalTs(got, want) {
		t.Errorf("ticks = %v, want %v", got, want)
	}
}

// Past the cap the gap is a sleep/wake or a real stall, not a slow tick:
// crediting it would invent time nobody can vouch for.
func TestCatchUp_IgnoresGapBeyondCap(t *testing.T) {
	p, br, _, tsFor := newCatchUpPipeline(t)
	ctx := context.Background()
	focusOn(br, "com.a")
	for _, now := range []int64{1000, 1000 + int64(maxCatchUpSlots+1)*5 + 5} {
		if err := p.RunTick(ctx, now); err != nil {
			t.Fatalf("RunTick: %v", err)
		}
	}
	if got := tsFor("com.a"); len(got) != 2 {
		t.Errorf("ticks = %v, want only the 2 real ticks", got)
	}
}

// Only work seen on both sides of the gap is credited: something that started
// or stopped inside it has no evidence for the skipped slot.
func TestCatchUp_OnlyObservationsTickingOnBothSides(t *testing.T) {
	p, br, _, tsFor := newCatchUpPipeline(t)
	ctx := context.Background()
	focusOn(br, "com.a")
	if err := p.RunTick(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	focusOn(br, "com.b")
	if err := p.RunTick(ctx, 1010); err != nil {
		t.Fatal(err)
	}
	if got := tsFor("com.a"); !equalTs(got, []int64{1000}) {
		t.Errorf("com.a ticks = %v, want [1000]", got)
	}
	if got := tsFor("com.b"); !equalTs(got, []int64{1010}) {
		t.Errorf("com.b ticks = %v, want [1010]", got)
	}
}

// A run with no signals breaks continuity: the next gap is not filled.
func TestCatchUp_EmptyTickBreaksContinuity(t *testing.T) {
	p, br, _, tsFor := newCatchUpPipeline(t)
	ctx := context.Background()
	focusOn(br, "com.a")
	if err := p.RunTick(ctx, 1000); err != nil {
		t.Fatal(err)
	}
	br.IdleSecondsVal = 500 // away: no focus signal
	if err := p.RunTick(ctx, 1005); err != nil {
		t.Fatal(err)
	}
	br.IdleSecondsVal = 5
	if err := p.RunTick(ctx, 1015); err != nil {
		t.Fatal(err)
	}
	if got := tsFor("com.a"); !equalTs(got, []int64{1000, 1015}) {
		t.Errorf("ticks = %v, want [1000 1015]", got)
	}
}

func TestCatchUp_DisabledWithoutInterval(t *testing.T) {
	p, br, cache, db := newTestPipeline(t)
	defer db.Close()
	cache.Store(&CacheSnapshot{AllowedBundles: map[string]bool{"com.a": true}})
	br.IdleSecondsVal = 5
	focusOn(br, "com.a")
	for _, now := range []int64{1000, 1010} {
		if err := p.RunTick(context.Background(), now); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM ticks`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Errorf("ticks = %d, want 2 (catch-up off when TickIntervalSec is 0)", n)
	}
}
