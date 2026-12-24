package twin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"sync"
	"syscall"
	"time"
	"unsafe"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// Terminal plugins ([[plugin]] with terminal = true): the plugin runs in Twin's terminal,
// Twin stepped aside meanwhile as for F4 and the user menu, so it can ask the user (a
// picker, a prompt). The rules, beyond plugin.go's, which all hold (the checks before it
// starts, the program run through the descriptor checked, the folder, the environment):
//
//   - Its standard input, output and error are the terminal. The request is on fd 3
//     (TWIN_REQUEST_FD=3), a sealed memfd (else an unnamed temporary file) it may read and
//     seek, and the reply goes to fd 4 (TWIN_REPLY_FD=4), a pipe Twin reads as it is
//     written, at most pluginOutputLimit: past it the group is killed. The program runs as
//     /proc/self/fd/5, the descriptor checked.
//   - It is not a job: it runs while the user uses it, so no timeout (checkPlugins refuses
//     one) and no CPU limit; no core file.
//   - It runs in its own process group, made the terminal's foreground group when Twin's
//     own is (so Ctrl+C and Ctrl+Z reach the plugin, not Twin). When the leader exits, the
//     group is killed while the leader is still a zombie (waitid WNOWAIT, as plugin.go
//     does), and the terminal is given back to Twin's group, with SIGTTOU blocked on that
//     thread for the call (Twin is in the background by then). A stopped plugin (Ctrl+Z)
//     is continued, since nothing else would; one stopped pluginStopsMax times is killed.
//     A program it started outside its group that keeps fd 4 open is waited for
//     pluginWaitDelay; then the run is reported as an error, and its reply is not applied
//     (it may be half written).
//   - Afterwards both panes are read again (it may have changed any file), and the reply
//     applies as a job plugin's does (plugin_reply.go).
//
// In a session (runHosted) it runs in the user's terminal emulator, through the trampoline
// every program there goes through (terminal_host.go, terminal_child.go), with the same
// contract and checks:
//
//   - What it gets is made here and sent as descriptors: the request on fd 3, the write end
//     of the reply's pipe on fd 4, the program checked as fd 5, run as /proc/self/fd/5 there
//     too, so no path of the program is looked up a second time.
//   - Twin reads the reply itself, under the same limit; past it the trampoline, whose child
//     the plugin is, is told to kill the group (hostedHooks.kill). Group, foreground, stops,
//     core file and the kill at the end are the trampoline's, by the rules above.
//   - The terminal takes seconds to open, with Twin in use meanwhile. Once it has, all the
//     request says is checked again (pluginRun.recheck); a change refuses the run.
//   - The plugin ends with what asked for it: its terminal or Twin's window closed, it is
//     hung up on, and killed a moment later. The reply applies only if the plugin ended with
//     success, its terminal still open: what it said when that closed was not the user's.
//   - Known limits. A process of the same user that takes the token and connects before the
//     trampoline is given the request and the pipe, and its reply applies, under
//     plugin_reply.go's guards (terminal_host.go says who can). What left the group (setsid)
//     may write to the reply until the pipe is closed, after the plugin ended too. An entry
//     rewritten in place while the terminal opens passes recheck, which compares identities,
//     so the request has its old size and time.

// pluginStopsMax is how many times a terminal plugin may be stopped before it is killed.
const pluginStopsMax = 10

// cldStopped is CLD_STOPPED, the siginfo code of a child that stopped.
const cldStopped = 5

// The terminal plugin's descriptors (see the top of the file).
const (
	pluginRequestFD = 3
	pluginReplyFD   = 4
	pluginProgFD    = 5
)

// Seams for tests: how the plugin takes over the terminal (the default is tea.Exec), and
// how the terminal's unread input is thrown away afterwards (flushInput).
var (
	execPlugin  = func(c tea.ExecCommand, fn tea.ExecCallback) tea.Cmd { return tea.Exec(c, fn) }
	pluginFlush = flushInput
)

// pluginInTerminal is execPlugin, except in a process where a Session (session.go) ran,
// which runs the plugin in a terminal emulator (runHosted) or refuses it.
func pluginInTerminal(c tea.ExecCommand, fn tea.ExecCallback) tea.Cmd {
	if h, ok := inSession(); ok {
		return h.exec(c, fn)
	}
	return execPlugin(c, fn)
}

