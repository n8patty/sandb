package tui

import (
	"bytes"
	"fmt"
	"io"
	"math/rand"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"sandb/internal/types"
	"sandb/pkg/sandb"
)

// TestStressEditorGutterAndEOBAlignment checks that line numbers, the EOB '~'
// marker, the padding space, and the vertical gutter divider '│' align on the
// exact same columns and use consistent border styling across all line counts,
// scroll positions, and mouse click hit-testing.
func TestStressEditorGutterAndEOBAlignment(t *testing.T) {
	th := DefaultTheme()

	for _, numLines := range []int{1, 5, 9, 10, 99, 100, 1000} {
		t.Run(fmt.Sprintf("lines_%d", numLines), func(t *testing.T) {
			lines := make([]string, numLines)
			for i := 0; i < numLines; i++ {
				lines[i] = fmt.Sprintf("SELECT %d AS col_%d;", i+1, i+1)
			}
			ed := NewSQLEditor(strings.Join(lines, "\n"))
			ed.row = 0
			ed.col = 0
			ed.scrollY = 0

			// Render a viewport that shows BOTH real lines and EOB '~' lines.
			// For small buffers (<= 10 lines), viewH=14 shows all real lines + EOB.
			// For 99/100/1000 lines, check a tall viewport (or scrolled bottom) and verify alignment!
			viewH := 14
			screenH := 20
			if numLines >= viewH && numLines <= 120 {
				viewH = numLines + 4
				screenH = viewH + 4
			}

			sc := NewScreen(60, screenH)
			sc.Clear(th.Base)
			boxX, boxY, boxW := 4, 2, 50
			if numLines > 120 {
				// For 1000-line buffer, verify 4-digit line numbers scrolled to bottom (lines 987..1000)
				ed.row = numLines - 1
				ed.Render(sc, th, boxX, boxY, boxW, viewH, true)
			} else {
				ed.Render(sc, th, boxX, boxY, boxW, viewH, true)
			}

			// Locate the vertical divider '│' on the first visible real line.
			sepX := -1
			for x := boxX; x < boxX+12; x++ {
				if sc.CellAt(x, boxY).Ch == '│' {
					sepX = x
					break
				}
			}
			if sepX < boxX+3 {
				t.Fatalf("numLines=%d: failed to locate gutter separator '│' on first line", numLines)
			}
			digitsEndX := sepX - 2 // rightmost digit column (sepX-1 is ' ', sepX is '│')

			sawReal := false
			sawEOB := false
			for vy := 0; vy < viewH; vy++ {
				sy := boxY + vy
				lineIdx := ed.scrollY + vy
				sepCell := sc.CellAt(sepX, sy)
				padCell := sc.CellAt(sepX-1, sy)

				if sepCell.Ch != '│' {
					t.Fatalf("numLines=%d vy=%d (lineIdx=%d): expected '│' at x=%d, got %q (row=%q)",
						numLines, vy, lineIdx, sepX, sepCell.Ch, readScreenRow(sc, boxX, sy, 14))
				}
				if sepCell.Style != th.Border {
					t.Fatalf("numLines=%d vy=%d (lineIdx=%d): expected '│' style th.Border (%+v), got %+v",
						numLines, vy, lineIdx, th.Border, sepCell.Style)
				}
				if padCell.Ch != ' ' {
					t.Fatalf("numLines=%d vy=%d (lineIdx=%d): expected space at x=%d before '│', got %q (row=%q)",
						numLines, vy, lineIdx, sepX-1, padCell.Ch, readScreenRow(sc, boxX, sy, 14))
				}

				if lineIdx < numLines {
					sawReal = true
					// Rightmost digit cell must be the units digit of (lineIdx+1).
					wantDigit := rune('0' + (lineIdx+1)%10)
					if got := sc.CellAt(digitsEndX, sy).Ch; got != wantDigit {
						t.Fatalf("numLines=%d vy=%d: expected units digit %q at x=%d, got %q (row=%q)",
							numLines, vy, wantDigit, digitsEndX, got, readScreenRow(sc, boxX, sy, 14))
					}
				} else {
					sawEOB = true
					// EOB '~' must align right beneath the units digit of the line numbers.
					if got := sc.CellAt(digitsEndX, sy).Ch; got != '~' {
						t.Fatalf("numLines=%d vy=%d (EOB): expected '~' aligned at x=%d, got %q (row=%q)",
							numLines, vy, digitsEndX, got, readScreenRow(sc, boxX, sy, 14))
					}
					for x := boxX; x < digitsEndX; x++ {
						if got := sc.CellAt(x, sy).Ch; got != ' ' {
							t.Fatalf("numLines=%d vy=%d (EOB): expected leading space at x=%d, got %q", numLines, vy, x, got)
						}
					}
				}
			}
			if !sawReal || (numLines <= 120 && !sawEOB) {
				t.Fatalf("numLines=%d: test setup error: sawReal=%v sawEOB=%v", numLines, sawReal, sawEOB)
			}
		})
	}

	// Verify App mouse clicks inside SQL Editor land on the EXACT rendered character column
	// for both <10 lines and >=10 lines!
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	app := NewApp(db, ":memory:")
	defer app.sess.Close()
	app.histPath = ""
	app.screen.Resize(120, 36)

	for _, numLines := range []int{1, 9, 10, 100} {
		lines := make([]string, numLines)
		lines[0] = "ABCDEFGHIJKLMNO"
		for i := 1; i < numLines; i++ {
			lines[i] = fmt.Sprintf("line_%d", i+1)
		}
		ed := app.activeTab().Editor
		ed.SetText(strings.Join(lines, "\n"))
		ed.row = 0
		ed.col = 0
		ed.scrollY = 0
		ed.scrollX = 0
		app.Render()

		// Find exact rendered screen column of 'F' (index 5 in "ABCDEFGHIJKLMNO") on line 0
		inY := app.editorRect.y + 1
		charFX := -1
		for x := app.editorRect.x + 1; x < app.editorRect.x+app.editorRect.w-1; x++ {
			if app.screen.CellAt(x, inY).Ch == 'F' {
				charFX = x
				break
			}
		}
		if charFX < 0 {
			t.Fatalf("numLines=%d: could not find rendered 'F' in editor", numLines)
		}
		app.HandleEvent(Event{
			IsMouse:     true,
			MouseBtn:    MouseLeft,
			MouseAction: MousePress,
			MouseX:      charFX,
			MouseY:      inY,
		})
		if ed.row != 0 || ed.col != 5 {
			t.Fatalf("numLines=%d: clicking 'F' at screen x=%d landed on (row=%d, col=%d), want (0, 5)",
				numLines, charFX, ed.row, ed.col)
		}
	}
}

