package twin

// Path completion in the command line: Tab right after a word completes it as a path, as
// bash does; Tab anywhere else switches the active pane (modal_cmdline.go).
//
// The rules:
//
//   - Only a word that ends at the cursor completes (the cursor at the end of the line, or
//     before an unquoted blank or operator): inside a word, Tab does nothing and says so,
//     since the replaced word would lose or double the rest of it.
//   - The word is the one that ends at the cursor, read as the user's shell would split the
//     line (scanLine, wordAt of shell_quote.go). Inside backquotes, or after a $' that a
//     POSIX shell may read either way, Tab neither completes nor switches panes: the line says
//     why. A word unquote cannot read for sure (an expansion, a glob, "~user", '' inside a
//     quote) completes nothing either, and the line says so.
//   - The word's value splits at its last "/" into a folder and the start of a name. The
//     folder is relative to the folder the line runs in (the active pane's; on the trash or
//     search results, pane.backDir, the local folder the pane came from, as Enter does;
//     never where an earlier cd of the same line would go), or absolute, or below home when
//     the word starts with an unquoted "~/" (as the shell reads it: a quoted "~" is a name,
//     and "~user" is the shell's). A lone "~" becomes "~/". On another source a relative
//     word completes nothing.
//   - The folder is read in a command (completionCmd), never in Update: opened with
//     O_DIRECTORY|O_NONBLOCK (a FIFO named as a folder is refused, never waited on), at most
//     completionMax entries, and a folder or a link to a folder is told by fstatat relative to
//     the open folder. The kernel resolves the path as typed ("link/.." is the parent of the
//     link's target), as the command run will. Hidden names match only when the typed start
//     of the name begins with a ".". Only local folders are read.
//   - The result (completionMsg) carries the request's number, the line, the cursor and the
//     folder the line was typed for; Update gives it to the open command line only if all of
//     them are still its own, so a result for a line closed, edited, moved or asked again is
//     dropped.
//   - Names the shell's quoter refuses (a POSIX shell and a name that needs escapes) are left
//     out of the matches, and the line counts them.
//   - A completed word is written bare when the word typed was bare (unquote read it back as
//     itself: no quote, backslash or "$" of the user's), bareAt allows a bare word where it
//     ends (not zsh, what follows ends the word) and bareWord takes the value (a "/" in it
//     but for fish; see shell_quote.go); otherwise it is the quoting of the value, always
//     closed: what is typed after it joins it. A "~/" typed stays in front, unquoted.
//   - One match: the whole word is replaced by the full value, with "/" after a folder
//     (inside the quoted word, so typing on adds to the name), and a space after a file when
//     the cursor is at the end of the line. A word that is a name in the line's folder, typed
//     without a "-", is written as a name: "-rf" becomes ./-rf, never an option.
//   - Several: the word becomes their longest common prefix (on character boundaries); with
//     nothing to add, the line says how many there are, and a second Tab on the same line and
//     cursor replaces the word with the first match (the full value, "/" after a folder, no
//     space) and lists them after the line with that one highlighted (matchList: cut to the
//     width, the window scrolled to keep it in sight, "+N more", drawn through safeText).
//     That starts a cycle (compCycle): it keeps the request and its matches, and the line and
//     cursor it made. Tab puts the next match in place of the word, Shift+Tab the previous one,
//     round the ends, without reading the folder again, as long as the line and cursor are
//     the ones the cycle made; otherwise Tab is a new completion. Any other key (or a paste)
//     ends the cycle and leaves the match in the line; Enter runs it as usual.
//   - A folder with more than completionMax entries is not completed from (a part of it
//     could make a common prefix that is not one, or a match that is not the only one): the
//     line says the folder is too large.

import (
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/sys/unix"
)

// completionMax is the most entries of a folder Tab reads.
var completionMax = 2000

// completionMinField is the cells the text field keeps when the line lists matches.
const completionMinField = 12

// completionState is what the command line keeps of completion: the number of the request
// it waits for (0: none), the line and cursor at which the last one had nothing to add,
// where a second Tab lists the matches, and the cycle through them that Tab started.
type completionState struct {
	asked int
	stuck *completionAt
	cycle *compCycle
}

// compCycle is Tab going through the matches of msg: at is the match in the line, shown the
// line and cursor it made there.
type compCycle struct {
	msg   completionMsg
	at    int
	shown completionAt
	first int // The first match the list showed, which keeps its window steady
}

