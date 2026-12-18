package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

var (
	ctrlUp   = tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModCtrl}
	ctrlDown = tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModCtrl}
	enterKy  = press(tea.KeyEnter)
	escKey   = press(tea.KeyEscape)
)

// ranLine is the line a command ran: in TWIN_LINE, or in the argv for an unknown shell.
func ranLine(c execCall) string {
	for _, kv := range c.env {
		if v, ok := strings.CutPrefix(kv, cmdLineVar+"="); ok {
			return v
		}
	}
	return ""
}

// cmdline is the open command line of m, failing the test when there is none.
func cmdline(t *testing.T, m model) cmdlineModal {
	t.Helper()
	c, ok := top(m).(cmdlineModal)
	if !ok {
		t.Fatalf("no command line: top is %T", top(m))
	}
	return c
}

// runLine opens the command line with ":", types line and presses Enter.
func runLine(t *testing.T, m model, line string) model {
	t.Helper()
	m = send(t, m, key(':'))
	cmdline(t, m)
	m = send(t, m, tea.PasteMsg{Content: line})
	return sendDropping(t, m, enterKy, keepToasts)
}

func TestColonOpensTheCommandLineOnlyWithAnEmptySearch(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a:b", "abc")
	m := newTestModel(t, dir, dir)
	opened := send(t, m, key(':'))
	if c := cmdline(t, opened); c.input.Value() != "" {
		t.Errorf("the line opened with %q", c.input.Value())
	}
	// With the quick search typed, ":" types into it.
	searching := typeText(t, m, "a:")
	if top(searching) != nil || searching.activePane().search.Value() != "a:" {
		t.Fatalf("top %T, search %q", top(searching), searching.activePane().search.Value())
	}
	// Alt+X opens it whatever the search holds.
	cmdline(t, send(t, searching, alt('x')))
}

// While the line is open, keys of actions do nothing but edit it: F8 does not trash, Delete
// and Ctrl+W edit the text, Ctrl+T opens no tab, an F-key does nothing.
func TestCommandLineKeepsActionKeysFromThePanes(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "keep")
	m := cursorTo(t, newTestModel(t, dir, t.TempDir()), "keep")
	m = send(t, m, alt('x'))
	m = typeText(t, m, "echo one two")
	for _, k := range []tea.KeyPressMsg{trashKey, delKey, press(tea.KeyF5), ctrl('t'), ctrl('o'), alt('d'), ctrl('p'), press(tea.KeyUp)} {
		m = send(t, m, k)
	}
	if v := cmdline(t, m).input.Value(); v != "echo one two" {
		t.Errorf("the line is %q", v)
	}
	m = send(t, m, ctrl('w'))
	m = send(t, m, press(tea.KeyLeft))
	m = send(t, m, press(tea.KeyDelete))
	if v := cmdline(t, m).input.Value(); v != "echo one" {
		t.Errorf("after Ctrl+W, Left, Delete the line is %q", v)
	}
	if _, err := os.Stat(filepath.Join(dir, "keep")); err != nil || len(m.jobs.list()) != 0 || len(m.tabs[sideLeft].saved) != 0 {
		t.Errorf("an action ran: %v, jobs %v, tabs %d", err, m.jobs.list(), len(m.tabs[sideLeft].saved))
	}
}

