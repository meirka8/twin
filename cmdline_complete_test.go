package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
	"golang.org/x/sys/unix"
)

var tabKey = press(tea.KeyTab)

// completeIn opens the command line on a model whose panes show left and right, with shell
// as $SHELL, and types line.
func completeIn(t *testing.T, shell, left, right, line string) model {
	t.Helper()
	t.Setenv("SHELL", shell)
	m := send(t, newTestModel(t, left, right), key(':'))
	return send(t, m, tea.PasteMsg{Content: line})
}

// forShell is want, written with fish's bare words, as shell writes it: zsh never gets a bare
// word (bareAt), bash and POSIX shells only one with a "/" (bareWord), so there the first
// word of want that is one of bare, and not quoted already, is quoted.
func forShell(shell, want string, bare ...string) string {
	if strings.HasSuffix(shell, "fish") {
		return want
	}
	for _, w := range bare {
		if i := strings.Index(want, w); i >= 0 {
			if i > 0 && want[i-1] == '\'' || !strings.HasSuffix(shell, "zsh") && strings.Contains(w, "/") {
				return want // Quoted already, or bare
			}
			return want[:i] + "'" + w + "'" + want[i+len(w):]
		}
	}
	return want
}

// shownList is the open command line's text and the list of matches it draws.
func shownList(t *testing.T, m model) (string, matchLine) {
	t.Helper()
	c := cmdline(t, m)
	if cy := c.cycling(); cy != nil && c.note == "" {
		list, _ := matchList(cy.msg.matches, cy.at, 0, cy.msg.refused, cy.msg.q.program, 200)
		return c.input.Value(), list
	}
	return c.input.Value(), matchLine{}
}

// lineOf is the open command line's text and note.
func lineOf(t *testing.T, m model) (string, string) {
	t.Helper()
	c := cmdline(t, m)
	return c.input.Value(), c.note
}

// emptyFiles makes empty files in dir.
func emptyFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	writeFiles(t, dir, "", names...)
}

func TestCompletionOneMatch(t *testing.T) {
	dir := t.TempDir()
	emptyFiles(t, dir, "alpha.txt", "beta.txt")
	mkdirs(t, dir, "bin")
	m := send(t, completeIn(t, "/bin/bash", dir, dir, "ls al"), tabKey)
	if v, note := lineOf(t, m); v != "ls 'alpha.txt' " || note != "" {
		t.Errorf("file: %q, note %q", v, note)
	}
	if c := cmdline(t, m); c.input.Position() != len("ls 'alpha.txt' ") {
		t.Errorf("cursor %d", c.input.Position())
	}
	// A folder gets "/" (inside the closed word when quoted); typing on adds to its name.
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "cd bi"), tabKey)
	m = typeText(t, m, "x")
	if v, _ := lineOf(t, m); v != "cd bin/x" {
		t.Errorf("folder: %q", v)
	}
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "cd 'bi"), tabKey)
	m = typeText(t, m, "x")
	if v, _ := lineOf(t, m); v != "cd 'bin/'x" {
		t.Errorf("quoted folder: %q", v)
	}
	// A space after a file only when no blank follows already; the text after the cursor stays.
	m = completeIn(t, "/bin/bash", dir, dir, "ls be -l")
	for range len(" -l") {
		m = send(t, m, press(tea.KeyLeft))
	}
	m = send(t, m, tabKey)
	if v, _ := lineOf(t, m); v != "ls 'beta.txt' -l" {
		t.Errorf("middle: %q", v)
	}
	// A partly quoted word is read and quoted again whole.
	m = send(t, completeIn(t, "/usr/bin/fish", dir, dir, `ls "al`), tabKey)
	if v, _ := lineOf(t, m); v != "ls 'alpha.txt' " {
		t.Errorf("fish: %q", v)
	}
}

func TestCompletionSeveralMatches(t *testing.T) {
	dir := t.TempDir()
	emptyFiles(t, dir, "apple1", "apple2", "banana")
	m := send(t, completeIn(t, "/bin/bash", dir, dir, "ls a"), tabKey)
	if v, note := lineOf(t, m); v != "ls 'apple'" || note != "" {
		t.Fatalf("common prefix: %q, note %q", v, note)
	}
	m = send(t, m, tabKey)
	if v, note := lineOf(t, m); v != "ls 'apple'" || note != "2 matches; Tab lists them" {
		t.Fatalf("nothing to add: %q, note %q", v, note)
	}
	m = send(t, m, tabKey)
	if v, list := shownList(t, m); v != "ls 'apple1'" || list != (matchLine{"", "apple1", "  apple2"}) {
		t.Errorf("list: %q, %q", v, list)
	}
	// Any key takes the list away and leaves the match.
	m = send(t, m, press(tea.KeyLeft))
	if v, list := shownList(t, m); v != "ls 'apple1'" || list != (matchLine{}) {
		t.Errorf("after a key: %q, %q", v, list)
	}
	// No match.
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "ls zz"), tabKey)
	if v, note := lineOf(t, m); v != "ls zz" || note != "No match" {
		t.Errorf("none: %q, note %q", v, note)
	}
}

