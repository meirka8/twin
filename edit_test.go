package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// execCall is a program Twin ran in its terminal: its arguments, directory and
// environment (nil for Twin's).
type execCall struct {
	args []string
	dir  string
	env  []string
	// byFD: the program was to start in a folder opened for it (runOptions.dirFile); dir is
	// the folder that descriptor is, read while it was open.
	byFD bool
	// passed are the descriptors given from 3 on (exec.Cmd.ExtraFiles), by what they are.
	passed []string
}

// stubExec makes the programs Twin runs in its terminal call run instead of taking over
// the terminal, and returns the list of what ran. run nil runs nothing and succeeds.
func stubExec(t *testing.T, run func(c *exec.Cmd) error) *[]execCall {
	t.Helper()
	var calls []execCall
	old := execProcess
	execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
		return func() tea.Msg {
			call := execCall{args: slices.Clone(c.Args), dir: c.Dir, env: slices.Clone(c.Env)}
			if strings.HasPrefix(c.Dir, "/proc/self/fd/") {
				target, err := os.Readlink(c.Dir)
				if err != nil {
					t.Errorf("the folder's descriptor is not open: %v", err)
				}
				call.dir, call.byFD = target, true
			}
			for _, f := range c.ExtraFiles {
				target, _ := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
				call.passed = append(call.passed, target)
			}
			calls = append(calls, call)
			var err error
			if run != nil {
				err = run(c)
			}
			return fn(err)
		}
	}
	t.Cleanup(func() { execProcess = old })
	return &calls
}

// setEditor sets $VISUAL and $EDITOR for the test; "" leaves one unset in effect.
func setEditor(t *testing.T, visual, editor string) {
	t.Helper()
	t.Setenv("VISUAL", visual)
	t.Setenv("EDITOR", editor)
}

var (
	editKey    = press(tea.KeyF4)
	newFileKey = tea.KeyPressMsg{Code: tea.KeyF4, Mod: tea.ModShift}
)

func TestEditorCommandOrder(t *testing.T) {
	for _, tt := range []struct {
		visual, editor string
		want           []string
	}{
		{"", "", []string{"vi"}},
		{"", "nano", []string{"nano"}},
		{"code -w", "nano", []string{"code", "-w"}},
		{"  ", "nvim -p", []string{"nvim", "-p"}}, // Blank is as good as unset
	} {
		setEditor(t, tt.visual, tt.editor)
		got, err := editorCommand()
		if err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("VISUAL=%q EDITOR=%q: %q, %v; want %q", tt.visual, tt.editor, got, err, tt.want)
		}
	}
	setEditor(t, "", `vim "unclosed`)
	if _, err := editorCommand(); err == nil || !strings.Contains(err.Error(), "$EDITOR") {
		t.Errorf("an unclosed quote in $EDITOR: %v", err)
	}
}

