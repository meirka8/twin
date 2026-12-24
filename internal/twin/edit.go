package twin

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
)

// Edit (F4) runs the user's editor on the file under the cursor, in Twin's terminal: Twin
// steps aside until it exits, then reads both panes again. New File (Shift+F4) creates an
// empty file, never over an existing one, and edits it.

// defaultEditor runs when neither $VISUAL nor $EDITOR is set.
const defaultEditor = "vi"

// The actions' names in their messages.
const (
	editAction    = "Edit"
	newFileAction = "New File"
)

// execProcess runs a program in Twin's terminal while Twin is suspended (see
// flushingExec). Tests replace it, so that they never take over the terminal.
var execProcess = func(c *exec.Cmd, fn tea.ExecCallback) tea.Cmd {
	return tea.Exec(&flushingExec{Cmd: c}, fn)
}

// programInTerminal is execProcess, except in a process where a Session (session.go) ran,
// which runs the program in a terminal emulator (terminal_host.go) or refuses it: every
// program Twin runs in its terminal goes through here. hosted is for a session only.
func programInTerminal(c *exec.Cmd, hosted hostedHooks, fn tea.ExecCallback) tea.Cmd {
	if h, ok := inSession(); ok {
		return h.exec(&flushingExec{Cmd: c, hosted: hosted}, fn)
	}
	return execProcess(c, fn)
}

// hostedHooks are what a command does around a program that runs in a terminal emulator,
// which takes a while to open and leaves Twin in use. In twin-fm the program starts at once
// with Twin suspended, and none is used. Each may be nil.
type hostedHooks struct {
	// recheck looks again at what the command checked, right before the program is handed
	// over; its error refuses it.
	recheck func() error
	// sent lets go of what the program was given, once it has it.
	sent func()
	// plugin: it is a terminal plugin, which is not left to run without the session; kill,
	// once closed, ends it at once (plugin_terminal.go).
	plugin bool
	kill   <-chan struct{}
}

// noPane is the paneID of a program run for no pane in particular.
const noPane = -1

// editorCommand returns the user's editor as a program and its arguments: $VISUAL, else
// $EDITOR, else vi. A variable with arguments ("code -w") is split into words as a shell
// splits them (see splitCommand), without running a shell.
func editorCommand() ([]string, error) {
	for _, env := range []string{"VISUAL", "EDITOR"} {
		value := os.Getenv(env)
		if strings.TrimSpace(value) == "" {
			continue
		}
		argv, err := splitCommand(value)
		if err != nil {
			return nil, fmt.Errorf("$%s: %w", env, err)
		}
		return argv, nil
	}
	return []string{defaultEditor}, nil
}

// splitCommand splits s into words the way a shell does, and does nothing else: blanks
// separate words, 'single quotes' keep everything as it is, "double quotes" keep
// everything but a backslash before $, `, ", \ or a newline, and a backslash outside
// quotes keeps the next character. Nothing is expanded: $HOME, `cmd`, $(cmd), ~, * and
// ; are kept as they are written. An unfinished quote or a backslash at the end is an
// error, as is a command with no word.
func splitCommand(s string) ([]string, error) {
	var words []string
	var word strings.Builder
	inWord := false
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch r {
		case ' ', '\t', '\n':
			if inWord {
				words = append(words, word.String())
				word.Reset()
				inWord = false
			}
		case '\\':
			i++
			if i == len(runes) {
				return nil, fmt.Errorf("%q ends in a backslash", s)
			}
			inWord = true
			if runes[i] != '\n' { // A backslash and a newline go on the next line
				word.WriteRune(runes[i])
			}
		case '\'':
			end := indexRune(runes, i+1, '\'')
			if end < 0 {
				return nil, fmt.Errorf("%q has a ' that is not closed", s)
			}
			word.WriteString(string(runes[i+1 : end]))
			inWord, i = true, end
		case '"':
			inWord = true
			closed := false
			for i++; i < len(runes); i++ {
				c := runes[i]
				if c == '"' {
					closed = true
					break
				}
				if c == '\\' && i+1 < len(runes) && strings.ContainsRune("$`\"\\\n", runes[i+1]) {
					i++
					if runes[i] != '\n' {
						word.WriteRune(runes[i])
					}
					continue
				}
				word.WriteRune(c)
			}
			if !closed {
				return nil, fmt.Errorf("%q has a \" that is not closed", s)
			}
		default:
			inWord = true
			word.WriteRune(r)
		}
	}
	if inWord {
		words = append(words, word.String())
	}
	if len(words) == 0 || words[0] == "" {
		return nil, fmt.Errorf("%q names no program", s)
	}
	return words, nil
}