func TestCommandLineRunsTheLineInTheShell(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	t.Setenv("SHELL", "/bin/bash")
	t.Setenv("CDPATH", "/somewhere")
	t.Setenv(cmdEnvVar, "0")
	calls := stubExec(t, func(*exec.Cmd) error {
		writeFiles(t, left, "y", "made-left")
		writeFiles(t, right, "y", "made-right")
		return nil
	})
	m := newTestModel(t, left, right)
	m = runLine(t, m, "ls | wc -l")
	if len(*calls) != 1 {
		t.Fatalf("ran %+v", *calls)
	}
	c := (*calls)[0]
	want := []string{"/bin/sh", "-c", cmdPauseScript, "twin-cmd", "/bin/bash", "-i", "+m", "-c", cmdBashScript}
	if !slices.Equal(c.args, want) || c.dir != left || !c.byFD || !slices.Equal(c.passed, []string{left}) {
		t.Errorf("ran %q in %s (by descriptor %v), want %q in %s", c.args, c.dir, c.byFD, want, left)
	}
	if envCount(c.env, cmdEnvVar+"=") != 1 || !slices.Contains(c.env, cmdEnvVar+"=1") || envCount(c.env, "CDPATH=") != 0 ||
		!slices.Contains(c.env, "PWD="+left) || !slices.Contains(c.env, shellLevelVar+"=1") ||
		ranLine(c) != "ls | wc -l" || !slices.Contains(c.env, cmdDirVar+"="+left) {
		t.Errorf("environment %q", c.env)
	}
	if !strings.Contains(names(m.leftPane.files), "made-left") || !strings.Contains(names(m.rightPane.files), "made-right") {
		t.Errorf("panes not read again: %s | %s", names(m.leftPane.files), names(m.rightPane.files))
	}
	if top(m) != nil || m.cmdDraft != (cmdDraft{}) {
		t.Errorf("top %T, draft %+v", top(m), m.cmdDraft)
	}
	if h := m.cmdHistory.entries(); !slices.Equal(h, []string{"ls | wc -l"}) {
		t.Errorf("history %q", h)
	}
	// Opened again, the line is empty.
	if v := cmdline(t, send(t, m, key(':'))).input.Value(); v != "" {
		t.Errorf("the line opened again with %q", v)
	}
}

func TestCommandLineArgvByShell(t *testing.T) {
	for _, tt := range []struct {
		program string
		pause   bool
		want    []string
	}{
		{"/usr/bin/zsh", false, []string{"/usr/bin/zsh", "-i", "+m", "-c", cmdBashScript}},
		{"dash", false, []string{"dash", "-i", "+m", "-c", cmdPOSIXScript}},
		{"/usr/bin/fish", false, []string{"/usr/bin/fish", "-i", "-c", cmdFishScript}},
		{"/opt/bin/xonsh", false, []string{"/opt/bin/xonsh", "-c", "x"}},
		{"/opt/bin/xonsh", true, []string{"/bin/sh", "-c", cmdPauseScript, "twin-cmd", "/opt/bin/xonsh", "-c", "x"}},
	} {
		if got := cmdArgv(tt.program, "x", tt.pause); !slices.Equal(got, tt.want) {
			t.Errorf("%s, pause %v: %q, want %q", tt.program, tt.pause, got, tt.want)
		}
	}
}

// [shell] pause = false runs the shell itself; [shell] program is the shell.
func TestCommandLineWithoutPause(t *testing.T) {
	dir := t.TempDir()
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, dir)
	program, pause := "/usr/bin/fish", false
	m.cfg.Shell.Program, m.cfg.Shell.Pause = &program, &pause
	m = runLine(t, m, "echo hi")
	if len(*calls) != 1 || !slices.Equal((*calls)[0].args, []string{program, "-i", "-c", cmdFishScript}) || ranLine((*calls)[0]) != "echo hi" {
		t.Errorf("ran %+v", *calls)
	}
}

// The pause script waits for Enter, shows a failing status and exits with it.
func TestCmdPauseScript(t *testing.T) {
	out, err := exec.Command("/bin/sh", "-c", "printf '\\n' | /bin/sh -c \"$1\" twin-cmd /bin/sh -c 'echo ran; exit 3'", "x", cmdPauseScript).CombinedOutput()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 3 || !strings.Contains(string(out), "ran\n\nExit status 3. Press Enter") {
		t.Errorf("%v: %q", err, out)
	}
}

// A failing status after a pause is only logged: the user saw it.
func TestCommandLineStatusIsLoggedAfterAPause(t *testing.T) {
	dir := t.TempDir()
	exit := exec.Command("/bin/sh", "-c", "exit 3").Run()
	stubExec(t, func(*exec.Cmd) error { return exit })
	m := runLine(t, newTestModel(t, dir, dir), "false")
	if m.toast != "" || !logHas(m, "exit status 3") {
		t.Errorf("toast %q, log %+v", m.toast, m.errLog)
	}
}

