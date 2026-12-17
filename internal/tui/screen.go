package tui

import (
	"bytes"
	"io"
	"strconv"
	"unicode/utf8"
)

const ColorDefault int16 = -1

const (
	AttrNone      uint8 = 0
	AttrBold      uint8 = 1 << 0
	AttrDim       uint8 = 1 << 1
	AttrItalic    uint8 = 1 << 2
	AttrUnderline uint8 = 1 << 3
	AttrReverse   uint8 = 1 << 4
)

// Style specifies 256-color foreground/background and SGR attributes.
type Style struct {
	FG   int16
	BG   int16
	Attr uint8
}

func NewStyle(fg, bg int16, attr uint8) Style {
	return Style{FG: fg, BG: bg, Attr: attr}
}

// Theme defines a high-contrast modern 256-color palette (works on all ANSI terminals).
type Theme struct {
	Base         Style
	TopBar       Style
	TopBarBadge  Style
	TopBarTx     Style
	TopBarTZ     Style
	BottomBar    Style
	KeyCap       Style
	KeyDesc      Style
	Border       Style
	BorderActive Style
	Title        Style
	TitleActive  Style
	TabActive    Style
	TabInactive  Style
	Selected     Style
	SelectedDim  Style
	HeaderCell   Style
	HeaderSort   Style
	RowNum       Style
	RowAlt       Style
	CellNull     Style
	CellNum      Style
	CellBoolTrue Style
	CellBoolFals Style
	CellTime     Style
	MatchHi      Style
	ErrorText    Style
	SuccessText  Style
	WarnText     Style
	ModalBg      Style
	ModalBorder  Style
	PopupBg      Style
	PopupSel     Style
	// SQL syntax highlighting
	SynKeyword  Style
	SynFunc     Style
	SynString   Style
	SynNumber   Style
	SynComment  Style
	SynOperator Style
	SynIdent    Style
	// Sidebar badges
	BadgePK  Style
	BadgeFK  Style
	BadgeUQ  Style
	BadgeDim Style
}

