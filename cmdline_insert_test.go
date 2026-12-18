package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

var (
	altEnter = tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt}
	ctrlX    = ctrl('x')
)

// withShell makes program the shell of m's command line.
func withShell(m model, program string) model {
	m.cfg.Shell.Program = &program
	return m
}

// lineOf is the open command line's text and cursor.
func lineAndCursor(t *testing.T, m model) (string, int) {
	t.Helper()
	c := cmdline(t, m)
	return c.input.Value(), c.input.Position()
}

// selectNamed selects the left pane's entries called names, with Insert.
func selectNamed(t *testing.T, m model, names ...string) model {
	t.Helper()
	for _, n := range names {
		m = send(t, cursorTo(t, m, n), press(tea.KeyInsert))
	}
	return m
}

func TestAltEnterInsertsTheTargetsNames(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	writeFiles(t, dir, "x", "a b", "it's", "plain")
	m := withShell(newTestModel(t, dir, other), "/bin/bash")
	// The line closed: Alt+Enter opens it and types the name under the cursor.
	m = send(t, cursorTo(t, m, "a b"), altEnter)
	if v, pos := lineAndCursor(t, m); v != "'a b'" || pos != 5 {
		t.Errorf("line %q, cursor %d", v, pos)
	}
	// In the line: a space before the next one; the selection, in listing order.
	m = send(t, m, escKey)
	m = selectNamed(t, m, "plain", "it's")
	m = send(t, m, key(':'))
	m = send(t, m, ctrl('u'))
	m = typeText(t, m, "ls")
	m = send(t, m, altEnter)
	if v, _ := lineAndCursor(t, m); v != `ls 'it'\''s' 'plain'` {
		t.Errorf("line %q", v)
	}
}

func TestInsertSpacing(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "f")
	m := cursorTo(t, withShell(newTestModel(t, dir, dir), "/bin/bash"), "f")
	for _, tt := range []struct {
		line   string
		cursor int
		want   string
		at     int
	}{
		{"", 0, "'f'", 3},
		{"ls ", 3, "ls 'f'", 6},
		{"ls", 2, "ls 'f'", 6},
		{"cat > out", 3, "cat 'f' > out", 7},  // Before a blank: no space after
		{"cat >out", 4, "cat 'f' >out", 8},    // Before text: a space after, the cursor past it
		{"ls ~/é", 3, "ls 'f' ~/é", 7},        // Runes, not bytes
		{"echo -- x", 8, "echo -- 'f' x", 12}, // In the middle
	} {
		m.cmdDraft = cmdDraft{text: tt.line, cursor: tt.cursor}
		got := send(t, m, altEnter)
		if v, pos := lineAndCursor(t, got); v != tt.want || pos != tt.at {
			t.Errorf("%q at %d: line %q, cursor %d; want %q, %d", tt.line, tt.cursor, v, pos, tt.want, tt.at)
		}
	}
}

// Inside a quote, after a backslash or a dollar, nothing is typed and the line says why.
func TestInsertRefusedInsideAQuote(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "f")
	m := cursorTo(t, withShell(newTestModel(t, dir, dir), "/bin/bash"), "f")
	for _, line := range []string{`echo 'x`, `echo "x`, `echo \`, `echo $`, "echo `x", `echo $'a`} {
		m.cmdDraft = cmdDraft{text: line, cursor: len([]rune(line))}
		got := send(t, m, altEnter)
		c := cmdline(t, got)
		if c.input.Value() != line || !strings.HasPrefix(c.note, "The cursor is") || !strings.HasSuffix(c.note, "; nothing typed") {
			t.Errorf("%q: line %q, note %q", line, c.input.Value(), c.note)
		}
		// The note goes with the next key.
		if c := cmdline(t, send(t, got, press(tea.KeyLeft))); c.note != "" {
			t.Errorf("%q: note %q after a key", line, c.note)
		}
	}
}