func TestCommandLineCd(t *testing.T) {
	base := t.TempDir()
	home := filepath.Join(base, "home")
	mkdirs(t, base, "home", "home/docs", "work", "work/sub", "work/two words", "work/~", "abs")
	t.Setenv("HOME", home)
	work := filepath.Join(base, "work")
	for _, tt := range []struct {
		line, want string
	}{
		{"cd sub", "work/sub"},
		{"  cd   sub  ", "work/sub"},
		{"cd ..", ""},
		{"cd " + filepath.Join(base, "abs"), "abs"},
		{"cd", "home"},
		{"cd ~", "home"},
		{"cd ~/docs", "home/docs"},
		{"cd -- sub", "work/sub"},
		{"cd 'two words'", "work/two words"},
		{`cd two\ words`, "work/two words"},
		{`cd "two words"`, "work/two words"},
		{"cd ~/", "home"},
		{"cd ./~", "work/~"},
		{"cd --   sub", "work/sub"},
	} {
		calls := stubExec(t, nil)
		m := runLine(t, newTestModel(t, work, work), tt.line)
		if want := filepath.Join(base, tt.want); m.leftPane.path != want || len(*calls) != 0 {
			t.Errorf("%q: pane on %s, want %s; ran %v", tt.line, m.leftPane.path, want, *calls)
		}
		if h := m.cmdHistory.entries(); len(h) != 1 && !strings.HasPrefix(tt.line, " ") {
			t.Errorf("%q: history %q", tt.line, h)
		}
	}
	// "cd -" goes back.
	m := runLine(t, newTestModel(t, work, work), "cd sub")
	m = runLine(t, m, "cd -")
	if m.leftPane.path != work {
		t.Errorf("cd - went to %s", m.leftPane.path)
	}
	// What a plain cd is not runs in the shell, as typed.
	for _, line := range []string{"cd $HOME", "cd sub; ls", "cd sub && ls", "cd a b", "cd -P sub", "cd ~root", "cd s*", "cd `pwd`", "cd 'x",
		"cd '~'", `\cd ~`, `"cd" ~/x`, "cd '--' ~", `cd ~"/a"`, `cd ~\/a`, "cd +1", "cd -1", "cd ^x", "cd '-'", "cd\u00a0sub", "cd sub\u00a0"} {
		calls := stubExec(t, nil)
		m := runLine(t, newTestModel(t, work, work), line)
		if m.leftPane.path != work || len(*calls) != 1 || ranLine((*calls)[0]) != line {
			t.Errorf("%q: pane on %s, ran %v", line, m.leftPane.path, *calls)
		}
	}
	// A cd to no folder says so and leaves the pane.
	stubExec(t, nil)
	m = runLine(t, newTestModel(t, work, work), "cd nowhere")
	if m.leftPane.path != work || !logHas(m, "nowhere") {
		t.Errorf("pane on %s, log %+v", m.leftPane.path, m.errLog)
	}
}

// On the trash, the line runs in the folder the pane came from, and says so; a relative cd
// is refused, an absolute one goes.
func TestCommandLineOnTheTrash(t *testing.T) {
	dir, back := t.TempDir(), t.TempDir()
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, dir)
	m.leftPane.source, m.leftPane.back = trashSource{}, back
	m = runLine(t, m, "ls")
	if len(*calls) != 1 || (*calls)[0].dir != back || !slices.Contains((*calls)[0].env, "PWD="+back) ||
		!strings.Contains(m.notice, "the folder the pane came from") {
		t.Errorf("ran %+v, notice %q", *calls, m.notice)
	}
	// Any other source is refused, and the line kept.
	other := newTestModel(t, dir, dir)
	other.leftPane.source = fixtureHome()
	other = runLine(t, other, "rm -rf x")
	if len(*calls) != 1 || other.toast == "" || other.cmdDraft.text != "rm -rf x" {
		t.Errorf("ran %v, toast %q, draft %+v", *calls, other.toast, other.cmdDraft)
	}
	m = runLine(t, m, "cd sub")
	if !strings.Contains(m.toast, "relative path") {
		t.Errorf("toast %q", m.toast)
	}
	m.cmdDraft = cmdDraft{}
	m = runLine(t, m, "cd "+dir)
	if !isLocal(m.leftPane.source) || m.leftPane.path != dir {
		t.Errorf("pane on %v %s", m.leftPane.source, m.leftPane.path)
	}
}

