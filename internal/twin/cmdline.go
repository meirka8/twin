package twin

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
)

// The command line (":" or Alt+X) runs a line of the user's shell in the active pane's
// folder, in Twin's terminal, as Ctrl+O does with the shell itself. The line is a dialog in
// the status bar (cmdlineModal, modal_cmdline.go); this file is what Enter does with it.
//
// The rules:
//
//   - The shell is the one Ctrl+O runs (shell.go). For bash and zsh it runs
//     `program -i +m -c cmdBashScript`, for the POSIX family `program -i +m -c cmdPOSIXScript`,
//     for fish `fish -i -c cmdFishScript` (cmdArgv). The line and the folder go in the
//     environment (TWIN_LINE, TWIN_DIR), never into the text the shell reads as code, and the
//     line is read by eval as the shell would read it from -c (aliases and functions included).
//     -i makes the shell read its rc file, so aliases and functions work. An rc file may
//     change folder, so the script goes back to TWIN_DIR with the builtin cd (`builtin cd`,
//     or `command cd` in a POSIX shell: never a cd function or alias of the rc file, such as
//     zoxide's) and runs the line only if that is still the folder Twin opened and checked,
//     which it gets as fd 3 (`[ . -ef /dev/fd/3 ]`); else it says so and exits 125 without
//     running anything. Before eval it closes fd 3 (not fish, which cannot close a descriptor
//     of its own: the line's commands get it, the same folder) and takes TWIN_LINE and
//     TWIN_DIR out of the environment. +m turns off the job control -i brings: zsh with it
//     runs the last command in a process group of its own and leaves the terminal to it, so
//     a Ctrl+Z stops it with no one to resume it, and Twin waits for ever. Without it the
//     command stays in Twin's process group, as a [[menu]] command does (bash keeps job
//     control anyway, and handles a stop itself; fish keeps none under -c). A shell Twin does
//     not know (quoterFor says shellUnknown) gets `program -c line` alone, since not every
//     program takes -i, or reads cd and eval the same: the rc file of such a shell is not
//     read, so the line runs where the shell started.
//   - With [shell] pause (the default), it runs under cmdPauseScript, a constant /bin/sh
//     script that waits for Enter after it and shows a failing exit status: the program and
//     its arguments are the script's arguments, never pasted into its text.
//   - It runs in the folder the pane lists, opened and checked against dirID in the command
//     right before it runs (openRunDir), and started in through that descriptor. On the trash
//     or search results it runs in the local folder the pane came from (pane.backDir), and
//     the status bar says so; any other source is refused (localOnly). The folder is the one
//     the line was typed for: the dialog keeps it (cmdTarget), and Enter refuses the line if
//     the active pane shows another one by then (a reload climbed to the parent, the folder
//     was replaced): the line closes, stays the draft, and the notice says why, so the next
//     ":" shows the prompt of the folder it would run in. The environment is Ctrl+O's
//     (shellEnv: no CDPATH or OLDPWD, PWD the folder, TWIN_SHELL_LEVEL one more, none of the
//     variables below) with TWIN_COMMAND=1. Both panes are read again after.
//   - A lone "cd" (cmdCd) cannot run in the shell, which would change only its own folder:
//     Twin moves the pane instead. Only a plain one is taken, read from the words as typed:
//     "cd", "cd -" (Back), "cd ~", "cd ~/dir" (an unquoted "~" with no quote or backslash
//     after it), an absolute path, or a path relative to the pane, quoted or with backslashes
//     as splitCommand reads them, and no character that would make the shell do more
//     (cdSpecial). Anything else runs in the shell as typed. CDPATH is never used.
//   - Every line run is recorded in the history (cmdline_history.go) in Update and saved in
//     a command; a failure to save is reported once, then only logged. A line that starts
//     with a space is run and never kept.
//   - The line being typed (the draft) outlives the dialog: Esc closes it and the next
//     ":" finds the text where it was. A line that runs clears it; a line refused, at Enter or
//     in the command, is the draft again.

// cmdAction names the command line in its messages.
const cmdAction = "Command"

// The environment of a command: cmdEnvVar is 1, so that an rc file can tell a command of
// Twin's command line from an interactive shell; cmdDirVar and cmdLineVar are the folder and
// the line, for the script of cmdArgv.
const (
	cmdEnvVar  = "TWIN_COMMAND"
	cmdDirVar  = "TWIN_DIR"
	cmdLineVar = "TWIN_LINE"
)

