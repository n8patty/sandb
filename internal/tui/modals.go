package tui

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf8"

	"sandb/pkg/sandb"
)

type ModalKind uint8

const (
	ModalNone ModalKind = iota
	ModalHelp
	ModalHistory
	ModalExport
	ModalTimezone
	ModalRowInspect
)

var presetTimezones = []string{
	"UTC",
	"LOCAL",
	"America/New_York",
	"America/Chicago",
	"America/Denver",
	"America/Phoenix",
	"America/Los_Angeles",
	"Europe/London",
	"Europe/Berlin",
	"Asia/Tokyo",
	"Australia/Sydney",
}

var exportFormats = []struct {
	Label string
	Key   string
	Ext   string
}{
	{"CSV (RFC 4180)", "csv", ".csv"},
	{"JSON (Compact)", "json", ".json"},
	{"JSON (Pretty)", "json-pretty", ".json"},
	{"JSON Lines (NDJSON)", "jsonl", ".jsonl"},
	{"Full DB Snapshot (JSON)", "db-json", ".json"},
}

func (a *App) renderModal(sc *Screen) {
	switch a.modal {
	case ModalHelp:
		a.renderHelpModal(sc)
	case ModalHistory:
		a.renderHistoryModal(sc)
	case ModalExport:
		a.renderExportModal(sc)
	case ModalTimezone:
		a.renderTimezoneModal(sc)
	case ModalRowInspect:
		a.renderRowInspectModal(sc)
	}
}

func (a *App) handleModalKey(ev Event) {
	switch a.modal {
	case ModalHelp:
		if ev.Key == KeyEsc || ev.Key == KeyCtrlC || ev.Key == KeyEnter || ev.Key == KeyF1 || (ev.Key == KeyRune && (ev.Rune == 'q' || ev.Rune == '?')) {
			a.modal = ModalNone
		} else if ev.Key == KeyDown || (ev.Key == KeyRune && ev.Rune == 'j') {
			a.modalScroll++
		} else if ev.Key == KeyUp || (ev.Key == KeyRune && ev.Rune == 'k') {
			if a.modalScroll > 0 {
				a.modalScroll--
			}
		} else if ev.Key == KeyPgDn {
			a.modalScroll += 10
		} else if ev.Key == KeyPgUp {
			a.modalScroll = maxInt(0, a.modalScroll-10)
		}

	case ModalHistory:
		switch ev.Key {
		case KeyEsc, KeyCtrlC:
			a.modal = ModalNone
		case KeyUp:
			if a.modalSel > 0 {
				a.modalSel--
			}
		case KeyDown:
			if a.modalSel+1 < len(a.filteredHistory()) {
				a.modalSel++
			}
		case KeyPgUp:
			a.modalSel = maxInt(0, a.modalSel-10)
		case KeyPgDn:
			fh := a.filteredHistory()
			a.modalSel = minInt(maxInt(0, len(fh)-1), a.modalSel+10)
		case KeyBackspace:
			if len(a.modalInput) > 0 {
				r := []rune(a.modalInput)
				a.modalInput = string(r[:len(r)-1])
				a.modalSel = 0
			}
		case KeyEnter:
			fh := a.filteredHistory()
			if a.modalSel >= 0 && a.modalSel < len(fh) {
				a.activeTab().Editor.SetText(fh[a.modalSel])
				a.focus = FocusEditor
			}
			a.modal = ModalNone
		case KeyRune:
			a.modalInput += string(ev.Rune)
			a.modalSel = 0
		}

	case ModalTimezone:
		switch ev.Key {
		case KeyEsc, KeyCtrlC:
			a.modal = ModalNone
		case KeyUp:
			if a.modalSel > 0 {
				a.modalSel--
			}
		case KeyDown:
			zones := a.filteredZones()
			if a.modalSel+1 < len(zones) {
				a.modalSel++
			}
		case KeyPgUp:
			a.modalSel = maxInt(0, a.modalSel-10)
		case KeyPgDn:
			zones := a.filteredZones()
			a.modalSel = minInt(maxInt(0, len(zones)-1), a.modalSel+10)
		case KeyBackspace:
			if len(a.modalInput) > 0 {
				r := []rune(a.modalInput)
				a.modalInput = string(r[:len(r)-1])
				a.modalSel = 0
			}
		case KeyEnter:
			zones := a.filteredZones()
			chosen := strings.TrimSpace(a.modalInput)
			if a.modalSel >= 0 && a.modalSel < len(zones) {
				chosen = zones[a.modalSel]
			}
			if chosen != "" {
				a.applyTimezone(chosen)
			}
			a.modal = ModalNone
		case KeyRune:
			a.modalInput += string(ev.Rune)
			a.modalSel = 0
		}

	case ModalExport:
		switch ev.Key {
		case KeyEsc, KeyCtrlC:
			a.modal = ModalNone
		case KeyUp:
			if a.modalSel > 0 {
				a.modalSel--
				a.updateExportExt()
			}
		case KeyDown:
			if a.modalSel+1 < len(exportFormats) {
				a.modalSel++
				a.updateExportExt()
			}
		case KeyBackspace:
			if len(a.modalInput) > 0 {
				r := []rune(a.modalInput)
				a.modalInput = string(r[:len(r)-1])
			}
		case KeyCtrlU:
			a.modalInput = ""
		case KeyEnter:
			path := strings.TrimSpace(a.modalInput)
			sel := minInt(maxInt(a.modalSel, 0), len(exportFormats)-1)
			if path != "" {
				a.executeExport(exportFormats[sel].Key, path)
			}
			a.modal = ModalNone
		case KeyRune:
			a.modalInput += string(ev.Rune)
		}

	case ModalRowInspect:
		tab := a.activeTab()
		switch ev.Key {
		case KeyEsc, KeyCtrlC, KeyEnter:
			a.modal = ModalNone
		case KeyUp:
			if a.modalScroll > 0 {
				a.modalScroll--
			}
		case KeyDown:
			a.modalScroll++
		case KeyPgUp:
			a.modalScroll = maxInt(0, a.modalScroll-10)
		case KeyPgDn:
			a.modalScroll += 10
		case KeyLeft:
			tab.Grid.MoveRow(-1)
			a.modalScroll = 0
		case KeyRight:
			tab.Grid.MoveRow(1)
			a.modalScroll = 0
		case KeyRune:
			switch ev.Rune {
			case 'q', 'v':
				a.modal = ModalNone
			case 'j':
				a.modalScroll++
			case 'k':
				if a.modalScroll > 0 {
					a.modalScroll--
				}
			case 'n':
				tab.Grid.MoveRow(1)
				a.modalScroll = 0
			case 'p':
				tab.Grid.MoveRow(-1)
				a.modalScroll = 0
			}
		}
	}
}

