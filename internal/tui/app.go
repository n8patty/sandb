package tui

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"sandb/pkg/sandb"
)

type FocusPane uint8

const (
	FocusSidebar FocusPane = iota
	FocusEditor
	FocusResults
)

type SubView uint8

const (
	SubViewData SubView = iota
	SubViewExplain
	SubViewJSON
)

type DragMode uint8

const (
	dragNone DragMode = iota
	dragEditorResults
	dragSidebar
)

type rect struct {
	x, y, w, h int
}

func (r rect) contains(px, py int) bool {
	return px >= r.x && px < r.x+r.w && py >= r.y && py < r.y+r.h
}

type QueryTab struct {
	Title          string
	Editor         *SQLEditor
	Grid           *ResultGrid
	ExplainLines   []string
	ExplainScroll  int
	ExplainHScroll int
	JSONLines      []string
	JSONScroll     int
	JSONHScroll    int
	JSONDirty      bool
	SubView        SubView
	StatusMsg      string
	ErrMsg         string
	Duration       time.Duration
}

func newQueryTab(num int, initialSQL string) *QueryTab {
	return &QueryTab{
		Title:     fmt.Sprintf("Query %d", num),
		Editor:    NewSQLEditor(initialSQL),
		Grid:      NewResultGrid(),
		JSONDirty: true,
	}
}

type queryResultMsg struct {
	tab       *QueryTab
	isExplain bool
	sql       string
	res       *sandb.Result
	err       error
	dur       time.Duration
}

// App is the full-screen pure-Go interactive TUI for querying a sandb database.
type App struct {
	db     *sandb.DB
	sess   *sandb.Session
	dbPath string
	theme  Theme
	screen *Screen

	schema *SchemaTree
	tabs   []*QueryTab
	curTab int
	nextID int

	focus        FocusPane
	prevFocus    FocusPane // last focused pane (Ctrl-W p)
	lastRight    FocusPane // last focused pane right of the sidebar (Ctrl-W l)
	winPending   bool      // Ctrl-W pressed, waiting for the window command key
	showSidebar  bool
	sidebarW     int
	editorHeight int

	timezone   string
	inTx       bool
	txReadOnly bool
	history    []string
	histPath   string

	// Async query state
	running     bool
	runStart    time.Time
	runCancel   context.CancelFunc
	runSpinner  int
	runWG       sync.WaitGroup
	queryDoneCh chan queryResultMsg

	// Modal state
	modal       ModalKind
	modalInput  string
	modalSel    int
	modalScroll int

	// Mouse double-click & divider drag tracking
	lastClickTime time.Time
	lastClickX    int
	lastClickY    int
	dragMode      DragMode
	dragOffset    int

	// Cached layout rects for mouse hit-testing
	topBarRect     rect
	tzBadgeRect    rect
	sidebarRect    rect
	tabBarRect     rect
	editorRect     rect
	resSubRect     rect
	resultsRect    rect
	tabHitSpans    []tabHitSpan
	subTabHitSpans []subTabHitSpan

	quit bool
}

type tabHitSpan struct {
	idx    int
	startX int
	endX   int
}

type subTabHitSpan struct {
	sv     SubView
	startX int
	endX   int
}

// NewApp constructs a TUI App bound to db (useful both for live Run and headless unit testing).
func NewApp(db *sandb.DB, dbPath string) *App {
	sess := db.NewSession()
	app := &App{
		db:           db,
		sess:         sess,
		dbPath:       dbPath,
		theme:        DefaultTheme(),
		screen:       NewScreen(120, 36),
		schema:       &SchemaTree{},
		focus:        FocusEditor,
		prevFocus:    FocusEditor,
		lastRight:    FocusEditor,
		showSidebar:  true,
		sidebarW:     29,
		editorHeight: 9,
		timezone:     "UTC",
		queryDoneCh:  make(chan queryResultMsg, 4),
		nextID:       1,
	}

	if home, err := os.UserHomeDir(); err == nil && home != "" {
		app.histPath = filepath.Join(home, ".sandb_history")
		app.loadHistory()
	}

	_ = app.schema.Load(sess)
	app.refreshTimezone()
	app.syncTxState()

	defaultSQL := "SHOW TABLES;"
	if len(app.schema.Tables) > 0 {
		defaultSQL = fmt.Sprintf("SELECT * FROM %s LIMIT 100;", quoteIdentIfNeeded(app.schema.Tables[0].Name))
	}
	app.tabs = []*QueryTab{newQueryTab(1, defaultSQL)}
	app.nextID = 2
	return app
}

// Run launches the interactive full-screen TUI on stdin/stdout until the user quits.
func Run(db *sandb.DB, dbPath string) error {
	if !isTerminal(os.Stdin) || !isTerminal(os.Stdout) {
		return fmt.Errorf("sandb TUI requires an interactive terminal (TTY)")
	}

	origState, err := makeRaw(os.Stdin)
	if err != nil {
		return fmt.Errorf("failed to enable raw terminal mode: %w", err)
	}

	// Always restore terminal state cleanly even on panic
	cleanup := func() {
		_, _ = os.Stdout.WriteString("\x1b[0 q\x1b[?2004l\x1b[?1006l\x1b[?1002l\x1b[?1000l\x1b[?25h\x1b[0m\x1b[?1049l")
		restoreRaw(os.Stdin, origState)
	}
	defer cleanup()

	// Enter alternate screen buffer, hide cursor, enable SGR mouse & bracketed paste
	_, _ = os.Stdout.WriteString("\x1b[?1049h\x1b[2J\x1b[H\x1b[?25l\x1b[?1000h\x1b[?1002h\x1b[?1006h\x1b[?2004h")

	app := NewApp(db, dbPath)
	defer app.sess.Close()

	w, h := getTermSize(os.Stdout)
	app.screen.Resize(w, h)

	// Automatically preview the first table on launch if tables exist
	if len(app.schema.Tables) > 0 {
		app.startQuery(app.activeTab().Editor.Text(), false)
	}

	ir := NewInputReader(os.Stdin)
	defer ir.Close()

	resizeCh := make(chan struct{}, 2)
	stopResize := watchResize(resizeCh)
	defer stopResize()

	ticker := time.NewTicker(100 * time.Millisecond)
	defer ticker.Stop()

	app.Render()
	_ = app.screen.Flush(os.Stdout)

	for !app.quit {
		dirty := false
		select {
		case ev, ok := <-ir.Events():
			if !ok {
				app.quit = true
				break
			}
			app.HandleEvent(ev)
			dirty = true
			// Drain any burst events (fast scrolling/typing) before flushing frame!
		drain:
			for !app.quit {
				select {
				case nextEv, ok := <-ir.Events():
					if !ok {
						app.quit = true
						break drain
					}
					app.HandleEvent(nextEv)
				default:
					break drain
				}
			}

		case <-resizeCh:
			nw, nh := getTermSize(os.Stdout)
			app.screen.Resize(nw, nh)
			dirty = true

		case qm := <-app.queryDoneCh:
			app.handleQueryDone(qm)
			dirty = true

		case <-ticker.C:
			if app.running {
				app.runSpinner = (app.runSpinner + 1) % len(spinnerFrames)
				dirty = true
			}
		}

		if dirty && !app.quit {
			app.Render()
			_ = app.screen.Flush(os.Stdout)
		}
	}

	if app.runCancel != nil {
		app.runCancel()
	}
	app.runWG.Wait()
	return nil
}

var spinnerFrames = []rune{'⠋', '⠙', '⠹', '⠸', '⠼', '⠴', '⠦', '⠧', '⠇', '⠏'}

func (a *App) activeTab() *QueryTab {
	if a.curTab < 0 || a.curTab >= len(a.tabs) {
		a.curTab = 0
	}
	return a.tabs[a.curTab]
}

func (a *App) syncTxState() {
	if a.sess != nil {
		a.inTx = a.sess.InTx()
		a.txReadOnly = a.sess.TxReadOnly()
	}
}

