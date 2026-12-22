package tui

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"sandb/internal/types"
	"sandb/pkg/sandb"
)

type SortDir uint8

const (
	SortNone SortDir = iota
	SortAsc
	SortDesc
)

// ResultGrid is a high-performance virtualized 2D data table supporting 100k+ rows,
// horizontal column scrolling, sticky headers, in-place column sorting, and live filtering.
type ResultGrid struct {
	Res       *sandb.Result
	colWidths []int
	viewIdx   []int // indices into Res.Rows after filter & sort

	selRow    int
	selCol    int
	scrollRow int
	scrollCol int

	sortCol int
	sortDir SortDir

	Filter    string
	Filtering bool

	// Cached last-render layout for accurate mouse hit-testing
	lastGutterW int
	lastColPos  []colScreenSpan
	lastDataH   int
	lastAvailW  int // width left for columns after the row-number gutter
}

type colScreenSpan struct {
	colIdx int
	startX int
	width  int
}

func NewResultGrid() *ResultGrid {
	return &ResultGrid{sortCol: -1}
}

// SetResult binds a new query result and samples up to 250 rows to size columns in O(1) time.
func (g *ResultGrid) SetResult(res *sandb.Result) {
	g.Res = res
	g.selRow = 0
	g.selCol = 0
	g.scrollRow = 0
	g.scrollCol = 0
	g.sortCol = -1
	g.sortDir = SortNone
	g.Filter = ""
	g.Filtering = false

	if res == nil || len(res.Columns) == 0 {
		g.colWidths = nil
		g.viewIdx = nil
		return
	}

	g.colWidths = make([]int, len(res.Columns))
	for ci, name := range res.Columns {
		w := utf8.RuneCountInString(name) + 2 // room for sort arrow
		if w < 5 {
			w = 5
		}
		if w > 38 {
			w = 38
		}
		g.colWidths[ci] = w
	}

	sampleN := minInt(len(res.Rows), 250)
	for ri := 0; ri < sampleN; ri++ {
		row := res.Rows[ri]
		for ci := 0; ci < len(res.Columns) && ci < len(row); ci++ {
			s := formatGridCell(row[ci])
			w := utf8.RuneCountInString(s)
			if w > g.colWidths[ci] {
				if w > 40 {
					w = 40
				}
				g.colWidths[ci] = w
			}
		}
	}

	g.rebuildView()
}

func (g *ResultGrid) rebuildView() {
	if g.Res == nil {
		g.viewIdx = nil
		return
	}
	n := len(g.Res.Rows)
	needle := strings.ToLower(strings.TrimSpace(g.Filter))
	if cap(g.viewIdx) < n {
		g.viewIdx = make([]int, 0, n)
	} else {
		g.viewIdx = g.viewIdx[:0]
	}

	if needle == "" {
		for i := 0; i < n; i++ {
			g.viewIdx = append(g.viewIdx, i)
		}
	} else {
		for i := 0; i < n; i++ {
			row := g.Res.Rows[i]
			matched := false
			for _, v := range row {
				if strings.Contains(strings.ToLower(formatGridCell(v)), needle) {
					matched = true
					break
				}
			}
			if matched {
				g.viewIdx = append(g.viewIdx, i)
			}
		}
	}

	if g.sortDir != SortNone && g.sortCol >= 0 && g.sortCol < len(g.Res.Columns) {
		col := g.sortCol
		desc := g.sortDir == SortDesc
		rows := g.Res.Rows
		sort.SliceStable(g.viewIdx, func(i, j int) bool {
			var va, vb types.Value
			if col < len(rows[g.viewIdx[i]]) {
				va = rows[g.viewIdx[i]][col]
			}
			if col < len(rows[g.viewIdx[j]]) {
				vb = rows[g.viewIdx[j]][col]
			}
			cmp := types.Compare(va, vb)
			if desc {
				return cmp > 0
			}
			return cmp < 0
		})
	}

	if g.selRow >= len(g.viewIdx) {
		g.selRow = maxInt(0, len(g.viewIdx)-1)
	}
	if g.scrollRow > g.selRow {
		g.scrollRow = g.selRow
	}
}

func (g *ResultGrid) RowCount() int {
	return len(g.viewIdx)
}

