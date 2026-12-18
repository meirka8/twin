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

var shellKey = tea.KeyPressMsg{Code: 'o', Mod: tea.ModCtrl}

// keepToasts drops the messages that end a toast or a notice, which expire at once in tests.
func keepToasts(msg tea.Msg) bool {
	switch msg.(type) {
	case toastExpiredMsg, noticeExpiredMsg:
		return true
	}
	return false
}

// envCount counts the entries of env that start with prefix.
func envCount(env []string, prefix string) int {
	n := 0
	for _, kv := range env {
		if strings.HasPrefix(kv, prefix) {
			n++
		}
	}
	return n
}

func TestShellRunsInThePaneFolderThenReloadsBothPanes(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeFiles(t, left, "x", "a")
	t.Setenv("SHELL", "/no/such/dir/myshell")
	t.Setenv("CDPATH", "/somewhere")
	t.Setenv(shellLevelVar, "7") // Twin's own environment says 7; the model's level counts
	t.Setenv("PWD", "/elsewhere")
	t.Setenv("OLDPWD", "/where-twin-started")
	calls := stubExec(t, func(*exec.Cmd) error {
		writeFiles(t, left, "y", "made-in-shell-left")
		writeFiles(t, right, "y", "made-in-shell-right")
		return nil
	})
	m := newTestModel(t, left, right)
	m.shellLevel = 2
	m = sendDropping(t, m, shellKey, keepToasts)

	if len(*calls) != 1 {
		t.Fatalf("ran %+v", *calls)
	}
	c := (*calls)[0]
	if !slices.Equal(c.args, []string{"/no/such/dir/myshell"}) || c.dir != left || !c.byFD || len(c.passed) != 0 {
		t.Errorf("ran %q in %s, want the $SHELL alone in %s", c.args, c.dir, left)
	}
	if envCount(c.env, shellLevelVar+"=") != 1 || !slices.Contains(c.env, shellLevelVar+"=3") {
		t.Errorf("level in the environment: %q", c.env)
	}
	if envCount(c.env, "PWD=") != 1 || !slices.Contains(c.env, "PWD="+left) {
		t.Errorf("PWD in the environment: %q", c.env)
	}
	if envCount(c.env, "OLDPWD=") != 0 {
		t.Errorf("OLDPWD kept: %q", c.env)
	}
	if envCount(c.env, "CDPATH=") != 0 || !slices.Contains(c.env, "SHELL=/no/such/dir/myshell") {
		t.Errorf("CDPATH kept, or Twin's environment lost: %q", c.env)
	}
	if !strings.Contains(names(m.leftPane.files), "made-in-shell-left") || !strings.Contains(names(m.rightPane.files), "made-in-shell-right") {
		t.Errorf("panes not read again: %s | %s", names(m.leftPane.files), names(m.rightPane.files))
	}
	if len(m.errLog) > 0 || m.toast != "" || m.notice != "" {
		t.Errorf("log %+v, toast %q, notice %q", m.errLog, m.toast, m.notice)
	}
}

// The shell's exit status is the status of the last command typed in it: logged, no toast.
func TestShellExitStatusIsOnlyLogged(t *testing.T) {
	dir := t.TempDir()
	exit := exec.Command("/bin/sh", "-c", "exit 3").Run()
	var ee *exec.ExitError
	if !errors.As(exit, &ee) {
		t.Fatalf("no exit error: %v", exit)
	}
	t.Setenv("SHELL", "/bin/sh")
	stubExec(t, func(*exec.Cmd) error { return exit })
	m := sendDropping(t, newTestModel(t, dir, dir), shellKey, keepToasts)
	if m.toast != "" || !logHas(m, "exit status 3") {
		t.Errorf("toast %q, log %+v", m.toast, m.errLog)
	}
}

func TestShellProgramFromTheConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SHELL", "/bin/sh")
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, dir)
	program := "/usr/bin/fish"
	m.cfg.Shell.Program = &program
	m = send(t, m, shellKey)
	if len(*calls) != 1 || !slices.Equal((*calls)[0].args, []string{program}) {
		t.Errorf("ran %+v", *calls)
	}
}

