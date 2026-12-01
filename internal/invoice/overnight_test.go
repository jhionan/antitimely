package invoice

import (
	"testing"
	"time"
)

var madrid = func() *time.Location {
	l, err := time.LoadLocation("Europe/Madrid")
	if err != nil {
		panic(err)
	}
	return l
}()

func at(day int, hh, mm int) int64 {
	return time.Date(2026, 11, day, hh, mm, 0, 0, madrid).Unix()
}

// every5s returns 5-second ticks in [a, b).
func every5s(a, b int64) []int64 {
	var out []int64
	for t := a; t < b; t += 5 {
		out = append(out, t)
	}
	return out
}

func concat(parts ...[]int64) []int64 {
	var out []int64
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

func countIn(ts []int64, a, b int64) int {
	n := 0
	for _, t := range ts {
		if t >= a && t < b {
			n++
		}
	}
	return n
}

// Night of 18 Nov: the last input was 01:06 ("lets stop for today"); agents
// ran until 06:59. Charged up to 01:06, not charged after.
func TestOvernight_CutAtLastInputAfterMidnight(t *testing.T) {
	ticks := every5s(at(18, 22, 0), at(19, 7, 30))
	inputs := []int64{at(18, 22, 10), at(18, 23, 58), at(19, 1, 6)}
	got := UnattendedOvernight(ticks, inputs, madrid)
	if want := countIn(ticks, at(19, 1, 6), at(19, 7, 0)); len(got) != want {
		t.Errorf("discounted %d ticks, want %d (01:06..07:00)", len(got), want)
	}
}

// Night of 19 Nov: Rian stopped at 22:50; the agents' tail after that is not
// charged even though it is before midnight.
func TestOvernight_CutBeforeMidnight(t *testing.T) {
	ticks := every5s(at(19, 20, 0), at(20, 1, 0))
	inputs := []int64{at(19, 21, 30), at(19, 22, 50)}
	got := UnattendedOvernight(ticks, inputs, madrid)
	if want := countIn(ticks, at(19, 22, 50), at(20, 7, 0)); len(got) != want {
		t.Errorf("discounted %d ticks, want %d (22:50 onwards)", len(got), want)
	}
}

// Night of 17 Nov: a two-hour break (21:10 -> 23:14) is not the end of the
// day; the cut is the last input before a silence of three hours or more.
func TestOvernight_ShortBreakDoesNotEndTheDay(t *testing.T) {
	ticks := every5s(at(17, 21, 0), at(18, 3, 0))
	inputs := []int64{at(17, 21, 10), at(17, 23, 14), at(18, 0, 33)}
	got := UnattendedOvernight(ticks, inputs, madrid)
	if want := countIn(ticks, at(18, 0, 33), at(18, 7, 0)); len(got) != want {
		t.Errorf("discounted %d ticks, want %d (00:33 onwards)", len(got), want)
	}
}

// Coming back before 07:00 ends the unattended window at that input.
func TestOvernight_ResumeBeforeSeven(t *testing.T) {
	ticks := every5s(at(20, 23, 0), at(21, 8, 0))
	inputs := []int64{at(20, 23, 30), at(21, 1, 0), at(21, 5, 0)}
	got := UnattendedOvernight(ticks, inputs, madrid)
	if want := countIn(ticks, at(21, 1, 0), at(21, 5, 0)); len(got) != want {
		t.Errorf("discounted %d ticks, want %d (01:00..05:00)", len(got), want)
	}
}

// Saturday 28 Nov: the day ended at 13:17. Daytime unattended agent work stays
// billable, so that night falls back to the 00:00..07:00 window.
func TestOvernight_DayEndingBeforeSixPMFallsBackToMidnight(t *testing.T) {
	ticks := concat(every5s(at(28, 13, 0), at(28, 14, 8)), every5s(at(29, 0, 0), at(29, 1, 0)))
	inputs := []int64{at(28, 11, 12), at(28, 13, 17)}
	got := UnattendedOvernight(ticks, inputs, madrid)
	if want := countIn(ticks, at(29, 0, 0), at(29, 7, 0)); len(got) != want {
		t.Errorf("discounted %d ticks, want %d (only the 00:00..01:00 ticks)", len(got), want)
	}
}

// An evening ended between 18:00 and 21:00 cuts there.
func TestOvernight_EveningEndAfterSixPM(t *testing.T) {
	ticks := every5s(at(27, 17, 0), at(27, 20, 0))
	inputs := []int64{at(27, 16, 0), at(27, 18, 8)}
	got := UnattendedOvernight(ticks, inputs, madrid)
	if want := countIn(ticks, at(27, 18, 8), at(28, 7, 0)); len(got) != want {
		t.Errorf("discounted %d ticks, want %d (18:08 onwards)", len(got), want)
	}
}

func TestOvernight_NoInputsFallsBackToMidnight(t *testing.T) {
	ticks := every5s(at(22, 23, 0), at(23, 8, 0))
	got := UnattendedOvernight(ticks, nil, madrid)
	if want := countIn(ticks, at(23, 0, 0), at(23, 7, 0)); len(got) != want {
		t.Errorf("discounted %d ticks, want %d (00:00..07:00)", len(got), want)
	}
}

// Daytime work is never discounted, and each tick is counted once even when
// two nights' rules could both reach it.
func TestOvernight_DaytimeUntouchedAndNoDuplicates(t *testing.T) {
	ticks := every5s(at(24, 9, 0), at(26, 9, 0))
	inputs := []int64{at(24, 10, 0), at(24, 23, 0), at(25, 10, 0), at(26, 0, 30)}
	got := UnattendedOvernight(ticks, inputs, madrid)
	want := countIn(ticks, at(24, 23, 0), at(25, 7, 0)) + countIn(ticks, at(26, 0, 30), at(26, 7, 0))
	if len(got) != want {
		t.Errorf("discounted %d ticks, want %d", len(got), want)
	}
	seen := map[int64]bool{}
	for _, ts := range got {
		if seen[ts] {
			t.Fatalf("tick %d discounted twice", ts)
		}
		seen[ts] = true
	}
}
