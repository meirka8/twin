package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// Shell (Ctrl+O) runs the user's shell in Twin's terminal, in the active pane's folder:
// Twin steps aside until it exits, then reads both panes again (programExitedMsg), since
// anything may have changed.
//
// - The program is [shell] program, else $SHELL, else /bin/sh. It is one program, an
//   absolute path or a name looked up in PATH when it runs, never a command line: the
//   command line runs its lines in it too (cmdArgv in cmdline.go), and a relative path
//   with a slash would be found from the pane's folder, which may hold anything.
// - The shell starts in the folder the pane lists, and only while it is still that folder
//   (dirID, checked in the command right before it runs, as the user menu does). A pane on
//   the trash or on search results has no folder of its own on disk: the shell starts in
//   pane.backDir(), the local folder the pane came from (else the home folder), and says
//   so when Twin returns. Any other source is refused (localOnly).
// - Its environment is Twin's, without CDPATH (menuEnv) or OLDPWD, with PWD set to its
//   folder (a shell keeps the path the pane shows rather than the resolved one) and
//   TWIN_SHELL_LEVEL one more than Twin's own. A Twin started with TWIN_SHELL_LEVEL set
//   says once that it runs inside a Twin shell, so that the user exits that shell rather
//   than nesting more.
// - A $SHELL that is not one program (blanks, a relative path) runs /bin/sh, and the log
//   says so.
// - Nothing is written: a failed check runs nothing, and the shell's exit status is only
//   logged (the user saw what happened in it).

// shellAction names the action in its messages.
const shellAction = "Shell"

// defaultShell runs when neither [shell] program nor $SHELL names a usable program.
const defaultShell = "/bin/sh"

// shellLevelVar counts the Twin shells a process runs inside.
const shellLevelVar = "TWIN_SHELL_LEVEL"

// shellConfig is the [shell] section.
type shellConfig struct {
	// Program is the shell Ctrl+O runs: an absolute path or a name looked up in PATH, with
	// no arguments. nil is $SHELL, else /bin/sh.
	Program *string `toml:"program"`
	// HistorySize is how many lines the command line's history keeps, 0 to maxHistorySize;
	// unset, defaultHistorySize. 0 keeps no history file: the session's lines are still
	// there to go back to.
	HistorySize *int `toml:"history_size"`
	// Split is "off" (the default) or "auto": Ctrl+O, F4 and Shift+F4 run their program in
	// a new pane of the tmux or zellij Twin runs in, when there is one (multiplexer.go).
	Split *string `toml:"split"`
	// Pause: after a command run from the command line, wait for Enter before Twin comes
	// back; nil is true.
	Pause *bool `toml:"pause"`
}

// splitAuto says whether [shell] split is "auto".
func (c shellConfig) splitAuto() bool {
	return c.Split != nil && *c.Split == "auto"
}

// checkSplit reports a [shell] split Twin does not know.
func (c shellConfig) checkSplit() error {
	if c.Split == nil || *c.Split == "off" || *c.Split == "auto" {
		return nil
	}
	return fmt.Errorf("shell.split: %q is neither \"off\" nor \"auto\"", *c.Split)
}

// pauses reports whether a command of the command line waits for Enter after it.
func (c shellConfig) pauses() bool { return c.Pause == nil || *c.Pause }

// check reports a [shell] setting Twin cannot use.
func (c shellConfig) check() error {
	return joinFlat(c.checkProgram(), c.checkHistorySize(), c.checkSplit())
}

// checkProgram reports a [shell] program Twin cannot run.
func (c shellConfig) checkProgram() error {
	if c.Program == nil {
		return nil
	}
	if err := checkShellProgram(*c.Program); err != nil {
		return fmt.Errorf("shell.program: %w", err)
	}
	return nil
}

// program is the shell to run: the config's, else $SHELL if it is usable, else /bin/sh.
// note, if not empty, says that $SHELL was set but could not be used.
func (c shellConfig) program(getenv func(string) string) (program, note string) {
	if c.Program != nil {
		return *c.Program, ""
	}
	sh := getenv("SHELL")
	if sh == "" {
		return defaultShell, ""
	}
	if err := checkShellProgram(sh); err != nil {
		return defaultShell, fmt.Sprintf("%s: $SHELL %q is not one program (%v); ran %s", shellAction, sh, err, defaultShell)
	}
	return sh, ""
}

// checkShellProgram refuses what cannot name a shell program: nothing, a NUL byte, a
// relative path with a slash (found from whatever folder the pane is on), and a name with
// blanks, which would be a program with arguments.
func checkShellProgram(program string) error {
	switch {
	case strings.TrimSpace(program) == "":
		return fmt.Errorf("it is empty; leave it out for $SHELL")
	case strings.ContainsRune(program, 0):
		return fmt.Errorf("%q holds a NUL byte", program)
	case filepath.IsAbs(program):
		return nil
	case strings.ContainsRune(program, '/'):
		return fmt.Errorf("%q is a relative path; write an absolute path or a name found in PATH", program)
	case strings.ContainsFunc(program, func(r rune) bool { return r == ' ' || r == '\t' || r == '\n' }):
		return fmt.Errorf("%q is a program with arguments; write the program alone", program)
	}
	return nil
}

