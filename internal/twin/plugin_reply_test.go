package twin

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// More of the fake plugin (fakePlugin), for terminal plugins.
const (
	fakePluginMake  = "TWIN_FAKE_PLUGIN_MAKE"  // A file the terminal plugin makes in its folder
	fakePluginStops = "TWIN_FAKE_PLUGIN_STOPS" // How many times "termstop" stops itself
	fakePluginProg  = "TWIN_FAKE_PLUGIN_PROG"  // The plugin "termhost" runs
	fakePluginBad   = "TWIN_FAKE_PLUGIN_BAD"   // The plugin "termhost" runs first, whose exec fails
	fakePluginLab   = "TWIN_FAKE_PLUGIN_LAB"   // The hostedLab "termwait" and "termstay" tell that they run
)

// fakeTerminalPlugin is the test binary as a terminal plugin: "terminal" logs what it was
// given, writes to its standard output and the text to fd 4; "termflood" writes to fd 4 for
// ever; "termstop" stops itself first; "termhost" is Twin, in a terminal of its own, running
// "terminal" (TestTerminalPluginTakesTheTerminal); "termtwin" is Twin whole, in one
// (TestTerminalPluginInTwin). For a session (plugin_session_test.go):
// "termwait" waits for a line typed, or the end of its terminal, and then replies;
// "termleave" does too, with a program it leaves in its group, whose pid it tells the lab;
// "termstay" writes half a reply, ignores what it is told to end by and stays, as does a
// program it left in its group, whose pid it tells the lab.
func fakeTerminalPlugin(mode string) int {
	if mode == "termhost" {
		return fakeTerminalHost()
	}
	if mode == "termtwin" {
		return fakeTerminalTwin()
	}
	if mode == "termsleep" {
		time.Sleep(3 * time.Second) // Out of the group: nothing kills it, so not for long
		return 0
	}
	if mode == "termsit" {
		time.Sleep(time.Minute) // Until it is killed
		return 0
	}
	req, reply := os.NewFile(pluginRequestFD, "request"), os.NewFile(pluginReplyFD, "reply")
	body, _ := io.ReadAll(req)
	_, werr := req.Write([]byte("changed"))
	pgrp, err := unix.IoctlGetInt(0, unix.TIOCGPGRP)
	if log := os.Getenv(fakePluginLog); log != "" {
		cwd, _ := os.Getwd()
		b, _ := json.Marshal(fakePluginSeen{Args: os.Args, Cwd: cwd, API: os.Getenv("TWIN_PLUGIN_API"), PWD: os.Getenv("PWD"),
			RequestFD: os.Getenv("TWIN_REQUEST_FD"), ReplyFD: os.Getenv("TWIN_REPLY_FD"), Request: string(body),
			Sealed: werr != nil, Foreground: err == nil && pgrp == unix.Getpgrp()})
		if err := os.WriteFile(log, b, 0o600); err != nil {
			return 9
		}
	}
	fmt.Println("on the terminal")
	if name := os.Getenv(fakePluginMake); name != "" {
		if err := os.WriteFile(name, nil, 0o600); err != nil {
			return 8
		}
	}
	switch mode {
	case "termwait":
		tellLab(os.Getenv(fakePluginLab), hostedSeen{Who: "program", PID: os.Getpid(), PPID: os.Getppid()})
		signal.Ignore(syscall.SIGHUP) // It ends well whatever happens
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	case "termleave":
		exe, _ := os.Executable()
		child := exec.Command(exe)
		child.Env = append(os.Environ(), fakePluginEnv+"=termsit")
		if err := child.Start(); err != nil {
			return 7
		}
		tellLab(os.Getenv(fakePluginLab), hostedSeen{Who: "program", PID: os.Getpid(), PPID: os.Getppid(), Args: [][]byte{[]byte(strconv.Itoa(child.Process.Pid))}})
		_, _ = bufio.NewReader(os.Stdin).ReadString('\n')
	case "termstay":
		signal.Ignore(syscall.SIGHUP, syscall.SIGTERM, syscall.SIGINT)
		exe, _ := os.Executable()
		child := exec.Command(exe)
		child.Env = append(os.Environ(), fakePluginEnv+"=termsit")
		if err := child.Start(); err != nil {
			return 7
		}
		_, _ = fmt.Fprint(reply, `{"version":1,"notice":"ha`)
		tellLab(os.Getenv(fakePluginLab), hostedSeen{Who: "program", PID: os.Getpid(), PPID: os.Getppid(), Args: [][]byte{[]byte(strconv.Itoa(child.Process.Pid))}})
		time.Sleep(time.Minute) // Until it is killed
	case "termflood":
		line := []byte(strings.Repeat("x", 4095) + "\n")
		for {
			if _, err := reply.Write(line); err != nil {
				return 4
			}
		}
	case "termhold": // Leaves a program out of its group holding fd 4, for a while
		exe, _ := os.Executable()
		child := exec.Command(exe)
		child.Env = append(os.Environ(), fakePluginEnv+"=termsleep")
		child.ExtraFiles = []*os.File{nil, reply}
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		if err := child.Start(); err != nil {
			return 7
		}
	case "termstop":
		n, _ := strconv.Atoi(os.Getenv(fakePluginStops))
		// Each to this thread, which stops before the call returns: a SIGSTOP to the
		// process could reach another thread while this one sends the next, and two
		// pending are one stop.
		runtime.LockOSThread()
		for range n {
			_ = unix.Tgkill(os.Getpid(), unix.Gettid(), unix.SIGSTOP) // Twin continues it
		}
	}
	if _, err := fmt.Fprint(reply, os.Getenv(fakePluginText)); err != nil {
		return 3
	}
	return 0
}

// fakeHostSeen is what "termhost" saw of each plugin it ran.
type fakeHostSeen struct {
	Err, Notice string
	Ran, Back   bool // It ran; the terminal was Twin's again afterwards
}