// completionAt is a line and a cursor position (in runes).
type completionAt struct {
	line   string
	cursor int
}

// completion is what a Tab asks for: the word of line before cursor, from rune start, whose
// value is dir (up to its last "/", as typed: "", "a/b/", "/abs/") and prefix, the start of a
// name; tilde when the word starts with an unquoted "~/", which stays as it is; bare when the
// word was typed with no quoting of its own; bareHere when a bare word may end at cursor.
type completion struct {
	seq      int
	line     string
	cursor   int
	start    int
	tilde    bool
	bare     bool
	bareHere bool
	dir      string
	prefix   string
	target   cmdTarget
	q        shellQuoter
}

// asName says whether the completed word is a name in the line's folder, typed with no
// "-" of its own: a name that starts with "-" then gets "./", so that an empty or
// quote-only word (two single quotes, or a double quote) never completes to an option.
func (req completion) asName() bool {
	return req.dir == "" && !strings.HasPrefix(req.prefix, "-")
}

// word is value written for the line (see the rules at the top): bare when it was typed
// bare and bareWord allows it, else quoted, after the "~/" typed.
func (req completion) word(value string) (string, error) {
	word, ok := "", false
	switch {
	case !req.bare || !req.bareHere:
	case req.tilde:
		// After "~/" the word holds a "/" already, so it is never an alias: bareWord sees it
		// as "./value", and the "./" goes again.
		if word, ok = bareWord(req.q.kind, "./"+value, false); ok {
			word = strings.TrimPrefix(word, "./")
		}
	default:
		word, ok = bareWord(req.q.kind, value, req.asName())
	}
	if !ok {
		var err error
		if word, err = req.q.quote(value, req.asName()); err != nil {
			return "", err
		}
	}
	if req.tilde {
		word = "~/" + word
	}
	return word, nil
}

// completionError is the note for a folder that could not be read: short, without the path,
// which is the word on the line (a path would push the reason off a narrow line).
func completionError(err error) string {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return "Tab: " + pe.Err.Error()
	}
	return "Tab: " + err.Error()
}

// compMatch is a name that matches, and whether it is a folder (or a link to one).
type compMatch struct {
	name string
	dir  bool
}

// completionMsg is the folder read for a completion: the matches by name, the names the
// shell cannot be given (refused), and over when the folder has more entries than were read.
type completionMsg struct {
	completion
	matches []compMatch
	refused int
	over    bool
	err     error
}

// complete starts a completion for Tab, and reports false when the cursor is not right
// after a word, for Tab to switch panes.
func (c cmdlineModal) complete(m *model) (cmdlineModal, tea.Cmd, bool) {
	program, _ := m.cfg.Shell.program(os.Getenv)
	q := quoterFor(program)
	line, cursor := c.input.Value(), c.input.Position()
	_, head, ok := runeHead(line, cursor)
	if !ok {
		return c, nil, false
	}
	st := scanLine(q.kind, head)
	switch {
	case st.backquote:
		c.note = "Tab cannot complete inside backquotes"
		return c, nil, true
	case st.unsure:
		c.note = fmt.Sprintf("Tab cannot read a $' here for sure (%s)", q.program)
		return c, nil, true
	}
	start, ok := q.wordAt(line, cursor)
	if !ok {
		return c, nil, false // No word before the cursor: Tab switches panes
	}
	if rs := []rune(line); cursor < len(rs) && (st.quote != 0 || st.escaped || !strings.ContainsRune(wordBreaks, rs[cursor])) {
		c.note = "Tab completes a word only at its end" // The rest of the word would be lost or doubled
		return c, nil, true
	}
	word := string([]rune(line)[start:cursor])
	if word == "~" {
		return c.replaceWord(start, cursor, "~/"), nil, true
	}
	req := completion{line: line, cursor: cursor, start: start, target: c.target, q: q}
	rest := word
	if after, ok := strings.CutPrefix(word, "~/"); ok {
		req.tilde, rest = true, after
	}
	value, ok := q.unquote(rest)
	if !ok {
		c.note = "Tab cannot read this word for sure"
		return c, nil, true
	}
	req.bare = value == rest // No quote, backslash or $'...' of the user's
	req.bareHere = q.bareAt(line, cursor)
	cut := strings.LastIndexByte(value, '/') + 1
	req.dir, req.prefix = value[:cut], value[cut:]
	folder, why := c.completionFolder(m, req)
	if why != "" {
		c.note = why
		return c, nil, true
	}
	m.compSeq++
	req.seq = m.compSeq
	c.comp.asked = req.seq
	return c, completionCmd(req, folder), true
}

