package twin

// SFTP panes: a remote filesystem as a Source, over the ssh transport of ssh_transport.go.
//
// The rules:
//   - What it does: browse, view (F3, quick view: through Open, never cached, as it is no
//     exactSource; the previewers that need local files fall back to text or hex), copy out
//     to a local pane through the import engine (import.go), which takes nothing it lists
//     on trust: names, sizes, kinds and links are checked there; copy in from a local pane
//     (an uploadDest: upload.go); and mkdir, rename (one entry) and delete for good, there
//     being no trash on a server (sftp_write.go, through remoteWritable). Everything else
//     that writes or runs a program (move either way, trash, multi-rename, chmod, links,
//     pack into it, edit, open, the user menu, the shell, the command line and its
//     inserts) refuses through localOnly, as for any importSource: a remote path means
//     nothing to a local program. Copy Path copies the remote path, as text.
//   - The server is not trusted. A listing keeps only entries whose names are names (not
//     empty, ".", "..", no "/" or NUL; pkg/sftp gives the last element of what the server
//     sent) and the first of two with one name, and says how many it left out. It stops at
//     sftpListMax entries, and when the server sends more than sftpListBytes for one
//     listing. Symlinks are shown as links: their targets read (ReadLink, kept only up to
//     sftpLinkTargetMax bytes and without NUL), what they lead to looked at (Stat) to enter a
//     link to a folder and mark a broken one, for at most sftpLinkMax links of a listing.
//   - Each call has its timeout (see ssh_transport.go); reads of an open file go
//     sftpReadMax bytes at a time, so a slow link answers each within it.
//   - No identity: remote entries have no fileID, so the checks right before an operation
//     go by path (and, for a copy out, by the size listed); the pane is not watched and has
//     no git status, folder branches or folder sizes. Its header shows "host:" before the
//     path, with the remote home as "~".
//   - A pane on it is a nestedSource: Esc, Backspace and ".." at "/" go back to the local
//     folder it was opened from (pane.back).

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/pkg/sftp"
)

// Bounds of a remote listing; variables, for tests.
var (
	// sftpListMax is the most entries a listing keeps.
	sftpListMax = 200_000
	// sftpListBytes is the most the server may send for one listing.
	sftpListBytes int64 = 64 << 20
	// sftpLinkMax is the most symlinks of a listing whose targets are looked at.
	sftpLinkMax = 2000
)

const (
	// sftpLinkTargetMax is the longest link target kept: PATH_MAX.
	sftpLinkTargetMax = 4096
	// sftpReadMax is the most one read of a remote file asks for.
	sftpReadMax = 256 << 10
	// sftpLinkWorkers is how many links of a listing are looked at at once.
	sftpLinkWorkers = 8
)

// sftpSource is a remote filesystem reached through an sshConn. A pointer, so == tells
// connections apart; panes on one target share it (see sshRegistry.find).
type sftpSource struct {
	conn  *sshConn
	label string // The target, for the header and messages: "user@host:port"
	// home is the remote home folder, set by connect before the source reaches the model,
	// and never changed after: read without a lock.
	home string

	// The user's uid on the server, for the safe-path rule (see userUID); under userMu.
	userMu    sync.Mutex
	userUID   uint32
	userKnown bool
}

var (
	_               = assertComparable[*sftpSource]
	_ importSource  = (*sftpSource)(nil)
	_ uploadDest    = (*sftpSource)(nil)
	_ statSource    = (*sftpSource)(nil)
	_ spaceReporter = (*sftpSource)(nil)
	_ nestedSource  = (*sftpSource)(nil)
	_ jobKeyer      = (*sftpSource)(nil)
	_ contextOpener = (*sftpSource)(nil)
	_ realDirSource = (*sftpSource)(nil)
)

func (*sftpSource) importSource() {}
func (*sftpSource) uploadDest()   {}

// connect dials the connection and reads the remote home: once, before the source reaches
// the model.
func (s *sftpSource) connect() error {
	return s.conn.do(context.Background(), linkMain, true, sftpCallLimit(), func(l *sshLink) error {
		home, err := l.client.RealPath(".")
		if err != nil {
			return fmt.Errorf("SFTP %s: finding the home folder: %w", s.label, err)
		}
		if !path.IsAbs(home) || strings.ContainsRune(home, 0) {
			return fmt.Errorf("SFTP %s: the server gave %q as the home folder, not an absolute path", s.label, home)
		}
		s.home = path.Clean(home)
		return nil
	})
}