func (g *ResultGrid) TotalRows() int {
	if g.Res == nil {
		return 0
	}
	return len(g.Res.Rows)
}

func (g *ResultGrid) ToggleSort(colIdx int) {
	if g.Res == nil || colIdx < 0 || colIdx >= len(g.Res.Columns) {
		return
	}
	if g.sortCol != colIdx {
		g.sortCol = colIdx
		g.sortDir = SortAsc
	} else {
		switch g.sortDir {
		case SortNone:
			g.sortDir = SortAsc
		case SortAsc:
			g.sortDir = SortDesc
		case SortDesc:
			g.sortDir = SortNone
			g.sortCol = -1
		}
	}
	g.rebuildView()
}

func (g *ResultGrid) MoveRow(delta int) {
	if len(g.viewIdx) == 0 {
		return
	}
	g.selRow += delta
	if g.selRow < 0 {
		g.selRow = 0
	}
	if g.selRow >= len(g.viewIdx) {
		g.selRow = len(g.viewIdx) - 1
	}
}

func (g *ResultGrid) MoveCol(delta int) {
	if g.Res == nil || len(g.Res.Columns) == 0 {
		return
	}
	g.selCol += delta
	if g.selCol < 0 {
		g.selCol = 0
	}
	if g.selCol >= len(g.Res.Columns) {
		g.selCol = len(g.Res.Columns) - 1
	}
}

func (g *ResultGrid) ScrollRows(delta int) {
	if len(g.viewIdx) == 0 {
		return
	}
	viewH := g.lastDataH
	if viewH < 1 {
		viewH = 1
	}
	maxScroll := maxInt(0, len(g.viewIdx)-viewH)
	g.scrollRow += delta
	if g.scrollRow < 0 {
		g.scrollRow = 0
	}
	if g.scrollRow > maxScroll {
		g.scrollRow = maxScroll
	}
	// Keep selRow inside the visible viewport so Render does not snap scrollRow back
	if g.selRow < g.scrollRow {
		g.selRow = g.scrollRow
	} else if g.selRow >= g.scrollRow+viewH {
		g.selRow = minInt(len(g.viewIdx)-1, g.scrollRow+viewH-1)
	}
}

// ScrollCols scrolls horizontally by whole columns, stopping once the last column is fully visible.
func (g *ResultGrid) ScrollCols(delta int) {
	if g.Res == nil || len(g.Res.Columns) == 0 || g.lastAvailW <= 0 {
		return
	}
	last := len(g.Res.Columns) - 1

	// Leftmost column from which everything through the last column fits.
	maxScroll := last
	used := g.colWidths[last] + 3
	for maxScroll > 0 && used+g.colWidths[maxScroll-1]+3 <= g.lastAvailW {
		maxScroll--
		used += g.colWidths[maxScroll] + 3
	}
	// If the pane was widened after scrolling, don't jump backwards.
	maxScroll = maxInt(maxScroll, g.scrollCol)
	g.scrollCol = minInt(maxInt(0, g.scrollCol+delta), maxScroll)

	// Keep selCol inside the visible viewport so Render does not snap scrollCol back
	lastVisible := g.scrollCol
	used = g.colWidths[lastVisible] + 3
	for lastVisible < last && used+g.colWidths[lastVisible+1]+3 <= g.lastAvailW {
		lastVisible++
		used += g.colWidths[lastVisible] + 3
	}
	g.selCol = minInt(maxInt(g.selCol, g.scrollCol), lastVisible)
}

func (g *ResultGrid) SelectedRowData() (int, sandb.Row, bool) {
	if g.Res == nil || g.selRow < 0 || g.selRow >= len(g.viewIdx) {
		return 0, nil, false
	}
	origIdx := g.viewIdx[g.selRow]
	return origIdx, g.Res.Rows[origIdx], true
}