// The scripts that go back to the folder and run the line, by family (see the rules). In
// the POSIX ones, `set -- "$TWIN_LINE"; unset ...; TWIN_LINE=$1` keeps the line in a shell
// variable that is not exported; fish's `set -gu` does the same.
const (
	cmdBashScript = `builtin cd -- "$TWIN_DIR" && [ . -ef /dev/fd/3 ] || { printf 'twin: %s is not the folder Twin checked; nothing was run\n' "$TWIN_DIR" >&2; exit 125; }; ` +
		`exec 3<&-; set -- "$TWIN_LINE"; unset TWIN_LINE TWIN_DIR; TWIN_LINE=$1; shift; eval "$TWIN_LINE"`
	cmdPOSIXScript = `command cd -- "$TWIN_DIR" && [ . -ef /dev/fd/3 ] || { printf 'twin: %s is not the folder Twin checked; nothing was run\n' "$TWIN_DIR" >&2; exit 125; }; ` +
		`exec 3<&-; set -- "$TWIN_LINE"; unset TWIN_LINE TWIN_DIR; TWIN_LINE=$1; shift; eval "$TWIN_LINE"`
	cmdFishScript = `if builtin cd $TWIN_DIR; and test . -ef /dev/fd/3; set -gu TWIN_LINE $TWIN_LINE; set -e TWIN_DIR; eval $TWIN_LINE; ` +
		`else; printf 'twin: %s is not the folder Twin checked; nothing was run\n' $TWIN_DIR >&2; exit 125; end`
)

// cmdVars are the variables of a command's environment that no other program Twin starts
// inherits from a Twin that is itself a command's (shellEnv, menuEnv).
var cmdVars = []string{cmdEnvVar, cmdDirVar, cmdLineVar}

// cmdPauseScript runs its arguments as a program, then waits for Enter, so that the
// output stays on the screen, and exits with the program's status. A Ctrl+C or Ctrl+\ that
// stops the command does not skip the wait: the trap catches it (":" is a trap, not an
// ignored signal, which the program would inherit). It is a constant: the program and the line are its
// arguments.
const cmdPauseScript = `trap : INT QUIT; "$@"; s=$?; if [ "$s" -eq 0 ]; then printf '\nPress Enter to return to Twin '; else printf '\nExit status %d. Press Enter to return to Twin ' "$s"; fi; read -r _; exit "$s"`

// cmdDraft is the line of the command line while it is closed: its text and the cursor's
// position in runes.
type cmdDraft struct {
	text   string
	cursor int
}

// openCmdline opens the command line with the draft.
func (m *model) openCmdline() tea.Cmd {
	m.openModal(newCmdlineModal(m))
	return nil
}

// cmdArgv is the program that runs line in shell program: under the pause script if pause.
// The line itself is in the argv only for a shell Twin does not know; the others read it
// from cmdLineVar.
func cmdArgv(program, line string, pause bool) []string {
	var argv []string
	switch quoterFor(program).kind {
	case shellBash:
		argv = []string{program, "-i", "+m", "-c", cmdBashScript}
	case shellPOSIX:
		argv = []string{program, "-i", "+m", "-c", cmdPOSIXScript}
	case shellFish:
		argv = []string{program, "-i", "-c", cmdFishScript}
	default:
		argv = []string{program, "-c", line}
	}
	if pause {
		return append([]string{"/bin/sh", "-c", cmdPauseScript, "twin-cmd"}, argv...)
	}
	return argv
}

// cmdEnv is the environment of line run in dir by a Twin at level.
func cmdEnv(dir, line string, level int) []string {
	env := slices.DeleteFunc(shellEnv(dir, level), func(kv string) bool {
		return strings.HasPrefix(kv, cmdEnvVar+"=") || strings.HasPrefix(kv, cmdDirVar+"=") || strings.HasPrefix(kv, cmdLineVar+"=")
	})
	return append(env, cmdEnvVar+"=1", cmdDirVar+"="+dir, cmdLineVar+"="+line)
}

// cmdTarget is the folder a line is typed for: the active pane and what it showed.
type cmdTarget struct {
	pane  int
	src   Source
	path  string
	dirID fileID
}

// cmdTargetOf is the folder the active pane shows now.
func (m *model) cmdTargetOf() cmdTarget {
	p := m.activePane()
	return cmdTarget{pane: p.id, src: p.source, path: p.path, dirID: p.dirID}
}

// errTargetMoved is a line typed for a folder the active pane no longer shows.
var errTargetMoved = errors.New("the folder changed while you typed")

