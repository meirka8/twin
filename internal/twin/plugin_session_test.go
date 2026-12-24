package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// Terminal plugins in a session: through the fake emulator and the real trampoline
// (terminal_host_test.go), the plugin the test binary (fakeTerminalPlugin).

// pluginSession is hostedSession with the fake plugin on Alt+G, in mode, replying text. The
// right pane is on other.
func pluginSession(t *testing.T, l *hostedLab, emulator, dir, other, mode, text string, change func(m *model)) *Session {
	t.Helper()
	t.Setenv(fakePluginEnv, mode)
	t.Setenv(fakePluginText, text)
	t.Setenv(fakePluginLab, l.dir)
	return hostedSession(t, l, emulator, dir, func(m *model) {
		m.rightPane = newPane(1, localFS{}, other)
		c := fakeConfig(t, pluginEntry{Terminal: true}, "--arg")
		c.GUI.Terminal = l.terminal(emulator)
		*m = withPlugins(t, *m, c)
		if change != nil {
			change(m)
		}
	})
}

// waitLog waits until the log of s has text.
func waitLog(t *testing.T, s *Session, text string) {
	t.Helper()
	log := ""
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		inspect(t, s, func(m *model) { log = sessionLog(m) })
		if strings.Contains(log, text) {
			return
		}
	}
	t.Fatalf("the log has %q, want %q", log, text)
}

// fdTargets is what the open descriptors lead to, sorted, but for pidfds: Twin holds one of
// the fake emulator until that is reaped, and it takes a second to exit under -race.
func fdTargets(t *testing.T) []string {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("no /proc/self/fd")
	}
	var targets []string
	for _, fd := range fds {
		if to, err := os.Readlink("/proc/self/fd/" + fd.Name()); err == nil && to != "anon_inode:[pidfd]" {
			targets = append(targets, to)
		}
	}
	slices.Sort(targets)
	return targets
}

// fdsBack fails if more descriptors are open than before.
func fdsBack(t *testing.T, before []string) {
	t.Helper()
	if after := fdTargets(t); len(after) > len(before) {
		t.Errorf("open: %q\nbefore: %q", after, before)
	}
}

func readSeen(t *testing.T, log string) fakePluginSeen {
	t.Helper()
	var seen fakePluginSeen
	if err := json.Unmarshal([]byte(readFile(t, log)), &seen); err != nil {
		t.Fatal(err)
	}
	return seen
}

// swapFile is what the emulator of mode "swap" renames before it opens.
func (l *hostedLab) swapFile(moves ...[2]string) {
	l.t.Helper()
	b, _ := json.Marshal(moves)
	mustWrite(l.t, filepath.Join(l.dir, "swap"), string(b))
}

// The plugin gets in a session what it gets from twin-fm on the same panes, byte for byte,
// and its reply applies to the panes read again after it.
func TestSessionPlugin(t *testing.T) {
	src, dst := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a.txt", "z.txt")
	writeFiles(t, dst, "x", "b.txt")
	log := filepath.Join(t.TempDir(), "seen.json")
	t.Setenv(fakePluginLog, log)
	t.Setenv(fakePluginEnv, "terminal")

	stubTerminal(t, io.Discard)
	fm := withPlugins(t, newTestModel(t, src, dst), fakeConfig(t, pluginEntry{Terminal: true}, "--arg"))
	send(t, cursorTo(t, fm, "z.txt"), alt('g'))
	want := readSeen(t, log)
	if err := os.Remove(log); err != nil {
		t.Fatal(err)
	}

	l := newHostedLab(t)
	t.Setenv(fakePluginMake, "made.txt")
	s := pluginSession(t, l, "pty", src, dst, "terminal", `{"version":1,"error":"picked","focus":{"name":"made.txt"},`+
		`"select":[{"names":["made.txt","a.txt"]},{"pane":"other","names":["b.txt"]}]}`, nil)
	before := fdTargets(t)
	sendOK(t, s, alt('g'))
	l.next("terminal")
	waitIdle(t, s)
	got := readSeen(t, log)
	if got.Request != want.Request || got.Request == "" {
		t.Errorf("request\n%s\nwant twin-fm's\n%s", got.Request, want.Request)
	}
	if !got.Foreground || !got.Sealed || got.Cwd != src || got.PWD != src || got.RequestFD != "3" || got.ReplyFD != "4" ||
		got.API != "1" || !slices.Equal(got.Args, want.Args) || got.Path != want.Path {
		t.Errorf("seen %+v, want as %+v", got, want)
	}
	inspect(t, s, func(m *model) {
		if f, _ := m.leftPane.cursorFile(); f.Name != "made.txt" || !slices.Equal(shownSelected(m.leftPane), []string{"a.txt", "made.txt"}) ||
			!slices.Equal(shownSelected(m.rightPane), []string{"b.txt"}) {
			t.Errorf("cursor on %q, selected %q and %q", f.Name, shownSelected(m.leftPane), shownSelected(m.rightPane))
		}
		if sessionLog(m) != "Plugin Fake: picked\n" || len(m.jobs.list()) != 0 {
			t.Errorf("log %q, jobs %v", sessionLog(m), m.jobs.list())
		}
	})
	fdsBack(t, before)
	if screen := readFile(t, filepath.Join(l.dir, "screen")); !strings.Contains(screen, "on the terminal") {
		t.Errorf("the terminal shows %q", screen)
	}
	l.noSockets()
}

