package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/BurntSushi/toml"
	"golang.org/x/sys/unix"
)

// Plugins: programs of the config's [[plugin]] entries, each an action plugin.NAME of the
// palette and the help screen, with the keys [keys] gives it:
//
//	[[plugin]]
//	name = "wordcount"                   # the action is plugin.wordcount
//	title = "Word Count"                 # optional: the palette's and key bar's label
//	help = "Count the words of the file" # optional
//	program = ["wc-plugin", "--json"]    # the argv: no shell
//	when = "file"                        # optional, as the user menu's: file, dir,
//	                                     # selection or a name pattern
//	timeout = 10                         # optional: seconds, 1 to 120 (10)
//	sources = "local"                    # optional: "local" (the default) or "any"
//	terminal = false                     # optional: run in Twin's terminal (plugin_terminal.go)
//
// The rules (the request and the reply are plugin_contract.go's):
//
//   - Twin never looks for plugins: only the config's entries run, never a program of a
//     folder browsed.
//   - A plugin runs as a job (jobPlugin, cancellable from the jobs panel, in the strip),
//     never in Update, and is given what the panes show (pluginRequest) on its standard
//     input. Its reply may show a notice or an error and move the panes (plugin_reply.go);
//     Twin never changes a file on its say. What the plugin itself does to files is its
//     own business, as for any program the user runs: Twin's guarantees are about Twin's
//     own writes. A terminal plugin runs in Twin's terminal instead, not as a job
//     (plugin_terminal.go).
//   - The program. argv[0] is an absolute path or a name looked up in $PATH when it runs
//     (exec.LookPath, which must give an absolute path). It is opened O_PATH, following
//     symlinks, and the file reached is checked (checkPluginProgram): a regular file with an
//     execute bit, owned by the user or root, writable by neither its group nor others. Then
//     that very file runs, through /proc/self/fd/3 (the descriptor checked is handed over as
//     fd 3), so a file put at the path after the check is never run. A script's interpreter
//     reads it the same way: $0 of a script is /proc/self/fd/3, argv[0] of a binary the
//     program as configured. No shell is involved anywhere.
//   - Where it runs: the active pane's folder, opened by openRunDir and checked against the
//     dirID listed, for a local pane; on the trash, search results, an archive or an SFTP
//     server, the local folder the pane entered it from (pane.backDir: else $HOME).
//   - Its environment is menuEnv's (Twin's, without CDPATH and the command line's
//     variables, PATH with its absolute entries only, so no folder browsed is searched),
//     with PWD the folder it runs in, no OLDPWD, and TWIN_PLUGIN_API, the version of the
//     contract.
//   - It runs in its own process group under pluginLimits (no core file, CPU seconds as its
//     timeout), and the group is killed at its timeout (timeout, default
//     pluginTimeoutDefault), on cancel, or once it wrote more than pluginOutputLimit to its
//     standard output. When the leader exits, the group is killed too, so nothing it left
//     in it outlives the job: the leader is waited for with WNOWAIT and stays a zombie until
//     then, so the group's id (its pid) cannot be someone else's; the group is only ever
//     killed before cmd.Wait reaps it (killGroup). A program that left the group (setsid)
//     is not killed; the pipes are closed pluginWaitDelay after the leader ended, should it
//     keep them open (exec.ErrWaitDelay, reported as such). Its standard error is kept to its last
//     pluginStderrLimit bytes, whose last pluginStderrLines lines go to the log when it
//     fails (an exit status other than 0, a reply that is not one).
//   - Before it starts, every entry the request names on a local pane is checked to be the
//     one listed (unchanged; a search result's folder by checkResult), so a plugin never
//     acts on a file replaced since; and the request is refused
//     whole for a lost selection (checkSelection, on either pane) or a name that is not
//     UTF-8 (checkUTF8). A real_dir is read from the folder opened (the other pane's opened
//     as the active one is, against its dirID), never by resolving the path again.
//   - A plugin's title, help and when are text of the config that the palette, the help
//     screen and the key bar draw: checkPlugins refuses control and format characters in
//     them, and those draw through safeText as well.