// listOf is matchList from a window at the first match.
func listOf(ms []compMatch, sel, refused int, program string, width int) matchLine {
	l, _ := matchList(ms, sel, 0, refused, program, width)
	return l
}

// matchList fits the width, says how many more there are, and keeps the match in the line
// in sight.
func TestCompletionMatchListFits(t *testing.T) {
	ms := []compMatch{{name: "alpha", dir: true}, {name: "alphabet"}, {name: "alpha\x1b[31m"}, {name: "alpha-very-long-name.txt"}}
	if got := listOf(ms, 0, 0, "bash", 200); got != (matchLine{"", "alpha/", "  alphabet  alpha?[31m  alpha-very-long-name.txt"}) {
		t.Errorf("wide: %q", got)
	}
	if got := listOf(ms, 1, 0, "bash", 30); got != (matchLine{"alpha/  ", "alphabet", "  +2 more"}) {
		t.Errorf("narrow: %q", got)
	}
	if got := listOf(ms, 2, 2, "sh", 64).String(); got != "alpha/  alphabet  alpha?[31m  +1 more, 2 cannot be typed for sh" {
		t.Errorf("refused: %q", got)
	}
	if got := listOf(ms[3:], 0, 0, "bash", 10); got != (matchLine{"", "alpha….txt", ""}) {
		t.Errorf("cut: %q", got)
	}
	// Past the window: it starts at the match, after a "…".
	if got := listOf(ms, 2, 0, "bash", 30); got != (matchLine{"…  ", "alpha?[31m", "  +1 more"}) {
		t.Errorf("scrolled: %q", got)
	}
	if got := listOf(ms, 3, 0, "bash", 30); got != (matchLine{"…  ", "alpha-very-long-name.txt", ""}) {
		t.Errorf("last: %q", got)
	}
	if got := listOf(ms, 3, 0, "bash", 20); got != (matchLine{"…  ", "alpha-ver…ame.txt", ""}) {
		t.Errorf("last, cut: %q", got)
	}
	// A program name is made safe to draw too.
	if got := listOf(ms[:1], 0, 1, "sh\x1b]0;x\a", 64).String(); got != "alpha/  1 cannot be typed for sh?]0;x?" {
		t.Errorf("hostile program: %q", got)
	}
	wide := append(slices.Clip(ms), compMatch{name: "日本語のファイル.txt"}, compMatch{name: "🎉 party plan.md"}, compMatch{name: "שלום"})
	for w := range 40 {
		for sel := range wide {
			for hint := range wide {
				l, first := matchList(wide, sel, hint, 3, "bash", w)
				if got := l.String(); ansi.StringWidth(got) > w {
					t.Errorf("width %d, match %d: %q", w, sel, got)
				}
				if w >= 30 && (first > sel || l.current == "") {
					t.Errorf("width %d, match %d from %d: first %d, %q", w, sel, hint, first, l)
				}
			}
		}
	}
}

// The window ends at the match when it moves past it, with what fits before, and holds
// while the match stays in it.
func TestCompletionMatchListScrolls(t *testing.T) {
	var ms []compMatch
	for _, n := range []string{"a1", "a2", "a3", "a4", "a5", "a6", "a7", "a8"} {
		ms = append(ms, compMatch{name: n})
	}
	const w = 24 // "…  a3  a4  a5  +3 more" is 22 cells
	l, first := matchList(ms, 4, 0, 0, "bash", w)
	if l != (matchLine{"…  a3  a4  ", "a5", "  +3 more"}) || first != 2 {
		t.Errorf("forward past the window: %q from %d", l, first)
	}
	l, first = matchList(ms, 3, first, 0, "bash", w)
	if l != (matchLine{"…  a3  ", "a4", "  a5  +3 more"}) || first != 2 {
		t.Errorf("back inside it: %q from %d", l, first)
	}
	l, first = matchList(ms, 1, first, 0, "bash", w)
	if l != (matchLine{"a1  ", "a2", "  a3  a4  +4 more"}) || first != 0 {
		t.Errorf("back past it: %q from %d", l, first)
	}
	l, first = matchList(ms, 7, first, 0, "bash", w)
	if l != (matchLine{"…  a4  a5  a6  a7  ", "a8", ""}) || first != 3 {
		t.Errorf("round the end: %q from %d", l, first)
	}
}

func TestCompletionHidden(t *testing.T) {
	dir := t.TempDir()
	emptyFiles(t, dir, ".hidden", "here")
	m := send(t, completeIn(t, "/bin/bash", dir, dir, "ls h"), tabKey)
	if v, _ := lineOf(t, m); v != "ls 'here' " {
		t.Errorf("visible: %q", v)
	}
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "ls ."), tabKey)
	if v, _ := lineOf(t, m); v != "ls '.hidden' " {
		t.Errorf("hidden: %q", v)
	}
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "cd .."), tabKey)
	if v, _ := lineOf(t, m); v != "cd ../" {
		t.Errorf("parent: %q", v)
	}
}

