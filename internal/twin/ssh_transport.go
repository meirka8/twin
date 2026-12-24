package twin

// The transport of SFTP panes (sftp_source.go): the system's ssh program, never a Go SSH
// client. Twin never sees a password, a passphrase or a host key: OpenSSH reads its config,
// its agent, its known_hosts and asks the user itself.
//
// The rules:
//   - ssh runs from an argv, never through a shell: [ssh] program (default "ssh"), then
//     sshArgv's fixed options, "-l USER" and "-p PORT" when given, "-s", "--", the host and
//     "sftp". The host is checked as usableSSHHost checks a config's names (no option, no
//     URI, no shell metacharacter, no space or control character), the user likewise
//     (checkSSHUser), the port is 1 to 65535. A listing of the ssh config gives names that
//     pass; one typed by the user is checked the same way (sshTarget.check).
//   - BatchMode=yes: ssh never prompts. When it cannot go on without asking (a password, a
//     passphrase, an unknown or changed host key) it fails, and the error is
//     errSSHNeedsTerminal (sshFailure reads ssh's standard error for it). Then
//     connectInTerminal runs "ssh -f -N" in Twin's terminal (Twin suspended, as for the
//     editor), where OpenSSH asks on the real tty and, once logged in, leaves a control
//     master in the background; the BatchMode connection is tried again over it.
//   - Multiplexing: ControlMaster=auto with ControlPath=DIR/%C and ControlPersist=60, so
//     every connection to a host shares one login. DIR is this Twin's own
//     ($XDG_RUNTIME_DIR/twin/ssh/PID, else $TMPDIR/twin-UID/ssh/PID, else /tmp/...): one
//     Twin quitting never ends another one's connections. Every level is made 0700 and
//     checked (a directory, not a symlink, the user's, no group or other bits), else it is
//     refused (sshControlDir). The path holds only [A-Za-z0-9/._-], so ssh reads it as one
//     word with no "%" token, and is short enough for a socket's name. On quit (closeAll,
//     from runTwin) every connection is closed, "ssh -O exit" ends each master, and DIR
//     is removed.
//   - ssh runs in its own session (no controlling terminal: even a ProxyCommand cannot
//     prompt), with stdin and stdout pipes for SFTP and its standard error kept to
//     sshStderrMax for the messages. ServerAliveInterval=15 and ServerAliveCountMax=2 end a
//     dead link within about 45 s; ConnectTimeout bounds the TCP connect.
//   - Two links: a connection runs two ssh sessions over the one login (multiplexed), one for
//     everything (linkMain) and one for listings alone, one at a time (linkList, listMu), so
//     that what the listing link brings is the listing's: its byte bound is never reached by
//     a download running beside it.
//   - Timeouts: a link must be up within sshDialTimeout. Every SFTP call (a listing, a stat,
//     an open, each read of an open file, a close) waits for its answer only while the link
//     is not silent: sftpTimeout with no byte from the server (the watchdog of on is put off
//     while bytes come), and at most a limit in all, so that a server trickling a byte now and
//     then cannot hold one either: sftpCallLimit (4 × sftpTimeout) for a stat, an open or a
//     close, sftpReadLimit for a read (sftpTimeout plus its bytes at sftpMinRate), the listing
//     deadline for a listing. A call under a context (OpenContext's reads: a job's or a
//     preview's) also ends sftpCancelGrace after it is cancelled. Source has no context, and
//     a server that stops answering would hold a command forever. Past it the link is ended (the ssh process killed, its pipes
//     closed), which fails every call waiting on it, and marked down: the call says the
//     server did not answer. A whole listing, its links included, has sftpListDeadline. A
//     link that is down is dialled again by the next listing (Ctrl+R, or moving in the pane);
//     other calls fail until then. A dial that needs a login again (the control master
//     ended) is errSSHNeedsTerminal, which the pane offers to do in the terminal
//     (offerSFTPLogin), as at the first connect.
//   - Lifetime: a connection belongs to the model's sshRegistry (shared between the model's
//     copies). It is kept while a pane or tab shows its source or asks for a listing of it,
//     a copy out of it is being planned (m.planning) or asks about conflicts, or a job reads
//     from it, and closed by syncConns, after every message, once none does.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
	"github.com/pkg/sftp"
)

// Bounds of the transport; variables, for tests.
var (
	// sshDialTimeout is how long a connection may take to come up: the TCP connect, the
	// login over BatchMode, the start of the SFTP server.
	sshDialTimeout = 45 * time.Second
	// sftpTimeout is how long any one SFTP call may wait for its answer.
	sftpTimeout = 30 * time.Second
	// sshExitTimeout bounds each "ssh -O exit" on quit.
	sshExitTimeout = 3 * time.Second
)

// sshStderrMax is how much of ssh's standard error is kept for the messages.
const sshStderrMax = 16 << 10

// sshControlPersist is how long a control master stays after its last connection, in
// seconds, for ssh's ControlPersist.
const sshControlPersist = "60"

