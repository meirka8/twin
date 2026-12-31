package host

import (
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/go-gui-org/go-gui/gui"

	"github.com/meirka8/twin/internal/twin"
)

// No test here starts a drag: the app's startDrag is the test's, which keeps what it is
// handed, but where a test wants go-gui's own answer for a window with no window system
// behind it, which is a refusal before anything is asked of a platform.

// dragRig is a window over a fake session whose drags are kept instead of started, and the
// pointer's translation alone beside it (ref), which every event is given too: what Twin
// is sent through the window must be what the translation sends, drags or not, and after a
// drag that started, the release of its button.
type dragRig struct {
	t      *testing.T
	s      *fakeSession
	a      *app
	r      *mouseRig
	ref    pointer
	want   []tea.Msg         // What the translation alone sends
	starts []gui.FileDragCfg // What was handed over to be dragged
	err    error             // What the window system answers a start with
	// unasked is how many presses became drag attempts that Twin was told of and not asked
	// about: those made once the window system is known not to drag.
	unasked int
}

func newDragRig(t *testing.T) *dragRig {
	t.Helper()
	d := &dragRig{t: t, s: newFakeSession(twin.Frame{})}
	d.a = fakeApp(t, d.s, 800, 600)
	d.a.win.TestRender(nil)
	d.r = &mouseRig{m: d.a.r.m, cols: d.a.cols, rows: d.a.rows}
	d.a.startDrag = func(_ *gui.Window, cfg gui.FileDragCfg) error {
		d.starts = append(d.starts, cfg)
		if d.err == nil {
			d.want = d.ref.blur(d.want) // The button is released for Twin
		}
		return d.err
	}
	return d
}

// answer makes paths, note and err what Twin answers every ask with.
func (d *dragRig) answer(paths []string, note string, err error) {
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	d.s.drag = func(int, int) ([]string, string, error) { return paths, note, err }
}

// send is a backend's events, and then the answers of what they asked.
func (d *dragRig) send(evs ...gui.Event) {
	d.t.Helper()
	for _, e := range evs {
		d.want = d.ref.event(d.want, &e, d.r.m, d.r.cols, d.r.rows, time.Time{})
		d.a.win.EventFn(&e)
	}
	d.settle()
}

// settle runs the window's passes until every answer asked for has come.
func (d *dragRig) settle() {
	d.t.Helper()
	answered(d.t, d.a)
}

// fire is a backend's event.
func fire(a *app, e gui.Event) { a.win.EventFn(&e) }

// answered runs a's passes until every answer of DragPaths asked for has come.
func answered(t *testing.T, a *app) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for a.win.FrameFn(); a.drag.asks > 0; a.win.FrameFn() {
		if time.Now().After(deadline) {
			t.Fatal("an answer of DragPaths did not come back to the window")
		}
		time.Sleep(time.Millisecond)
	}
}

// down, up and move are events at so many logical pixels from the middle of a cell.
func (d *dragRig) down(col, row int, b gui.MouseButton, mods gui.Modifier) gui.Event {
	return d.r.ev(gui.EventMouseDown, col, row, b, mods)
}

func (d *dragRig) up(col, row int, b gui.MouseButton, mods gui.Modifier) gui.Event {
	return d.r.ev(gui.EventMouseUp, col, row, b, mods)
}

func (d *dragRig) move(col, row int, dx, dy float32, mods gui.Modifier) gui.Event {
	x, y := d.r.at(col, row)
	return gui.Event{Type: gui.EventMouseMove, MouseX: x + dx, MouseY: y + dy, Modifiers: mods}
}

// is checks what happened since the rig was made: the cells Twin was asked about, how many
// drags were handed over, what the status bar was told, how often Twin was told a drag
// started, and that Twin was sent what the translation alone sends.
func (d *dragRig) is(what string, asks [][2]int, starts int, notices []string, started int) {
	d.t.Helper()
	gotAsks, gotStarted := d.s.dragAsks()
	if !slices.Equal(gotAsks, asks) || len(d.starts) != starts || !slices.Equal(d.s.noticed(), notices) || gotStarted != started {
		d.t.Errorf("%s: asked about %v, %d drags handed over, notices %q, told of %d started;\nwant %v, %d, %q, %d",
			what, gotAsks, len(d.starts), d.s.noticed(), gotStarted, asks, starts, notices, started)
	}
	if got := d.s.mouse(); !slices.Equal(got, d.want) {
		d.t.Errorf("%s: Twin was sent\n%v, want what the pointer's translation sends:\n%v", what, got, d.want)
	}
	// Twin is told that a press became a drag attempt before it is asked about it, every
	// time, and otherwise only for the attempts it is not asked about (unasked).
	d.s.mu.Lock()
	defer d.s.mu.Unlock()
	told := 0
	for _, c := range d.s.order {
		switch {
		case c == "drag tried":
			told++
		case strings.HasPrefix(c, "asked ") && told == 0:
			d.t.Errorf("%s: Twin was asked before it was told of the attempt: %v", what, d.s.order)
		case strings.HasPrefix(c, "asked "):
			told--
		}
	}
	if told != d.unasked || d.s.tried != len(d.s.asks)+d.unasked {
		d.t.Errorf("%s: Twin was told of %d attempts and asked %d times, want %d it was not asked about: %v", what, d.s.tried, len(d.s.asks), d.unasked, d.s.order)
	}
}

// everything is how much the session was sent, told and asked, of any kind.
func (s *fakeSession) everything() [6]int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return [6]int{len(s.sent), len(s.order), len(s.notices), len(s.lights), s.quits, s.closes}
}

// A press becomes a drag at the threshold, once: Twin is asked for the press's cell, the
// files it names are handed over to be copied, and the rest of the press asks nothing.
func TestDragThreshold(t *testing.T) {
	const lmb = gui.ModLMB
	paths := []string{"/t/a b", "/t/c"}
	cell := [][2]int{{10, 5}}
	for _, tc := range []struct {
		name   string
		dx, dy float32
		drags  bool
	}{
		{"not moved", 0, 0, false},
		{"just below, across", dragThreshold - 0.01, 0, false},
		{"just below, down", 0, -(dragThreshold - 0.01), false},
		{"below, askew", 5.6, 5.6, false},
		{"at it, across", dragThreshold, 0, true},
		{"at it, up", 0, -dragThreshold, true},
		{"at it, askew", -5.7, 5.7, true},
		{"far, into another cell and out of the window", -5000, 9000, true},
		{"no number", float32(math.NaN()), 3, false},
		{"no number, far", 100, float32(math.NaN()), false},
		{"without end", float32(math.Inf(1)), 0, false},
		{"without end both ways", float32(math.Inf(-1)), float32(math.NaN()), false},
	} {
		d := newDragRig(t)
		d.answer(paths, "", nil)
		d.send(d.down(10, 5, gui.MouseLeft, 0), d.move(10, 5, tc.dx, tc.dy, lmb))
		if !tc.drags {
			d.is(tc.name, nil, 0, nil, 0)
			if p := d.a.ptr.press; !p.down || p.asked || !d.a.ptr.anyHeld() {
				t.Errorf("%s: the press kept is %+v", tc.name, p)
			}
			// The press is still one to drag from.
			d.send(d.move(10, 5, 0, dragThreshold, lmb))
		}
		d.is(tc.name, cell, 1, nil, 1)
		if len(d.starts) != 1 {
			continue
		}
		if cfg := d.starts[0]; !slices.Equal(cfg.Paths, paths) || cfg.Actions != gui.DragCopy || cfg.OnDone != nil {
			t.Errorf("%s: handed over %q with actions %d (OnDone set: %v), want %q to be copied only", tc.name, cfg.Paths, cfg.Actions, cfg.OnDone != nil, paths)
		}
		// The window system has the pointer: no button is down here any more, and nothing
		// more is asked or handed over whatever follows.
		if p := d.a.ptr.press; p.down || !p.asked || d.a.ptr.anyHeld() {
			t.Errorf("%s: after the drag started the press kept is %+v, buttons down %v", tc.name, p, d.a.ptr.held)
		}
		d.send(d.move(10, 5, 40, 40, lmb), d.move(30, 9, 0, 0, lmb), d.move(10, 5, 0, 0, lmb), d.move(10, 5, 90, 0, lmb))
		d.is(tc.name+", more moves", cell, 1, nil, 1)
	}
}