func (a *App) refreshTimezone() {
	if res, err := a.sess.Query("SHOW TIME ZONE"); err == nil && len(res.Rows) > 0 && len(res.Rows[0]) > 0 {
		a.timezone = res.Rows[0][0].AsText()
	}
}

func (a *App) applyTimezone(tz string) {
	if a.running {
		return
	}
	q := fmt.Sprintf("SET TIME ZONE '%s'", strings.ReplaceAll(tz, "'", "''"))
	if strings.EqualFold(tz, "LOCAL") || strings.EqualFold(tz, "DEFAULT") {
		q = "SET TIME ZONE " + strings.ToUpper(tz)
	}
	res, err := a.sess.Exec(q)
	a.syncTxState()
	tab := a.activeTab()
	if err != nil {
		tab.ErrMsg = err.Error()
		return
	}
	a.refreshTimezone()
	tab.ErrMsg = ""
	tab.StatusMsg = res.Message
}

func (a *App) startQuery(rawSQL string, explainAnalyze bool) {
	if a.running {
		return
	}
	q := strings.TrimSpace(rawSQL)
	if q == "" {
		return
	}
	a.appendHistory(q)

	tab := a.activeTab()
	execQ := q
	if explainAnalyze {
		execQ = "EXPLAIN ANALYZE " + q
	}

	ctx, cancel := context.WithCancel(context.Background())
	a.running = true
	a.runStart = time.Now()
	a.runCancel = cancel
	a.runSpinner = 0
	a.runWG.Add(1)

	go func() {
		defer a.runWG.Done()
		t0 := time.Now()
		res, err := a.sess.ExecContext(ctx, execQ)
		dur := time.Since(t0)
		a.queryDoneCh <- queryResultMsg{
			tab:       tab,
			isExplain: explainAnalyze,
			sql:       q,
			res:       res,
			err:       err,
			dur:       dur,
		}
	}()
}

func (a *App) startExplain(rawSQL string, analyze bool) {
	if a.running {
		return
	}
	q := strings.TrimSpace(rawSQL)
	if q == "" {
		return
	}
	prefix := "EXPLAIN "
	if analyze {
		prefix = "EXPLAIN ANALYZE "
	}
	tab := a.activeTab()
	ctx, cancel := context.WithCancel(context.Background())
	a.running = true
	a.runStart = time.Now()
	a.runCancel = cancel
	a.runSpinner = 0
	a.runWG.Add(1)

	go func() {
		defer a.runWG.Done()
		t0 := time.Now()
		res, err := a.sess.ExecContext(ctx, prefix+q)
		dur := time.Since(t0)
		a.queryDoneCh <- queryResultMsg{
			tab:       tab,
			isExplain: true,
			sql:       q,
			res:       res,
			err:       err,
			dur:       dur,
		}
	}()
}

func (a *App) handleQueryDone(qm queryResultMsg) {
	a.running = false
	if a.runCancel != nil {
		a.runCancel()
		a.runCancel = nil
	}
	a.syncTxState()

	// Locate target tab by pointer (safe even if tabs were reordered or closed)
	var tab *QueryTab
	for _, t := range a.tabs {
		if t == qm.tab {
			tab = t
			break
		}
	}
	if tab == nil {
		return
	}
	tab.Duration = qm.dur

	if qm.err != nil {
		tab.ErrMsg = qm.err.Error()
		tab.StatusMsg = ""
		return
	}
	tab.ErrMsg = ""

	if qm.isExplain {
		var lines []string
		if qm.res != nil {
			for _, r := range qm.res.Rows {
				if len(r) > 0 {
					lines = append(lines, r[0].AsText())
				}
			}
		}
		tab.ExplainLines = lines
		tab.ExplainScroll = 0
		tab.ExplainHScroll = 0
		tab.SubView = SubViewExplain
		tab.StatusMsg = fmt.Sprintf("EXPLAIN completed in %s", formatDur(qm.dur))
		return
	}

	if qm.res != nil && len(qm.res.Columns) > 0 {
		tab.Grid.SetResult(qm.res)
		tab.JSONDirty = true
		tab.JSONLines = nil
		tab.JSONScroll = 0
		tab.JSONHScroll = 0
		tab.SubView = SubViewData
		tab.StatusMsg = fmt.Sprintf("%d rows × %d cols (%s)", len(qm.res.Rows), len(qm.res.Columns), formatDur(qm.dur))
	} else if qm.res != nil {
		msg := qm.res.Message
		if msg == "" {
			msg = fmt.Sprintf("OK (%d rows affected)", qm.res.RowsAffected)
		}
		tab.StatusMsg = fmt.Sprintf("%s (%s)", msg, formatDur(qm.dur))
	}

	// Refresh schema / timezone on DDL, ANALYZE, SET TIME ZONE, or DML (even after comments or in multi-statement scripts)
	if sqlContainsAnyKeyword(qm.sql, "CREATE", "DROP", "ALTER", "ANALYZE", "INSERT", "UPDATE", "DELETE", "COMMIT", "END", "ROLLBACK") ||
		(qm.res != nil && (len(qm.res.Columns) == 0 || qm.res.RowsAffected > 0)) {
		_ = a.schema.Load(a.sess)
	}
	if sqlContainsAnyKeyword(qm.sql, "SET") {
		a.refreshTimezone()
	}
	a.syncTxState()
}

// sqlContainsAnyKeyword scans SQL identifiers (ignoring -- and /* */ comments and string literals)
// and reports whether any uppercase keyword matches.
func sqlContainsAnyKeyword(src string, keywords ...string) bool {
	kwSet := make(map[string]struct{}, len(keywords))
	for _, k := range keywords {
		kwSet[k] = struct{}{}
	}
	n := len(src)
	for i := 0; i < n; {
		c := src[i]
		if c == '-' && i+1 < n && src[i+1] == '-' {
			i += 2
			for i < n && src[i] != '\n' {
				i++
			}
			continue
		}
		if c == '/' && i+1 < n && src[i+1] == '*' {
			i += 2
			for i+1 < n && !(src[i] == '*' && src[i+1] == '/') {
				i++
			}
			if i+1 < n {
				i += 2
			}
			continue
		}
		if c == '\'' {
			i++
			for i < n {
				if src[i] == '\'' {
					if i+1 < n && src[i+1] == '\'' {
						i += 2
						continue
					}
					i++
					break
				}
				i++
			}
			continue
		}
		if unicode.IsLetter(rune(c)) || c == '_' {
			j := i + 1
			for j < n && (unicode.IsLetter(rune(src[j])) || unicode.IsDigit(rune(src[j])) || src[j] == '_') {
				j++
			}
			if _, ok := kwSet[strings.ToUpper(src[i:j])]; ok {
				return true
			}
			i = j
			continue
		}
		i++
	}
	return false
}

