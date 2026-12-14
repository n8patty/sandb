package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"
)

var ErrInterrupted = errors.New("interrupted")

// Completer returns (tokenStartRuneIdx, matchingCandidates) for the text before cursor.
type Completer func(line string, cursor int) (int, []string)

type keyCode int

const (
	keyRune keyCode = iota
	keyEnter
	keyBackspace
	keyDelete
	keyTab
	keyUp
	keyDown
	keyLeft
	keyRight
	keyHome
	keyEnd
	keyWordLeft
	keyWordRight
	keyCtrlC
	keyCtrlD
	keyCtrlK
	keyCtrlL
	keyCtrlR
	keyCtrlU
	keyCtrlW
	keyEsc
	keyUnknown
)

type keyEvent struct {
	code keyCode
	r    rune
}

// LineEditor is a zero-dependency interactive terminal line editor with arrow keys,
// word navigation, kill/yank shortcuts, persistent history, Ctrl-R reverse search,
// and schema-aware Tab autocompletion.
type LineEditor struct {
	in          *bufio.Reader
	out         io.Writer
	inFile      *os.File
	outFile     *os.File
	interactive bool
	color       bool

	history    []string
	maxHistory int
	histFile   string
	completer  Completer

	// Optional hook for tests to control terminal width.
	widthFn func() int
}

// NewLineEditor constructs a LineEditor attached to os.Stdin and os.Stdout.
func NewLineEditor(completer Completer) *LineEditor {
	ttyIn := isTTY(os.Stdin)
	ttyOut := isTTY(os.Stdout)
	useColor := ttyOut && os.Getenv("NO_COLOR") == "" && os.Getenv("TERM") != "dumb"

	var histFile string
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		histFile = filepath.Join(home, ".sandb_history")
	}

	ed := &LineEditor{
		in:          bufio.NewReaderSize(os.Stdin, 4096),
		out:         os.Stdout,
		inFile:      os.Stdin,
		outFile:     os.Stdout,
		interactive: ttyIn && ttyOut,
		color:       useColor,
		maxHistory:  1000,
		histFile:    histFile,
		completer:   completer,
		widthFn:     func() int { return getTermWidth(os.Stdout) },
	}
	if ed.interactive && histFile != "" {
		ed.LoadHistory(histFile)
	}
	return ed
}

// newTestLineEditor builds a LineEditor wired to arbitrary io.Reader/io.Writer for unit testing.
func newTestLineEditor(r io.Reader, w io.Writer, completer Completer) *LineEditor {
	return &LineEditor{
		in:          bufio.NewReader(r),
		out:         w,
		interactive: true,
		color:       false,
		maxHistory:  1000,
		completer:   completer,
		widthFn:     func() int { return 80 },
	}
}

func (e *LineEditor) IsInteractive() bool { return e.interactive }
func (e *LineEditor) UseColor() bool      { return e.color }
func (e *LineEditor) History() []string   { return e.history }

func (e *LineEditor) AddHistory(entry string) {
	entry = strings.TrimSpace(entry)
	if entry == "" {
		return
	}
	// Flatten embedded newlines to single spaces so Up-arrow recalls full multi-line SQL cleanly.
	entry = strings.Join(strings.Fields(entry), " ")
	if len(e.history) > 0 && e.history[len(e.history)-1] == entry {
		return
	}
	e.history = append(e.history, entry)
	if len(e.history) > e.maxHistory {
		e.history = e.history[len(e.history)-e.maxHistory:]
	}
}

func (e *LineEditor) LoadHistory(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 16*1024), 1024*1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line != "" {
			e.AddHistory(line)
		}
	}
}

func (e *LineEditor) SaveHistory() {
	if e.histFile == "" || len(e.history) == 0 {
		return
	}
	f, err := os.OpenFile(e.histFile, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0600)
	if err != nil {
		return
	}
	defer f.Close()
	bw := bufio.NewWriter(f)
	for _, h := range e.history {
		_, _ = bw.WriteString(h)
		_ = bw.WriteByte('\n')
	}
	_ = bw.Flush()
}

