package twin

import (
	"context"
	"errors"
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
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
)

// probeMsg runs f on a session's model, on its loop, and closes done.
type probeMsg struct {
	f    func(m *model) tea.Cmd
	done chan struct{}
}

func (p probeMsg) apply(m *model) tea.Cmd {
	defer close(p.done)
	return p.f(m)
}

// inspect runs f on s's model, on its loop, and waits for it.
func inspect(t *testing.T, s *Session, f func(m *model)) {
	t.Helper()
	act(t, s, func(m *model) tea.Cmd { f(m); return nil })
}

// act is inspect with f's command run by the session.
func act(t *testing.T, s *Session, f func(m *model) tea.Cmd) {
	t.Helper()
	done := make(chan struct{})
	if !s.enqueue(probeMsg{f: f, done: done}) {
		t.Fatal("the session has ended")
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("the session's loop did not run the probe in 10 s")
	}
}

// waitIdle waits until s has no message queued or being handled and no command running.
func waitIdle(t *testing.T, s *Session) {
	t.Helper()
	waitIdleFor(t, s, 10*time.Second)
}

// waitIdleFor is waitIdle with its own limit, for work that is slow under the race detector.
func waitIdleFor(t *testing.T, s *Session, limit time.Duration) {
	t.Helper()
	idle := make(chan struct{})
	go func() {
		s.mu.Lock()
		for !s.ended && (s.busy || s.inFlight > 0 || len(s.queue) > 0) {
			s.cond.Wait()
		}
		s.mu.Unlock()
		close(idle)
	}()
	select {
	case <-idle:
	case <-time.After(limit):
		t.Fatalf("the session did not settle in %v", limit)
	}
}

// waiter is a Wake that a test waits on.
type waiter struct {
	ch    chan struct{}
	count atomic.Int64
}

func newWaiter() *waiter { return &waiter{ch: make(chan struct{}, 1)} }

func (w *waiter) wake() {
	w.count.Add(1)
	select {
	case w.ch <- struct{}{}:
	default:
	}
}

// waitFor waits until cond holds on s's model, looking again each time the frame changes.
func waitFor(t *testing.T, s *Session, w *waiter, what string, cond func(m *model) bool) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for {
		var ok bool
		inspect(t, s, func(m *model) { ok = cond(m) })
		if ok {
			return
		}
		select {
		case <-w.ch:
		case <-deadline:
			t.Fatalf("waiting for %s: not in 10 s", what)
		}
	}
}

// mustStart starts a session on m, closed at the end of the test.
func mustStart(t *testing.T, m model, opts SessionOptions) *Session {
	t.Helper()
	return mustStartWith(t, m, opts, nil)
}

// mustStartWith is mustStart with the tests' terminal seam.
func mustStartWith(t *testing.T, m model, opts SessionOptions, terminal func(tea.ExecCommand) error) *Session {
	t.Helper()
	s, err := startSessionWith(m, opts, terminal)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.Close(5 * time.Second)
		freeHost()
	})
	return s
}

// freeHost gives the process's host back after a test, even one a session kept (stuck),
// and lets later tests take over the terminal again (sessionsRan).
func freeHost() {
	activeHost.Store(nil)
	sessionsRan.Store(false)
}

// fixtureSession is a session on fixtureHome, as goldenModel's model, on a width×height
// window, settled.
func fixtureSession(t *testing.T, width, height int, opts SessionOptions) *Session {
	t.Helper()
	m := newModel("/home/user/projects", "/home/user/backup")
	m.now = goldenNow
	src := fixtureHome()
	m.leftPane = newPane(0, src, "/home/user/projects")
	m.leftPane.active = true
	m.rightPane = newPane(1, src, "/home/user/backup")
	s := mustStart(t, m, opts)
	sendOK(t, s, tea.WindowSizeMsg{Width: width, Height: height})
	waitIdle(t, s)
	return s
}

func sendOK(t *testing.T, s *Session, msg tea.Msg) {
	t.Helper()
	if err := s.Send(msg); err != nil {
		t.Fatal(err)
	}
}

// nameLog records names from several goroutines.
type nameLog struct {
	mu    sync.Mutex
	names []string
}

func (r *nameLog) add(name string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.names = append(r.names, name)
}

func (r *nameLog) list() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.names)
}

// recordMsg records its name when Update applies it.
type recordMsg struct {
	rec  *nameLog
	name string
}

func (msg recordMsg) apply(*model) tea.Cmd {
	msg.rec.add(msg.name)
	return nil
}

func (r *nameLog) cmd(name string) tea.Cmd {
	return func() tea.Msg { return recordMsg{rec: r, name: name} }
}

func rawCmd(s string) tea.Cmd { return func() tea.Msg { return tea.RawMsg{Msg: s} } }