// Names that hold what a shell would read are typed so that the shell reads the bytes of
// the name: checked by running the line in bash and fish where they are installed.
func TestInsertHostileNames(t *testing.T) {
	dir := t.TempDir()
	hostile := []string{"it's", "a\nb", "$(touch pwned)", "-rf", "x\xffy", "`id`", "tab\there", "\u202eevil"}
	writeFiles(t, dir, "x", hostile...)
	_, noBash := exec.LookPath("bash")
	_, noFish := exec.LookPath("fish")
	if noBash != nil && noFish != nil {
		t.Skip("neither bash nor fish is installed")
	}
	for _, sh := range []string{"bash", "fish"} {
		path, err := exec.LookPath(sh)
		if err != nil {
			t.Logf("%s not installed", sh)
			continue
		}
		m := withShell(newTestModel(t, dir, dir), path)
		m = selectNamed(t, m, hostile...)
		m.cmdDraft = cmdDraft{text: "printf '%s\\0'", cursor: len("printf '%s\\0'")}
		m = send(t, m, altEnter)
		line, _ := lineAndCursor(t, m)
		if sanitized(line) != line {
			t.Fatalf("%s: the field would change %q", sh, line)
		}
		cmd := exec.Command(path, "-c", line)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "HOME="+t.TempDir(), "XDG_CONFIG_HOME="+t.TempDir())
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("%s %q: %v", sh, line, err)
		}
		got := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
		var want []string
		for _, f := range m.leftPane.files { // Listing order
			for _, h := range hostile {
				if f.Name == h {
					want = append(want, map[bool]string{true: "./" + h, false: h}[strings.HasPrefix(h, "-")])
				}
			}
		}
		if strings.Join(got, "|") != strings.Join(want, "|") {
			t.Errorf("%s ran %q: got %q, want %q", sh, line, got, want)
		}
		if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
			t.Fatalf("%s ran a command substitution", sh)
		}
	}
}

// A shell with no escapes cannot be given a name that needs them: nothing is typed, and the
// quoter's reason is shown and logged.
func TestInsertRefusedForSh(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "ok", "x\xffy")
	m := withShell(newTestModel(t, dir, dir), "/bin/sh")
	m = selectNamed(t, m, "ok", "x\xffy")
	m.cmdDraft = cmdDraft{text: "ls", cursor: 2}
	m = send(t, m, altEnter)
	c := cmdline(t, m)
	if c.input.Value() != "ls" || !strings.Contains(c.note, "cannot be typed for sh") {
		t.Errorf("line %q, note %q", c.input.Value(), c.note)
	}
	if len(m.errLog) == 0 || !strings.Contains(m.errLog[len(m.errLog)-1].text, "[[menu]]") {
		t.Errorf("log %+v", m.errLog)
	}
	if m.toast != "" {
		t.Errorf("toast %q", m.toast)
	}
	// A name sh can take is typed, "./" before a leading "-".
	writeFiles(t, dir, "x", "-n")
	dash := withShell(newTestModel(t, dir, dir), "/bin/sh")
	dash.cmdDraft = cmdDraft{text: "ls", cursor: 2}
	dash = send(t, cursorTo(t, dash, "-n"), altEnter)
	if v, _ := lineAndCursor(t, dash); v != "ls './-n'" {
		t.Errorf("line %q", v)
	}
}

func TestInsertOnParentAndLostSelection(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	mkdirs(t, filepath.Dir(dir), "d")
	writeFiles(t, dir, "x", "f", "g")
	m := withShell(newTestModel(t, dir, dir), "/bin/bash")
	m.leftPane.cursor = 0 // ".."
	got := send(t, m, altEnter)
	if c := cmdline(t, got); c.input.Value() != "" || !strings.Contains(c.note, "..") {
		t.Errorf("line %q, note %q", c.input.Value(), c.note)
	}
	got = send(t, send(t, m, ctrlX), key('n'))
	if c := cmdline(t, got); c.input.Value() != "" || !strings.Contains(c.note, "..") {
		t.Errorf("n: line %q, note %q", c.input.Value(), c.note)
	}
	lost := selectNamed(t, m, "f")
	lost.leftPane.selectionLost = true
	got = send(t, lost, altEnter)
	if c := cmdline(t, got); c.input.Value() != "" || !strings.Contains(c.note, "select again") {
		t.Errorf("lost: line %q, note %q", c.input.Value(), c.note)
	}
	// A selected entry the filter hides is left out, and the line says so.
	hidden := selectNamed(t, withShell(newTestModel(t, dir, dir), "/bin/bash"), "f", "g") // A selection map of its own
	hidden.leftPane.filter.SetValue("g")
	hidden.leftPane.arrange()
	got = send(t, hidden, altEnter)
	if c := cmdline(t, got); c.input.Value() != "'g'" || !strings.Contains(c.note, "left out") {
		t.Errorf("hidden: line %q, note %q", c.input.Value(), c.note)
	}
}