var (
	// errSSHNeedsTerminal: ssh needs to ask the user something (a password, a passphrase, a
	// host key to accept) and BatchMode forbids it; connectInTerminal lets it ask.
	errSSHNeedsTerminal = errors.New("ssh needs to ask in the terminal (a password, a passphrase or a host key)")
	// errSFTPTimeout: the server did not answer within sftpTimeout; the connection was ended.
	errSFTPTimeout = errors.New("the server did not answer in time; the connection was closed, Ctrl+R connects again")
	// errSFTPClosed: the connection was closed, as no pane holds it any more, or Twin quits.
	errSFTPClosed = errors.New("the connection is closed; connect again")
)

// sshConfig is the [ssh] section.
type sshConfig struct {
	// Program is the ssh client run for SFTP: a name found in PATH or an absolute path,
	// without arguments (they go in ~/.ssh/config). Empty means "ssh".
	Program string `toml:"program"`
}

// program is the ssh program to run.
func (c sshConfig) program() string {
	if c.Program == "" {
		return "ssh"
	}
	return c.Program
}

// check reports an [ssh] program that is not one program.
func (c sshConfig) check() error {
	p := c.Program
	switch {
	case p == "":
		return nil
	case strings.TrimSpace(p) == "":
		return fmt.Errorf("ssh.program: it is blank; leave it out for \"ssh\"")
	case strings.ContainsRune(p, 0):
		return fmt.Errorf("ssh.program: %q holds a NUL byte", p)
	case filepath.IsAbs(p):
		return nil
	case strings.ContainsRune(p, '/'):
		return fmt.Errorf("ssh.program: %q is a relative path; write an absolute path or a name found in PATH", p)
	case strings.ContainsFunc(p, unicode.IsSpace):
		return fmt.Errorf("ssh.program: %q is a program with arguments; write the program alone, and options in ~/.ssh/config", p)
	}
	return nil
}

// sshTarget is where an SFTP pane connects: a host as ssh takes it (a name of the ssh
// config, a host name or an address), with the user and port when given (0 and "" leave
// them to ssh and its config). Comparable: connections are shared by target.
type sshTarget struct {
	host string
	user string
	port int
}

// sshUserMax is the longest user name taken.
const sshUserMax = 256

// check refuses a target that cannot be given to ssh as it is: see the top of the file.
func (t sshTarget) check() error {
	if !usableSSHHost(t.host) {
		return fmt.Errorf("SFTP: %q is not a host ssh can be given (no spaces, quotes, shell characters, \"@\", or a leading \"-\")", t.host)
	}
	if t.user != "" && !checkSSHUser(t.user) {
		return fmt.Errorf("SFTP: %q is not a user name ssh can be given", t.user)
	}
	if t.port < 0 || t.port > 65535 {
		return fmt.Errorf("SFTP: port %d is out of range (1 to 65535)", t.port)
	}
	return nil
}

// checkSSHUser says whether name can be given to ssh as its -l argument: the rules of
// usableSSHHost, which ssh's valid_ruser shares.
func checkSSHUser(name string) bool {
	if len(name) > sshUserMax {
		return false
	}
	return usableSSHHost(name)
}

// label names the target for the user: "user@host:port", the parts given. An address with
// a ":" is put in brackets before a port.
func (t sshTarget) label() string {
	host := t.host
	var b strings.Builder
	if t.user != "" {
		b.WriteString(t.user + "@")
	}
	if t.port != 0 {
		if strings.Contains(host, ":") {
			host = "[" + host + "]"
		}
		host += ":" + strconv.Itoa(t.port)
	}
	b.WriteString(host)
	return b.String()
}

// identity is "-l USER" and "-p PORT", as given.
func (t sshTarget) identity() []string {
	var args []string
	if t.user != "" {
		args = append(args, "-l", t.user)
	}
	if t.port != 0 {
		args = append(args, "-p", strconv.Itoa(t.port))
	}
	return args
}

// parseSSHTarget reads what the user typed to connect: [user@]host[:port][/path], with an
// address in brackets ("[::1]:22/srv"), or as scp writes it, host:path ("box:/srv",
// "box:docs", relative to the home). It returns the target, checked, and the folder: ""
// for the remote home, else as typed (relative to the home if it does not start with "/").
func parseSSHTarget(s string) (sshTarget, string, error) {
	var t sshTarget
	s = strings.TrimSpace(s)
	slash := strings.IndexByte(s, '/')
	if at := strings.IndexByte(s, '@'); at >= 0 && (slash < 0 || at < slash) {
		t.user, s = s[:at], s[at+1:]
		if t.user == "" {
			return t, "", errors.New("SFTP: the user before \"@\" is empty")
		}
	}
	var rest string
	if strings.HasPrefix(s, "[") {
		end := strings.IndexByte(s, ']')
		if end < 0 {
			return t, "", fmt.Errorf("SFTP: %q has no \"]\" after the address", s)
		}
		t.host, rest = s[1:end], s[end+1:]
	} else {
		end := strings.IndexAny(s, ":/")
		if end < 0 {
			end = len(s)
		}
		t.host, rest = s[:end], s[end:]
	}
	dir := ""
	switch {
	case rest == "":
	case strings.HasPrefix(rest, "/"):
		dir = rest
	case strings.HasPrefix(rest, ":"):
		rest = rest[1:]
		digits := len(rest) - len(strings.TrimLeft(rest, "0123456789"))
		if digits > 0 && (digits == len(rest) || rest[digits] == '/') {
			port, err := strconv.Atoi(rest[:digits])
			if err != nil || port < 1 || port > 65535 {
				return t, "", fmt.Errorf("SFTP: port %q is out of range (1 to 65535)", rest[:digits])
			}
			t.port, dir = port, rest[digits:]
		} else {
			dir = rest // host:path, as scp writes it
		}
	default:
		return t, "", fmt.Errorf("SFTP: %q after the address is not a port or a path", rest)
	}
	if t.host == "" {
		return t, "", errors.New("SFTP: no host given; write [user@]host[:port][/path]")
	}
	if strings.ContainsRune(dir, 0) {
		return t, "", errors.New("SFTP: the path holds a NUL byte")
	}
	return t, dir, t.check()
}

