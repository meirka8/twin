package twin

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"runtime/debug"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
)

// The rules of the session runtime (the host's contract is on Session):
//   - One goroutine, the session's loop, runs Update; the model never leaves it. Each
//     command runs on a goroutine of its own and hands its message to the loop's queue, as
//     Bubble Tea's do: a tea.BatchMsg starts each of its commands on its own goroutine, a
//     tea.Sequence runs its commands one after another on one goroutine (a batch inside it
//     ends before the next command starts), and neither ever reaches Update. tea.QuitMsg
//     ends the loop without reaching Update; a tea.RawMsg goes to the host's Graphics
//     first and then to Update, which is the order Bubble Tea writes and hands it on in.
//   - Any other message declared in the bubbletea package that a command returns is one
//     the session does not run (tea.SetClipboard, tea.Exec's, a tea.Request*): it becomes
//     unknownTeaMsg, an error in the log, and never reaches Update as it was. A message of
//     any other package (Twin's results, the bubbles' blinks) goes to Update.
//   - The queue has no bound, so Send never waits for Update. After each message the loop
//     renders the frame (m.render) if the queue is empty, or if frameEvery has passed since
//     the last, and publishes it; Seq grows when the text or the size changes, and then
//     Wake is called, outside every lock.
//   - What twin-fm gets from the terminal goes through a sessionHost, taken by the command
//     when Update builds it where it can be (copyToClipboardCmd, cellSizeCmd), else when it
//     runs (programInTerminal, pluginInTerminal, which run inside commands). A session
//     runs a program that needs a terminal in a terminal emulator (terminal_host.go) when
//     its host says it can (Terminal), and refuses it otherwise (errNeedsTerminal); it
//     never reaches tea.Exec or flushInput's /dev/tty. terminal is a seam for the tests
//     only. A program in a terminal emulator outlives the session: Close lets go of it and
//     never ends it, but for a terminal plugin, whose reply nobody would read: its
//     trampoline ends it. Once Close
//     starts, the host is closed: a command still running starts no call of its functions
//     once Close has returned, but for one already past the check (closed is looked at,
//     then the function called: no lock, which a blocking callback could hold Close on),
//     and a terminal program gets ErrSessionEnded. Once a session has run in the process
//     (sessionsRan), a program never falls through to twin-fm's terminal either.
//   - activeHost is the process's one host: a second Session is refused while it is taken.
//     Close gives it back only when everything stopped; after a job or the loop that did
//     not stop in time it stays taken, so that no new session runs beside what is left.
//   - Close cancels the jobs first, then waits for the loop (within its timeout), then does
//     what twin-fm does after Run (endRun, afterRun): the watcher stops, the jobs are
//     waited for, the SFTP connections close, the pictures sent are deleted (Graphics) and
//     the state is saved. It also stops what quitNow stops (folder sizes, finds). A
//     command still running ends by itself later; its message is dropped, and one that owns
//     something (a watcher: resultOwner) lets go of it.
//   - A panic anywhere in the loop (Update, render, Wake, Graphics) or in a command ends
//     the loop with the error Close returns. As in twin-fm there is then no final model and
//     nothing is saved, but the last model that Update returned still has its watcher, folder
//     sizes and finds stopped.