// fakeTerminalHost runs the plugins fakePluginBad (whose exec fails) and fakePluginProg as
// Twin does, on its own terminal: the controlling terminal of its session, opened as
// /dev/tty on a descriptor of its own, while its standard input is /dev/null. It writes
// what it saw to fakePluginLog + ".host".
func fakeTerminalHost() int {
	dir, _ := os.Getwd()
	if err := os.Setenv(fakePluginEnv, "terminal"); err != nil { // What the plugin it runs is
		return 7
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
	if err != nil {
		return 6
	}
	var all []fakeHostSeen
	for _, prog := range []string{os.Getenv(fakePluginBad), os.Getenv(fakePluginProg)} {
		run := pluginRun{what: "Plugin Host", argv: []string{prog}, dir: dir,
			req: pluginRequest{Version: pluginAPIVersion, Plugin: "host", Active: pluginPane{Source: "local", Folder: &dir}}}
		var seen fakeHostSeen
		prep, err := preparePlugin(context.Background(), &run)
		if err == nil {
			x := &pluginExec{run: run, prep: prep}
			x.SetStdin(tty)
			x.SetStdout(tty)
			x.SetStderr(tty)
			done := x.done(x.Run()).(pluginDoneMsg)
			err, seen.Notice, seen.Ran = done.err, done.notice, done.ran
		}
		if err != nil {
			seen.Err = err.Error()
		}
		pgrp, perr := unix.IoctlGetInt(int(tty.Fd()), unix.TIOCGPGRP)
		seen.Back = perr == nil && pgrp == unix.Getpgrp()
		all = append(all, seen)
	}
	b, _ := json.Marshal(all)
	if err := os.WriteFile(os.Getenv(fakePluginLog)+".host", b, 0o600); err != nil {
		return 5
	}
	return 0
}

// stubTerminal makes a terminal plugin run at once, with nothing on its standard input and
// its output in out, as tea.Exec would run it in the terminal.
func stubTerminal(t *testing.T, out io.Writer) *int {
	t.Helper()
	old := execPlugin
	calls := new(int)
	execPlugin = func(c tea.ExecCommand, fn tea.ExecCallback) tea.Cmd {
		*calls++
		c.SetStdin(nil)
		c.SetStdout(out)
		c.SetStderr(out)
		err := c.Run()
		return func() tea.Msg { return fn(err) }
	}
	t.Cleanup(func() { execPlugin = old })
	return calls
}

// replyFor is the message a plugin's reply ends in, for the panes of m as they are now: as
// the job or the terminal plugin makes it.
func replyFor(t *testing.T, m model, reply string, ran bool) pluginDoneMsg {
	t.Helper()
	r, err := parseReply([]byte(reply))
	if err != nil {
		t.Fatal(err)
	}
	done := pluginDoneMsg{what: "Plugin Fake", ran: ran, targets: [2]pluginTarget{m.targetOf(m.activePane(), true), m.targetOf(m.inactivePane(), true)}}
	return replied(done, r, true)
}

// asJSON is v as JSON, for a reply's field.
func asJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// shownSelected are the names of the selected entries p shows, sorted.
func shownSelected(p pane) []string {
	var names []string
	for _, f := range p.selectedFiles() {
		names = append(names, f.Name)
	}
	slices.Sort(names)
	return names
}

func TestReplyMoves(t *testing.T) {
	for _, tt := range []struct {
		reply string
		other bool
		want  pluginMoves
		errs  []string
	}{
		{reply: `{}`, other: true},
		{reply: `{"focus":{"name":"a"}}`, want: pluginMoves{{focus: "a"}}},
		{reply: `{"focus":[{"pane":"active","name":"a"},{"pane":"other","name":"b"}]}`, other: true,
			want: pluginMoves{{focus: "a"}, {focus: "b"}}},
		{reply: `{"focus":{"pane":"other","name":"b"}}`, errs: []string{"focus: the other pane was not sent"}},
		{reply: `{"focus":{"pane":"left","name":"b"}}`, errs: []string{`focus: pane "left" is not one`}},
		{reply: `{"focus":[{"name":"a"},{"name":"b"}]}`, want: pluginMoves{{focus: "a"}}, errs: []string{"focus: the active pane has two"}},
		{reply: `{"focus":{"name":"../x"}}`, errs: []string{`focus: "../x" is not a file name`}},
		{reply: `{"focus":{"name":".."}}`, errs: []string{`focus: ".." is not a file name`}},
		{reply: `{"focus":{"name":""}}`, errs: []string{`focus: "" is not a file name`}},
		{reply: "{\"focus\":{\"name\":\"bad\xff\"}}", errs: []string{"has U+FFFD"}},
		{reply: `{"focus":{"name":"\ud800"}}`, errs: []string{"has U+FFFD"}},
		{reply: `{"select":{"names":["a","b"]}}`, want: pluginMoves{{selecting: true, names: []string{"a", "b"}}}},
		{reply: `{"select":{"names":[],"mode":"set"}}`, want: pluginMoves{{selecting: true, names: []string{}}}},
		{reply: `{"select":{"pane":"other","names":["a"],"mode":"add"}}`, other: true,
			want: pluginMoves{{}, {selecting: true, selectAdd: true, names: []string{"a"}}}},
		{reply: `{"select":{"names":["a"],"mode":"toggle"}}`, errs: []string{`select: mode "toggle" is not one`}},
		{reply: `{"select":{"names":["a","x/y"]}}`, errs: []string{`select: "x/y" is not a file name; nothing was selected`}},
		{reply: `{"goto":{"path":"/tmp/x/../y","name":"f"}}`, want: pluginMoves{{gotoPath: "/tmp/y", gotoName: "f"}}},
		{reply: `{"goto":{"path":"rel/dir"}}`, errs: []string{`goto: "rel/dir" is not an absolute path`}},
		{reply: `{"goto":{"path":"sftp://host/x"}}`, errs: []string{"is not an absolute path"}},
		{reply: `{"goto":{"path":"host:/x"}}`, errs: []string{"is not an absolute path"}},
		{reply: `{"goto":{"path":""}}`, errs: []string{"is not an absolute path"}},
		{reply: `{"goto":{"path":"/a\u0000b"}}`, errs: []string{"has a NUL"}},
		{reply: `{"goto":{"path":"/a","name":"x/y"}}`, errs: []string{"goto: name:"}},
		// A goto leaves the folder: a focus or select of that pane is refused, a reload left out.
		{reply: `{"goto":{"path":"/a"},"focus":{"name":"f"},"select":{"names":["f"]},"reload":"active"}`,
			want: pluginMoves{{gotoPath: "/a"}}, errs: []string{"focus: the active pane has a goto", "select: the active pane has a goto"}},
		{reply: `{"reload":"active"}`, want: pluginMoves{{reload: true}}},
		{reply: `{"reload":"both"}`, other: true, want: pluginMoves{{reload: true}, {reload: true}}},
		{reply: `{"reload":"both"}`, want: pluginMoves{{reload: true}}, errs: []string{"reload: the other pane was not sent"}},
		{reply: `{"reload":"other"}`, errs: []string{"reload: the other pane was not sent"}},
		{reply: `{"reload":"all"}`, errs: []string{`reload: "all" is not one`}},
	} {
		body := `{"version":1` + strings.TrimPrefix(tt.reply, "{")
		if tt.reply != "{}" {
			body = `{"version":1,` + strings.TrimPrefix(tt.reply, "{")
		}
		r, err := parseReply([]byte(body))
		if err != nil {
			t.Fatalf("%s: %v", tt.reply, err)
		}
		got, errs := r.moves(tt.other)
		for i := range got { // An empty list and nil are the same here
			if len(got[i].names) == 0 && len(tt.want[i].names) == 0 {
				got[i].names, tt.want[i].names = nil, nil
			}
		}
		if fmt.Sprint(got) != fmt.Sprint(tt.want) || got[0].selecting != tt.want[0].selecting || got[1].selecting != tt.want[1].selecting {
			t.Errorf("%s: moves %+v, want %+v", tt.reply, got, tt.want)
		}
		if len(errs) != len(tt.errs) {
			t.Errorf("%s: errors %v, want %q", tt.reply, errs, tt.errs)
			continue
		}
		for i, e := range errs {
			if !strings.Contains(e.Error(), tt.errs[i]) {
				t.Errorf("%s: error %q, want %q", tt.reply, e, tt.errs[i])
			}
		}
	}
	// A field of another type is that field's refusal: the reply and the others stand.
	r, err := parseReply([]byte(`{"version":1,"notice":"n","focus":"a","select":{"names":"a"},"goto":[{"path":1}],"reload":3}`))
	if err != nil || r.Notice != "n" {
		t.Fatalf("%+v %v", r, err)
	}
	mv, errs := r.moves(true)
	if mv[0].any() || mv[1].any() {
		t.Errorf("moves %+v", mv)
	}
	want := []string{"goto: a JSON number does not fit here", "focus: a JSON string does not fit here",
		"select: a JSON string does not fit here", "reload: a JSON number does not fit here"}
	if len(errs) != len(want) {
		t.Fatalf("errors %v", errs)
	}
	for i, e := range errs {
		if !strings.HasPrefix(e.Error(), want[i]) || !strings.HasSuffix(e.Error(), "it was left out") {
			t.Errorf("error %q, want %q", e, want[i])
		}
	}
	r, _ = parseReply([]byte(`{"version":1,"focus":"a","select":{"names":["b"]}}`))
	if mv, errs := r.moves(true); len(errs) != 1 || !mv[0].selecting || mv[0].focus != "" {
		t.Errorf("moves %+v, errors %v", mv, errs)
	}
}

// A job plugin's reply moves the cursor and selects, in both panes, and the notice says
// what was left out.
func TestPluginReplyMovesPanes(t *testing.T) {
	src, dst := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a.txt", "b.txt", "c.txt")
	writeFiles(t, dst, "x", "x.txt", "y.txt", ".hidden")
	t.Setenv(fakePluginEnv, "reply")
	t.Setenv(fakePluginText, `{"version":1,"notice":"done","focus":{"name":"c.txt"},`+
		`"select":[{"pane":"other","names":["x.txt","nope","y.txt",".hidden"]},{"names":["a.txt"],"mode":"add"}]}`)

	m := withPlugins(t, newTestModel(t, src, dst), fakeConfig(t, pluginEntry{}))
	m.rightPane.hideHidden = true
	m.rightPane.arrange()
	m = send(t, cursorTo(t, m, "b.txt"), press(tea.KeyInsert)) // b.txt selected, cursor on c.txt
	m = cursorTo(t, m, "a.txt")
	next, cmd := m.Update(alt('g'))
	m = driveKeepingNotice(t, next.(model), cmd)
	if f, _ := m.leftPane.cursorFile(); f.Name != "c.txt" {
		t.Errorf("cursor on %q, log %q", f.Name, logText(m))
	}
	if got := shownSelected(m.leftPane); !slices.Equal(got, []string{"a.txt", "b.txt"}) {
		t.Errorf("left selection %q", got)
	}
	if got := shownSelected(m.rightPane); !slices.Equal(got, []string{"x.txt", "y.txt"}) {
		t.Errorf("right selection %q", got)
	}
	want := "Plugin Fake: done; 2 items selected; 2 items selected; names left out: 1 not in the folder, 1 hidden"
	if m.notice != want {
		t.Errorf("notice %q\nwant   %q", m.notice, want)
	}
	if logText(m) != "" {
		t.Errorf("log %q", logText(m))
	}
}

func TestPluginReplySelect(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a", "b", "c")
	m := newTestModel(t, dir, dir)
	m = send(t, cursorTo(t, m, "a"), press(tea.KeyInsert))

	// set replaces, add adds; a name listed twice selects once.
	set := sendKeepingNotice(t, m, replyFor(t, m, `{"version":1,"select":{"names":["b","b"]}}`, false))
	if got := shownSelected(set.leftPane); !slices.Equal(got, []string{"b"}) || set.notice != "Plugin Fake: 1 item selected" {
		t.Errorf("set: %q, notice %q", got, set.notice)
	}
	add := sendKeepingNotice(t, m, replyFor(t, m, `{"version":1,"select":{"names":["c"],"mode":"add"}}`, false))
	if got := shownSelected(add.leftPane); !slices.Equal(got, []string{"a", "c"}) {
		t.Errorf("add: %q", got)
	}
	// A selection set to nothing is a lost one: the cursor's entry is not the target now.
	none := sendKeepingNotice(t, m, replyFor(t, m, `{"version":1,"select":{"names":["gone"]}}`, false))
	if len(none.leftPane.selected) != 0 || !none.leftPane.selectionLost {
		t.Errorf("selection %v, lost %v", none.leftPane.selected, none.leftPane.selectionLost)
	}
	if err := none.leftPane.checkSelection("Copy"); err == nil {
		t.Error("copy would act on the cursor's entry")
	}
	if !strings.Contains(none.notice, "0 items selected; names left out: 1 not in the folder") {
		t.Errorf("notice %q", none.notice)
	}
	// Two entries of one name (search results) are neither focused nor selected.
	twice := m
	twice.leftPane.files = append(slices.Clone(twice.leftPane.files), file{Name: "a", Path: "/elsewhere/a"})
	twice = sendKeepingNotice(t, twice, replyFor(t, twice, `{"version":1,"focus":{"name":"a"},"select":{"names":["a","b"]}}`, false))
	if got := shownSelected(twice.leftPane); !slices.Equal(got, []string{"b"}) || !strings.Contains(twice.notice, "1 named twice") ||
		!strings.Contains(twice.notice, `the cursor stayed: two entries are named "a"`) {
		t.Errorf("selection %q, notice %q", got, twice.notice)
	}
}

// A focus or select is dropped while a dialog is open, during a quick search, or when the
// user moved the cursor or changed the selection since the plugin started; a goto is
// dropped under a dialog and in a quick search; a reload still applies.
func TestPluginReplyGuards(t *testing.T) {
	dir, there := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a", "b", "c")
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	const moves = `{"version":1,"focus":{"name":"c"},"select":{"names":["b","c"]}}`
	untouched := func(what string, got model, cursor string, selected []string) {
		t.Helper()
		if f, _ := got.leftPane.cursorFile(); f.Name != cursor || !slices.Equal(shownSelected(got.leftPane), selected) {
			t.Errorf("%s: cursor on %q, selection %q", what, f.Name, shownSelected(got.leftPane))
		}
		if !strings.Contains(got.notice, "the cursor and selection of the active pane were left as they are") ||
			!strings.Contains(logText(got), "left as they are") {
			t.Errorf("%s: notice %q, log %q", what, got.notice, logText(got))
		}
	}

	// The palette is open: Enter there would act on what the reply selected.
	msg := replyFor(t, m, moves, false)
	open := sendKeepingNotice(t, sendKeepingNotice(t, m, ctrl('p')), msg)
	untouched("palette", open, "a", nil)
	if !strings.Contains(open.notice, "a dialog is open") {
		t.Errorf("notice %q", open.notice)
	}
	going := replyFor(t, m, `{"version":1,"goto":{"path":`+strconv.Quote(there)+`}}`, false)
	// A goto would move the pane under the dialog, and the next key would act on the new
	// folder's entry: it stays, as in a quick search.
	if g := sendKeepingNotice(t, sendKeepingNotice(t, m, ctrl('p')), going); g.leftPane.path != dir ||
		!strings.Contains(g.notice, "the active pane stayed where it is: a dialog is open") || !strings.Contains(logText(g), "stayed where it is") {
		t.Errorf("goto under a dialog: pane on %s, notice %q", g.leftPane.path, g.notice)
	}
	typing := m
	typing.leftPane.searching = true
	if g := sendKeepingNotice(t, typing, going); g.leftPane.path != dir || !strings.Contains(g.notice, "the pane has a quick search") {
		t.Errorf("goto in a quick search: pane on %s, notice %q", g.leftPane.path, g.notice)
	}
	if g := send(t, m, going); g.leftPane.path != there {
		t.Errorf("goto: pane on %s", g.leftPane.path)
	}

	searching := m
	searching.leftPane.searching = true
	untouched("quick search", sendKeepingNotice(t, searching, msg), "a", nil)

	moved := sendKeepingNotice(t, sendKeepingNotice(t, m, press(tea.KeyDown)), msg)
	untouched("cursor moved", moved, "b", nil)

	marked := sendKeepingNotice(t, sendKeepingNotice(t, m, press(tea.KeyInsert)), msg) // a selected, cursor on b
	untouched("selection changed", marked, "b", []string{"a"})

	// The reload still applies under the guard.
	writeFiles(t, dir, "data", "new")
	reload := replyFor(t, m, `{"version":1,"focus":{"name":"c"},"reload":"active"}`, false)
	if r := send(t, send(t, m, ctrl('p')), reload); !slices.ContainsFunc(r.leftPane.files, func(f file) bool { return f.Name == "new" }) {
		t.Error("the reload did not apply")
	}

	// An add to a lost selection selects, and leaves it lost.
	lost := newTestModel(t, dir, dir) // Insert above changed m's map in place
	lost.leftPane.selectionLost = true
	lost = sendKeepingNotice(t, lost, replyFor(t, lost, `{"version":1,"select":{"names":["b"],"mode":"add"}}`, false))
	if !slices.Equal(shownSelected(lost.leftPane), []string{"b"}) || !lost.leftPane.selectionLost {
		t.Errorf("selection %q, lost %v", shownSelected(lost.leftPane), lost.leftPane.selectionLost)
	}
}

// The auditor's case: the reply comes, then the palette opens, then the goto's listing
// lands. The pane must not move under the palette (Trash there would act on the plugin's
// entry in the plugin's folder).
func TestPluginGotoListingUnderDialog(t *testing.T) {
	dir, there := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "mine")
	writeFiles(t, there, "data", "victim")
	m := cursorTo(t, newTestModel(t, dir, dir), "mine")
	reply := replyFor(t, m, `{"version":1,"goto":{"path":`+strconv.Quote(there)+`,"name":"victim"}}`, false)
	next, cmd := m.Update(reply) // The goto is asked for: no dialog yet
	if cmd == nil {
		t.Fatal("no listing asked for")
	}
	m = sendKeepingNotice(t, next.(model), ctrl('p'))
	m = sendKeepingNotice(t, m, cmd()) // The listing lands under the palette
	if f, _ := m.leftPane.cursorFile(); m.leftPane.path != dir || f.Name != "mine" || m.leftPane.pending != 0 {
		t.Errorf("pane on %s, cursor on %q, pending %d", m.leftPane.path, f.Name, m.leftPane.pending)
	}
	if !strings.Contains(m.notice, "the active pane stayed where it is: a dialog is open") || !strings.Contains(logText(m), "stayed where it is") {
		t.Errorf("notice %q, log %q", m.notice, logText(m))
	}

	// A quick search started in the gap holds it too; a pane that went elsewhere drops it.
	next, cmd = cursorTo(t, newTestModel(t, dir, dir), "mine").Update(reply)
	typing := next.(model)
	typing.leftPane.searching = true
	if typing = sendKeepingNotice(t, typing, cmd()); typing.leftPane.path != dir || !strings.Contains(typing.notice, "quick search") {
		t.Errorf("quick search: pane on %s, notice %q", typing.leftPane.path, typing.notice)
	}
	next, cmd = cursorTo(t, newTestModel(t, dir, dir), "mine").Update(reply)
	moved := send(t, next.(model), ctrl('r')) // A later listing of its own
	if moved = send(t, moved, cmd()); moved.leftPane.path != dir || !strings.Contains(logText(moved), "moved on before the folder was listed") {
		t.Errorf("moved on: pane on %s, log %q", moved.leftPane.path, logText(moved))
	}
	// With nothing in the way it goes.
	free := newTestModel(t, dir, dir)
	if went := send(t, free, replyFor(t, free, `{"version":1,"goto":{"path":`+strconv.Quote(there)+`}}`, false)); went.leftPane.path != there {
		t.Errorf("pane on %s", went.leftPane.path)
	}
}

