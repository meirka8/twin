package twin

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// A Session has no terminal, so a program that needs one (the editor, the shell, a command,
// an [[open]] or [[menu]] entry, ssh asking for a password, udisksctl) runs in the user's
// terminal emulator, in a window of its own. This file is the session's side; the other is
// the trampoline, terminal_child.go: this very program, run by the emulator.
//
//   - terminalHost.run takes the place of exec.Cmd.Run: it returns when the program ended,
//     with how it ended, in the command's goroutine that called it. It listens on a socket,
//     starts "EMULATOR ARGS... SELF --in-terminal SOCKET TOKEN", waits for the trampoline to
//     connect, gives it the program to run and waits for the answer.
//   - Why not the program itself as the emulator's command: many emulators hand the command
//     to a server that runs already, which has another environment and none of Twin's
//     descriptors, and whose client exits at once. So nothing is told from how the emulator
//     ends, but for a failure (below), and everything the program gets goes by the socket.
//   - The protocol, one packet a message (SOCK_SEQPACKET), so no length is ever trusted:
//     1. trampoline: "twin-in-terminal VERSION TOKEN" (terminalHelloMax). 2. session:
//     'R' and the count of descriptors, with them (SCM_RIGHTS): the request (a sealed
//     memfd holding a terminalRequest as JSON, terminalRequestMax), the folder to start in,
//     then what the program gets as fd 3 and on; or 'Q': nothing to run, Twin has said why.
//     3. trampoline: 'S' once the program started. 4. trampoline: 'X', the wait status (4
//     bytes) and a byte of flags (terminalClosedFlag: the terminal was closed meanwhile);
//     or 'E', an errno (4 bytes) and a text (terminalReplyMax), when it did not start. The
//     program to run goes one way only; all the session takes from the other side is how it
//     went. For a terminal plugin the session may also say 'K' after the request: kill it now.
//   - A terminal plugin (hostedHooks.plugin; plugin_terminal.go) goes the same way, its
//     program, request and reply's pipe among the descriptors, but is not left to itself:
//     the trampoline ends it when the session goes away. The session reads the reply from
//     the pipe itself, so the trampoline never sees it.
//   - Who may connect: the socket is in a folder no other user may enter (socketDir: 0700,
//     checked at every level), and the peer must be of the same user (SO_PEERCRED). A check
//     of its pid would add nothing: the emulator's server starts it, so it is nobody's Twin
//     knows. The token is 128 random bits. It is an argument, and any user may read those in
//     /proc, but no other user gets as far as saying it; it keeps a process of the same user
//     that merely finds the socket, or a trampoline of an earlier request, from being taken
//     for this one's. A connection that is refused is logged and the wait goes on.
//   - What is left: any process of the user can read the token from the emulator's command
//     line, connect before the trampoline and be given the request (the arguments, the
//     environment, the folder's descriptor), and can then report a status for a program that
//     never ran, and for a plugin write a reply (which plugin_reply.go trusts with no more
//     than moving the panes). A sandbox that shares the runtime folder and sees the host's
//     processes can too, and through the descriptor reach a folder outside it. The barriers
//     are the 0700 folders and the same-user check on both ends: the user's own account, no less. Such a
//     process can also keep the trampoline out by connecting without end: the oldest silent
//     connection of terminalHandshakes gives way to a new one, so a few that say nothing
//     keep nobody out.
//   - The folder is the session's own, of a random name, and locked (flock) while it is
//     there, so that another Twin tells one left by a killed Twin (sweepSockets) from one in
//     use, in a container too, where process ids say nothing.
//   - One connection a request: once it is taken, the socket is closed and removed.
//   - The wait for the connection is terminalConnectWait. An emulator that exits with a
//     failure ends it terminalFailGrace later; one that exits with success says nothing. The
//     emulator is never killed: the process started may be serving other windows by then.
//   - The caller's checks were made before the emulator started, seconds ago: the folder is
//     held open since then (a program starts in the folder checked, whatever its path leads
//     to by now), and recheck looks again at the files, and at folders given by their path,
//     right before the request goes out. What is replaced between that and the exec is not
//     noticed, as in twin-fm.
//   - Close (halt, cleanUp) lets go: it closes the sockets and removes their folder. The
//     programs run on, in terminals that are not Twin's children in any way that ends them
//     (a session of their own, no signal at Twin's death), and their trampolines wait for
//     them as before: closing the window must never kill a shell someone types into.
//   - At most terminalsMax programs run at a time.