// sshCommonOptions are the options of every ssh run for a connection: multiplexed through
// controlDir, and a dead link noticed.
func sshCommonOptions(controlDir string) []string {
	return []string{
		"-o", "ControlMaster=auto",
		"-o", "ControlPath=" + controlDir + "/%C",
		"-o", "ControlPersist=" + sshControlPersist,
		"-o", "ServerAliveInterval=15",
		"-o", "ServerAliveCountMax=2",
		"-o", "ConnectTimeout=15",
	}
}

// sshArgv is the argv of the SFTP connection to t: BatchMode, so ssh never prompts.
func sshArgv(program, controlDir string, t sshTarget) []string {
	argv := append([]string{program, "-o", "BatchMode=yes"}, sshCommonOptions(controlDir)...)
	argv = append(argv, t.identity()...)
	return append(argv, "-s", "--", t.host, "sftp")
}

// sshLoginArgv is the argv connectInTerminal runs: ssh asks what it needs on the terminal,
// then goes to the background as the control master (-f) with no command (-N).
func sshLoginArgv(program, controlDir string, t sshTarget) []string {
	argv := append([]string{program}, sshCommonOptions(controlDir)...)
	argv = append(argv, t.identity()...)
	return append(argv, "-f", "-N", "--", t.host)
}

// sshExitArgv asks the control master of t to end.
func sshExitArgv(program, controlDir string, t sshTarget) []string {
	argv := []string{program, "-o", "BatchMode=yes", "-o", "ControlPath=" + controlDir + "/%C", "-O", "exit"}
	argv = append(argv, t.identity()...)
	return append(argv, "--", t.host)
}

// sshSocketRoom is what ssh adds to the control directory for a socket: "/", %C (40
// hexadecimal digits) and the temporary suffix it binds under (".XXXXXXXXXXXXXXXX"),
// within sun_path's 108 bytes with its NUL.
const sshSocketRoom = 1 + 40 + 17 + 1

// sshPathMax is the longest control directory a socket fits under.
const sshPathMax = 108 - sshSocketRoom

// sshControlDir makes this process's control directory (socketDir). See the top of the file.
func sshControlDir(getenv func(string) string, pid int) (string, error) {
	dir, err := socketDir(getenv, "ssh", strconv.Itoa(pid), sshPathMax)
	if err != nil {
		return "", fmt.Errorf("SFTP: no folder for ssh's control sockets: %w", err)
	}
	return dir, nil
}

// socketDir makes the folder name for sockets of a kind ("ssh", or "gui" of
// terminal_host.go), at most pathMax bytes long, below the first of the bases that works:
// $XDG_RUNTIME_DIR (which must be the user's, 0700) as twin/KIND/NAME, else the temporary
// directory, then /tmp, as twin-UID/KIND/NAME. Every level is 0700, the user's and no
// symlink (ownDir).
func socketDir(getenv func(string) string, kind, name string, pathMax int) (string, error) {
	uid := os.Getuid()
	var errs []error
	try := func(base string, parts ...string) (string, bool) {
		dir := base
		for _, p := range parts {
			dir = filepath.Join(dir, p)
			if err := ownDir(dir, uid); err != nil {
				errs = append(errs, err)
				return "", false
			}
		}
		return dir, true
	}
	// usable: base is a plain absolute path, short enough with rest for the sockets.
	usable := func(base string, rest ...string) bool {
		return filepath.IsAbs(base) && safeControlPath(base) && len(filepath.Join(append([]string{base}, rest...)...)) <= pathMax
	}
	if rt := getenv("XDG_RUNTIME_DIR"); usable(rt, "twin", kind, name) {
		if err := checkOwnDir(rt, uid); err != nil {
			errs = append(errs, err)
		} else if dir, ok := try(rt, "twin", kind, name); ok {
			return dir, nil
		}
	}
	for _, base := range []string{os.TempDir(), "/tmp"} {
		if !usable(base, "twin-"+strconv.Itoa(uid), kind, name) {
			continue
		}
		if dir, ok := try(base, "twin-"+strconv.Itoa(uid), kind, name); ok {
			return dir, nil
		}
	}
	if len(errs) == 0 {
		errs = append(errs, errors.New("no runtime or temporary directory has a short, plain path"))
	}
	return "", errors.Join(errs...)
}