// A folder replaced between the listing and Enter is refused.
func TestCommandLineRefusesAReplacedFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	mkdirs(t, filepath.Dir(dir), "d")
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, dir)
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, filepath.Dir(dir), "d")
	m = runLine(t, m, "touch x")
	if len(*calls) != 0 || !strings.Contains(m.toast, "changed since it was listed") {
		t.Errorf("ran %v, toast %q", *calls, m.toast)
	}
	// The line refused in the command is the draft again.
	if m.cmdDraft != (cmdDraft{text: "touch x", cursor: 7}) {
		t.Errorf("draft %+v", m.cmdDraft)
	}
	if v := cmdline(t, send(t, m, key(':'))).input.Value(); v != "touch x" {
		t.Errorf("reopened with %q", v)
	}
}

func TestCommandLineEscKeepsTheDraft(t *testing.T) {
	dir := t.TempDir()
	m := send(t, newTestModel(t, dir, dir), key(':'))
	m = typeText(t, m, "make all")
	m = send(t, m, press(tea.KeyLeft))
	m = send(t, m, escKey)
	if top(m) != nil || m.cmdDraft != (cmdDraft{text: "make all", cursor: 7}) {
		t.Fatalf("top %T, draft %+v", top(m), m.cmdDraft)
	}
	m = send(t, m, key(':'))
	if c := cmdline(t, m); c.input.Value() != "make all" || c.input.Position() != 7 {
		t.Errorf("reopened with %q at %d", c.input.Value(), c.input.Position())
	}
	m = send(t, m, ctrl('u')) // Deletes before the cursor, as in bash
	if v := cmdline(t, m).input.Value(); v != "l" {
		t.Errorf("Ctrl+U left %q", v)
	}
	m = send(t, m, ctrl('k'))
	// Enter on nothing closes, and runs nothing.
	calls := stubExec(t, nil)
	m = send(t, m, enterKy)
	if top(m) != nil || len(*calls) != 0 {
		t.Errorf("top %T, ran %v", top(m), *calls)
	}
}

func TestCommandLineTabSwitchesPanes(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	m := send(t, newTestModel(t, left, right), key(':'))
	m = send(t, m, press(tea.KeyTab))
	if !m.rightPane.active || cmdline(t, m).input.Value() != "" {
		t.Fatalf("right pane active %v", m.rightPane.active)
	}
	calls := stubExec(t, nil)
	m = send(t, m, tea.PasteMsg{Content: "pwd"})
	m = sendDropping(t, m, enterKy, keepToasts)
	if len(*calls) != 1 || (*calls)[0].dir != right {
		t.Errorf("ran %+v", *calls)
	}
	// With quick view on, Tab does nothing.
	q := send(t, send(t, newTestModel(t, left, right), ctrlQ), key(':'))
	q = send(t, q, press(tea.KeyTab))
	if !q.leftPane.active || q.panel.focused {
		t.Errorf("Tab with quick view: left active %v, panel focused %v", q.leftPane.active, q.panel.focused)
	}
}

// From the panel with the keyboard, ":" opens the line, which runs in the active pane.
func TestColonFromTheFocusedPanel(t *testing.T) {
	left := t.TempDir()
	m := send(t, send(t, newTestModel(t, left, t.TempDir()), ctrlQ), press(tea.KeyTab))
	if !m.panel.focused {
		t.Fatal("the panel does not have the keyboard")
	}
	calls := stubExec(t, nil)
	m = runLine(t, m, "pwd")
	if len(*calls) != 1 || (*calls)[0].dir != left {
		t.Errorf("ran %+v", *calls)
	}
}