// The bounds of a request.
const (
	terminalsMax       = 16       // Programs in terminals at a time
	terminalHelloMax   = 128      // The trampoline's first message
	terminalReplyMax   = 1 << 10  // Any other of its messages
	terminalRequestMax = 12 << 20 // The request: more than exec takes, base64 counted
	terminalExtraMax   = 4        // Descriptors the program gets beside its terminal
	terminalRefusedMax = 3        // Refused connections logged for a request
	terminalHandshakes = 8        // Connections heard at a time, for a request
	// terminalPathMax is the longest folder a socket fits under, in sun_path's 108 bytes
	// with "/", the name (terminalSocketName) and its NUL.
	terminalPathMax = 108 - 1 - 16 - 1
)

// The waits; a host takes them when it is made, and the tests change it.
const (
	terminalConnectWait = 15 * time.Second // For the emulator to open and the trampoline to connect
	terminalFailGrace   = time.Second      // From an emulator's failure to giving up
	terminalHelloWait   = 5 * time.Second  // For a connection to say who it is
	terminalSendWait    = 10 * time.Second // For the request to be taken
	terminalStopWait    = time.Second      // For what is under way to let go, on Close
	terminalKillWait    = 10 * time.Second // For the trampoline to say a plugin was killed
)

// terminalVersion is the protocol's: the trampoline is Twin's executable as it is on disk
// by then, which an upgrade may have replaced since the session started.
const terminalVersion = 2

// inTerminalFlag is the first argument of a trampoline; the socket and the token follow.
const inTerminalFlag = "--in-terminal"

// The kinds of a packet (see the top of the file).
const (
	packetRequest = 'R'
	packetNothing = 'Q'
	packetStarted = 'S'
	packetExited  = 'X'
	packetFailed  = 'E'
	packetKill    = 'K'
)

// The flags of packetExited.
const (
	terminalClosedFlag  = 1 // The terminal was closed while the program ran
	terminalStoppedFlag = 2 // A plugin, killed: it was stopped too often (pluginStopsMax)
)

var (
	errTooManyTerminals = fmt.Errorf("%d programs run in terminals already; end one first", terminalsMax)
	errTerminalSilent   = errors.New("the terminal did not open in time; if yours is not the one tried, name it in the config as [gui] terminal")
	errTerminalGone     = errors.New("the terminal was closed; how the program ended is not known")
	errTerminalEarly    = errors.New("the terminal was closed before the program started")
	errTerminalOther    = errors.New("this Twin was replaced by another version since it started; close it and start it again")
	errTerminalReply    = errors.New("the terminal's side sent something that makes no sense; how the program ended is not known")
)

// hostedExitError is how a program in a terminal emulator ended, when not with success (or,
// for a plugin, with success but closed): exec.ExitError's part, which only the parent of
// the program can have.
type hostedExitError struct {
	status  syscall.WaitStatus
	closed  bool // Its terminal was closed while it ran
	stopped bool // A plugin, killed for it was stopped too often
}

func (e *hostedExitError) Error() string {
	s := fmt.Sprintf("exit status %d", e.status.ExitStatus())
	if e.status.Signaled() {
		s = "signal: " + e.status.Signal().String()
		if e.status.CoreDump() {
			s += " (core dumped)"
		}
	}
	if e.closed {
		s += " (its terminal was closed)"
	}
	return s
}

// hostedStartError is why a program did not start in its terminal, in the trampoline's
// words, which are exec.Cmd's; errno, if not 0, is what it wraps (E2BIG has a caller's words).
type hostedStartError struct {
	text  string
	errno syscall.Errno
}