func (a *App) updateExportExt() {
	if a.modalSel < 0 || a.modalSel >= len(exportFormats) {
		return
	}
	ext := exportFormats[a.modalSel].Ext
	cur := strings.TrimSpace(a.modalInput)
	if cur == "" {
		a.modalInput = "export" + ext
		return
	}
	base := strings.TrimSuffix(cur, filepath.Ext(cur))
	a.modalInput = base + ext
}

func (a *App) executeExport(formatKey, path string) {
	tab := a.activeTab()
	if formatKey == "db-json" {
		f, err := os.Create(path)
		if err != nil {
			tab.ErrMsg = fmt.Sprintf("Export failed: %v", err)
			return
		}
		err = a.db.ExportJSON(f, true)
		closeErr := f.Close()
		if err != nil {
			tab.ErrMsg = fmt.Sprintf("Export failed: %v", err)
			return
		}
		if closeErr != nil {
			tab.ErrMsg = fmt.Sprintf("Export close failed: %v", closeErr)
			return
		}
		tab.ErrMsg = ""
		tab.StatusMsg = fmt.Sprintf("Exported full database JSON snapshot to %s", path)
		return
	}

	res := tab.Grid.Res
	if res == nil || len(res.Columns) == 0 {
		tab.ErrMsg = "No query result to export"
		return
	}
	f, err := os.Create(path)
	if err != nil {
		tab.ErrMsg = fmt.Sprintf("Export failed: %v", err)
		return
	}
	switch formatKey {
	case "csv":
		err = res.WriteCSV(f)
	case "json":
		err = res.WriteJSON(f)
	case "json-pretty":
		err = res.WriteJSONIndent(f)
	case "jsonl":
		err = res.WriteJSONLines(f)
	}
	closeErr := f.Close()
	if err != nil {
		tab.ErrMsg = fmt.Sprintf("Export failed: %v", err)
		return
	}
	if closeErr != nil {
		tab.ErrMsg = fmt.Sprintf("Export close failed: %v", closeErr)
		return
	}
	tab.ErrMsg = ""
	tab.StatusMsg = fmt.Sprintf("Exported %d rows (%s) to %s", len(res.Rows), formatKey, path)
}