// ReadLine reads one line of input using full interactive editing when attached to a TTY,
// or falls back to line-buffered scanning for piped/non-TTY input.
func (e *LineEditor) ReadLine(prompt, styledPrompt string) (string, error) {
	if !e.interactive {
		line, err := e.in.ReadString('\n')
		if err != nil {
			if errors.Is(err, io.EOF) && len(line) > 0 {
				return strings.TrimRight(line, "\r\n"), nil
			}
			return "", err
		}
		return strings.TrimRight(line, "\r\n"), nil
	}

	var rawState *termState
	if e.inFile != nil {
		var err error
		rawState, err = enableRawMode(e.inFile)
		if err != nil {
			// Fallback to plain line reading if raw mode unavailable.
			_, _ = io.WriteString(e.out, prompt)
			line, rerr := e.in.ReadString('\n')
			if rerr != nil {
				if errors.Is(rerr, io.EOF) && len(line) > 0 {
					return strings.TrimRight(line, "\r\n"), nil
				}
				return "", rerr
			}
			return strings.TrimRight(line, "\r\n"), nil
		}
		defer restoreTermMode(e.inFile, rawState)
	}

	return e.readLineRaw(prompt, styledPrompt)
}

func (e *LineEditor) readLineRaw(plainPrompt, styledPrompt string) (string, error) {
	if !e.color || styledPrompt == "" {
		styledPrompt = plainPrompt
	}
	promptWidth := utf8.RuneCountInString(plainPrompt)

	var buf []rune
	cursor := 0
	histIdx := len(e.history) // len(history) means currently editing fresh draft
	var draft []rune
	prevCurRow := 0
	lastWasTab := false

	redraw := func() {
		w := 80
		if e.widthFn != nil {
			w = e.widthFn()
		}
		if w < 20 {
			w = 20
		}
		var out strings.Builder
		if prevCurRow > 0 {
			fmt.Fprintf(&out, "\x1b[%dA", prevCurRow)
		}
		out.WriteString("\r\x1b[J")
		out.WriteString(styledPrompt)
		out.WriteString(string(buf))

		totalCols := promptWidth + len(buf)
		curAbs := promptWidth + cursor

		// If text lands exactly on the right margin, force wrap so cursor math matches terminal state.
		if totalCols > 0 && totalCols%w == 0 {
			out.WriteString(" \r")
		}
		endRow := totalCols / w
		curRow := curAbs / w
		curCol := curAbs % w
		if endRow > curRow {
			fmt.Fprintf(&out, "\x1b[%dA", endRow-curRow)
		}
		out.WriteByte('\r')
		if curCol > 0 {
			fmt.Fprintf(&out, "\x1b[%dC", curCol)
		}
		_, _ = io.WriteString(e.out, out.String())
		prevCurRow = curRow
	}

	redraw()

	for {
		ev, err := e.readKey()
		if err != nil {
			return "", err
		}
		if ev.code != keyTab {
			lastWasTab = false
		}

		switch ev.code {
		case keyEnter:
			// Move cursor to end of wrapped input before emitting newline.
			cursor = len(buf)
			redraw()
			_, _ = io.WriteString(e.out, "\r\n")
			return string(buf), nil

		case keyCtrlC:
			cursor = len(buf)
			redraw()
			_, _ = io.WriteString(e.out, "^C\r\n")
			return "", ErrInterrupted

		case keyCtrlD:
			if len(buf) == 0 {
				_, _ = io.WriteString(e.out, "\r\n")
				return "", io.EOF
			}
			if cursor < len(buf) {
				buf = append(buf[:cursor], buf[cursor+1:]...)
				redraw()
			}

		case keyBackspace:
			if cursor > 0 {
				buf = append(buf[:cursor-1], buf[cursor:]...)
				cursor--
				redraw()
			}

		case keyDelete:
			if cursor < len(buf) {
				buf = append(buf[:cursor], buf[cursor+1:]...)
				redraw()
			}

		case keyLeft:
			if cursor > 0 {
				cursor--
				redraw()
			}

		case keyRight:
			if cursor < len(buf) {
				cursor++
				redraw()
			}

		case keyHome:
			if cursor != 0 {
				cursor = 0
				redraw()
			}

		case keyEnd:
			if cursor != len(buf) {
				cursor = len(buf)
				redraw()
			}

		case keyWordLeft:
			for cursor > 0 && !isWordRune(buf[cursor-1]) {
				cursor--
			}
			for cursor > 0 && isWordRune(buf[cursor-1]) {
				cursor--
			}
			redraw()

		case keyWordRight:
			for cursor < len(buf) && isWordRune(buf[cursor]) {
				cursor++
			}
			for cursor < len(buf) && !isWordRune(buf[cursor]) {
				cursor++
			}
			redraw()

		case keyCtrlK:
			if cursor < len(buf) {
				buf = buf[:cursor]
				redraw()
			}

		case keyCtrlU:
			if cursor > 0 {
				buf = buf[cursor:]
				cursor = 0
				redraw()
			}

		case keyCtrlW:
			if cursor > 0 {
				orig := cursor
				for cursor > 0 && unicode.IsSpace(buf[cursor-1]) {
					cursor--
				}
				for cursor > 0 && !unicode.IsSpace(buf[cursor-1]) {
					cursor--
				}
				buf = append(buf[:cursor], buf[orig:]...)
				redraw()
			}

		case keyCtrlL:
			_, _ = io.WriteString(e.out, "\x1b[2J\x1b[H")
			prevCurRow = 0
			redraw()

		case keyUp:
			if histIdx > 0 {
				if histIdx == len(e.history) {
					draft = append([]rune(nil), buf...)
				}
				histIdx--
				buf = []rune(e.history[histIdx])
				cursor = len(buf)
				redraw()
			}

		case keyDown:
			if histIdx < len(e.history) {
				histIdx++
				if histIdx == len(e.history) {
					buf = append([]rune(nil), draft...)
				} else {
					buf = []rune(e.history[histIdx])
				}
				cursor = len(buf)
				redraw()
			}

		case keyCtrlR:
			accepted, submit, matched := e.reverseSearch(buf, &prevCurRow)
			if accepted {
				buf = []rune(matched)
				cursor = len(buf)
				histIdx = len(e.history)
				redraw()
				if submit {
					_, _ = io.WriteString(e.out, "\r\n")
					return string(buf), nil
				}
			} else {
				redraw()
			}

		case keyTab:
			if e.completer != nil {
				startIdx, cands := e.completer(string(buf), cursor)
				if len(cands) == 1 {
					comp := []rune(cands[0])
					// Append trailing space when completing at end of line unless ending in '.'
					if cursor == len(buf) && len(comp) > 0 && comp[len(comp)-1] != '.' {
						comp = append(comp, ' ')
					}
					newBuf := make([]rune, 0, len(buf)-cursor+startIdx+len(comp))
					newBuf = append(newBuf, buf[:startIdx]...)
					newBuf = append(newBuf, comp...)
					newBuf = append(newBuf, buf[cursor:]...)
					buf = newBuf
					cursor = startIdx + len(comp)
					redraw()
				} else if len(cands) > 1 {
					lcp := longestCommonPrefix(cands)
					typed := string(buf[startIdx:cursor])
					if len(lcp) > len(typed) {
						comp := []rune(lcp)
						newBuf := make([]rune, 0, len(buf)-cursor+startIdx+len(comp))
						newBuf = append(newBuf, buf[:startIdx]...)
						newBuf = append(newBuf, comp...)
						newBuf = append(newBuf, buf[cursor:]...)
						buf = newBuf
						cursor = startIdx + len(comp)
						redraw()
					} else if lastWasTab {
						// Second Tab: display candidate grid above fresh prompt!
						e.printCandidates(cands)
						prevCurRow = 0
						redraw()
					}
					lastWasTab = true
				}
			}

		case keyRune:
			if ev.r >= 32 {
				buf = append(buf, 0)
				copy(buf[cursor+1:], buf[cursor:])
				buf[cursor] = ev.r
				cursor++
				redraw()
			}
		}
	}
}

