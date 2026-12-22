package tui

import (
	"math/rand"
	"strings"
	"testing"
)

// exEditor returns an editor holding text with the cursor on the first character.
func exEditor(text string) *SQLEditor {
	ed := NewSQLEditor(text)
	ed.row, ed.col = 0, 0
	return ed
}

func TestSubstitute(t *testing.T) {
	const abc = "foo foo\nbar foo\nfoo"
	cases := []struct{ name, text, keys, want, msg string }{
		{"first on line", abc, ":s/foo/X/\n", "X foo\nbar foo\nfoo", "1 substitution on 1 line"},
		{"global", abc, ":s/foo/X/g\n", "X X\nbar foo\nfoo", "2 substitutions on 1 line"},
		{"whole file", abc, ":%s/foo/X/g\n", "X X\nbar X\nX", "4 substitutions on 3 lines"},
		{"no final slash", abc, ":%s/foo/X\n", "X foo\nbar X\nX", "3 substitutions on 3 lines"},
		{"full name", abc, ":%substitute/foo/X/\n", "X foo\nbar X\nX", ""},
		{"delete", abc, ":%s/foo//g\n", " \nbar \n", ""},
		{"line range", abc, ":2,3s/foo/X/\n", "foo foo\nbar X\nX", ""},
		{"reversed range", abc, ":3,2s/foo/X/\n", "foo foo\nbar X\nX", ""},
		{"dot dollar", abc, "j:.,$s/foo/X/\n", "foo foo\nbar X\nX", ""},
		{"offsets", abc, ":.+1,$-1s/foo/X/\n", "foo foo\nbar X\nfoo", ""},
		{"normal count", abc, "2:s/foo/X/\n", "X foo\nbar X\nfoo", ""},
		{"trailing count", abc, ":s/foo/X/ 2\n", "X foo\nbar X\nfoo", ""},
		{"visual lines", abc, "Vj:s/foo/X/\n", "X foo\nbar X\nfoo", ""},
		{"bad range", abc, ":2,9s/foo/X/\n", abc, "Invalid range"},
		{"go to line", abc, ":3\nx", "foo foo\nbar foo\noo", ""},
		{"count only", abc, ":%s/foo//gn\n", abc, "4 matches on 3 lines"},
		{"not found", abc, ":%s/zip/X/\n", abc, "Pattern not found"},
		{"quiet", abc, ":%s/zip/X/e\n", abc, ""},
		{"bad flag", abc, ":s/foo/X/z\n", abc, "Trailing characters: z"},
		{"unknown command", abc, ":frob\n", abc, "Not an editor command: frob"},
		{"cancel", abc, ":s/foo/X/\x1b", abc, ""},

		{"case sensitive", "Id id", ":s/id/X/\n", "Id X", ""},
		{"i flag", "Id id", ":s/id/X/gi\n", "X X", ""},
		{`\c`, "Id id", ":s/\\cid/X/g\n", "X X", ""},

		{"other separator", "a/b", ":s#/#-#\n", "a-b", ""},
		{"escaped separator", "a/b", ":s/\\//\\/\\//\n", "a//b", ""},
		{"separator in class", "a/b", ":s/[/]/-/\n", "a-b", ""},

		{"literal parens", "COUNT(id) + 1", ":s/(id) +/(*) -/\n", "COUNT(*) - 1", ""},
		{"groups", "a.id = b.id", ":s/\\(\\w\\+\\)\\.id = \\(\\w\\+\\)/\\2.x = \\1/\n", "b.x = a.id", ""},
		{"very magic", "a.id = b.id", ":s/\\v(\\w+)\\.id \\= (\\w+)/\\2.x = \\1/\n", "b.x = a.id", ""},
		{"very nomagic", "a.*b", ":s/\\V.*/-/\n", "a-b", ""},
		{"word edges", "id idx id", ":s/\\<id\\>/X/g\n", "X idx X", ""},
		{"word start", "ab cd", ":s/\\</</g\n", "<ab <cd", ""},
		{"word end", "ab cd", ":s/\\>/>/g\n", "ab> cd>", ""},
		{"one-letter words", "a b", ":s/\\>\\S\\=/;/g\n", "a; b;", ""},
		{"word edge keeps group numbers", "x ab", ":s/\\<\\(a\\)\\(b\\)\\>/\\2\\1/\n", "x ba", ""},
		{"nomagic dollar", "a$ b", ":s/\\V$\\|b\\$/-/g\n", "a- -", ""},
		{"empty after full match", "abé", ":s/b\\=/-/g\n", "-a-é", ""},
		{"alternation", "a b c", ":s/a\\|c/X/g\n", "X b X", ""},
		{"braces", "aaaa", ":s/a\\{3}/X/\n", "Xa", ""},
		{"non-greedy", "'a' 'b'", ":s/'.\\{-}'/X/\n", "X 'b'", ""},
		{"literal caret and dollar", "a^b$c", ":s/a^b$c/X/\n", "X", ""},
		{"leading star", "a*b", ":s/*/-/\n", "a-b", ""},
		{"negated class stays on line", "ab\ncd", ":%s/[^a]*/X/\n", "Xab\nX", ""},
		{"bad regex", "aa", ":s/\\(a/X/\n", "aa", "Invalid pattern: missing closing )"},
		{"backreference", "aa", ":s/\\(a\\)\\1/X/\n", "aa", `Not supported in patterns: \1`},

		{"whole match", "foo", ":s/o/[&\\0\\&]/g\n", "f[oo&][oo&]", ""},
		{"upper case", "select id from t", ":s/\\<select\\>\\|\\<from\\>/\\U&/g\n", "SELECT id FROM t", ""},
		{"case parts", "foo BAR", ":s/\\(\\w*\\) \\(\\w*\\)/\\u\\1 \\L\\2\\E X/\n", "Foo bar X", ""},
		{"split lines", "a, b, c", ":s/, /,\\r/g\n", "a,\nb,\nc", "2 substitutions on 1 line"},
		{"join lines", "a\nb\nc", ":%s/\\n/ /\n", "a b c ", ""},
		{"join at range end", "a\nb\nc", ":1s/\\n/ /\n", "a b\nc", ""},

		{"line start", "a\nb", ":%s/^/  /\n", "  a\n  b", ""},
		{"line end", "a\nb\n", ":%s/$/;/\n", "a;\nb;\n;", ""},
		{"trailing space", "a  \nb ", ":%s/\\s\\+$//\n", "a\nb", ""},
		{"empty matches", "abc", ":s/x*/-/g\n", "-a-b-c", ""},
		{"unicode", "é=ü é", ":s/é/ß/g\n", "ß=ü ß", ""},

		{"after search", "Foo x foo", "/foo\n:s//X/g\n", "X x X", ""},
		{"repeat with :s", abc, ":s/foo/X/g\nj:s\n", "X X\nbar X\nfoo", ""},
		{"repeat with &", abc, ":s/foo/X/g\nj&", "X X\nbar X\nfoo", ""},
		{"nothing to repeat", abc, "&", abc, "No previous substitute pattern"},
		{"undo is one step", abc, ":%s/foo/X/g\nu", abc, ""},
		{"n finds the pattern", "a b\nb", ":s/b/b/\n0nx", "a \nb", ""},

		{"confirm", abc, ":%s/foo/X/gc\nyny", "X foo\nbar X\nfoo", ""},
		{"confirm all", abc, ":%s/foo/X/gc\nna", "foo X\nbar X\nX", "3 substitutions on 3 lines"},
		{"confirm last", abc, ":%s/foo/X/gc\nnl", "foo X\nbar foo\nfoo", "1 substitution on 1 line"},
		{"confirm quit", abc, ":%s/foo/X/gc\nyq", "X foo\nbar foo\nfoo", ""},
		{"confirm none", abc, ":%s/foo/X/gc\n\x1b", abc, ""},
		{"confirm ignores other keys", abc, ":%s/foo/X/gc\ndxq", abc, ""},
		{"confirm undo", abc, ":%s/foo/long\\rer/gc\nyyqu", abc, ""},
		{"confirm growing", "aa aa", ":s/a/aaa/gc\nyyyy", "aaaaaa aaaaaa", ""},
	}
	for _, c := range cases {
		ed := exEditor(c.text)
		feedVim(ed, c.keys, nil)
		if ed.Text() != c.want {
			t.Errorf("%s: %q on %q\n got %q\nwant %q (msg %q)", c.name, c.keys, c.text, ed.Text(), c.want, ed.msg)
		}
		if c.msg != "" && ed.msg != c.msg {
			t.Errorf("%s: message %q, want %q", c.name, ed.msg, c.msg)
		}
		assertEditorInvariants(t, ed, c.name)
	}
}