// pluginTerminalCmd runs the terminal plugin of run: see the top of the file.
func pluginTerminalCmd(run pluginRun) tea.Cmd {
	return func() tea.Msg {
		prep, err := preparePlugin(context.Background(), &run)
		if err != nil {
			return pluginDoneMsg{what: run.what, err: err, targets: run.targets}
		}
		x := &pluginExec{run: run, prep: prep}
		return pluginInTerminal(x, x.done)()
	}
}

// pluginExec is a terminal plugin as a tea.ExecCommand. Run runs it; done reads what it
// left, once Run is over.
type pluginExec struct {
	run      pluginRun
	prep     pluginPrepared
	in       io.Reader
	out, err io.Writer

	// Set by Run.
	ran   bool   // It started
	reply []byte // What it wrote to fd 4
	over  bool   // More than pluginOutputLimit
	held  bool   // Something outside its group kept fd 4 open
	stops int    // How many times it was stopped (in a session: more than pluginStopsMax, or 0)
	// closed: its terminal was closed while it ran (in a session).
	closed bool
}

func (x *pluginExec) SetStdin(r io.Reader)  { x.in = r }
func (x *pluginExec) SetStdout(w io.Writer) { x.out = w }
func (x *pluginExec) SetStderr(w io.Writer) { x.err = w }

// Run runs the plugin, then throws away what was typed and not read (see flushingExec).
func (x *pluginExec) Run() error {
	defer pluginFlush(x.in)
	return x.runProgram()
}

func (x *pluginExec) runProgram() error {
	req, err := requestFile(x.prep.body)
	if err != nil {
		return fmt.Errorf("writing the request: %w", err)
	}
	defer req.Close()
	replyR, replyW, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("the reply's pipe: %w", err)
	}
	defer replyR.Close()

	cmd := x.command(req, replyW)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = x.in, x.out, x.err
	cmd.WaitDelay = pluginWaitDelay
	attr := &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.SysProcAttr = attr
	// Twin's group takes the terminal back however the run ends, a failed exec included:
	// the child gave the terminal to its group before exec, which then failed.
	giveBack, _ := lendTerminal(attr, x.in)
	defer func() { _ = giveBack() }()

	// The group is killed by its id, the leader's pid: only while the leader is not reaped
	// (see runPluginProgram).
	var groupMu sync.Mutex
	reaped := false
	killGroup := func() {
		groupMu.Lock()
		defer groupMu.Unlock()
		if !reaped {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
	}
	reap := func() {
		groupMu.Lock()
		reaped = true // cmd.Wait reaps it now
		groupMu.Unlock()
	}
	reply := &cappedBuffer{limit: pluginOutputLimit + 1}
	overflow := make(chan struct{}) // Closed once it wrote too much
	reply.full = func() { close(overflow) }

	if err := cmd.Start(); err != nil {
		replyW.Close()
		return fmt.Errorf("%s: %w", x.run.argv[0], err)
	}
	x.ran = true
	replyW.Close() // Only the plugin's end is left: EOF once it and its own close it
	req.Close()
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(reply, replyR)
	}()
	if err := pluginLimit(cmd.Process.Pid, procLimit{unix.RLIMIT_CORE, 0}); err != nil {
		killGroup()
		reap()
		_ = cmd.Wait()
		x.endReply(replyR, drained, reply)
		return fmt.Errorf("limiting it: %w", err)
	}
	x.stops = waitExitStopped(cmd.Process.Pid, overflow, killGroup)
	killGroup()           // What it left in its group goes with it
	termErr := giveBack() // Before Bubble Tea sets the terminal up again
	reap()
	err = cmd.Wait()
	x.endReply(replyR, drained, reply)
	if err == nil && termErr != nil {
		return fmt.Errorf("giving the terminal back to Twin: %w", termErr)
	}
	return err
}

// command is the plugin's program with its descriptors, folder and environment.
func (x *pluginExec) command(req, reply *os.File) *exec.Cmd {
	cmd := exec.Command(fmt.Sprintf("/proc/self/fd/%d", pluginProgFD))
	cmd.Args = slices.Clone(x.run.argv) // Its argv[0] as configured; what runs is fd 5
	cmd.ExtraFiles = []*os.File{req, reply, x.prep.prog}
	// The child changes to the folder after the fork, while it still has the descriptor.
	cmd.Dir = fmt.Sprintf("/proc/self/fd/%d", x.prep.dir.Fd())
	cmd.Env = append(pluginEnv(x.run.dir), fmt.Sprintf("TWIN_REQUEST_FD=%d", pluginRequestFD), fmt.Sprintf("TWIN_REPLY_FD=%d", pluginReplyFD))
	return cmd
}