// completionFolder is the folder whose names complete req, or why there is none.
func (c cmdlineModal) completionFolder(m *model, req completion) (folder, why string) {
	switch {
	case req.tilde:
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Sprintf("Tab: no home folder (%v)", err)
		}
		return strings.TrimRight(home, "/") + "/" + req.dir, ""
	case strings.HasPrefix(req.dir, "/"):
		return req.dir, ""
	}
	base := ""
	if isLocal(c.target.src) {
		base = c.target.path
	} else {
		_, nested := c.target.src.(nestedSource)
		_, backed := c.target.src.(localBacked)
		if !nested || !backed {
			return "", "Tab needs a local folder or a full path"
		}
		base = m.activePane().backDir()
	}
	// Joined as text, never cleaned: "a/../b" goes where the kernel takes it, as in the shell.
	return strings.TrimRight(base, "/") + "/" + req.dir, ""
}

// completionCmd reads folder for req (see the rules at the top).
func completionCmd(req completion, folder string) tea.Cmd {
	return func() tea.Msg {
		msg := completionMsg{completion: req}
		msg.matches, msg.refused, msg.over, msg.err = readCompletions(req, folder)
		return msg
	}
}

// readCompletions lists the names of folder that start with req.prefix and that the shell
// can be given, sorted, at most completionMax entries read.
func readCompletions(req completion, folder string) ([]compMatch, int, bool, error) {
	var fd int
	err := ignoringEINTR(func() error {
		var err error
		fd, err = unix.Open(folder, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		return err
	})
	if err != nil {
		return nil, 0, false, &os.PathError{Op: "open", Path: folder, Err: err}
	}
	f := os.NewFile(uintptr(fd), folder)
	defer func() { _ = f.Close() }()
	entries, err := f.ReadDir(completionMax)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, 0, false, err
	}
	over := false
	if len(entries) == completionMax {
		more, err := f.ReadDir(1)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, 0, false, err
		}
		over = len(more) > 0
	}
	hidden := strings.HasPrefix(req.prefix, ".")
	var matches []compMatch
	refused := 0
	consider := func(name string, dir bool) {
		if _, err := req.q.quote(req.dir+name, req.asName()); err != nil {
			refused++
			return
		}
		matches = append(matches, compMatch{name: name, dir: dir})
	}
	if req.prefix == ".." {
		consider("..", true)
	}
	for _, e := range entries {
		name := e.Name()
		if !strings.HasPrefix(name, req.prefix) || (!hidden && strings.HasPrefix(name, ".")) {
			continue
		}
		dir := e.IsDir()
		if t := e.Type(); t&os.ModeSymlink != 0 || t&os.ModeType == os.ModeIrregular {
			var st unix.Stat_t // A link to a folder completes as a folder, as the shell's cd takes it
			if err := unix.Fstatat(fd, name, &st, 0); err == nil {
				dir = st.Mode&unix.S_IFMT == unix.S_IFDIR
			}
		}
		consider(name, dir)
	}
	slices.SortFunc(matches, func(a, b compMatch) int { return strings.Compare(a.name, b.name) })
	return matches, refused, over, nil
}

// apply gives the result to the open command line it was asked for, if it still is.
func (msg completionMsg) apply(m *model) tea.Cmd {
	for i, md := range m.modals {
		c, ok := md.(cmdlineModal)
		if !ok || c.comp.asked != msg.seq || c.input.Value() != msg.line ||
			c.input.Position() != msg.cursor || c.target != msg.target {
			continue
		}
		c.comp.asked = 0
		c = c.completed(m, msg)
		c.fit(m)
		c.input.SetCursor(c.input.Position()) // Scrolls the text to the field's new width
		m.setModal(i, c)
	}
	return nil
}

