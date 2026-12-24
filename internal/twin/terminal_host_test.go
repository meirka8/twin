package twin

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The test binary as a terminal emulator and as a program run in one, by its first argument.
const (
	fakeTerminalArg = "fake-terminal"
	fakeHostedArg   = "fake-hosted"
)

// fakeTerminal is the test binary as a terminal emulator: "MODE LAB COMMAND...", LAB being the
// folder of a hostedLab. It runs COMMAND on a pseudo-terminal of its own, what LAB/keys gets
// typed into it and what it shows in LAB/screen, and says "terminal" when COMMAND ended. First,
// by MODE: "swap" makes the renames of LAB/swap; "stranger" connects to the socket with a wrong
// token; "flood" keeps more connections open that say nothing than are heard at a time;
// "version" is a trampoline of another version, and runs nothing; "notty" runs COMMAND with
// no terminal, "noctty" with one that is not its controlling terminal; "handoff" exits with success, and does the rest once it has; "silent" and "fail" exit
// (0 and 3) and run nothing.
func fakeTerminal(args []string) int {
	mode, lab, command := args[0], args[1], args[2:]
	time.AfterFunc(2*time.Minute, func() { os.Exit(97) }) // A test that failed leaves none behind
	socket := func() string { return command[slices.Index(command, inTerminalFlag)+1] }
	switch mode {
	case "notty":
		c := exec.Command(command[0], command[1:]...)
		_ = c.Run()
		return tellLab(lab, hostedSeen{Who: "terminal"})
	case "version":
		conn, err := net.Dial("unixpacket", socket())
		if err != nil {
			return 98
		}
		_, _ = fmt.Fprintf(conn, terminalHello, terminalVersion+1, command[len(command)-1])
		buf := make([]byte, 8)
		n, _ := conn.Read(buf)
		return tellLab(lab, hostedSeen{Who: "terminal", Args: [][]byte{buf[:n]}})
	case "flood":
		for range terminalHandshakes {
			conn, err := net.Dial("unixpacket", socket())
			if err != nil {
				return 99
			}
			defer conn.Close()
		}
	case "silent":
		return 0
	case "fail":
		return 3
	case "handoff":
		exe, _ := os.Executable()
		r, w, err := os.Pipe()
		if err != nil {
			return 90
		}
		c := exec.Command(exe, append([]string{fakeTerminalArg, "handed", lab}, command...)...)
		c.Stdin = r
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := c.Start(); err != nil {
			return 91
		}
		_ = w.SetDeadline(time.Time{}) // w stays open until this process ends
		return 0
	case "handed":
		_, _ = io.ReadAll(os.Stdin) // Until the process that started it has ended
	case "swap":
		data, err := os.ReadFile(filepath.Join(lab, "swap"))
		var moves [][2]string
		if err != nil || json.Unmarshal(data, &moves) != nil {
			return 92
		}
		for _, m := range moves {
			if err := os.Rename(m[0], m[1]); err != nil {
				return 93
			}
		}
	case "stranger":
		conn, err := net.Dial("unixpacket", socket())
		if err != nil {
			return 94
		}
		_, _ = fmt.Fprintf(conn, terminalHello, terminalVersion, "WRONG")
		if n, err := conn.Read(make([]byte, 64)); err == nil {
			return 95 + n // It was told something
		}
		conn.Close()
	}
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return 80
	}
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		return 81
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		return 82
	}
	slave, err := os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		return 83
	}
	screen, err := os.Create(filepath.Join(lab, "screen"))
	if err != nil {
		return 84
	}
	keys, err := os.OpenFile(filepath.Join(lab, "keys"), os.O_RDWR, 0)
	if err != nil {
		return 85
	}
	typed := make(chan struct{})
	go func() {
		defer close(typed)
		_, _ = io.Copy(master, keys)
	}()
	go func() { _, _ = io.Copy(screen, master) }()
	c := exec.Command(command[0], command[1:]...)
	c.Env = append(os.Environ(), "TERM=fake-term", "KITTY_WINDOW_ID=77", "OF_THE_EMULATOR=1")
	c.Stdin, c.Stdout, c.Stderr = slave, slave, slave
	c.ExtraFiles = []*os.File{screen} // Left open by mistake
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: mode != "noctty"}
	if err := c.Start(); err != nil {
		return 86
	}
	slave.Close()
	_ = c.Wait()
	// Under -race a process takes a second to exit: it must not read the keys of the next.
	keys.Close()
	<-typed
	return tellLab(lab, hostedSeen{Who: "terminal"})
}

// hostedSeen is what fakeHosted (Who "program" and "signal") and fakeTerminal tell the lab.
type hostedSeen struct {
	Who         string
	Args, Env   [][]byte
	Cwd, Signal string
	PID, PPID   int
	Foreground  bool // Its group is the terminal's foreground group
	OwnGroup    bool // It leads a group of its own
	FD3         string
}

// env is the value the program had of name, and whether it had one.
func (s hostedSeen) env(name string) (string, bool) {
	for _, kv := range s.Env {
		if v, ok := strings.CutPrefix(string(kv), name+"="); ok {
			return v, true
		}
	}
	return "", false
}

func (s hostedSeen) args() []string {
	var out []string
	for _, a := range s.Args {
		out = append(out, string(a))
	}
	return out
}