// runHosted is Run for a session: the plugin runs in a terminal emulator of t. See the top
// of the file.
func (x *pluginExec) runHosted(t *terminalHost) error {
	req, err := requestFile(x.prep.body)
	if err != nil {
		return &notStartedError{fmt.Errorf("writing the request: %w", err)}
	}
	defer req.Close()
	replyR, replyW, err := os.Pipe()
	if err != nil {
		return &notStartedError{fmt.Errorf("the reply's pipe: %w", err)}
	}
	defer replyR.Close()

	reply := &cappedBuffer{limit: pluginOutputLimit + 1}
	overflow := make(chan struct{}) // Closed once it wrote too much
	reply.full = func() { close(overflow) }
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		_, _ = io.Copy(reply, replyR)
	}()
	err = t.run(x.command(req, replyW), hostedHooks{
		plugin:  true,
		kill:    overflow,
		recheck: func() error { return x.run.recheck(x.prep) },
		sent: func() { // The folder held open would keep its drive from being unmounted
			replyW.Close()
			req.Close()
			x.prep.Close()
		},
	})
	replyW.Close() // Not sent, perhaps
	x.endReply(replyR, drained, reply)

	var refused *notStartedError
	var failed *hostedStartError
	var exit *hostedExitError
	switch {
	case errors.As(err, &refused):
	case errors.As(err, &failed):
		err = fmt.Errorf("%s: %w", x.run.argv[0], err)
	default: // It ran, or may have: nobody could say
		x.ran = true
	}
	if errors.As(err, &exit) {
		x.closed = exit.closed
		if exit.stopped {
			x.stops = pluginStopsMax + 1
		}
	}
	return err
}

// endReply waits for the reply's reader to see the end of fd 4, at most pluginWaitDelay
// (a program outside the group may hold it open), and keeps what it read.
func (x *pluginExec) endReply(r *os.File, drained chan struct{}, reply *cappedBuffer) {
	select {
	case <-drained:
	case <-time.After(pluginWaitDelay):
		x.held = true
		r.Close() // The reader returns: os.Pipe's files are on the poller
		<-drained
	}
	x.reply, x.over = reply.Bytes(), reply.Over()
}

// done is the message the run of x ends in; err is Run's (or Bubble Tea's, taking the
// terminal back).
func (x *pluginExec) done(err error) tea.Msg {
	x.prep.Close()
	run := x.run
	msg := pluginDoneMsg{what: run.what, targets: run.targets, ran: x.ran}
	fail := func(err error) tea.Msg {
		msg.err = fmt.Errorf("%s: %w", run.what, err)
		return msg
	}
	switch {
	case x.over:
		return fail(fmt.Errorf("wrote more than %s to its reply (fd %d); stopped", formatBytes(pluginOutputLimit), pluginReplyFD))
	case x.stops > pluginStopsMax:
		return fail(fmt.Errorf("it was stopped more than %d times; Twin stopped it for good", pluginStopsMax))
	case x.closed:
		return fail(errors.New("its terminal was closed while it ran; nothing of its reply was applied"))
	case isExitStatus(err):
		return fail(fmt.Errorf("%s: %w", run.argv[0], err))
	case err != nil:
		return fail(err)
	case x.held:
		return fail(fmt.Errorf("it ended, but a program it started outside its process group kept its reply (fd %d) open; Twin stopped waiting for it", pluginReplyFD))
	}
	reply, err := parseReply(x.reply)
	if err != nil {
		return fail(err)
	}
	return replied(msg, reply, run.req.Other != nil)
}

// waitExitStopped waits for the process pid, a child, to exit, without reaping it, as
// waitExit does; each time it stops it is continued, and past pluginStopsMax stops, or once
// overflow is closed, kill is called. It returns how many times it stopped.
func waitExitStopped(pid int, overflow chan struct{}, kill func()) int {
	exited := make(chan struct{})
	go func() { // Kills it when it writes too much: the wait below goes on to its exit
		select {
		case <-overflow:
			kill()
		case <-exited:
		}
	}()
	defer close(exited)
	return waitExitStops(pid, func(stops int) {
		if stops > pluginStopsMax {
			kill()
		}
	})
}

