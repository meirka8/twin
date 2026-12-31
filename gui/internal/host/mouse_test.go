package host

import (
	"fmt"
	"math"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/go-gui-org/go-gui/gui"

	"github.com/meirka8/twin/internal/twin"
)

// mouseRig is the pointer's translation with a grid and a clock of the test's.
type mouseRig struct {
	p          pointer
	m          metrics
	cols, rows int
	now        time.Time
}

// do is what an event sends Twin.
func (r *mouseRig) do(e gui.Event) []tea.Msg {
	return r.p.event(nil, &e, r.m, r.cols, r.rows, r.now)
}

// at is the middle of a cell, as a backend reports the pointer.
func (r *mouseRig) at(col, row int) (x, y float32) {
	return r.m.px(col*r.m.cellW + r.m.cellW/2), r.m.px(row*r.m.cellH + r.m.cellH/2)
}

// ev is an event of the mouse at a cell.
func (r *mouseRig) ev(typ gui.EventType, col, row int, button gui.MouseButton, mods gui.Modifier) gui.Event {
	x, y := r.at(col, row)
	return gui.Event{Type: typ, MouseX: x, MouseY: y, MouseButton: button, Modifiers: mods}
}

// scroll is a scroll of lines at a cell.
func (r *mouseRig) scroll(col, row int, dx, dy float32, precise bool) []tea.Msg {
	x, y := r.at(col, row)
	return r.do(gui.Event{Type: gui.EventMouseScroll, MouseX: x, MouseY: y, ScrollX: dx, ScrollY: dy, ScrollPrecise: precise})
}

// wheels counts the wheel messages in msgs by their direction; anything else fails the
// test.
func wheels(t *testing.T, msgs []tea.Msg) map[tea.MouseButton]int {
	t.Helper()
	n := map[tea.MouseButton]int{}
	for _, msg := range msgs {
		w, ok := msg.(tea.MouseWheelMsg)
		if !ok {
			t.Fatalf("a scroll sent %T", msg)
		}
		n[w.Button]++
	}
	return n
}