// HandleEvent processes a single keyboard, mouse, or paste event.
func (a *App) HandleEvent(ev Event) {
	before := a.focus
	defer func() {
		if a.focus != before {
			a.prevFocus = before
		}
		if a.focus != FocusSidebar {
			a.lastRight = a.focus
		}
	}()

	if ev.IsMouse || ev.IsPaste {
		a.winPending = false
	}
	if ev.IsMouse {
		a.handleMouse(ev)
		return
	}
	if ev.IsPaste {
		if a.modal == ModalNone && !a.running {
			a.focus = FocusEditor
			ed := a.activeTab().Editor
			if ed.InCommand() {
				ed.insertCommandText(ev.PasteText)
				return
			}
			if ed.mode == ModeVisual || ed.mode == ModeVisualLine {
				ed.mode = ModeNormal
			}
			ed.cancelPrompt()
			ed.clearPending()
			ed.InsertText(ev.PasteText)
			if ed.mode == ModeNormal {
				ed.clampNormalCol()
			}
		}
		return
	}
	if !ev.IsKey {
		return
	}
	a.activeTab().Editor.msg = ""

	// Cancel in-flight query with Ctrl-C or Esc
	if a.running {
		if ev.Key == KeyCtrlC || ev.Key == KeyEsc {
			if a.runCancel != nil {
				a.runCancel()
			}
		} else if ev.Key == KeyCtrlQ {
			if a.runCancel != nil {
				a.runCancel()
			}
			a.quit = true
		}
		return
	}

	// Active modal intercepts all keys
	if a.modal != ModalNone {
		if ev.Key == KeyCtrlQ {
			a.quit = true
			return
		}
		a.handleModalKey(ev)
		return
	}

	if a.winPending {
		a.winPending = false
		if ev.Key != KeyCtrlQ {
			a.handleWindowKey(ev)
			return
		}
	}

	// Global shortcuts
	switch ev.Key {
	case KeyCtrlQ:
		a.quit = true
		return
	case KeyCtrlC:
		// In Vim Editor (Insert/Visual/Search/Pending/Complete), Ctrl-C returns to Normal mode like real Vim!
		tab := a.activeTab()
		if a.focus == FocusEditor && tab.Editor.HasPendingOrModalState() {
			tab.Editor.HandleKey(ev, a.schema.Tables)
			return
		}
		if tab.Editor.compOpen {
			tab.Editor.compOpen = false
			return
		}
		if a.schema.Filtering {
			a.schema.Filtering = false
			a.schema.Filter = ""
			a.schema.rebuild()
			return
		}
		if tab.Grid.Filtering {
			tab.Grid.Filtering = false
			tab.Grid.Filter = ""
			tab.Grid.rebuildView()
			return
		}
		a.quit = true
		return
	case KeyF1:
		a.dragMode = dragNone
		a.modal = ModalHelp
		a.modalScroll = 0
		return
	case KeyF2, KeyBackTab:
		a.cycleFocus()
		return
	case KeyF3, KeyCtrlH:
		a.dragMode = dragNone
		a.modal = ModalHistory
		a.modalInput = ""
		a.modalSel = 0
		return
	case KeyF4, KeyCtrlG:
		a.dragMode = dragNone
		a.modal = ModalTimezone
		a.modalInput = ""
		a.modalSel = 0
		return
	case KeyF8, KeyCtrlE, KeyCtrlEnter, KeyAltEnter:
		a.startQuery(a.activeTab().Editor.Text(), false)
		return
	case KeyF6:
		a.startExplain(a.activeTab().Editor.Text(), false)
		return
	case KeyF7:
		a.startExplain(a.activeTab().Editor.Text(), true)
		return
	case KeyCtrlUp, KeyAltUp:
		a.resizeEditor(-1)
		return
	case KeyCtrlDown, KeyAltDown:
		a.resizeEditor(1)
		return
	case KeyAltLeft:
		a.resizeSidebar(-3)
		return
	case KeyAltRight:
		a.resizeSidebar(3)
		return
	case KeyCtrlB:
		a.showSidebar = !a.showSidebar
		if !a.showSidebar && a.focus == FocusSidebar {
			a.focus = FocusEditor
		}
		return
	case KeyCtrlL:
		a.screen.ForceFullRedraw()
		return
	case KeyCtrlR:
		// In Vim Normal mode, Ctrl-R performs Redo; outside Editor Normal mode it opens History.
		if a.focus == FocusEditor && a.activeTab().Editor.Mode() == ModeNormal && !a.activeTab().Editor.IsSearching() {
			a.activeTab().Editor.HandleKey(ev, a.schema.Tables)
			return
		}
		a.dragMode = dragNone
		a.modal = ModalHistory
		a.modalInput = ""
		a.modalSel = 0
		return
	case KeyCtrlS:
		a.dragMode = dragNone
		a.modal = ModalExport
		a.modalSel = 0
		a.modalInput = "query_result.csv"
		return
	case KeyCtrlT:
		nt := newQueryTab(a.nextID, "")
		a.nextID++
		a.tabs = append(a.tabs, nt)
		a.curTab = len(a.tabs) - 1
		a.focus = FocusEditor
		return
	case KeyCtrlW:
		if ed := a.activeTab().Editor; a.focus == FocusEditor && (ed.Mode() == ModeInsert || ed.InCommand()) {
			a.activeTab().Editor.HandleKey(ev, a.schema.Tables)
			return
		}
		// Close any open prompt or half-typed command in the pane being left
		ed := a.activeTab().Editor
		ed.clearPending()
		ed.cancelPrompt()
		ed.compOpen = false
		a.schema.Filtering = false
		a.activeTab().Grid.Filtering = false
		a.winPending = true
		return
	case KeyAltDigit:
		idx := int(ev.Rune - '1')
		if idx >= 0 && idx < len(a.tabs) {
			a.curTab = idx
		}
		return
	}

	// Dispatch to focused pane
	switch a.focus {
	case FocusSidebar:
		a.handleSidebarKey(ev)
	case FocusEditor:
		a.handleEditorKey(ev)
	case FocusResults:
		a.handleResultsKey(ev)
	}
}

func (a *App) maxEditorHeight() int {
	_, h := a.screen.Size()
	remH := h - 3 // top bar (1) + tab bar (1) + bottom bar (1)
	if remH < 9 {
		return 4
	}
	return remH - 5
}

func (a *App) resizeEditor(delta int) {
	maxH := a.maxEditorHeight()
	cur := minInt(maxInt(a.editorHeight, 4), maxH)
	a.editorHeight = minInt(maxInt(cur+delta, 4), maxH)
}

func (a *App) maxSidebarWidth() int {
	w, _ := a.screen.Size()
	if w < 48 {
		return maxInt(10, w/2)
	}
	return maxInt(18, w-30)
}

func (a *App) resizeSidebar(delta int) {
	if !a.showSidebar {
		return
	}
	maxW := a.maxSidebarWidth()
	cur := minInt(maxInt(a.sidebarW, 18), maxW)
	a.sidebarW = minInt(maxInt(cur+delta, 18), maxW)
}

// handleWindowKey runs the command following a Ctrl-W prefix, as in Vim. As there, the
// Ctrl modifier may still be held for the second key. Unknown keys cancel the prefix.
func (a *App) handleWindowKey(ev Event) {
	cmd := ev.Rune
	switch ev.Key {
	case KeyRune:
	case KeyLeft, KeyCtrlLeft, KeyCtrlH, KeyBackspace:
		cmd = 'h'
	case KeyDown, KeyCtrlDown, KeyCtrlJ:
		cmd = 'j'
	case KeyUp, KeyCtrlUp, KeyCtrlK:
		cmd = 'k'
	case KeyRight, KeyCtrlRight, KeyCtrlL:
		cmd = 'l'
	case KeyCtrlW:
		cmd = 'w'
	case KeyCtrlP:
		cmd = 'p'
	default:
		return
	}

	switch cmd {
	case 'h':
		if a.showSidebar {
			a.focus = FocusSidebar
		}
	case 'j':
		if a.focus == FocusEditor {
			a.focus = FocusResults
		}
	case 'k':
		if a.focus == FocusResults {
			a.focus = FocusEditor
		}
	case 'l':
		if a.focus == FocusSidebar {
			a.focus = a.lastRight
		}
	case 'w':
		a.cycleFocus()
	case 'W':
		switch {
		case a.focus == FocusResults:
			a.focus = FocusEditor
		case a.focus == FocusEditor && a.showSidebar:
			a.focus = FocusSidebar
		default:
			a.focus = FocusResults
		}
	case 'p':
		if a.prevFocus != FocusSidebar || a.showSidebar {
			a.focus = a.prevFocus
		}
	case 'c', 'q':
		a.closeTab()
	}
}

// closeTab closes the current query tab unless it is the only one.
func (a *App) closeTab() {
	if len(a.tabs) <= 1 {
		return
	}
	a.tabs = append(a.tabs[:a.curTab], a.tabs[a.curTab+1:]...)
	if a.curTab >= len(a.tabs) {
		a.curTab = len(a.tabs) - 1
	}
}

func (a *App) cycleFocus() {
	switch a.focus {
	case FocusSidebar:
		a.focus = FocusEditor
	case FocusEditor:
		a.activeTab().Editor.compOpen = false
		a.focus = FocusResults
	case FocusResults:
		if a.showSidebar {
			a.focus = FocusSidebar
		} else {
			a.focus = FocusEditor
		}
	}
}