func readScreenRow(sc *Screen, x, y, n int) string {
	var sb strings.Builder
	for i := 0; i < n; i++ {
		sb.WriteRune(sc.CellAt(x+i, y).Ch)
	}
	return sb.String()
}

// TestStressMouseWheelScrollingAllPanes verifies that mouse-wheel scrolling actually
// moves the viewport and persists across Render() in Editor, ResultGrid, SchemaTree,
// and scrollable modals (does not immediately snap back to the cursor!).
func TestStressMouseWheelScrollingAllPanes(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	// Create 35 tables so SchemaTree overflows vertically
	var ddl strings.Builder
	for i := 1; i <= 35; i++ {
		fmt.Fprintf(&ddl, "CREATE TABLE tbl_%02d (id INTEGER PRIMARY KEY, name TEXT);\n", i)
	}
	if _, err := db.Exec(ddl.String()); err != nil {
		t.Fatal(err)
	}

	app := NewApp(db, ":memory:")
	defer app.sess.Close()
	app.histPath = ""
	app.screen.Resize(120, 28)

	// Populate 50-line SQL buffer
	var sqlLines []string
	for i := 1; i <= 50; i++ {
		sqlLines = append(sqlLines, fmt.Sprintf("-- line %02d", i))
	}
	ed := app.activeTab().Editor
	ed.SetText(strings.Join(sqlLines, "\n"))
	ed.row = 0
	ed.col = 0
	ed.scrollY = 0

	// Populate 100-row result grid
	rows := make([]sandb.Row, 100)
	for i := 0; i < 100; i++ {
		rows[i] = sandb.Row{types.IntValue(int64(i + 1)), types.TextValue(fmt.Sprintf("row-%03d", i+1))}
	}
	app.activeTab().Grid.SetResult(&sandb.Result{Columns: []string{"id", "label"}, Rows: rows})
	app.Render()

	// 1. Wheel down over SQL Editor -> Render -> scrollY must NOT snap back to 0!
	edMX := app.editorRect.x + 4
	edMY := app.editorRect.y + 2
	for i := 0; i < 4; i++ {
		app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseWheelDown, MouseAction: MousePress, MouseX: edMX, MouseY: edMY})
		app.Render()
	}
	if ed.scrollY == 0 {
		t.Fatalf("SQL Editor mouse-wheel down snapped back to scrollY=0 after Render()")
	}
	afterDown := ed.scrollY
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseWheelUp, MouseAction: MousePress, MouseX: edMX, MouseY: edMY})
	app.Render()
	if ed.scrollY >= afterDown {
		t.Fatalf("SQL Editor mouse-wheel up did not scroll up (before=%d, after=%d)", afterDown, ed.scrollY)
	}

	// 2. Wheel down over ResultGrid -> Render -> scrollRow must NOT snap back to 0!
	g := app.activeTab().Grid
	resMX := app.resultsRect.x + 6
	resMY := app.resultsRect.y + 3
	for i := 0; i < 4; i++ {
		app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseWheelDown, MouseAction: MousePress, MouseX: resMX, MouseY: resMY})
		app.Render()
	}
	if g.scrollRow == 0 {
		t.Fatalf("ResultGrid mouse-wheel down snapped back to scrollRow=0 after Render()")
	}
	gridAfterDown := g.scrollRow
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseWheelUp, MouseAction: MousePress, MouseX: resMX, MouseY: resMY})
	app.Render()
	if g.scrollRow >= gridAfterDown {
		t.Fatalf("ResultGrid mouse-wheel up did not scroll up (before=%d, after=%d)", gridAfterDown, g.scrollRow)
	}

	// 3. Wheel down over SchemaTree -> Render -> scroll must NOT snap back to 0!
	sbMX := app.sidebarRect.x + 4
	sbMY := app.sidebarRect.y + 3
	for i := 0; i < 4; i++ {
		app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseWheelDown, MouseAction: MousePress, MouseX: sbMX, MouseY: sbMY})
		app.Render()
	}
	if app.schema.scroll == 0 {
		t.Fatalf("SchemaTree mouse-wheel down snapped back to scroll=0 after Render()")
	}
	sbAfterDown := app.schema.scroll
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseWheelUp, MouseAction: MousePress, MouseX: sbMX, MouseY: sbMY})
	app.Render()
	if app.schema.scroll >= sbAfterDown {
		t.Fatalf("SchemaTree mouse-wheel up did not scroll up (before=%d, after=%d)", sbAfterDown, app.schema.scroll)
	}

	// 4. Wheel down inside ModalTimezone must advance modalSel!
	app.HandleEvent(Event{IsKey: true, Key: KeyF4})
	app.Render()
	app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseWheelDown, MouseAction: MousePress, MouseX: 40, MouseY: 12})
	if app.modalSel == 0 {
		t.Fatalf("ModalTimezone mouse-wheel down did not move selection")
	}
	app.HandleEvent(Event{IsKey: true, Key: KeyEsc})
}

// TestStressScreenControlCharSanitization ensures hostile database TEXT values
// containing ESC sequences, BEL, BS, DEL, NUL, or C1 CSI bytes can NEVER leak
// unescaped control characters into the Screen buffer or terminal Flush stream.
func TestStressScreenControlCharSanitization(t *testing.T) {
	sc := NewScreen(60, 10)
	th := DefaultTheme()
	sc.Clear(th.Base)

	evil := "ok\x1b[31mRED\x1b[0m\x07\x08\x7f\u009b32mX\x00end"
	sc.DrawText(0, 0, 60, evil, th.Base)
	sc.DrawTextEllipsis(0, 1, 25, evil, th.Base)
	sc.SetCell(0, 2, '\x1b', th.Base)
	sc.SetCell(1, 2, '\x7f', th.Base)
	sc.SetCell(2, 2, '\u009b', th.Base)
	sc.FillRect(0, 3, 10, 1, '\x07', th.Base)

	for y := 0; y < 4; y++ {
		for x := 0; x < 60; x++ {
			ch := sc.CellAt(x, y).Ch
			if ch < 32 || ch == 0x7f || (ch >= 0x80 && ch <= 0x9f) {
				t.Fatalf("unsanitized control rune U+%04X found in Screen back-buffer at (%d,%d)", ch, x, y)
			}
		}
	}

	var out bytes.Buffer
	if err := sc.Flush(&out); err != nil {
		t.Fatal(err)
	}
	raw := out.String()
	// Legitimate Screen SGR sequences use "\x1b[0..." or "\x1b[?..." or "\x1b[row;colH";
	// injected "\x1b[31m", BEL, BS, DEL, C1 CSI, NUL must never appear in raw output!
	for _, forbidden := range []string{"\x1b[31m", "\x07", "\x08", "\x7f", "\u009b", "\x00"} {
		if strings.Contains(raw, forbidden) {
			t.Fatalf("flushed terminal output leaked forbidden control sequence %q", forbidden)
		}
	}
}