func (a *App) filteredHistory() []string {
	needle := strings.ToLower(strings.TrimSpace(a.modalInput))
	var out []string
	// Most recent first
	for i := len(a.history) - 1; i >= 0; i-- {
		q := a.history[i]
		if needle == "" || strings.Contains(strings.ToLower(q), needle) {
			out = append(out, q)
		}
	}
	return out
}

func (a *App) filteredZones() []string {
	needle := strings.ToLower(strings.TrimSpace(a.modalInput))
	var out []string
	for _, z := range presetTimezones {
		if needle == "" || strings.Contains(strings.ToLower(z), needle) {
			out = append(out, z)
		}
	}
	if needle != "" && len(out) == 0 {
		out = append(out, strings.TrimSpace(a.modalInput))
	}
	return out
}

func (a *App) renderHelpModal(sc *Screen) {
	sw, sh := sc.Size()
	mw := maxInt(4, minInt(78, sw-4))
	mh := maxInt(4, minInt(28, sh-2))
	if mw > sw {
		mw = sw
	}
	if mh > sh {
		mh = sh
	}
	mx := (sw - mw) / 2
	my := (sh - mh) / 2

	sc.FillRect(mx, my, mw, mh, ' ', a.theme.ModalBg)
	sc.DrawBox(mx, my, mw, mh, "sandb TUI — Keyboard & Mouse Shortcuts", "Esc to close", a.theme.ModalBorder, a.theme.TitleActive)

	lines := []struct {
		key  string
		desc string
		hdr  bool
	}{
		{"GLOBAL", "", true},
		{"F8 / Ctrl-E / Alt-Enter", "Execute SQL in active query tab", false},
		{"F6 / F7", "Run EXPLAIN / EXPLAIN ANALYZE on current SQL", false},
		{"F2 / Shift-Tab", "Cycle focus: Schema Sidebar → SQL Editor → Results", false},
		{"Ctrl/Alt+↑↓ / Drag", "Resize SQL Editor & Results panes (+ / - outside Editor)", false},
		{"Alt+←→ / [ ] / Drag", "Resize Schema Sidebar width (Ctrl-B toggle sidebar)", false},
		{"Ctrl-W h/j/k/l", "Go to pane left/down/up/right (w/W next/prev, p last)", false},
		{"Ctrl-T / Ctrl-W c", "New query tab / Close current tab (Alt-1..9 switch)", false},
		{"F3 / Ctrl-H", "Fuzzy-search persistent query history (Ctrl-R outside Editor)", false},
		{"Ctrl-S", "Export results or full DB (CSV, JSON, JSON-Pretty, JSONL)", false},
		{"F4 / Ctrl-G", "Switch active session timezone (SET TIME ZONE)", false},
		{"F1 / Ctrl-Q", "Toggle Help / Quit TUI", false},
		{"", "", false},
		{"SCHEMA SIDEBAR", "", true},
		{"Enter / Click", "Preview table rows (SELECT * FROM tbl LIMIT 500)", false},
		{"Space / Left / Right", "Expand or collapse table columns (PK/FK/UQ badges)", false},
		{"d / i / c", "DESCRIBE table / SHOW INDEXES / SHOW CONSTRAINTS", false},
		{"s / /", "Insert SELECT template into Editor / Fuzzy filter tables", false},
		{"", "", false},
		{"SQL EDITOR (VIM MODE)", "", true},
		{"i / I / a / A / o / O", "Enter Insert mode (Esc or Ctrl-C returns to Normal)", false},
		{"h j k l / w W b B e E", "Motions (+ 0 ^ $ gg G { } % f/F/t/T ; , Ctrl-D/U)", false},
		{"d / c / y / > / < + mov", "Operators: dd cc yy >> << D C Y x X r ~ J p P", false},
		{"iw aw i' a' i\" i( a(", "Text objects with d/c/y/v (e.g. ci' di( ciw)", false},
		{"v / V / u / Ctrl-R / .", "Visual / V-Line (u/U case) / Undo / Redo / Dot-repeat", false},
		{"/ ? n N * #", "In-buffer search & word match", false},
		{":%s/old/new/g", "Replace, Vim regex (:s line, V then : selection, & again)", false},
		{"  flags g c i n", "All on line / confirm each (y n a q l) / no case / count", false},
		{"Tab / Ctrl-N / Ctrl-P", "Insert mode schema-aware autocomplete (Ctrl-W del word)", false},
		{"", "", false},
		{"RESULTS GRID", "", true},
		{"Arrows / hjkl / PgUp/Dn", "Virtual scroll rows & horizontal columns", false},
		{"Shift+Wheel / Tilt", "Scroll horizontally (also in EXPLAIN & JSON views)", false},
		{"Enter / v / Double-Click", "Open Row Inspector modal (n/p steps rows)", false},
		{"o / Click Header", "Sort column ASC / DESC / None in-place", false},
		{"/ / 1 / 2 / 3", "Live filter rows / Switch Data, EXPLAIN, JSON views", false},
	}

	viewH := mh - 2
	if viewH <= 0 || mw <= 4 {
		return
	}
	maxScroll := maxInt(0, len(lines)-viewH)
	if a.modalScroll > maxScroll {
		a.modalScroll = maxScroll
	}
	keyW := minInt(25, maxInt(6, (mw-6)/2))
	descW := mw - keyW - 6
	for i := 0; i < viewH && a.modalScroll+i < len(lines); i++ {
		ln := lines[a.modalScroll+i]
		ry := my + 1 + i
		if ln.hdr {
			sc.DrawTextEllipsis(mx+2, ry, mw-4, ln.key, a.theme.TitleActive)
		} else if ln.key != "" {
			sc.DrawTextEllipsis(mx+3, ry, keyW, ln.key, a.theme.KeyCap)
			if descW > 0 {
				sc.DrawTextEllipsis(mx+4+keyW, ry, descW, ln.desc, a.theme.ModalBg)
			}
		}
	}
}