// Only a plain press of the left button, the last press, alone and still down, is one to
// drag from; everything else is what it was: Twin is asked nothing and sent the same.
func TestDragOnlyFromAPlainLeftPress(t *testing.T) {
	const far = 60
	for _, tc := range []struct {
		name string
		evs  func(d *dragRig) []gui.Event
	}{
		{"a click, not moved", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseLeft, 0), d.up(4, 4, gui.MouseLeft, 0)}
		}},
		{"a double click", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseLeft, 0), d.up(4, 4, gui.MouseLeft, 0), d.down(4, 4, gui.MouseLeft, 0), d.up(4, 4, gui.MouseLeft, 0)}
		}},
		{"a click with a small move", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseLeft, 0), d.move(4, 4, 3, 3, gui.ModLMB), d.up(4, 4, gui.MouseLeft, 0), d.move(4, 4, far, far, 0)}
		}},
		{"released before the threshold, then moved far", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseLeft, 0), d.move(4, 4, 7, 0, gui.ModLMB), d.up(4, 4, gui.MouseLeft, 0), d.move(4, 4, far, 0, 0), d.move(9, 9, 0, 0, 0)}
		}},
		{"a move that no longer names the button", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseLeft, 0), d.move(4, 4, far, 0, 0), d.move(4, 4, 2*far, 0, 0)}
		}},
		{"a move with no press at all", func(d *dragRig) []gui.Event {
			return []gui.Event{d.move(4, 4, 0, 0, 0), d.move(4, 4, far, far, 0), d.move(4, 4, far, far, gui.ModLMB)}
		}},
		{"Shift", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseLeft, gui.ModShift), d.move(4, 4, far, 0, gui.ModShift|gui.ModLMB), d.move(4, 4, far, far, gui.ModLMB)}
		}},
		{"Ctrl", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseLeft, gui.ModCtrl), d.move(4, 4, far, 0, gui.ModCtrl|gui.ModLMB), d.move(4, 4, far, far, gui.ModLMB)}
		}},
		{"Alt", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseLeft, gui.ModAlt), d.move(4, 4, far, 0, gui.ModAlt|gui.ModLMB)}
		}},
		{"Ctrl, Shift and Alt", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseLeft, gui.ModCtrlAltShift), d.move(4, 4, far, 0, gui.ModCtrlAltShift|gui.ModLMB)}
		}},
		{"the right button", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseRight, 0), d.move(4, 4, far, 0, gui.ModRMB), d.up(4, 4, gui.MouseRight, 0)}
		}},
		{"the middle button", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseMiddle, 0), d.move(4, 4, far, 0, gui.ModMMB), d.up(4, 4, gui.MouseMiddle, 0)}
		}},
		{"the right button pressed after the left", func(d *dragRig) []gui.Event {
			return []gui.Event{
				d.down(4, 4, gui.MouseLeft, 0), d.down(4, 4, gui.MouseRight, gui.ModLMB), d.move(4, 4, far, 0, gui.ModLMB|gui.ModRMB),
				d.up(4, 4, gui.MouseRight, gui.ModLMB|gui.ModRMB), d.move(4, 4, 2*far, 0, gui.ModLMB), // The left is down, and is not the last press
			}
		}},
		{"the left button pressed after the right", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseRight, 0), d.down(4, 4, gui.MouseLeft, gui.ModRMB), d.move(4, 4, far, 0, gui.ModLMB|gui.ModRMB)}
		}},
		{"the wheel while the button is down", func(d *dragRig) []gui.Event {
			x, y := d.r.at(4, 4)
			return []gui.Event{d.down(4, 4, gui.MouseLeft, 0), {Type: gui.EventMouseScroll, MouseX: x + far, MouseY: y, ScrollY: -3, Modifiers: gui.ModLMB}, d.up(4, 4, gui.MouseLeft, 0)}
		}},
		{"the pointer leaves", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseLeft, 0), {Type: gui.EventMouseLeave}}
		}},
		{"the keyboard lost before the threshold", func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(4, 4, gui.MouseLeft, 0), {Type: gui.EventUnfocused}, {Type: gui.EventFocused}, d.move(4, 4, far, 0, gui.ModLMB)}
		}},
		{"files dropped on the window", func(d *dragRig) []gui.Event {
			x, y := d.r.at(4, 4)
			return []gui.Event{{Type: gui.EventFileDropped, MouseX: x, MouseY: y, FilePath: "/etc/passwd"}}
		}},
	} {
		d := newDragRig(t)
		d.answer([]string{"/t/a"}, "a note", nil) // Would be dragged, were it asked
		d.settle()                                // What the window's first frame queued has run
		before := d.s.everything()
		if tc.name == "the keyboard lost before the threshold" {
			// The window says so itself: the translation alone is given the release.
			evs := tc.evs(d)
			d.send(evs[0])
			d.send(evs[1])
			d.want = d.ref.blur(d.want)
			d.send(evs[2:]...)
		} else {
			d.send(tc.evs(d)...)
		}
		d.is(tc.name, nil, 0, nil, 0)
		// Files dropped on the window are nothing at all to Twin: no message of any kind
		// (not a paste of their paths either), no notice, no call.
		if tc.name == "files dropped on the window" && d.s.everything() != before {
			d.s.mu.Lock()
			t.Errorf("%s: the session was sent or told something: %v, sent %v", tc.name, d.s.order, d.s.sent)
			d.s.mu.Unlock()
		}
	}
	// What is held as the pointer moves does not count: the press was plain.
	d := newDragRig(t)
	d.answer([]string{"/t/a"}, "", nil)
	d.send(d.down(4, 4, gui.MouseLeft, 0), d.move(4, 4, far, 0, gui.ModCtrl|gui.ModShift|gui.ModLMB))
	d.is("Ctrl and Shift held after the press", [][2]int{{4, 4}}, 1, nil, 1)
}

// What Twin answers: no entry is silent, a refusal is said once, a note is said as the drag
// starts; and the cell asked about is the press's, wherever the pointer went.
func TestDragAnswers(t *testing.T) {
	const lmb = gui.ModLMB
	gesture := func(d *dragRig) {
		d.send(d.down(7, 3, gui.MouseLeft, 0), d.move(20, 9, 0, 0, lmb), d.move(40, 2, 0, 0, lmb), d.move(7, 3, 0, 0, lmb))
	}
	cell := [][2]int{{7, 3}}
	t.Run("no entry", func(t *testing.T) {
		d := newDragRig(t) // twin.ErrNothingToDrag
		gesture(d)
		d.is("no entry", cell, 0, nil, 0)
		d.answer(nil, "", fmt.Errorf("a dialog is open: %w", twin.ErrNothingToDrag))
		d.send(d.up(7, 3, gui.MouseLeft, lmb), d.down(8, 3, gui.MouseLeft, 0), d.move(8, 3, 30, 0, lmb))
		d.is("under a dialog", [][2]int{{7, 3}, {8, 3}}, 0, nil, 0)
		if !d.a.ptr.press.down || !d.a.ptr.anyHeld() {
			t.Errorf("the button is no longer down: %+v", d.a.ptr.press)
		}
	})
	t.Run("a refusal", func(t *testing.T) {
		d := newDragRig(t)
		why := "Drag: a link that is absolute or leaves this folder cannot be dragged: out → /etc"
		d.answer(nil, "", errors.New(why))
		gesture(d)
		d.send(d.move(7, 3, 200, 100, lmb), d.up(7, 3, gui.MouseLeft, lmb))
		d.is("a refusal", cell, 0, []string{why}, 0)
	})
	t.Run("a note", func(t *testing.T) {
		d := newDragRig(t)
		d.answer([]string{"/t/a", "/t/b", "/t/c"}, "Dragging 3 items, 1 not in view", nil)
		gesture(d)
		d.is("a note", cell, 1, []string{"Dragging 3 items, 1 not in view"}, 1)
		if !slices.Equal(d.starts[0].Paths, []string{"/t/a", "/t/b", "/t/c"}) {
			t.Errorf("handed over %q", d.starts[0].Paths)
		}
		// Twin is told of the release, then that the drag started, then the note.
		d.s.mu.Lock()
		order := slices.Clone(d.s.order)
		d.s.mu.Unlock()
		if i := slices.Index(order, "drag started"); i < 1 || order[i-1] != "sent tea.MouseReleaseMsg" || i != len(order)-1 {
			t.Errorf("the calls of the session: %v", order)
		}
	})
	t.Run("the session ended", func(t *testing.T) {
		d := newDragRig(t)
		d.s.end()
		fire(d.a, d.down(7, 3, gui.MouseLeft, 0))
		fire(d.a, d.move(7, 3, 30, 0, lmb))
		d.settle()
		if asks, started := d.s.dragAsks(); len(asks) != 1 || started != 0 || len(d.starts) != 0 || len(d.s.noticed()) != 0 {
			t.Errorf("asked %v, started %d, %d handed over, notices %q", asks, started, len(d.starts), d.s.noticed())
		}
	})
	t.Run("nothing named", func(t *testing.T) { // Never: Twin names a file or refuses
		d := newDragRig(t)
		d.answer(nil, "a note", nil)
		gesture(d)
		d.is("no paths", cell, 0, nil, 0)
	})
}

