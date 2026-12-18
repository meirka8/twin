package main

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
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
	// A folder gets "/" inside the closed word; typing on adds to its name.
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "cd bi"), tabKey)
	m = typeText(t, m, "x")
	if v, _ := lineOf(t, m); v != "cd 'bin/'x" {
		t.Errorf("folder: %q", v)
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
	if _, note := lineOf(t, m); note != "apple1  apple2" {
		t.Errorf("list: %q", note)
	}
	// Any key takes the list away; Tab again starts over.
	m = send(t, m, press(tea.KeyLeft))
	if _, note := lineOf(t, m); note != "" {
		t.Errorf("note after a key: %q", note)
	}
	// No match.
	m = send(t, completeIn(t, "/bin/bash", dir, dir, "ls zz"), tabKey)
	if v, note := lineOf(t, m); v != "ls zz" || note != "No match" {
		t.Errorf("none: %q, note %q", v, note)
	}
}

// matchList fits the width and says how many more there are.
func TestCompletionMatchListFits(t *testing.T) {
	ms := []compMatch{{name: "alpha", dir: true}, {name: "alphabet"}, {name: "alpha\x1b[31m"}, {name: "alpha-very-long-name.txt"}}
	if got := matchList(ms, 0, "bash", 200); got != "alpha/  alphabet  alpha?[31m  alpha-very-long-name.txt" {
		t.Errorf("wide: %q", got)
	}
	if got := matchList(ms, 0, "bash", 30); got != "alpha/  alphabet  +2 more" {
		t.Errorf("narrow: %q", got)
	}
	if got := matchList(ms, 2, "sh", 64); got != "alpha/  alphabet  alpha?[31m  +1 more, 2 cannot be typed for sh" {
		t.Errorf("refused: %q", got)
	}
	if got := matchList(ms[3:], 0, "bash", 10); got != "alpha….txt" {
		t.Errorf("cut: %q", got)
	}
	for w := range 12 {
		if got := matchList(ms, 3, "bash", w); len([]rune(got)) > w {
			t.Errorf("width %d: %q", w, got)
		}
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
	if v, _ := lineOf(t, m); v != "cd '../'" {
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
	if v, _ := lineOf(t, m); v != "ls ~/'docs/'" {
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
	if v, _ := lineOf(t, m); v != "ls '"+dir+"/alpha' " {
		t.Errorf("absolute: %q", v)
	}
	// Relative below a folder, joined as typed.
	m = send(t, completeIn(t, "/bin/bash", filepath.Dir(dir), home, "ls "+filepath.Base(dir)+"/a"), tabKey)
	if v, _ := lineOf(t, m); v != "ls '"+filepath.Base(dir)+"/alpha' " {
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
	if v, _ := lineOf(t, other); v != "ls a '"+back+"/alpha' " {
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
	m = send(t, m, tabKey) // The list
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
		{line: "ls al x", at: 5, want: "ls 'alpha' x"},
		{line: "ls al;echo", at: 5, want: "ls 'alpha';echo"},
		{line: "ls al|wc", at: 5, want: "ls 'alpha'|wc"},
		{line: "ls al", at: 5, want: "ls 'alpha' "},
		{line: "cat 'fo", at: 7, want: "cat 'foo bar' "},
	}
	for _, shell := range []string{"/bin/bash", "/usr/bin/zsh", "/usr/bin/fish", "/bin/dash"} {
		for _, tt := range tests {
			m := completeAt(t, shell, dir, tt.line, tt.at)
			v, note := lineOf(t, m)
			if v != tt.want || (note == "Tab completes a word only at its end") != tt.inside || m.rightPane.active {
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
			"rm -":    "rm '-rf' ",
			"rm ./":   "rm './-rf' ",
			`rm "-`:   "rm '-rf' ",
			"rm '-r'": "rm '-rf' ",
		} {
			m := completeAt(t, shell, dir, line, len([]rune(line)))
			if v, note := lineOf(t, m); v != want {
				t.Errorf("%s %q: %q, note %q", shell, line, v, note)
			}
		}
		if v, _ := lineOf(t, completeAt(t, shell, dir, "rm '' -f", 5)); v != "rm './-rf' -f" {
			t.Errorf("%s before an option: %q", shell, v)
		}
		// A folder part: the word is a path, and keeps the "-" of the name.
		if v, _ := lineOf(t, completeAt(t, shell, other, "rm sub/", 7)); v != "rm 'sub/-x' " {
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
		if v, _ := lineOf(t, m); v != "cd 'linked/'" {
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