// reverseSearch implements interactive Ctrl-R reverse incremental history search.
func (e *LineEditor) reverseSearch(origBuf []rune, prevCurRow *int) (accepted, submit bool, matched string) {
	var query []rune
	searchFrom := len(e.history) - 1
	curMatch := ""
	curMatchIdx := -1

	findMatch := func(start int) (string, int) {
		if len(query) == 0 {
			if start >= 0 && start < len(e.history) {
				return e.history[start], start
			}
			return "", -1
		}
		qLower := strings.ToLower(string(query))
		for i := start; i >= 0; i-- {
			if strings.Contains(strings.ToLower(e.history[i]), qLower) {
				return e.history[i], i
			}
		}
		return "", -1
	}

	render := func() {
		var out strings.Builder
		if *prevCurRow > 0 {
			fmt.Fprintf(&out, "\x1b[%dA", *prevCurRow)
			*prevCurRow = 0
		}
		out.WriteString("\r\x1b[J")
		if curMatchIdx >= 0 || len(query) == 0 {
			fmt.Fprintf(&out, "(reverse-i-search)'%s': %s", string(query), curMatch)
		} else {
			fmt.Fprintf(&out, "(failed reverse-i-search)'%s': ", string(query))
		}
		_, _ = io.WriteString(e.out, out.String())
	}

	curMatch, curMatchIdx = findMatch(searchFrom)
	render()

	for {
		ev, err := e.readKey()
		if err != nil {
			return false, false, string(origBuf)
		}
		switch ev.code {
		case keyEnter:
			if curMatchIdx >= 0 {
				return true, true, curMatch
			}
			return false, false, string(origBuf)
		case keyCtrlC, keyEsc:
			if ev.code == keyEsc && curMatchIdx >= 0 {
				return true, false, curMatch
			}
			return false, false, string(origBuf)
		case keyLeft, keyRight, keyTab, keyHome, keyEnd:
			if curMatchIdx >= 0 {
				return true, false, curMatch
			}
			return false, false, string(origBuf)
		case keyCtrlR:
			// Cycle to next older match
			if curMatchIdx > 0 {
				if next, idx := findMatch(curMatchIdx - 1); idx >= 0 {
					curMatch, curMatchIdx = next, idx
				}
			}
			render()
		case keyBackspace:
			if len(query) > 0 {
				query = query[:len(query)-1]
				curMatch, curMatchIdx = findMatch(len(e.history) - 1)
			}
			render()
		case keyRune:
			if ev.r >= 32 {
				query = append(query, ev.r)
				curMatch, curMatchIdx = findMatch(len(e.history) - 1)
				render()
			}
		}
	}
}