// shellLevelOf reads TWIN_SHELL_LEVEL from getenv: 0 when unset or not a count.
func shellLevelOf(getenv func(string) string) int {
	n, err := strconv.Atoi(strings.TrimSpace(getenv(shellLevelVar)))
	if err != nil || n < 0 {
		return 0
	}
	return n
}

// shellEnv is the environment of a shell started in dir by a Twin at level: menuEnv with
// PWD and TWIN_SHELL_LEVEL replaced and no OLDPWD.
func shellEnv(dir string, level int) []string {
	env := slices.DeleteFunc(menuEnv(), func(kv string) bool {
		// OLDPWD is Twin's: "cd -" would go to the folder Twin was started from.
		return strings.HasPrefix(kv, "PWD=") || strings.HasPrefix(kv, "OLDPWD=") || strings.HasPrefix(kv, shellLevelVar+"=")
	})
	return append(env, "PWD="+dir, fmt.Sprintf("%s=%d", shellLevelVar, level+1))
}

// runShell runs the shell in the active pane's folder (or, for the trash and search
// results, in the folder the pane came from): in a split with [shell] split = "auto" and a
// multiplexer, else in Twin's terminal.
func (m *model) runShell() tea.Cmd { return m.shellWith(m.splitPlan(false)) }

// shellSplit runs the shell as runShell does, always in a new pane of the multiplexer.
func (m *model) shellSplit() tea.Cmd { return m.shellWith(m.splitPlan(true)) }

// shellWith runs the shell as split says.
func (m *model) shellWith(split splitPlan) tea.Cmd {
	p := m.activePane()
	dir, dirID, note := p.path, p.dirID, ""
	if err := localOnly(shellAction, p.source); err != nil {
		_, nested := p.source.(nestedSource)
		_, backed := p.source.(localBacked)
		if !nested || !backed {
			return m.reportError(err)
		}
		// The folder leaving the pane goes to (backDir): its identity is not known, only
		// that it is a folder.
		dir, dirID = p.backDir(), fileID{}
		note = fmt.Sprintf("%s ran in %s, the folder the pane came from", shellAction, dir)
		if p.back == "" {
			note = fmt.Sprintf("%s ran in %s: the pane was not opened from a local folder", shellAction, dir)
		}
	}
	program, why := m.cfg.Shell.program(os.Getenv)
	if why != "" {
		m.logNotice(why) // The log draws it through safeText
	}
	argv := []string{program}
	return shellCmd(argv, dir, dirID, m.shellLevel, note, split)
}

// shellCmd runs argv in dir, which must still be the folder dirID if that is known, and is
// a folder in any case: in a split if split says so, else in Twin's terminal. note is
// shown when Twin returns, or when the split started.
func shellCmd(argv []string, dir string, dirID fileID, level int, note string, split splitPlan) tea.Cmd {
	return func() tea.Msg {
		f, err := openRunDir(shellAction, dir, dirID)
		if err != nil {
			return programExitedMsg{err: err}
		}
		if msg, ok := split.start(shellAction, shellAction, argv, dir, note); ok {
			closeDir(f) // Checked: the split starts in dir by its path
			return msg
		}
		return runWith(shellAction, argv, dir, noPane, "", runOptions{env: shellEnv(dir, level), shown: true, note: note, dirFile: f})
	}
}

// openRunDir opens dir, where a program of what is to start, and returns it if it is a
// folder reached by an absolute path and, if dirID is known, still that folder. The program
// then starts in the folder opened (runOptions.dirFile), not in whatever dir leads to by
// then. Called in the command, right before the program runs.
func openRunDir(what, dir string, dirID fileID) (*os.File, error) {
	if err := checkAbsolute(what, dir); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		if errors.Is(err, unix.ENOTDIR) {
			return nil, fmt.Errorf("%s: %s is not a folder", what, dir)
		}
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	st, err := fstatx(f)
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("%s: %w", what, err)
	}
	if dirID.known() && !dirID.same(statxID(st)) {
		f.Close()
		return nil, fmt.Errorf("%s: the folder %s changed since it was listed; reload it and try again", what, dir)
	}
	return f, nil
}

// shellNestedMsg says, once at the start, that this Twin runs inside a Twin shell.
type shellNestedMsg struct {
	level int
}

func (msg shellNestedMsg) apply(m *model) tea.Cmd {
	text := fmt.Sprintf("This Twin runs inside a Twin shell (level %d); exit it to return to the Twin below", msg.level)
	m.logNotice(text)
	return m.notify(text)
}
