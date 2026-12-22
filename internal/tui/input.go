package tui

import (
	"bytes"
	"io"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// KeyCode identifies logical keyboard keys decoded from raw terminal bytes.
type KeyCode int

const (
	KeyNone KeyCode = iota
	KeyRune
	KeyEnter
	KeyCtrlEnter
	KeyAltEnter
	KeyTab
	KeyBackTab
	KeyBackspace
	KeyDelete
	KeyEsc
	KeyUp
	KeyDown
	KeyLeft
	KeyRight
	KeyCtrlUp
	KeyCtrlDown
	KeyCtrlLeft
	KeyCtrlRight
	KeyAltUp
	KeyAltDown
	KeyAltLeft
	KeyAltRight
	KeyHome
	KeyEnd
	KeyPgUp
	KeyPgDn
	KeyF1
	KeyF2
	KeyF3
	KeyF4
	KeyF5
	KeyF6
	KeyF7
	KeyF8
	KeyF9
	KeyF10
	KeyF11
	KeyF12
	KeyCtrlA
	KeyCtrlB
	KeyCtrlC
	KeyCtrlD
	KeyCtrlE
	KeyCtrlF
	KeyCtrlG
	KeyCtrlH
	KeyCtrlJ
	KeyCtrlK
	KeyCtrlL
	KeyCtrlN
	KeyCtrlO
	KeyCtrlP
	KeyCtrlQ
	KeyCtrlR
	KeyCtrlS
	KeyCtrlT
	KeyCtrlU
	KeyCtrlV
	KeyCtrlW
	KeyCtrlX
	KeyCtrlY
	KeyCtrlZ
	KeyCtrlSpace
	KeyAltDigit // Rune holds '1'..'9'
)

type MouseButton int

const (
	MouseNone MouseButton = iota
	MouseLeft
	MouseMiddle
	MouseRight
	MouseWheelUp
	MouseWheelDown
	MouseWheelLeft
	MouseWheelRight
)

type MouseAction int

const (
	MousePress MouseAction = iota
	MouseRelease
	MouseDrag
)

// Event represents a decoded keyboard, mouse, paste, or resize event.
type Event struct {
	IsKey    bool
	IsMouse  bool
	IsPaste  bool
	IsResize bool

	Key  KeyCode
	Rune rune

	MouseBtn    MouseButton
	MouseAction MouseAction
	MouseX      int
	MouseY      int

	PasteText string
}

// InputReader asynchronously reads bytes from r and emits decoded terminal Events.
type InputReader struct {
	r      io.Reader
	events chan Event
	stopCh chan struct{}
}

func NewInputReader(r io.Reader) *InputReader {
	ir := &InputReader{
		r:      r,
		events: make(chan Event, 128),
		stopCh: make(chan struct{}),
	}
	go ir.loop()
	return ir
}

func (ir *InputReader) Events() <-chan Event {
	return ir.events
}

func (ir *InputReader) Close() {
	select {
	case <-ir.stopCh:
	default:
		close(ir.stopCh)
	}
}

func (ir *InputReader) loop() {
	chunkCh := make(chan []byte, 32)
	go func() {
		buf := make([]byte, 4096)
		for {
			n, err := ir.r.Read(buf)
			if n > 0 {
				cp := make([]byte, n)
				copy(cp, buf[:n])
				select {
				case chunkCh <- cp:
				case <-ir.stopCh:
					return
				}
			}
			if err != nil {
				close(chunkCh)
				return
			}
		}
	}()

	var pending []byte
	var pasteBuf bytes.Buffer
	inPaste := false

	emit := func(ev Event) {
		select {
		case ir.events <- ev:
		case <-ir.stopCh:
		}
	}

	for {
		if len(pending) == 0 {
			select {
			case <-ir.stopCh:
				return
			case chunk, ok := <-chunkCh:
				if !ok {
					return
				}
				pending = append(pending, chunk...)
			}
		}

		// Handle bracketed paste body until ESC [ 2 0 1 ~
		if inPaste {
			endSeq := []byte("\x1b[201~")
			if idx := bytes.Index(pending, endSeq); idx >= 0 {
				pasteBuf.Write(pending[:idx])
				pending = pending[idx+len(endSeq):]
				inPaste = false
				emit(Event{IsPaste: true, PasteText: pasteBuf.String()})
				pasteBuf.Reset()
				continue
			}
			// Keep trailing up to 5 bytes in case endSeq splits across reads
			if len(pending) > 5 {
				pasteBuf.Write(pending[:len(pending)-5])
				pending = pending[len(pending)-5:]
			}
			select {
			case <-ir.stopCh:
				return
			case chunk, ok := <-chunkCh:
				if !ok {
					return
				}
				pending = append(pending, chunk...)
			}
			continue
		}

		// Bracketed paste start ESC [ 2 0 0 ~
		if bytes.HasPrefix(pending, []byte("\x1b[200~")) {
			pending = pending[6:]
			inPaste = true
			pasteBuf.Reset()
			continue
		}

		ev, consumed, needMore := ParseInputEvent(pending)
		if needMore {
			// Wait briefly for remaining bytes of an escape sequence; if timeout expires,
			// treat standalone 0x1b as KeyEsc!
			timer := time.NewTimer(25 * time.Millisecond)
			select {
			case <-ir.stopCh:
				timer.Stop()
				return
			case chunk, ok := <-chunkCh:
				timer.Stop()
				if !ok {
					if len(pending) > 0 && pending[0] == 0x1b {
						emit(Event{IsKey: true, Key: KeyEsc})
					}
					return
				}
				pending = append(pending, chunk...)
				continue
			case <-timer.C:
				if len(pending) > 0 && pending[0] == 0x1b {
					pending = pending[1:]
					emit(Event{IsKey: true, Key: KeyEsc})
				} else if len(pending) > 0 {
					pending = pending[1:]
				}
				continue
			}
		}

		if consumed > 0 {
			pending = pending[consumed:]
			if len(pending) == 0 {
				if cap(pending) > 65536 {
					pending = nil
				} else {
					pending = pending[:0]
				}
			}
		}
		if ev.IsKey || ev.IsMouse || ev.IsPaste {
			emit(ev)
		}
	}
}

// ParseInputEvent decodes one terminal event from the front of data.
// Returns (event, bytesConsumed, needMoreBytes).
func ParseInputEvent(data []byte) (Event, int, bool) {
	if len(data) == 0 {
		return Event{}, 0, false
	}
	b := data[0]

	// Escape sequences
	if b == 0x1b {
		if len(data) == 1 {
			return Event{}, 0, true
		}
		next := data[1]
		switch next {
		case '[':
			return parseCSI(data)
		case 'O':
			if len(data) < 3 {
				return Event{}, 0, true
			}
			switch data[2] {
			case 'P':
				return Event{IsKey: true, Key: KeyF1}, 3, false
			case 'Q':
				return Event{IsKey: true, Key: KeyF2}, 3, false
			case 'R':
				return Event{IsKey: true, Key: KeyF3}, 3, false
			case 'S':
				return Event{IsKey: true, Key: KeyF4}, 3, false
			case 'H':
				return Event{IsKey: true, Key: KeyHome}, 3, false
			case 'F':
				return Event{IsKey: true, Key: KeyEnd}, 3, false
			case 'A':
				return Event{IsKey: true, Key: KeyUp}, 3, false
			case 'B':
				return Event{IsKey: true, Key: KeyDown}, 3, false
			case 'C':
				return Event{IsKey: true, Key: KeyRight}, 3, false
			case 'D':
				return Event{IsKey: true, Key: KeyLeft}, 3, false
			default:
				return Event{}, 3, false
			}
		case '\r', '\n':
			return Event{IsKey: true, Key: KeyAltEnter}, 2, false
		case 0x1b:
			// Double-ESC CSI sequence used by macOS Terminal.app / legacy terminals for Alt+Arrow
			if len(data) == 3 && data[2] == '[' {
				return Event{}, 0, true
			}
			if len(data) >= 4 && data[2] == '[' {
				switch data[3] {
				case 'A':
					return Event{IsKey: true, Key: KeyAltUp}, 4, false
				case 'B':
					return Event{IsKey: true, Key: KeyAltDown}, 4, false
				case 'C':
					return Event{IsKey: true, Key: KeyAltRight}, 4, false
				case 'D':
					return Event{IsKey: true, Key: KeyAltLeft}, 4, false
				}
			}
			return Event{IsKey: true, Key: KeyEsc}, 1, false
		default:
			if next >= '1' && next <= '9' {
				return Event{IsKey: true, Key: KeyAltDigit, Rune: rune(next)}, 2, false
			}
			// Alt+b / Alt+f word movement
			if next == 'b' || next == 'B' {
				return Event{IsKey: true, Key: KeyCtrlLeft}, 2, false
			}
			if next == 'f' || next == 'F' {
				return Event{IsKey: true, Key: KeyCtrlRight}, 2, false
			}
			return Event{IsKey: true, Key: KeyEsc}, 1, false
		}
	}

	// Control characters
	switch b {
	case 0:
		return Event{IsKey: true, Key: KeyCtrlSpace}, 1, false
	case 1:
		return Event{IsKey: true, Key: KeyCtrlA}, 1, false
	case 2:
		return Event{IsKey: true, Key: KeyCtrlB}, 1, false
	case 3:
		return Event{IsKey: true, Key: KeyCtrlC}, 1, false
	case 4:
		return Event{IsKey: true, Key: KeyCtrlD}, 1, false
	case 5:
		return Event{IsKey: true, Key: KeyCtrlE}, 1, false
	case 6:
		return Event{IsKey: true, Key: KeyCtrlF}, 1, false
	case 7:
		return Event{IsKey: true, Key: KeyCtrlG}, 1, false
	case 8:
		return Event{IsKey: true, Key: KeyCtrlH}, 1, false
	case 9:
		return Event{IsKey: true, Key: KeyTab}, 1, false
	case 10:
		return Event{IsKey: true, Key: KeyCtrlJ}, 1, false
	case 11:
		return Event{IsKey: true, Key: KeyCtrlK}, 1, false
	case 12:
		return Event{IsKey: true, Key: KeyCtrlL}, 1, false
	case 13:
		return Event{IsKey: true, Key: KeyEnter}, 1, false
	case 14:
		return Event{IsKey: true, Key: KeyCtrlN}, 1, false
	case 15:
		return Event{IsKey: true, Key: KeyCtrlO}, 1, false
	case 16:
		return Event{IsKey: true, Key: KeyCtrlP}, 1, false
	case 17:
		return Event{IsKey: true, Key: KeyCtrlQ}, 1, false
	case 18:
		return Event{IsKey: true, Key: KeyCtrlR}, 1, false
	case 19:
		return Event{IsKey: true, Key: KeyCtrlS}, 1, false
	case 20:
		return Event{IsKey: true, Key: KeyCtrlT}, 1, false
	case 21:
		return Event{IsKey: true, Key: KeyCtrlU}, 1, false
	case 22:
		return Event{IsKey: true, Key: KeyCtrlV}, 1, false
	case 23:
		return Event{IsKey: true, Key: KeyCtrlW}, 1, false
	case 24:
		return Event{IsKey: true, Key: KeyCtrlX}, 1, false
	case 25:
		return Event{IsKey: true, Key: KeyCtrlY}, 1, false
	case 26:
		return Event{IsKey: true, Key: KeyCtrlZ}, 1, false
	case 28, 29, 30, 31:
		return Event{}, 1, false
	case 127:
		return Event{IsKey: true, Key: KeyBackspace}, 1, false
	}

	// Printable ASCII / UTF-8 rune
	if b >= 32 && b < 127 {
		return Event{IsKey: true, Key: KeyRune, Rune: rune(b)}, 1, false
	}
	if !utf8.FullRune(data) {
		return Event{}, 0, true
	}
	r, size := utf8.DecodeRune(data)
	if (r == utf8.RuneError && size == 1) || r < 32 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
		return Event{}, size, false
	}
	return Event{IsKey: true, Key: KeyRune, Rune: r}, size, false
}