// indexRune returns the index of the first r in runes at or after from, or -1.
func indexRune(runes []rune, from int, r rune) int {
	for i := from; i < len(runes); i++ {
		if runes[i] == r {
			return i
		}
	}
	return -1
}

// programExitedMsg reports a program that ran in Twin's terminal (the editor, or an
// [[open]] rule with terminal = true). ran says whether it started at all; if it did, it
// may have changed any file, so both panes are read again.
type programExitedMsg struct {
	err    error
	ran    bool
	paneID int    // The pane to put the cursor on focus, or noPane
	focus  string // A path, or "" for where the cursor is
	// shown: a failing exit status goes to the log without a toast: it was shown already
	// (the user menu's pause) or is the status of whatever the user typed last (Shell).
	shown  bool
	note   string // Shown when Twin returns, if no error is (see runOptions.note)
	relist bool   // Read the drives again (see runOptions.relist)
}

func (msg programExitedMsg) apply(m *model) tea.Cmd {
	m.resendImages() // The program may have cleared them
	cmds := []tea.Cmd{}
	if msg.shown && isExitStatus(msg.err) {
		m.logNotice(msg.err.Error())
	} else {
		cmds = append(cmds, m.reportError(msg.err))
	}
	if msg.note != "" { // An error toast, if any, hides it
		cmds = append(cmds, m.notify(msg.note))
	}
	if msg.relist { // udisksctl ran (or did not start): what it changed shows
		cmds = append(cmds, m.drivesChanged())
	}
	if msg.ran {
		for _, p := range m.panes() {
			focus := ""
			if p.id == msg.paneID {
				focus = msg.focus
			}
			if m.inWindow() && p.pending != 0 {
				// The user is on the way to another folder, perhaps: a refresh would call
				// the pane back.
				cmds = append(cmds, m.rereadLater(p))
				continue
			}
			cmds = append(cmds, p.refreshCmd(focus))
		}
	}
	return tea.Batch(cmds...)
}

// paneRereadMsg rereads the pane paneID, if it is shown, once no listing is on its way to
// it: a program that ended while the user was moving it. One that does not come by until
// (by keyClock) is not waited for: the pane is read again at once, since that listing may be
// from before the program's changes, but for a pane on its way to another folder, which is
// left alone.
type paneRereadMsg struct {
	paneID int
	until  time.Time
}

// rereadLater reads p again once the listing on its way to it has come.
func (m *model) rereadLater(p *pane) tea.Cmd {
	return m.whenListed(paneRereadMsg{paneID: p.id, until: m.keyClock().Add(pluginHoldMax)})
}

func (msg paneRereadMsg) apply(m *model) tea.Cmd {
	p := m.shownPane(msg.paneID)
	switch {
	case p == nil:
		return nil // A hidden tab is read again when it is shown
	case p.pending != 0 && m.keyClock().Before(msg.until):
		return m.whenListed(msg)
	case p.leaving():
		return nil
	}
	return p.refreshCmd("")
}

// notStartedError is why a session did not hand a program over to a terminal at all: the
// callers of programInTerminal then say it is not the program's failure, and read nothing
// again.
type notStartedError struct{ err error }

func (e *notStartedError) Error() string { return e.err.Error() }
func (e *notStartedError) Unwrap() error { return e.err }

// isExitStatus reports whether err is how a program that ran ended: in Twin's terminal, or
// in a terminal emulator (terminal_host.go).
func isExitStatus(err error) bool {
	var exit *exec.ExitError
	var hosted *hostedExitError
	return errors.As(err, &exit) || errors.As(err, &hosted)
}

// runInTerminal runs argv in directory dir in Twin's terminal, Twin suspended meanwhile,
// and returns the message that starts it; what names it in an error. Called in a command,
// since finding the program reads the disk. The arguments go to the program as they are,
// never through a shell.
func runInTerminal(what string, argv []string, dir string, paneID int, focus string) tea.Msg {
	return runWith(what, argv, dir, paneID, focus, runOptions{})
}

