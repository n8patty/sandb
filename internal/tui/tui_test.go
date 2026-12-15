package tui

import (
	"bytes"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"sandb/internal/types"
	"sandb/pkg/sandb"
)

func TestScreenDoubleBufferDiffFlush(t *testing.T) {
	sc := NewScreen(40, 10)
	th := DefaultTheme()

	sc.Clear(th.Base)
	sc.DrawBox(0, 0, 40, 10, "Title", "Hint", th.BorderActive, th.TitleActive)
	sc.DrawText(2, 2, 20, "Hello sandb", th.SynKeyword)

	var b1 bytes.Buffer
	if err := sc.Flush(&b1); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b1.String(), "\x1b[?2026h") || !strings.Contains(b1.String(), "Hello sandb") {
		t.Fatalf("expected synchronized output and rendered text in initial flush")
	}

	// Second flush with zero cell changes must emit only minimal sync markers
	var b2 bytes.Buffer
	if err := sc.Flush(&b2); err != nil {
		t.Fatal(err)
	}
	if b2.Len() > 32 {
		t.Fatalf("expected zero-diff flush to emit <=32 bytes, got %d bytes: %q", b2.Len(), b2.String())
	}

	// Single cell mutation must emit a tiny diff containing only the changed rune
	sc.SetCell(5, 5, 'Z', th.ErrorText)
	var b3 bytes.Buffer
	if err := sc.Flush(&b3); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(b3.String(), "Z") || b3.Len() > 80 {
		t.Fatalf("expected compact single-cell diff, got %d bytes: %q", b3.Len(), b3.String())
	}
}

