package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// deleteFiles deletes files, the entries of dir of src, for good, as a job: it reports to
// prog and stops at the next entry once ctx is cancelled or while the job is paused.
//
// What it leaves when it fails or is cancelled partway: each file is gone or still there
// (a file is removed by one unlink); a directory is removed entry by entry, depth first,
// so one it did not finish keeps the entries it had not reached, and the directories
// above them. It goes on after a failure; each top-level file it could not delete is a
// line of the error, naming the first entry inside that failed.
//
// A directory is opened without following symlinks and its entries removed through that
// descriptor (unlinkat), so a directory swapped for a symlink while the delete runs is
// never followed: the link is removed, not what it points to. A directory on another
// mount than its parent (a mounted drive, a bind mount), at the top or anywhere inside,
// is never entered: it is a line of the error and stays whole, with the directories above
// it. A file that changed since it was listed is refused (see unchanged).
func deleteFiles(ctx context.Context, src Source, dir string, files []file, prog progress) fileDeletedMsg {
	msg := fileDeletedMsg{source: src, dir: dir, deleted: make(map[string]struct{})}
	if err := localOnly("Delete", src); err != nil {
		msg.err = err
		return msg
	}
	msg.dirID = localID(dir, true)
	prog.start(0, int64(len(files)))
	var errs []error
	for i, f := range files {
		if f.IsParent {
			continue // Never delete the parent through its ".." entry
		}
		if err := prog.wait(ctx); err != nil {
			errs = append(errs, cancelLine("delete cancelled: %d of %d items not deleted", len(files)-i, len(files)))
			break
		}
		if err := unchanged(f); err != nil { // Never a file the user did not see
			errs = append(errs, err)
			continue
		}
		prog.current(f.Name)
		d := deleter{ctx: ctx, prog: prog}
		err := d.removePath(f.Path)
		if isCancel(err) {
			if d.removed > 0 {
				errs = append(errs, cancelLine("delete cancelled: %s was deleted in part; %d of %d items not deleted", f.Name, len(files)-i, len(files)))
			} else {
				errs = append(errs, cancelLine("delete cancelled: %d of %d items not deleted", len(files)-i, len(files)))
			}
			break
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("delete %s: %w", f.Name, err))
			continue
		}
		prog.addFiles(1)
		msg.deleted[f.Path] = struct{}{}
	}
	msg.err = errors.Join(errs...)
	return msg
}

// deleter removes one item of a delete, counting what it removed.
type deleter struct {
	ctx     context.Context
	prog    progress
	removed int // Entries removed so far
}

// removePath removes the file, symlink or directory at path, never following a symlink
// at path or inside it, and never entering another mount.
func (d *deleter) removePath(path string) error {
	parent, err := openDir(unix.AT_FDCWD, filepath.Dir(path), true)
	if err != nil {
		return err
	}
	defer parent.Close()
	mount, err := mountOf(int(parent.Fd()), "")
	if err != nil {
		return err
	}
	return d.removeAt(int(parent.Fd()), mount, filepath.Base(path), "")
}

// openDir opens the directory name relative to the descriptor dirfd; through a symlink
// only if follow.
func openDir(dirfd int, name string, follow bool) (*os.File, error) {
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
	return os.NewFile(uintptr(fd), name), nil
}

// removeAt removes the entry name of the directory open as dirfd, which is on mount, and
// everything in it if it is a directory on the same mount. rel names it in errors,
// relative to the item being deleted: "" for the item itself, whose name the caller
// gives. It goes on after a failure inside a directory, and returns the first.
func (d *deleter) removeAt(dirfd int, mount mountKey, name, rel string) error {
	if err := d.prog.wait(d.ctx); err != nil {
		return err
	}
	err := ignoringEINTR(func() error { return unix.Unlinkat(dirfd, name, 0) })
	if err == nil {
		d.removed++
		return nil
	}
	if !errors.Is(err, unix.EISDIR) && !errors.Is(err, unix.EPERM) {
		return pathErr(rel, err)
	}
	dir, openErr := openDir(dirfd, name, false)
	if errors.Is(openErr, unix.ENOTDIR) || errors.Is(openErr, unix.ELOOP) {
		return pathErr(rel, err) // Not a directory after all: unlink's error stands
	} else if openErr != nil {
		return pathErr(rel, openErr)
	}
	defer dir.Close()
	inner := rel // What the entries inside are relative to, for errors
	if inner == "" {
		inner = name
	}
	// The directory as opened, not its name: what is emptied is what was checked.
	dirMount, err := mountOf(int(dir.Fd()), "")
	if err != nil {
		return pathErr(rel, err)
	}
	if err := otherMount(inner, mount, dirMount); err != nil {
		return fmt.Errorf("%w; not deleted", err)
	}
	first := d.emptyDir(dir, dirMount, inner)
	if isCancel(first) {
		return first
	}
	if err := ignoringEINTR(func() error { return unix.Unlinkat(dirfd, name, unix.AT_REMOVEDIR) }); err != nil {
		if first == nil {
			first = pathErr(rel, err)
		}
	} else {
		d.removed++
	}
	return first
}

// emptyDir removes every entry of the open directory dir, on mount, which rel names in
// errors. Removing entries while reading a directory may skip some, so it reads it again
// from the start until a pass removes nothing. It returns the first failure.
func (d *deleter) emptyDir(dir *os.File, mount mountKey, rel string) error {
	var first error
	failed := make(map[string]bool) // Tried and failed: not tried again
	for {
		removed := 0
		for {
			names, readErr := dir.Readdirnames(1024)
			for _, n := range names {
				if failed[n] {
					continue
				}
				d.prog.current(filepath.Join(rel, n))
				err := d.removeAt(int(dir.Fd()), mount, n, filepath.Join(rel, n))
				if isCancel(err) {
					return err
				}
				if err != nil {
					failed[n] = true
					if first == nil {
						first = err
					}
					continue
				}
				removed++
			}
			if errors.Is(readErr, io.EOF) || (readErr == nil && len(names) == 0) {
				break
			}
			if readErr != nil {
				if first == nil {
					first = pathErr(rel, readErr)
				}
				return first
			}
		}
		if removed == 0 {
			return first
		}
		if _, err := dir.Seek(0, io.SeekStart); err != nil {
			if first == nil {
				first = pathErr(rel, err)
			}
			return first
		}
	}
}

// pathErr names rel in err, if there is one; rel "" leaves err as it is.
func pathErr(rel string, err error) error {
	if err == nil || rel == "" {
		return err
	}
	return fmt.Errorf("%s: %w", rel, err)
}