// TestStressVimSpecificRegressionCases verifies targeted edge-case Vim bugs:
// Unicode case-folding search panics, huge count integer overflow, OOM put,
// backward-inclusive d%, Visual p on EOL/last-line, and empty text objects in Visual mode.
func TestStressVimSpecificRegressionCases(t *testing.T) {
	// 1. Unicode case-folding length changes ('K' 3 bytes -> 'k' 1 byte; 'İ' 2 bytes -> 3 bytes)
	ed := NewSQLEditor("KKKK foo KKK\nİstanbul bar İ")
	ed.row, ed.col = 0, 10
	// Forward & backward search + live search render must never panic!
	feedVim(ed, "/foo\n", nil)
	if ed.row != 0 || ed.col != 5 {
		t.Fatalf("search '/foo' after Kelvin runes landed at (%d,%d), want (0,5)", ed.row, ed.col)
	}
	feedVim(ed, "?bar\n", nil)
	if ed.row != 1 || ed.col != 9 {
		t.Fatalf("backward search '?bar' after dotted-I runes landed at (%d,%d), want (1,9)", ed.row, ed.col)
	}
	// Live highlight while typing search query
	feedVim(ed, "/foo", nil)
	sc := NewScreen(60, 10)
	ed.Render(sc, DefaultTheme(), 0, 0, 60, 10, true)
	feedVim(ed, "\x1b", nil)

	// 2. Huge count integer overflow (both single count and operator-multiplied count)
	ed2 := NewSQLEditor("alpha beta\ngamma delta\nepsilon zeta")
	ed2.row, ed2.col = 0, 0
	feedVim(ed2, "999999999999999999999j", nil)
	if ed2.row != 2 {
		t.Fatalf("huge count j landed on row %d, want 2", ed2.row)
	}
	feedVim(ed2, "gg9999999999d9999999999w", nil)
	assertEditorInvariants(t, ed2, "huge count d+w")

	// 3. Huge count paste cannot OOM
	ed3 := NewSQLEditor(strings.Repeat("SELECT 1; ", 200))
	feedVim(ed3, "ggyy9999p", nil)
	assertEditorInvariants(t, ed3, "9999p")
	if len(ed3.Text()) > 2*1024*1024 {
		t.Fatalf("9999p expanded buffer unsafely to %d bytes", len(ed3.Text()))
	}

	// 4. Backward d% from closing paren must delete BOTH '(' and ')'!
	ed4 := NewSQLEditor("SELECT (1 + 2) FROM t;")
	feedVim(ed4, "0f)d%", nil)
	if ed4.Text() != "SELECT  FROM t;" {
		t.Fatalf("backward d%% from ')' left stray paren: got %q, want %q", ed4.Text(), "SELECT  FROM t;")
	}

	// 5. Visual 'p' over last word of a line must preserve preceding space and undo in 1 step!
	ed5 := NewSQLEditor("hello world")
	feedVim(ed5, "0yiw", nil) // yank "hello"
	feedVim(ed5, "wvep", nil) // visually select "world" and put "hello" over it
	if ed5.Text() != "hello hello" {
		t.Fatalf("visual 'p' over EOL word: got %q, want %q", ed5.Text(), "hello hello")
	}
	feedVim(ed5, "u", nil)
	if ed5.Text() != "hello world" {
		t.Fatalf("single 'u' after visual 'p' should restore original text, got %q", ed5.Text())
	}

	// 6. Visual-Line 'p' over last line of buffer must replace last line in place!
	ed6 := NewSQLEditor("first\nsecond")
	feedVim(ed6, "ggyyjVp", nil) // yank "first", select "second" linewise, put over it
	if ed6.Text() != "first\nfirst" {
		t.Fatalf("visual-line 'p' on last line: got %q, want %q", ed6.Text(), "first\nfirst")
	}

	// 7. Empty text objects: di' / di( delete nothing, ci' / ci( insert inside, vi' / vi( do NOT span both delimiters!
	ed7 := NewSQLEditor("SELECT '' FROM t;")
	feedVim(ed7, "0f'di'", nil)
	if ed7.Text() != "SELECT '' FROM t;" {
		t.Fatalf("di' on empty quotes modified text: got %q", ed7.Text())
	}
	feedVim(ed7, "0f'vi'", nil)
	s7, e7 := ed7.visualBounds()
	if s7 != e7 {
		t.Fatalf("vi' on empty quotes expanded selection to %v..%v (must not span both quotes)", s7, e7)
	}
	feedVim(ed7, "\x1bci'hello\x1b", nil)
	if ed7.Text() != "SELECT 'hello' FROM t;" {
		t.Fatalf("ci' on empty quotes mismatch: got %q", ed7.Text())
	}

	ed8 := NewSQLEditor("SELECT () FROM t;")
	feedVim(ed8, "0f(di(", nil)
	if ed8.Text() != "SELECT () FROM t;" {
		t.Fatalf("di( on empty parens modified text: got %q", ed8.Text())
	}
	feedVim(ed8, "0f(vi(", nil)
	s8, e8 := ed8.visualBounds()
	if s8 != e8 {
		t.Fatalf("vi( on empty parens expanded selection to %v..%v (must not span both parens)", s8, e8)
	}
	feedVim(ed8, "\x1bci(42\x1b", nil)
	if ed8.Text() != "SELECT (42) FROM t;" {
		t.Fatalf("ci( on empty parens mismatch: got %q", ed8.Text())
	}

	// 8. Single-match autocomplete must insert immediately without leaving popup stuck closed!
	ed9 := NewSQLEditor("SELECT x.unique_col")
	tables9 := []TableMeta{{
		Name:    "my_tbl",
		Columns: []ColumnMeta{{Name: "unique_column_name", Type: "TEXT"}},
	}}
	ed9.InsertNewline()
	ed9.InsertText("FROM my_tbl x")
	ed9.row = 0
	ed9.col = len(ed9.lines[0])
	ed9.TriggerCompletion(tables9)
	if ed9.compOpen || string(ed9.lines[0]) != "SELECT x.unique_column_name" {
		t.Fatalf("single-match autocomplete failed: open=%v line=%q", ed9.compOpen, string(ed9.lines[0]))
	}

	// 9. Undo/Redo past the 200-snapshot history cap
	ed10 := NewSQLEditor("v0")
	for i := 1; i <= 230; i++ {
		feedVim(ed10, "A.\x1b", nil)
	}
	if len(ed10.lines[0]) != 232 {
		t.Fatalf("expected 232 chars after 230 appends, got %d", len(ed10.lines[0]))
	}
	undone := 0
	for ed10.Undo() {
		undone++
	}
	if undone != 200 {
		t.Fatalf("expected exactly 200 capped undo steps, got %d", undone)
	}
	redone := 0
	for ed10.Redo() {
		redone++
	}
	if redone != 200 || len(ed10.lines[0]) != 232 {
		t.Fatalf("redo round-trip mismatch: redone=%d len=%d", redone, len(ed10.lines[0]))
	}
}

