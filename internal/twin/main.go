package twin

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"slices"
	"sync/atomic"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
)

// version is set at release time with
// -ldflags "-X github.com/meirka8/twin/internal/twin.version=...".
var version = ""

// versionLine is what --version prints: the command's name and the version.
func versionLine(v string, info *debug.BuildInfo) string { return "twin-fm " + versionString(v, info) }

// versionString is the version for --version: the tag set by the linker in a release, else
// what the toolchain recorded in the binary: a pseudo-version for a go build in a git checkout,
// else the commit.
func versionString(v string, info *debug.BuildInfo) string {
	if v != "" {
		return v
	}
	if info == nil {
		return "unknown"
	}
	if mv := info.Main.Version; mv != "" && mv != "(devel)" {
		return mv
	}
	var rev, dirty string
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			if s.Value == "true" {
				dirty = "-dirty"
			}
		}
	}
	if rev == "" {
		return "devel"
	}
	return "devel-" + rev[:min(len(rev), 12)] + dirty
}

// runTwin runs m until it quits or ctx is cancelled (by a signal), then cancels the jobs
// still queued or running and waits up to quitWait for them to clean up, saying on stderr
// if one did not.
func runTwin(ctx context.Context, m model, stderr io.Writer, opts ...tea.ProgramOption) (tea.Model, error) {
	final, err := tea.NewProgram(m, append([]tea.ProgramOption{tea.WithContext(ctx)}, opts...)...).Run()
	if !endRun(m, final, quitWait) {
		_, _ = fmt.Fprintln(stderr, "twin-fm: "+errJobLeft.Error())
	}
	return final, err
}

// errJobLeft is a job that did not stop in time when Twin ended.
var errJobLeft = errors.New("a job did not stop in time; a .twin-copy-* temporary file may be left at its destination")

// endRun is what follows the end of the program's loop, in twin-fm (runTwin) and in a
// Session (Close) alike: m is the model the run started from (its jobs and connections are
// every copy's), final the one it ended with, nil after a panic. It reports whether every
// job stopped within wait.
func endRun(m model, final tea.Model, wait time.Duration) bool {
	if fm, ok := final.(model); ok {
		fm.stopWatching() // A window close ends Run without Quit, which closes the watcher
	}
	// A copy or move still running is cancelled, and removes its temporary file.
	stopped := m.jobs.stop(wait)
	// SFTP connections end, and the ssh control masters with them (ssh_transport.go).
	if m.sftp != nil {
		m.sftp.closeAll()
	}
	return stopped
}

// afterRun is what follows endRun, in twin-fm (Main) and in a Session (Close) alike: the
// pictures sent through the Kitty protocol go with Twin (preview_kitty.go), by goodbye,
// and the state is saved. After a panic recovered in Update there is no final model, and
// no goodbye: the pictures stay until the terminal's quota evicts them.
func afterRun(final tea.Model, goodbye func(string) error) (byeErr, saveErr error) {
	if fm, ok := final.(model); ok {
		if bye := fm.graphicsGoodbye(); bye != "" {
			byeErr = goodbye(bye)
		}
	}
	return byeErr, saveOnExit(final)
}

// ChildRole is a role a program built on this package lets itself be re-executed in,
// beside the ones every such program has.
type ChildRole int

// TerminalRole is the role of a program that opens a Session with SessionOptions.Terminal:
// run in a terminal emulator as "PROGRAM --in-terminal SOCKET TOKEN", it runs the program
// Twin has for that terminal (terminal_child.go).
const TerminalRole ChildRole = 1

// terminalRole says ChildMain was called with TerminalRole: this program, run again by a
// terminal emulator, does what a Session with Terminal expects.
var terminalRole atomic.Bool

// ChildMain runs the role a process of Twin's may be re-executed in (the Markdown
// renderer, and the ones in roles) and exits with its code; in a process that has no such
// role it returns at once. A program built on this package calls it first in main, before
// anything else starts, as Main does. twin-fm names no role: it has its terminal.
func ChildMain(roles ...ChildRole) {
	if os.Getenv(markdownChildEnv) == "1" { // A Markdown renderer, nothing else (preview_markdown.go)
		os.Exit(markdownChild(os.Stdin, os.Stdout))
	}
	if slices.Contains(roles, TerminalRole) {
		// Known by its arguments: a terminal emulator may hand the command to a server that
		// runs it with an environment of its own.
		if len(os.Args) > 1 && os.Args[1] == inTerminalFlag {
			os.Exit(terminalChild(os.Args[2:]))
		}
		terminalRole.Store(true)
	}
}

// cliOptions are what the command line asked for.
type cliOptions struct {
	version   bool
	shellInit string // A shell to print the cd-on-exit function for (shell_init.go)
	script    string // The function for shellInit
	cwdFile   string // Absolute; where to write the directory on exit (cwdfile.go)
}

