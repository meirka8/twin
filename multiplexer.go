package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// Splits: the shell (Ctrl+O, shell_split) and the editor (F4, edit_split) may run in a new
// pane of the terminal multiplexer Twin runs in, tmux or zellij, beside Twin rather than in
// its place. Twin keeps running and is not told when the program ends: the watcher
// (watch.go) reads the panes again as files change.
//
//   - Twin is in tmux only if $TMUX is set, $TMUX_PANE names a pane (%N), and that pane's
//     tty (tmux display -p -t PANE '#{pane_tty}') is Twin's own controlling terminal, the
//     same device. A $TMUX inherited by a terminal started from tmux, or a Twin in zellij
//     in tmux, is not in a tmux pane. tmux must be 3.0 or later (the command parser Twin
//     was checked against): it runs a command of several arguments without sh -c.
//   - Otherwise Twin is in zellij only if $ZELLIJ and $ZELLIJ_SESSION_NAME are set and the
//     session leader of Twin's controlling terminal (the process zellij started in the
//     pane) is a child of the zellij server of that session: the server's environment
//     names the session, or its socket does. zellij tells no pane its tty, so this is the
//     check that a $ZELLIJ inherited elsewhere does not pass.
//   - Either way env(1) must take -C (GNU coreutils 8.28 or later), see below.
//   - Detection runs in a command (it runs tmux and env) and is kept (muxCache) once it
//     found a multiplexer or found for sure there is none; a failure that may pass (no
//     terminal, a program that timed out or failed) is not kept, so the next split asks
//     again.
//   - The multiplexer never changes directory: a folder it cannot enter makes tmux start
//     in $HOME and has crashed a zellij server. It starts the pane in "/", and env -C
//     changes to the folder, which fails loudly and runs nothing rather than falling back.
//     Twin checks the folder can be entered (access X_OK) right before, so that the user
//     hears why in Twin; a folder that goes in between fails in the split, where env
//     says why (a zellij pane stays open after its program, showing it; a tmux pane
//     closes).
//   - The program never goes through a shell. tmux runs a command of two or more
//     arguments with execvp; zellij run takes its arguments after "--". The program is
//     always wrapped in env, which also sets its environment: PWD is the folder, PATH is
//     Twin's with its absolute entries only (the program itself found by absoluteLookPath
//     and given by its absolute path), so nothing is looked for in the folder; OLDPWD,
//     CDPATH and TWIN_SHELL_LEVEL are removed (a split is beside Twin, not a Twin shell
//     below it). The multiplexer's own environment is the base, not Twin's, as for any of
//     its panes.
//   - tmux reads its command line as tmux commands: an argument ending in ";" ends a
//     command. Such an argument is refused (errSplitUnsafe: how tmux escapes it has changed
//     between versions). Command arguments are not formats; only -c is, and it is "/". A
//     program name with "=" is refused too, since env would take it for a variable.
//   - [shell] split = "auto" makes Ctrl+O, F4 and Shift+F4 split when a multiplexer is
//     found, and run in Twin's terminal as before when none is or when a split cannot take
//     the arguments. The palette's shell_split and edit_split always split, and refuse
//     with the reason when they cannot.
//   - Nothing is written by Twin: the checks of Ctrl+O and F4 (the folder still the one
//     listed, the file still the one listed and a regular file) run first, in the command.

// muxKind is the multiplexer Twin runs in.
type muxKind int

const (
	muxNone muxKind = iota
	muxTmux
	muxZellij
)

func (k muxKind) String() string {
	switch k {
	case muxTmux:
		return "tmux"
	case muxZellij:
		return "zellij"
	}
	return "no multiplexer"
}

// multiplexer is what detection found: the kind, for tmux the pane to split, and the env
// that takes -C. why says why there is none, for the actions that must split; transient
// that it may change (see muxCache).
type multiplexer struct {
	kind      muxKind
	pane      string
	env       string
	why       string
	transient bool
}

// muxTimeout bounds each program detection or a split runs.
const muxTimeout = 5 * time.Second

// minTmux is the first tmux whose split-window runs a command of several arguments
// without sh -c.
var minTmux = [2]int{3, 0}

// errSplitUnsafe is an argument a multiplexer could not be given as it is.
var errSplitUnsafe = errors.New("cannot be passed to the multiplexer as it is")

// muxServer is the parent of the session leader of Twin's terminal: for a Twin in zellij,
// the zellij server.
type muxServer struct {
	comm    string   // Its command name
	args    []string // Its arguments, args[0] first
	session string   // $ZELLIJ_SESSION_NAME in its environment
}