func (a *App) handleSidebarKey(ev Event) {
	if a.schema.Filtering {
		switch ev.Key {
		case KeyEsc:
			a.schema.Filtering = false
			a.schema.Filter = ""
			a.schema.rebuild()
		case KeyEnter:
			a.schema.Filtering = false
		case KeyBackspace:
			if len(a.schema.Filter) > 0 {
				r := []rune(a.schema.Filter)
				a.schema.Filter = string(r[:len(r)-1])
				a.schema.rebuild()
			}
		case KeyUp:
			a.schema.Move(-1)
		case KeyDown:
			a.schema.Move(1)
		case KeyRune:
			a.schema.Filter += string(ev.Rune)
			a.schema.rebuild()
		}
		return
	}

	switch ev.Key {
	case KeyTab:
		a.cycleFocus()
	case KeyUp:
		a.schema.Move(-1)
	case KeyDown:
		a.schema.Move(1)
	case KeyPgUp:
		a.schema.Move(-12)
	case KeyPgDn:
		a.schema.Move(12)
	case KeyLeft:
		a.schema.ExpandSelected(false)
	case KeyRight:
		a.schema.ExpandSelected(true)
	case KeyEnter:
		if tm, ok := a.schema.SelectedTable(); ok {
			q := fmt.Sprintf("SELECT * FROM %s LIMIT 500;", quoteIdentIfNeeded(tm.Name))
			a.activeTab().Editor.SetText(q)
			a.startQuery(q, false)
			a.focus = FocusResults
		}
	case KeyEsc:
		if a.schema.Filter != "" {
			a.schema.Filter = ""
			a.schema.rebuild()
		}
	case KeyRune:
		switch ev.Rune {
		case 'j':
			a.schema.Move(1)
		case 'k':
			a.schema.Move(-1)
		case ' ':
			a.schema.ToggleExpand()
		case '/':
			a.schema.Filtering = true
		case '[':
			a.resizeSidebar(-3)
		case ']':
			a.resizeSidebar(3)
		case '+', '=':
			a.resizeEditor(2)
		case '-':
			a.resizeEditor(-2)
		case '?':
			a.modal = ModalHelp
			a.modalScroll = 0
		case 'd':
			if tm, ok := a.schema.SelectedTable(); ok {
				q := fmt.Sprintf("DESCRIBE %s;", quoteIdentIfNeeded(tm.Name))
				a.activeTab().Editor.SetText(q)
				a.startQuery(q, false)
			}
		case 'i':
			if tm, ok := a.schema.SelectedTable(); ok {
				q := fmt.Sprintf("SHOW INDEXES FROM %s;", quoteIdentIfNeeded(tm.Name))
				a.activeTab().Editor.SetText(q)
				a.startQuery(q, false)
			}
		case 'c':
			if tm, ok := a.schema.SelectedTable(); ok {
				q := fmt.Sprintf("SHOW CONSTRAINTS FROM %s;", quoteIdentIfNeeded(tm.Name))
				a.activeTab().Editor.SetText(q)
				a.startQuery(q, false)
			}
		case 's':
			if tm, ok := a.schema.SelectedTable(); ok {
				cols := "*"
				if len(tm.Columns) > 0 && len(tm.Columns) <= 8 {
					names := make([]string, len(tm.Columns))
					for i, col := range tm.Columns {
						names[i] = col.Name
					}
					cols = strings.Join(names, ", ")
				}
				q := fmt.Sprintf("SELECT %s\nFROM %s\nLIMIT 100;", cols, quoteIdentIfNeeded(tm.Name))
				a.activeTab().Editor.SetText(q)
				a.focus = FocusEditor
			}
		case 'r':
			_ = a.schema.Load(a.sess)
			a.activeTab().StatusMsg = fmt.Sprintf("Refreshed schema (%d tables)", len(a.schema.Tables))
		}
	}
}

func (a *App) handleEditorKey(ev Event) {
	ed := a.activeTab().Editor
	// Tab in clean Normal mode cycles pane focus (Tab in Insert mode triggers SQL autocomplete)
	if ev.Key == KeyTab && ed.Mode() == ModeNormal && !ed.HasPendingOrModalState() {
		a.cycleFocus()
		return
	}
	ed.HandleKey(ev, a.schema.Tables)
}

func (a *App) handleResultsKey(ev Event) {
	tab := a.activeTab()
	g := tab.Grid

	if g.Filtering {
		switch ev.Key {
		case KeyEsc:
			g.Filtering = false
			g.Filter = ""
			g.rebuildView()
		case KeyEnter:
			g.Filtering = false
		case KeyBackspace:
			if len(g.Filter) > 0 {
				r := []rune(g.Filter)
				g.Filter = string(r[:len(r)-1])
				g.rebuildView()
			}
		case KeyUp:
			g.MoveRow(-1)
		case KeyDown:
			g.MoveRow(1)
		case KeyRune:
			g.Filter += string(ev.Rune)
			g.rebuildView()
		}
		return
	}

	// Scrolling for Explain & JSON subviews
	if tab.SubView == SubViewExplain {
		switch ev.Key {
		case KeyTab:
			a.cycleFocus()
		case KeyUp:
			if tab.ExplainScroll > 0 {
				tab.ExplainScroll--
			}
		case KeyDown:
			tab.ExplainScroll++
		case KeyPgUp:
			tab.ExplainScroll = maxInt(0, tab.ExplainScroll-12)
		case KeyPgDn:
			tab.ExplainScroll += 12
		case KeyRune:
			switch ev.Rune {
			case '1':
				tab.SubView = SubViewData
			case '2':
				tab.SubView = SubViewExplain
			case '3':
				a.switchToJSONView(tab)
			case 'j':
				tab.ExplainScroll++
			case 'k':
				if tab.ExplainScroll > 0 {
					tab.ExplainScroll--
				}
			case '[':
				a.resizeSidebar(-3)
			case ']':
				a.resizeSidebar(3)
			case '+', '=':
				a.resizeEditor(2)
			case '-':
				a.resizeEditor(-2)
			case '?':
				a.modal = ModalHelp
				a.modalScroll = 0
			}
		}
		return
	}

	if tab.SubView == SubViewJSON {
		switch ev.Key {
		case KeyTab:
			a.cycleFocus()
		case KeyUp:
			if tab.JSONScroll > 0 {
				tab.JSONScroll--
			}
		case KeyDown:
			tab.JSONScroll++
		case KeyPgUp:
			tab.JSONScroll = maxInt(0, tab.JSONScroll-15)
		case KeyPgDn:
			tab.JSONScroll += 15
		case KeyHome:
			tab.JSONScroll = 0
		case KeyEnd:
			tab.JSONScroll = maxInt(0, len(tab.JSONLines)-10)
		case KeyRune:
			switch ev.Rune {
			case '1':
				tab.SubView = SubViewData
			case '2':
				tab.SubView = SubViewExplain
			case '3':
				a.switchToJSONView(tab)
			case 'j':
				tab.JSONScroll++
			case 'k':
				if tab.JSONScroll > 0 {
					tab.JSONScroll--
				}
			case '[':
				a.resizeSidebar(-3)
			case ']':
				a.resizeSidebar(3)
			case '+', '=':
				a.resizeEditor(2)
			case '-':
				a.resizeEditor(-2)
			case '?':
				a.modal = ModalHelp
				a.modalScroll = 0
			}
		}
		return
	}

	// Data Grid navigation
	switch ev.Key {
	case KeyTab:
		a.cycleFocus()
	case KeyUp:
		g.MoveRow(-1)
	case KeyDown:
		g.MoveRow(1)
	case KeyLeft:
		g.MoveCol(-1)
	case KeyRight:
		g.MoveCol(1)
	case KeyPgUp:
		g.MoveRow(-maxInt(1, a.resultsRect.h-4))
	case KeyPgDn:
		g.MoveRow(maxInt(1, a.resultsRect.h-4))
	case KeyHome:
		g.selRow = 0
		g.scrollRow = 0
	case KeyEnd:
		if g.RowCount() > 0 {
			g.selRow = g.RowCount() - 1
		}
	case KeyEnter:
		if _, _, ok := g.SelectedRowData(); ok {
			a.modal = ModalRowInspect
			a.modalScroll = 0
		}
	case KeyEsc:
		if g.Filter != "" {
			g.Filter = ""
			g.rebuildView()
		}
	case KeyRune:
		switch ev.Rune {
		case 'j':
			g.MoveRow(1)
		case 'k':
			g.MoveRow(-1)
		case 'h':
			g.MoveCol(-1)
		case 'l':
			g.MoveCol(1)
		case 'g':
			g.selRow = 0
			g.scrollRow = 0
		case 'G':
			if g.RowCount() > 0 {
				g.selRow = g.RowCount() - 1
			}
		case 'o':
			g.ToggleSort(g.selCol)
		case '/':
			g.Filtering = true
		case 'v':
			if _, _, ok := g.SelectedRowData(); ok {
				a.modal = ModalRowInspect
				a.modalScroll = 0
			}
		case '1':
			tab.SubView = SubViewData
		case '2':
			tab.SubView = SubViewExplain
		case '3':
			a.switchToJSONView(tab)
		case '[':
			a.resizeSidebar(-3)
		case ']':
			a.resizeSidebar(3)
		case '+', '=':
			a.resizeEditor(2)
		case '-':
			a.resizeEditor(-2)
		case '?':
			a.modal = ModalHelp
			a.modalScroll = 0
		}
	}
}

