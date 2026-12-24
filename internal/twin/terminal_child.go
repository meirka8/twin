package twin

import (
	"bufio"
	"encoding/binary"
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
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The trampoline: Twin's own executable, run by a terminal emulator as
// "SELF --in-terminal SOCKET TOKEN" (terminalChild, a role of ChildMain). It asks the
// session on SOCKET (terminal_host.go, where the protocol is) what to run, runs it in the
// terminal it was started in, says how it ended and exits, which closes the terminal.
//
//   - It runs only what the session at SOCKET tells it, and that session must be of the same
//     user (SO_PEERCRED). It never runs a shell of its own accord.
//   - The program gets the terminal as its standard input, output and error, the folder by
//     its descriptor (/proc/self/fd/N, as runWith does), the descriptors the session sent
//     from fd 3 on, and nothing else: every descriptor the emulator left open, and
//     every one received, is close-on-exec.
//   - Its environment is the one the session sent, but for the variables that tell of a
//     terminal (terminalVar), which are taken from the trampoline's own: Twin was started
//     from a desktop, or from another terminal, and its TERM or KITTY_WINDOW_ID would be a
//     lie here. A variable of those that this terminal does not set is left out.
//   - It is the leader of its own process group, the terminal's foreground group when the
//     trampoline is in it (lendTerminal, shared with the terminal plugins): Ctrl+C reaches
//     the program, not the trampoline. It is continued when it stops (Ctrl+Z in an editor),
//     as many times as it likes: unlike a plugin it is the user's own, and is never killed.
//     A program stopped because it lost the terminal (what it started took it and died) gets
//     it back first.
//   - When the program ends, what it left running is left alone, and the terminal goes back
//     to the trampoline's group first, so that closing it hangs up on nothing of the user's.
//   - The terminal closed while the program runs: SIGHUP (and a SIGTERM) is passed on to the
//     program, which decides, and the trampoline still waits for it and says how it ended.
//   - The session gone (its window closed): nothing happens to the program. The trampoline
//     does not even look until it has something to say, and then it is told by nobody.
//   - A terminal plugin (terminalRequest.Plugin; plugin_terminal.go has its rules) is the
//     exception to all of that: its answer is for the session alone, so it does not outlive
//     what asked. It has no core file, always leads a group of its own and dies with the
//     trampoline (Pdeathsig, its leader; the kernel hangs up on the rest of a foreground
//     group). The group is killed when the leader ends, while that is still a zombie; when
//     the session says so (packetKill: it wrote too much); past pluginStopsMax stops; and
//     terminalPluginGrace after it was told to end (SIGHUP) because its terminal closed or
//     the session went away, which the trampoline watches for, or after a SIGTERM. Whether
//     the terminal is there still is looked at when it ends too (terminalHungUp): what was
//     read from a terminal that closed, an end of file, is nobody's answer. Known limit: with
//     the trampoline itself killed (SIGKILL), a member of the group other than its leader
//     that ignores SIGHUP lives on.

// errNoTTY is a trampoline not in a terminal: what started it is no terminal emulator.
var errNoTTY = errors.New("the terminal emulator gave no terminal; check [gui] terminal")

// terminalDialWait bounds the connection to the session and the first message; a variable for
// the tests.
var terminalDialWait = 10 * time.Second

const (
	terminalRequestWait = 30 * time.Second // The session checks the files again first
	// terminalStopPause slows a program that stops itself over and over, after
	// pluginStopsMax times.
	terminalStopPause = 100 * time.Millisecond
	// terminalPluginGrace is what a plugin has to end by itself once it is told to.
	terminalPluginGrace = 2 * time.Second
)

// terminalChild is the trampoline: args are the socket and the token. It returns the exit
// code of the process, which nobody but the emulator sees.
func terminalChild(args []string) int {
	closeOnExecAll()
	// Caught and not ignored, which the program would inherit.
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT, syscall.SIGQUIT)
	if len(args) != 2 {
		return complainInTerminal(errors.New("--in-terminal is how Twin runs a program in a terminal; it is not for use by hand"))
	}
	conn, err := dialSession(args[0], args[1])
	if err != nil {
		return complainInTerminal(fmt.Errorf("nothing waits for this terminal any more: %w", err))
	}
	defer conn.Close()
	x, err := receiveTerminalRequest(conn)
	if err != nil {
		conn.Close() // Before the wait for Enter: a request that comes late is not kept in it
		return complainInTerminal(fmt.Errorf("what to run did not come from Twin: %w", err))
	}
	if x == nil {
		return 0 // Nothing to run: Twin says why
	}
	defer x.close()
	var session <-chan bool
	if x.req.Plugin {
		session = watchSession(conn)
	}
	end, err := x.run(signals, session, func() { _, _ = conn.Write([]byte{packetStarted}) })
	if err != nil {
		reply := binary.LittleEndian.AppendUint32([]byte{packetFailed}, 0)
		var errno syscall.Errno
		if errors.As(err, &errno) {
			binary.LittleEndian.PutUint32(reply[1:], uint32(errno))
		}
		text := err.Error()
		_, _ = conn.Write(append(reply, text[:min(len(text), terminalReplyMax-len(reply))]...))
		return 1
	}
	reply := append(binary.LittleEndian.AppendUint32([]byte{packetExited}, uint32(end.status)), 0)
	if end.closed {
		reply[5] |= terminalClosedFlag
	}
	if end.stopped {
		reply[5] |= terminalStoppedFlag
	}
	_, _ = conn.Write(reply) // Fails when Twin is gone: then nobody asks
	return 0
}

