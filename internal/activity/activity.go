// Package activity does pure span math over UTC epoch seconds. A Span is the
// half-open interval [Start, End); a tick at ts covers [ts, ts+tickSec).
// It is used to merge activity from several devices into one timeline
// without double counting overlap.
package activity

import (
	"slices"
	"time"
)

// Span is the half-open interval [Start, End) in UTC epoch seconds, Start < End.
type Span struct{ Start, End int64 }

// FromTicks converts tick timestamps (unsorted, duplicates allowed) into
// merged spans. Each tick covers [ts, ts+tickSec); adjacent ticks merge.
func FromTicks(ticks []int64, tickSec int) []Span {
	if len(ticks) == 0 || tickSec <= 0 {
		return nil
	}
	sorted := slices.Clone(ticks)
	slices.Sort(sorted)
	step := int64(tickSec)
	var out []Span
	for _, ts := range sorted {
		if n := len(out); n > 0 && ts <= out[n-1].End {
			if e := ts + step; e > out[n-1].End {
				out[n-1].End = e
			}
			continue
		}
		out = append(out, Span{ts, ts + step})
	}
	return out
}

// Union merges any number of span sets into one sorted set. Overlapping and
// touching spans are merged. Empty or inverted spans are dropped.
func Union(sets ...[]Span) []Span {
	var all []Span
	for _, s := range sets {
		for _, sp := range s {
			if sp.Start < sp.End {
				all = append(all, sp)
			}
		}
	}
	if len(all) == 0 {
		return nil
	}
	slices.SortFunc(all, func(a, b Span) int {
		switch {
		case a.Start < b.Start:
			return -1
		case a.Start > b.Start:
			return 1
		case a.End < b.End:
			return -1
		case a.End > b.End:
			return 1
		}
		return 0
	})
	out := []Span{all[0]}
	for _, sp := range all[1:] {
		last := &out[len(out)-1]
		if sp.Start <= last.End {
			if sp.End > last.End {
				last.End = sp.End
			}
			continue
		}
		out = append(out, sp)
	}
	return out
}

// Seconds returns the total length of the spans. Spans are assumed disjoint
// (run them through Union first if not).
func Seconds(spans []Span) int64 {
	var n int64
	for _, sp := range spans {
		if sp.End > sp.Start {
			n += sp.End - sp.Start
		}
	}
	return n
}

// Clip restricts spans to the window [from, to), dropping spans entirely
// outside it.
func Clip(spans []Span, from, to int64) []Span {
	var out []Span
	for _, sp := range spans {
		s, e := max(sp.Start, from), min(sp.End, to)
		if s < e {
			out = append(out, Span{s, e})
		}
	}
	return out
}

// GridTicks turns spans back into tick timestamps: per span,
// n = max(1, round-half-up(L/tickSec)) ticks at Start+k*tickSec.
// For spans built from a single device's ticks on a tickSec grid this
// reproduces exactly the original sorted unique ticks. Callers should Clip
// spans to the billing window first.
func GridTicks(spans []Span, tickSec int) []int64 {
	if tickSec <= 0 {
		return nil
	}
	step := int64(tickSec)
	var out []int64
	for _, sp := range spans {
		l := sp.End - sp.Start
		if l <= 0 {
			continue
		}
		n := max(1, (2*l+step)/(2*step)) // floor(l/step + 1/2)
		for k := int64(0); k < n; k++ {
			out = append(out, sp.Start+k*step)
		}
	}
	return out
}

// SplitHours splits spans at UTC hour boundaries. The key is the UTC hour
// start (epoch seconds); each value holds the pieces inside that hour.
func SplitHours(spans []Span) map[int64][]Span {
	const hour = 3600
	out := map[int64][]Span{}
	for _, sp := range spans {
		for cur := sp.Start; cur < sp.End; {
			h := floorDiv(cur, hour) * hour
			end := min(sp.End, h+hour)
			out[h] = append(out[h], Span{cur, end})
			cur = end
		}
	}
	return out
}

// SplitByDay attributes span seconds to local calendar days ("2006-01-02")
// in loc. Day boundaries are local midnights (time.Date), so DST days are
// 23 or 25 hours long.
func SplitByDay(spans []Span, loc *time.Location) map[string]int64 {
	out := map[string]int64{}
	for _, sp := range spans {
		for cur := sp.Start; cur < sp.End; {
			t := time.Unix(cur, 0).In(loc)
			y, m, d := t.Date()
			next := time.Date(y, m, d+1, 0, 0, 0, 0, loc).Unix()
			if next <= cur {
				// The next local midnight falls in a DST gap, so time.Date
				// resolved it to an instant at or before cur. The day then
				// ends where the zone offset changes: the transition after
				// cur. If that is unavailable, fall back to the span end so
				// the loop always makes forward progress.
				next = sp.End
				if _, zoneEnd := t.ZoneBounds(); !zoneEnd.IsZero() && zoneEnd.Unix() > cur {
					next = zoneEnd.Unix()
				}
			}
			end := min(sp.End, next)
			out[t.Format("2006-01-02")] += end - cur
			cur = end
		}
	}
	return out
}

func floorDiv(a, b int64) int64 {
	q := a / b
	if a%b != 0 && (a < 0) != (b < 0) {
		q--
	}
	return q
}