// TestStressVimFuzzAndInvariants hammers SQLEditor with 5,000 randomized Vim
// commands (Normal, Insert, Visual, V-Line, Search, Undo/Redo, Dot-repeat,
// Autocomplete, Paste, Click, Scroll, Render, Flush) across ASCII & Unicode
// and checks invariants after every single step.
func TestStressVimFuzzAndInvariants(t *testing.T) {
	rng := rand.New(rand.NewSource(42))
	tables := []TableMeta{
		{
			Name: "storage_array",
			Columns: []ColumnMeta{
				{Name: "array_id", Type: "INTEGER", PK: true},
				{Name: "array_name", Type: "TEXT", Unique: true},
				{Name: "site_code", Type: "TEXT"},
			},
		},
		{
			Name: "host_group",
			Columns: []ColumnMeta{
				{Name: "hg_id", Type: "INTEGER", PK: true},
				{Name: "port_name", Type: "TEXT"},
			},
		},
	}

	ed := NewSQLEditor("SELECT a.array_name, 'café', 'Kelvin', 'İstanbul'\nFROM storage_array a\nWHERE (a.array_id IN (1, 2, 3)) -- note\nORDER BY a.array_id;")
	sc := NewScreen(80, 20)
	th := DefaultTheme()

	normalRunes := []rune{
		'h', 'j', 'k', 'l', 'w', 'W', 'b', 'B', 'e', 'E', '0', '^', '_', '$',
		'g', 'G', '{', '}', '%', 'f', 'F', 't', 'T', ';', ',',
		'd', 'c', 'y', '>', '<', 'x', 'X', 'D', 'C', 'Y', 's', 'S', 'r', '~', 'J', 'p', 'P',
		'i', 'I', 'a', 'A', 'o', 'O', 'v', 'V', 'u', '.', '/', '?', 'n', 'N', '*', '#',
		':', '&', '1', '2', '3', '9', '\'', '"', '(', ')', '[', ']', '{', '}', 'a', 'e', ' ', 'K', 'İ',
	}
	specialKeys := []KeyCode{
		KeyEsc, KeyEnter, KeyBackspace, KeyDelete, KeyTab,
		KeyUp, KeyDown, KeyLeft, KeyRight, KeyCtrlLeft, KeyCtrlRight,
		KeyHome, KeyEnd, KeyPgUp, KeyPgDn, KeyCtrlU, KeyCtrlD, KeyCtrlR, KeyCtrlW, KeyCtrlN, KeyCtrlP, KeyCtrlC,
	}

	for step := 0; step < 5000; step++ {
		action := rng.Intn(100)
		switch {
		case action < 62:
			r := normalRunes[rng.Intn(len(normalRunes))]
			ed.HandleKey(Event{IsKey: true, Key: KeyRune, Rune: r}, tables)
		case action < 84:
			k := specialKeys[rng.Intn(len(specialKeys))]
			ed.HandleKey(Event{IsKey: true, Key: k}, tables)
		case action < 89:
			// Bracketed paste of small ASCII/Unicode snippets
			snippets := []string{"SELECT 1;", "a\nb\nc", "'Kİ'", "", "   \r\n\tfoo"}
			ed.InsertText(snippets[rng.Intn(len(snippets))])
		case action < 94:
			// Mouse click at arbitrary coordinates (including negative/out-of-bounds)
			ed.Click(rng.Intn(40)-5, rng.Intn(15)-2, 4)
		case action < 98:
			// Mouse wheel scroll
			ed.Scroll(rng.Intn(11) - 5)
		default:
			// Reset occasionally if buffer got too large or completely empty
			if len(ed.lines) > 250 || len(ed.Text()) == 0 {
				ed.SetText("SELECT a.array_id, 'Kelvin'\nFROM storage_array a\nWHERE (a.site_code = 'DC1');")
			}
		}

		assertEditorInvariants(t, ed, fmt.Sprintf("step %d", step))

		if step%10 == 0 {
			w := 4 + rng.Intn(76)
			h := 1 + rng.Intn(18)
			ed.Render(sc, th, 0, 0, w, h, true)
			var out bytes.Buffer
			if err := sc.Flush(&out); err != nil {
				t.Fatalf("step %d Flush failed: %v", step, err)
			}
		}
	}
}

func assertEditorInvariants(t *testing.T, ed *SQLEditor, ctx string) {
	t.Helper()
	if len(ed.lines) < 1 {
		t.Fatalf("%s: ed.lines became empty", ctx)
	}
	if ed.row < 0 || ed.row >= len(ed.lines) {
		t.Fatalf("%s: ed.row=%d out of range [0,%d)", ctx, ed.row, len(ed.lines))
	}
	if ed.col < 0 || ed.col > len(ed.lines[ed.row]) {
		t.Fatalf("%s: ed.col=%d out of range [0,%d] on row %d", ctx, ed.col, len(ed.lines[ed.row]), ed.row)
	}
	if ed.scrollY < 0 || ed.scrollX < 0 {
		t.Fatalf("%s: negative scroll (%d,%d)", ctx, ed.scrollX, ed.scrollY)
	}
	if ed.compOpen && (ed.compSel < 0 || (len(ed.compItems) > 0 && ed.compSel >= len(ed.compItems))) {
		t.Fatalf("%s: invalid compSel=%d for len=%d", ctx, ed.compSel, len(ed.compItems))
	}
}