// safeControlPath says whether ssh reads dir, in ControlPath=DIR/%C, as it is: one word
// with no "%" token.
func safeControlPath(dir string) bool {
	plain := func(r rune) bool {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("/._-", r)
	}
	return !strings.ContainsFunc(dir, func(r rune) bool { return !plain(r) })
}

// ownDir makes dir 0700 if it is not there, and checks it either way (checkOwnDir).
func ownDir(dir string, uid int) error {
	if err := os.Mkdir(dir, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	return checkOwnDir(dir, uid)
}

// checkOwnDir refuses dir unless it is a directory (not a symlink to one) of the user uid
// that no one else may enter or write.
func checkOwnDir(dir string, uid int) error {
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case !info.IsDir():
		return fmt.Errorf("%s is not a folder", dir)
	case !ok || int(st.Uid) != uid:
		return fmt.Errorf("%s is not yours", dir)
	case info.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("%s may be entered by others (mode %o); it must be 0700", dir, info.Mode().Perm())
	}
	return nil
}

// sshNeedsTerminalSigns are what ssh writes on its standard error when it stopped for
// something BatchMode forbids it to ask, lower case.
var sshNeedsTerminalSigns = []string{
	"permission denied",
	"host key verification failed",
	"host key is known for",
	"no more authentication methods",
	"too many authentication failures",
	"authentication failed",
	"remote host identification has changed",
	"passphrase",
}

// sshFailure is the error of an ssh to t that ended with err (its Wait) and wrote stderr:
// errSSHNeedsTerminal when it stopped for something it would have asked, else what it said.
func sshFailure(t sshTarget, err error, stderr string) error {
	line := firstStderrLine(stderr)
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 255 {
		low := strings.ToLower(stderr)
		for _, sign := range sshNeedsTerminalSigns {
			if strings.Contains(low, sign) {
				return fmt.Errorf("SFTP %s: %w: %s", t.label(), errSSHNeedsTerminal, line)
			}
		}
	}
	switch {
	case line != "":
		return fmt.Errorf("SFTP %s: ssh: %s", t.label(), strings.TrimPrefix(line, "ssh: "))
	case err != nil:
		return fmt.Errorf("SFTP %s: ssh: %w", t.label(), err)
	}
	return fmt.Errorf("SFTP %s: ssh ended the connection", t.label())
}

// firstStderrLine is the last meaningful line of ssh's standard error, safe to show: the
// warnings it prints first ("Warning: Permanently added") are not why it failed.
func firstStderrLine(stderr string) string {
	lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(stderr, "\r", "")), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if l := strings.TrimSpace(lines[i]); l != "" && !strings.HasPrefix(l, "Warning:") {
			return safeText(l)
		}
	}
	if len(lines) > 0 {
		return safeText(strings.TrimSpace(lines[len(lines)-1]))
	}
	return ""
}

// sshProc is a running ssh: the process, our ends of its pipes, its standard error.
type sshProc struct {
	cmd    *exec.Cmd
	stdin  *os.File // Ours: what we write to ssh
	stdout *os.File // Ours: what ssh writes to us
	stderr *cappedBuffer
	done   chan struct{} // Closed once Wait returned
	err    error         // Wait's, once done is closed
	once   sync.Once
	rx     *rxCounter // stdout, counted
}

// startSSH starts argv as an ssh with pipes, in its own session.
func startSSH(argv []string) (*sshProc, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	if cmd.Err != nil {
		return nil, fmt.Errorf("%s: %w; install OpenSSH's client or set [ssh] program", argv[0], cmd.Err)
	}
	inR, inW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		inR.Close()
		inW.Close()
		return nil, err
	}
	p := &sshProc{cmd: cmd, stdin: inW, stdout: outR, stderr: &cappedBuffer{limit: sshStderrMax}, done: make(chan struct{})}
	p.rx = &rxCounter{r: outR}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = inR, outW, p.stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // No controlling terminal: it can never prompt
	// A control master that ssh starts in the background may keep its standard error open:
	// Wait does not wait for it longer than this.
	cmd.WaitDelay = time.Second
	err = cmd.Start()
	inR.Close()
	outW.Close()
	if err != nil {
		inW.Close()
		outR.Close()
		return nil, fmt.Errorf("%s: %w", argv[0], err)
	}
	go func() { // Ends when ssh does: kill makes sure it does
		p.err = cmd.Wait()
		close(p.done)
	}()
	return p, nil
}

// kill ends the ssh and closes our ends of its pipes, which fails every SFTP call waiting
// on it. Safe to call any number of times, from any goroutine.
func (p *sshProc) kill() {
	p.once.Do(func() {
		_ = p.cmd.Process.Kill() // It may have ended already
		_ = p.stdout.Close()
		_ = p.stdin.Close()
	})
}