func TestInsertMenu(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	m := cursorTo(t, withShell(newTestModel(t, dir, other), "/bin/bash"), "b")
	m = selectNamed(t, m, "a")
	m = cursorTo(t, m, "b")
	q := quoterFor("bash")
	quoted := func(s string) string {
		out, err := q.quote(s, true)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	for _, tt := range []struct {
		key  tea.KeyPressMsg
		want string
	}{
		{key('p'), quoted(dir)},
		{key('P'), quoted(other)},
		{ctrl('p'), quoted(other)},
		{key('t'), "'a'"},
		{key('T'), quoted(filepath.Join(dir, "a"))},
		{key('n'), "'b'"},
	} {
		// From the panes, Ctrl+X opens the line and the menu over it.
		got := send(t, m, ctrlX)
		if _, ok := top(got).(insertMenu); !ok {
			t.Fatalf("top %T", top(got))
		}
		got = send(t, got, tt.key)
		if v, _ := lineAndCursor(t, got); v != tt.want {
			t.Errorf("%s: line %q, want %q", tt.key, v, tt.want)
		}
		if len(got.modals) != 1 {
			t.Errorf("%s: %d dialogs open", tt.key, len(got.modals))
		}
	}
	// In the line, Ctrl+X opens it too; Esc closes it and leaves the line as it was, and so
	// does Ctrl+X again. Another key does nothing.
	got := typeText(t, send(t, m, key(':')), "echo ")
	for _, closing := range []tea.KeyPressMsg{escKey, ctrlX} {
		menu := send(t, got, ctrlX)
		menu = send(t, menu, key('z'))
		if _, ok := top(menu).(insertMenu); !ok {
			t.Fatalf("z closed the menu: top %T", top(menu))
		}
		back := send(t, menu, closing)
		if v, pos := lineAndCursor(t, back); v != "echo " || pos != 5 || len(back.modals) != 1 {
			t.Errorf("after %s: line %q at %d, %d dialogs", closing, v, pos, len(back.modals))
		}
	}
	// The menu holds a toast as the line does.
	held := send(t, got, ctrlX)
	if !held.cmdlineOnTop() {
		t.Error("the menu does not hold toasts")
	}
}

// The palette's insert actions open the line and type.
func TestInsertPaletteActions(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	writeFiles(t, dir, "x", "f")
	m := cursorTo(t, withShell(newTestModel(t, dir, other), "/bin/zsh"), "f")
	q := quoterFor("zsh")
	for name, want := range map[string]string{
		"insert_dir":       dir,
		"insert_other_dir": other,
		"insert_paths":     filepath.Join(dir, "f"),
	} {
		got := runAction(t, m, name)
		w, _ := q.quote(want, true)
		if v, _ := lineAndCursor(t, got); v != w {
			t.Errorf("%s: line %q, want %q", name, v, w)
		}
	}
}

// On the trash and search results the names are full paths; a folder is the one the pane
// came from. Any other source is refused.
func TestInsertOnTrashAndSearch(t *testing.T) {
	trash, dir, _, m := trashBrowser(t, "doc")
	m = withShell(m, "/bin/bash")
	m.leftPane.back = dir
	m = cursorTo(t, m, "doc")
	m = send(t, m, altEnter)
	v, _ := lineAndCursor(t, m)
	if !strings.HasPrefix(v, "'"+filepath.Join(trash, "files")) {
		t.Errorf("trash: line %q", v)
	}
	m = send(t, m, ctrlX)
	m = send(t, m, key('p'))
	if v2, _ := lineAndCursor(t, m); v2 != v+" '"+dir+"'" {
		t.Errorf("trash folder: line %q", v2)
	}

	root := t.TempDir()
	mkdirs(t, root, "sub")
	writeFiles(t, filepath.Join(root, "sub"), "x", "needle.txt")
	s := withShell(newTestModel(t, root, root), "/bin/bash")
	s = findFor(t, s, "needle")
	s = resultTo(t, s, filepath.Join("sub", "needle.txt"))
	s = send(t, s, altEnter)
	if v, _ := lineAndCursor(t, s); v != "'"+filepath.Join(root, "sub", "needle.txt")+"'" {
		t.Errorf("search: line %q", v)
	}

	other := withShell(newTestModel(t, root, root), "/bin/bash")
	other.leftPane.source = fixtureHome()
	other = send(t, other, altEnter)
	if c := cmdline(t, other); c.input.Value() != "" || !strings.Contains(c.note, "local filesystem only") {
		t.Errorf("other source: line %q, note %q", c.input.Value(), c.note)
	}
	// The other pane's folder on another source too.
	other = withShell(newTestModel(t, root, root), "/bin/bash")
	other.rightPane.source = fixtureHome()
	other = send(t, send(t, other, ctrlX), key('P'))
	if c := cmdline(t, other); c.input.Value() != "" || !strings.Contains(c.note, "local filesystem only") {
		t.Errorf("other pane on another source: line %q, note %q", c.input.Value(), c.note)
	}
}

// A key the config gives an insert action inserts inside the line too.
func TestInsertKeysFollowTheConfig(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "f")
	m := cursorTo(t, withShell(newTestModel(t, dir, dir), "/bin/bash"), "f")
	actions := defaultActions()
	for i := range actions {
		if actions[i].name == "insert_dir" {
			actions[i].keys = []string{"alt+p"}
		}
		if actions[i].name == "copy_path" {
			actions[i].keys = nil
		}
	}
	m.setActions(actions)
	m = send(t, send(t, m, key(':')), alt('p'))
	if v, _ := lineAndCursor(t, m); !bytes.Equal([]byte(v), []byte("'"+dir+"'")) {
		t.Errorf("line %q", v)
	}
}

