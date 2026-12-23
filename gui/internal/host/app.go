package host

import (
	"errors"
	"flag"
	"fmt"
	"image/color"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/go-gui-org/go-gui/gui"
	"github.com/go-gui-org/go-gui/gui/backend"

	"github.com/meirka8/twin/internal/twin"
)

// usage is what --help prints.
const usage = `Usage: twin-gui [--version] [--help]

Twin, the two-pane file manager, in a window of its own. It starts in the working
directory and reads the same config and state as twin-fm.

  --version   print the version and exit
  --help      print this help and exit
`

// loopEndWait is how long the window's loop gets to end after a signal closed the
// session, before the process leaves without it.
const loopEndWait = 2 * time.Second

// session is what the window needs of a *twin.Session; a test gives another.
type session interface {
	Send(tea.Msg) error
	Frame() twin.Frame
	Painted(seq uint64)
	RequestQuit()
	Done() <-chan struct{}
	Close(timeout time.Duration) error
}

// Main is twin-gui after twin.ChildMain: it reads the arguments, runs the window until
// Twin quits, and returns the exit code: 0, 1 when Twin could not start or its session
// did not close cleanly (stderr says why), 2 for a wrong argument, no display to open a
// window on, or a failure of the window.
func Main(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("twin-gui", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}
	showVersion := fs.Bool("version", false, "")
	switch err := fs.Parse(args); {
	case errors.Is(err, flag.ErrHelp):
		_, _ = io.WriteString(stdout, usage)
		return 0
	case err != nil:
		_, _ = fmt.Fprintf(stderr, "twin-gui: %v\nRun twin-gui --help for the options.\n", err)
		return 2
	case fs.NArg() > 0:
		_, _ = fmt.Fprintf(stderr, "twin-gui: unexpected argument %q\nRun twin-gui --help for the options.\n", fs.Arg(0))
		return 2
	case *showVersion:
		info, _ := debug.ReadBuildInfo()
		_, _ = fmt.Fprintln(stdout, versionLine(version, info))
		return 0
	}
	// go-gui would fail on its own, with a panic that names an X11 connection: say what
	// is missing instead. (GOGUI_WAYLAND=1 alone, go-gui's switch to try the socket
	// wayland-0 with no WAYLAND_DISPLAY, is refused here too.)
	if os.Getenv("WAYLAND_DISPLAY") == "" && os.Getenv("DISPLAY") == "" {
		_, _ = fmt.Fprintln(stderr, "twin-gui: no display: WAYLAND_DISPLAY and DISPLAY are not set")
		return 2
	}
	a := newApp(stderr)
	a.win = gui.NewWindow(a.windowCfg())
	return a.run(backend.Run)
}

// app is the window and its session.
type app struct {
	stderr io.Writer
	errMu  sync.Mutex // Held to write to stderr
	// open starts the session: twin.NewSession, or a test's.
	open func(twin.SessionOptions) (session, error)
	win  *gui.Window
	// exit leaves the process when the window's loop is stuck (os.Exit), closeWait is
	// what Session.Close gets, and loopWait what the loop gets to end after a signal
	// closed the session: fields for the tests.
	exit      func(code int)
	closeWait time.Duration
	loopWait  time.Duration

	// The window's thread only.
	inited     bool // OnInit ran: the soft backend runs it itself for a window not drawn yet
	r          renderer
	seen       twin.Frame // The frame the canvas's version was last read from: the one to draw
	cols, rows int        // The size Twin was last told
	sized      bool       // It was told one
	gen        uint64     // Grows when the metrics change, so that the canvas is drawn again
	sendFailed bool       // A Send that failed has been reported
	cutSaid    bool       // A frame not drawn whole has been reported

	mu        sync.Mutex
	sess      session // nil until OnInit opened it, and for good when it could not
	ending    bool    // closeSession ran: no session is opened any more
	startErr  error   // Why no session was opened
	closeOnce sync.Once
	closeErr  error

	wakes      chan struct{} // One slot: the session's Wake leaves a mark, waker takes it
	ended      chan struct{} // Closed when the window's loop has ended: nothing wakes it
	endOnce    sync.Once
	reportOnce sync.Once
	code       int           // The exit code report settled on
	cell       atomic.Uint64 // The cell in device pixels, width<<32 | height, for Twin's pictures
}

