package host

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/go-gui-org/go-gui/gui"
	"github.com/go-gui-org/go-gui/gui/backend/soft"

	"github.com/meirka8/twin/internal/twin"
)

// Pixel sizes map to columns and rows by the cell in device pixels, at any scale, and
// never below 0.
func TestGridSize(t *testing.T) {
	for _, tc := range []struct {
		scale            float32
		cellW, cellH     int // What the guessed font (8.4 by 16.8 logical pixels) rounds to
		w, h, cols, rows int
	}{
		{scale: 1, cellW: 8, cellH: 17, w: 800, h: 600, cols: 100, rows: 35},
		{scale: 1, cellW: 8, cellH: 17, w: 807, h: 611, cols: 100, rows: 35},
		{scale: 1, cellW: 8, cellH: 17, w: 808, h: 612, cols: 101, rows: 36},
		{scale: 1, cellW: 8, cellH: 17, w: 7, h: 16, cols: 0, rows: 0},
		{scale: 1, cellW: 8, cellH: 17, w: 0, h: 0, cols: 0, rows: 0},
		{scale: 1, cellW: 8, cellH: 17, w: -5, h: -5, cols: 0, rows: 0},
		{scale: 1.25, cellW: 11, cellH: 21, w: 800, h: 600, cols: 90, rows: 35},   // 1000×750 device pixels
		{scale: 1.5, cellW: 13, cellH: 25, w: 800, h: 600, cols: 92, rows: 36},    // 1200×900
		{scale: 1.75, cellW: 15, cellH: 29, w: 800, h: 600, cols: 93, rows: 36},   // 1400×1050
		{scale: 2, cellW: 17, cellH: 34, w: 800, h: 600, cols: 94, rows: 35},      // 1600×1200
		{scale: 2, cellW: 17, cellH: 34, w: 1600, h: 1200, cols: 188, rows: 70},   // 3200×2400
		{scale: 1.5, cellW: 13, cellH: 25, w: 1733, h: 1000, cols: 200, rows: 60}, // 2600×1500: the 200×60 grid
	} {
		m := newMetrics(nil, tc.scale)
		if m.cellW != tc.cellW || m.cellH != tc.cellH {
			t.Errorf("scale %v: the cell is %d×%d device pixels, want %d×%d", tc.scale, m.cellW, m.cellH, tc.cellW, tc.cellH)
		}
		if cols, rows := m.gridSize(tc.w, tc.h); cols != tc.cols || rows != tc.rows {
			t.Errorf("scale %v: %d×%d pixels is %d×%d cells, want %d×%d", tc.scale, tc.w, tc.h, cols, rows, tc.cols, tc.rows)
		}
	}
	// The window made for a grid holds it, and not a column or a row more.
	for _, scale := range scales {
		m := newMetrics(nil, scale)
		w, h := m.windowSize(initialCols, initialRows)
		if cols, rows := m.gridSize(w, h); cols != initialCols || rows != initialRows {
			t.Errorf("scale %v: a window of %d×%d for %d×%d cells holds %d×%d", scale, w, h, initialCols, initialRows, cols, rows)
		}
	}
	// A scale that is no scale counts as 1.
	for _, scale := range []float32{0, -1, float32(math.Inf(1)), float32(math.NaN())} {
		if m := newMetrics(nil, scale); m.scale != 1 || m.cellW != 8 {
			t.Errorf("scale %v: metrics %+v", scale, m)
		}
	}
}

// The window names its application to the desktop: the app id on Wayland and WM_CLASS on
// X11 (go-gui's WMClass is both) are the name of the desktop entry, twin-gui.desktop,
// without its suffix, so a dock or a task bar files the window under it.
func TestWindowAppID(t *testing.T) {
	cfg := newApp(os.Stderr).windowCfg()
	if cfg.WMClass != "twin-gui" || appID != "twin-gui" {
		t.Errorf("the window's app id is %q (appID %q), want twin-gui", cfg.WMClass, appID)
	}
	if cfg.Title != "Twin" {
		t.Errorf("the window's title is %q", cfg.Title)
	}
	// As go-gui passes it on: unchanged, and not replaced by an AppInfo's.
	if cfg.AppInfo.ID != "" {
		t.Errorf("an AppInfo id %q beside the app id", cfg.AppInfo.ID)
	}
}

// The session is opened with the environment's LS_COLORS, as twin-fm reads it, so that
// [theme] ls_colors does in the window what it does in a terminal.
func TestSessionGetsLSColors(t *testing.T) {
	t.Setenv("LS_COLORS", "di=01;34:*.go=32")
	s := newFakeSession(twin.Frame{})
	fakeApp(t, s, 800, 600)
	s.mu.Lock()
	got := s.opts.LSColors
	s.mu.Unlock()
	if got != "di=01;34:*.go=32" {
		t.Errorf("the session was opened with LS_COLORS %q", got)
	}
}