// watchSession waits for what the session says while a plugin runs: true to kill it now
// (packetKill), false when the session is gone, or says anything else.
func watchSession(conn *net.UnixConn) <-chan bool {
	said := make(chan bool, 1)
	go func() {
		buf := make([]byte, 2)
		n, err := conn.Read(buf)
		said <- err == nil && n == 1 && buf[0] == packetKill
	}()
	return said
}

// complainInTerminal says err in the terminal, and waits for Enter if there is someone to
// press it: the window closes with the process, and Twin may be gone, so nobody else says.
func complainInTerminal(err error) int {
	fmt.Fprintf(os.Stderr, "twin: %s\n", safeText(err.Error()))
	if _, notTTY := unix.IoctlGetTermios(0, unix.TCGETS); notTTY == nil {
		fmt.Fprint(os.Stderr, "Press Enter to close this terminal ")
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	}
	return 2
}

// closeOnExecAll marks every descriptor above standard error close-on-exec: the emulator may
// have left some of its own open.
func closeOnExecAll() {
	if unix.CloseRange(3, ^uint(0)>>1, unix.CLOSE_RANGE_CLOEXEC) == nil {
		return
	}
	entries, err := os.ReadDir("/proc/self/fd") // Before Linux 5.11
	if err != nil {
		return
	}
	for _, e := range entries {
		if fd, err := strconv.Atoi(e.Name()); err == nil && fd > 2 {
			unix.CloseOnExec(fd)
		}
	}
}

// dialSession connects to the session's socket and says who it is.
func dialSession(socket, token string) (*net.UnixConn, error) {
	if !filepath.IsAbs(socket) {
		return nil, fmt.Errorf("%q is not an absolute path", socket)
	}
	d := net.Dialer{Timeout: terminalDialWait}
	c, err := d.Dial("unixpacket", socket)
	if err != nil {
		return nil, err
	}
	conn := c.(*net.UnixConn)
	uid, err := peerUID(conn)
	if err == nil && uid != uint32(os.Getuid()) {
		err = fmt.Errorf("the socket is of another user (%d)", uid)
	}
	if err == nil {
		_ = conn.SetWriteDeadline(time.Now().Add(terminalDialWait))
		_, err = fmt.Fprintf(conn, terminalHello, terminalVersion, token)
	}
	if err != nil {
		conn.Close()
		return nil, err
	}
	return conn, nil
}

// terminalRun is what the trampoline was given to run.
type terminalRun struct {
	req    terminalRequest
	folder *os.File
	extra  []*os.File
}

func (x *terminalRun) close() {
	x.folder.Close()
	for _, f := range x.extra {
		f.Close()
	}
}