// sshExitWait is how long a failed ssh is given to end by itself, so that its exit status
// tells why, before it is killed.
var sshExitWait = 5 * time.Second

// failure is why the ssh ended (see sshFailure), once it has: it is killed if it has not
// within sshExitWait.
func (p *sshProc) failure(t sshTarget) error {
	select {
	case <-p.done:
	case <-time.After(sshExitWait):
		p.kill()
		<-p.done
	}
	p.kill() // Our ends of the pipes
	return sshFailure(t, p.err, string(p.stderr.Bytes()))
}

// rxCounter counts the bytes read from r and when the last came, and cancels the watches
// past their limit: so a listing stops once the server has sent too much for it (see
// sftpSource.List; listings have a link of their own, one at a time, so what it counts is
// theirs), and a call waits only while the link is silent (see sshConn.on).
type rxCounter struct {
	r       io.Reader
	n       atomic.Int64
	last    atomic.Int64 // Unix nanoseconds of the last bytes read
	watched atomic.Int32
	mu      sync.Mutex
	watches []*rxWatch
}

// rxWatch is one watch of an rxCounter: cancel is called once the count reaches until.
type rxWatch struct {
	until  int64
	cancel context.CancelFunc
	fired  atomic.Bool
}

func (c *rxCounter) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if n > 0 {
		c.last.Store(time.Now().UnixNano())
	}
	total := c.n.Add(int64(n))
	if c.watched.Load() > 0 {
		c.mu.Lock()
		for _, w := range c.watches {
			if total >= w.until && !w.fired.Swap(true) {
				w.cancel()
			}
		}
		c.mu.Unlock()
	}
	return n, err
}

// lastRead is when bytes last came, the zero time before any.
func (c *rxCounter) lastRead() time.Time {
	if n := c.last.Load(); n != 0 {
		return time.Unix(0, n)
	}
	return time.Time{}
}

// watch calls cancel once limit more bytes have been read; unwatch it when done.
func (c *rxCounter) watch(limit int64, cancel context.CancelFunc) *rxWatch {
	w := &rxWatch{until: c.n.Load() + limit, cancel: cancel}
	c.mu.Lock()
	c.watches = append(c.watches, w)
	c.watched.Add(1)
	c.mu.Unlock()
	return w
}

func (c *rxCounter) unwatch(w *rxWatch) {
	c.mu.Lock()
	if i := slices.Index(c.watches, w); i >= 0 {
		c.watches = slices.Delete(c.watches, i, i+1)
		c.watched.Add(-1)
	}
	c.mu.Unlock()
}

// sshLink is one ssh process of a connection and the SFTP client speaking over it.
type sshLink struct {
	proc    *sshProc
	client  *sftp.Client
	statvfs bool // The server has statvfs@openssh.com
}

// The links of a connection: one for everything, and one for listings alone, which take
// it one at a time (sshConn.listMu), so that its byte count is the listing's.
const (
	linkMain = iota
	linkList
	linkSlots
)

// linkSlot is one link of a connection: up (cur), down (and why), or being dialled.
type linkSlot struct {
	dialMu  sync.Mutex // One dial at a time; outside sshConn.mu
	cur     *sshLink   // nil while down; under sshConn.mu, as what follows
	down    error      // Why it is down; nil before the first dial
	dialing *sshProc   // The ssh being dialled, for close to kill
}

// sshConn is a connection to a target, its links dialled again when they went down (see
// the top of the file). Its methods are safe from any goroutine.
type sshConn struct {
	target     sshTarget
	program    string
	controlDir func() (string, error)

	listMu sync.Mutex // One listing at a time on the listing link
	mu     sync.Mutex // Guards the slots' state and closed
	slots  [linkSlots]linkSlot
	closed bool
}

// errSFTPLost: the link to the server went (ssh ended, or its pipes closed).
var errSFTPLost = errors.New("the connection was lost")

// closedErr is the error of a call on a closed connection.
func (c *sshConn) closedErr() error {
	return fmt.Errorf("SFTP %s: %w", c.target.label(), errSFTPClosed)
}

// link returns the link of slot, dialling it when it is down and redial allows (or it was
// never dialled).
func (c *sshConn) link(slot int, redial bool) (*sshLink, error) {
	s := &c.slots[slot]
	c.mu.Lock()
	l, down, closed := s.cur, s.down, c.closed
	c.mu.Unlock()
	switch {
	case closed:
		return nil, c.closedErr()
	case l != nil:
		return l, nil
	case !redial && down != nil:
		return nil, down
	}
	s.dialMu.Lock()
	defer s.dialMu.Unlock()
	c.mu.Lock()
	l, closed = s.cur, c.closed
	c.mu.Unlock()
	switch {
	case closed:
		return nil, c.closedErr()
	case l != nil: // Dialled meanwhile
		return l, nil
	}
	l, err := c.dial(s)
	c.mu.Lock()
	defer c.mu.Unlock()
	s.dialing = nil
	if c.closed {
		if l != nil {
			go l.close()
		}
		return nil, c.closedErr()
	}
	if err != nil {
		s.down = err
		return nil, err
	}
	s.cur, s.down = l, nil
	return l, nil
}

