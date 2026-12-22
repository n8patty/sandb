package tui

import (
	"fmt"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"
)

type editorSnap struct {
	text string
	row  int
	col  int
}

type CompletionItem struct {
	Text string
	Kind string // "TBL", "COL", "KW", "FN"
}

// VimMode identifies the active modal editing state of SQLEditor.
type VimMode uint8

const (
	ModeNormal VimMode = iota
	ModeInsert
	ModeVisual
	ModeVisualLine
)

// SQLEditor is a multi-line Vim-modal SQL editor with syntax highlighting, undo/redo,
// visual selection, text objects, dot-repeat, mouse positioning, and schema-aware popup autocompletion.
type SQLEditor struct {
	lines   [][]rune
	row     int
	col     int
	scrollY int
	scrollX int
	undo    []editorSnap
	redo    []editorSnap

	// Vim modal state
	mode         VimMode
	inInsertGrp  bool
	visAnchorRow int
	visAnchorCol int

	// Pending Vim command state
	countBuf   string
	opCountBuf string
	pendingOp  rune // 0, 'd', 'c', 'y', '>', '<'
	pendingSub rune // 0, 'g', 'r', 'f', 'F', 't', 'T', 'i', 'a'

	// Unnamed yank/delete register
	regText     string
	regLinewise bool

	// Last inline character find (f/F/t/T) for ; / , repeat
	lastFindKind rune
	lastFindChar rune

	// In-buffer search (/, ?, n, N, *, #)
	searchActive  bool
	searchBack    bool
	searchInput   string
	searchPattern string

	// Dot-repeat (.) recording
	recordingDot bool
	curEditSeq   []Event
	lastEditSeq  []Event
	replayingDot bool

	// ":" command line and :substitute
	exState

	lastViewH int

	// Autocomplete popup state
	compOpen   bool
	compPrefix string
	compItems  []CompletionItem
	compSel    int
}

func NewSQLEditor(initial string) *SQLEditor {
	e := &SQLEditor{}
	e.SetText(initial)
	return e
}

func (e *SQLEditor) Text() string {
	parts := make([]string, len(e.lines))
	for i, ln := range e.lines {
		parts[i] = string(ln)
	}
	return strings.Join(parts, "\n")
}

func (e *SQLEditor) SetText(s string) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	raw := strings.Split(s, "\n")
	e.lines = make([][]rune, len(raw))
	for i, ln := range raw {
		e.lines[i] = []rune(ln)
	}
	if len(e.lines) == 0 {
		e.lines = [][]rune{{}}
	}
	e.row = len(e.lines) - 1
	e.col = len(e.lines[e.row])
	e.scrollY = 0
	e.scrollX = 0
	e.compOpen = false
	e.mode = ModeNormal
	e.inInsertGrp = false
	e.recordingDot = false
	e.curEditSeq = nil
	e.clearPending()
	e.cancelPrompt()
}

func (e *SQLEditor) pushUndo() {
	snap := editorSnap{text: e.Text(), row: e.row, col: e.col}
	if len(e.undo) > 0 && e.undo[len(e.undo)-1].text == snap.text {
		return
	}
	e.undo = append(e.undo, snap)
	e.redo = nil
	if len(e.undo) > 200 {
		e.undo = e.undo[len(e.undo)-200:]
	}
}

func (e *SQLEditor) pushUndoIfNeeded() {
	if !e.inInsertGrp {
		e.pushUndo()
	}
}

func (e *SQLEditor) restoreSnap(s editorSnap) {
	raw := strings.Split(s.text, "\n")
	e.lines = make([][]rune, len(raw))
	for i, ln := range raw {
		e.lines[i] = []rune(ln)
	}
	if len(e.lines) == 0 {
		e.lines = [][]rune{{}}
	}
	e.row = minInt(maxInt(s.row, 0), len(e.lines)-1)
	e.col = minInt(maxInt(s.col, 0), len(e.lines[e.row]))
	if e.mode == ModeNormal {
		e.clampNormalCol()
	}
	e.compOpen = false
}

func (e *SQLEditor) Undo() bool {
	if len(e.undo) == 0 {
		return false
	}
	cur := editorSnap{text: e.Text(), row: e.row, col: e.col}
	last := e.undo[len(e.undo)-1]
	e.undo = e.undo[:len(e.undo)-1]
	e.redo = append(e.redo, cur)
	if len(e.redo) > 200 {
		e.redo = e.redo[len(e.redo)-200:]
	}
	e.restoreSnap(last)
	return true
}