func (e *LineEditor) printCandidates(cands []string) {
	w := 80
	if e.widthFn != nil {
		w = e.widthFn()
	}
	maxLen := 0
	for _, c := range cands {
		if len(c) > maxLen {
			maxLen = len(c)
		}
	}
	colW := maxLen + 2
	if colW < 4 {
		colW = 4
	}
	perRow := w / colW
	if perRow < 1 {
		perRow = 1
	}

	_, _ = io.WriteString(e.out, "\r\n")
	for i, c := range cands {
		_, _ = fmt.Fprintf(e.out, "%-*s", colW, c)
		if (i+1)%perRow == 0 || i == len(cands)-1 {
			_, _ = io.WriteString(e.out, "\r\n")
		}
	}
}

func (e *LineEditor) readKey() (keyEvent, error) {
	b, err := e.in.ReadByte()
	if err != nil {
		return keyEvent{}, err
	}

	switch b {
	case '\r', '\n':
		return keyEvent{code: keyEnter}, nil
	case 0x01:
		return keyEvent{code: keyHome}, nil
	case 0x02:
		return keyEvent{code: keyLeft}, nil
	case 0x03:
		return keyEvent{code: keyCtrlC}, nil
	case 0x04:
		return keyEvent{code: keyCtrlD}, nil
	case 0x05:
		return keyEvent{code: keyEnd}, nil
	case 0x06:
		return keyEvent{code: keyRight}, nil
	case 0x08, 0x7f:
		return keyEvent{code: keyBackspace}, nil
	case 0x09:
		return keyEvent{code: keyTab}, nil
	case 0x0b:
		return keyEvent{code: keyCtrlK}, nil
	case 0x0c:
		return keyEvent{code: keyCtrlL}, nil
	case 0x0e:
		return keyEvent{code: keyDown}, nil
	case 0x10:
		return keyEvent{code: keyUp}, nil
	case 0x12:
		return keyEvent{code: keyCtrlR}, nil
	case 0x15:
		return keyEvent{code: keyCtrlU}, nil
	case 0x17:
		return keyEvent{code: keyCtrlW}, nil
	case 0x1b:
		return e.readEscapeSeq()
	}

	// Decode UTF-8 rune (single-byte ASCII fast path + multi-byte UTF-8)
	if b < 0x80 {
		return keyEvent{code: keyRune, r: rune(b)}, nil
	}
	var utfBuf [4]byte
	utfBuf[0] = b
	n := 1
	for n < 4 && !utf8.FullRune(utfBuf[:n]) {
		nb, err := e.in.ReadByte()
		if err != nil {
			return keyEvent{code: keyUnknown}, nil
		}
		utfBuf[n] = nb
		n++
	}
	r, _ := utf8.DecodeRune(utfBuf[:n])
	return keyEvent{code: keyRune, r: r}, nil
}