func (a *App) renderHistoryModal(sc *Screen) {
	sw, sh := sc.Size()
	mw := maxInt(4, minInt(90, sw-4))
	mh := maxInt(4, minInt(24, sh-2))
	if mw > sw {
		mw = sw
	}
	if mh > sh {
		mh = sh
	}
	mx := (sw - mw) / 2
	my := (sh - mh) / 2

	fh := a.filteredHistory()
	sc.FillRect(mx, my, mw, mh, ' ', a.theme.ModalBg)
	sc.DrawBox(mx, my, mw, mh, "Query History (Enter to load)", fmt.Sprintf("%d matches", len(fh)), a.theme.ModalBorder, a.theme.TitleActive)
	if mw <= 4 || mh <= 3 {
		return
	}

	// Search bar
	searchY := my + 1
	sc.FillRect(mx+1, searchY, mw-2, 1, ' ', a.theme.TopBar)
	prompt := "Search: " + a.modalInput
	sc.DrawTextEllipsis(mx+2, searchY, mw-4, prompt, a.theme.TopBar)
	sc.SetCursorShape(CursorBar)
	sc.ShowCursor(minInt(mx+mw-2, mx+2+utf8.RuneCountInString(prompt)), searchY)

	listY := my + 2
	listH := mh - 3
	if listH <= 0 {
		return
	}
	if len(fh) == 0 {
		sc.DrawTextEllipsis(mx+2, listY, mw-4, "(no matching history entries)", a.theme.BadgeDim)
		return
	}
	if a.modalSel < 0 {
		a.modalSel = 0
	}
	if a.modalSel >= len(fh) {
		a.modalSel = len(fh) - 1
	}
	start := 0
	if a.modalSel >= listH {
		start = a.modalSel - listH + 1
	}
	for i := 0; i < listH && start+i < len(fh); i++ {
		idx := start + i
		ry := listY + i
		st := a.theme.ModalBg
		if idx == a.modalSel {
			st = a.theme.Selected
			sc.FillRect(mx+1, ry, mw-2, 1, ' ', st)
		}
		oneLine := strings.Join(strings.Fields(fh[idx]), " ")
		sc.DrawTextEllipsis(mx+2, ry, mw-4, oneLine, st)
	}
}