// runOptions are what runWith may change about how a program runs in Twin's terminal.
type runOptions struct {
	env   []string // The program's environment; nil for Twin's, with absoluteEnv applied
	shown bool     // A failing exit status is only logged (see programExitedMsg.shown)
	// tooBig, if set, is what a failure to start for too long an argument list (E2BIG)
	// says, after what.
	tooBig string
	// note is what the status bar says when Twin returns from a program that ran.
	note string
	// dirFile, if set, is dir opened (openRunDir): the program starts in that folder, through
	// its descriptor, whatever dir's path leads to by then. runWith closes it.
	dirFile *os.File
	// passDir also gives the program dirFile as its fd 3, for the command line's check
	// that the folder it changes to is still that one (cmdArgv).
	passDir bool
	// relist reads the drives again when Twin is back: the program was udisksctl, run in
	// the terminal for polkit to ask (offerDriveTerminal).
	relist bool
	// recheck looks again at the files the program is given, in a session only (see
	// hostedHooks).
	recheck func() error
}

// runWith is runInTerminal with opts.
func runWith(what string, argv []string, dir string, paneID int, focus string, opts runOptions) tea.Msg {
	c := exec.Command(argv[0], argv[1:]...)
	c.Dir = dir
	c.Env = opts.env
	if c.Env == nil { // Twin's, but never a PATH that searches the folder it runs in
		c.Env = absoluteEnv(os.Environ())
	}
	if f := opts.dirFile; f != nil {
		// The child changes to it after the fork, where it still has the descriptor.
		c.Dir = fmt.Sprintf("/proc/self/fd/%d", f.Fd())
		if opts.passDir {
			c.ExtraFiles = []*os.File{f} // fd 3
		}
	}
	// What the program inherits is what exec gives it, plus Bubble Tea's own: its input
	// reader (cancelreader) opens an epoll descriptor without O_CLOEXEC, which every program
	// run here inherits. That is Bubble Tea's to fix, not something a program can use.
	if c.Err != nil { // Not found: nothing to suspend Twin for
		closeDir(opts.dirFile)
		return programExitedMsg{err: fmt.Errorf("%s: %w", what, c.Err), paneID: paneID, relist: opts.relist}
	}
	if _, window := inSession(); window {
		// Twin was in use while the program ran: the cursor stays where the user has it now.
		focus = ""
	}
	// The folder held open all the while would keep its drive from being unmounted.
	hosted := hostedHooks{recheck: opts.recheck, sent: func() { closeDir(opts.dirFile) }}
	return programInTerminal(c, hosted, func(err error) tea.Msg {
		closeDir(opts.dirFile) // The program has run: the folder is not needed any more
		var refused *notStartedError
		ran, note := true, opts.note
		if errors.As(err, &refused) {
			ran, note = false, ""
		}
		switch {
		case errors.Is(err, syscall.E2BIG) && opts.tooBig != "":
			err = fmt.Errorf("%s: %s (%w)", what, opts.tooBig, err)
		case !ran:
			err = fmt.Errorf("%s: %w", what, err)
		case err != nil:
			err = fmt.Errorf("%s: %s: %w", what, argv[0], err)
		}
		return programExitedMsg{err: err, ran: ran, paneID: paneID, focus: focus, shown: opts.shown, note: note, relist: opts.relist}
	})()
}

// closeDir closes the folder a program was to start in, if there is one.
func closeDir(f *os.File) {
	if f != nil {
		_ = f.Close()
	}
}

// checkAbsolute refuses a path that is not absolute. The file goes to the editor or the
// opener without "--" before it, since not every program takes "--" and an [[open]] rule
// may put the path inside an option ("--file={}"); a path that starts with "/" is never
// taken for an option, even for a file named "-rf".
func checkAbsolute(action, path string) error {
	if !filepath.IsAbs(path) {
		return fmt.Errorf("%s: %q is not an absolute path", action, path)
	}
	return nil
}

// editFileCmd runs the editor on the file f of src, for the pane with paneID, whose cursor
// stays on the file: in a split if split says so (multiplexer.go), else in Twin's terminal.
// A file listed is refused if it is no longer the file listed (see unchanged); a search
// result also if its folder is not the one it was found in.
func editFileCmd(paneID int, src Source, f file, split splitPlan) tea.Cmd {
	path := f.Path
	return func() tea.Msg {
		if err := localFiles(editAction, src); err != nil {
			return programExitedMsg{err: err}
		}
		check := unchanged
		if s, ok := src.(*searchSource); ok {
			check = s.checkResult
		}
		if err := checkAbsolute(editAction, path); err != nil {
			return programExitedMsg{err: err}
		}
		recheck := func() error {
			if err := check(f); err != nil {
				return err
			}
			// Checked before Twin steps aside: an editor would hang on a FIFO, or read a device
			// for ever.
			info, err := os.Stat(path)
			if err != nil {
				return err
			}
			if !info.Mode().IsRegular() {
				return fmt.Errorf("%s is not a regular file", filepath.Base(path))
			}
			return nil
		}
		if err := recheck(); err != nil {
			return programExitedMsg{err: fmt.Errorf("%s: %w", editAction, err)}
		}
		argv, err := editorCommand()
		if err != nil {
			return programExitedMsg{err: fmt.Errorf("%s: %w", editAction, err)}
		}
		argv = append(argv, path)
		what := fmt.Sprintf("%s %s", editAction, filepath.Base(path))
		if msg, ok := split.start(editAction, what, argv, filepath.Dir(path), ""); ok {
			return msg
		}
		return runWith(what, argv, filepath.Dir(path), paneID, path, runOptions{recheck: recheck})
	}
}

