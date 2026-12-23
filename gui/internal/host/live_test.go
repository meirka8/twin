package host

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/go-gui-org/go-gui/gui"

	"github.com/meirka8/twin/internal/cellgrid"
	"github.com/meirka8/twin/internal/twin"
)

// live is Twin itself in a test window: a real session (in the folders isolate made) and
// the events a backend would send, for the tests of what Twin does with the input.
type live struct {
	t  *testing.T
	a  *app
	cs *countingSession
}

// A step of a live test: once the screen drawn shows what when asks for, do runs, on the
// window's thread.
type step struct {
	name string
	when func(l *live) bool
	do   func(l *live)
}

// stepWait is how long a step's screen may take to come.
const stepWait = 20 * time.Second

// runLive starts Twin in a window of w by h logical pixels at the working directory (see
// isolate) and runs the steps in order; then it asks Twin to quit, and checks that the
// window ended cleanly. A step whose screen never comes fails the test with the screen
// there was.
func runLive(t *testing.T, w, h int, steps []step) {
	t.Helper()
	var stderr bytes.Buffer
	a := newApp(&stderr)
	l := &live{t: t, a: a}
	a.open = func(o twin.SessionOptions) (session, error) {
		s, err := twin.NewSession(o)
		if err != nil {
			return nil, err
		}
		l.cs = &countingSession{Session: s}
		return l.cs, nil
	}
	cfg := a.windowCfg()
	cfg.Width, cfg.Height = w, h
	a.win = gui.NewTestWindow(t, cfg)
	t.Cleanup(func() {
		_ = a.closeSession() // One session a process: never left open
		a.loopEnded()        // Ends the goroutines that wake the window and wait for a signal, when run did not
	})
	if l.cs == nil {
		t.Fatal("OnInit opened no session")
	}
	next, since, asked := 0, time.Now(), false
	code := a.run(func(win *gui.Window) {
		loopUntil(t, win, 2*time.Minute, func() {
			if asked {
				return
			}
			if next == len(steps) {
				asked = true
				l.cs.RequestQuit()
				return
			}
			// Only a screen that is Twin's last frame, drawn: what the user would act on.
			if f := l.cs.Frame(); a.r.seq != f.Seq || f.W == 0 {
				return
			}
			st := steps[next]
			switch {
			case st.when == nil || st.when(l):
				if st.do != nil {
					st.do(l)
				}
				next, since = next+1, time.Now()
			case time.Since(since) > stepWait:
				t.Errorf("step %d (%s): its screen did not come; the screen is\n%s", next, st.name, l.screen())
				asked = true
				l.cs.RequestQuit()
			}
		})
	})
	if code != 0 || stderr.Len() != 0 {
		t.Errorf("exit code %d, stderr %q", code, stderr.String())
	}
}

// screen is the frame drawn, as plain text.
func (l *live) screen() string { return l.a.r.grid.Plain() }

// shows reports whether the screen has text.
func (l *live) shows(text string) bool {
	_, _, ok := find(&l.a.r.grid, text)
	return ok
}

// inBoth reports whether both halves of the screen show text: both panes have listed a
// folder with that entry, so a key or a click meant for either finds it.
func (l *live) inBoth(text string) bool {
	g := &l.a.r.grid
	half := g.Width() / 2
	var left, right bool
	for y := range g.Height() {
		left = left || strings.Contains(l.rowText(y, 0, half), text)
		right = right || strings.Contains(l.rowText(y, half, g.Width()), text)
	}
	return left && right
}

// cell is where text starts on the screen; it fails the test without it.
func (l *live) cell(text string) (col, row int) {
	l.t.Helper()
	col, row, ok := find(&l.a.r.grid, text)
	if !ok {
		l.t.Fatalf("the screen does not show %q:\n%s", text, l.screen())
	}
	return col, row
}

// find is the cell where text starts in g, looking from the top row.
func find(g *cellgrid.Grid, text string) (col, row int, ok bool) {
	for y := range g.Height() {
		var line strings.Builder
		var cols []int // The column of the cell each byte of line is of
		for x, c := range g.Row(y) {
			if c.Continuation() {
				continue
			}
			s := c.Text
			if s == "" {
				s = " "
			}
			line.WriteString(s)
			for range len(s) {
				cols = append(cols, x)
			}
		}
		if i := strings.Index(line.String(), text); i >= 0 {
			return cols[i], y, true
		}
	}
	return 0, 0, false
}

// rowText is row y of the screen from column from to column to (not included).
func (l *live) rowText(y, from, to int) string {
	var b strings.Builder
	for x, c := range l.a.r.grid.Row(y) {
		if x >= from && x < to && !c.Continuation() {
			if c.Text == "" {
				b.WriteByte(' ')
			} else {
				b.WriteString(c.Text)
			}
		}
	}
	return b.String()
}

// at is the middle of a cell in the window's logical pixels, where a backend reports
// the pointer.
func (l *live) at(col, row int) (x, y float32) {
	m := l.a.r.m
	return m.px(col*m.cellW + m.cellW/2), m.px(row*m.cellH + m.cellH/2)
}

// send is a backend's event.
func (l *live) send(e gui.Event) { l.a.win.EventFn(&e) }

// press is a key of a US keyboard pressed and released, with the characters the
// backends send for it.
func (l *live) press(t *testing.T, key string) {
	t.Helper()
	evs, err := usKeyboard.press(key)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		l.send(e)
	}
}

// click is a press and a release of a mouse button on a cell.
func (l *live) click(col, row int, button gui.MouseButton, mods gui.Modifier) {
	x, y := l.at(col, row)
	l.send(gui.Event{Type: gui.EventMouseDown, MouseX: x, MouseY: y, MouseButton: button, Modifiers: mods})
	l.send(gui.Event{Type: gui.EventMouseUp, MouseX: x, MouseY: y, MouseButton: button, Modifiers: mods})
}
