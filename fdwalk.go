package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Walking a tree by file descriptor.
//
// Another local user who may write into a tree can swap a folder in it for a symlink, or
// for another folder, at any instant. A walk that joined paths from a folder's path would
// then read, write or remove the entries of wherever the link points, outside the tree.
// So every walk inside a tree goes by descriptor: the copy and the move (copy.go,
// copy_follow.go: reading the source, writing the destination, merging, the removal of the
// sources of a move across filesystems and the rollback of its copies), the sizes of a
// batch (treeSize, followedSize), delete (delete.go) and the trash browser's delete, which
// uses delete's walk.
//
//   - The top of a walk, a folder the user chose (the folder of the items, the
//     destination), is opened by its path, symlinks on the way followed, as the user sees
//     it (openTop). Everything below is opened relative to its folder's descriptor without
//     following a symlink (openat O_NOFOLLOW|O_DIRECTORY, openChild) and refused unless it
//     is the device and inode that was looked at a moment before (fstatat
//     AT_SYMLINK_NOFOLLOW). A folder swapped for a symlink is never entered (ELOOP,
//     ENOTDIR), one swapped for another folder is refused (errSwapped).
//   - Entries are looked at, opened, created, renamed and removed relative to the descriptor
//     of their folder (fstatat, openat, mkdirat, symlinkat, renameat2, unlinkat), never by a
//     path. So whatever is swapped, what is read, written or removed is an entry of a folder
//     of the tree: one swapped inside a folder is still that folder's entry.
//   - What is done later in a folder no longer held open (the sources of a move across
//     filesystems are removed at the end of the batch, a rollback removes copies) reopens
//     it from the top the same way, a dirNode at a time (dirOpener), and refuses it unless
//     every folder on the way is still the device and inode it was when it was walked
//     (errFolderReplaced). The entry itself is then checked and removed relative to that
//     same descriptor.
//   - Paths are still built, for messages and for the records the caller keeps (placedItem,
//     the pane's reload, the error lines), never to be opened again.
//
// What still goes by path: the top of each walk, as the user chose it; and a symlink
// followed with symlinks = "follow", which is resolved by path, after which what is there
// is opened without following and checked to be what the link led to from its own folder's
// descriptor (see copy_follow.go).
//
// Depth. A walk holds its folders open on the way down. Past fdDepth folders deep it closes
// the folders above the one it enters (descend) and opens them again, from the top and
// checked like any reopening, once that folder is done: however deep a tree, a walk holds
// a bounded number of descriptors, so a tree a few hundred folders deep still goes through
// under a low limit of open files. dirOpener keeps to the same bound.

// fdDepth is how many folders deep a walk keeps every folder above it open; past it, it
// keeps only the folder it is in (see the top of the file).
const fdDepth = 16

// dirNode is a folder of a walk as it was opened: by its name in its parent, or for a top
// by its path; and its device and inode, which reopening it checks.
type dirNode struct {
	parent *dirNode
	name   string
	key    fileKey
}

// path is the path the folder was reached by, for messages.
func (n *dirNode) path() string {
	if n.parent == nil {
		return n.name
	}
	return filepath.Join(n.parent.path(), n.name)
}

// dirHandle is an open folder of a walk: its descriptor, where it is in the walk (node) and
// the path it was reached by (label), for messages only. Entries are looked at, made and
// removed with the *at calls on fd(); a handle only opens what is below it (openChild,
// openFile) and reads its names (readNames). A walk past fdDepth closes it for a while
// (suspend) and opens it again (resume); err is why that failed, and then fd() is -1, so
// that every call on it fails rather than act elsewhere.
type dirHandle struct {
	f     *os.File // nil while suspended
	node  *dirNode
	label string
	err   error
}

// fd is the folder's descriptor; -1 while it is not open.
func (d *dirHandle) fd() int {
	if d.f == nil {
		return -1
	}
	return int(d.f.Fd())
}