// receiveTerminalRequest reads the session's answer: what to run, or nil for nothing.
func receiveTerminalRequest(conn *net.UnixConn) (*terminalRun, error) {
	_ = conn.SetReadDeadline(time.Now().Add(terminalRequestWait))
	buf := make([]byte, 16)
	oob := make([]byte, unix.CmsgSpace((2+terminalExtraMax)*4))
	n, oobn, flags, _, err := conn.ReadMsgUnix(buf, oob) // Close-on-exec, by the net package
	if err != nil {
		return nil, err
	}
	files, err := receivedFiles(oob[:oobn])
	fail := func(err error) (*terminalRun, error) {
		for _, f := range files {
			f.Close()
		}
		return nil, err
	}
	switch {
	case err != nil:
		return fail(err)
	case n == 1 && buf[0] == packetNothing && len(files) == 0:
		return nil, nil
	case flags&(unix.MSG_TRUNC|unix.MSG_CTRUNC) != 0, n != 2, buf[0] != packetRequest, int(buf[1]) != len(files), len(files) < 2:
		return fail(errors.New("a message that makes no sense"))
	}
	x := &terminalRun{folder: files[1], extra: files[2:]}
	data, err := io.ReadAll(io.NewSectionReader(files[0], 0, terminalRequestMax+1))
	switch {
	case err != nil:
		return fail(err)
	case len(data) > terminalRequestMax:
		return fail(errors.New("it is too long"))
	}
	if err := json.Unmarshal(data, &x.req); err != nil {
		return fail(err)
	}
	if len(x.req.Path) == 0 || len(x.req.Argv) == 0 {
		return fail(errors.New("it names no program"))
	}
	files[0].Close()
	_ = conn.SetDeadline(time.Time{}) // The program may run for days before the next message
	return x, nil
}

// receivedFiles are the descriptors of a control message.
func receivedFiles(oob []byte) ([]*os.File, error) {
	msgs, err := unix.ParseSocketControlMessage(oob)
	if err != nil {
		return nil, err
	}
	var files []*os.File
	for _, m := range msgs {
		fds, err := unix.ParseUnixRights(&m)
		if err != nil {
			return files, err
		}
		for _, fd := range fds {
			files = append(files, os.NewFile(uintptr(fd), "received"))
		}
	}
	return files, nil
}

// terminalEnd is how a program in the trampoline's terminal ended.
type terminalEnd struct {
	status  syscall.WaitStatus
	closed  bool // The terminal was closed meanwhile
	stopped bool // A plugin, killed for it was stopped more than pluginStopsMax times
}

// run runs the program in the terminal of the trampoline's standard input and waits for its
// end; started is called once it runs. session is watchSession's, nil but for a plugin. The
// error is why it did not start.
func (x *terminalRun) run(signals <-chan os.Signal, session <-chan bool, started func()) (end terminalEnd, err error) {
	select {
	case s := <-signals:
		if s == syscall.SIGHUP || s == syscall.SIGTERM {
			return end, errTerminalEarly
		}
	default:
	}
	if _, err := unix.IoctlGetTermios(0, unix.TCGETS); err != nil {
		return end, errNoTTY
	}
	text := func(from [][]byte) []string {
		out := make([]string, len(from))
		for i, b := range from {
			out[i] = string(b)
		}
		return out
	}
	cmd := &exec.Cmd{Path: string(x.req.Path), Args: text(x.req.Argv), Env: terminalEnviron(text(x.req.Env), os.Environ()),
		Dir:   fmt.Sprintf("/proc/self/fd/%d", x.folder.Fd()),
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, ExtraFiles: x.extra}
	attr := &syscall.SysProcAttr{}
	plugin := x.req.Plugin
	if plugin {
		// Before it starts, on the trampoline itself, which it inherits it from.
		if err := limitProcess(0, procLimit{unix.RLIMIT_CORE, 0}); err != nil {
			return end, fmt.Errorf("limiting it: %w", err)
		}
		attr.Setpgid, attr.Pdeathsig = true, syscall.SIGKILL
	}
	cmd.SysProcAttr = attr
	giveBack, lent := lendTerminal(attr, os.Stdin)
	defer func() { _ = giveBack() }() // A failed exec included
	if err := cmd.Start(); err != nil {
		return end, err
	}
	x.close() // The program has them: kept here they would hold the folder's drive
	started()
	pid := cmd.Process.Pid

	// Signals are passed on to the program's group (or to it alone, when it is in the
	// trampoline's), only while it is not reaped.
	var mu sync.Mutex // Guards reaped and end.closed
	reaped := false
	to := pid
	if lent || plugin { // It leads a group of its own
		to = -pid
	}
	tell := func(sigs ...syscall.Signal) {
		mu.Lock()
		defer mu.Unlock()
		if reaped {
			return
		}
		for _, s := range sigs {
			_ = syscall.Kill(to, s)
		}
	}
	ended := make(chan struct{})
	passed := make(chan struct{})
	go func() {
		defer close(passed)
		var kill <-chan time.Time // A plugin told to end is killed then
		endBy := func(s syscall.Signal) {
			tell(s, syscall.SIGCONT) // A stopped one acts on it only then
			if plugin && kill == nil {
				kill = time.After(terminalPluginGrace)
			}
		}
		for {
			select {
			case s := <-signals:
				if s == syscall.SIGHUP {
					mu.Lock()
					end.closed = true
					mu.Unlock()
				}
				// SIGINT and SIGQUIT are the terminal's own, which it sends the program too.
				if s == syscall.SIGHUP || s == syscall.SIGTERM {
					endBy(s.(syscall.Signal))
				}
			case now := <-session:
				session = nil // It says one thing only
				if now {
					tell(syscall.SIGKILL)
				} else {
					endBy(syscall.SIGHUP)
				}
			case <-kill:
				tell(syscall.SIGKILL)
			case <-ended:
				return
			}
		}
	}()
	switch {
	case plugin:
		waitExitStops(pid, func(stops int) {
			if stops > pluginStopsMax {
				end.stopped = true
				tell(syscall.SIGKILL)
			} else if lent {
				lendAgain(pid)
			}
		})
		tell(syscall.SIGKILL) // What it left in its group goes with it
		if terminalHungUp(0) {
			mu.Lock()
			end.closed = true
			mu.Unlock()
		}
	case lent:
		waitExitStops(pid, func(stops int) {
			if stops > pluginStopsMax {
				time.Sleep(terminalStopPause)
			}
			lendAgain(pid)
		})
	default:
		waitExit(pid)
	}
	_ = giveBack() // Before the terminal closes: see the top of the file
	mu.Lock()
	reaped = true
	mu.Unlock()
	werr := cmd.Wait()
	close(ended)
	<-passed
	if cmd.ProcessState == nil {
		return end, werr // Never: it started
	}
	end.status = cmd.ProcessState.Sys().(syscall.WaitStatus)
	return end, nil
}