// The window tells Twin its size in cells once at the start, before anything else, and
// then only when the count changes: not for a frame with the same size, not for a resize
// within a cell, and again when the scale changes the cell.
func TestResizeSendsSize(t *testing.T) {
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	want := []tea.WindowSizeMsg{{Width: 100, Height: 35}}
	check := func(step string) {
		t.Helper()
		if got := s.sizes(); !slices.Equal(got, want) {
			t.Fatalf("%s: sizes sent %v, want %v", step, got, want)
		}
	}
	check("the start")
	s.mu.Lock()
	first := s.sent[0]
	s.mu.Unlock()
	if _, ok := first.(tea.WindowSizeMsg); !ok {
		t.Errorf("the first message is %T, want the size", first)
	}
	a.win.TestRender(nil)
	a.win.TestRender(nil)
	check("two frames")
	resizeWindow(a, 807, 611)
	check("a resize within a cell")
	resizeWindow(a, 808, 611)
	want = append(want, tea.WindowSizeMsg{Width: 101, Height: 35})
	check("one column more")
	resizeWindow(a, 808, 612)
	want = append(want, tea.WindowSizeMsg{Width: 101, Height: 36})
	check("one row more")
	resizeWindow(a, 808, 612)
	check("the same size again")
	resizeWindow(a, 3, 3)
	want = append(want, tea.WindowSizeMsg{Width: 0, Height: 0})
	check("smaller than a cell")
	resizeWindow(a, 800, 600)
	want = append(want, tea.WindowSizeMsg{Width: 100, Height: 35})
	check("back")
	a.win.BackingScale = 1.5 // As the backend sets it with a frame on another display
	a.win.TestRender(nil)
	want = append(want, tea.WindowSizeMsg{Width: 92, Height: 36})
	check("another scale")
	if w, h := a.cellSize(); w != 13 || h != 25 {
		t.Errorf("the cell Twin is told is %d×%d device pixels, want 13×25", w, h)
	}
	a.win.TestRender(nil)
	check("the same scale again")

	// The other message of the start is true colour. The window names no background: its
	// own is the theme's, which Twin gives it (TestWindowColoursAreTheThemes).
	s.mu.Lock()
	defer s.mu.Unlock()
	var profile bool
	for _, msg := range s.sent {
		switch msg := msg.(type) {
		case tea.BackgroundColorMsg:
			t.Errorf("the window told Twin a background, %v", msg)
		case tea.ColorProfileMsg:
			profile = msg.String() == "TrueColor"
		}
	}
	if !profile {
		t.Errorf("true colour was not sent (%v)", s.sent)
	}
}

// Nothing is parsed and nothing is drawn while the frame and the size stay the same,
// whatever asks for a frame; a new frame is parsed and drawn once; a new size draws the
// frame there is without parsing it again.
func TestRedrawOnlyOnChange(t *testing.T) {
	s := newFakeSession(startupGolden(t))
	a := fakeApp(t, s, 800, 600)
	// painted are the frames Twin is to have been told are on the screen: one for every
	// frame drawn, with the number of the frame that was drawn, told when the window's
	// loop comes round again (the pass after the one that drew), and none otherwise.
	var painted []uint64
	check := func(step string, parses, draws int) {
		t.Helper()
		if a.r.parses != parses || a.r.draws != draws {
			t.Fatalf("%s: %d frames parsed and %d drawn, want %d and %d", step, a.r.parses, a.r.draws, parses, draws)
		}
		if a.win.FrameFn() { // The loop's next pass: nothing to draw, and Twin is told
			t.Fatalf("%s: the pass after it has something to draw", step)
		}
		if got := s.paints(); !slices.Equal(got, painted) {
			t.Fatalf("%s: Twin was told frames %v are on the screen, want %v", step, got, painted)
		}
	}
	if a.r.parses != 0 || a.r.draws != 0 || len(s.paints()) != 0 {
		t.Fatalf("before a frame: %d frames parsed, %d drawn, Twin told %v", a.r.parses, a.r.draws, s.paints())
	}
	a.win.TestRender(nil)
	painted = append(painted, 1)
	check("the first frame", 1, 1)
	for range 3 {
		a.win.TestRender(nil) // A full pass: the view runs again
	}
	check("the same frame", 1, 1)
	a.wake() // A render-only pass: only the canvas's version is asked
	woken(t, a)
	check("woken with the same frame", 1, 1)
	// Keys and a pointer move bring frames of go-gui's own; the grid is not drawn for them.
	a.win.EventFn(&gui.Event{Type: gui.EventKeyDown, KeyCode: gui.KeyDown})
	a.win.EventFn(&gui.Event{Type: gui.EventMouseMove, MouseX: 10, MouseY: 10})
	a.win.FrameFn()
	check("after input", 1, 1)

	next := startupGolden(t)
	next.Seq = 2
	s.show(next)
	woken(t, a)
	painted = append(painted, 2)
	check("a new frame", 2, 2)
	a.win.TestRender(nil)
	check("the new frame again", 2, 2)

	// Twin is told the frame that was drawn, not the one it has rendered since.
	next.Seq = 3
	s.show(next)
	woken(t, a) // Draws frame 3
	next.Seq = 9
	s.set(next) // Rendered before the loop comes round, and not drawn
	painted = append(painted, 3)
	check("a frame drawn and a newer one rendered", 3, 3)
	a.wake()
	woken(t, a)
	painted = append(painted, 9)
	check("the newer frame", 4, 4)

	resizeWindow(a, 900, 700)
	painted = append(painted, 9) // Drawn again at the new size: on the screen again
	check("a new size", 4, 5)
	resizeWindow(a, 900, 700)
	check("the same size", 4, 5)
	a.win.BackingScale = 2
	a.win.TestRender(nil)
	painted = append(painted, 9)
	check("a new scale", 4, 6)
	a.win.TestRender(nil)
	check("the same scale", 4, 6)

	// Wakes never wait, and many of them are a few passes that draw nothing.
	for range 1000 {
		a.wake()
	}
	woken(t, a)
	a.win.FrameFn()
	if got := s.paints(); a.r.parses != 4 || a.r.draws != 6 || !slices.Equal(got, painted) {
		t.Errorf("after a thousand wakes: %d frames parsed, %d drawn, Twin told %v", a.r.parses, a.r.draws, got)
	}
}