// SessionOptions are the host's side of a Session. Each function may be nil.
type SessionOptions struct {
	// Clipboard puts text on the clipboard, for Copy Path; nil is the system's clipboard
	// (wl-copy, xclip, xsel). A failure is reported in Twin's error log.
	Clipboard func(text string) error
	// CellSize is the size of a cell in pixels, for pictures through the Kitty protocol;
	// nil is 0, 0 (unknown). Called on a command's goroutine.
	CellSize func() (w, h int)
	// Graphics takes the bytes of the Kitty graphics protocol Twin sends, in order, each
	// before the message that carried it is handled; on the session's goroutine, and the
	// deletion of the pictures sent on the goroutine that calls Close. It must not block
	// for long, and must never wait for the goroutine that calls Close or DragPaths, nor
	// call either. A host that draws the pictures itself reads each call's bytes with
	// DecodeGraphics (whole commands, never one cut in two); the slice is its own to keep.
	Graphics func([]byte)
	// Wake is called whenever the frame may have changed (Seq grew, or the session ended),
	// so the host redraws; on the session's goroutine, with no lock held. It may call Send
	// and Frame, never Close or DragPaths, and must never wait for the goroutine that calls
	// one of them.
	Wake func()
	// NerdFont: the window's font draws Nerd Font symbols, so [view] icons = "auto" shows
	// icons. LSColors is what LS_COLORS would be ("" for none): the host decides, Twin
	// reads no environment for it. Kitty: Graphics draws pictures through the Kitty
	// protocol with Unicode placeholders, as kitty and Ghostty do: what DecodeGraphics
	// reads, over the cells cellgrid.Cell.Placement names, in pixels of CellSize. A change
	// of that size is taken when the window's size is sent again, changed or not.
	NerdFont bool
	LSColors string
	Kitty    bool
	// PicturePixels is the most pixels a picture is sent with through Graphics, and
	// PictureSide the longest side of one, in pixels: for a host that draws pictures at
	// its window's own pixels, and cannot draw one over some size. 0 is twin-fm's: 2^21
	// pixels, and any side. More than PicturePixelsMax counts as it. PictureUncompressed
	// sends the PNG without compressing it, for a host that reads it in this process:
	// about three bytes a pixel, and half a second less for 8 megapixels. The PNG is
	// Twin's own encoding of the pixels it decoded either way.
	PicturePixels, PictureSide int
	PictureUncompressed        bool
	// Terminal: programs that need a terminal (the editor, the shell, a command, ssh asking
	// for a password) run in the user's terminal emulator, which is told to run this very
	// program again. So its main must call ChildMain(TerminalRole) first, and NewSession
	// refuses the option without. False refuses such programs.
	Terminal bool
	// Light: the desktop's colour scheme is light as the session starts, so the first
	// frame's Look is the light theme's unless [theme] mode says otherwise. SetLight says
	// a change. See window_look.go.
	Light bool
}

// Frame is a frame Twin rendered: Text is lines of ANSI-styled text (SGR sequences, the
// Kitty protocol's placeholders when Kitty is set, and with Look.Bidi the marks of
// right-to-left text, bidi.go: cellgrid reads all three) for a window of W×H cells, and Look
// how the window itself is to look under it: the theme's colours Text was rendered for,
// and the config's font (window_look.go). Seq numbers the frames; it grows only when Text,
// W, H or the look changes. Look is never nil in a session's frame, the one before the
// first size included; its pointer changes only when the look does, and what it points to
// is shared: read only.
type Frame struct {
	Seq  uint64
	Text string
	W, H int
	Look *Look
}

// PicturePixelsMax is the most SessionOptions.PicturePixels asks for: 4096×4096.
const PicturePixelsMax = 1 << 24

// errNeedsTerminal is what a program Twin would run in its terminal gets in a session.
var errNeedsTerminal = errors.New("needs a terminal, and this window has none to run it in")

// ErrSessionOpen is NewSession's error while another Session of the process is open, or
// one left something running when it closed.
var ErrSessionOpen = errors.New("twin: a Session is open in this process already; Close it first")

// errSessionStuck is NewSession's error after a Session closed with a job or its loop still
// running.
var errSessionStuck = errors.New("twin: the last Session closed with a job or its loop still running, so no other may start in this process")

// ErrSessionEnded is Send's error once the session has ended.
var ErrSessionEnded = errors.New("twin: the session has ended")

// errLoopStuck is Close's error when the loop did not end within its timeout.
var errLoopStuck = errors.New("the session's loop did not end in time (is Wake or Graphics waiting for the goroutine that called Close?); the state is not saved")

// frameEvery bounds how long a stream of messages with no break goes without a frame.
const frameEvery = 16 * time.Millisecond

// errNoTerminalRole is NewSession's error for Terminal in a program that would not know
// what to do when a terminal ran it.
var errNoTerminalRole = errors.New("twin: SessionOptions.Terminal needs a main that calls ChildMain(TerminalRole) first")

// sessionHost is the seams of a Session (see the rules): copyToClipboardCmd
// (commands.go), cellSizeCmd (preview_kitty.go), programInTerminal (edit.go) and
// pluginInTerminal (plugin_terminal.go) ask it.
type sessionHost struct {
	clipboard func(string) error
	cellSize  func() (int, int)
	terminal  func(tea.ExecCommand) error
	emulator  *terminalHost // Runs programs in terminal emulators; nil without Terminal
	closed    atomic.Bool   // Close has started: no function of the host is called any more
	stuck     atomic.Bool   // Close left something running: the host stays taken
}

// activeHost is the open Session's host, nil without one (twin-fm, and most tests).
// sessionsRan says a Session has run in this process: a terminal program is refused even
// after it closed (the tests set it back).
var (
	activeHost  atomic.Pointer[sessionHost]
	sessionsRan atomic.Bool
)