// where names dir of the source in a message.
func (s *sftpSource) where(dir string) string { return s.label + ":" + dir }

// listedName says whether name, from the server, names an entry of the folder listed.
func listedName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\x00")
}

// List lists dir on the server, dialling again if the connection is down: see the top of
// the file for what it keeps.
func (s *sftpSource) List(dir string) ([]file, error) {
	if !path.IsAbs(dir) {
		return nil, fmt.Errorf("%s: %w", s.where(dir), fs.ErrInvalid)
	}
	// The whole listing, links and all, within its deadline.
	ctx, cancel := context.WithTimeout(context.Background(), sftpListDeadline())
	defer cancel()
	// The other calls go on the main link: it must be up (and is dialled again if not).
	if _, err := s.conn.link(linkMain, true); err != nil {
		return nil, fmt.Errorf("%s: %w", s.where(dir), err)
	}
	var infos []os.FileInfo
	cut := false
	s.conn.listMu.Lock() // The listing link's bytes are this listing's alone
	list := func(l *sshLink) error {
		readCtx, stop := context.WithCancel(ctx)
		defer stop()
		w := l.proc.rx.watch(sftpListBytes, stop)
		defer l.proc.rx.unwatch(w)
		var err error
		infos, err = l.client.ReadDirContext(readCtx, dir)
		if w.fired.Load() {
			cut = true
			return nil
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("the listing took longer than %v; only part of it is listed", sftpListDeadline())
		}
		return err
	}
	err := s.conn.do(ctx, linkList, true, sftpListDeadline(), list)
	if errors.Is(err, errSFTPLost) && len(infos) == 0 { // Found gone while idle: once more, on a new link
		err = s.conn.do(ctx, linkList, true, sftpListDeadline(), list)
	}
	s.conn.listMu.Unlock()
	if err != nil {
		err = fmt.Errorf("%s: %w", s.where(dir), err)
		if len(infos) == 0 {
			return nil, err
		}
	}
	errs := []error{err}
	if cut {
		errs = append(errs, fmt.Errorf("%s: the server sent more than %s for this folder; only part of it is listed", s.where(dir), byteCount(sftpListBytes)))
	}
	if len(infos) > sftpListMax {
		errs = append(errs, fmt.Errorf("%s: only the first %d of %d entries are listed", s.where(dir), sftpListMax, len(infos)))
		infos = infos[:sftpListMax]
	}
	files := make([]file, 0, len(infos))
	seen := make(map[string]bool, len(infos))
	bad, twice := 0, 0
	var links []int
	for _, fi := range infos {
		name := fi.Name()
		switch {
		case !listedName(name):
			bad++
			continue
		case seen[name]:
			twice++
			continue
		}
		seen[name] = true
		f := file{Name: name, Path: path.Join(dir, name), Size: fi.Size(), Mode: fi.Mode(), ModTime: fi.ModTime(), IsDir: fi.IsDir()}
		if st, ok := fi.Sys().(*sftp.FileStat); ok {
			f.Owner = strconv.FormatUint(uint64(st.UID), 10)
		}
		if f.Mode&fs.ModeSymlink != 0 {
			f.IsSymlink, f.IsDir = true, false
			links = append(links, len(files))
		}
		files = append(files, f)
	}
	if bad > 0 {
		errs = append(errs, fmt.Errorf("%s: the server listed %s whose names are not names (empty, \".\", \"..\" or with \"/\"); left out", s.where(dir), entryCount(bad)))
	}
	if twice > 0 {
		errs = append(errs, fmt.Errorf("%s: the server listed %s under a name already listed; left out", s.where(dir), entryCount(twice)))
	}
	if len(links) > sftpLinkMax {
		errs = append(errs, fmt.Errorf("%s: only the first %d of %d symlinks were looked at", s.where(dir), sftpLinkMax, len(links)))
		links = links[:sftpLinkMax]
	}
	if err := s.readLinks(ctx, files, links); err != nil {
		errs = append(errs, fmt.Errorf("%s: %w", s.where(dir), err))
	}
	return files, errors.Join(errs...)
}

// entryCount writes n entries: "1 entry", "3 entries".
func entryCount(n int) string {
	if n == 1 {
		return "1 entry"
	}
	return fmt.Sprintf("%d entries", n)
}

