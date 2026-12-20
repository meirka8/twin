package main

import (
	"context"
	"errors"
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
// (trash_source.go), search results ("panelize", search_source.go), archives
// (archive_source.go) and SFTP servers (sftp_source.go). Paths are the
// source's own; on the local filesystem they are absolute OS paths.
//
// Changing files (copy, move, delete, mkdir) and handing them to other programs work only
// on the local filesystem (see localOnly), but for an SFTP pane: copies into it (upload.go),
// and its own mkdir, rename and delete (sftp_write.go), which remoteWritable lets through.
// Files of an importSource can be copied out (see transferRouteFor and import.go).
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

// A contextOpener opens files whose reading may take long before the first byte comes (a
// member deep in a compressed archive, unpacked from the start) or in the middle of a read (a
// remote file on a slow server, sftp_source.go), so that a cancel stops it.
// It is optional: openIn uses it where it has a context.
type contextOpener interface {
	// OpenContext is Open, whose reader stops with ctx's error once ctx ends.
	OpenContext(ctx context.Context, path string) (io.ReadCloser, error)
}

// openIn opens the file at path of src, with ctx if src takes one (contextOpener).
func openIn(ctx context.Context, src Source, path string) (io.ReadCloser, error) {
	if o, ok := src.(contextOpener); ok {
		return o.OpenContext(ctx, path)
	}
	return src.Open(path)
}

// A dirIdentifier can tell a directory's identity, so that a pane recognises it under
// another path (through a symlink). It is optional; without it, only the path counts.
type dirIdentifier interface {
	DirID(path string) fileID
}

// A realDirSource can tell the real path a directory leads to (its symlinks resolved), so
// that a pane records which folder it listed and an operation later acts only while the
// directory still leads there (sftpSource.workFolder). It is optional; it does I/O, so it is
// only called in a command (the listing).
type realDirSource interface {
	RealDir(dir string) (string, error)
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

// A nestedSource is entered from another source, and left at its top: ".." there, Esc or
// Backspace take the pane to out (see pane.leaveCmd). ok is false anywhere but at its top.
//
// outDir is the directory of out to go to, and focus the path (in out) of the entry to put
// the cursor on there (the archive file a pane entered, say), "" for none. An empty outDir means the local
// directory the pane entered from (pane.back): the trash and search results are entered
// from the local filesystem only. A source entered from another nested one (an archive
// inside an archive) names its outer source and directory, so leaving goes up one level at
// a time; pane.back stays the local directory the outermost one was entered from.
type nestedSource interface {
	Leave(dir string) (out Source, outDir, focus string, ok bool)
}

// An importSource is a source whose files are copied out by reading them through List and
// Open (an archive, a remote filesystem): its paths are its own, never OS paths, so the
// copy engine of copy.go, which works on open local folders, never sees them; the import
// engine of import.go does. Its listing must say what each entry is (Mode: a directory, a
// symlink, a regular file, something else), its Size (a file read longer or shorter than
// listed is refused), ModTime (zero for none) and, for a symlink, LinkTarget, the target
// text as stored. Files of it are only ever copied out, never moved (see transferRoute).
type importSource interface {
	Source
	importSource()
}

// An uploadDest is a source files may be copied into from the local filesystem (a remote
// filesystem: sftpSource), by the upload engine of upload.go (see transferRoute).
type uploadDest interface {
	Source
	uploadDest()
}

// A jobKeyer names its paths for the job queue's overlap rule (see jobpaths.go), so that
// two jobs on the same file of the source run one after the other. key is either a clean
// absolute local path (local true: a file inside a local file, such as an archive's path
// joined with a member's, which then overlaps a job on the archive itself), or an opaque
// key, "sftp://host/path", that is only compared with other opaque keys, never looked up
// on the disk. A non-local source without it is keyed by its type and path (sourceJobKey).
type jobKeyer interface {
	JobKey(path string) (key string, local bool)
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

// ListID is List, and the identity of the folder read (see identifiedLister).
func (localFS) ListID(dir string) ([]file, fileID, error) { return readDirectoryID(dir) }

// identifiedLister is an optional Source interface: ListID lists a directory as List does
// and also gives the identity of the directory it read, which listCmd records rather than
// DirID's of the path afterwards.
type identifiedLister interface {
	ListID(dir string) ([]file, fileID, error)
}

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
		if s, ok := src.(*sftpSource); ok { // It does some writes (remoteWritable), not this one
			return fmt.Errorf("%s works on the local filesystem only, not on %s", action, s.label)
		}
		if _, ok := src.(importSource); ok {
			return fmt.Errorf("%s: %w", action, errImportReadOnly)
		}
		if _, ok := src.(localFS); !ok {
			return fmt.Errorf("%s works on the local filesystem only", action)
		}
	}
	return nil
}

// remoteWritable is localOnly for the actions an SFTP pane takes on its own files, mkdir,
// rename (one entry) and delete: it lets an *sftpSource through as well (see
// sftp_write.go). Anything else on a remote pane (edit, open, the menu, the shell, chmod,
// links, multi-rename, trash) stays localOnly.
func remoteWritable(action string, src Source) error {
	if _, ok := src.(*sftpSource); ok {
		return nil
	}
	return localOnly(action, src)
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

// transferRoute is the engine that runs a copy or move between two sources.
type transferRoute int

const (
	routeRefused transferRoute = iota
	routeCopy                  // copy.go's copier: local, or a copy out of a localBacked source, into local
	routeImport                // import.go: a copy out of an importSource into local
	routeUpload                // upload.go: a copy from local into an uploadDest
)

// errUploadCopyOnly refuses a move into an uploadDest: files are only ever copied there.
var errUploadCopyOnly = errors.New("files can only be copied there, not moved; copy them and delete what you no longer need")

// errImportReadOnly refuses what would change files of an importSource, or hand them to a
// program: they can only be viewed and copied out (see localOnly).
var errImportReadOnly = errors.New("files there can only be viewed and copied out")

// errCopyOnly refuses a move out of an importSource: its files are only ever copied out.
var errCopyOnly = errors.New("files there can only be copied, not moved; copy them and delete what you no longer need")

// transferRouteFor decides which engine copies (or, if move, moves) files of src into a
// directory of dst, or why none may:
//
//   - into the local filesystem from the local filesystem: the copier, copy or move;
//   - into it from a localBacked source (the trash, search results): the copier, copy only;
//   - into it from an importSource (an archive, a remote filesystem): the import engine,
//     copy only;
//   - into an uploadDest from the local filesystem: the upload engine, copy only
//     (errUploadCopyOnly);
//   - anything else: refused, as localOnly words it.
func transferRouteFor(move bool, src, dst Source) (transferRoute, error) {
	action := transferAction(move)
	if _, ok := dst.(uploadDest); ok && isLocal(src) {
		if move {
			return routeRefused, fmt.Errorf("%s: %w", action, errUploadCopyOnly)
		}
		return routeUpload, nil
	}
	if err := localOnly(action, dst); err != nil {
		return routeRefused, err
	}
	if _, ok := src.(localBacked); ok && !move {
		return routeCopy, nil
	}
	if _, ok := src.(importSource); ok {
		if move {
			return routeRefused, fmt.Errorf("%s: %w", action, errCopyOnly)
		}
		return routeImport, nil
	}
	if err := localOnly(action, src); err != nil {
		return routeRefused, err
	}
	return routeCopy, nil
}

// transferSources returns an error unless files of src may be copied (or, if move, moved)
// into a directory of dst; see transferRouteFor.
func transferSources(move bool, src, dst Source) error {
	_, err := transferRouteFor(move, src, dst)
	return err
}

// readsLocal reports whether src's paths are real local paths, which a copy reads and
// checks as such: the local filesystem and the localBacked sources.
func readsLocal(src Source) bool {
	if _, ok := src.(localBacked); ok {
		return true
	}
	return isLocal(src)
}