// exec is tea.Exec for a session: the program runs in a terminal emulator and exec's
// command waits for its end (terminal_host.go; a terminal plugin's pluginExec.runHosted),
// or it is refused (without Terminal; the tests' terminal aside). Either way fn reports it
// and releases what the program was given (the folder it was to start in, a plugin's
// descriptors). h is nil for a command that runs after its session closed.
func (h *sessionHost) exec(c tea.ExecCommand, fn tea.ExecCallback) tea.Cmd {
	return func() tea.Msg {
		var err error
		switch {
		case h == nil || h.closed.Load():
			err = &notStartedError{ErrSessionEnded}
		case h.terminal != nil:
			err = h.terminal(c)
		case h.emulator != nil:
			switch x := c.(type) {
			case *flushingExec:
				err = h.emulator.run(x.Cmd, x.hosted)
			case *pluginExec:
				err = x.runHosted(h.emulator)
			default: // Never: these are what the seams are given
				err = &notStartedError{errNeedsTerminal}
			}
		default:
			err = &notStartedError{errNeedsTerminal}
		}
		if fn == nil {
			return nil
		}
		return fn(err)
	}
}

// inSession returns the host a program run now goes to, and whether one does: in a
// process where a session ran, even after it closed (with a nil host).
func inSession() (*sessionHost, bool) {
	if h := activeHost.Load(); h != nil {
		return h, true
	}
	return nil, sessionsRan.Load()
}

// copy is copyToClipboardCmd's work for a session.
func (h *sessionHost) copy(text string) tea.Msg {
	if h.closed.Load() {
		return nil
	}
	write := writeClipboard
	if h.clipboard != nil {
		write = h.clipboard
	}
	if err := write(text); err != nil {
		return clipboardFailedMsg{err: fmt.Errorf("copying to the clipboard: %w", err)}
	}
	return nil
}

// cellSizeOf is the cell size h gives, twin-fm's (readCellSize) without one.
func cellSizeOf(h *sessionHost) (int, int) {
	switch {
	case h == nil:
		return readCellSize()
	case h.closed.Load() || h.cellSize == nil:
		return 0, 0
	}
	return h.cellSize()
}

// A Session runs Twin for a host other than Bubble Tea's terminal program: a window that
// sends Twin its keys, mouse and size and draws the frames Twin renders. Twin's logic is
// the same as twin-fm's; the session is only the runtime around it.
//
// The host's contract:
//   - Send the window's size (a tea.WindowSizeMsg, in cells) first, and again on every
//     change; until then the frame is for 0×0. Say whether the desktop is light or dark
//     (SessionOptions.Light, SetLight), and draw each frame with the colours and the font
//     of its own Look: the window's own colours are the theme's. (A host with a
//     background of its own may send it as a tea.BackgroundColorMsg instead, as a terminal
//     does; the Look is the theme's all the same.)
//   - Keys are tea.KeyPressMsg as Bubble Tea makes them: Code and Mod name the key, Text is
//     what it types (set for any key that types, in any script), and BaseCode the key at
//     the same place on a US layout, which Twin reads only for a key whose Code is not
//     ASCII, so Ctrl and Alt shortcuts work in a Hebrew or Russian layout. KeyNames and
//     BoundKeys spell the keys as Twin matches them.
//   - To let the user drag files out of the window, call Painted with a frame's Seq right
//     after drawing it: DragPaths refuses what had not been on the screen for a moment when
//     the button went down, and everything if Painted is never called.
//   - Redraw on Wake from Frame. Wake and Graphics are called on the session's goroutine
//     (the goodbye of Graphics on Close's) and must never wait for the goroutine that calls
//     Close.
//   - When the window is asked to close, call RequestQuit, which asks first while jobs
//     run; once Done is closed, call Close. Close may also be called at any time (a
//     signal), and the session handles no signals: the host catches SIGTERM and SIGHUP and
//     calls Close, so that jobs are cancelled and the state is saved.
//   - Only one Session runs in a process at a time.
type Session struct {
	opts  SessionOptions
	host  *sessionHost
	first model // The model the run started from: its jobs and connections are every copy's

	mu       sync.Mutex
	cond     *sync.Cond // Broadcast when the queue, inFlight, busy or the end change
	queue    []tea.Msg
	inFlight int  // Commands whose message is not in the queue yet
	busy     bool // The loop is handling a message
	stopping bool // Close asked the loop to end
	ended    bool // The loop has ended: the queue takes nothing more
	paints   paintLog
	now      func() time.Time // time.Now, for paints and clicks; the tests' clock

	frame   atomic.Pointer[Frame]
	done    chan struct{} // Closed when the loop ends
	over    chan struct{} // Closed after the loop's last Wake
	last    model         // The last model Update returned, or the first
	final   tea.Model     // The model the loop ended with, nil after a panic
	loopErr error         // A panic that ended the loop

	closeOnce sync.Once
	closeErr  error
}