func (e *hostedStartError) Error() string { return e.text }

func (e *hostedStartError) Unwrap() error {
	if e.errno == 0 {
		return nil
	}
	return e.errno
}

// terminalRequest is the program a trampoline runs. Its strings are bytes: a file's name
// need not be UTF-8.
type terminalRequest struct {
	Path []byte // The program, as exec.Cmd found it
	Argv [][]byte
	Env  [][]byte
	// Plugin: it is a terminal plugin, which ends with the session (terminal_child.go).
	Plugin bool
}

// terminalHost runs a Session's programs in terminal emulators.
type terminalHost struct {
	log    func(text string) // Puts a line in Twin's error log
	ctx    context.Context   // Ends when the session closes
	cancel context.CancelFunc
	runs   sync.WaitGroup // The run calls under way

	mu      sync.Mutex
	running int
	dir     string   // The sockets' folder, while there is one
	held    *os.File // It, open and locked (flock): no sweep of another Twin's takes it
	swept   bool     // The folders of dead processes were looked for

	cfg atomic.Pointer[guiConfig] // Apart from mu, held through file operations: the loop sets it

	// For the tests.
	getenv                          func(string) string
	look                            func(string) (string, error)
	self                            func() (string, error)
	peerUID                         func(*net.UnixConn) (uint32, error)
	connectWait, failGrace, helloIn time.Duration
	killWait                        time.Duration
}

// terminalLook finds a terminal emulator; TestMain replaces it, so that no test starts one.
var terminalLook = absoluteLookPath

func newTerminalHost(log func(string)) *terminalHost {
	ctx, cancel := context.WithCancel(context.Background())
	t := &terminalHost{log: log, ctx: ctx, cancel: cancel, getenv: os.Getenv, look: terminalLook, self: os.Executable, peerUID: peerUID,
		connectWait: terminalConnectWait, failGrace: terminalFailGrace, helloIn: terminalHelloWait, killWait: terminalKillWait}
	t.setConfig(guiConfig{})
	return t
}

// setConfig gives the host the [gui] section as last read.
func (t *terminalHost) setConfig(c guiConfig) {
	// Called after every message. Only the terminal is read here, and kept.
	if was := t.cfg.Load(); was == nil || was.Terminal != c.Terminal {
		t.cfg.Store(&guiConfig{Terminal: c.Terminal})
	}
}

// begin counts a run in, or says why there is to be none.
func (t *terminalHost) begin() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	switch {
	case t.ctx.Err() != nil:
		return ErrSessionEnded
	case t.running >= terminalsMax:
		return errTooManyTerminals
	}
	t.running++
	t.runs.Add(1)
	return nil
}

// end counts a run out; the last one removes the sockets' folder, empty by then.
func (t *terminalHost) end() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.running--
	if t.running == 0 {
		t.removeDir() // Another is made for the next one
	}
	t.runs.Done()
}

// run runs c in a terminal emulator and returns how it ended, as c.Run would: see the top
// of the file. c's standard input and output are ignored. What kept it from being handed to
// a terminal is a *notStartedError.
func (t *terminalHost) run(c *exec.Cmd, hooks hostedHooks) error {
	if err := t.begin(); err != nil {
		return &notStartedError{err}
	}
	defer t.end()
	conn, err := t.handOver(c, hooks)
	if err != nil {
		return &notStartedError{t.orEnded(err)}
	}
	defer conn.Close()
	// Close ends the wait.
	defer context.AfterFunc(t.ctx, func() { conn.Close() })()
	if hooks.sent != nil {
		hooks.sent()
	}
	if hooks.kill != nil {
		over := make(chan struct{})
		defer close(over)
		go func() {
			select {
			case <-hooks.kill:
				// A trampoline that does not answer is not waited for either.
				_ = conn.SetDeadline(time.Now().Add(t.killWait))
				_, _ = conn.Write([]byte{packetKill})
			case <-over:
			}
		}()
	}
	err = readTerminalResult(conn)
	var exit *hostedExitError
	if !hooks.plugin && errors.As(err, &exit) && exit.status.Exited() && exit.status.ExitStatus() == 0 {
		err = nil // A program that ended well did, whatever became of its terminal
	}
	return t.orEnded(err)
}

