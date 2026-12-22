package tui

import (
	"strconv"
	"strings"
	"unicode"
)

type editorPos struct {
	row int
	col int
}

func posLess(a, b editorPos) bool {
	if a.row != b.row {
		return a.row < b.row
	}
	return a.col < b.col
}

// Mode returns the current Vim editing mode.
func (e *SQLEditor) Mode() VimMode {
	return e.mode
}

// ModeLabel returns a short display badge for the active Vim mode.
func (e *SQLEditor) ModeLabel() string {
	if e.cmdActive {
		return "COMMAND"
	}
	switch e.mode {
	case ModeInsert:
		return "INSERT"
	case ModeVisual:
		return "VISUAL"
	case ModeVisualLine:
		return "V-LINE"
	default:
		return "NORMAL"
	}
}

// PendingDisplay returns the currently buffered count/operator sequence (e.g. "2d", "ci", "g").
func (e *SQLEditor) PendingDisplay() string {
	var sb strings.Builder
	sb.WriteString(e.countBuf)
	if e.pendingOp != 0 {
		sb.WriteRune(e.pendingOp)
	}
	sb.WriteString(e.opCountBuf)
	if e.pendingSub != 0 {
		sb.WriteRune(e.pendingSub)
	}
	return sb.String()
}

// HasPendingOrModalState reports whether Esc/Ctrl-C should stay inside the editor
// (cancelling Insert/Visual/Search/Pending/Autocomplete) rather than leaving or quitting.
func (e *SQLEditor) HasPendingOrModalState() bool {
	return e.mode != ModeNormal || e.compOpen || e.searchActive || e.cmdActive || e.confirm != nil ||
		e.countBuf != "" || e.opCountBuf != "" || e.pendingOp != 0 || e.pendingSub != 0
}

// IsSearching reports whether the editor's in-buffer / or ? search prompt is active.
func (e *SQLEditor) IsSearching() bool {
	return e.searchActive
}

// SearchPrompt returns the active search prompt text (e.g. "/where").
func (e *SQLEditor) SearchPrompt() string {
	if !e.searchActive {
		return ""
	}
	if e.searchBack {
		return "?" + e.searchInput
	}
	return "/" + e.searchInput
}

func (e *SQLEditor) clearPending() {
	e.countBuf = ""
	e.opCountBuf = ""
	e.pendingOp = 0
	e.pendingSub = 0
}

func (e *SQLEditor) clampNormalCol() {
	if e.row < 0 {
		e.row = 0
	}
	if e.row >= len(e.lines) {
		e.row = len(e.lines) - 1
	}
	n := len(e.lines[e.row])
	if n == 0 {
		e.col = 0
	} else if e.col >= n {
		e.col = n - 1
	}
	if e.col < 0 {
		e.col = 0
	}
}

func parseClampedCount(s string) int {
	if s == "" {
		return 0
	}
	v, err := strconv.Atoi(s)
	if err != nil || v > 10000 {
		return 10000
	}
	if v < 0 {
		return 1
	}
	return v
}

func (e *SQLEditor) effectiveCount() (int, bool) {
	c1 := parseClampedCount(e.countBuf)
	c2 := parseClampedCount(e.opCountBuf)
	if c1 == 0 && c2 == 0 {
		return 1, false
	}
	if c1 == 0 {
		c1 = 1
	}
	if c2 == 0 {
		c2 = 1
	}
	// Avoid int overflow when multiplying c1 * c2 (both <= 10000)
	if c1 > 10000/c2 {
		return 10000, true
	}
	total := c1 * c2
	if total < 1 {
		total = 1
	}
	if total > 10000 {
		total = 10000
	}
	return total, true
}

func (e *SQLEditor) enterInsertMode(undoAlreadyPushed bool) {
	if !undoAlreadyPushed {
		e.pushUndo()
	}
	e.mode = ModeInsert
	e.inInsertGrp = true
	e.clearPending()
	e.compOpen = false
	if e.col > len(e.lines[e.row]) {
		e.col = len(e.lines[e.row])
	}
}

func (e *SQLEditor) exitInsertMode() {
	e.compOpen = false
	e.inInsertGrp = false
	e.mode = ModeNormal
	// Drop no-op undo snapshot if Insert session changed nothing
	if len(e.undo) > 0 && e.undo[len(e.undo)-1].text == e.Text() {
		e.undo = e.undo[:len(e.undo)-1]
	}
	if e.col > 0 {
		e.col--
	}
	e.clampNormalCol()
}

// HandleKey processes a single keyboard event using Vim modal keybindings.
func (e *SQLEditor) HandleKey(ev Event, tables []TableMeta) {
	e.msg = ""
	switch {
	case e.confirm != nil:
		e.handleConfirmKey(ev)
		return
	case e.cmdActive:
		e.handleCommandKey(ev)
		return
	case e.searchActive:
		e.handleSearchKey(ev)
		return
	}

	switch e.mode {
	case ModeInsert:
		e.handleInsertKey(ev, tables)
	case ModeVisual, ModeVisualLine:
		e.handleVisualKey(ev)
	default:
		e.handleNormalKey(ev, tables)
	}
}

// --- In-buffer Search (/ and ?) ---

func (e *SQLEditor) handleSearchKey(ev Event) {
	switch ev.Key {
	case KeyEsc, KeyCtrlC:
		e.searchActive = false
		e.searchInput = ""
	case KeyEnter:
		e.searchActive = false
		if e.searchInput != "" {
			e.searchPattern = e.searchInput
			e.lastPatIsSub = false
			e.jumpSearch(e.searchBack, true)
		}
		e.searchInput = ""
	case KeyBackspace:
		if len(e.searchInput) == 0 {
			e.searchActive = false
			return
		}
		r := []rune(e.searchInput)
		e.searchInput = string(r[:len(r)-1])
	case KeyRune:
		e.searchInput += string(ev.Rune)
	}
}

func lowerRunes(in []rune) []rune {
	out := make([]rune, len(in))
	for i, r := range in {
		out[i] = unicode.ToLower(r)
	}
	return out
}