// Hostile names complete to words the shell reads back as the name, and a name the shell
// cannot be given is left out and counted.
func TestCompletionHostileNames(t *testing.T) {
	names := []string{"it's", "new\nline", "bad\xffbyte", "-rf", "$(x)", "a b`c`", "ע\u202eב"}
	for _, shell := range []string{"/bin/bash", "/usr/bin/zsh", "/usr/bin/fish"} {
		q := quoterFor(shell)
		for _, name := range names {
			dir := t.TempDir()
			emptyFiles(t, dir, name, "other")
			typed := "'" + string([]rune(name)[:1]) // Quoted: "$" alone is an expansion
			m := send(t, completeIn(t, shell, dir, dir, "rm "+typed), tabKey)
			v, note := lineOf(t, m)
			word, ok := strings.CutSuffix(strings.TrimPrefix(v, "rm "), " ")
			got, unq := q.unquote(word)
			if !ok || !unq || got != name || note != "" {
				t.Errorf("%s %q: line %q (read back %q, %v), note %q", shell, name, v, got, unq, note)
			}
			if sanitized(v) != v {
				t.Errorf("%s %q: the field would change %q", shell, name, v)
			}
		}
	}
	dir := t.TempDir()
	emptyFiles(t, dir, "new\nline", "newer")
	m := send(t, completeIn(t, "/bin/dash", dir, dir, "ls new"), tabKey)
	if v, _ := lineOf(t, m); v != "ls 'newer' " {
		t.Errorf("dash: %q", v)
	}
	m = send(t, completeIn(t, "/bin/dash", dir, dir, "ls new\\"), tabKey) // "new" and a backslash still to come
	if v, _ := lineOf(t, m); v != "ls 'newer' " {
		t.Errorf("dash after \\: %q", v)
	}
	only := t.TempDir()
	emptyFiles(t, only, "new\nline")
	m = send(t, completeIn(t, "/bin/dash", only, only, "ls new"), tabKey)
	if v, note := lineOf(t, m); v != "ls new" || note != "No match (1 cannot be typed for dash)" {
		t.Errorf("dash refused: %q, %q", v, note)
	}
}

// A result for a line edited, closed or asked again is dropped.
func TestCompletionStaleResults(t *testing.T) {
	dir := t.TempDir()
	emptyFiles(t, dir, "alpha")
	var held []completionMsg
	hold := func(msg tea.Msg) bool {
		if c, ok := msg.(completionMsg); ok {
			held = append(held, c)
			return true
		}
		return false
	}
	m := completeIn(t, "/bin/bash", dir, dir, "ls a")
	m = sendDropping(t, m, tabKey, hold)
	m = typeText(t, m, "l")
	m = send(t, m, held[0])
	if v, _ := lineOf(t, m); v != "ls al" {
		t.Errorf("edited: %q", v)
	}
	// Two Tabs: the first one's result is not the one asked for.
	held = nil
	m = sendDropping(t, m, tabKey, hold)
	m = sendDropping(t, m, tabKey, hold)
	m = send(t, m, held[0])
	if v, _ := lineOf(t, m); v != "ls al" {
		t.Errorf("older: %q", v)
	}
	m = send(t, m, held[1])
	if v, _ := lineOf(t, m); v != "ls 'alpha' " {
		t.Errorf("newer: %q", v)
	}
	// Closed, and opened again on the same line: still not the line it was asked for.
	held = nil
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "ls a"), tabKey) // Fills the line
	m = send(t, m, ctrl('u'))
	m = send(t, m, tea.PasteMsg{Content: "ls a"})
	m = sendDropping(t, m, tabKey, hold)
	m = send(t, m, escKey)
	m = send(t, m, held[0])
	if top(m) != nil || m.cmdDraft.text != "ls a" {
		t.Errorf("closed: top %T, draft %+v", top(m), m.cmdDraft)
	}
	m = send(t, m, key(':'))
	m = send(t, m, held[0])
	if v, _ := lineOf(t, m); v != "ls a" {
		t.Errorf("reopened: %q", v)
	}
}

func TestCompletionCap(t *testing.T) {
	old := completionMax
	completionMax = 5
	t.Cleanup(func() { completionMax = old })
	dir := t.TempDir()
	emptyFiles(t, dir, "a1", "a2", "a3", "a4", "a5", "a6")
	m := send(t, completeIn(t, "/bin/bash", dir, dir, "ls a"), tabKey)
	v, note := lineOf(t, m)
	if v != "ls a" || note != "Over 5 entries: not completed" {
		t.Errorf("over: %q, note %q", v, note)
	}
	completionMax = 6 // Exactly the cap is not over it
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "ls a"), tabKey)
	if v, note := lineOf(t, m); v != "ls a" || note != "6 matches; Tab lists them" {
		t.Errorf("at the cap: %q", v)
	}
}

