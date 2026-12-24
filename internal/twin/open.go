package twin

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/gabriel-vasile/mimetype"
)

// Enter on a file opens it: with the program of the first [[open]] rule of the config that
// matches it, or else with xdg-open. A program with a window starts detached (launch); one
// that runs in the terminal (terminal = true) takes over Twin's screen until it exits.

// openRule is one [[open]] entry of the config:
//
//	[[open]]
//	match = "*.pdf"          # a pattern for the file's name, case-insensitive
//	mime = "image/*"         # or the type its content has, as gabriel-vasile/mimetype tells it
//	command = ["zathura", "{}"]
//	terminal = false         # true: run it in Twin's terminal, as the editor runs
//
// A rule with both match and mime needs both to match. "{}" in the command stands for the
// file's path; a command without one gets the path as its last argument. The command runs
// without a shell, so a file's name is never read as anything but a name.
type openRule struct {
	Match    string   `toml:"match"`
	MIME     string   `toml:"mime"`
	Command  []string `toml:"command"`
	Terminal bool     `toml:"terminal"`
}

// pathPlaceholder stands for the file's path in an [[open]] command.
const pathPlaceholder = "{}"

// checkOpenRules reports the [[open]] rules that could never run, naming each by its place
// in the file: open[1] is the first.
func checkOpenRules(rules []openRule) error {
	var errs []error
	for i, r := range rules {
		where := fmt.Sprintf("open[%d]", i+1)
		if r.Match == "" && r.MIME == "" {
			errs = append(errs, fmt.Errorf("%s: give match (a name pattern, like \"*.pdf\") or mime (a type, like \"image/*\")", where))
		}
		if r.Match != "" {
			if strings.Contains(r.Match, "/") {
				errs = append(errs, fmt.Errorf("%s: match %q has a \"/\"; it is matched against the file's name only", where, r.Match))
			} else if _, err := filepath.Match(r.Match, ""); err != nil {
				errs = append(errs, fmt.Errorf("%s: match %q is not a pattern: %w", where, r.Match, err))
			}
		}
		if r.MIME != "" && !validMIMEPattern(r.MIME) {
			errs = append(errs, fmt.Errorf("%s: mime %q is not a type; write one like \"application/pdf\" or \"image/*\"", where, r.MIME))
		}
		switch {
		case len(r.Command) == 0 || r.Command[0] == "":
			errs = append(errs, fmt.Errorf("%s: command is empty; write the program and its arguments, like [\"zathura\", \"{}\"]", where))
		case strings.Contains(r.Command[0], pathPlaceholder):
			errs = append(errs, fmt.Errorf("%s: command starts with %q, but the program cannot be the file itself; write the program first", where, r.Command[0]))
		}
	}
	return errors.Join(errs...)
}

// validMIMEPattern reports whether p is a type ("image/png") or a type's family
// ("image/*"): a "*" is the whole subtype or nothing, since "image/x-*" would never match.
func validMIMEPattern(p string) bool {
	kind, sub, ok := strings.Cut(p, "/")
	return ok && kind != "" && sub != "" && !strings.ContainsAny(kind+sub, "/; \t") &&
		!strings.Contains(kind, "*") && (sub == "*" || !strings.Contains(sub, "*"))
}

// matchesName reports whether the rule's name pattern, if it has one, matches name. Case
// does not count: "*.pdf" opens "Paper.PDF" too.
func (r openRule) matchesName(name string) bool {
	if r.Match == "" {
		return true
	}
	ok, _ := filepath.Match(strings.ToLower(r.Match), strings.ToLower(name))
	return ok
}

// matchesMIME reports whether the rule's type, if it has one, is the file's type mt or one
// it derives from: "text/plain" matches a Go file, which mimetype calls text/x-go.
// application/octet-stream, which every type derives from, matches only a file of no
// known type. A file whose type is unknown (nil) matches no rule with a type.
func (r openRule) matchesMIME(mt *mimetype.MIME) bool {
	if r.MIME == "" {
		return true
	}
	pattern := strings.ToLower(r.MIME)
	for t := mt; t != nil; t = t.Parent() {
		if t != mt && t.Parent() == nil {
			break // The root, application/octet-stream
		}
		if family, ok := strings.CutSuffix(pattern, "/*"); ok {
			kind, _, _ := strings.Cut(t.String(), "/")
			if strings.EqualFold(kind, family) {
				return true
			}
		} else if t.Is(pattern) {
			return true
		}
	}
	return false
}

// argv returns the rule's command for the file at path: "{}" replaced by the path, or the
// path added at the end when no argument has "{}".
func (r openRule) argv(path string) []string {
	argv := make([]string, len(r.Command))
	placed := false
	for i, arg := range r.Command {
		if strings.Contains(arg, pathPlaceholder) {
			placed = true
			arg = strings.ReplaceAll(arg, pathPlaceholder, path)
		}
		argv[i] = arg
	}
	if !placed {
		argv = append(argv, path)
	}
	return argv
}

// pickOpener returns the first rule that matches the file called name, or false if none
// does. detect tells the file's type; it is called once at most, and only when a rule with
// a type is reached, since it reads the file.
func pickOpener(rules []openRule, name string, detect func() *mimetype.MIME) (openRule, bool) {
	var mt *mimetype.MIME
	detected := false
	for _, r := range rules {
		if !r.matchesName(name) {
			continue
		}
		if r.MIME != "" && !detected {
			mt, detected = detect(), true
		}
		if r.matchesMIME(mt) {
			return r, true
		}
	}
	return openRule{}, false
}