func TestCommandLineInApp(t *testing.T) {
	app := newNavTestApp(t)
	ed := app.activeTab().Editor
	border := func() string {
		r := app.editorRect
		return readScreenRow(app.screen, r.x, r.y+r.h-1, r.w)
	}
	reset := func() {
		ed.SetText("foo bar\nfoo")
		ed.row, ed.col = 0, 0
	}

	reset()
	send(t, app, ":%s/foo bar")
	if !strings.Contains(border(), ":%s/foo bar") || !strings.Contains(readScreenRow(app.screen, app.editorRect.x, app.editorRect.y, 60), "COMMAND") {
		t.Fatalf("command line not shown: %q", border())
	}
	// Ctrl-W deletes a word here rather than starting a window command.
	send(t, app, "\x17")
	if string(ed.cmdInput) != "%s/foo " || app.winPending {
		t.Fatalf("Ctrl-W in command line: %q pending=%v", string(ed.cmdInput), app.winPending)
	}
	// Cursor editing: step back over the space, delete, finish.
	send(t, app, "\x7f/X/\x1b[D\x1b[DY\r")
	if ed.Text() != "YX bar\nYX" || !strings.Contains(border(), "2 substitutions on 2 lines") {
		t.Fatalf("text=%q border=%q", ed.Text(), border())
	}

	// Up recalls the last command.
	reset()
	send(t, app, ":\x1b[A\r")
	if ed.Text() != "YX bar\nYX" {
		t.Fatalf("history: %q", ed.Text())
	}

	// Pasting goes into the command line, not the query.
	reset()
	send(t, app, ":s/")
	app.HandleEvent(Event{IsPaste: true, PasteText: "foo/Z/\nignored"})
	send(t, app, "\r")
	if ed.Text() != "Z bar\nfoo" {
		t.Fatalf("paste: %q", ed.Text())
	}

	// The confirmation prompt is shown, and leaving it halfway keeps an undo step.
	reset()
	send(t, app, ":%s/foo/Q/c\ry")
	if !strings.Contains(border(), `(2/2) y/n/a/q/l? Replace with "Q"`) {
		t.Fatalf("confirm prompt: %q", border())
	}
	send(t, app, "\x17j\x17ku")
	if ed.confirm != nil || ed.Text() != "foo bar\nfoo" {
		t.Fatalf("after leaving confirmation: %q", ed.Text())
	}

	// A command longer than the pane keeps the cursor end in view, and Ctrl-C only cancels it.
	send(t, app, ":s/"+strings.Repeat("x", 300)+"END")
	if !strings.Contains(border(), "xEND") {
		t.Fatalf("long command: %q", border())
	}
	send(t, app, "\x03")
	if app.quit || ed.InCommand() {
		t.Fatal("Ctrl-C should close the command line only")
	}
}