// A batch, nested batches, a tick, Every and a sequence all reach Update, the sequence in
// order; none of their containers does.
func TestSessionBatchesAndTicks(t *testing.T) {
	s := fixtureSession(t, 80, 24, SessionOptions{})
	rec := &nameLog{}
	s.start(tea.Batch(
		rec.cmd("a"),
		tea.Tick(time.Millisecond, func(time.Time) tea.Msg { return recordMsg{rec: rec, name: "tick"} }),
		tea.Every(time.Millisecond, func(time.Time) tea.Msg { return recordMsg{rec: rec, name: "every"} }),
		tea.Batch(rec.cmd("b"), tea.Batch(rec.cmd("c"), nil)),
		tea.Sequence(rec.cmd("s1"), tea.Batch(rec.cmd("s2a"), rec.cmd("s2b")), rec.cmd("s3"), tea.Sequence(rec.cmd("s4"), rec.cmd("s5"))),
	))
	waitIdle(t, s)
	got := rec.list()
	if want := []string{"a", "b", "c", "every", "s1", "s2a", "s2b", "s3", "s4", "s5", "tick"}; !slices.Equal(slices.Sorted(slices.Values(got)), want) {
		t.Fatalf("Update got %q, want %q", got, want)
	}
	var seq []string
	for _, n := range got {
		if strings.HasPrefix(n, "s") {
			seq = append(seq, n)
		}
	}
	// The batch inside the sequence ends before the next command: its two in any order.
	if i := slices.Index(seq, "s1"); i != 0 || slices.Index(seq, "s3") != 3 || !slices.Equal(seq[4:], []string{"s4", "s5"}) {
		t.Errorf("the sequence ran as %q", seq)
	}
}

// The frame is published once settled; Seq holds when nothing changed and grows, with a
// Wake, when the screen changes.
func TestSessionFrameSeq(t *testing.T) {
	w := newWaiter()
	s := fixtureSession(t, 80, 24, SessionOptions{Wake: w.wake})
	f := s.Frame()
	if f.Seq == 0 || f.W != 80 || f.H != 24 || !strings.Contains(f.Text, "projects") {
		t.Fatalf("first frame %d (%dx%d): %q", f.Seq, f.W, f.H, f.Text)
	}
	woke := w.count.Load()
	if woke == 0 {
		t.Fatal("no Wake for the first frame")
	}
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	waitIdle(t, s)
	if g := s.Frame(); g.Seq != f.Seq || w.count.Load() != woke {
		t.Errorf("the same screen made frame %d (was %d) and %d wakes (was %d)", g.Seq, f.Seq, w.count.Load(), woke)
	}
	sendOK(t, s, press(tea.KeyEnd))
	waitIdle(t, s)
	if g := s.Frame(); g.Seq <= f.Seq || g.Text == f.Text || w.count.Load() <= woke {
		t.Errorf("a moved cursor left frame %d (was %d), %d wakes (was %d)", g.Seq, f.Seq, w.count.Load(), woke)
	}
}

// Send takes the host's input only; and nothing once the session has ended.
func TestSessionSendRefusesForeign(t *testing.T) {
	s := fixtureSession(t, 80, 24, SessionOptions{})
	for _, msg := range []tea.Msg{tea.QuitMsg{}, tea.KeyReleaseMsg{Code: 'a'}, recordMsg{rec: &nameLog{}}, tea.BatchMsg{}, tea.RawMsg{Msg: "x"}, nil} {
		if err := s.Send(msg); err == nil {
			t.Errorf("Send took %T", msg)
		}
	}
	for _, msg := range []tea.Msg{key('x'), tea.PasteMsg{Content: "x"}, tea.MouseClickMsg{}, tea.MouseReleaseMsg{}, tea.MouseWheelMsg{},
		tea.MouseMotionMsg{}, tea.WindowSizeMsg{Width: 80, Height: 24}, tea.BackgroundColorMsg{}, tea.ColorProfileMsg{}} {
		sendOK(t, s, msg)
	}
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if err := s.Send(key('x')); !errors.Is(err, ErrSessionEnded) {
		t.Errorf("Send after Close: %v", err)
	}
}

// A bubbletea message the session does not run is an error in the log.
func TestSessionUnknownMessage(t *testing.T) {
	s := fixtureSession(t, 80, 24, SessionOptions{})
	s.start(func() tea.Msg { return tea.SetClipboard("x")() })
	s.start(func() tea.Msg { return tea.RequestWindowSize() })
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		var got []string
		for _, e := range m.errLog {
			got = append(got, e.text)
		}
		slices.Sort(got)
		if len(got) != 2 || !strings.Contains(got[0], "tea.setClipboardMsg") || !strings.Contains(got[1], "tea.windowSizeMsg") {
			t.Errorf("the log has %q", got)
		}
	})
}

// teaCalls are the bubbletea functions Twin's code may use, with the files it may use them
// in (none: anywhere) and why a Session runs Twin all the same.
var teaCalls = map[string]struct {
	files []string
	why   string
}{
	"Batch":                  {nil, "a BatchMsg's commands start on their own goroutines (Session.handOn)"},
	"Tick":                   {nil, "a timer is a plain command"},
	"Quit":                   {nil, "QuitMsg ends the session's loop"},
	"Exec":                   {[]string{"edit.go", "plugin_terminal.go"}, "execProcess and execPlugin, which programInTerminal and pluginInTerminal never call in a session"},
	"SetClipboard":           {[]string{"commands.go"}, "copyToClipboardCmd's OSC 52, which a session never reaches (the host's Clipboard)"},
	"RequestBackgroundColor": {[]string{"model.go"}, "Init's; a session starts with initCmd(nil), the host sends the colours"},
	"NewProgram":             {[]string{"main.go"}, "twin-fm's runTwin"},
	"WithContext":            {[]string{"main.go"}, "twin-fm's runTwin"},
	"NewView":                {[]string{"view.go"}, "View, which only tea.Program calls; a session renders"},
}

// seamCalls are the functions that only their seam calls: function → the one caller.
var seamCalls = map[string]string{"execProcess": "programInTerminal", "execPlugin": "pluginInTerminal"}