// The grid keeps the keyboard: it has the focus from the first frame, every key press is
// its own and go-gui does nothing more with one (Tab, with or without modifiers, is a
// key for Twin and never a move of the focus), a click of any button leaves the focus
// where it is, and a key pressed while nothing has the focus still reaches Twin, after
// which the grid has it again.
func TestGridKeepsTheKeyboard(t *testing.T) {
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	a.win.TestRender(nil)
	if got := a.win.FocusID(); got != gridID {
		t.Fatalf("the focus is on %q, want the grid", got)
	}
	var want []string
	for _, tab := range []struct {
		mods gui.Modifier
		key  string
	}{
		{gui.ModNone, "tab"}, {gui.ModShift, "shift+tab"}, {gui.ModCtrl, "ctrl+tab"}, {gui.ModAlt, "alt+tab"},
		{gui.ModCtrl | gui.ModShift, "ctrl+shift+tab"},
	} {
		// The focus staying is not the proof, with one shape to hold it: go-gui moves the
		// focus for a Tab no handler consumed, so the proof is that the grid consumes it.
		e := &gui.Event{Type: gui.EventKeyDown, KeyCode: gui.KeyTab, Modifiers: tab.mods}
		a.win.EventFn(e)
		if !e.IsHandled {
			t.Errorf("%s is not consumed: go-gui would move the focus", tab.key)
		}
		want = append(want, tab.key)
	}
	// Every other key down is consumed too, sent or not; a character that is sent is,
	// and one that is not (a chord's, a control character) is left alone.
	for _, e := range []*gui.Event{
		{Type: gui.EventKeyDown, KeyCode: gui.KeyEnter},
		{Type: gui.EventKeyDown, KeyCode: gui.KeyEscape},
		{Type: gui.EventKeyDown, KeyCode: gui.KeySpace, Modifiers: gui.ModCtrl},
		{Type: gui.EventKeyDown, KeyCode: gui.KeyDelete},
		{Type: gui.EventKeyDown, KeyCode: gui.KeyF5, Modifiers: gui.ModShift},
		{Type: gui.EventKeyDown, KeyCode: gui.KeyLeftShift, Modifiers: gui.ModShift},
		{Type: gui.EventKeyDown, KeyCode: gui.KeyZ},
		{Type: gui.EventChar, CharCode: 'z'},
	} {
		if a.win.EventFn(e); !e.IsHandled {
			t.Errorf("event %+v is not consumed", e)
		}
	}
	want = append(want, "enter", "esc", "ctrl+space", "delete", "shift+f5", "z")
	for _, e := range []*gui.Event{
		{Type: gui.EventChar, CharCode: 'c', Modifiers: gui.ModAlt},
		{Type: gui.EventChar, CharCode: '\r'},
	} {
		if a.win.EventFn(e); e.IsHandled {
			t.Errorf("event %+v, which sends Twin nothing, is consumed", e)
		}
	}
	a.win.FrameFn()
	if got := a.win.FocusID(); got != gridID {
		t.Errorf("after the keys the focus is on %q", got)
	}
	// A click anywhere, with any button, leaves the keyboard with the grid.
	for _, b := range []gui.MouseButton{gui.MouseLeft, gui.MouseRight, gui.MouseMiddle} {
		for _, at := range [][2]float32{{5, 5}, {400, 300}, {799, 599}} {
			a.win.EventFn(&gui.Event{Type: gui.EventMouseDown, MouseX: at[0], MouseY: at[1], MouseButton: b})
			a.win.EventFn(&gui.Event{Type: gui.EventMouseUp, MouseX: at[0], MouseY: at[1], MouseButton: b})
			if got := a.win.FocusID(); got != gridID {
				t.Errorf("after a click of button %d at %v the focus is on %q", b, at, got)
			}
		}
	}
	a.win.TestRender(nil)
	// Nothing has the focus (go-gui drops it for a press that no shape takes): a key
	// still reaches Twin, and the next frame gives the grid the keyboard back.
	a.win.ClearFocus()
	a.win.EventFn(&gui.Event{Type: gui.EventKeyDown, KeyCode: gui.KeyDown})
	a.win.EventFn(&gui.Event{Type: gui.EventChar, CharCode: 'q'})
	want = append(want, "down", "q")
	a.win.TestRender(nil)
	if got := a.win.FocusID(); got != gridID {
		t.Errorf("a frame after the focus was dropped it is on %q", got)
	}
	if got := s.keys(); !slices.Equal(got, want) {
		t.Errorf("keys sent\n%q, want\n%q", got, want)
	}
	if !slices.Contains(twin.BoundKeys(), "f10") {
		t.Error("f10 is not bound in Twin: the lifecycle test quits with it")
	}
	if found := a.win.TestFindings(gui.DebugAll); len(found) > 0 {
		t.Errorf("go-gui's checks of the window: %v", found)
	}
}

// pixel is the colour at a device pixel.
func pixel(img *image.RGBA, x, y int) rgb {
	c := img.RGBAAt(x, y)
	return rgb{c.R, c.G, c.B}
}