func (a *App) renderTimezoneModal(sc *Screen) {
	sw, sh := sc.Size()
	mw := maxInt(4, minInt(56, sw-4))
	mh := maxInt(4, minInt(18, sh-2))
	if mw > sw {
		mw = sw
	}
	if mh > sh {
		mh = sh
	}
	mx := (sw - mw) / 2
	my := (sh - mh) / 2

	zones := a.filteredZones()
	sc.FillRect(mx, my, mw, mh, ' ', a.theme.ModalBg)
	sc.DrawBox(mx, my, mw, mh, "Set Session Timezone", "Active: "+a.timezone, a.theme.ModalBorder, a.theme.TitleActive)
	if mw <= 4 || mh <= 3 {
		return
	}

	searchY := my + 1
	sc.FillRect(mx+1, searchY, mw-2, 1, ' ', a.theme.TopBar)
	prompt := "Zone/Offset: " + a.modalInput
	sc.DrawTextEllipsis(mx+2, searchY, mw-4, prompt, a.theme.TopBar)
	sc.SetCursorShape(CursorBar)
	sc.ShowCursor(minInt(mx+mw-2, mx+2+utf8.RuneCountInString(prompt)), searchY)

	listY := my + 2
	listH := mh - 3
	if listH <= 0 || len(zones) == 0 {
		return
	}
	if a.modalSel < 0 {
		a.modalSel = 0
	}
	if a.modalSel >= len(zones) {
		a.modalSel = len(zones) - 1
	}
	start := 0
	if a.modalSel >= listH {
		start = a.modalSel - listH + 1
	}
	for i := 0; i < listH && start+i < len(zones); i++ {
		idx := start + i
		ry := listY + i
		st := a.theme.ModalBg
		if idx == a.modalSel {
			st = a.theme.Selected
			sc.FillRect(mx+1, ry, mw-2, 1, ' ', st)
		}
		mark := "  "
		if strings.EqualFold(zones[idx], a.timezone) {
			mark = "● "
		}
		sc.DrawTextEllipsis(mx+2, ry, mw-4, mark+zones[idx], st)
	}
}

func (a *App) renderExportModal(sc *Screen) {
	sw, sh := sc.Size()
	mw := maxInt(4, minInt(64, sw-4))
	mh := maxInt(4, minInt(13, sh-2))
	if mw > sw {
		mw = sw
	}
	if mh > sh {
		mh = sh
	}
	mx := (sw - mw) / 2
	my := (sh - mh) / 2

	sc.FillRect(mx, my, mw, mh, ' ', a.theme.ModalBg)
	sc.DrawBox(mx, my, mw, mh, "Export Query Result / Database", "Enter to write", a.theme.ModalBorder, a.theme.TitleActive)
	if mw <= 6 || mh <= 4 {
		return
	}

	if a.modalSel < 0 {
		a.modalSel = 0
	} else if a.modalSel >= len(exportFormats) {
		a.modalSel = len(exportFormats) - 1
	}

	// Pin output path input strictly inside bottom of the modal box so it never overflows on small screens
	inputY := my + mh - 2
	pathY := inputY - 1
	maxFmtY := pathY - 1
	if mh >= 12 {
		pathY = my + 8
		inputY = my + 9
		maxFmtY = pathY - 1
	}

	if my+1 < pathY {
		sc.DrawTextEllipsis(mx+2, my+1, mw-4, "Select Format (Up/Down):", a.theme.Title)
	}
	fmtStart := 0
	availFmt := maxInt(0, maxFmtY-(my+2)+1)
	if availFmt > 0 && a.modalSel >= availFmt {
		fmtStart = a.modalSel - availFmt + 1
	}
	for i := 0; i < availFmt && fmtStart+i < len(exportFormats); i++ {
		idx := fmtStart + i
		ef := exportFormats[idx]
		ry := my + 2 + i
		st := a.theme.ModalBg
		prefix := "  ○ "
		if idx == a.modalSel {
			st = a.theme.Selected
			prefix = "  ● "
			sc.FillRect(mx+1, ry, mw-2, 1, ' ', st)
		}
		sc.DrawTextEllipsis(mx+2, ry, mw-4, prefix+ef.Label, st)
	}

	if pathY > my {
		sc.DrawTextEllipsis(mx+2, pathY, mw-4, "Output File Path:", a.theme.Title)
	}
	sc.FillRect(mx+2, inputY, mw-4, 1, ' ', a.theme.TopBar)
	sc.DrawTextEllipsis(mx+3, inputY, mw-6, a.modalInput, a.theme.TopBar)
	sc.SetCursorShape(CursorBar)
	sc.ShowCursor(minInt(mx+mw-3, mx+3+utf8.RuneCountInString(a.modalInput)), inputY)
}

