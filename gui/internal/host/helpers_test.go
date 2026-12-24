package host

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/go-gui-org/go-gui/gui"

	"github.com/meirka8/twin/internal/twin"
)

// What these tests need of the machine, and what they must never do:
//
//   - No display, and none is used: TestMain unsets the variables go-gui finds one by
//     (GOGUI_WAYLAND too: set to 1 it makes go-gui try the socket wayland-0 with no
//     WAYLAND_DISPLAY), so nothing here could open a window even by mistake. The tests use
//     gui.NewTestWindow and the soft backend, which draw into memory.
//   - A monospace font installed where go-glyph looks (the system's and the user's font
//     folders): DejaVu Sans Mono is what CI installs. The tests that draw with the
//     machine's fonts (those that call softWindow, and TestGoldenFrameRenders) fail with
//     needsFont when there is none. They check positions, sizes and pixels of rectangles,
//     never a width a font measures or the look of a glyph, so any font will do; colour
//     emoji, CJK and Nerd Font faces are not needed.
//   - The test binary is a program built on internal/twin, so TestMain calls
//     twin.ChildMain first, as main does: a session that previews Markdown re-executes
//     the binary as the renderer's child, which must not run the tests again. So does a
//     program that needs a terminal, as the trampoline (twin.TerminalRole).
//   - No terminal emulator is started: $TERMINAL is one that fails at once, before Twin looks
//     for the machine's. A test that needs one names a fake in its config.
func TestMain(m *testing.M) {
	twin.ChildMain(twin.TerminalRole)
	if err := os.Setenv("TERMINAL", "/bin/false"); err != nil {
		panic(err)
	}
	for _, name := range []string{"WAYLAND_DISPLAY", "DISPLAY", "GOGUI_WAYLAND", "DBUS_SESSION_BUS_ADDRESS"} {
		if err := os.Unsetenv(name); err != nil {
			panic(err)
		}
	}
	os.Exit(m.Run())
}

// needsFont is what a test says when the machine has no font to measure.
const needsFont = "no monospace font is installed for go-glyph to measure: install one (DejaVu Sans Mono is what CI installs)"

// startupGolden is the frame of twin's TestGoldenStartupANSI, 80×24 cells, with colours.
func startupGolden(t *testing.T) twin.Frame {
	t.Helper()
	path := filepath.Join("..", "..", "..", "internal", "twin", "testdata", "TestGoldenStartupANSI.golden")
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return twin.Frame{Seq: 1, Text: string(text), W: 80, H: 24}
}

// The commands a recorder keeps, in logical pixels as the renderer gave them.
type (
	recRect struct {
		x, y, w, h float32
		c          gui.Color
	}
	recArc struct {
		cx, cy, rx, ry, start, sweep, width float32
		c                                   gui.Color
	}
	recText struct {
		x, y float32
		text string
		st   gui.TextStyle
	}
	recImage struct {
		x, y, w, h                 float32 // Where the whole picture goes
		src                        string
		clipX, clipY, clipW, clipH float32 // The part of the canvas it is drawn in
		filter                     gui.ImageFilter
	}
)

// recorder is a canvas that keeps what is drawn on it. order has a letter per command:
// r, a, t or i.
type recorder struct {
	rects  []recRect
	arcs   []recArc
	texts  []recText
	images []recImage
	filter gui.ImageFilter // What SetImageFilter last set
	order  []byte
	tm     gui.TextMeasurer // Measures text, when set
}

func (c *recorder) SetImageFilter(f gui.ImageFilter) { c.filter = f }

func (c *recorder) ImageClipped(x, y, w, h float32, src string, _ gui.Opt[float32], _ gui.Color, clipX, clipY, clipW, clipH float32) {
	c.images = append(c.images, recImage{x, y, w, h, src, clipX, clipY, clipW, clipH, c.filter})
	c.order = append(c.order, 'i')
}

func (c *recorder) FilledRect(x, y, w, h float32, col gui.Color) {
	c.rects = append(c.rects, recRect{x, y, w, h, col})
	c.order = append(c.order, 'r')
}

func (c *recorder) Arc(cx, cy, rx, ry, start, sweep float32, col gui.Color, width float32) {
	c.arcs = append(c.arcs, recArc{cx, cy, rx, ry, start, sweep, width, col})
	c.order = append(c.order, 'a')
}