// handOver opens a terminal and gives its trampoline c to run; the connection is where it
// says how that went. Its own copies of what the trampoline got are closed: they would hold
// the folder's drive until the program ends.
func (t *terminalHost) handOver(c *exec.Cmd, hooks hostedHooks) (*net.UnixConn, error) {
	if len(c.ExtraFiles) > terminalExtraMax {
		return nil, fmt.Errorf("more than %d descriptors for the program", terminalExtraMax)
	}
	folder, err := openStartFolder(c.Dir)
	if err != nil {
		return nil, err
	}
	defer folder.Close()
	body, err := encodeTerminalRequest(c, hooks.plugin)
	if err != nil {
		return nil, err
	}
	defer body.Close()

	emulator, err := terminalCommand(*t.cfg.Load(), t.getenv, t.look)
	if err != nil {
		return nil, err
	}
	self, err := t.self()
	if err != nil {
		return nil, fmt.Errorf("finding Twin's own program: %w", err)
	}
	if _, err := os.Stat(self); err != nil {
		return nil, fmt.Errorf("the program Twin runs from is gone (%w); start Twin again", err)
	}
	conn, err := t.open(emulator, self)
	if err != nil {
		return nil, err
	}
	defer context.AfterFunc(t.ctx, func() { conn.Close() })() // Close ends the wait below
	if hooks.recheck != nil {
		if err := hooks.recheck(); err != nil {
			_, _ = conn.Write([]byte{packetNothing}) // It has nothing to run, and ends
			conn.Close()
			return nil, err
		}
	}
	if err := sendTerminalRequest(conn, append([]*os.File{body, folder}, c.ExtraFiles...)); err != nil {
		conn.Close()
		return nil, fmt.Errorf("%w (%w)", errTerminalEarly, err)
	}
	return conn, nil
}

// orEnded is err, or ErrSessionEnded when the session closed: then err is only what that
// did to the connection.
func (t *terminalHost) orEnded(err error) error {
	if err != nil && t.ctx.Err() != nil {
		return ErrSessionEnded
	}
	return err
}

