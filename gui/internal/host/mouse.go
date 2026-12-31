package host

import (
	"math"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/go-gui-org/go-gui/gui"
)

// The mouse: go-gui's pointer events as what a terminal in cell-motion mode sends Twin
// (internal/twin/mouse.go), with the pointer's place in cells.
//
// What go-gui sends, on X11 and on Wayland alike: a press and a release with the button
// (left, middle, right; the others never arrive), a move, and a scroll, each with the
// pointer in logical pixels from the window's top left corner (device pixels divided by
// the scale) and the modifiers held. A scroll is in lines of text, positive up and to the
// left: 3 for a notch of a wheel (parts of 3 for a wheel with finer steps), and for a
// touchpad a fraction for every move of the fingers (ScrollPrecise). A release may come
// from outside the window, where the press holds the pointer; none comes once the window
// has lost the keyboard, nor on Wayland once the compositor has taken the pointer. Both
// backends say in a move's Modifiers which buttons are down (ModLMB, ModMMB, ModRMB).
//
// Rules:
//
//   - A cell is found by the metrics the grid is drawn by: the device pixel over the
//     cell's size, kept within the grid, so a press on the strip right of the last column
//     or below the last row (what is left of a window that is no whole number of cells)
//     is one on the last. With no cells there is nothing to send.
//   - A press is a tea.MouseClickMsg, sent as its event is handled and never queued here:
//     a session stamps a click when it is sent, with the frames it had been told were on
//     the screen by then, so a click goes before the Painted that app.onDraw queued for
//     a frame drawn meanwhile (app.onDraw says how far that holds on X11, and why the
//     rest is safe). Twin tells a double click itself from two clicks, so none is made
//     up here.
//   - A move is sent only while a button is down and only when it reaches another cell,
//     with the button first pressed of those down; a release always. A move that says a
//     button is no longer down is its release: the real one never came.
//   - The wheel: Twin scrolls three rows for every tea.MouseWheelMsg, which is what a
//     notch is here too, so the lines scrolled are added up for each axis and a
//     message is sent for every wheelLines of them. What is left of a touchpad's move is
//     kept for the next, but not after a change of direction, a pause, or the pointer or
//     the keyboard leaving the window; one event sends at most wheelBurst messages and
//     drops the rest, so a fling does not flood Twin.
//   - Shift, Alt and Ctrl go with every message, as a terminal reports them.
//   - When the window loses the keyboard, or its grid has no cell left, the buttons still
//     down are released for Twin (blur): their releases will never come, or would name no
//     cell.
//   - The last press stays in pointer.press (the cell, the place, the time, whether the
//     button is still down, and its number: every press has its own), where the drag of
//     files out of the window starts from (drag.go). down is true only while the button
//     is: every rule above that releases a button clears it.
//
// Twin ignores all of it while [view] mouse is off; it is sent all the same.

const (
	// wheelLines is a notch of the wheel in go-gui's lines, on Linux.
	wheelLines = 3
	// wheelBurst is the most wheel messages one scroll event sends.
	wheelBurst = 8
	// wheelPause is how long after a scroll what was left of it still counts.
	wheelPause = 500 * time.Millisecond
)

// edgeSlack is how far before a device pixel's edge a point counts as on it.
const edgeSlack = 1e-3

// mouseMods are the modifiers that go with a mouse message.
const mouseMods = gui.ModShift | gui.ModCtrl | gui.ModAlt

// buttons are go-gui's mouse buttons as Bubble Tea's, in the order a move names them, each
// with the bit that says it is down in an event's Modifiers.
var buttons = [...]struct {
	gui  gui.MouseButton
	tea  tea.MouseButton
	held gui.Modifier
}{
	{gui.MouseLeft, tea.MouseLeft, gui.ModLMB},
	{gui.MouseMiddle, tea.MouseMiddle, gui.ModMMB},
	{gui.MouseRight, tea.MouseRight, gui.ModRMB},
}

// press is a press of a mouse button: where and when.
type press struct {
	n        uint64          // Which press it is: they are numbered from 1
	down     bool            // The button has not been released since
	asked    bool            // Twin has been asked what a drag from it takes (drag.go): once a press
	button   tea.MouseButton // tea.MouseNone before the first press
	mod      tea.KeyMod
	col, row int       // The cell
	x, y     float32   // The pointer, in logical pixels from the window's corner
	at       time.Time // When its event was handled, which is when the click was sent
}

// pointer is what the translation remembers of the mouse.
type pointer struct {
	held     [len(buttons)]bool // The buttons down, by their place in buttons
	first    int                // The one of them pressed first, when any is down
	col, row int                // The cell last sent
	press    press              // The last press
	presses  uint64             // How many there have been
	// The scroll not yet sent, in lines: up and left are positive. wheelAt is when the
	// last scroll came.
	wheelY, wheelX float32
	wheelAt        time.Time
}

// cellAt is the cell under a point in logical pixels, kept within a grid of cols by rows;
// ok is false for a grid with no cell.
func (m metrics) cellAt(x, y float32, cols, rows int) (col, row int, ok bool) {
	if cols <= 0 || rows <= 0 || m.cellW <= 0 || m.cellH <= 0 {
		return 0, 0, false
	}
	at := func(v float32, cell, n int) int {
		// X11 reports a whole device pixel divided by the scale, which times the scale
		// may fall just short of it: edgeSlack of a pixel puts it back.
		d := math.Floor((float64(v)*float64(m.scale) + edgeSlack) / float64(cell))
		if !(d > 0) { // Left of or above the window, or no number
			return 0
		}
		return int(math.Min(d, float64(n-1)))
	}
	return at(x, m.cellW, cols), at(y, m.cellH, rows), true
}