// pluginPrefix is the start of a plugin's action name: "plugin.NAME".
const pluginPrefix = "plugin."

// The [[plugin]] timeout, in seconds.
const (
	pluginTimeoutDefault = 10
	pluginTimeoutMax     = 120
)

const (
	// pluginOutputLimit is how much a plugin may write to its standard output.
	pluginOutputLimit = 1 << 20
	// pluginStderrLimit is how much of the end of its standard error is kept.
	pluginStderrLimit = 64 << 10
	// pluginStderrLines is how many of the last lines of it go to the log on a failure.
	pluginStderrLines = 10
	// pluginWaitDelay is how long the pipes stay open after the plugin ended.
	pluginWaitDelay = 500 * time.Millisecond
)

// pluginNameRule is what a plugin's name may be: it goes into an action's name.
var pluginNameRule = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$`)

// pluginEntry is one [[plugin]] entry of the config.
type pluginEntry struct {
	Name    string   `toml:"name"`
	Title   string   `toml:"title"`
	Help    string   `toml:"help"`
	Program []string `toml:"program"`
	When    string   `toml:"when"`
	Timeout *int     `toml:"timeout"` // Seconds; nil is pluginTimeoutDefault
	Sources string   `toml:"sources"` // "" or "local", or "any"
	// Terminal runs it in Twin's terminal (plugin_terminal.go), not as a job.
	Terminal bool `toml:"terminal"`
}

// label is the entry's title, else its name.
func (e pluginEntry) label() string {
	if strings.TrimSpace(e.Title) != "" {
		return e.Title
	}
	return e.Name
}

// timeout is how long the plugin may run.
func (e pluginEntry) timeout() time.Duration {
	if e.Timeout == nil {
		return pluginTimeoutDefault * time.Second
	}
	return time.Duration(*e.Timeout) * time.Second
}

// anySource reports whether the plugin runs on any pane, not only a local one.
func (e pluginEntry) anySource() bool { return e.Sources == "any" }

// checkPlugins reports the [[plugin]] entries that could never run, naming each by its
// place in the file: plugin[1] is the first.
func checkPlugins(entries []pluginEntry) error {
	var errs []error
	names := make(map[string]int)
	for i, e := range entries {
		where := fmt.Sprintf("plugin[%d]", i+1)
		switch {
		case e.Name == "":
			errs = append(errs, fmt.Errorf("%s: name is empty; write one like \"wordcount\", for the action plugin.wordcount", where))
		case !pluginNameRule.MatchString(e.Name):
			errs = append(errs, fmt.Errorf("%s: name %q may have only letters, digits, _ and - (a letter or digit first, at most 64)", where, e.Name))
		case names[e.Name] > 0:
			errs = append(errs, fmt.Errorf("%s: name %q is plugin[%d]'s already", where, e.Name, names[e.Name]))
		default:
			names[e.Name] = i + 1
		}
		switch {
		case len(e.Program) == 0 || e.Program[0] == "":
			errs = append(errs, fmt.Errorf("%s: program is empty; write the program and its arguments, like [\"/usr/local/bin/wc-plugin\", \"--json\"]", where))
		case !filepath.IsAbs(e.Program[0]) && strings.Contains(e.Program[0], "/"):
			errs = append(errs, fmt.Errorf("%s: program %q is a relative path; write an absolute path, or a name to look up in $PATH", where, e.Program[0]))
		}
		if slices.ContainsFunc(e.Program, func(a string) bool { return strings.IndexByte(a, 0) >= 0 }) {
			errs = append(errs, fmt.Errorf("%s: program has a NUL byte, which no program can be given", where))
		}
		if err := checkWhen(e.When); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
		}
		for _, f := range []struct{ what, text string }{{"title", e.Title}, {"help", e.Help}, {"when", e.When}} {
			if !pluginText(f.text) {
				errs = append(errs, fmt.Errorf("%s: %s %q has a character that cannot be shown (a control or format character, or not UTF-8)", where, f.what, f.text))
			}
		}
		if t := e.Timeout; t != nil && e.Terminal {
			errs = append(errs, fmt.Errorf("%s: timeout does not apply to a terminal plugin, which runs while you use it; take it out", where))
		} else if t != nil && (*t < 1 || *t > pluginTimeoutMax) {
			errs = append(errs, fmt.Errorf("%s: timeout %d is out of range; write seconds from 1 to %d", where, *t, pluginTimeoutMax))
		}
		switch e.Sources {
		case "", "local", "any":
		default:
			errs = append(errs, fmt.Errorf("%s: sources %q is not a choice; write \"local\" or \"any\"", where, e.Sources))
		}
	}
	return errors.Join(errs...)
}

// dottedKeys explains a [keys] entry written plugin.NAME without quotes, which TOML reads as
// a table plugin with a key NAME (and decoding into the keys fails with a type error); nil
// when [keys] has none.
func dottedKeys(path string) error {
	var probe struct {
		Keys map[string]any `toml:"keys"`
	}
	if _, err := toml.DecodeFile(path, &probe); err != nil {
		return nil
	}
	var errs []error
	for _, table := range slices.Sorted(maps.Keys(probe.Keys)) {
		inner, ok := probe.Keys[table].(map[string]any)
		if !ok {
			continue
		}
		for _, name := range slices.Sorted(maps.Keys(inner)) {
			errs = append(errs, fmt.Errorf("keys: %s.%s must be in quotes, \"%s.%s\" = [...]: without them TOML reads a table %s", table, name, table, name, table))
		}
	}
	return errors.Join(errs...)
}

// pluginText reports whether s is UTF-8 with no control, format (Cf) or other character
// safeText would not draw as itself: what a plugin's title, help and when may have.
func pluginText(s string) bool {
	if !utf8.ValidString(s) || !drawsAsItself(s) {
		return false
	}
	return !strings.ContainsFunc(s, func(r rune) bool { return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) })
}

// pluginActions are the actions of the entries, in their order, with no keys: [keys]
// gives them some. An entry without a usable name is left out (checkPlugins reports it).
func pluginActions(entries []pluginEntry) []action {
	var actions []action
	seen := make(map[string]bool)
	for _, e := range entries {
		if !pluginNameRule.MatchString(e.Name) || seen[e.Name] {
			continue
		}
		seen[e.Name] = true
		help := e.Help
		if strings.TrimSpace(help) == "" {
			help = fmt.Sprintf("Run the plugin %s of the config", e.Name)
		}
		a := action{name: pluginPrefix + e.Name, title: e.label(), help: help, group: groupPlugins,
			run: func(m *model) tea.Cmd { return m.runPlugin(e) }}
		if e.When != "" || !e.anySource() { // Else it always applies
			a.enabled = func(m *model) bool { return pluginApplies(e, m.activePane()) }
			a.needs = pluginNeeds(e)
		}
		actions = append(actions, a)
	}
	return actions
}

// pluginApplies reports whether e can run on the pane p now: its sources take p's source,
// and its when holds (as the user menu's, ".." never a file; a pattern must match every
// target: the selection, or the entry under the cursor).
func pluginApplies(e pluginEntry, p *pane) bool {
	if !e.anySource() && !readsLocal(p.source) {
		return false
	}
	f, onEntry := p.cursorFile()
	onEntry = onEntry && !f.IsParent
	switch e.When {
	case "":
		return true
	case whenFile:
		return onEntry && !f.IsDir
	case whenDir:
		return onEntry && f.IsDir
	case whenSelection:
		return len(p.selectedFiles()) > 0
	}
	targets := p.targets()
	return len(targets) > 0 && !slices.ContainsFunc(targets, func(t file) bool {
		ok, _ := filepath.Match(strings.ToLower(e.When), strings.ToLower(t.Name))
		return !ok
	})
}

// pluginNeeds says what pluginApplies wants, for the palette.
func pluginNeeds(e pluginEntry) string {
	var what string
	switch e.When {
	case "":
	case whenFile:
		what = "a file under the cursor"
	case whenDir:
		what = "a folder under the cursor"
	case whenSelection:
		what = "selected entries"
	default:
		what = fmt.Sprintf("selected entries, or one under the cursor, matching %s", e.When)
	}
	switch {
	case e.anySource():
		return what
	case what == "":
		return "a pane on the local filesystem, the trash or search results"
	}
	return what + ", on the local filesystem, the trash or search results"
}

// pluginCheck is an entry a request names, to check before the plugin starts.
type pluginCheck struct {
	src Source
	f   file
}

// pluginRun is what a plugin's job needs, all taken in Update.
type pluginRun struct {
	what    string   // "Plugin Word Count", for messages
	argv    []string // As configured
	dir     string   // Where it starts
	dirID   fileID   // dir's identity as listed, if known
	timeout time.Duration
	req     pluginRequest
	checks  []pluginCheck
	// realActive: the active pane is local, so its real_dir is the folder opened; realOther
	// is the other pane's local folder (as listed: realOtherID) to open for its real_dir.
	realActive  bool
	realOther   string
	realOtherID fileID
	// targets are the request's active and other pane, for the reply's moves.
	targets [2]pluginTarget
}

// runPlugin runs e on the panes, as a job: see the top of the file.
func (m *model) runPlugin(e pluginEntry) tea.Cmd {
	if cmd, held := m.pluginHeld(); held { // A plugin just moved what it would act on
		return cmd
	}
	what := "Plugin " + e.label()
	p, other := m.activePane(), m.inactivePane()
	if !pluginApplies(e, p) {
		if !e.anySource() && !readsLocal(p.source) {
			return m.reportError(localOnly(what, p.source))
		}
		return m.reportError(fmt.Errorf("%s: it does not apply to the entry under the cursor or the selection now", what))
	}
	active, ok := pluginPaneOf(p)
	if !ok {
		return m.reportError(fmt.Errorf("%s: a plugin cannot be given this pane's files", what))
	}
	if err := p.checkSelection(what); err != nil {
		return m.reportError(err)
	}
	otherPane, sendOther := pluginPaneOf(other)
	sendOther = sendOther && (e.anySource() || readsLocal(other.source))
	if sendOther {
		if err := other.checkSelection(what + " (the other pane)"); err != nil {
			return m.reportError(err)
		}
	}
	run := pluginRun{what: what, argv: slices.Clone(e.Program), timeout: e.timeout(),
		req: pluginRequest{Version: pluginAPIVersion, Plugin: e.Name, TwinVersion: twinVersion(), Active: active}}
	if isLocal(p.source) {
		run.dir, run.dirID, run.realActive = p.path, p.dirID, true
	} else {
		run.dir = p.backDir()
	}
	if sendOther {
		run.req.Other = &otherPane
		if isLocal(other.source) {
			run.realOther, run.realOtherID = other.path, other.dirID
		}
	}
	run.targets = [2]pluginTarget{m.targetOf(p, true), m.targetOf(other, sendOther)}
	if err := run.req.checkUTF8(); err != nil {
		return m.reportError(fmt.Errorf("%s: %w", what, err))
	}
	for _, q := range []*pane{p, other} {
		if (q == other && !sendOther) || !readsLocal(q.source) {
			continue
		}
		check := q.targets()
		if f, ok := q.cursorFile(); ok && !f.IsParent {
			check = append(check, f)
		}
		for _, f := range check {
			run.checks = append(run.checks, pluginCheck{src: q.source, f: f})
		}
	}
	if e.Terminal {
		return tea.Batch(m.leftOutNote(what), pluginTerminalCmd(run))
	}
	return tea.Batch(m.leftOutNote(what), m.startJob(pluginJob(run)))
}

// pluginDoneMsg is the end of a plugin's run: what to show and what to move.
type pluginDoneMsg struct {
	what   string
	notice string // The reply's notice, "" for none
	err    error  // Why it failed, or the reply's error, with the lines of standard error
	// moves are the reply's moves of targets, the panes the request described
	// (plugin_reply.go).
	moves   pluginMoves
	targets [2]pluginTarget
	// ran: a terminal plugin ran in Twin's terminal, so the panes are read again, as after
	// any program run there.
	ran bool
}

// apply shows the plugin's notice, reports its error and moves the panes as the reply
// says.
func (msg pluginDoneMsg) apply(m *model) tea.Cmd {
	var notes []string
	if msg.notice != "" {
		notes = []string{msg.notice}
	}
	if msg.ran { // The rest once the panes are read again (plugin_reply.go)
		m.resendImages() // The program may have cleared them
		return tea.Batch(m.reportError(msg.err), m.startMoves(msg, notes, time.Time{}))
	}
	cmds, more := m.applyMoves(msg.what, msg.targets, msg.moves)
	if notes = append(notes, more...); len(notes) > 0 {
		cmds = append(cmds, m.notify(msg.what+": "+strings.Join(notes, "; ")))
	}
	return tea.Batch(append(cmds, m.reportError(msg.err))...) // An error's toast hides the notice
}

// pluginJob is the job that runs a plugin. It touches no path of its own (the overlap rule
// has none to compare); its dest is the folder it runs in, so a drive it runs on is busy.
func pluginJob(run pluginRun) jobSpec {
	return jobSpec{
		kind:  jobPlugin,
		title: run.what,
		dest:  run.dir,
		work: func(ctx context.Context, prog progress) (result, error) {
			prog.current(filepath.Base(run.argv[0]))
			msg := runPluginProgram(ctx, run)
			return msg, msg.err
		},
		skipped: func(err error) result { return pluginDoneMsg{what: run.what, err: err, targets: run.targets} },
	}
}

// pluginPrepared is what a plugin runs with, made by preparePlugin: the folder it starts
// in, the program checked, the request. Close closes the files.
type pluginPrepared struct {
	dir  *os.File
	prog *os.File
	body []byte
}

// Close closes the folder and the program.
func (p pluginPrepared) Close() {
	closeDir(p.dir)
	closeDir(p.prog)
}

// preparePlugin checks the entries of run and opens what the plugin runs with: see the top
// of the file. run's request gets its real_dir fields (run is this run's own copy). The
// error names run.what.
func preparePlugin(ctx context.Context, run *pluginRun) (pluginPrepared, error) {
	if run.req.Other != nil { // Filled in below: this run's own copy
		o := *run.req.Other
		run.req.Other = &o
	}
	fail := func(err error) (pluginPrepared, error) {
		return pluginPrepared{}, fmt.Errorf("%s: %w", run.what, err)
	}
	if err := run.checkEntries(); err != nil {
		return fail(err)
	}
	dir, err := openRunDir(run.what, run.dir, run.dirID)
	if err != nil {
		return pluginPrepared{}, err
	}
	keep := false
	defer func() {
		if !keep {
			dir.Close()
		}
	}()
	if run.realActive {
		run.req.Active.RealDir = pluginFolderPath(dir)
	}
	if run.realOther != "" && run.req.Other != nil {
		run.req.Other.RealDir = run.otherRealDir()
	}
	if err := run.req.checkUTF8(); err != nil {
		return fail(err)
	}
	body, err := json.Marshal(run.req)
	if err != nil {
		return fail(err)
	}
	if len(body) > pluginRequestMax {
		return fail(fmt.Errorf("the request is %s, more than %s; select fewer entries", formatBytes(int64(len(body))), formatBytes(int64(pluginRequestMax))))
	}
	prog, err := openPluginProgram(run.argv[0])
	if err != nil {
		return fail(err)
	}
	pluginChecked(prog.Name())
	if err := ctx.Err(); err != nil {
		prog.Close()
		return fail(fmt.Errorf("cancelled before it started: %w", err))
	}
	keep = true
	return pluginPrepared{dir: dir, prog: prog, body: body}, nil
}

// checkEntries checks that the entries the request names are the ones listed.
func (run *pluginRun) checkEntries() error {
	for _, c := range run.checks {
		check := unchanged
		if s, ok := c.src.(*searchSource); ok {
			check = s.checkResult
		}
		if err := check(c.f); err != nil {
			return fmt.Errorf("%w; nothing was run", err)
		}
	}
	return nil
}

// otherRealDir is the real_dir of the other pane's folder, opened as the active one's is: ""
// unless it is still the folder listed.
func (run *pluginRun) otherRealDir() string {
	f, err := openRunDir(run.what, run.realOther, run.realOtherID)
	if err != nil {
		return ""
	}
	defer f.Close()
	return pluginFolderPath(f)
}

// recheck checks again, for a plugin that starts a while after preparePlugin made prep (in a
// session, once its terminal is open), that all its request says still holds: the entries,
// the folder it runs in and where that is, the other pane's folder, and that the program
// opened is still one Twin runs. The request is never made anew: what changed refuses it.
func (run *pluginRun) recheck(prep pluginPrepared) error {
	if err := run.checkEntries(); err != nil {
		return err
	}
	st, err := fstatx(prep.dir)
	if err != nil {
		return fmt.Errorf("the folder %s: %w; nothing was run", run.dir, err)
	}
	if !statxID(st).same(localID(run.dir, true)) || run.realActive && pluginFolderPath(prep.dir) != run.req.Active.RealDir {
		return fmt.Errorf("the folder %s changed since it was listed; nothing was run", run.dir)
	}
	if run.realOther != "" && run.req.Other != nil && run.otherRealDir() != run.req.Other.RealDir {
		return fmt.Errorf("the other pane's folder %s changed since it was listed; nothing was run", run.realOther)
	}
	return checkOpenProgram(prep.prog)
}

// runPluginProgram runs the plugin of run and reads its reply: see the top of the file.
func runPluginProgram(ctx context.Context, run pluginRun) pluginDoneMsg {
	done := pluginDoneMsg{what: run.what, targets: run.targets}
	fail := func(err error) pluginDoneMsg {
		done.err = fmt.Errorf("%s: %w", run.what, err)
		return done
	}
	prep, err := preparePlugin(ctx, &run)
	if err != nil {
		done.err = err
		return done
	}
	defer prep.Close()
	dir, prog, body := prep.dir, prep.prog, prep.body

	timed, stop := context.WithTimeout(ctx, run.timeout)
	defer stop()
	cmd := exec.CommandContext(timed, "/proc/self/fd/3")
	cmd.Args = slices.Clone(run.argv) // Its argv[0] as configured; what runs is fd 3
	cmd.ExtraFiles = []*os.File{prog}
	// The child changes to the folder after the fork, while it still has the descriptor.
	cmd.Dir = fmt.Sprintf("/proc/self/fd/%d", dir.Fd())
	cmd.Env = pluginEnv(run.dir)
	cmd.Stdin = bytes.NewReader(body)
	out := &cappedBuffer{limit: pluginOutputLimit + 1, full: stop} // One byte past: it wrote too much
	stderr := &tailBuffer{limit: pluginStderrLimit}
	cmd.Stdout, cmd.Stderr = out, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	// The group is killed by its id, the leader's pid: only while the leader is not reaped,
	// so that the id cannot be someone else's (see reaped).
	var groupMu sync.Mutex
	reaped := false
	killGroup := func() error {
		groupMu.Lock()
		defer groupMu.Unlock()
		if reaped {
			return nil // Killed already, before it was reaped
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.Cancel = killGroup
	cmd.WaitDelay = pluginWaitDelay
	if err := cmd.Start(); err != nil {
		return fail(fmt.Errorf("%s: %w", run.argv[0], err))
	}
	if err := pluginLimit(cmd.Process.Pid, pluginLimits(run.timeout)...); err != nil {
		_ = killGroup()
		_ = cmd.Wait()
		return fail(fmt.Errorf("limiting it: %w", err))
	}
	// Once the leader has exited, and while it is a zombie (WNOWAIT), whatever it left in
	// its group is killed: nothing it started outlives the job, unless it left the group.
	waitExit(cmd.Process.Pid)
	_ = killGroup()
	groupMu.Lock()
	reaped = true // cmd.Wait reaps it now
	groupMu.Unlock()
	err = cmd.Wait()
	switch {
	case out.Over():
		return fail(fmt.Errorf("wrote more than %s to its standard output; stopped", formatBytes(pluginOutputLimit)))
	case ctx.Err() != nil: // Cancelled: a cancel, so the job ends cancelled
		return pluginDoneMsg{what: run.what, err: cancelLine("%s cancelled; it was stopped", run.what)}
	case errors.Is(timed.Err(), context.DeadlineExceeded):
		return fail(withStderr(fmt.Errorf("took longer than %s; stopped", run.timeout), stderr))
	case errors.Is(err, exec.ErrWaitDelay):
		return fail(withStderr(errors.New("it ended, but a program it started outside its process group kept its output open; Twin stopped waiting for it"), stderr))
	case err != nil:
		return fail(withStderr(fmt.Errorf("%s: %w", run.argv[0], err), stderr))
	}
	reply, err := parseReply(out.Bytes())
	if err != nil {
		return fail(withStderr(err, stderr))
	}
	return replied(done, reply, run.req.Other != nil)
}

// replied is done with what reply says: its notice, its error and its moves, with an error
// line for each field of it that is refused.
func replied(done pluginDoneMsg, reply pluginReply, other bool) pluginDoneMsg {
	done.notice = reply.Notice
	moves, refused := reply.moves(other)
	done.moves = moves
	var lines []string
	if reply.Error != "" {
		lines = strings.Split(reply.Error, "\n")
	}
	for _, err := range refused {
		lines = append(lines, err.Error())
	}
	if text := replyLines(strings.Join(lines, "\n")); text != "" { // At most pluginReplyLines in all
		done.err = errors.New(done.what + ": " + strings.ReplaceAll(text, "\n", "\n"+done.what+": "))
	}
	return done
}

// waitExit waits for the process pid, a child, to exit, without reaping it (WNOWAIT): its
// pid stays its own until cmd.Wait.
func waitExit(pid int) {
	var info unix.Siginfo
	for {
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil)
		if !errors.Is(err, unix.EINTR) {
			return
		}
	}
}

// pluginFolderPath is the path the folder f was opened at leads to now, "" when the kernel cannot say
// (a folder removed since: " (deleted)").
func pluginFolderPath(f *os.File) string {
	p, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil || !filepath.IsAbs(p) || strings.HasSuffix(p, " (deleted)") {
		return ""
	}
	return p
}

// withStderr adds the last lines of a failed plugin's standard error to err, one line each.
func withStderr(err error, stderr *tailBuffer) error {
	lines := stderr.lastLines(pluginStderrLines)
	if len(lines) == 0 {
		return err
	}
	return fmt.Errorf("%w\nits standard error ended:\n  %s", err, strings.Join(lines, "\n  "))
}

// pluginLimits are the resource limits a plugin runs under: no core file, and CPU seconds
// as its timeout (a plugin's threads could use more CPU time than wall-clock time).
func pluginLimits(timeout time.Duration) []procLimit {
	return []procLimit{
		{unix.RLIMIT_CORE, 0},
		{unix.RLIMIT_CPU, uint64(max(timeout/time.Second, 1))},
	}
}

// pluginEnv is the environment of a plugin that runs in dir: see the top of the file.
func pluginEnv(dir string) []string {
	env := slices.DeleteFunc(menuEnv(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return name == "PWD" || name == "OLDPWD" || name == "TWIN_PLUGIN_API" || name == "TWIN_REQUEST_FD" || name == "TWIN_REPLY_FD"
	})
	return append(env, "PWD="+dir, fmt.Sprintf("TWIN_PLUGIN_API=%d", pluginAPIVersion))
}

// Seams for tests: how a program's name is found in $PATH, how limits are set on the
// plugin, and the largest request Twin sends (past it, select fewer).
var (
	pluginLookPath   = exec.LookPath
	pluginLimit      = limitProcess
	pluginRequestMax = 8 << 20
)

// pluginChecked is called with the program's path once it is opened and checked, before it
// runs; tests put another file at the path, which must not be the one run.
var pluginChecked = func(string) {}

// openPluginProgram finds the program argv0 and opens it O_PATH, following symlinks, and
// returns the file reached if checkPluginProgram takes it: the descriptor the plugin runs
// through.
func openPluginProgram(argv0 string) (*os.File, error) {
	path := argv0
	if !filepath.IsAbs(path) {
		found, err := pluginLookPath(path)
		if err != nil {
			return nil, fmt.Errorf("%s is not a program in $PATH: %w", argv0, err)
		}
		if !filepath.IsAbs(found) {
			return nil, fmt.Errorf("%s is found as %s, which is not an absolute path; take the relative folder out of $PATH or write the program's absolute path", argv0, found)
		}
		path = found
	}
	fd, err := unix.Open(path, unix.O_PATH|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	f := os.NewFile(uintptr(fd), path)
	if err := checkOpenProgram(f); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// checkOpenProgram is checkPluginProgram on the program opened as f, of the path it was
// opened by.
func checkOpenProgram(f *os.File) error {
	path, fd := f.Name(), int(f.Fd())
	var st unix.Stat_t
	if err := unix.Fstat(fd, &st); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	name := path // The file reached, after the symlinks, named too
	if real, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd)); err == nil && real != path {
		name = fmt.Sprintf("%s (that is %s)", path, real)
	}
	return checkPluginProgram(name, st.Mode, st.Uid, uint32(os.Getuid()))
}

// checkPluginProgram refuses a program file Twin would not run: anything but a regular
// file with an execute bit, owned by me or root, that neither its group nor others may
// write to (so that nobody else could have put code in it).
func checkPluginProgram(path string, mode, uid, me uint32) error {
	switch {
	case mode&unix.S_IFMT != unix.S_IFREG:
		return fmt.Errorf("%s is not a regular file; Twin runs a plugin only from one", path)
	case mode&0o111 == 0:
		return fmt.Errorf("%s is not executable; chmod +x it", path)
	case uid != me && uid != 0:
		return fmt.Errorf("%s is owned by uid %d, neither you nor root; Twin runs only your own or root's programs as plugins", path, uid)
	case mode&0o022 != 0:
		return fmt.Errorf("%s may be written to by its group or others (mode %04o); chmod go-w it, as Twin runs no program another user could change", path, mode&0o7777)
	}
	return nil
}

// tailBuffer keeps the last limit bytes written to it. Writes never fail. Safe for
// concurrent use: exec's copying goroutine writes it.
type tailBuffer struct {
	mu    sync.Mutex
	buf   []byte
	limit int
	cut   bool // Its start went: the first line kept is part of one
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.limit; over > 0 {
		t.buf = append(t.buf[:0], t.buf[over:]...)
		t.cut = true
	}
	return len(p), nil
}

// lastLines are the last n non-empty lines kept, as written: drawn through safeText later.
func (t *tailBuffer) lastLines(n int) []string {
	t.mu.Lock()
	defer t.mu.Unlock()
	text := string(t.buf)
	if i := strings.IndexByte(text, '\n'); t.cut && i >= 0 {
		text = text[i+1:] // The rest of a line cut; a line longer than the buffer is kept
	}
	var lines []string
	for line := range strings.SplitSeq(text, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, cutRunes(line, pluginReplyRunes))
		}
	}
	return lines[max(len(lines)-n, 0):]
}