// runCmdline runs line from the command line on the active pane, if it still shows the
// folder target. It returns false, with the refusal, when the line was not run, so that the
// dialog keeps it as the draft; errTargetMoved is not reported, the dialog says it.
func (m *model) runCmdline(line string, target cmdTarget) (tea.Cmd, bool, error) {
	p := m.activePane()
	if m.cmdTargetOf() != target {
		return nil, false, errTargetMoved
	}
	if t, ok := cmdCd(line); ok {
		cmd, err := m.cdTo(p, t)
		if err != nil {
			return m.reportError(err), false, err
		}
		return tea.Batch(m.recordCmd(line), cmd), true, nil
	}
	dir, dirID, note := p.path, p.dirID, ""
	if err := localOnly(cmdAction, p.source); err != nil {
		if !shellBacked(p.source) {
			return m.reportError(err), false, err
		}
		// The folder the pane came from: its identity is not known, only that it is a folder.
		dir, dirID = p.backDir(), fileID{}
		note = fmt.Sprintf("%s ran in %s, the folder the pane came from", cmdAction, dir)
	}
	program, why := m.cfg.Shell.program(os.Getenv)
	if why != "" {
		m.logNotice(why)
	}
	pause := m.cfg.Shell.pauses()
	argv := cmdArgv(program, line, pause)
	env := cmdEnv(dir, line, m.shellLevel)
	run := func() tea.Msg {
		f, err := openRunDir(cmdAction, dir, dirID)
		if err != nil {
			return cmdRefusedMsg{line: line, err: err}
		}
		msg := runWith(cmdAction, argv, dir, noPane, "", runOptions{env: env, shown: pause, note: note, dirFile: f, passDir: true})
		var refused *notStartedError
		if exited, ok := msg.(programExitedMsg); ok && errors.As(exited.err, &refused) {
			return cmdRefusedMsg{line: line, err: exited.err} // No terminal took it: the line is not lost
		}
		return msg
	}
	return tea.Batch(m.recordCmd(line), run), true, nil
}

// cmdRefusedMsg reports a line the command refused to run: the folder was not the one
// listed any more, or a session found no terminal for it. The line is the draft again, unless another one was typed meanwhile.
type cmdRefusedMsg struct {
	line string
	err  error
}

func (msg cmdRefusedMsg) apply(m *model) tea.Cmd {
	if m.cmdDraft.text == "" {
		m.cmdDraft = cmdDraft{text: msg.line, cursor: len([]rune(msg.line))}
	}
	return m.reportError(msg.err)
}

// recordCmd adds line to the history and returns the command that saves it, if any.
func (m *model) recordCmd(line string) tea.Cmd {
	added, err := m.cmdHistory.record(line)
	if err != nil {
		m.logNotice(fmt.Sprintf("%s: %v", cmdAction, err))
	}
	if !added {
		return nil
	}
	h := m.cmdHistory
	return func() tea.Msg { return cmdHistorySavedMsg{err: h.save()} }
}

// cmdHistorySavedMsg reports a save of the command history.
type cmdHistorySavedMsg struct {
	err error
}

func (msg cmdHistorySavedMsg) apply(m *model) tea.Cmd { return m.historyFailed(msg.err) }

// cmdHistoryLoadedMsg reports the load of the command history at start.
type cmdHistoryLoadedMsg struct {
	err error
}

func (msg cmdHistoryLoadedMsg) apply(m *model) tea.Cmd { return m.historyFailed(msg.err) }

// historyFailed reports err from the history store: the first one with a toast, the
// next ones in the log only, since every command would repeat it.
func (m *model) historyFailed(err error) tea.Cmd {
	if err == nil {
		return nil
	}
	if m.historyWarned {
		m.logNotice(err.Error())
		return nil
	}
	m.historyWarned = true
	return m.reportError(err)
}

// loadHistoryCmd reads the history file, for Init.
func loadHistoryCmd(h *cmdHistory) tea.Cmd {
	return func() tea.Msg { return cmdHistoryLoadedMsg{err: h.load()} }
}

// setHistoryLimit applies [shell] history_size to the history, if it has a file.
func (m *model) setHistoryLimit() {
	if m.cmdHistory.path != "" {
		m.cmdHistory.setLimit(m.cfg.Shell.historySize())
	}
}

// cdSpecial are the characters that make a "cd" line more than a plain cd: the shell would
// expand, redirect, chain or comment something, so it runs in the shell as typed.
const cdSpecial = "$`;&|<>(){}*?[]!#=%^\n\r\t"

// cdTarget is where a plain "cd" goes: home (no argument), back ("-") or path, as typed
// after expanding a leading "~".
type cdTarget struct {
	home, back bool
	path       string
}