func parseCSI(data []byte) (Event, int, bool) {
	// Find CSI final byte in 0x40..0x7E
	end := -1
	for i := 2; i < len(data) && i < 32; i++ {
		if data[i] >= 0x40 && data[i] <= 0x7E {
			end = i
			break
		}
	}
	if end < 0 {
		if len(data) >= 32 {
			return Event{}, 2, false
		}
		return Event{}, 0, true
	}

	params := string(data[2:end])
	final := data[end]
	consumed := end + 1

	// SGR Mouse: ESC [ < btn ; x ; y M/m
	if strings.HasPrefix(params, "<") && (final == 'M' || final == 'm') {
		parts := strings.Split(params[1:], ";")
		if len(parts) == 3 {
			btnCode, err1 := strconv.Atoi(parts[0])
			mx, err2 := strconv.Atoi(parts[1])
			my, err3 := strconv.Atoi(parts[2])
			if err1 == nil && err2 == nil && err3 == nil && mx > 0 && my > 0 {
				ev := Event{
					IsMouse: true,
					MouseX:  mx - 1,
					MouseY:  my - 1,
				}
				isDrag := (btnCode & 32) != 0
				isWheel := (btnCode & 64) != 0
				base := btnCode & 3
				if isWheel {
					// 64/65 are vertical and 66/67 horizontal. Shift (+4) turns a plain
					// wheel into a horizontal one, for mice without a tilt wheel.
					if btnCode&4 != 0 {
						base |= 2
					}
					switch base {
					case 0:
						ev.MouseBtn = MouseWheelUp
					case 1:
						ev.MouseBtn = MouseWheelDown
					case 2:
						ev.MouseBtn = MouseWheelLeft
					case 3:
						ev.MouseBtn = MouseWheelRight
					}
					ev.MouseAction = MousePress
				} else {
					switch base {
					case 0:
						ev.MouseBtn = MouseLeft
					case 1:
						ev.MouseBtn = MouseMiddle
					case 2:
						ev.MouseBtn = MouseRight
					default:
						// Ignore buttonless hover motion (e.g. btnCode 35)
						return Event{}, consumed, false
					}
					if final == 'm' {
						ev.MouseAction = MouseRelease
					} else if isDrag {
						ev.MouseAction = MouseDrag
					} else {
						ev.MouseAction = MousePress
					}
				}
				return ev, consumed, false
			}
		}
		return Event{}, consumed, false
	}

	switch final {
	case 'A':
		if strings.HasSuffix(params, ";5") {
			return Event{IsKey: true, Key: KeyCtrlUp}, consumed, false
		}
		if strings.HasSuffix(params, ";3") {
			return Event{IsKey: true, Key: KeyAltUp}, consumed, false
		}
		return Event{IsKey: true, Key: KeyUp}, consumed, false
	case 'B':
		if strings.HasSuffix(params, ";5") {
			return Event{IsKey: true, Key: KeyCtrlDown}, consumed, false
		}
		if strings.HasSuffix(params, ";3") {
			return Event{IsKey: true, Key: KeyAltDown}, consumed, false
		}
		return Event{IsKey: true, Key: KeyDown}, consumed, false
	case 'C':
		if strings.HasSuffix(params, ";5") {
			return Event{IsKey: true, Key: KeyCtrlRight}, consumed, false
		}
		if strings.HasSuffix(params, ";3") {
			return Event{IsKey: true, Key: KeyAltRight}, consumed, false
		}
		return Event{IsKey: true, Key: KeyRight}, consumed, false
	case 'D':
		if strings.HasSuffix(params, ";5") {
			return Event{IsKey: true, Key: KeyCtrlLeft}, consumed, false
		}
		if strings.HasSuffix(params, ";3") {
			return Event{IsKey: true, Key: KeyAltLeft}, consumed, false
		}
		return Event{IsKey: true, Key: KeyLeft}, consumed, false
	case 'H':
		return Event{IsKey: true, Key: KeyHome}, consumed, false
	case 'F':
		return Event{IsKey: true, Key: KeyEnd}, consumed, false
	case 'Z':
		return Event{IsKey: true, Key: KeyBackTab}, consumed, false
	case 'P':
		if params == "" || params == "1" || strings.HasPrefix(params, "1;") {
			return Event{IsKey: true, Key: KeyF1}, consumed, false
		}
	case 'Q':
		if params == "" || params == "1" || strings.HasPrefix(params, "1;") {
			return Event{IsKey: true, Key: KeyF2}, consumed, false
		}
	case 'R':
		// Only match F3 (ESC [ R / ESC [ 1 ; mod R), never Cursor Position Reports (ESC [ row ; col R)
		if params == "" || params == "1" || strings.HasPrefix(params, "1;") {
			return Event{IsKey: true, Key: KeyF3}, consumed, false
		}
	case 'S':
		if params == "" || params == "1" || strings.HasPrefix(params, "1;") {
			return Event{IsKey: true, Key: KeyF4}, consumed, false
		}
	case 'u':
		// Kitty / CSI-u protocol: 13;5u = Ctrl+Enter, 13;3u = Alt+Enter
		if params == "13;5" {
			return Event{IsKey: true, Key: KeyCtrlEnter}, consumed, false
		}
		if params == "13;3" {
			return Event{IsKey: true, Key: KeyAltEnter}, consumed, false
		}
	case '~':
		// xterm modifyOtherKeys: 27;5;13~ = Ctrl+Enter
		if params == "27;5;13" {
			return Event{IsKey: true, Key: KeyCtrlEnter}, consumed, false
		}
		if params == "27;3;13" {
			return Event{IsKey: true, Key: KeyAltEnter}, consumed, false
		}
		code := params
		if idx := strings.IndexByte(params, ';'); idx >= 0 {
			code = params[:idx]
		}
		switch code {
		case "1", "7":
			return Event{IsKey: true, Key: KeyHome}, consumed, false
		case "3":
			return Event{IsKey: true, Key: KeyDelete}, consumed, false
		case "4", "8":
			return Event{IsKey: true, Key: KeyEnd}, consumed, false
		case "5":
			return Event{IsKey: true, Key: KeyPgUp}, consumed, false
		case "6":
			return Event{IsKey: true, Key: KeyPgDn}, consumed, false
		case "11":
			return Event{IsKey: true, Key: KeyF1}, consumed, false
		case "12":
			return Event{IsKey: true, Key: KeyF2}, consumed, false
		case "13":
			return Event{IsKey: true, Key: KeyF3}, consumed, false
		case "14":
			return Event{IsKey: true, Key: KeyF4}, consumed, false
		case "15":
			return Event{IsKey: true, Key: KeyF5}, consumed, false
		case "17":
			return Event{IsKey: true, Key: KeyF6}, consumed, false
		case "18":
			return Event{IsKey: true, Key: KeyF7}, consumed, false
		case "19":
			return Event{IsKey: true, Key: KeyF8}, consumed, false
		case "20":
			return Event{IsKey: true, Key: KeyF9}, consumed, false
		case "21":
			return Event{IsKey: true, Key: KeyF10}, consumed, false
		case "23":
			return Event{IsKey: true, Key: KeyF11}, consumed, false
		case "24":
			return Event{IsKey: true, Key: KeyF12}, consumed, false
		}
	}
	return Event{}, consumed, false
}