func tellLab(lab string, seen hostedSeen) int {
	f, err := os.OpenFile(filepath.Join(lab, "report"), os.O_WRONLY, 0)
	if err != nil {
		return 70
	}
	defer f.Close()
	b, _ := json.Marshal(seen)
	if _, err := f.Write(append(b, '\n')); err != nil {
		return 71
	}
	return 0
}

// fakeHosted is the test binary as a program in a terminal: "MODE LAB [ARG...]". It tells the
// lab what it was given, then, by MODE: a number is its exit status, after it made the file
// "made" in its folder; "hold" waits for a signal, tells the lab which and exits with 5;
// "stops" stops itself 12 times and exits with 0; "wait" waits for a line typed and exits with
// 0; "lost" first has a program of its own take the terminal and end without giving it back.
func fakeHosted(args []string) int {
	mode, lab := args[0], args[1]
	seen := hostedSeen{Who: "program", PID: os.Getpid(), PPID: os.Getppid(), OwnGroup: unix.Getpgrp() == os.Getpid()}
	seen.FD3, _ = os.Readlink("/proc/self/fd/3")
	seen.Cwd, _ = os.Getwd()
	for _, a := range args[2:] {
		seen.Args = append(seen.Args, []byte(a))
	}
	for _, kv := range os.Environ() {
		seen.Env = append(seen.Env, []byte(kv))
	}
	pgrp, err := unix.IoctlGetInt(0, unix.TIOCGPGRP)
	seen.Foreground = err == nil && pgrp == unix.Getpgrp()
	signals := make(chan os.Signal, 1)
	if mode == "hold" {
		signal.Notify(signals, syscall.SIGINT, syscall.SIGHUP, syscall.SIGTERM)
	}
	if code := tellLab(lab, seen); code != 0 {
		return code
	}
	switch mode {
	case "hold":
		select {
		case s := <-signals:
			tellLab(lab, hostedSeen{Who: "signal", Signal: s.String()})
			return 5
		case <-time.After(time.Minute): // A test that failed leaves none behind
			return 6
		}
	case "stops":
		for range pluginStopsMax + 2 {
			_ = unix.Tgkill(os.Getpid(), unix.Gettid(), unix.SIGSTOP)
		}
		return 0
	case "lost":
		taker := exec.Command("/bin/true")
		taker.SysProcAttr = &syscall.SysProcAttr{Foreground: true}
		if err := taker.Run(); err != nil {
			return 73
		}
		fallthrough
	case "wait":
		if _, err := bufio.NewReader(os.Stdin).ReadString('\n'); err != nil {
			return 74
		}
		return 0
	}
	if err := os.WriteFile("made", nil, 0o600); err != nil {
		return 72
	}
	code, _ := strconv.Atoi(mode)
	return code
}

// hostedLab is where a test meets the terminals and the programs it has run.
type hostedLab struct {
	t       *testing.T
	exe     string
	dir     string // LAB
	runtime string // XDG_RUNTIME_DIR, of a short path: sockets go below it
	report  *os.File
	lines   *bufio.Reader
	keys    *os.File
}

func newHostedLab(t *testing.T) *hostedLab {
	t.Helper()
	short := func() string {
		dir, err := os.MkdirTemp("", "tw")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(dir) })
		return realDir(t, dir)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	l := &hostedLab{t: t, exe: exe, dir: short(), runtime: short()}
	t.Setenv("XDG_RUNTIME_DIR", l.runtime)
	open := func(name string) *os.File {
		path := filepath.Join(l.dir, name)
		if err := unix.Mkfifo(path, 0o600); err != nil {
			t.Fatal(err)
		}
		f, err := os.OpenFile(path, os.O_RDWR, 0) // Never waits for the other end, nor sees it gone
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		return f
	}
	l.report, l.keys = open("report"), open("keys")
	l.lines = bufio.NewReader(l.report)
	return l
}

// terminal is the emulator of mode, as [gui] terminal names it.
func (l *hostedLab) terminal(mode string) *string {
	s := strings.Join([]string{l.exe, fakeTerminalArg, mode, l.dir}, " ")
	return &s
}

// program is the program of mode as a command line.
func (l *hostedLab) program(mode string) []string {
	return []string{l.exe, fakeHostedArg, mode, l.dir}
}

// script is the program of mode as a program with no arguments of its own.
func (l *hostedLab) script(name, mode string) string {
	path := filepath.Join(l.dir, name)
	text := fmt.Sprintf("#!/bin/sh\nexec %s \"$@\"\n", strings.Join(l.program(mode), " "))
	if err := os.WriteFile(path, []byte(text), 0o700); err != nil {
		l.t.Fatal(err)
	}
	return path
}

// next waits for what the next one tells, who must be who.
func (l *hostedLab) next(who string) hostedSeen {
	l.t.Helper()
	if err := l.report.SetReadDeadline(time.Now().Add(20 * time.Second)); err != nil {
		l.t.Fatal(err)
	}
	line, err := l.lines.ReadBytes('\n')
	if err != nil {
		l.t.Fatalf("waiting for the %s: %v", who, err)
	}
	var seen hostedSeen
	if err := json.Unmarshal(line, &seen); err != nil {
		l.t.Fatal(err)
	}
	if seen.Who != who {
		l.t.Fatalf("told by the %s (%s), want the %s", seen.Who, seen.Signal, who)
	}
	return seen
}