// cmdCd reads line as a plain cd (see the rules at the top), and reports false for any
// other line. The command word, "--" and "~" count only as typed, never quoted or escaped:
// "\cd" and "'cd'" skip an alias, which only the shell knows of.
func cmdCd(line string) (cdTarget, bool) {
	if strings.ContainsAny(line, cdSpecial) || strings.ContainsFunc(line, func(r rune) bool { return r != ' ' && unicode.IsSpace(r) }) {
		return cdTarget{}, false // A blank the shell may not split words at, as Fields does
	}
	raw := strings.Fields(line)
	if len(raw) == 0 || raw[0] != "cd" {
		return cdTarget{}, false
	}
	raw = raw[1:]
	if len(raw) > 0 && raw[0] == "--" {
		raw = raw[1:]
	}
	if len(raw) == 0 {
		return cdTarget{home: true}, true
	}
	// The rest of the line after "cd" and "--", as typed: one word, as splitCommand reads it.
	rest := strings.TrimLeft(line, " ")
	rest = strings.TrimLeft(strings.TrimPrefix(rest, "cd"), " ")
	if strings.HasPrefix(rest, "--") && strings.TrimLeft(rest[2:], " ") != rest[2:] {
		rest = strings.TrimLeft(rest[2:], " ")
	}
	rest = strings.TrimRight(rest, " ")
	words, err := splitCommand(rest)
	if err != nil || len(words) != 1 || words[0] == "" {
		return cdTarget{}, false
	}
	arg := words[0]
	switch {
	case arg == "-" && rest == "-":
		return cdTarget{back: true}, true
	case strings.HasPrefix(arg, "-"), strings.HasPrefix(arg, "+"):
		return cdTarget{}, false // An option (-P, -L), "-N" or "+N" of a directory stack
	case strings.HasPrefix(rest, "~"):
		// "~" or "~/..." with nothing quoted or escaped: "~user" and ~"/a" are the shell's.
		if strings.ContainsAny(rest, `'"\`) || (rest != "~" && !strings.HasPrefix(rest, "~/")) {
			return cdTarget{}, false
		}
		return cdTarget{home: true, path: strings.TrimPrefix(strings.TrimPrefix(rest, "~"), "/")}, true
	case strings.HasPrefix(arg, "~"):
		return cdTarget{}, false // A quoted or escaped "~": the shell's, as typed
	}
	return cdTarget{path: arg}, true
}

// errCdRelative refuses a relative cd from a pane on no local folder.
var errCdRelative = errors.New("a relative path needs a pane on a local folder; give the full path")

// cdTo moves pane p where t says: the pane moves once the folder is listed, as everywhere.
func (m *model) cdTo(p *pane, t cdTarget) (tea.Cmd, error) {
	what := cmdAction + ": cd"
	if t.back {
		if !canGoBack(m) {
			return nil, fmt.Errorf("%s -: no earlier folder in the pane's history", what)
		}
		return m.goBack(), nil
	}
	dir := t.path
	switch {
	case t.home:
		home, err := os.UserHomeDir()
		if err != nil {
			return nil, fmt.Errorf("%s: %w", what, err)
		}
		dir = filepath.Join(home, t.path)
	case !filepath.IsAbs(dir):
		if !isLocal(p.source) {
			return nil, fmt.Errorf("%s: %w", what, errCdRelative)
		}
		dir = filepath.Join(p.path, dir)
	}
	return p.loadDirectoryCmd(localFS{}, filepath.Clean(dir), ""), nil
}

// cmdlineOnTop reports whether the command line, or its insert menu, is the dialog on top,
// whose line hides a toast or a notice.
func (m *model) cmdlineOnTop() bool {
	if n := len(m.modals); n > 0 {
		switch m.modals[n-1].(type) {
		case cmdlineModal, insertMenu:
			return true
		}
	}
	return false
}

// releaseToasts starts again the time of a toast or a notice whose time ran out while the
// command line hid it (model.toastHeld, noticeHeld): it shows for its full time now.
func (m *model) releaseToasts() tea.Cmd {
	var cmds []tea.Cmd
	if m.toastHeld && m.toast != "" {
		id := m.toastID
		cmds = append(cmds, tea.Tick(toastDuration, func(time.Time) tea.Msg { return toastExpiredMsg{id: id} }))
	}
	if m.noticeHeld && m.notice != "" {
		id := m.noticeID
		cmds = append(cmds, tea.Tick(toastDuration, func(time.Time) tea.Msg { return noticeExpiredMsg{id: id} }))
	}
	m.toastHeld, m.noticeHeld = false, false
	return tea.Batch(cmds...)
}