// NewSession starts Twin as twin-fm starts (the working directory, the state, the config),
// with the host's side in opts. The terminal it reports has true colour, is in no tmux or
// zellij, and has opts' font, LS_COLORS and graphics. It is ErrSessionOpen while another
// Session of the process is open, or after one that closed with something still running.
func NewSession(opts SessionOptions) (*Session, error) {
	if err := hostFree(); err != nil { // Before the config and the state are read
		return nil, err
	}
	if opts.Terminal && !terminalRole.Load() {
		return nil, errNoTerminalRole
	}
	m, err := loadModel(sessionEnv(opts))
	if err != nil {
		return nil, fmt.Errorf("twin: the working directory: %w", err)
	}
	m.mux = newMuxCache(windowMuxProbe())
	return startSession(m, opts)
}

// sessionEnv is the terminal a session's model is told it has: what opts say of the
// window, and nothing of the process's environment.
func sessionEnv(opts SessionOptions) terminalEnv {
	return terminalEnv{nerdFont: opts.NerdFont, lsColors: opts.LSColors, kitty: opts.Kitty,
		picturePixels: min(max(opts.PicturePixels, 0), PicturePixelsMax), pictureSide: max(opts.PictureSide, 0),
		pictureUncompressed: opts.PictureUncompressed}
}

// hostFree says why no session may start now, if one may not.
func hostFree() error {
	switch h := activeHost.Load(); {
	case h == nil:
		return nil
	case h.stuck.Load():
		return errSessionStuck
	}
	return ErrSessionOpen
}

// startSession runs m in a new Session: NewSession, or a test's model.
func startSession(m model, opts SessionOptions) (*Session, error) {
	return startSessionWith(m, opts, nil)
}

// startSessionWith is startSession with terminal as the program runner, for the tests only
// (see the rules).
func startSessionWith(m model, opts SessionOptions, terminal func(tea.ExecCommand) error) (*Session, error) {
	h := &sessionHost{clipboard: opts.Clipboard, cellSize: opts.CellSize, terminal: terminal}
	m.onScreen.on = true
	m.setActions(m.actions)  // Those of a window
	m.styles.bidi = m.bidi() // And its marks, which restyle gave a model not yet in a session
	if opts.Light {
		m.lightBG = true // The desktop's colour scheme, as SetLight says it later
		m.restyle()
	}
	s := &Session{now: time.Now, opts: opts, host: h, first: m, last: m, final: m, done: make(chan struct{}), over: make(chan struct{})}
	s.cond = sync.NewCond(&s.mu)
	look := m.look()
	s.frame.Store(&Frame{Look: &look}) // Before any size: how the window is to look as it opens
	if opts.Terminal {
		h.emulator = newTerminalHost(func(text string) { s.enqueue(logNoticeMsg{text: text}) })
		h.emulator.setConfig(m.cfg.GUI)
	}
	s.queue = []tea.Msg{tea.ColorProfileMsg{Profile: colorprofile.TrueColor}}
	// From here on any command may find h: it is whole.
	if !activeHost.CompareAndSwap(nil, h) {
		if err := hostFree(); err != nil {
			return nil, err
		}
		return nil, ErrSessionOpen // Freed meanwhile by a Close: the other session was open
	}
	sessionsRan.Store(true)
	s.start(m.initCmd(nil))
	go s.loop(m)
	return s, nil
}

// windowMuxProbe finds no tmux or zellij and runs nothing: a window is in neither, even
// when the program was started from a terminal in one.
func windowMuxProbe() muxProbe {
	none := errors.New("not in a terminal")
	return muxProbe{
		getenv:       func(string) string { return "" },
		lookPath:     func(string) (string, error) { return "", none },
		run:          func(context.Context, []string) ([]byte, error) { return nil, none },
		ttyDevice:    func() (uint64, error) { return 0, none },
		deviceOf:     func(string) (uint64, error) { return 0, none },
		leaderParent: func() (muxServer, error) { return muxServer{}, none },
	}
}

// Send hands the host's input to Twin: a key press, a paste, a mouse click, release, wheel
// or motion, the window's size, its background colour or colour profile. Any other message
// is refused with an error, and every message once the session has ended, with
// ErrSessionEnded. Safe from any goroutine; it never waits for Twin to handle it.
func (s *Session) Send(msg tea.Msg) error {
	switch msg.(type) {
	case tea.KeyPressMsg, tea.PasteMsg, tea.MouseClickMsg, tea.MouseReleaseMsg, tea.MouseWheelMsg,
		tea.MouseMotionMsg, tea.WindowSizeMsg, tea.BackgroundColorMsg, tea.ColorProfileMsg:
	default:
		return fmt.Errorf("twin: a session takes no %T from its host", msg)
	}
	if !s.enqueue(msg) {
		return ErrSessionEnded
	}
	return nil
}