func newApp(stderr io.Writer) *app {
	return &app{
		stderr: stderr,
		open: func(o twin.SessionOptions) (session, error) {
			s, err := twin.NewSession(o)
			if err != nil {
				return nil, err // Not a nil *twin.Session in a session that is not nil
			}
			return s, nil
		},
		exit:      os.Exit,
		closeWait: closeTimeout,
		loopWait:  loopEndWait,
		wakes:     make(chan struct{}, 1),
		ended:     make(chan struct{}),
	}
}

// windowCfg is the window: the size it opens at and the smallest it is asked to be, as
// near to the cells wanted as a guess of the cell allows (no font is measured before the
// backend exists), and the hooks.
func (a *app) windowCfg() gui.WindowCfg {
	guess := newMetrics(nil, 1)
	w, h := guess.windowSize(initialCols, initialRows)
	minW, minH := guess.windowSize(minCols, minRows)
	return gui.WindowCfg{
		Title:          windowTitle,
		Width:          w,
		Height:         h,
		MinWidth:       minW,
		MinHeight:      minH,
		BgColor:        guiColor(defaultBG),
		OnInit:         a.init,
		OnEvent:        a.onEvent,
		OnCloseRequest: a.closeRequest,
	}
}

// run runs the window's loop (backend.Run, on the calling goroutine, which must be the
// main one) until the window ends, then closes the session if nothing has yet, and
// returns the exit code. A signal closes the session first and then ends the loop.
func (a *app) run(loop func(*gui.Window)) int {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT)
	defer signal.Stop(sigs)
	go func() {
		select {
		case <-sigs:
		case <-a.ended:
			return
		}
		// Twin ends as twin-fm does on a signal: without asking, the jobs cancelled and
		// the state saved. Only then is the window told to go.
		err := a.closeSession()
		a.win.Close()
		timer := time.NewTimer(a.loopWait)
		defer timer.Stop()
		select {
		case <-a.ended:
		case <-timer.C:
			a.exit(a.report(err, nil)) // The loop is stuck; the session is closed
		}
	}()
	failure := a.runLoop(loop)
	a.loopEnded()
	return a.report(a.closeSession(), failure)
}

// loopEnded says the window's loop has ended: nothing wakes the window any more.
func (a *app) loopEnded() { a.endOnce.Do(func() { close(a.ended) }) }

// runLoop runs loop and returns what it panicked with, if it did: the session must be
// closed whatever happens to the window. go-gui panics when it cannot make the window
// (but with no GPU context, which it exits for by itself: see the package comment); the
// message says why, and the stack is only of use for a fault of the code, a
// runtime.Error.
func (a *app) runLoop(loop func(*gui.Window)) (failure error) {
	defer func() {
		r := recover()
		if r == nil {
			return
		}
		failure = fmt.Errorf("the window failed: %v", r)
		if _, fault := r.(runtime.Error); fault {
			failure = fmt.Errorf("%w\n%s", failure, debug.Stack())
		}
	}()
	loop(a.win)
	return nil
}

// report prints what went wrong and returns the exit code. It does so once: the window's
// loop may end just as the wait for it after a signal runs out, and then both ask.
func (a *app) report(closeErr, failure error) int {
	a.reportOnce.Do(func() {
		a.mu.Lock()
		startErr := a.startErr
		a.mu.Unlock()
		for _, err := range []error{startErr, closeErr} {
			if err != nil {
				a.complain("twin-gui: %v\n", err)
				a.code = 1
			}
		}
		if failure != nil {
			a.complain("twin-gui: %v\n", failure)
			a.code = 2
		}
	})
	return a.code
}

// complain writes to stderr, from any goroutine.
func (a *app) complain(format string, args ...any) {
	a.errMu.Lock()
	defer a.errMu.Unlock()
	_, _ = fmt.Fprintf(a.stderr, format, args...)
}

// init is the window's OnInit: the backend exists, so the fonts can be asked about, and
// nothing has been drawn. It opens the session.
func (a *app) init(w *gui.Window) {
	if a.inited {
		return
	}
	a.inited = true
	w.SetView(a.view)
	opts := twin.SessionOptions{
		Wake:     a.wake,
		CellSize: a.cellSize,
		NerdFont: drawsNerdFont(w.TextMeasurer()),
	}
	a.mu.Lock()
	if a.ending { // A signal came first
		a.mu.Unlock()
		return
	}
	s, err := a.open(opts)
	if err != nil {
		a.startErr = err
		a.mu.Unlock()
		w.Close()
		return
	}
	a.sess = s
	a.mu.Unlock()
	go a.waker(w)
	a.resize(w) // The size first, as a session asks
	// The window's own background, so that Twin's theme is the one for it, and true
	// colour (which a session starts with: said again, so that it does not depend on it).
	a.send(tea.BackgroundColorMsg{Color: color.RGBA{R: defaultBG.r, G: defaultBG.g, B: defaultBG.b, A: 0xff}})
	a.send(tea.ColorProfileMsg{Profile: colorprofile.TrueColor})
	go func() {
		// Twin has quit, or failed: close the session (never on the window's thread, which
		// would stand still meanwhile, nor from Wake), and only then the window.
		<-s.Done()
		_ = a.closeSession() // run reports it
		w.Close()
	}()
}