func (e *SQLEditor) Redo() bool {
	if len(e.redo) == 0 {
		return false
	}
	cur := editorSnap{text: e.Text(), row: e.row, col: e.col}
	next := e.redo[len(e.redo)-1]
	e.redo = e.redo[:len(e.redo)-1]
	e.undo = append(e.undo, cur)
	e.restoreSnap(next)
	return true
}

func (e *SQLEditor) InsertRune(r rune) {
	e.pushUndoIfNeeded()
	ln := e.lines[e.row]
	if e.col > len(ln) {
		e.col = len(ln)
	}
	nl := make([]rune, len(ln)+1)
	copy(nl, ln[:e.col])
	nl[e.col] = r
	copy(nl[e.col+1:], ln[e.col:])
	e.lines[e.row] = nl
	e.col++
}

func (e *SQLEditor) InsertText(s string) {
	if s == "" {
		return
	}
	e.pushUndoIfNeeded()
	e.compOpen = false
	if e.col > len(e.lines[e.row]) {
		e.col = len(e.lines[e.row])
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	parts := strings.Split(s, "\n")
	if len(parts) == 1 {
		ins := []rune(parts[0])
		ln := e.lines[e.row]
		nl := make([]rune, len(ln)+len(ins))
		copy(nl, ln[:e.col])
		copy(nl[e.col:], ins)
		copy(nl[e.col+len(ins):], ln[e.col:])
		e.lines[e.row] = nl
		e.col += len(ins)
		return
	}

	head := append([]rune(nil), e.lines[e.row][:e.col]...)
	tail := append([]rune(nil), e.lines[e.row][e.col:]...)

	newLines := make([][]rune, 0, len(e.lines)+len(parts)-1)
	newLines = append(newLines, e.lines[:e.row]...)
	newLines = append(newLines, append(head, []rune(parts[0])...))
	for i := 1; i < len(parts)-1; i++ {
		newLines = append(newLines, []rune(parts[i]))
	}
	lastIns := []rune(parts[len(parts)-1])
	lastRow := append(append([]rune(nil), lastIns...), tail...)
	newLines = append(newLines, lastRow)
	newLines = append(newLines, e.lines[e.row+1:]...)

	e.lines = newLines
	e.row += len(parts) - 1
	e.col = len(lastIns)
}

func (e *SQLEditor) InsertNewline() {
	e.pushUndoIfNeeded()
	e.compOpen = false
	ln := e.lines[e.row]
	if e.col > len(ln) {
		e.col = len(ln)
	}
	// Auto-indent: copy leading spaces from current line
	indent := 0
	for indent < e.col && indent < len(ln) && ln[indent] == ' ' {
		indent++
	}
	before := append([]rune(nil), ln[:e.col]...)
	after := make([]rune, indent+len(ln)-e.col)
	for i := 0; i < indent; i++ {
		after[i] = ' '
	}
	copy(after[indent:], ln[e.col:])

	newLines := make([][]rune, len(e.lines)+1)
	copy(newLines, e.lines[:e.row])
	newLines[e.row] = before
	newLines[e.row+1] = after
	copy(newLines[e.row+2:], e.lines[e.row+1:])
	e.lines = newLines
	e.row++
	e.col = indent
}

func (e *SQLEditor) Backspace() {
	if e.col == 0 && e.row == 0 {
		return
	}
	e.pushUndoIfNeeded()
	if e.col > 0 {
		ln := e.lines[e.row]
		if e.col > len(ln) {
			e.col = len(ln)
		}
		e.lines[e.row] = append(ln[:e.col-1], ln[e.col:]...)
		e.col--
		return
	}
	// Merge with previous line
	prev := e.lines[e.row-1]
	prevLen := len(prev)
	merged := append(append([]rune(nil), prev...), e.lines[e.row]...)
	e.lines[e.row-1] = merged
	e.lines = append(e.lines[:e.row], e.lines[e.row+1:]...)
	e.row--
	e.col = prevLen
}

func (e *SQLEditor) Delete() {
	ln := e.lines[e.row]
	if e.col < len(ln) {
		e.pushUndoIfNeeded()
		e.lines[e.row] = append(ln[:e.col], ln[e.col+1:]...)
		return
	}
	if e.row+1 < len(e.lines) {
		e.pushUndoIfNeeded()
		merged := append(append([]rune(nil), ln...), e.lines[e.row+1]...)
		e.lines[e.row] = merged
		e.lines = append(e.lines[:e.row+1], e.lines[e.row+2:]...)
	}
}

func (e *SQLEditor) DeleteToEnd() {
	ln := e.lines[e.row]
	if e.col < len(ln) {
		e.pushUndoIfNeeded()
		e.lines[e.row] = append([]rune(nil), ln[:e.col]...)
	} else if e.row+1 < len(e.lines) {
		e.Delete()
	}
}

func (e *SQLEditor) DeleteToStart() {
	if e.col == 0 {
		return
	}
	e.pushUndoIfNeeded()
	ln := e.lines[e.row]
	if e.col > len(ln) {
		e.col = len(ln)
	}
	e.lines[e.row] = append([]rune(nil), ln[e.col:]...)
	e.col = 0
}

func (e *SQLEditor) DeleteWordLeft() {
	if e.col == 0 {
		e.Backspace()
		return
	}
	e.pushUndoIfNeeded()
	ln := e.lines[e.row]
	if e.col > len(ln) {
		e.col = len(ln)
	}
	p := e.col
	for p > 0 && unicode.IsSpace(ln[p-1]) {
		p--
	}
	for p > 0 && isWordRune(ln[p-1]) {
		p--
	}
	if p == e.col && p > 0 {
		p--
	}
	e.lines[e.row] = append(append([]rune(nil), ln[:p]...), ln[e.col:]...)
	e.col = p
}

func (e *SQLEditor) MoveLeft() {
	e.compOpen = false
	if e.col > 0 {
		e.col--
	} else if e.row > 0 {
		e.row--
		e.col = len(e.lines[e.row])
	}
}

func (e *SQLEditor) MoveRight() {
	e.compOpen = false
	if e.col < len(e.lines[e.row]) {
		e.col++
	} else if e.row+1 < len(e.lines) {
		e.row++
		e.col = 0
	}
}

func (e *SQLEditor) MoveWordLeft() {
	e.compOpen = false
	if e.col == 0 {
		e.MoveLeft()
		return
	}
	ln := e.lines[e.row]
	p := e.col
	for p > 0 && !isWordRune(ln[p-1]) {
		p--
	}
	for p > 0 && isWordRune(ln[p-1]) {
		p--
	}
	e.col = p
}

func (e *SQLEditor) MoveWordRight() {
	e.compOpen = false
	ln := e.lines[e.row]
	if e.col >= len(ln) {
		e.MoveRight()
		return
	}
	p := e.col
	for p < len(ln) && isWordRune(ln[p]) {
		p++
	}
	for p < len(ln) && !isWordRune(ln[p]) {
		p++
	}
	e.col = p
}

func (e *SQLEditor) MoveUp() {
	if e.row > 0 {
		e.row--
		e.col = minInt(e.col, len(e.lines[e.row]))
	}
}

func (e *SQLEditor) MoveDown() {
	if e.row+1 < len(e.lines) {
		e.row++
		e.col = minInt(e.col, len(e.lines[e.row]))
	}
}

func (e *SQLEditor) MoveHome() { e.col = 0; e.compOpen = false }
func (e *SQLEditor) MoveEnd()  { e.col = len(e.lines[e.row]); e.compOpen = false }

func (e *SQLEditor) Scroll(deltaY int) {
	viewH := e.lastViewH
	if viewH < 1 {
		viewH = 1
	}
	maxScroll := maxInt(0, len(e.lines)-viewH)
	e.scrollY += deltaY
	if e.scrollY < 0 {
		e.scrollY = 0
	}
	if e.scrollY > maxScroll {
		e.scrollY = maxScroll
	}
	// Keep cursor inside the scrolled viewport so Render/ensureVisible does not snap back
	if e.row < e.scrollY {
		e.row = e.scrollY
		if e.mode != ModeInsert {
			e.clampNormalCol()
		} else if e.col > len(e.lines[e.row]) {
			e.col = len(e.lines[e.row])
		}
	} else if e.row >= e.scrollY+viewH {
		e.row = minInt(len(e.lines)-1, e.scrollY+viewH-1)
		if e.mode != ModeInsert {
			e.clampNormalCol()
		} else if e.col > len(e.lines[e.row]) {
			e.col = len(e.lines[e.row])
		}
	}
}

func (e *SQLEditor) Click(relX, relY, gutterW int) {
	e.compOpen = false
	e.cancelPrompt()
	e.clearPending()
	targetRow := e.scrollY + relY
	if targetRow < 0 {
		targetRow = 0
	}
	if targetRow >= len(e.lines) {
		targetRow = len(e.lines) - 1
	}
	e.row = targetRow
	targetCol := e.scrollX + relX - gutterW
	if targetCol < 0 {
		targetCol = 0
	}
	if targetCol > len(e.lines[e.row]) {
		targetCol = len(e.lines[e.row])
	}
	e.col = targetCol
	if e.mode == ModeVisual || e.mode == ModeVisualLine {
		e.mode = ModeNormal
	}
	if e.mode == ModeNormal {
		e.clampNormalCol()
	}
}

func (e *SQLEditor) ensureVisible(viewW, viewH int) {
	if viewH < 1 {
		viewH = 1
	}
	if viewW < 1 {
		viewW = 1
	}
	if e.row < e.scrollY {
		e.scrollY = e.row
	} else if e.row >= e.scrollY+viewH {
		e.scrollY = e.row - viewH + 1
	}
	if maxScroll := maxInt(0, len(e.lines)-viewH); e.scrollY > maxScroll {
		e.scrollY = maxScroll
	}
	if e.col < e.scrollX {
		e.scrollX = e.col
	} else if e.col >= e.scrollX+viewW {
		e.scrollX = e.col - viewW + 1
	}
}

// --- Schema-Aware Autocomplete ---

// TriggerCompletion builds schema-aware completion candidates at the current cursor.
func (e *SQLEditor) TriggerCompletion(tables []TableMeta) {
	ln := e.lines[e.row]
	if e.col > len(ln) {
		e.col = len(ln)
	}
	if e.col < 0 {
		e.col = 0
	}
	start := e.col
	for start > 0 && (isWordRune(ln[start-1]) || ln[start-1] == '.') {
		start--
	}
	token := string(ln[start:e.col])

	var dotTable, prefix string
	hasDot := false
	if idx := strings.LastIndexByte(token, '.'); idx >= 0 {
		dotTable = token[:idx]
		prefix = token[idx+1:]
		hasDot = true
	} else {
		prefix = token
	}
	lowerPref := strings.ToLower(prefix)

	// Map SQL table aliases in the current buffer so "s." resolves to "site" columns!
	aliasMap := extractQueryAliases(e.Text(), tables)

	var items []CompletionItem
	seen := make(map[string]struct{})
	add := func(text, kind string) {
		if lowerPref != "" && !strings.HasPrefix(strings.ToLower(text), lowerPref) {
			return
		}
		key := kind + ":" + strings.ToLower(text)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		items = append(items, CompletionItem{Text: text, Kind: kind})
	}

	if hasDot {
		targetTbl := dotTable
		if realTbl, ok := aliasMap[strings.ToLower(dotTable)]; ok {
			targetTbl = realTbl
		}
		for _, tm := range tables {
			if strings.EqualFold(tm.Name, targetTbl) {
				for _, col := range tm.Columns {
					add(col.Name, "COL")
				}
			}
		}
	} else {
		// 1. Tables
		for _, tm := range tables {
			add(tm.Name, "TBL")
		}
		// 2. Columns from referenced tables first, then all columns
		refSet := make(map[string]struct{})
		for _, realTbl := range aliasMap {
			refSet[strings.ToLower(realTbl)] = struct{}{}
		}
		for _, tm := range tables {
			if _, ok := refSet[strings.ToLower(tm.Name)]; ok {
				for _, col := range tm.Columns {
					add(col.Name, "COL")
				}
			}
		}
		for _, tm := range tables {
			for _, col := range tm.Columns {
				add(col.Name, "COL")
			}
		}
		// 3. Functions & Keywords
		for _, fn := range sqlFunctionsList {
			add(fn, "FN")
		}
		for _, kw := range sqlKeywordsList {
			add(kw, "KW")
		}
	}

	if len(items) == 0 {
		e.compOpen = false
		return
	}
	// If single match, insert immediately!
	if len(items) == 1 {
		e.compOpen = true
		e.compPrefix = prefix
		e.compItems = items
		e.compSel = 0
		e.AcceptCompletion()
		return
	}

	e.compOpen = true
	e.compPrefix = prefix
	e.compItems = items
	e.compSel = 0
}

func (e *SQLEditor) AcceptCompletion() bool {
	if !e.compOpen || len(e.compItems) == 0 || e.compSel < 0 || e.compSel >= len(e.compItems) {
		e.compOpen = false
		return false
	}
	chosen := e.compItems[e.compSel].Text
	prefRunes := len([]rune(e.compPrefix))
	e.pushUndoIfNeeded()
	ln := e.lines[e.row]
	if e.col > len(ln) {
		e.col = len(ln)
	}
	if e.col < 0 {
		e.col = 0
	}
	start := maxInt(0, e.col-prefRunes)
	ins := []rune(chosen)
	nl := make([]rune, start+len(ins)+len(ln)-e.col)
	copy(nl, ln[:start])
	copy(nl[start:], ins)
	copy(nl[start+len(ins):], ln[e.col:])
	e.lines[e.row] = nl
	e.col = start + len(ins)
	e.compOpen = false
	return true
}

func extractQueryAliases(sqlText string, tables []TableMeta) map[string]string {
	tblSet := make(map[string]string, len(tables))
	for _, tm := range tables {
		tblSet[strings.ToLower(tm.Name)] = tm.Name
	}
	out := make(map[string]string)
	fields := tokenizeSimpleWords(sqlText)
	for i := 0; i < len(fields); i++ {
		w := strings.ToLower(fields[i])
		if realTbl, ok := tblSet[w]; ok {
			out[w] = realTbl
			if i+1 < len(fields) {
				next := strings.ToLower(fields[i+1])
				if next == "as" && i+2 < len(fields) {
					alias := strings.ToLower(fields[i+2])
					if !isSQLKeyword(strings.ToUpper(alias)) {
						out[alias] = realTbl
					}
				} else if !isSQLKeyword(strings.ToUpper(next)) {
					out[next] = realTbl
				}
			}
		}
	}
	return out
}

func tokenizeSimpleWords(s string) []string {
	var out []string
	var cur []rune
	for _, r := range s {
		if isWordRune(r) {
			cur = append(cur, r)
		} else if len(cur) > 0 {
			out = append(out, string(cur))
			cur = cur[:0]
		}
	}
	if len(cur) > 0 {
		out = append(out, string(cur))
	}
	return out
}

// gutterMetrics returns (digitCols, totalGutterWidth) for the given interior width.
// Uses at least 2 digit columns so line numbers 1..99 and EOB '~' align crisply
// (" 1 │", "10 │", " ~ │") without horizontal jitter when crossing 10 lines.
func (e *SQLEditor) gutterMetrics(viewW int) (digits, gutterW int) {
	digits = len(fmt.Sprintf("%d", maxInt(len(e.lines), 99)))
	gutterW = digits + 2 // right-aligned digits + " │"
	if viewW-gutterW < 1 {
		return 0, 0
	}
	return digits, gutterW
}

// Render draws the syntax-highlighted SQL editor inside the interior box (x, y, w, h).
func (e *SQLEditor) Render(sc *Screen, th Theme, x, y, w, h int, focused bool) {
	if w <= 0 || h <= 0 {
		return
	}
	e.lastViewH = h
	sc.FillRect(x, y, w, h, ' ', th.Base)

	gutterDigits, gutterW := e.gutterMetrics(w)
	textW := w - gutterW

	dispCol := e.col
	if e.mode != ModeInsert && len(e.lines[e.row]) > 0 && dispCol >= len(e.lines[e.row]) {
		dispCol = len(e.lines[e.row]) - 1
	}
	savedCol := e.col
	e.col = dispCol
	e.ensureVisible(textW, h)
	e.col = savedCol

	// Compute visual selection bounds if in Visual / Visual-Line mode
	hasVis := e.mode == ModeVisual || e.mode == ModeVisualLine
	var visS, visE editorPos
	if hasVis {
		visS, visE = e.visualBounds()
	}
	var searchNeedle []rune
	if e.searchActive && e.searchInput != "" {
		searchNeedle = lowerRunes([]rune(e.searchInput))
	}

	for vy := 0; vy < h; vy++ {
		lineIdx := e.scrollY + vy
		sy := y + vy
		if lineIdx >= len(e.lines) {
			if gutterW > 0 {
				sc.DrawText(x, sy, gutterDigits, strings.Repeat(" ", gutterDigits-1)+"~", th.RowNum)
				sc.SetCell(x+gutterDigits, sy, ' ', th.Base)
				sc.SetCell(x+gutterDigits+1, sy, '│', th.Border)
			}
			continue
		}

		if gutterW > 0 {
			numStr := fmt.Sprintf("%*d", gutterDigits, lineIdx+1)
			numSt := th.RowNum
			if focused && lineIdx == e.row {
				numSt = th.TitleActive
			}
			sc.DrawText(x, sy, gutterDigits, numStr, numSt)
			sc.SetCell(x+gutterDigits, sy, ' ', th.Base)
			sc.SetCell(x+gutterDigits+1, sy, '│', th.Border)
		}

		ln := e.lines[lineIdx]
		styles := highlightSQLLine(ln, th)
		// Subtle current-line highlight when focused
		rowBG := th.Base.BG
		if focused && lineIdx == e.row {
			rowBG = th.RowAlt.BG
			sc.FillRect(x+gutterW, sy, textW, 1, ' ', th.RowAlt)
		}
		if hasVis && e.mode == ModeVisualLine && lineIdx >= visS.row && lineIdx <= visE.row {
			sc.FillRect(x+gutterW, sy, textW, 1, ' ', th.Selected)
		}

		// Optional live search match mask on this line (1:1 rune lowering avoids Unicode byte/rune drift)
		var matchMask []bool
		if len(searchNeedle) > 0 && len(ln) > 0 {
			lowerLn := lowerRunes(ln)
			nRunes := len(searchNeedle)
			for idx := 0; idx+nRunes <= len(lowerLn); {
				pos := indexRunes(lowerLn[idx:], searchNeedle)
				if pos < 0 {
					break
				}
				if matchMask == nil {
					matchMask = make([]bool, len(ln))
				}
				rStart := idx + pos
				for k := rStart; k < rStart+nRunes && k < len(ln); k++ {
					matchMask[k] = true
				}
				idx = rStart + nRunes
			}
		}

		for vx := 0; vx < textW; vx++ {
			ci := e.scrollX + vx
			if ci >= len(ln) {
				break
			}
			st := styles[ci]
			st.BG = rowBG
			if hasVis && e.cellInVisual(lineIdx, ci, visS, visE) {
				st = th.Selected
			} else if e.cellInConfirm(lineIdx, ci) || (matchMask != nil && matchMask[ci]) {
				st = th.MatchHi
			}
			sc.SetCell(x+gutterW+vx, sy, ln[ci], st)
		}
	}

	if focused {
		curX := x + gutterW + (dispCol - e.scrollX)
		curY := y + (e.row - e.scrollY)
		if curX >= x+gutterW && curX < x+w && curY >= y && curY < y+h {
			if e.mode == ModeInsert {
				sc.SetCursorShape(CursorBar)
			} else {
				sc.SetCursorShape(CursorBlock)
			}
			sc.ShowCursor(curX, curY)
		}
	}

	// Render floating autocomplete popup if open
	if focused && e.compOpen && len(e.compItems) > 0 {
		e.renderCompletionPopup(sc, th, x+gutterW+(dispCol-e.scrollX), y+(e.row-e.scrollY), x, y, w, h)
	}
}

func (e *SQLEditor) renderCompletionPopup(sc *Screen, th Theme, anchorX, anchorY, boxX, boxY, boxW, boxH int) {
	sw, sh := sc.Size()
	if sw < 14 || sh < 5 || len(e.compItems) == 0 {
		return
	}
	maxItems := minInt(len(e.compItems), minInt(10, sh-3))
	if maxItems < 1 {
		return
	}
	popW := 26
	for i := 0; i < len(e.compItems); i++ {
		need := utf8.RuneCountInString(e.compItems[i].Text) + 9
		if need > popW {
			popW = need
		}
	}
	if popW > sw-4 {
		popW = sw - 4
	}
	if popW < 12 {
		return
	}
	popH := maxItems + 2

	px := anchorX
	if px+popW > sw-1 {
		px = maxInt(1, sw-1-popW)
	}
	if px < 0 {
		px = 0
	}
	py := anchorY + 1
	if py+popH > sh-1 {
		py = maxInt(1, anchorY-popH)
	}
	if py+popH > sh {
		py = maxInt(0, sh-popH)
	}

	if e.compSel < 0 {
		e.compSel = 0
	} else if e.compSel >= len(e.compItems) {
		e.compSel = len(e.compItems) - 1
	}

	sc.FillRect(px, py, popW, popH, ' ', th.PopupBg)
	sc.DrawBox(px, py, popW, popH, "Complete", fmt.Sprintf("%d", len(e.compItems)), th.ModalBorder, th.TitleActive)

	startIdx := 0
	if e.compSel >= maxItems {
		startIdx = e.compSel - maxItems + 1
	}
	for i := 0; i < maxItems && startIdx+i < len(e.compItems); i++ {
		it := e.compItems[startIdx+i]
		ry := py + 1 + i
		st := th.PopupBg
		if startIdx+i == e.compSel {
			st = th.PopupSel
		}
		sc.FillRect(px+1, ry, popW-2, 1, ' ', st)
		badge := fmt.Sprintf("[%3s] ", it.Kind)
		sc.DrawText(px+2, ry, 6, badge, st)
		sc.DrawTextEllipsis(px+8, ry, popW-10, it.Text, st)
	}
	_ = boxX
	_ = boxY
	_ = boxW
	_ = boxH
}

// highlightSQLLine computes a Style for every rune in ln in O(len(ln)).
func highlightSQLLine(ln []rune, th Theme) []Style {
	n := len(ln)
	out := make([]Style, n)
	for i := 0; i < n; {
		r := ln[i]
		// Line comment --
		if r == '-' && i+1 < n && ln[i+1] == '-' {
			for j := i; j < n; j++ {
				out[j] = th.SynComment
			}
			break
		}
		// Block comment /* ... */
		if r == '/' && i+1 < n && ln[i+1] == '*' {
			j := i + 2
			for j+1 < n && !(ln[j] == '*' && ln[j+1] == '/') {
				j++
			}
			end := n
			if j+1 < n {
				end = j + 2
			}
			for k := i; k < end; k++ {
				out[k] = th.SynComment
			}
			i = end
			continue
		}
		// Single-quoted string literal
		if r == '\'' {
			j := i + 1
			for j < n {
				if ln[j] == '\'' {
					if j+1 < n && ln[j+1] == '\'' {
						j += 2
						continue
					}
					j++
					break
				}
				j++
			}
			for k := i; k < j; k++ {
				out[k] = th.SynString
			}
			i = j
			continue
		}
		// Number literal
		if unicode.IsDigit(r) {
			j := i + 1
			for j < n && (unicode.IsDigit(ln[j]) || ln[j] == '.') {
				j++
			}
			for k := i; k < j; k++ {
				out[k] = th.SynNumber
			}
			i = j
			continue
		}
		// Word (identifier / keyword / function)
		if unicode.IsLetter(r) || r == '_' {
			j := i + 1
			for j < n && isWordRune(ln[j]) {
				j++
			}
			word := strings.ToUpper(string(ln[i:j]))
			st := th.SynIdent
			if isSQLKeyword(word) {
				st = th.SynKeyword
			} else if isSQLFunc(word) || (j < n && ln[j] == '(') {
				st = th.SynFunc
			}
			for k := i; k < j; k++ {
				out[k] = st
			}
			i = j
			continue
		}
		// Operators & punctuation
		if strings.ContainsRune("=<>!+-*/%|(),;:", r) {
			out[i] = th.SynOperator
		} else {
			out[i] = th.Base
		}
		i++
	}
	return out
}

func isWordRune(r rune) bool {
	return unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_'
}

var sqlKeywordSet = map[string]bool{
	"ADD": true, "ALL": true, "ALTER": true, "ALWAYS": true, "ANALYZE": true, "AND": true,
	"AS": true, "ASC": true, "AT": true, "ATOMIC": true, "AUTO_INCREMENT": true, "BEGIN": true, "BETWEEN": true,
	"BIGINT": true, "BIGSERIAL": true, "BLOB": true, "BOOLEAN": true, "BY": true, "CALLED": true, "CASCADE": true,
	"CASE": true, "CAST": true, "CHARACTERISTICS": true, "CHECK": true, "CHECKPOINT": true, "COLUMN": true, "COMMIT": true,
	"COMMITTED": true, "CONSTRAINT": true, "CONSTRAINTS": true, "COPY": true, "CREATE": true, "CROSS": true,
	"CURRENT_TIMESTAMP": true, "DEFAULT": true, "DELETE": true, "DESC": true, "DESCRIBE": true,
	"DISTINCT": true, "DOUBLE": true, "DROP": true, "ELSE": true, "END": true, "EXCEPT": true,
	"EXISTS": true, "EXPLAIN": true, "EXTRACT": true, "FALSE": true, "FLOAT": true, "FOREIGN": true,
	"FORMAT": true, "FROM": true, "FULL": true, "FUNCTION": true, "FUNCTIONS": true, "GENERATED": true, "GROUP": true, "HAVING": true,
	"HEADER": true, "IDENTITY": true, "IF": true, "ILIKE": true, "IMMUTABLE": true, "IN": true, "INDEX": true,
	"INDEXES": true, "INNER": true, "INPUT": true, "INSERT": true, "INT": true, "INTEGER": true, "INTERSECT": true,
	"INTO": true, "IS": true, "ISOLATION": true, "JOIN": true, "KEY": true, "LANGUAGE": true, "LAST": true, "LEFT": true, "LEVEL": true, "LIKE": true,
	"LIMIT": true, "LOCAL": true, "MATCH": true, "NO": true, "NOT": true, "NULL": true, "NULLS": true,
	"OFFSET": true, "ON": true, "ONLY": true, "OR": true, "ORDER": true, "OUTER": true, "PRECISION": true,
	"PRETTY": true, "PRIMARY": true, "READ": true, "REFERENCES": true, "RELEASE": true, "RENAME": true, "REPEATABLE": true, "REPLACE": true, "RESTRICT": true,
	"RETURN": true, "RETURNING": true, "RETURNS": true, "RIGHT": true, "ROLLBACK": true, "SAVEPOINT": true, "SELECT": true, "SERIAL": true, "SERIALIZABLE": true,
	"SESSION": true, "SET": true, "SHOW": true, "SIMPLE": true, "SMALLSERIAL": true, "SNAPSHOT": true, "SQL": true, "STABLE": true, "START": true, "STDOUT": true, "STRICT": true,
	"TABLE": true, "TABLES": true, "TEXT": true, "THEN": true, "TIME": true, "TIMESTAMP": true,
	"TIMESTAMPTZ": true, "TIMEZONE": true, "TO": true, "TRANSACTION": true, "TRUE": true, "UNCOMMITTED": true,
	"UNION": true, "UNIQUE": true, "UPDATE": true, "USING": true, "VACUUM": true, "VALUES": true,
	"VARCHAR": true, "VOLATILE": true, "WHEN": true, "WHERE": true, "WITH": true, "WITHOUT": true, "WORK": true, "WRITE": true, "ZONE": true,
}

var sqlFuncSet = map[string]bool{
	"ABS": true, "AVG": true, "CEIL": true, "CEILING": true, "CHAR_LENGTH": true, "COALESCE": true,
	"CONCAT": true, "COUNT": true, "CURRENT_SETTING": true, "CURRENT_TIMESTAMP": true,
	"DATE_TRUNC": true, "EXTRACT": true, "FLOOR": true, "IFNULL": true, "LENGTH": true,
	"LOWER": true, "LTRIM": true, "MAX": true, "MIN": true, "NOW": true, "NULLIF": true,
	"REPLACE": true, "ROUND": true, "RTRIM": true, "SUBSTR": true, "SUBSTRING": true,
	"SUM": true, "TIMEZONE": true, "TO_TIMESTAMP": true, "TRIM": true, "TYPEOF": true, "UPPER": true,
}

var sqlKeywordsList = func() []string {
	out := make([]string, 0, len(sqlKeywordSet))
	for k := range sqlKeywordSet {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}()

var sqlFunctionsList = func() []string {
	out := make([]string, 0, len(sqlFuncSet))
	for k := range sqlFuncSet {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}()

func isSQLKeyword(upper string) bool { return sqlKeywordSet[upper] }
func isSQLFunc(upper string) bool    { return sqlFuncSet[upper] }
