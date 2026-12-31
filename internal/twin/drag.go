package twin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// Dragging entries out of a pane onto another application, for a Session's host
// (Session.DragPaths; twin-fm has no such drag). Twin only decides which paths are dragged,
// or why none are; the host makes file:// URIs of them and runs the window system's drag.
//
// The rule above all: a drag never removes, moves or changes anything, neither when it
// starts nor when it ends. The application the files are dropped on reads the files itself,
// when it likes, and Twin does not know what it did with them; so Twin offers the copy
// action only and never cleans up after a "move".
//
// Which entries (dragAt, a pure function of the model):
//   - A drag belongs to a press Twin handled: the host sends the click first, which puts
//     the cursor on the entry (mouse.go), and asks here once the pointer has moved. The
//     memo of that click (clickMemo.press) must still hold: the same cell, the left button
//     with no Ctrl, Shift or Alt (those select), the same file there and the same selection
//     as the press left. So a pane read again between the press and the drag never drags
//     another file or another set, and neither does the second press of a double click,
//     which entered a folder. Asking changes nothing in the model.
//   - The user aimed at what was on the screen: the row must have shown the entry, and the
//     pane its selection, on the screen for dragRowGuard before the press (a listing, an
//     order, a filter, a scroll, a tab, a dialog closed all count; see drag_screen.go).
//   - A pressed entry that is selected drags the selection (pane.targets), without the
//     selected entries the pane hides; any other entry, itself alone. The note says how
//     many go, how many of them are out of view and how many are left out. A selection lost
//     on disk refuses, as for every operation.
//   - Never "..", a broken link, or what is neither a file nor a folder (a program opening
//     a FIFO hangs: see editFileCmd).
//   - The local filesystem and search results only. The trash refuses, as it does Enter and
//     F4: the receiver would see the item's name in files/, not the one shown. (A local pane
//     on a trash's files/ folder itself is an ordinary folder, showing the names the
//     receiver gets, and drags.) One entry
//     that may not be dragged refuses the whole drag, so that the user never drops fewer
//     files than they chose without knowing.
//
// Then, right before the answer (dragPlan.check): every file must be the one listed, in the
// folder listed, and not on a filesystem of the kernel or in /dev. A link is dragged as its
// own path, only while every step of the way it leads stays below the folder listed (or
// searched) and it ends at the kind of file listed, so an absolute link never is
// (linkInside); and the note names it with its target: the receiver reads the target,
// whatever the link's name says. That reads the disk, so it runs in a command and not on the loop, for at most
// dragMax entries, and stops when the host no longer waits (dragWait).
//
// What no check can take away, as a drag is a list of paths and not of open files: the
// receiver opens a path later, perhaps minutes later, and gets what is there then. Whoever
// can write in the file's folder or in one above it can put another file or link there after
// the check; for a link, also whoever can write in a folder on its way, all of them below
// the folder listed. A relative link whose folder is moved before the drop leads from where
// it then is. The same holds for Enter, which hands a path to xdg-open. A hard link to a file
// kept elsewhere cannot be told from any other file, and is dragged. A folder dragged is walked by the receiver, which
// may follow the links inside it, wherever they lead; Twin does not look inside. And the
// host has its part: offer the copy action only, percent-encode the raw bytes of a path,
// check that the button is still down when the answer comes (it can take a second), never
// use an old answer again, say that the press became a drag attempt before asking
// (Session.DragTried: a click after it is then no double click of it, whether or not the
// drag starts), and say when the drag has started (Session.DragStarted), which forgets the
// press: the window sees no release of it.

// dragAction names the action in messages.
const dragAction = "Drag"

// dragMax is the most entries of one drag. The host's window waits for the check, several
// system calls an entry, and an application given a list of thousands of files is no use to
// anyone; their folder can be dragged instead.
const dragMax = 1000

// dragWait is the longest DragPaths waits for its answer, as its caller is likely the
// window's own thread: a disk that does not answer costs the drag, not the window.
var dragWait = time.Second

// ErrNothingToDrag is DragPaths' error, by errors.Is, for a press that was not on an entry
// of a pane (its border, an empty row, the bars, a dialog): nothing worth telling the user.
var ErrNothingToDrag = errors.New("there is nothing to drag here")