func (g *ResultGrid) Render(sc *Screen, th Theme, x, y, w, h int, focused bool) {
	if w <= 0 || h <= 0 {
		return
	}
	sc.FillRect(x, y, w, h, ' ', th.Base)
	g.lastColPos = g.lastColPos[:0]

	if g.Res == nil || len(g.Res.Columns) == 0 {
		return
	}

	curY := y
	remH := h
	if g.Filtering || g.Filter != "" {
		fSt := th.TopBar
		if g.Filtering {
			fSt = th.Selected
		}
		sc.FillRect(x, curY, w, 1, ' ', fSt)
		prompt := fmt.Sprintf("Filter: %s", g.Filter)
		if g.Filtering {
			prompt += "▏"
		}
		matchInfo := fmt.Sprintf(" (%d/%d rows) ", len(g.viewIdx), len(g.Res.Rows))
		sc.DrawTextEllipsis(x+1, curY, maxInt(1, w-len(matchInfo)-2), prompt, fSt)
		sc.DrawRightAligned(x+w-len(matchInfo)-1, curY, len(matchInfo), matchInfo, fSt)
		curY++
		remH--
	}
	if remH < 2 {
		return
	}

	// Row number gutter width (minimum 2 digits for crisp padding & alignment with SQL Editor)
	maxRowNum := maxInt(len(g.Res.Rows), 99)
	gutterDigits := len(fmt.Sprintf("%d", maxRowNum))
	gutterW := gutterDigits + 2 // " # │"
	g.lastGutterW = gutterW
	availW := w - gutterW
	g.lastAvailW = availW
	if availW < 4 {
		return
	}

	// Ensure horizontal scroll keeps selCol visible
	if g.selCol < g.scrollCol {
		g.scrollCol = g.selCol
	}
	for {
		used := 0
		fits := false
		for ci := g.scrollCol; ci < len(g.Res.Columns); ci++ {
			cw := g.colWidths[ci] + 3 // " val │"
			if ci == g.selCol && (used == 0 || used+cw <= availW) {
				fits = true
				break
			}
			used += cw
			if used >= availW {
				break
			}
		}
		if fits || g.scrollCol >= g.selCol {
			break
		}
		g.scrollCol++
	}

	// Build visible column spans
	cx := x + gutterW
	for ci := g.scrollCol; ci < len(g.Res.Columns); ci++ {
		remW := (x + w) - cx
		if remW < 4 {
			break
		}
		cw := g.colWidths[ci]
		if cw+2 > remW {
			cw = remW - 2
		}
		if cw < 2 {
			break
		}
		g.lastColPos = append(g.lastColPos, colScreenSpan{colIdx: ci, startX: cx, width: cw})
		cx += cw + 3 // 1 left pad + cw + 1 right pad + 1 separator '│'
	}

	// 1. Sticky Header Row
	headerY := curY
	sc.FillRect(x, headerY, w, 1, ' ', th.HeaderCell)
	hdrSepSt := th.Border
	hdrSepSt.BG = th.HeaderCell.BG
	sc.DrawRightAligned(x, headerY, gutterDigits, "#", th.HeaderCell)
	sc.SetCell(x+gutterDigits+1, headerY, '│', hdrSepSt)
	for _, span := range g.lastColPos {
		name := g.Res.Columns[span.colIdx]
		st := th.HeaderCell
		if g.sortCol == span.colIdx && g.sortDir != SortNone {
			st = th.HeaderSort
			if g.sortDir == SortAsc {
				name += " ▲"
			} else {
				name += " ▼"
			}
		}
		sc.DrawTextEllipsis(span.startX+1, headerY, span.width, name, st)
		sepX := span.startX + span.width + 2
		if sepX < x+w {
			sc.SetCell(sepX, headerY, '│', hdrSepSt)
		}
	}

	// Horizontal scroll indicators on header
	if g.scrollCol > 0 {
		sc.SetCell(x+gutterW, headerY, '◀', th.HeaderSort)
	}
	if len(g.lastColPos) > 0 && g.lastColPos[len(g.lastColPos)-1].colIdx < len(g.Res.Columns)-1 {
		sc.SetCell(x+w-1, headerY, '▶', th.HeaderSort)
	}

	// 2. Data Viewport Rows
	dataY := headerY + 1
	dataH := remH - 1
	if dataH <= 0 {
		g.lastDataH = 0
		return
	}
	g.lastDataH = dataH

	if len(g.viewIdx) == 0 {
		msg := "(0 rows)"
		if g.Filter != "" {
			msg = "(0 matching rows — press Esc to clear filter)"
		}
		sc.DrawTextEllipsis(x+gutterW+1, dataY, availW-2, msg, th.BadgeDim)
		return
	}

	if g.selRow < 0 {
		g.selRow = 0
	} else if g.selRow >= len(g.viewIdx) {
		g.selRow = len(g.viewIdx) - 1
	}
	if g.selRow < g.scrollRow {
		g.scrollRow = g.selRow
	} else if g.selRow >= g.scrollRow+dataH {
		g.scrollRow = g.selRow - dataH + 1
	}
	if maxScroll := maxInt(0, len(g.viewIdx)-dataH); g.scrollRow > maxScroll {
		g.scrollRow = maxScroll
	}

	for vy := 0; vy < dataH; vy++ {
		vRow := g.scrollRow + vy
		if vRow >= len(g.viewIdx) {
			break
		}
		origIdx := g.viewIdx[vRow]
		row := g.Res.Rows[origIdx]
		ry := dataY + vy
		isSelRow := vRow == g.selRow

		rowBgSt := th.Base
		if vRow%2 == 1 {
			rowBgSt = th.RowAlt
		}
		if isSelRow {
			rowBgSt = th.SelectedDim
		}
		sc.FillRect(x, ry, w, 1, ' ', rowBgSt)

		// Row number
		rnSt := th.RowNum
		rnSt.BG = rowBgSt.BG
		if isSelRow && focused {
			rnSt = th.TitleActive
			rnSt.BG = rowBgSt.BG
		}
		sc.DrawRightAligned(x, ry, gutterDigits, fmt.Sprintf("%d", origIdx+1), rnSt)
		sepSt := th.Border
		sepSt.BG = rowBgSt.BG
		sc.SetCell(x+gutterDigits+1, ry, '│', sepSt)

		for _, span := range g.lastColPos {
			var v types.Value
			if span.colIdx < len(row) {
				v = row[span.colIdx]
			}
			isSelCell := isSelRow && span.colIdx == g.selCol && focused

			cellSt := cellStyleForValue(v, th)
			cellSt.BG = rowBgSt.BG
			if isSelCell {
				cellSt = th.Selected
				sc.FillRect(span.startX, ry, span.width+2, 1, ' ', cellSt)
			}

			txt := formatGridCell(v)
			if v.Type == types.TypeInt || v.Type == types.TypeFloat {
				sc.DrawRightAligned(span.startX+1, ry, span.width, txt, cellSt)
			} else {
				sc.DrawTextEllipsis(span.startX+1, ry, span.width, txt, cellSt)
			}
			sepX := span.startX + span.width + 2
			if sepX < x+w {
				sc.SetCell(sepX, ry, '│', sepSt)
			}
		}
	}
}