func DefaultTheme() Theme {
	const (
		bgBase    int16 = 234 // deep charcoal
		bgBar     int16 = 236 // slate bar
		bgAlt     int16 = 235 // subtle alternating row
		bgSel     int16 = 24  // rich steel blue
		bgSelDim  int16 = 238 // muted selection
		bgModal   int16 = 235
		bgPopup   int16 = 237
		fgText    int16 = 252 // soft crisp white
		fgBright  int16 = 255
		fgMuted   int16 = 244
		fgDim     int16 = 240
		fgCyan    int16 = 81  // bright cyan
		fgBlue    int16 = 75  // sky blue
		fgGreen   int16 = 114 // sage green
		fgYellow  int16 = 221 // warm gold
		fgOrange  int16 = 215 // amber
		fgMagenta int16 = 176 // orchid
		fgRed     int16 = 203 // coral red
	)
	return Theme{
		Base:         NewStyle(fgText, bgBase, AttrNone),
		TopBar:       NewStyle(fgText, bgBar, AttrNone),
		TopBarBadge:  NewStyle(bgBase, fgCyan, AttrBold),
		TopBarTx:     NewStyle(bgBase, fgOrange, AttrBold),
		TopBarTZ:     NewStyle(bgBase, fgYellow, AttrBold),
		BottomBar:    NewStyle(fgMuted, bgBar, AttrNone),
		KeyCap:       NewStyle(fgCyan, bgBar, AttrBold),
		KeyDesc:      NewStyle(fgText, bgBar, AttrNone),
		Border:       NewStyle(fgDim, bgBase, AttrNone),
		BorderActive: NewStyle(fgCyan, bgBase, AttrBold),
		Title:        NewStyle(fgMuted, bgBase, AttrBold),
		TitleActive:  NewStyle(fgCyan, bgBase, AttrBold),
		TabActive:    NewStyle(fgBright, bgSel, AttrBold),
		TabInactive:  NewStyle(fgMuted, bgBar, AttrNone),
		Selected:     NewStyle(fgBright, bgSel, AttrBold),
		SelectedDim:  NewStyle(fgText, bgSelDim, AttrNone),
		HeaderCell:   NewStyle(fgBright, bgBar, AttrBold),
		HeaderSort:   NewStyle(fgYellow, bgBar, AttrBold),
		RowNum:       NewStyle(fgDim, bgBase, AttrNone),
		RowAlt:       NewStyle(fgText, bgAlt, AttrNone),
		CellNull:     NewStyle(fgDim, bgBase, AttrItalic),
		CellNum:      NewStyle(fgMagenta, bgBase, AttrNone),
		CellBoolTrue: NewStyle(fgGreen, bgBase, AttrBold),
		CellBoolFals: NewStyle(fgRed, bgBase, AttrNone),
		CellTime:     NewStyle(fgYellow, bgBase, AttrNone),
		MatchHi:      NewStyle(bgBase, fgYellow, AttrBold),
		ErrorText:    NewStyle(fgRed, bgBase, AttrBold),
		SuccessText:  NewStyle(fgGreen, bgBase, AttrBold),
		WarnText:     NewStyle(fgOrange, bgBase, AttrBold),
		ModalBg:      NewStyle(fgText, bgModal, AttrNone),
		ModalBorder:  NewStyle(fgCyan, bgModal, AttrBold),
		PopupBg:      NewStyle(fgText, bgPopup, AttrNone),
		PopupSel:     NewStyle(fgBright, bgSel, AttrBold),
		SynKeyword:   NewStyle(fgCyan, bgBase, AttrBold),
		SynFunc:      NewStyle(fgYellow, bgBase, AttrNone),
		SynString:    NewStyle(fgGreen, bgBase, AttrNone),
		SynNumber:    NewStyle(fgMagenta, bgBase, AttrNone),
		SynComment:   NewStyle(fgMuted, bgBase, AttrItalic),
		SynOperator:  NewStyle(fgBlue, bgBase, AttrBold),
		SynIdent:     NewStyle(fgText, bgBase, AttrNone),
		BadgePK:      NewStyle(fgYellow, bgBase, AttrBold),
		BadgeFK:      NewStyle(fgCyan, bgBase, AttrBold),
		BadgeUQ:      NewStyle(fgMagenta, bgBase, AttrNone),
		BadgeDim:     NewStyle(fgMuted, bgBase, AttrNone),
	}
}

// Cell is a single character cell in the double-buffered virtual screen.
type Cell struct {
	Ch    rune
	Style Style
}

// Screen is a zero-flicker double-buffered 2D terminal cell grid.
type Screen struct {
	w, h      int
	front     []Cell
	back      []Cell
	forceFull bool
	cursorVis bool
	cursorX   int
	cursorY   int
	// Cursor shape (DECSCUSR)
	cursorShape     CursorShape
	lastCursorShape CursorShape
	outBuf          bytes.Buffer
	lastFlushNS     int64
}

// CursorShape controls hardware terminal cursor style (DECSCUSR).
type CursorShape uint8

const (
	CursorDefault CursorShape = 0
	CursorBlock   CursorShape = 2
	CursorBar     CursorShape = 6
)

func NewScreen(w, h int) *Screen {
	s := &Screen{}
	s.Resize(w, h)
	return s
}

func (s *Screen) Size() (int, int) {
	return s.w, s.h
}

func (s *Screen) Resize(w, h int) {
	if w < 1 {
		w = 1
	}
	if h < 1 {
		h = 1
	}
	if s.w == w && s.h == h && len(s.back) == w*h {
		return
	}
	s.w = w
	s.h = h
	n := w * h
	s.front = make([]Cell, n)
	s.back = make([]Cell, n)
	s.forceFull = true
}

func (s *Screen) ForceFullRedraw() {
	s.forceFull = true
}