// usage is what --help prints.
const usage = `Usage: twin-fm [options]

Options:
  --cwd-file PATH     when Twin ends, write the active pane's directory into PATH
                      (also TWIN_CWD_FILE); see --shell-init
  --shell-init SHELL  print the tw function for bash, zsh or fish, which runs Twin and
                      then changes to its directory: eval "$(twin-fm --shell-init bash)"
  --version           print the version
  --help              print this help
`

// newFlagSet is the flags of the command line, set into o. The man page is checked against it.
func newFlagSet(o *cliOptions, getenv func(string) string) *flag.FlagSet {
	fs := flag.NewFlagSet("twin-fm", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // The errors are returned, and main prints them
	fs.Usage = func() {}
	fs.BoolVar(&o.version, "version", false, "")
	fs.StringVar(&o.shellInit, "shell-init", "", "")
	fs.StringVar(&o.cwdFile, "cwd-file", getenv(cwdFileEnv), "")
	return fs
}

// parseArgs reads the command line (without the program name) and the environment through
// getenv. An unknown flag, a stray argument or a bad value is an error; --help is
// flag.ErrHelp.
func parseArgs(args []string, getenv func(string) string) (cliOptions, error) {
	var o cliOptions
	fs := newFlagSet(&o, getenv)
	if err := fs.Parse(args); err != nil {
		return cliOptions{}, err
	}
	if fs.NArg() > 0 {
		return cliOptions{}, fmt.Errorf("unexpected argument %q", fs.Arg(0))
	}
	if o.shellInit != "" {
		script, err := shellInit(o.shellInit)
		if err != nil {
			return cliOptions{}, err
		}
		o.script = script
	}
	fromFlag := false
	fs.Visit(func(f *flag.Flag) { fromFlag = fromFlag || f.Name == "cwd-file" })
	if o.cwdFile != "" && !fromFlag && !filepath.IsAbs(o.cwdFile) {
		// A relative name in the environment would name a file in whatever folder Twin starts in.
		return cliOptions{}, fmt.Errorf("%s must be an absolute path, not %q", cwdFileEnv, o.cwdFile)
	}
	if o.cwdFile != "" {
		abs, err := filepath.Abs(o.cwdFile) // The path the user meant, whatever happens to the working directory
		if err != nil {
			return cliOptions{}, fmt.Errorf("--cwd-file: %w", err)
		}
		o.cwdFile = abs
	}
	return o, nil
}

// Main is twin-fm: the program cmd/twin-fm runs. It exits the process itself with the exit
// code (2 for a bad command line, 1 when the program failed).
func Main() {
	ChildMain()
	opts, err := parseArgs(os.Args[1:], os.Getenv)
	switch {
	case errors.Is(err, flag.ErrHelp):
		fmt.Print(usage)
		return
	case err != nil:
		fmt.Fprintf(os.Stderr, "twin-fm: %v\nRun twin-fm --help for the options.\n", err)
		os.Exit(2)
	}
	// A program Twin runs (a shell, an editor, another Twin) does not write the file. Unsetenv
	// fails only for a name with "=" or NUL, which this constant has not.
	_ = os.Unsetenv(cwdFileEnv)
	switch {
	case opts.version:
		info, _ := debug.ReadBuildInfo()
		fmt.Println(versionLine(version, info))
		return
	case opts.shellInit != "":
		fmt.Print(opts.script)
		return
	}
	// Closing the terminal sends SIGHUP, and a shutdown or `kill` SIGTERM, which Bubble Tea
	// does not handle: end the program then too, without asking, so that the state is saved
	// and running jobs are cancelled and clean up.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP, syscall.SIGTERM)
	stopQuit := survivingQuit()
	final, err := runTwin(ctx, initialModel(), os.Stderr)
	hungUp := ctx.Err() != nil // A signal: the terminal may be gone
	stopQuit()
	stop()
	byeErr, saveErr := afterRun(final, func(bye string) error {
		_, err := io.WriteString(os.Stdout, bye)
		return err
	})
	if byeErr != nil && !hungUp { // After a signal the terminal may be gone
		fmt.Fprintf(os.Stderr, "twin-fm: could not delete the pictures shown: %v\n", byeErr)
	}
	if saveErr != nil {
		fmt.Fprintf(os.Stderr, "twin-fm: %v\n", saveErr)
	}
	// cd-on-exit (cwdfile.go), whichever way the program ended.
	if err := writeExitDir(opts.cwdFile, final); err != nil {
		fmt.Fprintf(os.Stderr, "twin-fm: %v\n", err)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "twin-fm: %v\n", err)
		os.Exit(1)
	}
}

// survivingQuit keeps SIGQUIT from killing Twin until the returned function is called. A
// command of the command line or of the user menu runs in Twin's process group, so the
// Ctrl+\ meant to stop it reaches Twin too, whose default is to die with a stack dump. The
// signal is caught and dropped, never ignored with SIG_IGN, which the programs Twin runs
// would inherit: they keep the default and stop as the user asked.
func survivingQuit() (stop func()) {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGQUIT)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case <-ch:
			case <-done:
				return
			}
		}
	}()
	return func() {
		signal.Stop(ch)
		close(done)
	}
}
