package host

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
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
	Notify(text string)
	DragTried()
	DragPaths(col, row int) (paths []string, note string, err error)
	DragStarted()
	SetLight(light bool)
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
	a.schemes = portalScheme
	a.watchScheme() // Before the window is made: the answer is there by the time it opens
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
	// startDrag hands files to the window system to be dragged out of the window
	// (Window.StartFileDrag), on the window's thread: a field for the tests, which never
	// start a drag.
	startDrag func(w *gui.Window, cfg gui.FileDragCfg) error

	// pics are the pictures Twin sent (pictures.go): the session gives them, the renderer
	// draws them.
	pics *pictures

	// schemes says the desktop's colour scheme (scheme.go): the portal's, a test's, or nil
	// for none. schemeAt is when it was asked, schemeKnown is closed at its first answer
	// or when it has none to give, and schemeWait is how long the window's start waits
	// for that: a field for the tests.
	schemes     schemeSource
	schemeAt    time.Time
	schemeKnown chan struct{}
	knownOnce   sync.Once
	schemeWait  time.Duration

	// The window's thread only.
	inited     bool // OnInit ran: the soft backend runs it itself for a window not drawn yet
	r          renderer
	seen       twin.Frame // The frame the canvas's version was last read from: the one to draw
	cols, rows int        // The size Twin was last told
	sized      bool       // It was told one
	gen        uint64     // Grows when the metrics change, so that the canvas is drawn again
	look       *twin.Look // The look of the frame last seen: only its font is kept, the colours are each frame's
	want       lookFont   // The font it asks for
	fontStale  bool       // The font asked for is not the one measured
	missing    []string   // The families asked for that are not installed, as last said
	sendFailed bool       // A Send that failed has been reported
	cutSaid    bool       // A frame not drawn whole has been reported
	keys       keyboard   // The key down waiting for its character (keys.go)
	ptr        pointer    // The buttons down, the last press and the scroll left (mouse.go)
	drag       dragging   // The drags of files out of the window (drag.go)
	msgs       []tea.Msg  // What a character or pointer event sends, kept for the next
	away       bool       // Another window has the keyboard
	// now is the time of a press and of a scroll (time.Now): a field for the tests.
	now func() time.Time

	mu        sync.Mutex
	light     bool    // The desktop's colour scheme is light, as last reported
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
	a := &app{
		stderr: stderr,
		open: func(o twin.SessionOptions) (session, error) {
			s, err := twin.NewSession(o)
			if err != nil {
				return nil, err // Not a nil *twin.Session in a session that is not nil
			}
			return s, nil
		},
		exit:       os.Exit,
		startDrag:  (*gui.Window).StartFileDrag,
		now:        time.Now,
		closeWait:  closeTimeout,
		loopWait:   loopEndWait,
		schemeWait: schemeWait,
		wakes:      make(chan struct{}, 1),
		ended:      make(chan struct{}),
	}
	// A picture that came or went is a wake: the canvas's version has changed with it.
	a.pics = newPictures(a.wake, a.pictureRefused)
	a.r.pics = a.pics
	return a
}