// Right after a plugin moved the panes, the operations on the cursor's entry and the
// selection refuse once: a key pressed in that instant is not a choice of what it chose.
func TestPluginMoveGuard(t *testing.T) {
	dir, there := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a", "b")
	writeFiles(t, there, "data", "c")
	m := cursorTo(t, newTestModel(t, dir, there), "a")
	now := goldenNow()
	m.keyClock = func() time.Time { return now }
	m = sendKeepingNotice(t, m, replyFor(t, m, `{"version":1,"focus":{"name":"b"}}`, false))
	for _, key := range []tea.KeyPressMsg{press(tea.KeyF8), press(tea.KeyF5), press(tea.KeyF6), alt('d')} {
		next, _ := m.Update(key)
		got := next.(model)
		if len(got.jobs.list()) != 0 || len(got.modals) != 0 || got.notice != "A plugin just changed the panes; press again" {
			t.Errorf("%s: jobs %d, modals %d, notice %q", key, len(got.jobs.list()), len(got.modals), got.notice)
		}
	}
	now = now.Add(pluginMoveGuard)
	next, _ := m.Update(press(tea.KeyF8))
	if got := next.(model); len(got.jobs.list()) != 1 {
		t.Errorf("trash after the guard: jobs %d, notice %q", len(got.jobs.list()), got.notice)
	}
	// A goto arms it when its listing lands.
	now = now.Add(time.Hour)
	g := send(t, m, replyFor(t, m, `{"version":1,"goto":{"path":`+strconv.Quote(there)+`,"name":"c"}}`, false))
	if next, _ := g.Update(press(tea.KeyF8)); next.(model).notice != "A plugin just changed the panes; press again" {
		t.Errorf("after a goto: notice %q", next.(model).notice)
	}
}