// completed is the line after the result msg (see the rules at the top).
func (c cmdlineModal) completed(m *model, msg completionMsg) cmdlineModal {
	at := completionAt{line: msg.line, cursor: msg.cursor}
	stuck := c.comp.stuck
	c.comp.stuck = nil
	switch {
	case msg.err != nil:
		c.note = completionError(msg.err)
		return c
	case msg.over:
		c.note = fmt.Sprintf("Over %d entries: not completed", completionMax)
		return c
	case len(msg.matches) == 0:
		c.note = "No match"
		if msg.refused > 0 {
			c.note = fmt.Sprintf("No match (%d cannot be typed for %s)", msg.refused, msg.q.program)
		}
		return c
	case len(msg.matches) == 1:
		match := msg.matches[0]
		value, suffix := msg.dir+match.name, ""
		if match.dir {
			value += "/"
		} else if msg.cursor == len([]rune(msg.line)) {
			suffix = " " // At the end only: before a blank there is one, before ";" none is needed
		}
		return c.replaceValue(msg, value, suffix)
	}
	names := make([]string, len(msg.matches))
	for i, mt := range msg.matches {
		names[i] = mt.name
	}
	if p := commonPrefix(names); len(p) > len(msg.prefix) {
		return c.replaceValue(msg, msg.dir+p, "")
	}
	if stuck != nil && *stuck == at {
		return c.cycleTo(m, msg, 0, msg.cursor)
	}
	c.comp.stuck = &at
	c.note = fmt.Sprintf("%d matches; Tab lists them", len(msg.matches))
	return c
}

// replaceValue puts value, written for the line, (and suffix) in place of the word of msg.
func (c cmdlineModal) replaceValue(msg completionMsg, value, suffix string) cmdlineModal {
	word, err := msg.word(value)
	if err != nil { // The names were checked; a refusal here is a bug, shown rather than typed
		c.note = "Tab cannot complete: " + err.Error()
		return c
	}
	return c.replaceWord(msg.start, msg.cursor, word+suffix)
}

// cycleTo puts match i of msg in place of the word, which starts at msg.start and ends at the
// rune end, and makes that the cycle's place.
func (c cmdlineModal) cycleTo(m *model, msg completionMsg, i, end int) cmdlineModal {
	first := 0
	if c.comp.cycle != nil {
		first = c.comp.cycle.first
	}
	c.comp.cycle = nil
	mt := msg.matches[i]
	value := msg.dir + mt.name
	if mt.dir {
		value += "/"
	}
	word, err := msg.word(value)
	if err != nil { // As in replaceValue
		c.note = "Tab cannot complete: " + err.Error()
		return c
	}
	c = c.replaceWord(msg.start, end, word)
	c.comp.cycle = &compCycle{msg: msg, at: i, shown: completionAt{line: c.input.Value(), cursor: c.input.Position()}, first: first}
	_, c.comp.cycle.first = c.cycleList(m)
	return c
}

// cycleList is the list of the cycle's matches as drawn, and the first match it shows.
func (c cmdlineModal) cycleList(m *model) (matchLine, int) {
	cy := c.comp.cycle
	return matchList(cy.msg.matches, cy.at, cy.first, cy.msg.refused, cy.msg.q.program, min(c.noteRoom(m), c.listWidth(m)))
}

// cycling is the cycle Tab and Shift+Tab go on with: the one the line and cursor are still
// at, else nil.
func (c cmdlineModal) cycling() *compCycle {
	cy := c.comp.cycle
	if cy == nil || c.input.Value() != cy.shown.line || c.input.Position() != cy.shown.cursor {
		return nil
	}
	return cy
}

// step puts the match delta away from the current one (round the ends) in place of the
// word: Tab and Shift+Tab in a cycle.
func (cy *compCycle) step(m *model, c cmdlineModal, delta int) cmdlineModal {
	n := len(cy.msg.matches)
	return c.cycleTo(m, cy.msg, ((cy.at+delta)%n+n)%n, cy.shown.cursor)
}

// replaceWord replaces the runes from start to end of the line with word, and puts the
// cursor after it.
func (c cmdlineModal) replaceWord(start, end int, word string) cmdlineModal {
	rs := []rune(c.input.Value())
	line := string(rs[:start]) + word + string(rs[end:])
	c.input.SetValue(line)
	c.input.SetCursor(start + utf8.RuneCountInString(word))
	return c
}

// listWidth is the cells a list of matches gets after the line: what the prompt and the
// field's least width leave.
func (c cmdlineModal) listWidth(m *model) int {
	w := m.width - m.styles.inputPrompt.GetHorizontalFrameSize() - ansi.StringWidth(m.cmdPrompt()) -
		completionMinField - 2
	return max(w, 0)
}

