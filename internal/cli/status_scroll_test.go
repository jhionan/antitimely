package cli

import (
	"bytes"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestParseKeys(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want []termKey
	}{
		{"arrow up", "\x1b[A", []termKey{keyUp}},
		{"arrow down", "\x1b[B", []termKey{keyDown}},
		{"application-mode arrows", "\x1bOA\x1bOB", []termKey{keyUp, keyDown}},
		// A mouse wheel in alternate-scroll mode sends a burst of arrows in
		// one read; every one must count, not just the first.
		{"wheel burst", "\x1b[B\x1b[B\x1b[B", []termKey{keyDown, keyDown, keyDown}},
		{"page up/down", "\x1b[5~\x1b[6~", []termKey{keyPageUp, keyPageDown}},
		{"home variants", "\x1b[H\x1b[1~\x1bOH", []termKey{keyHome, keyHome, keyHome}},
		{"end variants", "\x1b[F\x1b[4~\x1bOF", []termKey{keyEnd, keyEnd, keyEnd}},
		{"vi keys", "kjgG", []termKey{keyUp, keyDown, keyHome, keyEnd}},
		{"space and b page", " b", []termKey{keyPageDown, keyPageUp}},
		// Focus/paste reports and unknown keys are ignored — never Esc, which
		// would close the view (the bug quietTerminalInput exists for).
		{"focus in/out ignored", "\x1b[I\x1b[O", nil},
		{"paste markers ignored", "\x1b[200~\x1b[201~", nil},
		{"alt-letter ignored", "\x1bx", nil},
		{"plain letter ignored", "x", nil},
		{"mixed", "j\x1b[I\x1b[A", []termKey{keyDown, keyUp}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := parseKeys([]byte(c.in)); !reflect.DeepEqual(got, c.want) {
				t.Fatalf("parseKeys(%q) = %v, want %v", c.in, got, c.want)
			}
		})
	}
}

func TestViewportSlicesAndClamps(t *testing.T) {
	lines := []string{"a", "b", "c", "d", "e", "f"}
	cases := []struct {
		rows, offset int
		want         []string
		wantOffset   int
	}{
		{10, 0, lines, 0},      // fits: everything, offset pinned to 0
		{10, 4, lines, 0},      // fits: a stale offset snaps back
		{3, 0, lines[0:3], 0},  // top
		{3, 2, lines[2:5], 2},  // middle
		{3, 99, lines[3:6], 3}, // past the end clamps to the last page
		{3, -5, lines[0:3], 0}, // negative clamps to the top
		{0, 0, nil, 0},         // no room at all
	}
	for _, c := range cases {
		got, off := viewport(lines, c.rows, c.offset)
		if !reflect.DeepEqual(got, c.want) || off != c.wantOffset {
			t.Errorf("viewport(rows=%d, offset=%d) = %v @%d, want %v @%d", c.rows, c.offset, got, off, c.want, c.wantOffset)
		}
	}
}

func TestScrollOffset(t *testing.T) {
	const page, max = 10, 30
	cases := []struct {
		key        termKey
		from, want int
	}{
		{keyDown, 0, 1},
		{keyUp, 0, 0}, // clamped at top
		{keyDown, 30, 30},
		{keyPageDown, 25, 30},
		{keyPageUp, 25, 15},
		{keyHome, 17, 0},
		{keyEnd, 3, 30},
	}
	for _, c := range cases {
		if got := scrollOffset(c.from, c.key, page, max); got != c.want {
			t.Errorf("scrollOffset(%d, %v) = %d, want %d", c.from, c.key, got, c.want)
		}
	}
}

func TestRenderFooterScrollHint(t *testing.T) {
	now := time.Date(2026, 6, 25, 20, 36, 1, 0, time.Local)

	var fits bytes.Buffer
	renderFooter(&fits, now, scrollInfo{first: 1, last: 12, total: 12})
	if strings.Contains(fits.String(), "scroll") {
		t.Errorf("footer should not advertise scrolling when everything fits: %q", fits.String())
	}

	var clipped bytes.Buffer
	renderFooter(&clipped, now, scrollInfo{first: 3, last: 10, total: 34})
	out := clipped.String()
	for _, want := range []string{"live", "every 5s", "Esc to exit", "20:36:01", "scroll", "arrows", "PgUp/PgDn", "3-10/34"} {
		if !strings.Contains(out, want) {
			t.Errorf("clipped footer missing %q, got: %q", want, out)
		}
	}
}