// held is a fake session's DragPaths that waits for the test: asked is closed when it is
// called first, and it answers when release is closed.
func held(paths []string, err error) (drag func(int, int) ([]string, string, error), asked, release chan struct{}) {
	asked, release = make(chan struct{}), make(chan struct{})
	var once sync.Once
	return func(int, int) ([]string, string, error) {
		once.Do(func() { close(asked) })
		<-release
		return paths, "a note", err
	}, asked, release
}

// The answer takes its time, and the window does not wait for it: what the user did
// meanwhile decides. Let go: nothing is handed over. Another press: the answer is dropped
// whole, even on the same cell, and that press gets its own.
func TestDragAnswerComesLate(t *testing.T) {
	const lmb = gui.ModLMB
	why := errors.New("Drag: the files could not be checked in time; try again")
	for _, tc := range []struct {
		name    string
		err     error
		then    func(d *dragRig) []gui.Event
		starts  int
		notices []string
		started int
	}{
		{name: "still down", then: func(*dragRig) []gui.Event { return nil }, starts: 1, notices: []string{"a note"}, started: 1},
		{name: "still down, moved on", then: func(d *dragRig) []gui.Event {
			return []gui.Event{d.move(30, 10, 0, 0, lmb), d.move(2, 2, 0, 0, lmb)}
		}, starts: 1, notices: []string{"a note"}, started: 1},
		{name: "let go", then: func(d *dragRig) []gui.Event { return []gui.Event{d.up(9, 9, gui.MouseLeft, lmb)} }},
		{name: "let go, refused", err: why, then: func(d *dragRig) []gui.Event { return []gui.Event{d.up(9, 9, gui.MouseLeft, lmb)} }, notices: []string{why.Error()}},
		{name: "the keyboard lost", then: func(*dragRig) []gui.Event { return []gui.Event{{Type: gui.EventUnfocused}} }},
		{name: "the pointer taken", then: func(d *dragRig) []gui.Event {
			return []gui.Event{{Type: gui.EventMouseLeave}, d.move(9, 9, 0, 0, 0)}
		}},
		{name: "pressed again on the same cell", then: func(d *dragRig) []gui.Event {
			return []gui.Event{d.up(5, 5, gui.MouseLeft, lmb), d.down(5, 5, gui.MouseLeft, 0)}
		}},
		{name: "pressed again, refused", err: why, then: func(d *dragRig) []gui.Event {
			return []gui.Event{d.up(5, 5, gui.MouseLeft, lmb), d.down(5, 5, gui.MouseLeft, 0)}
		}},
		{name: "another button pressed with it", then: func(d *dragRig) []gui.Event {
			return []gui.Event{d.down(5, 5, gui.MouseRight, lmb)}
		}},
	} {
		d := newDragRig(t)
		drag, asked, release := held([]string{"/t/a"}, tc.err)
		d.s.mu.Lock()
		d.s.drag = drag
		d.s.mu.Unlock()
		for _, e := range []gui.Event{d.down(5, 5, gui.MouseLeft, 0), d.move(5, 5, 0, 20, lmb)} {
			d.want = d.ref.event(d.want, &e, d.r.m, d.r.cols, d.r.rows, time.Time{})
			d.a.win.EventFn(&e)
		}
		select {
		case <-asked:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s: Twin was not asked", tc.name)
		}
		// The window goes on meanwhile: its passes run, and events are taken.
		d.a.win.FrameFn()
		for _, e := range tc.then(d) {
			if e.Type == gui.EventUnfocused {
				d.want = d.ref.blur(d.want)
			} else {
				d.want = d.ref.event(d.want, &e, d.r.m, d.r.cols, d.r.rows, time.Time{})
			}
			d.a.win.EventFn(&e)
		}
		d.a.win.FrameFn()
		if d.a.drag.asks != 1 || len(d.starts) != 0 || len(d.s.noticed()) != 0 {
			t.Errorf("%s: before the answer: %d on their way, %d handed over, notices %q", tc.name, d.a.drag.asks, len(d.starts), d.s.noticed())
		}
		close(release)
		d.settle()
		d.is(tc.name, [][2]int{{5, 5}}, tc.starts, tc.notices, tc.started)
	}

	// The second press asks for itself, and is answered for itself.
	d := newDragRig(t)
	drag, asked, release := held([]string{"/t/old"}, nil)
	d.s.mu.Lock()
	d.s.drag = drag
	d.s.mu.Unlock()
	for _, e := range []gui.Event{d.down(5, 5, gui.MouseLeft, 0), d.move(5, 5, 0, 20, lmb), d.up(5, 5, gui.MouseLeft, lmb), d.down(6, 6, gui.MouseLeft, 0)} {
		d.want = d.ref.event(d.want, &e, d.r.m, d.r.cols, d.r.rows, time.Time{})
		d.a.win.EventFn(&e)
	}
	<-asked
	d.s.mu.Lock()
	d.s.drag = func(col, row int) ([]string, string, error) {
		return []string{fmt.Sprintf("/t/new %d %d", col, row)}, "", nil
	}
	d.s.mu.Unlock()
	e := d.move(6, 6, 20, 0, lmb)
	d.want = d.ref.event(d.want, &e, d.r.m, d.r.cols, d.r.rows, time.Time{})
	d.a.win.EventFn(&e)
	close(release)
	d.settle()
	d.is("two presses", [][2]int{{5, 5}, {6, 6}}, 1, nil, 1)
	if len(d.starts) == 1 && !slices.Equal(d.starts[0].Paths, []string{"/t/new 6 6"}) {
		t.Errorf("the second press handed over %q", d.starts[0].Paths)
	}
}

