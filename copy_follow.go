package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// Following symlinks: with [copy] symlinks = "follow", a copy copies what a symlink points
// at instead of the link: a file's contents, a directory's tree. It applies to a copy and
// to the copy half of a move across filesystems; a move on one filesystem is a rename and
// always moves the link itself.
//
//   - A link is not followed (the error names it, and the rest goes on) when it points
//     nowhere or to itself (ELOOP); to a directory that holds it or that the copy is already
//     in (a loop: compared by device and inode, so another path to the same directory is
//     caught too); to a directory that holds the destination or that the batch is writing
//     into; or, inside a tree, to a directory on another mount (the mount rule of copyDir).
//     The item the user picked may lead anywhere, as a mount point picked is copied.
//   - The mount rule is for directories, as with cp -x: a link to a file is followed
//     wherever the file is, /proc and /sys included, so a link to such a file inside a tree
//     copies what reading it gives (a snapshot of a kernel file, or an error).
//   - What a link leads to is only read, never removed: a move across filesystems removes
//     the link itself once its copy is on disk (copied.keepSrc), and since the copy has
//     real files where the source had a link, such a move is not undoable. A move rolls an
//     item back whole if anything in it was skipped, as for any other failure.
//   - What is copied is what was checked: the directory or file a link was resolved to is
//     opened without following a symlink in its last component, and refused unless it is
//     the same device and inode that the checks above were made on (see copyFile and
//     copyDir). A path swapped meanwhile, by another user who may write to a directory on
//     the way, is refused rather than read through.
//   - Following is the one place a walk goes by path again (see fdwalk.go): the link is
//     looked through from its own folder's descriptor, resolved by path, and what is at
//     the path is opened only if it is what the link led to. Under a directory followed,
//     the walk goes by descriptor from it, as from any top.

// Why a symlink, or a folder reached through one, is not followed, naming it without a
// colon: "docs/l is a symlink to nothing; skipped".
var (
	errLinkDangling = errors.New("is a symlink to nothing; skipped")
	errLinkLoop     = errors.New("is a symlink loop; skipped")
	errLinkAncestor = errors.New("points to a folder that holds it, which would copy it forever; skipped")
	errLinkDest     = errors.New("points to a folder that holds the destination; skipped")
	errLinkIntoCopy = errors.New("points into the copy being made; skipped")
	errLinkMount    = errors.New("points to a folder on another mount; skipped")
	// errFolderAgain is a folder, not a link, that a copy following links reaches again: one
	// it is already copying or writing into, or that holds the destination.
	errFolderAgain = errors.New("is a folder this copy is already in, or that holds the destination; skipped")
)

// statxKey is the device and inode of a statx.
func statxKey(st *unix.Statx_t) fileKey {
	return fileKey{dev: unix.Mkdev(st.Dev_major, st.Dev_minor), ino: st.Ino}
}

// dirsAbove returns the directory dir, with symlinks resolved, and every directory above
// it up to /, by device and inode. What cannot be looked at is left out.
func dirsAbove(dir string) map[fileKey]bool {
	chain := make(map[fileKey]bool)
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	for p := filepath.Clean(dir); ; p = filepath.Dir(p) {
		if st, err := statx(p, true); err == nil {
			chain[statxKey(st)] = true
		}
		if filepath.Dir(p) == p {
			return chain
		}
	}
}

// resolveLink returns the path the symlink name of the folder d leads to, with every link
// on the way resolved, and what is there; errLinkDangling or errLinkLoop if it leads
// nowhere, and errSourceChanged if what is at the resolved path is not what the link, read
// from its own folder's descriptor, led to a moment before.
func resolveLink(d *dirHandle, name string) (string, *unix.Statx_t, error) {
	var through unix.Statx_t
	err := ignoringEINTR(func() error {
		return unix.Statx(d.fd(), name, 0, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &through)
	})
	link := d.join(name)
	switch {
	case errors.Is(err, unix.ENOENT):
		return "", nil, errLinkDangling
	case errors.Is(err, unix.ELOOP):
		return "", nil, errLinkLoop
	case err != nil:
		return "", nil, &fs.PathError{Op: "statx", Path: link, Err: err}
	}
	real, err := filepath.EvalSymlinks(link)
	if err != nil {
		return "", nil, err
	}
	st, err := statx(real, false)
	if err != nil {
		return "", nil, &fs.PathError{Op: "statx", Path: real, Err: err}
	}
	if statxKey(st) != statxKey(&through) {
		return "", nil, errSourceChanged
	}
	return real, st, nil
}

// refuseFollow returns why a symlink in the folder linkDir (at path, on mount here) must
// not be followed into the directory key (on mount there): a directory being copied
// (copying) or above the link (a loop either way), one that holds the destination
// (holdsDest) or that the batch writes into (writing), or, with inTree, one on another
// mount than the link's folder. The maps may be nil.
func refuseFollow(linkDir string, here mountKey, key fileKey, there mountKey, inTree bool, copying, writing, holdsDest map[fileKey]bool) error {
	switch {
	case copying[key] || dirsAbove(linkDir)[key]:
		return errLinkAncestor
	case holdsDest[key]:
		return errLinkDest
	case writing[key]:
		return errLinkIntoCopy
	case !inTree:
		return nil // The item the user picked, as a mount point picked is copied
	}
	if otherMount("", here, there) != nil {
		return errLinkMount
	}
	return nil
}