func (c *recorder) Text(x, y float32, text string, st gui.TextStyle) {
	c.texts = append(c.texts, recText{x, y, text, st})
	c.order = append(c.order, 't')
}

func (c *recorder) TextWidth(text string, st gui.TextStyle) float32 {
	if c.tm == nil {
		return 0
	}
	return c.tm.TextWidth(text, st)
}

// devRect is a rectangle in whole device pixels.
type devRect struct{ x0, y0, x1, y1 int }

// device turns a logical length into device pixels, failing the test unless it is a whole
// number of them.
func device(t *testing.T, v, scale float32) int {
	t.Helper()
	d := float64(v) * float64(scale)
	n := math.Round(d)
	if math.Abs(d-n) > 1e-3 {
		t.Fatalf("%v logical pixels at scale %v is %v device pixels, not a whole number", v, scale, d)
	}
	return int(n)
}

// deviceRects are the rectangles recorded, in device pixels.
func (c *recorder) deviceRects(t *testing.T, scale float32) []devRect {
	t.Helper()
	out := make([]devRect, len(c.rects))
	for i, r := range c.rects {
		x, y := device(t, r.x, scale), device(t, r.y, scale)
		out[i] = devRect{x, y, x + device(t, r.w, scale), y + device(t, r.h, scale)}
	}
	return out
}

// drawFrame parses frame and draws it by m on a new recorder.
func drawFrame(m metrics, tm gui.TextMeasurer, f twin.Frame) (*recorder, *renderer) {
	r := &renderer{}
	r.setMetrics(m)
	r.setFrame(f)
	rec := &recorder{tm: tm}
	r.draw(rec)
	return rec, r
}

// fakeSession is a session a test controls: it keeps what it is sent and shows the frame
// it is given.
type fakeSession struct {
	mu      sync.Mutex
	frame   twin.Frame
	after   *twin.Frame // When set, the frame from the next call of Frame on: Twin rendering while the window draws
	sent    []tea.Msg
	refuse  error    // What Send returns, when set
	painted []uint64 // The frames Painted was called with
	notices []string // What Notify was called with
	// drag is DragPaths, when set: twin.ErrNothingToDrag without. asks are the cells it was
	// called with, started how often DragStarted was, tried how often DragTried.
	drag     func(col, row int) ([]string, string, error)
	asks     [][2]int
	started  int
	tried    int
	lights   []bool              // What SetLight was called with
	opts     twin.SessionOptions // What it was opened with (fakeApp)
	order    []string            // What was sent ("sent tea.MouseClickMsg") and painted ("painted 2"), in the order of the calls
	quits    int
	closes   int
	closeErr error
	done     chan struct{}
	ended    bool
	wake     func()
}

func newFakeSession(f twin.Frame) *fakeSession {
	return &fakeSession{frame: f, done: make(chan struct{})}
}

func (s *fakeSession) Send(msg tea.Msg) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ended {
		return twin.ErrSessionEnded
	}
	if s.refuse != nil {
		return s.refuse
	}
	s.sent = append(s.sent, msg)
	s.order = append(s.order, fmt.Sprintf("sent %T", msg))
	return nil
}

func (s *fakeSession) Painted(seq uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.painted = append(s.painted, seq)
	s.order = append(s.order, fmt.Sprintf("painted %d", seq))
}

// calls are what was sent and painted so far, in the order of the calls, without the
// sizes, colours and keys.
func (s *fakeSession) calls() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.order {
		if strings.HasPrefix(c, "painted ") || strings.HasPrefix(c, "sent tea.Mouse") {
			out = append(out, c)
		}
	}
	return out
}

// mouse are the mouse messages sent so far.
func (s *fakeSession) mouse() []tea.Msg {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []tea.Msg
	for _, msg := range s.sent {
		if _, ok := msg.(tea.MouseMsg); ok {
			out = append(out, msg)
		}
	}
	return out
}

func (s *fakeSession) Notify(text string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.notices = append(s.notices, text)
}

func (s *fakeSession) DragPaths(col, row int) ([]string, string, error) {
	s.mu.Lock()
	s.asks = append(s.asks, [2]int{col, row})
	s.order = append(s.order, fmt.Sprintf("asked %d %d", col, row))
	drag, ended := s.drag, s.ended
	s.mu.Unlock()
	switch {
	case ended:
		return nil, "", twin.ErrSessionEnded
	case drag == nil:
		return nil, "", twin.ErrNothingToDrag
	}
	return drag(col, row)
}