// muxProbe is what detection and the split read and run; tests replace every part.
type muxProbe struct {
	getenv   func(string) string
	lookPath func(string) (string, error)
	// run runs argv and returns its standard output; an error says what it wrote on its
	// standard error, and wraps the *exec.ExitError of a program that ran and failed.
	run func(ctx context.Context, argv []string) ([]byte, error)
	// ttyDevice is the device number of Twin's controlling terminal.
	ttyDevice func() (uint64, error)
	// deviceOf is the device number of the terminal at path.
	deviceOf func(path string) (uint64, error)
	// leaderParent is the parent of the session leader of Twin's controlling terminal.
	leaderParent func() (muxServer, error)
}

// realMuxProbe reads the real environment and runs the real programs.
func realMuxProbe() muxProbe {
	return muxProbe{
		getenv:       os.Getenv,
		lookPath:     absoluteLookPath,
		run:          runMuxProgram,
		ttyDevice:    controllingTTY,
		deviceOf:     ttyDeviceOf,
		leaderParent: ttyLeaderParent,
	}
}

// newMuxProbe is the probe newModel gives a model. TestMain makes it one that finds
// nothing and runs nothing, so no test splits the tmux it runs in.
var newMuxProbe = realMuxProbe

// muxCache holds the detection for every copy of the model, once it is for sure.
type muxCache struct {
	probe muxProbe
	mu    sync.Mutex
	done  bool
	found multiplexer
}

func newMuxCache(probe muxProbe) *muxCache { return &muxCache{probe: probe} }

// get returns what detection found, detecting again until it is not transient. Called in
// a command, never in Update: it may run tmux.
func (c *muxCache) get() multiplexer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.done {
		return c.found
	}
	ctx, cancel := context.WithTimeout(context.Background(), muxTimeout)
	defer cancel()
	found := detectMultiplexer(ctx, c.probe)
	if !found.transient {
		c.done, c.found = true, found
	}
	return found
}

// tmuxPaneID is what $TMUX_PANE holds: a pane id.
var tmuxPaneID = regexp.MustCompile(`^%[0-9]+$`)

// detectMultiplexer finds the multiplexer whose pane Twin runs in (see the top of the
// file).
func detectMultiplexer(ctx context.Context, p muxProbe) multiplexer {
	var whys []string
	transient := false
	for _, try := range []struct {
		env    string
		detect func() multiplexer
	}{
		{"TMUX", func() multiplexer { return detectTmux(ctx, p) }},
		{"ZELLIJ", func() multiplexer { return detectZellij(p) }},
	} {
		if p.getenv(try.env) == "" {
			continue
		}
		found := try.detect()
		if found.kind != muxNone {
			return withEnvC(ctx, p, found)
		}
		whys = append(whys, found.why)
		transient = transient || found.transient
	}
	if len(whys) == 0 {
		return multiplexer{why: "neither $TMUX nor $ZELLIJ is set"}
	}
	return multiplexer{why: strings.Join(whys, "; "), transient: transient}
}

// mayPass says whether a program's failure may pass: anything but a program that ran
// and said no.
func mayPass(ctx context.Context, err error) bool {
	var exit *exec.ExitError
	return ctx.Err() != nil || !errors.As(err, &exit)
}

// withEnvC is found with the env that takes -C, or no multiplexer if there is none.
func withEnvC(ctx context.Context, p muxProbe, found multiplexer) multiplexer {
	const need = "a split needs env -C (GNU coreutils 8.28 or later)"
	envPath, err := p.lookPath("env")
	if err != nil {
		return multiplexer{why: fmt.Sprintf("%s: %v", need, err)}
	}
	if _, err := p.run(ctx, []string{envPath, "-C", "/", "--", envPath}); err != nil {
		return multiplexer{why: fmt.Sprintf("%s: %v", need, err), transient: mayPass(ctx, err)}
	}
	found.env = envPath
	return found
}

