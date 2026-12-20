package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os/user"
	"path/filepath"
	"slices"
	"strconv"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// Permissions and owner (palette only): chmod and chown of the targets of the active pane,
// and optionally of everything inside the folders among them.
//
// Plan. The dialog (modal_chmod.go, modal_chown.go) builds the change; checkChmod and
// checkChown, pure, refuse what can never be changed before anything is touched: "..",
// and for chmod a symlink, which has no permissions of its own (changing what it points to
// could change a file anywhere). A change of the mode is a set of bits to set and a set to
// clear (modeBits), one for files and one for folders, so "x on folders only" (chmod's +X)
// is a change of the folders' bits; the bits it does not name stay as they are. A change of
// the owner names a user, a group or both, by name or number; the names are looked up in
// the job (resolveOwner), never in Update.
//
// Execute. A job (changeAttrs) opens the pane's folder only if it is still the one listed
// (listedDir), and each target is checked to be the entry listed (stillUnchanged) right
// before it is changed. Every entry is opened relative to its folder's descriptor with
// O_PATH|O_NOFOLLOW and changed through that descriptor (fchmodat2 or /proc/self/fd for
// the mode, fchownat AT_EMPTY_PATH for the owner): what is changed is what was looked at,
// never what a symlink swapped in leads to. A recursive change walks the tree by
// descriptor (fdwalk.go): a folder is entered with openChild (no symlink followed, refused
// if it is not the folder just looked at), a symlink inside is left alone by chmod and
// changed itself by chown, an entry on another mount than the target is skipped and
// reported, and past fdDepth folders the walk closes the folders above it. A folder is
// changed after its entries, so that a mode that takes away the right to enter it does
// not stop the walk halfway; the bits a chmod sets are set before the walk goes in
// (prepare), so a folder it makes readable or searchable is walked.
//
// What a failed or cancelled job leaves: every file has either its old attributes or the
// new ones (one chmod or chown per entry); a folder whose walk did not end has its old
// mode or, when the change sets bits, those bits set and the ones it clears not cleared
// yet (see prepare). Entries already
// changed stay changed; a target whose tree was changed in part is named in the cancel
// line. Each target that failed is one line of the error, naming the first entry inside
// that failed and how many more did. There is no undo: the old attributes, which may
// differ entry by entry, are not kept.

// The bits of a mode a chmod sets or clears: permissions, setuid, setgid and sticky.
const modeMask = 0o7777

// modeBits is a change of a mode: the bits to set and the bits to clear; the others stay.
type modeBits struct{ set, clear uint32 }

// apply returns mode changed by b.
func (b modeBits) apply(mode uint32) uint32 { return (mode&^b.clear | b.set) & modeMask }

// none reports whether b changes nothing.
func (b modeBits) none() bool { return b.set == 0 && b.clear == 0 }

// modeChange is what a chmod does: files to files (and anything that is not a folder),
// dirs to folders. Without recursive, both are the same.
type modeChange struct {
	files, dirs modeBits
	recursive   bool
}

// newMode returns the mode an entry with mode, a folder if isDir, gets.
func (c modeChange) newMode(mode uint32, isDir bool) uint32 {
	if isDir {
		return c.dirs.apply(mode)
	}
	return c.files.apply(mode)
}

// none reports whether c changes nothing at all.
func (c modeChange) none() bool { return c.files.none() && c.dirs.none() }

// unixMode is the mode bits of m as chmod takes them.
func unixMode(m fs.FileMode) uint32 {
	bits := uint32(m.Perm())
	if m&fs.ModeSetuid != 0 {
		bits |= unix.S_ISUID
	}
	if m&fs.ModeSetgid != 0 {
		bits |= unix.S_ISGID
	}
	if m&fs.ModeSticky != 0 {
		bits |= unix.S_ISVTX
	}
	return bits
}

// errLinkMode refuses a chmod of a symlink.
var errLinkMode = errors.New("is a link, which has no permissions of its own; change what it points to in its own folder")

