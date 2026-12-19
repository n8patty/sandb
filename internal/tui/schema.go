package tui

import (
	"fmt"
	"strings"

	"sandb/pkg/sandb"
)

type ColumnMeta struct {
	Name     string
	Type     string
	Nullable bool
	PK       bool
	AutoInc  bool
	Unique   bool
	FK       bool
	Default  string
}

type TableMeta struct {
	Name     string
	EstRows  int64
	Indexes  int
	Columns  []ColumnMeta
	Expanded bool
}

type treeEntry struct {
	isCol    bool
	tableIdx int
	colIdx   int
}

// SchemaTree manages the collapsible, filterable left-pane database schema browser.
type SchemaTree struct {
	Tables    []TableMeta
	Filter    string
	Filtering bool
	entries   []treeEntry
	sel       int
	scroll    int
	lastListH int
}

// LoadSchema introspects all tables, columns, and FK constraints via sess while
// preserving previously expanded table nodes.
func (st *SchemaTree) Load(sess *sandb.Session) error {
	expanded := make(map[string]bool, len(st.Tables))
	for _, tm := range st.Tables {
		if tm.Expanded {
			expanded[strings.ToLower(tm.Name)] = true
		}
	}

	// Collect FK column sets per table in one query
	fkCols := make(map[string]map[string]bool)
	if rCons, err := sess.Query("SHOW CONSTRAINTS"); err == nil {
		for _, row := range rCons.Rows {
			if len(row) >= 4 && row[2].AsText() == "FOREIGN KEY" {
				tname := strings.ToLower(row[1].AsText())
				def := row[3].AsText()
				if lp := strings.IndexByte(def, '('); lp >= 0 {
					if rp := strings.IndexByte(def[lp+1:], ')'); rp >= 0 {
						colsPart := def[lp+1 : lp+1+rp]
						if fkCols[tname] == nil {
							fkCols[tname] = make(map[string]bool)
						}
						for _, c := range strings.Split(colsPart, ",") {
							fkCols[tname][strings.ToLower(strings.TrimSpace(c))] = true
						}
					}
				}
			}
		}
	}

	rTbls, err := sess.Query("SHOW TABLES")
	if err != nil {
		return err
	}

	tables := make([]TableMeta, 0, len(rTbls.Rows))
	for _, row := range rTbls.Rows {
		if len(row) < 4 {
			continue
		}
		tname := row[0].AsText()
		tm := TableMeta{
			Name:     tname,
			Indexes:  int(row[2].AsInt()),
			EstRows:  row[3].AsInt(),
			Expanded: expanded[strings.ToLower(tname)],
		}
		if rDesc, err := sess.Query("DESCRIBE " + quoteIdentIfNeeded(tname)); err == nil {
			tblFKs := fkCols[strings.ToLower(tname)]
			for _, crow := range rDesc.Rows {
				if len(crow) < 7 {
					continue
				}
				cname := crow[0].AsText()
				tm.Columns = append(tm.Columns, ColumnMeta{
					Name:     cname,
					Type:     crow[1].AsText(),
					Nullable: crow[2].AsBool(),
					PK:       crow[3].AsBool(),
					AutoInc:  crow[4].AsBool(),
					Unique:   crow[5].AsBool(),
					FK:       tblFKs[strings.ToLower(cname)],
					Default:  crow[6].AsText(),
				})
			}
		}
		tables = append(tables, tm)
	}

	st.Tables = tables
	st.rebuild()
	return nil
}

func (st *SchemaTree) rebuild() {
	needle := strings.ToLower(strings.TrimSpace(st.Filter))
	st.entries = st.entries[:0]
	for ti, tm := range st.Tables {
		tblMatch := needle == "" || strings.Contains(strings.ToLower(tm.Name), needle)
		var matchedCols []int
		if needle != "" && !tblMatch {
			for ci, c := range tm.Columns {
				if strings.Contains(strings.ToLower(c.Name), needle) {
					matchedCols = append(matchedCols, ci)
				}
			}
			if len(matchedCols) == 0 {
				continue
			}
		}
		st.entries = append(st.entries, treeEntry{isCol: false, tableIdx: ti})
		if tm.Expanded || len(matchedCols) > 0 {
			if len(matchedCols) > 0 {
				for _, ci := range matchedCols {
					st.entries = append(st.entries, treeEntry{isCol: true, tableIdx: ti, colIdx: ci})
				}
			} else {
				for ci := range tm.Columns {
					st.entries = append(st.entries, treeEntry{isCol: true, tableIdx: ti, colIdx: ci})
				}
			}
		}
	}
	if st.sel >= len(st.entries) {
		st.sel = maxInt(0, len(st.entries)-1)
	}
	if st.scroll > st.sel {
		st.scroll = st.sel
	}
}