// What the window system answers a start with: no button for it is silent and changes
// nothing; one that cannot drag is said once a run, and Twin is not asked again; a drag it
// has not ended is said; anything else is said as it is.
func TestDragWindowSystemRefuses(t *testing.T) {
	const lmb = gui.ModLMB
	gesture := func(d *dragRig, col int) {
		d.send(d.down(col, 4, gui.MouseLeft, 0), d.move(col, 4, 0, 30, lmb))
	}
	held := func(d *dragRig, what string) {
		t.Helper()
		if p := d.a.ptr.press; !p.down || !d.a.ptr.anyHeld() {
			t.Errorf("%s: the button counts as released: %+v", what, p)
		}
	}
	t.Run("no press", func(t *testing.T) {
		d := newDragRig(t)
		d.answer([]string{"/t/a"}, "a note", nil)
		d.err = gui.ErrFileDragNoPress
		gesture(d, 3)
		d.is("no press", [][2]int{{3, 4}}, 1, nil, 0)
		held(d, "no press")
		d.send(d.move(3, 4, 0, 90, lmb), d.up(3, 4, gui.MouseLeft, lmb)) // Its release is Twin's as ever
		d.is("no press, released", [][2]int{{3, 4}}, 1, nil, 0)
	})
	t.Run("unsupported", func(t *testing.T) {
		d := newDragRig(t)
		d.answer([]string{"/t/a"}, "a note", nil)
		d.err = fmt.Errorf("the backend: %w", gui.ErrFileDragUnsupported)
		gesture(d, 3)
		d.is("unsupported", [][2]int{{3, 4}}, 1, []string{dragUnsupportedNote}, 0)
		held(d, "unsupported")
		d.send(d.up(3, 4, gui.MouseLeft, lmb))
		gesture(d, 5) // Said once, and Twin is asked nothing from now on
		d.send(d.up(5, 4, gui.MouseLeft, lmb))
		gesture(d, 6)
		// It is still told of each attempt, right after the press: the click after one is
		// no double click (TestLiveDragTriedAgain).
		d.unasked = 2
		d.is("unsupported, again", [][2]int{{3, 4}}, 1, []string{dragUnsupportedNote}, 0)
		d.s.mu.Lock()
		order := slices.Clone(d.s.order)
		d.s.mu.Unlock()
		if want := []string{"sent tea.MouseClickMsg", "sent tea.MouseMotionMsg", "drag tried"}; len(order) < 3 || !slices.Equal(order[len(order)-3:], want) {
			t.Errorf("the last press and what followed it: %v, want it to end with %v", order, want)
		}
	})
	t.Run("go-gui's own answer with no window system", func(t *testing.T) {
		// The app's own startDrag, on a test window: go-gui makes the URIs and then finds
		// no platform to hand them to, which is what it answers on X11.
		s := newFakeSession(twin.Frame{})
		a := fakeApp(t, s, 800, 600)
		a.win.TestRender(nil)
		s.mu.Lock()
		s.drag = func(int, int) ([]string, string, error) { return []string{"/t/a\r\nb"}, "", nil }
		s.mu.Unlock()
		r := &mouseRig{m: a.r.m, cols: a.cols, rows: a.rows}
		fire(a, r.ev(gui.EventMouseDown, 3, 4, gui.MouseLeft, 0))
		fire(a, r.ev(gui.EventMouseMove, 9, 9, 0, lmb))
		answered(t, a)
		if _, started := s.dragAsks(); started != 0 || !slices.Equal(s.noticed(), []string{dragUnsupportedNote}) || !a.drag.unsupported {
			t.Errorf("told of %d started, notices %q", started, s.noticed())
		}
	})
	t.Run("busy", func(t *testing.T) {
		d := newDragRig(t)
		d.answer([]string{"/t/a"}, "a note", nil)
		gesture(d, 3) // One starts, and never says how it ended
		d.is("the first", [][2]int{{3, 4}}, 1, []string{"a note"}, 1)
		d.err = gui.ErrFileDragBusy
		d.send(gui.Event{Type: gui.EventMouseLeave}, d.move(5, 4, 0, 0, 0))
		gesture(d, 5)
		d.is("busy", [][2]int{{3, 4}, {5, 4}}, 2, []string{"a note", dragBusyNote}, 1)
		held(d, "busy")
		d.err = nil // It has ended: the next press drags
		d.send(d.up(5, 4, gui.MouseLeft, lmb))
		gesture(d, 6)
		d.is("after it", [][2]int{{3, 4}, {5, 4}, {6, 4}}, 3, []string{"a note", dragBusyNote, "a note"}, 2)
	})
	t.Run("another error", func(t *testing.T) {
		d := newDragRig(t)
		d.answer([]string{"/t/a"}, "a note", nil)
		d.err = errors.New("gui: FileURI: not an absolute path: x")
		gesture(d, 3)
		d.is("another error", [][2]int{{3, 4}}, 1, []string{"Drag: gui: FileURI: not an absolute path: x"}, 0)
		held(d, "another error")
	})
}

// After a drag started the window gets a leave and no release, and nothing says how the
// drag ended: the button is not down for Twin or for the window, nothing more is sent for
// it when the pointer comes back, and the next press is a press like the first, which can
// be dragged from.
func TestDragLeavesNoButtonDown(t *testing.T) {
	const lmb = gui.ModLMB
	for _, tc := range []struct {
		name  string
		after func(d *dragRig) []gui.Event // What the window is sent once the compositor has the pointer
	}{
		{"dropped on another window", func(d *dragRig) []gui.Event {
			return []gui.Event{{Type: gui.EventMouseLeave}, {Type: gui.EventUnfocused}, {Type: gui.EventFocused}, d.move(30, 12, 0, 0, 0)}
		}},
		{"given up over the window", func(d *dragRig) []gui.Event {
			return []gui.Event{{Type: gui.EventMouseLeave}, d.move(8, 6, 3, 3, 0), d.move(9, 6, 0, 0, 0)}
		}},
		{"its end never said, and nothing sent", func(*dragRig) []gui.Event { return nil }},
		{"a start the compositor ignored: the moves and the release still come", func(d *dragRig) []gui.Event {
			return []gui.Event{d.move(12, 8, 0, 0, lmb), d.move(14, 9, 0, 0, lmb), d.up(14, 9, gui.MouseLeft, lmb), d.move(15, 9, 0, 0, 0)}
		}},
	} {
		d := newDragRig(t)
		d.answer([]string{"/t/a"}, "", nil)
		d.send(d.down(8, 6, gui.MouseLeft, 0), d.move(8, 6, 0, dragThreshold, lmb))
		release := tea.MouseReleaseMsg{X: 8, Y: 6, Button: tea.MouseLeft}
		if got := d.s.mouse(); len(got) != 2 || got[1] != release {
			t.Fatalf("%s: Twin was sent %v, want the click and %v", tc.name, got, release)
		}
		before := len(d.s.mouse())
		// The translation alone would send the rest, having released the button already
		// (dragRig), which is the point: nothing of that press is left to send.
		d.send(tc.after(d)...)
		if got := d.s.mouse()[before:]; len(got) != 0 {
			t.Errorf("%s: after the drag Twin was sent %v", tc.name, got)
		}
		if d.a.ptr.press.down || d.a.ptr.anyHeld() {
			t.Errorf("%s: a button is down: %+v %v", tc.name, d.a.ptr.press, d.a.ptr.held)
		}
		// A click on the same cell is a click and its release, with nothing asked.
		d.send(d.down(8, 6, gui.MouseLeft, 0), d.up(8, 6, gui.MouseLeft, lmb))
		want := []tea.Msg{tea.MouseClickMsg{X: 8, Y: 6, Button: tea.MouseLeft}, tea.MouseReleaseMsg{X: 8, Y: 6, Button: tea.MouseLeft}}
		if got := d.s.mouse()[before:]; !slices.Equal(got, want) {
			t.Errorf("%s: a click after the drag sent %v, want %v", tc.name, got, want)
		}
		d.is(tc.name, [][2]int{{8, 6}}, 1, nil, 1)
		// And a press after it drags.
		d.send(d.down(9, 7, gui.MouseLeft, 0), d.move(9, 7, -20, 0, lmb))
		d.is(tc.name+", the next drag", [][2]int{{8, 6}, {9, 7}}, 2, nil, 2)
	}
}