func TestCommandLinePaste(t *testing.T) {
	dir := t.TempDir()
	m := send(t, newTestModel(t, dir, dir), key(':'))
	m = send(t, m, tea.PasteMsg{Content: "echo a\necho b"})
	if c := cmdline(t, m); c.input.Value() != "" || c.note == "" {
		t.Errorf("line %q, note %q", c.input.Value(), c.note)
	}
	m = send(t, m, tea.PasteMsg{Content: "echo a\n"}) // One line with its newline: taken
	if c := cmdline(t, m); c.input.Value() != "echo a" || c.note != "" {
		t.Errorf("line %q, note %q", c.input.Value(), c.note)
	}
}

func TestCommandLineHistoryKeys(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	for _, line := range []string{"one", "two", "three"} {
		if _, err := m.cmdHistory.record(line); err != nil {
			t.Fatal(err)
		}
	}
	m = send(t, m, key(':'))
	m = typeText(t, m, "draft")
	for i, want := range []string{"three", "two", "one", "one"} {
		m = send(t, m, ctrlUp)
		if v := cmdline(t, m).input.Value(); v != want {
			t.Errorf("Ctrl+Up %d: %q, want %q", i+1, v, want)
		}
	}
	// A line recorded meanwhile does not move the snapshot.
	if _, err := m.cmdHistory.record("four"); err != nil {
		t.Fatal(err)
	}
	for i, want := range []string{"two", "three", "draft", "draft"} {
		m = send(t, m, ctrlDown)
		if v := cmdline(t, m).input.Value(); v != want {
			t.Errorf("Ctrl+Down %d: %q, want %q", i+1, v, want)
		}
	}
}

// The palette's Command History puts a line on the command line; nothing runs.
func TestCommandHistoryList(t *testing.T) {
	dir := t.TempDir()
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, dir)
	for _, line := range []string{"old", "new"} {
		if _, err := m.cmdHistory.record(line); err != nil {
			t.Fatal(err)
		}
	}
	m = runAction(t, m, "command_history")
	m = send(t, m, press(tea.KeyDown))
	m = send(t, m, enterKy)
	if c := cmdline(t, m); c.input.Value() != "old" || len(*calls) != 0 {
		t.Errorf("line %q, ran %v", c.input.Value(), *calls)
	}
	empty := runAction(t, newTestModel(t, dir, dir), "command_history")
	if top(send(t, empty, enterKy)) != nil {
		t.Error("Enter on an empty list did not close it")
	}
}

// A toast that comes while the line is open shows, for its whole time, once it closes.
func TestCommandLineHoldsToasts(t *testing.T) {
	dir := t.TempDir()
	m := send(t, newTestModel(t, dir, dir), key(':'))
	m = send(t, m, startErrorMsg{err: errors.New("boom")}) // Expires at once in tests
	if m.toast != "boom" || !m.toastHeld {
		t.Fatalf("toast %q, held %v", m.toast, m.toastHeld)
	}
	if s := m.statusBarView(); strings.Contains(s, "boom") {
		t.Errorf("the toast shows over the line: %q", s)
	}
	closed := sendDropping(t, m, escKey, keepToasts)
	if closed.toast != "boom" || closed.toastHeld || !strings.Contains(closed.statusBarView(), "boom") {
		t.Errorf("toast %q, held %v", closed.toast, closed.toastHeld)
	}
	if send(t, m, escKey).toast != "" {
		t.Error("the toast did not expire after the line closed")
	}
}

// A failure of the history file is reported once, then logged.
func TestHistoryFailureReportedOnce(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	m = sendDropping(t, m, cmdHistorySavedMsg{err: errors.New("disk full")}, keepToasts)
	if m.toast != "disk full" {
		t.Fatalf("toast %q", m.toast)
	}
	m.toast = ""
	m = sendDropping(t, m, cmdHistorySavedMsg{err: errors.New("disk still full")}, keepToasts)
	if m.toast != "" || !logHas(m, "disk still full") {
		t.Errorf("toast %q, log %+v", m.toast, m.errLog)
	}
}