// readLinks fills in the symlinks files[i] of links: their targets, and whether each leads
// to a folder or nowhere. A link whose target the server does not give shows none, and
// one it cannot look at is not known to be broken. It stops at ctx's end, and returns why
// links were not looked at when it was the connection's doing (transportError) or the
// deadline's. The workers end before it returns.
func (s *sftpSource) readLinks(ctx context.Context, files []file, links []int) error {
	next := make(chan int)
	var wg sync.WaitGroup
	var mu sync.Mutex
	missed := 0
	var why error
	miss := func(err error) {
		mu.Lock()
		missed++
		if why == nil {
			why = err
		}
		mu.Unlock()
	}
	for range min(sftpLinkWorkers, len(links)) {
		wg.Go(func() {
			for i := range next {
				f := &files[i]
				if ctx.Err() != nil {
					miss(errListDeadline())
					continue
				}
				rerr := s.conn.do(ctx, linkMain, false, sftpCallLimit(), func(l *sshLink) error {
					target, err := l.client.ReadLink(f.Path)
					if err == nil && len(target) <= sftpLinkTargetMax && !strings.ContainsRune(target, 0) {
						f.LinkTarget = target
					}
					return err
				})
				err := s.conn.do(ctx, linkMain, false, sftpCallLimit(), func(l *sshLink) error {
					info, err := l.client.Stat(f.Path)
					if err == nil {
						f.IsDir = info.IsDir()
					}
					return err
				})
				f.BrokenLink = errors.Is(err, fs.ErrNotExist)
				switch {
				case isCancel(rerr) || isCancel(err):
					miss(errListDeadline())
				case transportError(rerr):
					miss(rerr)
				case transportError(err):
					miss(err)
				}
			}
		})
	}
	for _, i := range links {
		next <- i
	}
	close(next)
	wg.Wait()
	if missed == 0 && ctx.Err() != nil {
		return errListDeadline() // Every link looked at, yet past the deadline: it is told
	}
	if missed == 0 {
		return nil
	}
	return fmt.Errorf("%d symlinks could not be looked at: %w", missed, why)
}

// errListDeadline is a listing that went past sftpListDeadline.
func errListDeadline() error {
	return fmt.Errorf("the listing took longer than %v", sftpListDeadline())
}

// sftpListDeadline is how long a whole listing may take, its links included.
func sftpListDeadline() time.Duration { return 4 * sftpTimeout }

// Parent is the folder above dir; at "/", the way out (see Leave).
func (s *sftpSource) Parent(dir string) (string, bool) {
	if dir == "/" {
		return "", true
	}
	return path.Dir(dir), true
}

// Leave takes a pane at "/" back to the local folder it came from.
func (s *sftpSource) Leave(dir string) (Source, string, string, bool) {
	if dir != "/" {
		return nil, "", "", false
	}
	return localFS{}, "", "", true // To pane.back
}

// Stat describes path, following a symlink, for the time of "..".
func (s *sftpSource) Stat(p string) (fs.FileInfo, error) {
	if !path.IsAbs(p) {
		return nil, fmt.Errorf("%s: %w", s.where(p), fs.ErrInvalid)
	}
	var info fs.FileInfo
	err := s.conn.do(context.Background(), linkMain, false, sftpCallLimit(), func(l *sshLink) error {
		var err error
		if info, err = l.client.Stat(p); err != nil {
			return fmt.Errorf("%s: %w", s.where(p), err)
		}
		return nil
	})
	return info, err
}

// FreeSpace is what the server's statvfs@openssh.com says is free for a user; a server
// without it reports nothing, quietly.
func (s *sftpSource) FreeSpace(dir string) (int64, error) {
	var free int64
	err := s.conn.do(context.Background(), linkMain, false, sftpCallLimit(), func(l *sshLink) error {
		if !l.statvfs {
			return fmt.Errorf("%s: free space: %w", s.where(dir), syscall.EOPNOTSUPP)
		}
		st, err := l.client.StatVFS(dir)
		if err != nil {
			return err
		}
		if st.Frsize != 0 && st.Bavail > math.MaxInt64/st.Frsize {
			free = math.MaxInt64
		} else {
			free = int64(st.Bavail * st.Frsize)
		}
		return nil
	})
	return free, err
}

// JobKey names a remote path for the job queue: an opaque key of the target.
func (s *sftpSource) JobKey(p string) (string, bool) {
	return "sftp://" + s.label + p, false
}

// Open is OpenContext with no context: its reads end only by their limits.
func (s *sftpSource) Open(p string) (io.ReadCloser, error) {
	return s.OpenContext(context.Background(), p)
}