var (
	errDragSlow   = errors.New("the files could not be checked in time; try again")
	errDragParent = errors.New("the folder above cannot be dragged from here")
)

// dragNamed is an error whose text names the action already.
type dragNamed struct{ error }

func (e dragNamed) Unwrap() error { return e.error }

// dragError is an error of DragPaths as it leaves Twin: its text is safe to draw on one
// line, whatever the names in it hold.
type dragError struct{ error }

func (e dragError) Error() string { return safeText(e.error.Error()) }
func (e dragError) Unwrap() error { return e.error }

// dragFailed is err as DragPaths returns it, naming the action once.
func dragFailed(err error) error {
	var named dragNamed
	if !errors.As(err, &named) {
		err = fmt.Errorf("%s: %w", dragAction, err)
	}
	return dragError{err}
}

// dragPlan is what a drag is to take, before the disk is looked at.
type dragPlan struct {
	src   Source
	dir   string // The folder of the pane
	dirID fileID
	files []file
	note  string // How many go and how many do not; "" for one entry alone
}

// errNotPainted tells the author of a host, not its user: a host that calls Painted never
// meets it.
var errNotPainted = errors.New("the window does not tell Twin what it has drawn (Session.Painted)")

// dragSource refuses a source whose entries other programs cannot open by their path and
// under the name shown.
func dragSource(src Source) error {
	_, remote := src.(*sftpSource)
	if _, ok := src.(importSource); ok && !remote {
		return errors.New("files in an archive cannot be dragged; copy them out first")
	}
	if err := localFiles(dragAction, src); err != nil {
		return dragNamed{err}
	}
	return nil
}

// dragAt is what a drag from cell (col, row) takes, where the button was pressed, or why
// there is none: see the top of the file. It changes nothing and does no I/O.
func (m *model) dragAt(col, row int) (dragPlan, error) {
	if len(m.modals) > 0 {
		// The dialog has the user's attention, may lie over the entry and may be asking
		// about these very files: nothing acts on the panes behind it.
		return dragPlan{}, fmt.Errorf("a dialog is open: %w", ErrNothingToDrag)
	}
	h := m.hitTest(col, row)
	if h.kind != hitRow {
		return dragPlan{}, ErrNothingToDrag
	}
	if !m.cfg.View.mouseOn() {
		return dragPlan{}, errors.New("the mouse is off ([view] mouse in the config)")
	}
	if m.leftPane.typing() || m.rightPane.typing() {
		// A press ends the quick search, so this one was opened after the press, or the
		// press never came: the cursor is about to move by what is typed.
		return dragPlan{}, errors.New("the quick search is open; press on the entry again")
	}
	p := m.sidePane(h.side)
	f := p.files[h.index]
	_, selected := p.selected[f.Path]
	click := m.lastClick
	press := click.press
	switch {
	case !press.on || click.x != col || click.y != row:
		return dragPlan{}, errors.New("press on the entry again, and drag it from there")
	case click.button != tea.MouseLeft:
		return dragPlan{}, errors.New("only the left button drags")
	case click.mod&^(tea.ModCapsLock|tea.ModNumLock|tea.ModScrollLock) != 0:
		return dragPlan{}, errors.New("a press with Ctrl, Shift or Alt does not drag; press on the entry without them")
	case press.pane != p.id || press.src != p.source || press.row.path != f.Path || !press.row.id.stillIs(f.ID):
		return dragPlan{}, errors.New("the entry under the pointer changed; press on it again")
	case !press.stamp.painted:
		return dragPlan{}, errNotPainted
	case !press.row.mark.settledAt(press.stamp) || !press.sel.mark.settledAt(press.stamp):
		return dragPlan{}, errors.New("the list or the selection just changed; press again")
	case !m.pluginMoved.IsZero() && press.stamp.at.Sub(m.pluginMoved) < pluginMoveGuard:
		// As the actions a plugin's move holds (pluginJustMoved), by the time of the press:
		// the user had not seen the selection yet, or it changed since.
		return dragPlan{}, errors.New("a plugin just changed the panes; press again")
	case press.row.selected != selected || !press.sel.is(p):
		return dragPlan{}, errors.New("the selection changed since the press; press again")
	}
	if err := dragSource(p.source); err != nil {
		return dragPlan{}, err
	}
	if selected || p.selectionLost { // Lost: the entry pressed may have been part of it
		if err := p.checkSelection(dragAction); err != nil {
			return dragPlan{}, dragNamed{err}
		}
	}
	plan := dragPlan{src: p.source, dir: p.path, dirID: p.dirID, files: []file{f}}
	if n := len(p.selected); selected && n > dragMax { // Hidden ones too: such a selection is not watched
		return dragPlan{}, fmt.Errorf("%d items are selected, and a drag takes at most %d; select fewer, or drag their folder", n, dragMax)
	}
	if selected {
		plan.files = p.targets()
		plan.note = p.dragNote(len(plan.files))
	}
	for _, f := range plan.files {
		if err := checkDragged(f); err != nil {
			return dragPlan{}, err
		}
	}
	return plan, nil
}