// detectTmux is the tmux part of detectMultiplexer.
func detectTmux(ctx context.Context, p muxProbe) multiplexer {
	pane := p.getenv("TMUX_PANE")
	if !tmuxPaneID.MatchString(pane) {
		return multiplexer{why: fmt.Sprintf("$TMUX is set but $TMUX_PANE (%q) names no pane", pane)}
	}
	own, err := p.ttyDevice()
	if err != nil {
		return multiplexer{why: fmt.Sprintf("tmux: Twin's terminal: %v", err), transient: true}
	}
	out, err := p.run(ctx, []string{"tmux", "display-message", "-p", "-t", pane, "#{pane_tty}"})
	if err != nil {
		return multiplexer{why: fmt.Sprintf("tmux: %v", err), transient: true}
	}
	tty := strings.TrimSpace(string(out))
	if !filepath.IsAbs(tty) {
		return multiplexer{why: fmt.Sprintf("tmux gave no terminal for pane %s", pane)}
	}
	dev, err := p.deviceOf(tty)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return multiplexer{why: fmt.Sprintf("tmux pane %s: %v", pane, err), transient: true}
	}
	if err != nil || dev != own { // Not there: another machine's or namespace's
		return multiplexer{why: fmt.Sprintf("Twin does not run in tmux pane %s ($TMUX is inherited)", pane)}
	}
	out, err = p.run(ctx, []string{"tmux", "-V"})
	if err != nil {
		return multiplexer{why: fmt.Sprintf("tmux -V: %v", err), transient: true}
	}
	version := strings.TrimSpace(string(out))
	if !tmuxNewEnough(version) {
		return multiplexer{why: fmt.Sprintf("%s is older than tmux %d.%d, the command parser Twin was checked against", version, minTmux[0], minTmux[1])}
	}
	return multiplexer{kind: muxTmux, pane: pane}
}

// tmuxNewEnough says whether the output of tmux -V is minTmux or later. A build from the
// development branch ("master", "next-3.6") or OpenBSD's ("openbsd-7.5") is.
func tmuxNewEnough(version string) bool {
	v, ok := strings.CutPrefix(version, "tmux ")
	if !ok {
		return false
	}
	if v == "master" || strings.HasPrefix(v, "openbsd-") {
		return true
	}
	v = strings.TrimPrefix(v, "next-")
	majorText, rest, _ := strings.Cut(v, ".")
	major, err := strconv.Atoi(majorText)
	if err != nil {
		return false
	}
	end := strings.IndexFunc(rest, func(r rune) bool { return r < '0' || r > '9' })
	if end < 0 {
		end = len(rest)
	}
	minor, err := strconv.Atoi(rest[:end])
	if err != nil {
		minor = 0 // "tmux 3" is 3.0
	}
	return major > minTmux[0] || major == minTmux[0] && minor >= minTmux[1]
}

// detectZellij is the zellij part of detectMultiplexer.
func detectZellij(p muxProbe) multiplexer {
	session := p.getenv("ZELLIJ_SESSION_NAME")
	if session == "" {
		return multiplexer{why: "$ZELLIJ is set but $ZELLIJ_SESSION_NAME is not"}
	}
	server, err := p.leaderParent()
	if err != nil {
		return multiplexer{why: fmt.Sprintf("zellij: Twin's terminal: %v", err), transient: true}
	}
	if server.comm != "zellij" || len(server.args) < 2 || server.args[1] != "--server" {
		return multiplexer{why: "Twin does not run in a zellij pane ($ZELLIJ is inherited)"}
	}
	// zellij 0.44 and later name the socket by a hash of the session's name; earlier ones
	// by the name. The server's environment names it in either.
	socketNamed := len(server.args) > 2 && filepath.Base(server.args[2]) == session
	if server.session != session && !socketNamed {
		return multiplexer{why: fmt.Sprintf("Twin runs in a pane of another zellij session than %q ($ZELLIJ_SESSION_NAME is inherited)", session)}
	}
	if _, err := p.lookPath("zellij"); err != nil {
		return multiplexer{why: fmt.Sprintf("zellij: %v", err)}
	}
	return multiplexer{kind: muxZellij}
}

// envWrapped is argv run by env in dir, with the environment of the split (see the top
// of the file): env -C dir -u OLDPWD -u CDPATH -u TWIN_SHELL_LEVEL -- PWD=dir PATH=path
// argv... envPath, dir and argv[0] are absolute paths; path is a PATH of absolute entries
// (absolutePATH), so that neither env nor the program finds a program in dir by an empty
// or relative entry of the multiplexer's PATH.
func envWrapped(envPath, dir, path string, argv []string) ([]string, error) {
	if len(argv) == 0 {
		return nil, fmt.Errorf("no program to run")
	}
	if !filepath.IsAbs(dir) {
		return nil, fmt.Errorf("%q is not an absolute path", dir)
	}
	if !filepath.IsAbs(argv[0]) {
		return nil, fmt.Errorf("the program %q is not an absolute path", argv[0])
	}
	if path != absolutePATH(path) {
		return nil, fmt.Errorf("PATH %q has an entry that is not an absolute path", path)
	}
	if strings.ContainsRune(argv[0], '=') {
		return nil, fmt.Errorf("the program %q has \"=\" in its path, which env takes for a variable", argv[0])
	}
	out := []string{envPath, "-C", dir, "-u", "OLDPWD", "-u", "CDPATH", "-u", shellLevelVar, "--", "PWD=" + dir, "PATH=" + path}
	return append(out, argv...), nil
}

