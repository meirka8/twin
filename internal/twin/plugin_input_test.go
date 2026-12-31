package twin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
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

// A plugin's focus, select and goto apply only if the user gave Twin no input since the
// request (model.inputs).

const pressedNote = "you pressed a key or clicked since the plugin started"

// repeated is k as a terminal that marks repeats sends it while it is held.
func repeated(k tea.KeyPressMsg) tea.KeyPressMsg { k.IsRepeat = true; return k }

// What counts as input, by message type; every message type of Bubble Tea is here, so that a
// new one is thought about.
func TestUserInputCounts(t *testing.T) {
	counts := []tea.Msg{press(tea.KeyEscape), key('a'), press(tea.KeyLeftShift), tea.MouseClickMsg{}, tea.MouseWheelMsg{}, tea.PasteMsg{}}
	not := []tea.Msg{repeated(key('a')), tea.KeyReleaseMsg{}, tea.MouseReleaseMsg{}, tea.MouseMotionMsg{}, tea.PasteStartMsg{}, tea.PasteEndMsg{},
		tea.FocusMsg{}, tea.BlurMsg{}, tea.WindowSizeMsg{}, tea.ForegroundColorMsg{}, tea.BackgroundColorMsg{}, tea.CursorColorMsg{},
		tea.ColorProfileMsg{}, tea.ClipboardMsg{}, tea.CursorPositionMsg{}, tea.EnvMsg{}, tea.KeyboardEnhancementsMsg{}, tea.ModeReportMsg{},
		tea.CapabilityMsg{}, tea.TerminalVersionMsg{}, tea.RawMsg{}, tea.QuitMsg{}, tea.SuspendMsg{}, tea.ResumeMsg{}, tea.InterruptMsg{},
		tea.BatchMsg{}, tea.ProgramStatusSupportMsg{}, probeMsg{}}
	known := map[string]bool{"KeyMsg": true, "MouseMsg": true} // Interfaces
	for i, msg := range append(slices.Clone(counts), not...) {
		known[reflect.TypeOf(msg).Name()] = true
		if want := i < len(counts); userInput(msg) != want {
			t.Errorf("%T %+v: input %v, want %v", msg, msg, !want, want)
		}
	}
	m := newTestModel(t, t.TempDir(), t.TempDir())
	was := m.inputs
	m = send(t, send(t, m, press(tea.KeyEscape)), tea.KeyReleaseMsg{})
	if m.inputs != was+1 {
		t.Errorf("%d counted for a key and its release", m.inputs-was)
	}

	path, _ := runtime.FuncForPC(reflect.ValueOf(tea.Quit).Pointer()).FileLine(reflect.ValueOf(tea.Quit).Pointer())
	if _, err := os.Stat(path); err != nil {
		t.Skipf("Bubble Tea's source is not here: %v", err) // Built with -trimpath
	}
	files, err := filepath.Glob(filepath.Join(filepath.Dir(path), "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	found := 0
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		parsed, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(parsed, func(n ast.Node) bool {
			if ts, ok := n.(*ast.TypeSpec); ok && ts.Name.IsExported() && strings.HasSuffix(ts.Name.Name, "Msg") && ts.Name.Name != "Msg" {
				if found++; !known[ts.Name.Name] {
					t.Errorf("tea.%s: is it the user's input? See userInput", ts.Name.Name)
				}
			}
			return true
		})
	}
	if found < 10 {
		t.Errorf("only %d message types found", found)
	}
}

// inputCase is a pane on dir (sub, a, b), the cursor on sub, the other on other, and a folder
// for the plugin to go to.
type inputCase struct {
	t                 *testing.T
	m                 model
	dir, other, there string
}

func newInputCase(t *testing.T) *inputCase {
	t.Helper()
	c := &inputCase{t: t, dir: realDir(t, t.TempDir()), other: realDir(t, t.TempDir()), there: realDir(t, t.TempDir())}
	mkdirs(t, c.dir, "sub")
	writeFiles(t, c.dir, "x", "a", "b")
	writeFiles(t, c.there, "x", "victim")
	c.m = cursorTo(t, newTestModel(t, c.dir, c.other), "sub")
	return c
}

// inputReplies are replies of each kind, and of two at once.
var inputReplies = map[string]string{
	"focus":       `"focus":{"name":"b"}`,
	"select":      `"select":{"names":["a","b"]}`,
	"goto":        `"goto":{"path":THERE,"name":"victim"}`,
	"goto, other": `"goto":{"pane":"other","path":THERE}`,
	"goto, both":  `"goto":[{"path":THERE,"name":"victim"},{"pane":"other","path":THERE}]`,
	"focus, goto": `"focus":{"name":"b"},"goto":{"pane":"other","path":THERE}`,
}

func (c *inputCase) reply(kind string, ran bool) pluginDoneMsg {
	c.t.Helper()
	return replyFor(c.t, c.m, `{"version":1,`+strings.ReplaceAll(inputReplies[kind], "THERE", strconv.Quote(c.there))+`}`, ran)
}

// dropped fails unless nothing the reply asked for happened, and the log says it was the
// user's input.
func (c *inputCase) dropped(what string, m model) {
	c.t.Helper()
	f, _ := m.leftPane.cursorFile()
	if m.leftPane.path != c.dir || m.rightPane.path != c.other || f.Name != "sub" || len(m.leftPane.selected) != 0 ||
		!m.pluginMoved.IsZero() || !strings.Contains(logText(m), pressedNote) {
		c.t.Errorf("%s: panes on %s and %s, cursor on %q, %d selected, log %q", what, m.leftPane.path, m.rightPane.path, f.Name, len(m.leftPane.selected), logText(m))
	}
}

// applied fails unless what the reply of kind asked for happened.
func (c *inputCase) applied(what, kind string, m model) {
	c.t.Helper()
	left, right, cursor, selected := c.dir, c.other, "sub", 0
	switch kind {
	case "focus":
		cursor = "b"
	case "select":
		selected = 2
	case "goto":
		left, cursor = c.there, "victim"
	case "goto, other":
		right = c.there
	case "goto, both":
		left, right, cursor = c.there, c.there, "victim"
	case "focus, goto":
		right, cursor = c.there, "b"
	}
	if f, _ := m.leftPane.cursorFile(); m.leftPane.path != left || m.rightPane.path != right || f.Name != cursor || len(m.leftPane.selected) != selected || logText(m) != "" {
		c.t.Errorf("%s: panes on %s and %s, cursor on %q, %d selected, log %q", what, m.leftPane.path, m.rightPane.path, f.Name, len(m.leftPane.selected), logText(m))
	}
}

// Anything the user did since the request drops the moves, though nothing it changed is left
// to see: for a job plugin, and for a terminal one in both programs. What is no input does not.
func TestPluginReplyAfterInput(t *testing.T) {
	enter := press(tea.KeyEnter)
	esc := press(tea.KeyEscape)
	dead := tea.Mouse{X: 2, Y: 25, Button: tea.MouseLeft} // The status line, of 28 lines
	for name, tt := range map[string]struct {
		msgs   []tea.Msg
		counts bool
	}{
		"nothing":              {nil, false},
		"a key":                {[]tea.Msg{esc}, true},
		"Tab and back":         {[]tea.Msg{press(tea.KeyTab), press(tea.KeyTab)}, true},
		"a dialog and back":    {[]tea.Msg{ctrl('p'), esc}, true},
		"into sub and back":    {[]tea.Msg{enter, press(tea.KeyHome), enter}, true},
		"selected and not":     {[]tea.Msg{press(tea.KeyInsert), press(tea.KeyUp), press(tea.KeyInsert), press(tea.KeyUp)}, true},
		"a click":              {[]tea.Msg{tea.MouseClickMsg(dead), tea.MouseReleaseMsg(dead)}, true},
		"the wheel":            {[]tea.Msg{tea.MouseWheelMsg{X: 2, Y: 25, Button: tea.MouseWheelDown}}, true},
		"a paste":              {[]tea.Msg{tea.PasteMsg{Content: ""}}, true},
		"a key let go of":      {[]tea.Msg{tea.KeyReleaseMsg{Code: 'g', Mod: tea.ModAlt}}, false},
		"a key held":           {[]tea.Msg{repeated(esc)}, false},
		"the pointer, a focus": {[]tea.Msg{tea.MouseMotionMsg{X: 3, Y: 3}, tea.MouseReleaseMsg(dead), tea.FocusMsg{}, tea.BlurMsg{}}, false},
	} {
		for kind := range inputReplies {
			for _, run := range []struct{ ran, window bool }{{false, false}, {true, false}, {true, true}} {
				c := newInputCase(t)
				c.m.onScreen.on = run.window
				msg := c.reply(kind, run.ran)
				m := c.m
				for _, in := range tt.msgs {
					m = send(t, m, in)
				}
				what := fmt.Sprintf("%s, %s, ran %v, window %v", name, kind, run.ran, run.window)
				if m = send(t, m, msg); tt.counts {
					c.dropped(what, m)
				} else {
					c.applied(what, kind, m)
				}
			}
		}
	}
	// A reload is no such move.
	c := newInputCase(t)
	msg := replyFor(t, c.m, `{"version":1,"reload":"active"}`, false)
	writeFiles(t, c.dir, "x", "made")
	if m := send(t, send(t, c.m, press(tea.KeyEscape)), msg); !strings.Contains(names(m.leftPane.files), "made") {
		t.Error("the reload did not apply")
	}
}

// A key while the panes are read again after a terminal plugin, and one while the folder of
// a goto is listed.
func TestPluginInputMeanwhile(t *testing.T) {
	for kind := range inputReplies {
		c := newInputCase(t)
		next, cmd := c.m.Update(c.reply(kind, true))
		relisted := ofType[pluginRelistedMsg](messages(cmd))
		if len(relisted) != 1 {
			t.Fatalf("%d relisted", len(relisted))
		}
		m := send(t, next.(model), press(tea.KeyEscape))
		c.dropped(kind+", during the relisting", send(t, m, relisted[0]))
	}
	for _, kind := range []string{"goto", "goto, other", "goto, both"} {
		c := newInputCase(t)
		next, cmd := c.m.Update(c.reply(kind, false))
		landing := messages(cmd)
		m := send(t, next.(model), press(tea.KeyEscape))
		for _, l := range landing {
			m = send(t, m, l)
		}
		c.dropped(kind+", during its listing", m)
	}
}

// The audit's case: the user pressed Enter on an archive that takes a while to read, or
// connects the pane to a server, and nothing shows it yet. The reply's goto is dropped, the
// archive or the server opens, and F8 has nothing of the plugin's to act on.
func TestPluginReplyWhileOpening(t *testing.T) {
	for _, run := range []struct{ ran, window bool }{{false, false}, {true, false}, {true, true}} {
		for _, what := range []string{"archive", "server"} {
			there := realDir(t, t.TempDir())
			writeFiles(t, there, "x", "victim")
			var m model
			var keys []tea.Msg
			if what == "archive" {
				dir := realDir(t, t.TempDir())
				if err := os.WriteFile(filepath.Join(dir, "z.zip"), makeZip(t, zipSpec{name: "f", body: "x"}), 0o600); err != nil {
					t.Fatal(err)
				}
				m = cursorTo(t, newTestModel(t, dir, dir), "z.zip")
			} else {
				m, _, _ = connectModel(t, "", "")
				keys = []tea.Msg{alt('s')}
				for _, r := range "fakehost" {
					keys = append(keys, key(r))
				}
			}
			m.onScreen.on = run.window
			msg := replyFor(t, m, `{"version":1,"goto":{"path":`+strconv.Quote(there)+`,"name":"victim"}}`, run.ran)
			for _, k := range keys {
				m = send(t, m, k)
			}
			next, opening := m.Update(press(tea.KeyEnter)) // Slow: it has not run yet
			m = next.(model)
			if what == "server" {
				m = send(t, m, press(tea.KeyEscape)) // The dialog closed, it goes on connecting
			}
			if m.leftPane.pending != 0 || len(m.modals) != 0 {
				t.Fatalf("%s: pending %d, %d dialogs", what, m.leftPane.pending, len(m.modals))
			}
			m = send(t, m, msg)
			if !m.pluginMoved.IsZero() || !strings.Contains(logText(m), "the active pane stayed where it is: "+pressedNote) {
				t.Errorf("%s, %+v: on %s, log %q", what, run, m.leftPane.path, logText(m))
			}
			for _, l := range messages(opening) {
				m = send(t, m, l)
			}
			_, archive := m.leftPane.source.(*archiveSource)
			if !archive && !isSFTP(m.leftPane.source) {
				t.Errorf("%s, %+v: it did not open: on %T %s, log %q", what, run, m.leftPane.source, m.leftPane.path, logText(m))
			}
			send(t, m, trashKey)
			if got := dirNames(t, there); !slices.Equal(got, []string{"victim"}) {
				t.Errorf("%s, %+v: the plugin's folder has %q", what, run, got)
			}
		}
	}
}

// The same through a session's own input, while the plugin runs in its terminal.
func TestSessionPluginInput(t *testing.T) {
	dead := tea.Mouse{X: 2, Y: 28, Button: tea.MouseLeft} // The status line, of 30 lines
	for name, tt := range map[string]struct {
		msgs   []tea.Msg
		counts bool
	}{
		"a click":          {[]tea.Msg{tea.MouseClickMsg(dead), tea.MouseReleaseMsg(dead)}, true},
		"the wheel":        {[]tea.Msg{tea.MouseWheelMsg{X: 2, Y: 28, Button: tea.MouseWheelDown}}, true},
		"Tab and back":     {[]tea.Msg{press(tea.KeyTab), press(tea.KeyTab)}, true},
		"held, moved over": {[]tea.Msg{repeated(alt('g')), tea.MouseMotionMsg{X: 3, Y: 3}, tea.MouseReleaseMsg(dead)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHostedLab(t)
			dir, other, there := realDir(t, t.TempDir()), realDir(t, t.TempDir()), realDir(t, t.TempDir())
			writeFiles(t, dir, "x", "a.txt", "z.txt")
			writeFiles(t, there, "x", "victim")
			reply := `{"version":1,"focus":{"name":"a.txt"},"goto":{"pane":"other","path":` + strconv.Quote(there) + `}}`
			s := pluginSession(t, l, "pty", dir, other, "termwait", reply, func(m *model) {
				if !tt.counts { // The key held would run the plugin again
					m.cfg.Keys = map[string][]string{}
				}
			})
			sendOK(t, s, alt('g'))
			l.next("program")
			if !tt.counts {
				inspect(t, s, func(m *model) { delete(m.keymap, "alt+g") })
			}
			for _, msg := range tt.msgs {
				sendOK(t, s, msg)
			}
			inspect(t, s, func(*model) {})
			l.typeKeys("\n")
			l.next("terminal")
			if tt.counts {
				waitLog(t, s, pressedNote)
			}
			waitIdle(t, s)
			inspect(t, s, func(m *model) {
				f, _ := m.leftPane.cursorFile()
				if moved := m.rightPane.path == there && f.Name == "a.txt"; moved == tt.counts || tt.counts && (m.rightPane.path != other || f.Name != "z.txt") {
					t.Errorf("other pane on %s, cursor on %q, log %q", m.rightPane.path, f.Name, sessionLog(m))
				}
			})
		})
	}
}

// A listing that does not come does not hold the reread after a program for ever: the pane is
// asked again, unless it is on its way to another folder.
func TestPaneRereadGivesUp(t *testing.T) {
	dir := realDir(t, t.TempDir())
	for _, leaving := range []bool{false, true} {
		m := newTestModel(t, dir, dir)
		tickAtOnce(&m)
		now := goldenNow()
		m.keyClock = func() time.Time { return now }
		to := dir
		if leaving {
			to = "/"
		}
		m.leftPane.ask(localFS{}, to)
		seq := m.leftPane.loadSeq
		again := ofType[paneRereadMsg](messages(m.rereadCmd(&m.leftPane)))
		if len(again) != 1 || len(ofType[paneRereadMsg](messages(again[0].apply(&m)))) != 1 {
			t.Fatal("not waited for")
		}
		now = now.Add(pluginHoldMax)
		cmd := again[0].apply(&m)
		if asked := m.leftPane.loadSeq == seq+1; asked == leaving || len(ofType[paneRereadMsg](messages(cmd))) != 0 {
			t.Errorf("leaving %v: asked again %v", leaving, asked)
		}
	}
}

// fakePluginOther is the folder of "termtwin"'s other pane.
const fakePluginOther = "TWIN_FAKE_PLUGIN_OTHER"

// twinSeen is what "termtwin" ended with.
type twinSeen struct {
	Cursor, Left, Right, Log string
	Selected                 []string
	Inputs                   uint64
}

// fakeTerminalTwin is Twin on its own terminal, with the plugin fakePluginProg on Alt+G: it
// is given that key, and once the plugin has run and its reply was dealt with (the other
// pane moved, or the log has a line) it writes what it shows to fakePluginLog + ".host".
func fakeTerminalTwin() int {
	time.AfterFunc(20*time.Second, func() { os.Exit(97) })
	if err := os.Setenv(fakePluginEnv, "termwait"); err != nil { // What the plugin it runs is
		return 7
	}
	dir, _ := os.Getwd()
	other := os.Getenv(fakePluginOther)
	c := config{Plugins: []pluginEntry{{Name: "fake", Title: "Fake", Program: []string{os.Getenv(fakePluginProg)}, Terminal: true}},
		Keys: map[string][]string{"plugin.fake": {"alt+g"}}}
	actions, err := c.actions()
	if err != nil {
		return 6
	}
	// As in twin-fm: the terminal is this process's own, not that of whoever runs the tests.
	execPlugin = func(c tea.ExecCommand, fn tea.ExecCallback) tea.Cmd { return tea.Exec(c, fn) }
	pluginFlush = flushInput
	m := newModel(dir, other)
	m.setConfig(c, actions)
	p := tea.NewProgram(m, tea.WithInput(os.Stdin), tea.WithOutput(os.Stdout))
	ended := make(chan error, 1)
	go func() { _, err := p.Run(); ended <- err }()
	until := func(cond func(m *model) bool) {
		for ok := false; !ok; time.Sleep(10 * time.Millisecond) {
			done := make(chan struct{})
			p.Send(probeMsg{f: func(m *model) tea.Cmd { ok = cond(m); return nil }, done: done})
			<-done
		}
	}
	until(func(m *model) bool {
		return m.width > 0 && m.leftPane.shownSeq >= 0 && m.leftPane.pending == 0 && m.rightPane.shownSeq >= 0
	})
	p.Send(alt('g'))
	var seen twinSeen
	until(func(m *model) bool {
		f, _ := m.leftPane.cursorFile()
		seen = twinSeen{Cursor: f.Name, Left: m.leftPane.path, Right: m.rightPane.path, Log: logText(*m), Selected: shownSelected(m.leftPane), Inputs: m.inputs}
		return m.rightPane.path != other || len(m.errLog) > 0
	})
	b, _ := json.Marshal(seen)
	if err := os.WriteFile(os.Getenv(fakePluginLog)+".host", b, 0o600); err != nil {
		return 5
	}
	p.Quit()
	if err := <-ended; err != nil {
		return 4
	}
	return 0
}

// twin-fm whole, in a real terminal: a terminal plugin's moves apply, since what was typed
// while it had the terminal never reaches Twin, and Bubble Tea makes up no key as it comes back.
func TestTerminalPluginInTwin(t *testing.T) {
	ptm, pts := openPTY(t)
	if err := unix.IoctlSetWinsize(int(pts.Fd()), unix.TIOCSWINSZ, &unix.Winsize{Row: 30, Col: 100}); err != nil {
		t.Fatal(err)
	}
	dir, other, there := realDir(t, t.TempDir()), realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a", "b")
	log := filepath.Join(t.TempDir(), "seen.json")
	exe, _ := os.Executable()
	host := exec.Command(exe)
	host.Dir = dir
	host.Env = append(os.Environ(), "TERM=xterm-256color", fakePluginEnv+"=termtwin", fakePluginLog+"="+log, fakePluginProg+"="+fakePluginProgram(t), fakePluginOther+"="+other,
		fakePluginText+`={"version":1,"focus":{"name":"b"},"select":{"names":["a"]},"goto":{"pane":"other","path":`+strconv.Quote(there)+`}}`)
	host.Stdin, host.Stdout, host.Stderr = pts, pts, pts
	host.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true}
	if err := host.Start(); err != nil {
		t.Fatal(err)
	}
	pts.Close()
	var screen []byte
	typed := false
	buf := make([]byte, 4096)
	for { // Until Twin closed the terminal
		n, err := ptm.Read(buf)
		screen = append(screen, buf[:n]...)
		if !typed && bytes.Contains(screen, []byte("on the terminal")) {
			typed = true
			if _, err := ptm.Write([]byte("\nxx\x1b[B")); err != nil { // For the plugin, and more than it reads
				t.Error(err)
			}
		}
		if err != nil {
			break
		}
	}
	if err := host.Wait(); err != nil {
		t.Fatalf("%v; typed %v; the screen ends %q", err, typed, screen[max(len(screen)-3000, 0):])
	}
	var seen twinSeen
	if err := json.Unmarshal([]byte(readFile(t, log+".host")), &seen); err != nil {
		t.Fatal(err)
	}
	if want := (twinSeen{Cursor: "b", Left: dir, Right: there, Selected: []string{"a"}, Inputs: 1}); !reflect.DeepEqual(seen, want) {
		t.Errorf("ended with %+v, want %+v", seen, want)
	}
	if !typed {
		t.Error("the plugin showed nothing on the terminal")
	}
}