// Another file put at the program's path while the terminal opens is never run: the one
// checked is.
func TestSessionPluginRunsTheFileChecked(t *testing.T) {
	l := newHostedLab(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "z.txt")
	data, err := os.ReadFile(fakePluginProgram(t))
	if err != nil {
		t.Fatal(err)
	}
	prog, evil := filepath.Join(l.dir, "prog"), filepath.Join(l.dir, "evil")
	if err := os.WriteFile(prog, data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(evil, []byte("#!/bin/sh\necho '{\"version\":1,\"error\":\"swapped\"}' >&4\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	l.swapFile([2]string{prog, prog + ".old"}, [2]string{evil, prog})
	s := pluginSession(t, l, "swap", dir, dir, "terminal", `{"version":1,"error":"the checked one"}`, func(m *model) {
		c := m.cfg
		c.Plugins = []pluginEntry{{Name: "fake", Title: "Fake", Program: []string{prog}, Terminal: true}}
		*m = withPlugins(t, *m, c)
	})
	sendOK(t, s, alt('g'))
	l.next("terminal")
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		if sessionLog(m) != "Plugin Fake: the checked one\n" {
			t.Errorf("the log has %q", sessionLog(m))
		}
	})
}

// What the request names changed while the terminal opened: nothing runs, and no pane is
// read again.
func TestSessionPluginRechecks(t *testing.T) {
	for name, tt := range map[string]struct {
		moves [][2]string // Below the test's folder
		log   string
	}{
		"entry":           {[][2]string{{"victim/f", "pane/z.txt"}}, "Plugin Fake: z.txt changed since it was listed"},
		"entry of other":  {[][2]string{{"victim/f", "top/other/o.txt"}}, "Plugin Fake: o.txt changed since it was listed"},
		"entry gone":      {[][2]string{{"pane/z.txt", "gone"}}, "Plugin Fake: z.txt changed since it was listed"},
		"folder":          {[][2]string{{"empty", "empty.old"}, {"victim", "empty"}}, "Plugin Fake: the folder "},
		"other's folder":  {[][2]string{{"empty", "empty.old"}, {"victim", "empty"}}, "Plugin Fake: the other pane's folder "},
		"above the other": {[][2]string{{"top", "top.old"}}, "Plugin Fake: "},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHostedLab(t)
			base := realDir(t, t.TempDir())
			mkdirs(t, base, "pane", "top/other", "victim", "empty")
			at := func(p string) string { return filepath.Join(base, p) }
			writeFiles(t, at("pane"), "x", "z.txt")
			writeFiles(t, at("top/other"), "x", "o.txt")
			writeFiles(t, at("victim"), "x", "f")
			var moves [][2]string
			for _, m := range tt.moves {
				moves = append(moves, [2]string{at(m[0]), at(m[1])})
			}
			l.swapFile(moves...)
			dir, other := at("pane"), at("top/other")
			switch name {
			case "folder":
				dir = at("empty")
			case "other's folder":
				other = at("empty")
			}
			log := filepath.Join(l.dir, "seen.json")
			t.Setenv(fakePluginLog, log)
			s := pluginSession(t, l, "swap", dir, other, "terminal", "", nil)
			seq := 0
			inspect(t, s, func(m *model) {
				m.rightPane.cursor = len(m.rightPane.files) - 1
				seq = m.leftPane.loadSeq
			})
			sendOK(t, s, alt('g'))
			l.next("terminal")
			waitIdle(t, s)
			if _, err := os.Lstat(log); err == nil {
				t.Error("the plugin ran")
			}
			inspect(t, s, func(m *model) {
				if got := sessionLog(m); !strings.HasPrefix(got, tt.log) || !strings.Contains(got, "nothing was run") || strings.Count(got, "\n") != 1 {
					t.Errorf("the log has %q, want %q", got, tt.log)
				}
				if m.leftPane.loadSeq != seq {
					t.Error("a pane was read again")
				}
			})
		})
	}
}