// splitArgv is the command that runs program (from envWrapped) in a new pane of mx; the
// pane starts in "/" and env changes folder. zellij names the pane title (a constant:
// zellij would show the env command line). Nothing in it reaches a shell.
func splitArgv(mx multiplexer, title string, program []string) ([]string, error) {
	switch mx.kind {
	case muxTmux:
		// One argument would be a shell command: env and its arguments are always more.
		if len(program) < 2 {
			return nil, fmt.Errorf("a single argument would run through sh -c")
		}
		if !tmuxPaneID.MatchString(mx.pane) {
			return nil, fmt.Errorf("%q names no tmux pane", mx.pane)
		}
		for _, a := range program {
			if strings.HasSuffix(a, ";") {
				return nil, fmt.Errorf("%q ends in \";\", which tmux takes for the end of a command, and %w", a, errSplitUnsafe)
			}
		}
		return append([]string{"tmux", "split-window", "-t", mx.pane, "-c", "/", "--"}, program...), nil
	case muxZellij:
		if len(program) == 0 {
			return nil, fmt.Errorf("no program to run")
		}
		for _, a := range program {
			if !utf8.ValidString(a) {
				return nil, fmt.Errorf("%q is not UTF-8, which zellij refuses, and %w", a, errSplitUnsafe)
			}
		}
		// No --close-on-exit: the pane stays when its program ends, so that a failure
		// (env's, the editor's) can be read.
		return append([]string{"zellij", "run", "--name", title, "--cwd", "/", "--"}, program...), nil
	}
	return nil, fmt.Errorf("no multiplexer")
}

// splitMode says whether a program runs in a split.
type splitMode int

const (
	splitNever   splitMode = iota // In Twin's terminal
	splitIfFound                  // In a split when a multiplexer is found, else in Twin's terminal
	splitAlways                   // In a split, or not at all
)

// splitPlan is how a program of the shell or the editor runs: a split or not, and the
// detection.
type splitPlan struct {
	how splitMode
	mux *muxCache
}

// splitPlan is the plan of Ctrl+O and F4 (always false) or of shell_split and edit_split.
func (m *model) splitPlan(always bool) splitPlan {
	how := splitNever
	switch {
	case always:
		how = splitAlways
	case m.cfg.Shell.splitAuto():
		how = splitIfFound
	}
	return splitPlan{how: how, mux: m.mux}
}

// splitStartedMsg reports a program started in a split: only a failure, or a note.
type splitStartedMsg struct {
	err  error
	note string
}

func (msg splitStartedMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		return m.reportError(msg.err)
	}
	if msg.note != "" {
		return m.notify(msg.note)
	}
	return nil
}

// start runs argv in dir in a split as the plan says, from a command. It returns the
// message and true when it did (or refused, for splitAlways), false when the program is
// to run in Twin's terminal instead. action (a constant) titles the pane; what names it in
// errors; note is said after it started.
func (sp splitPlan) start(action, what string, argv []string, dir, note string) (tea.Msg, bool) {
	if sp.how == splitNever || sp.mux == nil {
		return nil, false
	}
	fail := func(err error) (tea.Msg, bool) {
		if sp.how == splitIfFound {
			return nil, false
		}
		return splitStartedMsg{err: fmt.Errorf("%s: %w", what, err)}, true
	}
	mx := sp.mux.get()
	if mx.kind == muxNone {
		return fail(fmt.Errorf("no tmux or zellij pane to split: %s", mx.why))
	}
	p := sp.mux.probe
	// Said here rather than by env in a pane that may close at once.
	if err := ignoringEINTR(func() error { return unix.Access(dir, unix.X_OK) }); err != nil {
		return fail(fmt.Errorf("cannot enter %s: %w", dir, err))
	}
	// Found here, over PATH's absolute entries only (absoluteLookPath), and run by its
	// absolute path with that PATH: the multiplexer's own PATH, which env would search from
	// dir, is not used.
	program, err := p.lookPath(argv[0])
	if err != nil {
		// Not found here: not found in Twin's terminal either, which says so.
		return fail(err)
	}
	wrapped, err := envWrapped(mx.env, dir, absolutePATH(p.getenv("PATH")), append([]string{program}, argv[1:]...))
	if err != nil {
		return fail(err)
	}
	cmd, err := splitArgv(mx, "Twin: "+action, wrapped)
	if err != nil {
		return fail(fmt.Errorf("%s split: %w", mx.kind, err))
	}
	ctx, cancel := context.WithTimeout(context.Background(), muxTimeout)
	defer cancel()
	// A split that fails to start is reported, not run in Twin's terminal: the user may
	// be typing into where the split was to be.
	if _, err := p.run(ctx, cmd); err != nil {
		return splitStartedMsg{err: fmt.Errorf("%s: %s split: %w", what, mx.kind, err)}, true
	}
	if note == "" {
		note = fmt.Sprintf("%s runs in a new %s pane", what, mx.kind)
	}
	return splitStartedMsg{note: note}, true
}