// TestStressResizeChaosAllStatesAndModals renders every focus mode, editor mode,
// autocomplete popup, results sub-view, and every modal across extreme & typical
// terminal dimensions (from 1x1 up to 200x50) and checks layout invariants.
func TestStressResizeChaosAllStatesAndModals(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE site (site_id INTEGER PRIMARY KEY, code TEXT NOT NULL, note TEXT);
		INSERT INTO site VALUES (1, 'DC1', 'Primary datacenter with a very long description that wraps across multiple rows in inspector');
		INSERT INTO site VALUES (2, 'DC2', 'Secondary site café 日本語');
	`)
	if err != nil {
		t.Fatal(err)
	}

	app := NewApp(db, "/very/long/path/with/unicode/café/storage_inventory_production.db")
	defer app.sess.Close()
	app.histPath = ""
	app.history = []string{"SELECT 1;", "SELECT * FROM site;", "SHOW TABLES;", "EXPLAIN SELECT * FROM site;"}

	// Execute a query so Data, Explain, and JSON views all have content
	app.activeTab().Editor.SetText("SELECT * FROM site;")
	app.startQuery("SELECT * FROM site;", false)
	app.handleQueryDone(<-app.queryDoneCh)
	app.startExplain("SELECT * FROM site;", false)
	app.handleQueryDone(<-app.queryDoneCh)
	app.switchToJSONView(app.activeTab())
	app.activeTab().SubView = SubViewData

	sizes := [][2]int{
		{1, 1}, {5, 3}, {15, 8}, {23, 9}, {24, 10}, {30, 10},
		{40, 12}, {55, 14}, {80, 24}, {87, 24}, {120, 36}, {200, 50},
	}

	for _, sz := range sizes {
		w, h := sz[0], sz[1]
		app.screen.Resize(w, h)

		// Render across all 3 focus panes and results subviews
		for _, fp := range []FocusPane{FocusSidebar, FocusEditor, FocusResults} {
			app.focus = fp
			for _, sv := range []SubView{SubViewData, SubViewExplain, SubViewJSON} {
				app.activeTab().SubView = sv
				app.Render()
				var buf bytes.Buffer
				if err := app.screen.Flush(&buf); err != nil {
					t.Fatalf("size %dx%d focus=%v sv=%v flush err: %v", w, h, fp, sv, err)
				}
			}
		}

		// Render SQL Editor Insert + Autocomplete popup open
		app.focus = FocusEditor
		ed := app.activeTab().Editor
		ed.SetText("SELECT s")
		ed.HandleKey(Event{IsKey: true, Key: KeyRune, Rune: 'A'}, app.schema.Tables)
		ed.TriggerCompletion(app.schema.Tables)
		app.Render()
		ed.HandleKey(Event{IsKey: true, Key: KeyEsc}, app.schema.Tables)
		ed.HandleKey(Event{IsKey: true, Key: KeyEsc}, app.schema.Tables)

		// Render every modal
		app.activeTab().SubView = SubViewData
		for _, mk := range []ModalKind{ModalHelp, ModalHistory, ModalTimezone, ModalExport, ModalRowInspect} {
			app.modal = mk
			app.modalInput = ""
			app.modalSel = 0
			app.modalScroll = 0
			app.Render()
			var buf bytes.Buffer
			if err := app.screen.Flush(&buf); err != nil {
				t.Fatalf("size %dx%d modal=%v flush err: %v", w, h, mk, err)
			}
		}
		app.modal = ModalNone
	}

	// Verify NO border title collision on 80x24 and 87x24 between SQL Editor NORMAL badge and right hint!
	for _, w := range []int{70, 80, 87, 100} {
		app.screen.Resize(w, 24)
		app.focus = FocusEditor
		app.showSidebar = true
		app.sidebarW = 29
		app.activeTab().Editor.SetText("SELECT * FROM site;")
		app.Render()

		topRow := readScreenRow(app.screen, app.editorRect.x, app.editorRect.y, app.editorRect.w)
		if !strings.Contains(topRow, "SQL Editor") || !strings.Contains(topRow, "NORMAL") {
			t.Fatalf("width=%d: missing SQL Editor or NORMAL badge on border: %q", w, topRow)
		}
		// Immediately after " NORMAL " there must be a border char '─' (not smashed right into hint text!)
		idx := strings.Index(topRow, " NORMAL ")
		afterIdx := idx + len(" NORMAL ")
		if afterIdx < len(topRow) && topRow[afterIdx] != 0xe2 { // '─' starts with 0xe2 in UTF-8
			t.Fatalf("width=%d: NORMAL badge collided with right hint on editor top border: %q", w, topRow)
		}
	}

	// Verify ModalTimezone scrolls to the last timezone on a 12-row terminal!
	app.screen.Resize(80, 12)
	app.modal = ModalTimezone
	app.modalInput = ""
	app.modalSel = len(presetTimezones) - 1 // Australia/Sydney
	app.Render()
	foundLastTZ := false
	for y := 0; y < 12; y++ {
		if strings.Contains(readScreenRow(app.screen, 0, y, 80), presetTimezones[len(presetTimezones)-1]) {
			foundLastTZ = true
			break
		}
	}
	if !foundLastTZ {
		t.Fatalf("ModalTimezone failed to scroll to last timezone %q on 80x12 terminal", presetTimezones[len(presetTimezones)-1])
	}
	app.modal = ModalNone

	// Verify ModalExport input path does NOT overflow below bottom border on a 10-row terminal!
	app.screen.Resize(80, 10)
	app.modal = ModalExport
	app.modalSel = 0
	app.modalInput = "out.csv"
	app.Render()
	bottomRow := readScreenRow(app.screen, 0, 9, 80)
	if strings.Contains(bottomRow, "out.csv") {
		t.Fatalf("ModalExport input overflowed onto bottom bar of 80x10 terminal: %q", bottomRow)
	}
	app.modal = ModalNone

	// Verify Results sub-tab pill click hit-testing matches the exact rendered pills!
	app.screen.Resize(120, 36)
	app.Render()
	resBorderRow := readScreenRow(app.screen, app.resSubRect.x, app.resSubRect.y, app.resSubRect.w)
	for _, tc := range []struct {
		pill string
		want SubView
	}{
		{"2:Explain", SubViewExplain},
		{"3:JSON", SubViewJSON},
		{"1:Data", SubViewData},
	} {
		// Find rune offset of pill inside resBorderRow
		bytePos := strings.Index(resBorderRow, tc.pill)
		if bytePos < 0 {
			t.Fatalf("could not find pill %q in results header %q", tc.pill, resBorderRow)
		}
		runeOff := utf8.RuneCountInString(resBorderRow[:bytePos])
		// Click the FIRST character of the pill text (e.g. '3' in "3:JSON")
		app.HandleEvent(Event{
			IsMouse:     true,
			MouseBtn:    MouseLeft,
			MouseAction: MousePress,
			MouseX:      app.resSubRect.x + runeOff,
			MouseY:      app.resSubRect.y,
		})
		if app.activeTab().SubView != tc.want {
			t.Fatalf("clicking first char of pill %q (relX=%d) switched to %v, want %v",
				tc.pill, runeOff, app.activeTab().SubView, tc.want)
		}
	}
}

// TestStressInputParserFuzzAndEdgeCases verifies ParseInputEvent & InputReader
// against malformed bytes, split sequences, CPR reports, control bytes 0x1c..0x1f,
// C1 control runes, and 5,000 random byte buffers.
func TestStressInputParserFuzzAndEdgeCases(t *testing.T) {
	// 1. ASCII control bytes 0x1c..0x1f must NOT produce printable KeyRune
	for b := byte(0x1c); b <= 0x1f; b++ {
		ev, n, needMore := ParseInputEvent([]byte{b})
		if needMore || n != 1 || ev.Key == KeyRune {
			t.Fatalf("control byte 0x%02x misparsed: ev=%+v n=%d needMore=%v", b, ev, n, needMore)
		}
	}

	// 2. Invalid UTF-8 bytes & C1 control runes must NOT emit bogus KeyRune
	for _, raw := range [][]byte{{0xff}, {0x80}, {0xc2, 0x9b}, {0xc2, 0x85}} {
		ev, n, needMore := ParseInputEvent(raw)
		if needMore || n == 0 || ev.Key == KeyRune {
			t.Fatalf("invalid/C1 bytes %x misparsed as KeyRune: ev=%+v n=%d needMore=%v", raw, ev, n, needMore)
		}
	}

	// 3. Cursor Position Report (ESC [ 24 ; 1 R) must NOT be misparsed as KeyF3!
	ev, n, needMore := ParseInputEvent([]byte("\x1b[24;1R"))
	if needMore || n != 7 || ev.Key == KeyF3 {
		t.Fatalf("CPR sequence ESC[24;1R misparsed as F3: ev=%+v n=%d", ev, n)
	}

	// 4. Horizontal mouse wheel (66/67, or Shift+wheel 68/69) must NOT misfire as MouseWheelDown,
	//    and motion without button (<35;10;5M) must NOT emit a drag event!
	for raw, want := range map[string]MouseButton{
		"\x1b[<66;10;5M": MouseWheelLeft, "\x1b[<67;10;5M": MouseWheelRight,
		"\x1b[<68;10;5M": MouseWheelLeft, "\x1b[<69;10;5M": MouseWheelRight,
	} {
		ev, n, needMore := ParseInputEvent([]byte(raw))
		if needMore || n != len(raw) || !ev.IsMouse || ev.MouseBtn != want {
			t.Fatalf("horizontal wheel %q: got ev=%+v n=%d, want button %v", raw, ev, n, want)
		}
	}
	for _, raw := range []string{"\x1b[<35;10;5M"} {
		ev, n, needMore := ParseInputEvent([]byte(raw))
		if needMore || n != len(raw) || ev.IsMouse {
			t.Fatalf("non-action mouse seq %q should be ignored, got ev=%+v n=%d", raw, ev, n)
		}
	}

	// 5. Split bracketed paste delivered 1 byte at a time
	pastePayload := "SELECT 'line1',\n       'café';\x1b[201~"
	pr, pw := io.Pipe()
	ir := NewInputReader(pr)
	defer ir.Close()
	go func() {
		full := "\x1b[200~" + pastePayload
		for i := 0; i < len(full); i++ {
			_, _ = pw.Write([]byte{full[i]})
		}
		_ = pw.Close()
	}()
	select {
	case pev := <-ir.Events():
		if !pev.IsPaste || pev.PasteText != "SELECT 'line1',\n       'café';" {
			t.Fatalf("1-byte-chunk bracketed paste mismatch: %+v", pev)
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("timed out waiting for split bracketed paste")
	}

	// 6. Random byte fuzzing (5,000 iterations)
	rng := rand.New(rand.NewSource(99))
	for i := 0; i < 5000; i++ {
		ln := 1 + rng.Intn(40)
		buf := make([]byte, ln)
		for j := range buf {
			if rng.Intn(4) == 0 {
				buf[j] = 0x1b
			} else {
				buf[j] = byte(rng.Intn(256))
			}
		}
		// Drain buffer ensuring guaranteed forward progress
		rem := buf
		for len(rem) > 0 {
			_, n, needMore := ParseInputEvent(rem)
			if needMore {
				break
			}
			if n <= 0 || n > len(rem) {
				t.Fatalf("fuzz %d: invalid consumed=%d for len=%d (%x)", i, n, len(rem), rem)
			}
			rem = rem[n:]
		}
	}
}

// TestStressAsyncQueryConcurrencyAndRace exercises async query execution while
// concurrently rendering frames (simulating the 100ms spinner ticker), handling
// resize/mouse events, running transactions, and running commented DDL under -race!
func TestStressAsyncQueryConcurrencyAndRace(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	app := NewApp(db, ":memory:")
	defer app.sess.Close()
	app.histPath = ""
	app.screen.Resize(120, 36)

	queries := []string{
		"-- create initial table\nCREATE TABLE items (id INTEGER PRIMARY KEY, name TEXT);",
		"BEGIN;",
		"INSERT INTO items VALUES (1, 'alpha'), (2, 'beta');",
		"SELECT * FROM items ORDER BY id;",
		"COMMIT;",
		"BEGIN READ ONLY;",
		"SELECT COUNT(*) FROM items;",
		"ROLLBACK;",
		"/* drop table */ DROP TABLE items;",
	}

	for _, q := range queries {
		app.activeTab().Editor.SetText(q)
		app.HandleEvent(Event{IsKey: true, Key: KeyF8})

		// Hammer Render() + mouse/resize events while the background query goroutine executes!
		done := false
		deadline := time.After(3 * time.Second)
		for !done {
			app.Render()
			var frame bytes.Buffer
			if err := app.screen.Flush(&frame); err != nil {
				t.Fatal(err)
			}
			select {
			case qm := <-app.queryDoneCh:
				app.handleQueryDone(qm)
				done = true
			case <-deadline:
				t.Fatalf("query timed out: %q", q)
			default:
				time.Sleep(100 * time.Microsecond)
			}
		}
		if app.activeTab().ErrMsg != "" {
			t.Fatalf("unexpected error for %q: %s", q, app.activeTab().ErrMsg)
		}

		// Check commented CREATE / DROP refreshed the schema tree!
		if strings.Contains(q, "CREATE TABLE items") && len(app.schema.Tables) != 1 {
			t.Fatalf("expected schema tree to refresh after commented CREATE TABLE, got %d tables", len(app.schema.Tables))
		}
		if strings.Contains(q, "DROP TABLE items") && len(app.schema.Tables) != 0 {
			t.Fatalf("expected schema tree to refresh after commented DROP TABLE, got %d tables", len(app.schema.Tables))
		}
		if q == "BEGIN;" && (!app.inTx || app.txReadOnly) {
			t.Fatalf("expected cached inTx=true, txReadOnly=false after BEGIN;")
		}
		if q == "BEGIN READ ONLY;" && (!app.inTx || !app.txReadOnly) {
			t.Fatalf("expected cached inTx=true, txReadOnly=true after BEGIN READ ONLY;")
		}
		if (q == "COMMIT;" || q == "ROLLBACK;") && app.inTx {
			t.Fatalf("expected cached inTx=false after %s", q)
		}
	}

	// Stress 20 rapid TX + Render + Mouse + Resize cycles under -race
	for i := 0; i < 20; i++ {
		for _, sql := range []string{"BEGIN;", "SELECT 1;", "COMMIT;", "BEGIN READ ONLY;", "ROLLBACK;"} {
			app.activeTab().Editor.SetText(sql)
			app.HandleEvent(Event{IsKey: true, Key: KeyF8})
			for {
				app.Render()
				// Attempt clicking TZ badge while query is running (must be ignored safely without racing sess!)
				if app.tzBadgeRect.w > 0 {
					app.HandleEvent(Event{IsMouse: true, MouseBtn: MouseLeft, MouseAction: MousePress, MouseX: app.tzBadgeRect.x, MouseY: app.tzBadgeRect.y})
				}
				select {
				case qm := <-app.queryDoneCh:
					app.handleQueryDone(qm)
					goto nextSQL
				default:
				}
			}
		nextSQL:
		}
	}

	// Verify tab pointer safety: start query on Tab 0, switch to Tab 1, results still land on Tab 0!
	app.HandleEvent(Event{IsKey: true, Key: KeyCtrlT}) // now 2 tabs, curTab = 1
	app.curTab = 0
	tab0 := app.tabs[0]
	tab1 := app.tabs[1]
	tab0.Editor.SetText("SELECT 42 AS answer;")
	app.HandleEvent(Event{IsKey: true, Key: KeyF8})
	app.curTab = 1 // switch away while query is in flight
	qm := <-app.queryDoneCh
	app.handleQueryDone(qm)
	if tab0.Grid.RowCount() != 1 || tab1.Grid.RowCount() != 0 {
		t.Fatalf("in-flight query result landed on wrong tab: tab0=%d rows, tab1=%d rows", tab0.Grid.RowCount(), tab1.Grid.RowCount())
	}

	// Verify closing the source tab before handleQueryDone never panics or corrupts remaining tabs
	app.curTab = 0
	tab0.Editor.SetText("SELECT 99;")
	app.HandleEvent(Event{IsKey: true, Key: KeyF8})
	app.tabs = app.tabs[1:] // simulate closed source tab
	app.curTab = 0
	qm2 := <-app.queryDoneCh
	app.handleQueryDone(qm2)
	if tab1.Grid.RowCount() != 0 {
		t.Fatalf("closed tab query leaked into remaining tab: got %d rows", tab1.Grid.RowCount())
	}
}

// TestStressSchemaTreeAndGridEdgeCases checks SchemaTree collapse-from-column
// selection, ResultGrid header separator background consistency, and border clicks.
func TestStressSchemaTreeAndGridEdgeCases(t *testing.T) {
	// 1. SchemaTree.ToggleExpand while on a column row must keep selection on parent table
	st := &SchemaTree{
		Tables: []TableMeta{
			{Name: "alpha", Expanded: true, Columns: []ColumnMeta{{Name: "id", Type: "INT"}, {Name: "val", Type: "TEXT"}}},
			{Name: "beta", Columns: []ColumnMeta{{Name: "id", Type: "INT"}}},
		},
	}
	st.rebuild()
	// Select column "val" (index 2: 0=alpha, 1=id, 2=val, 3=beta)
	st.sel = 2
	st.ToggleExpand()
	tm, ok := st.SelectedTable()
	if !ok || tm.Name != "alpha" {
		t.Fatalf("ToggleExpand on column row moved selection to %v (ok=%v), want parent table 'alpha'", tm, ok)
	}

	// 2. ResultGrid header column separator '│' must match HeaderCell background (no dark gashes)
	g := NewResultGrid()
	g.SetResult(&sandb.Result{
		Columns: []string{"id", "name", "status"},
		Rows:    []sandb.Row{{types.IntValue(1), types.TextValue("vsp01"), types.TextValue("online")}},
	})
	sc := NewScreen(80, 12)
	th := DefaultTheme()
	g.Render(sc, th, 0, 0, 80, 12, true)
	foundSep := false
	for x := 0; x < 80; x++ {
		c := sc.CellAt(x, 0)
		if c.Ch == '│' {
			foundSep = true
			if c.Style.BG != th.HeaderCell.BG {
				t.Fatalf("ResultGrid header separator '│' at x=%d has BG=%d, want HeaderCell.BG=%d", x, c.Style.BG, th.HeaderCell.BG)
			}
		}
	}
	if !foundSep {
		t.Fatalf("expected at least one '│' separator in ResultGrid header")
	}

	// 3. Clicking the bottom border of Results pane must NOT select an off-screen row
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	app := NewApp(db, ":memory:")
	defer app.sess.Close()
	app.histPath = ""
	app.screen.Resize(100, 20)
	manyRows := make([]sandb.Row, 50)
	for i := 0; i < 50; i++ {
		manyRows[i] = sandb.Row{types.IntValue(int64(i + 1))}
	}
	app.activeTab().Grid.SetResult(&sandb.Result{Columns: []string{"id"}, Rows: manyRows})
	app.activeTab().Grid.selRow = 0
	app.Render()
	// Click directly on the bottom border of resultsRect
	app.HandleEvent(Event{
		IsMouse:     true,
		MouseBtn:    MouseLeft,
		MouseAction: MousePress,
		MouseX:      app.resultsRect.x + 6,
		MouseY:      app.resultsRect.y + app.resultsRect.h - 1,
	})
	if app.activeTab().Grid.selRow != 0 {
		t.Fatalf("clicking bottom border of results box selected row %d, want unchanged 0", app.activeTab().Grid.selRow)
	}

	// 4. Wide 100-column ResultGrid with NULLs, BLOBs, Timestamps, horizontal scroll & sort/filter
	const numCols = 100
	cols := make([]string, numCols)
	for i := 0; i < numCols; i++ {
		cols[i] = fmt.Sprintf("col_%03d", i)
	}
	wideRows := make([]sandb.Row, 20)
	for r := 0; r < 20; r++ {
		row := make(sandb.Row, numCols)
		for c := 0; c < numCols; c++ {
			switch (r + c) % 5 {
			case 0:
				row[c] = types.NullValue()
			case 1:
				row[c] = types.IntValue(int64(r*100 + c))
			case 2:
				row[c] = types.TextValue(fmt.Sprintf("val_%d_%d_café", r, c))
			case 3:
				row[c] = types.BlobValue([]byte{0xde, 0xad, 0xbe, 0xef})
			case 4:
				row[c] = types.BoolValue(r%2 == 0)
			}
		}
		wideRows[r] = row
	}
	wg := NewResultGrid()
	wg.SetResult(&sandb.Result{Columns: cols, Rows: wideRows})
	wsc := NewScreen(80, 14)
	for c := 0; c < numCols; c += 7 {
		wg.selCol = c
		wg.Render(wsc, th, 0, 0, 80, 14, true)
	}
	wg.ToggleSort(1)
	wg.ToggleSort(1)
	wg.Render(wsc, th, 0, 0, 80, 14, true)
	// Also test 0-row result grid
	wg.SetResult(&sandb.Result{Columns: cols, Rows: nil})
	wg.Render(wsc, th, 0, 0, 80, 14, true)
}

// TestStressFullAppChaosFuzz drives the entire TUI App through 3,000 randomized
// keyboard, mouse, drag, wheel, paste, modal, tab, resize, and async query events
// while rendering & flushing frames continuously under -race.
func TestStressFullAppChaosFuzz(t *testing.T) {
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE site (site_id INTEGER PRIMARY KEY, code TEXT NOT NULL);
		CREATE TABLE host (host_id INTEGER PRIMARY KEY, site_id INTEGER REFERENCES site(site_id), hostname TEXT);
		INSERT INTO site VALUES (1, 'DC1'), (2, 'DC2');
		INSERT INTO host VALUES (10, 1, 'esx01'), (20, 2, 'esx02');
	`)
	if err != nil {
		t.Fatal(err)
	}

	app := NewApp(db, ":memory:")
	defer func() {
		if app.runCancel != nil {
			app.runCancel()
		}
		app.runWG.Wait()
		app.sess.Close()
	}()
	app.histPath = "" // do not touch user's ~/.sandb_history during fuzzing
	exportDir := t.TempDir()

	rng := rand.New(rand.NewSource(2026))
	keys := []KeyCode{
		KeyRune, KeyEnter, KeyTab, KeyBackTab, KeyBackspace, KeyDelete, KeyEsc,
		KeyUp, KeyDown, KeyLeft, KeyRight, KeyHome, KeyEnd, KeyPgUp, KeyPgDn,
		KeyCtrlUp, KeyCtrlDown, KeyAltUp, KeyAltDown, KeyAltLeft, KeyAltRight,
		KeyF1, KeyF2, KeyF3, KeyF4, KeyF6, KeyF7, KeyF8,
		KeyCtrlB, KeyCtrlC, KeyCtrlD, KeyCtrlE, KeyCtrlG, KeyCtrlH, KeyCtrlL,
		KeyCtrlN, KeyCtrlP, KeyCtrlR, KeyCtrlT, KeyCtrlU, KeyCtrlW, KeyAltDigit,
	}
	runes := []rune{
		'i', 'a', 'o', 'v', 'V', 'd', 'c', 'y', 'p', 'u', '.', '/', '?', 'n', 'N',
		'h', 'j', 'k', 'l', 'w', 'b', 'e', 'g', 'G', '0', '$', '%', 's', 'r', 'x',
		':', '&', ',', '1', '2', '3', '[', ']', '+', '-', ' ', '\'', '(', ')', ';', 'A', 'K', 'İ',
	}
	buttons := []MouseButton{MouseLeft, MouseRight, MouseWheelUp, MouseWheelDown, MouseWheelLeft, MouseWheelRight}
	actions := []MouseAction{MousePress, MouseDrag, MouseRelease}

	for step := 0; step < 3000; step++ {
		// Drain any completed async query non-blockingly
		select {
		case qm := <-app.queryDoneCh:
			app.handleQueryDone(qm)
		default:
		}

		// Keep modalInput pointed into t.TempDir if Export modal happens to open
		if app.modal == ModalExport {
			app.modalInput = exportDir + "/fuzz_out.csv"
		}

		roll := rng.Intn(100)
		switch {
		case roll < 60:
			k := keys[rng.Intn(len(keys))]
			ev := Event{IsKey: true, Key: k}
			if k == KeyRune {
				ev.Rune = runes[rng.Intn(len(runes))]
			} else if k == KeyAltDigit {
				ev.Rune = rune('1' + rng.Intn(9))
			}
			app.HandleEvent(ev)
		case roll < 88:
			sw, sh := app.screen.Size()
			app.HandleEvent(Event{
				IsMouse:     true,
				MouseBtn:    buttons[rng.Intn(len(buttons))],
				MouseAction: actions[rng.Intn(len(actions))],
				MouseX:      rng.Intn(sw+6) - 3,
				MouseY:      rng.Intn(sh+6) - 3,
			})
		case roll < 94:
			app.HandleEvent(Event{IsPaste: true, PasteText: "SELECT * FROM site;\n-- café K"})
		default:
			w := 10 + rng.Intn(140)
			h := 6 + rng.Intn(44)
			app.screen.Resize(w, h)
		}

		// Reset quit flag if Ctrl-C happened to quit in idle Normal mode
		app.quit = false

		// Verify core App invariants
		if len(app.tabs) < 1 {
			t.Fatalf("step %d: app.tabs became empty", step)
		}
		if app.curTab < 0 || app.curTab >= len(app.tabs) {
			t.Fatalf("step %d: curTab=%d out of range [0,%d)", step, app.curTab, len(app.tabs))
		}
		assertEditorInvariants(t, app.activeTab().Editor, fmt.Sprintf("chaos step %d", step))

		if step%8 == 0 {
			app.Render()
			var buf bytes.Buffer
			if err := app.screen.Flush(&buf); err != nil {
				t.Fatalf("chaos step %d Flush failed: %v", step, err)
			}
		}
	}

	// Cleanly drain any final in-flight query before defer closes session
	if app.running {
		qm := <-app.queryDoneCh
		app.handleQueryDone(qm)
	}
}