// The startup frame of Twin's own colour golden, drawn by the soft backend with this
// machine's fonts at a whole and a fractional scale: backgrounds where the frame has
// them, border strokes where a box line must be and with no gap from cell to cell, text
// where there is text, and nothing outside the grid. No pixel golden: the fonts are the
// machine's. With TWIN_GUI_SHOTS set to a folder, the pictures are saved there.
func TestGoldenFrameRenders(t *testing.T) {
	for _, tc := range []struct {
		name  string
		scale float32
	}{{"1x", 1}, {"1.25x", 1.25}, {"1.5x", 1.5}, {"2x", 2}} {
		t.Run(tc.name, func(t *testing.T) {
			s := newFakeSession(startupGolden(t))
			a := fakeApp(t, s, 760, 460)
			t.Cleanup(func() { soft.Release(a.win) })
			img, err := soft.RenderToImage(a.win, tc.scale)
			if err != nil {
				t.Fatal(err)
			}
			if dir := os.Getenv("TWIN_GUI_SHOTS"); dir != "" {
				var buf bytes.Buffer
				if err := png.Encode(&buf, img); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, "twin-gui-startup-"+tc.name+".png")
				if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
				t.Logf("saved %s", path)
			}
			m := a.r.m
			if !m.measured || m.scale != tc.scale {
				t.Fatalf("the metrics are not a font's at scale %v: %+v: %s", tc.scale, m, needsFont)
			}
			if a.r.parses != 1 || a.r.draws != 1 || a.r.skipped != 0 {
				t.Errorf("%d frames parsed, %d drawn, %d things of the frame left out", a.r.parses, a.r.draws, a.r.skipped)
			}
			gridW, gridH := 80*m.cellW, 24*m.cellH
			if b := img.Bounds(); gridW >= b.Dx() || gridH >= b.Dy() {
				t.Fatalf("the grid, %d×%d pixels, does not leave a margin in the %v picture", gridW, gridH, b)
			}
			centre := func(col, row int) (int, int) { return col*m.cellW + m.cellW/2, row*m.cellH + m.cellH/2 }

			// Blank cells: the window's background, and the cursor row's own.
			for _, at := range [][2]int{{20, 2}, {30, 10}, {60, 12}, {70, 5}} {
				if x, y := centre(at[0], at[1]); pixel(img, x, y) != defaultBG {
					t.Errorf("the blank cell %v is %v, want the window's background %v", at, pixel(img, x, y), defaultBG)
				}
			}
			if x, y := centre(20, 1); pixel(img, x, y) != (rgb{69, 71, 90}) {
				t.Errorf("the cursor row of the active pane is %v at a blank cell, want its background", pixel(img, x, y))
			}
			if x, y := centre(60, 1); pixel(img, x, y) != (rgb{49, 50, 68}) {
				t.Errorf("the cursor row of the other pane is %v at a blank cell", pixel(img, x, y))
			}
			// The cursor row's background ends exactly at the border cells' edges.
			for _, x := range []int{m.cellW, 39*m.cellW - 1} {
				if got := pixel(img, x, m.cellH+1); got != (rgb{69, 71, 90}) {
					t.Errorf("the cursor row at pixel %d is %v", x, got)
				}
			}

			// The left pane's border, in the active border's colour: the vertical stroke
			// from the corner down to the bottom corner, the horizontal one from the
			// corner through the next cell, every pixel of them.
			border := rgb{203, 166, 247}
			vx, _ := band(m.cellW, m.lineT)
			hy, _ := band(m.cellH, m.lineT)
			bottom := 21 // The row of the pane's lower corners
			for y := hy; y < bottom*m.cellH+hy+m.lineT; y++ {
				if got := pixel(img, vx, y); got != border {
					t.Fatalf("the left border has a gap at pixel %d,%d (row %d): %v", vx, y, y/m.cellH, got)
				}
			}
			for x := vx; x < 2*m.cellW; x++ {
				if got := pixel(img, x, hy); got != border {
					t.Fatalf("the top border has a gap at pixel %d,%d: %v", x, hy, got)
				}
			}
			// And the bottom border, from its corner to the cell before the item count.
			end := 0
			for end < 40 && strings.ContainsAny(a.r.grid.Row(bottom)[end].Text, "└─") {
				end++
			}
			if end < 20 {
				t.Fatalf("the bottom border is %d cells long", end)
			}
			for x := vx; x < end*m.cellW; x++ {
				if got := pixel(img, x, bottom*m.cellH+hy); got != border {
					t.Fatalf("the bottom border has a gap at pixel %d (column %d): %v", x, x/m.cellW, got)
				}
			}
			// Beside a stroke the cell is background: the line is a line, not a block.
			if got := pixel(img, vx+m.lineT+1, 5*m.cellH+m.cellH/2); got != defaultBG {
				t.Errorf("beside the left border: %v", got)
			}

			// Text: the path in the header, bold, in the border's colour.
			ink := 0
			for y := 0; y < m.cellH; y++ {
				for x := 3 * m.cellW; x < 22*m.cellW; x++ {
					if pixel(img, x, y) != defaultBG {
						ink++
					}
				}
			}
			if ink < 19*m.cellW { // 19 letters: at least a stroke's worth each
				t.Errorf("the header's path left %d pixels of ink", ink)
			}

			// Nothing outside the grid.
			b := img.Bounds()
			for y := 0; y < b.Dy(); y++ {
				for x := 0; x < b.Dx(); x++ {
					if (x >= gridW || y >= gridH) && pixel(img, x, y) != defaultBG {
						t.Fatalf("pixel %d,%d outside the %d×%d grid is %v", x, y, gridW, gridH, pixel(img, x, y))
					}
				}
			}
			if c := img.RGBAAt(b.Dx()-1, b.Dy()-1); c != (color.RGBA{defaultBG.r, defaultBG.g, defaultBG.b, 255}) {
				t.Errorf("the window's corner is %v", c)
			}
		})
	}
}

// loopUntil is a backend's loop for a test window: frames as go-gui asks for them, drawn
// by the soft backend, until the window is asked to close. It fails the test after
// timeout.
func loopUntil(t *testing.T, w *gui.Window, timeout time.Duration, each func()) {
	t.Helper()
	loopShowing(t, w, timeout, each, nil)
}

// loopShowing is loopUntil with shown given every picture the backend makes of the
// window, as it would put it on the screen: valid until the next one.
func loopShowing(t *testing.T, w *gui.Window, timeout time.Duration, each func(), shown func(*image.RGBA)) {
	t.Helper()
	loopShowingAt(t, w, 1, timeout, each, shown)
}

// loopShowingAt is loopShowing on a display of the scale given: the window keeps its size
// in logical pixels, and its picture has scale times as many pixels each way.
func loopShowingAt(t *testing.T, w *gui.Window, scale float32, timeout time.Duration, each func(), shown func(*image.RGBA)) {
	t.Helper()
	lr, err := soft.NewRenderer(w, scale)
	if err != nil {
		t.Fatal(err)
	}
	defer lr.Release()
	woken := make(chan struct{}, 1)
	w.SetWakeMainFn(func() {
		select {
		case woken <- struct{}{}:
		default:
		}
	})
	defer w.SetWakeMainFn(nil)
	deadline := time.After(timeout)
	width, height := w.WindowSize()
	width, height = int(math.Round(float64(float32(width)*scale))), int(math.Round(float64(float32(height)*scale)))
	for !w.CloseRequested() {
		if w.FrameFn() {
			w.Lock()
			img, err := lr.Draw(w, width, height)
			w.Unlock()
			if err != nil {
				t.Fatal(err)
			}
			if shown != nil {
				shown(img)
			}
		}
		if each != nil {
			each()
		}
		select {
		case <-woken:
		case <-time.After(20 * time.Millisecond):
		case <-deadline:
			t.Fatalf("the window was not closed within %v", timeout)
		}
	}
}