func TestSplitCommand(t *testing.T) {
	for _, tt := range []struct {
		in   string
		want []string
	}{
		{"vi", []string{"vi"}},
		{"  code   -w\t", []string{"code", "-w"}},
		{`"/opt/My Editor/bin/ed" --wait`, []string{"/opt/My Editor/bin/ed", "--wait"}},
		{`'/opt/My Editor/ed'`, []string{"/opt/My Editor/ed"}},
		{`My\ Editor -x`, []string{"My Editor", "-x"}},
		{`ed "a\"b" "c\d" 'e\f'`, []string{"ed", `a"b`, `c\d`, `e\f`}},
		{`ed a'b c'd`, []string{"ed", "ab cd"}},
		{`ed ""`, []string{"ed", ""}},
		// Nothing is expanded or run: these reach the editor as written.
		{`ed $(touch pwned) $HOME ~ * ; |`, []string{"ed", "$(touch", "pwned)", "$HOME", "~", "*", ";", "|"}},
		{`ed "$(touch pwned)" '$(touch pwned)'`, []string{"ed", "$(touch pwned)", "$(touch pwned)"}},
		{"ed \"\\$HOME\"", []string{"ed", "$HOME"}},
		{"שלום -x", []string{"שלום", "-x"}},
	} {
		got, err := splitCommand(tt.in)
		if err != nil || !slices.Equal(got, tt.want) {
			t.Errorf("splitCommand(%q) = %q, %v; want %q", tt.in, got, err, tt.want)
		}
	}
	for _, bad := range []string{"", "   ", `""`, `ed "a`, `ed 'a`, `ed a\`} {
		if got, err := splitCommand(bad); err == nil {
			t.Errorf("splitCommand(%q) = %q, want an error", bad, got)
		}
	}
}

func TestEditRunsTheEditorOnTheFileThenReloadsBothPanes(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	name := `$(touch pwned) a'b"c`
	writeFiles(t, left, "x", "a", name)
	setEditor(t, "", "true -w --x='y z'")
	calls := stubExec(t, func(*exec.Cmd) error {
		// The editor changed something the panes show.
		writeFiles(t, right, "new", "made-by-editor")
		return nil
	})
	m := cursorTo(t, newTestModel(t, left, right), name)
	m = send(t, m, editKey)

	want := []string{"true", "-w", "--x=y z", filepath.Join(left, name)}
	if len(*calls) != 1 || !slices.Equal((*calls)[0].args, want) || (*calls)[0].dir != left {
		t.Fatalf("ran %+v, want %q in %s", *calls, want, left)
	}
	if !strings.Contains(names(m.rightPane.files), "made-by-editor") {
		t.Errorf("right pane not read again: %s", names(m.rightPane.files))
	}
	if f, _ := m.leftPane.cursorFile(); f.Name != name {
		t.Errorf("cursor on %q after the edit, want %q", f.Name, name)
	}
	if len(m.errLog) > 0 {
		t.Errorf("log: %+v", m.errLog)
	}
	// Alt+E is the same action.
	m = send(t, m, alt('e'))
	if len(*calls) != 2 {
		t.Errorf("Alt+E ran %d programs in all, want 2", len(*calls))
	}
}

// A file name is one argument of the editor, whatever it holds: no shell reads it.
func TestEditPassesTheNameAsItIs(t *testing.T) {
	dir := realDir(t, t.TempDir())
	name := "$(touch pwned); touch pwned2 `touch pwned3`"
	writeFiles(t, dir, "x", name)
	setEditor(t, "", "touch") // Runs for real: touches the file itself, nothing else
	stubExec(t, func(c *exec.Cmd) error { return c.Run() })
	m := cursorTo(t, newTestModel(t, dir, dir), name)
	m = send(t, m, editKey)
	if len(m.errLog) > 0 {
		t.Fatalf("log: %+v", m.errLog)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != name {
		var got []string
		for _, e := range entries {
			got = append(got, e.Name())
		}
		t.Errorf("the directory holds %q, want only %q", got, name)
	}
}

func TestEditReportsTheEditorsFailure(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")

	// It ran and failed: reported, and the panes are read again all the same.
	setEditor(t, "false", "")
	stubExec(t, func(c *exec.Cmd) error {
		writeFiles(t, dir, "x", "b")
		return c.Run()
	})
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	m = send(t, m, editKey)
	assertLog(t, m, "Edit a: false: exit status 1")
	if !strings.Contains(names(m.leftPane.files), "b") {
		t.Errorf("not read again after the editor failed: %s", names(m.leftPane.files))
	}

	// Not found: reported without taking over the terminal.
	setEditor(t, "", "twin-no-such-editor --wait")
	calls := stubExec(t, nil)
	m = send(t, m, editKey)
	assertLog(t, m, `"twin-no-such-editor": executable file not found`)
	if len(*calls) != 0 {
		t.Errorf("ran %+v", *calls)
	}

	// A quote left open in the variable.
	setEditor(t, "", `vim "`)
	m = send(t, m, editKey)
	assertLog(t, m, "Edit: $EDITOR:")
	if len(*calls) != 0 {
		t.Errorf("ran %+v", *calls)
	}
}

func TestEditRefusesFoldersTheTrashAndOtherSources(t *testing.T) {
	setEditor(t, "", "true")
	calls := stubExec(t, nil)
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0755); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)
	for _, name := range []string{"..", "sub"} {
		m = send(t, cursorTo(t, m, name), editKey)
	}
	if len(*calls) != 0 || m.toast != "" {
		t.Errorf("on a folder: ran %+v, toast %q", *calls, m.toast)
	}

	mem := &memSource{files: map[string]string{"/docs/a.txt": "x"}}
	m = cursorTo(t, load(t, m, false, mem, "/docs"), "a.txt")
	m = send(t, m, editKey)
	assertLog(t, m, "Edit works on the local filesystem only")

	_, _, _, m = trashBrowser(t, "gone.txt")
	m = send(t, cursorTo(t, m, "gone.txt"), editKey)
	assertLog(t, m, "Edit: "+errTrashReadOnly.Error())
	m = send(t, m, newFileKey)
	assertLog(t, m, "New File: "+errTrashReadOnly.Error())
	if top(m) != nil {
		t.Errorf("%T opened in the trash", top(m))
	}
	if len(*calls) != 0 {
		t.Errorf("ran %+v", *calls)
	}
}

