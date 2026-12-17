package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"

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

// resolveLink returns the path the symlink link leads to, with every link on the way
// resolved, and what is there; errLinkDangling or errLinkLoop if it leads nowhere, and
// errSourceChanged if what is at the resolved path is not what the link led to a moment
// before.
func resolveLink(link string) (string, *unix.Statx_t, error) {
	through, err := statx(link, true)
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
	if statxKey(st) != statxKey(through) {
		return "", nil, errSourceChanged
	}
	return real, st, nil
}

// refuseFollow returns why the symlink link must not be followed into the directory real
// (key is its device and inode): a directory being copied (copying) or above the link
// (a loop either way), one that holds the destination (holdsDest) or that the batch
// writes into (writing), or, with inTree, one on another mount than the link's directory.
// The maps may be nil.
func refuseFollow(link, real string, key fileKey, inTree bool, copying, writing, holdsDest map[fileKey]bool) error {
	switch {
	case copying[key] || dirsAbove(filepath.Dir(link))[key]:
		return errLinkAncestor
	case holdsDest[key]:
		return errLinkDest
	case writing[key]:
		return errLinkIntoCopy
	case !inTree:
		return nil // The item the user picked, as a mount point picked is copied
	}
	here, err := mountOfPath(filepath.Dir(link))
	if err != nil {
		return err
	}
	there, err := mountOfPath(real)
	if err != nil {
		return err
	}
	if otherMount("", here, there) != nil {
		return errLinkMount
	}
	return nil
}

// followLink copies what the symlink link (linkSt, as copyEntry found it) leads to, a
// file or a directory, to dst. What it leads to is only read: in a move, the journal keeps
// it (keepSrc) and records the link itself as the source to remove once the copy is on
// disk. The file or directory is copied only while it is still the one checked here.
func (c *copier) followLink(link, dst, name string, t target, linkSt *unix.Statx_t) error {
	real, st, err := resolveLink(link)
	if err != nil {
		return err
	}
	mode := statxMode(st.Mode)
	if mode.IsDir() {
		if err := refuseFollow(link, real, statxKey(st), c.inTree > 0, c.copying, c.writing, c.holdsDest); err != nil {
			return err
		}
	}
	c.followed = true
	c.followDepth++
	switch {
	case mode.IsDir():
		err = c.copyDir(real, dst, name, t, st)
	case mode.IsRegular():
		err = c.copyFile(real, dst, name, t, st)
	default:
		err = errNotRegular // Never opened: a FIFO would block, a device never end
	}
	c.followDepth--
	if err != nil || c.followDepth > 0 {
		return err // Under another followed link, the link is not a source to remove either
	}
	source := sourceState{id: statxID(linkSt), size: int64(linkSt.Size), mtime: statxMtime(linkSt), stable: true}
	c.record(copied{src: link, dst: dst, name: name, source: source}, false) // Never rolled back: the entries above are
	return nil
}

// enter records, while following symlinks, that the directory key is being copied into
// dst, so that no link leads into either (see refuseFollow); it returns the function that
// ends it. dst stays recorded for the whole batch: it holds copies from now on.
func (c *copier) enter(key fileKey, dst string) (leave func()) {
	if c.copying == nil {
		c.copying, c.writing = make(map[fileKey]bool), make(map[fileKey]bool)
	}
	c.copying[key] = true
	if st, err := statx(dst, false); err == nil {
		c.writing[statxKey(st)] = true
	}
	return func() { delete(c.copying, key) }
}

// followedSize is treeSize following symlinks, as a copy with symlinks = "follow" does: a
// link counts as what it leads to, and one the copy would not follow (see refuseFollow),
// as nothing. It cannot know where the copy will write, so it may count a link the copy
// then refuses.
func followedSize(ctx context.Context, path string) treeCount {
	var n treeCount
	copying := make(map[fileKey]bool)
	var walk func(p string, inTree bool, parent mountKey)
	walk = func(p string, inTree bool, parent mountKey) {
		if ctx.Err() != nil {
			return
		}
		st, err := statx(p, false)
		if err != nil {
			return // Best effort: the copy reports it
		}
		real, linked := p, statxMode(st.Mode)&fs.ModeSymlink != 0
		if linked {
			if real, st, err = resolveLink(p); err != nil {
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
		key := statxKey(st)
		if linked && refuseFollow(p, real, key, inTree, copying, nil, nil) != nil || copying[key] {
			return
		}
		mount, err := mountOfPath(real)
		if err != nil || !linked && inTree && otherMount("", parent, mount) != nil {
			return // Not copied (see copyDir)
		}
		entries, err := os.ReadDir(real)
		if err != nil {
			return
		}
		copying[key] = true
		defer delete(copying, key)
		for _, e := range entries {
			walk(filepath.Join(real, e.Name()), true, mount)
		}
	}
	walk(path, false, mountKey{})
	return n
}