// RequestQuit is the window's close button: Twin quits, or, while jobs run, asks first in
// the status bar. Its yes counts only after half a second with no key pressed, so a "y"
// typed on for something else does not quit; no always dismisses it, which changes
// nothing. Asked again while the question is open, it does nothing. Done is closed once Twin quits. Safe from any goroutine.
func (s *Session) RequestQuit() { s.enqueue(sessionQuitMsg{}) }

// sessionQuitMsg is RequestQuit on the loop's goroutine. The question comes by itself,
// not from a key, so its keyGuard is armed; it goes on top rather than below (openBelow)
// because the close button must show something now, as the drive picker's question to run
// udisksctl does: under a dialog it would stay hidden until that one closed.
type sessionQuitMsg struct{}

func (sessionQuitMsg) apply(m *model) tea.Cmd {
	if slices.ContainsFunc(m.modals, func(md modal) bool { _, ok := md.(quitQuestionModal); return ok }) {
		return nil
	}
	if running, queued := m.jobs.counts(); running+queued > 0 {
		q := newQuitQuestion(running, queued)
		q.arm(m)
		m.openModal(q)
		return nil
	}
	i := slices.IndexFunc(m.actions, func(a action) bool { return a.name == "quit" })
	if i < 0 {
		return m.quitNow() // Never: the config keeps quit (config.actions)
	}
	return m.actions[i].do(m)
}

// DragPaths is what a drag out of the window takes: the absolute paths of the files, to be
// offered with the copy action only (see drag.go), and a note to show the user, "" for none:
// how many files go, how many of them are out of view or left out, and where links lead.
// (col, row) is the cell where the left button was pressed. Send that press (a
// tea.MouseClickMsg) at once, as for any click, and ask once the pointer has moved far
// enough, with the button still down: a drag is only of the entry the last press was on, so
// without the press the answer is a refusal.
//
// The error says why nothing may be dragged, in a line to show the user (Notify);
// ErrNothingToDrag is a press on no entry, to be ignored. Asking changes nothing in Twin.
// It answers after every message sent before it is handled, within a second or with an
// error, at once with ErrSessionEnded when the session ends. Safe from any goroutine, the
// window's too, except in Wake and Graphics, which the answer would wait for. Use the
// answer at once and once: check that the button is still down, and ask again for the next.
// Say that the press became a drag attempt first (DragTried), and when the drag has started,
// say so (DragStarted).
func (s *Session) DragPaths(col, row int) (paths []string, note string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), dragWait)
	defer cancel()
	stop := context.AfterFunc(ctx, func() {
		s.mu.Lock()
		s.cond.Broadcast()
		s.mu.Unlock()
	})
	defer stop()
	answered := false // It and the results below are guarded by s.mu
	var got struct {
		paths []string
		note  string
		err   error
	}
	ask := dragAskMsg{ctx: ctx, col: col, row: row, answer: func(paths []string, note string, err error) {
		s.mu.Lock()
		defer s.mu.Unlock()
		answered = true
		got.paths, got.note, got.err = paths, note, err
		s.cond.Broadcast()
	}}
	if !s.enqueue(ask) {
		return nil, "", ErrSessionEnded
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for !answered && !s.stopping && !s.ended && ctx.Err() == nil {
		s.cond.Wait()
	}
	switch {
	case s.stopping || s.ended:
		return nil, "", ErrSessionEnded
	case !answered:
		return nil, "", dragFailed(errDragSlow)
	}
	return got.paths, got.note, got.err
}