// dragNote says what a drag of the n selected entries the pane lists takes that the user
// may not see, and what it leaves out.
func (p pane) dragNote(n int) string {
	var parts []string
	if n > 1 {
		unseen := n
		for _, f := range p.inView() {
			if _, ok := p.selected[f.Path]; ok && !f.IsParent {
				unseen--
			}
		}
		text := "Dragging " + plural(n, "item")
		if unseen > 0 {
			text += fmt.Sprintf(", %d not in view", unseen)
		}
		parts = append(parts, text)
	}
	if left := p.leftOut(dragAction); left != "" {
		if n > 1 {
			left = strings.TrimPrefix(left, dragAction+": ")
		}
		parts = append(parts, left)
	}
	return strings.Join(parts, "; ")
}

// checkDragged refuses the entry f by what its listing says. A name in any encoding or
// with control characters is a file like another: a URI holds any byte but a NUL.
func checkDragged(f file) error {
	if err := checkAbsolute(dragAction, f.Path); err != nil {
		return dragNamed{err}
	}
	switch {
	case f.IsParent:
		return errDragParent
	case strings.ContainsRune(f.Path, 0) || filepath.Clean(f.Path) != f.Path:
		return fmt.Errorf("%q is not a path of a file", f.Path)
	case f.BrokenLink:
		return fmt.Errorf("%s is a broken link", f.shownName())
	case !f.IsSymlink && !f.IsDir && !f.Mode.IsRegular():
		return fmt.Errorf("%s is neither a file nor a folder", f.shownName())
	case !f.ID.known():
		return fmt.Errorf("cannot tell that %s is the file listed; reload and try again", f.shownName())
	}
	return nil
}

// check looks at the disk right before the drag: see the top of the file. It returns the
// paths to drag and the note, with the links among them.
func (d dragPlan) check(ctx context.Context) (paths []string, note string, _ error) {
	if err := dragSource(d.src); err != nil {
		return nil, "", err
	}
	s, found := d.src.(*searchSource)
	var folder *dirHandle // The folder a link must lead inside of
	var err error
	if found {
		folder, _, err = openTop(s.spec.root)
	} else {
		folder, err = listedDir(d.dir, d.dirID)
	}
	if err != nil {
		return nil, "", err
	}
	defer folder.close()
	top := realPathOf(folder.f)
	var links []string
	for _, f := range d.files {
		if ctx.Err() != nil {
			return nil, "", errDragSlow
		}
		if found {
			if err := s.checkResult(f); err != nil { // The result's own folder
				return nil, "", err
			}
		}
		if err := checkOnDisk(f); err != nil {
			return nil, "", err
		}
		if f.IsSymlink {
			to, err := linkInside(f, folder, top)
			if err != nil {
				return nil, "", err
			}
			links = append(links, dragLabel(f.shownName())+" → "+dragLabel(to))
		}
		paths = append(paths, f.Path)
	}
	note = d.note
	if text := linksNote(links); text != "" {
		if note != "" {
			note += "; "
		}
		note += text
	}
	return paths, note, nil
}