// checkChmod returns an error unless every one of files may have its permissions changed,
// by what is known without looking at the disk.
func checkChmod(files []file) error {
	if len(files) == 0 {
		return errors.New("permissions: nothing to change")
	}
	for _, f := range files {
		switch {
		case f.IsParent:
			return fmt.Errorf("permissions: %s is the parent entry, which is never a target", f.Name)
		case f.IsSymlink:
			return fmt.Errorf("permissions: %s %w", f.Name, errLinkMode)
		}
	}
	return nil
}

// checkChown returns an error unless every one of files may have its owner changed.
func checkChown(files []file) error {
	if len(files) == 0 {
		return errors.New("owner: nothing to change")
	}
	for _, f := range files {
		if f.IsParent {
			return fmt.Errorf("owner: %s is the parent entry, which is never a target", f.Name)
		}
	}
	return nil
}

// canRecurse reports whether any of files is a folder, not a link to one: a recursive
// change has something to go into.
func canRecurse(files []file) bool {
	return slices.ContainsFunc(files, func(f file) bool { return f.IsDir && !f.IsSymlink })
}

// The lookups of resolveOwner. Tests replace them, so that they do not depend on the
// machine's users.
var (
	lookupUserID = func(name string) (string, error) {
		u, err := user.Lookup(name)
		if err != nil {
			return "", err
		}
		return u.Uid, nil
	}
	lookupGroupID = func(name string) (string, error) {
		g, err := user.LookupGroup(name)
		if err != nil {
			return "", err
		}
		return g.Gid, nil
	}
)

// ownerChange is what a chown does: the new uid and gid, -1 to keep one as it is.
type ownerChange struct{ uid, gid int }

// resolveOwner returns the change to the user and group named, each by name or by number,
// "" to keep it. A number is taken as it is, as chown takes one; a name must be known.
// It does I/O (the user database): call it in a job.
func resolveOwner(userName, groupName string) (ownerChange, error) {
	if userName == "" && groupName == "" {
		return ownerChange{}, errors.New("owner: give a user, a group or both")
	}
	uid, err := resolveID(userName, "user", lookupUserID)
	if err != nil {
		return ownerChange{}, err
	}
	gid, err := resolveID(groupName, "group", lookupGroupID)
	if err != nil {
		return ownerChange{}, err
	}
	return ownerChange{uid: uid, gid: gid}, nil
}

// resolveID is the id of name, a what ("user"), by number or through lookup; -1 for "".
func resolveID(name, what string, lookup func(string) (string, error)) (int, error) {
	if name == "" {
		return -1, nil
	}
	if n, err := strconv.ParseUint(name, 10, 32); err == nil {
		if n == 1<<32-1 { // (uid_t)-1 means "unchanged" to chown(2)
			return 0, fmt.Errorf("owner: %s is not a %s id", name, what)
		}
		return int(n), nil
	}
	id, err := lookup(name)
	var noUser user.UnknownUserError
	var noGroup user.UnknownGroupError
	switch {
	case errors.As(err, &noUser) || errors.As(err, &noGroup):
		return 0, fmt.Errorf("owner: there is no %s called %s", what, name)
	case err != nil:
		return 0, fmt.Errorf("owner: looking up the %s %s: %w", what, name, err)
	}
	n, err := strconv.ParseUint(id, 10, 32)
	if err != nil || n == 1<<32-1 {
		return 0, fmt.Errorf("owner: the %s %s has the id %s, which is not a number", what, name, id)
	}
	return int(n), nil
}

// attrOp is a change of attributes of an entry: chmod or chown.
type attrOp interface {
	// change changes the entry open as fd (O_PATH, or a folder's descriptor), which was st
	// when it was opened; changed reports whether it had to.
	change(fd int, st *unix.Statx_t) (changed bool, err error)
	// links reports whether a symlink inside a tree is changed itself (chown) or left as it
	// is (chmod: a link has no mode of its own).
	links() bool
	// prepare makes the part of the change that only adds to the folder open as fd, which
	// was st, before the walk goes into it: the bits a chmod sets (old|new), so that a
	// folder it makes readable or searchable can be walked; the bits it clears wait until
	// the folder is done (change), so that taking away r or x does not stop the walk.
	prepare(fd int, st *unix.Statx_t) error
}