// dial starts ssh for the slot s and speaks SFTP over it, within sshDialTimeout.
func (c *sshConn) dial(s *linkSlot) (*sshLink, error) {
	dir, err := c.controlDir()
	if err != nil {
		return nil, err
	}
	p, err := startSSH(sshArgv(c.program, dir, c.target))
	if err != nil {
		return nil, fmt.Errorf("SFTP %s: %w", c.target.label(), err)
	}
	c.mu.Lock()
	closed := c.closed
	s.dialing = p
	c.mu.Unlock()
	if closed {
		p.kill()
		<-p.done
		return nil, c.closedErr()
	}
	watchdog := time.AfterFunc(sshDialTimeout, p.kill)
	client, err := sftp.NewClientPipe(p.rx, p.stdin)
	if !watchdog.Stop() { // It fired: ssh is killed, whatever NewClientPipe said
		if client != nil {
			_ = client.Close()
		}
		p.kill()
		<-p.done
		return nil, fmt.Errorf("SFTP %s: no connection within %v", c.target.label(), sshDialTimeout)
	}
	if err != nil {
		return nil, p.failure(c.target)
	}
	_, statvfs := client.HasExtension("statvfs@openssh.com")
	return &sshLink{proc: p, client: client, statvfs: statvfs}, nil
}

// close ends the link: the ssh and the client.
func (l *sshLink) close() {
	l.proc.kill()
	_ = l.client.Close() // Its reader fails at once: the pipe is closed
	<-l.proc.done
}

// broken marks the slot whose link l is down for why, and ends l.
func (c *sshConn) broken(l *sshLink, why error) {
	c.mu.Lock()
	for i := range c.slots {
		if s := &c.slots[i]; s.cur == l {
			s.cur, s.down = nil, why
		}
	}
	c.mu.Unlock()
	go l.close() // Not on the caller's goroutine: it may be the client's own; it ends with ssh
}

// lostConnection says whether err means the link is gone.
func lostConnection(err error) bool {
	return errors.Is(err, sftp.ErrSSHFxConnectionLost) || errors.Is(err, os.ErrClosed) || errors.Is(err, syscall.EPIPE)
}

// transportError says whether err is the connection's, not the server's answer about a
// file: a timeout, a server too slow, a lost or closed link, a login that needs the terminal.
func transportError(err error) bool {
	return errors.Is(err, errSFTPTimeout) || errors.Is(err, errSFTPTooSlow) || errors.Is(err, errSFTPLost) || errors.Is(err, errSFTPClosed) ||
		errors.Is(err, errSSHNeedsTerminal) || lostConnection(err)
}

// do runs f on the link of slot (see on), dialling it first if redial and it is down.
func (c *sshConn) do(ctx context.Context, slot int, redial bool, limit time.Duration, f func(l *sshLink) error) error {
	l, err := c.link(slot, redial)
	if err != nil {
		return err
	}
	return c.on(ctx, l, limit, f)
}

// Bounds of one call besides the idle timeout; variables, for tests.
var (
	// sftpMinRate is the slowest a read may bring its bytes, in bytes a second: a read of n
	// bytes may take sftpTimeout plus n at this rate (sftpReadLimit).
	sftpMinRate = 16 << 10
	// sftpCancelGrace is how long a call may go on once its context ended, before its link
	// is taken down so that it returns.
	sftpCancelGrace = 500 * time.Millisecond
)

// sftpCallLimit is the most a call that is not a read or a listing may take in all.
func sftpCallLimit() time.Duration { return 4 * sftpTimeout }

// sftpReadLimit is the most a read of n bytes may take in all.
func sftpReadLimit(n int) time.Duration {
	return sftpTimeout + time.Duration(int64(n)*int64(time.Second)/int64(max(sftpMinRate, 1)))
}

// errSFTPTooSlow: a call went past its limit in all, though the server kept sending.
var errSFTPTooSlow = errors.New("the server answers too slowly; the connection was closed, Ctrl+R connects again")