// A reply for a pane that moved on, or whose folder was replaced, is dropped.
func TestPluginReplyStale(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a", "b")
	mkdirs(t, dir, "sub")
	writeFiles(t, filepath.Join(dir, "sub"), "data", "a", "b")
	m := newTestModel(t, dir, dir)
	m = cursorTo(t, m, "sub")
	msg := replyFor(t, m, `{"version":1,"focus":{"name":"b"},"select":{"names":["a"]}}`, false)

	moved := send(t, m, press(tea.KeyEnter))
	if moved.leftPane.path != filepath.Join(dir, "sub") {
		t.Fatal("did not enter sub")
	}
	at := moved.leftPane.cursor
	moved = send(t, moved, msg)
	if moved.leftPane.cursor != at || len(moved.leftPane.selected) != 0 || !strings.Contains(logText(moved), "the pane is no longer on "+dir) {
		t.Errorf("cursor %d, selection %v, log %q", moved.leftPane.cursor, moved.leftPane.selected, logText(moved))
	}

	// The same path, another folder: replaced since the request.
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, filepath.Dir(dir), filepath.Base(dir))
	writeFiles(t, dir, "data", "a", "b", "sub")
	replaced := send(t, m, ctrl('r'))
	if replaced.leftPane.dirID.same(m.leftPane.dirID) {
		t.Fatal("the folder did not change")
	}
	replaced = send(t, replaced, msg)
	if f, _ := replaced.leftPane.cursorFile(); f.Name == "b" || len(replaced.leftPane.selected) != 0 || !strings.Contains(logText(replaced), "dropped") {
		t.Errorf("cursor on %q, selection %v, log %q", f.Name, replaced.leftPane.selected, logText(replaced))
	}

	// The pane closed or hidden as a tab: its id is no longer shown.
	gone := msg
	gone.targets[0].id = 999
	if hidden := send(t, m, gone); hidden.leftPane.cursor != m.leftPane.cursor || !strings.Contains(logText(hidden), "dropped") {
		t.Errorf("log %q", logText(hidden))
	}
}