// A name looked up in PATH that is not there: nothing runs, the panes are not reread, the
// user is told.
func TestShellProgramNotFound(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PATH", t.TempDir())
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, dir)
	program := "twin-no-such-shell"
	m.cfg.Shell.Program = &program
	m = sendDropping(t, m, shellKey, keepToasts)
	if len(*calls) != 0 || !strings.Contains(m.toast, "Shell") || !logHas(m, "twin-no-such-shell") {
		t.Errorf("ran %+v, toast %q, log %+v", *calls, m.toast, m.errLog)
	}
}

// An unusable $SHELL runs /bin/sh, and the log says why.
func TestShellUnusableShellVariable(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SHELL", "zsh -l")
	calls := stubExec(t, nil)
	m := send(t, newTestModel(t, dir, dir), shellKey)
	if len(*calls) != 1 || !slices.Equal((*calls)[0].args, []string{defaultShell}) {
		t.Fatalf("ran %+v", *calls)
	}
	if !logHas(m, `$SHELL "zsh -l" is not one program`) || !logHas(m, "ran /bin/sh") {
		t.Errorf("log %+v", m.errLog)
	}
}

func TestShellProgramChoice(t *testing.T) {
	ptr := func(s string) *string { return &s }
	for _, tt := range []struct {
		program *string
		shell   string
		want    string
	}{
		{nil, "/bin/zsh", "/bin/zsh"},
		{nil, "", defaultShell},
		{nil, "  ", defaultShell},
		{nil, "bin/zsh", defaultShell}, // Relative: found from the pane's folder
		{nil, "zsh -l", defaultShell},
		{nil, "zsh", "zsh"},
		{ptr("fish"), "/bin/zsh", "fish"},
		{ptr("/opt/My Shell/sh"), "/bin/zsh", "/opt/My Shell/sh"},
	} {
		c := shellConfig{Program: tt.program}
		got, note := c.program(func(k string) string {
			if k == "SHELL" {
				return tt.shell
			}
			return ""
		})
		// A $SHELL set but not used says so; an unset one or the config's says nothing.
		wantNote := tt.program == nil && tt.shell != "" && got != tt.shell
		if got != tt.want || (note != "") != wantNote {
			t.Errorf("program %v, SHELL=%q: %q, note %q; want %q", tt.program, tt.shell, got, note, tt.want)
		}
	}
}

func TestShellConfig(t *testing.T) {
	for _, good := range []string{"", `program = "zsh"`, `program = "/usr/bin/fish"`, `program = "/opt/My Shell/sh"`} {
		if _, _, err := loadConfig(writeConfig(t, "[shell]\n"+good)); err != nil {
			t.Errorf("%q: %v", good, err)
		}
	}
	for bad, want := range map[string]string{
		`program = ""`:            "shell.program: it is empty",
		`program = "  "`:          "shell.program: it is empty",
		`program = "bin/sh"`:      "relative path",
		`program = "./sh"`:        "relative path",
		`program = "bash -l"`:     "with arguments",
		`program = "a\u0000b"`:    "NUL",
		`shell = "/bin/sh"`:       "unknown setting shell.shell",
		`program = ["/bin/sh"]`:   "",
		"program = \"sh\"\nx = 1": "unknown setting shell.x",
	} {
		_, actions, err := loadConfig(writeConfig(t, "[shell]\n"+bad))
		if err == nil || actions != nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", bad, err, want)
		}
	}
}

func TestShellLevelOf(t *testing.T) {
	for value, want := range map[string]int{"": 0, "1": 1, " 4 ": 4, "-2": 0, "x": 0, "99999999999999999999999": 0} {
		got := shellLevelOf(func(k string) string {
			if k == shellLevelVar {
				return value
			}
			return ""
		})
		if got != want {
			t.Errorf("%q: %d, want %d", value, got, want)
		}
	}
}