func (l *hostedLab) typeKeys(s string) {
	l.t.Helper()
	if _, err := l.keys.WriteString(s); err != nil {
		l.t.Fatal(err)
	}
}

// host is a terminalHost with the emulator of mode; its log goes to the list returned.
func (l *hostedLab) host(mode string) (*terminalHost, *nameLog) {
	log := &nameLog{}
	h := newTerminalHost(log.add)
	h.setConfig(guiConfig{Terminal: l.terminal(mode)})
	l.t.Cleanup(func() { h.halt(); h.cleanUp() })
	return h, log
}

// noSockets fails if the folder of the sockets is still there.
func (l *hostedLab) noSockets() {
	l.t.Helper()
	left, err := os.ReadDir(filepath.Join(l.runtime, "twin", "gui"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		l.t.Fatal(err)
	}
	if len(left) != 0 {
		l.t.Errorf("left in the runtime folder: %v", left)
	}
}

// socket waits for the socket of the request under way.
func (l *hostedLab) socket() string {
	l.t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		found, _ := filepath.Glob(filepath.Join(l.runtime, "twin", "gui", "*", "*"))
		if len(found) == 0 {
			continue
		}
		if info, err := os.Lstat(found[0]); len(found) == 1 && err == nil && info.Mode().Type() == os.ModeSocket {
			return found[0]
		}
	}
	l.t.Fatal("no socket is waiting")
	return ""
}

func command(argv ...string) *exec.Cmd { return exec.Command(argv[0], argv[1:]...) }

// The program gets the terminal, the folder and the descriptors listed, and nothing the
// emulator, the trampoline or Twin has open besides.
func TestTrampolineFds(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	dir := realDir(t, t.TempDir())
	f, err := openRunDir("Test", dir, localID(dir, true))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	run := func(extra ...*os.File) []string {
		t.Helper()
		out := filepath.Join(l.dir, "fds")
		// The shell has no file open of its own under -c, but for the folder of the glob, closed
		// by the time test looks (and no $(...), whose pipe would be one).
		c := command("/bin/sh", "-c", `for f in /proc/$$/fd/*; do test -L "$f" && printf '%s ' "${f##*/}" && readlink "$f"; done > "$1.new"; mv "$1.new" "$1"`, "sh", out)
		c.Dir, c.ExtraFiles = fmt.Sprintf("/proc/self/fd/%d", f.Fd()), extra
		if err := h.run(c, hostedHooks{}); err != nil {
			t.Fatal(err)
		}
		l.next("terminal")
		return strings.Split(strings.TrimSpace(readFile(t, out)), "\n")
	}
	check := func(got []string, extra ...string) {
		t.Helper()
		// The loop's own output is open while it runs: 1 is the file, and the shell keeps the
		// terminal it had there on a descriptor of 10 or more.
		var kept []string
		for _, line := range got {
			n, target, _ := strings.Cut(line, " ")
			if fd, _ := strconv.Atoi(n); fd == 1 || fd >= 10 && strings.HasPrefix(target, "/dev/pts/") {
				continue
			}
			if strings.HasPrefix(target, "/dev/pts/") {
				target = "tty"
			}
			kept = append(kept, n+" "+target)
		}
		if want := append([]string{"0 tty", "2 tty"}, extra...); !slices.Equal(kept, want) {
			t.Errorf("the program has %q, want %q", kept, want)
		}
	}
	check(run())
	check(run(f), "3 "+dir)
	l.noSockets()
}

// The environment is the caller's byte for byte, but for the terminal's variables; the
// arguments are too, and the folder is the one opened.
func TestTrampolineEnv(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	t.Setenv("TMUX", "/tmp/of-twins-terminal,1,0")
	t.Setenv("TERMINFO_DIRS", "/of/the/system") // Which the emulator passes on
	dir := realDir(t, t.TempDir())
	c := command(append(l.program("0"), "a b", "", "\xff\xfe\n'\"$HOME")...)
	c.Dir = dir
	c.Env = []string{"PATH=/usr/bin", "ODD=\xff\nx", "TERM=of-twin", "TERM_PROGRAM=of-twin", "TMUX=of-twin", "TERMINAL=kept", "TWIN_LINE=l"}
	if err := h.run(c, hostedHooks{}); err != nil {
		t.Fatal(err)
	}
	seen := l.next("program")
	l.next("terminal")
	if got := seen.args(); !slices.Equal(got, []string{"a b", "", "\xff\xfe\n'\"$HOME"}) || seen.Cwd != dir {
		t.Errorf("args %q in %s", got, seen.Cwd)
	}
	var env []string
	for _, kv := range seen.Env {
		env = append(env, string(kv))
	}
	slices.Sort(env)
	want := []string{"KITTY_WINDOW_ID=77", "ODD=\xff\nx", "PATH=/usr/bin", "TERM=fake-term", "TERMINAL=kept", "TERMINFO_DIRS=/of/the/system", "TWIN_LINE=l"}
	if !slices.Equal(env, want) {
		t.Errorf("environment %q, want %q", env, want)
	}
}