// Every bubbletea function Twin's code uses is one a Session handles: a new tea.Exec,
// tea.SetClipboard, tea.Request*, tea.Raw... fails here until it has a seam (and a place
// in teaCalls); and execProcess and execPlugin are called only through their seams.
func TestTeaCallsAllowlisted(t *testing.T) {
	pc := reflect.ValueOf(tea.Batch).Pointer()
	file, _ := runtime.FuncForPC(pc).FileLine(pc)
	teaDir := filepath.Dir(file)
	funcs := map[string]bool{}
	fset := token.NewFileSet()
	names, err := filepath.Glob(filepath.Join(teaDir, "*.go"))
	if err != nil || len(names) == 0 {
		t.Fatalf("bubbletea's source is not at %s: %v", teaDir, err)
	}
	for _, name := range names {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && fd.Name.IsExported() {
				funcs[fd.Name.Name] = true
			}
		}
	}
	if !funcs["Batch"] || !funcs["Exec"] || !funcs["SetClipboard"] {
		t.Fatalf("bubbletea's functions not found in %s: %v", teaDir, funcs)
	}
	ours, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	used := map[string]bool{}
	usedIn := map[string]bool{} // "Fn file"
	for _, name := range ours {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		alias := ""
		for _, imp := range f.Imports {
			if path, _ := strconv.Unquote(imp.Path.Value); path == teaPkg {
				alias = "tea"
				if imp.Name != nil {
					alias = imp.Name.Name
				}
			}
		}
		for _, d := range f.Decls {
			fd, ok := d.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); ok && seamCalls[id.Name] != "" && seamCalls[id.Name] != fd.Name.Name {
					t.Errorf("%s: %s is called outside %s, so a Session would not refuse the program", fset.Position(call.Pos()), id.Name, seamCalls[id.Name])
				}
				return true
			})
		}
		if alias == "" {
			continue
		}
		ast.Inspect(f, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			if x, ok := sel.X.(*ast.Ident); !ok || x.Name != alias || !funcs[sel.Sel.Name] {
				return true
			}
			fn := sel.Sel.Name
			used[fn] = true
			usedIn[fn+" "+name] = true
			allowed, ok := teaCalls[fn]
			switch {
			case !ok:
				t.Errorf("%s: tea.%s is not in teaCalls: give it a seam a Session fills (session.go), then list it", fset.Position(sel.Pos()), fn)
			case allowed.files != nil && !slices.Contains(allowed.files, name):
				t.Errorf("%s: tea.%s is allowed only in %v (%s)", fset.Position(sel.Pos()), fn, allowed.files, allowed.why)
			}
			return true
		})
	}
	for fn, allowed := range teaCalls {
		if !used[fn] {
			t.Errorf("teaCalls lists tea.%s, which no file uses any more", fn)
		}
		for _, file := range allowed.files {
			if !usedIn[fn+" "+file] {
				t.Errorf("teaCalls allows tea.%s in %s, which does not use it any more", fn, file)
			}
		}
	}
}

// Copy Path goes to the host's clipboard; its failure is reported.
func TestSessionClipboardSeam(t *testing.T) {
	rec := &nameLog{}
	s := fixtureSession(t, 80, 24, SessionOptions{Clipboard: func(text string) error { rec.add(text); return nil }})
	sendOK(t, s, press(tea.KeyEnd))
	sendOK(t, s, alt('p'))
	waitIdle(t, s)
	if got := rec.list(); len(got) != 1 || !strings.HasPrefix(got[0], "/home/user/projects/") {
		t.Errorf("the clipboard got %q", got)
	}
	inspect(t, s, func(m *model) {
		if len(m.errLog) != 0 {
			t.Errorf("the log has %v", m.errLog)
		}
	})
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}

	s = fixtureSession(t, 80, 24, SessionOptions{Clipboard: func(string) error { return errors.New("no clipboard here") }})
	sendOK(t, s, alt('p'))
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		if len(m.errLog) != 1 || m.errLog[0].text != "copying to the clipboard: no clipboard here" {
			t.Errorf("the log has %v", m.errLog)
		}
	})
}

// The Kitty protocol's bytes reach Graphics in order, each before Update sees its message,
// and the goodbye goes there at Close.
func TestSessionGraphicsOrder(t *testing.T) {
	rec := &nameLog{}
	s := fixtureSession(t, 80, 24, SessionOptions{Graphics: func(b []byte) { rec.add("g:" + string(b)) }})
	s.start(tea.Sequence(rawCmd("1"), rec.cmd("r1"), rawCmd("2"), rec.cmd("r2"), rawCmd("3")))
	waitIdle(t, s)
	if got := rec.list(); !slices.Equal(got, []string{"g:1", "r1", "g:2", "r2", "g:3"}) {
		t.Errorf("got %q", got)
	}

	// A picture no longer shown is deleted through a kittyWrite, which Update then sees.
	inspect(t, s, func(m *model) { m.kitty.sent = map[uint32]*kittyImage{7: {}} })
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		if m.kitty.writing || len(m.kitty.sent) != 0 {
			t.Errorf("Update did not see the write: %+v", m.kitty)
		}
	})
	if got := rec.list(); got[len(got)-1] != "g:"+kittyDelete(7, false) {
		t.Errorf("got %q", got)
	}

	inspect(t, s, func(m *model) { m.kitty.writing, m.kitty.queued = true, []uint32{9} })
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if got := rec.list(); got[len(got)-1] != "g:"+kittyDelete(9, false) {
		t.Errorf("no goodbye: %q", got)
	}
}