// OpenContext opens the remote regular file at p, following a symlink, for reading:
// refused if it is anything else, before and after it is opened (a FIFO's open would not
// return; a device never ends). The open and each read stop once ctx ends (see
// sshConn.on), so a cancelled job or preview never waits on a slow server.
func (s *sftpSource) OpenContext(ctx context.Context, p string) (io.ReadCloser, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !path.IsAbs(p) {
		return nil, fmt.Errorf("%s: %w", s.where(p), fs.ErrInvalid)
	}
	var rf *sftpFile
	err := s.conn.do(ctx, linkMain, false, sftpCallLimit(), func(l *sshLink) error {
		info, err := l.client.Stat(p)
		if err != nil {
			return fmt.Errorf("%s: %w", s.where(p), err)
		}
		if !info.Mode().IsRegular() {
			return notRegular(s.where(p), nil)
		}
		f, err := l.client.Open(p)
		if err != nil {
			return fmt.Errorf("%s: %w", s.where(p), err)
		}
		if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
			_ = f.Close()
			if err != nil {
				return fmt.Errorf("%s: %w", s.where(p), err)
			}
			return notRegular(s.where(p), nil)
		}
		rf = &sftpFile{ctx: ctx, conn: s.conn, link: l, f: f}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return rf, nil
}

// sftpFile is an open remote file, on the link it was opened on: each read within
// sftpReadLimit and while ctx lasts, the close within sftpCallLimit (see sshConn.on).
type sftpFile struct {
	ctx  context.Context
	conn *sshConn
	link *sshLink
	f    *sftp.File
}

func (r *sftpFile) Read(p []byte) (int, error) {
	if len(p) > sftpReadMax {
		p = p[:sftpReadMax]
	}
	var n int
	err := r.conn.on(r.ctx, r.link, sftpReadLimit(len(p)), func(*sshLink) error {
		var err error
		n, err = r.f.Read(p)
		return err
	})
	return n, err
}

func (r *sftpFile) Close() error {
	// Not under ctx: a cancelled read's file is still closed (the link may be down already).
	return r.conn.on(context.Background(), r.link, sftpCallLimit(), func(*sshLink) error { return r.f.Close() })
}

// sftpConnectedMsg is the result of connectSFTP's command: the source connected (or why
// not), to show dir of in the pane paneID.
type sftpConnectedMsg struct {
	paneID int
	src    *sftpSource
	dir    string
	err    error
	was    *paneSpot // See sshLoginMsg.was; nil moves the pane wherever it is
}

func (msg sftpConnectedMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		release := msg.release(m)
		if errors.Is(msg.err, errSSHNeedsTerminal) {
			m.offerSFTPLogin(msg.paneID, msg.src.conn.target, msg.dir, msg.err)
			return release
		}
		return tea.Batch(release, m.reportError(msg.err))
	}
	if msg.was != nil {
		if p := m.paneOrTab(msg.paneID); p != nil && p.pending != 0 {
			return m.whenListed(msg)
		}
	}
	m.sftp.adopt(msg.src)
	remember := m.rememberRemote(msg.src.conn.target, msg.src.home, msg.dir) // The Connect dialog's recent targets
	p := m.paneOrTab(msg.paneID)
	if p == nil {
		return remember // The tab was closed: syncConns closes the connection
	}
	if msg.was != nil && !msg.was.shownBy(p) { // The same: the next connection finds ssh's control master
		return tea.Batch(remember, m.loggedInElsewhere(msg.src.conn.target))
	}
	return tea.Batch(remember, p.loadDirectoryCmd(msg.src, msg.dir, ""))
}

// release lets go of the source of a failed connection: the registry forgets it, and the
// command it returns closes it. The Connect dialog shares it (connectReplyMsg).
func (msg sftpConnectedMsg) release(m *model) tea.Cmd {
	m.sftp.drop(msg.src)
	src := msg.src
	return func() tea.Msg { src.conn.close(); return nil }
}

// sftpLoginOffer is the question whether to log in to target in the terminal: a
// confirmModal that says which target it is for, so the same offer is not stacked twice.
type sftpLoginOffer struct {
	confirmModal
	target sshTarget
}

var _ uncoverer = sftpLoginOffer{}

func (o sftpLoginOffer) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	next, cmd := o.confirmModal.update(m, msg)
	if c, ok := next.(confirmModal); ok {
		o.confirmModal = c
		return o, cmd
	}
	return next, cmd
}

func (o sftpLoginOffer) uncovered(m *model) modal {
	o.confirmModal = o.confirmModal.uncovered(m).(confirmModal)
	return o
}