func (st *SchemaTree) SelectedTable() (TableMeta, bool) {
	if st.sel < 0 || st.sel >= len(st.entries) {
		return TableMeta{}, false
	}
	return st.Tables[st.entries[st.sel].tableIdx], true
}

func (st *SchemaTree) SelectedColumn() (TableMeta, ColumnMeta, bool) {
	if st.sel < 0 || st.sel >= len(st.entries) {
		return TableMeta{}, ColumnMeta{}, false
	}
	ent := st.entries[st.sel]
	if !ent.isCol {
		return TableMeta{}, ColumnMeta{}, false
	}
	tm := st.Tables[ent.tableIdx]
	return tm, tm.Columns[ent.colIdx], true
}

func (st *SchemaTree) Move(delta int) {
	if len(st.entries) == 0 {
		return
	}
	st.sel += delta
	if st.sel < 0 {
		st.sel = 0
	}
	if st.sel >= len(st.entries) {
		st.sel = len(st.entries) - 1
	}
}

func (st *SchemaTree) ToggleExpand() {
	if st.sel < 0 || st.sel >= len(st.entries) {
		return
	}
	ti := st.entries[st.sel].tableIdx
	st.Tables[ti].Expanded = !st.Tables[ti].Expanded
	st.rebuild()
	if !st.Tables[ti].Expanded {
		// Keep cursor anchored on the parent table row when collapsing from a column row
		for i, e := range st.entries {
			if !e.isCol && e.tableIdx == ti {
				st.sel = i
				break
			}
		}
	}
}

func (st *SchemaTree) ExpandSelected(expand bool) {
	if st.sel < 0 || st.sel >= len(st.entries) {
		return
	}
	ti := st.entries[st.sel].tableIdx
	if st.Tables[ti].Expanded != expand {
		st.Tables[ti].Expanded = expand
		st.rebuild()
		if !expand {
			// Move cursor back to the parent table row
			for i, e := range st.entries {
				if !e.isCol && e.tableIdx == ti {
					st.sel = i
					break
				}
			}
		}
	}
}

func (st *SchemaTree) Scroll(delta int) {
	if len(st.entries) == 0 {
		return
	}
	viewH := st.lastListH
	if viewH < 1 {
		viewH = 1
	}
	maxS := maxInt(0, len(st.entries)-viewH)
	st.scroll += delta
	if st.scroll < 0 {
		st.scroll = 0
	}
	if st.scroll > maxS {
		st.scroll = maxS
	}
	// Keep selection inside the visible viewport so Render does not snap scroll back
	if st.sel < st.scroll {
		st.sel = st.scroll
	} else if st.sel >= st.scroll+viewH {
		st.sel = minInt(len(st.entries)-1, st.scroll+viewH-1)
	}
}

// Click selects the item at relY inside the tree viewport.
// Returns (clickedTableName, isTableRow, ok).
func (st *SchemaTree) Click(relY int, hasFilterBar bool) (string, bool, bool) {
	if hasFilterBar {
		relY--
	}
	idx := st.scroll + relY
	if idx < 0 || idx >= len(st.entries) {
		return "", false, false
	}
	st.sel = idx
	ent := st.entries[idx]
	return st.Tables[ent.tableIdx].Name, !ent.isCol, true
}