func (a *App) switchToJSONView(tab *QueryTab) {
	tab.SubView = SubViewJSON
	if tab.JSONDirty && tab.Grid.Res != nil && len(tab.Grid.Res.Columns) > 0 {
		// Cap preview at 2000 rows so UI stays instant even for 100k-row queries
		res := tab.Grid.Res
		preview := res
		truncated := false
		if len(res.Rows) > 2000 {
			preview = &sandb.Result{Columns: res.Columns, Rows: res.Rows[:2000]}
			truncated = true
		}
		if b, err := preview.ToJSONIndent(); err == nil {
			lines := strings.Split(strings.TrimRight(string(b), "\n"), "\n")
			if truncated {
				lines = append(lines, fmt.Sprintf("// ... showing first 2000 of %d rows (use Ctrl-S to export full JSON)", len(res.Rows)))
			}
			tab.JSONLines = lines
		}
		tab.JSONDirty = false
		tab.JSONScroll = 0
		tab.JSONHScroll = 0
	}
}

// scrollTextH returns the new horizontal offset for a text view of width viewW,
// stopping where the end of the longest line becomes visible.
func scrollTextH(lines []string, cur, delta, viewW int) int {
	longest := 0
	for _, ln := range lines {
		longest = maxInt(longest, utf8.RuneCountInString(ln))
	}
	return minInt(maxInt(0, cur+delta), maxInt(0, longest-viewW))
}

// dropRunes returns s without its first n runes.
func dropRunes(s string, n int) string {
	for i := range s {
		if n <= 0 {
			return s[i:]
		}
		n--
	}
	return ""
}

func (a *App) handleMouse(ev Event) {
	if a.modal != ModalNone {
		if ev.MouseBtn == MouseWheelUp || ev.MouseBtn == MouseWheelDown {
			step := -3
			if ev.MouseBtn == MouseWheelDown {
				step = 3
			}
			switch a.modal {
			case ModalHistory:
				fh := a.filteredHistory()
				if len(fh) > 0 {
					a.modalSel = minInt(maxInt(0, a.modalSel+step), len(fh)-1)
				}
			case ModalTimezone:
				zones := a.filteredZones()
				if len(zones) > 0 {
					a.modalSel = minInt(maxInt(0, a.modalSel+step), len(zones)-1)
				}
			default:
				a.modalScroll = maxInt(0, a.modalScroll+step)
			}
		}
		return
	}

	mx, my := ev.MouseX, ev.MouseY

	// Mouse wheel scrolling over any pane
	if ev.MouseBtn == MouseWheelUp || ev.MouseBtn == MouseWheelDown {
		delta := -3
		if ev.MouseBtn == MouseWheelDown {
			delta = 3
		}
		if a.showSidebar && a.sidebarRect.contains(mx, my) {
			a.schema.Scroll(delta)
		} else if a.editorRect.contains(mx, my) {
			a.activeTab().Editor.Scroll(delta)
		} else if a.resultsRect.contains(mx, my) {
			tab := a.activeTab()
			switch tab.SubView {
			case SubViewData:
				tab.Grid.ScrollRows(delta)
			case SubViewExplain:
				tab.ExplainScroll = maxInt(0, tab.ExplainScroll+delta)
			case SubViewJSON:
				tab.JSONScroll = maxInt(0, tab.JSONScroll+delta)
			}
		}
		return
	}

	// Horizontal wheel (or Shift+wheel) over the Results pane
	if ev.MouseBtn == MouseWheelLeft || ev.MouseBtn == MouseWheelRight {
		if !a.resultsRect.contains(mx, my) {
			return
		}
		dir := -1
		if ev.MouseBtn == MouseWheelRight {
			dir = 1
		}
		tab := a.activeTab()
		viewW := a.resultsRect.w - 4
		switch tab.SubView {
		case SubViewData:
			tab.Grid.ScrollCols(dir)
		case SubViewExplain:
			tab.ExplainHScroll = scrollTextH(tab.ExplainLines, tab.ExplainHScroll, dir*6, viewW)
		case SubViewJSON:
			tab.JSONHScroll = scrollTextH(tab.JSONLines, tab.JSONHScroll, dir*6, viewW)
		}
		return
	}

	if ev.MouseAction == MouseRelease {
		a.dragMode = dragNone
		return
	}

	if ev.MouseAction == MouseDrag {
		switch a.dragMode {
		case dragEditorResults:
			maxH := a.maxEditorHeight()
			newH := (my - a.dragOffset) - a.editorRect.y + 1
			a.editorHeight = minInt(maxInt(newH, 4), maxH)
		case dragSidebar:
			maxW := a.maxSidebarWidth()
			newW := (mx - a.dragOffset) + 1
			a.sidebarW = minInt(maxInt(newW, 18), maxW)
		}
		return
	}

	if ev.MouseBtn != MouseLeft || ev.MouseAction != MousePress {
		return
	}

	// Start dragging Sidebar vertical border
	if a.showSidebar && a.sidebarRect.w > 0 && my >= a.sidebarRect.y && my < a.sidebarRect.y+a.sidebarRect.h {
		rightEdge := a.sidebarRect.x + a.sidebarRect.w - 1
		if mx == rightEdge || (mx == rightEdge+1 && my > a.tabBarRect.y) {
			a.dragMode = dragSidebar
			a.dragOffset = mx - rightEdge
			return
		}
	}

	// Start dragging horizontal divider between SQL Editor and Results pane
	if a.editorRect.w > 0 && a.editorRect.h > 0 && mx >= a.editorRect.x && mx < a.editorRect.x+a.editorRect.w {
		if my == a.editorRect.y+a.editorRect.h-1 {
			a.dragMode = dragEditorResults
			a.dragOffset = 0
			return
		}
		if a.resultsRect.h > 0 && my == a.resultsRect.y {
			// Don't hijack clicks on the 1:Data / 2:Explain / 3:JSON sub-tab pills
			hitSubTab := false
			for _, sp := range a.subTabHitSpans {
				if mx >= sp.startX && mx <= sp.endX {
					hitSubTab = true
					break
				}
			}
			if !hitSubTab {
				a.dragMode = dragEditorResults
				a.dragOffset = 1
				return
			}
		}
	}

	now := time.Now()
	isDouble := now.Sub(a.lastClickTime) < 400*time.Millisecond && a.lastClickX == mx && a.lastClickY == my
	a.lastClickTime = now
	a.lastClickX = mx
	a.lastClickY = my

	// Click on Timezone badge in top bar
	if a.tzBadgeRect.contains(mx, my) {
		if !a.running {
			a.dragMode = dragNone
			a.modal = ModalTimezone
			a.modalInput = ""
			a.modalSel = 0
		}
		return
	}

	// Click on Query Tab bar
	if a.tabBarRect.contains(mx, my) {
		for _, span := range a.tabHitSpans {
			if mx >= span.startX && mx <= span.endX {
				if span.idx == -1 {
					nt := newQueryTab(a.nextID, "")
					a.nextID++
					a.tabs = append(a.tabs, nt)
					a.curTab = len(a.tabs) - 1
					a.focus = FocusEditor
				} else if span.idx >= 0 && span.idx < len(a.tabs) {
					a.curTab = span.idx
				}
				return
			}
		}
		return
	}

	// Click inside Sidebar
	if a.showSidebar && a.sidebarRect.contains(mx, my) {
		a.focus = FocusSidebar
		inX := mx > a.sidebarRect.x && mx < a.sidebarRect.x+a.sidebarRect.w-1
		inY := my > a.sidebarRect.y && my < a.sidebarRect.y+a.sidebarRect.h-1
		if inX && inY {
			relY := my - (a.sidebarRect.y + 1)
			hasFilter := a.schema.Filtering || a.schema.Filter != ""
			if tblName, isTbl, ok := a.schema.Click(relY, hasFilter); ok {
				if isDouble && isTbl && !a.running {
					q := fmt.Sprintf("SELECT * FROM %s LIMIT 500;", quoteIdentIfNeeded(tblName))
					a.activeTab().Editor.SetText(q)
					a.startQuery(q, false)
					a.focus = FocusResults
				} else if isTbl && mx <= a.sidebarRect.x+4 {
					a.schema.ToggleExpand()
				}
			}
		}
		return
	}

	// Click inside SQL Editor
	if a.editorRect.contains(mx, my) {
		a.focus = FocusEditor
		inX := mx > a.editorRect.x && mx < a.editorRect.x+a.editorRect.w-1
		inY := my > a.editorRect.y && my < a.editorRect.y+a.editorRect.h-1
		if inX && inY {
			ed := a.activeTab().Editor
			_, gutterW := ed.gutterMetrics(a.editorRect.w - 2)
			ed.Click(mx-(a.editorRect.x+1), my-(a.editorRect.y+1), gutterW)
		}
		return
	}

	// Click on Results sub-tab header bar
	if a.resSubRect.contains(mx, my) {
		a.focus = FocusResults
		tab := a.activeTab()
		for _, sp := range a.subTabHitSpans {
			if mx >= sp.startX && mx <= sp.endX {
				switch sp.sv {
				case SubViewData:
					tab.SubView = SubViewData
				case SubViewExplain:
					tab.SubView = SubViewExplain
				case SubViewJSON:
					a.switchToJSONView(tab)
				}
				return
			}
		}
		return
	}

	// Click inside Results Grid
	if a.resultsRect.contains(mx, my) {
		a.focus = FocusResults
		inX := mx > a.resultsRect.x && mx < a.resultsRect.x+a.resultsRect.w-1
		inY := my > a.resultsRect.y && my < a.resultsRect.y+a.resultsRect.h-1
		tab := a.activeTab()
		if inX && inY && tab.SubView == SubViewData {
			isHdr, rIdx, cIdx := tab.Grid.HitTest(mx, my-(a.resultsRect.y+1))
			if isHdr && cIdx >= 0 {
				tab.Grid.ToggleSort(cIdx)
			} else if rIdx >= 0 {
				tab.Grid.selRow = rIdx
				if cIdx >= 0 {
					tab.Grid.selCol = cIdx
				}
				if isDouble {
					a.dragMode = dragNone
					a.modal = ModalRowInspect
					a.modalScroll = 0
				}
			}
		}
	}
}

