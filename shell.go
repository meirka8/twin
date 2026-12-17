package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// Shell (Ctrl+O) runs the user's shell in Twin's terminal, in the active pane's folder:
// Twin steps aside until it exits, then reads both panes again (programExitedMsg), since
// anything may have changed.
//
// - The program is [shell] program, else $SHELL, else /bin/sh. It is one program, an
//   absolute path or a name looked up in PATH when it runs, never a command line: the
//   command line of later steps runs "program -ic line", and a relative path with a slash
//   would be found from the pane's folder, which may hold anything.
// - The shell starts in the folder the pane lists, and only while it is still that folder
//   (dirID, checked in the command right before it runs, as the user menu does). A pane on
//   the trash or on search results has no folder of its own on disk: the shell starts in
//   pane.back, the local folder the pane came from, and says so when Twin returns. Any
//   other source is refused (localOnly).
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
}

// check reports a [shell] setting Twin cannot use.
func (c shellConfig) check() error {
	return joinFlat(c.checkProgram(), c.checkHistorySize())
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
// results, in the folder the pane came from).
func (m *model) runShell() tea.Cmd {
	p := m.activePane()
	dir, dirID, note := p.path, p.dirID, ""
	if err := localOnly(shellAction, p.source); err != nil {
		_, nested := p.source.(nestedSource)
		_, backed := p.source.(localBacked)
		if !nested || !backed {
			return m.reportError(err)
		}
		if p.back == "" {
			return m.reportError(fmt.Errorf("%s: this pane was not opened from a local folder; go to one first", shellAction))
		}
		// The folder the pane came from: its identity is not known, only that it is a folder.
		dir, dirID = p.back, fileID{}
		note = fmt.Sprintf("%s ran in %s, the folder the pane came from", shellAction, p.back)
	}
	program, why := m.cfg.Shell.program(os.Getenv)
	if why != "" {
		m.logNotice(why) // The log draws it through safeText
	}
	argv := []string{program}
	return shellCmd(argv, dir, dirID, m.shellLevel, note)
}

// shellCmd runs argv in dir, which must still be the folder dirID if that is known, and is
// a folder in any case. note is shown when Twin returns.
func shellCmd(argv []string, dir string, dirID fileID, level int, note string) tea.Cmd {
	return func() tea.Msg {
		if err := checkAbsolute(shellAction, dir); err != nil {
			return programExitedMsg{err: err}
		}
		if dirID.known() && !dirID.same(localID(dir, true)) {
			return programExitedMsg{err: fmt.Errorf("%s: the folder %s changed since it was listed; reload it and try again", shellAction, dir)}
		}
		if info, err := os.Stat(dir); err != nil {
			return programExitedMsg{err: fmt.Errorf("%s: %w", shellAction, err)}
		} else if !info.IsDir() {
			return programExitedMsg{err: fmt.Errorf("%s: %s is not a folder", shellAction, dir)}
		}
		return runWith(shellAction, argv, dir, noPane, "", runOptions{env: shellEnv(dir, level), shown: true, note: note})
	}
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