func TestPluginReplyGoto(t *testing.T) {
	dir, there := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a")
	writeFiles(t, there, "data", "p", "q", "z")
	m := newTestModel(t, dir, dir)

	went := send(t, m, replyFor(t, m, `{"version":1,"goto":{"pane":"other","path":`+strconv.Quote(there)+`,"name":"q"}}`, false))
	if went.rightPane.path != there || went.leftPane.path != dir {
		t.Fatalf("panes on %s and %s", went.leftPane.path, went.rightPane.path)
	}
	if f, _ := went.rightPane.cursorFile(); f.Name != "q" {
		t.Errorf("cursor on %q", f.Name)
	}
	// A folder that is not there: the pane stays, and the listing's error is reported.
	missing := send(t, m, replyFor(t, m, `{"version":1,"goto":{"path":`+strconv.Quote(filepath.Join(there, "nope"))+`}}`, false))
	if missing.leftPane.path != dir || !strings.Contains(logText(missing), "nope") {
		t.Errorf("pane on %s, log %q", missing.leftPane.path, logText(missing))
	}
	// A path that is not absolute, or names another source, never moves a pane.
	for _, path := range []string{"rel", "sftp://host/tmp", "host:/tmp", "~/x"} {
		refused := send(t, m, replyFor(t, m, `{"version":1,"goto":{"path":`+strconv.Quote(path)+`}}`, false))
		if refused.leftPane.path != dir || !strings.Contains(logText(refused), "is not an absolute path") {
			t.Errorf("%s: pane on %s, log %q", path, refused.leftPane.path, logText(refused))
		}
	}
	// From a pane on another source, a goto goes to the local filesystem.
	mem := &memSource{files: map[string]string{"/r/f": "x"}}
	other := m
	other.leftPane.source, other.leftPane.path = mem, "/r"
	other = send(t, other, replyFor(t, other, `{"version":1,"goto":{"path":`+strconv.Quote(there)+`}}`, false))
	if other.leftPane.source != (localFS{}) || other.leftPane.path != there {
		t.Errorf("pane on %v %s", other.leftPane.source, other.leftPane.path)
	}
}