// Render paints the entire TUI into the Screen back-buffer.
func (a *App) Render() {
	sc := a.screen
	th := a.theme
	w, h := sc.Size()

	sc.Clear(th.Base)
	sc.HideCursor()

	if w < 24 || h < 10 {
		sc.DrawText(1, 1, w-2, "Terminal too small (need >= 24x10)", th.ErrorText)
		return
	}

	// 1. Top Telemetry & Status Bar (row 0)
	a.topBarRect = rect{0, 0, w, 1}
	a.renderTopBar(sc, w)

	// 2. Compute main workspace geometry (rows 1 .. h-2)
	bodyY := 1
	bodyH := h - 2
	sideW := 0
	if a.showSidebar {
		minSide := 18
		if w < 48 {
			minSide = maxInt(10, w/3)
		}
		sideW = minInt(maxInt(a.sidebarW, minSide), a.maxSidebarWidth())
	}
	rightX := sideW
	rightW := w - sideW

	// Sidebar
	if a.showSidebar {
		a.sidebarRect = rect{0, bodyY, sideW, bodyH}
		bSt, tSt := th.Border, th.Title
		if a.focus == FocusSidebar || a.dragMode == dragSidebar {
			bSt, tSt = th.BorderActive, th.TitleActive
		}
		sc.DrawBox(0, bodyY, sideW, bodyH, "Schema", fmt.Sprintf("%d tbls", len(a.schema.Tables)), bSt, tSt)
		a.schema.Render(sc, th, 1, bodyY+1, sideW-2, bodyH-2, a.focus == FocusSidebar)
	} else {
		a.sidebarRect = rect{}
	}

	// Right side: Query Tab Bar (1 row) + Editor Box + Results Box
	a.tabBarRect = rect{rightX, bodyY, rightW, 1}
	a.renderTabBar(sc, rightX, bodyY, rightW)

	remY := bodyY + 1
	remH := bodyH - 1
	edH := minInt(maxInt(a.editorHeight, 4), maxInt(4, remH-5))
	resH := remH - edH

	// SQL Editor Pane
	ed := a.activeTab().Editor
	a.editorRect = rect{rightX, remY, rightW, edH}
	edBorder, edTitle := th.Border, th.Title
	if a.focus == FocusEditor || a.dragMode == dragEditorResults {
		edBorder, edTitle = th.BorderActive, th.TitleActive
	}
	var edRightHint string
	switch {
	case a.running:
		edRightHint = fmt.Sprintf("%c Running %.1fs (Esc cancel)", spinnerFrames[a.runSpinner], time.Since(a.runStart).Seconds())
	case ed.InCommand():
		edRightHint = "[range]s/old/new/[gci] | Enter Run | Esc Cancel"
	case ed.Mode() == ModeInsert:
		edRightHint = "F8 Run | Tab Complete | Esc Normal"
	case ed.Mode() == ModeVisual || ed.Mode() == ModeVisualLine:
		edRightHint = "d/c/y/u/U Selection | Esc Normal"
	default:
		edRightHint = "F8 Run | i Insert | Alt+↑↓/Drag Resize"
	}
	sc.DrawBox(rightX, remY, rightW, edH, "SQL Editor", "", edBorder, edTitle)
	// Vim mode badge right beside the Editor title
	leftEnd := rightX + 14
	modeTag := " " + ed.ModeLabel() + " "
	modeW := utf8.RuneCountInString(modeTag)
	if rightW > 17+modeW {
		modeStyle := th.TopBarBadge
		switch ed.Mode() {
		case ModeInsert:
			modeStyle = NewStyle(234, 114, AttrBold)
		case ModeVisual, ModeVisualLine:
			modeStyle = th.TopBarTZ
		}
		if a.focus != FocusEditor {
			modeStyle = th.TabInactive
		}
		sc.DrawText(rightX+15, remY, modeW, modeTag, modeStyle)
		leftEnd = rightX + 15 + modeW
	}
	// Draw right-aligned Editor hint ONLY in remaining space after the mode badge (zero overlap!)
	if edRightHint != "" {
		rh := " " + edRightHint + " "
		rhLen := utf8.RuneCountInString(rh)
		availRight := (rightX + rightW - 2) - (leftEnd + 2)
		if availRight > 0 && rhLen <= availRight {
			sc.DrawText(rightX+rightW-2-rhLen, remY, rhLen, rh, edBorder)
		}
	}
	// Bottom border: active in-buffer search prompt or pending Vim operator/count, plus drag grip
	if ed.IsSearching() {
		prompt := " " + ed.SearchPrompt() + "_ "
		sc.DrawTextEllipsis(rightX+2, remY+edH-1, maxInt(1, rightW/2-3), prompt, th.MatchHi)
	} else if pend := ed.PendingDisplay(); pend != "" {
		tag := " " + pend + " "
		sc.DrawTextEllipsis(rightX+2, remY+edH-1, maxInt(1, rightW/2-3), tag, th.TopBarTZ)
	}
	promptOpen := a.renderEditorPrompt(sc, ed, rightX+2, remY+edH-1, rightW-4)
	if rightW >= 18 && !promptOpen {
		grip := " ═ ↕ ═ "
		gripW := utf8.RuneCountInString(grip)
		gx := rightX + (rightW-gripW)/2
		gripStyle := edBorder
		if a.dragMode == dragEditorResults {
			gripStyle = th.TitleActive
		}
		sc.DrawText(gx, remY+edH-1, gripW, grip, gripStyle)
	}
	ed.Render(sc, th, rightX+1, remY+1, rightW-2, edH-2, a.focus == FocusEditor && a.modal == ModalNone)
	if ed.InCommand() && a.focus == FocusEditor && a.modal == ModalNone {
		_, cur := commandView(ed, rightW-4)
		sc.SetCursorShape(CursorBar)
		sc.ShowCursor(rightX+2+cur, remY+edH-1)
	}

	// Results Pane
	resY := remY + edH
	a.resultsRect = rect{rightX, resY, rightW, resH}
	a.resSubRect = rect{rightX, resY, rightW, 1}
	a.renderResultsPane(sc, rightX, resY, rightW, resH)

	// 3. Bottom Context Keybind Bar (row h-1)
	a.renderBottomBar(sc, w, h-1)

	// 4. Active Modal Overlay (on top of everything)
	if a.modal != ModalNone {
		a.renderModal(sc)
	}
}