func (d *dirHandle) path() string            { return d.label }
func (d *dirHandle) join(name string) string { return filepath.Join(d.label, name) }

// close closes the folder, if it is open.
func (d *dirHandle) close() {
	if d.f != nil {
		d.f.Close()
		d.f = nil
	}
}

// errSwapped is an entry that is no longer what the walk looked at a moment before: a
// symlink now, or another file. Callers say which side it was on (errSourceChanged,
// errDestChanged).
var errSwapped = errors.New("replaced while it was being worked on")

// errFolderReplaced is a folder reopened later that is not the one walked any more, or a
// folder on the way to it.
var errFolderReplaced = errors.New("is not the folder it was when the batch went through it")

// openDirNamed opens the directory name relative to dirfd, through a symlink only if follow,
// as an *os.File named label.
func openDirNamed(dirfd int, name string, follow bool, label string) (*os.File, error) {
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
	if !follow {
		flags |= unix.O_NOFOLLOW
	}
	var fd int
	err := ignoringEINTR(func() (err error) {
		fd, err = unix.Openat(dirfd, name, flags, 0)
		return err
	})
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), label), nil
}

// openDir opens the directory name relative to the descriptor dirfd; through a symlink
// only if follow.
func openDir(dirfd int, name string, follow bool) (*os.File, error) {
	return openDirNamed(dirfd, name, follow, name)
}

// handleOf makes f, a folder just opened, a handle of node, if it is the folder (device and
// inode) want, when want is not nil; errSwapped and f closed if not.
func handleOf(f *os.File, parent *dirNode, name string, want *unix.Statx_t) (*dirHandle, *unix.Statx_t, error) {
	st, err := fstatx(f)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if want != nil && statxKey(st) != statxKey(want) {
		f.Close()
		return nil, nil, errSwapped
	}
	node := &dirNode{parent: parent, name: name, key: statxKey(st)}
	return &dirHandle{f: f, node: node, label: f.Name()}, st, nil
}

// openTop opens the folder at path, symlinks on the way followed, as the top of a walk.
func openTop(path string) (*dirHandle, *unix.Statx_t, error) {
	f, err := openDirNamed(unix.AT_FDCWD, path, true, path)
	if err != nil {
		return nil, nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return handleOf(f, nil, path, nil)
}

// openExact opens the folder at path, symlinks on the way followed but not one at path
// itself, as the top of a walk, only if it is want (device and inode): errSwapped if not.
func openExact(path string, want *unix.Statx_t) (*dirHandle, *unix.Statx_t, error) {
	f, err := openDirNamed(unix.AT_FDCWD, path, false, path)
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return nil, nil, errSwapped
	} else if err != nil {
		return nil, nil, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	return handleOf(f, nil, path, want)
}

// openChild opens the folder name of d without following a symlink, and returns it with
// what it is (fstat). If want is not nil, it must be that file (device and inode). A
// symlink or another file there now is errSwapped.
func (d *dirHandle) openChild(name string, want *unix.Statx_t) (*dirHandle, *unix.Statx_t, error) {
	f, err := openDirNamed(d.fd(), name, false, d.join(name))
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return nil, nil, errSwapped
	} else if err != nil {
		return nil, nil, &fs.PathError{Op: "open", Path: d.join(name), Err: err}
	}
	return handleOf(f, d.node, name, want)
}