// A Twin started inside a Twin shell says so once, at the start.
func TestShellNestedNotice(t *testing.T) {
	dir := t.TempDir()
	m := newModel(dir, dir)
	m.shellLevel = 2
	m = send(t, m, tea.WindowSizeMsg{Width: 84, Height: 28})
	m = sendDropping(t, m, m.Init()(), keepToasts)
	if !strings.Contains(m.notice, "inside a Twin shell (level 2)") || !logHas(m, "exit it to return") {
		t.Errorf("notice %q, log %+v", m.notice, m.errLog)
	}
	plain := send(t, newModel(dir, dir), newModel(dir, dir).Init()())
	if plain.notice != "" || len(plain.errLog) > 0 {
		t.Errorf("level 0: notice %q, log %+v", plain.notice, plain.errLog)
	}
}

// On the trash, the shell starts in the folder the pane came from, and says so.
func TestShellInTheTrashRunsWhereThePaneCameFrom(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	t.Setenv("SHELL", "/bin/sh")
	calls := stubExec(t, nil)
	m := load(t, newTestModel(t, dir, other), false, trashSource{}, trashRoot)
	if _, ok := m.leftPane.source.(trashSource); !ok || m.leftPane.back != dir {
		t.Fatalf("pane on %T, back %q", m.leftPane.source, m.leftPane.back)
	}
	m = sendDropping(t, m, shellKey, keepToasts)
	if len(*calls) != 1 || (*calls)[0].dir != dir || !slices.Contains((*calls)[0].env, "PWD="+dir) {
		t.Fatalf("ran %+v, want in %s", *calls, dir)
	}
	if !strings.Contains(m.notice, "the folder the pane came from") || m.toast != "" {
		t.Errorf("notice %q, toast %q", m.notice, m.toast)
	}
	if _, ok := m.leftPane.source.(trashSource); !ok {
		t.Errorf("the pane left the trash: %T", m.leftPane.source)
	}

	// The folder it came from is gone: nothing runs.
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, shellKey)
	if len(*calls) != 1 || !logHas(m, "Shell: ") {
		t.Errorf("ran %+v, log %+v", *calls, m.errLog)
	}
}

// On search results too.
func TestShellInSearchResultsRunsWhereThePaneCameFrom(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SHELL", "/bin/sh")
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, dir)
	m.leftPane.source, m.leftPane.back = &searchSource{}, dir
	m = send(t, m, shellKey)
	if len(*calls) != 1 || (*calls)[0].dir != dir {
		t.Errorf("ran %+v, want in %s", *calls, dir)
	}
	// Never on a local folder: the home folder, as leaving the pane would (backDir).
	home := t.TempDir()
	t.Setenv("HOME", home)
	m.leftPane.back = ""
	m = sendDropping(t, m, shellKey, keepToasts)
	if len(*calls) != 2 || (*calls)[1].dir != home || !strings.Contains(m.notice, "not opened from a local folder") {
		t.Errorf("without a folder to go back to: ran %+v, notice %q", *calls, m.notice)
	}
}

// Any other source is refused.
func TestShellRefusesASourceNotLocal(t *testing.T) {
	dir := t.TempDir()
	calls := stubExec(t, nil)
	src := &memSource{files: map[string]string{"/arc/a": "x"}}
	m := load(t, newTestModel(t, dir, dir), false, src, "/arc")
	if m.leftPane.source != Source(src) {
		t.Fatalf("pane on %T", m.leftPane.source)
	}
	m = send(t, m, shellKey)
	if len(*calls) != 0 || !logHas(m, "Shell works on the local filesystem only") {
		t.Errorf("ran %+v, log %+v", *calls, m.errLog)
	}
}

// The pane's folder replaced after Ctrl+O, before the shell starts: nothing runs.
func TestShellRefusesAReplacedFolder(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "work")
	mkdirs(t, base, "work")
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, base)
	cmd := m.runShell()
	if err := os.Rename(dir, filepath.Join(base, "old")); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, base, "work")
	msg, ok := cmd().(programExitedMsg)
	if !ok || msg.err == nil || !strings.Contains(msg.err.Error(), "changed since it was listed") || msg.ran || len(*calls) != 0 {
		t.Errorf("%#v, ran %v", msg, *calls)
	}
}