func TestInputParserKeysAndSGRMouse(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
		want KeyCode
		r    rune
	}{
		{"up", []byte("\x1b[A"), KeyUp, 0},
		{"ctrl-up", []byte("\x1b[1;5A"), KeyCtrlUp, 0},
		{"ctrl-down", []byte("\x1b[1;5B"), KeyCtrlDown, 0},
		{"ctrl-right", []byte("\x1b[1;5C"), KeyCtrlRight, 0},
		{"alt-up-csi", []byte("\x1b[1;3A"), KeyAltUp, 0},
		{"alt-down-csi", []byte("\x1b[1;3B"), KeyAltDown, 0},
		{"alt-right-csi", []byte("\x1b[1;3C"), KeyAltRight, 0},
		{"alt-left-csi", []byte("\x1b[1;3D"), KeyAltLeft, 0},
		{"alt-up-esc2", []byte("\x1b\x1b[A"), KeyAltUp, 0},
		{"alt-down-esc2", []byte("\x1b\x1b[B"), KeyAltDown, 0},
		{"shift-tab", []byte("\x1b[Z"), KeyBackTab, 0},
		{"f1-ss3", []byte("\x1bOP"), KeyF1, 0},
		{"f5", []byte("\x1b[15~"), KeyF5, 0},
		{"f6", []byte("\x1b[17~"), KeyF6, 0},
		{"f7", []byte("\x1b[18~"), KeyF7, 0},
		{"f8", []byte("\x1b[19~"), KeyF8, 0},
		{"ctrl-enter-kitty", []byte("\x1b[13;5u"), KeyCtrlEnter, 0},
		{"ctrl-enter-xterm", []byte("\x1b[27;5;13~"), KeyCtrlEnter, 0},
		{"alt-enter", []byte("\x1b\r"), KeyAltEnter, 0},
		{"alt-2", []byte("\x1b2"), KeyAltDigit, '2'},
		{"ctrl-e", []byte{5}, KeyCtrlE, 0},
		{"utf8-rune", []byte("λ"), KeyRune, 'λ'},
	}
	for _, tc := range cases {
		ev, n, needMore := ParseInputEvent(tc.raw)
		if needMore || n != len(tc.raw) || !ev.IsKey || ev.Key != tc.want || ev.Rune != tc.r {
			t.Fatalf("%s: got (ev=%+v, n=%d, needMore=%v), want key=%v rune=%q", tc.name, ev, n, needMore, tc.want, tc.r)
		}
	}

	// Standalone ESC should request more bytes first
	_, _, needMore := ParseInputEvent([]byte{0x1b})
	if !needMore {
		t.Fatalf("expected standalone ESC to signal needMore=true")
	}

	// SGR Mouse click, drag, release & wheel
	ev, n, needMore := ParseInputEvent([]byte("\x1b[<0;15;8M"))
	if needMore || n == 0 || !ev.IsMouse || ev.MouseBtn != MouseLeft || ev.MouseAction != MousePress || ev.MouseX != 14 || ev.MouseY != 7 {
		t.Fatalf("SGR left click parse mismatch: %+v n=%d", ev, n)
	}
	ev, _, _ = ParseInputEvent([]byte("\x1b[<32;15;14M"))
	if !ev.IsMouse || ev.MouseBtn != MouseLeft || ev.MouseAction != MouseDrag || ev.MouseX != 14 || ev.MouseY != 13 {
		t.Fatalf("SGR drag parse mismatch: %+v", ev)
	}
	ev, _, _ = ParseInputEvent([]byte("\x1b[<0;15;14m"))
	if !ev.IsMouse || ev.MouseBtn != MouseLeft || ev.MouseAction != MouseRelease || ev.MouseX != 14 || ev.MouseY != 13 {
		t.Fatalf("SGR release parse mismatch: %+v", ev)
	}
	ev, _, _ = ParseInputEvent([]byte("\x1b[<65;10;5M"))
	if !ev.IsMouse || ev.MouseBtn != MouseWheelDown {
		t.Fatalf("SGR wheel down parse mismatch: %+v", ev)
	}

	// Bracketed paste through InputReader
	pasteInput := "\x1b[200~SELECT 1,\n       2;\x1b[201~"
	ir := NewInputReader(strings.NewReader(pasteInput))
	defer ir.Close()
	select {
	case pev := <-ir.Events():
		if !pev.IsPaste || pev.PasteText != "SELECT 1,\n       2;" {
			t.Fatalf("bracketed paste mismatch: %+v", pev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for bracketed paste event")
	}
}

func TestSQLEditorHighlightUndoAndSchemaAutocomplete(t *testing.T) {
	ed := NewSQLEditor("SELECT s.site_")
	tables := []TableMeta{
		{
			Name: "site",
			Columns: []ColumnMeta{
				{Name: "site_id", Type: "INTEGER", PK: true},
				{Name: "site_code", Type: "TEXT", Unique: true},
				{Name: "timezone", Type: "TEXT"},
			},
		},
	}

	// Add FROM site s on line 2, then move cursor back to end of line 1 and trigger alias-aware completion!
	ed.InsertNewline()
	ed.InsertText("FROM site s")
	ed.row = 0
	ed.col = len(ed.lines[0])
	ed.TriggerCompletion(tables)
	if !ed.compOpen || len(ed.compItems) != 2 {
		t.Fatalf("expected 2 alias-resolved completions (site_id, site_code), got open=%v items=%+v", ed.compOpen, ed.compItems)
	}
	// Select second item (site_code)
	ed.compSel = 1
	ed.AcceptCompletion()
	if got := string(ed.lines[0]); got != "SELECT s.site_code" {
		t.Fatalf("expected 'SELECT s.site_code', got %q", got)
	}

	// Undo restores prior text
	if !ed.Undo() || string(ed.lines[0]) != "SELECT s.site_" {
		t.Fatalf("Undo failed, got %q", string(ed.lines[0]))
	}

	// Syntax highlighting distinguishes keywords, functions, strings, numbers, comments
	th := DefaultTheme()
	ln := []rune("SELECT COUNT(*), 'ok', 42 -- note")
	styles := highlightSQLLine(ln, th)
	if styles[0] != th.SynKeyword {
		t.Fatalf("expected SELECT highlighted as keyword")
	}
	if styles[7] != th.SynFunc {
		t.Fatalf("expected COUNT highlighted as function")
	}
	if styles[18] != th.SynString {
		t.Fatalf("expected 'ok' highlighted as string")
	}
	if styles[23] != th.SynNumber {
		t.Fatalf("expected 42 highlighted as number")
	}
	if styles[28] != th.SynComment {
		t.Fatalf("expected -- note highlighted as comment")
	}
}

func TestResultGridVirtualScrollSortFilterAndPerformance(t *testing.T) {
	const totalRows = 50000
	rows := make([]sandb.Row, totalRows)
	for i := 0; i < totalRows; i++ {
		rows[i] = sandb.Row{
			types.IntValue(int64(i + 1)),
			types.TextValue(fmt.Sprintf("array-%05d", i)),
			types.FloatValue(float64((i * 37) % 1000)),
			types.BoolValue(i%2 == 0),
		}
	}
	res := &sandb.Result{
		Columns: []string{"id", "array_name", "used_tb", "online"},
		Rows:    rows,
	}

	g := NewResultGrid()
	t0 := time.Now()
	g.SetResult(res)
	sc := NewScreen(100, 30)
	g.Render(sc, DefaultTheme(), 0, 0, 100, 30, true)
	elapsed := time.Since(t0)
	if elapsed > 200*time.Millisecond {
		t.Fatalf("50k-row virtual grid SetResult+Render too slow: %v", elapsed)
	}
	if g.RowCount() != totalRows {
		t.Fatalf("want %d rows, got %d", totalRows, g.RowCount())
	}

	// Live filter
	g.Filter = "array-0042"
	g.rebuildView()
	if g.RowCount() != 10 { // array-00420 .. array-00429
		t.Fatalf("expected 10 filtered rows for 'array-0042', got %d", g.RowCount())
	}

	// In-place sort DESC on id (col 0)
	g.ToggleSort(0) // ASC
	g.ToggleSort(0) // DESC
	_, firstRow, ok := g.SelectedRowData()
	if !ok || firstRow[0].AsInt() != 430 {
		t.Fatalf("expected first DESC filtered row id=430, got %v (ok=%v)", firstRow, ok)
	}

	// Mouse hit test on header row (after filter bar -> relY = 1)
	g.Render(sc, DefaultTheme(), 0, 0, 100, 30, true)
	isHdr, _, colIdx := g.HitTest(g.lastColPos[1].startX+1, 1)
	if !isHdr || colIdx != 1 {
		t.Fatalf("expected header hit on col 1, got isHdr=%v colIdx=%d", isHdr, colIdx)
	}
}

func TestAppEndToEndWorkflowWithSandb(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE site (
			site_id INTEGER PRIMARY KEY GENERATED BY DEFAULT AS IDENTITY,
			site_code TEXT NOT NULL UNIQUE,
			timezone TEXT NOT NULL,
			created_at TIMESTAMPTZ NOT NULL DEFAULT CURRENT_TIMESTAMP
		);
		CREATE TABLE block_array (
			array_id INTEGER PRIMARY KEY GENERATED BY DEFAULT AS IDENTITY,
			site_id INTEGER NOT NULL REFERENCES site(site_id),
			array_name TEXT NOT NULL UNIQUE,
			usable_tb DOUBLE PRECISION NOT NULL CHECK (usable_tb > 0)
		);
		INSERT INTO site (site_id, site_code, timezone) VALUES (1, 'DC1-EAST', 'America/New_York'), (2, 'DC2-WEST', 'America/Phoenix');
		INSERT INTO block_array (array_id, site_id, array_name, usable_tb) VALUES (101, 1, 'VSP5600-DC1-01', 860.0), (201, 2, 'VSP5600-DC2-01', 860.0);
	`)
	if err != nil {
		t.Fatal(err)
	}

	app := NewApp(db, ":memory:")
	defer app.sess.Close()
	app.screen.Resize(120, 36)

	// 1. Verify schema introspection detected both tables & FK badge on block_array.site_id
	if len(app.schema.Tables) != 2 {
		t.Fatalf("expected 2 tables in schema sidebar, got %d", len(app.schema.Tables))
	}
	foundFK := false
	for _, tm := range app.schema.Tables {
		if tm.Name == "block_array" {
			for _, c := range tm.Columns {
				if c.Name == "site_id" && c.FK {
					foundFK = true
				}
			}
		}
	}
	if !foundFK {
		t.Fatalf("expected SchemaTree to detect FK badge on block_array.site_id")
	}

	// 2. Run SQL query asynchronously via F8 and await completion
	app.activeTab().Editor.SetText("SELECT a.array_name, s.site_code, s.created_at FROM block_array a JOIN site s ON a.site_id = s.site_id ORDER BY a.array_id;")
	app.HandleEvent(Event{IsKey: true, Key: KeyF8})
	select {
	case qm := <-app.queryDoneCh:
		app.handleQueryDone(qm)
	case <-time.After(3 * time.Second):
		t.Fatalf("query execution timed out")
	}
	if app.activeTab().ErrMsg != "" || app.activeTab().Grid.RowCount() != 2 {
		t.Fatalf("expected 2 result rows, got err=%q rows=%d", app.activeTab().ErrMsg, app.activeTab().Grid.RowCount())
	}

	// 3. Switch to JSON sub-view, EXPLAIN (F6), and back to Data
	app.focus = FocusResults
	app.HandleEvent(Event{IsKey: true, Key: KeyRune, Rune: '3'})
	if app.activeTab().SubView != SubViewJSON || len(app.activeTab().JSONLines) == 0 {
		t.Fatalf("expected populated JSON sub-view")
	}
	app.HandleEvent(Event{IsKey: true, Key: KeyF6})
	select {
	case qm := <-app.queryDoneCh:
		app.handleQueryDone(qm)
	case <-time.After(3 * time.Second):
		t.Fatalf("EXPLAIN timed out")
	}
	if app.activeTab().SubView != SubViewExplain || len(app.activeTab().ExplainLines) == 0 {
		t.Fatalf("expected EXPLAIN plan lines")
	}
	app.HandleEvent(Event{IsKey: true, Key: KeyRune, Rune: '1'})

	// 4. Open Row Inspector modal, step next row, close
	app.HandleEvent(Event{IsKey: true, Key: KeyEnter})
	if app.modal != ModalRowInspect {
		t.Fatalf("expected Row Inspector modal open")
	}
	app.Render()
	app.HandleEvent(Event{IsKey: true, Key: KeyRight})
	if app.activeTab().Grid.selRow != 1 {
		t.Fatalf("expected Row Inspector right arrow to advance to row 1")
	}
	app.HandleEvent(Event{IsKey: true, Key: KeyEsc})
	if app.modal != ModalNone {
		t.Fatalf("expected Esc to close modal")
	}

	// 5. Switch session timezone via F4 modal & verify top bar updates
	app.HandleEvent(Event{IsKey: true, Key: KeyF4})
	if app.modal != ModalTimezone {
		t.Fatalf("expected Timezone modal open")
	}
	app.modalInput = "America/Chicago"
	app.modalSel = 0
	app.HandleEvent(Event{IsKey: true, Key: KeyEnter})
	if app.timezone != "America/Chicago" {
		t.Fatalf("expected timezone America/Chicago, got %q", app.timezone)
	}

	// 6. Export results to CSV via Export modal
	outCSV := filepath.Join(t.TempDir(), "arrays.csv")
	app.HandleEvent(Event{IsKey: true, Key: KeyCtrlS})
	app.modalSel = 0 // CSV
	app.modalInput = outCSV
	app.HandleEvent(Event{IsKey: true, Key: KeyEnter})
	rawCSV, err := os.ReadFile(outCSV)
	if err != nil {
		t.Fatalf("expected exported CSV file: %v", err)
	}
	recs, err := csv.NewReader(bytes.NewReader(rawCSV)).ReadAll()
	if err != nil || len(recs) != 3 || recs[1][0] != "VSP5600-DC1-01" {
		t.Fatalf("exported CSV mismatch: %v %#v", err, recs)
	}

	// 7. Create a second query tab (Ctrl-T), start a transaction (BEGIN), verify TX badge & full render
	app.HandleEvent(Event{IsKey: true, Key: KeyCtrlT})
	if len(app.tabs) != 2 || app.curTab != 1 {
		t.Fatalf("expected 2 tabs with tab 1 active")
	}
	app.activeTab().Editor.SetText("BEGIN;")
	app.HandleEvent(Event{IsKey: true, Key: KeyF8})
	qm := <-app.queryDoneCh
	app.handleQueryDone(qm)
	if !app.sess.InTx() {
		t.Fatalf("expected active transaction in TUI session")
	}
	app.Render()
	var frame bytes.Buffer
	if err := app.screen.Flush(&frame); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(frame.String(), "TX ACTIVE") || !strings.Contains(frame.String(), "TZ:America/Chicago") {
		t.Fatalf("expected TX ACTIVE and TZ:America/Chicago badges in rendered frame")
	}
}

func TestAppResizeEditorResultsAndSidebar(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	app := NewApp(db, ":memory:")
	defer app.sess.Close()
	app.screen.Resize(120, 36)
	app.Render()

	initEdH := app.editorRect.h
	initResH := app.resultsRect.h
	initSideW := app.sidebarRect.w

	// 1. Keyboard resize Editor/Results works even while SQL Editor is focused (Ctrl/Alt+Down grows past 50% height!)
	app.focus = FocusEditor
	for i := 0; i < 14; i++ {
		app.HandleEvent(Event{IsKey: true, Key: KeyCtrlDown})
	}
	app.Render()
	if app.editorRect.h != initEdH+14 {
		t.Fatalf("expected editor to grow by 14 rows past 50%% cap (want %d, got %d)", initEdH+14, app.editorRect.h)
	}
	if app.resultsRect.h != initResH-14 {
		t.Fatalf("expected results pane to shrink by 14 rows (want %d, got %d)", initResH-14, app.resultsRect.h)
	}

	// Shrink back with Alt+Up down to minimum (4 rows)
	for i := 0; i < 30; i++ {
		app.HandleEvent(Event{IsKey: true, Key: KeyAltUp})
	}
	app.Render()
	if app.editorRect.h != 4 {
		t.Fatalf("expected editor clamped to min height 4, got %d", app.editorRect.h)
	}
	if app.resultsRect.h != (36-3)-4 {
		t.Fatalf("expected results pane to take remaining height %d, got %d", (36-3)-4, app.resultsRect.h)
	}

	// 2. Keyboard resize Sidebar globally via Alt+Right / Alt+Left
	app.HandleEvent(Event{IsKey: true, Key: KeyAltRight})
	app.HandleEvent(Event{IsKey: true, Key: KeyAltRight})
	app.Render()
	if app.sidebarRect.w != initSideW+6 {
		t.Fatalf("expected sidebar widened by 6 cols (want %d, got %d)", initSideW+6, app.sidebarRect.w)
	}
	app.HandleEvent(Event{IsKey: true, Key: KeyAltLeft})
	app.Render()
	if app.sidebarRect.w != initSideW+3 {
		t.Fatalf("expected sidebar narrowed by 3 cols (want %d, got %d)", initSideW+3, app.sidebarRect.w)
	}

	// 3. Mouse drag on Editor bottom divider resizes Editor & Results smoothly
	divY := app.editorRect.y + app.editorRect.h - 1
	divX := app.editorRect.x + 10
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseLeft, MouseAction: MousePress, MouseX: divX, MouseY: divY})
	if app.dragMode != dragEditorResults {
		t.Fatalf("expected dragEditorResults mode on Editor bottom border press")
	}
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseLeft, MouseAction: MouseDrag, MouseX: divX, MouseY: divY + 12})
	app.Render()
	if app.editorRect.h != 16 {
		t.Fatalf("expected editor height 16 after dragging down 12 rows, got %d", app.editorRect.h)
	}
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseLeft, MouseAction: MouseRelease, MouseX: divX, MouseY: divY + 12})
	if app.dragMode != dragNone {
		t.Fatalf("expected dragMode cleared on release")
	}

	// 4. Clicking Results sub-tab pill (2:Explain) still switches views without initiating drag
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseLeft, MouseAction: MousePress, MouseX: app.resSubRect.x + 15, MouseY: app.resSubRect.y})
	if app.dragMode != dragNone || app.activeTab().SubView != SubViewExplain {
		t.Fatalf("expected clicking 2:Explain pill to switch subview without dragging (drag=%v subview=%v)", app.dragMode, app.activeTab().SubView)
	}

	// 5. Dragging Results top border to the right of sub-tab pills ALSO resizes Editor/Results cleanly
	resTopY := app.resultsRect.y
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseLeft, MouseAction: MousePress, MouseX: app.resSubRect.x + 50, MouseY: resTopY})
	if app.dragMode != dragEditorResults {
		t.Fatalf("expected dragEditorResults on empty Results top border press")
	}
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseLeft, MouseAction: MouseDrag, MouseX: app.resSubRect.x + 50, MouseY: resTopY - 4})
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseLeft, MouseAction: MouseRelease, MouseX: app.resSubRect.x + 50, MouseY: resTopY - 4})
	app.Render()
	if app.editorRect.h != 12 {
		t.Fatalf("expected editor height 12 after dragging Results top border up 4 rows, got %d", app.editorRect.h)
	}

	// 6. Mouse drag on Sidebar vertical border resizes Sidebar width
	sbEdgeX := app.sidebarRect.x + app.sidebarRect.w - 1
	sbMidY := app.sidebarRect.y + 5
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseLeft, MouseAction: MousePress, MouseX: sbEdgeX, MouseY: sbMidY})
	if app.dragMode != dragSidebar {
		t.Fatalf("expected dragSidebar mode on Sidebar right border press")
	}
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseLeft, MouseAction: MouseDrag, MouseX: 44, MouseY: sbMidY})
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseLeft, MouseAction: MouseRelease, MouseX: 44, MouseY: sbMidY})
	app.Render()
	if app.sidebarRect.w != 45 {
		t.Fatalf("expected sidebar width 45 after dragging border to col 44, got %d", app.sidebarRect.w)
	}
}

func feedVim(ed *SQLEditor, seq string, tables []TableMeta) {
	for _, r := range seq {
		switch r {
		case '\x1b':
			ed.HandleKey(Event{IsKey: true, Key: KeyEsc}, tables)
		case '\n':
			ed.HandleKey(Event{IsKey: true, Key: KeyEnter}, tables)
		default:
			ed.HandleKey(Event{IsKey: true, Key: KeyRune, Rune: r}, tables)
		}
	}
}

func TestVimSQLEditorMotionsOperatorsTextObjectsAndModes(t *testing.T) {
	// 1. Insert entry (i/a/A/o/O), Esc to Normal, grouped Insert Undo (u) & Redo (Ctrl-R)
	ed := NewSQLEditor("SELECT * FROM site")
	if ed.Mode() != ModeNormal {
		t.Fatalf("expected initial ModeNormal, got %v", ed.Mode())
	}
	feedVim(ed, "0", nil)
	if ed.col != 0 {
		t.Fatalf("expected col 0 after '0', got %d", ed.col)
	}
	// Append semicolon at EOL with A;<Esc>, then open line below with o
	feedVim(ed, "A;\x1b", nil)
	if ed.Mode() != ModeNormal || ed.Text() != "SELECT * FROM site;" {
		t.Fatalf("after A;<Esc>: mode=%v text=%q", ed.Mode(), ed.Text())
	}
	feedVim(ed, "oWHERE site_id = 1;\x1b", nil)
	if ed.Text() != "SELECT * FROM site;\nWHERE site_id = 1;" {
		t.Fatalf("after o...<Esc>: got %q", ed.Text())
	}
	// Entire 'o...<Esc>' session must undo in ONE 'u' press!
	feedVim(ed, "u", nil)
	if ed.Text() != "SELECT * FROM site;" {
		t.Fatalf("expected single 'u' to undo whole insert session, got %q", ed.Text())
	}
	// Ctrl-R redoes it!
	ed.HandleKey(Event{IsKey: true, Key: KeyCtrlR}, nil)
	if ed.Text() != "SELECT * FROM site;\nWHERE site_id = 1;" {
		t.Fatalf("expected Ctrl-R to redo, got %q", ed.Text())
	}

	// 2. Word motions (w/b/e), cw quirk (keeps trailing space & handles 1-char word), dw, d2w
	ed2 := NewSQLEditor("SELECT a, foo FROM bar")
	feedVim(ed2, "0w", nil) // cursor on 'a'
	if ed2.col != 7 {
		t.Fatalf("expected 'w' to land on 'a' (col 7), got col %d", ed2.col)
	}
	// cw on 1-char word 'a' must ONLY replace 'a', preserving ','!
	feedVim(ed2, "cwcol1\x1b", nil)
	if ed2.Text() != "SELECT col1, foo FROM bar" {
		t.Fatalf("cw on 1-char word mismatch: got %q", ed2.Text())
	}
	// Change word 'foo' -> 'col2' using ciw, keeping spaces on both sides
	feedVim(ed2, "2wciwcol2\x1b", nil)
	if ed2.Text() != "SELECT col1, col2 FROM bar" {
		t.Fatalf("ciw mismatch: got %q", ed2.Text())
	}

	// 3. Text objects: ci', di(, da(, % matching nested parens
	ed3 := NewSQLEditor("SELECT * FROM site WHERE code = 'DC1-EAST' AND id IN (1, (2 + 3), 4);")
	feedVim(ed3, "0ci'DC2-WEST\x1b", nil)
	if !strings.Contains(ed3.Text(), "code = 'DC2-WEST'") {
		t.Fatalf("ci' forward-seek mismatch: got %q", ed3.Text())
	}
	// Forward-seek ci( replaces inside outer IN (...) even with nested (2 + 3)!
	feedVim(ed3, "ci(10, 20\x1b", nil)
	if !strings.HasSuffix(ed3.Text(), "IN (10, 20);") {
		t.Fatalf("ci( nested parens mismatch: got %q", ed3.Text())
	}
	// % jumps between matching '(' and ')'
	feedVim(ed3, "0f(", nil)
	openCol := ed3.col
	feedVim(ed3, "%", nil)
	if ed3.lines[0][ed3.col] != ')' || ed3.col <= openCol {
		t.Fatalf("expected %% to jump to matching ')', openCol=%d curCol=%d", openCol, ed3.col)
	}
	feedVim(ed3, "%", nil)
	if ed3.col != openCol {
		t.Fatalf("expected second %% to jump back to '(', want %d got %d", openCol, ed3.col)
	}

	// 4. Linewise dd / yy / p / P, J join, >> / << indent, r replace, ~ toggle case
	ed4 := NewSQLEditor("line1\nline2\nline3")
	feedVim(ed4, "ggyyjp", nil) // yank line1, down to line2, put line1 below line2
	if ed4.Text() != "line1\nline2\nline1\nline3" {
		t.Fatalf("ggyyjp mismatch: got %q", ed4.Text())
	}
	feedVim(ed4, "dd", nil) // delete pasted line1
	if ed4.Text() != "line1\nline2\nline3" {
		t.Fatalf("dd mismatch: got %q", ed4.Text())
	}
	feedVim(ed4, "gg2>>", nil) // indent 2 lines
	if ed4.Text() != "  line1\n  line2\nline3" {
		t.Fatalf("2>> mismatch: got %q", ed4.Text())
	}
	feedVim(ed4, "gg2<<J", nil) // dedent 2 lines then join line1 & line2
	if ed4.Text() != "line1 line2\nline3" {
		t.Fatalf("2<<J mismatch: got %q", ed4.Text())
	}
	feedVim(ed4, "0rL", nil)
	if ed4.Text() != "Line1 line2\nline3" {
		t.Fatalf("rL mismatch: got %q", ed4.Text())
	}

	// 5. Visual & Visual-Line modes (U uppercase SQL keywords, d delete selection)
	ed5 := NewSQLEditor("select id\nfrom users\nwhere active = true")
	feedVim(ed5, "ggviwU", nil) // uppercase 'select' -> 'SELECT'
	if !strings.HasPrefix(ed5.Text(), "SELECT id") {
		t.Fatalf("visual viwU mismatch: got %q", ed5.Text())
	}
	feedVim(ed5, "jVd", nil) // V-Line delete second line ('from users')
	if ed5.Text() != "SELECT id\nwhere active = true" {
		t.Fatalf("V-Line Vd mismatch: got %q", ed5.Text())
	}

	// 6. Dot-repeat (.) on Insert sessions and Normal edits
	ed6 := NewSQLEditor("col_a\ncol_b\ncol_c")
	feedVim(ed6, "ggA,\x1bj.j.", nil)
	if ed6.Text() != "col_a,\ncol_b,\ncol_c," {
		t.Fatalf("dot-repeat A,<Esc> mismatch: got %q", ed6.Text())
	}

	// 7. Inline find f/t + ;/, repeat and in-buffer / search + n/N + *
	ed7 := NewSQLEditor("alpha beta gamma alpha delta")
	feedVim(ed7, "0fa;", nil) // find first 'a' after col 0 (col 4), then ';' finds next 'a' in 'beta' (col 9)
	if ed7.col != 9 {
		t.Fatalf("expected 0fa; to land at col 9, got %d", ed7.col)
	}
	feedVim(ed7, "0/gamma\n", nil)
	if ed7.col != 11 {
		t.Fatalf("expected /gamma to land at col 11, got %d", ed7.col)
	}
	feedVim(ed7, "0*", nil) // search word under cursor ('alpha') -> jumps to second 'alpha' at col 17
	if ed7.col != 17 {
		t.Fatalf("expected 0* to jump to second 'alpha' at col 17, got %d", ed7.col)
	}

	// 8. Verify Emacs keybinds (Ctrl-A, Ctrl-K, Ctrl-Z) are NOT active in the Vim editor
	ed8 := NewSQLEditor("SELECT 123")
	ed8.row, ed8.col = 0, 7
	ed8.HandleKey(Event{IsKey: true, Key: KeyCtrlA}, nil)
	ed8.HandleKey(Event{IsKey: true, Key: KeyCtrlK}, nil)
	ed8.HandleKey(Event{IsKey: true, Key: KeyCtrlZ}, nil)
	if ed8.col != 7 || ed8.Text() != "SELECT 123" {
		t.Fatalf("expected Emacs Ctrl-A/K/Z to be no-ops in Vim editor, got col=%d text=%q", ed8.col, ed8.Text())
	}
}

func TestAppVimIntegrationAndCursorShapes(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	app := NewApp(db, ":memory:")
	defer app.sess.Close()
	app.screen.Resize(120, 36)
	app.focus = FocusEditor
	ed := app.activeTab().Editor
	ed.SetText("SELECT 1;")

	// 1. Entering Insert mode via 'i', typing, and hitting Ctrl-C must return to Normal mode (NOT quit!)
	app.HandleEvent(Event{IsKey: true, Key: KeyRune, Rune: 'A'})
	if ed.Mode() != ModeInsert {
		t.Fatalf("expected ModeInsert after 'A'")
	}
	app.Render()
	var frameIns bytes.Buffer
	_ = app.screen.Flush(&frameIns)
	if !strings.Contains(frameIns.String(), "INSERT") || !strings.Contains(frameIns.String(), "\x1b[6 q") {
		t.Fatalf("expected INSERT badge and bar cursor escape sequence (\\x1b[6 q)")
	}

	app.HandleEvent(Event{IsKey: true, Key: KeyRune, Rune: ' '})
	app.HandleEvent(Event{IsKey: true, Key: KeyCtrlC})
	if app.quit || ed.Mode() != ModeNormal {
		t.Fatalf("expected Ctrl-C in Insert mode to exit to Normal mode without quitting (quit=%v mode=%v)", app.quit, ed.Mode())
	}

	app.Render()
	var frameNorm bytes.Buffer
	_ = app.screen.Flush(&frameNorm)
	if !strings.Contains(frameNorm.String(), "NORMAL") || !strings.Contains(frameNorm.String(), "\x1b[2 q") {
		t.Fatalf("expected NORMAL badge and block cursor escape sequence (\\x1b[2 q)")
	}

	// 2. Undo (u) and Redo (Ctrl-R) work inside Editor Normal mode (Ctrl-R must NOT open History modal!)
	app.HandleEvent(Event{IsKey: true, Key: KeyRune, Rune: 'u'})
	if ed.Text() != "SELECT 1;" {
		t.Fatalf("expected 'u' to undo space, got %q", ed.Text())
	}
	app.HandleEvent(Event{IsKey: true, Key: KeyCtrlR})
	if app.modal != ModalNone || ed.Text() != "SELECT 1; " {
		t.Fatalf("expected Ctrl-R in Normal mode to Redo without opening modal (modal=%v text=%q)", app.modal, ed.Text())
	}

	// 3. F3 opens History modal cleanly
	app.HandleEvent(Event{IsKey: true, Key: KeyF3})
	if app.modal != ModalHistory {
		t.Fatalf("expected F3 to open ModalHistory, got %v", app.modal)
	}
	app.HandleEvent(Event{IsKey: true, Key: KeyEsc})

	// 4. Tab in clean Normal mode cycles focus out to Results
	app.HandleEvent(Event{IsKey: true, Key: KeyTab})
	if app.focus != FocusResults {
		t.Fatalf("expected Tab in Normal mode to cycle focus to Results, got %v", app.focus)
	}
}