// Edit, the shell and a terminal plugin are refused without a terminal, through the log,
// and go to the tests' terminal seam with one.
func TestSessionTerminalRefused(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a.txt")
	t.Setenv("VISUAL", "/bin/true")
	t.Setenv("SHELL", "/bin/sh")
	start := func(terminal func(tea.ExecCommand) error) *Session {
		s := mustStartWith(t, newModel(dir, dir), SessionOptions{}, terminal)
		sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
		waitIdle(t, s) // The listing is in
		sendOK(t, s, press(tea.KeyEnd))
		waitIdle(t, s)
		return s
	}
	s := start(nil)
	sendOK(t, s, press(tea.KeyF4))
	waitIdle(t, s)
	sendOK(t, s, ctrl('o'))
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		if len(m.errLog) != 2 {
			t.Errorf("the log has %v", m.errLog)
			return
		}
		for i, prefix := range []string{"Edit a.txt: ", "Shell: "} {
			if text := m.errLog[i].text; !strings.HasPrefix(text, prefix) || !strings.HasSuffix(text, errNeedsTerminal.Error()) {
				t.Errorf("log line %d: %q", i, text)
			}
		}
	})
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}

	rec := &nameLog{}
	s = start(func(c tea.ExecCommand) error {
		if x, ok := c.(*flushingExec); ok {
			rec.add(strings.Join(x.Args, " "))
		}
		return nil
	})
	sendOK(t, s, press(tea.KeyF4))
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		if len(m.errLog) != 0 {
			t.Errorf("the log has %v", m.errLog)
		}
	})
	if got := rec.list(); !slices.Equal(got, []string{"/bin/true " + filepath.Join(dir, "a.txt")}) {
		t.Errorf("the host's terminal ran %q", got)
	}
}

// pausedSessionCopy starts a copy of a file of a few chunks from src to dst in s's job manager
// and returns once it is paused after its first chunk: it runs until cancelled.
func pausedSessionCopy(t *testing.T, s *Session, src, dst string) {
	t.Helper()
	writeFiles(t, src, strings.Repeat("x", 3*copyChunk+5), "big")
	release, reached, paused := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var once, pausedOnce sync.Once
	var jobID atomic.Int64
	jm := s.first.jobs
	spec := hook(transferJobTo(localFS{}, cleanBatch(fileNamed(t, src, "big")), localFS{}, dst, fileID{}, "", false, copyOptions{}), func(p progress) progress {
		return &hooked{progress: p,
			onBytes: func(int64) {
				once.Do(func() {
					close(reached)
					<-release
				})
			},
			onWait: func(int64) {
				for _, in := range jm.list() {
					if in.id == int(jobID.Load()) && in.state == jobPaused {
						pausedOnce.Do(func() { close(paused) })
					}
				}
			},
		}
	})
	j, run := jm.add(spec)
	jobID.Store(int64(j.id))
	s.start(run)
	s.start(jm.listen())
	for _, ch := range []chan struct{}{reached, paused} {
		select {
		case <-ch:
		case <-time.After(10 * time.Second):
			t.Fatal("the copy did not get there in 10 s")
		}
		if ch == reached {
			jm.pause(j.id)
			close(release)
		}
	}
}

// RequestQuit while a job runs asks, as the key does; yes ends the loop, and Close cancels
// the copy, which leaves nothing behind.
func TestSessionQuitAsksWithJobs(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	w := newWaiter()
	var now atomic.Int64
	now.Store(goldenTime.UnixNano())
	m := newModel(src, dst)
	m.keyClock = func() time.Time { return time.Unix(0, now.Load()) }
	s := mustStart(t, m, SessionOptions{Wake: w.wake})
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	pausedSessionCopy(t, s, src, dst)
	s.RequestQuit()
	// The frame is published after the message that changed it: wait for it, not the model.
	waitFor(t, s, w, "the question", func(m *model) bool {
		return len(m.modals) == 1 && strings.Contains(s.Frame().Text, "1 job")
	})
	select {
	case <-s.Done():
		t.Fatal("the loop ended before the answer")
	default:
	}
	now.Add(int64(time.Second)) // A pause after the question came up: yes counts
	sendOK(t, s, key('y'))
	waitClosed(t, s.Done(), "the quit")
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if running, queued := s.first.jobs.counts(); running+queued != 0 {
		t.Errorf("%d jobs running, %d queued after Close", running, queued)
	}
	assertNoTemporaryFiles(t, dst)
	if _, err := os.Lstat(filepath.Join(dst, "big")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the cancelled copy left big: %v", err)
	}
}