// mimeHead is how much of a file is read to tell its type: mimetype's own default.
const mimeHead = 3072

// detectMIME tells the type of the file at path of src from its first bytes; nil if it
// cannot be read (a FIFO or a device is not opened; see localFS.Open). That is not
// reported, on purpose: such a file matches no rule by type, so it goes to a rule by name or
// to xdg-open, and the program that tries to open it reports what is wrong.
func detectMIME(src Source, path string) *mimetype.MIME {
	head, _, err := readHead(src, path, mimeHead)
	if err != nil {
		return nil
	}
	return mimetype.Detect(head)
}

// launch starts the program argv in directory dir, detached from Twin: in a session of its
// own, so that it is not stopped with Twin's terminal, with standard input and output on
// /dev/null, so that it never writes over the screen. It waits launchGrace for the program
// to fail early, as xdg-open does when nothing opens the file, and reports that; after
// that, how it ends is not Twin's business. Tests replace it, so that they never start one.
var launch = startDetached

// launchGrace is how long launch waits for a program that fails at once.
const launchGrace = time.Second

func startDetached(dir string, argv []string) error {
	c := exec.Command(argv[0], argv[1:]...)
	c.Dir = dir
	c.Env = absoluteEnv(os.Environ()) // No PATH entry that is the folder it runs in (a pane's)
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	// Stdin, Stdout and Stderr are nil: the null device.
	if err := c.Start(); err != nil {
		return err
	}
	// Buffered: the goroutine that reaps the program, so that it never stays a zombie,
	// never blocks on a send nobody waits for any more.
	done := make(chan error, 1)
	go func() { done <- c.Wait() }()
	select {
	case err := <-done:
		return explainExit(argv[0], err)
	case <-time.After(launchGrace):
		return nil // Still running: a program with a window, as expected
	}
}

// explainExit says what err, the early exit of program, means where it is known: the exit
// codes of xdg-open.
func explainExit(program string, err error) error {
	var exit *exec.ExitError
	if !errors.As(err, &exit) || filepath.Base(program) != "xdg-open" {
		return err
	}
	switch exit.ExitCode() {
	case 2:
		return fmt.Errorf("%w: the file is not there", err)
	case 3:
		return fmt.Errorf("%w: no program to open it with (add an [[open]] rule)", err)
	case 4:
		return fmt.Errorf("%w: the program that opens it failed", err)
	}
	return err
}

// fileOpenedMsg reports a program started on a file: only a failure to start is reported.
// hint, when set, is a notice for the user either way (what to install to browse the file).
type fileOpenedMsg struct {
	err  error
	hint string
}

func (msg fileOpenedMsg) apply(m *model) tea.Cmd {
	switch {
	case msg.hint == "":
		return m.reportError(msg.err)
	case msg.err != nil:
		return m.reportError(fmt.Errorf("%w. %s", msg.err, msg.hint))
	}
	return m.notify(msg.hint)
}

// openFileMsg asks for the file f of src, listed in the pane paneID on dir, to be opened,
// with the [[open]] rules of the config at the time it arrives; or entered, if it is an
// archive Enter enters (see archive_source.go).
type openFileMsg struct {
	paneID int
	src    Source
	dir    string
	f      file
}

func (msg openFileMsg) apply(m *model) tea.Cmd {
	if m.cfg.Archives.enterOn() && !openedByName(m.cfg.Open, msg.f.Name) {
		return enterOrOpenCmd(msg, m.cfg.Open)
	}
	if err := localOnly("Open", msg.src); err != nil {
		return m.reportError(err)
	}
	return openWithCmd(msg.src, msg.f.Path, m.cfg.Open)
}

// openFileCmd opens the file f of src (Enter on a file) that the pane paneID lists on dir,
// with the program the config's [[open]] rules choose, or else its default application;
// an archive, it enters.
func openFileCmd(paneID int, src Source, dir string, f file) tea.Cmd {
	return func() tea.Msg { return openFileMsg{paneID: paneID, src: src, dir: dir, f: f} }
}

// openWithCmd opens the file at path of src with the first of rules that matches it, or
// else with xdg-open. It reads the file's head here, off the UI thread, if a rule asks
// for its type.
func openWithCmd(src Source, path string, rules []openRule) tea.Cmd {
	return func() tea.Msg {
		if err := localOnly("Open", src); err != nil {
			return fileOpenedMsg{err: err}
		}
		if err := checkAbsolute("Open", path); err != nil {
			return fileOpenedMsg{err: err}
		}
		name, dir := filepath.Base(path), filepath.Dir(path)
		argv := []string{"xdg-open", path}
		rule, ok := pickOpener(rules, name, func() *mimetype.MIME { return detectMIME(src, path) })
		if ok {
			argv = rule.argv(path)
		}
		if ok && rule.Terminal {
			id := localID(path, true)
			return runWith("open "+name, argv, dir, noPane, "", runOptions{recheck: func() error {
				if id.known() && !id.same(localID(path, true)) {
					return fmt.Errorf("%s was replaced while the terminal opened; open it again", name)
				}
				return nil
			}})
		}
		if err := launch(dir, argv); err != nil {
			return fileOpenedMsg{err: fmt.Errorf("open %s: %s: %w", name, argv[0], err)}
		}
		return fileOpenedMsg{}
	}
}