// The pointer's place in pixels is the cell it is over, at whole and fractional scales, on
// every pixel of a cell and outside the grid; a press, a release and a move while a
// button is down are Twin's click, release and motion with the button and the modifiers;
// the wheel is a message for every three lines, a touchpad's small moves added up. Then
// Twin itself: a click makes the other pane the active one and moves the cursor, a double
// click enters a folder, the wheel scrolls, a click on the key bar runs the action.
func TestMouseCells(t *testing.T) {
	const cols, rows = 80, 24
	for _, scale := range []float32{1, 1.25, 1.5, 2} {
		m := newMetrics(nil, scale)
		cell := func(x, y float32) [2]int {
			col, row, ok := m.cellAt(x, y, cols, rows)
			if !ok {
				t.Fatalf("scale %v: no cell at %v, %v", scale, x, y)
			}
			return [2]int{col, row}
		}
		for _, col := range []int{0, 1, 2, 3, 39, 40, 78, 79} {
			for _, row := range []int{0, 1, 11, 22, 23} {
				// Every device pixel of the cell's width and height, as X11 reports it (the
				// whole pixel divided by the scale) and half a pixel further (Wayland's
				// fractions).
				for dx := range m.cellW {
					for _, dy := range []int{0, m.cellH / 2, m.cellH - 1} {
						for _, part := range []float32{0, 0.5} {
							x, y := (float32(col*m.cellW+dx)+part)/scale, (float32(row*m.cellH+dy)+part)/scale
							if got := cell(x, y); got != [2]int{col, row} {
								t.Fatalf("scale %v: the pixel %d+%v, %d+%v of cell %d, %d is in cell %v", scale, dx, part, dy, part, col, row, got)
							}
						}
					}
				}
			}
		}
		// Outside the grid: the nearest cell. The strip right of the last column and below
		// the last row is the window's rest, and a release may come from anywhere.
		w, h := m.px(cols*m.cellW), m.px(rows*m.cellH)
		nan, inf := float32(math.NaN()), float32(math.Inf(1))
		for _, tc := range []struct {
			x, y float32
			want [2]int
		}{
			{-1, -1, [2]int{0, 0}}, {-500, 20, [2]int{0, cell(0, 20)[1]}}, {w, 0, [2]int{cols - 1, 0}}, {w + 3, h + 3, [2]int{cols - 1, rows - 1}},
			{0, h, [2]int{0, rows - 1}}, {1e9, 1e9, [2]int{cols - 1, rows - 1}}, {nan, nan, [2]int{0, 0}},
			{inf, -inf, [2]int{cols - 1, 0}}, {-inf, inf, [2]int{0, rows - 1}},
		} {
			if got := cell(tc.x, tc.y); got != tc.want {
				t.Errorf("scale %v: the point %v, %v is in cell %v, want %v", scale, tc.x, tc.y, got, tc.want)
			}
		}
		for _, size := range [][2]int{{0, 0}, {0, 5}, {5, 0}, {-1, -1}} {
			if _, _, ok := m.cellAt(10, 10, size[0], size[1]); ok {
				t.Errorf("scale %v: a grid of %v has a cell", scale, size)
			}
		}
	}

	// Buttons, modifiers, motion.
	r := &mouseRig{m: newMetrics(nil, 1.5), cols: cols, rows: rows, now: time.Unix(1000, 0)}
	one := func(what string, got []tea.Msg, want tea.Msg) {
		t.Helper()
		if len(got) != 1 || got[0] != want {
			t.Errorf("%s: Twin is sent %v, want %v", what, got, want)
		}
	}
	none := func(what string, got []tea.Msg) {
		t.Helper()
		if len(got) != 0 {
			t.Errorf("%s: Twin is sent %v", what, got)
		}
	}
	for _, b := range []struct {
		gui  gui.MouseButton
		tea  tea.MouseButton
		held gui.Modifier // What a backend adds to a move's modifiers while it is down
	}{{gui.MouseLeft, tea.MouseLeft, gui.ModLMB}, {gui.MouseMiddle, tea.MouseMiddle, gui.ModMMB}, {gui.MouseRight, tea.MouseRight, gui.ModRMB}} {
		for _, mods := range []struct {
			gui gui.Modifier
			tea tea.KeyMod
		}{
			{0, 0}, {gui.ModShift, tea.ModShift}, {gui.ModCtrl, tea.ModCtrl}, {gui.ModAlt, tea.ModAlt},
			{gui.ModCtrl | gui.ModShift | gui.ModAlt, tea.ModCtrl | tea.ModShift | tea.ModAlt},
			// The buttons a backend says are held, AltGr and Super are not a click's modifiers.
			{gui.ModLMB | gui.ModRMB | gui.ModMMB | gui.ModAltGr | gui.ModSuper, 0},
		} {
			what := fmt.Sprintf("button %d with modifiers %v", b.gui, mods.gui)
			none(what+": a move with no button down", r.do(r.ev(gui.EventMouseMove, 9, 9, 0, mods.gui)))
			one(what+": the press", r.do(r.ev(gui.EventMouseDown, 3, 4, b.gui, mods.gui)), tea.MouseClickMsg{X: 3, Y: 4, Button: b.tea, Mod: mods.tea})
			if p := r.p.press; !p.down || p.col != 3 || p.row != 4 || p.button != b.tea || p.mod != mods.tea || !p.at.Equal(r.now) {
				t.Errorf("%s: the press kept is %+v", what, p)
			}
			x, y := r.at(3, 4)
			none(what+": a move inside the cell", r.do(gui.Event{Type: gui.EventMouseMove, MouseX: x + 1, MouseY: y + 1, Modifiers: mods.gui | b.held}))
			one(what+": a move to another cell", r.do(r.ev(gui.EventMouseMove, 5, 4, 0, mods.gui|b.held)), tea.MouseMotionMsg{X: 5, Y: 4, Button: b.tea, Mod: mods.tea})
			none(what+": a move inside that cell", r.do(r.ev(gui.EventMouseMove, 5, 4, 0, mods.gui|b.held)))
			one(what+": a move out of the window", r.do(gui.Event{Type: gui.EventMouseMove, MouseX: -40, MouseY: 1e6, Modifiers: mods.gui | b.held}), tea.MouseMotionMsg{X: 0, Y: rows - 1, Button: b.tea, Mod: mods.tea})
			one(what+": the release", r.do(r.ev(gui.EventMouseUp, 7, 8, b.gui, mods.gui)), tea.MouseReleaseMsg{X: 7, Y: 8, Button: b.tea, Mod: mods.tea})
			if r.p.press.down || r.p.press.col != 3 {
				t.Errorf("%s: after the release the press kept is %+v", what, r.p.press)
			}
			none(what+": a move after the release", r.do(r.ev(gui.EventMouseMove, 9, 9, 0, mods.gui)))
			none(what+": a second release", r.do(r.ev(gui.EventMouseUp, 7, 8, b.gui, mods.gui)))
		}
	}
	// Two buttons: a move names the one pressed first, then the one still down.
	one("the left button", r.do(r.ev(gui.EventMouseDown, 1, 1, gui.MouseLeft, 0)), tea.MouseClickMsg{X: 1, Y: 1, Button: tea.MouseLeft})
	one("the right button with it", r.do(r.ev(gui.EventMouseDown, 1, 1, gui.MouseRight, 0)), tea.MouseClickMsg{X: 1, Y: 1, Button: tea.MouseRight})
	one("a move with both", r.do(r.ev(gui.EventMouseMove, 2, 1, 0, gui.ModLMB|gui.ModRMB)), tea.MouseMotionMsg{X: 2, Y: 1, Button: tea.MouseLeft})
	one("the left released", r.do(r.ev(gui.EventMouseUp, 2, 1, gui.MouseLeft, 0)), tea.MouseReleaseMsg{X: 2, Y: 1, Button: tea.MouseLeft})
	one("a move with the right", r.do(r.ev(gui.EventMouseMove, 3, 1, 0, gui.ModRMB)), tea.MouseMotionMsg{X: 3, Y: 1, Button: tea.MouseRight})
	one("the right released", r.do(r.ev(gui.EventMouseUp, 3, 1, gui.MouseRight, 0)), tea.MouseReleaseMsg{X: 3, Y: 1, Button: tea.MouseRight})
	// A release that never comes. On Wayland the compositor can take the pointer from the
	// window while a button is down: a leave follows, no release, and the next move has no
	// button in its modifiers. That move is the release, and the press is no longer down.
	one("a press before the pointer is taken", r.do(r.ev(gui.EventMouseDown, 4, 4, gui.MouseLeft, 0)), tea.MouseClickMsg{X: 4, Y: 4, Button: tea.MouseLeft})
	none("the pointer leaves with the button down", r.do(gui.Event{Type: gui.EventMouseLeave}))
	if !r.p.press.down || !r.p.anyHeld() {
		t.Errorf("after the pointer left with the button down the press kept is %+v", r.p.press) // X11 sends its moves and its release yet
	}
	one("a move with no button after it", r.do(r.ev(gui.EventMouseMove, 9, 9, 0, gui.ModShift)), tea.MouseReleaseMsg{X: 9, Y: 9, Button: tea.MouseLeft, Mod: tea.ModShift})
	if r.p.press.down || r.p.anyHeld() {
		t.Errorf("after a move with no button the press kept is %+v, buttons down %v", r.p.press, r.p.held)
	}
	none("another move", r.do(r.ev(gui.EventMouseMove, 10, 9, 0, 0)))
	none("a release that comes after all", r.do(r.ev(gui.EventMouseUp, 10, 9, gui.MouseLeft, 0)))
	// Of two buttons down, only the one the move no longer names is released.
	r.do(r.ev(gui.EventMouseDown, 1, 1, gui.MouseLeft, 0))
	r.do(r.ev(gui.EventMouseDown, 1, 1, gui.MouseRight, gui.ModLMB))
	got := r.do(r.ev(gui.EventMouseMove, 2, 2, 0, gui.ModRMB))
	if !slices.Equal(got, []tea.Msg{tea.MouseReleaseMsg{X: 2, Y: 2, Button: tea.MouseLeft}, tea.MouseMotionMsg{X: 2, Y: 2, Button: tea.MouseRight}}) {
		t.Errorf("a move that names one of two buttons down: %v", got)
	}
	if r.p.press.down != true || r.p.press.button != tea.MouseRight {
		t.Errorf("the press kept is %+v, want the right button's, down", r.p.press)
	}
	one("the right released", r.do(r.ev(gui.EventMouseUp, 2, 2, gui.MouseRight, gui.ModRMB)), tea.MouseReleaseMsg{X: 2, Y: 2, Button: tea.MouseRight})
	// The grid loses its last cell with a button down (a window made tiny): the button is
	// released for Twin where it was, once.
	one("a press before the grid is gone", r.do(r.ev(gui.EventMouseDown, 6, 3, gui.MouseLeft, 0)), tea.MouseClickMsg{X: 6, Y: 3, Button: tea.MouseLeft})
	r.cols, r.rows = 0, 0
	one("a move with no cell left", r.do(gui.Event{Type: gui.EventMouseMove, MouseX: 1, MouseY: 1, Modifiers: gui.ModLMB}), tea.MouseReleaseMsg{X: 6, Y: 3, Button: tea.MouseLeft})
	if r.p.press.down || r.p.anyHeld() {
		t.Errorf("with no cell left the press kept is %+v, buttons down %v", r.p.press, r.p.held)
	}
	none("its release with no cell left", r.do(gui.Event{Type: gui.EventMouseUp, MouseX: 1, MouseY: 1, Modifiers: gui.ModLMB}))
	r.cols, r.rows = cols, rows
	none("its release with cells again", r.do(r.ev(gui.EventMouseUp, 6, 3, gui.MouseLeft, gui.ModLMB)))
	// A button go-gui has no name for, and a grid with no cell: nothing.
	none("another button", r.do(r.ev(gui.EventMouseDown, 1, 1, gui.MouseInvalid, 0)))
	empty := &mouseRig{m: r.m, now: r.now}
	none("a press with no cells", empty.do(gui.Event{Type: gui.EventMouseDown, MouseX: 5, MouseY: 5}))
	none("a scroll with no cells", empty.do(gui.Event{Type: gui.EventMouseScroll, MouseX: 5, MouseY: 5, ScrollY: -3}))

	// The wheel: a notch is three lines and one message, at the cell and with the modifiers.
	x, y := r.at(10, 6)
	one("a notch down", r.do(gui.Event{Type: gui.EventMouseScroll, MouseX: x, MouseY: y, ScrollY: -3, Modifiers: gui.ModCtrl | gui.ModLMB}),
		tea.MouseWheelMsg{X: 10, Y: 6, Button: tea.MouseWheelDown, Mod: tea.ModCtrl})
	one("a notch up", r.scroll(10, 6, 0, 3, false), tea.MouseWheelMsg{X: 10, Y: 6, Button: tea.MouseWheelUp})
	one("a notch left", r.scroll(10, 6, 3, 0, false), tea.MouseWheelMsg{X: 10, Y: 6, Button: tea.MouseWheelLeft})
	one("a notch right", r.scroll(10, 6, -3, 0, false), tea.MouseWheelMsg{X: 10, Y: 6, Button: tea.MouseWheelRight})
	if n := wheels(t, r.scroll(10, 6, 0, -9, false)); n[tea.MouseWheelDown] != 3 || len(n) != 1 {
		t.Errorf("three notches at once: %v", n)
	}
	// A wheel with finer steps: four quarters of a notch are one.
	total := 0
	for i := range 8 {
		got := r.scroll(10, 6, 0, -0.75, false)
		total += len(got)
		if want := (i + 1) / 4; total != want {
			t.Errorf("after %d quarter notches %d messages were sent, want %d", i+1, total, want)
		}
	}
	// A touchpad: small moves add up, and a move the other way does not take them back.
	r.now = r.now.Add(time.Minute)
	total = 0
	for range 32 {
		total += wheels(t, r.scroll(10, 6, 0, -0.375, true))[tea.MouseWheelDown]
	}
	if total != 4 { // 12 lines
		t.Errorf("32 moves of 0.375 lines sent %d messages, want 4", total)
	}
	none("two more lines", r.scroll(10, 6, 0, -2, true))
	none("a little the other way", r.scroll(10, 6, 0, 0.5, true))
	none("and back again: what was left is gone", r.scroll(10, 6, 0, -2.5, true))
	one("the rest of a notch", r.scroll(10, 6, 0, -0.5, true), tea.MouseWheelMsg{X: 10, Y: 6, Button: tea.MouseWheelDown})
	// What is left does not wait for long, nor for the pointer to come back.
	none("most of a notch", r.scroll(10, 6, 0, -2.9, true))
	r.now = r.now.Add(wheelPause + time.Millisecond)
	none("a little after a pause", r.scroll(10, 6, 0, -0.2, true))
	none("more", r.scroll(10, 6, 0, -2.7, true))
	none("the pointer leaves", r.do(gui.Event{Type: gui.EventMouseLeave}))
	none("a little after it came back", r.scroll(10, 6, 0, -0.2, true))
	// Both axes at once, and what is no number.
	if n := wheels(t, r.scroll(10, 6, 6, -3, false)); n[tea.MouseWheelDown] != 1 || n[tea.MouseWheelLeft] != 2 || len(n) != 2 {
		t.Errorf("a scroll on both axes: %v", n)
	}
	none("a scroll of nothing", r.scroll(10, 6, 0, 0, false))
	none("a scroll of no number", r.scroll(10, 6, float32(math.NaN()), float32(math.Inf(-1)), true))
	// A fling does not flood Twin, and leaves nothing behind.
	if n := wheels(t, r.scroll(10, 6, 0, -3000, true)); n[tea.MouseWheelDown] != wheelBurst || len(n) != 1 {
		t.Errorf("a scroll of 3000 lines: %v, want %d messages", n, wheelBurst)
	}
	none("after the fling", r.scroll(10, 6, 0, -1, true))

	// Through the window, at a fractional scale.
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	a.win.BackingScale = 1.5
	a.win.TestRender(nil)
	if a.r.m.scale != 1.5 || a.cols < 80 || a.rows < 30 {
		t.Fatalf("the window's grid is %d×%d at scale %v", a.cols, a.rows, a.r.m.scale)
	}
	wr := &mouseRig{m: a.r.m, cols: a.cols, rows: a.rows}
	last := a.rows - 1
	down := wr.ev(gui.EventMouseDown, 20, 7, gui.MouseLeft, gui.ModShift)
	a.win.EventFn(&down)
	if !down.IsHandled {
		t.Error("the press is not consumed")
	}
	for _, e := range []gui.Event{
		wr.ev(gui.EventMouseMove, 20, 7, 0, gui.ModShift|gui.ModLMB),
		wr.ev(gui.EventMouseMove, 21, 9, 0, gui.ModShift|gui.ModLMB),
		{Type: gui.EventMouseUp, MouseX: 5000, MouseY: 5000, MouseButton: gui.MouseLeft}, // Outside the window
		wr.ev(gui.EventMouseMove, 30, 9, 0, 0),
		wr.ev(gui.EventMouseDown, 0, last, gui.MouseRight, 0),
		wr.ev(gui.EventMouseUp, 0, last, gui.MouseRight, 0),
		{Type: gui.EventMouseDown, MouseX: 799.5, MouseY: 599.5, MouseButton: gui.MouseMiddle}, // The window's last pixel
		{Type: gui.EventMouseUp, MouseX: 799.5, MouseY: 599.5, MouseButton: gui.MouseMiddle},
		wr.ev(gui.EventMouseScroll, 40, 3, 0, 0),
	} {
		if e.Type == gui.EventMouseScroll {
			e.ScrollY = -6
		}
		a.win.EventFn(&e)
	}
	a.win.FrameFn()
	want := []tea.Msg{
		tea.MouseClickMsg{X: 20, Y: 7, Button: tea.MouseLeft, Mod: tea.ModShift},
		tea.MouseMotionMsg{X: 21, Y: 9, Button: tea.MouseLeft, Mod: tea.ModShift},
		tea.MouseReleaseMsg{X: a.cols - 1, Y: last, Button: tea.MouseLeft},
		tea.MouseClickMsg{X: 0, Y: last, Button: tea.MouseRight},
		tea.MouseReleaseMsg{X: 0, Y: last, Button: tea.MouseRight},
		tea.MouseClickMsg{X: a.cols - 1, Y: last, Button: tea.MouseMiddle},
		tea.MouseReleaseMsg{X: a.cols - 1, Y: last, Button: tea.MouseMiddle},
		tea.MouseWheelMsg{X: 40, Y: 3, Button: tea.MouseWheelDown},
		tea.MouseWheelMsg{X: 40, Y: 3, Button: tea.MouseWheelDown},
	}
	if got := s.mouse(); !slices.Equal(got, want) {
		t.Errorf("through the window Twin was sent\n%v, want\n%v", got, want)
	}
	if p := a.ptr.press; p.down || p.button != tea.MouseMiddle || p.col != a.cols-1 || p.row != last || p.x != 799.5 || p.at.IsZero() {
		t.Errorf("the press kept is %+v", p)
	}
	if found := a.win.TestFindings(gui.DebugAll); len(found) > 0 {
		t.Errorf("go-gui's checks of the window: %v", found)
	}

	// Twin itself.
	isolate(t)
	if err := os.MkdirAll("dir/inner", 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 40 {
		if err := os.WriteFile(fmt.Sprintf("file%02d", i), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	status := func(l *live) string { return l.rowText(l.a.rows-2, 0, l.a.cols) }
	top := func(l *live) string { return l.rowText(1, 0, l.a.cols/2) } // The left pane's first entry
	header := func(l *live, right bool) string {
		if right {
			return l.rowText(0, l.a.cols/2, l.a.cols)
		}
		return l.rowText(0, 0, l.a.cols/2)
	}
	// inPane is where an entry is in the left or the right pane.
	inPane := func(l *live, name string, right bool) (col, row int) {
		t.Helper()
		from, to := 0, l.a.cols/2
		if right {
			from, to = to, l.a.cols
		}
		for y := 1; y < l.a.rows-3; y++ {
			if text := l.rowText(y, from, to); strings.Contains(text, " "+name+" ") {
				// A cell a character: the names and the borders here are one cell wide.
				return from + utf8.RuneCountInString(text[:strings.Index(text, " "+name+" ")]) + 1, y
			}
		}
		t.Fatalf("no entry %q in that pane:\n%s", name, l.screen())
		return 0, 0
	}
	wheel := func(l *live, lines float32, precise bool) {
		x, y := l.at(10, 5) // Over the left pane
		l.send(gui.Event{Type: gui.EventMouseScroll, MouseX: x, MouseY: y, ScrollY: lines, ScrollPrecise: precise})
	}
	runLive(t, 1000, 400, []step{
		{name: "the listing", when: func(l *live) bool { return l.inBoth("file00") && strings.HasPrefix(status(l), " .. |") }, do: func(l *live) {
			col, row := inPane(l, "dir", true)
			l.click(col, row, gui.MouseLeft, 0)
		}},
		{name: "the cursor on the entry clicked", when: func(l *live) bool { return strings.HasPrefix(status(l), " dir |") }, do: func(l *live) {
			l.press(t, "enter") // The active pane's: the other one, where the click was
		}},
		{name: "the other pane in the folder", when: func(l *live) bool { return strings.Contains(header(l, true), "/dir ") }, do: func(l *live) {
			if strings.Contains(header(l, false), "/dir ") {
				t.Errorf("Enter after a click on the other pane moved the pane that was active:\n%s", l.screen())
			}
			col, row := inPane(l, "inner", true)
			l.click(col+2, row, gui.MouseLeft, 0)
			l.click(col+2, row, gui.MouseLeft, 0)
		}},
		{name: "the folder double clicked", when: func(l *live) bool { return strings.Contains(header(l, true), "/dir/inner ") }, do: func(l *live) {
			col, row := inPane(l, "file05", false)
			l.click(col, row, gui.MouseLeft, 0)
		}},
		{name: "the first pane active again", when: func(l *live) bool { return strings.HasPrefix(status(l), " file05 |") }, do: func(l *live) {
			if got := top(l); !strings.Contains(got, " .. ") {
				t.Errorf("before the wheel the pane's first row is %q", got)
			}
			wheel(l, -3, false) // A notch down
		}},
		{name: "a notch scrolled", when: func(l *live) bool { return strings.Contains(top(l), " file01 ") }, do: func(l *live) {
			for range 5 { // A touchpad: 3.75 lines in small moves
				wheel(l, -0.75, true)
			}
		}},
		{name: "a touchpad scrolled", when: func(l *live) bool { return strings.Contains(top(l), " file04 ") }, do: func(l *live) {
			wheel(l, 6, false) // Two notches up
		}},
		{name: "scrolled back", when: func(l *live) bool { return strings.Contains(top(l), " .. ") }, do: func(l *live) {
			col, row := l.cell("7MkDir")
			if row != l.a.rows-1 {
				t.Fatalf("the key bar's MkDir is on row %d of %d", row, l.a.rows)
			}
			l.click(col+3, row, gui.MouseLeft, 0)
		}},
		{name: "the key bar's action", when: func(l *live) bool { return l.shows("Create folder:") }, do: func(l *live) {
			l.press(t, "esc")
		}},
		{name: "its prompt closed", when: func(l *live) bool { return !l.shows("Create folder:") }},
	})
}

// A click is sent as its event is handled, before the Painted of a frame drawn before it
// that Twin has not been told of yet: Twin stamps a click with what was on the screen
// when it was sent, and that frame may not have been.
func TestClickBeforePainted(t *testing.T) {
	s := newFakeSession(startupGolden(t))
	a := fakeApp(t, s, 800, 600)
	a.win.TestRender(nil) // Frame 1 is drawn
	a.win.FrameFn()       // The loop's next pass: Twin is told
	click := func(col int) {
		x, y := a.r.m.px(col*a.r.m.cellW), a.r.m.px(a.r.m.cellH)
		a.win.EventFn(&gui.Event{Type: gui.EventMouseDown, MouseX: x, MouseY: y})
		a.win.EventFn(&gui.Event{Type: gui.EventMouseUp, MouseX: x, MouseY: y})
	}
	next := startupGolden(t)
	next.Seq = 2
	s.show(next)
	woken(t, a) // The pass that draws frame 2
	if got := s.calls(); !slices.Equal(got, []string{"painted 1"}) {
		t.Fatalf("before the click: %v", got)
	}
	click(3) // Dispatched before the loop's next pass
	sent := []string{"painted 1", "sent tea.MouseClickMsg", "sent tea.MouseReleaseMsg"}
	if got := s.calls(); !slices.Equal(got, sent) {
		t.Fatalf("the click was not sent as its event was handled: %v", got)
	}
	a.win.FrameFn()
	sent = append(sent, "painted 2")
	if got := s.calls(); !slices.Equal(got, sent) {
		t.Fatalf("after the loop's next pass: %v, want %v", got, sent)
	}
	// Several events and a redraw in one pass: every click before the Painted.
	next.Seq = 3
	s.show(next)
	woken(t, a)
	click(4)
	click(5)
	a.win.EventFn(&gui.Event{Type: gui.EventKeyDown, KeyCode: gui.KeyDown})
	click(6)
	for range 3 {
		sent = append(sent, "sent tea.MouseClickMsg", "sent tea.MouseReleaseMsg")
	}
	a.win.FrameFn()
	sent = append(sent, "painted 3")
	if got := s.calls(); !slices.Equal(got, sent) {
		t.Fatalf("three clicks and a redraw: %v, want %v", got, sent)
	}
	// A click handled while nothing is waiting is followed by no Painted of an old frame.
	click(7)
	a.win.FrameFn()
	sent = append(sent, "sent tea.MouseClickMsg", "sent tea.MouseReleaseMsg")
	if got := s.calls(); !slices.Equal(got, sent) {
		t.Fatalf("a click with nothing drawn: %v, want %v", got, sent)
	}
}

// When the window loses the keyboard, the buttons that are down are released for Twin,
// once; nothing of the keyboard or of the wheel is left over for when it comes back, and
// the grid still has the focus then.
func TestFocusLossReleases(t *testing.T) {
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	a.win.TestRender(nil)
	r := &mouseRig{m: a.r.m, cols: a.cols, rows: a.rows}
	send := func(evs ...gui.Event) []tea.Msg { return through(a, s, evs) }

	got := send(
		r.ev(gui.EventMouseDown, 4, 5, gui.MouseLeft, gui.ModCtrl),
		r.ev(gui.EventMouseDown, 4, 5, gui.MouseRight, gui.ModCtrl),
		r.ev(gui.EventMouseMove, 6, 7, 0, gui.ModCtrl|gui.ModLMB|gui.ModRMB),
		gui.Event{Type: gui.EventMouseScroll, MouseX: 10, MouseY: 10, ScrollY: -2, ScrollPrecise: true},
		gui.Event{Type: gui.EventKeyDown, KeyCode: gui.KeyA, TypedKey: gui.KeyA}, // Typing: its character has not come
		gui.Event{Type: gui.EventUnfocused},
	)
	want := []tea.Msg{
		tea.MouseClickMsg{X: 4, Y: 5, Button: tea.MouseLeft, Mod: tea.ModCtrl},
		tea.MouseClickMsg{X: 4, Y: 5, Button: tea.MouseRight, Mod: tea.ModCtrl},
		tea.MouseMotionMsg{X: 6, Y: 7, Button: tea.MouseLeft, Mod: tea.ModCtrl},
		tea.MouseReleaseMsg{X: 6, Y: 7, Button: tea.MouseLeft},
		tea.MouseReleaseMsg{X: 6, Y: 7, Button: tea.MouseRight},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("buttons down and the keyboard lost: Twin was sent\n%v, want\n%v", got, want)
	}
	if a.ptr.press.down || a.ptr.anyHeld() || a.keys.typing {
		t.Errorf("after the keyboard was lost: press %+v, buttons %v, a key waiting %v", a.ptr.press, a.ptr.held, a.keys.typing)
	}
	// Meanwhile go-gui hands the window nothing of the mouse but the wheel and the right
	// button's presses, without their releases: such a press is released at once.
	if got := send(r.ev(gui.EventMouseUp, 6, 7, gui.MouseLeft, 0), r.ev(gui.EventMouseMove, 9, 9, 0, 0), gui.Event{Type: gui.EventUnfocused}); len(got) != 0 {
		t.Errorf("while another window has the keyboard Twin was sent %v", got)
	}
	half := gui.Event{Type: gui.EventMouseScroll, MouseX: 10, MouseY: 10, ScrollY: -1.5, ScrollPrecise: true}
	got = send(
		half, // With the 2 lines of before it would be a notch: they are gone
		r.ev(gui.EventMouseDown, 8, 2, gui.MouseRight, 0),
		r.ev(gui.EventMouseUp, 8, 2, gui.MouseRight, 0),
		r.ev(gui.EventMouseDown, 8, 2, gui.MouseLeft, 0),
		half,
	)
	want = []tea.Msg{
		tea.MouseClickMsg{X: 8, Y: 2, Button: tea.MouseRight},
		tea.MouseReleaseMsg{X: 8, Y: 2, Button: tea.MouseRight},
	}
	if !slices.Equal(got, want) || a.ptr.anyHeld() {
		t.Errorf("a right click and the wheel while another window has the keyboard: Twin was sent\n%v, want\n%v (buttons down: %v)", got, want, a.ptr.held)
	}

	// It comes back: the releases the other window got do not come, and nothing is left
	// but the scroll made over the window meanwhile.
	got = send(
		gui.Event{Type: gui.EventFocused},
		r.ev(gui.EventMouseMove, 12, 3, 0, 0),
		r.ev(gui.EventMouseUp, 12, 3, gui.MouseRight, 0),            // A release with no press: not Twin's
		gui.Event{Type: gui.EventChar, CharCode: 'ש', IMEText: "ש"}, // An input method's, not the A's of before
		half,
	)
	wx, wy, _ := r.m.cellAt(10, 10, r.cols, r.rows)
	want = []tea.Msg{tea.KeyPressMsg{Code: 'ש', Text: "ש"}, tea.MouseWheelMsg{X: wx, Y: wy, Button: tea.MouseWheelDown}}
	if !slices.Equal(got, want) {
		t.Errorf("after the keyboard came back Twin was sent %v, want %v: the character with no key's place, and the notch", got, want)
	}
	// No modifier is left held: Alt+C before, a plain c after.
	alt, _ := usKeyboard.press("alt+c")
	send(alt[0]) // Its key up goes to the other window
	send(gui.Event{Type: gui.EventUnfocused}, gui.Event{Type: gui.EventFocused})
	plain, _ := usKeyboard.press("c")
	if got := keysOf(send(plain...)); !slices.Equal(got, []string{"c"}) {
		t.Errorf("a c after Alt+C and a change of window: %q", got)
	}
	got = send(r.ev(gui.EventMouseDown, 2, 2, gui.MouseLeft, 0), r.ev(gui.EventMouseUp, 2, 2, gui.MouseLeft, 0))
	if len(got) != 2 || got[0] != (tea.MouseClickMsg{X: 2, Y: 2, Button: tea.MouseLeft}) || got[1] != (tea.MouseReleaseMsg{X: 2, Y: 2, Button: tea.MouseLeft}) {
		t.Errorf("a click after the keyboard came back: %v", got)
	}
	a.win.TestRender(nil)
	if got := a.win.FocusID(); got != gridID {
		t.Errorf("after it all the focus is on %q", got)
	}
	if found := a.win.TestFindings(gui.DebugAll); len(found) > 0 {
		t.Errorf("go-gui's checks of the window: %v", found)
	}
}