// How the program ended comes back: its status, its signal, and why it did not start.
func TestTrampolineExitStatus(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	run := func(argv ...string) error {
		t.Helper()
		c := command(argv...)
		c.Dir = t.TempDir()
		err := h.run(c, hostedHooks{})
		l.next("terminal")
		return err
	}
	if err := run("/bin/true"); err != nil {
		t.Errorf("true: %v", err)
	}
	var hosted *hostedExitError
	if err := run("/bin/sh", "-c", "exit 3"); !errors.As(err, &hosted) || err.Error() != "exit status 3" || !isExitStatus(err) {
		t.Errorf("exit 3: %v", err)
	}
	if err := run("/bin/sh", "-c", "kill -TERM $$"); !errors.As(err, &hosted) || err.Error() != "signal: terminated" {
		t.Errorf("killed: %v", err)
	}
	bad := filepath.Join(l.dir, "bad")
	mustWrite(t, bad, "#!/nonexistent/interpreter\n")
	if err := os.Chmod(bad, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := run(bad); !errors.Is(err, syscall.ENOENT) || isExitStatus(err) || err.Error() != "fork/exec "+bad+": no such file or directory" {
		t.Errorf("no interpreter: %v", err)
	}
	if err := run("/bin/true", strings.Repeat("x", 200<<10)); !errors.Is(err, syscall.E2BIG) {
		t.Errorf("too long an argument: %v", err)
	}
	// More than the request takes: refused before a terminal opens.
	c := command("/bin/true", strings.Repeat("x", terminalRequestMax))
	if err := h.run(c, hostedHooks{}); !errors.Is(err, syscall.E2BIG) {
		t.Errorf("too long a request: %v", err)
	}
	c = command("/bin/true")
	c.Dir = filepath.Join(l.dir, "gone")
	if err := h.run(c, hostedHooks{}); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("no folder: %v", err)
	}
	l.noSockets()
}

// start runs argv in dir on h in a goroutine; the channel gets how it ended.
func (l *hostedLab) start(h *terminalHost, dir string, argv ...string) <-chan error {
	c := command(argv...)
	c.Dir = dir
	done := make(chan error, 1)
	go func() { done <- h.run(c, hostedHooks{}) }()
	return done
}

func waitErr(t *testing.T, ch <-chan error) error {
	t.Helper()
	select {
	case err := <-ch:
		return err
	case <-time.After(20 * time.Second):
		t.Fatal("the run did not end in 20 s")
		return nil
	}
}

// The program leads the foreground group of the terminal, so Ctrl+C reaches it and not the
// trampoline, which lives to say how it ended.
func TestTrampolineTerminal(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	done := l.start(h, l.dir, l.program("hold")...)
	if seen := l.next("program"); !seen.Foreground || !seen.OwnGroup {
		t.Errorf("foreground %v, a group of its own %v", seen.Foreground, seen.OwnGroup)
	}
	l.typeKeys("\x03")
	if seen := l.next("signal"); seen.Signal != "interrupt" {
		t.Errorf("Ctrl+C is %q", seen.Signal)
	}
	if err := waitErr(t, done); err == nil || err.Error() != "exit status 5" {
		t.Errorf("ended with %v", err)
	}
	l.next("terminal")

	// Stopped more often than a plugin may be, it is continued every time.
	if err := waitErr(t, l.start(h, l.dir, l.program("stops")...)); err != nil {
		t.Errorf("a program that stops itself: %v", err)
	}
	l.next("program")
	l.next("terminal")
}

// The window closed: the program is hung up on, and how it ended is told. The trampoline
// killed: that is not known.
func TestTrampolineKilled(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	kill := func(pid int) {
		t.Helper()
		if pid <= 1 {
			t.Fatalf("pid %d", pid)
		}
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
	}
	done := l.start(h, l.dir, l.program("hold")...)
	seen := l.next("program")
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", seen.PPID)) // The emulator is the trampoline's parent
	if err != nil {
		t.Fatal(err)
	}
	emulator, err := strconv.Atoi(strings.Fields(string(status[bytes.LastIndexByte(status, ')')+2:]))[1])
	if err != nil {
		t.Fatal(err)
	}
	kill(emulator)
	if s := l.next("signal"); s.Signal != "hangup" {
		t.Errorf("the window closed is %q", s.Signal)
	}
	if err := waitErr(t, done); err == nil || err.Error() != "exit status 5 (its terminal was closed)" {
		t.Errorf("the window closed: %v", err)
	}

	done = l.start(h, l.dir, l.program("hold")...)
	kill(l.next("program").PPID)
	if err := waitErr(t, done); !errors.Is(err, errTerminalGone) {
		t.Errorf("the trampoline killed: %v", err)
	}
	l.next("signal") // Its session's leader died: the kernel hangs up on it
	l.next("terminal")
	l.noSockets()
}