// openFile opens the entry name of d for reading, without following a symlink and without
// blocking on a FIFO, only if it is want (device and inode), and returns it with what it
// is (fstat). A symlink or another file there now is errSwapped.
func (d *dirHandle) openFile(name string, want *unix.Statx_t) (*os.File, *unix.Statx_t, error) {
	var fd int
	err := ignoringEINTR(func() (err error) {
		fd, err = unix.Openat(d.fd(), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		return err
	})
	if errors.Is(err, unix.ELOOP) {
		return nil, nil, errSwapped
	} else if err != nil {
		return nil, nil, &fs.PathError{Op: "open", Path: d.join(name), Err: err}
	}
	f := os.NewFile(uintptr(fd), d.join(name))
	st, err := fstatx(f)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if statxKey(st) != statxKey(want) {
		f.Close()
		return nil, nil, errSwapped
	}
	return f, st, nil
}

// readNames returns the names in the folder d, sorted. It reads from the descriptor's
// offset, which it leaves at the end: call it once per handle, right after opening it.
func (d *dirHandle) readNames() ([]string, error) {
	if d.f == nil {
		return nil, d.suspendedErr()
	}
	names, err := d.f.Readdirnames(-1)
	if err != nil {
		return nil, err
	}
	slices.Sort(names)
	return names, nil
}

// suspendedErr is why a handle not open cannot be used.
func (d *dirHandle) suspendedErr() error {
	if d.err != nil {
		return d.err
	}
	return &fs.PathError{Op: "open", Path: d.label, Err: unix.EBADF}
}

// suspend closes the folder for a while; resume opens it again.
func (d *dirHandle) suspend() { d.close() }

// resume opens the folder d again after suspend, from the top and checked at every level
// (reopenNode), holding at most two other descriptors meanwhile. If it cannot, the handle
// stays closed and keeps the reason in err.
func (d *dirHandle) resume() error {
	if d.f != nil {
		return nil
	}
	f, err := reopenNode(d.node)
	if err != nil {
		d.err = err
		return err
	}
	d.f = f
	return nil
}

// descend is called by a walk entering a folder depth folders below its item (the item's
// own folder is 1), with the handles of the folder above it, which the walk keeps open. Past
// fdDepth it closes them while the folder is walked; the function it returns opens them
// again, and returns the first reason one could not be (its handle keeps it too).
func descend(depth int, above ...*dirHandle) (back func() error) {
	if depth <= fdDepth {
		return func() error { return nil }
	}
	var closed []*dirHandle
	for _, h := range above {
		if h != nil && h.f != nil {
			h.suspend()
			closed = append(closed, h)
		}
	}
	return func() error {
		var first error
		for _, h := range closed {
			if err := h.resume(); err != nil && first == nil {
				first = err
			}
		}
		return first
	}
}

// openNodeAt opens the folder node relative to the open folder parent (or by path, for a
// top), checked to be node's device and inode.
func openNodeAt(parent *os.File, node *dirNode) (*os.File, error) {
	var f *os.File
	var err error
	if node.parent == nil {
		f, err = openDirNamed(unix.AT_FDCWD, node.name, true, node.name)
	} else {
		f, err = openDirNamed(int(parent.Fd()), node.name, false, filepath.Join(parent.Name(), node.name))
	}
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return nil, fmt.Errorf("%s %w", node.path(), errFolderReplaced)
	} else if err != nil {
		return nil, &fs.PathError{Op: "open", Path: node.path(), Err: err}
	}
	st, err := fstatx(f)
	if err != nil {
		f.Close()
		return nil, err
	}
	if statxKey(st) != node.key {
		f.Close()
		return nil, fmt.Errorf("%s %w", node.path(), errFolderReplaced)
	}
	return f, nil
}

// reopenNode opens the folder n again from its top, every folder on the way checked
// (openNodeAt), holding at most two descriptors at a time.
func reopenNode(n *dirNode) (*os.File, error) {
	var chain []*dirNode
	for p := n; p != nil; p = p.parent {
		chain = append(chain, p)
	}
	var f *os.File
	for _, node := range slices.Backward(chain) {
		next, err := openNodeAt(f, node)
		if f != nil {
			f.Close()
		}
		if err != nil {
			return nil, err
		}
		f = next
	}
	return f, nil
}