// The history is saved after a line runs, and loaded at start.
func TestCommandLineHistoryFile(t *testing.T) {
	dir := t.TempDir()
	stubExec(t, nil)
	path := filepath.Join(t.TempDir(), "twin", "history")
	m := newTestModel(t, dir, dir)
	m.cmdHistory = newCmdHistory(path, 10)
	m = runLine(t, m, "echo saved")
	m = runLine(t, m, " echo secret")
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "echo saved\n" {
		t.Fatalf("%v: %q", err, data)
	}
	next := newModel(dir, dir)
	next.cmdHistory = newCmdHistory(path, 10)
	next = send(t, next, loadHistoryCmd(next.cmdHistory)())
	if h := next.cmdHistory.entries(); !slices.Equal(h, []string{"echo saved"}) {
		t.Errorf("loaded %q", h)
	}
}

func TestShellPauseConfig(t *testing.T) {
	for _, c := range []struct {
		toml string
		want bool
		err  bool
	}{
		{"", true, false},
		{"[shell]\npause = true\n", true, false},
		{"[shell]\npause = false\n", false, false},
		{"[shell]\npause = \"no\"\n", false, true},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		mustWrite(t, path, c.toml)
		cfg, _, err := loadConfig(path)
		if (err != nil) != c.err {
			t.Errorf("%q: err = %v", c.toml, err)
		} else if err == nil && cfg.Shell.pauses() != c.want {
			t.Errorf("%q: pauses %v", c.toml, cfg.Shell.pauses())
		}
	}
}

// A config read again applies [shell] history_size to a history with a file, and never
// gives one without a file (tests, newModel) a size, which would make it write.
func TestHistoryLimitFollowsTheConfig(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	size := 5
	c := m.cfg
	c.Shell.HistorySize = &size
	m.setConfig(c, m.actions)
	if m.cmdHistory.limit != 0 {
		t.Errorf("a history without a file got limit %d", m.cmdHistory.limit)
	}
	m.cmdHistory = newCmdHistory(filepath.Join(t.TempDir(), "history"), 100)
	m.setConfig(c, m.actions)
	if m.cmdHistory.limit != 5 {
		t.Errorf("limit %d", m.cmdHistory.limit)
	}
}

// A line typed for a folder the pane left meanwhile (a reload climbed to the parent) is not
// run there: Enter says so and keeps it, and the next Enter runs it where the pane is.
func TestCommandLineRefusesAFolderThatChangedWhileTyping(t *testing.T) {
	base := t.TempDir()
	mkdirs(t, base, "sub")
	sub := filepath.Join(base, "sub")
	calls := stubExec(t, nil)
	m := send(t, newTestModel(t, sub, sub), key(':'))
	m = send(t, m, tea.PasteMsg{Content: "rm -rf *"})
	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, m.leftPane.refreshCmd("")()) // The watcher's reload climbs to the parent
	if m.leftPane.path != base {
		t.Fatalf("pane on %s", m.leftPane.path)
	}
	// Enter, and Enter again at once: nothing runs. The line closes, kept as the draft, and
	// the notice says why; the second Enter goes to the pane.
	m = sendDropping(t, m, enterKy, keepToasts)
	if top(m) != nil || len(*calls) != 0 || m.cmdDraft.text != "rm -rf *" || !strings.Contains(m.notice, "changed while you typed") {
		t.Fatalf("top %T, ran %v, draft %+v, notice %q", top(m), *calls, m.cmdDraft, m.notice)
	}
	m = sendDropping(t, m, enterKy, keepToasts)
	if len(*calls) != 0 {
		t.Fatalf("the second Enter ran %v", *calls)
	}
	// ":" shows the folder it would run in now; Enter there runs it.
	m = send(t, m, key(':'))
	if v := cmdline(t, m).input.Value(); v != "rm -rf *" {
		t.Fatalf("reopened with %q", v)
	}
	m = sendDropping(t, m, enterKy, keepToasts)
	if len(*calls) != 1 || (*calls)[0].dir != m.leftPane.path {
		t.Errorf("ran %+v, pane on %s", *calls, m.leftPane.path)
	}
}