// openStartFolder opens the folder a program is to start in, at once: it is that one
// whatever its path leads to once the terminal is open. "" is Twin's own folder.
func openStartFolder(dir string) (*os.File, error) {
	if dir == "" {
		dir = "."
	}
	// O_PATH: entering a folder takes no right to list it. Through /proc/self/fd, as runWith
	// names a folder it holds open, it is that very folder.
	return os.OpenFile(dir, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
}

// encodeTerminalRequest is a file holding the request to run c, a terminal plugin or not.
func encodeTerminalRequest(c *exec.Cmd, plugin bool) (*os.File, error) {
	env := c.Env
	if env == nil {
		env = os.Environ()
	}
	size := len(c.Path)
	list := func(from []string) [][]byte {
		out := make([][]byte, len(from))
		for i, s := range from {
			out[i] = []byte(s)
			size += len(s)
		}
		return out
	}
	req := terminalRequest{Path: []byte(c.Path), Argv: list(c.Args), Env: list(env), Plugin: plugin}
	if size > terminalRequestMax/2 { // Exec would not take it either: said as exec does
		return nil, &fs.PathError{Op: "exec", Path: c.Path, Err: syscall.E2BIG}
	}
	data, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	if len(data) > terminalRequestMax {
		return nil, &fs.PathError{Op: "exec", Path: c.Path, Err: syscall.E2BIG}
	}
	f, err := requestFile(data)
	if err != nil {
		return nil, fmt.Errorf("writing the request: %w", err)
	}
	return f, nil
}

// open starts emulator with the trampoline as its command and returns the trampoline's
// connection. The socket is gone when it returns.
func (t *terminalHost) open(emulator []string, self string) (*net.UnixConn, error) {
	l, err := t.listen()
	if err != nil {
		return nil, fmt.Errorf("a socket for the terminal: %w", err)
	}
	defer l.Close() // Which removes it too
	token := rand.Text()
	ctx, cancel := context.WithTimeout(t.ctx, t.connectWait)
	defer cancel()
	found := make(chan greeted)
	go t.accept(ctx, l, token, found)

	argv := append(append([]string{}, emulator...), self, inTerminalFlag, l.Addr().String(), token)
	if t.ctx.Err() != nil { // Close has begun: no window opens after it
		return nil, ErrSessionEnded
	}
	failed, err := startTerminal(argv)
	if err != nil {
		return nil, fmt.Errorf("starting the terminal: %w", err)
	}
	var why error // The emulator's failure
	var giveUp <-chan time.Time
	for {
		select {
		case g := <-found:
			return g.conn, g.err
		case why = <-failed:
			failed = nil
			timer := time.NewTimer(t.failGrace) // It may have connected just now
			defer timer.Stop()
			giveUp = timer.C
		case <-giveUp:
			return nil, fmt.Errorf("the terminal %s did not open: %w", emulator[0], why)
		case <-ctx.Done():
			if t.ctx.Err() != nil {
				return nil, ErrSessionEnded
			}
			return nil, fmt.Errorf("%s: %w", emulator[0], errTerminalSilent)
		}
	}
}

// startTerminal starts the emulator argv, apart from Twin: a session of its own, nothing of
// Twin's as its input or output (a pipe to Twin would break under it when Twin ends). failed
// gets its failure, if it exits with one. The goroutine that waits for it stays as long as
// it runs, which may be as long as its window is open: it only reaps it.
func startTerminal(argv []string) (failed <-chan error, err error) {
	c := exec.Command(argv[0], argv[1:]...)
	c.Dir = "/" // Holds no drive busy
	// What it says about a terminal is what the emulator sets: see terminalVar.
	c.Env = absoluteEnv(emulatorEnviron(os.Environ()))
	c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := c.Start(); err != nil {
		return nil, err
	}
	ch := make(chan error, 1)
	go func() {
		if err := c.Wait(); err != nil {
			ch <- err
		}
	}()
	return ch, nil
}

// listen makes the socket of a request, in the session's folder.
func (t *terminalHost) listen() (*net.UnixListener, error) {
	t.mu.Lock() // The folder is not removed (end) between its making and the socket's
	defer t.mu.Unlock()
	if t.dir == "" || !sameFolder(t.held, t.dir) { // None yet, or something cleaned it away
		t.removeDir()
		dir, held, err := lockedSocketDir(t.getenv)
		if err != nil {
			return nil, err
		}
		t.dir, t.held = dir, held
		if !t.swept {
			t.swept = true
			sweepSockets(filepath.Dir(dir))
		}
	}
	path := filepath.Join(t.dir, terminalSocketName())
	return net.ListenUnix("unixpacket", &net.UnixAddr{Name: path, Net: "unixpacket"})
}

// terminalSocketName is a new socket's name, 16 characters.
func terminalSocketName() string { return rand.Text()[:16] }

// lockedSocketDir makes a folder for this session's sockets, of a name of its own, and
// takes its lock (flock), which held keeps until it is closed or the process ends.
func lockedSocketDir(getenv func(string) string) (dir string, held *os.File, err error) {
	for range 10 {
		dir, err = socketDir(getenv, "gui", terminalSocketName(), terminalPathMax)
		if err != nil {
			return "", nil, err
		}
		held, err = os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			continue // A sweep took it as it was made
		}
		err = ignoringEINTR(func() error { return unix.Flock(int(held.Fd()), unix.LOCK_EX|unix.LOCK_NB) })
		if !errors.Is(err, unix.EWOULDBLOCK) && sameFolder(held, dir) {
			return dir, held, nil // Or a filesystem with no flock, where no sweep takes any either
		}
		held.Close()
	}
	return "", nil, fmt.Errorf("no folder could be kept: %w", err)
}