// What is handed over is bounded here whatever Twin says: more files, a path whose line of
// the list is longer than a pipe takes whole, or a longer list of URIs than a pipe usually
// takes at once, are refused whole with a notice, before anything starts, and never cut.
func TestDragBounds(t *testing.T) {
	const lmb = gui.ModLMB
	many := func(n int, name string) []string {
		paths := make([]string, n)
		for i := range paths {
			paths[i] = fmt.Sprintf("/t/%s%d", name, i)
		}
		return paths
	}
	// Sixteen paths whose lines, "file://" before and CR LF after each, are as long as a line
	// may be and fill the list to the byte; a byte more on one is a line too long, and one
	// more path a list too long.
	const each = dragLineMax - len("file://\r\n")
	var fits []string
	for i := range dragListMax / dragLineMax {
		fits = append(fits, "/"+strings.Repeat(string(rune('a'+i)), each-1))
	}
	lineOver := slices.Clone(fits[:3])
	lineOver[1] += "e"
	over := append(slices.Clone(fits), "/x")
	long := fmt.Sprintf("Drag: the paths of these %%d items make a longer list than a drag takes (%d KiB); drag fewer, or their folder", dragListMax>>10)
	line := fmt.Sprintf("Drag: one of these %%d items has a path too long to be dragged (%%d bytes as an address, at most %d)", dragLineMax-2)
	// A name that is not ASCII is three times as long in its address: 1362 bytes of it fit a
	// line, 1363 do not.
	const tripled = (dragLineMax - len("file:///\r\n")) / 3
	for _, tc := range []struct {
		name   string
		paths  []string
		notice string
	}{
		{"as many as a drag takes", many(dragPathsMax, "f"), ""},
		{"one more", many(dragPathsMax+1, "f"), fmt.Sprintf("Drag: %d items are more than a drag takes (%d); drag their folder instead", dragPathsMax+1, dragPathsMax)},
		{"a hundred thousand", many(100_000, "f"), fmt.Sprintf("Drag: 100000 items are more than a drag takes (%d); drag their folder instead", dragPathsMax)},
		{"a list that fits to the byte, of lines that fit to the byte", fits, ""},
		{"a list two bytes longer", over, fmt.Sprintf(long, len(fits)+1)},
		{"a line a byte longer", lineOver, fmt.Sprintf(line, 3, dragLineMax-1)},
		{"a name that is not ASCII, as long as fits a line", []string{"/t/a", "/" + strings.Repeat("\xff", tripled)}, ""},
		{"a name that is not ASCII, a byte longer", []string{"/t/a", "/" + strings.Repeat("\xff", tripled+1)}, fmt.Sprintf(line, 2, len("file:///")+3*(tripled+1))},
		{"a name of Hebrew letters, 700 of them", []string{"/" + strings.Repeat("ש", 700)}, fmt.Sprintf(line, 1, len("file:///")+6*700)},
		{"a long line among many", append(many(dragPathsMax-1, "f"), "/"+strings.Repeat("\xff", tripled+1)), fmt.Sprintf(line, dragPathsMax, len("file:///")+3*(tripled+1))},
		{"no path of a file", []string{"/t/a", "not/absolute"}, "Drag: gui: FileURI: not an absolute path: not/absolute"},
		{"a NUL", []string{"/t/a\x00b"}, "Drag: gui: FileURI: path holds a NUL byte"},
	} {
		d := newDragRig(t)
		d.answer(tc.paths, "", nil)
		d.send(d.down(3, 3, gui.MouseLeft, 0), d.move(3, 3, 30, 0, lmb))
		if tc.notice == "" {
			d.is(tc.name, [][2]int{{3, 3}}, 1, nil, 1)
			if len(d.starts) == 1 && !slices.Equal(d.starts[0].Paths, tc.paths) {
				t.Errorf("%s: %d paths handed over, want all %d as they are", tc.name, len(d.starts[0].Paths), len(tc.paths))
			}
			list, _ := uriList(t, tc.paths)
			if len(list) > dragListMax {
				t.Errorf("%s: a list of %d bytes was handed over", tc.name, len(list))
			}
			for l := range strings.SplitAfterSeq(list, "\r\n") {
				if len(l) > dragLineMax {
					t.Errorf("%s: a line of %d bytes was handed over", tc.name, len(l))
				}
			}
			continue
		}
		d.is(tc.name, [][2]int{{3, 3}}, 0, []string{tc.notice}, 0)
		if !d.a.ptr.press.down {
			t.Errorf("%s: the button counts as released", tc.name)
		}
	}
	if list, _ := uriList(t, fits); len(list) != dragListMax {
		t.Errorf("the list that fits is %d bytes, want %d", len(list), dragListMax)
	}
}

// The moves a drag looks at change nothing of what Twin is told is on the screen, or when:
// a click still goes before the Painted of a frame drawn before it, the ask after the
// click, and the frames named are the ones drawn.
func TestDragKeepsPaintedInOrder(t *testing.T) {
	run := func(drag bool) []string {
		s := newFakeSession(startupGolden(t))
		a := fakeApp(t, s, 800, 600)
		a.startDrag = func(*gui.Window, gui.FileDragCfg) error { return nil }
		s.mu.Lock()
		s.drag = func(int, int) ([]string, string, error) { return []string{"/t/a"}, "", nil }
		s.mu.Unlock()
		a.win.TestRender(nil) // Frame 1 is drawn
		a.win.FrameFn()       // The loop's next pass: Twin is told
		r := &mouseRig{m: a.r.m, cols: a.cols, rows: a.rows}
		next := startupGolden(t)
		next.Seq = 2
		s.show(next)
		woken(t, a) // The pass that draws frame 2: its Painted is queued
		fire(a, r.ev(gui.EventMouseDown, 3, 2, gui.MouseLeft, 0))
		if drag {
			fire(a, r.ev(gui.EventMouseMove, 3, 5, 0, gui.ModLMB))
			// Twin is asked on a goroutine of its own, while the loop is not in a pass.
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
				if asks, _ := s.dragAsks(); len(asks) == 1 {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("Twin was not asked")
				}
			}
		}
		answered(t, a) // The loop's next passes: frame 2 is told, then the answer comes
		next.Seq = 3
		s.show(next)
		woken(t, a)
		a.win.FrameFn()
		s.mu.Lock()
		defer s.mu.Unlock()
		return slices.Clone(s.order)
	}
	plain, dragged := run(false), run(true)
	kept := func(order []string, prefix ...string) []string {
		var out []string
		for _, c := range order {
			if slices.ContainsFunc(prefix, func(p string) bool { return strings.HasPrefix(c, p) }) {
				out = append(out, c)
			}
		}
		return out
	}
	want := []string{"painted 1", "sent tea.MouseClickMsg", "painted 2", "painted 3"}
	if got := kept(plain, "painted ", "sent tea.MouseClickMsg"); !slices.Equal(got, want) {
		t.Fatalf("without a drag: %v, want %v", got, want)
	}
	if got := kept(dragged, "painted ", "sent tea.MouseClickMsg"); !slices.Equal(got, want) {
		t.Errorf("with a drag: %v, want %v as without", got, want)
	}
	want = []string{"painted 1", "sent tea.MouseClickMsg", "sent tea.MouseMotionMsg", "drag tried", "asked 3 2", "painted 2", "sent tea.MouseReleaseMsg", "drag started", "painted 3"}
	if got := kept(dragged, "painted ", "sent tea.Mouse", "asked ", "drag "); !slices.Equal(got, want) {
		t.Errorf("with a drag the session's calls are %v, want %v", got, want)
	}
}

// hostileNames are names a file can have that a list of URIs must not be fooled by.
var hostileNames = []string{
	"sp ace", "ha#sh", "per%cent", "100%25", "que?stion", "amp&er=sand", "new\nline", "cr\r\nlf", "cr\ronly",
	"file:\r\nfile:etc", "tab\tbed", "bad\xff\xfeutf8", "é ünï", "שלום", "a;b'c\"d", "back\\slash", "~tilde", "[br]{ac}", "-dash",
}

// uriChars are the characters a URI of go-gui's is written in, after "file://".
const uriChars = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ0123456789-._~/%"

// uriList is the text/uri-list go-gui offers for paths, and its plain-text form, as the
// fork's backend makes them (wayland_drag_linux.go).
func uriList(t *testing.T, paths []string) (list, plain string) {
	t.Helper()
	uris := make([]string, len(paths))
	for i, p := range paths {
		u, err := gui.FileURI(p)
		if err != nil {
			t.Fatalf("no URI for %q: %v", p, err)
		}
		uris[i] = u
	}
	list = gui.URIList(uris)
	return list, strings.ReplaceAll(strings.TrimSuffix(list, "\r\n"), "\r\n", "\n")
}