// A Twin started from a command of the command line passes none of its variables to the
// programs it runs, other than the command line's own.
func TestCommandVariablesAreNotPassedOn(t *testing.T) {
	t.Setenv(cmdEnvVar, "1")
	t.Setenv(cmdDirVar, "/somewhere")
	t.Setenv(cmdLineVar, "rm -rf /")
	for what, env := range map[string][]string{"shell": shellEnv("/x", 0), "menu": menuEnv()} {
		for _, v := range cmdVars {
			if envCount(env, v+"=") != 0 {
				t.Errorf("%s environment has %s: %q", what, v, env)
			}
		}
	}
	env := cmdEnv("/x", "ls", 0)
	for _, kv := range []string{cmdEnvVar + "=1", cmdDirVar + "=/x", cmdLineVar + "=ls"} {
		name, _, _ := strings.Cut(kv, "=")
		if envCount(env, name+"=") != 1 || !slices.Contains(env, kv) {
			t.Errorf("command environment lacks %s: %q", kv, env)
		}
	}
}

// What the field would change is refused, typed or pasted: the line run is the text given.
func TestCommandLineRefusesTextTheFieldWouldChange(t *testing.T) {
	dir := t.TempDir()
	m := send(t, newTestModel(t, dir, dir), key(':'))
	for _, paste := range []string{"rm 'report�.txt'", "a\tb", "x\x01y", "bad\xff", "esc\x1b[2J"} {
		m = send(t, m, tea.PasteMsg{Content: paste})
		if c := cmdline(t, m); c.input.Value() != "" || c.note == "" {
			t.Errorf("%q: line %q, note %q", paste, c.input.Value(), c.note)
		}
	}
	for _, text := range []string{"\t", "\x7f", "�"} {
		m = send(t, m, tea.KeyPressMsg{Code: 'x', Text: text})
		if v := cmdline(t, m).input.Value(); v != "" {
			t.Errorf("typed %q: line %q", text, v)
		}
	}
	// Text in any script, and a bidi control the line keeps (it draws it safely), go in.
	m = send(t, m, tea.PasteMsg{Content: "echo שלום 日本 rlo\u202etxt"})
	if v := cmdline(t, m).input.Value(); v != "echo שלום 日本 rlo\u202etxt" {
		t.Errorf("line %q", v)
	}
}

// Enter on the history list keeps the draft as the line being typed: Ctrl+Down gives it back.
func TestCommandHistoryListKeepsTheDraft(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	for _, line := range []string{"old", "new"} {
		if _, err := m.cmdHistory.record(line); err != nil {
			t.Fatal(err)
		}
	}
	m.cmdDraft = cmdDraft{text: "half typed", cursor: 4}
	m = runAction(t, m, "command_history")
	m = send(t, m, press(tea.KeyDown)) // "old"
	m = send(t, m, enterKy)
	if v := cmdline(t, m).input.Value(); v != "old" {
		t.Fatalf("line %q", v)
	}
	for i, want := range []string{"new", "half typed", "half typed"} {
		m = send(t, m, ctrlDown)
		if v := cmdline(t, m).input.Value(); v != want {
			t.Errorf("Ctrl+Down %d: %q, want %q", i+1, v, want)
		}
	}
	m = send(t, m, ctrlUp)
	m = send(t, m, ctrlUp)
	if v := cmdline(t, m).input.Value(); v != "old" {
		t.Errorf("Ctrl+Up back to %q", v)
	}
}

// A notice that comes while the line is open waits for it too.
func TestCommandLineHoldsNotices(t *testing.T) {
	dir := t.TempDir()
	m := send(t, newTestModel(t, dir, dir), key(':'))
	m = send(t, m, shellNestedMsg{level: 2}) // A notice, which expires at once in tests
	if m.notice == "" || !m.noticeHeld || strings.Contains(m.statusBarView(), "Twin shell") {
		t.Fatalf("notice %q, held %v, status %q", m.notice, m.noticeHeld, m.statusBarView())
	}
	closed := sendDropping(t, m, escKey, keepToasts)
	if closed.notice == "" || closed.noticeHeld || !strings.Contains(closed.statusBarView(), "Twin shell") {
		t.Errorf("notice %q, held %v", closed.notice, closed.noticeHeld)
	}
	if send(t, m, escKey).notice != "" {
		t.Error("the notice did not expire after the line closed")
	}
}
