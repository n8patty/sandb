package tui

import (
	"errors"
	"fmt"
	"regexp"
	"regexp/syntax"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// exState holds the ":" command line and everything :substitute remembers between runs.
type exState struct {
	cmdActive bool
	cmdInput  []rune
	cmdPos    int
	cmdHist   []string
	cmdHistAt int

	msg    string // result of the last command, shown until the next key
	msgErr bool

	visFirst, visLast int // rows of the '< and '> marks
	visSet            bool

	lastSub      *regexp.Regexp // pattern of the last :s
	lastRep      []rune
	lastPatIsSub bool // an empty pattern means lastSub rather than the last / search

	confirm *subConfirm
}

// substitution is one planned :s run: every match in text, which holds lines first and below.
type substitution struct {
	first   int // row of the first line in text
	text    string
	matches [][]int
	rows    []int // row each match starts on
	reps    []string
}

// subConfirm steps through a substitution made with the c flag.
type subConfirm struct {
	substitution
	take             []bool
	began            bool // something was replaced, so the undo step exists
	at               int
	origRow, origCol int
	start, end       editorPos // current match, for highlighting
}

// --- Command line ---

func (e *SQLEditor) openCommand(input string) {
	e.clearPending()
	e.compOpen = false
	e.cmdActive = true
	e.cmdInput = []rune(input)
	e.cmdPos = len(e.cmdInput)
	e.cmdHistAt = len(e.cmdHist)
}

// cancelPrompt closes any search, command or confirmation prompt.
func (e *SQLEditor) cancelPrompt() {
	e.searchActive = false
	e.cmdActive = false
	e.confirm = nil
	e.msg = ""
}

// InCommand reports whether the ":" command line is open.
func (e *SQLEditor) InCommand() bool { return e.cmdActive }

// insertCommandText types pasted text into the command line, up to the first line break.
func (e *SQLEditor) insertCommandText(s string) {
	if i := strings.IndexAny(s, "\r\n"); i >= 0 {
		s = s[:i]
	}
	ins := []rune(s)
	rest := append([]rune(nil), e.cmdInput[e.cmdPos:]...)
	e.cmdInput = append(append(e.cmdInput[:e.cmdPos], ins...), rest...)
	e.cmdPos += len(ins)
}

func (e *SQLEditor) deleteCommand(from, to int) {
	e.cmdInput = append(e.cmdInput[:from], e.cmdInput[to:]...)
	e.cmdPos = from
}

func (e *SQLEditor) handleCommandKey(ev Event) {
	recall := func(at int) {
		if at < 0 || at > len(e.cmdHist) {
			return
		}
		e.cmdHistAt = at
		e.cmdInput = nil
		if at < len(e.cmdHist) {
			e.cmdInput = []rune(e.cmdHist[at])
		}
		e.cmdPos = len(e.cmdInput)
	}

	switch ev.Key {
	case KeyEsc, KeyCtrlC:
		e.cmdActive = false
	case KeyEnter:
		e.cmdActive = false
		cmd := strings.TrimSpace(string(e.cmdInput))
		if cmd == "" {
			return
		}
		if n := len(e.cmdHist); n == 0 || e.cmdHist[n-1] != cmd {
			e.cmdHist = append(e.cmdHist, cmd)
		}
		if err := e.runCommand(string(e.cmdInput)); err != nil {
			e.msg, e.msgErr = err.Error(), true
		}
	case KeyBackspace:
		if len(e.cmdInput) == 0 {
			e.cmdActive = false
		} else if e.cmdPos > 0 {
			e.deleteCommand(e.cmdPos-1, e.cmdPos)
		}
	case KeyDelete:
		if e.cmdPos < len(e.cmdInput) {
			e.deleteCommand(e.cmdPos, e.cmdPos+1)
		}
	case KeyCtrlW:
		from := e.cmdPos
		for from > 0 && e.cmdInput[from-1] == ' ' {
			from--
		}
		if from > 0 {
			word := isWordRune(e.cmdInput[from-1])
			for from > 0 && e.cmdInput[from-1] != ' ' && isWordRune(e.cmdInput[from-1]) == word {
				from--
			}
		}
		e.deleteCommand(from, e.cmdPos)
	case KeyCtrlU:
		e.deleteCommand(0, e.cmdPos)
	case KeyLeft:
		e.cmdPos = maxInt(0, e.cmdPos-1)
	case KeyRight:
		e.cmdPos = minInt(len(e.cmdInput), e.cmdPos+1)
	case KeyHome:
		e.cmdPos = 0
	case KeyEnd:
		e.cmdPos = len(e.cmdInput)
	case KeyUp, KeyCtrlP:
		recall(e.cmdHistAt - 1)
	case KeyDown, KeyCtrlN:
		recall(e.cmdHistAt + 1)
	case KeyRune:
		e.insertCommandText(string(ev.Rune))
	}
}

// runCommand executes one ":" command: [range]s/pattern/replacement/[flags] [count],
// or a bare range, which moves to its last line.
func (e *SQLEditor) runCommand(cmd string) error {
	p := &exParser{in: []rune(strings.TrimLeft(cmd, " :"))}
	first, last, hasRange, err := e.parseRange(p)
	if err != nil {
		return err
	}
	p.skipSpaces()
	nameAt := p.pos
	for p.pos < len(p.in) && unicode.IsLetter(p.in[p.pos]) {
		p.pos++
	}
	name := string(p.in[nameAt:p.pos])
	switch {
	case name == "" && p.pos == len(p.in) && hasRange:
		e.row = last
		e.col = firstNonSpace(e.lines[e.row])
		e.clampNormalCol()
		return nil
	case name != "" && strings.HasPrefix("substitute", name):
		return e.parseSubstitute(p, first, last)
	}
	return fmt.Errorf("Not an editor command: %s", string(p.in[nameAt:]))
}

type exParser struct {
	in  []rune
	pos int
}

func (p *exParser) peek() rune {
	if p.pos < len(p.in) {
		return p.in[p.pos]
	}
	return 0
}

func (p *exParser) skipSpaces() {
	for p.peek() == ' ' {
		p.pos++
	}
}

// number reads digits; ok is false if there are none.
func (p *exParser) number() (n int, ok bool, err error) {
	from := p.pos
	for p.peek() >= '0' && p.peek() <= '9' {
		p.pos++
	}
	if p.pos == from {
		return 0, false, nil
	}
	n, err = strconv.Atoi(string(p.in[from:p.pos]))
	if err != nil || n > 1<<30 {
		return 0, false, errors.New("Invalid range")
	}
	return n, true, nil
}

// parseRange reads an optional line range and returns zero-based inclusive rows.
func (e *SQLEditor) parseRange(p *exParser) (first, last int, given bool, err error) {
	if p.peek() == '%' {
		p.pos++
		return 0, len(e.lines) - 1, true, nil
	}
	first, given, err = e.parseAddress(p)
	if err != nil {
		return 0, 0, false, err
	}
	last = first
	p.skipSpaces()
	if p.peek() == ',' {
		p.pos++
		given = true
		p.skipSpaces()
		if last, _, err = e.parseAddress(p); err != nil {
			return 0, 0, false, err
		}
	}
	if first > last {
		first, last = last, first
	}
	if first == -1 { // line 0 means line 1
		first, last = 0, maxInt(0, last)
	}
	if first < 0 || last >= len(e.lines) {
		return 0, 0, false, errors.New("Invalid range")
	}
	return first, last, given, nil
}

// parseAddress reads one of N . $ '< '> with optional +N/-N offsets; the default is the cursor line.
func (e *SQLEditor) parseAddress(p *exParser) (row int, given bool, err error) {
	row = e.row
	n, isNum, err := p.number()
	if err != nil {
		return 0, false, err
	}
	switch {
	case isNum:
		row, given = n-1, true
	case p.peek() == '.':
		p.pos++
		given = true
	case p.peek() == '$':
		p.pos++
		row, given = len(e.lines)-1, true
	case p.peek() == '\'':
		p.pos++
		mark := p.peek()
		p.pos++
		if (mark != '<' && mark != '>') || !e.visSet {
			return 0, false, errors.New("Mark not set")
		}
		row, given = e.visFirst, true
		if mark == '>' {
			row = e.visLast
		}
		row = minInt(row, len(e.lines)-1)
	}
	for p.peek() == '+' || p.peek() == '-' {
		sign := 1
		if p.peek() == '-' {
			sign = -1
		}
		p.pos++
		n, ok, err := p.number()
		if err != nil {
			return 0, false, err
		}
		if !ok {
			n = 1
		}
		row += sign * n
		given = true
	}
	return row, given, nil
}

// --- :substitute ---

func (e *SQLEditor) parseSubstitute(p *exParser, first, last int) error {
	re, rep := e.lastSub, e.lastRep
	if d := p.peek(); d != 0 && d != ' ' && !(d >= '0' && d <= '9') {
		if d == '\\' || d == '"' || d == '|' {
			return fmt.Errorf("Cannot use %c as the separator", d)
		}
		p.pos++
		pat := p.until(d, true)
		rep = p.until(d, false)
		if len(pat) > 0 {
			var plain string
			var err error
			if re, plain, err = compileVimPattern(pat); err != nil {
				return err
			}
			if plain != "" {
				e.searchPattern = plain // so n and N find it too
			}
		} else if !e.lastPatIsSub && e.searchPattern != "" {
			re = regexp.MustCompile("(?i)" + regexp.QuoteMeta(e.searchPattern))
		}
	}
	if re == nil {
		return errors.New("No previous substitute pattern")
	}

	var global, countOnly, quiet, confirm bool
	var fold rune
	p.skipSpaces()
	for done := false; !done; {
		switch p.peek() {
		case 'g':
			global = !global
		case 'c':
			confirm = true
		case 'n':
			countOnly = true
		case 'e':
			quiet = true
		case 'i', 'I':
			fold = p.peek()
		default:
			done = true
			continue
		}
		p.pos++
	}
	p.skipSpaces()
	n, ok, err := p.number()
	if err != nil {
		return err
	}
	if ok { // a count starts at the last line of the range
		first, last = last, minInt(last+maxInt(n, 1)-1, len(e.lines)-1)
	}
	p.skipSpaces()
	if p.pos < len(p.in) {
		return fmt.Errorf("Trailing characters: %s", string(p.in[p.pos:]))
	}

	e.lastSub, e.lastRep, e.lastPatIsSub = re, rep, true
	if fold != 0 {
		src := strings.TrimPrefix(re.String(), "(?i)")
		if fold == 'i' {
			src = "(?i)" + src
		}
		re = regexp.MustCompile(src) // still valid: only the case flag changed
	}

	sub, err := e.planSubstitute(re, rep, first, last, global)
	if err != nil {
		return err
	}
	total := len(sub.matches)
	switch {
	case total == 0 && quiet:
		return nil
	case total == 0:
		return errors.New("Pattern not found")
	case countOnly:
		e.reportSubs(sub.rows, "match", "matches")
	case confirm:
		e.confirm = &subConfirm{substitution: *sub, take: make([]bool, total), origRow: e.row, origCol: e.col}
		e.showConfirm()
	default:
		take := make([]bool, total)
		for i := range take {
			take[i] = true
		}
		e.pushUndo()
		e.finishSubstitute(sub, take)
	}
	return nil
}

// until reads up to the unescaped delimiter d and skips it. An escaped delimiter loses its
// backslash. In a pattern, a delimiter inside [...] does not count.
func (p *exParser) until(d rune, pattern bool) []rune {
	var out []rune
	for p.pos < len(p.in) {
		c := p.in[p.pos]
		if c == d {
			p.pos++
			return out
		}
		if c == '\\' && p.pos+1 < len(p.in) {
			if p.in[p.pos+1] != d {
				out = append(out, c)
			}
			out = append(out, p.in[p.pos+1])
			p.pos += 2
			continue
		}
		if c == '[' && pattern {
			if end := bracketEnd(p.in, p.pos); end > 0 {
				out = append(out, p.in[p.pos:end+1]...)
				p.pos = end + 1
				continue
			}
		}
		out = append(out, c)
		p.pos++
	}
	return out
}

func (e *SQLEditor) planSubstitute(re *regexp.Regexp, rep []rune, first, last int, global bool) (*substitution, error) {
	parts := make([]string, 0, len(e.lines)-first)
	for _, ln := range e.lines[first:] {
		parts = append(parts, string(ln))
	}
	// Lines below the range are included because a match may run past its end via \n. The last
	// line gets a line break too, so that \n matches there; it is never actually removed.
	sub := &substitution{first: first, text: strings.Join(parts, "\n")}
	row, scanned := first, 0
	prevRow, prevEnd := -1, 0
	text := sub.text + "\n"
	for _, m := range vimMatches(re, text) {
		row += strings.Count(text[scanned:m[0]], "\n")
		scanned = m[0]
		if row > last {
			break
		}
		if row == prevRow {
			// As in Vim, an empty match at the end of the line needs more than one character
			// between it and the previous match.
			_, size := utf8.DecodeRuneInString(text[prevEnd:])
			if !global || (m[0] == m[1] && text[m[0]] == '\n' && prevEnd+size == m[0]) {
				continue
			}
		}
		prevRow, prevEnd = row, m[1]
		s, err := expandReplacement(rep, text, m)
		if err != nil {
			return nil, err
		}
		m[1] = minInt(m[1], len(sub.text))
		sub.matches = append(sub.matches, m)
		sub.rows = append(sub.rows, row)
		sub.reps = append(sub.reps, s)
	}
	return sub, nil
}

// apply puts the chosen replacements into the buffer. It returns where match number at starts
// (or, past the end, where the last replacement ended) in the new buffer.
func (e *SQLEditor) apply(s *substitution, take []bool, at int) editorPos {
	var sb strings.Builder
	mark, copied := 0, 0
	for i, m := range s.matches {
		if i == at {
			mark = sb.Len() + m[0] - copied
		}
		if !take[i] {
			continue
		}
		sb.WriteString(s.text[copied:m[0]])
		sb.WriteString(s.reps[i])
		copied = m[1]
		if at >= len(s.matches) {
			mark = sb.Len()
		}
	}
	sb.WriteString(s.text[copied:])
	out := sb.String()

	lines := append([][]rune(nil), e.lines[:s.first]...)
	for _, ln := range strings.Split(out, "\n") {
		lines = append(lines, []rune(ln))
	}
	e.lines = lines
	return advancePos(editorPos{row: s.first}, out[:mark])
}

// advancePos returns the position reached by moving over text from p.
func advancePos(p editorPos, text string) editorPos {
	if i := strings.LastIndexByte(text, '\n'); i >= 0 {
		p.row += strings.Count(text, "\n")
		p.col = 0
		text = text[i+1:]
	}
	p.col += utf8.RuneCountInString(text)
	return p
}

// finishSubstitute applies the chosen replacements, moves to the last one and reports the count.
func (e *SQLEditor) finishSubstitute(s *substitution, take []bool) {
	e.row = e.apply(s, take, len(s.matches)).row
	e.col = firstNonSpace(e.lines[e.row])
	e.clampNormalCol()
	var rows []int
	for i, r := range s.rows {
		if take[i] {
			rows = append(rows, r)
		}
	}
	e.reportSubs(rows, "substitution", "substitutions")
}

func (e *SQLEditor) reportSubs(rows []int, one, many string) {
	lines := 0
	for i, r := range rows {
		if i == 0 || r != rows[i-1] {
			lines++
		}
	}
	word, lineWord := many, "lines"
	if len(rows) == 1 {
		word = one
	}
	if lines == 1 {
		lineWord = "line"
	}
	e.msg, e.msgErr = fmt.Sprintf("%d %s on %d %s", len(rows), word, lines, lineWord), false
}

// repeatSubstitute is the & command: the last :s again on this line, without its flags.
func (e *SQLEditor) repeatSubstitute() {
	if err := e.parseSubstitute(&exParser{}, e.row, e.row); err != nil {
		e.msg, e.msgErr = err.Error(), true
	}
}

// --- Confirmation (c flag) ---

func (e *SQLEditor) showConfirm() {
	c := e.confirm
	c.start = e.apply(&c.substitution, c.take, c.at)
	m := c.matches[c.at]
	c.end = advancePos(c.start, c.text[m[0]:m[1]])
	e.row, e.col = c.start.row, c.start.col
	e.clampNormalCol()
}

func (e *SQLEditor) handleConfirmKey(ev Event) {
	c := e.confirm
	key := ev.Rune
	switch ev.Key {
	case KeyRune:
	case KeyEsc, KeyCtrlC:
		key = 'q'
	default:
		return
	}
	if !c.began && (key == 'y' || key == 'l' || key == 'a') {
		c.began = true // one undo step covers every replacement
		e.row, e.col = c.origRow, c.origCol
		e.pushUndo()
	}
	switch key {
	case 'y', 'l':
		c.take[c.at] = true
	case 'a':
		for i := c.at; i < len(c.take); i++ {
			c.take[i] = true
		}
	case 'n', 'q':
	default:
		return
	}
	c.at++
	if (key == 'y' || key == 'n') && c.at < len(c.matches) {
		e.showConfirm()
		return
	}

	e.confirm = nil
	if c.began {
		e.finishSubstitute(&c.substitution, c.take)
	} else {
		e.row, e.col = c.origRow, c.origCol
	}
}

// ConfirmPrompt returns the question for the current match, or "".
func (e *SQLEditor) ConfirmPrompt() string {
	c := e.confirm
	if c == nil {
		return ""
	}
	rep := []rune(strings.ReplaceAll(c.reps[c.at], "\n", "↵"))
	if len(rep) > 24 {
		rep = append(rep[:23], '…')
	}
	return fmt.Sprintf("(%d/%d) y/n/a/q/l? Replace with %q", c.at+1, len(c.matches), string(rep))
}

// cellInConfirm reports whether a cell belongs to the match being asked about.
func (e *SQLEditor) cellInConfirm(row, col int) bool {
	if e.confirm == nil {
		return false
	}
	p := editorPos{row: row, col: col}
	return !posLess(p, e.confirm.start) && posLess(p, e.confirm.end)
}

// --- Vim pattern and replacement syntax ---

// bracketEnd returns the index of the ] closing the collection at in[open], or -1.
func bracketEnd(in []rune, open int) int {
	i := open + 1
	if i < len(in) && in[i] == '^' {
		i++
	}
	if i < len(in) && in[i] == ']' {
		i++
	}
	for ; i < len(in); i++ {
		switch {
		case in[i] == ']':
			return i
		case in[i] == '\\':
			i++
		case in[i] == '[' && i+1 < len(in) && in[i+1] == ':':
			for j := i + 2; j+1 < len(in); j++ {
				if in[j] == ':' && in[j+1] == ']' {
					i = j + 1
					break
				}
			}
		}
	}
	return -1
}

// Character classes. Negated ones exclude line breaks, as Vim's do.
var vimClasses = map[rune]string{
	'd': `[0-9]`, 'D': `[^0-9\n]`,
	'w': `[0-9A-Za-z_]`, 'W': `[^0-9A-Za-z_\n]`,
	's': `[ \t]`, 'S': `[^ \t\n]`,
	'a': `[A-Za-z]`, 'A': `[^A-Za-z\n]`,
	'l': `[a-z]`, 'L': `[^a-z\n]`,
	'u': `[A-Z]`, 'U': `[^A-Z\n]`,
	'x': `[0-9A-Fa-f]`, 'X': `[^0-9A-Fa-f\n]`,
	'h': `[A-Za-z_]`, 'H': `[^A-Za-z_\n]`,
	'n': `\n`, 't': `\t`,
}

// Go's \b matches at either edge of a word, so \< and \> add an empty group with one of these
// names and vimMatches checks which edge it is.
const wordStart, wordEnd = "ws", "we"

// vimMatches finds all matches of a compiled Vim pattern, dropping those where \< or \> is at
// the wrong edge of a word. The groups returned are only the ones written in the pattern.
func vimMatches(re *regexp.Regexp, text string) [][]int {
	names := re.SubexpNames()
	hasEdges := false
	for _, name := range names {
		hasEdges = hasEdges || name != ""
	}
	if !hasEdges {
		return re.FindAllStringSubmatchIndex(text, -1)
	}

	// valid checks the word edges of m and strips their groups.
	valid := func(m []int) ([]int, bool) {
		groups := make([]int, 0, len(m))
		for i, name := range names {
			at := m[2*i]
			if name == "" {
				groups = append(groups, at, m[2*i+1])
				continue
			}
			if at < 0 {
				continue
			}
			before, _ := utf8.DecodeLastRuneInString(text[:at])
			after, _ := utf8.DecodeRuneInString(text[at:])
			if isWordRune(before) == isWordRune(after) || isWordRune(after) != (name == wordStart) {
				return nil, false
			}
		}
		return groups, true
	}

	// Search from one position at a time, because a rejected match may overlap a good one.
	// Consuming the character before the position lets ^ and \b see it.
	resume := regexp.MustCompile(`\A(?s:.)(?s:.*?)(` + re.String() + `)`)
	var out [][]int
	pos, prevEnd := 0, -1
	for {
		var m []int
		if pos == 0 {
			m = re.FindStringSubmatchIndex(text)
		} else {
			_, size := utf8.DecodeLastRuneInString(text[:pos])
			base := pos - size
			if m = resume.FindStringSubmatchIndex(text[base:]); m != nil {
				m = m[2:]
				for i := range m {
					if m[i] >= 0 {
						m[i] += base
					}
				}
			}
		}
		if m == nil {
			return out
		}
		groups, ok := valid(m)
		if ok && (m[0] != m[1] || m[0] != prevEnd) {
			out = append(out, groups)
			prevEnd = m[1]
		}
		if ok && m[1] > m[0] {
			pos = m[1]
			continue
		}
		if m[0] >= len(text) {
			return out
		}
		_, size := utf8.DecodeRuneInString(text[m[0]:])
		pos = m[0] + size
	}
}

var vimMulti = regexp.MustCompile(`^(-?)([0-9]*)(,?)([0-9]*)$`)

// compileVimPattern translates a Vim regular expression to Go's syntax. In Vim's default mode
// ( ) | + ? { } < > are literal and gain their special meaning from a backslash; \v reverses
// that and \V makes everything without a backslash literal. If the pattern is plain text, plain holds that text.
func compileVimPattern(pat []rune) (re *regexp.Regexp, plain string, err error) {
	var out, lit strings.Builder
	isPlain, fold := true, false
	magic := 'm'
	atStart, hasAtom := true, false // start of a branch; something precedes that * can repeat

	literal := func(r rune) {
		out.WriteString(regexp.QuoteMeta(string(r)))
		lit.WriteRune(r)
		atStart, hasAtom = false, true
	}
	atom := func(s string) {
		out.WriteString(s)
		isPlain, atStart, hasAtom = false, false, true
	}
	unsupported := func(s string) error {
		return fmt.Errorf("Not supported in patterns: %s", s)
	}

	for i := 0; i < len(pat); {
		c := pat[i]
		i++
		escaped := c == '\\' && i < len(pat)
		if escaped {
			c = pat[i]
			i++
			switch c {
			case 'v', 'V', 'm':
				magic = c
				continue
			case 'c', 'C':
				fold = c == 'c'
				continue
			case '_':
				if i < len(pat) && pat[i] == 's' {
					atom(`[ \t\n]`)
				} else if i < len(pat) && pat[i] == '.' {
					atom(`(?s:.)`)
				} else {
					return nil, "", unsupported(`\_`)
				}
				i++
				continue
			}
			if class, ok := vimClasses[c]; ok {
				atom(class)
				if c == 'n' {
					atStart = true
				}
				continue
			}
			if unicode.IsLetter(c) || unicode.IsDigit(c) {
				return nil, "", unsupported(`\` + string(c))
			}
		}

		var special bool
		switch magic {
		case 'v':
			special = !escaped && strings.ContainsRune(`.*[^$()|+?={<>%@&`, c)
		case 'V':
			special = escaped && strings.ContainsRune(`.*[^$()|+?={<>%@&`, c)
		default:
			special = escaped && strings.ContainsRune(`()|+?={<>%@&`, c) || !escaped && strings.ContainsRune(`.*[^$`, c)
		}
		if !special {
			literal(c)
			continue
		}

		switch c {
		case '.':
			atom(`.`)
		case '^':
			if !atStart && magic != 'v' {
				literal(c)
				continue
			}
			atom(`^`)
			atStart, hasAtom = true, false
		case '$':
			rest := string(pat[i:])
			if magic != 'v' && rest != "" && !strings.HasPrefix(rest, `\|`) &&
				!strings.HasPrefix(rest, `\)`) && !strings.HasPrefix(rest, `\n`) {
				literal(c)
				continue
			}
			atom(`$`)
			hasAtom = false
		case '<':
			atom(`\b(?P<` + wordStart + `>)`)
			hasAtom = false
		case '>':
			atom(`\b(?P<` + wordEnd + `>)`)
			hasAtom = false
		case '(':
			atom(`(`)
			atStart, hasAtom = true, false
		case '%':
			if i >= len(pat) || pat[i] != '(' {
				return nil, "", unsupported(`\%`)
			}
			i++
			atom(`(?:`)
			atStart, hasAtom = true, false
		case ')':
			atom(`)`)
		case '|':
			atom(`|`)
			atStart, hasAtom = true, false
		case '*', '+', '?', '=':
			if !hasAtom {
				literal(c)
				continue
			}
			if c == '=' {
				c = '?'
			}
			atom(string(c))
		case '{':
			end := i
			for end < len(pat) && pat[end] != '}' {
				end++
			}
			m := vimMulti.FindStringSubmatch(strings.TrimSuffix(string(pat[i:end]), `\`))
			if end == len(pat) || m == nil || !hasAtom {
				return nil, "", errors.New("Invalid {} in pattern")
			}
			i = end + 1
			lo, hi := m[2], m[4]
			q := "*"
			switch {
			case m[3] == "" && lo != "":
				q = "{" + lo + "}"
			case lo != "" || hi != "":
				if lo == "" {
					lo = "0"
				}
				q = "{" + lo + "," + hi + "}"
			}
			if m[1] == "-" {
				q += "?"
			}
			atom(q)
		case '[':
			end := bracketEnd(pat, i-1)
			if end < 0 {
				literal(c)
				continue
			}
			atom(translateBracket(pat[i:end]))
			i = end + 1
		default: // @ and &
			return nil, "", unsupported(`\` + string(c))
		}
	}

	src := "(?m)" + out.String()
	if fold {
		src = "(?i)" + src
	}
	if re, err = regexp.Compile(src); err != nil {
		var se *syntax.Error
		if errors.As(err, &se) {
			return nil, "", fmt.Errorf("Invalid pattern: %s", se.Code)
		}
		return nil, "", fmt.Errorf("Invalid pattern: %w", err)
	}
	if isPlain {
		plain = lit.String()
	}
	return re, plain, nil
}

// translateBracket converts the inside of a Vim [...] collection.
func translateBracket(in []rune) string {
	var sb strings.Builder
	sb.WriteByte('[')
	i := 0
	if len(in) > 0 && in[0] == '^' {
		sb.WriteString(`^\n`)
		i++
	}
	for ; i < len(in); i++ {
		c := in[i]
		switch {
		case c == '\\' && i+1 < len(in) && strings.ContainsRune(`\]^-nt`, in[i+1]):
			i++
			sb.WriteByte('\\')
			sb.WriteRune(in[i])
		case c == '[' && i+1 < len(in) && in[i+1] == ':':
			rest := string(in[i:])
			if end := strings.Index(rest, ":]"); end > 0 {
				sb.WriteString(rest[:end+2])
				i += utf8.RuneCountInString(rest[:end+2]) - 1
				continue
			}
			sb.WriteString(`\[`)
		case strings.ContainsRune(`\[]^`, c):
			sb.WriteByte('\\')
			sb.WriteRune(c)
		default:
			sb.WriteRune(c)
		}
	}
	sb.WriteByte(']')
	return sb.String()
}

// expandReplacement builds the text for one match: & and \0 are the whole match, \1..\9 groups,
// \r and \n a line break, \t a tab; \u \l change the case of the next character and \U \L of
// everything up to \e or \E.
func expandReplacement(rep []rune, text string, m []int) (string, error) {
	var sb strings.Builder
	var once, run rune
	add := func(s string) {
		for _, r := range s {
			mode := run
			if once != 0 {
				mode, once = once, 0
			}
			switch mode {
			case 'u', 'U':
				r = unicode.ToUpper(r)
			case 'l', 'L':
				r = unicode.ToLower(r)
			}
			sb.WriteRune(r)
		}
	}
	group := func(n int) {
		if 2*n+1 < len(m) && m[2*n] >= 0 {
			add(text[m[2*n]:m[2*n+1]])
		}
	}
	for i := 0; i < len(rep); i++ {
		c := rep[i]
		if c == '&' {
			group(0)
			continue
		}
		if c != '\\' || i+1 == len(rep) {
			add(string(c))
			continue
		}
		i++
		switch c = rep[i]; {
		case c >= '0' && c <= '9':
			group(int(c - '0'))
		case c == 'n' || c == 'r':
			add("\n")
		case c == 't':
			add("\t")
		case c == 'u' || c == 'l':
			once = c
		case c == 'U' || c == 'L':
			run = c
		case c == 'e' || c == 'E':
			once, run = 0, 0
		case c == '=' && i == 1:
			return "", errors.New(`Not supported in replacements: \=`)
		default:
			add(string(c))
		}
	}
	return sb.String(), nil
}