// session is the session, nil without one.
func (a *app) session() session {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sess
}

// closeSession closes the session, once, and returns what Close returned, at every call.
// Before a session is opened it keeps one from being opened. Safe from any goroutine
// but the session's own (Wake).
func (a *app) closeSession() error {
	a.mu.Lock()
	a.ending = true
	s := a.sess
	a.mu.Unlock()
	if s == nil {
		return nil
	}
	a.closeOnce.Do(func() { a.closeErr = s.Close(a.closeWait) })
	return a.closeErr
}

// wake is the session's Wake, on its goroutine: the frame may have changed. It never
// waits: it leaves a mark for waker, and wakes that come before waker took the last one
// are that one.
func (a *app) wake() {
	select {
	case a.wakes <- struct{}{}:
	default:
	}
}

// waker tells the window of each wake until its loop has ended: a render-only refresh
// (Window.InvalidateRender), after which version says whether there is a new frame to
// draw. It is a goroutine of its own because waking go-gui's loop may wait: on Wayland it
// is a write to an eventfd that cannot block, but on X11 it sends the server an event
// under the connection's lock (backend/gl/platform_state_x11.go), and a server that
// stalls would stall the caller, which must never be the session.
func (a *app) waker(w *gui.Window) {
	for {
		select {
		case <-a.ended:
			return
		case <-a.wakes:
		}
		select {
		case <-a.ended: // Both were ready: the window is gone
			return
		default:
			w.InvalidateRender()
		}
	}
}

// cellSize is the session's CellSize: the cell in device pixels, 0, 0 before the first
// layout.
func (a *app) cellSize() (w, h int) {
	v := a.cell.Load()
	return int(v >> 32), int(uint32(v))
}

// closeRequest is the window's close button (OnCloseRequest: with it set, go-gui leaves
// the decision to the app). The window is not closed here: Twin is asked to quit, which
// it does at once or, while jobs run, after asking; the window closes when its session
// has ended. With no session there is nothing to ask.
func (a *app) closeRequest(w *gui.Window) {
	if s := a.session(); s != nil {
		s.RequestQuit()
		return
	}
	w.Close()
}

// view is the window's view: one canvas, the whole window, which holds the keyboard.
func (a *app) view(w *gui.Window) gui.View {
	a.resize(w)
	if !w.IsFocus(gridID) {
		w.SetFocus(gridID) // Nothing else can take it, but a click outside every shape drops it
	}
	return gui.DrawCanvas(gui.DrawCanvasCfg{
		ID:        gridID,
		A11YCfg:   gui.A11YCfg{A11YLabel: windowTitle},
		Sizing:    gui.FillFill,
		Color:     guiColor(defaultBG),
		Clip:      true,
		Focusable: true,
		VersionFn: a.version,
		OnDraw:    func(dc *gui.DrawContext) { a.onDraw(w, dc) },
		OnKeyDown: a.onKeyDown,
	})
}

// resize measures the cell when the scale or the text measurer changed, and tells Twin
// the window's size in cells when it is not the one it was last told.
func (a *app) resize(w *gui.Window) {
	tm := w.TextMeasurer()
	scale := w.BackingScale
	if !(scale > 0) {
		scale = 1 // The backend says it with its first frame
	}
	if m := &a.r.m; m.cellW == 0 || m.scale != scale || m.measured != (tm != nil) {
		if a.r.setMetrics(newMetrics(tm, scale)) {
			a.gen++
			a.cell.Store(uint64(a.r.m.cellW)<<32 | uint64(a.r.m.cellH))
		}
	}
	cols, rows := a.r.m.gridSize(w.WindowSize())
	if a.sized && cols == a.cols && rows == a.rows {
		return
	}
	if a.send(tea.WindowSizeMsg{Width: cols, Height: rows}) {
		a.cols, a.rows, a.sized = cols, rows, true
	}
}