func TestCompletionHomeAndAbsolute(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	mkdirs(t, home, "docs")
	emptyFiles(t, dir, "alpha")
	t.Setenv("HOME", home)
	m := send(t, completeIn(t, "/bin/bash", dir, dir, "ls ~/do"), tabKey)
	if v, _ := lineOf(t, m); v != "ls ~/docs/" {
		t.Errorf("~/: %q", v)
	}
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "ls ~"), tabKey)
	if v, _ := lineOf(t, m); v != "ls ~/" {
		t.Errorf("~: %q", v)
	}
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "ls ~root"), tabKey)
	if v, note := lineOf(t, m); v != "ls ~root" || !strings.Contains(note, "cannot read this word") {
		t.Errorf("~user: %q, %q", v, note)
	}
	m = send(t, completeIn(t, "/bin/bash", home, home, "ls "+dir+"/al"), tabKey)
	if v, _ := lineOf(t, m); v != "ls "+dir+"/alpha " {
		t.Errorf("absolute: %q", v)
	}
	// Relative below a folder, joined as typed.
	m = send(t, completeIn(t, "/bin/bash", filepath.Dir(dir), home, "ls "+filepath.Base(dir)+"/a"), tabKey)
	if v, _ := lineOf(t, m); v != "ls "+filepath.Base(dir)+"/alpha " {
		t.Errorf("relative: %q", v)
	}
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "ls /no/such/x"), tabKey)
	if _, note := lineOf(t, m); !strings.Contains(note, "no such file") {
		t.Errorf("missing folder: %q", note)
	}
}

func TestCompletionOnTheTrashAndOtherSources(t *testing.T) {
	dir, back := t.TempDir(), t.TempDir()
	emptyFiles(t, back, "alpha")
	t.Setenv("SHELL", "/bin/bash")
	m := newTestModel(t, dir, dir)
	m.leftPane.source, m.leftPane.back = trashSource{}, back
	m = send(t, send(t, m, key(':')), tea.PasteMsg{Content: "ls a"})
	m = send(t, m, tabKey)
	if v, _ := lineOf(t, m); v != "ls 'alpha' " {
		t.Errorf("trash: %q", v)
	}
	other := newTestModel(t, dir, dir)
	other.leftPane.source = fixtureHome()
	other = send(t, send(t, other, key(':')), tea.PasteMsg{Content: "ls a"})
	other = send(t, other, tabKey)
	if v, note := lineOf(t, other); v != "ls a" || !strings.Contains(note, "needs a local folder") || other.rightPane.active {
		t.Errorf("other source: %q, %q, switched %v", v, note, other.rightPane.active)
	}
	other = send(t, other, tea.PasteMsg{Content: " " + back + "/"})
	other = send(t, other, tabKey)
	if v, _ := lineOf(t, other); v != "ls a "+back+"/alpha " {
		t.Errorf("absolute from another source: %q", v)
	}
}

// Tab with no word before the cursor switches panes; inside backquotes it does neither.
func TestCompletionTabWithoutAWord(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	m := send(t, completeIn(t, "/bin/bash", left, right, "ls "), tabKey)
	if v, _ := lineOf(t, m); !m.rightPane.active || v != "ls " {
		t.Errorf("after a blank: right active %v, %q", m.rightPane.active, v)
	}
	m = send(t, completeIn(t, "/bin/bash", left, right, "ls a|"), tabKey)
	if !m.rightPane.active {
		t.Error("after an operator: no switch")
	}
	m = send(t, completeIn(t, "/bin/bash", left, right, "echo `ls a"), tabKey)
	if v, note := lineOf(t, m); m.rightPane.active || v != "echo `ls a" || !strings.Contains(note, "backquotes") {
		t.Errorf("backquotes: right active %v, %q, %q", m.rightPane.active, v, note)
	}
	m = send(t, completeIn(t, "/bin/dash", left, right, "echo $'a"), tabKey)
	if m.rightPane.active || !strings.Contains(cmdline(t, m).note, "$' here") {
		t.Errorf("$' in dash: right active %v", m.rightPane.active)
	}
	// After a word, with quick view on, Tab still completes.
	emptyFiles(t, left, "alpha")
	m = completeIn(t, "/bin/bash", left, right, "")
	m = send(t, m, escKey)
	m = send(t, m, ctrlQ)
	m = send(t, send(t, m, key(':')), tea.PasteMsg{Content: "ls al"})
	m = send(t, m, tabKey)
	if v, _ := lineOf(t, m); v != "ls 'alpha' " {
		t.Errorf("with quick view: %q", v)
	}
}

// The list of matches after the line, which hostile names do not break.
func TestGoldenCmdlineCompletionList(t *testing.T) {
	home := t.TempDir()
	emptyFiles(t, home, "report-2024.txt", "report-2025.txt", "report-draft.md", "report\x1b[2Jx", "reports-archive-with-a-long-name.tar.gz", "report\nnew")
	mkdirs(t, home, "reports")
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/bash")
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, key(':'))
	m = send(t, m, tea.PasteMsg{Content: "less ~/rep"})
	m = send(t, m, tabKey) // Common prefix "report"
	m = send(t, m, tabKey) // Nothing to add
	m = send(t, m, tabKey) // The list, and the first match in the line
	golden.RequireEqual(t, frame(m))
}