// The program itself is looked at again, and a folder that is the same but elsewhere now is
// not where the request says.
func TestPluginRecheck(t *testing.T) {
	base := realDir(t, t.TempDir())
	mkdirs(t, base, "a/dir", "b")
	link := filepath.Join(base, "link")
	if err := os.Symlink("a", link); err != nil {
		t.Fatal(err)
	}
	prog := filepath.Join(base, "prog")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(link, "dir")
	run := pluginRun{what: "Plugin P", argv: []string{prog}, dir: dir, dirID: localID(dir, true), realActive: true}
	prep, err := preparePlugin(context.Background(), &run)
	if err != nil {
		t.Fatal(err)
	}
	defer prep.Close()
	if err := run.recheck(prep); err != nil {
		t.Errorf("nothing changed: %v", err)
	}
	if err := os.Chmod(prog, 0o720); err != nil {
		t.Fatal(err)
	}
	if err := run.recheck(prep); err == nil || !strings.Contains(err.Error(), "group or others") {
		t.Errorf("writable by others now: %v", err)
	}
	if err := os.Chmod(prog, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, move := range [][2]string{{"a/dir", "b/dir"}, {"link", "link.old"}} {
		if err := os.Rename(filepath.Join(base, move[0]), filepath.Join(base, move[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("b", link); err != nil {
		t.Fatal(err)
	}
	if err := run.recheck(prep); err == nil || !strings.Contains(err.Error(), "changed since it was listed") {
		t.Errorf("the same folder at another place: %v", err)
	}
}

// hostedPlugin runs the fake plugin in mode on h and gives the message it ends in.
func (l *hostedLab) hostedPlugin(h *terminalHost, mode, text string) <-chan pluginDoneMsg {
	l.t.Helper()
	run := fakeRun(l.t, mode, text)
	l.t.Setenv(fakePluginLab, l.dir)
	return l.hostedRun(h, run)
}

func (l *hostedLab) hostedRun(h *terminalHost, run pluginRun) <-chan pluginDoneMsg {
	l.t.Helper()
	prep, err := preparePlugin(context.Background(), &run)
	if err != nil {
		l.t.Fatal(err)
	}
	done := make(chan pluginDoneMsg, 1)
	go func() {
		x := &pluginExec{run: run, prep: prep}
		done <- x.done(x.runHosted(h)).(pluginDoneMsg)
	}()
	return done
}

func waitDone(t *testing.T, ch <-chan pluginDoneMsg) pluginDoneMsg {
	t.Helper()
	select {
	case done := <-ch:
		return done
	case <-time.After(30 * time.Second):
		t.Fatal("the plugin's run did not end in 30 s")
		return pluginDoneMsg{}
	}
}

// How a plugin fails in a session is what it is in twin-fm (TestTerminalPluginFailures).
func TestSessionPluginFailures(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	run := func(mode, text string) pluginDoneMsg {
		t.Helper()
		done := waitDone(t, l.hostedPlugin(h, mode, text))
		l.next("terminal")
		return done
	}
	fails := func(what string, done pluginDoneMsg, want string) {
		t.Helper()
		if done.err == nil || !strings.Contains(done.err.Error(), want) || done.notice != "" || done.moves[0].any() || !done.ran {
			t.Errorf("%s: %+v, want %q", what, done, want)
		}
	}
	fails("flood", run("termflood", ""), "wrote more than 1.0M to its reply (fd 4); stopped")
	t.Setenv(fakePluginStops, "2")
	if done := run("termstop", `{"version":1,"notice":"back"}`); done.err != nil || done.notice != "back" || !done.ran {
		t.Errorf("stopped twice: %+v", done)
	}
	t.Setenv(fakePluginStops, strconv.Itoa(pluginStopsMax+5))
	fails("stopped for ever", run("termstop", `{"version":1,"notice":"back"}`), "stopped more than 10 times")
	fails("held", run("termhold", `{"version":1,"notice":"held","reload":"active"}`), "kept its reply (fd 4) open")
	fails("version", run("terminal", `{"version":2}`), "this Twin speaks 1")

	bad := filepath.Join(l.dir, "bad")
	if err := os.WriteFile(bad, []byte("#!/nonexistent/interpreter\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := fakeRun(t, "terminal", "")
	r.argv = []string{bad}
	done := waitDone(t, l.hostedRun(h, r))
	l.next("terminal")
	if want := "Plugin Fake: " + bad + ": fork/exec /proc/self/fd/5: no such file or directory"; done.err == nil || done.err.Error() != want || done.ran {
		t.Errorf("no interpreter: %+v, want %q", done, want)
	}
	// Not a word of a program when no terminal opened, and nothing left open.
	h, _ = l.host("fail")
	h.failGrace = 10 * time.Millisecond
	before := fdTargets(t)
	if done := waitDone(t, l.hostedPlugin(h, "terminal", "")); done.err == nil || !strings.Contains(done.err.Error(), "did not open") || done.ran {
		t.Errorf("no terminal: %+v", done)
	}
	fdsBack(t, before)
	l.noSockets()
}

// parentOf is the parent of the process pid.
func parentOf(t *testing.T, pid int) int {
	t.Helper()
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		t.Fatal(err)
	}
	parent, err := strconv.Atoi(strings.Fields(string(status[bytes.LastIndexByte(status, ')')+2:]))[1])
	if err != nil || parent <= 1 {
		t.Fatalf("the parent of %d: %d, %v", pid, parent, err)
	}
	return parent
}

func killPID(t *testing.T, pid int) {
	t.Helper()
	if pid <= 1 {
		t.Fatalf("pid %d", pid)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
}

// watchEnd returns a function that fails unless the process pid, which runs now, has ended.
func watchEnd(t *testing.T, pid int) (ended func()) {
	t.Helper()
	fd, err := unix.PidfdOpen(pid, 0)
	if err != nil {
		t.Fatalf("process %d: %v", pid, err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return func() {
		t.Helper()
		fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
		if err := ignoringEINTR(func() error { _, err := unix.Poll(fds, 20_000); return err }); err != nil || fds[0].Revents == 0 {
			t.Errorf("process %d is still there (%v)", pid, err)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// staying waits for a "termstay" and watches it and the program it left in its group.
func (l *hostedLab) staying() (seen hostedSeen, ended func()) {
	l.t.Helper()
	seen = l.next("program")
	child, err := strconv.Atoi(seen.args()[0])
	if err != nil {
		l.t.Fatal(err)
	}
	leader, left := watchEnd(l.t, seen.PID), watchEnd(l.t, child)
	return seen, func() { l.t.Helper(); leader(); left() }
}

// The terminal closed while the plugin runs: it is told, then killed with its group, and its
// reply is never applied, even a whole one from a plugin that ended well.
func TestSessionPluginTerminalClosed(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	closed := func(done pluginDoneMsg) {
		t.Helper()
		if done.err == nil || !strings.Contains(done.err.Error(), "its terminal was closed while it ran") || done.notice != "" || done.moves[0].any() || !done.ran {
			t.Errorf("%+v", done)
		}
	}
	run := l.hostedPlugin(h, "termwait", `{"version":1,"notice":"whole","reload":"active"}`)
	killPID(t, parentOf(t, l.next("program").PPID))
	closed(waitDone(t, run))

	run = l.hostedPlugin(h, "termstay", "")
	seen, ended := l.staying()
	killPID(t, parentOf(t, seen.PPID))
	closed(waitDone(t, run))
	ended()
	l.noSockets()
}

// The trampoline killed: the plugin goes with it, and the run ends.
func TestSessionPluginTrampolineKilled(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	run := l.hostedPlugin(h, "termwait", `{"version":1,"notice":"whole"}`)
	seen := l.next("program")
	ended := watchEnd(t, seen.PID)
	killPID(t, seen.PPID)
	if done := waitDone(t, run); !errors.Is(done.err, errTerminalGone) || done.notice != "" || !done.ran {
		t.Errorf("%+v", done)
	}
	ended()
	l.next("terminal")

	// One that heeds no hang-up is killed all the same. What it left in its group, which
	// heeds none either, is not (terminal_child.go).
	run = l.hostedPlugin(h, "termstay", "")
	seen = l.next("program")
	child, err := strconv.Atoi(seen.args()[0])
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(child, syscall.SIGKILL) }()
	ended = watchEnd(t, seen.PID)
	killPID(t, seen.PPID)
	if done := waitDone(t, run); !errors.Is(done.err, errTerminalGone) || done.notice != "" {
		t.Errorf("%+v", done)
	}
	ended()
	l.next("terminal")
	l.noSockets()
}

// What a plugin that ended well left in its group is killed, and its reply counts.
func TestSessionPluginLeavesNothingBehind(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	run := l.hostedPlugin(h, "termleave", `{"version":1,"notice":"whole"}`)
	_, ended := l.staying()
	l.typeKeys("\n")
	if done := waitDone(t, run); done.err != nil || done.notice != "whole" {
		t.Errorf("%+v", done)
	}
	ended()
	l.next("terminal")
}

// waitStopped waits until every thread of the process pid is stopped.
func waitStopped(t *testing.T, pid int) {
	t.Helper()
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		stats, _ := filepath.Glob(fmt.Sprintf("/proc/%d/task/*/stat", pid))
		running := slices.ContainsFunc(stats, func(path string) bool {
			stat, err := os.ReadFile(path)
			return err == nil && !strings.HasPrefix(string(stat[bytes.LastIndexByte(stat, ')')+1:]), " T")
		})
		if len(stats) > 0 && !running {
			return
		}
	}
	t.Fatalf("process %d did not stop", pid)
}

// A trampoline that does not answer when told to kill what it runs is not waited for
// without end; it does so once it can.
func TestSessionPluginKillUnanswered(t *testing.T) {
	l := newHostedLab(t)
	h, _ := l.host("pty")
	h.killWait = 50 * time.Millisecond
	kill := make(chan struct{})
	c := command(l.program("hold")...)
	c.Dir = l.dir
	done := make(chan error, 1)
	go func() { done <- h.run(c, hostedHooks{plugin: true, kill: kill}) }()
	seen := l.next("program")
	ended := watchEnd(t, seen.PID)
	if err := syscall.Kill(seen.PPID, syscall.SIGSTOP); err != nil {
		t.Fatal(err)
	}
	waitStopped(t, seen.PPID)
	close(kill)
	err := waitErr(t, done)
	if err := syscall.Kill(seen.PPID, syscall.SIGCONT); err != nil {
		t.Error(err)
	}
	if !errors.Is(err, errTerminalGone) && !errors.Is(err, errTerminalEarly) { // Stopped before it said it started
		t.Errorf("ended with %v", err)
	}
	ended()
	l.next("terminal")
}

// The session closed while the plugin runs: nobody would read its reply, so it ends, with
// its group and its terminal, though it ignores being told to; and Close waits for none of it.
func TestSessionPluginSessionClosed(t *testing.T) {
	l := newHostedLab(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "z.txt")
	s := pluginSession(t, l, "pty", dir, dir, "termstay", "", nil)
	sendOK(t, s, alt('g'))
	seen, ended := l.staying()
	trampoline := watchEnd(t, seen.PPID)
	start := time.Now()
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("Close took %v", took)
	}
	ended()
	trampoline()
	l.next("terminal")
	l.noSockets()
}

// Twin is in use while the plugin runs: its moves apply only where nothing the next key acts
// on changed meanwhile, and no job is disturbed by the panes read again.
func TestSessionPluginGuards(t *testing.T) {
	const moves = `{"version":1,"focus":{"name":"a.txt"},"select":{"names":["a.txt","b.txt"]}}`
	there := realDir(t, t.TempDir())
	writeFiles(t, there, "x", "victim")
	going := `{"version":1,"goto":{"path":` + strconv.Quote(there) + `,"name":"victim"}}`
	const left = "the cursor and selection of the active pane were left as they are: "
	for name, tt := range map[string]struct {
		reply  string
		before []tea.KeyPressMsg // Before the plugin runs
		during []tea.KeyPressMsg
		cursor string
		dir    string // Below the pane's folder
		log    string
	}{
		"cursor moved":       {moves, nil, []tea.KeyPressMsg{press(tea.KeyUp)}, "b.txt", "", left + "the cursor or the selection changed"},
		"selection":          {moves, nil, []tea.KeyPressMsg{press(tea.KeyInsert)}, "z.txt", "", left + "the cursor or the selection changed"},
		"dialog":             {moves, nil, []tea.KeyPressMsg{ctrl('p')}, "z.txt", "", left + "a dialog is open"},
		"goto under dialog":  {going, nil, []tea.KeyPressMsg{ctrl('p')}, "z.txt", "", "the active pane stayed where it is: a dialog is open"},
		"quick search":       {moves, nil, []tea.KeyPressMsg{key('z')}, "z.txt", "", left + "the pane has a quick search"},
		"goto, quick search": {going, nil, []tea.KeyPressMsg{key('z')}, "z.txt", "", "stayed where it is: the pane has a quick search"},
		"tab closed":         {moves, []tea.KeyPressMsg{ctrl('t'), press(tea.KeyEnd)}, []tea.KeyPressMsg{ctrl('w')}, "z.txt", "", "its moves of the active pane were dropped"},
		"tab hidden":         {going, nil, []tea.KeyPressMsg{ctrl('t'), press(tea.KeyEnd)}, "z.txt", "", "its goto of the active pane was dropped"},
		"elsewhere":          {moves, nil, []tea.KeyPressMsg{press(tea.KeyHome), press(tea.KeyDown), press(tea.KeyEnter)}, "", "sub", "its moves of the active pane were dropped"},
		"goto, elsewhere":    {going, nil, []tea.KeyPressMsg{press(tea.KeyHome), press(tea.KeyDown), press(tea.KeyEnter)}, "", "sub", "its goto of the active pane was dropped"},
		"copied":             {moves, []tea.KeyPressMsg{press(tea.KeyInsert)}, []tea.KeyPressMsg{press(tea.KeyF5)}, "z.txt", "", left + "the cursor or the selection changed"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHostedLab(t)
			dir, other := realDir(t, t.TempDir()), realDir(t, t.TempDir())
			mkdirs(t, dir, "sub")
			writeFiles(t, dir, "data", "a.txt", "b.txt", "z.txt")
			s := pluginSession(t, l, "pty", dir, other, "termwait", tt.reply, nil)
			for _, k := range tt.before {
				sendOK(t, s, k)
				waitIdle(t, s)
			}
			// A job that runs all the while.
			started, release := make(chan struct{}), make(chan struct{})
			var cancelled error
			act(t, s, func(m *model) tea.Cmd {
				return m.startJob(jobSpec{kind: jobCount, title: "held", work: func(ctx context.Context, _ progress) (result, error) {
					close(started)
					<-release
					cancelled = ctx.Err()
					return probeMsg{f: func(*model) tea.Cmd { return nil }, done: make(chan struct{})}, nil
				}})
			})
			<-started
			sendOK(t, s, alt('g'))
			l.next("program")
			for _, k := range tt.during {
				sendOK(t, s, k)
			}
			if tt.dir != "" {
				waitModel(t, s, func(m *model) bool { return m.leftPane.path == filepath.Join(dir, tt.dir) })
			}
			if name == "copied" {
				waitModel(t, s, func(m *model) bool {
					_, err := os.Lstat(filepath.Join(other, "z.txt"))
					return err == nil && len(m.leftPane.selected) == 0
				})
			}
			l.typeKeys("\n")
			l.next("terminal")
			waitLog(t, s, tt.log)
			close(release)
			waitIdle(t, s)
			if cancelled != nil {
				t.Errorf("the job was cancelled: %v", cancelled)
			}
			inspect(t, s, func(m *model) {
				f, _ := m.leftPane.cursorFile()
				if tt.cursor != "" && f.Name != tt.cursor || m.leftPane.path != filepath.Join(dir, tt.dir) || slices.Contains(shownSelected(m.leftPane), "a.txt") {
					t.Errorf("pane on %s, cursor on %q, selected %q", m.leftPane.path, f.Name, shownSelected(m.leftPane))
				}
				if !m.pluginMoved.IsZero() {
					t.Error("a plugin moved the panes")
				}
			})
		})
	}
}

// waitModel waits until f holds of s's model.
func waitModel(t *testing.T, s *Session, f func(m *model) bool) {
	t.Helper()
	ok := false
	for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if inspect(t, s, func(m *model) { ok = f(m) }); ok {
			return
		}
	}
	t.Fatal("it did not come about in 20 s")
}

// Right after the reply moved the cursor, a key already on its way does not act on what it
// moved to.
func TestSessionPluginMoveGuard(t *testing.T) {
	l := newHostedLab(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a.txt", "z.txt")
	now := time.Now()
	s := pluginSession(t, l, "pty", dir, dir, "terminal", `{"version":1,"focus":{"name":"a.txt"}}`, func(m *model) {
		m.keyClock = func() time.Time { return now }
	})
	sendOK(t, s, alt('g'))
	l.next("terminal")
	waitIdle(t, s)
	notice := 0
	inspect(t, s, func(m *model) {
		if f, _ := m.leftPane.cursorFile(); f.Name != "a.txt" {
			t.Errorf("cursor on %q", f.Name)
		}
		notice = m.noticeID
	})
	sendOK(t, s, trashKey)
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		if _, err := os.Lstat(filepath.Join(dir, "a.txt")); err != nil || len(m.jobs.list()) != 0 || m.noticeID == notice {
			t.Errorf("%v, jobs %v, a notice %v", err, m.jobs.list(), m.noticeID != notice)
		}
	})
}

// messages runs cmd and what it batches, and returns their messages.
func messages(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		return []tea.Msg{msg}
	}
	var all []tea.Msg
	for _, c := range batch {
		all = append(all, messages(c)...)
	}
	return all
}

// ofType are the messages of type T.
func ofType[T tea.Msg](msgs []tea.Msg) []T {
	var found []T
	for _, m := range msgs {
		if m, ok := m.(T); ok {
			found = append(found, m)
		}
	}
	return found
}

// tickAtOnce makes m's waits end at once.
func tickAtOnce(m *model) {
	m.watchTick = func(_ time.Duration, f func(time.Time) tea.Msg) tea.Cmd {
		return func() tea.Msg { return f(time.Time{}) }
	}
}

// A plugin that ends while a pane is on its way to another folder does not call the pane
// back: its moves wait for the listing, and a pane they do not need is read again after it.
func TestSessionPluginWaitsForThePane(t *testing.T) {
	dir, there := t.TempDir(), t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	m := newTestModel(t, dir, dir)
	tickAtOnce(&m)
	going := `{"version":1,"goto":{"path":` + strconv.Quote(there) + `}}`
	for reply, moves := range map[string]int{`{"version":1}`: 0, `{"version":1,"focus":{"name":"b"}}`: 1, going: 1} {
		for _, window := range []bool{true, false} { // The same in twin-fm
			applied := func(c model) bool {
				f, _ := c.leftPane.cursorFile()
				return c.leftPane.loadSeq != 7 && c.leftPane.pending == 0 && (moves == 0 || f.Name == "b" || c.leftPane.path == there)
			}
			c := m
			c.onScreen.on = window
			msg := replyFor(t, c, reply, true)
			c.leftPane.loadSeq, c.leftPane.pending = 7, 7
			msgs := messages(msg.apply(&c))
			held, reread := ofType[pluginMovesMsg](msgs), ofType[paneRereadMsg](msgs)
			if c.leftPane.loadSeq != 7 || len(held) != moves || len(reread) != 1-moves {
				t.Fatalf("%s: listing %d asked for, %d held, %d to read again", reply, c.leftPane.loadSeq, len(held), len(reread))
			}
			c.leftPane.pending = 0
			if moves == 1 {
				c = send(t, c, held[0])
			} else {
				c = send(t, c, reread[0])
			}
			if !applied(c) {
				t.Errorf("%s: not done once it could be: listing %d, on %s", reply, c.leftPane.loadSeq, c.leftPane.path)
			}
		}
	}
}

// A pane that goes on loading does not hold a reply for long: its moves are dropped, which
// is said, and the panes are still read again.
func TestSessionPluginHeldTooLong(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a", "b")
	m := newTestModel(t, dir, dir)
	tickAtOnce(&m)
	m.onScreen.on = true
	now := goldenNow()
	m.keyClock = func() time.Time { return now }
	msg := replyFor(t, m, `{"version":1,"notice":"n","focus":{"name":"b"}}`, true)
	m.leftPane.loadSeq, m.leftPane.pending = 7, 7
	right := m.rightPane.loadSeq
	held := ofType[pluginMovesMsg](messages(msg.apply(&m)))
	if len(held) != 1 {
		t.Fatalf("%d held", len(held))
	}
	now = now.Add(pluginHoldMax - time.Millisecond)
	if held = ofType[pluginMovesMsg](messages(held[0].apply(&m))); len(held) != 1 {
		t.Fatal("given up too soon")
	}
	now = now.Add(time.Millisecond)
	msgs := messages(held[0].apply(&m))
	relisted := ofType[pluginRelistedMsg](msgs)
	if len(ofType[pluginMovesMsg](msgs)) != 0 || len(ofType[paneRereadMsg](msgs)) != 1 || len(relisted) != 1 || m.rightPane.loadSeq != right+1 {
		t.Fatalf("after the wait: %+v", msgs)
	}
	m.leftPane.pending = 0 // The listing came just after
	m = sendKeepingNotice(t, m, relisted[0])
	if f, _ := m.leftPane.cursorFile(); f.Name == "b" || m.notice != "Plugin Fake: n; nothing was moved: a pane was still loading" ||
		!strings.Contains(logText(m), "nothing was moved: a pane was still loading") {
		t.Errorf("cursor on %q, notice %q, log %q", f.Name, m.notice, logText(m))
	}
}

// hungSource lists once release is closed.
type hungSource struct {
	Source
	release chan struct{}
}

func (s hungSource) List(dir string) ([]file, error) {
	<-s.release
	return s.Source.List(dir)
}

// A pane that does not answer holds up no other pane's listing, and the moves that need it
// no longer than pluginHoldMax; its listing still comes.
func TestPluginRelistHangs(t *testing.T) {
	old := pluginHoldMax
	pluginHoldMax = 50 * time.Millisecond
	defer func() { pluginHoldMax = old }()
	dir, other := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a", "b")
	m := newTestModel(t, dir, other)
	src := hungSource{Source: localFS{}, release: make(chan struct{})}
	m.leftPane.source = src
	msg := replyFor(t, m, `{"version":1,"focus":{"name":"b"}}`, true)
	writeFiles(t, other, "x", "made")
	batch, ok := msg.apply(&m)().(tea.BatchMsg)
	if !ok {
		t.Fatal("no batch")
	}
	came := make(chan tea.Msg, len(batch))
	for _, c := range batch {
		go func() { came <- c() }()
	}
	next := func() tea.Msg {
		t.Helper()
		for {
			select {
			case msg := <-came:
				if msg != nil {
					return msg
				}
			case <-time.After(20 * time.Second):
				t.Fatal("no message in 20 s")
			}
		}
	}
	listing := func(pane int) {
		t.Helper()
		l, ok := next().(directoryLoadedMsg)
		if !ok || l.paneID != pane || !l.listed {
			t.Fatalf("got %+v, want the listing of pane %d", l, pane)
		}
		m = send(t, m, l)
	}
	late := false
	for range 2 { // In either order: a slow machine may take more than the wait for the first
		switch msg := next().(type) {
		case directoryLoadedMsg:
			if msg.paneID != m.rightPane.id || !msg.listed {
				t.Fatalf("got the listing of pane %d", msg.paneID)
			}
			m = send(t, m, msg)
		case pluginRelistedMsg:
			late = msg.late
			m = send(t, m, msg)
		default:
			t.Fatalf("got %T", msg)
		}
	}
	if !late || !strings.Contains(names(m.rightPane.files), "made") {
		t.Errorf("late %v; the other pane lists %q", late, names(m.rightPane.files))
	}
	close(src.release)
	listing(m.leftPane.id)
	if f, _ := m.leftPane.cursorFile(); f.Name == "b" || !strings.Contains(logText(m), "nothing was moved: a pane was still loading") {
		t.Errorf("cursor on %q, log %q", f.Name, logText(m))
	}
}

// The audit's cases: the user goes on working while the plugin runs, and its goto of either
// pane, which would change where the next F6 moves to or what the next F8 trashes, is
// dropped. With the panes untouched it applies, with a focus of the other pane too.
func TestSessionPluginGotoGuards(t *testing.T) {
	selects := []tea.KeyPressMsg{press(tea.KeyHome), press(tea.KeyDown), press(tea.KeyInsert), press(tea.KeyInsert)}
	for name, tt := range map[string]struct {
		pane   string
		focus  string // Of the active pane
		during []tea.KeyPressMsg
		then   tea.KeyPressMsg
		log    string // "" when the goto applies
	}{
		"other, selected, move":   {"other", "", selects, press(tea.KeyF6), "the other pane stayed where it is: the cursor or the selection changed"},
		"active, selected, trash": {"active", "", selects, trashKey, "the active pane stayed where it is: the cursor or the selection changed"},
		"other, cursor, move":     {"other", "", selects[:2], press(tea.KeyF6), "the other pane stayed where it is: the cursor or the selection changed"},
		"other, only Tab, move":   {"other", "", []tea.KeyPressMsg{press(tea.KeyTab)}, press(tea.KeyF6), "the other pane stayed where it is: you switched panes"},
		"other, untouched":        {"other", "", nil, tea.KeyPressMsg{}, ""},
		"active, untouched":       {"active", "", nil, tea.KeyPressMsg{}, ""},
		"other, and a focus":      {"other", "b.txt", nil, tea.KeyPressMsg{}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHostedLab(t)
			dir, other, bad := realDir(t, t.TempDir()), realDir(t, t.TempDir()), realDir(t, t.TempDir())
			writeFiles(t, dir, "data", "a.txt", "b.txt", "z.txt")
			writeFiles(t, other, "data", "o.txt")
			writeFiles(t, bad, "data", "victim")
			reply := `{"version":1,"goto":{"pane":"` + tt.pane + `","path":` + strconv.Quote(bad) + `,"name":"victim"}`
			if tt.focus != "" {
				reply += `,"focus":{"name":"` + tt.focus + `"}`
			}
			s := pluginSession(t, l, "pty", dir, other, "termwait", reply+"}", nil)
			inspect(t, s, func(m *model) { m.rightPane.cursor = len(m.rightPane.files) - 1 })
			sendOK(t, s, alt('g'))
			l.next("program")
			for _, k := range tt.during {
				sendOK(t, s, k)
			}
			inspect(t, s, func(*model) {})
			l.typeKeys("\n")
			l.next("terminal")
			if tt.log == "" {
				waitModel(t, s, func(m *model) bool {
					f, _ := m.leftPane.cursorFile()
					if tt.pane == "active" {
						return m.leftPane.path == bad && f.Name == "victim"
					}
					return m.rightPane.path == bad && m.leftPane.path == dir && (tt.focus == "" || f.Name == tt.focus)
				})
				return
			}
			waitLog(t, s, tt.log)
			waitIdle(t, s)
			sendOK(t, s, tt.then)
			waitIdle(t, s)
			if got := dirNames(t, bad); !slices.Equal(got, []string{"victim"}) {
				t.Errorf("the plugin's folder has %q", got)
			}
			if slices.Equal(tt.during, []tea.KeyPressMsg{press(tea.KeyTab)}) { // F6 moves the other way
				if got := dirNames(t, dir); !slices.Contains(got, "o.txt") {
					t.Errorf("the active pane's folder has %q", got)
				}
				return
			}
			if got := dirNames(t, dir); slices.Contains(got, "a.txt") {
				t.Errorf("the user's key did nothing: %q", got)
			}
			if tt.then == press(tea.KeyF6) && !slices.Contains(dirNames(t, other), "a.txt") {
				t.Errorf("moved elsewhere than to the other pane: %q", dirNames(t, other))
			}
		})
	}
}

func dirNames(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var found []string
	for _, e := range entries {
		found = append(found, e.Name())
	}
	return found
}

// A job plugin's goto, in twin-fm too: dropped when the user changed the cursor or the
// selection of either pane, before its reply came or while its folder was being listed.
func TestPluginGotoMovedOn(t *testing.T) {
	dir, other, there := realDir(t, t.TempDir()), realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a", "b", "c")
	writeFiles(t, other, "data", "o", "p")
	writeFiles(t, there, "data", "victim")
	fresh := func() model { return cursorTo(t, newTestModel(t, dir, other), "a") }
	changes := map[string]func(m model) model{
		"cursor":            func(m model) model { return send(t, m, press(tea.KeyDown)) },
		"selection":         func(m model) model { return send(t, m, press(tea.KeyInsert)) },
		"the other pane's":  func(m model) model { return send(t, send(t, m, press(tea.KeyTab)), press(tea.KeyDown)) },
		"quick search":      func(m model) model { return send(t, m, key('b')) },
		"the other's place": func(m model) model { m.rightPane.path = there; return m },
	}
	for _, pane := range []string{"active", "other"} {
		reply := `{"version":1,"goto":{"pane":"` + pane + `","path":` + strconv.Quote(there) + `,"name":"victim"}}`
		for what, change := range changes {
			stays := func(when string, got model) {
				t.Helper()
				if what == "the other's place" {
					got.rightPane.path = other
				}
				if got.leftPane.path != dir || got.rightPane.path != other || !got.pluginMoved.IsZero() || !strings.Contains(logText(got), "pane") {
					t.Errorf("%s, %s %s: panes on %s and %s, log %q", pane, what, when, got.leftPane.path, got.rightPane.path, logText(got))
				}
			}
			m := fresh()
			msg := replyFor(t, m, reply, false)
			stays("before the reply", send(t, change(m), msg))

			m = fresh()
			next, cmd := m.Update(replyFor(t, m, reply, false))
			landing := messages(cmd)
			m = change(next.(model))
			for _, l := range landing {
				m = send(t, m, l)
			}
			stays("while it was listed", m)
		}
	}

	// The reply's own moves are no change of the user's.
	m := fresh()
	for _, ran := range []bool{false, true} {
		got := send(t, m, replyFor(t, m, `{"version":1,"focus":{"name":"c"},"select":{"names":["b"]},"goto":{"pane":"other","path":`+strconv.Quote(there)+`}}`, ran))
		if f, _ := got.leftPane.cursorFile(); f.Name != "c" || got.rightPane.path != there || !slices.Equal(shownSelected(got.leftPane), []string{"b"}) {
			t.Errorf("focus and goto, ran %v: cursor on %q, other pane on %s, log %q", ran, f.Name, got.rightPane.path, logText(got))
		}
		both := `{"version":1,"goto":[{"path":` + strconv.Quote(there) + `},{"pane":"other","path":` + strconv.Quote(dir) + `}]}`
		if got := send(t, m, replyFor(t, m, both, ran)); got.leftPane.path != there || got.rightPane.path != dir {
			t.Errorf("two gotos, ran %v: %s and %s, log %q", ran, got.leftPane.path, got.rightPane.path, logText(got))
		}
	}
}

// The keyboard elsewhere than when the plugin started is the user having moved on, for a
// focus, a select and a goto of either pane; a reload still applies. Two sides that trade
// places are not: each move goes to its pane, and the next Move where it would have gone.
func TestPluginSwitchedPanes(t *testing.T) {
	dir, other, there := realDir(t, t.TempDir()), realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a", "b")
	writeFiles(t, other, "data", "o", "p")
	goTo := func(pane string) string {
		return `"goto":{"pane":"` + pane + `","path":` + strconv.Quote(there) + `}}`
	}
	tab := func(m model) model { return send(t, m, press(tea.KeyTab)) }
	quick := func(m model) model { return send(t, m, ctrl('q')) }
	same := func(m model) model { return m }
	for name, tt := range map[string]struct{ before, during func(m model) model }{
		"Tab":            {same, tab},
		"to the panel":   {quick, tab},
		"from the panel": {func(m model) model { return tab(quick(m)) }, func(m model) model { return send(t, m, press(tea.KeyEscape)) }},
	} {
		for _, reply := range []string{`"focus":{"name":"b"}}`, `"select":{"pane":"other","names":["p"]}}`, goTo("active"), goTo("other")} {
			for _, landing := range []bool{false, true} {
				if landing && !strings.HasPrefix(reply, `"goto"`) {
					continue
				}
				m := tt.before(cursorTo(t, newTestModel(t, dir, other), "a"))
				msg := replyFor(t, m, `{"version":1,`+reply, false)
				if landing { // Switched while the folder is being listed
					next, cmd := m.Update(msg)
					msgs := messages(cmd)
					m = tt.during(next.(model))
					for _, l := range msgs {
						m = send(t, m, l)
					}
				} else {
					m = send(t, tt.during(m), msg)
				}
				if f, _ := m.leftPane.cursorFile(); f.Name != "a" || len(m.rightPane.selected) != 0 || m.leftPane.path != dir || m.rightPane.path != other ||
					!m.pluginMoved.IsZero() || !strings.Contains(logText(m), "you switched panes since the plugin started") {
					t.Errorf("%s, %s, landing %v: cursor on %q, panes on %s and %s, log %q", name, reply, landing, f.Name, m.leftPane.path, m.rightPane.path, logText(m))
				}
			}
		}
	}

	m := newTestModel(t, dir, other)
	msg := replyFor(t, m, `{"version":1,"reload":"active"}`, false)
	writeFiles(t, dir, "data", "new")
	if m = send(t, tab(m), msg); !strings.Contains(names(m.leftPane.files), "new") {
		t.Error("the reload did not apply")
	}

	m = newTestModel(t, dir, other)
	msg = replyFor(t, m, `{"version":1,"focus":{"name":"b"},`+goTo("other"), false)
	m.swapPanes()
	was := m.inactivePane().id
	m = send(t, m, msg)
	if f, _ := m.rightPane.cursorFile(); f.Name != "b" || m.leftPane.path != there || m.inactivePane().id != was {
		t.Errorf("sides swapped: cursor on %q, the other pane on %s, log %q", f.Name, m.leftPane.path, logText(m))
	}
}

// The guard after a plugin's moves counts from their end, however long they take, and a
// select looks at each entry of the pane once, not once for each name.
func TestPluginSlowSelect(t *testing.T) {
	count := counting(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a")
	const entries = 30_000
	m := newTestModel(t, dir, dir)
	var list []string
	m.leftPane.files = nil
	for i := range entries {
		name := fmt.Sprintf("f%05d", i)
		m.leftPane.files = append(m.leftPane.files, file{Name: name, Path: filepath.Join(dir, name)})
		if i%2 == 0 {
			list = append(list, name)
		}
	}
	m.leftPane.all, m.leftPane.cursor = m.leftPane.files, 0
	start := goldenNow() // The moves take a millisecond an entry looked at
	var now *model
	selected, cursor := 0, 0 // At the last look at the clock
	m.keyClock = func() time.Time {
		selected, cursor = len(now.leftPane.selected), now.leftPane.cursor
		return start.Add(time.Duration(count.entryNames.Load()) * time.Millisecond)
	}
	for _, ran := range []bool{false, true} {
		c := m
		now = &c
		count.entryNames.Store(0)
		msg := pluginDoneMsg{what: "Plugin Fake", targets: [2]pluginTarget{c.targetOf(&c.leftPane, true), c.targetOf(&c.rightPane, true)},
			moves: pluginMoves{{selecting: true, names: list, focus: "f00001"}}}
		if ran {
			pluginRelistedMsg{what: msg.what, targets: msg.targets, moves: msg.moves}.apply(&c)
		} else {
			msg.apply(&c)
		}
		if got := len(c.leftPane.selected); got != len(list) || c.leftPane.cursor != 1 {
			t.Fatalf("%d selected, cursor at %d", got, c.leftPane.cursor)
		}
		if selected != len(list) || cursor != 1 {
			t.Errorf("ran %v: the guard counts from when %d were selected, the cursor at %d", ran, selected, cursor)
		}
		if looked := count.entryNames.Load(); looked != 2*entries {
			t.Errorf("ran %v: %d entries looked at", ran, looked)
		}
		next, _ := c.Update(press(tea.KeyF6)) // Pressed while it went on
		if got := next.(model); len(got.jobs.list()) != 0 || got.notice != pluginHeldNotice {
			t.Errorf("ran %v: a move started: %v, notice %q", ran, got.jobs.list(), got.notice)
		}
	}
}

// The same for a goto: the guard counts from when the pane is there.
func TestPluginGotoStampedLast(t *testing.T) {
	dir, there := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	m := newTestModel(t, dir, dir)
	next, cmd := m.Update(replyFor(t, m, `{"version":1,"goto":{"path":`+strconv.Quote(there)+`}}`, false))
	m = next.(model)
	at := ""
	m.keyClock = func() time.Time { at = m.leftPane.path; return goldenNow() }
	for _, l := range ofType[directoryLoadedMsg](messages(cmd)) {
		l.apply(&m)
	}
	if m.leftPane.path != there || at != there || m.pluginMoved.IsZero() {
		t.Errorf("on %s, stamped on %q", m.leftPane.path, at)
	}
}

// A reply's add makes a selection of its own: an older model shares the map of the last.
func TestPluginSelectAddClones(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a", "b")
	m := send(t, cursorTo(t, newTestModel(t, dir, dir), "a"), press(tea.KeyInsert))
	before := m
	m = send(t, m, replyFor(t, m, `{"version":1,"select":{"names":["b"],"mode":"add"}}`, false))
	if len(m.leftPane.selected) != 2 || len(before.leftPane.selected) != 1 {
		t.Errorf("%d selected, %d in the model before", len(m.leftPane.selected), len(before.leftPane.selected))
	}
}

// navigating is m after the user pressed Enter on sub, and the listing on its way.
func navigating(t *testing.T, m model) (model, []tea.Msg) {
	t.Helper()
	next, cmd := m.Update(press(tea.KeyEnter))
	m = next.(model)
	if !m.leftPane.leaving() {
		t.Fatal("Enter took the pane nowhere")
	}
	return m, messages(cmd)
}

// The user pressed Enter on a folder and its listing has not come: nothing shown has changed,
// and the plugin's moves are dropped all the same, whichever listing comes first. The next F8
// acts where the user went.
func TestPluginReplyWhileLeaving(t *testing.T) {
	const why = "pane is on its way to another folder"
	for _, tt := range []struct {
		name, reply string // THERE is the plugin's folder
		ran, window bool
	}{
		{"goto", `"goto":{"path":THERE,"name":"victim"}`, true, false},
		{"goto", `"goto":{"path":THERE,"name":"victim"}`, true, true},
		{"goto of the other", `"goto":{"pane":"other","path":THERE}`, true, false},
		{"select", `"select":{"names":["a","b"]}`, true, false},
		{"select", `"select":{"names":["a","b"]}`, true, true},
		{"goto", `"goto":{"path":THERE,"name":"victim"}`, false, false},
		{"goto of the other", `"goto":{"pane":"other","path":THERE}`, false, false},
		{"focus", `"focus":{"name":"b"}`, false, false},
		{"reload", `"reload":"active"`, false, false},
	} {
		for _, userFirst := range []bool{true, false} {
			dir, other, there := realDir(t, t.TempDir()), realDir(t, t.TempDir()), realDir(t, t.TempDir())
			mkdirs(t, dir, "sub")
			writeFiles(t, dir, "x", "a", "b")
			writeFiles(t, filepath.Join(dir, "sub"), "x", "inside")
			writeFiles(t, there, "x", "victim")
			m := cursorTo(t, newTestModel(t, dir, other), "sub")
			m.onScreen.on = tt.window
			m.watchTick = func(time.Duration, func(time.Time) tea.Msg) tea.Cmd { return nil }
			var msg tea.Msg = replyFor(t, m, `{"version":1,`+strings.ReplaceAll(tt.reply, "THERE", strconv.Quote(there))+`}`, tt.ran)
			if tt.ran { // Enter while the panes are read again
				next, cmd := m.Update(msg)
				m = next.(model)
				relisted := ofType[pluginRelistedMsg](messages(cmd))
				if len(relisted) != 1 {
					t.Fatalf("%d relisted", len(relisted))
				}
				msg = relisted[0]
			}
			m, users := navigating(t, m)
			next, cmd := m.Update(msg)
			m = next.(model)
			plugins := messages(cmd)
			order := append(slices.Clone(plugins), users...)
			if userFirst {
				order = append(slices.Clone(users), plugins...)
			}
			for _, l := range order {
				if l != nil {
					m = send(t, m, l)
				}
			}
			at := fmt.Sprintf("%s, ran %v, window %v, the user's listing first %v", tt.name, tt.ran, tt.window, userFirst)
			if m.leftPane.path != filepath.Join(dir, "sub") || m.rightPane.path != other || !strings.Contains(logText(m), why) || !m.pluginMoved.IsZero() {
				t.Errorf("%s: panes on %s and %s, log %q", at, m.leftPane.path, m.rightPane.path, logText(m))
				continue
			}
			send(t, send(t, m, press(tea.KeyEnd)), trashKey)
			if len(dirNames(t, filepath.Join(dir, "sub"))) != 0 || len(dirNames(t, there)) != 1 {
				t.Errorf("%s: F8 left %q in sub and %q in the plugin's folder", at, dirNames(t, filepath.Join(dir, "sub")), dirNames(t, there))
			}
		}
	}
}

// The other pane of a goto sent elsewhere by the user while the goto's folder is listed.
func TestPluginGotoLandsWhileLeaving(t *testing.T) {
	dir, other, there := realDir(t, t.TempDir()), realDir(t, t.TempDir()), realDir(t, t.TempDir())
	mkdirs(t, dir, "sub")
	m := cursorTo(t, newTestModel(t, dir, other), "sub")
	next, cmd := m.Update(replyFor(t, m, `{"version":1,"goto":{"pane":"other","path":`+strconv.Quote(there)+`}}`, false))
	landing := messages(cmd)
	m, _ = navigating(t, next.(model))
	for _, l := range landing {
		m = send(t, m, l)
	}
	if m.rightPane.path != other || !strings.Contains(logText(m), "the other pane stayed where it is: the active pane is on its way") {
		t.Errorf("other pane on %s, log %q", m.rightPane.path, logText(m))
	}
}

// The folder of a goto that takes longer than pluginHoldMax to list moves nothing.
func TestPluginGotoTooLate(t *testing.T) {
	old := pluginHoldMax
	pluginHoldMax = 40 * time.Millisecond
	defer func() { pluginHoldMax = old }()
	dir, there := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	for took, moves := range map[time.Duration]bool{pluginHoldMax - 1: true, pluginHoldMax: false} {
		m := newTestModel(t, dir, dir)
		now := goldenNow()
		m.keyClock = func() time.Time { return now }
		next, cmd := m.Update(replyFor(t, m, `{"version":1,"goto":{"path":`+strconv.Quote(there)+`}}`, false))
		m = next.(model)
		landing := messages(cmd)
		now = now.Add(took)
		for _, l := range landing {
			m = sendKeepingNotice(t, m, l)
		}
		const note = "the active pane stayed where it is: the folder took too long to list"
		if (m.leftPane.path == there) != moves || m.leftPane.pending != 0 || strings.Contains(logText(m), note) == moves || strings.Contains(m.notice, note) == moves {
			t.Errorf("after %v: on %s, pending %d, notice %q, log %q", took, m.leftPane.path, m.leftPane.pending, m.notice, logText(m))
		}
	}
}

// A goto dropped while its pane is under another tab leaves nothing on its way there: the tab
// is read again when it is shown.
func TestPluginGotoUnderTab(t *testing.T) {
	dir, there := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a")
	m := newTestModel(t, dir, dir)
	next, cmd := m.Update(replyFor(t, m, `{"version":1,"goto":{"path":`+strconv.Quote(there)+`}}`, false))
	landing := messages(cmd)
	m = send(t, next.(model), ctrl('t'))
	for _, l := range landing {
		m = send(t, m, l)
	}
	writeFiles(t, dir, "x", "made")
	m = send(t, m, ctrl('w'))
	if m.leftPane.path != dir || m.leftPane.pending != 0 || !strings.Contains(names(m.leftPane.files), "made") {
		t.Errorf("on %s, pending %d, lists %q", m.leftPane.path, m.leftPane.pending, names(m.leftPane.files))
	}
}

// After a terminal plugin the pane of a goto is read again when it stays: the folder could
// not be listed, the goto was dropped before it was asked for, or as its listing came.
func TestTerminalPluginGotoStays(t *testing.T) {
	dir, there := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	for name, path := range map[string]string{"missing": filepath.Join(there, "none"), "dropped": there, "held": there} {
		m := newTestModel(t, dir, there)
		msg := replyFor(t, m, `{"version":1,"goto":{"path":`+strconv.Quote(path)+`}}`, true)
		made := "made-" + name
		writeFiles(t, dir, "x", made)
		if name == "dropped" {
			m = send(t, m, ctrl('p'))
		}
		if name != "held" {
			m = send(t, m, msg)
		} else {
			next, cmd := m.Update(msg)
			next, cmd = next.(model).Update(ofType[pluginRelistedMsg](messages(cmd))[0])
			landing := ofType[directoryLoadedMsg](messages(cmd))
			m = send(t, next.(model), ctrl('p'))
			for _, l := range landing {
				m = send(t, m, l)
			}
		}
		if m.leftPane.path != dir || !strings.Contains(names(m.leftPane.files), made) || logText(m) == "" {
			t.Errorf("%s: on %s, lists %q, log %q", name, m.leftPane.path, names(m.leftPane.files), logText(m))
		}
	}
}

// What the plugin did to the files is not the user's doing: the entry under the other pane's
// cursor gone when the panes are read again does not stop its goto.
func TestTerminalPluginGotoAfterRemoving(t *testing.T) {
	dir, other, there := realDir(t, t.TempDir()), realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a", "b")
	m := cursorTo(t, newTestModel(t, dir, other), "b")
	msg := replyFor(t, m, `{"version":1,"goto":{"pane":"other","path":`+strconv.Quote(there)+`}}`, true)
	if err := os.Remove(filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	if m = send(t, m, msg); m.rightPane.path != there || strings.Contains(names(m.leftPane.files), "b") {
		t.Errorf("other pane on %s, log %q", m.rightPane.path, logText(m))
	}
}