func TestSubstituteFuzz(t *testing.T) {
	rng := rand.New(rand.NewSource(7))
	toks := []string{"a", "b", "é", ".", "*", `\+`, `\(`, `\)`, `\|`, "[", "]", "^", "$", `\n`, `\s`, `\<`, `\{-}`,
		`\{2}`, `\v`, `\V`, `\`, "&", `\1`, `\U`, `\r`, "/", "%", " ", "(", "{", `\_s`, "[^a]"}
	pick := func(n int) string {
		var sb strings.Builder
		for i := rng.Intn(n); i >= 0; i-- {
			sb.WriteString(toks[rng.Intn(len(toks))])
		}
		return sb.String()
	}
	ran := 0
	for i := 0; i < 20000; i++ {
		text := "aab bé\n\n a^b$ (a)\nba"
		ed := exEditor(text)
		cmd := ":" + []string{"", "%", "2,$", ".,+1"}[rng.Intn(4)] + "s/" + pick(5) + "/" + pick(3) + "/" + []string{"", "g", "gc"}[rng.Intn(3)] + "\n"
		feedVim(ed, cmd, nil)
		if ed.confirm != nil {
			feedVim(ed, []string{"ynyyy\x1b", "a", "nl", "q"}[rng.Intn(4)], nil)
		}
		assertEditorInvariants(t, ed, cmd)
		if ed.Text() != text {
			ran++
			feedVim(ed, "u", nil)
			if ed.Text() != text {
				t.Fatalf("%q: undo gave %q", cmd, ed.Text())
			}
		}
	}
	if ran < 1000 {
		t.Fatalf("only %d commands changed anything", ran)
	}
}