// waitExitStops waits for the process pid, a child that leads its process group, to exit,
// without reaping it; each time it stops, stopped is told how many times it has, and its
// group is continued, since nothing else would. It returns how many times it stopped.
func waitExitStops(pid int, stopped func(stops int)) (stops int) {
	for {
		var info unix.Siginfo
		err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WSTOPPED|unix.WNOWAIT, nil)
		switch {
		case errors.Is(err, unix.EINTR):
			continue
		case err != nil || info.Code != cldStopped:
			return stops
		}
		// Stopped: take the stop (a stop is not reaped), then continue it.
		_ = ignoringEINTR(func() error { return unix.Waitid(unix.P_PID, pid, &info, unix.WSTOPPED|unix.WNOHANG, nil) })
		stops++
		stopped(stops)
		_ = syscall.Kill(-pid, syscall.SIGCONT)
	}
}

// lendTerminal makes attr start its child in a process group of its own that is the
// foreground group of the terminal r, if r is Twin's terminal and Twin is in the
// foreground (foregroundTTY; lent says so). giveBack makes Twin's group the foreground
// again, once; it does nothing when the terminal was not lent.
func lendTerminal(attr *syscall.SysProcAttr, r io.Reader) (giveBack func() error, lent bool) {
	tty, foreground := foregroundTTY(r)
	if !foreground {
		return func() error { return nil }, false
	}
	// The child makes its group the foreground before the descriptors are moved into place:
	// Ctty is the terminal's descriptor as Twin has it, not the child's fd 0.
	attr.Setpgid, attr.Foreground, attr.Ctty = true, true, tty
	back := false
	return func() error {
		if back {
			return nil
		}
		back = true
		return takeTerminal(tty)
	}, true
}

// foregroundTTY is the terminal r is, when it is Twin's controlling terminal and Twin's
// process group is its foreground group: then the plugin's group is made the foreground.
func foregroundTTY(r io.Reader) (fd int, ok bool) {
	f, isFile := r.(*os.File)
	if !isFile || f == nil {
		return 0, false
	}
	fd = int(f.Fd())
	pgrp, err := unix.IoctlGetInt(fd, unix.TIOCGPGRP)
	return fd, err == nil && pgrp == unix.Getpgrp()
}

// takeTerminal makes Twin's process group the foreground group of the terminal fd.
func takeTerminal(fd int) error { return setForeground(fd, unix.Getpgrp()) }

// setForeground makes pgrp the foreground group of the terminal fd. Twin is
// in the background then, and tcsetpgrp from the background raises SIGTTOU, which would
// stop Twin: it is blocked on this thread for the call (the kernel lets a caller that
// blocks it through), never ignored process-wide.
func setForeground(fd, pgrp int) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	var set, old unix.Sigset_t
	bits := int(unsafe.Sizeof(set.Val[0]) * 8)
	n := int(syscall.SIGTTOU) - 1
	set.Val[n/bits] |= 1 << (n % bits)
	if err := unix.PthreadSigmask(unix.SIG_BLOCK, &set, &old); err != nil {
		return err
	}
	defer func() { _ = unix.PthreadSigmask(unix.SIG_SETMASK, &old, nil) }()
	return ignoringEINTR(func() error { return unix.IoctlSetPointerInt(fd, unix.TIOCSPGRP, pgrp) })
}

// requestFile is a file holding body, at its start, that the plugin can read but not
// change: a sealed memfd, else an unnamed temporary file.
func requestFile(body []byte) (*os.File, error) {
	var f *os.File
	fd, err := unix.MemfdCreate("twin-plugin-request", unix.MFD_CLOEXEC|unix.MFD_ALLOW_SEALING)
	memfd := err == nil
	if memfd {
		f = os.NewFile(uintptr(fd), "request")
	} else if f, err = unnamedFile(); err != nil {
		return nil, err
	}
	if _, err := f.Write(body); err != nil {
		f.Close()
		return nil, err
	}
	if memfd { // Best effort: the plugin reads the request either way
		_, _ = unix.FcntlInt(f.Fd(), unix.F_ADD_SEALS, unix.F_SEAL_SHRINK|unix.F_SEAL_GROW|unix.F_SEAL_WRITE|unix.F_SEAL_SEAL)
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}