// A connection with a wrong token, or of another user, is refused, told nothing and logged,
// and the trampoline is still waited for.
func TestTrampolineRefusesStranger(t *testing.T) {
	l := newHostedLab(t)
	h, log := l.host("stranger")
	if err := waitErr(t, l.start(h, l.dir, "/bin/true")); err != nil {
		t.Fatal(err)
	}
	l.next("terminal")
	if got := log.list(); len(got) != 1 || !strings.Contains(got[0], "does not have this request's token") {
		t.Errorf("the log has %q", got)
	}

	h, log = l.host("pty")
	h.peerUID = func(*net.UnixConn) (uint32, error) { return uint32(os.Getuid()) + 1, nil }
	h.connectWait = time.Minute
	run := l.start(h, l.dir, "/bin/true")
	for deadline := time.Now().Add(30 * time.Second); len(log.list()) == 0; {
		if time.Now().After(deadline) {
			t.Fatal("the connection was not refused")
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.halt() // Nobody else comes
	if err := waitErr(t, run); !errors.Is(err, ErrSessionEnded) {
		t.Errorf("another user's: %v", err)
	}
	if got := log.list(); len(got) != 1 || !strings.Contains(got[0], "of another user") {
		t.Errorf("the log has %q", got)
	}
	l.typeKeys("\n") // The trampoline says so in the terminal, and waits for Enter
	l.next("terminal")

	// The folder is closed to others at every level while a request waits, and the socket goes.
	h, _ = l.host("silent")
	h.connectWait = time.Minute
	done := l.start(h, l.dir, "/bin/true")
	dir := filepath.Dir(l.socket())
	for d := dir; d != l.runtime; d = filepath.Dir(d) {
		if info, err := os.Lstat(d); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v, %v", d, info, err)
		}
	}
	h.halt()
	if err := waitErr(t, done); !errors.Is(err, ErrSessionEnded) {
		t.Errorf("halted: %v", err)
	}
	h.cleanUp()
	l.noSockets()
}

// An updated Twin on disk speaks another version: said at once, and it is told to end.
func TestTrampolineOtherVersion(t *testing.T) {
	l := newHostedLab(t)
	h, log := l.host("version")
	h.connectWait = time.Hour
	err := waitErr(t, l.start(h, l.dir, "/bin/true"))
	var refused *notStartedError
	if !errors.Is(err, errTerminalOther) || !errors.As(err, &refused) || len(log.list()) != 0 {
		t.Errorf("%v, log %q", err, log.list())
	}
	if told := l.next("terminal").args(); !slices.Equal(told, []string{string(rune(packetNothing))}) {
		t.Errorf("told %q", told)
	}
	l.noSockets()
}

// An emulator that hands over to a server and exits is waited for; one that never opens ends
// in the timeout, and one that fails sooner.
func TestTrampolineEmulators(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("handoff")
	if err := waitErr(t, l.start(h, l.dir, l.program("4")...)); err == nil || err.Error() != "exit status 4" {
		t.Errorf("handed over: %v", err)
	}
	l.next("program")
	l.next("terminal")

	h, _ = l.host("silent")
	h.connectWait = 300 * time.Millisecond
	if err := waitErr(t, l.start(h, l.dir, "/bin/true")); !errors.Is(err, errTerminalSilent) {
		t.Errorf("silent: %v", err)
	}
	h, _ = l.host("fail")
	h.failGrace, h.connectWait = 10*time.Millisecond, time.Minute
	if err := waitErr(t, l.start(h, l.dir, "/bin/true")); err == nil || !strings.HasSuffix(err.Error(), "did not open: exit status 3") {
		t.Errorf("failed: %v", err)
	}
	missing := "/nonexistent/terminal"
	h.setConfig(guiConfig{Terminal: &missing})
	if err := h.run(command("/bin/true"), hostedHooks{}); err == nil || !strings.HasPrefix(err.Error(), "[gui] terminal: ") {
		t.Errorf("not installed: %v", err)
	}
	h.setConfig(guiConfig{})
	if err := h.run(command("/bin/true"), hostedHooks{}); !errors.Is(err, errNoTerminal) {
		t.Errorf("none: %v", err)
	}
	h.setConfig(guiConfig{Terminal: l.terminal("silent")})
	h.self = func() (string, error) { return "/nonexistent/twin-gui", nil }
	if err := h.run(command("/bin/true"), hostedHooks{}); err == nil || !strings.Contains(err.Error(), "start Twin again") {
		t.Errorf("Twin gone from the disk: %v", err)
	}
	l.noSockets()
}

// Only so many programs run in terminals at a time.
func TestTrampolineLimit(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	for range terminalsMax {
		if err := h.begin(); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.run(command("/bin/true"), hostedHooks{}); !errors.Is(err, errTooManyTerminals) {
		t.Errorf("one more: %v", err)
	}
	h.end()
	if err := waitErr(t, l.start(h, l.dir, "/bin/true")); err != nil {
		t.Errorf("after one ended: %v", err)
	}
	l.next("terminal")
	for range terminalsMax - 1 {
		h.end()
	}
}

// The hooks: what the caller checked is checked again once the terminal is open, and refuses
// the program; what it was given is let go of once it has it.
func TestTrampolineHooks(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	c := command(l.program("0")...)
	c.Dir = l.dir
	no := errors.New("it changed")
	if err := h.run(c, hostedHooks{recheck: func() error { return no }, sent: func() { t.Error("sent") }}); !errors.Is(err, no) {
		t.Errorf("refused: %v", err)
	}
	l.next("terminal") // With no word of the program

	sent := make(chan struct{})
	done := make(chan error, 1)
	c = command(l.program("hold")...)
	c.Dir = l.dir
	go func() { done <- h.run(c, hostedHooks{sent: func() { close(sent) }}) }()
	l.next("program")
	select {
	case <-sent:
	case <-time.After(10 * time.Second):
		t.Error("not let go of while the program runs")
	}
	l.typeKeys("\x03")
	l.next("signal")
	if err := waitErr(t, done); err == nil {
		t.Error("no status")
	}
	l.next("terminal")
}

// What a Twin that was killed left is removed. The folder of one that runs is locked, and
// stays, whatever its process id; so does what is not a folder of sockets.
func TestTrampolineSweepsStaleSockets(t *testing.T) {
	parent := t.TempDir()
	socket := func(dir string, mode os.FileMode) {
		t.Helper()
		if err := os.Mkdir(filepath.Join(parent, dir), mode); err != nil {
			t.Fatal(err)
		}
		if err := unix.Mknod(filepath.Join(parent, dir, "s"), unix.S_IFSOCK|0o600, 0); err != nil {
			t.Fatal(err)
		}
	}
	lock := func(dir string) *os.File {
		t.Helper()
		f, err := os.Open(filepath.Join(parent, dir))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { f.Close() })
		if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
			t.Fatal(err)
		}
		return f
	}
	socket("dead", 0o700)
	socket("live", 0o700)
	socket("kept", 0o700)
	socket("open", 0o755) // Not a folder Twin makes
	live := lock("live")
	mustWrite(t, filepath.Join(parent, "kept", "file"), "not a socket")
	there := func(want map[string]bool) {
		t.Helper()
		for path, want := range want {
			if _, err := os.Lstat(filepath.Join(parent, path)); (err == nil) != want {
				t.Errorf("%s: %v, want it there: %v", path, err, want)
			}
		}
	}
	sweepSockets(parent)
	there(map[string]bool{"dead": false, "live/s": true, "kept/s": false, "kept/file": true, "open/s": true})
	live.Close() // Killed
	sweepSockets(parent)
	there(map[string]bool{"live": false})
}