// Tab through the matches: the list scrolls to keep the one in the line in sight, and draws
// it in its own style.
func TestGoldenCmdlineCompletionCycle(t *testing.T) {
	home := t.TempDir()
	emptyFiles(t, home, "report-2024.txt", "report-2025.txt", "report-draft.md", "reports-archive-with-a-long-name.tar.gz", "report final.pdf")
	mkdirs(t, home, "reports")
	t.Setenv("HOME", home)
	t.Setenv("SHELL", "/bin/bash")
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, key(':'))
	m = send(t, m, tea.PasteMsg{Content: "less ~/rep"})
	for range 3 + 4 { // The prefix, nothing to add, the list, then on to the fifth match
		m = send(t, m, tabKey)
	}
	c := cmdline(t, m)
	if v := c.input.Value(); v != "less ~/reports/" {
		t.Errorf("line %q", v)
	}
	if _, styled := c.shownNote(&m); !strings.Contains(styled, m.styles.cmdMatch.Render("reports/")) {
		t.Errorf("the match in the line is not highlighted: %q", styled)
	}
	golden.RequireEqual(t, frame(m))
}

func TestCompletionKeepsTheFieldUnchanged(t *testing.T) {
	// A word that ends a quoted prefix: what the field holds is what the shell gets.
	dir := t.TempDir()
	emptyFiles(t, dir, "x y1", "x y2")
	m := send(t, completeIn(t, "/bin/bash", dir, dir, "ls x"), tabKey)
	if v, _ := lineOf(t, m); v != "ls 'x y'" {
		t.Errorf("%q", v)
	}
	if _, err := os.Stat(filepath.Join(dir, "x y1")); err != nil {
		t.Fatal(err)
	}
}

// completeAt opens the command line on dir with shell, types line with the cursor at the
// rune index at, and presses Tab.
func completeAt(t *testing.T, shell, dir, line string, at int) model {
	t.Helper()
	m := completeIn(t, shell, dir, dir, line)
	for range len([]rune(line)) - at {
		m = send(t, m, press(tea.KeyLeft))
	}
	return send(t, m, tabKey)
}

// Only a word that ends at the cursor completes; the rest of the line is never rewritten.
func TestCompletionOnlyAtTheEndOfAWord(t *testing.T) {
	dir := t.TempDir()
	emptyFiles(t, dir, "old.log", "foo bar", "alpha")
	tests := []struct {
		line   string
		at     int
		want   string
		inside bool
	}{
		{line: "rm old.log", at: 4, want: "rm old.log", inside: true},
		{line: "cat 'foo bar' x", at: 7, want: "cat 'foo bar' x", inside: true},
		{line: `cat fo\ bar`, at: 7, want: `cat fo\ bar`, inside: true},
		{line: `cat 'fo`, at: 6, want: `cat 'fo`, inside: true},
		{line: "ls al x", at: 5, want: "ls alpha x"},
		{line: "ls al;echo", at: 5, want: "ls alpha;echo"},
		{line: "ls al|wc", at: 5, want: "ls alpha|wc"},
		{line: "ls al", at: 5, want: "ls alpha "},
		{line: "cat 'fo", at: 7, want: "cat 'foo bar' "},
	}
	for _, shell := range []string{"/bin/bash", "/usr/bin/zsh", "/usr/bin/fish", "/bin/dash"} {
		for _, tt := range tests {
			m := completeAt(t, shell, dir, tt.line, tt.at)
			v, note := lineOf(t, m)
			if v != forShell(shell, tt.want, "alpha") || (note == "Tab completes a word only at its end") != tt.inside || m.rightPane.active {
				t.Errorf("%s %q at %d: %q, note %q, switched %v", shell, tt.line, tt.at, v, note, m.rightPane.active)
			}
		}
	}
}

// An empty or quote-only word never completes to an option; a typed "-" stays as typed.
func TestCompletionNeverMakesAnOption(t *testing.T) {
	dir := t.TempDir()
	emptyFiles(t, dir, "-rf")
	other := t.TempDir()
	mkdirs(t, other, "sub")
	emptyFiles(t, filepath.Join(other, "sub"), "-x")
	for _, shell := range []string{"/bin/bash", "/usr/bin/zsh", "/usr/bin/fish", "/bin/dash"} {
		for line, want := range map[string]string{
			"rm ''":   "rm './-rf' ",
			`rm "`:    "rm './-rf' ",
			"rm -":    "rm -rf ",
			"rm ./":   "rm ./-rf ",
			`rm "-`:   "rm '-rf' ",
			"rm '-r'": "rm '-rf' ",
		} {
			m := completeAt(t, shell, dir, line, len([]rune(line)))
			if v, note := lineOf(t, m); v != forShell(shell, want, "./-rf", "-rf") {
				t.Errorf("%s %q: %q, note %q", shell, line, v, note)
			}
		}
		if v, _ := lineOf(t, completeAt(t, shell, dir, "rm '' -f", 5)); v != "rm './-rf' -f" {
			t.Errorf("%s before an option: %q", shell, v)
		}
		// A folder part: the word is a path, and keeps the "-" of the name.
		if v, _ := lineOf(t, completeAt(t, shell, other, "rm sub/", 7)); v != forShell(shell, "rm sub/-x ", "sub/-x") {
			t.Errorf("%s folder part: %q", shell, v)
		}
	}
}