// openFollowed opens the directory real that the symlink name of the folder d led to, as
// st, without following a symlink at real itself and only if it is still st, and checks
// that it may be followed (refuseFollow). The directory is a top of its own: what is under
// it is walked by descriptor from it.
func openFollowed(d *dirHandle, real string, st *unix.Statx_t, inTree bool, copying, writing, holdsDest map[fileKey]bool) (*dirHandle, *unix.Statx_t, error) {
	dir, dirSt, err := openExact(real, st)
	if err != nil {
		return nil, nil, sourceErr(err)
	}
	here, err := mountOf(d.fd(), "")
	if err == nil {
		var there mountKey
		if there, err = mountOf(dir.fd(), ""); err == nil {
			err = refuseFollow(d.path(), here, dir.node.key, there, inTree, copying, writing, holdsDest)
		}
	}
	if err != nil {
		dir.close()
		return nil, nil, err
	}
	return dir, dirSt, nil
}

// followLink copies what the symlink name of the folder src (linkSt, as copyEntry found
// it) leads to, a file or a directory, to dstName in the folder dst. What it leads to is
// only read: in a move, the journal keeps it (keepSrc) and records the link itself as the
// source to remove once the copy is on disk. The file or directory is copied only while
// it is still the one checked here.
func (c *copier) followLink(src *dirHandle, name string, dst *dirHandle, dstName, rel string, t target, linkSt *unix.Statx_t) error {
	real, st, err := resolveLink(src, name)
	if err != nil {
		return err
	}
	mode := statxMode(st.Mode)
	var dir *dirHandle
	var in *os.File
	switch {
	case mode.IsDir():
		dir, st, err = openFollowed(src, real, st, c.inTree > 0, c.copying, c.writing, c.holdsDest)
		if err != nil {
			return err
		}
		defer dir.close()
	case mode.IsRegular():
		c.prog.current(rel)
		if in, st, err = openSource(real, st, syscall.O_NONBLOCK); err != nil {
			return err
		}
		defer in.Close()
	default:
		return errNotRegular // Never opened: a FIFO would block, a device never end
	}
	c.followed = true
	c.followDepth++
	if dir != nil {
		err = c.copyDir(nil, real, dir, st, dst, dstName, rel, t)
	} else {
		err = c.copyFile(nil, real, in, st, dst, dstName, rel, t)
	}
	c.followDepth--
	if err != nil || c.followDepth > 0 {
		return err // Under another followed link, the link is not a source to remove either
	}
	source := sourceState{id: statxID(linkSt), size: int64(linkSt.Size), mtime: statxMtime(linkSt), stable: true}
	c.record(copied{src: src.join(name), dst: dst.join(dstName), name: rel, source: source}, src, name, dst, dstName, false) // Never rolled back: the entries above are
	return nil
}

// enter records, while following symlinks, that the directory key is being copied into
// the directory dst, so that no link leads into either (see refuseFollow); it returns the
// function that ends it. dst stays recorded for the whole batch: it holds copies from now
// on.
func (c *copier) enter(key, dst fileKey) (leave func()) {
	if c.copying == nil {
		c.copying, c.writing = make(map[fileKey]bool), make(map[fileKey]bool)
	}
	c.copying[key] = true
	c.writing[dst] = true
	return func() { delete(c.copying, key) }
}

// followedSize is treeSize following symlinks, as a copy with symlinks = "follow" does: a
// link counts as what it leads to, and one the copy would not follow (see refuseFollow),
// as nothing. It cannot know where the copy will write, so it may count a link the copy
// then refuses. Like treeSize, it walks by descriptor: only a link is resolved by path.
func followedSize(ctx context.Context, path string) treeCount {
	var n treeCount
	top, _, err := openTop(filepath.Dir(path))
	if err != nil {
		return n
	}
	defer top.close()
	copying := make(map[fileKey]bool)
	var walk func(d *dirHandle, name string, inTree bool, parent mountKey, depth int)
	walk = func(d *dirHandle, name string, inTree bool, parent mountKey, depth int) {
		if ctx.Err() != nil {
			return
		}
		st, err := statxAt(d.fd(), name)
		if err != nil {
			return // Best effort: the copy reports it
		}
		linked := statxMode(st.Mode)&fs.ModeSymlink != 0
		real := ""
		if linked {
			if real, st, err = resolveLink(d, name); err != nil {
				return
			}
		}
		mode := statxMode(st.Mode)
		switch {
		case mode.IsRegular():
			n.bytes += int64(st.Size)
			n.files++
			return
		case !mode.IsDir():
			return
		}
		var dir *dirHandle
		if linked {
			dir, _, err = openFollowed(d, real, st, inTree, copying, nil, nil)
		} else {
			dir, _, err = d.openChild(name, st)
		}
		if err != nil {
			return
		}
		defer dir.close()
		mount, err := mountOf(dir.fd(), "")
		if err != nil || !linked && inTree && otherMount("", parent, mount) != nil {
			return // Not copied (see copyEntry)
		}
		key := dir.node.key
		if copying[key] {
			return
		}
		names, err := dir.readNames()
		if err != nil {
			return
		}
		copying[key] = true
		defer delete(copying, key)
		back := descend(depth, d)     // Deep in the tree, the folder above is closed meanwhile
		defer func() { _ = back() }() // Best effort: the walk above then counts no more
		for _, e := range names {
			if dir.err != nil {
				return
			}
			walk(dir, e, true, mount, depth+1)
		}
	}
	walk(top, filepath.Base(path), false, mountKey{}, 1)
	return n
}