// terminalHungUp reports whether the terminal fd was closed at its other end.
func terminalHungUp(fd int) bool {
	fds := []unix.PollFd{{Fd: int32(fd)}} // A hang-up is told unasked
	err := ignoringEINTR(func() error { _, err := unix.Poll(fds, 0); return err })
	return err == nil && fds[0].Revents&(unix.POLLHUP|unix.POLLERR|unix.POLLNVAL) != 0
}

// lendAgain makes the group of pid, stopped, the terminal's foreground group again if no
// group that is there is: only the trampoline's, or one whose processes are gone.
func lendAgain(pid int) {
	fg, err := unix.IoctlGetInt(0, unix.TIOCGPGRP)
	if err != nil || fg == pid {
		return
	}
	if fg == unix.Getpgrp() || errors.Is(syscall.Kill(-fg, 0), syscall.ESRCH) {
		_ = setForeground(0, pid)
	}
}

// terminalVars and terminalVarPrefixes name the environment variables that tell of the
// terminal a program runs in, or of a multiplexer in it, by which programs choose what to
// send it: terminalVar.
var (
	terminalVars = []string{"TERM", "COLORTERM", "COLORFGBG", "TERMINFO", "TERMINFO_DIRS", "TERMCAP", "WINDOWID", "LINES", "COLUMNS",
		"VTE_VERSION", "TILIX_ID", "TERMINATOR_UUID", "TMUX", "TMUX_PANE", "STY", "WINDOW"}
	terminalVarPrefixes = []string{"TERM_", "KITTY_", "GHOSTTY_", "WEZTERM_", "ALACRITTY_", "KONSOLE_", "GNOME_TERMINAL_", "XTERM_", "ITERM_", "ZELLIJ"}
)

// terminalVar reports whether kv sets a variable that tells of a terminal.
func terminalVar(kv string) bool {
	name, _, _ := strings.Cut(kv, "=")
	return slices.Contains(terminalVars, name) ||
		slices.ContainsFunc(terminalVarPrefixes, func(p string) bool { return strings.HasPrefix(name, p) })
}

// withoutTerminalVars is env without the variables of a terminal.
func withoutTerminalVars(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), terminalVar)
}

// emulatorEnviron is env, Twin's, for a terminal emulator: without the variables of a
// terminal, which are the emulator's to set, but for the two some systems set for every
// program, which it passes on.
func emulatorEnviron(env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(kv string) bool {
		return terminalVar(kv) && !strings.HasPrefix(kv, "TERMINFO_DIRS=") && !strings.HasPrefix(kv, "TERMCAP=")
	})
}

// terminalEnviron is env, a program's, with the variables of a terminal taken from here, the
// environment the terminal gave.
func terminalEnviron(env, here []string) []string {
	env = withoutTerminalVars(env)
	for _, kv := range here {
		if terminalVar(kv) {
			env = append(env, kv)
		}
	}
	return env
}