// checkURIList holds the list offered for paths to one line a path, each the path's own
// URI and nothing else: no name adds a line, ends one, or reads as another path.
func checkURIList(t *testing.T, paths []string) {
	t.Helper()
	list, plain := uriList(t, paths)
	lines := strings.Split(list, "\r\n")
	if len(lines) != len(paths)+1 || lines[len(paths)] != "" {
		t.Fatalf("%d paths make %d lines:\n%q", len(paths), len(lines)-1, list)
	}
	if got := strings.Split(plain, "\n"); len(got) != len(paths) {
		t.Errorf("%d paths make %d lines of plain text:\n%q", len(paths), len(got), plain)
	}
	for i, line := range lines[:len(paths)] {
		rest, ok := strings.CutPrefix(line, "file://")
		if !ok || strings.Trim(rest, uriChars) != "" {
			t.Errorf("the URI of %q is %q", paths[i], line)
			continue
		}
		back, err := url.PathUnescape(rest)
		if err != nil || back != paths[i] {
			t.Errorf("the URI of %q reads back as %q (%v)", paths[i], back, err)
		}
		if u, err := url.Parse(line); err != nil || u.Scheme != "file" || u.Host != "" || u.Path != paths[i] || u.RawQuery != "" || u.Fragment != "" {
			t.Errorf("the URI of %q parses as %+v (%v)", paths[i], u, err)
		}
	}
}

// liveDrag is a live test's window whose drags are kept instead of started.
type liveDrag struct {
	starts  []gui.FileDragCfg // On the window's thread
	err     error             // What the window system answers a start with
	seen    time.Time         // When the screen a step waits for was first there, drawn and told
	seenSeq uint64
	seenEvs int // How many events the window had been sent by then
}

// hooks are the hooks of a live run whose drags d keeps.
func (d *liveDrag) hooks() liveHooks {
	return liveHooks{prepare: func(a *app) {
		a.startDrag = func(_ *gui.Window, cfg gui.FileDragCfg) error {
			d.starts = append(d.starts, cfg)
			return d.err
		}
	}}
}

// settled reports whether the screen that shows has been drawn, and Twin told so, for
// longer than Twin wants a row to have been on the screen before it is dragged, with no
// event sent to the window meanwhile: the session's clock is the machine's, so this waits
// for it. The answers asked for have come.
func (d *liveDrag) settled(l *live, shows bool) bool {
	const guard = 650 * time.Millisecond // twin's dragRowGuard, and some
	f := l.cs.Frame()
	if !shows || l.a.drag.asks > 0 || !slices.Contains(l.cs.painted, f.Seq) {
		d.seen = time.Time{}
		return false
	}
	if d.seen.IsZero() || d.seenSeq != f.Seq || d.seenEvs != l.events {
		d.seen, d.seenSeq, d.seenEvs = time.Now(), f.Seq, l.events
	}
	return time.Since(d.seen) > guard
}

// gesture is a press of the left button on a cell and a move past the threshold with it
// down: no release, as the compositor takes the pointer when a drag starts.
func (l *live) gesture(col, row int) {
	x, y := l.at(col, row)
	l.send(gui.Event{Type: gui.EventMouseDown, MouseX: x, MouseY: y, MouseButton: gui.MouseLeft})
	l.send(gui.Event{Type: gui.EventMouseMove, MouseX: x + 2*dragThreshold, MouseY: y + dragThreshold, Modifiers: gui.ModLMB})
}

// leftEntry is the cell of an entry of the left pane, by its name as the pane shows it.
func leftEntry(l *live, name string) (col, row int) {
	l.t.Helper()
	for y := 1; y < l.a.rows-3; y++ {
		if text := l.rowText(y, 0, l.a.cols/2); strings.Contains(text, " "+name+" ") || strings.Contains(text, " "+name+"@ ") { // A link's mark
			return 3, y
		}
	}
	l.t.Fatalf("no entry %q in the left pane:\n%s", name, l.screen())
	return 0, 0
}