// setMtime sets the modification time of the open file f, and leaves its access time
// (futimens: utimensat on the descriptor itself).
func setMtime(f *os.File, mtime time.Time) error {
	ts := [2]unix.Timespec{{Nsec: unix.UTIME_OMIT}, unix.NsecToTimespec(mtime.UnixNano())}
	rc, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = ignoringEINTR(func() error {
			_, _, errno := unix.Syscall6(unix.SYS_UTIMENSAT, fd, 0, uintptr(unsafe.Pointer(&ts[0])), 0, 0, 0)
			if errno != 0 {
				return errno
			}
			return nil
		})
	}); err != nil {
		return err
	}
	if serr != nil {
		return &fs.PathError{Op: "utimensat", Path: f.Name(), Err: serr}
	}
	return nil
}

// dirOpener reopens folders of a walk from their top (see the top of the file). It keeps
// the folders on the way to the last one reopened, to reopen the next one from where the
// two part, but only the first fdDepth of them and the last one: past that depth a folder
// on the way is reopened from the nearest one kept.
type dirOpener struct {
	open []*dirHandle // The chain of the last folder reopened; a nil f past fdDepth
}

// reopen opens the folder n again: its top by path, every folder below without following
// a symlink, each refused (errFolderReplaced) unless it is still the device and inode it
// was. The handle is the opener's, valid until the next reopen or close.
func (o *dirOpener) reopen(n *dirNode) (*dirHandle, error) {
	var chain []*dirNode
	for p := n; p != nil; p = p.parent {
		chain = append(chain, p)
	}
	slices.Reverse(chain)
	k := 0
	for k < len(o.open) && k < len(chain) && o.open[k].node == chain[k] {
		k++
	}
	for _, h := range o.open[k:] {
		h.close()
	}
	o.open = o.open[:k]
	if k > 0 && o.open[k-1].f == nil { // Closed on the way down: open it again first
		j := k - 1
		for j >= 0 && o.open[j].f == nil {
			j--
		}
		var from *os.File
		if j >= 0 {
			from = o.open[j].f
		}
		for i := j + 1; i < k; i++ {
			f, err := openNodeAt(from, o.open[i].node)
			if err != nil {
				o.truncate(i)
				return nil, err
			}
			if i > j+1 && i-1 >= fdDepth {
				o.open[i-1].close()
			}
			o.open[i].f, from = f, f
		}
	}
	for _, node := range chain[k:] {
		var parent *os.File
		if len(o.open) > 0 {
			parent = o.open[len(o.open)-1].f
		}
		f, err := openNodeAt(parent, node)
		if err != nil {
			return nil, err
		}
		if last := len(o.open) - 1; last >= fdDepth {
			o.open[last].close() // Past fdDepth only the last folder stays open
		}
		o.open = append(o.open, &dirHandle{f: f, node: node, label: node.path()})
	}
	return o.open[len(o.open)-1], nil
}

// truncate closes and drops the folders of the chain from i on.
func (o *dirOpener) truncate(i int) {
	for _, h := range o.open[i:] {
		h.close()
	}
	o.open = o.open[:i]
}

// close closes what the opener holds open.
func (o *dirOpener) close() { o.truncate(0) }

// unlocked makes folders owner-writable so that their entries can be removed, and puts
// back the mode of those that are still there afterwards (restore).
type unlocked map[*dirNode]fs.FileMode // The mode to put back; 0 if there is none to

// open makes the open folder d writable, if it is not.
func (u unlocked) open(d *dirHandle) {
	if _, ok := u[d.node]; ok {
		return
	}
	st, err := statxAt(d.fd(), "")
	mode := fs.FileMode(0)
	if err == nil {
		mode = statxMode(st.Mode)
	}
	if err != nil || !mode.IsDir() || mode.Perm()&0300 == 0300 {
		u[d.node] = 0
		return
	}
	u[d.node] = mode           // Never 0: it has ModeDir
	_ = d.f.Chmod(mode | 0300) // Removing its entries reports a failure
}

// restore puts back the modes of the folders open changed that are still there, reopened
// through o.
func (u unlocked) restore(o *dirOpener) {
	for node, mode := range u {
		if mode == 0 {
			continue
		}
		if d, err := o.reopen(node); err == nil {
			_ = d.f.Chmod(mode) // Best effort: the folder is kept either way
		}
	}
}
