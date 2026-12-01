package cli

import (
	"os"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var statusSignals = []os.Signal{os.Interrupt, syscall.SIGTERM}

var readConsoleInput = windows.NewLazySystemDLL("kernel32.dll").NewProc("ReadConsoleInputW")

type statusConsole struct {
	in, out         windows.Handle
	inMode, outMode uint32
}

// INPUT_RECORD consists of a WORD event type and a 16-byte union aligned on
// four bytes. For a key event the first DWORD is bKeyDown, then the repeat
// count, virtual key, scan code, UTF-16 char and a DWORD of control-key state.
type consoleInputRecord struct {
	eventType uint16
	_         uint16
	keyDown   uint32
	repeat    uint16
	key       uint16
	scan      uint16
	char      uint16
	_         [4]byte
}

func enterStatusTerminal() (*statusConsole, error) {
	s := &statusConsole{in: windows.Handle(os.Stdin.Fd()), out: windows.Handle(os.Stdout.Fd())}
	if err := windows.GetConsoleMode(s.in, &s.inMode); err != nil {
		return nil, err
	}
	if err := windows.GetConsoleMode(s.out, &s.outMode); err != nil {
		return nil, err
	}
	if err := windows.SetConsoleMode(s.out, s.outMode|windows.ENABLE_PROCESSED_OUTPUT|windows.ENABLE_VIRTUAL_TERMINAL_PROCESSING); err != nil {
		return nil, err
	}
	mode := (s.inMode | windows.ENABLE_PROCESSED_INPUT) &
		^uint32(windows.ENABLE_LINE_INPUT|windows.ENABLE_ECHO_INPUT|windows.ENABLE_VIRTUAL_TERMINAL_INPUT)
	if err := windows.SetConsoleMode(s.in, mode); err != nil {
		_ = windows.SetConsoleMode(s.out, s.outMode)
		return nil, err
	}
	return s, nil
}

// readKeys waits up to liveKeyWait for console input and returns the live-view
// keys among the records read (nil on timeout). Records already queued are
// drained in the same call, so a held arrow key scrolls without lag.
func (s *statusConsole) readKeys() []termKey {
	event, err := windows.WaitForSingleObject(s.in, uint32(liveKeyWait.Milliseconds()))
	if err != nil {
		return []termKey{keyEsc}
	}
	if event != windows.WAIT_OBJECT_0 {
		return nil
	}
	var records [32]consoleInputRecord
	var read uint32
	ok, _, _ := readConsoleInput.Call(uintptr(s.in), uintptr(unsafe.Pointer(&records[0])), uintptr(len(records)), uintptr(unsafe.Pointer(&read)))
	if ok == 0 {
		return []termKey{keyEsc}
	}
	var keys []termKey
	for _, r := range records[:read] {
		if k, ok := r.liveKey(); ok {
			for range max(r.repeat, 1) {
				keys = append(keys, k)
			}
		}
	}
	return keys
}

// liveKey maps a key-down record to the live view's keys by virtual key code,
// falling back to the typed character for the vi/pager letters.
func (r consoleInputRecord) liveKey() (termKey, bool) {
	const keyEvent = 1
	if r.eventType != keyEvent || r.keyDown == 0 {
		return 0, false
	}
	switch r.key {
	case windows.VK_ESCAPE:
		return keyEsc, true
	case windows.VK_UP:
		return keyUp, true
	case windows.VK_DOWN:
		return keyDown, true
	case windows.VK_PRIOR:
		return keyPageUp, true
	case windows.VK_NEXT:
		return keyPageDown, true
	case windows.VK_HOME:
		return keyHome, true
	case windows.VK_END:
		return keyEnd, true
	}
	return runeKey(rune(r.char))
}

// termRows reports the visible console window height for the given handle,
// or 24 when it cannot be read.
func termRows(fd uintptr) int {
	var info windows.ConsoleScreenBufferInfo
	if err := windows.GetConsoleScreenBufferInfo(windows.Handle(fd), &info); err != nil {
		return 24
	}
	if rows := int(info.Window.Bottom-info.Window.Top) + 1; rows > 0 {
		return rows
	}
	return 24
}

func (r consoleInputRecord) isEscape() bool {
	const keyEvent, escape = 1, 0x1b
	return r.eventType == keyEvent && r.keyDown != 0 && r.key == escape
}

func (s *statusConsole) restore() {
	_ = windows.SetConsoleMode(s.in, s.inMode)
	_ = windows.SetConsoleMode(s.out, s.outMode)
}