// chmodOp is the chmod of a modeChange.
type chmodOp struct{ c modeChange }

func (o chmodOp) links() bool { return false }

func (o chmodOp) change(fd int, st *unix.Statx_t) (bool, error) {
	old := uint32(st.Mode) & modeMask
	mode := o.c.newMode(old, st.Mode&unix.S_IFMT == unix.S_IFDIR)
	if mode == old {
		return false, nil
	}
	if err := chmodFd(fd, mode); err != nil {
		return false, plainPerm(err, "only its owner or root can change its permissions")
	}
	return true, nil
}

func (o chmodOp) prepare(fd int, st *unix.Statx_t) error {
	old := uint32(st.Mode) & modeMask
	mode := old | o.c.newMode(old, true)
	if mode == old {
		return nil
	}
	if err := chmodFd(fd, mode); err != nil {
		return plainPerm(err, "only its owner or root can change its permissions")
	}
	return nil
}

// chmodFd sets the mode of the file open as fd, which may be an O_PATH descriptor:
// fchmodat2 with AT_EMPTY_PATH (Linux 6.6), else through /proc/self/fd, which leads to
// the file open and to nothing else, as glibc does.
func chmodFd(fd int, mode uint32) error {
	err := ignoringEINTR(func() error { return unix.Fchmodat(fd, "", mode, unix.AT_EMPTY_PATH) })
	if errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EINVAL) {
		err = chmodProc(fd, mode)
	}
	return err
}

// chmodProc sets the mode of the file open as fd through /proc/self/fd.
func chmodProc(fd int, mode uint32) error {
	return ignoringEINTR(func() error {
		return unix.Fchmodat(unix.AT_FDCWD, "/proc/self/fd/"+strconv.Itoa(fd), mode, 0)
	})
}

// chownOp is the chown of an ownerChange.
type chownOp struct{ o ownerChange }

func (o chownOp) links() bool { return true }

func (o chownOp) prepare(int, *unix.Statx_t) error { return nil }

func (o chownOp) change(fd int, st *unix.Statx_t) (bool, error) {
	if (o.o.uid < 0 || uint32(o.o.uid) == st.Uid) && (o.o.gid < 0 || uint32(o.o.gid) == st.Gid) {
		return false, nil
	}
	err := ignoringEINTR(func() error { return unix.Fchownat(fd, "", o.o.uid, o.o.gid, unix.AT_EMPTY_PATH) })
	if err != nil {
		return false, plainPerm(err, "only root can give a file to another user, and its owner can only give it to a group they are in")
	}
	return true, nil
}

// plainPerm says why when err is EPERM.
func plainPerm(err error, why string) error {
	if errors.Is(err, unix.EPERM) {
		return fmt.Errorf("%w (%s)", err, why)
	}
	return err
}

