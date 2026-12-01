package cli

import (
	"os"
	"time"

	"golang.org/x/sys/unix"
)

type termState struct {
	fd   int
	orig *unix.Termios
}

// vtimeBase is the idle read timeout in deciseconds (liveKeyWait).
const vtimeBase = uint8(liveKeyWait / (100 * time.Millisecond))

// enterCbreak switches stdin to cbreak mode (non-canonical, no echo, ISIG kept,
// VMIN=0/VTIME=vtimeBase → reads block up to 1s).
func enterCbreak() (*termState, error) {
	return enterCbreakFd(int(os.Stdin.Fd()))
}

func enterCbreakFd(fd int) (*termState, error) {
	orig, err := unix.IoctlGetTermios(fd, unix.TIOCGETA)
	if err != nil {
		return nil, err
	}
	raw := *orig
	raw.Lflag &^= unix.ICANON | unix.ECHO // keep ISIG so Ctrl-C still signals
	raw.Cc[unix.VMIN] = 0
	raw.Cc[unix.VTIME] = vtimeBase
	if err := unix.IoctlSetTermios(fd, unix.TIOCSETA, &raw); err != nil {
		return nil, err
	}
	return &termState{fd: fd, orig: orig}, nil
}

// setVTime adjusts the inter-read timeout (deciseconds) in-place. Used to do a
// short follow-up read when disambiguating a bare Esc from an escape sequence.
func (s *termState) setVTime(d uint8) {
	t, err := unix.IoctlGetTermios(s.fd, unix.TIOCGETA)
	if err != nil {
		return
	}
	t.Cc[unix.VMIN] = 0
	t.Cc[unix.VTIME] = d
	_ = unix.IoctlSetTermios(s.fd, unix.TIOCSETA, t)
}

// readKeys does one timed read and returns the keys in it (nil on timeout).
// A lone 0x1b is disambiguated from an escape sequence (arrow keys, focus
// events, etc.) with a short follow-up read: only a truly isolated ESC counts
// as the Esc key. The window is 0.2s rather than 0.1s to tolerate sequences
// fragmented by latency (tmux/ssh) — those were closing the view on their own.
// A sequence split across reads is completed with one more short read, so its
// tail cannot be misread as a fresh ESC.
func (s *termState) readKeys() []termKey {
	var b [256]byte
	n, _ := unix.Read(s.fd, b[:])
	if n <= 0 {
		return nil
	}
	buf := append([]byte(nil), b[:n]...)
	defer s.setVTime(vtimeBase)
	if n == 1 && buf[0] == 0x1b {
		s.setVTime(2)
		n2, _ := unix.Read(s.fd, b[:])
		if n2 <= 0 {
			return []termKey{keyEsc}
		}
		buf = append(buf, b[:n2]...)
	}
	keys, rest := parseKeysRest(buf)
	if len(rest) > 0 {
		s.setVTime(1)
		if m, _ := unix.Read(s.fd, b[:]); m > 0 {
			more, _ := parseKeysRest(append(rest, b[:m]...))
			keys = append(keys, more...)
		}
	}
	return keys
}

// termRows reports the terminal height for fd, or 24 when it cannot be read.
func termRows(fd uintptr) int {
	ws, err := unix.IoctlGetWinsize(int(fd), unix.TIOCGWINSZ)
	if err != nil || ws.Row == 0 {
		return 24
	}
	return int(ws.Row)
}

// restore drains any pending input (e.g. an escape-sequence tail) then puts the
// terminal back into its original mode. Safe to call once on teardown.
func (s *termState) restore() {
	drain := *s.orig
	drain.Lflag &^= unix.ICANON | unix.ECHO
	drain.Cc[unix.VMIN] = 0
	drain.Cc[unix.VTIME] = 0 // fully non-blocking
	if err := unix.IoctlSetTermios(s.fd, unix.TIOCSETA, &drain); err == nil {
		var b [64]byte
		for {
			n, err := unix.Read(s.fd, b[:])
			if n <= 0 || err != nil {
				break
			}
		}
	}
	_ = unix.IoctlSetTermios(s.fd, unix.TIOCSETA, s.orig)
}