// Painted tells Twin that the frame numbered seq (Frame.Seq) is on the screen: call it right
// after drawing it, for every frame drawn. A drag is taken only of what the user had seen for
// half a second as they pressed, so without it DragPaths refuses every drag. Safe from any
// goroutine, Wake's too.
//
// Twin believes it, and a click counts from when it is sent: Send stamps it. So give seq of
// the frame that was drawn, not of a newer one, call Painted only once its pixels are shown,
// and Send every click that is waiting before the next Painted: a click sent after the frame
// that followed it reads as a press on that frame.
func (s *Session) Painted(seq uint64) {
	if seq > s.Frame().Seq {
		return // No such frame yet
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paints.add(seq, s.now())
}

// Notify shows text in Twin's status bar for a few seconds, as a notice that is not logged:
// why a drag was refused, or its note. Safe from any goroutine.
func (s *Session) Notify(text string) { s.enqueue(sessionNoticeMsg{text: text}) }

// DragTried tells Twin that the press it was sent last has become a drag attempt: the pointer
// moved far enough with the button down. Call it then, from the thread that sends the
// clicks, before DragPaths is asked and before any later click is sent: whatever becomes of
// the drag, the click after that press is a click of its own, never the second of a double
// click on it. So a drag that Twin refuses, that the user lets go of, or that the window
// system does not start, tried again at once, opens no entry and runs nothing. The press
// stays the one DragPaths answers for, and nothing else changes. Safe from any goroutine.
func (s *Session) DragTried() { s.enqueue(dragTriedMsg{}) }

// DragStarted tells Twin that the window system has taken the files of DragPaths' last
// answer: call it once the drag has started. The press they were dragged from is used up:
// its release never reaches the window, so the next click is a click of its own, never the
// second of a double click on that press, and DragPaths answers for no press before this
// call. Nothing else changes, and nothing is ever done to the files. Safe from any goroutine.
func (s *Session) DragStarted() { s.enqueue(dragStartedMsg{}) }

// Done is closed once Twin has ended: it quit, Close was called or it failed (Close
// returns why).
func (s *Session) Done() <-chan struct{} { return s.done }

// Frame returns the last frame rendered. Safe from any goroutine.
func (s *Session) Frame() Frame { return *s.frame.Load() }

// Close ends Twin if it runs and does what twin-fm does when it ends: it cancels the jobs
// and gives them, and the end of the loop, at most timeout; then it stops watching the
// folders, closes the SFTP connections, deletes the pictures sent (through Graphics) and
// saves the state. It returns what went wrong: a failure that ended Twin, a job or the
// loop that did not stop in time (then no other Session may start in the process: what is
// left may still write), the state not saved. However short timeout is (0 included), the
// loop gets at least a quarter of a second to end, so an idle or quit session closes and
// saves; the jobs get what is left of timeout, nothing more for 0. Later calls return the
// same. Never call it from Wake or Graphics.
func (s *Session) Close(timeout time.Duration) error {
	s.closeOnce.Do(func() { s.closeErr = s.close(timeout) })
	return s.closeErr
}

func (s *Session) close(timeout time.Duration) error {
	deadline := time.Now().Add(timeout)
	s.host.closed.Store(true)
	s.mu.Lock()
	s.stopping = true
	s.cond.Broadcast()
	s.mu.Unlock()
	jobsStopped := s.first.jobs.stop(0) // Cancels every job now; endRun waits for them below
	if t := s.host.emulator; t != nil {
		// The programs run on in their terminals; Twin's end of each is let go of.
		t.halt()
		defer t.cleanUp()
	}
	if !s.loopEnded(max(time.Until(deadline), minLoopWait)) {
		s.host.stuck.Store(true) // wake and Graphics do nothing from now on
		if s.first.sftp != nil {
			s.first.sftp.closeAll()
		}
		go func() { // The loop may end later: what its model runs stops then
			<-s.over
			last := s.last
			last.stopWatching()
			last.stopSizing()
			last.stopSearches()
		}()
		errs := []error{fmt.Errorf("twin: %w", errLoopStuck)}
		if !jobsStopped {
			errs = append(errs, fmt.Errorf("twin: %w", errJobLeft))
		}
		return errors.Join(errs...)
	}
	errs := []error{s.loopErr}
	last := s.last
	last.stopSizing()   // As quitNow does: the walks counting folder sizes end
	last.stopSearches() // And the finds, with their fd or rg
	if !endRun(s.first, last, max(time.Until(deadline), 0)) {
		s.host.stuck.Store(true)
		errs = append(errs, fmt.Errorf("twin: %w", errJobLeft))
	}
	byeErr, saveErr := afterRun(s.final, func(bye string) (err error) {
		defer func() {
			if r := recover(); r != nil {
				err = fmt.Errorf("twin: Graphics panicked on the goodbye: %v", r)
			}
		}()
		if g := s.opts.Graphics; g != nil {
			g([]byte(bye))
		}
		return nil
	})
	errs = append(errs, byeErr, saveErr)
	if !s.host.stuck.Load() {
		activeHost.CompareAndSwap(s.host, nil)
	}
	return errors.Join(errs...)
}

// minLoopWait is the least Close waits for the loop to end, whatever its timeout.
const minLoopWait = 250 * time.Millisecond

// loopEnded waits at most wait for the loop's end (after its last Wake), looking first
// without waiting and once more when the time is up.
func (s *Session) loopEnded(wait time.Duration) bool {
	select {
	case <-s.over:
		return true
	default:
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-s.over:
		return true
	case <-timer.C:
	}
	select {
	case <-s.over:
		return true
	default:
		return false
	}
}

// resultOwner is a result that owns something (a watcher) to let go of when it is never
// applied: a session that ended drops it.
type resultOwner interface{ drop() }

// enqueue puts msg at the end of the queue, unless the loop has ended; then msg is
// dropped, and what it owns let go of.
func (s *Session) enqueue(msg tea.Msg) bool {
	s.mu.Lock()
	if s.ended {
		s.mu.Unlock()
		dropResult(msg)
		return false
	}
	if click, ok := msg.(tea.MouseClickMsg); ok { // What the user saw as they pressed, not as it is handled
		msg = stampedClick{click: click, stamp: s.paints.stamp(s.now())}
	}
	s.queue = append(s.queue, msg)
	s.cond.Broadcast()
	s.mu.Unlock()
	return true
}

// dropResult lets go of what msg owns, if anything.
func dropResult(msg tea.Msg) {
	if o, ok := msg.(resultOwner); ok {
		o.drop()
	}
}

// start runs cmd on a goroutine of its own and hands on its message; nothing once Close
// has started or the loop has ended.
func (s *Session) start(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	s.mu.Lock()
	if s.ended || s.stopping {
		s.mu.Unlock()
		return
	}
	s.inFlight++
	s.mu.Unlock()
	go func() {
		defer s.finished()
		s.handOn(s.call(cmd), false)
	}()
}

// finished counts a command's goroutine out.
func (s *Session) finished() {
	s.mu.Lock()
	s.inFlight--
	s.cond.Broadcast()
	s.mu.Unlock()
}

// call runs cmd; a panic is the loop's end (commandPanicked).
func (s *Session) call(cmd tea.Cmd) (msg tea.Msg) {
	defer func() {
		if r := recover(); r != nil {
			msg = commandPanicked{err: fmt.Errorf("twin: a command panicked: %v\n%s", r, debug.Stack())}
		}
	}()
	return cmd()
}

// commandPanicked ends the loop: a command panicked.
type commandPanicked struct{ err error }

// handOn hands a command's message on: see the rules. A batch's commands start on their
// own goroutines, or, in a sequence (wait), run here and end before handOn returns.
func (s *Session) handOn(msg tea.Msg, wait bool) {
	switch msg := msg.(type) {
	case nil:
	case tea.BatchMsg:
		if !wait {
			for _, c := range msg {
				s.start(c)
			}
			return
		}
		var wg sync.WaitGroup
		for _, c := range msg {
			if c != nil && s.running() {
				wg.Go(func() { s.handOn(s.call(c), true) })
			}
		}
		wg.Wait()
	case tea.QuitMsg, tea.RawMsg, commandPanicked:
		s.enqueue(msg)
	default:
		if cmds, ok := sequenceOf(msg); ok {
			for _, c := range cmds {
				if c != nil && s.running() {
					s.handOn(s.call(c), true)
				}
			}
			return
		}
		if t := reflect.TypeOf(msg); declaredInTea(t) {
			s.enqueue(unknownTeaMsg{name: t.String()})
			return
		}
		s.enqueue(msg)
	}
}

// running reports whether the session still starts commands.
func (s *Session) running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.ended && !s.stopping
}