// checkOnDisk refuses the entry f unless what is at its path is the file listed and on a
// filesystem that holds files. It is opened only to be looked at (O_PATH): nothing is read,
// no device is opened, no FIFO waits and no link is followed.
func checkOnDisk(f file) error {
	at, err := os.OpenFile(f.Path, unix.O_PATH|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if errors.Is(err, fs.ErrNotExist) {
		return changedSinceListed(f.shownName())
	} else if err != nil {
		return err
	}
	defer at.Close()
	st, err := fstatx(at)
	if err != nil {
		return err
	}
	if !stillUnchanged(f.ID, statxID(st)) {
		return changedSinceListed(f.shownName())
	}
	return notKernelFS(f, at)
}

// kernelFS are the filesystem types (statfs f_type) whose files are the kernel's state or a
// device's, not data: reading one can block, act, or give what a process keeps to itself.
var kernelFS = map[int64]bool{
	unix.PROC_SUPER_MAGIC:    true,
	unix.SYSFS_MAGIC:         true,
	unix.CGROUP_SUPER_MAGIC:  true,
	unix.CGROUP2_SUPER_MAGIC: true,
	unix.DEBUGFS_MAGIC:       true,
	unix.TRACEFS_MAGIC:       true,
	unix.SECURITYFS_MAGIC:    true,
	unix.BPF_FS_MAGIC:        true,
	unix.PSTOREFS_MAGIC:      true,
	unix.BINFMTFS_MAGIC:      true,
	unix.DEVPTS_SUPER_MAGIC:  true,
	0x62656570:               true, // CONFIGFS_MAGIC
	0x19800202:               true, // MQUEUE_MAGIC
	0x65735543:               true, // FUSE_CTL_SUPER_MAGIC (/sys/fs/fuse/connections)
	0xde5e81e4:               true, // EFIVARFS_MAGIC
	0xf97cff8c:               true, // SELINUX_MAGIC
}

// realPathOf is the path the open file f is at now, for a message and for telling /dev; ""
// when the kernel cannot say.
func realPathOf(f *os.File) string {
	p, err := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", f.Fd()))
	if err != nil || !filepath.IsAbs(p) {
		return ""
	}
	return p
}

// notKernelFS refuses the entry f when at, it or what it leads to, is on a filesystem of
// kernelFS, or below /dev, whose own can say it is a tmpfs; /dev/shm holds files.
func notKernelFS(f file, at *os.File) error {
	t, err := fsType(at)
	if err != nil {
		return fmt.Errorf("cannot tell the filesystem of %s: %w", f.shownName(), err)
	}
	p := realPathOf(at)
	if p == "" {
		return fmt.Errorf("cannot tell where %s is", f.shownName())
	}
	if kernelFS[t] || insideDir(p, "/dev") && !insideDir(p, "/dev/shm") {
		return fmt.Errorf("a file of the kernel or a device's (/proc, /sys, /dev) cannot be dragged: %s", f.shownName())
	}
	return nil
}

// openBeneath opens what name, a path below the open folder dirfd, leads to, only to look at
// it, and only if no step on the way leaves the folder: no "..", absolute link or magic link
// of procfs out of it, even one that comes back. A variable for the tests.
var openBeneath = func(dirfd int, name string) (int, error) {
	how := unix.OpenHow{Flags: unix.O_PATH | unix.O_CLOEXEC, Resolve: unix.RESOLVE_BENEATH | unix.RESOLVE_NO_MAGICLINKS}
	var fd int
	err := ignoringEINTR(func() (err error) {
		fd, err = unix.Openat2(dirfd, name, &how)
		return err
	})
	return fd, err
}

// linkInside is where the link f leads, as a path below folder, the folder listed or
// searched, which is at top; an error unless every step of the way there stays below it
// (openBeneath), or if it is another kind of file than listed. So where the link leads does
// not depend on who follows it (their working directory, their /proc/self), nor on any
// folder outside this one.
func linkInside(f file, folder *dirHandle, top string) (string, error) {
	label := dragLabel(f.shownName())
	name, err := filepath.Rel(folder.path(), f.Path)
	if err != nil {
		return "", err
	}
	fd, err := openBeneath(folder.fd(), name)
	switch {
	case errors.Is(err, unix.ENOSYS):
		return "", fmt.Errorf("links cannot be checked on this kernel, so %s cannot be dragged", label)
	case errors.Is(err, unix.EXDEV):
		return "", fmt.Errorf("a link that is absolute or leaves this folder cannot be dragged: %s → %s", label, dragLabel(f.LinkTarget))
	case errors.Is(err, fs.ErrNotExist):
		return "", fmt.Errorf("a link that leads nowhere now: %s", label)
	case err != nil:
		return "", fmt.Errorf("cannot check where the link %s leads: %w", label, err)
	}
	at := os.NewFile(uintptr(fd), f.Path)
	defer at.Close()
	st, err := fstatx(at)
	if err != nil {
		return "", fmt.Errorf("cannot check where the link %s leads: %w", label, err)
	}
	mode := statxMode(st.Mode)
	switch {
	case !mode.IsDir() && !mode.IsRegular():
		return "", fmt.Errorf("a link to neither a file nor a folder: %s", label)
	case mode.IsDir() != f.IsDir:
		return "", fmt.Errorf("what the link %s leads to changed since it was listed; reload and try again", label)
	}
	if err := notKernelFS(f, at); err != nil {
		return "", err
	}
	to := realPathOf(at)
	if top == "" || !insideDir(to, top) { // Only for the note: moved in between
		return "", fmt.Errorf("cannot tell where the link %s leads", label)
	}
	return filepath.Rel(top, to)
}

// dragLinksNamed is how many links the note names, and dragLabelWidth the cells it gives
// each name and target.
const (
	dragLinksNamed = 3
	dragLabelWidth = 30
)

// dragLabel is a name or a target as the note writes it.
func dragLabel(name string) string { return truncateMiddle(safeText(name), dragLabelWidth) }

// linksNote names the links dragged, each "name → target", the first ones of many.
func linksNote(links []string) string {
	switch n := len(links); {
	case n == 0:
		return ""
	case n == 1:
		return "Link: " + links[0]
	case n > dragLinksNamed:
		return fmt.Sprintf("Links: %s and %d more", strings.Join(links[:dragLinksNamed], ", "), n-dragLinksNamed)
	}
	return "Links: " + strings.Join(links, ", ")
}

// dragAskMsg asks what a drag from cell (col, row) takes. answer gets it, once, on the
// loop's goroutine or a command's; ctx ends when nobody waits for it any more.
type dragAskMsg struct {
	ctx      context.Context
	col, row int
	answer   func(paths []string, note string, err error)
}

// apply decides on the model as it is, after every message sent before, and leaves it as it
// is; the command returned looks at the files and answers.
func (msg dragAskMsg) apply(m *model) tea.Cmd {
	if msg.ctx.Err() != nil {
		return nil
	}
	plan, err := m.dragAt(msg.col, msg.row)
	if err != nil {
		msg.answer(nil, "", dragFailed(err))
		return nil
	}
	return func() tea.Msg {
		paths, note, err := plan.check(msg.ctx)
		if err != nil {
			msg.answer(nil, "", dragFailed(err))
			return nil
		}
		msg.answer(paths, safeText(note), nil)
		return nil
	}
}

// dragTriedMsg is Session.DragTried on the loop's goroutine: the press Twin handled last
// became a drag attempt in the host's window.
type dragTriedMsg struct{}

// apply marks the click as one a drag was tried from, whatever becomes of the drag: the
// click that follows is never the second of a double click on it, so a drag that did not
// start (refused, let go, the window system busy) and is tried again at once opens nothing
// and runs nothing. The press stays one to drag from: the ask comes after this.
func (dragTriedMsg) apply(m *model) tea.Cmd {
	if !m.lastClick.at.IsZero() {
		m.lastClick.tried = true
	}
	return nil
}

// dragStartedMsg is Session.DragStarted on the loop's goroutine: the host's drag of the last
// answer has begun.
type dragStartedMsg struct{}

// apply forgets the click the drag came from, as a key press does (update.go): the window
// system took the pointer with the button down, so that click is over, a click that follows
// is no double click of it, and no drag is taken from it again.
func (dragStartedMsg) apply(m *model) tea.Cmd {
	m.lastClick = clickMemo{}
	return nil
}

// sessionNoticeMsg is Session.Notify on the loop's goroutine.
type sessionNoticeMsg struct{ text string }

func (msg sessionNoticeMsg) apply(m *model) tea.Cmd {
	if msg.text == "" {
		return nil
	}
	return m.notify(msg.text) // The status bar draws it through safeText
}