func (s *Screen) Clear(st Style) {
	c := Cell{Ch: ' ', Style: st}
	for i := range s.back {
		s.back[i] = c
	}
}

func sanitizeCellRune(r rune) rune {
	if r == 0 || r < 32 || r == 0x7f || (r >= 0x80 && r <= 0x9f) {
		return ' '
	}
	return r
}

func (s *Screen) SetCell(x, y int, ch rune, st Style) {
	if x < 0 || x >= s.w || y < 0 || y >= s.h {
		return
	}
	s.back[y*s.w+x] = Cell{Ch: sanitizeCellRune(ch), Style: st}
}

func (s *Screen) CellAt(x, y int) Cell {
	if x < 0 || x >= s.w || y < 0 || y >= s.h {
		return Cell{}
	}
	return s.back[y*s.w+x]
}

func (s *Screen) FillRect(x, y, w, h int, ch rune, st Style) {
	if w <= 0 || h <= 0 {
		return
	}
	x0 := maxInt(0, x)
	y0 := maxInt(0, y)
	x1 := minInt(s.w, x+w)
	y1 := minInt(s.h, y+h)
	cell := Cell{Ch: sanitizeCellRune(ch), Style: st}
	for row := y0; row < y1; row++ {
		base := row * s.w
		for col := x0; col < x1; col++ {
			s.back[base+col] = cell
		}
	}
}

// DrawText draws s at (x, y) clipped to maxW columns. Returns number of columns written.
func (s *Screen) DrawText(x, y, maxW int, text string, st Style) int {
	if y < 0 || y >= s.h || maxW <= 0 {
		return 0
	}
	col := 0
	for _, r := range text {
		if col >= maxW {
			break
		}
		r = sanitizeCellRune(r)
		if x+col >= 0 && x+col < s.w {
			s.back[y*s.w+x+col] = Cell{Ch: r, Style: st}
		}
		col++
	}
	return col
}

// DrawTextEllipsis draws text clipped to maxW with trailing '…' when truncated.
func (s *Screen) DrawTextEllipsis(x, y, maxW int, text string, st Style) int {
	if maxW <= 0 || y < 0 || y >= s.h {
		return 0
	}
	rc := utf8.RuneCountInString(text)
	if rc <= maxW {
		return s.DrawText(x, y, maxW, text, st)
	}
	if maxW == 1 {
		s.SetCell(x, y, '…', st)
		return 1
	}
	col := 0
	for _, r := range text {
		if col >= maxW-1 {
			break
		}
		r = sanitizeCellRune(r)
		s.SetCell(x+col, y, r, st)
		col++
	}
	s.SetCell(x+col, y, '…', st)
	return maxW
}

// DrawRightAligned draws text right-aligned inside [x, x+width).
func (s *Screen) DrawRightAligned(x, y, width int, text string, st Style) {
	if width <= 0 || y < 0 || y >= s.h {
		return
	}
	rc := utf8.RuneCountInString(text)
	if rc >= width {
		s.DrawTextEllipsis(x, y, width, text, st)
		return
	}
	pad := width - rc
	s.DrawText(x+pad, y, width-pad, text, st)
}

// DrawBox renders a crisp rounded Unicode border with an optional title & right-side badge.
func (s *Screen) DrawBox(x, y, w, h int, title, rightHint string, borderSt, titleSt Style) {
	if w < 2 || h < 2 {
		return
	}
	s.SetCell(x, y, '╭', borderSt)
	s.SetCell(x+w-1, y, '╮', borderSt)
	s.SetCell(x, y+h-1, '╰', borderSt)
	s.SetCell(x+w-1, y+h-1, '╯', borderSt)

	for col := x + 1; col < x+w-1; col++ {
		s.SetCell(col, y, '─', borderSt)
		s.SetCell(col, y+h-1, '─', borderSt)
	}
	for row := y + 1; row < y+h-1; row++ {
		s.SetCell(x, row, '│', borderSt)
		s.SetCell(x+w-1, row, '│', borderSt)
	}

	avail := w - 4
	if title != "" && avail > 0 {
		label := " " + title + " "
		written := s.DrawTextEllipsis(x+2, y, avail, label, titleSt)
		avail -= written
	}
	if rightHint != "" && avail > 2 {
		rh := " " + rightHint + " "
		rhLen := utf8.RuneCountInString(rh)
		if rhLen <= avail {
			s.DrawText(x+w-2-rhLen, y, rhLen, rh, borderSt)
		}
	}
}