// HitTest translates screen coordinates relative to the grid interior (x, y) into:
//   - isHeader: true if user clicked the column header row (returns colIdx)
//   - rowIdx: virtual row index in viewIdx (-1 if none)
//   - colIdx: column index (-1 if none)
func (g *ResultGrid) HitTest(absX, relY int) (isHeader bool, rowIdx, colIdx int) {
	rowIdx, colIdx = -1, -1
	if g.Res == nil || len(g.Res.Columns) == 0 {
		return false, -1, -1
	}
	if g.Filtering || g.Filter != "" {
		relY--
	}
	if relY < 0 {
		return false, -1, -1
	}

	for _, span := range g.lastColPos {
		if absX >= span.startX && absX <= span.startX+span.width+2 {
			colIdx = span.colIdx
			break
		}
	}

	if relY == 0 {
		return true, -1, colIdx
	}
	vr := g.scrollRow + (relY - 1)
	if vr >= 0 && vr < len(g.viewIdx) {
		rowIdx = vr
	}
	return false, rowIdx, colIdx
}

func formatGridCell(v types.Value) string {
	if v.IsNull() {
		return "NULL"
	}
	return v.String()
}

func cellStyleForValue(v types.Value, th Theme) Style {
	switch v.Type {
	case types.TypeNull:
		return th.CellNull
	case types.TypeInt, types.TypeFloat:
		return th.CellNum
	case types.TypeBool:
		if v.AsBool() {
			return th.CellBoolTrue
		}
		return th.CellBoolFals
	case types.TypeTimestamp, types.TypeTimestamptz:
		return th.CellTime
	default:
		return th.Base
	}
}