// on runs f on the link l, and takes the link down (which makes f return) when the link is
// silent for sftpTimeout (the watchdog is put off as long as bytes come), when the call
// goes past limit in all (0: no limit), or when ctx ends while it runs (after
// sftpCancelGrace). A link found gone is taken down too.
func (c *sshConn) on(ctx context.Context, l *sshLink, limit time.Duration, f func(l *sshLink) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	start := time.Now()
	var mu sync.Mutex // Guards watchdog, done and fired
	var watchdog *time.Timer
	done := false
	var fired error           // Why the link was taken down, once it was
	fire := func(why error) { // Under mu
		fired = why
		c.broken(l, why)
	}
	check := func() {
		now := time.Now()
		idle := now.Sub(start)
		if last := l.proc.rx.lastRead(); last.After(start) {
			idle = now.Sub(last)
		}
		mu.Lock()
		defer mu.Unlock()
		switch {
		case done || fired != nil: // f returned meanwhile
			return
		case limit > 0 && now.Sub(start) >= limit:
			fire(fmt.Errorf("SFTP %s: %w", c.target.label(), errSFTPTooSlow))
		case idle < sftpTimeout:
			next := sftpTimeout - idle
			if limit > 0 {
				next = min(next, limit-now.Sub(start))
			}
			watchdog.Reset(next)
		default:
			fire(fmt.Errorf("SFTP %s: %w", c.target.label(), errSFTPTimeout))
		}
	}
	first := sftpTimeout
	if limit > 0 {
		first = min(first, limit)
	}
	mu.Lock()
	watchdog = time.AfterFunc(first, check)
	mu.Unlock()
	var grace *time.Timer
	stopCtx := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if done {
			return
		}
		grace = time.AfterFunc(sftpCancelGrace, func() {
			mu.Lock()
			defer mu.Unlock()
			if !done && fired == nil {
				fire(fmt.Errorf("SFTP %s: %w", c.target.label(), ctx.Err()))
			}
		})
	})
	err := f(l)
	stopCtx()
	mu.Lock()
	done = true
	watchdog.Stop()
	if grace != nil {
		grace.Stop()
	}
	why := fired
	mu.Unlock()
	switch {
	case why != nil:
		return why
	case err != nil && lostConnection(err):
		lost := l.proc.lost(c.target)
		c.broken(l, lost)
		return lost
	}
	return err
}

// lost is the error of a link whose connection went: what ssh said, if it ended.
func (p *sshProc) lost(t sshTarget) error {
	select {
	case <-p.done:
	case <-time.After(time.Second): // Killed by us, or still running: what it said so far
	}
	if line := firstStderrLine(string(p.stderr.Bytes())); line != "" {
		return fmt.Errorf("SFTP %s: %w (%s); Ctrl+R connects again", t.label(), errSFTPLost, line)
	}
	return fmt.Errorf("SFTP %s: %w; Ctrl+R connects again", t.label(), errSFTPLost)
}

// close ends the connection for good: its links, or the ssh being dialled.
func (c *sshConn) close() {
	c.mu.Lock()
	c.closed = true
	var links []*sshLink
	var dialing []*sshProc
	for i := range c.slots {
		s := &c.slots[i]
		if s.cur != nil {
			links = append(links, s.cur)
		}
		if s.dialing != nil {
			dialing = append(dialing, s.dialing)
		}
		s.cur = nil
	}
	c.mu.Unlock()
	for _, p := range dialing {
		p.kill()
	}
	for _, l := range links {
		l.close()
	}
}

// sshRegistry holds the SFTP connections of a Twin, shared between the model's copies:
// those being dialled and those a pane took (adopted), the targets connected (whose
// masters quitting ends) and the control directory. Safe from any goroutine.
type sshRegistry struct {
	mu      sync.Mutex
	sources []*sftpSource
	adopted map[*sftpSource]bool
	masters map[sshMaster]bool
	closed  bool

	dirOnce sync.Once
	dir     string
	dirErr  error
	getenv  func(string) string // For the control directory; tests set it
}

// sshMaster is a target ssh may have started a control master for, with the program.
type sshMaster struct {
	program string
	target  sshTarget
}

func newSSHRegistry() *sshRegistry {
	return &sshRegistry{adopted: map[*sftpSource]bool{}, masters: map[sshMaster]bool{}, getenv: os.Getenv}
}

// controlDir makes the control directory, once.
func (r *sshRegistry) controlDir() (string, error) {
	r.dirOnce.Do(func() { r.dir, r.dirErr = sshControlDir(r.getenv, os.Getpid()) })
	return r.dir, r.dirErr
}

// newSource registers a new connection to t through program, not dialled yet, and its
// source; nil once Twin quits.
func (r *sshRegistry) newSource(t sshTarget, program string) *sftpSource {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return nil
	}
	conn := &sshConn{target: t, program: program, controlDir: r.controlDir}
	s := &sftpSource{conn: conn, label: t.label()}
	r.sources = append(r.sources, s)
	r.masters[sshMaster{program, t}] = true
	return s
}

// addMaster records that ssh may start a control master for t through program, which
// closeAll ends; refused once Twin quits.
func (r *sshRegistry) addMaster(program string, t sshTarget) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return fmt.Errorf("SFTP %s: %w", t.label(), errSFTPClosed)
	}
	r.masters[sshMaster{program, t}] = true
	return nil
}

// adopt marks s taken by a pane: from now on syncConns closes it when no pane holds it.
func (r *sshRegistry) adopt(s *sftpSource) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if slices.Contains(r.sources, s) {
		r.adopted[s] = true
	}
}

// find returns the adopted source connected to t, if any.
func (r *sshRegistry) find(t sshTarget, program string) *sftpSource {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.sources {
		if r.adopted[s] && s.conn.target == t && s.conn.program == program {
			return s
		}
	}
	return nil
}