// windowCfg is the window: the size it opens at and the smallest it is asked to be, as
// near to the cells wanted as a guess of the cell allows (no font is measured before the
// backend exists, and no config is read before the session opens), and the hooks. Its
// background is the default one until OnInit knows the theme's, before anything is shown.
func (a *app) windowCfg() gui.WindowCfg {
	guess := newMetrics(nil, 1)
	w, h := guess.windowSize(initialCols, initialRows)
	minW, minH := guess.windowSize(minCols, minRows)
	return gui.WindowCfg{
		Title:          windowTitle,
		WMClass:        appID,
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

// pictureRefused says why a picture is not drawn, on the goroutine that reads the pictures
// (and so after the session closed, too: Notify takes that): on stderr in full, and in
// Twin's status bar in a line, since a window started from a launcher has no stderr anyone
// reads and would show an empty pane with no reason. Pictures say only their first refusal.
func (a *app) pictureRefused(why error) {
	a.complain("twin-gui: a picture is not drawn: %v; this is said once\n", why)
	if s := a.session(); s != nil {
		line, _, _ := strings.Cut(why.Error(), "\n")
		s.Notify("A picture is not drawn: " + line)
	}
}

// loopEnded says the window's loop has ended: nothing wakes the window any more, and
// nothing draws, so the pictures are freed.
func (a *app) loopEnded() {
	a.endOnce.Do(func() {
		close(a.ended)
		a.pics.close()
	})
}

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
// nothing has been drawn. It opens the session, in the light theme if the desktop is known
// to be light by now (awaitScheme), and takes how Twin wants the window to look.
func (a *app) init(w *gui.Window) {
	if a.inited {
		return
	}
	a.inited = true
	w.SetView(a.view)
	a.awaitScheme()
	opts := twin.SessionOptions{
		Clipboard: a.copy,
		Wake:      a.wake,
		CellSize:  a.cellSize,
		Graphics:  a.pics.take,
		Kitty:     true, // Pictures at the window's pixels (pictures.go), unless [preview] images says otherwise
		// What a picture is sent as: see the rules of pictures.go.
		PicturePixels:       picturePixels,
		PictureSide:         pictureSideMax,
		PictureUncompressed: true,
		NerdFont:            drawsNerdFont(w.TextMeasurer()),
		// As twin-fm reads it: [theme] ls_colors colours the entries by it. A window started
		// from a desktop entry usually has none, one started from a shell has the shell's.
		LSColors: os.Getenv("LS_COLORS"),
		Terminal: true, // main calls twin.ChildMain with twin.TerminalRole
	}
	a.mu.Lock()
	if a.ending { // A signal came first
		a.mu.Unlock()
		return
	}
	opts.Light = a.light // Under mu: a change reported from now on is told the session (setScheme)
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
	// How Twin wants the window to look, known before its first frame: the config's font,
	// which the first size is measured with, and the theme's background, which the window
	// is cleared with from its first pass on.
	first := s.Frame().Look
	_, bg := windowColors(first)
	w.Config.BgColor = guiColor(bg)
	a.setLook(w, first)
	a.resize(w) // The size first, as a session asks
	// True colour, which a session starts with: said again, so that it does not depend on it.
	a.send(tea.ColorProfileMsg{Profile: colorprofile.TrueColor})
	go func() {
		// Twin has quit, or failed: close the session (never on the window's thread, which
		// would stand still meanwhile, nor from Wake), and only then the window.
		<-s.Done()
		_ = a.closeSession() // run reports it
		w.Close()
	}()
}

// watchScheme starts asking for the desktop's colour scheme, on goroutines of its own
// that end with the window's loop. Without a source it does nothing.
func (a *app) watchScheme() {
	if a.schemes == nil {
		return
	}
	a.schemeAt, a.schemeKnown = time.Now(), make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		<-a.ended
		cancel()
	}()
	go func() {
		defer a.schemeAnswered() // With no answer to give: nothing to wait for
		a.schemes(ctx, a.setScheme)
	}()
}

// schemeAnswered says the source answered, or never will.
func (a *app) schemeAnswered() { a.knownOnce.Do(func() { close(a.schemeKnown) }) }

// awaitScheme waits for the scheme's first answer, on the window's thread as it starts:
// for what is left of schemeWait since the bus was asked, which is before the window was
// made, so in practice not at all. An answer that comes later is taken as a change.
func (a *app) awaitScheme() {
	if a.schemeKnown == nil {
		return
	}
	timer := time.NewTimer(max(a.schemeWait-time.Since(a.schemeAt), 0))
	defer timer.Stop()
	select {
	case <-a.schemeKnown:
	case <-timer.C:
	}
}

// setScheme is the desktop's colour scheme, as the source reports it, on its goroutine:
// kept for the session that is not open yet, and told the one that is. No preference is
// dark, Twin's default.
func (a *app) setScheme(now scheme) {
	light := now == schemeLight
	a.mu.Lock()
	changed := light != a.light
	a.light = light
	s := a.sess
	a.mu.Unlock()
	a.schemeAnswered()
	if s != nil && changed {
		s.SetLight(light)
	}
}

// setLook takes the look of a frame, on the window's thread. Its colours are not kept:
// each frame is drawn in its own (renderer.setFrame, onDraw). Its font is: when it asks
// for another one, the cell is measured again and Twin is told the size, changed or not,
// as after any change of the cell.
func (a *app) setLook(w *gui.Window, l *twin.Look) {
	if l == a.look {
		return
	}
	a.look = l
	var want lookFont
	if l != nil {
		want = lookFont{family: l.Font, size: float32(l.FontSize), fallback: l.FallbackFonts}
	}
	if want.equal(a.want) {
		return
	}
	a.want, a.fontStale = want, true
	a.resize(w)
	w.InvalidateLayout() // The input method's rectangle is a cell
}

// fonts works out the font to draw in and the families to fall back on from what the
// look asks for and what is installed, gives the renderer the latter, and says which
// families asked for are not installed: once each, on stderr and in Twin's status bar.
func (a *app) fonts(w *gui.Window, tm gui.TextMeasurer) font {
	var installed []string
	if tm != nil {
		installed = gui.ListSystemFonts(w)
	}
	f, fallback, own, missing := fontsOf(a.want, newCatalogue(installed))
	a.r.setFaces(newFaces(tm, f, fallback, own))
	var news []string
	for _, name := range missing {
		if !slices.Contains(a.missing, name) {
			news = append(news, strconv.Quote(name))
		}
	}
	a.missing = missing
	if len(news) > 0 {
		text := "[gui]: the font " + news[0] + " is not installed"
		if len(news) > 1 {
			text = "[gui]: the fonts " + strings.Join(news, ", ") + " are not installed"
		}
		a.complain("twin-gui: %s\n", text)
		if s := a.session(); s != nil {
			s.Notify(text)
		}
	}
	return f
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

// view is the window's view: the grid, the whole window, which holds the keyboard. It is a
// container around the canvas because only a container can be what go-gui starts the
// input method for (AcceptsTextInput; a canvas has no such switch): while it has the
// keyboard, which is always, an input method composes, and what it commits arrives as
// characters (onEvent). The container takes the key presses and the mouse presses, which
// go-gui would otherwise use itself (Tab moves the focus) or mark as handled as it gives
// the grid the focus; everything else comes through onEvent.
func (a *app) view(w *gui.Window) gui.View {
	a.resize(w)
	if !w.IsFocus(gridID) {
		w.SetFocus(gridID) // Nothing else can take it, but a click outside every shape drops it
	}
	a.placeIME(w)
	return gui.Column(gui.ContainerCfg{
		ID:               gridID,
		A11YCfg:          gui.A11YCfg{A11YLabel: windowTitle},
		Sizing:           gui.FillFill,
		Padding:          gui.NoPadding,
		Spacing:          gui.NoSpacing,
		SizeBorder:       gui.NoBorder,
		Radius:           gui.NoRadius,
		Focusable:        true,
		AcceptsTextInput: true,
		OnKeyDown:        a.onKeyDown,
		OnMouseDown:      a.onMouseDown,
		// Neither the grid nor its canvas has a colour: what is under the cells is what the
		// window is cleared with, the background of the frame drawn (onDraw).
		Color: gui.ColorTransparent,
		Content: []gui.View{gui.DrawCanvas(gui.DrawCanvasCfg{
			ID:        canvasID,
			Sizing:    gui.FillFill,
			Clip:      true,
			VersionFn: a.version,
			OnDraw:    func(dc *gui.DrawContext) { a.onDraw(w, dc) },
		})},
	})
}

// placeIME tells the input method where the text goes, so that its window of candidates
// opens beside it: the first cell of the last row, where Twin's status line and its
// prompts are. (Twin does not say where its cursor is.)
func (a *app) placeIME(w *gui.Window) {
	m := a.r.m
	w.IMESetRect(0, m.px(max(a.rows-1, 0)*m.cellH), m.px(m.cellW), m.px(m.cellH))
}

// resize measures the cell when the scale, the text measurer or the font asked for
// changed, and tells Twin the window's size in cells when it is not the one it was last
// told, and again when the cell changed: Twin asks for the cell's size (cellSize) only
// when it is told a size, and a picture it sent is made for the pixels of the cells it
// knew.
func (a *app) resize(w *gui.Window) {
	tm := w.TextMeasurer()
	scale := w.BackingScale
	if !(scale > 0) {
		scale = 1 // The backend says it with its first frame
	}
	if m := &a.r.m; m.cellW == 0 || m.scale != scale || m.measured != (tm != nil) || a.fontStale {
		a.fontStale = false
		if was := a.r.m; a.r.setMetrics(measure(tm, scale, a.fonts(w, tm))) {
			a.gen++
			a.cell.Store(uint64(a.r.m.cellW)<<32 | uint64(a.r.m.cellH))
			if was.cellW != a.r.m.cellW || was.cellH != a.r.m.cellH {
				a.sized = false
			}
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
// kept, and onDraw does not run. A picture that came or went changes it too: the frame
// is the same, but its placeholder cells draw something else; and so does an image
// leaving go-gui's registry, which may be a picture it let go of (pictures.get).
//
// A pass with nothing new is still not free: go-gui measures every text it kept again
// (its ascent and its width, two lookups in the layout cache) to make the frame's
// commands, so a pass over an unchanged 200×60 grid costs about 5 ms on the window's
// thread (3.4 ms for a full screen of Twin's, 5.2 ms for the busiest frame, measured by
// BenchmarkWindowFrame200x60). Every key and click brings one such pass.
func (a *app) version() uint64 {
	if s := a.session(); s != nil {
		a.seen = s.Frame()
		a.setLook(a.win, a.seen.Look) // Before the version is read: a new font is a new cell
	}
	return a.seen.Seq + (a.gen+a.pics.gen.Load()+gui.ImageRegistryGen())<<40
}

// onDraw draws the frame version saw, and has Twin told that it is on the screen
// (Session.Painted), which a drag out of the window needs.
//
// Twin is told the number of the frame drawn here, never Frame().Seq read later, and
// only once the pixels are shown: onDraw runs while go-gui makes the frame's commands,
// which the backend draws and presents after the pass; what is queued here runs at the
// start of the loop's next pass over this window (on Wayland, after the compositor's
// frame callback). Events the loop took meanwhile are dispatched before that pass, on
// this thread, and each is sent to Twin as it is dispatched (mouse), so a click the loop
// has is sent before the Painted that follows it, as a session asks. A pass that draws
// what go-gui kept does not come here, and tells Twin nothing.
//
// On Wayland that is every click made by then: the loop reads the socket itself. On X11
// it is not quite: a goroutine of go-gui's reads the connection and hands the events over,
// so a click may still be on its way when a pass runs, and go-gui runs a pass of its own
// inside a resize event (ConfigureNotify), ahead of what is queued behind it. Such a click
// is sent a moment after a Painted it came before. That is safe: the frame then counts as
// on the screen for that moment at the click's stamp, and a drag needs one that had been
// there for half a second (twin's dragRowGuard), so the click is never taken for one made
// on a frame the user had not seen. A Painted that comes late only makes a frame younger.
//
// The window is cleared with the background of the frame drawn here: go-gui reads
// Config.BgColor after the pass, on this thread, as it draws what the pass made
// (Window.FrameBackground), and a pass that draws what it kept leaves both as they were.
// So the cells of one theme are never shown on the window of another.
func (a *app) onDraw(w *gui.Window, dc *gui.DrawContext) {
	a.r.setFrame(a.seen)
	w.Config.BgColor = guiColor(a.r.bg)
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

// onKeyDown is a key press while the grid has the keyboard, which is always. Every key is
// the grid's: go-gui does nothing more with it (it would move the focus for Tab).
func (a *app) onKeyDown(ctx gui.EventCtx) {
	if ctx.Event == nil {
		return
	}
	a.key(ctx.Window, ctx.Event)
	ctx.Consume()
}

// key sends Twin what a key down is (keys.go), or pastes the clipboard.
func (a *app) key(w *gui.Window, e *gui.Event) {
	switch msg, act := a.keys.keyDown(e); act {
	case keySend:
		a.send(msg)
	case keyPaste:
		a.paste(w)
	}
}

// pasteMax is the most text a paste hands Twin, in bytes: go-gui reads up to 16 MiB of
// the clipboard, and a megabyte in a prompt already takes Twin seconds to draw, at every
// key after it. A variable for the tests.
var pasteMax = 256 << 10

// paste sends Twin the clipboard's text as a paste, if it has any. Twin's dialogs decide
// what a paste of several lines or with control characters is to them. More than pasteMax
// is not pasted, and never cut: Twin says so in its status bar. The clipboard is read on
// the window's thread, where go-gui reads it; another program that is slow to give it
// holds the window for as long as go-gui waits for it (a second).
func (a *app) paste(w *gui.Window) {
	switch text := w.GetClipboard(); {
	case text == "":
	case len(text) > pasteMax:
		if s := a.session(); s != nil {
			s.Notify(fmt.Sprintf("Paste: the clipboard holds more than %d KiB", pasteMax>>10))
		}
	default:
		a.send(tea.PasteMsg{Content: text})
	}
}

// copy is the session's Clipboard, for Twin's Copy Path: on a command's goroutine. The
// clipboard is the window's, so the text is handed to its thread, and nothing is known
// here of what becomes of it; once the window's loop has ended there is none to hand it to.
func (a *app) copy(text string) error {
	select {
	case <-a.ended:
		return errors.New("the window is closed")
	default:
	}
	a.win.QueueCommand(func(w *gui.Window) { w.SetClipboard(text) })
	return nil
}

// onMouseDown is a press of a mouse button on the grid, which is the whole window. It is
// sent to Twin here, as the event is handled: see mouse.go and onDraw.
func (a *app) onMouseDown(ctx gui.EventCtx) {
	if ctx.Event == nil {
		return
	}
	a.mouse(ctx.Event)
	ctx.Consume()
}

// mouse sends Twin what a pointer event is (mouse.go), and then asks it what to drag when
// the event makes the last press a drag (drag.go): after the event's own messages, so that
// what Twin is sent, and when, is what it was without drags.
func (a *app) mouse(e *gui.Event) {
	cols, rows := 0, 0
	if a.sized {
		cols, rows = a.cols, a.rows
	}
	a.msgs = a.ptr.event(a.msgs[:0], e, a.r.m, cols, rows, a.now())
	if a.away && e.Type == gui.EventMouseDown {
		// go-gui hands a window without the keyboard its right presses, and not their
		// releases: the button is released for Twin at once.
		a.msgs = a.ptr.blur(a.msgs)
	}
	a.sendAll()
	if a.ptr.dragDue(e) {
		a.dragOut()
	}
}

// sendAll sends what is in msgs.
func (a *app) sendAll() {
	for i, msg := range a.msgs {
		a.send(msg)
		a.msgs[i] = nil
	}
	a.msgs = a.msgs[:0]
}

// onEvent sees what no shape handled: the characters typed, the releases, moves and
// scrolls of the mouse, the window losing the keyboard, and files dropped on it, which are
// ignored; and a key or a mouse press
// that reached no shape (a key while the grid did not have the focus, which view gives
// back to it).
func (a *app) onEvent(e *gui.Event, w *gui.Window) {
	switch e.Type {
	case gui.EventKeyDown:
		a.key(w, e)
		e.IsHandled = true
	case gui.EventKeyUp:
		a.keys.reset() // A key that typed nothing (a dead key) waits for no character any more
	case gui.EventChar:
		if a.msgs = a.keys.char(a.msgs[:0], e); len(a.msgs) > 0 {
			a.sendAll()
			e.IsHandled = true
		}
	case gui.EventMouseDown, gui.EventMouseUp, gui.EventMouseMove, gui.EventMouseScroll, gui.EventMouseLeave:
		a.mouse(e)
	case gui.EventUnfocused:
		// Another window has the keyboard: the key up and the button releases go there.
		a.away = true
		a.keys.reset()
		a.msgs = a.ptr.blur(a.msgs[:0])
		a.sendAll()
	case gui.EventFocused:
		a.away = false
	case gui.EventFileDropped:
		// Files dropped on the window: nothing. go-gui sends this on macOS only, and
		// accepts no drop on Linux (drag.go); should it ever, Twin is still told nothing.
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
	st := defaultFont.style()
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