// sameFolder reports whether held is still what is at dir.
func sameFolder(held *os.File, dir string) bool {
	a, err := held.Stat()
	if err != nil {
		return false
	}
	b, err := os.Lstat(dir)
	return err == nil && os.SameFile(a, b)
}

// sweepSockets removes, in parent, the folders of sockets of Twins that are gone (killed,
// they removed nothing). A Twin that runs holds the lock of its folder, whatever its
// process id looks like from here (it may be in a container that shares the runtime
// folder). Only sockets are removed, and a folder only once it is empty.
func sweepSockets(parent string) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return // Tidying only: the sockets of the dead harm nothing
	}
	for _, e := range entries {
		dir := filepath.Join(parent, e.Name())
		if checkOwnDir(dir, os.Getuid()) != nil {
			continue
		}
		f, err := os.OpenFile(dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		if err != nil {
			continue
		}
		if ignoringEINTR(func() error { return unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB) }) == nil {
			removeSockets(dir)
			_ = os.Remove(dir) // Before the lock is let go of
		}
		f.Close()
	}
}

// removeSockets removes the sockets in dir, nothing else.
func removeSockets(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Type() == fs.ModeSocket {
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// greeted is the trampoline's connection, or why the one that has the token cannot be used.
type greeted struct {
	conn *net.UnixConn
	err  error
}

// accept hears each connection to l until ctx ends or l is closed, and gives found the
// first that is the trampoline's. The others are closed, and logged.
func (t *terminalHost) accept(ctx context.Context, l *net.UnixListener, token string, found chan<- greeted) {
	var mu sync.Mutex
	var silent []*net.UnixConn // Not greeted yet, the oldest first
	refused := 0
	refuse := func(why error) {
		mu.Lock()
		defer mu.Unlock()
		if refused++; refused <= terminalRefusedMax && ctx.Err() == nil {
			t.log(fmt.Sprintf("Refused a connection to the socket of a terminal: %v", why))
		}
	}
	for {
		conn, err := l.AcceptUnix()
		if err != nil {
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			select { // Out of descriptors, say: not in a tight loop
			case <-time.After(100 * time.Millisecond):
				continue
			case <-ctx.Done():
				return
			}
		}
		_ = conn.SetDeadline(time.Now().Add(t.helloIn))
		mu.Lock()
		if len(silent) >= terminalHandshakes { // The trampoline speaks at once: the oldest is not it
			_ = silent[0].SetDeadline(time.Unix(1, 0))
			silent = silent[1:]
		}
		silent = append(silent, conn)
		mu.Unlock()
		go func() {
			stop := context.AfterFunc(ctx, func() { _ = conn.SetDeadline(time.Unix(1, 0)) })
			g := greeted{conn: conn}
			why := t.greet(conn, token)
			mu.Lock()
			silent = slices.DeleteFunc(slices.Clone(silent), func(c *net.UnixConn) bool { return c == conn })
			mu.Unlock()
			if errors.Is(why, errTerminalOther) { // The one waited for, but of no use
				_, _ = conn.Write([]byte{packetNothing})
				conn.Close()
				g, why = greeted{err: why}, nil
			}
			if why != nil {
				stop()
				conn.Close()
				refuse(why)
				return
			}
			if stop() {
				_ = conn.SetDeadline(time.Time{})
				select {
				case found <- g:
					return
				case <-ctx.Done():
				}
			}
			conn.Close()
		}()
	}
}

// greet checks that conn is the trampoline of the request with token.
func (t *terminalHost) greet(conn *net.UnixConn, token string) error {
	uid, err := t.peerUID(conn)
	if err != nil {
		return fmt.Errorf("whose it is cannot be told: %w", err)
	}
	if uid != uint32(os.Getuid()) {
		return fmt.Errorf("it is of another user (%d)", uid)
	}
	buf := make([]byte, terminalHelloMax)
	n, err := conn.Read(buf)
	if err != nil {
		return fmt.Errorf("it did not say what it is: %w", err)
	}
	version := 0
	var said string
	if _, err := fmt.Sscanf(string(buf[:n]), terminalHello, &version, &said); err != nil || subtle.ConstantTimeCompare([]byte(said), []byte(token)) != 1 {
		return errors.New("it does not have this request's token")
	}
	if version != terminalVersion {
		return errTerminalOther
	}
	return nil
}

// terminalHello is the trampoline's first message: the protocol's version and the token.
const terminalHello = "twin-in-terminal %d %s"

// peerUID is the user of the process at the other end of conn, as the kernel recorded it
// when it connected (or listened).
func peerUID(conn *net.UnixConn) (uint32, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var cred *unix.Ucred
	var credErr error
	if err := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptUcred(int(fd), unix.SOL_SOCKET, unix.SO_PEERCRED)
	}); err != nil {
		return 0, err
	}
	if credErr != nil {
		return 0, credErr
	}
	return cred.Uid, nil
}