func TestPluginReplyReload(t *testing.T) {
	dir, dst := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a")
	m := newTestModel(t, dir, dst)
	writeFiles(t, dir, "data", "new")
	writeFiles(t, dst, "data", "new2")
	listed := func(p pane, name string) bool {
		return slices.ContainsFunc(p.files, func(f file) bool { return f.Name == name })
	}
	one := send(t, m, replyFor(t, m, `{"version":1,"reload":"active"}`, false))
	if !listed(one.leftPane, "new") || listed(one.rightPane, "new2") {
		t.Errorf("left %v, right %v", one.leftPane.files, one.rightPane.files)
	}
	both := send(t, m, replyFor(t, m, `{"version":1,"reload":"both"}`, false))
	if !listed(both.leftPane, "new") || !listed(both.rightPane, "new2") {
		t.Errorf("left %v, right %v", both.leftPane.files, both.rightPane.files)
	}
	// The other pane not sent (a local-only plugin on a pane it was not given): refused.
	msg := replyFor(t, m, `{"version":1}`, false)
	r, _ := parseReply([]byte(`{"version":1,"reload":"other"}`))
	msg = replied(msg, r, false)
	msg.targets[1].sent = false
	if not := send(t, m, msg); listed(not.rightPane, "new2") || !strings.Contains(logText(not), "the other pane was not sent") {
		t.Errorf("log %q", logText(not))
	}
}

// A terminal plugin, run as the stub of tea.Exec runs it: the request on fd 3, sealed, the
// reply from fd 4, the terminal its output; the panes read again afterwards, the cursor on
// the file it made.
func TestTerminalPlugin(t *testing.T) {
	src, dst := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a.txt", "b.txt")
	log := filepath.Join(t.TempDir(), "seen.json")
	var out bytes.Buffer
	calls := stubTerminal(t, &out)
	t.Setenv(fakePluginEnv, "terminal")
	t.Setenv(fakePluginLog, log)
	t.Setenv(fakePluginMake, "made.txt")
	t.Setenv(fakePluginText, `{"version":1,"notice":"picked","focus":{"name":"made.txt"},`+
		`"select":[{"names":["made.txt","a.txt"]},{"pane":"other","names":["b.txt"]}]}`)
	t.Setenv("TWIN_REQUEST_FD", "7") // Twin's own environment never reaches it
	writeFiles(t, dst, "x", "b.txt")

	m := withPlugins(t, newTestModel(t, src, dst), fakeConfig(t, pluginEntry{Terminal: true}, "--arg"))
	m = sendKeepingNotice(t, cursorTo(t, m, "a.txt"), alt('g'))
	if *calls != 1 || len(m.jobs.list()) != 0 {
		t.Fatalf("ran %d times, jobs %v", *calls, m.jobs.list())
	}
	if f, _ := m.leftPane.cursorFile(); f.Name != "made.txt" {
		t.Errorf("cursor on %q, log %q", f.Name, logText(m))
	}
	// The select finds the file the plugin made: it applies to the listing after the run.
	if got := shownSelected(m.leftPane); !slices.Equal(got, []string{"a.txt", "made.txt"}) {
		t.Errorf("left selection %q", got)
	}
	if got := shownSelected(m.rightPane); !slices.Equal(got, []string{"b.txt"}) {
		t.Errorf("right selection %q", got)
	}
	if m.notice != "Plugin Fake: picked; 2 items selected; 1 item selected" || logText(m) != "" {
		t.Errorf("notice %q, log %q", m.notice, logText(m))
	}
	if out.String() != "on the terminal\n" {
		t.Errorf("terminal %q", out.String())
	}
	var seen fakePluginSeen
	if err := json.Unmarshal([]byte(readFile(t, log)), &seen); err != nil {
		t.Fatal(err)
	}
	if seen.Cwd != src || seen.PWD != src || seen.RequestFD != "3" || seen.ReplyFD != "4" || seen.API != "1" || !seen.Sealed || seen.Foreground {
		t.Errorf("seen %+v", seen)
	}
	if want := []string{fakePluginProgram(t), "--arg"}; !slices.Equal(seen.Args, want) {
		t.Errorf("argv %q", seen.Args)
	}
	if !strings.HasPrefix(seen.Request, `{"version":1,"plugin":"fake"`) || !strings.Contains(seen.Request, `"real_dir":`+strconv.Quote(src)) ||
		!strings.Contains(seen.Request, `"cursor":{"name":"a.txt"`) {
		t.Errorf("request %s", seen.Request)
	}

	// No reply at all is nothing to show; the panes are read again all the same.
	t.Setenv(fakePluginText, "")
	t.Setenv(fakePluginMake, "second.txt")
	m = sendKeepingNotice(t, m, alt('g'))
	if !slices.ContainsFunc(m.leftPane.files, func(f file) bool { return f.Name == "second.txt" }) || logText(m) != "" {
		t.Errorf("not read again, log %q", logText(m))
	}

	// A program that cannot run never takes the terminal.
	bad := filepath.Join(t.TempDir(), "not-exec")
	writeFiles(t, filepath.Dir(bad), "x", filepath.Base(bad))
	c := config{Plugins: []pluginEntry{{Name: "fake", Program: []string{bad}, Terminal: true}}, Keys: map[string][]string{"plugin.fake": {"alt+g"}}}
	m = send(t, withPlugins(t, m, c), alt('g'))
	if *calls != 2 || !strings.Contains(logText(m), "is not executable") {
		t.Errorf("ran %d times, log %q", *calls, logText(m))
	}
}