// Twin itself, with real files: the entry pressed is what is handed over, or the selection
// when it is selected, under names of every kind, each one URI of the list; after a drag
// the next click on the same entry is a first click, not the second of a double click.
func TestLiveDragOut(t *testing.T) {
	isolate(t)
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("folder", 0o755); err != nil {
		t.Fatal(err)
	}
	names := append([]string{"plain.txt", "second.txt"}, hostileNames...)
	for _, name := range names {
		if err := os.WriteFile(name, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("plain.txt", "link"); err != nil { // Inside the folder: dragged, and named
		t.Fatal(err)
	}
	path := func(name string) string { return filepath.Join(dir, name) }
	var d liveDrag
	header := func(l *live) string { return l.rowText(0, 0, l.a.cols/2) }
	status := func(l *live) string { return l.rowText(l.a.rows-2, 0, l.a.cols) }
	listed := func(l *live) bool { return l.inBoth("plain.txt") && l.inBoth("second.txt") }
	var folderCol, folderRow int
	l := runLiveWith(t, 1000, 700, d.hooks(), []step{
		{name: "the listing, on the screen for a while", when: func(l *live) bool { return d.settled(l, listed(l)) }, do: func(l *live) {
			l.gesture(leftEntry(l, "plain.txt"))
		}},
		{name: "a file dragged", when: func(l *live) bool { return len(d.starts) == 1 && l.a.drag.asks == 0 }, do: func(l *live) {
			if got := d.starts[0]; !slices.Equal(got.Paths, []string{path("plain.txt")}) || got.Actions != gui.DragCopy {
				t.Errorf("a press on plain.txt handed over %q, actions %d", got.Paths, got.Actions)
			}
			if _, notices, started := l.cs.drags(); len(notices) != 0 || started != 1 {
				t.Errorf("notices %q, told of %d started", notices, started)
			}
			if l.a.ptr.anyHeld() || l.a.ptr.press.down {
				t.Errorf("a button is down after the drag started: %+v", l.a.ptr.press)
			}
			l.send(gui.Event{Type: gui.EventMouseLeave})
			// A folder, dragged; and then, the drag dropped elsewhere, clicked at once.
			folderCol, folderRow = leftEntry(l, "folder")
			l.gesture(folderCol, folderRow)
		}},
		{name: "a folder dragged", when: func(l *live) bool { return len(d.starts) == 2 && l.a.drag.asks == 0 }, do: func(l *live) {
			if got := d.starts[1].Paths; !slices.Equal(got, []string{path("folder")}) {
				t.Errorf("a press on the folder handed over %q", got)
			}
			x, y := l.at(40, 20)
			l.send(gui.Event{Type: gui.EventMouseLeave})
			l.send(gui.Event{Type: gui.EventMouseMove, MouseX: x, MouseY: y}) // The pointer is back, with no button
			l.click(folderCol, folderRow, gui.MouseLeft, 0)                   // Within a double click of the press dragged
			l.press(t, "down")                                                // Handled after the click
		}},
		// The screen has stood still for a while by then: were the folder entered, its
		// listing would have come.
		{name: "a click after a drag that was dropped is a first click", when: func(l *live) bool { return d.settled(l, !strings.HasPrefix(status(l), " folder ")) }, do: func(l *live) {
			if strings.Contains(header(l), "/folder ") {
				t.Fatalf("the click after the drag was taken for a double click, and entered the folder:\n%s", l.screen())
			}
			// The same once more, the drag given up over the window itself.
			l.gesture(folderCol, folderRow)
		}},
		{name: "the folder dragged again", when: func(l *live) bool { return len(d.starts) == 3 && l.a.drag.asks == 0 }, do: func(l *live) {
			l.send(gui.Event{Type: gui.EventMouseLeave})
			l.click(folderCol, folderRow, gui.MouseLeft, 0)
			l.press(t, "down")
		}},
		{name: "a click after a drag that was given up is a first click", when: func(l *live) bool { return d.settled(l, !strings.HasPrefix(status(l), " folder ")) }, do: func(l *live) {
			if strings.Contains(header(l), "/folder ") {
				t.Fatalf("the click after the drag was taken for a double click, and entered the folder:\n%s", l.screen())
			}
			if _, notices, started := l.cs.drags(); len(notices) != 0 || started != 3 {
				t.Errorf("notices %q, told of %d started", notices, started)
			}
			l.press(t, "*") // Every file selected, the folder not
		}},
		{name: "the selection, on the screen for a while", when: func(l *live) bool {
			return d.settled(l, l.shows(fmt.Sprintf("%d selected", len(names)+1)))
		}, do: func(l *live) {
			l.gesture(leftEntry(l, "second.txt")) // A selected entry: the selection
		}},
		{name: "the selection dragged", when: func(l *live) bool { return len(d.starts) == 4 && l.a.drag.asks == 0 }, do: func(l *live) {
			want := []string{path("link")}
			for _, name := range names {
				want = append(want, path(name))
			}
			got := slices.Clone(d.starts[3].Paths)
			slices.Sort(got)
			slices.Sort(want)
			if !slices.Equal(got, want) {
				t.Errorf("a press on a selected entry handed over\n%q, want the selection:\n%q", got, want)
			}
			checkURIList(t, d.starts[3].Paths)
			// go-gui's own start makes the same URIs, and on a window with no window
			// system behind it stops there: no name is one it cannot write.
			if err := l.a.win.StartFileDrag(d.starts[3]); !errors.Is(err, gui.ErrFileDragUnsupported) {
				t.Errorf("go-gui's answer for these paths on a test window: %v", err)
			}
			_, notices, _ := l.cs.drags()
			if len(notices) != 1 || !strings.HasPrefix(notices[0], fmt.Sprintf("Dragging %d items", len(names)+1)) || !strings.Contains(notices[0], "Link: link → plain.txt") {
				t.Errorf("the notices are %q, want one: how many are dragged, and where the link leads", notices)
			}
			l.send(gui.Event{Type: gui.EventMouseLeave})
			l.gesture(folderCol, folderRow) // Not selected: itself alone
		}},
		{name: "an entry that is not selected dragged", when: func(l *live) bool { return len(d.starts) == 5 && l.a.drag.asks == 0 }, do: func(l *live) {
			if got := d.starts[4].Paths; !slices.Equal(got, []string{path("folder")}) {
				t.Errorf("a press on an entry that is not selected handed over %q", got)
			}
			if _, notices, started := l.cs.drags(); len(notices) != 1 || started != 5 {
				t.Errorf("notices %q, told of %d started", notices, started)
			}
		}},
	})
	for i, cfg := range d.starts {
		if cfg.Actions != gui.DragCopy || cfg.OnDone != nil {
			t.Errorf("drag %d: actions %d, OnDone set: %v", i, cfg.Actions, cfg.OnDone != nil)
		}
	}
	for _, name := range append(names, "folder", "link") { // Nothing is done to a file
		if _, err := os.Lstat(path(name)); err != nil {
			t.Errorf("after the drags: %v", err)
		}
	}
	if l.a.ptr.anyHeld() {
		t.Errorf("a button is down at the end: %v", l.a.ptr.held)
	}
}

// What Twin refuses reaches the status bar, once, and nothing is handed over; what is no
// entry is silent.
func TestLiveDragRefused(t *testing.T) {
	isolate(t)
	outside := t.TempDir()
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		if err := os.WriteFile(name, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), "out"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir("many", 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range dragPathsMax + 1 {
		if err := os.WriteFile(filepath.Join("many", fmt.Sprintf("f%04d", i)), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var d liveDrag
	listed := func(l *live) bool { return l.inBoth("a.txt") && l.inBoth("b.txt") }
	header := func(l *live) string { return l.rowText(0, 0, l.a.cols/2) }
	// got waits for answer n, and for it to be back at the window.
	got := func(n int) func(l *live) bool {
		return func(l *live) bool {
			answers, _, _ := l.cs.drags()
			return len(answers) == n && l.a.drag.asks == 0
		}
	}
	// last is the answer that came last, checked: a refusal that names why, said once, or no
	// entry, said nowhere.
	said := 0
	last := func(l *live, what, why string) {
		t.Helper()
		answers, notices, started := l.cs.drags()
		got := answers[len(answers)-1]
		if len(d.starts) != 0 || started != 0 {
			t.Errorf("%s: %d drags handed over, told of %d started", what, len(d.starts), started)
		}
		if why == "" {
			if !errors.Is(got.err, twin.ErrNothingToDrag) || len(notices) != said {
				t.Errorf("%s: the answer is %v and the notices %q, want no entry and nothing said", what, got.err, notices[said:])
			}
			return
		}
		said++
		if got.err == nil || !strings.Contains(got.err.Error(), why) || len(notices) != said || notices[said-1] != got.err.Error() {
			t.Errorf("%s: the answer is %v and the notices %q, want a refusal with %q, said once", what, got.err, notices, why)
		}
	}
	runLiveWith(t, 1000, 700, d.hooks(), []step{
		{name: "the listing, on the screen for a while", when: func(l *live) bool { return d.settled(l, listed(l)) }, do: func(l *live) {
			l.gesture(leftEntry(l, "out"))
		}},
		{name: "a link that leaves the folder", when: got(1), do: func(l *live) {
			last(l, "a link out", "a link that is absolute or leaves this folder cannot be dragged")
			l.send(gui.Event{Type: gui.EventMouseUp, MouseX: 1, MouseY: 1, MouseButton: gui.MouseLeft, Modifiers: gui.ModLMB})
			l.gesture(leftEntry(l, ".."))
		}},
		{name: "the folder above", when: got(2), do: func(l *live) {
			last(l, "..", "the folder above cannot be dragged")
			l.gesture(3, l.a.rows-6) // In the pane, below its entries
		}},
		{name: "no entry", when: got(3), do: func(l *live) {
			last(l, "below the entries", "")
			l.gesture(1, 0) // The pane's header: the first folder of its path
		}},
		{name: "the header", when: got(4), do: func(l *live) {
			last(l, "the header", "")
			l.gesture(5, l.a.rows-1) // The key bar: its action is disabled or opens something; either way no entry
		}},
		{name: "the key bar", when: got(5), do: func(l *live) {
			last(l, "the key bar", "")
			l.press(t, "esc") // Whatever the key bar's key opened
			l.press(t, "f7")
		}},
		{name: "a dialog", when: func(l *live) bool { return l.shows("Create folder:") }, do: func(l *live) {
			l.gesture(leftEntry(l, "a.txt"))
		}},
		{name: "under a dialog", when: got(6), do: func(l *live) {
			last(l, "under a dialog", "")
			l.press(t, "esc")
		}},
		// A row that changed a moment ago: selected with the key just before the press, so
		// the frame that shows it is not on the screen yet, however fast the machine.
		{name: "the dialog closed, on the screen for a while", when: func(l *live) bool { return d.settled(l, listed(l) && !l.shows("Create folder:")) }, do: func(l *live) {
			l.press(t, "*")
			l.gesture(leftEntry(l, "b.txt"))
		}},
		{name: "a selection made as the button went down", when: got(7), do: func(l *live) {
			last(l, "just selected", "just changed")
			l.send(gui.Event{Type: gui.EventMouseUp, MouseX: 1, MouseY: 1, MouseButton: gui.MouseLeft, Modifiers: gui.ModLMB})
			// Too many: a folder of one more file than a drag takes, all selected.
			col, row := leftEntry(l, "many")
			l.click(col, row, gui.MouseLeft, 0)
			l.press(t, "enter")
		}},
		{name: "the folder of many", when: func(l *live) bool { return strings.Contains(header(l), "/many ") && l.shows("f0000") }, do: func(l *live) {
			l.press(t, "*")
		}},
		{name: "all of them selected, on the screen for a while", when: func(l *live) bool {
			return d.settled(l, strings.Contains(header(l), "/many ") && l.shows(fmt.Sprintf("%d selected", dragPathsMax+1)))
		}, do: func(l *live) {
			l.gesture(leftEntry(l, "f0001"))
		}},
		{name: "more than a drag takes", when: got(8), do: func(l *live) {
			last(l, "too many", fmt.Sprintf("%d items are selected, and a drag takes at most %d", dragPathsMax+1, dragPathsMax))
		}},
	})
}

// The names a list must not be fooled by, on their own: each is one line, its own.
func TestDragURIList(t *testing.T) {
	paths := make([]string, len(hostileNames))
	for i, name := range hostileNames {
		paths[i] = "/tmp/a dir/" + name
	}
	checkURIList(t, paths)
	checkURIList(t, []string{"/x/file:\r\nfile:///etc/passwd", "//two/slashes", "/"})
	list, _ := uriList(t, []string{"/x/cr\r\nlf", "/x/file:\r\nfile:///etc/passwd"})
	if want := "file:///x/cr%0D%0Alf\r\nfile:///x/file%3A%0D%0Afile%3A///etc/passwd\r\n"; list != want {
		t.Errorf("the list is %q, want %q", list, want)
	}
	// What is no path of a file is no URI, and go-gui's start refuses it before anything
	// else: a relative path, and one with a NUL.
	for _, bad := range []string{"relative/path", "", "/x/nul\x00byte"} {
		if u, err := gui.FileURI(bad); err == nil {
			t.Errorf("%q has the URI %q", bad, u)
		}
	}
}

// A drag that did not start, tried again at once, opens nothing and runs nothing: the press
// after one that became a drag attempt is a click of its own, never the second of a double
// click, which is Enter on the entry and runs the program of its [[open]] rule. The three
// ways a drag does not start: the button let go before Twin answered, Twin's refusal (which
// says "press again"), a window system that has not ended the last drag, and one that cannot
// drag at all, at its first try and at every later one, when Twin is no longer asked. A
// double click with no move between still opens.
func TestLiveDragTriedAgain(t *testing.T) {
	isolate(t)
	outside := t.TempDir()
	marker := filepath.Join(outside, "ran")
	opener := filepath.Join(outside, "opener")
	if err := os.WriteFile(opener, []byte("#!/bin/sh\necho \"$1\" >> '"+marker+"'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "twin", "config.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("[[open]]\nmatch = \"*.run\"\ncommand = [\""+opener+"\", \"{}\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile("tool.run", []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "secret"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret"), "out.run"); err != nil { // Refused: it leaves the folder
		t.Fatal(err)
	}
	var d liveDrag
	listed := func(l *live) bool { return l.inBoth("tool.run") && l.inBoth("out.run") }
	// again is the button let go and pressed again on the same cell, at once.
	again := func(l *live, col, row int) {
		x, y := l.at(col, row)
		l.send(gui.Event{Type: gui.EventMouseUp, MouseX: x, MouseY: y, MouseButton: gui.MouseLeft, Modifiers: gui.ModLMB})
		l.click(col, row, gui.MouseLeft, 0)
	}
	// ran is what the opener was run with so far.
	ran := func() string {
		text, err := os.ReadFile(marker)
		if err != nil && !os.IsNotExist(err) {
			t.Fatal(err)
		}
		return string(text)
	}
	// quiet is the screen standing still for a while after the answers came: a program an
	// Enter started would have run by then.
	quiet := func(l *live) bool { return d.settled(l, listed(l)) }
	nothingRan := func(l *live, what string) {
		t.Helper()
		if got := ran(); got != "" {
			t.Errorf("%s: the press after it was taken for a double click, and ran the opener with %q", what, got)
			if err := os.Remove(marker); err != nil { // The next case is judged alone
				t.Fatal(err)
			}
		}
		if _, _, started := l.cs.drags(); started != 0 || !l.shows("tool.run") {
			t.Errorf("%s: told of %d drags started; the screen:\n%s", what, started, l.screen())
		}
	}
	var col, row int
	asks := 0
	// answered waits for one more answer of Twin's to be back at the window.
	answered := func(l *live) bool {
		answers, _, _ := l.cs.drags()
		return len(answers) == asks+1 && l.a.drag.asks == 0
	}
	runLiveWith(t, 1000, 700, d.hooks(), []step{
		{name: "the listing, on the screen for a while", when: quiet, do: func(l *live) {
			// Let go before Twin has answered, and pressed again.
			col, row = leftEntry(l, "tool.run")
			l.gesture(col, row)
			again(l, col, row)
		}},
		{name: "let go before the answer", when: quiet, do: func(l *live) {
			nothingRan(l, "let go before the answer")
			if len(d.starts) != 0 {
				t.Errorf("%d drags were handed over", len(d.starts))
			}
			answers, _, _ := l.cs.drags()
			asks = len(answers)
			col, row = leftEntry(l, "out.run")
			l.gesture(col, row)
		}},
		{name: "refused by Twin", when: answered, do: func(l *live) {
			answers, notices, _ := l.cs.drags()
			if got := answers[asks].err; got == nil || !strings.Contains(got.Error(), "leaves this folder") || len(notices) != 1 {
				t.Errorf("the answer is %v, the notices %q", got, notices)
			}
			again(l, col, row)
		}},
		{name: "pressed again after the refusal", when: quiet, do: func(l *live) {
			nothingRan(l, "refused by Twin")
			answers, _, _ := l.cs.drags()
			asks = len(answers)
			d.err = gui.ErrFileDragBusy
			col, row = leftEntry(l, "tool.run")
			l.gesture(col, row)
		}},
		{name: "the window system is busy", when: answered, do: func(l *live) {
			if _, notices, _ := l.cs.drags(); len(d.starts) != 1 || !slices.Equal(d.starts[0].Paths, []string{filepath.Join(dir, "tool.run")}) || !slices.Contains(notices, dragBusyNote) {
				t.Errorf("handed over %v, the notices %q", d.starts, notices)
			}
			again(l, col, row)
		}},
		{name: "pressed again after it was busy", when: quiet, do: func(l *live) {
			nothingRan(l, "the window system busy")
			if n := l.cs.triedCount(); n != 3 {
				t.Errorf("Twin was told of %d drag attempts, want 3", n)
			}
			// A window system that cannot drag at all (X11): said at the first try.
			answers, _, _ := l.cs.drags()
			asks = len(answers)
			d.err = gui.ErrFileDragUnsupported
			l.gesture(col, row)
		}},
		{name: "the window system cannot drag", when: answered, do: func(l *live) {
			if _, notices, _ := l.cs.drags(); !slices.Contains(notices, dragUnsupportedNote) || !l.a.drag.unsupported {
				t.Errorf("the notices %q", notices)
			}
			again(l, col, row)
		}},
		{name: "pressed again where the window cannot drag", when: quiet, do: func(l *live) {
			nothingRan(l, "the window system cannot drag")
			// And from now on, when Twin is asked nothing any more.
			l.gesture(col, row)
			again(l, col, row)
		}},
		{name: "dragged again where the window cannot drag", when: quiet, do: func(l *live) {
			nothingRan(l, "the window system known not to drag")
			answers, notices, _ := l.cs.drags()
			if n := l.cs.triedCount(); n != 5 || len(answers) != asks+1 || len(notices) != 3 {
				t.Errorf("Twin was told of %d drag attempts, want 5; asked %d times, want %d; the notices %q", n, len(answers), asks+1, notices)
			}
			// A double click, the pointer still: Enter, as ever.
			l.click(col, row, gui.MouseLeft, 0)
			l.click(col, row, gui.MouseLeft, 0)
		}},
		{name: "a double click opens", when: func(l *live) bool { return ran() != "" && quiet(l) }, do: func(l *live) {
			if got, want := ran(), filepath.Join(dir, "tool.run")+"\n"; got != want {
				t.Errorf("a double click ran the opener with %q, want once with %q", got, want)
			}
		}},
	})
}