func (s *fakeSession) DragTried() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.tried++
	s.order = append(s.order, "drag tried")
}

func (s *fakeSession) DragStarted() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.started++
	s.order = append(s.order, "drag started")
}

// dragAsks are the cells DragPaths was called with so far, and how often DragStarted was.
func (s *fakeSession) dragAsks() (asks [][2]int, started int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([][2]int(nil), s.asks...), s.started
}

func (s *fakeSession) SetLight(light bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lights = append(s.lights, light)
}

// lit is what SetLight was called with so far.
func (s *fakeSession) lit() []bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]bool(nil), s.lights...)
}

// noticed are the texts Notify was called with so far.
func (s *fakeSession) noticed() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.notices...)
}

// paints are the frames Painted was called with so far.
func (s *fakeSession) paints() []uint64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]uint64(nil), s.painted...)
}

// set makes f the frame without waking the window.
func (s *fakeSession) set(f twin.Frame) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.frame = f
}

func (s *fakeSession) Frame() twin.Frame {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.frame
	if s.after != nil {
		s.frame, s.after = *s.after, nil
	}
	return f
}

func (s *fakeSession) RequestQuit() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.quits++
}

func (s *fakeSession) Done() <-chan struct{} { return s.done }

func (s *fakeSession) Close(time.Duration) error {
	s.mu.Lock()
	s.closes++
	s.mu.Unlock()
	s.end()
	return s.closeErr
}

// end is Twin quitting.
func (s *fakeSession) end() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.ended {
		s.ended = true
		close(s.done)
	}
}

// show makes f the frame and wakes the window, as a session does.
func (s *fakeSession) show(f twin.Frame) {
	s.mu.Lock()
	s.frame = f
	wake := s.wake
	s.mu.Unlock()
	if wake != nil {
		wake()
	}
}

// sizes are the window sizes sent so far.
func (s *fakeSession) sizes() []tea.WindowSizeMsg {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []tea.WindowSizeMsg
	for _, msg := range s.sent {
		if size, ok := msg.(tea.WindowSizeMsg); ok {
			out = append(out, size)
		}
	}
	return out
}

// keys are the key presses sent so far, as Twin spells them.
func (s *fakeSession) keys() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, msg := range s.sent {
		if k, ok := msg.(tea.KeyPressMsg); ok {
			out = append(out, k.String())
		}
	}
	return out
}

func (s *fakeSession) counts() (quits, closes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.quits, s.closes
}

// fakeApp is an app over s with a test window of w by h logical pixels: no backend, no
// text measurer (the cell is the guess), OnInit run.
func fakeApp(t testing.TB, s *fakeSession, w, h int) *app {
	t.Helper()
	return fakeAppWith(t, s, w, h, nil)
}

// fakeAppWith is fakeApp with prepare run on the app before its window is made, which
// is when OnInit runs.
func fakeAppWith(t testing.TB, s *fakeSession, w, h int, prepare func(a *app)) *app {
	t.Helper()
	a := newApp(os.Stderr)
	a.open = func(o twin.SessionOptions) (session, error) {
		s.mu.Lock()
		s.wake, s.opts = o.Wake, o
		s.mu.Unlock()
		return s, nil
	}
	if prepare != nil {
		prepare(a)
	}
	cfg := a.windowCfg()
	cfg.Width, cfg.Height = w, h
	a.win = gui.NewTestWindow(t, cfg)
	t.Cleanup(func() {
		_ = a.closeSession()
		a.loopEnded() // Ends the goroutine that wakes the window, when run did not
	})
	return a
}

// woken runs the window's frames until one has something to draw, as its loop does after
// a wake, which reaches the window through a goroutine. It fails the test when none
// comes.
func woken(t *testing.T, a *app) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !a.win.FrameFn() {
		if time.Now().After(deadline) {
			t.Fatal("the window was not woken")
		}
		time.Sleep(time.Millisecond)
	}
}

// resizeWindow is the backend saying the window has a new size, and the frame after it.
func resizeWindow(a *app, w, h int) {
	a.win.EventFn(&gui.Event{Type: gui.EventResized, WindowWidth: w, WindowHeight: h})
	a.win.TestRender(nil)
}