// offerSFTPLogin logs err, a connection to t that ssh could not make without asking, and
// offers connectInTerminal for the pane paneID on dir. A question that comes by itself, so
// keys typed meanwhile never answer it (openBelow, keyGuard); one already open for t
// stands.
func (m *model) offerSFTPLogin(paneID int, t sshTarget, dir string, err error) {
	m.logNotice(err.Error())
	for _, md := range m.modals {
		if o, ok := md.(sftpLoginOffer); ok && o.target == t {
			return
		}
	}
	c := newConfirmModal(fmt.Sprintf("%s: ssh needs to ask for a password, passphrase or host key. Log in in the terminal?", t.label()),
		func(m *model) tea.Cmd { return m.connectInTerminal(paneID, t, dir) })
	m.openBelow(sftpLoginOffer{confirmModal: c, target: t})
}

// paneOrTab is the pane or hidden tab with id, nil if there is none.
func (m *model) paneOrTab(id int) *pane {
	for _, p := range m.panes() {
		if p.id == id {
			return p
		}
	}
	return m.hiddenTab(id)
}

// remoteDir is dir on a source whose home is home: the home for "", below it for a relative
// path, cleaned.
func remoteDir(home, dir string) string {
	switch {
	case dir == "":
		return home
	case path.IsAbs(dir):
		return path.Clean(dir)
	}
	return path.Join(home, dir)
}

// connectSFTP shows dir of the target t in the pane paneID: "" is the remote home, a
// relative path is below it. A connection to t that a pane holds already is shared;
// otherwise one is made in a command (sftpConnectedMsg). When ssh would need to ask
// something, the result offers connectInTerminal.
func (m *model) connectSFTP(paneID int, t sshTarget, dir string) tea.Cmd {
	cmd, _ := m.startSFTP(paneID, t, dir)
	return cmd
}

// startSFTP is connectSFTP, saying whether its command makes a new connection (and so
// ends in a sftpConnectedMsg): not when the connection is shared or an error is reported.
func (m *model) startSFTP(paneID int, t sshTarget, dir string) (cmd tea.Cmd, connecting bool) {
	if err := t.check(); err != nil {
		return m.reportError(err), false
	}
	program := m.cfg.SSH.program()
	if s := m.sftp.find(t, program); s != nil {
		if p := m.paneOrTab(paneID); p != nil {
			return p.loadDirectoryCmd(s, remoteDir(s.home, dir), ""), false
		}
		return nil, false
	}
	s := m.sftp.newSource(t, program)
	if s == nil {
		return m.reportError(fmt.Errorf("SFTP %s: %w", t.label(), errSFTPClosed)), false
	}
	return func() tea.Msg {
		err := s.connect()
		return sftpConnectedMsg{paneID: paneID, src: s, dir: remoteDir(s.home, dir), err: err}
	}, true
}

// holdsSource says whether a pane or tab shows src (or an archive entered from it) or asks
// for a listing of it, or a
// copy out of it is being planned, asks about its conflicts or runs as a job.
func (m *model) holdsSource(src Source) bool {
	for _, p := range m.everyPane() {
		if enteredFrom(p.source, src) || p.pending != 0 && enteredFrom(p.pendingSrc, src) {
			return true
		}
	}
	if slices.Contains(m.planning, src) { // A copy being planned, a folder being made
		return true
	}
	for _, md := range m.modals {
		if c, ok := md.(conflictModal); ok && (c.src == src || c.dst == src) { // A copy asking about conflicts
			return true
		}
	}
	return m.jobs.holds(src)
}

// enteredFrom reports whether in is src, or an archive entered from src (through any number
// of archives): leaving it goes back to src, which must still be connected.
func enteredFrom(in, src Source) bool {
	for in != nil {
		if in == src {
			return true
		}
		a, ok := in.(*archiveSource)
		if !ok {
			return false
		}
		in = a.outer
	}
	return false
}

// syncConns closes the SFTP connections nothing holds any more (see holdsSource): run
// after every message. The closing runs in a command: it waits for ssh to end.
func (m *model) syncConns() tea.Cmd {
	if m.sftp == nil || m.sftp.count() == 0 {
		return nil
	}
	var gone []*sftpSource
	for _, s := range m.sftp.adoptedSources() {
		if !m.holdsSource(s) {
			m.sftp.drop(s)
			gone = append(gone, s)
		}
	}
	if len(gone) == 0 {
		return nil
	}
	return func() tea.Msg {
		for _, s := range gone {
			s.conn.close()
		}
		return nil
	}
}