// teaPkg is the bubbletea package's import path, as reflect gives it.
var teaPkg = reflect.TypeFor[tea.QuitMsg]().PkgPath()

// declaredInTea reports whether t (or what it points to) is a type of the bubbletea package.
func declaredInTea(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer && t.Name() == "" {
		t = t.Elem()
	}
	return t.PkgPath() == teaPkg
}

// sequenceOf returns the commands of what tea.Sequence returns, a type bubbletea does not
// export: a slice of tea.Cmd named sequenceMsg.
func sequenceOf(msg tea.Msg) ([]tea.Cmd, bool) {
	t := reflect.TypeOf(msg)
	cmds := reflect.TypeFor[[]tea.Cmd]()
	if t.PkgPath() != teaPkg || t.Name() != "sequenceMsg" || !t.ConvertibleTo(cmds) {
		return nil, false
	}
	return reflect.ValueOf(msg).Convert(cmds).Interface().([]tea.Cmd), true
}

// unknownTeaMsg is a bubbletea message a command returned that the session does not run.
type unknownTeaMsg struct{ name string }

func (msg unknownTeaMsg) apply(m *model) tea.Cmd {
	return m.reportError(fmt.Errorf("twin: %s is a terminal's message, which this window does not handle", msg.name))
}

// logNoticeMsg puts a line in the error log with no toast: something the session's host
// side noticed outside Update.
type logNoticeMsg struct{ text string }