func (st *SchemaTree) Render(sc *Screen, th Theme, x, y, w, h int, focused bool) {
	if w <= 0 || h <= 0 {
		return
	}
	sc.FillRect(x, y, w, h, ' ', th.Base)

	listY := y
	listH := h
	if st.Filtering || st.Filter != "" {
		fSt := th.TopBar
		if st.Filtering {
			fSt = th.Selected
		}
		sc.FillRect(x, y, w, 1, ' ', fSt)
		prompt := "/" + st.Filter
		if st.Filtering {
			prompt += "▏"
		}
		sc.DrawTextEllipsis(x+1, y, w-2, prompt, fSt)
		listY++
		listH--
	}
	if listH <= 0 {
		st.lastListH = 0
		return
	}
	st.lastListH = listH

	if len(st.entries) == 0 {
		msg := "(no tables)"
		if st.Filter != "" {
			msg = "(no matches)"
		}
		sc.DrawTextEllipsis(x+1, listY, w-2, msg, th.BadgeDim)
		return
	}

	if st.sel < st.scroll {
		st.scroll = st.sel
	} else if st.sel >= st.scroll+listH {
		st.scroll = st.sel - listH + 1
	}
	if maxS := maxInt(0, len(st.entries)-listH); st.scroll > maxS {
		st.scroll = maxS
	}

	for vy := 0; vy < listH; vy++ {
		idx := st.scroll + vy
		if idx >= len(st.entries) {
			break
		}
		ent := st.entries[idx]
		tm := st.Tables[ent.tableIdx]
		ry := listY + vy
		isSel := idx == st.sel

		rowSt := th.Base
		if isSel {
			if focused {
				rowSt = th.Selected
			} else {
				rowSt = th.SelectedDim
			}
			sc.FillRect(x, ry, w, 1, ' ', rowSt)
		}

		if !ent.isCol {
			icon := "▸ "
			if tm.Expanded {
				icon = "▾ "
			}
			countStr := fmt.Sprintf(" %d", tm.EstRows)
			nameAvail := w - 2 - len(countStr) - 1
			if nameAvail < 4 {
				sc.DrawTextEllipsis(x+1, ry, w-2, icon+tm.Name, rowSt)
			} else {
				sc.DrawTextEllipsis(x+1, ry, nameAvail+2, icon+tm.Name, rowSt)
				cntSt := th.BadgeDim
				if isSel {
					cntSt = rowSt
				}
				sc.DrawRightAligned(x+w-len(countStr)-1, ry, len(countStr), countStr, cntSt)
			}
		} else {
			col := tm.Columns[ent.colIdx]
			badge := "   "
			badgeSt := th.BadgeDim
			switch {
			case col.PK:
				badge = "PK "
				badgeSt = th.BadgePK
			case col.FK:
				badge = "FK "
				badgeSt = th.BadgeFK
			case col.Unique:
				badge = "UQ "
				badgeSt = th.BadgeUQ
			}
			if isSel {
				badgeSt = rowSt
			}
			sc.DrawText(x+3, ry, 3, badge, badgeSt)
			shortType := shortTypeName(col.Type)
			typeW := len(shortType) + 1
			nameW := w - 7 - typeW
			if nameW < 4 {
				sc.DrawTextEllipsis(x+6, ry, w-7, col.Name, rowSt)
			} else {
				sc.DrawTextEllipsis(x+6, ry, nameW, col.Name, rowSt)
				tSt := th.BadgeDim
				if isSel {
					tSt = rowSt
				}
				sc.DrawRightAligned(x+w-len(shortType)-1, ry, len(shortType), shortType, tSt)
			}
		}
	}
}

func shortTypeName(dt string) string {
	switch strings.ToUpper(dt) {
	case "INTEGER":
		return "int"
	case "DOUBLE PRECISION", "FLOAT":
		return "flt"
	case "BOOLEAN":
		return "bool"
	case "TEXT":
		return "txt"
	case "BLOB":
		return "blob"
	case "TIMESTAMP":
		return "ts"
	case "TIMESTAMPTZ", "TIMESTAMP WITH TIME ZONE":
		return "tstz"
	default:
		if len(dt) > 4 {
			return strings.ToLower(dt[:4])
		}
		return strings.ToLower(dt)
	}
}

func quoteIdentIfNeeded(name string) string {
	if dot := strings.IndexByte(name, '.'); dot >= 0 {
		return quoteSingleIdent(name[:dot]) + "." + quoteSingleIdent(name[dot+1:])
	}
	return quoteSingleIdent(name)
}

func quoteSingleIdent(name string) string {
	for _, r := range name {
		if !isWordRune(r) {
			return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
		}
	}
	return name
}