// sendTerminalRequest gives the trampoline files: the request, the folder and the extras.
func sendTerminalRequest(conn *net.UnixConn, files []*os.File) error {
	fds := make([]int, len(files))
	for i, f := range files {
		fds[i] = int(f.Fd())
	}
	_ = conn.SetWriteDeadline(time.Now().Add(terminalSendWait))
	_, _, err := conn.WriteMsgUnix([]byte{packetRequest, byte(len(files))}, unix.UnixRights(fds...), nil)
	runtime.KeepAlive(files)
	return err
}

// readTerminalResult waits for the trampoline to say how the program ended. There
// is no time limit: it ends when the user ends it, or with the connection.
func readTerminalResult(conn *net.UnixConn) error {
	started := false
	buf := make([]byte, terminalReplyMax+1)
	for {
		n, err := conn.Read(buf)
		switch {
		case err != nil && !started:
			return errTerminalEarly
		case err != nil:
			return errTerminalGone
		case n == 1 && buf[0] == packetStarted && !started:
			started = true
		case n == 6 && buf[0] == packetExited && started:
			status := syscall.WaitStatus(binary.LittleEndian.Uint32(buf[1:]))
			if status.Exited() && status.ExitStatus() == 0 && buf[5] == 0 {
				return nil
			}
			if !status.Exited() && !status.Signaled() {
				return errTerminalReply
			}
			return &hostedExitError{status: status, closed: buf[5]&terminalClosedFlag != 0, stopped: buf[5]&terminalStoppedFlag != 0}
		case n >= 5 && n <= terminalReplyMax && buf[0] == packetFailed && !started:
			return &hostedStartError{text: string(buf[5:n]), errno: syscall.Errno(binary.LittleEndian.Uint32(buf[1:]))}
		default:
			return errTerminalReply
		}
	}
}

// halt ends the waits of every run and lets none begin.
func (t *terminalHost) halt() {
	t.mu.Lock() // A run is counted in (begin) before it, or refused
	defer t.mu.Unlock()
	t.cancel()
}

// cleanUp follows halt, on Close: it waits a moment for the runs to let go, and removes the
// sockets' folder.
func (t *terminalHost) cleanUp() {
	gone := make(chan struct{})
	go func() {
		t.runs.Wait() // After halt none begins
		close(gone)
	}()
	timer := time.NewTimer(terminalStopWait)
	defer timer.Stop()
	select {
	case <-gone:
	case <-timer.C: // One is in a recheck on a drive that does not answer, say
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.dir != "" {
		removeSockets(t.dir)
		t.removeDir()
	}
}

// removeDir removes the sockets' folder, if it is empty, and lets go of it. Under mu.
func (t *terminalHost) removeDir() {
	if t.held != nil {
		_ = os.Remove(t.dir)
		t.held.Close()
	}
	t.dir, t.held = "", nil
}