// The folder of a session is locked while it waits for a terminal, so another Twin's sweep
// leaves it; one cleaned away meanwhile is made again for the next program.
func TestTrampolineFolderHeld(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("silent")
	h.connectWait = time.Minute
	first := l.start(h, l.dir, "/bin/true")
	socket := l.socket()
	sweepSockets(filepath.Join(l.runtime, "twin", "gui"))
	if _, err := os.Lstat(socket); err != nil {
		t.Fatalf("swept while in use: %v", err)
	}
	if err := os.RemoveAll(filepath.Join(l.runtime, "twin")); err != nil {
		t.Fatal(err)
	}
	second := l.start(h, l.dir, "/bin/true")
	if again := l.socket(); filepath.Dir(again) == filepath.Dir(socket) {
		t.Error("the same folder")
	}
	h.halt()
	for _, run := range []<-chan error{first, second} {
		if err := waitErr(t, run); !errors.Is(err, ErrSessionEnded) {
			t.Errorf("halted: %v", err)
		}
	}
	h.cleanUp()
	l.noSockets()
	// Once Close has begun, no window opens.
	marker := filepath.Join(l.dir, "opened")
	script := filepath.Join(l.dir, "emulator")
	if err := os.WriteFile(script, []byte("#!/bin/sh\ntouch "+marker+"\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := h.open([]string{script}, l.exe); !errors.Is(err, ErrSessionEnded) {
		t.Errorf("opened after the end: %v", err)
	}
	h.cleanUp()
	if _, err := os.Lstat(marker); err == nil {
		t.Error("a terminal was started")
	}
}

// Connections that say nothing do not keep the trampoline out, however long they may stay.
func TestTrampolineFlood(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("flood")
	h.helloIn, h.connectWait = time.Hour, time.Hour
	if err := waitErr(t, l.start(h, l.dir, "/bin/true")); err != nil {
		t.Error(err)
	}
	l.next("terminal")
}

// What is no terminal emulator gives no terminal: said, and nothing runs. A terminal that is
// not the trampoline's own to hand on still runs the program, in the trampoline's group.
func TestTrampolineNoTerminal(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("notty")
	err := waitErr(t, l.start(h, l.dir, l.program("0")...))
	if err == nil || err.Error() != errNoTTY.Error() || isExitStatus(err) {
		t.Errorf("no terminal: %v", err)
	}
	l.next("terminal") // Without a word of the program

	h, _ = l.host("noctty")
	done := l.start(h, l.dir, l.program("hold")...)
	seen := l.next("program")
	if seen.OwnGroup || seen.Foreground {
		t.Errorf("a group of its own %v, foreground %v", seen.OwnGroup, seen.Foreground)
	}
	if err := syscall.Kill(seen.PPID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if got := l.next("signal"); got.Signal != "terminated" {
		t.Errorf("SIGTERM is %q", got.Signal)
	}
	if err := waitErr(t, done); err == nil || err.Error() != "exit status 5" {
		t.Errorf("ended with %v", err)
	}
	l.next("terminal")
}

// A SIGTERM to the trampoline goes to the program, and it waits for its end; a program whose
// terminal was taken by one that is gone gets it back.
func TestTrampolineSignalsAndForeground(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	done := l.start(h, l.dir, l.program("hold")...)
	if err := syscall.Kill(l.next("program").PPID, syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	if got := l.next("signal"); got.Signal != "terminated" {
		t.Errorf("SIGTERM is %q", got.Signal)
	}
	if err := waitErr(t, done); err == nil || err.Error() != "exit status 5" {
		t.Errorf("ended with %v", err)
	}
	l.next("terminal")

	done = l.start(h, l.dir, l.program("lost")...)
	l.next("program")
	l.typeKeys("\n")
	if err := waitErr(t, done); err != nil {
		t.Errorf("a program that lost its terminal: %v", err)
	}
	l.next("terminal")
}

// The trampoline's role without what it needs says so and ends: it never opens Twin.
func TestTrampolineMissingArguments(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{inTerminalFlag}, {inTerminalFlag, "/s"}, {inTerminalFlag, "/s", "T", "more"}} {
		out, err := exec.Command(exe, args...).CombinedOutput()
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 2 || !strings.Contains(string(out), "not for use by hand") {
			t.Errorf("%q: %v, %q", args, err, out)
		}
	}
}

// A program below a folder whose name is not UTF-8 runs.
func TestTrampolineOddProgramPath(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	bin := filepath.Join(t.TempDir(), "b\xffn")
	if err := os.Mkdir(bin, 0o700); err != nil {
		t.Skipf("no such names here: %v", err)
	}
	if err := os.WriteFile(filepath.Join(bin, "prog"), []byte("#!/bin/sh\nexit 9\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	if err := waitErr(t, l.start(h, l.dir, "prog")); err == nil || err.Error() != "exit status 9" {
		t.Errorf("ended with %v", err)
	}
	l.next("terminal")
}

// Messages that make no sense, from either side, are refused.
func TestTrampolineBadMessages(t *testing.T) {
	pair := func() (a, b *net.UnixConn) {
		t.Helper()
		fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
		if err != nil {
			t.Fatal(err)
		}
		var conns []*net.UnixConn
		for _, fd := range fds {
			f := os.NewFile(uintptr(fd), "pair")
			c, err := net.FileConn(f)
			f.Close()
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { c.Close() })
			conns = append(conns, c.(*net.UnixConn))
		}
		return conns[0], conns[1]
	}
	for name, tt := range map[string]struct {
		packets []string
		want    error
	}{
		"closed":              {nil, errTerminalEarly},
		"closed once started": {[]string{"S"}, errTerminalGone},
		"a status first":      {[]string{"X\x00\x00\x00\x00\x00"}, errTerminalReply},
		"a short status":      {[]string{"S", "X\x00"}, errTerminalReply},
		"a stop":              {[]string{"S", "X\x7f\x13\x00\x00\x00"}, errTerminalReply},
		"started twice":       {[]string{"S", "S"}, errTerminalReply},
		"a failure after":     {[]string{"S", "E\x02\x00\x00\x00no"}, errTerminalReply},
		"too long":            {[]string{"E\x02\x00\x00\x00" + strings.Repeat("x", 2*terminalReplyMax)}, errTerminalReply},
		"unknown":             {[]string{"?"}, errTerminalReply},
	} {
		a, b := pair()
		for _, p := range tt.packets {
			if _, err := a.Write([]byte(p)); err != nil {
				t.Fatal(err)
			}
		}
		a.Close()
		if err := readTerminalResult(b); !errors.Is(err, tt.want) {
			t.Errorf("%s: %v, want %v", name, err, tt.want)
		}
	}

	before := openFDs(t)
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	bad, err := requestFile([]byte(`{"Path":""}`))
	if err != nil {
		t.Fatal(err)
	}
	defer bad.Close()
	for name, tt := range map[string]struct {
		text  string
		files []*os.File
	}{
		"nothing with a file": {"Q", []*os.File{null}},
		"no files":            {"R\x02", nil},
		"a wrong count":       {"R\x03", []*os.File{bad, null}},
		"too many":            {"R\x07", []*os.File{bad, null, null, null, null, null, null}},
		"no program":          {"R\x02", []*os.File{bad, null}},
		"no request":          {"R\x02", []*os.File{null, null}},
		"unknown":             {"?", nil},
	} {
		a, b := pair()
		var fds []int
		for _, f := range tt.files {
			fds = append(fds, int(f.Fd()))
		}
		if _, _, err := a.WriteMsgUnix([]byte(tt.text), unix.UnixRights(fds...), nil); err != nil {
			t.Fatal(err)
		}
		if x, err := receiveTerminalRequest(b); err == nil {
			t.Errorf("%s: taken: %+v", name, x)
		}
		a.Close()
		b.Close()
	}
	if after := openFDs(t); after > before+2 { // null and bad
		t.Errorf("%d descriptors open, %d before", after, before)
	}
}

// The deadlines of the first messages end with them: a program may run for days before the
// trampoline says how it ended.
func TestTrampolineOutlivesItsDeadlines(t *testing.T) {
	l := newHostedLab(t)
	path := filepath.Join(l.runtime, "s")
	li, err := net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
	if err != nil {
		t.Fatal(err)
	}
	defer li.Close()
	old := terminalDialWait
	terminalDialWait = 100 * time.Millisecond
	defer func() { terminalDialWait = old }()
	conn, err := dialSession(path, "TOKEN")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	past := time.After(terminalDialWait + 50*time.Millisecond)
	session, err := li.AcceptUnix()
	if err != nil {
		t.Fatal(err)
	}
	defer session.Close()
	c := command("/bin/true")
	body, err := encodeTerminalRequest(c)
	if err != nil {
		t.Fatal(err)
	}
	defer body.Close()
	folder, err := openStartFolder(l.dir)
	if err != nil {
		t.Fatal(err)
	}
	defer folder.Close()
	if err := sendTerminalRequest(session, []*os.File{body, folder}); err != nil {
		t.Fatal(err)
	}
	x, err := receiveTerminalRequest(conn)
	if err != nil {
		t.Fatal(err)
	}
	x.close()
	<-past
	if _, err := conn.Write([]byte{packetStarted}); err != nil {
		t.Errorf("after the deadline: %v", err)
	}
}

func TestTerminalCommand(t *testing.T) {
	str := func(s string) *string { return &s }
	for name, tt := range map[string]struct {
		setting   *string
		env       string
		installed string
		want      string // "" for an error
	}{
		"the setting":             {str("kitty --single-instance --"), "alacritty", "kitty alacritty", "/bin/kitty --single-instance --"},
		"quotes":                  {str(`kitty -T "a b" --`), "", "kitty", "/bin/kitty -T a b --"},
		"a known name alone":      {str("wezterm"), "", "wezterm", "/bin/wezterm start --"},
		"by its path":             {str("/opt/alacritty"), "", "/opt/alacritty", "/bin//opt/alacritty -e"},
		"an unknown name alone":   {str("mine"), "", "mine", "/bin/mine"},
		"one not installed":       {str("mine"), "kitty", "kitty", ""},
		"$TERMINAL":               {nil, "alacritty", "kitty alacritty", "/bin/alacritty -e"},
		"$TERMINAL with args":     {nil, "foot -a x", "foot", "/bin/foot -a x"},
		"$TERMINAL, args alone":   {nil, "xterm -fa Mono", "xterm", "/bin/xterm -fa Mono -e"},
		"$TERMINAL, all said":     {nil, "alacritty --class x -e", "alacritty", "/bin/alacritty --class x -e"},
		"$TERMINAL, unknown args": {nil, "mine --run", "mine", "/bin/mine --run"},
		"$TERMINAL, a subcommand": {nil, "wezterm start --class x", "wezterm", "/bin/wezterm start --class x --"},
		"wezterm's alias":         {nil, "wezterm -e", "wezterm", "/bin/wezterm -e"},
		"a setting with args":     {str("kitty --hold"), "", "kitty", "/bin/kitty --hold --"},
		"an unknown setting's":    {str("mine --run"), "", "mine", "/bin/mine --run"},
		"$TERMINAL, unknown":      {nil, "mine", "mine", "/bin/mine -e"},
		"$TERMINAL not installed": {nil, "mine", "kitty", "/bin/kitty --"},
		"$TERMINAL, relative":     {nil, "./mine", "./mine kitty", "/bin/kitty --"},
		"the system's":            {nil, "", "kitty xdg-terminal-exec", "/bin/xdg-terminal-exec"},
		"Debian's":                {nil, "", "kitty x-terminal-emulator", "/bin/x-terminal-emulator -e"},
		"in order":                {nil, "", "xterm cosmic-term alacritty", "/bin/alacritty -e"},
		"none":                    {nil, "", "", ""},
	} {
		look := func(p string) (string, error) {
			if slices.Contains(strings.Fields(tt.installed), p) {
				return "/bin/" + p, nil
			}
			return "", &exec.Error{Name: p, Err: exec.ErrNotFound}
		}
		getenv := func(k string) string { return map[string]string{"TERMINAL": tt.env}[k] }
		got, err := terminalCommand(guiConfig{Terminal: tt.setting}, getenv, look)
		if strings.Join(got, " ") != tt.want || (err == nil) != (tt.want != "") {
			t.Errorf("%s: %q, %v, want %q", name, got, err, tt.want)
		}
	}
}

// The config is one file for twin-fm and twin-gui: both read [gui], and check it.
func TestGUIConfig(t *testing.T) {
	c, _, err := loadConfig(writeConfig(t, "[gui]\nterminal = \"kitty --\"\n"))
	if err != nil || c.GUI.Terminal == nil || *c.GUI.Terminal != "kitty --" {
		t.Errorf("%+v, %v", c.GUI, err)
	}
	for text, want := range map[string]string{
		"terminal = \"\"":            "gui.terminal: it is blank",
		"terminal = \"bin/kitty\"":   "gui.terminal: \"bin/kitty\" is a relative path",
		"terminal = \"kitty 'x\"":    "gui.terminal: ",
		"terminal = \"a\\u0000b\"":   "gui.terminal: ",
		"terminal = [\"kitty\"]":     "terminal",
		"terminals = \"kitty --\"\n": "unknown setting gui.terminals",
	} {
		if _, _, err := loadConfig(writeConfig(t, "[gui]\n"+text)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", text, err, want)
		}
	}
	// twin-fm has a terminal, and no trampoline.
	if _, err := parseArgs([]string{inTerminalFlag, "/s", "T"}, func(string) string { return "" }); err == nil {
		t.Error("twin-fm takes " + inTerminalFlag)
	}
}