// openPathIn opens the entry name of the folder d as O_PATH without following a symlink,
// and returns its descriptor with what it is: a symlink is the link itself.
func openPathIn(d *dirHandle, name string) (int, *unix.Statx_t, error) {
	var fd int
	err := ignoringEINTR(func() (err error) {
		fd, err = unix.Openat(d.fd(), name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		return err
	})
	if err != nil {
		return -1, nil, &fs.PathError{Op: "open", Path: d.join(name), Err: err}
	}
	st, err := statxAt(fd, "")
	if err != nil {
		unix.Close(fd)
		return -1, nil, &fs.PathError{Op: "statx", Path: d.join(name), Err: err}
	}
	return fd, st, nil
}

// attrWalk changes one target, and with recursive everything inside it: see the top of
// the file.
type attrWalk struct {
	ctx       context.Context
	prog      progress
	op        attrOp
	recursive bool
	changed   int   // Entries changed so far
	first     error // The first failure, naming its entry
	failed    int   // Entries that failed
	cancelled bool
}

// fail notes err, about the entry rel (relative to the folder of the target, "" for the
// target itself, whose name the caller gives).
func (w *attrWalk) fail(rel string, err error) {
	w.failed++
	if w.first == nil {
		w.first = pathErr(rel, err)
	}
}

// entry changes the entry name of the folder d, and if it is a folder and the walk is
// recursive everything inside it. rel names it in errors, relative to the target ("" for
// the target itself), path is it relative to the target's folder, for progress. want is what the target was looked at
// as (nil inside the tree, where what is there is what is changed); root is the target's
// mount, nil for the target itself; depth is 1 for the target.
func (w *attrWalk) entry(d *dirHandle, name, rel, path string, want *unix.Statx_t, root *mountKey, depth int) {
	if w.prog.wait(w.ctx) != nil {
		w.cancelled = true
		return
	}
	w.prog.current(path)
	fd, st, err := openPathIn(d, name)
	if err != nil {
		w.fail(rel, err)
		return
	}
	closeFd := func() {
		if fd >= 0 {
			unix.Close(fd)
			fd = -1
		}
	}
	defer closeFd()
	if want != nil && statxKey(st) != statxKey(want) {
		w.fail(rel, fmt.Errorf("it %w", errSwapped))
		return
	}
	mount, err := mountOf(fd, "")
	if err != nil {
		w.fail(rel, err)
		return
	}
	if root == nil {
		root = &mount
	} else if otherMount(rel, *root, mount) != nil {
		w.failed++
		if w.first == nil {
			w.first = fmt.Errorf("%s %w; skipped", rel, errMountPoint)
		}
		return
	}
	mode := statxMode(st.Mode)
	if mode&fs.ModeSymlink != 0 && !w.op.links() {
		if depth == 1 {
			w.fail(rel, errLinkMode) // checkChmod refused it already; a link swapped in since
		}
		return // A link inside a tree: chmod -R leaves it too
	}
	if !mode.IsDir() || !w.recursive {
		w.change(fd, st, rel)
		return
	}
	if depth == 1 { // A target that is a mount point: alone, never with its whole filesystem
		parent, err := mountOf(d.fd(), "")
		if err != nil {
			w.fail(rel, err)
			return
		}
		if otherMount(name, parent, mount) != nil {
			w.fail(rel, fmt.Errorf("%s %w; not changed: change it alone, without Recursive", name, errMountPoint))
			return
		}
	}
	// What the change adds, first: a folder made readable and searchable is then walked.
	if err := w.op.prepare(fd, st); err != nil {
		w.fail(rel, err)
		return
	}
	dir, _, err := d.openChild(name, st)
	closeFd() // A folder keeps one descriptor open on the way down: its own
	if err != nil {
		w.fail(rel, err)
		return
	}
	defer dir.close()
	names, err := dir.readNames()
	if err != nil {
		w.fail(rel, err)
	}
	back := descend(depth, d) // Deep in the tree, the folders above are closed meanwhile
	for _, n := range names {
		if w.cancelled || dir.err != nil {
			break
		}
		w.entry(dir, n, filepath.Join(rel, n), filepath.Join(path, n), nil, root, depth+1)
	}
	switch {
	case dir.err != nil:
		w.fail(rel, dir.err)
	case !w.cancelled:
		w.change(dir.fd(), st, rel) // Last, so that taking away its x or r did not stop the walk
	}
	if err := back(); err != nil {
		w.fail(rel, err) // The folder above could not be opened again: the walk stops there
	}
}

// change changes the entry open as fd, which was st.
func (w *attrWalk) change(fd int, st *unix.Statx_t, rel string) {
	changed, err := w.op.change(fd, st)
	if err != nil {
		w.fail(rel, err)
	} else if changed {
		w.changed++
	}
}

// attrsDoneMsg is the result of a chmod or chown job.
type attrsDoneMsg struct {
	source Source
	dir    string // The folder of the targets
	dirID  fileID
	what   string // "Permissions", "Owner"
	done   int    // Targets that went through whole
	total  int
	// changed is how many entries were changed: 0 when all were already as asked.
	changed int
	name    string // The target's name when there was one
	err     error  // One line per target that failed, or the cancel
}

// apply reports the targets that failed, says how many went through, and reloads every
// pane on the folder or inside it.
func (msg attrsDoneMsg) apply(m *model) tea.Cmd {
	cmds := []tea.Cmd{m.reportError(msg.err)}
	switch {
	case msg.done == 0:
	case msg.changed == 0: // Whether or not other targets failed
		cmds = append(cmds, m.notify(fmt.Sprintf("%s: already as asked, nothing changed", msg.what)))
	case msg.total == 1 && msg.name != "":
		cmds = append(cmds, m.notify(fmt.Sprintf("%s changed: %s", msg.what, msg.name)))
	case msg.done == msg.total:
		cmds = append(cmds, m.notify(fmt.Sprintf("%s changed: %d items", msg.what, msg.done)))
	default:
		cmds = append(cmds, m.notify(fmt.Sprintf("%s changed: %d of %d items", msg.what, msg.done, msg.total)))
	}
	showing := m.panesShowing(msg.source, msg.dir, msg.dirID)
	for _, p := range m.panes() {
		if slices.Contains(showing, p) || (p.source == msg.source && within(p.path, msg.dir)) {
			cmds = append(cmds, p.refreshCmd(""))
		}
	}
	return tea.Batch(cmds...)
}

// changeAttrs changes files, entries of the local folder dir that the pane listed as
// dirID, by op, and with recursive everything inside the folders among them, as a job: it
// reports to prog and stops at the next entry once ctx is cancelled or while the job is
// paused. verb names it in errors ("chmod"). See the top of the file.
func changeAttrs(ctx context.Context, verb string, src Source, dir string, dirID fileID, files []file, op attrOp, recursive bool, prog progress) (done int, err error) {
	done, _, err = changeAttrsCounted(ctx, verb, src, dir, dirID, files, op, recursive, prog)
	return done, err
}

// changeAttrsCounted is changeAttrs, which also returns how many entries it changed.
func changeAttrsCounted(ctx context.Context, verb string, src Source, dir string, dirID fileID, files []file, op attrOp, recursive bool, prog progress) (done, changed int, err error) {
	if err := localOnly(verb, src); err != nil {
		return 0, 0, err
	}
	top, err := listedDir(dir, dirID)
	if err != nil {
		return 0, 0, fmt.Errorf("%s: %w", verb, err)
	}
	defer top.close()
	prog.start(0, int64(len(files)))
	var errs []error
	for i, f := range files {
		if f.IsParent {
			continue // Never through ".."; refused before
		}
		if prog.wait(ctx) != nil {
			errs = append(errs, cancelLine("%s cancelled: %d of %d items not changed", verb, len(files)-i, len(files)))
			break
		}
		st, err := statIn(top, f.Name)
		if errors.Is(err, fs.ErrNotExist) {
			errs = append(errs, fmt.Errorf("%s %s: it is gone", verb, f.Name))
			continue
		} else if err != nil {
			errs = append(errs, fmt.Errorf("%s %s: %w", verb, f.Name, err))
			continue
		}
		if f.ID.known() && !stillUnchanged(f.ID, statxID(st)) {
			errs = append(errs, fmt.Errorf("%s %s: it changed since it was listed; reload and try again", verb, f.Name))
			continue
		}
		w := attrWalk{ctx: ctx, prog: prog, op: op, recursive: recursive}
		w.entry(top, f.Name, "", f.Name, st, nil, 1)
		changed += w.changed
		if w.cancelled {
			if w.changed > 0 {
				errs = append(errs, cancelLine("%s cancelled: %s was changed in part; %d of %d items not changed", verb, f.Name, len(files)-i, len(files)))
			} else {
				errs = append(errs, cancelLine("%s cancelled: %d of %d items not changed", verb, len(files)-i, len(files)))
			}
			break
		}
		if w.first != nil {
			more := ""
			if w.failed > 1 {
				more = fmt.Sprintf(" (and %d more inside)", w.failed-1)
			}
			errs = append(errs, fmt.Errorf("%s %s: %w%s", verb, f.Name, w.first, more))
			continue
		}
		done++
		prog.addFiles(1)
	}
	return done, changed, errors.Join(errs...)
}

// attrsJob is the job that changes files, entries of dir of src listed as dirID, by the
// op that makeOp returns; it runs in the job, so that a chown looks its names up there.
func attrsJob(kind jobKind, what, verb string, src Source, dir string, dirID fileID, files []file, makeOp func() (attrOp, error), recursive bool) jobSpec {
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	name := ""
	if len(files) == 1 {
		name = files[0].Name
	}
	doneMsg := func(done, changed int, err error) attrsDoneMsg {
		return attrsDoneMsg{source: src, dir: dir, dirID: dirID, what: what, done: done, total: len(files), changed: changed, name: name, err: err}
	}
	title := fmt.Sprintf("%s of %s in %s", what, countItems(files), dir)
	if recursive {
		title = fmt.Sprintf("%s of %s and everything inside, in %s", what, countItems(files), dir)
	}
	return jobSpec{
		kind:  kind,
		title: title,
		dest:  dir,
		paths: paths,
		work: func(ctx context.Context, prog progress) (result, error) {
			op, err := makeOp()
			if err != nil {
				return doneMsg(0, 0, err), err
			}
			done, changed, err := changeAttrsCounted(ctx, verb, src, dir, dirID, files, op, recursive, prog)
			return doneMsg(done, changed, err), err
		},
		skipped: func(err error) result { return doneMsg(0, 0, err) },
	}
}

// chmodJob is the job that changes the permissions of files, entries of dir of src.
func chmodJob(src Source, dir string, dirID fileID, files []file, c modeChange) jobSpec {
	op := func() (attrOp, error) { return chmodOp{c}, nil }
	return attrsJob(jobChmod, "Permissions", "chmod", src, dir, dirID, files, op, c.recursive)
}

// chownJob is the job that changes the owner of files, entries of dir of src, to the user
// and group named ("" keeps one), looked up in the job.
func chownJob(src Source, dir string, dirID fileID, files []file, userName, groupName string, recursive bool) jobSpec {
	op := func() (attrOp, error) {
		o, err := resolveOwner(userName, groupName)
		return chownOp{o}, err
	}
	return attrsJob(jobChown, "Owner", "chown", src, dir, dirID, files, op, recursive)
}

// chmodTargets is the Permissions action: it opens the dialog for the targets of the
// active pane.
func (m *model) chmodTargets() tea.Cmd {
	if cmd, held := m.pluginHeld(); held { // A plugin just moved what it would act on
		return cmd
	}
	p := m.activePane()
	if err := localOnly("Permissions", p.source); err != nil {
		return m.reportError(err)
	}
	if err := p.checkSelection("Permissions"); err != nil {
		return m.reportError(err)
	}
	files := p.targets()
	if err := checkChmod(files); err != nil {
		return m.reportError(err)
	}
	m.openModal(newChmodModal(p, files))
	return nil
}

// chownTargets is the Owner action: it opens the dialog for the targets of the active
// pane.
func (m *model) chownTargets() tea.Cmd {
	if cmd, held := m.pluginHeld(); held { // A plugin just moved what it would act on
		return cmd
	}
	p := m.activePane()
	if err := localOnly("Owner", p.source); err != nil {
		return m.reportError(err)
	}
	if err := p.checkSelection("Owner"); err != nil {
		return m.reportError(err)
	}
	files := p.targets()
	if err := checkChown(files); err != nil {
		return m.reportError(err)
	}
	m.openModal(newChownModal(p, files))
	return nil
}