// version is the canvas's VersionFn, read by go-gui at every render pass: while it, the
// canvas's size and the scale stay the same, go-gui draws the triangles and texts it
// kept, and onDraw does not run.
//
// A pass with nothing new is still not free: go-gui measures every text it kept again
// (its ascent and its width, two lookups in the layout cache) to make the frame's
// commands, so a pass over an unchanged 200×60 grid costs about 5 ms on the window's
// thread (3.4 ms for a full screen of Twin's, 5.2 ms for the busiest frame, measured by
// BenchmarkWindowFrame200x60). Every key and click brings one such pass.
func (a *app) version() uint64 {
	if s := a.session(); s != nil {
		a.seen = s.Frame()
	}
	return a.seen.Seq + a.gen<<40
}

// onDraw draws the frame version saw, and has Twin told that it is on the screen
// (Session.Painted), which a drag out of the window needs.
//
// Twin is told the number of the frame drawn here, never Frame().Seq read later, and
// only once the pixels are shown: onDraw runs while go-gui makes the frame's commands,
// which the backend draws and presents after the pass; what is queued here runs at the
// start of the loop's next pass over this window (on Wayland, after the compositor's
// frame callback). Events the loop took meanwhile are dispatched before that pass, on
// this thread, and each is sent to Twin as it is dispatched, so every click that was
// waiting is sent before the Painted that follows it, as a session asks. A pass that
// draws what go-gui kept does not come here, and tells Twin nothing.
func (a *app) onDraw(w *gui.Window, dc *gui.DrawContext) {
	a.r.setFrame(a.seen)
	a.r.draw(dc)
	if (a.r.truncated || a.r.skipped > 0) && !a.cutSaid {
		a.cutSaid = true
		cut := ""
		if a.r.truncated {
			cut = ", and its last rows were not read (it is longer than a grid of its size is read for)"
		}
		a.complain("twin-gui: frame %d of %d×%d cells is not drawn as Twin rendered it: %d of its sequences or characters are left out%s; this is said once\n",
			a.r.seq, a.r.grid.Width(), a.r.grid.Height(), a.r.skipped, cut)
	}
	seq := a.r.seq
	w.QueueCommand(func(*gui.Window) {
		if s := a.session(); s != nil {
			s.Painted(seq)
		}
	})
}

// onKeyDown is a key press while the canvas has the keyboard, which is always.
func (a *app) onKeyDown(ctx gui.EventCtx) {
	e := ctx.Event
	if e == nil {
		return
	}
	if msg, ok := keyMsg(e); ok {
		a.send(msg)
		ctx.Consume()
		return
	}
	if e.KeyCode == gui.KeyTab {
		ctx.Consume() // With anything held too: go-gui would move the focus
	}
}

// onEvent sees what no shape handled: the characters typed, which a canvas has no hook
// for.
func (a *app) onEvent(e *gui.Event, _ *gui.Window) {
	if e.Type != gui.EventChar {
		return
	}
	if msg, ok := keyMsg(e); ok {
		a.send(msg)
		e.IsHandled = true
	}
}

// send hands msg to Twin, on the window's thread, and reports whether Twin took it: not
// without a session, nor after its end (the window is about to close: nothing to say). Any
// other refusal is a message a session does not take, a fault of this package: it is said
// on stderr, once.
func (a *app) send(msg tea.Msg) bool {
	s := a.session()
	if s == nil {
		return false
	}
	err := s.Send(msg)
	if err != nil && !errors.Is(err, twin.ErrSessionEnded) && !a.sendFailed {
		a.sendFailed = true
		a.complain("twin-gui: %v\n", err)
	}
	return err == nil
}

// nerdProbes are symbols of the Nerd Font sets Twin's icons come from (icons.go): Font
// Awesome, Seti-UI, Devicons, Codicons, Font Logos and Octicons.
var nerdProbes = [...]string{"\uf07b", "\uf15b", "\ue5fb", "\ue738", "\ueae8", "\uf308", "\uf410"}

// drawsNerdFont reports whether the fonts installed draw Nerd Font symbols, so that Twin
// shows icons: every probe must be shaped to a glyph of some font (go-glyph falls back
// from the text font to the installed font that covers the most of the Nerd Font layout),
// and none to the missing-glyph box. One layout per probe; false with no text measurer.
func drawsNerdFont(tm gui.TextMeasurer) bool {
	if tm == nil {
		return false
	}
	st := baseStyle()
	for _, icon := range nerdProbes {
		l, err := tm.LayoutText(icon, st, 0)
		if err != nil || len(l.Glyphs) == 0 {
			return false
		}
		if g := l.Glyphs[0]; !g.Shaped || g.GlyphID == 0 {
			return false
		}
	}
	return true
}