// matchLine is a list of matches as drawn: the text before the highlighted match, the
// match, and the text after it.
type matchLine struct {
	before, current, after string
}

func (l matchLine) String() string { return l.before + l.current + l.after }

// render draws the list with st: the current match highlighted, the rest as a note. In a
// window each match is a name (matchNames).
func (l matchLine) render(st *styles) string {
	out := ""
	if l.before != "" {
		out += st.cmdNote.Render(matchNames(st.bidi, l.before))
	}
	if l.current != "" {
		out += st.cmdMatch.Render(matchNames(st.bidi, l.current))
	}
	if l.after != "" {
		out += st.cmdNote.Render(matchNames(st.bidi, l.after))
	}
	return out
}

// matchNames is s, a piece of a list of matches (matchList: names two blanks apart, a
// folder's with "/" after it), with each name marked as one: a text of its own, read as
// in a pane, the "/" and the blanks outside.
func matchNames(marks bidiMarks, s string) string {
	if !marks {
		return s
	}
	if rtl, _ := direction(s); !rtl {
		return s
	}
	const apart = "  "
	names := strings.Split(s, apart)
	for i, n := range names {
		name := strings.TrimSuffix(n, "/")
		names[i] = marks.name(name) + n[len(name):]
	}
	return strings.Join(names, apart)
}

// matchList lists the matches in width cells, a folder with "/" after it, with match sel
// highlighted, and returns the first match shown. The window starts at hint (the first one
// shown before) while sel fits in it from there, else it ends at sel and takes as many before
// it as fit; then it takes as many after as fit. A "…" stands for the matches before the
// window, "+N more" for those after, and the count of names the shell cannot be given ends
// it. Names are made safe to draw here, and a name too wide is cut in its middle.
func matchList(matches []compMatch, sel, hint, refused int, program string, width int) (matchLine, int) {
	if len(matches) == 0 || width <= 0 {
		return matchLine{}, 0
	}
	sel = clampIndex(sel, len(matches))
	items := make([]string, len(matches))
	for i, mt := range matches {
		items[i] = safeText(mt.name)
		if mt.dir {
			items[i] += "/"
		}
	}
	tail := func(left int) string {
		var parts []string
		if left > 0 {
			parts = append(parts, fmt.Sprintf("+%d more", left))
		}
		if refused > 0 {
			parts = append(parts, fmt.Sprintf("%d cannot be typed for %s", refused, safeText(program)))
		}
		return strings.Join(parts, ", ")
	}
	// parts are the pieces of the window from first to last: "…", the items, the tail.
	parts := func(first, last int) []string {
		var ps []string
		if first > 0 {
			ps = append(ps, "…")
		}
		ps = append(ps, items[first:last]...)
		if t := tail(len(items) - last); t != "" {
			ps = append(ps, t)
		}
		return ps
	}
	fits := func(first, last int) bool {
		return ansi.StringWidth(strings.Join(parts(first, last), "  ")) <= width
	}
	first, last := hint, sel+1
	if hint < 0 || hint > sel || !fits(hint, sel+1) { // Moved off the window: it ends at sel
		first = sel
		for first > 0 && fits(first-1, last) {
			first--
		}
	}
	for last < len(items) && fits(first, last+1) {
		last++
	}
	if !fits(first, last) { // sel alone is too wide: cut it to what the rest leaves
		without := strings.Join(parts(first, last), "  ")
		room := width - (ansi.StringWidth(without) - ansi.StringWidth(items[sel]))
		if room >= 4 {
			items[sel] = truncateMiddle(items[sel], room)
		}
	}
	var line matchLine
	lead := ""
	if first > 0 {
		lead = "…  "
	}
	line.before = lead + strings.Join(items[first:sel], "  ")
	if sel > first {
		line.before += "  "
	}
	line.current = items[sel]
	rest := items[sel+1 : last]
	if t := tail(len(items) - last); t != "" {
		rest = append(slices.Clip(rest), t)
	}
	if len(rest) > 0 {
		line.after = "  " + strings.Join(rest, "  ")
	}
	// Cut to the width, whatever is left: the pieces in turn.
	line.before = ansi.Truncate(line.before, width, "…")
	left := width - ansi.StringWidth(line.before)
	line.current = ansi.Truncate(line.current, max(left, 0), "…")
	left -= ansi.StringWidth(line.current)
	line.after = ansi.Truncate(line.after, max(left, 0), "…")
	return line, first
}
