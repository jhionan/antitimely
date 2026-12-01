package cli

import (
	"testing"
	"time"
)

// Billing windows are half-open epoch ranges whose cutoffs fall mid-day (an
// invoice reissue must reuse the original generation instant), so --from/--to
// accept a local date-time as well as a bare date.
func TestParseOptionalDate(t *testing.T) {
	day, _ := time.ParseInLocation("2006-01-02", "2026-12-01", time.Local)
	at, _ := time.ParseInLocation("2006-01-02T15:04:05", "2026-12-01T10:27:35", time.Local)
	cases := []struct {
		in   string
		want int64
	}{
		{"", 0},
		{"2026-12-01", day.Unix()},
		{"2026-12-01T10:27:35", at.Unix()},
		{"2026-12-01T10:27", at.Unix() - 35},
	}
	for _, c := range cases {
		got, err := parseOptionalDate(c.in)
		if err != nil || got != c.want {
			t.Errorf("parseOptionalDate(%q) = %d, %v; want %d", c.in, got, err, c.want)
		}
	}
	if _, err := parseOptionalDate("01/12/2026"); err == nil {
		t.Error("expected an error for an unsupported format")
	}
}