func (e *LineEditor) readEscapeSeq() (keyEvent, error) {
	// If no more buffered bytes and in tests/real Esc, check next byte.
	b1, err := e.in.ReadByte()
	if err != nil {
		return keyEvent{code: keyEsc}, nil
	}
	switch b1 {
	case '[':
		b2, err := e.in.ReadByte()
		if err != nil {
			return keyEvent{code: keyUnknown}, nil
		}
		switch b2 {
		case 'A':
			return keyEvent{code: keyUp}, nil
		case 'B':
			return keyEvent{code: keyDown}, nil
		case 'C':
			return keyEvent{code: keyRight}, nil
		case 'D':
			return keyEvent{code: keyLeft}, nil
		case 'H':
			return keyEvent{code: keyHome}, nil
		case 'F':
			return keyEvent{code: keyEnd}, nil
		default:
			// Extended CSI sequences like \x1b[3~, \x1b[1;5C, \x1b[1~, \x1b[200~
			seq := []byte{b2}
			for len(seq) < 12 {
				last := seq[len(seq)-1]
				if (last >= 'A' && last <= 'Z') || (last >= 'a' && last <= 'z') || last == '~' {
					break
				}
				nb, err := e.in.ReadByte()
				if err != nil {
					break
				}
				seq = append(seq, nb)
			}
			switch string(seq) {
			case "3~":
				return keyEvent{code: keyDelete}, nil
			case "1~", "7~":
				return keyEvent{code: keyHome}, nil
			case "4~", "8~":
				return keyEvent{code: keyEnd}, nil
			case "1;5C", "5C", "1;3C":
				return keyEvent{code: keyWordRight}, nil
			case "1;5D", "5D", "1;3D":
				return keyEvent{code: keyWordLeft}, nil
			default:
				return keyEvent{code: keyUnknown}, nil
			}
		}
	case 'O':
		b2, err := e.in.ReadByte()
		if err != nil {
			return keyEvent{code: keyUnknown}, nil
		}
		switch b2 {
		case 'A':
			return keyEvent{code: keyUp}, nil
		case 'B':
			return keyEvent{code: keyDown}, nil
		case 'C':
			return keyEvent{code: keyRight}, nil
		case 'D':
			return keyEvent{code: keyLeft}, nil
		case 'H':
			return keyEvent{code: keyHome}, nil
		case 'F':
			return keyEvent{code: keyEnd}, nil
		}
	case 'b', 'B':
		return keyEvent{code: keyWordLeft}, nil
	case 'f', 'F':
		return keyEvent{code: keyWordRight}, nil
	case 0x7f, 0x08:
		return keyEvent{code: keyCtrlW}, nil
	case 0x1b:
		return keyEvent{code: keyEsc}, nil
	}
	return keyEvent{code: keyUnknown}, nil
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

func longestCommonPrefix(items []string) string {
	if len(items) == 0 {
		return ""
	}
	prefix := items[0]
	for _, s := range items[1:] {
		i := 0
		for i < len(prefix) && i < len(s) && strings.EqualFold(prefix[i:i+1], s[i:i+1]) {
			i++
		}
		prefix = prefix[:i]
		if prefix == "" {
			break
		}
	}
	return prefix
}