// commandView returns the part of the ":" line that fits in w cells and the cursor's column in it.
func commandView(ed *SQLEditor, w int) (string, int) {
	line := append([]rune{':'}, ed.cmdInput...)
	cur := ed.cmdPos + 1
	from := maxInt(0, cur-maxInt(1, w)+1)
	return string(line[from:minInt(len(line), from+maxInt(1, w))]), cur - from
}

// renderEditorPrompt draws the ":" line, a :s confirmation or a command result over the
// editor's bottom border and reports whether there was one.
func (a *App) renderEditorPrompt(sc *Screen, ed *SQLEditor, x, y, w int) bool {
	th := a.theme
	w = maxInt(1, w)
	switch {
	case ed.InCommand():
		text, _ := commandView(ed, w)
		sc.FillRect(x, y, w, 1, ' ', th.Base)
		sc.DrawText(x, y, w, text, th.Base)
	case ed.confirm != nil:
		sc.DrawTextEllipsis(x, y, w, " "+ed.ConfirmPrompt()+" ", th.MatchHi)
	case ed.msg != "":
		st := th.SuccessText
		if ed.msgErr {
			st = th.ErrorText
		}
		sc.DrawTextEllipsis(x, y, w, " "+ed.msg+" ", st)
	default:
		return false
	}
	return true
}

func (a *App) renderTopBar(sc *Screen, w int) {
	th := a.theme
	sc.FillRect(0, 0, w, 1, ' ', th.TopBar)

	x := 0
	x += sc.DrawText(x, 0, 12, " sandb TUI ", th.TopBarBadge)
	x += sc.DrawText(x, 0, 1, " ", th.TopBar)

	dbRunes := []rune(a.dbPath)
	dbLabel := a.dbPath
	if len(dbRunes) > 28 {
		dbLabel = "…" + string(dbRunes[len(dbRunes)-27:])
	}
	x += sc.DrawText(x, 0, 32, dbLabel, th.TopBar)

	// Right-aligned live DB stats, TZ badge, and TX badge
	stats := a.db.Stats()
	totalReads := stats.CacheHits + stats.CacheMisses
	hitPct := 100.0
	if totalReads > 0 {
		hitPct = (float64(stats.CacheHits) / float64(totalReads)) * 100.0
	}
	rx := w - 1

	tzTag := fmt.Sprintf(" TZ:%s ", a.timezone)
	tzLen := utf8.RuneCountInString(tzTag)
	if rx-tzLen > x+2 {
		rx -= tzLen
		sc.DrawText(rx, 0, tzLen, tzTag, th.TopBarTZ)
		a.tzBadgeRect = rect{rx, 0, tzLen, 1}
		rx--
	} else {
		a.tzBadgeRect = rect{}
	}

	if a.inTx {
		txTag := " TX ACTIVE "
		if a.txReadOnly {
			txTag = " TX READ ONLY "
		}
		txLen := len(txTag)
		if rx-txLen > x+2 {
			rx -= txLen
			sc.DrawText(rx, 0, txLen, txTag, th.TopBarTx)
			rx--
		}
	}

	metaStr := fmt.Sprintf("BP:%.0f%% (%dp) | WAL:%dKB ", hitPct, stats.TotalPages, stats.WALSizeBytes/1024)
	metaLen := utf8.RuneCountInString(metaStr)
	if rx-metaLen > x+2 {
		rx -= metaLen
		sc.DrawText(rx, 0, metaLen, metaStr, th.TopBar)
	}
}

func (a *App) renderTabBar(sc *Screen, x, y, w int) {
	th := a.theme
	sc.FillRect(x, y, w, 1, ' ', th.TabInactive)
	a.tabHitSpans = a.tabHitSpans[:0]

	cx := x + 1
	for i, t := range a.tabs {
		label := fmt.Sprintf(" %d:%s ", i+1, t.Title)
		l := utf8.RuneCountInString(label)
		if cx+l >= x+w-5 {
			break
		}
		st := th.TabInactive
		if i == a.curTab {
			st = th.TabActive
		}
		sc.DrawText(cx, y, l, label, st)
		a.tabHitSpans = append(a.tabHitSpans, tabHitSpan{idx: i, startX: cx, endX: cx + l - 1})
		cx += l + 1
	}
	if cx+4 < x+w {
		sc.DrawText(cx, y, 5, " + ", th.KeyCap)
		a.tabHitSpans = append(a.tabHitSpans, tabHitSpan{idx: -1, startX: cx, endX: cx + 2})
	}
}