func TestTerminalPluginFailures(t *testing.T) {
	stubTerminal(t, io.Discard)
	dir := realDir(t, t.TempDir())
	run := func(mode, text string) pluginDoneMsg {
		t.Helper()
		t.Setenv(fakePluginEnv, mode)
		t.Setenv(fakePluginText, text)
		r := pluginRun{what: "Plugin T", argv: []string{fakePluginProgram(t)}, dir: dir,
			req: pluginRequest{Version: 1, Plugin: "t", Active: pluginPane{Source: "local", Folder: &dir}}}
		return pluginTerminalCmd(r)().(pluginDoneMsg)
	}
	if done := run("termflood", ""); done.err == nil || !strings.Contains(done.err.Error(), "wrote more than 1.0M to its reply (fd 4); stopped") || !done.ran {
		t.Errorf("flood: %+v", done)
	}
	t.Setenv(fakePluginStops, "2")
	if done := run("termstop", `{"version":1,"notice":"back"}`); done.err != nil || done.notice != "back" {
		t.Errorf("stopped twice: %+v", done)
	}
	t.Setenv(fakePluginStops, strconv.Itoa(pluginStopsMax+5))
	if done := run("termstop", `{"version":1,"notice":"back"}`); done.err == nil || !strings.Contains(done.err.Error(), "stopped more than 10 times") {
		t.Errorf("stopped for ever: %+v", done)
	}
	// Something out of its group holding fd 4: Twin stops waiting, and applies nothing.
	if done := run("termhold", `{"version":1,"notice":"held","reload":"active"}`); done.err == nil ||
		!strings.Contains(done.err.Error(), "kept its reply (fd 4) open") || done.notice != "" || done.moves[0].any() {
		t.Errorf("held: %+v", done)
	}
	// The limits cannot be set: it is killed, and nothing of it applies.
	oldLimit := pluginLimit
	pluginLimit = func(int, ...procLimit) error { return errors.New("no prlimit") }
	done := run("terminal", `{"version":1,"notice":"limited"}`)
	pluginLimit = oldLimit
	if done.err == nil || !strings.Contains(done.err.Error(), "limiting it: no prlimit") || done.notice != "" {
		t.Errorf("limit: %+v", done)
	}
	if done := run("terminal", `{"version":2}`); done.err == nil || !strings.Contains(done.err.Error(), "this Twin speaks 1") {
		t.Errorf("version: %+v", done)
	}
	if done := run("terminal", `{"version":1,"error":"no","focus":{"name":"a/b"}}`); done.err == nil ||
		done.err.Error() != "Plugin T: no\nPlugin T: focus: \"a/b\" is not a file name" {
		t.Errorf("error: %v", done.err)
	}
}

// The terminal plugin's group is the terminal's foreground while it runs, and Twin's is
// again afterwards: the test binary is Twin in a session of its own on a pseudo-terminal.
func TestTerminalPluginTakesTheTerminal(t *testing.T) {
	ptm, pts := openPTY(t)
	var screen bytes.Buffer
	read := make(chan struct{})
	go func() { // What the terminal shows, until the test closes it
		defer close(read)
		_, _ = io.Copy(&screen, ptm)
	}()

	dir := realDir(t, t.TempDir())
	log := filepath.Join(t.TempDir(), "seen.json")
	exe, _ := os.Executable()
	host := exec.Command(exe)
	host.Dir = dir
	// A script whose interpreter is missing: its exec fails after the child took the terminal.
	bad := filepath.Join(t.TempDir(), "bad-plugin")
	if err := os.WriteFile(bad, []byte("#!/nonexistent/interpreter\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	host.Env = append(os.Environ(), fakePluginEnv+"=termhost", fakePluginLog+"="+log, fakePluginProg+"="+fakePluginProgram(t),
		fakePluginBad+"="+bad, fakePluginText+`={"version":1,"notice":"from the terminal"}`)
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer devNull.Close()
	// Its standard input is /dev/null: the terminal is only the one it opens as /dev/tty.
	host.Stdin, host.Stdout, host.Stderr = devNull, pts, pts
	host.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 1}
	if err := host.Run(); err != nil {
		t.Fatal(err)
	}
	pts.Close()
	ptm.Close()
	<-read
	var seen fakePluginSeen
	if err := json.Unmarshal([]byte(readFile(t, log)), &seen); err != nil {
		t.Fatal(err)
	}
	var hostSeen []fakeHostSeen
	if err := json.Unmarshal([]byte(readFile(t, log+".host")), &hostSeen); err != nil || len(hostSeen) != 2 {
		t.Fatalf("%v %+v", err, hostSeen)
	}
	if failed := hostSeen[0]; !failed.Back || failed.Ran || !strings.Contains(failed.Err, "no such file") {
		t.Errorf("the plugin that could not start: %+v", failed)
	}
	if ok := hostSeen[1]; !seen.Foreground || !ok.Back || !ok.Ran || ok.Err != "" || ok.Notice != "from the terminal" {
		t.Errorf("plugin %+v, host %+v", seen, ok)
	}
	if !strings.Contains(screen.String(), "on the terminal") {
		t.Errorf("terminal %q", screen.String())
	}
}

