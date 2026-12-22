package tui

import (
	"fmt"
	"strings"
	"testing"

	"sandb/internal/types"
	"sandb/pkg/sandb"
)

func newNavTestApp(t *testing.T) *App {
	t.Helper()
	db, err := sandb.Open(":memory:")
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(db, ":memory:")
	app.histPath = ""
	t.Cleanup(func() {
		app.sess.Close()
		db.Close()
	})
	app.screen.Resize(120, 30)
	app.Render()
	return app
}

// send feeds raw terminal bytes through the real input parser.
func send(t *testing.T, app *App, raw string) {
	t.Helper()
	data := []byte(raw)
	for len(data) > 0 {
		ev, n, more := ParseInputEvent(data)
		if more || n == 0 {
			t.Fatalf("incomplete input %q", data)
		}
		data = data[n:]
		app.HandleEvent(ev)
	}
	app.Render()
}

func TestCtrlWSwitchesPanes(t *testing.T) {
	app := newNavTestApp(t)
	const S, E, R = FocusSidebar, FocusEditor, FocusResults
	steps := []struct {
		keys string
		want FocusPane
	}{
		{"\x17j", R}, {"\x17j", R}, {"\x17k", E}, {"\x17k", E}, {"\x17l", E},
		{"\x17h", S}, {"\x17j", S}, {"\x17l", E},
		{"\x17j", R}, {"\x17h", S}, {"\x17l", R}, // returns to the pane it came from
		{"\x17p", S}, {"\x17p", R},
		{"\x17w", S}, {"\x17\x17", E}, {"\x17W", S}, {"\x17W", R}, {"\x17W", E},
		{"\x17\x0a", R}, {"\x17\x0b", E}, {"\x17\x08", S}, {"\x17\x0c", E}, // Ctrl held
		{"\x17\x1b[B", R}, {"\x17\x1b[A", E}, {"\x17\x1b[D", S}, {"\x17\x1b[C", E},
	}
	for i, s := range steps {
		send(t, app, s.keys)
		if app.focus != s.want || app.winPending {
			t.Fatalf("step %d %q: focus=%v pending=%v, want %v", i, s.keys, app.focus, app.winPending, s.want)
		}
	}

	// The bottom bar lists the window commands while the prefix is pending.
	send(t, app, "\x17")
	if bar := readScreenRow(app.screen, 0, 29, 120); !strings.Contains(bar, "h/j/k/l:Go to pane") {
		t.Fatalf("no window hints in bottom bar: %q", bar)
	}
	send(t, app, "q")

	// An unknown key cancels the prefix and is not passed to the pane.
	text := app.activeTab().Editor.Text()
	send(t, app, "\x17x")
	if app.winPending || app.activeTab().Editor.Text() != text {
		t.Fatal("unknown window command reached the editor")
	}

	// A hidden sidebar is never focused.
	send(t, app, "\x17h\x02")
	for _, k := range []string{"\x17h", "\x17p", "\x17W", "\x17w", "\x17w"} {
		send(t, app, k)
		if app.focus == S {
			t.Fatalf("%q focused the hidden sidebar", k)
		}
	}
}

func TestCtrlWInsertModeFiltersAndTabs(t *testing.T) {
	app := newNavTestApp(t)
	ed := app.activeTab().Editor
	ed.SetText("")

	// Insert mode keeps Ctrl-W as delete-word.
	send(t, app, "ifoo bar\x17")
	if app.winPending || strings.TrimSpace(ed.Text()) != "foo" {
		t.Fatalf("Ctrl-W in Insert mode: pending=%v text=%q", app.winPending, ed.Text())
	}
	app.HandleEvent(Event{IsKey: true, Key: KeyEsc})

	// A pending operator is dropped rather than applied on return.
	send(t, app, "d\x17j\x17kw")
	if strings.TrimSpace(ed.Text()) != "foo" {
		t.Fatalf("pending operator survived pane switch: %q", ed.Text())
	}

	// Leaving a filter prompt closes it but keeps the filter.
	send(t, app, "\x17h/ab\x17l")
	if app.focus != FocusEditor || app.schema.Filtering || app.schema.Filter != "ab" {
		t.Fatalf("focus=%v filtering=%v filter=%q", app.focus, app.schema.Filtering, app.schema.Filter)
	}

	// Ctrl-W alone no longer closes a tab; Ctrl-W c does, but never the last one.
	send(t, app, "\x14")
	send(t, app, "\x17j")
	if len(app.tabs) != 2 {
		t.Fatalf("tabs=%d after pane switch, want 2", len(app.tabs))
	}
	send(t, app, "\x17c\x17c")
	if len(app.tabs) != 1 {
		t.Fatalf("tabs=%d after closing, want 1", len(app.tabs))
	}
}

func TestHorizontalWheelScrollsResults(t *testing.T) {
	app := newNavTestApp(t)
	var cols []string
	var row sandb.Row
	for i := 0; i < 30; i++ {
		cols = append(cols, fmt.Sprintf("column_%02d", i))
		row = append(row, types.TextValue(strings.Repeat("v", 5+i%20)))
	}
	tab := app.activeTab()
	g := tab.Grid
	g.SetResult(&sandb.Result{Columns: cols, Rows: []sandb.Row{row}})
	app.Render()

	at := func(btn int) string {
		return fmt.Sprintf("\x1b[<%d;%d;%dM", btn, app.resultsRect.x+10, app.resultsRect.y+3)
	}
	for _, b := range []struct{ left, right int }{{66, 67}, {68, 69}} { // tilt, Shift+wheel
		for i := 1; i <= 5; i++ {
			send(t, app, at(b.right))
			if g.scrollCol != i {
				t.Fatalf("button %d: scrollCol=%d after render, want %d", b.right, g.scrollCol, i)
			}
		}
		for i := 0; i < 60; i++ {
			send(t, app, at(b.right))
		}
		end := g.lastColPos[len(g.lastColPos)-1]
		if end.colIdx != 29 || end.width != g.colWidths[29] || len(g.lastColPos) < 2 {
			t.Fatalf("right end: last span %+v of %d spans", end, len(g.lastColPos))
		}
		for i := 0; i < 60; i++ {
			send(t, app, at(b.left))
		}
		if g.scrollCol != 0 {
			t.Fatalf("button %d: scrollCol=%d, want 0", b.left, g.scrollCol)
		}
	}

	// Outside the results pane nothing moves.
	send(t, app, fmt.Sprintf("\x1b[<67;%d;%dM", app.editorRect.x+3, app.editorRect.y+2))
	if g.scrollCol != 0 {
		t.Fatal("wheel over the editor scrolled the results")
	}

	// EXPLAIN and JSON views scroll to the end of the longest line and back.
	long := strings.Repeat("é", 300) + "END"
	tab.ExplainLines, tab.JSONLines, tab.JSONDirty = []string{long, "x"}, []string{long, "x"}, false
	for _, sv := range []SubView{SubViewExplain, SubViewJSON} {
		tab.SubView = sv
		for i := 0; i < 100; i++ {
			send(t, app, at(67))
		}
		r := app.resultsRect
		if got := readScreenRow(app.screen, r.x+1, r.y+1, r.w-2); !strings.HasSuffix(strings.TrimSpace(got), "éEND") {
			t.Fatalf("view %v: end of line not visible: %q", sv, got)
		}
		for i := 0; i < 100; i++ {
			send(t, app, at(66))
		}
	}
	if tab.ExplainHScroll != 0 || tab.JSONHScroll != 0 {
		t.Fatal("text views did not scroll back to the start")
	}
}