// mouseMod are the modifiers of a mouse event as Bubble Tea's.
func mouseMod(mods gui.Modifier) tea.KeyMod { return teaMods(mods & mouseMods) }

// event is what a pointer event sends Twin, added to out: a press, a release, a move, a
// scroll, or the pointer leaving the window. m and the grid's size are the ones on the
// screen, now the time.
func (p *pointer) event(out []tea.Msg, e *gui.Event, m metrics, cols, rows int, now time.Time) []tea.Msg {
	if e.Type == gui.EventMouseLeave {
		p.wheelX, p.wheelY = 0, 0
		return out
	}
	col, row, ok := m.cellAt(e.MouseX, e.MouseY, cols, rows)
	if !ok {
		// No cell to name from now on: the buttons down are released for Twin, where
		// they were last, so that none stays down for it or for press.down.
		return p.blur(out)
	}
	mod := mouseMod(e.Modifiers)
	at := tea.Mouse{X: col, Y: row, Mod: mod}
	switch e.Type {
	case gui.EventMouseDown:
		i, ok := buttonIndex(e.MouseButton)
		if !ok {
			return out
		}
		if !p.anyHeld() {
			p.first = i
		}
		p.held[i] = true
		p.col, p.row = col, row
		at.Button = buttons[i].tea
		p.presses++
		p.press = press{n: p.presses, down: true, button: at.Button, mod: mod, col: col, row: row, x: e.MouseX, y: e.MouseY, at: now}
		return append(out, tea.MouseClickMsg(at))
	case gui.EventMouseUp:
		i, ok := buttonIndex(e.MouseButton)
		if !ok || !p.held[i] {
			return out // A release of a press Twin was not told of
		}
		p.letGo(i)
		at.Button = buttons[i].tea
		return append(out, tea.MouseReleaseMsg(at))
	case gui.EventMouseMove:
		// A button that is down here and not in the move's modifiers was released where
		// the window did not see it: Wayland sends no release once the compositor took
		// the pointer from the window (to move it, or for a drag), only a leave, and the
		// next move comes with no button.
		for i, b := range buttons {
			if p.held[i] && e.Modifiers&b.held == 0 {
				p.letGo(i)
				out = append(out, tea.MouseReleaseMsg{X: col, Y: row, Button: b.tea, Mod: mod})
			}
		}
		if !p.anyHeld() || col == p.col && row == p.row {
			return out
		}
		p.col, p.row = col, row
		at.Button = buttons[p.first].tea
		return append(out, tea.MouseMotionMsg(at))
	case gui.EventMouseScroll:
		if now.Sub(p.wheelAt) > wheelPause {
			p.wheelX, p.wheelY = 0, 0
		}
		p.wheelAt = now
		out = wheel(out, &p.wheelY, e.ScrollY, at, tea.MouseWheelUp, tea.MouseWheelDown)
		return wheel(out, &p.wheelX, e.ScrollX, at, tea.MouseWheelLeft, tea.MouseWheelRight)
	}
	return out
}

// wheel adds a scroll of lines along one axis to what is left in rest of the scrolls
// before, and to out a message at the cell for every notch that makes: fore for a
// positive scroll, back for a negative one.
func wheel(out []tea.Msg, rest *float32, lines float32, at tea.Mouse, fore, back tea.MouseButton) []tea.Msg {
	if lines == 0 || math.IsNaN(float64(lines)) || math.IsInf(float64(lines), 0) {
		return out
	}
	if (lines > 0) != (*rest > 0) {
		*rest = 0 // The other way: what was left of the last move is not taken back
	}
	*rest += lines
	steps := int(math.Abs(float64(*rest)) / wheelLines)
	if steps == 0 {
		return out
	}
	at.Button = fore
	if *rest < 0 {
		at.Button = back
	}
	if steps > wheelBurst {
		steps, *rest = wheelBurst, 0
	} else {
		*rest = float32(math.Copysign(math.Abs(float64(*rest))-float64(steps*wheelLines), float64(*rest)))
	}
	for range steps {
		out = append(out, tea.MouseWheelMsg(at))
	}
	return out
}

// blur is the window losing the keyboard, or its last cell: the releases of the buttons
// still down, which will not come, are added to out, at the cell last sent, and the scroll
// left is dropped.
func (p *pointer) blur(out []tea.Msg) []tea.Msg {
	for i, b := range buttons {
		if p.held[i] {
			out = append(out, tea.MouseReleaseMsg{X: p.col, Y: p.row, Button: b.tea})
		}
	}
	p.release()
	return out
}

// release forgets the buttons down and the scroll left.
func (p *pointer) release() {
	p.held = [len(buttons)]bool{}
	p.press.down = false
	p.wheelX, p.wheelY = 0, 0
}

// letGo is the release of the button at i.
func (p *pointer) letGo(i int) {
	p.held[i] = false
	if buttons[i].tea == p.press.button {
		p.press.down = false
	}
	if p.first == i { // A move now names another button still down
		for j := range buttons {
			if p.held[j] {
				p.first = j
				break
			}
		}
	}
}

// anyHeld reports whether a button is down.
func (p *pointer) anyHeld() bool {
	for _, h := range p.held {
		if h {
			return true
		}
	}
	return false
}

// buttonIndex is the place of a button of go-gui's in buttons.
func buttonIndex(b gui.MouseButton) (int, bool) {
	for i := range buttons {
		if buttons[i].gui == b {
			return i, true
		}
	}
	return 0, false
}