func TestCheckPluginsTerminal(t *testing.T) {
	ten := 10
	err := checkPlugins([]pluginEntry{{Name: "t", Program: []string{"x"}, Terminal: true, Timeout: &ten}})
	if err == nil || !strings.Contains(err.Error(), "plugin[1]: timeout does not apply to a terminal plugin") {
		t.Errorf("%v", err)
	}
	if err := checkPlugins([]pluginEntry{{Name: "t", Program: []string{"x"}, Terminal: true}}); err != nil {
		t.Error(err)
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[[plugin]]\nname = \"t\"\nprogram = [\"x\"]\nterminal = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if c, err := readConfig(path); err != nil || len(c.Plugins) != 1 || !c.Plugins[0].Terminal {
		t.Errorf("%v %+v", err, c.Plugins)
	}
}

// The guard holds the user menu (opening it and running an entry), every plugin's action,
// Permissions and Owner too: each would act on what the plugin just put under the cursor.
func TestPluginMoveGuardMenuPluginsAttrs(t *testing.T) {
	const held = "A plugin just changed the panes; press again"
	noPause := false
	m, _, calls := menuModel(t, menuEntry{Title: "Show", Key: "x", Command: "cat %f", Pause: &noPause})
	now := goldenNow()
	m.keyClock = func() time.Time { return now }
	m = sendKeepingNotice(t, m, replyFor(t, m, `{"version":1,"focus":{"name":"b"}}`, false))

	// F2 50 ms after the move opens nothing; the entry's key 50 ms later runs nothing.
	now = now.Add(50 * time.Millisecond)
	next, _ := m.Update(press(tea.KeyF2))
	got := next.(model)
	if len(got.modals) != 0 || got.notice != held {
		t.Errorf("F2: modals %d, notice %q", len(got.modals), got.notice)
	}
	now = now.Add(50 * time.Millisecond)
	got = sendKeepingNotice(t, got, key('x'))
	if len(*calls) != 0 {
		t.Errorf("the entry ran: %d calls", len(*calls))
	}
	// Reached another way (a menu already open, say), the entry refuses itself.
	m.notice = ""
	if cmd := m.runMenuEntry(m.cfg.Menu[0]); cmd != nil {
		_ = cmd() // A notice's tick, or the run the guard is there to stop
	}
	if len(*calls) != 0 || m.notice != held {
		t.Errorf("runMenuEntry: %d calls, notice %q", len(*calls), m.notice)
	}
	// Permissions and Owner, by their actions and their own entry points.
	for _, name := range []string{"chmod", "chown"} {
		a, ok := m.actionNamed(name)
		if !ok {
			t.Fatalf("no action %s", name)
		}
		c := m
		c.notice = ""
		c.modals = nil
		_ = a.do(&c)
		if len(c.modals) != 0 || c.notice != held {
			t.Errorf("%s: modals %d, notice %q", name, len(c.modals), c.notice)
		}
	}
	for name, open := range map[string]func(*model) tea.Cmd{"chmodTargets": (*model).chmodTargets, "chownTargets": (*model).chownTargets} {
		c := m
		c.notice = ""
		c.modals = nil
		_ = open(&c)
		if len(c.modals) != 0 || c.notice != held {
			t.Errorf("%s: modals %d, notice %q", name, len(c.modals), c.notice)
		}
	}

	// Past the guard each goes: the menu opens and its entry runs, the dialogs open.
	now = now.Add(pluginMoveGuard)
	after := sendKeepingNotice(t, m, press(tea.KeyF2))
	if len(after.modals) != 1 {
		t.Fatalf("F2 after the guard: modals %d, notice %q", len(after.modals), after.notice)
	}
	sendKeepingNotice(t, after, key('x'))
	if len(*calls) != 1 || !slices.Contains((*calls)[0].args, "./b") {
		t.Errorf("the entry after the guard: %d calls", len(*calls))
	}
	for _, open := range []func(*model) tea.Cmd{(*model).chmodTargets, (*model).chownTargets} {
		c := m
		c.modals = nil
		_ = open(&c)
		if len(c.modals) != 1 {
			t.Errorf("dialog after the guard: modals %d, notice %q", len(c.modals), c.notice)
		}
	}
}

func TestPluginMoveGuardPluginAction(t *testing.T) {
	const held = "A plugin just changed the panes; press again"
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	t.Setenv(fakePluginEnv, "reply")
	t.Setenv(fakePluginText, `{"version":1}`)
	m := cursorTo(t, withPlugins(t, newTestModel(t, dir, dir), fakeConfig(t, pluginEntry{})), "a")
	now := goldenNow()
	m.keyClock = func() time.Time { return now }
	m = sendKeepingNotice(t, m, replyFor(t, m, `{"version":1,"focus":{"name":"b"}}`, false))
	now = now.Add(50 * time.Millisecond)
	next, _ := m.Update(alt('g'))
	if got := next.(model); len(got.jobs.list()) != 0 || got.notice != held {
		t.Errorf("Alt+G: jobs %d, notice %q", len(got.jobs.list()), got.notice)
	}
	direct := m
	if _ = direct.runPlugin(direct.cfg.Plugins[0]); len(direct.jobs.list()) != 0 || direct.notice != held {
		t.Errorf("runPlugin: jobs %d, notice %q", len(direct.jobs.list()), direct.notice)
	}
	now = now.Add(pluginMoveGuard)
	next, _ = m.Update(alt('g'))
	if got := next.(model); len(got.jobs.list()) != 1 {
		t.Errorf("Alt+G after the guard: jobs %d, notice %q, log %q", len(got.jobs.list()), got.notice, logText(got))
	}
}