// A FIFO or a device is refused before Twin steps aside: an editor would hang on it.
func TestEditRefusesWhatIsNotARegularFile(t *testing.T) {
	dir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(dir, "pipe"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/zero", filepath.Join(dir, "zero")); err != nil {
		t.Fatal(err)
	}
	setEditor(t, "", "true")
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, dir)
	for _, name := range []string{"pipe", "zero"} {
		m = send(t, cursorTo(t, m, name), editKey)
		assertLog(t, m, "Edit: "+name+" is not a regular file")
	}
	if len(*calls) != 0 {
		t.Errorf("ran %+v", *calls)
	}
}

func TestNewFileCreatesAndEditsIt(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "z")
	setEditor(t, "", "true")
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, dir)
	m = send(t, m, newFileKey)
	if _, ok := top(m).(inputModal); !ok {
		t.Fatalf("Shift+F4 opened %T", top(m))
	}
	m = send(t, typeText(t, m, "notes été.txt"), press(tea.KeyEnter))
	path := filepath.Join(dir, "notes été.txt")
	if got := readFile(t, path); got != "" {
		t.Errorf("new file holds %q", got)
	}
	if len(*calls) != 1 || !slices.Equal((*calls)[0].args, []string{"true", path}) {
		t.Errorf("ran %+v", *calls)
	}
	if f, _ := m.leftPane.cursorFile(); f.Path != path {
		t.Errorf("cursor on %q, want the new file", f.Path)
	}
	if f, _ := m.rightPane.cursorFile(); f.Path == path {
		t.Error("the other pane's cursor moved to the new file")
	}
	if len(m.errLog) > 0 {
		t.Errorf("log: %+v", m.errLog)
	}

	// Nothing typed: nothing made.
	m = send(t, send(t, m, newFileKey), press(tea.KeyEnter))
	// A name that is not one is refused where it is typed.
	m = send(t, typeText(t, send(t, m, newFileKey), "a/b"), press(tea.KeyEnter))
	assertLog(t, m, `New File: "a/b" is not a file name`)
	if len(*calls) != 1 {
		t.Errorf("ran %+v", *calls)
	}
}

func TestNewFileNeverReplaces(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "keep me", "a")
	if err := os.Symlink(filepath.Join(dir, "target"), filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	setEditor(t, "", "true")
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, dir)

	// A file of that name.
	m = send(t, typeText(t, send(t, m, newFileKey), "a"), press(tea.KeyEnter))
	assertLog(t, m, "New File: a already exists; nothing was replaced")
	if got := readFile(t, filepath.Join(dir, "a")); got != "keep me" {
		t.Errorf("a holds %q", got)
	}
	// A broken symlink of that name is not followed.
	m = send(t, typeText(t, send(t, m, newFileKey), "dangling"), press(tea.KeyEnter))
	assertLog(t, m, "New File: dangling already exists")
	if _, err := os.Lstat(filepath.Join(dir, "target")); err == nil {
		t.Error("the symlink's target was created")
	}
	// A name that appears while it is typed.
	m = typeText(t, send(t, m, newFileKey), "late")
	writeFiles(t, dir, "theirs", "late")
	m = send(t, m, press(tea.KeyEnter))
	assertLog(t, m, "New File: late already exists")
	if got := readFile(t, filepath.Join(dir, "late")); got != "theirs" {
		t.Errorf("late holds %q", got)
	}
	if len(*calls) != 0 {
		t.Errorf("the editor ran on a file not made: %+v", *calls)
	}
}

func TestEditKeysFromTheConfig(t *testing.T) {
	_, actions, err := loadConfig(writeConfig(t, "[keys]\nedit = [\"ctrl+e\"]\nnew_file = [\"alt+shift+e\", \"f4\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.setActions(actions)
	if got := m.keymap["ctrl+e"].name; got != "edit" {
		t.Errorf("ctrl+e runs %q", got)
	}
	if got := m.keymap["f4"].name; got != "new_file" {
		t.Errorf("f4 runs %q", got)
	}
	if _, ok := m.keymap["alt+e"]; ok {
		t.Error("alt+e still runs edit")
	}
	if _, ok := m.keymap["shift+f4"]; ok {
		t.Error("shift+f4 still runs new_file")
	}
}