// edit edits the file under the cursor of the active pane: in a split with [shell] split =
// "auto" and a multiplexer, else in Twin's terminal. Only a local file: a folder, a file of
// the trash (copy it out first) or of another source is refused.
func (m *model) edit() tea.Cmd { return m.editWith(m.splitPlan(false)) }

// editSplit edits the file under the cursor as edit does, always in a new pane of the
// multiplexer.
func (m *model) editSplit() tea.Cmd { return m.editWith(m.splitPlan(true)) }

// editWith edits the file under the cursor as split says.
func (m *model) editWith(split splitPlan) tea.Cmd {
	p := m.activePane()
	f, ok := p.cursorFile()
	if err := localFiles(editAction, p.source); err != nil {
		return m.reportError(err)
	}
	if !ok || f.IsDir || f.IsParent {
		return m.reportError(fmt.Errorf("%s: only a file can be edited", editAction))
	}
	return editFileCmd(p.id, p.source, f, split)
}

// newFile asks for a name and creates an empty file of that name in the active pane's
// directory, then edits it.
func (m *model) newFile() tea.Cmd {
	p := m.activePane()
	if err := localOnly(newFileAction, p.source); err != nil {
		return m.reportError(err)
	}
	id, src, dir := p.id, p.source, p.path
	m.openModal(newInputModal("New file: ", func(m *model, name string) tea.Cmd {
		if name == "" {
			return nil // Nothing typed: as good as Esc
		}
		if err := checkFileName(name); err != nil {
			return m.reportError(fmt.Errorf("%s: %w", newFileAction, err))
		}
		return createFileCmd(id, src, dir, name)
	}))
	return nil
}

// fileCreatedMsg reports a file made by New File.
type fileCreatedMsg struct {
	err    error
	paneID int    // The pane that asked for the file
	source Source // Where it was created
	dirID  fileID // Identity of the directory it was created in
	path   string
}

// apply reloads every pane on the directory the file was created in, with the cursor of
// the pane that asked on it, and edits it.
func (msg fileCreatedMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		return m.reportError(msg.err)
	}
	var cmds []tea.Cmd
	for _, p := range m.panesShowing(msg.source, filepath.Dir(msg.path), msg.dirID) {
		focus := ""
		if p.id == msg.paneID {
			focus = msg.path
		}
		cmds = append(cmds, p.reloadCmd(focus))
	}
	return tea.Batch(append(cmds, editFileCmd(msg.paneID, msg.source, file{Name: filepath.Base(msg.path), Path: msg.path}, m.splitPlan(false)))...)
}

// createFileCmd creates the empty file name in directory dir of src for the pane with
// paneID. It never replaces anything: if an entry of that name is there, even one that
// appeared after the name was typed, it is an error. The name is checked here as well
// as where it is typed.
func createFileCmd(paneID int, src Source, dir, name string) tea.Cmd {
	return func() tea.Msg {
		path := filepath.Join(dir, name)
		msg := fileCreatedMsg{paneID: paneID, source: src, path: path}
		if err := localOnly(newFileAction, src); err != nil {
			msg.err = err
			return msg
		}
		if err := checkFileName(name); err != nil {
			msg.err = fmt.Errorf("%s: %w", newFileAction, err)
			return msg
		}
		// O_EXCL: the file is created here or the call fails; a symlink of that name,
		// even a broken one, is not followed.
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0666)
		switch {
		case errors.Is(err, fs.ErrExist):
			msg.err = fmt.Errorf("%s: %s already exists; nothing was replaced", newFileAction, name)
			return msg
		case err != nil:
			msg.err = fmt.Errorf("%s: %w", newFileAction, err)
			return msg
		}
		if err := f.Close(); err != nil {
			msg.err = fmt.Errorf("%s: %w", newFileAction, err)
			return msg
		}
		msg.dirID = localID(dir, true)
		return msg
	}
}