func (a *App) renderRowInspectModal(sc *Screen) {
	tab := a.activeTab()
	origIdx, row, ok := tab.Grid.SelectedRowData()
	if !ok || tab.Grid.Res == nil {
		a.modal = ModalNone
		return
	}

	sw, sh := sc.Size()
	mw := maxInt(4, minInt(96, sw-4))
	mh := maxInt(4, minInt(sh-4, maxInt(12, len(tab.Grid.Res.Columns)+4)))
	if mw > sw {
		mw = sw
	}
	if mh > sh {
		mh = sh
	}
	mx := (sw - mw) / 2
	my := (sh - mh) / 2

	title := fmt.Sprintf("Row #%d Inspector (%d/%d)", origIdx+1, tab.Grid.selRow+1, tab.Grid.RowCount())
	sc.FillRect(mx, my, mw, mh, ' ', a.theme.ModalBg)
	sc.DrawBox(mx, my, mw, mh, title, "←/→ prev/next row | Esc close", a.theme.ModalBorder, a.theme.TitleActive)
	if mw <= 10 || mh <= 2 {
		return
	}

	colNameW := 12
	for _, c := range tab.Grid.Res.Columns {
		if l := utf8.RuneCountInString(c); l > colNameW {
			colNameW = l
		}
	}
	if colNameW > mw/3 {
		colNameW = maxInt(2, mw/3)
	}
	valW := mw - colNameW - 7
	if valW < 1 {
		valW = 1
	}

	type kvLine struct {
		col  string
		val  string
		st   Style
		cont bool
	}
	var wrapped []kvLine
	for ci, colName := range tab.Grid.Res.Columns {
		var v sandb.Value
		if ci < len(row) {
			v = row[ci]
		}
		txt := formatGridCell(v)
		st := cellStyleForValue(v, a.theme)
		st.BG = a.theme.ModalBg.BG
		chunks := wrapRunes(txt, valW)
		for li, ch := range chunks {
			wrapped = append(wrapped, kvLine{
				col:  colName,
				val:  ch,
				st:   st,
				cont: li > 0,
			})
		}
	}

	viewH := mh - 2
	maxScroll := maxInt(0, len(wrapped)-viewH)
	if a.modalScroll > maxScroll {
		a.modalScroll = maxScroll
	}
	for i := 0; i < viewH && a.modalScroll+i < len(wrapped); i++ {
		ln := wrapped[a.modalScroll+i]
		ry := my + 1 + i
		if !ln.cont {
			sc.DrawRightAligned(mx+2, ry, colNameW, ln.col, a.theme.TitleActive)
			sc.DrawText(mx+2+colNameW, ry, 3, " │ ", a.theme.ModalBorder)
		} else {
			sc.DrawText(mx+2+colNameW, ry, 3, " │ ", a.theme.ModalBorder)
		}
		sc.DrawText(mx+5+colNameW, ry, valW, ln.val, ln.st)
	}
}

func wrapRunes(s string, width int) []string {
	if width <= 0 {
		return []string{s}
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	var out []string
	for _, para := range strings.Split(s, "\n") {
		rs := []rune(para)
		if len(rs) == 0 {
			out = append(out, "")
			continue
		}
		for len(rs) > width {
			out = append(out, string(rs[:width]))
			rs = rs[width:]
		}
		out = append(out, string(rs))
	}
	if len(out) == 0 {
		return []string{""}
	}
	return out
}