// isolate gives Twin a home, config, state, data and runtime folder of its own and an
// empty working directory, and returns the state folder.
func isolate(t *testing.T) (stateDir string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	for name, dir := range map[string]string{
		"XDG_CONFIG_HOME": "config", "XDG_STATE_HOME": "state", "XDG_DATA_HOME": "data",
		"XDG_CACHE_HOME": "cache", "XDG_RUNTIME_DIR": "run",
	} {
		dir = filepath.Join(home, dir)
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(name, dir)
	}
	t.Chdir(t.TempDir())
	return filepath.Join(home, "state", "twin")
}

// countingSession counts the calls of a real session's Close, keeps the frames it is told
// are on the screen, and what it is asked and told of drags (drag_test.go).
type countingSession struct {
	*twin.Session
	closes  int                      // Read after run returned
	painted []uint64                 // Written on the window's thread, which is the test's
	rewrite func(text string) string // When set, what the window gets in place of a frame's text

	mu      sync.Mutex
	answers []dragAnswer // DragPaths' answers
	notices []string     // What Notify was called with
	started int          // How often DragStarted was called
	tried   int          // How often DragTried was called
}

// dragAnswer is an answer of DragPaths.
type dragAnswer struct {
	col, row int
	paths    []string
	note     string
	err      error
}

// Frame is the session's frame, its text as rewrite makes it.
func (s *countingSession) Frame() twin.Frame {
	f := s.Session.Frame()
	if s.rewrite != nil {
		f.Text = s.rewrite(f.Text)
	}
	return f
}

func (s *countingSession) Painted(seq uint64) {
	s.painted = append(s.painted, seq)
	s.Session.Painted(seq)
}

func (s *countingSession) DragPaths(col, row int) ([]string, string, error) {
	paths, note, err := s.Session.DragPaths(col, row)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.answers = append(s.answers, dragAnswer{col, row, paths, note, err})
	return paths, note, err
}

func (s *countingSession) Notify(text string) {
	s.mu.Lock()
	s.notices = append(s.notices, text)
	s.mu.Unlock()
	s.Session.Notify(text)
}

func (s *countingSession) DragTried() {
	s.mu.Lock()
	s.tried++
	s.mu.Unlock()
	s.Session.DragTried()
}

func (s *countingSession) DragStarted() {
	s.mu.Lock()
	s.started++
	s.mu.Unlock()
	s.Session.DragStarted()
}

// triedCount is how often DragTried was called so far.
func (s *countingSession) triedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.tried
}

// drags is what the session was asked and told of drags so far.
func (s *countingSession) drags() (answers []dragAnswer, notices []string, started int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.answers), slices.Clone(s.notices), s.started
}

func (s *countingSession) Close(timeout time.Duration) error {
	s.closes++
	return s.Session.Close(timeout)
}

