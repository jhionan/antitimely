package activity

import (
	"math/rand"
	"reflect"
	"slices"
	"testing"
	"time"
)

func TestFromTicksMergesAdjacent(t *testing.T) {
	got := FromTicks([]int64{200, 100, 110, 105, 105}, 5)
	want := []Span{{100, 115}, {200, 205}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if got := FromTicks([]int64{100, 105, 110, 200}, 5); !reflect.DeepEqual(got, want) {
		t.Fatalf("sorted input: got %v want %v", got, want)
	}
}

func TestFromTicksEmpty(t *testing.T) {
	if got := FromTicks(nil, 5); got != nil {
		t.Fatalf("want nil, got %v", got)
	}
	if got := FromTicks([]int64{}, 5); got != nil {
		t.Fatalf("want nil, got %v", got)
	}
}

func TestUnionOverlapAndTouch(t *testing.T) {
	got := Union([]Span{{0, 10}, {10, 20}}, []Span{{15, 30}})
	want := []Span{{0, 30}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if s := Seconds(got); s != 30 {
		t.Fatalf("Seconds = %d want 30", s)
	}
}

func TestUnionSortedAndDisjoint(t *testing.T) {
	got := Union([]Span{{50, 60}, {0, 5}}, []Span{{20, 30}})
	want := []Span{{0, 5}, {20, 30}, {50, 60}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestUnionEmpty(t *testing.T) {
	if got := Union(); got != nil {
		t.Fatalf("want nil, got %v", got)
	}
	if got := Union(nil, []Span{}); got != nil {
		t.Fatalf("want nil, got %v", got)
	}
	if s := Seconds(nil); s != 0 {
		t.Fatalf("Seconds(nil) = %d", s)
	}
}

func TestClip(t *testing.T) {
	spans := []Span{{0, 10}, {20, 30}, {40, 50}, {60, 70}}
	got := Clip(spans, 25, 45)
	want := []Span{{25, 30}, {40, 45}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestClipDropsSpansOutsideWindow(t *testing.T) {
	spans := []Span{{0, 10}, {100, 110}}
	if got := Clip(spans, 20, 90); len(got) != 0 {
		t.Fatalf("want empty, got %v", got)
	}
	// touching the window edge only is outside (half-open)
	if got := Clip([]Span{{0, 20}, {90, 100}}, 20, 90); len(got) != 0 {
		t.Fatalf("want empty, got %v", got)
	}
	if got := Clip(nil, 0, 10); len(got) != 0 {
		t.Fatalf("want empty, got %v", got)
	}
}

func TestGridTicksSingleDeviceIdentity(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	for i := 0; i < 200; i++ {
		n := rng.Intn(60)
		var ticks []int64
		seen := map[int64]bool{}
		for j := 0; j < n; j++ {
			ts := int64(1_700_000_000) + int64(rng.Intn(80))*5
			ticks = append(ticks, ts)
			if rng.Intn(4) == 0 { // duplicate
				ticks = append(ticks, ts)
			}
			seen[ts] = true
		}
		rng.Shuffle(len(ticks), func(a, b int) { ticks[a], ticks[b] = ticks[b], ticks[a] })
		var want []int64
		for ts := range seen {
			want = append(want, ts)
		}
		slices.Sort(want)
		got := GridTicks(FromTicks(ticks, 5), 5)
		if len(want) == 0 {
			if len(got) != 0 {
				t.Fatalf("iter %d: want empty, got %v", i, got)
			}
			continue
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("iter %d: got %v want %v", i, got, want)
		}
	}
}

func TestGridTicksPhaseShift(t *testing.T) {
	// local [0,5) + remote [2,7) -> union [0,7), L=7, round(1.4)=1 tick
	u := Union([]Span{{0, 5}}, []Span{{2, 7}})
	if want := []Span{{0, 7}}; !reflect.DeepEqual(u, want) {
		t.Fatalf("union got %v want %v", u, want)
	}
	if got := GridTicks(u, 5); !reflect.DeepEqual(got, []int64{0}) {
		t.Fatalf("L=7: got %v want [0]", got)
	}

	// local [0,5) + remote [4,9) -> union [0,9), L=9, round(1.8)=2 ticks
	u = Union([]Span{{0, 5}}, []Span{{4, 9}})
	if want := []Span{{0, 9}}; !reflect.DeepEqual(u, want) {
		t.Fatalf("union got %v want %v", u, want)
	}
	if got := GridTicks(u, 5); !reflect.DeepEqual(got, []int64{0, 5}) {
		t.Fatalf("L=9: got %v want [0 5]", got)
	}
}

func TestGridTicksMinimumOneTick(t *testing.T) {
	got := GridTicks([]Span{{100, 101}}, 5) // L=1 rounds to 0, min 1
	if !reflect.DeepEqual(got, []int64{100}) {
		t.Fatalf("got %v", got)
	}
	// exactly half rounds up: L=2.5 not integral; L=5/2 with tickSec 4 => L=2 -> 0.5 -> 1
	if got := GridTicks([]Span{{0, 6}}, 4); !reflect.DeepEqual(got, []int64{0, 4}) {
		t.Fatalf("L=6/4=1.5 should round up to 2: got %v", got)
	}
	if got := GridTicks(nil, 5); len(got) != 0 {
		t.Fatalf("want empty, got %v", got)
	}
}

func TestSplitHoursClipsAtBoundary(t *testing.T) {
	got := SplitHours([]Span{{3590, 3620}})
	want := map[int64][]Span{
		0:    {{3590, 3600}},
		3600: {{3600, 3620}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
	if got := SplitHours(nil); len(got) != 0 {
		t.Fatalf("want empty, got %v", got)
	}
}

func TestSplitHoursMultiHour(t *testing.T) {
	got := SplitHours([]Span{{100, 7300}})
	want := map[int64][]Span{
		0:    {{100, 3600}},
		3600: {{3600, 7200}},
		7200: {{7200, 7300}},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v want %v", got, want)
	}
}

func TestSplitByDayDST(t *testing.T) {
	loc, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		t.Skip("tzdata unavailable:", err)
	}
	cases := []struct {
		day  string
		secs int64
	}{
		{"2027-03-28", 82800},
		{"2027-10-31", 90000},
		{"2027-06-15", 86400},
	}
	for _, c := range cases {
		d, _ := time.ParseInLocation("2006-01-02", c.day, loc)
		next := time.Date(d.Year(), d.Month(), d.Day()+1, 0, 0, 0, 0, loc)
		got := SplitByDay([]Span{{d.Unix(), next.Unix()}}, loc)
		want := map[string]int64{c.day: c.secs}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("%s: got %v want %v", c.day, got, want)
		}
	}
}

func TestSplitByDayCrossesMidnightBothZones(t *testing.T) {
	madrid, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		t.Skip("tzdata unavailable:", err)
	}
	toronto, err := time.LoadLocation("America/Toronto")
	if err != nil {
		t.Skip("tzdata unavailable:", err)
	}
	start := time.Date(2026, 12, 8, 22, 0, 0, 0, time.UTC).Unix()
	end := time.Date(2026, 12, 8, 23, 30, 0, 0, time.UTC).Unix()
	spans := []Span{{start, end}}

	gm := SplitByDay(spans, madrid)
	wm := map[string]int64{"2026-12-08": 3600, "2026-12-09": 1800}
	if !reflect.DeepEqual(gm, wm) {
		t.Fatalf("madrid got %v want %v", gm, wm)
	}
	gt := SplitByDay(spans, toronto)
	wt := map[string]int64{"2026-12-08": 5400}
	if !reflect.DeepEqual(gt, wt) {
		t.Fatalf("toronto got %v want %v", gt, wt)
	}
	var tm, tt int64
	for _, v := range gm {
		tm += v
	}
	for _, v := range gt {
		tt += v
	}
	if tm != tt || tm != Seconds(spans) {
		t.Fatalf("totals differ: %d %d %d", tm, tt, Seconds(spans))
	}
}

func TestSplitByDayEmpty(t *testing.T) {
	if got := SplitByDay(nil, time.UTC); len(got) != 0 {
		t.Fatalf("want empty, got %v", got)
	}
}
