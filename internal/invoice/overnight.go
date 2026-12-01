package invoice

import (
	"sort"
	"time"
)

// Overnight discount (agreed with Rian 2026-12-01, first applied to ES-0015):
// agents keep working after he stops for the night, and that unattended tail
// is tracked but not charged. Each night is cut at his last own input, not at
// midnight, because many nights he was still working past 00:00.
const (
	overnightEveningHour = 18          // an input before this does not end a working night
	overnightLateHour    = 21          // the night's last input is searched from here
	overnightMorningHour = 7           // the unattended window ends here at the latest
	overnightSilenceSec  = 3 * 60 * 60 // a shorter break does not end the day
)

// UnattendedOvernight returns the ticks (unix seconds) that fall between a
// night's last human input and the next morning, per local day in loc:
//
//   - The cut is the last input at or after 21:00 that is followed by at least
//     three hours of silence (or by nothing) before 07:00 next morning. With no
//     input after 21:00 it is the day's last input, but only if that came at or
//     after 18:00; otherwise (a day that ended in the afternoon, or no inputs at
//     all) the cut is midnight, so daytime unattended agent work stays billable.
//   - The window runs from the cut to the next input, or 07:00, whichever comes
//     first.
//
// ticks and inputs need not be sorted; the result is sorted and has no
// duplicates.
func UnattendedOvernight(ticks, inputs []int64, loc *time.Location) []int64 {
	if len(ticks) == 0 {
		return nil
	}
	ticks = sortedCopy(ticks)
	inputs = sortedCopy(inputs)

	first := time.Unix(ticks[0], 0).In(loc)
	last := time.Unix(ticks[len(ticks)-1], 0).In(loc)
	day := time.Date(first.Year(), first.Month(), first.Day()-1, 0, 0, 0, 0, loc)
	end := time.Date(last.Year(), last.Month(), last.Day(), 0, 0, 0, 0, loc)

	picked := map[int64]bool{}
	for ; !day.After(end); day = day.AddDate(0, 0, 1) {
		cut, resume := overnightWindow(day, inputs, loc)
		for i := sort.Search(len(ticks), func(i int) bool { return ticks[i] >= cut }); i < len(ticks) && ticks[i] < resume; i++ {
			picked[ticks[i]] = true
		}
	}
	out := make([]int64, 0, len(picked))
	for ts := range picked {
		out = append(out, ts)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// overnightWindow returns [cut, resume) for the night that starts on day.
func overnightWindow(day time.Time, inputs []int64, loc *time.Location) (cut, resume int64) {
	y, m, d := day.Date()
	evening := time.Date(y, m, d, overnightEveningHour, 0, 0, 0, loc).Unix()
	late := time.Date(y, m, d, overnightLateHour, 0, 0, 0, loc).Unix()
	midnight := time.Date(y, m, d+1, 0, 0, 0, 0, loc).Unix()
	morning := time.Date(y, m, d+1, overnightMorningHour, 0, 0, 0, loc).Unix()
	dayStart := time.Date(y, m, d, overnightMorningHour, 0, 0, 0, loc).Unix()

	night := between(inputs, evening, morning)
	cut = -1
	for i, a := range night {
		if a < late {
			continue
		}
		if i+1 == len(night) || night[i+1]-a >= overnightSilenceSec {
			cut = a
			break
		}
	}
	if cut < 0 {
		if today := between(inputs, dayStart, morning); len(today) > 0 {
			cut = today[len(today)-1]
		} else {
			cut = midnight
		}
	}
	if cut < evening {
		cut = midnight
	}
	resume = morning
	if after := between(inputs, cut+1, morning); len(after) > 0 {
		resume = after[0]
	}
	return cut, resume
}

// between returns the sorted inputs in [a, b).
func between(sorted []int64, a, b int64) []int64 {
	i := sort.Search(len(sorted), func(i int) bool { return sorted[i] >= a })
	j := sort.Search(len(sorted), func(i int) bool { return sorted[i] >= b })
	return sorted[i:j]
}

func sortedCopy(in []int64) []int64 {
	out := append([]int64(nil), in...)
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}