// After an unquoted "=" the path joins on as the value: the shell assigns it, never runs it.
func TestInsertAfterEqualsAssigns(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not installed")
	}
	dir := t.TempDir()
	writeFiles(t, dir, "#!/bin/sh\ntouch ran\n", "script")
	if err := os.Chmod(filepath.Join(dir, "script"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := cursorTo(t, withShell(newTestModel(t, dir, dir), bash), "script")
	m.cmdDraft = cmdDraft{text: "X=", cursor: 2}
	m = send(t, send(t, m, ctrlX), key('T'))
	line, _ := lineAndCursor(t, m)
	if want := "X='" + filepath.Join(dir, "script") + "'"; line != want {
		t.Fatalf("line %q, want %q", line, want)
	}
	cmd := exec.Command(bash, "--norc", "-c", line+`; printf %s "$X"`)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil || string(out) != filepath.Join(dir, "script") {
		t.Errorf("ran %q: %q, %v", line, out, err)
	}
	if _, err := os.Stat(filepath.Join(dir, "ran")); err == nil {
		t.Error("the inserted path ran")
	}
}

// Inside a word nothing is typed: the word would be split in two.
func TestInsertRefusedInsideAWord(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "f")
	m := cursorTo(t, withShell(newTestModel(t, dir, dir), "/bin/bash"), "f")
	m.cmdDraft = cmdDraft{text: "rm abcdef", cursor: 6}
	m = send(t, m, altEnter)
	if c := cmdline(t, m); c.input.Value() != "rm abcdef" || !strings.Contains(c.note, "inside a word") {
		t.Errorf("line %q, note %q", c.input.Value(), c.note)
	}
}

// Tab moves the line to the other pane: the names come from it then.
func TestInsertAfterTab(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeFiles(t, left, "x", "left-file")
	writeFiles(t, right, "x", "right-file")
	m := withShell(newTestModel(t, left, right), "/bin/bash")
	m.rightPane.cursor = 1
	m = send(t, send(t, m, key(':')), press(tea.KeyTab))
	m = send(t, m, altEnter)
	if v, _ := lineAndCursor(t, m); v != "'right-file'" {
		t.Errorf("line %q", v)
	}
	m = send(t, send(t, m, ctrlX), key('P'))
	if v, _ := lineAndCursor(t, m); v != "'right-file' '"+left+"'" {
		t.Errorf("line %q", v)
	}
}

// A paste while the menu is open closes it and goes into the line; a click does nothing.
func TestInsertMenuPasteAndClick(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	m := withShell(newTestModel(t, dir, dir), "/bin/bash")
	m = send(t, typeText(t, send(t, m, key(':')), "ls "), ctrlX)
	clicked := send(t, m, clickAt(5, 3, 0))
	if _, ok := top(clicked).(insertMenu); !ok || clicked.leftPane.cursor != m.leftPane.cursor {
		t.Errorf("a click: top %T, cursor %d", top(clicked), clicked.leftPane.cursor)
	}
	m = send(t, m, tea.PasteMsg{Content: "-la"})
	if v, pos := lineAndCursor(t, m); v != "ls -la" || pos != 6 || len(m.modals) != 1 {
		t.Errorf("line %q at %d, %d dialogs", v, pos, len(m.modals))
	}
}

// A key the line edits with stays an editing key there, whatever action the config gives it.
func TestInsertKeyNeverTakesAnEditingKey(t *testing.T) {
	dir := t.TempDir()
	m := withShell(newTestModel(t, dir, dir), "/bin/bash")
	actions := defaultActions()
	for i := range actions {
		if actions[i].name == "insert_dir" {
			actions[i].keys = []string{"ctrl+u"}
		}
	}
	m.setActions(actions)
	m = send(t, typeText(t, send(t, m, key(':')), "echo x"), ctrl('u'))
	if v, _ := lineAndCursor(t, m); v != "" {
		t.Errorf("Ctrl+U left %q", v)
	}
}

// fit scrolls the text to a field made narrower by a note: the note stays in sight.
func TestCmdlineFitScrollsTheText(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	m = send(t, m, key(':'))
	m = send(t, m, tea.PasteMsg{Content: strings.Repeat("x", 100)})
	c := cmdline(t, m)
	c.note = "a note"
	c.fit(&m)
	if w := ansi.StringWidth(c.input.View()); w > c.fieldWidth(&m)+1 {
		t.Errorf("the field draws %d cells in %d", w, c.fieldWidth(&m))
	}
	if !strings.Contains(ansi.Strip(c.statusView(&m)), "a note") {
		t.Errorf("no note in %q", ansi.Strip(c.statusView(&m)))
	}
}
