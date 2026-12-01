package cli

import (
	"fmt"
	"io"
	"time"
)

const (
	ansiAltEnter   = "\x1b[?1049h" // ?1049 saves the cursor; ?1047 did not, so the menu overprinted scrollback
	ansiAltLeave   = "\x1b[?1049l" // restores the cursor saved on enter
	ansiClearHome  = "\x1b[H\x1b[J"
	ansiHideCursor = "\x1b[?25l"
	ansiShowCursor = "\x1b[?25h"
	// Disable terminal modes that emit escape sequences on their own. Focus
	// reporting (?1004) sends ESC[I / ESC[O when the window gains/loses focus;
	// bracketed paste (?2004) wraps pastes in ESC[200~ / ESC[201~. Either, if
	// left on, feeds stray ESC bytes into the live view and was closing it.
	ansiFocusOff = "\x1b[?1004l"
	ansiPasteOff = "\x1b[?2004l"
	// Clip long lines instead of wrapping them, so one frame line is always
	// one screen row and the viewport's row count stays exact.
	ansiWrapOff = "\x1b[?7l"
	ansiWrapOn  = "\x1b[?7h"
	// Alternate scroll: in the alternate screen the terminal turns the mouse
	// wheel into Up/Down arrow keys. Unlike mouse reporting it captures no
	// clicks, so text selection keeps working. Most terminals default it on;
	// it is left on at exit.
	ansiAltScrollOn = "\x1b[?1007h"
	ansiHome        = "\x1b[H"
	ansiClearEOL    = "\x1b[K"
	ansiClearBelow  = "\x1b[J"
)

func altScreenEnter(w io.Writer) { fmt.Fprint(w, ansiAltEnter) }
func altScreenLeave(w io.Writer) { fmt.Fprint(w, ansiAltLeave) }
func clearScreen(w io.Writer)    { fmt.Fprint(w, ansiClearHome) }
func hideCursor(w io.Writer)     { fmt.Fprint(w, ansiHideCursor) }
func showCursor(w io.Writer)     { fmt.Fprint(w, ansiShowCursor) }

// quietTerminalInput disables focus reporting and bracketed paste so the
// terminal stops emitting escape sequences while the live view is open.
func quietTerminalInput(w io.Writer) { fmt.Fprint(w, ansiFocusOff+ansiPasteOff) }

// termKey is one key the live view acts on. Anything else is ignored.
type termKey int

const (
	keyEsc termKey = iota + 1 // bare Escape: leave the view
	keyUp
	keyDown
	keyPageUp
	keyPageDown
	keyHome
	keyEnd
)

// liveKeyWait is how long one live-view key read blocks with no key: how often
// the view wakes to notice a resized window and keep its clock fresh.
const liveKeyWait = time.Second

// runeKey maps the vi-style and pager letter keys the live view accepts.
func runeKey(c rune) (termKey, bool) {
	switch c {
	case 'k':
		return keyUp, true
	case 'j':
		return keyDown, true
	case 'b':
		return keyPageUp, true
	case ' ':
		return keyPageDown, true
	case 'g':
		return keyHome, true
	case 'G':
		return keyEnd, true
	}
	return 0, false
}

// parseKeys decodes a buffer of terminal input into the keys the live view
// knows. A wheel in alternate-scroll mode delivers a burst of arrows in one
// read, so every sequence counts. Focus/paste reports, Alt-letters and other
// sequences decode to nothing: only the reader may produce keyEsc, after it
// has proved the ESC stood alone.
func parseKeys(b []byte) []termKey {
	keys, _ := parseKeysRest(b)
	return keys
}

// parseKeysRest is parseKeys that also returns an incomplete trailing escape
// sequence, so the reader can fetch the rest of a sequence split across reads.
func parseKeysRest(b []byte) (keys []termKey, rest []byte) {
	for i := 0; i < len(b); {
		c := b[i]
		if c != 0x1b {
			if k, ok := runeKey(rune(c)); ok {
				keys = append(keys, k)
			}
			i++
			continue
		}
		if i+1 >= len(b) {
			return keys, b[i:]
		}
		switch b[i+1] {
		case '[': // CSI: parameter/intermediate bytes, then one final byte
			j := i + 2
			for j < len(b) && (b[j] < 0x40 || b[j] > 0x7e) {
				j++
			}
			if j >= len(b) {
				return keys, b[i:]
			}
			switch string(b[i+2 : j+1]) {
			case "A":
				keys = append(keys, keyUp)
			case "B":
				keys = append(keys, keyDown)
			case "5~":
				keys = append(keys, keyPageUp)
			case "6~":
				keys = append(keys, keyPageDown)
			case "H", "1~", "7~":
				keys = append(keys, keyHome)
			case "F", "4~", "8~":
				keys = append(keys, keyEnd)
			}
			i = j + 1
		case 'O': // SS3 (application cursor mode): one final byte
			if i+2 >= len(b) {
				return keys, b[i:]
			}
			switch b[i+2] {
			case 'A':
				keys = append(keys, keyUp)
			case 'B':
				keys = append(keys, keyDown)
			case 'H':
				keys = append(keys, keyHome)
			case 'F':
				keys = append(keys, keyEnd)
			}
			i += 3
		default: // Alt-<key>: ignore both bytes
			i += 2
		}
	}
	return keys, nil
}