// muxOutputLimit bounds what a tmux or zellij command's output is read of.
const muxOutputLimit = 64 << 10

// runMuxProgram runs argv with no shell and no standard input, and returns its output.
func runMuxProgram(ctx context.Context, argv []string) ([]byte, error) {
	c := exec.CommandContext(ctx, argv[0], argv[1:]...)
	c.WaitDelay = time.Second
	out := &cappedBuffer{limit: muxOutputLimit}
	errOut := &cappedBuffer{limit: muxOutputLimit}
	c.Stdout, c.Stderr = out, errOut
	if err := c.Run(); err != nil {
		if line := errOut.firstLine(); line != "" {
			return nil, fmt.Errorf("%s: %w: %s", argv[0], err, line)
		}
		return nil, fmt.Errorf("%s: %w", argv[0], err)
	}
	return bytes.Clone(out.Bytes()), nil
}

// openTTY opens Twin's controlling terminal, without making it one.
func openTTY() (int, error) {
	fd := -1
	err := ignoringEINTR(func() error {
		var err error
		fd, err = unix.Open("/dev/tty", unix.O_RDONLY|unix.O_NOCTTY|unix.O_CLOEXEC|unix.O_NONBLOCK, 0)
		return err
	})
	if err != nil {
		return -1, fmt.Errorf("no controlling terminal: %w", err)
	}
	return fd, nil
}

// controllingTTY is the device number of Twin's controlling terminal. A stat of /dev/tty
// gives /dev/tty's own number: TIOCGDEV gives the terminal behind it.
func controllingTTY() (uint64, error) {
	fd, err := openTTY()
	if err != nil {
		return 0, err
	}
	defer unix.Close(fd)
	dev, err := unix.IoctlGetUint32(fd, unix.TIOCGDEV)
	if err != nil {
		return 0, fmt.Errorf("device of the terminal: %w", err)
	}
	return unix.Mkdev(unix.Major(uint64(dev)), unix.Minor(uint64(dev))), nil
}

// ttyDeviceOf is the device number of the terminal at path.
func ttyDeviceOf(path string) (uint64, error) {
	var st unix.Stat_t
	if err := unix.Stat(path, &st); err != nil {
		return 0, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR {
		return 0, fmt.Errorf("%s is not a terminal", path)
	}
	return unix.Mkdev(unix.Major(st.Rdev), unix.Minor(st.Rdev)), nil
}

// ttyLeaderParent reads the parent of the session leader of Twin's controlling terminal
// from /proc.
func ttyLeaderParent() (muxServer, error) {
	fd, err := openTTY()
	if err != nil {
		return muxServer{}, err
	}
	sid, err := unix.IoctlGetInt(fd, unix.TIOCGSID)
	_ = unix.Close(fd)
	if err != nil {
		return muxServer{}, fmt.Errorf("session of the terminal: %w", err)
	}
	stat, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", sid))
	if err != nil {
		return muxServer{}, err
	}
	ppid, err := parentOfStat(stat)
	if err != nil {
		return muxServer{}, err
	}
	read := func(name string) ([]string, error) {
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/%s", ppid, name))
		return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00"), err
	}
	comm, err := read("comm")
	if err != nil {
		return muxServer{}, err
	}
	args, err := read("cmdline")
	if err != nil {
		return muxServer{}, err
	}
	server := muxServer{comm: strings.TrimSpace(comm[0]), args: args}
	// Another user's process: no environment to read, so no session either.
	if env, err := read("environ"); err == nil {
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "ZELLIJ_SESSION_NAME="); ok {
				server.session = v
			}
		}
	}
	return server, nil
}

// parentOfStat is the parent's pid in /proc/PID/stat: the second field after the command
// name, which is in parentheses and may hold anything, ")" too.
func parentOfStat(stat []byte) (int, error) {
	end := bytes.LastIndexByte(stat, ')')
	if end < 0 {
		return 0, fmt.Errorf("unreadable process status")
	}
	fields := strings.Fields(string(stat[end+1:]))
	if len(fields) < 2 {
		return 0, fmt.Errorf("unreadable process status")
	}
	return strconv.Atoi(fields[1])
}