func (msg logNoticeMsg) apply(m *model) tea.Cmd {
	m.logNotice(msg.text)
	return nil
}

// next waits for the next message, false once Close asks the loop to end.
func (s *Session) next() (tea.Msg, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.busy = false
	s.cond.Broadcast()
	for len(s.queue) == 0 && !s.stopping {
		s.cond.Wait()
	}
	if s.stopping {
		return nil, false
	}
	msg := s.queue[0]
	s.queue[0] = nil
	s.queue = s.queue[1:]
	s.busy = true
	return msg, true
}

// queued reports whether a message waits.
func (s *Session) queued() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue) > 0
}

// loop runs Update on every message until Twin quits, Close asks or a panic.
func (s *Session) loop(m model) {
	rendered := time.Now()
	for s.step(&m, &rendered) {
	}
	s.mu.Lock()
	s.ended, s.busy = true, false
	left := s.queue
	s.queue = nil
	s.cond.Broadcast()
	s.mu.Unlock()
	for _, msg := range left {
		dropResult(msg)
	}
	close(s.done)
	defer close(s.over)
	defer func() {
		if r := recover(); r != nil && s.loopErr == nil {
			s.loopErr = fmt.Errorf("twin: Wake panicked: %v\n%s", r, debug.Stack())
		}
	}()
	s.wake()
}

// step handles the next message and publishes the frame; false ends the loop. A panic in
// any of it (Update, the render, a callback) ends the loop with no final model.
func (s *Session) step(m *model, rendered *time.Time) (more bool) {
	defer func() {
		if r := recover(); r != nil {
			s.loopErr = fmt.Errorf("twin: the session panicked: %v\n%s", r, debug.Stack())
			s.final, more = nil, false
		}
	}()
	msg, ok := s.next()
	if !ok {
		return false
	}
	switch in := msg.(type) {
	case tea.QuitMsg:
		return false
	case commandPanicked:
		s.loopErr = in.err
		return false
	case stampedClick:
		m.onScreen.stamp = in.stamp
		msg = in.click
	case tea.RawMsg:
		if g := s.opts.Graphics; g != nil && !s.host.stuck.Load() {
			if w, ok := in.Msg.(kittyWrite); ok {
				g(bytes.Join(w.chunks, nil)) // What its String is, copied once: a picture is megabytes
			} else {
				g([]byte(fmt.Sprint(in.Msg)))
			}
		}
	}
	next, cmd := m.Update(msg)
	*m = next.(model)
	m.onScreen.stamp = clickStamp{}
	s.last, s.final = *m, *m
	if t := s.host.emulator; t != nil {
		t.setConfig(m.cfg.GUI) // Before cmd, which may run a program
	}
	s.start(cmd)
	if !s.queued() || time.Since(*rendered) >= frameEvery {
		s.publish(*m)
		m.onScreen.published(s.frame.Load().Seq)
		*rendered = time.Now()
	}
	return true
}

// publish renders m and makes it the frame, with the look of the window it was rendered
// for, and wakes the host if either changed.
func (s *Session) publish(m model) {
	text := m.render()
	last := s.frame.Load()
	look := last.Look
	if now := m.look(); !now.equal(*look) {
		look = &now
	}
	if text == last.Text && m.width == last.W && m.height == last.H && look == last.Look {
		return
	}
	s.frame.Store(&Frame{Seq: last.Seq + 1, Text: text, W: m.width, H: m.height, Look: look})
	s.wake()
}

// wake calls the host's Wake.
func (s *Session) wake() {
	if w := s.opts.Wake; w != nil && !s.host.stuck.Load() {
		w()
	}
}

// KeyNames are the names of keys as Twin's config writes them and Bubble Tea's
// tea.KeyPressMsg.String spells them, such as "enter", "pgdown", "f5" and "space", sorted.
func KeyNames() []string {
	var names []string
	for n := range keyNames {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// BoundKeys are the keys of every action in every key preset, and the keys that move
// around a pane, as tea.KeyPressMsg.String spells them ("alt+c", "f5", "j"), sorted and
// once each: what a host must be able to send.
func BoundKeys() []string {
	set := map[string]bool{}
	for _, k := range paneKeys {
		set[k] = true
	}
	for _, name := range presetNames {
		actions, err := config{Keymap: keymapConfig{Preset: name}}.actions()
		if err != nil {
			continue // Never: TestPresetsApply holds every preset to apply
		}
		for _, a := range actions {
			for _, k := range a.keys {
				if k, err := normalizeKey(k); err == nil {
					set[k] = true
				}
			}
		}
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