// adoptedSources lists the adopted sources.
func (r *sshRegistry) adoptedSources() []*sftpSource {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*sftpSource
	for _, s := range r.sources {
		if r.adopted[s] {
			out = append(out, s)
		}
	}
	return out
}

// drop takes s out of the registry; the caller closes its connection.
func (r *sshRegistry) drop(s *sftpSource) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sources = slices.DeleteFunc(r.sources, func(x *sftpSource) bool { return x == s })
	delete(r.adopted, s)
}

// count is how many connections the registry holds.
func (r *sshRegistry) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.sources)
}

// closeAll closes every connection, asks each control master to exit and removes the
// control directory: when Twin quits. Nothing can be connected afterwards.
func (r *sshRegistry) closeAll() {
	r.mu.Lock()
	r.closed = true
	sources := r.sources
	r.sources, r.adopted = nil, map[*sftpSource]bool{}
	masters := slices.Collect(maps.Keys(r.masters))
	r.mu.Unlock()
	for _, s := range sources {
		s.conn.close()
	}
	if len(masters) == 0 {
		return
	}
	dir, err := r.controlDir()
	if err != nil {
		return // No directory: no master was ever started
	}
	var wg sync.WaitGroup
	for _, m := range masters {
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), sshExitTimeout)
			defer cancel()
			argv := sshExitArgv(m.program, dir, m.target)
			cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
			cmd.WaitDelay = time.Second
			_ = cmd.Run() // No master (none was started, or it ended): nothing to end
		})
	}
	wg.Wait()
	_ = os.Remove(dir) // Empty once the masters are gone; if one is not, it stays
}

// connectInTerminal runs ssh in Twin's terminal for t, so that OpenSSH asks what it needs
// (host key, password, passphrase, security key) on the real tty and leaves a control
// master; then the connection is tried again for the pane paneID, on dir.
func (m *model) connectInTerminal(paneID int, t sshTarget, dir string) tea.Cmd {
	if err := t.check(); err != nil {
		return m.reportError(err)
	}
	program, reg := m.cfg.SSH.program(), m.sftp
	var was *paneSpot
	if m.inWindow() { // Where Twin is in use while the user logs in
		if was = spotOf(m.paneOrTab(paneID)); was == nil {
			return nil // The tab was closed
		}
	}
	return func() tea.Msg {
		cdir, err := reg.controlDir()
		if err != nil {
			return sshLoginMsg{paneID: paneID, target: t, dir: dir, err: err}
		}
		if err := reg.addMaster(program, t); err != nil {
			return sshLoginMsg{paneID: paneID, target: t, dir: dir, err: err}
		}
		argv := sshLoginArgv(program, cdir, t)
		c := exec.Command(argv[0], argv[1:]...)
		if c.Err != nil {
			return sshLoginMsg{paneID: paneID, target: t, dir: dir, err: fmt.Errorf("SFTP %s: %s: %w", t.label(), argv[0], c.Err)}
		}
		return programInTerminal(c, hostedHooks{}, func(err error) tea.Msg {
			var refused *notStartedError
			ran := !errors.As(err, &refused)
			if err != nil {
				err = fmt.Errorf("SFTP %s: logging in with ssh: %w", t.label(), err)
			}
			return sshLoginMsg{paneID: paneID, target: t, dir: dir, err: err, ran: ran, was: was}
		})()
	}
}

// sshLoginMsg is the result of connectInTerminal: ssh ran (or could not), and if it logged
// in, the connection is tried again.
type sshLoginMsg struct {
	paneID int
	target sshTarget
	dir    string
	err    error
	ran    bool // ssh ran in the terminal
	// was, in a session's window, is what the pane showed when the login was asked for: a
	// login may take minutes, and one the user has since taken elsewhere is not moved.
	was *paneSpot
}

func (msg sshLoginMsg) apply(m *model) tea.Cmd {
	if msg.ran {
		m.resendImages() // ssh may have cleared them
	}
	if msg.err != nil {
		return m.reportError(msg.err)
	}
	if msg.was != nil {
		switch p := m.paneOrTab(msg.paneID); {
		case p != nil && p.pending != 0: // It may be on its way elsewhere
			return m.whenListed(msg)
		case !msg.was.shownBy(p):
			return m.loggedInElsewhere(msg.target)
		}
	}
	cmd, connecting := m.startSFTP(msg.paneID, msg.target, msg.dir)
	if !connecting || msg.was == nil {
		return cmd
	}
	return func() tea.Msg {
		res := cmd().(sftpConnectedMsg)
		res.was = msg.was // Connecting takes a while too
		return res
	}
}

// loggedInElsewhere says that the login to t went through, for a pane that shows another
// folder by then and stays there. ssh's control master is there for the next connection.
func (m *model) loggedInElsewhere(t sshTarget) tea.Cmd {
	return m.notify("Logged in to " + t.label() + "; connect again") // Drawn through safeText
}

// whenListed hands msg to Update again a moment later: a pane it is for has a listing on
// its way.
func (m *model) whenListed(msg result) tea.Cmd {
	return m.watchTick(watchQuiet, func(time.Time) tea.Msg { return msg })
}