func indexRunes(haystack, needle []rune) int {
	nLen := len(needle)
	if nLen == 0 {
		return 0
	}
	if nLen > len(haystack) {
		return -1
	}
	first := needle[0]
	limit := len(haystack) - nLen
	for i := 0; i <= limit; i++ {
		if haystack[i] != first {
			continue
		}
		match := true
		for j := 1; j < nLen; j++ {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func lastIndexRunes(haystack, needle []rune) int {
	nLen := len(needle)
	if nLen == 0 {
		return len(haystack)
	}
	if nLen > len(haystack) {
		return -1
	}
	first := needle[0]
	for i := len(haystack) - nLen; i >= 0; i-- {
		if haystack[i] != first {
			continue
		}
		match := true
		for j := 1; j < nLen; j++ {
			if haystack[i+j] != needle[j] {
				match = false
				break
			}
		}
		if match {
			return i
		}
	}
	return -1
}

func (e *SQLEditor) jumpSearch(backward, includeCurrent bool) bool {
	if e.searchPattern == "" {
		return false
	}
	needle := lowerRunes([]rune(e.searchPattern))
	nLines := len(e.lines)

	if !backward {
		for offset := 0; offset <= nLines; offset++ {
			r := (e.row + offset) % nLines
			lower := lowerRunes(e.lines[r])
			startCol := 0
			if offset == 0 {
				startCol = e.col + 1
				if includeCurrent {
					startCol = e.col
				}
				if startCol < 0 {
					startCol = 0
				}
				if startCol > len(lower) {
					continue
				}
			}
			if idx := indexRunes(lower[startCol:], needle); idx >= 0 {
				e.row = r
				e.col = startCol + idx
				e.clampNormalCol()
				return true
			}
		}
		return false
	}

	// Backward search
	for offset := 0; offset <= nLines; offset++ {
		r := (e.row - offset + nLines) % nLines
		lower := lowerRunes(e.lines[r])
		limCol := len(lower)
		if offset == 0 {
			limCol = e.col
			if includeCurrent && e.col < len(lower) {
				limCol = e.col + 1
			}
			if limCol <= 0 {
				continue
			}
			if limCol > len(lower) {
				limCol = len(lower)
			}
		}
		if idx := lastIndexRunes(lower[:limCol], needle); idx >= 0 {
			e.row = r
			e.col = idx
			e.clampNormalCol()
			return true
		}
	}
	return false
}

// --- Insert Mode ---

func (e *SQLEditor) handleInsertKey(ev Event, tables []TableMeta) {
	if e.recordingDot && !e.replayingDot {
		e.curEditSeq = append(e.curEditSeq, ev)
	}

	// Autocomplete popup navigation in Insert mode
	if e.compOpen {
		switch ev.Key {
		case KeyEsc, KeyCtrlC:
			e.compOpen = false
			return
		case KeyUp, KeyCtrlP:
			if e.compSel > 0 {
				e.compSel--
			} else {
				e.compSel = len(e.compItems) - 1
			}
			return
		case KeyDown, KeyCtrlN:
			e.compSel = (e.compSel + 1) % len(e.compItems)
			return
		case KeyEnter, KeyTab:
			e.AcceptCompletion()
			return
		default:
			e.compOpen = false
		}
	}

	switch ev.Key {
	case KeyEsc, KeyCtrlC:
		e.exitInsertMode()
		if e.recordingDot && !e.replayingDot {
			e.lastEditSeq = append([]Event(nil), e.curEditSeq...)
			e.curEditSeq = nil
			e.recordingDot = false
		}
	case KeyTab, KeyCtrlSpace, KeyCtrlN, KeyCtrlP:
		e.TriggerCompletion(tables)
	case KeyEnter:
		e.InsertNewline()
	case KeyBackspace:
		e.Backspace()
	case KeyDelete:
		e.Delete()
	case KeyLeft:
		e.MoveLeft()
	case KeyRight:
		e.MoveRight()
	case KeyCtrlLeft:
		e.MoveWordLeft()
	case KeyCtrlRight:
		e.MoveWordRight()
	case KeyUp:
		e.MoveUp()
	case KeyDown:
		e.MoveDown()
	case KeyHome:
		e.MoveHome()
	case KeyEnd:
		e.MoveEnd()
	case KeyCtrlW:
		e.DeleteWordLeft()
	case KeyCtrlU:
		e.DeleteToStart()
	case KeyRune:
		e.InsertRune(ev.Rune)
	}
}

// --- Normal Mode ---

func (e *SQLEditor) commitDotFromSeq(seq []Event) {
	if !e.replayingDot && len(seq) > 0 {
		e.lastEditSeq = append([]Event(nil), seq...)
	}
}

func (e *SQLEditor) startInsertDot(seq []Event) {
	if !e.replayingDot {
		e.curEditSeq = append([]Event(nil), seq...)
		e.recordingDot = true
	}
}

func (e *SQLEditor) handleNormalKey(ev Event, tables []TableMeta) {
	e.clampNormalCol()

	// Esc / Ctrl-C cancels pending counts/operators
	if ev.Key == KeyEsc || ev.Key == KeyCtrlC {
		e.clearPending()
		e.curEditSeq = nil
		e.compOpen = false
		return
	}

	// Accumulate current normal command for dot-repeat
	if !e.replayingDot {
		e.curEditSeq = append(e.curEditSeq, ev)
	}
	resetSeq := func() {
		if !e.replayingDot && !e.recordingDot {
			e.curEditSeq = nil
		}
	}
	finishMutating := func() {
		if !e.replayingDot {
			e.commitDotFromSeq(e.curEditSeq)
			e.curEditSeq = nil
		}
	}
	finishInsertEnter := func() {
		if !e.replayingDot {
			e.startInsertDot(e.curEditSeq)
		}
	}

	// Handle sub-key continuations first: r<ch>, f/F/t/T<ch>, g<ch>, i/a<obj>
	if e.pendingSub != 0 {
		sub := e.pendingSub
		e.pendingSub = 0
		count, hasCount := e.effectiveCount()

		switch sub {
		case 'r':
			if ev.Key == KeyRune {
				e.clearPending()
				e.replaceChars(ev.Rune, count)
				finishMutating()
			} else {
				e.clearPending()
				resetSeq()
			}
			return

		case 'f', 'F', 't', 'T':
			if ev.Key != KeyRune {
				e.clearPending()
				resetSeq()
				return
			}
			ch := ev.Rune
			e.lastFindKind = sub
			e.lastFindChar = ch
			dest, ok := e.findCharMotion(sub, ch, count)
			op := e.pendingOp
			e.clearPending()
			if ok {
				if op != 0 {
					fwd := sub == 'f' || sub == 't'
					if e.applyOperatorMotion(op, dest, fwd, false) {
						if op == 'c' {
							finishInsertEnter()
						} else if op != 'y' {
							finishMutating()
						} else {
							resetSeq()
						}
					} else {
						resetSeq()
					}
				} else {
					e.row, e.col = dest.row, dest.col
					e.clampNormalCol()
					resetSeq()
				}
			} else {
				resetSeq()
			}
			return

		case 'g':
			if ev.Key != KeyRune {
				e.clearPending()
				resetSeq()
				return
			}
			op := e.pendingOp
			e.clearPending()
			switch ev.Rune {
			case 'g':
				targetRow := 0
				if hasCount {
					targetRow = minInt(maxInt(count-1, 0), len(e.lines)-1)
				}
				dest := editorPos{row: targetRow, col: firstNonSpace(e.lines[targetRow])}
				if op != 0 {
					if e.applyOperatorMotion(op, dest, true, true) {
						if op == 'c' {
							finishInsertEnter()
						} else if op != 'y' {
							finishMutating()
						} else {
							resetSeq()
						}
					} else {
						resetSeq()
					}
				} else {
					e.row, e.col = dest.row, dest.col
					e.clampNormalCol()
					resetSeq()
				}
			case 'e':
				dest := e.motionWordEndBack(count, false)
				if op != 0 {
					if e.applyOperatorMotion(op, dest, true, false) {
						if op == 'c' {
							finishInsertEnter()
						} else if op != 'y' {
							finishMutating()
						} else {
							resetSeq()
						}
					} else {
						resetSeq()
					}
				} else {
					e.row, e.col = dest.row, dest.col
					e.clampNormalCol()
					resetSeq()
				}
			default:
				resetSeq()
			}
			return

		case 'i', 'a':
			if ev.Key != KeyRune || e.pendingOp == 0 {
				e.clearPending()
				resetSeq()
				return
			}
			op := e.pendingOp
			e.clearPending()
			s, endExcl, ok := e.findTextObject(sub == 'a', ev.Rune)
			if ok {
				if e.applyOperatorRange(op, s, endExcl, false) {
					if op == 'c' {
						finishInsertEnter()
					} else if op != 'y' {
						finishMutating()
					} else {
						resetSeq()
					}
				} else {
					resetSeq()
				}
			} else {
				resetSeq()
			}
			return
		}
	}

	// Non-rune special keys in Normal mode
	switch ev.Key {
	case KeyLeft:
		count, _ := e.effectiveCount()
		e.clearPending()
		e.col = maxInt(0, e.col-count)
		resetSeq()
		return
	case KeyRight:
		count, _ := e.effectiveCount()
		e.clearPending()
		e.col += count
		e.clampNormalCol()
		resetSeq()
		return
	case KeyUp:
		count, _ := e.effectiveCount()
		e.clearPending()
		e.row = maxInt(0, e.row-count)
		e.clampNormalCol()
		resetSeq()
		return
	case KeyDown:
		count, _ := e.effectiveCount()
		e.clearPending()
		e.row = minInt(len(e.lines)-1, e.row+count)
		e.clampNormalCol()
		resetSeq()
		return
	case KeyHome:
		e.clearPending()
		e.col = 0
		resetSeq()
		return
	case KeyEnd:
		e.clearPending()
		e.col = len(e.lines[e.row])
		e.clampNormalCol()
		resetSeq()
		return
	case KeyPgUp, KeyCtrlU:
		e.clearPending()
		step := maxInt(1, e.lastViewH/2)
		if e.lastViewH == 0 {
			step = 5
		}
		e.row = maxInt(0, e.row-step)
		e.clampNormalCol()
		resetSeq()
		return
	case KeyPgDn, KeyCtrlD:
		e.clearPending()
		step := maxInt(1, e.lastViewH/2)
		if e.lastViewH == 0 {
			step = 5
		}
		e.row = minInt(len(e.lines)-1, e.row+step)
		e.clampNormalCol()
		resetSeq()
		return
	case KeyCtrlR:
		count, _ := e.effectiveCount()
		e.clearPending()
		for i := 0; i < count; i++ {
			e.Redo()
		}
		resetSeq()
		return
	case KeyBackspace:
		count, _ := e.effectiveCount()
		e.clearPending()
		for i := 0; i < count; i++ {
			if e.col > 0 {
				e.col--
			} else if e.row > 0 {
				e.row--
				e.col = maxInt(0, len(e.lines[e.row])-1)
			}
		}
		resetSeq()
		return
	case KeyEnter:
		count, _ := e.effectiveCount()
		e.clearPending()
		e.row = minInt(len(e.lines)-1, e.row+count)
		e.col = firstNonSpace(e.lines[e.row])
		e.clampNormalCol()
		resetSeq()
		return
	case KeyDelete:
		count, _ := e.effectiveCount()
		e.clearPending()
		e.deleteCharsForward(count)
		finishMutating()
		return
	}

	if ev.Key != KeyRune {
		e.clearPending()
		resetSeq()
		return
	}

	r := ev.Rune

	// Numeric count prefix accumulation (note: '0' is line-start motion if no count digits yet!)
	if r >= '1' && r <= '9' {
		if e.pendingOp != 0 {
			if len(e.opCountBuf) < 5 {
				e.opCountBuf += string(r)
			}
		} else {
			if len(e.countBuf) < 5 {
				e.countBuf += string(r)
			}
		}
		return
	}
	if r == '0' && ((e.pendingOp == 0 && e.countBuf != "") || (e.pendingOp != 0 && e.opCountBuf != "")) {
		if e.pendingOp != 0 {
			if len(e.opCountBuf) < 5 {
				e.opCountBuf += "0"
			}
		} else {
			if len(e.countBuf) < 5 {
				e.countBuf += "0"
			}
		}
		return
	}

	count, hasCount := e.effectiveCount()

	// If an operator is pending (d, c, y, >, <):
	if e.pendingOp != 0 {
		op := e.pendingOp

		// Linewise doubled operator: dd, cc, yy, >>, <<
		if r == op {
			e.clearPending()
			r1 := e.row
			r2 := minInt(len(e.lines)-1, e.row+count-1)
			e.applyLinewiseOp(op, r1, r2)
			if op == 'c' {
				finishInsertEnter()
			} else if op != 'y' {
				finishMutating()
			} else {
				resetSeq()
			}
			return
		}

		// Text object prefix inside operator: diw, ci', da(, etc.
		if r == 'i' || r == 'a' {
			e.pendingSub = r
			return
		}

		// Two-char motion prefixes inside operator: df, dt, dF, dT, dg
		if r == 'f' || r == 'F' || r == 't' || r == 'T' || r == 'g' {
			e.pendingSub = r
			return
		}

		// Operator + single-key motion
		dest, inclusive, linewise, ok := e.evalMotion(r, count, hasCount, op)
		e.clearPending()
		if ok {
			if e.applyOperatorMotion(op, dest, inclusive, linewise) {
				if op == 'c' {
					finishInsertEnter()
				} else if op != 'y' {
					finishMutating()
				} else {
					resetSeq()
				}
			} else {
				resetSeq()
			}
		} else {
			resetSeq()
		}
		return
	}

	// Standalone Normal mode commands (no pending operator)
	switch r {
	// Operators
	case 'd', 'c', 'y', '>', '<':
		e.pendingOp = r
		return

	// Multi-key prefixes
	case 'g', 'r', 'f', 'F', 't', 'T':
		e.pendingSub = r
		return

	// Insert mode entries
	case 'i':
		e.enterInsertMode(false)
		finishInsertEnter()
		return
	case 'I':
		e.col = firstNonSpace(e.lines[e.row])
		e.enterInsertMode(false)
		finishInsertEnter()
		return
	case 'a':
		if len(e.lines[e.row]) > 0 {
			e.col = minInt(e.col+1, len(e.lines[e.row]))
		}
		e.enterInsertMode(false)
		finishInsertEnter()
		return
	case 'A':
		e.col = len(e.lines[e.row])
		e.enterInsertMode(false)
		finishInsertEnter()
		return
	case 'o':
		e.pushUndo()
		e.openLineBelow()
		e.enterInsertMode(true)
		finishInsertEnter()
		return
	case 'O':
		e.pushUndo()
		e.openLineAbove()
		e.enterInsertMode(true)
		finishInsertEnter()
		return
	case 's':
		e.clearPending()
		e.pushUndo()
		e.deleteCharsForwardNoUndo(count)
		e.enterInsertMode(true)
		finishInsertEnter()
		return
	case 'S':
		e.clearPending()
		r1 := e.row
		r2 := minInt(len(e.lines)-1, e.row+count-1)
		e.applyLinewiseOp('c', r1, r2)
		finishInsertEnter()
		return

	// Direct editing shortcuts
	case 'x':
		e.clearPending()
		e.deleteCharsForward(count)
		finishMutating()
		return
	case 'X':
		e.clearPending()
		e.deleteCharsBackward(count)
		finishMutating()
		return
	case 'D':
		e.clearPending()
		if len(e.lines[e.row]) > 0 {
			end := editorPos{row: e.row, col: len(e.lines[e.row])}
			e.applyOperatorRange('d', editorPos{row: e.row, col: e.col}, end, false)
			finishMutating()
		} else {
			resetSeq()
		}
		return
	case 'C':
		e.clearPending()
		e.pushUndo()
		ln := e.lines[e.row]
		if e.col < len(ln) {
			e.regText = string(ln[e.col:])
			e.regLinewise = false
			e.lines[e.row] = append([]rune(nil), ln[:e.col]...)
		}
		e.enterInsertMode(true)
		finishInsertEnter()
		return
	case 'Y':
		e.clearPending()
		r1 := e.row
		r2 := minInt(len(e.lines)-1, e.row+count-1)
		e.applyLinewiseOp('y', r1, r2)
		resetSeq()
		return
	case '~':
		e.clearPending()
		e.toggleCaseNormal(count)
		finishMutating()
		return
	case 'J':
		e.clearPending()
		joins := count
		if !hasCount {
			joins = 1
		}
		e.joinLines(joins)
		finishMutating()
		return
	case 'p':
		e.clearPending()
		e.putRegister(false, count)
		finishMutating()
		return
	case 'P':
		e.clearPending()
		e.putRegister(true, count)
		finishMutating()
		return

	// Undo & Dot-repeat
	case 'u':
		e.clearPending()
		for i := 0; i < count; i++ {
			e.Undo()
		}
		resetSeq()
		return
	case '.':
		e.clearPending()
		resetSeq()
		if !e.replayingDot && len(e.lastEditSeq) > 0 {
			seq := append([]Event(nil), e.lastEditSeq...)
			e.replayingDot = true
			for i := 0; i < count; i++ {
				for _, sev := range seq {
					e.HandleKey(sev, tables)
				}
			}
			e.replayingDot = false
		}
		return

	// Visual modes
	case 'v':
		e.clearPending()
		e.mode = ModeVisual
		e.visAnchorRow = e.row
		e.visAnchorCol = e.col
		resetSeq()
		return
	case 'V':
		e.clearPending()
		e.mode = ModeVisualLine
		e.visAnchorRow = e.row
		e.visAnchorCol = e.col
		resetSeq()
		return

	// Command line and repeated :s
	case ':':
		prefill := ""
		if hasCount {
			prefill = ".,.+" + strconv.Itoa(minInt(count, len(e.lines)-e.row)-1)
		}
		e.openCommand(prefill)
		resetSeq()
		return
	case '&':
		e.clearPending()
		e.repeatSubstitute()
		resetSeq()
		return

	// In-buffer search
	case '/':
		e.clearPending()
		e.searchActive = true
		e.searchBack = false
		e.searchInput = ""
		resetSeq()
		return
	case '?':
		e.clearPending()
		e.searchActive = true
		e.searchBack = true
		e.searchInput = ""
		resetSeq()
		return
	case 'n':
		e.clearPending()
		for i := 0; i < count; i++ {
			e.jumpSearch(e.searchBack, false)
		}
		resetSeq()
		return
	case 'N':
		e.clearPending()
		for i := 0; i < count; i++ {
			e.jumpSearch(!e.searchBack, false)
		}
		resetSeq()
		return
	case '*', '#':
		e.clearPending()
		if w := e.wordUnderCursor(); w != "" {
			e.searchPattern = w
			e.lastPatIsSub = false
			e.searchBack = (r == '#')
			e.jumpSearch(e.searchBack, false)
		}
		resetSeq()
		return

	default:
		// Standalone motion in Normal mode
		dest, _, _, ok := e.evalMotion(r, count, hasCount, 0)
		e.clearPending()
		if ok {
			e.row, e.col = dest.row, dest.col
			e.clampNormalCol()
		}
		resetSeq()
		return
	}
}

// --- Visual & Visual-Line Mode ---

func (e *SQLEditor) visualBounds() (editorPos, editorPos) {
	aRow := minInt(maxInt(e.visAnchorRow, 0), len(e.lines)-1)
	aCol := minInt(maxInt(e.visAnchorCol, 0), len(e.lines[aRow]))
	bRow := minInt(maxInt(e.row, 0), len(e.lines)-1)
	bCol := minInt(maxInt(e.col, 0), len(e.lines[bRow]))
	a := editorPos{row: aRow, col: aCol}
	b := editorPos{row: bRow, col: bCol}
	if posLess(b, a) {
		a, b = b, a
	}
	return a, b
}

func (e *SQLEditor) cellInVisual(row, col int, s, end editorPos) bool {
	if e.mode == ModeVisualLine {
		return row >= s.row && row <= end.row
	}
	if row < s.row || row > end.row {
		return false
	}
	if row == s.row && col < s.col {
		return false
	}
	if row == end.row && col > end.col {
		return false
	}
	return true
}

func (e *SQLEditor) handleVisualKey(ev Event) {
	e.clampNormalCol()

	if ev.Key == KeyEsc || ev.Key == KeyCtrlC {
		e.mode = ModeNormal
		e.clearPending()
		return
	}

	// Sub-key prefixes in Visual mode (g, f/F/t/T, i/a text objects)
	if e.pendingSub != 0 {
		sub := e.pendingSub
		e.pendingSub = 0
		count, hasCount := e.effectiveCount()
		e.clearPending()
		switch sub {
		case 'f', 'F', 't', 'T':
			if ev.Key == KeyRune {
				e.lastFindKind = sub
				e.lastFindChar = ev.Rune
				if dest, ok := e.findCharMotion(sub, ev.Rune, count); ok {
					e.row, e.col = dest.row, dest.col
					e.clampNormalCol()
				}
			}
		case 'g':
			if ev.Key == KeyRune {
				if ev.Rune == 'g' {
					if hasCount {
						e.row = minInt(maxInt(count-1, 0), len(e.lines)-1)
					} else {
						e.row = 0
					}
					e.col = firstNonSpace(e.lines[e.row])
					e.clampNormalCol()
				} else if ev.Rune == 'e' {
					dest := e.motionWordEndBack(count, false)
					e.row, e.col = dest.row, dest.col
					e.clampNormalCol()
				}
			}
		case 'i', 'a':
			if ev.Key == KeyRune {
				if s, endExcl, ok := e.findTextObject(sub == 'a', ev.Rune); ok && posLess(s, endExcl) {
					e.mode = ModeVisual
					e.visAnchorRow, e.visAnchorCol = s.row, s.col
					// Convert exclusive end to inclusive visual cursor position
					er, ec := endExcl.row, endExcl.col-1
					if ec < 0 && er > s.row {
						er--
						ec = maxInt(0, len(e.lines[er])-1)
					}
					if ec < 0 {
						ec = 0
					}
					e.row, e.col = er, ec
					e.clampNormalCol()
				}
			}
		}
		return
	}

	// Arrows & page keys extend selection
	switch ev.Key {
	case KeyLeft:
		e.col = maxInt(0, e.col-1)
		return
	case KeyRight:
		e.col++
		e.clampNormalCol()
		return
	case KeyUp:
		e.row = maxInt(0, e.row-1)
		e.clampNormalCol()
		return
	case KeyDown:
		e.row = minInt(len(e.lines)-1, e.row+1)
		e.clampNormalCol()
		return
	case KeyHome:
		e.col = 0
		return
	case KeyEnd:
		e.col = len(e.lines[e.row])
		e.clampNormalCol()
		return
	case KeyPgUp, KeyCtrlU:
		step := maxInt(1, e.lastViewH/2)
		e.row = maxInt(0, e.row-step)
		e.clampNormalCol()
		return
	case KeyPgDn, KeyCtrlD:
		step := maxInt(1, e.lastViewH/2)
		e.row = minInt(len(e.lines)-1, e.row+step)
		e.clampNormalCol()
		return
	}

	if ev.Key != KeyRune {
		return
	}
	r := ev.Rune

	// Count prefix in Visual mode
	if (r >= '1' && r <= '9') || (r == '0' && e.countBuf != "") {
		if len(e.countBuf) < 5 {
			e.countBuf += string(r)
		}
		return
	}
	count, hasCount := e.effectiveCount()

	switch r {
	case ':':
		s, end := e.visualBounds()
		e.visFirst, e.visLast, e.visSet = s.row, end.row, true
		e.mode = ModeNormal
		e.openCommand("'<,'>")
		return
	case 'v':
		e.clearPending()
		if e.mode == ModeVisual {
			e.mode = ModeNormal
		} else {
			e.mode = ModeVisual
		}
		return
	case 'V':
		e.clearPending()
		if e.mode == ModeVisualLine {
			e.mode = ModeNormal
		} else {
			e.mode = ModeVisualLine
		}
		return
	case 'o':
		e.clearPending()
		e.row, e.visAnchorRow = e.visAnchorRow, e.row
		e.col, e.visAnchorCol = e.visAnchorCol, e.col
		e.clampNormalCol()
		return
	case 'g', 'f', 'F', 't', 'T', 'i', 'a':
		e.pendingSub = r
		return

	// Visual operators
	case 'd', 'x', 'c', 's', 'y', '>', '<', '~', 'u', 'U', 'p':
		e.clearPending()
		s, end := e.visualBounds()
		isLine := e.mode == ModeVisualLine
		e.mode = ModeNormal

		switch r {
		case 'd', 'x':
			if isLine {
				e.applyLinewiseOp('d', s.row, end.row)
			} else {
				e.applyOperatorRange('d', s, e.inclusiveToExclusive(end), false)
			}
		case 'c', 's':
			if isLine {
				e.applyLinewiseOp('c', s.row, end.row)
			} else {
				e.applyOperatorRange('c', s, e.inclusiveToExclusive(end), false)
			}
		case 'y':
			if isLine {
				e.applyLinewiseOp('y', s.row, end.row)
			} else {
				e.applyOperatorRange('y', s, e.inclusiveToExclusive(end), false)
			}
			e.row, e.col = s.row, s.col
			e.clampNormalCol()
		case '>', '<':
			e.applyLinewiseOp(r, s.row, end.row)
		case '~', 'u', 'U':
			e.transformCaseVisual(s, end, isLine, r)
		case 'p':
			if e.regText == "" {
				return
			}
			e.pushUndo()
			putText := e.regText
			if isLine {
				// Replace lines [s.row..end.row] in place, updating register to replaced lines
				r1 := maxInt(0, s.row)
				r2 := minInt(len(e.lines)-1, end.row)
				delParts := make([]string, r2-r1+1)
				for i := r1; i <= r2; i++ {
					delParts[i-r1] = string(e.lines[i])
				}
				e.regText = strings.Join(delParts, "\n")
				e.regLinewise = true

				rawIns := strings.Split(putText, "\n")
				insLines := make([][]rune, len(rawIns))
				for i, ln := range rawIns {
					insLines[i] = []rune(ln)
				}
				next := make([][]rune, 0, len(e.lines)-(r2-r1+1)+len(insLines))
				next = append(next, e.lines[:r1]...)
				next = append(next, insLines...)
				next = append(next, e.lines[r2+1:]...)
				e.lines = next
				e.row = r1
				e.col = firstNonSpace(e.lines[e.row])
				e.clampNormalCol()
			} else {
				// Replace characterwise selection [s..end] in place without backward EOL clamp drift
				endExcl := e.inclusiveToExclusive(end)
				deleted := e.extractRange(s, endExcl)
				e.deleteRangeNoUndo(s, endExcl)
				e.row, e.col = s.row, s.col
				prevGrp := e.inInsertGrp
				e.inInsertGrp = true
				e.InsertText(putText)
				e.inInsertGrp = prevGrp
				if e.col > 0 {
					e.col--
				}
				e.clampNormalCol()
				e.regText = deleted
				e.regLinewise = false
			}
		}
		return

	default:
		dest, _, _, ok := e.evalMotion(r, count, hasCount, 0)
		e.clearPending()
		if ok {
			e.row, e.col = dest.row, dest.col
			e.clampNormalCol()
		}
	}
}

// --- Motions ---

// evalMotion computes destination position for single-key Vim motions.
// Returns (dest, inclusive, linewise, valid).
func (e *SQLEditor) evalMotion(r rune, count int, hasCount bool, op rune) (editorPos, bool, bool, bool) {
	switch r {
	case 'h':
		return editorPos{row: e.row, col: maxInt(0, e.col-count)}, false, false, true
	case 'l':
		lnLen := len(e.lines[e.row])
		if op != 0 {
			c := minInt(lnLen, e.col+count)
			return editorPos{row: e.row, col: c}, false, false, true
		}
		c := e.col + count
		if lnLen == 0 {
			c = 0
		} else if c >= lnLen {
			c = lnLen - 1
		}
		return editorPos{row: e.row, col: c}, true, false, true
	case 'j':
		return editorPos{row: minInt(len(e.lines)-1, e.row+count), col: e.col}, true, true, true
	case 'k':
		return editorPos{row: maxInt(0, e.row-count), col: e.col}, true, true, true
	case '0':
		return editorPos{row: e.row, col: 0}, false, false, true
	case '^':
		return editorPos{row: e.row, col: firstNonSpace(e.lines[e.row])}, false, false, true
	case '_':
		tr := minInt(len(e.lines)-1, e.row+count-1)
		return editorPos{row: tr, col: firstNonSpace(e.lines[tr])}, true, true, true
	case '$':
		tr := minInt(len(e.lines)-1, e.row+count-1)
		lnLen := len(e.lines[tr])
		if op != 0 {
			return editorPos{row: tr, col: lnLen}, false, false, true
		}
		return editorPos{row: tr, col: maxInt(0, lnLen-1)}, true, false, true
	case 'w':
		if op == 'c' {
			// Authentic Vim quirk: cw changes to end of current word without eating trailing spaces!
			return e.motionChangeWord(count, false), true, false, true
		}
		return e.motionWordForward(count, false, op != 0), false, false, true
	case 'W':
		if op == 'c' {
			return e.motionChangeWord(count, true), true, false, true
		}
		return e.motionWordForward(count, true, op != 0), false, false, true
	case 'b':
		return e.motionWordBack(count, false), false, false, true
	case 'B':
		return e.motionWordBack(count, true), false, false, true
	case 'e':
		return e.motionWordEnd(count, false), true, false, true
	case 'E':
		return e.motionWordEnd(count, true), true, false, true
	case 'G':
		target := len(e.lines) - 1
		if hasCount {
			target = minInt(maxInt(count-1, 0), len(e.lines)-1)
		}
		return editorPos{row: target, col: firstNonSpace(e.lines[target])}, true, true, true
	case '{':
		tr := e.row
		for c := 0; c < count; c++ {
			for tr > 0 && isBlankLine(e.lines[tr]) {
				tr--
			}
			for tr > 0 && !isBlankLine(e.lines[tr]) {
				tr--
			}
		}
		return editorPos{row: tr, col: 0}, true, true, true
	case '}':
		tr := e.row
		for c := 0; c < count; c++ {
			for tr+1 < len(e.lines) && isBlankLine(e.lines[tr]) {
				tr++
			}
			for tr+1 < len(e.lines) && !isBlankLine(e.lines[tr]) {
				tr++
			}
		}
		return editorPos{row: tr, col: 0}, true, true, true
	case '%':
		if dest, ok := e.findMatchingBracket(); ok {
			return dest, true, false, true
		}
		return editorPos{}, false, false, false
	case ';':
		if e.lastFindKind != 0 {
			if dest, ok := e.findCharMotion(e.lastFindKind, e.lastFindChar, count); ok {
				fwd := e.lastFindKind == 'f' || e.lastFindKind == 't'
				return dest, fwd, false, true
			}
		}
		return editorPos{}, false, false, false
	case ',':
		if e.lastFindKind != 0 {
			revKind := invertFindKind(e.lastFindKind)
			if dest, ok := e.findCharMotion(revKind, e.lastFindChar, count); ok {
				fwd := revKind == 'f' || revKind == 't'
				return dest, fwd, false, true
			}
		}
		return editorPos{}, false, false, false
	}
	return editorPos{}, false, false, false
}

func vimCharClass(r rune, bigWord bool) int {
	if unicode.IsSpace(r) {
		return 0
	}
	if bigWord || isWordRune(r) {
		return 1
	}
	return 2
}

func (e *SQLEditor) motionChangeWord(count int, bigWord bool) editorPos {
	ln := e.lines[e.row]
	if len(ln) == 0 {
		return editorPos{row: e.row, col: 0}
	}
	if count == 1 {
		c := minInt(e.col, len(ln)-1)
		cls := vimCharClass(ln[c], bigWord)
		if cls == 0 {
			// On whitespace: change up to the last space before next word
			for c+1 < len(ln) && vimCharClass(ln[c+1], bigWord) == 0 {
				c++
			}
			return editorPos{row: e.row, col: c}
		}
		for c+1 < len(ln) && vimCharClass(ln[c+1], bigWord) == cls {
			c++
		}
		return editorPos{row: e.row, col: c}
	}
	// For count > 1 (e.g. c2w): move forward count-1 words then to end of that word
	p := e.motionWordForward(count-1, bigWord, true)
	pln := e.lines[p.row]
	if len(pln) == 0 {
		return p
	}
	c := minInt(p.col, len(pln)-1)
	cls := vimCharClass(pln[c], bigWord)
	for c+1 < len(pln) && vimCharClass(pln[c+1], bigWord) == cls {
		c++
	}
	return editorPos{row: p.row, col: c}
}

func (e *SQLEditor) motionWordForward(count int, bigWord, forOperator bool) editorPos {
	row, col := e.row, e.col
	for step := 0; step < count; step++ {
		ln := e.lines[row]
		if col >= len(ln) {
			if forOperator {
				return editorPos{row: row, col: len(ln)}
			}
			if row+1 < len(e.lines) {
				row++
				col = firstNonSpace(e.lines[row])
			}
			continue
		}
		cls := vimCharClass(ln[col], bigWord)
		if cls != 0 {
			for col < len(ln) && vimCharClass(ln[col], bigWord) == cls {
				col++
			}
		}
		// Skip spaces
		for col < len(ln) && vimCharClass(ln[col], bigWord) == 0 {
			col++
		}
		if col >= len(ln) {
			if forOperator && step == count-1 {
				// dw on the last word of a line deletes to EOL without eating the newline
				return editorPos{row: row, col: len(ln)}
			}
			if row+1 < len(e.lines) {
				row++
				col = firstNonSpace(e.lines[row])
			} else {
				if forOperator {
					col = len(ln)
				} else {
					col = maxInt(0, len(ln)-1)
				}
			}
		}
	}
	return editorPos{row: row, col: col}
}

func (e *SQLEditor) motionWordBack(count int, bigWord bool) editorPos {
	row, col := e.row, e.col
	for step := 0; step < count; step++ {
		if col == 0 {
			if row == 0 {
				break
			}
			row--
			col = len(e.lines[row])
		}
		ln := e.lines[row]
		if len(ln) == 0 {
			col = 0
			continue
		}
		if col > len(ln) {
			col = len(ln)
		}
		col--
		for col > 0 && vimCharClass(ln[col], bigWord) == 0 {
			col--
		}
		if vimCharClass(ln[col], bigWord) == 0 {
			// Entire prefix was spaces; step onto previous line if available
			if row > 0 {
				row--
				ln = e.lines[row]
				col = maxInt(0, len(ln)-1)
				for col > 0 && vimCharClass(ln[col], bigWord) == 0 {
					col--
				}
			}
		}
		if len(ln) > 0 {
			cls := vimCharClass(ln[col], bigWord)
			for col > 0 && vimCharClass(ln[col-1], bigWord) == cls {
				col--
			}
		}
	}
	return editorPos{row: row, col: col}
}

func (e *SQLEditor) motionWordEnd(count int, bigWord bool) editorPos {
	row, col := e.row, e.col
	for step := 0; step < count; step++ {
		ln := e.lines[row]
		if len(ln) == 0 || col+1 >= len(ln) {
			if row+1 >= len(e.lines) {
				col = maxInt(0, len(ln)-1)
				break
			}
			row++
			col = 0
			ln = e.lines[row]
			for len(ln) == 0 && row+1 < len(e.lines) {
				row++
				ln = e.lines[row]
			}
			if len(ln) == 0 {
				col = 0
				continue
			}
		} else {
			col++
		}
		// Skip spaces
		for {
			for col < len(ln) && vimCharClass(ln[col], bigWord) == 0 {
				col++
			}
			if col < len(ln) {
				break
			}
			if row+1 >= len(e.lines) {
				col = maxInt(0, len(ln)-1)
				break
			}
			row++
			ln = e.lines[row]
			col = 0
		}
		if col < len(ln) {
			cls := vimCharClass(ln[col], bigWord)
			for col+1 < len(ln) && vimCharClass(ln[col+1], bigWord) == cls {
				col++
			}
		}
	}
	return editorPos{row: row, col: col}
}

func (e *SQLEditor) motionWordEndBack(count int, bigWord bool) editorPos {
	row, col := e.row, e.col
	for step := 0; step < count; step++ {
		ln := e.lines[row]
		if col > 0 && col < len(ln) {
			cls := vimCharClass(ln[col], bigWord)
			for col >= 0 && vimCharClass(ln[col], bigWord) == cls {
				col--
			}
		} else {
			col--
		}
		for {
			for col >= 0 && vimCharClass(ln[col], bigWord) == 0 {
				col--
			}
			if col >= 0 {
				break
			}
			if row == 0 {
				col = 0
				break
			}
			row--
			ln = e.lines[row]
			col = len(ln) - 1
		}
		if col < 0 {
			col = 0
		}
	}
	return editorPos{row: row, col: col}
}

func invertFindKind(k rune) rune {
	switch k {
	case 'f':
		return 'F'
	case 'F':
		return 'f'
	case 't':
		return 'T'
	case 'T':
		return 't'
	}
	return k
}

func (e *SQLEditor) findCharMotion(kind, target rune, count int) (editorPos, bool) {
	ln := e.lines[e.row]
	if len(ln) == 0 {
		return editorPos{}, false
	}
	found := -1
	hits := 0
	if kind == 'f' || kind == 't' {
		start := e.col + 1
		if kind == 't' && start < len(ln) && ln[start] == target && count == 1 {
			// When already right before target, repeating ; should advance past it
			start++
		}
		for i := start; i < len(ln); i++ {
			if ln[i] == target {
				hits++
				if hits == count {
					found = i
					break
				}
			}
		}
		if found < 0 {
			return editorPos{}, false
		}
		if kind == 't' {
			found--
		}
		return editorPos{row: e.row, col: found}, true
	}

	// Backward F / T
	start := e.col - 1
	if kind == 'T' && start >= 0 && ln[start] == target && count == 1 {
		start--
	}
	for i := start; i >= 0; i-- {
		if ln[i] == target {
			hits++
			if hits == count {
				found = i
				break
			}
		}
	}
	if found < 0 {
		return editorPos{}, false
	}
	if kind == 'T' {
		found++
	}
	return editorPos{row: e.row, col: found}, true
}

func (e *SQLEditor) findMatchingBracket() (editorPos, bool) {
	ln := e.lines[e.row]
	if len(ln) == 0 {
		return editorPos{}, false
	}
	// Scan forward on current line from cursor to first bracket (real Vim behavior)
	startCol := -1
	for c := e.col; c < len(ln); c++ {
		if strings.ContainsRune("()[]{}", ln[c]) {
			startCol = c
			break
		}
	}
	if startCol < 0 {
		return editorPos{}, false
	}
	openCh := ln[startCol]
	var closeCh rune
	forward := true
	switch openCh {
	case '(':
		closeCh = ')'
	case '[':
		closeCh = ']'
	case '{':
		closeCh = '}'
	case ')':
		closeCh = '('
		forward = false
	case ']':
		closeCh = '['
		forward = false
	case '}':
		closeCh = '{'
		forward = false
	}

	depth := 0
	if forward {
		for r := e.row; r < len(e.lines); r++ {
			cStart := 0
			if r == e.row {
				cStart = startCol
			}
			for c := cStart; c < len(e.lines[r]); c++ {
				ch := e.lines[r][c]
				if ch == openCh {
					depth++
				} else if ch == closeCh {
					depth--
					if depth == 0 {
						return editorPos{row: r, col: c}, true
					}
				}
			}
		}
	} else {
		for r := e.row; r >= 0; r-- {
			cStart := len(e.lines[r]) - 1
			if r == e.row {
				cStart = startCol
			}
			for c := cStart; c >= 0; c-- {
				ch := e.lines[r][c]
				if ch == openCh {
					depth++
				} else if ch == closeCh {
					depth--
					if depth == 0 {
						return editorPos{row: r, col: c}, true
					}
				}
			}
		}
	}
	return editorPos{}, false
}

// --- Text Objects (iw, aw, iW, aW, i', a', i", a", i`, a`, i(, a(, i[, a[, i{, a{) ---

func (e *SQLEditor) findTextObject(around bool, obj rune) (editorPos, editorPos, bool) {
	switch obj {
	case 'w', 'W':
		return e.textObjectWord(around, obj == 'W')
	case '\'', '"', '`':
		return e.textObjectQuote(around, obj)
	case '(', ')', 'b':
		return e.textObjectPair(around, '(', ')')
	case '[', ']':
		return e.textObjectPair(around, '[', ']')
	case '{', '}', 'B':
		return e.textObjectPair(around, '{', '}')
	}
	return editorPos{}, editorPos{}, false
}

func (e *SQLEditor) textObjectWord(around, bigWord bool) (editorPos, editorPos, bool) {
	ln := e.lines[e.row]
	if len(ln) == 0 {
		return editorPos{}, editorPos{}, false
	}
	c := minInt(e.col, len(ln)-1)
	cls := vimCharClass(ln[c], bigWord)
	s, end := c, c+1
	for s > 0 && vimCharClass(ln[s-1], bigWord) == cls {
		s--
	}
	for end < len(ln) && vimCharClass(ln[end], bigWord) == cls {
		end++
	}
	if around && cls != 0 {
		// Prefer trailing whitespace; if none, consume leading whitespace
		if end < len(ln) && vimCharClass(ln[end], bigWord) == 0 {
			for end < len(ln) && vimCharClass(ln[end], bigWord) == 0 {
				end++
			}
		} else {
			for s > 0 && vimCharClass(ln[s-1], bigWord) == 0 {
				s--
			}
		}
	}
	return editorPos{row: e.row, col: s}, editorPos{row: e.row, col: end}, true
}

func (e *SQLEditor) textObjectQuote(around bool, q rune) (editorPos, editorPos, bool) {
	ln := e.lines[e.row]
	var positions []int
	for i, ch := range ln {
		if ch == q {
			positions = append(positions, i)
		}
	}
	if len(positions) < 2 {
		return editorPos{}, editorPos{}, false
	}
	// Pair up quotes on the line: (0,1), (2,3), ...
	bestL, bestR := -1, -1
	for i := 0; i+1 < len(positions); i += 2 {
		l, r := positions[i], positions[i+1]
		if e.col >= l && e.col <= r {
			bestL, bestR = l, r
			break
		}
		// Vim behavior: if cursor is before a quoted pair on the same line, jump to it!
		if bestL < 0 && l > e.col {
			bestL, bestR = l, r
		}
	}
	if bestL < 0 {
		return editorPos{}, editorPos{}, false
	}
	if around {
		return editorPos{row: e.row, col: bestL}, editorPos{row: e.row, col: bestR + 1}, true
	}
	return editorPos{row: e.row, col: bestL + 1}, editorPos{row: e.row, col: bestR}, true
}

func (e *SQLEditor) textObjectPair(around bool, openCh, closeCh rune) (editorPos, editorPos, bool) {
	// Walk backward from cursor to find innermost enclosing openCh
	openPos := editorPos{row: -1, col: -1}
	depth := 0
	for r := e.row; r >= 0; r-- {
		cStart := len(e.lines[r]) - 1
		if r == e.row {
			cStart = minInt(e.col, len(e.lines[r])-1)
		}
		for c := cStart; c >= 0; c-- {
			ch := e.lines[r][c]
			if ch == closeCh && !(r == e.row && c == e.col) {
				depth++
			} else if ch == openCh {
				if depth == 0 {
					openPos = editorPos{row: r, col: c}
					break
				}
				depth--
			}
		}
		if openPos.row >= 0 {
			break
		}
	}
	if openPos.row < 0 {
		// Vim/Neovim convenience: if cursor is before a delimiter pair on the same line, jump forward to it
		ln := e.lines[e.row]
		for c := e.col + 1; c < len(ln); c++ {
			if ln[c] == openCh {
				openPos = editorPos{row: e.row, col: c}
				break
			}
		}
		if openPos.row < 0 {
			return editorPos{}, editorPos{}, false
		}
	}

	// Walk forward from openPos to find matching closeCh
	closePos := editorPos{row: -1, col: -1}
	depth = 0
	for r := openPos.row; r < len(e.lines); r++ {
		cStart := 0
		if r == openPos.row {
			cStart = openPos.col
		}
		for c := cStart; c < len(e.lines[r]); c++ {
			ch := e.lines[r][c]
			if ch == openCh {
				depth++
			} else if ch == closeCh {
				depth--
				if depth == 0 {
					closePos = editorPos{row: r, col: c}
					break
				}
			}
		}
		if closePos.row >= 0 {
			break
		}
	}
	if closePos.row < 0 {
		return editorPos{}, editorPos{}, false
	}

	if around {
		return openPos, editorPos{row: closePos.row, col: closePos.col + 1}, true
	}
	innerStart := editorPos{row: openPos.row, col: openPos.col + 1}
	return innerStart, closePos, true
}

// --- Operators & Buffer Mutations ---

func (e *SQLEditor) inclusiveToExclusive(p editorPos) editorPos {
	c := p.col + 1
	if c > len(e.lines[p.row]) {
		c = len(e.lines[p.row])
	}
	return editorPos{row: p.row, col: c}
}

func (e *SQLEditor) applyOperatorMotion(op rune, dest editorPos, inclusive, linewise bool) bool {
	cur := editorPos{row: e.row, col: e.col}
	if linewise {
		r1, r2 := cur.row, dest.row
		if r2 < r1 {
			r1, r2 = r2, r1
		}
		e.applyLinewiseOp(op, r1, r2)
		return true
	}

	var s, endExcl editorPos
	if posLess(dest, cur) {
		s = dest
		if inclusive {
			endExcl = e.inclusiveToExclusive(cur)
		} else {
			endExcl = cur
		}
	} else {
		s = cur
		if inclusive {
			endExcl = e.inclusiveToExclusive(dest)
		} else {
			endExcl = dest
		}
	}
	return e.applyOperatorRange(op, s, endExcl, false)
}

func (e *SQLEditor) applyOperatorRange(op rune, s, endExcl editorPos, linewise bool) bool {
	if linewise {
		e.applyLinewiseOp(op, s.row, endExcl.row)
		return true
	}
	if s.row < 0 || endExcl.row >= len(e.lines) {
		return false
	}
	if posLess(endExcl, s) {
		return false
	}
	// Allow empty range on 'c' (e.g., ci'' on empty string '' enters Insert inside quotes!)
	if s == endExcl {
		if op == 'c' {
			e.row, e.col = s.row, s.col
			e.enterInsertMode(false)
			return true
		}
		return false
	}

	if op == '>' || op == '<' {
		e.applyLinewiseOp(op, s.row, endExcl.row)
		return true
	}

	extracted := e.extractRange(s, endExcl)
	e.regText = extracted
	e.regLinewise = false

	if op == 'y' {
		e.row, e.col = s.row, s.col
		e.clampNormalCol()
		return true
	}

	e.pushUndo()
	e.deleteRangeNoUndo(s, endExcl)
	e.row, e.col = s.row, s.col

	if op == 'c' {
		e.enterInsertMode(true)
	} else {
		e.clampNormalCol()
	}
	return true
}

func (e *SQLEditor) applyLinewiseOp(op rune, r1, r2 int) {
	if r1 < 0 {
		r1 = 0
	}
	if r2 >= len(e.lines) {
		r2 = len(e.lines) - 1
	}
	if r1 > r2 {
		r1, r2 = r2, r1
	}

	switch op {
	case 'y':
		parts := make([]string, r2-r1+1)
		for i := r1; i <= r2; i++ {
			parts[i-r1] = string(e.lines[i])
		}
		e.regText = strings.Join(parts, "\n")
		e.regLinewise = true
		e.row = r1
		e.clampNormalCol()

	case 'd':
		e.pushUndo()
		parts := make([]string, r2-r1+1)
		for i := r1; i <= r2; i++ {
			parts[i-r1] = string(e.lines[i])
		}
		e.regText = strings.Join(parts, "\n")
		e.regLinewise = true

		remaining := make([][]rune, 0, maxInt(1, len(e.lines)-(r2-r1+1)))
		remaining = append(remaining, e.lines[:r1]...)
		remaining = append(remaining, e.lines[r2+1:]...)
		if len(remaining) == 0 {
			remaining = [][]rune{{}}
		}
		e.lines = remaining
		e.row = minInt(r1, len(e.lines)-1)
		e.col = firstNonSpace(e.lines[e.row])
		e.clampNormalCol()

	case 'c':
		e.pushUndo()
		parts := make([]string, r2-r1+1)
		for i := r1; i <= r2; i++ {
			parts[i-r1] = string(e.lines[i])
		}
		e.regText = strings.Join(parts, "\n")
		e.regLinewise = true

		indent := firstNonSpace(e.lines[r1])
		blank := make([]rune, indent)
		for i := 0; i < indent; i++ {
			blank[i] = ' '
		}
		nextLines := make([][]rune, 0, len(e.lines)-(r2-r1))
		nextLines = append(nextLines, e.lines[:r1]...)
		nextLines = append(nextLines, blank)
		nextLines = append(nextLines, e.lines[r2+1:]...)
		e.lines = nextLines
		e.row = r1
		e.col = indent
		e.enterInsertMode(true)

	case '>':
		e.pushUndo()
		for i := r1; i <= r2; i++ {
			if len(e.lines[i]) > 0 {
				e.lines[i] = append([]rune{' ', ' '}, e.lines[i]...)
			}
		}
		e.row = r1
		e.col = firstNonSpace(e.lines[r1])
		e.clampNormalCol()

	case '<':
		e.pushUndo()
		for i := r1; i <= r2; i++ {
			rm := 0
			for rm < 2 && rm < len(e.lines[i]) && e.lines[i][rm] == ' ' {
				rm++
			}
			if rm > 0 {
				e.lines[i] = append([]rune(nil), e.lines[i][rm:]...)
			}
		}
		e.row = r1
		e.col = firstNonSpace(e.lines[r1])
		e.clampNormalCol()
	}
}

func (e *SQLEditor) extractRange(s, endExcl editorPos) string {
	if s.row == endExcl.row {
		ln := e.lines[s.row]
		c1 := minInt(s.col, len(ln))
		c2 := minInt(endExcl.col, len(ln))
		return string(ln[c1:c2])
	}
	var parts []string
	first := e.lines[s.row]
	parts = append(parts, string(first[minInt(s.col, len(first)):]))
	for r := s.row + 1; r < endExcl.row; r++ {
		parts = append(parts, string(e.lines[r]))
	}
	last := e.lines[endExcl.row]
	parts = append(parts, string(last[:minInt(endExcl.col, len(last))]))
	return strings.Join(parts, "\n")
}

func (e *SQLEditor) deleteRangeNoUndo(s, endExcl editorPos) {
	if s.row == endExcl.row {
		ln := e.lines[s.row]
		c1 := minInt(s.col, len(ln))
		c2 := minInt(endExcl.col, len(ln))
		nl := make([]rune, c1+len(ln)-c2)
		copy(nl, ln[:c1])
		copy(nl[c1:], ln[c2:])
		e.lines[s.row] = nl
		return
	}
	first := e.lines[s.row]
	last := e.lines[endExcl.row]
	c1 := minInt(s.col, len(first))
	c2 := minInt(endExcl.col, len(last))
	merged := make([]rune, c1+len(last)-c2)
	copy(merged, first[:c1])
	copy(merged[c1:], last[c2:])

	nextLines := make([][]rune, 0, len(e.lines)-(endExcl.row-s.row))
	nextLines = append(nextLines, e.lines[:s.row]...)
	nextLines = append(nextLines, merged)
	nextLines = append(nextLines, e.lines[endExcl.row+1:]...)
	e.lines = nextLines
}

func (e *SQLEditor) openLineBelow() {
	ln := e.lines[e.row]
	indent := firstNonSpace(ln)
	if indent == len(ln) {
		indent = 0
	}
	newLn := make([]rune, indent)
	for i := 0; i < indent; i++ {
		newLn[i] = ' '
	}
	next := make([][]rune, len(e.lines)+1)
	copy(next, e.lines[:e.row+1])
	next[e.row+1] = newLn
	copy(next[e.row+2:], e.lines[e.row+1:])
	e.lines = next
	e.row++
	e.col = indent
}

func (e *SQLEditor) openLineAbove() {
	ln := e.lines[e.row]
	indent := firstNonSpace(ln)
	if indent == len(ln) {
		indent = 0
	}
	newLn := make([]rune, indent)
	for i := 0; i < indent; i++ {
		newLn[i] = ' '
	}
	next := make([][]rune, len(e.lines)+1)
	copy(next, e.lines[:e.row])
	next[e.row] = newLn
	copy(next[e.row+1:], e.lines[e.row:])
	e.lines = next
	e.col = indent
}

func (e *SQLEditor) deleteCharsForward(count int) {
	if len(e.lines[e.row]) == 0 {
		return
	}
	e.pushUndo()
	e.deleteCharsForwardNoUndo(count)
	e.clampNormalCol()
}

func (e *SQLEditor) deleteCharsForwardNoUndo(count int) {
	ln := e.lines[e.row]
	if len(ln) == 0 || e.col >= len(ln) {
		return
	}
	end := minInt(len(ln), e.col+count)
	e.regText = string(ln[e.col:end])
	e.regLinewise = false
	nl := make([]rune, e.col+len(ln)-end)
	copy(nl, ln[:e.col])
	copy(nl[e.col:], ln[end:])
	e.lines[e.row] = nl
}

func (e *SQLEditor) deleteCharsBackward(count int) {
	ln := e.lines[e.row]
	if len(ln) == 0 || e.col == 0 {
		return
	}
	e.pushUndo()
	start := maxInt(0, e.col-count)
	e.regText = string(ln[start:e.col])
	e.regLinewise = false
	nl := make([]rune, start+len(ln)-e.col)
	copy(nl, ln[:start])
	copy(nl[start:], ln[e.col:])
	e.lines[e.row] = nl
	e.col = start
	e.clampNormalCol()
}

func (e *SQLEditor) replaceChars(ch rune, count int) {
	ln := e.lines[e.row]
	if len(ln) == 0 || e.col+count > len(ln) {
		return
	}
	e.pushUndo()
	nl := append([]rune(nil), ln...)
	for i := 0; i < count; i++ {
		nl[e.col+i] = ch
	}
	e.lines[e.row] = nl
	e.col = e.col + count - 1
	e.clampNormalCol()
}

func (e *SQLEditor) toggleCaseNormal(count int) {
	ln := e.lines[e.row]
	if len(ln) == 0 {
		return
	}
	e.pushUndo()
	nl := append([]rune(nil), ln...)
	end := minInt(len(nl), e.col+count)
	for i := e.col; i < end; i++ {
		nl[i] = toggleRuneCase(nl[i])
	}
	e.lines[e.row] = nl
	e.col = end
	e.clampNormalCol()
}

func (e *SQLEditor) transformCaseVisual(s, end editorPos, linewise bool, op rune) {
	e.pushUndo()
	for r := s.row; r <= end.row && r < len(e.lines); r++ {
		ln := append([]rune(nil), e.lines[r]...)
		c1 := 0
		c2 := len(ln)
		if !linewise {
			if r == s.row {
				c1 = minInt(s.col, len(ln))
			}
			if r == end.row {
				c2 = minInt(end.col+1, len(ln))
			}
		}
		for c := c1; c < c2; c++ {
			switch op {
			case '~':
				ln[c] = toggleRuneCase(ln[c])
			case 'u':
				ln[c] = unicode.ToLower(ln[c])
			case 'U':
				ln[c] = unicode.ToUpper(ln[c])
			}
		}
		e.lines[r] = ln
	}
	e.row, e.col = s.row, s.col
	e.clampNormalCol()
}

func (e *SQLEditor) joinLines(count int) {
	if e.row+1 >= len(e.lines) {
		return
	}
	e.pushUndo()
	for i := 0; i < count && e.row+1 < len(e.lines); i++ {
		cur := e.lines[e.row]
		nxt := e.lines[e.row+1]
		trim := firstNonSpace(nxt)
		nxtTrimmed := nxt[trim:]
		joinCol := len(cur)
		if len(cur) > 0 && len(nxtTrimmed) > 0 && cur[len(cur)-1] != ' ' {
			cur = append(append([]rune(nil), cur...), ' ')
		} else {
			cur = append([]rune(nil), cur...)
		}
		cur = append(cur, nxtTrimmed...)
		e.lines[e.row] = cur
		e.lines = append(e.lines[:e.row+1], e.lines[e.row+2:]...)
		e.col = joinCol
	}
	e.clampNormalCol()
}

func (e *SQLEditor) putRegister(before bool, count int) {
	if e.regText == "" || count <= 0 {
		return
	}
	const maxPutBytes = 512 * 1024
	const maxPutLines = 5000
	if len(e.regText) > 0 && count > maxPutBytes/len(e.regText) {
		count = maxInt(1, maxPutBytes/len(e.regText))
	}
	e.pushUndo()
	if e.regLinewise {
		raw := strings.Split(e.regText, "\n")
		if len(raw) > 0 && count > maxPutLines/len(raw) {
			count = maxInt(1, maxPutLines/len(raw))
		}
		ins := make([][]rune, 0, len(raw)*count)
		for c := 0; c < count; c++ {
			for _, ln := range raw {
				ins = append(ins, []rune(ln))
			}
		}
		insertAt := e.row + 1
		if before {
			insertAt = e.row
		}
		next := make([][]rune, 0, len(e.lines)+len(ins))
		next = append(next, e.lines[:insertAt]...)
		next = append(next, ins...)
		next = append(next, e.lines[insertAt:]...)
		e.lines = next
		e.row = insertAt
		e.col = firstNonSpace(e.lines[e.row])
		e.clampNormalCol()
		return
	}

	// Character-wise put
	if !before && len(e.lines[e.row]) > 0 {
		e.col = minInt(e.col+1, len(e.lines[e.row]))
	}
	prevGrp := e.inInsertGrp
	e.inInsertGrp = true
	e.InsertText(strings.Repeat(e.regText, count))
	e.inInsertGrp = prevGrp
	if e.col > 0 {
		e.col--
	}
	e.clampNormalCol()
}

func (e *SQLEditor) wordUnderCursor() string {
	ln := e.lines[e.row]
	if len(ln) == 0 {
		return ""
	}
	c := minInt(e.col, len(ln)-1)
	if !isWordRune(ln[c]) {
		return ""
	}
	s, end := c, c+1
	for s > 0 && isWordRune(ln[s-1]) {
		s--
	}
	for end < len(ln) && isWordRune(ln[end]) {
		end++
	}
	return string(ln[s:end])
}

func firstNonSpace(ln []rune) int {
	for i, r := range ln {
		if !unicode.IsSpace(r) {
			return i
		}
	}
	return 0
}

func isBlankLine(ln []rune) bool {
	for _, r := range ln {
		if !unicode.IsSpace(r) {
			return false
		}
	}
	return true
}

func toggleRuneCase(r rune) rune {
	if unicode.IsUpper(r) {
		return unicode.ToLower(r)
	}
	if unicode.IsLower(r) {
		return unicode.ToUpper(r)
	}
	return r
}