// A real session in a test window, from start to end: the size is sent first and Twin's
// frame for it arrives and is drawn; F10, Twin's quit key, ends Twin, which closes the
// session, once, and then the window; the state is saved and the exit code is 0.
func TestLifecycle(t *testing.T) {
	stateDir := isolate(t)
	if err := os.WriteFile("hello.txt", []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	a := newApp(&stderr)
	var cs *countingSession
	a.open = func(o twin.SessionOptions) (session, error) {
		s, err := twin.NewSession(o)
		if err != nil {
			return nil, err
		}
		cs = &countingSession{Session: s}
		return cs, nil
	}
	cfg := a.windowCfg()
	cfg.Width, cfg.Height = 800, 600
	a.win = gui.NewTestWindow(t, cfg)
	t.Cleanup(func() { _ = a.closeSession() }) // One session a process: never left open
	if cs == nil {
		t.Fatal("OnInit opened no session")
	}

	var cols, rows int
	var screen string // What the window showed when the quit key was pressed
	quit := false
	code := a.run(func(w *gui.Window) {
		loopUntil(t, w, 30*time.Second, func() {
			if quit {
				return
			}
			// Wait for Twin's frame for the size of this window, with the listing, drawn.
			cols, rows = a.r.m.gridSize(w.WindowSize())
			if f := cs.Frame(); f.W != cols || f.H != rows || a.r.seq != f.Seq || !strings.Contains(a.r.grid.Plain(), "hello.txt") {
				return
			}
			quit, screen = true, a.r.grid.Plain()
			w.EventFn(&gui.Event{Type: gui.EventKeyDown, KeyCode: gui.KeyF10})
		})
	})
	if code != 0 || stderr.Len() != 0 {
		t.Errorf("exit code %d, stderr %q", code, stderr.String())
	}
	if !quit {
		t.Fatal("no frame of Twin's was drawn")
	}
	if cols < 80 || rows < 24 || !a.sized || a.cols != cols || a.rows != rows {
		t.Errorf("the grid is %d×%d, and Twin was told %d×%d (%v)", cols, rows, a.cols, a.rows, a.sized)
	}
	if a.r.draws == 0 || a.r.parses == 0 || a.r.skipped != 0 {
		t.Errorf("%d frames parsed, %d drawn, %d things left out of the last", a.r.parses, a.r.draws, a.r.skipped)
	}
	if !strings.Contains(screen, "┌") || !strings.Contains(screen, "10Quit") {
		t.Errorf("the frame drawn is not Twin's screen:\n%s", screen)
	}
	select {
	case <-cs.Done():
	default:
		t.Error("the session has not ended")
	}
	if cs.closes != 1 {
		t.Errorf("Close was called %d times, want once", cs.closes)
	}
	// Twin was told of every frame drawn, each a frame it had rendered by then.
	if len(cs.painted) == 0 || len(cs.painted) > a.r.draws || !slices.IsSorted(cs.painted) || cs.painted[len(cs.painted)-1] > cs.Frame().Seq {
		t.Errorf("Twin was told frames %v are on the screen; %d were drawn, the last rendered is %d", cs.painted, a.r.draws, cs.Frame().Seq)
	}
	if !a.win.CloseRequested() {
		t.Error("the window was not closed")
	}
	if err := cs.Send(tea.WindowSizeMsg{Width: 1, Height: 1}); !errors.Is(err, twin.ErrSessionEnded) {
		t.Errorf("Send after the end: %v", err)
	}
	state, err := os.ReadFile(filepath.Join(stateDir, "state.json"))
	if err != nil {
		t.Fatalf("the state was not saved: %v", err)
	}
	if cwd, _ := os.Getwd(); !strings.Contains(string(state), cwd) {
		t.Errorf("the state saved does not name the right pane's folder %s: %s", cwd, state)
	}
	// The process may open another session: this one let go of everything.
	s, err := twin.NewSession(twin.SessionOptions{})
	if err != nil {
		t.Fatalf("a second session after the first closed: %v", err)
	}
	if err := s.Close(5 * time.Second); err != nil {
		t.Error(err)
	}
}

// runFake runs an app over a fake session in a loop that only waits for the window to be
// closed, calling each on the loop's goroutine (the window's thread) with the number of
// the pass, and returns the exit code and what it wrote.
func runFake(t *testing.T, s *fakeSession, each func(a *app, pass int)) (code int, stderr string, a *app) {
	t.Helper()
	var out bytes.Buffer
	a = fakeApp(t, s, 800, 600)
	a.stderr = &out
	code = a.run(func(w *gui.Window) {
		deadline := time.After(20 * time.Second)
		for pass := 0; !w.CloseRequested(); pass++ {
			w.FrameFn()
			each(a, pass)
			select {
			case <-time.After(5 * time.Millisecond):
			case <-deadline:
				t.Error("the window was not closed")
				return
			}
		}
	})
	return code, out.String(), a
}

// The window's close button asks Twin and closes nothing: the window stays until Twin
// has quit and its session is closed.
func TestCloseButtonAsksTwin(t *testing.T) {
	s := newFakeSession(twin.Frame{})
	code, stderr, a := runFake(t, s, func(a *app, pass int) {
		switch pass {
		case 0, 1:
			gui.DispatchCloseRequest(a.win) // What the backend does for the close button
		case 10:
			if quits, closes := s.counts(); quits != 2 || closes != 0 || a.win.CloseRequested() {
				t.Errorf("after the close button: %d quit requests, %d closes, window closing %v; want 2, 0, false", quits, closes, a.win.CloseRequested())
			}
			s.end() // Twin quits (the user answered its question)
		}
	})
	if _, closes := s.counts(); code != 0 || stderr != "" || closes != 1 || !a.win.CloseRequested() {
		t.Errorf("exit code %d, stderr %q, %d closes", code, stderr, closes)
	}
}

// A signal closes the session, once, and then the window; what Close returns is printed
// and makes the exit code 1.
func TestSignalClosesTheSession(t *testing.T) {
	for _, tc := range []struct {
		sig      syscall.Signal
		closeErr error
		code     int
	}{
		{syscall.SIGTERM, nil, 0},
		{syscall.SIGHUP, nil, 0},
		{syscall.SIGINT, errors.New("a job did not stop"), 1},
	} {
		s := newFakeSession(twin.Frame{})
		s.closeErr = tc.closeErr
		code, stderr, a := runFake(t, s, func(_ *app, pass int) {
			if pass != 2 {
				return
			}
			if err := syscall.Kill(os.Getpid(), tc.sig); err != nil {
				t.Error(err)
			}
		})
		quits, closes := s.counts()
		if code != tc.code || closes != 1 || quits != 0 || !a.win.CloseRequested() {
			t.Errorf("%v: exit code %d, %d closes, %d quit requests", tc.sig, code, closes, quits)
		}
		if want := ""; tc.closeErr != nil {
			if want = "twin-gui: a job did not stop\n"; stderr != want {
				t.Errorf("%v: stderr %q, want %q", tc.sig, stderr, want)
			}
		} else if stderr != "" {
			t.Errorf("%v: stderr %q", tc.sig, stderr)
		}
	}
}

// A window that ends by itself (its connection to the display died), or whose thread
// panics, still has its session closed; a session that cannot be opened closes the
// window, with exit code 1.
func TestEveryEndClosesTheSession(t *testing.T) {
	t.Run("the loop returns", func(t *testing.T) {
		s := newFakeSession(twin.Frame{})
		a := fakeApp(t, s, 800, 600)
		if code := a.run(func(*gui.Window) {}); code != 0 {
			t.Errorf("exit code %d", code)
		}
		if _, closes := s.counts(); closes != 1 {
			t.Errorf("%d closes", closes)
		}
		select {
		case <-a.ended:
		default:
			t.Error("a late Wake would still wake the window")
		}
		for range 3 {
			a.wake() // Nobody takes it, and it does not wait
		}
	})
	t.Run("the loop panics", func(t *testing.T) {
		// What go-gui does when it cannot make the window: the message, and no stack.
		s := newFakeSession(twin.Frame{})
		var stderr bytes.Buffer
		a := fakeApp(t, s, 800, 600)
		a.stderr = &stderr
		code := a.run(func(*gui.Window) { panic("gl: x11 connect: no server") })
		if _, closes := s.counts(); code != 2 || closes != 1 || stderr.String() != "twin-gui: the window failed: gl: x11 connect: no server\n" {
			t.Errorf("exit code %d, %d closes, stderr %q", code, closes, stderr.String())
		}
	})
	t.Run("the loop faults", func(t *testing.T) {
		// A fault of the code: the stack says where.
		s := newFakeSession(twin.Frame{})
		var stderr bytes.Buffer
		a := fakeApp(t, s, 800, 600)
		a.stderr = &stderr
		code := a.run(func(w *gui.Window) {
			width, _ := w.WindowSize()
			_ = 1 / (width - 800) // The window is 800 wide
		})
		out := stderr.String()
		if _, closes := s.counts(); code != 2 || closes != 1 || !strings.HasPrefix(out, "twin-gui: the window failed: runtime error: integer divide by zero\n") || !strings.Contains(out, "goroutine ") {
			t.Errorf("exit code %d, %d closes, stderr %q", code, closes, out)
		}
	})
	t.Run("no session", func(t *testing.T) {
		var stderr bytes.Buffer
		a := newApp(&stderr)
		a.open = func(twin.SessionOptions) (session, error) { return nil, errors.New("no working directory") }
		a.win = gui.NewTestWindow(t, a.windowCfg())
		if !a.win.CloseRequested() {
			t.Error("the window stays open with no session")
		}
		gui.DispatchCloseRequest(a.win) // And its close button closes it
		if code := a.run(func(*gui.Window) {}); code != 1 || stderr.String() != "twin-gui: no working directory\n" {
			t.Errorf("exit code %d, stderr %q", code, stderr.String())
		}
	})
	t.Run("a signal before the window", func(t *testing.T) {
		s := newFakeSession(twin.Frame{})
		a := newApp(os.Stderr)
		opened := false
		a.open = func(twin.SessionOptions) (session, error) { opened = true; return s, nil }
		if err := a.closeSession(); err != nil { // What a signal does first
			t.Error(err)
		}
		a.win = gui.NewTestWindow(t, a.windowCfg()) // OnInit runs here
		if opened {
			t.Error("a session was opened after the end began")
		}
	})
}

func TestArguments(t *testing.T) {
	for _, tc := range []struct {
		args           []string
		code           int
		stdout, stderr string
	}{
		{[]string{"--help"}, 0, usage, ""},
		{[]string{"-h"}, 0, usage, ""},
		{[]string{"--version"}, 0, "twin-gui ", ""},
		{[]string{"-version"}, 0, "twin-gui ", ""},
		{[]string{"--nope"}, 2, "", "twin-gui: flag provided but not defined: -nope\nRun twin-gui --help for the options.\n"},
		{[]string{"dir"}, 2, "", "twin-gui: unexpected argument \"dir\"\nRun twin-gui --help for the options.\n"},
		// With no display (TestMain unset both, and they are emptied below): no window is
		// tried, and the message names what is missing.
		{nil, 2, "", "twin-gui: no display: WAYLAND_DISPLAY and DISPLAY are not set\n"},
	} {
		t.Setenv("WAYLAND_DISPLAY", "")
		t.Setenv("DISPLAY", "")
		var stdout, stderr bytes.Buffer
		code := Main(tc.args, &stdout, &stderr)
		if code != tc.code || !strings.HasPrefix(stdout.String(), tc.stdout) || (tc.stdout == "") != (stdout.Len() == 0) || stderr.String() != tc.stderr {
			t.Errorf("%q: exit code %d, stdout %q, stderr %q", tc.args, code, stdout.String(), stderr.String())
		}
	}
}

func TestVersionLine(t *testing.T) {
	settings := func(rev, modified string) *debug.BuildInfo {
		info := &debug.BuildInfo{Main: debug.Module{Path: "github.com/meirka8/twin/gui", Version: "(devel)"}}
		if rev != "" {
			info.Settings = []debug.BuildSetting{{Key: "vcs.revision", Value: rev}, {Key: "vcs.modified", Value: modified}}
		}
		return info
	}
	for _, tc := range []struct {
		v    string
		info *debug.BuildInfo
		want string
	}{
		{"v1.2.3", settings("0123456789abcdef", "true"), "twin-gui v1.2.3"},
		{"", settings("0123456789abcdef", "false"), "twin-gui devel-0123456789ab"},
		{"", settings("0123456789abcdef", "true"), "twin-gui devel-0123456789ab-dirty"},
		{"", settings("", ""), "twin-gui devel"},
		{"", &debug.BuildInfo{Main: debug.Module{Version: "v0.3.0"}}, "twin-gui v0.3.0"},
		{"", nil, "twin-gui unknown"},
	} {
		if got := versionLine(tc.v, tc.info); got != tc.want {
			t.Errorf("version %q: %q, want %q", tc.v, got, tc.want)
		}
	}
}

// Nerd Font symbols: found when every probe has a glyph, not without a text measurer.
func TestDrawsNerdFont(t *testing.T) {
	if drawsNerdFont(nil) {
		t.Error("icons with no text measurer")
	}
	w := softWindow(t, 1)
	got := drawsNerdFont(w.TextMeasurer())
	// What this machine has. A font named Nerd Font has every probe; one that has them
	// may be named otherwise ("NF"), so only that way round is held to.
	named := slices.ContainsFunc(gui.ListSystemFonts(w), func(family string) bool { return strings.Contains(family, "Nerd Font") })
	if named && !got {
		t.Error("a Nerd Font is installed, and its symbols are not found")
	}
	t.Logf("this machine draws Nerd Font symbols: %v (a font named Nerd Font: %v)", got, named)
}

// BenchmarkWindowFrame200x60 is everything a new frame costs on the window's thread up to
// the backend's own drawing: go-gui's render pass with a new frame of 200×60 busy cells
// (parsed, drawn on the canvas, turned into render commands), with this machine's fonts.
// The "same" case is a pass with the frame unchanged (after a key, say): go-gui emits the
// commands it kept, and the grid is neither parsed nor drawn.
func BenchmarkWindowFrame200x60(b *testing.B) {
	for _, tc := range []struct {
		name string
		next bool
	}{{"new", true}, {"same", false}} {
		b.Run(tc.name, func(b *testing.B) {
			f := busyFrame(200, 60)
			s := newFakeSession(f)
			a := fakeApp(b, s, 1740, 1000)
			lr, err := soft.NewRenderer(a.win, 1.5)
			if err != nil {
				b.Fatal(err)
			}
			defer lr.Release()
			a.win.BackingScale = 1.5
			a.win.TestRender(nil)
			if cols, rows := a.r.m.gridSize(a.win.WindowSize()); cols < 200 || rows < 60 || a.r.draws != 1 {
				b.Fatalf("the window holds %d×%d cells, %d frames drawn", cols, rows, a.r.draws)
			}
			b.ReportAllocs()
			for b.Loop() {
				if tc.next {
					f.Seq++
					s.set(f)
					a.win.InvalidateRender() // What a wake does, without its goroutine
				} else {
					a.win.InvalidateLayout()
				}
				if !a.win.FrameFn() {
					b.Fatal("no render pass")
				}
			}
			if want := 1; !tc.next && a.r.draws != want {
				b.Fatalf("%d frames drawn while the frame stayed the same", a.r.draws)
			}
		})
	}
}

// The window's loop not ending after a signal: the session is closed, what Close
// returned is reported, once, and the process is left with the exit code; when the loop
// ends after all, nothing is said twice.
func TestStuckLoopLeavesTheProcess(t *testing.T) {
	s := newFakeSession(twin.Frame{})
	s.closeErr = errors.New("a job did not stop")
	var stderr bytes.Buffer
	a := fakeApp(t, s, 800, 600)
	a.stderr = &stderr
	a.loopWait = 10 * time.Millisecond
	exited := make(chan int, 1)
	a.exit = func(code int) { exited <- code } // os.Exit does not return; this one does
	var exitCode, closesAtExit int
	code := a.run(func(*gui.Window) {
		if err := syscall.Kill(os.Getpid(), syscall.SIGTERM); err != nil {
			t.Error(err)
		}
		select { // The loop takes no notice of the window being closed
		case exitCode = <-exited:
			_, closesAtExit = s.counts()
		case <-time.After(20 * time.Second):
			t.Error("the process was not left")
		}
	})
	if exitCode != 1 || closesAtExit != 1 {
		t.Errorf("left with exit code %d after %d closes, want 1 after 1", exitCode, closesAtExit)
	}
	if !a.win.CloseRequested() {
		t.Error("the window was not told to close")
	}
	if _, closes := s.counts(); code != 1 || closes != 1 || stderr.String() != "twin-gui: a job did not stop\n" {
		t.Errorf("the loop ending afterwards: exit code %d, %d closes, stderr %q", code, closes, stderr.String())
	}
}

// What Twin refuses to take is said once, but for a session that has ended, which is the
// window closing; and a frame that is not drawn whole is said once.
func TestRefusalsAndCutFramesAreSaid(t *testing.T) {
	t.Run("a message refused", func(t *testing.T) {
		s := newFakeSession(twin.Frame{})
		var stderr bytes.Buffer
		a := fakeApp(t, s, 800, 600)
		a.stderr = &stderr
		s.mu.Lock()
		s.refuse = errors.New("twin: a session takes no host.thing from its host")
		s.mu.Unlock()
		for range 3 {
			a.win.EventFn(&gui.Event{Type: gui.EventKeyDown, KeyCode: gui.KeyDown})
		}
		resizeWindow(a, 1000, 700) // The size is not taken as told: it is sent again
		resizeWindow(a, 1000, 700)
		if a.cols == 125 {
			t.Error("a size Twin refused counts as told")
		}
		if got, want := stderr.String(), "twin-gui: twin: a session takes no host.thing from its host\n"; got != want {
			t.Errorf("stderr %q, want %q", got, want)
		}
	})
	t.Run("a session that ended", func(t *testing.T) {
		s := newFakeSession(twin.Frame{})
		var stderr bytes.Buffer
		a := fakeApp(t, s, 800, 600)
		a.stderr = &stderr
		s.end()
		a.win.EventFn(&gui.Event{Type: gui.EventKeyDown, KeyCode: gui.KeyDown})
		resizeWindow(a, 1000, 700)
		if stderr.Len() != 0 {
			t.Errorf("stderr %q", stderr.String())
		}
	})
	t.Run("a frame not drawn whole", func(t *testing.T) {
		// A cursor movement, which the grid leaves out and counts.
		s := newFakeSession(twin.Frame{Seq: 1, Text: "\x1b[2Jhello", W: 10, H: 2})
		var stderr bytes.Buffer
		a := fakeApp(t, s, 800, 600)
		a.stderr = &stderr
		a.win.TestRender(nil)
		s.show(twin.Frame{Seq: 2, Text: "\x1b[Hagain\x1b[K", W: 10, H: 2})
		woken(t, a)
		want := "twin-gui: frame 1 of 10×2 cells is not drawn as Twin rendered it: 1 of its sequences or characters are left out; this is said once\n"
		if a.r.draws != 2 || a.r.skipped != 2 || stderr.String() != want {
			t.Errorf("%d frames drawn, %d things left out of the last, stderr %q, want %q", a.r.draws, a.r.skipped, stderr.String(), want)
		}
	})
	t.Run("a whole frame", func(t *testing.T) {
		s := newFakeSession(startupGolden(t))
		var stderr bytes.Buffer
		a := fakeApp(t, s, 800, 600)
		a.stderr = &stderr
		a.win.TestRender(nil)
		if a.r.draws != 1 || stderr.Len() != 0 {
			t.Errorf("%d frames drawn, stderr %q", a.r.draws, stderr.String())
		}
	})
}
