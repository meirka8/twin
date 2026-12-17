package main

import (
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

// A Source is where a pane's entries come from. A pane lists, enters and previews only
// through its source, so it works the same on any of them: the local filesystem, the trash
// (trash_source.go) and search results ("panelize", search_source.go); archives and SFTP
// are to come. Paths are the
// source's own; on the local filesystem they are absolute OS paths.
//
// Changing files (copy, move, delete, mkdir) and handing them to other programs work only
// on the local filesystem for now (see localOnly); the first writable source of another
// kind will shape an interface for them.
//
// Panes compare sources with ==, so an implementation must be comparable: a pointer, or a
// struct of comparable fields. Check it with assertComparable.
type Source interface {
	// List returns the entries of the directory dir, in any order and without "..". If some
	// entries could not be read, it returns the others with an error; if the directory
	// could not be read at all, it returns no entries.
	List(dir string) ([]file, error)
	// Parent returns the directory that ".." in dir leads to; ok is false at the top.
	Parent(dir string) (parent string, ok bool)
	// Open opens the regular file at path for reading.
	Open(path string) (io.ReadCloser, error)
}

// A statSource can also describe a single path. It is optional: listDir uses it for the
// time of the ".." entry, which has none without it.
type statSource interface {
	Stat(path string) (fs.FileInfo, error)
}

// A dirIdentifier can tell a directory's identity, so that a pane recognises it under
// another path (through a symlink). It is optional; without it, only the path counts.
type dirIdentifier interface {
	DirID(path string) fileID
}

// A spaceReporter can tell how much room is left on the filesystem a directory is on. It
// is optional: a pane header shows the free space of a source that has it. It does I/O, so
// it is only called in a command (the listing).
type spaceReporter interface {
	// FreeSpace returns the bytes an unprivileged user can still write in dir.
	FreeSpace(dir string) (int64, error)
}

// A localBacked source lists real local paths (the trash, search results): its files may
// be read like local ones, so copied out, viewed and previewed, but it is never a
// destination, and nothing else changes them through it (see transferSources).
type localBacked interface {
	Source
	localBacked()
}

// A nestedSource is entered from the local filesystem, and left at its top: ".." there,
// Esc or Backspace take the pane back to out, in the directory it entered from (see
// pane.back and pane.leaveCmd). ok is false anywhere but at its top.
type nestedSource interface {
	Leave(dir string) (out Source, ok bool)
}

// A listNote is an error a List returns with a listing that stands as it is, even with no
// entries: something to tell the user, not a directory that could not be read (see listDir).
type listNote struct{ error }

func (n listNote) Unwrap() error { return n.error }

// assertComparable does not compile for a type that is not comparable.
func assertComparable[T comparable]() {}

// localFS is the local filesystem.
type localFS struct{}

var (
	_               = assertComparable[localFS]
	_ statSource    = localFS{}
	_ dirIdentifier = localFS{}
	_ spaceReporter = localFS{}
)

func (localFS) List(dir string) ([]file, error) { return readDirectory(dir) }

func (localFS) Stat(path string) (fs.FileInfo, error) { return os.Stat(path) }

func (localFS) DirID(path string) fileID { return localID(path, true) }

func (localFS) FreeSpace(dir string) (int64, error) { return diskFree(dir) }

// diskFree is the room left for an unprivileged user on the filesystem of the local
// directory dir, from statfs. Tests replace it, so that a pane header shows the same free
// space on every machine.
var diskFree = func(dir string) (int64, error) {
	var st unix.Statfs_t
	if err := unix.Statfs(dir, &st); err != nil {
		return 0, &fs.PathError{Op: "statfs", Path: dir, Err: err}
	}
	return int64(min(st.Bavail*uint64(st.Bsize), math.MaxInt64)), nil
}

func (localFS) Parent(dir string) (string, bool) {
	parent := filepath.Dir(dir)
	return parent, parent != dir
}

// Open opens the regular file at path, following a symlink. Anything else is refused:
// opening a FIFO for reading blocks until a writer comes, and a device may never end. The
// file is opened non-blocking and checked again, in case it was replaced in between.
func (localFS) Open(path string) (io.ReadCloser, error) {
	if info, err := os.Stat(path); err != nil || !info.Mode().IsRegular() {
		return nil, notRegular(path, err)
	}
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, notRegular(path, err)
	}
	return f, nil
}

// notRegular is err, or if there is none, the error for a path that is not a regular file.
func notRegular(path string, err error) error {
	if err != nil {
		return err
	}
	return fmt.Errorf("%s: not a regular file", path)
}

// localOnly returns an error naming action unless every source is the local filesystem,
// the only place where Twin changes files or hands them to other programs for now.
func localOnly(action string, sources ...Source) error {
	for _, src := range sources {
		if _, ok := src.(trashSource); ok {
			return fmt.Errorf("%s: %w", action, errTrashReadOnly)
		}
		if isSearch(src) {
			return fmt.Errorf("%s: %w", action, errSearchReadOnly)
		}
		if _, ok := src.(localFS); !ok {
			return fmt.Errorf("%s works on the local filesystem only", action)
		}
	}
	return nil
}

// localFiles is localOnly for an action on single files, each acted on where it is as a
// local pane would (edit): it also takes search results, which are local files listed by
// their real paths.
func localFiles(action string, src Source) error {
	if isSearch(src) {
		return nil
	}
	return localOnly(action, src)
}

// transferSources returns an error unless files of src may be copied (or, if move, moved)
// into a directory of dst: dst must be the local filesystem, and src too, except that a
// copy may read from a localBacked source.
func transferSources(move bool, src, dst Source) error {
	action := transferAction(move)
	if err := localOnly(action, dst); err != nil {
		return err
	}
	if _, ok := src.(localBacked); ok && !move {
		return nil
	}
	return localOnly(action, src)
}