// A link to a folder completes as a folder; a file or a FIFO named as the folder is refused,
// never waited on.
func TestCompletionLinksAndNonFolders(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "real")
	emptyFiles(t, dir, "plain")
	if err := os.Symlink("real", filepath.Join(dir, "linked")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("plain", filepath.Join(dir, "lfile")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(dir, "pipe"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, shell := range []string{"/bin/bash", "/usr/bin/zsh"} {
		m := completeAt(t, shell, dir, "cd lin", 6)
		if v, _ := lineOf(t, m); v != forShell(shell, "cd linked/", "linked/") {
			t.Errorf("%s link to a folder: %q", shell, v)
		}
		m = completeAt(t, shell, dir, "cat lf", 6)
		if v, _ := lineOf(t, m); v != "cat 'lfile' " {
			t.Errorf("%s link to a file: %q", shell, v)
		}
		for _, line := range []string{"ls pipe/", "ls plain/"} {
			m = completeAt(t, shell, dir, line, len(line))
			if v, note := lineOf(t, m); v != line || !strings.Contains(note, "not a directory") || !strings.HasPrefix(note, "Tab: ") {
				t.Errorf("%s %q: %q, note %q", shell, line, v, note)
			}
		}
	}
	// The note leaves the path out: it is the word on the line.
	long := "/" + strings.Repeat("deep/", 20) + "x/"
	if note := completionError(&os.PathError{Op: "open", Path: long, Err: errors.New("no such file or directory")}); note != "Tab: no such file or directory" {
		t.Errorf("note %q", note)
	}
}

var shiftTabKey = tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift}

// A word typed bare completes bare where every shell reads it as itself, and quoted
// otherwise; a word typed with quotes stays quoted.
func TestCompletionBareWords(t *testing.T) {
	dir := t.TempDir()
	emptyFiles(t, dir, "compress_videos.py", "compression.log", "it's", "résumé.txt", "x=1")
	mkdirs(t, dir, "compressed")
	for _, shell := range []string{"/bin/bash", "/usr/bin/zsh", "/usr/bin/fish", "/bin/dash"} {
		for line, want := range map[string]string{
			"ls ./comp":   "ls ./compress",
			"ls comp":     "ls compress",
			"ls './comp":  "ls './compress'",
			`ls "./comp`:  "ls './compress'",
			`ls .\/comp`:  "ls './compress'",
			"ls it":       `ls 'it'\''s' `,
			"ls ré":       "ls 'résumé.txt' ",
			"ls x":        "ls 'x=1' ",
			"ls ./compre": "ls ./compress",
		} {
			m := completeAt(t, shell, dir, line, len([]rune(line)))
			if v, note := lineOf(t, m); v != forShell(shell, want, "./compress", "compress") {
				t.Errorf("%s %q: %q, note %q", shell, line, v, note)
			}
		}
	}
	// Where the word stands: bare only before what ends it, and in command position only with
	// a "/" (bash and POSIX shells; fish has no aliases of words). zsh: always quoted.
	emptyFiles(t, dir, "ab,cd", "12", "2024")
	tests := []struct {
		line            string
		at              int
		bash, fish, zsh string
	}{
		{line: "echo comp(x)", at: 9, bash: "echo 'compress'(x)", fish: "echo 'compress'(x)", zsh: "echo 'compress'(x)"},
		{line: "cat 1>out", at: 5, bash: "cat '12'>out", fish: "cat '12'>out", zsh: "cat '12'>out"},
		{line: "cat 1<in", at: 5, bash: "cat '12'<in", fish: "cat '12'<in", zsh: "cat '12'<in"},
		{line: "echo {x, ab", at: 11, bash: "echo {x, 'ab,cd' ", fish: "echo {x, 'ab,cd' ", zsh: "echo {x, 'ab,cd' "},
		{line: "comp", at: 4, bash: "'compress'", fish: "compress", zsh: "'compress'"},
		{line: "ls; comp", at: 8, bash: "ls; 'compress'", fish: "ls; compress", zsh: "ls; 'compress'"},
		{line: "sudo comp", at: 9, bash: "sudo 'compress'", fish: "sudo compress", zsh: "sudo 'compress'"},
		{line: "./comp", at: 6, bash: "./compress", fish: "./compress", zsh: "'./compress'"},
		{line: "X=1 ./comp", at: 10, bash: "X=1 ./compress", fish: "X=1 ./compress", zsh: "X=1 './compress'"},
		{line: "ls comp|wc", at: 7, bash: "ls 'compress'|wc", fish: "ls compress|wc", zsh: "ls 'compress'|wc"},
		{line: "ls ./comp|wc", at: 9, bash: "ls ./compress|wc", fish: "ls ./compress|wc", zsh: "ls './compress'|wc"},
		{line: "cat 202&>out", at: 7, bash: "cat '2024'&>out", fish: "cat '2024'&>out", zsh: "cat '2024'&>out"},
		{line: "cat ./202&>out", at: 9, bash: "cat ./2024&>out", fish: "cat './2024'&>out", zsh: "cat './2024'&>out"},
		{line: "ls 202", at: 6, bash: "ls '2024' ", fish: "ls '2024' ", zsh: "ls '2024' "},
	}
	for _, tt := range tests {
		for shell, want := range map[string]string{"/bin/bash": tt.bash, "/bin/dash": tt.bash, "/usr/bin/fish": tt.fish, "/usr/bin/zsh": tt.zsh} {
			if v, note := lineOf(t, completeAt(t, shell, dir, tt.line, tt.at)); v != want {
				t.Errorf("%s %q at %d: %q, note %q", shell, tt.line, tt.at, v, note)
			}
		}
	}
	// A shell Twin does not know gets quotes, as the insert keys do.
	m := completeAt(t, "/usr/bin/nu", dir, "ls ./comp", len("ls ./comp"))
	if v, _ := lineOf(t, m); v != "ls './compress'" {
		t.Errorf("unknown shell: %q", v)
	}
}

// The second Tab on nothing to add puts the first match in the line and lists them; Tab and
// Shift+Tab go through them, round the ends.
func TestCompletionCycle(t *testing.T) {
	dir := t.TempDir()
	emptyFiles(t, dir, "compress_videos.py", "compression.log")
	mkdirs(t, dir, "compressed")
	for _, shell := range []string{"/bin/bash", "/usr/bin/zsh", "/usr/bin/fish", "/bin/dash"} {
		m := completeAt(t, shell, dir, "ls ./compress", len("ls ./compress"))
		if v, note := lineOf(t, m); v != "ls ./compress" || note != "3 matches; Tab lists them" {
			t.Fatalf("%s nothing to add: %q, %q", shell, v, note)
		}
		steps := []struct {
			key  tea.KeyPressMsg
			line string
			list matchLine
		}{
			{tabKey, "ls ./compress_videos.py", matchLine{"", "compress_videos.py", "  compressed/  compression.log"}},
			{tabKey, "ls ./compressed/", matchLine{"compress_videos.py  ", "compressed/", "  compression.log"}},
			{tabKey, "ls ./compression.log", matchLine{"compress_videos.py  compressed/  ", "compression.log", ""}},
			{tabKey, "ls ./compress_videos.py", matchLine{"", "compress_videos.py", "  compressed/  compression.log"}},
			{shiftTabKey, "ls ./compression.log", matchLine{"compress_videos.py  compressed/  ", "compression.log", ""}},
			{shiftTabKey, "ls ./compressed/", matchLine{"compress_videos.py  ", "compressed/", "  compression.log"}},
		}
		for i, st := range steps {
			m = send(t, m, st.key)
			v, list := shownList(t, m)
			if v != forShell(shell, st.line, strings.TrimPrefix(st.line, "ls ")) || list != st.list {
				t.Errorf("%s step %d: %q, %q", shell, i, v, list)
			}
			if c := cmdline(t, m); c.input.Position() != len([]rune(v)) {
				t.Errorf("%s step %d: cursor %d", shell, i, c.input.Position())
			}
		}
		// Typing ends the cycle and adds to the match.
		m = typeText(t, m, "x")
		if v, list := shownList(t, m); v != forShell(shell, "ls ./compressed/x", "./compressed/") || list != (matchLine{}) {
			t.Errorf("%s typed: %q, %q", shell, v, list)
		}
	}
}

// Any key but Tab and Shift+Tab ends the cycle; Tab is then a completion of its own.
func TestCompletionCycleEnds(t *testing.T) {
	dir := t.TempDir()
	emptyFiles(t, dir, "apple1", "apple2")
	start := func() model {
		m := completeAt(t, "/usr/bin/fish", dir, "ls apple", len("ls apple")) // Bare words
		m = send(t, m, tabKey)
		if v, _ := shownList(t, m); v != "ls apple1" {
			t.Fatalf("start: %q", v)
		}
		return m
	}
	// Left and Right leave the line and cursor as the cycle made them, but end it.
	m := send(t, send(t, start(), press(tea.KeyLeft)), press(tea.KeyRight))
	m = send(t, m, tabKey)
	if v, list := shownList(t, m); v != "ls apple1 " || list != (matchLine{}) {
		t.Errorf("after the arrows: %q, %q", v, list)
	}
	// Shift+Tab out of a cycle does nothing.
	m = send(t, m, shiftTabKey)
	if v, note := lineOf(t, m); v != "ls apple1 " || note != "" || m.rightPane.active {
		t.Errorf("Shift+Tab: %q, %q, switched %v", v, note, m.rightPane.active)
	}
	// A paste ends it too.
	m = send(t, start(), tea.PasteMsg{Content: "z"})
	m = send(t, m, shiftTabKey)
	if v, _ := lineOf(t, m); v != "ls apple1z" {
		t.Errorf("after a paste: %q", v)
	}
	// Enter runs the match.
	calls := stubExec(t, nil)
	m = send(t, start(), enterKey)
	if top(m) != nil || len(*calls) != 1 || ranLine((*calls)[0]) != "ls apple1" {
		t.Errorf("Enter: top %T, ran %+v", top(m), *calls)
	}
}

// A name that needs quotes is quoted in the cycle, a bare one is not; a name that starts with
// "-" never becomes an option.
func TestCompletionCycleQuoting(t *testing.T) {
	dir := t.TempDir()
	emptyFiles(t, dir, "x 1", "x2")
	dashes := t.TempDir()
	emptyFiles(t, dashes, "-a", "-b")
	for _, shell := range []string{"/bin/bash", "/usr/bin/zsh", "/usr/bin/fish", "/bin/dash"} {
		m := completeAt(t, shell, dir, "ls x", len("ls x"))
		var got []string
		for range 3 {
			m = send(t, m, tabKey)
			v, _ := lineOf(t, m)
			got = append(got, v)
		}
		if want := []string{"ls 'x 1'", forShell(shell, "ls x2", "x2"), "ls 'x 1'"}; !slices.Equal(got, want) {
			t.Errorf("%s quoted in the cycle: %q", shell, got)
		}
		// A quote-only word: the names get "./" and quotes.
		m = completeAt(t, shell, dashes, "rm ''", len("rm ''"))
		if v, _ := lineOf(t, m); v != "rm './-'" {
			t.Fatalf("%s common prefix of -a, -b: %q", shell, v)
		}
		m = send(t, send(t, m, tabKey), tabKey)
		if v, _ := lineOf(t, m); v != "rm './-a'" {
			t.Errorf("%s quoted, cycling: %q", shell, v)
		}
		m = completeAt(t, shell, dashes, "rm ./-", len("rm ./-"))
		got = nil
		for range 3 {
			m = send(t, m, tabKey)
			v, _ := lineOf(t, m)
			got = append(got, v)
		}
		want := []string{"rm ./-a", "rm ./-b", "rm ./-a"}
		for i := range want {
			want[i] = forShell(shell, want[i], want[i][3:])
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s names with -: %q", shell, got)
		}
	}
}

// A result that comes after the line changed starts no cycle.
func TestCompletionCycleStaleResult(t *testing.T) {
	dir := t.TempDir()
	emptyFiles(t, dir, "apple1", "apple2")
	var held []completionMsg
	hold := func(msg tea.Msg) bool {
		if c, ok := msg.(completionMsg); ok {
			held = append(held, c)
			return true
		}
		return false
	}
	m := completeAt(t, "/bin/bash", dir, "ls apple", len("ls apple")) // Nothing to add
	m = sendDropping(t, m, tabKey, hold)                              // The listing Tab, held
	m = send(t, m, press(tea.KeyLeft))
	m = send(t, m, held[0])
	if v, list := shownList(t, m); v != "ls apple" || list != (matchLine{}) || cmdline(t, m).comp.cycle != nil {
		t.Errorf("stale: %q, %q", v, list)
	}
}

// A cycle on a "~/" word keeps the "~/" in front; one started inside the line replaces only
// the word, and the text after it stays.
func TestCompletionCycleTildeAndMidLine(t *testing.T) {
	home, dir := t.TempDir(), t.TempDir()
	emptyFiles(t, home, "notes1", "notes2", "notes 3")
	emptyFiles(t, dir, "alpha1", "alpha2")
	t.Setenv("HOME", home)
	for _, shell := range []string{"/bin/bash", "/usr/bin/zsh", "/usr/bin/fish"} {
		m := completeAt(t, shell, dir, "cat ~/no", len("cat ~/no"))
		m = send(t, m, tabKey) // Nothing to add after "notes"
		var got []string
		for _, k := range []tea.KeyPressMsg{tabKey, tabKey, shiftTabKey, shiftTabKey} {
			m = send(t, m, k)
			v, _ := lineOf(t, m)
			got = append(got, v)
		}
		// After "~/" the word is never an alias: bare for bash too, never for zsh.
		n1, n2 := "cat ~/notes1", "cat ~/notes2"
		if strings.HasSuffix(shell, "zsh") {
			n1, n2 = "cat ~/'notes1'", "cat ~/'notes2'"
		}
		want := []string{"cat ~/'notes 3'", n1, "cat ~/'notes 3'", n2}
		if !slices.Equal(got, want) {
			t.Errorf("%s ~/: %q", shell, got)
		}

		m = completeAt(t, shell, dir, "ls al| x", len("ls al"))
		m = send(t, m, tabKey) // Nothing to add after "alpha"
		got = nil
		for _, k := range []tea.KeyPressMsg{tabKey, tabKey, tabKey, shiftTabKey} {
			m = send(t, m, k)
			c := cmdline(t, m)
			got = append(got, fmt.Sprintf("%s@%d", c.input.Value(), c.input.Position()))
		}
		a1, a2 := forShell(shell, "alpha1", "alpha1"), forShell(shell, "alpha2", "alpha2")
		want = []string{
			fmt.Sprintf("ls %s| x@%d", a1, 3+len(a1)), fmt.Sprintf("ls %s| x@%d", a2, 3+len(a2)),
			fmt.Sprintf("ls %s| x@%d", a1, 3+len(a1)), fmt.Sprintf("ls %s| x@%d", a2, 3+len(a2)),
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s mid-line: %q", shell, got)
		}
	}
}