func (s *Screen) ShowCursor(x, y int) {
	s.cursorVis = true
	s.cursorX = x
	s.cursorY = y
}

func (s *Screen) SetCursorShape(shape CursorShape) {
	s.cursorShape = shape
}

func (s *Screen) HideCursor() {
	s.cursorVis = false
}

// Flush computes the minimal diff between back and front buffers and writes a single
// synchronized ANSI frame to w.
func (s *Screen) Flush(w io.Writer) error {
	buf := &s.outBuf
	buf.Reset()

	// Synchronized output begin + hide cursor during diff draw
	buf.WriteString("\x1b[?2026h\x1b[?25l")

	curX, curY := -1, -1
	var curStyle Style
	hasStyle := false

	for y := 0; y < s.h; y++ {
		rowBase := y * s.w
		for x := 0; x < s.w; x++ {
			idx := rowBase + x
			cell := s.back[idx]
			if !s.forceFull && cell == s.front[idx] {
				continue
			}
			s.front[idx] = cell

			if curY != y || curX != x {
				writeMoveCursor(buf, x, y)
			}
			if !hasStyle || cell.Style != curStyle {
				writeSGR(buf, cell.Style)
				curStyle = cell.Style
				hasStyle = true
			}
			ch := sanitizeCellRune(cell.Ch)
			buf.WriteRune(ch)
			curX = x + 1
			curY = y
		}
	}

	s.forceFull = false

	// Position & reveal hardware cursor if requested (e.g. inside SQL editor or modal prompt)
	if s.cursorVis && s.cursorX >= 0 && s.cursorX < s.w && s.cursorY >= 0 && s.cursorY < s.h {
		if s.cursorShape != s.lastCursorShape {
			buf.WriteString("\x1b[")
			buf.WriteString(strconv.Itoa(int(s.cursorShape)))
			buf.WriteString(" q")
			s.lastCursorShape = s.cursorShape
		}
		writeMoveCursor(buf, s.cursorX, s.cursorY)
		buf.WriteString("\x1b[?25h")
	}

	// Synchronized output end
	buf.WriteString("\x1b[?2026l")

	_, err := w.Write(buf.Bytes())
	return err
}

func writeMoveCursor(buf *bytes.Buffer, x, y int) {
	buf.WriteString("\x1b[")
	buf.WriteString(strconv.Itoa(y + 1))
	buf.WriteByte(';')
	buf.WriteString(strconv.Itoa(x + 1))
	buf.WriteByte('H')
}

func writeSGR(buf *bytes.Buffer, st Style) {
	buf.WriteString("\x1b[0")
	if st.Attr&AttrBold != 0 {
		buf.WriteString(";1")
	}
	if st.Attr&AttrDim != 0 {
		buf.WriteString(";2")
	}
	if st.Attr&AttrItalic != 0 {
		buf.WriteString(";3")
	}
	if st.Attr&AttrUnderline != 0 {
		buf.WriteString(";4")
	}
	if st.Attr&AttrReverse != 0 {
		buf.WriteString(";7")
	}
	if st.FG >= 0 {
		buf.WriteString(";38;5;")
		buf.WriteString(strconv.Itoa(int(st.FG)))
	}
	if st.BG >= 0 {
		buf.WriteString(";48;5;")
		buf.WriteString(strconv.Itoa(int(st.BG)))
	}
	buf.WriteByte('m')
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