// Close saves the state as twin-fm does (the right pane's folder, favorites never saved),
// cancels a running copy, which leaves no temporary file, and closes the SFTP registry.
func TestSessionCloseSaves(t *testing.T) {
	right := t.TempDir()
	if err := os.Mkdir(filepath.Join(right, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, stateDir := startIn(t, "", `{"right_dir": "`+right+`"}`)
	m, err := loadModel(terminalEnv{})
	if err != nil {
		t.Fatal(err)
	}
	w := newWaiter()
	s := mustStart(t, m, SessionOptions{Wake: w.wake})
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	waitFor(t, s, w, "the right pane", func(m *model) bool { return m.rightPane.path == right && len(m.rightPane.files) == 2 })
	for _, k := range []tea.Msg{press(tea.KeyTab), press(tea.KeyDown), press(tea.KeyEnter)} {
		sendOK(t, s, k)
	}
	waitFor(t, s, w, "sub", func(m *model) bool { return m.rightPane.path == filepath.Join(right, "sub") })
	inspect(t, s, func(m *model) { m.favorites, m.favoritesSave = []string{"/fav"}, nextSave() })
	src, dst := t.TempDir(), t.TempDir()
	pausedSessionCopy(t, s, src, dst)

	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	st, err := readState(filepath.Join(stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if st.RightDir != filepath.Join(right, "sub") || !slices.Equal(st.Favorites, []string{"/fav"}) {
		t.Errorf("state: right %q, favorites %q", st.RightDir, st.Favorites)
	}
	assertNoTemporaryFiles(t, dst)
	reg := s.first.sftp
	reg.mu.Lock()
	closed := reg.closed
	reg.mu.Unlock()
	if !closed {
		t.Error("the SFTP registry is open")
	}
	if activeHost.Load() != nil {
		t.Error("the host's seams are still installed")
	}
}

// One Session at a time in a process; another may start once it is closed.
func TestSessionOnePerProcess(t *testing.T) {
	cwd, _ := startIn(t, "", "")
	s := mustStart(t, newModel(cwd, cwd), SessionOptions{})
	if _, err := startSession(newModel(cwd, cwd), SessionOptions{}); !errors.Is(err, ErrSessionOpen) {
		t.Errorf("a second session: %v", err)
	}
	if _, err := NewSession(SessionOptions{}); !errors.Is(err, ErrSessionOpen) {
		t.Errorf("a second NewSession: %v", err)
	}
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	w := newWaiter()
	s, err := NewSession(SessionOptions{Wake: w.wake})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = s.Close(5 * time.Second)
		freeHost()
	})
	if err := s.Send(tea.WindowSizeMsg{Width: 80, Height: 24}); err != nil {
		t.Fatal(err)
	}
	// Watching started: Close stops it (no watcher outlives the session).
	waitFor(t, s, w, "the panes and the watcher", func(m *model) bool {
		return m.leftPane.path == cwd && m.watcher != nil && strings.Contains(s.Frame().Text, "..")
	})
	inspect(t, s, func(m *model) {
		if m.profile != colorprofile.TrueColor || m.env != (terminalEnv{}) {
			t.Errorf("profile %v, env %+v", m.profile, m.env)
		}
	})
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
}

// sessionScreen is f as frame (golden_test.go) cuts a screen: plain text, lines past the
// height and cells past the width cut, spaces at the end of a line dropped.
func sessionScreen(f Frame) string {
	lines := strings.Split(ansi.Strip(f.Text), "\n")
	if f.H > 0 && len(lines) > f.H {
		lines = lines[:f.H]
	}
	var b strings.Builder
	for _, line := range lines {
		if f.W > 0 {
			line = ansi.Truncate(line, f.W, "")
		}
		b.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	return b.String()
}

// The session drives the golden flows to the frames send gives.
func TestSessionGoldenParity(t *testing.T) {
	for _, tt := range []struct {
		name string
		keys []tea.Msg
	}{
		{"startup", nil},
		{"palette_query", []tea.Msg{press(tea.KeyF9), key('c'), key('o'), key('p')}},
		{"help", []tea.Msg{press(tea.KeyF1)}},
		{"quick_search", []tea.Msg{key('g'), key('o')}},
		{"right_pane_active", []tea.Msg{press(tea.KeyTab), press(tea.KeyDown)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			want, err := os.ReadFile(filepath.Join("testdata", "TestGolden", tt.name+".golden"))
			if err != nil {
				t.Fatal(err)
			}
			s := fixtureSession(t, 80, 24, SessionOptions{})
			for _, k := range tt.keys {
				sendOK(t, s, k)
				waitIdle(t, s) // As send: each key's commands end before the next key
			}
			f := s.Frame()
			if got := sessionScreen(f); got != string(want) {
				t.Errorf("the session's frame:\n%s\nthe golden one:\n%s", got, want)
			}
		})
	}
}

// KeyNames and BoundKeys are spelled as normalizeKey spells them, and hold the keys of
// every preset.
func TestSessionKeys(t *testing.T) {
	names := KeyNames()
	if !slices.IsSorted(names) || !slices.Contains(names, "pgdown") || !slices.Contains(names, "f12") {
		t.Errorf("KeyNames: %q", names)
	}
	bound := BoundKeys()
	for _, k := range bound {
		if n, err := normalizeKey(k); err != nil || n != k {
			t.Errorf("BoundKeys has %q (%q, %v)", k, n, err)
		}
	}
	for _, k := range []string{"alt+q", "f10", "ctrl+c", "tab", "up", "shift+down", "j", "ctrl+u"} {
		if !slices.Contains(bound, k) {
			t.Errorf("BoundKeys lacks %q", k)
		}
	}
	if !slices.IsSorted(bound) || len(slices.Compact(slices.Clone(bound))) != len(bound) {
		t.Error("BoundKeys is not sorted once each")
	}
}

// done waits for ch, or fails the test after 10 s.
func waitClosed(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: not in 10 s", what)
	}
}

// Panics in Update and in commands end the loop with the error Close returns, which is
// the same at every call; nothing is saved.
func TestSessionPanics(t *testing.T) {
	s := fixtureSession(t, 80, 24, SessionOptions{})
	s.enqueue(probeMsg{f: func(*model) tea.Cmd { panic("boom in Update") }, done: make(chan struct{})})
	waitClosed(t, s.Done(), "the end of the loop")
	err := s.Close(5 * time.Second)
	if err == nil || !strings.Contains(err.Error(), "boom in Update") {
		t.Errorf("Close: %v", err)
	}
	if again := s.Close(5 * time.Second); again != err {
		t.Errorf("a second Close: %v, the first %v", again, err)
	}

	s = fixtureSession(t, 80, 24, SessionOptions{})
	s.start(func() tea.Msg { panic("boom in a command") })
	waitClosed(t, s.Done(), "the end of the loop")
	if err := s.Close(5 * time.Second); err == nil || !strings.Contains(err.Error(), "boom in a command") {
		t.Errorf("Close: %v", err)
	}
}

// panicModal is a dialog whose status line panics when drawn.
type panicModal struct{}

func (b panicModal) update(*model, tea.Msg) (modal, tea.Cmd) { return b, nil }
func (panicModal) paneView(*model, int, int) string          { return "" }
func (panicModal) statusView(*model) string                  { panic("boom in render") }

// A panic while rendering, in Wake or in Graphics ends the loop; Close then cancels the
// copy that was running, which leaves no temporary file, and the jobs and seams are free.
func TestSessionPanicOutsideUpdate(t *testing.T) {
	for _, where := range []string{"render", "wake", "graphics"} {
		t.Run(where, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			var armed atomic.Bool
			opts := SessionOptions{}
			switch where {
			case "wake":
				opts.Wake = func() {
					if armed.Load() {
						panic("boom in Wake")
					}
				}
			case "graphics":
				opts.Graphics = func([]byte) { panic("boom in Graphics") }
			}
			s := mustStart(t, newModel(src, dst), opts)
			sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
			pausedSessionCopy(t, s, src, dst)
			switch where {
			case "render":
				s.enqueue(probeMsg{f: func(m *model) tea.Cmd { m.openModal(panicModal{}); return nil }, done: make(chan struct{})})
			case "wake":
				armed.Store(true)
				sendOK(t, s, press(tea.KeyF1)) // The help: a new frame
			case "graphics":
				s.start(rawCmd("x"))
			}
			waitClosed(t, s.Done(), "the end of the loop")
			if err := s.Close(5 * time.Second); err == nil || !strings.Contains(err.Error(), "boom") {
				t.Errorf("Close: %v", err)
			}
			assertNoTemporaryFiles(t, dst)
			if _, err := os.Lstat(filepath.Join(dst, "big")); !errors.Is(err, os.ErrNotExist) {
				t.Errorf("the copy was not cancelled: %v", err)
			}
			if running, queued := s.first.jobs.counts(); running+queued != 0 {
				t.Errorf("%d jobs running, %d queued", running, queued)
			}
		})
	}
}

// Close before the loop handled anything.
func TestSessionCloseAtOnce(t *testing.T) {
	dir := t.TempDir()
	s := mustStart(t, newModel(dir, dir), SessionOptions{})
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	waitClosed(t, s.Done(), "the end of the loop")
	if activeHost.Load() != nil {
		t.Error("the host is still taken")
	}
}

// Commands that outlive their session call none of its seams: the clipboard and the cell
// size taken when they were made say nothing, a terminal program is refused with
// ErrSessionEnded (and its callback still runs, releasing what it holds), nothing starts
// after the end, and a second session's seams are never the first one's commands'.
func TestSessionSeamsAfterClose(t *testing.T) {
	dir := t.TempDir()
	var calls atomic.Int64
	opts := SessionOptions{
		Clipboard: func(string) error { calls.Add(1); return nil },
		CellSize:  func() (int, int) { calls.Add(1); return 9, 18 },
	}
	m := newModel(dir, dir)
	m.env.kitty = true
	s := mustStart(t, m, opts)
	waitIdle(t, s) // The first listings are not the commands counted below
	var clip, cell tea.Cmd
	inspect(t, s, func(m *model) { clip, cell = copyToClipboardCmd("x"), m.cellSizeCmd() })
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if msg := clip(); msg != nil {
		t.Errorf("the clipboard after Close: %v", msg)
	}
	if msg := cell().(cellSizeMsg); msg != (cellSizeMsg{}) {
		t.Errorf("the cell size after Close: %v", msg)
	}
	var got error
	called := false
	_ = programInTerminal(exec.Command("/bin/true"), hostedHooks{}, func(err error) tea.Msg { called, got = true, err; return nil })()
	if !called || !errors.Is(got, ErrSessionEnded) {
		t.Errorf("a program after Close: called %v, %v", called, got)
	}
	s.start(func() tea.Msg { t.Error("a command started after the end"); return nil })
	s.mu.Lock()
	if s.inFlight != 0 {
		t.Errorf("%d commands in flight after the end", s.inFlight)
	}
	s.mu.Unlock()

	s2 := mustStart(t, newModel(dir, dir), opts)
	_ = clip()
	_ = cell()
	if n := calls.Load(); n != 0 {
		t.Errorf("the seams were called %d times", n)
	}
	_ = s2
}

// The last Wake is called before Close returns.
func TestSessionLastWakeBeforeClose(t *testing.T) {
	dir := t.TempDir()
	var ending atomic.Bool
	inWake, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	s := mustStart(t, newModel(dir, dir), SessionOptions{Wake: func() {
		if ending.Load() {
			once.Do(func() { close(inWake); <-release })
		}
	}})
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	waitIdle(t, s)
	ending.Store(true)
	ret := make(chan error, 1)
	go func() { ret <- s.Close(10 * time.Second) }()
	waitClosed(t, inWake, "the last Wake")
	select {
	case err := <-ret:
		t.Fatalf("Close returned during the last Wake: %v", err)
	default:
	}
	close(release)
	if err := <-ret; err != nil {
		t.Fatal(err)
	}
}

// A Wake that waits for the goroutine calling Close: Close cancels the jobs at once and
// returns at its timeout, and the host stays taken.
func TestSessionCloseWhileWakeBlocks(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	ui := make(chan struct{})
	var block atomic.Bool
	s := mustStart(t, newModel(src, dst), SessionOptions{Wake: func() {
		if block.Load() {
			<-ui
		}
	}})
	defer close(ui)
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	pausedSessionCopy(t, s, src, dst)
	block.Store(true)
	sendOK(t, s, press(tea.KeyF1)) // The help: a new frame, and a Wake that waits
	err := s.Close(200 * time.Millisecond)
	if !errors.Is(err, errLoopStuck) {
		t.Errorf("Close: %v", err)
	}
	if !s.first.jobs.stop(5 * time.Second) {
		t.Error("the copy was not cancelled")
	}
	assertNoTemporaryFiles(t, dst)
	if _, err := startSession(newModel(src, dst), SessionOptions{}); !errors.Is(err, errSessionStuck) {
		t.Errorf("a session after a stuck one: %v", err)
	}
	block.Store(false)
}

// A job that does not stop within Close's timeout: Close says so and the host stays taken,
// so no other session starts beside it.
func TestSessionCloseTimeoutKeepsHost(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, strings.Repeat("x", 3*copyChunk), "big")
	s := mustStart(t, newModel(src, dst), SessionOptions{})
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	spec := hook(transferJobTo(localFS{}, cleanBatch(fileNamed(t, src, "big")), localFS{}, dst, fileID{}, "", false, copyOptions{}), func(p progress) progress {
		return &hooked{progress: p, onBytes: func(int64) { once.Do(func() { close(reached); <-release }) }}
	})
	j, run := s.first.jobs.add(spec)
	s.start(run)
	waitClosed(t, reached, "the first chunk")
	if err := s.Close(500 * time.Millisecond); !errors.Is(err, errJobLeft) {
		t.Errorf("Close: %v", err)
	}
	if _, err := startSession(newModel(src, dst), SessionOptions{}); !errors.Is(err, errSessionStuck) {
		t.Errorf("a session beside the job left: %v", err)
	}
	close(release)
	waitClosed(t, j.done, "the job's end")
	assertNoTemporaryFiles(t, dst)
}