func (a *App) renderResultsPane(sc *Screen, x, y, w, h int) {
	th := a.theme
	tab := a.activeTab()

	resBorder, resTitle := th.Border, th.Title
	if a.focus == FocusResults {
		resBorder, resTitle = th.BorderActive, th.TitleActive
	}

	rightStatus := tab.StatusMsg
	if tab.ErrMsg != "" {
		rightStatus = "ERROR"
	} else if a.running {
		rightStatus = fmt.Sprintf("%c Running...", spinnerFrames[a.runSpinner])
	}
	sc.DrawBox(x, y, w, h, "", "", resBorder, resTitle)

	// Sub-tab pills embedded in the top border of Results pane (tracked dynamically for exact click hit-testing)
	a.subTabHitSpans = a.subTabHitSpans[:0]
	subTabs := []struct {
		sv    SubView
		label string
	}{
		{SubViewData, " 1:Data "},
		{SubViewExplain, " 2:Explain "},
		{SubViewJSON, " 3:JSON "},
	}
	cx := x + 2
	for _, stItem := range subTabs {
		st := th.TabInactive
		if tab.SubView == stItem.sv {
			st = th.TabActive
		}
		l := utf8.RuneCountInString(stItem.label)
		if cx+l < x+w-2 {
			sc.DrawText(cx, y, l, stItem.label, st)
			a.subTabHitSpans = append(a.subTabHitSpans, subTabHitSpan{sv: stItem.sv, startX: cx, endX: cx + l - 1})
			cx += l + 1
		}
	}
	// Draw right-aligned status strictly to the right of the sub-tab pills (no overlap!)
	if rightStatus != "" {
		availRight := (x + w - 2) - (cx + 1)
		if availRight > 3 {
			rh := " " + rightStatus + " "
			rhLen := utf8.RuneCountInString(rh)
			if rhLen <= availRight {
				sc.DrawText(x+w-2-rhLen, y, rhLen, rh, resBorder)
			} else {
				sc.DrawTextEllipsis(cx+1, y, availRight, rh, resBorder)
			}
		}
	}

	inX, inY, inW, inH := x+1, y+1, w-2, h-2
	if inW <= 0 || inH <= 0 {
		return
	}

	if tab.ErrMsg != "" {
		sc.FillRect(inX, inY, inW, inH, ' ', th.Base)
		lines := wrapRunes("SQL Error: "+tab.ErrMsg, inW-2)
		for i, ln := range lines {
			if i >= inH {
				break
			}
			sc.DrawText(inX+1, inY+i, inW-2, ln, th.ErrorText)
		}
		return
	}

	switch tab.SubView {
	case SubViewData:
		if tab.Grid.Res == nil || len(tab.Grid.Res.Columns) == 0 {
			sc.FillRect(inX, inY, inW, inH, ' ', th.Base)
			msg := tab.StatusMsg
			if msg == "" {
				msg = "Press F8 or Ctrl-E to run SQL, or select a table in the Schema sidebar."
			}
			sc.DrawTextEllipsis(inX+1, inY, inW-2, msg, th.SuccessText)
			return
		}
		tab.Grid.Render(sc, th, inX, inY, inW, inH, a.focus == FocusResults && a.modal == ModalNone)

	case SubViewExplain:
		sc.FillRect(inX, inY, inW, inH, ' ', th.Base)
		if len(tab.ExplainLines) == 0 {
			sc.DrawTextEllipsis(inX+1, inY, inW-2, "Press F6 for EXPLAIN or F7 for EXPLAIN ANALYZE.", th.BadgeDim)
			return
		}
		maxS := maxInt(0, len(tab.ExplainLines)-inH)
		if tab.ExplainScroll > maxS {
			tab.ExplainScroll = maxS
		}
		for i := 0; i < inH && tab.ExplainScroll+i < len(tab.ExplainLines); i++ {
			sc.DrawTextEllipsis(inX+1, inY+i, inW-2, dropRunes(tab.ExplainLines[tab.ExplainScroll+i], tab.ExplainHScroll), th.SynFunc)
		}

	case SubViewJSON:
		sc.FillRect(inX, inY, inW, inH, ' ', th.Base)
		if len(tab.JSONLines) == 0 {
			sc.DrawTextEllipsis(inX+1, inY, inW-2, "(no JSON rows)", th.BadgeDim)
			return
		}
		maxS := maxInt(0, len(tab.JSONLines)-inH)
		if tab.JSONScroll > maxS {
			tab.JSONScroll = maxS
		}
		for i := 0; i < inH && tab.JSONScroll+i < len(tab.JSONLines); i++ {
			sc.DrawTextEllipsis(inX+1, inY+i, inW-2, dropRunes(tab.JSONLines[tab.JSONScroll+i], tab.JSONHScroll), th.SynString)
		}
	}
}

func (a *App) renderBottomBar(sc *Screen, w, y int) {
	th := a.theme
	sc.FillRect(0, y, w, 1, ' ', th.BottomBar)

	type hint struct{ k, d string }
	var hints []hint
	switch a.focus {
	case FocusSidebar:
		hints = []hint{
			{"Enter", "Preview"}, {"Space", "Expand"}, {"d", "Describe"},
			{"i", "Indexes"}, {"c", "Constraints"}, {"s", "Template"},
			{"/", "Filter"}, {"^W hjkl", "Pane"}, {"F1", "Help"}, {"Ctrl-Q", "Quit"},
		}
	case FocusEditor:
		switch a.activeTab().Editor.Mode() {
		case ModeInsert:
			hints = []hint{
				{"Esc", "Normal"}, {"F8", "Run"}, {"Tab/Ctrl-N", "Complete"},
				{"Ctrl-W", "DelWord"}, {"Ctrl-U", "DelLine"}, {"Alt+↑↓", "Resize"},
				{"F2", "Focus"}, {"F1", "Help"}, {"Ctrl-Q", "Quit"},
			}
		case ModeVisual, ModeVisualLine:
			hints = []hint{
				{"Esc", "Normal"}, {"d/c", "Del/Chg"}, {"y/p", "Yank/Put"},
				{"u/U/~", "Case"}, {">/<", "Indent"}, {"o", "Swap"},
				{"F8", "Run"}, {"F1", "Help"},
			}
		default:
			hints = []hint{
				{"F8", "Run"}, {"i/a/o", "Insert"}, {"v/V", "Visual"},
				{"d/c/y/p", "Edit"}, {"u/Ctrl-R", "Undo/Redo"}, {"/", "Search"}, {":s", "Replace"},
				{"Alt+↑↓", "Resize"}, {"F3", "History"}, {"^W hjkl", "Pane"}, {"F1", "Help"}, {"Ctrl-Q", "Quit"},
			}
		}
	case FocusResults:
		hints = []hint{
			{"F8", "Run"}, {"Enter", "Inspect"}, {"o", "Sort"}, {"/", "Filter"},
			{"1/2/3", "Data/Plan/JSON"}, {"Alt+↑↓/+/-", "Resize"}, {"Ctrl-S", "Export"},
			{"^W hjkl", "Pane"}, {"F1", "Help"}, {"Ctrl-Q", "Quit"},
		}
	}

	if a.winPending {
		hints = []hint{
			{"Ctrl-W", "Window"}, {"h/j/k/l", "Go to pane"}, {"w/W", "Next/Prev"},
			{"p", "Last pane"}, {"c", "Close tab"}, {"Esc", "Cancel"},
		}
	}

	cx := 1
	for _, h := range hints {
		kLen := utf8.RuneCountInString(h.k)
		dLen := utf8.RuneCountInString(h.d)
		need := kLen + dLen + 3
		if cx+need >= w {
			break
		}
		cx += sc.DrawText(cx, y, kLen, h.k, th.KeyCap)
		cx += sc.DrawText(cx, y, 1, ":", th.BottomBar)
		cx += sc.DrawText(cx, y, dLen, h.d, th.KeyDesc)
		cx += sc.DrawText(cx, y, 2, "  ", th.BottomBar)
	}
}

// --- Persistent Query History (~/.sandb_history, shared with CLI REPL) ---

func (a *App) loadHistory() {
	if a.histPath == "" {
		return
	}
	data, err := os.ReadFile(a.histPath)
	if err != nil {
		return
	}
	for _, ln := range strings.Split(string(data), "\n") {
		ln = strings.TrimSpace(ln)
		if ln != "" {
			a.history = append(a.history, ln)
		}
	}
	if len(a.history) > 1000 {
		a.history = a.history[len(a.history)-1000:]
	}
}

func (a *App) appendHistory(q string) {
	oneLine := strings.Join(strings.Fields(q), " ")
	if oneLine == "" {
		return
	}
	if len(a.history) > 0 && a.history[len(a.history)-1] == oneLine {
		return
	}
	a.history = append(a.history, oneLine)
	if len(a.history) > 1000 {
		a.history = a.history[len(a.history)-1000:]
	}
	if a.histPath != "" {
		if f, err := os.OpenFile(a.histPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600); err == nil {
			_, _ = f.WriteString(oneLine + "\n")
			_ = f.Close()
		}
	}
}

func formatDur(d time.Duration) string {
	if d < time.Millisecond {
		return fmt.Sprintf("%dµs", d.Microseconds())
	}
	if d < time.Second {
		return fmt.Sprintf("%.1fms", float64(d.Microseconds())/1000.0)
	}
	return fmt.Sprintf("%.2fs", d.Seconds())
}