// Close stops the finds and the folder sizes, as quitNow does.
func TestSessionCloseStopsSearches(t *testing.T) {
	dir := t.TempDir()
	s := mustStart(t, newModel(dir, dir), SessionOptions{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	inspect(t, s, func(m *model) { m.searches = append(m.searches, &searchSource{cancel: cancel}) })
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if ctx.Err() == nil {
		t.Error("the find goes on")
	}
}

// RequestQuit's question waits for a pause in the typing, so a "y" typed into a name field
// as the close request comes does not quit; it is asked once however often the window
// asks, also over the question the key asked.
func TestSessionRequestQuitGuarded(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	var now atomic.Int64
	now.Store(goldenTime.UnixNano())
	m := newModel(src, dst)
	m.keyClock = func() time.Time { return time.Unix(0, now.Load()) }
	s := mustStart(t, m, SessionOptions{})
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	pausedSessionCopy(t, s, src, dst)
	quits := func() int {
		n := 0
		inspect(t, s, func(m *model) {
			for _, md := range m.modals {
				if _, ok := md.(quitQuestionModal); ok {
					n++
				}
			}
		})
		return n
	}

	inspect(t, s, func(m *model) { m.openModal(newInputModal("New: ", func(*model, string) tea.Cmd { return nil })) })
	sendOK(t, s, key('m'))
	s.RequestQuit()
	s.RequestQuit()
	s.RequestQuit()
	sendOK(t, s, key('y')) // Typed on, at once
	if n := quits(); n != 1 {
		t.Fatalf("%d quit questions", n)
	}
	select {
	case <-s.Done():
		t.Fatal("a stray y quit")
	default:
	}
	sendOK(t, s, key('n')) // No always counts
	if n := quits(); n != 0 {
		t.Fatalf("%d quit questions after no", n)
	}

	sendOK(t, s, press(tea.KeyEsc))                 // The name field
	sendOK(t, s, tea.KeyPressMsg{Code: tea.KeyF10}) // The key asks, unarmed
	s.RequestQuit()
	if n := quits(); n != 1 {
		t.Fatalf("%d quit questions over the key's", n)
	}
	sendOK(t, s, key('n'))

	s.RequestQuit()
	inspect(t, s, func(*model) {}) // The question is open
	now.Add(int64(time.Second))    // A pause
	sendOK(t, s, key('y'))
	waitClosed(t, s.Done(), "the quit")
}

// The cell size is the host's, 0×0 without one; twin-fm's TIOCGWINSZ is never read.
func TestSessionCellSizeSeam(t *testing.T) {
	saved := readCellSize
	t.Cleanup(func() { readCellSize = saved })
	readCellSize = func() (int, int) { t.Error("the terminal's cell size was read"); return 0, 0 }
	for _, tt := range []struct {
		opts SessionOptions
		w, h int
	}{
		{SessionOptions{CellSize: func() (int, int) { return 9, 18 }}, 9, 18},
		{SessionOptions{}, 0, 0},
	} {
		dir := t.TempDir()
		m := newModel(dir, dir)
		m.env.kitty = true
		s := mustStart(t, m, tt.opts)
		sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
		waitIdle(t, s)
		inspect(t, s, func(m *model) {
			if m.kitty.cellW != tt.w || m.kitty.cellH != tt.h {
				t.Errorf("cell %dx%d, want %dx%d", m.kitty.cellW, m.kitty.cellH, tt.w, tt.h)
			}
		})
		if err := s.Close(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		freeHost()
	}
}

// ssh's login and a terminal plugin are refused through the log; the plugin's descriptors
// are released.
func TestSessionLoginAndPluginRefused(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", t.TempDir())
	prog := filepath.Join(dir, "p.sh")
	if err := os.WriteFile(prog, []byte("#!/bin/sh\ntouch ran\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	m := newModel(dir, dir)
	m.cfg.SSH.Program = "/bin/true"
	s := mustStart(t, m, SessionOptions{})
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	waitIdle(t, s)
	act(t, s, func(m *model) tea.Cmd { return m.connectInTerminal(0, sshTarget{host: "nohost"}, "") })
	waitIdle(t, s)
	before := openFDs(t)
	s.start(pluginTerminalCmd(pluginRun{what: "Plugin P", argv: []string{prog}, dir: dir}))
	waitIdle(t, s)
	if after := openFDs(t); after > before {
		t.Errorf("%d descriptors open, %d before the plugin", after, before)
	}
	inspect(t, s, func(m *model) {
		if len(m.errLog) != 2 {
			t.Errorf("the log has %v", m.errLog)
			return
		}
		for i, prefix := range []string{"SFTP nohost: logging in with ssh: ", "Plugin P: "} {
			if text := m.errLog[i].text; !strings.HasPrefix(text, prefix) || !strings.HasSuffix(text, errNeedsTerminal.Error()) {
				t.Errorf("log line %d: %q", i, text)
			}
		}
	})
	if _, err := os.Lstat(filepath.Join(dir, "ran")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the plugin ran: %v", err)
	}
}

// A watcher whose result comes after the end is closed, not dropped.
func TestSessionDropsOwnedResults(t *testing.T) {
	dir := t.TempDir()
	s := mustStart(t, newModel(dir, dir), SessionOptions{})
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	w := &fakeWatcher{}
	if s.enqueue(watchStartedMsg{watcher: w}) {
		t.Fatal("the queue took a message after the end")
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if !w.closed {
		t.Error("the watcher is left open")
	}
}

// Close(0) after the quit, or on an idle session, closes and saves (the loop gets its
// minimum wait).
func TestSessionCloseZero(t *testing.T) {
	for _, quit := range []bool{true, false} {
		dir := t.TempDir()
		state := filepath.Join(t.TempDir(), "state.json")
		m := newModel(dir, dir)
		m.statePath = state
		s := mustStart(t, m, SessionOptions{})
		sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
		waitIdle(t, s)
		if quit {
			s.RequestQuit()
			waitClosed(t, s.Done(), "the quit")
		}
		if err := s.Close(0); err != nil {
			t.Fatalf("quit %v: Close(0): %v", quit, err)
		}
		st, err := readState(state)
		if err != nil || st.RightDir != dir {
			t.Errorf("quit %v: state %+v, %v", quit, st, err)
		}
		if activeHost.Load() != nil {
			t.Errorf("quit %v: the host is still taken", quit)
		}
		freeHost()
	}
}

// A Graphics that panics only on the goodbye: Close says so, and still saves.
func TestSessionGoodbyePanics(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(t.TempDir(), "state.json")
	m := newModel(dir, dir)
	m.statePath = state
	var closing atomic.Bool
	s := mustStart(t, m, SessionOptions{Graphics: func([]byte) {
		if closing.Load() {
			panic("boom in the goodbye")
		}
	}})
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	waitIdle(t, s)
	inspect(t, s, func(m *model) { m.kitty.writing, m.kitty.queued = true, []uint32{9} })
	closing.Store(true)
	if err := s.Close(5 * time.Second); err == nil || !strings.Contains(err.Error(), "boom in the goodbye") {
		t.Errorf("Close: %v", err)
	}
	if st, err := readState(state); err != nil || st.RightDir != dir {
		t.Errorf("state %+v, %v", st, err)
	}
}

// A dropped folder-size result closes its walk.
func TestSessionDropsSizeWalk(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	f := fileNamed(t, dir, "sub")
	walk, err := openSizeWalk(filepath.Join(dir, "sub"), f.ID)
	if err != nil {
		t.Fatal(err)
	}
	s := mustStart(t, newModel(dir, dir), SessionOptions{})
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	before := openFDs(t)
	if s.enqueue(dirSizeMsg{walk: walk}) {
		t.Fatal("the queue took a message after the end")
	}
	if after := openFDs(t); after >= before {
		t.Errorf("%d descriptors open, %d before the drop", after, before)
	}
}
