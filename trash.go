package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// The trash, after the freedesktop.org Trash specification
// (https://specifications.freedesktop.org/trash/latest/).
//
// Where an item goes:
//
//   - The home trash, $XDG_DATA_HOME/Trash (~/.local/share/Trash), when the item's directory
//     is on the same filesystem as it. Its .trashinfo holds the absolute path.
//   - Otherwise the trash at the top of the item's own filesystem ($topdir: where the device
//     changes walking up, so a btrfs subvolume is its own top): $topdir/.Trash/$uid when
//     $topdir/.Trash is a directory owned by root, not a symlink, with the sticky bit;
//     else $topdir/.Trash-$uid, made 0700 if missing. Either must be a directory, not a
//     symlink, owned by us with no access for anyone else, or it is not used. A .Trash
//     owned by another user is never used: its owner could swap it, or $uid in it, for a
//     symlink and capture what is trashed. Its .trashinfo holds the path relative to
//     $topdir. A tmpfs (/tmp, /dev/shm) gets one too, as the spec allows: what is trashed
//     there is as volatile as it was before.
//
// Inside a filesystem's trash everything is reached through descriptors: the trash
// directory is opened once, one name at a time without following symlinks (O_NOFOLLOW on
// each component, which openat2's RESOLVE_NO_SYMLINKS would only repeat), its owner and mode
// checked on the open descriptor, then files/ and info/ are opened from it the same way, the
// .trashinfo is created in info/ and the item renamed into files/ relative to those
// descriptors. So nothing swapped in after the checks is followed.
//
// Trashing is always one rename, never a copy. An item whose filesystem has no usable trash
// for structural reasons (see noTrashReason: a rename that would cross devices, no trash
// directory where none can be made, a trash directory that fails the checks) is refused
// with a noTrashError, which is errNoTrashHere, so the UI can offer to delete it for good
// instead. Any other failure (no space, quota, I/O, permission to write into a trash that is
// there, a read-only filesystem) is a plain error: the trash is the right place, it only
// failed this time, and deleting for good is no answer to it.
//
// How an item is trashed: a free name is found in files/ ("name", "name.2", "name.3"…),
// info/<name>.trashinfo is created with O_EXCL (the next name if it is taken), written and
// flushed to disk, and info/ itself flushed, so that the record is on disk before the item
// moves. Then the item is checked to be the file the user saw (unchanged) and renamed to
// files/<name> with RENAME_NOREPLACE. If anything fails after the .trashinfo was made, it
// is removed again (while it is still the one made). So the item is either where it was,
// or in the trash with its .trashinfo; a crash between the two steps leaves at most a
// .trashinfo without a file, which listTrash reports as such.
//
// What a batch (trashFiles) leaves when it fails or is cancelled partway: the items before
// are in the trash, each whole, and those not reached are where they were.

// errNoTrashHere is the error of an item whose filesystem has no usable trash directory. It
// is never trashed elsewhere: the UI may ask whether to delete it for good. It is always a
// noTrashError, which says which trash was tried and why it cannot be used.
var errNoTrashHere = errors.New("no usable trash on its filesystem")

// noTrashReason is why a trash directory cannot take an item, for good: only these make an
// item one to offer for a permanent delete.
type noTrashReason int

const (
	noTrashCrossDevice noTrashReason = iota // The rename into it would cross filesystems
	noTrashNoDir                            // A filesystem's top has none, and none can be made
	noTrashChecks                           // It fails the checks: owner, mode, a symlink
	noTrashOutside                          // The item is not under the top of the trash
)

func (r noTrashReason) String() string {
	return [...]string{
		"it is on another filesystem than the item",
		"it does not exist and cannot be made",
		"it fails the safety checks",
		"the item is outside its filesystem's top",
	}[r]
}

// noTrashError is the error of an item that cannot go to the trash for good (see
// noTrashReason). It is errNoTrashHere.
type noTrashError struct {
	trash  string // The trash directory tried
	reason noTrashReason
	err    error // What failed
}

func (e *noTrashError) Error() string        { return errNoTrashHere.Error() + ": " + e.err.Error() }
func (e *noTrashError) Unwrap() error        { return e.err }
func (e *noTrashError) Is(target error) bool { return target == errNoTrashHere }

// checkError is a trash directory, or a directory in it, failing a check: its owner, its
// mode, or a symlink or file where a directory should be.
type checkError struct{ msg string }

func (e checkError) Error() string { return e.msg }

// noTrashOr returns err, which kept the trash directory trash from being used, as a
// noTrashError if it is structural: a check that failed (see checkError), or, if made is
// set (trash is a filesystem's own trash at its top, not the home trash nor a directory in
// a trash), a trash that could not be made for want of permission. Any other error stays as it
// is: see the top of this file.
func noTrashOr(trash string, made bool, err error) error {
	var ce checkError
	var pe *fs.PathError
	switch {
	case err == nil || errors.Is(err, errNoTrashHere) || errors.Is(err, unix.EROFS):
		return err
	case errors.As(err, &ce):
		return &noTrashError{trash: trash, reason: noTrashChecks, err: err}
	case made && errors.As(err, &pe) && pe.Op == "mkdir" && (errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM)):
		return &noTrashError{trash: trash, reason: noTrashNoDir, err: err}
	}
	return err
}

// errOriginGone is the error of a restore whose original folder no longer exists.
var errOriginGone = errors.New("its folder is gone")

// trashedItem is an item in a trash directory: what undo needs to put it back.
type trashedItem struct {
	trashDir string // The trash directory, which holds files/ and info/
	// top is the top of the filesystem whose trash it is, where the item must be restored;
	// empty for the home trash.
	top          string
	name         string // Its name in files/; its .trashinfo is info/<name>.trashinfo
	originalPath string // Where it was, absolute
	// id is the item as it was put in the trash (zero if unknown): untrash restores it only
	// while it is still that file, and never an item whose identity is unknown.
	id fileID
	// infoID is the identity of its .trashinfo as made or listed, zero if unknown: a record
	// of the same name made since is another item's, and is never removed in its place.
	infoID fileID
}

// filesPath is where the item is in the trash.
func (it trashedItem) filesPath() string { return filepath.Join(it.trashDir, "files", it.name) }

// infoPath is the item's .trashinfo.
func (it trashedItem) infoPath() string {
	return filepath.Join(it.trashDir, "info", it.name+".trashinfo")
}

// trashEntry is an entry of a trash directory, as listTrash reads it.
type trashEntry struct {
	trashedItem
	deleted time.Time // When it was trashed; zero if its .trashinfo does not say
	// err says what is wrong with the entry: a .trashinfo that cannot be read or parsed, one
	// without its file, or a file without its .trashinfo. originalPath is empty unless the
	// .trashinfo gave it.
	err error
}

// Seams for tests: the user trash directories belong to, the user who may own a shared
// $topdir/.Trash (root), the device a path is on (following a symlink if follow is set),
// which tests fake to put a filesystem top where there is none, and renameat2(2).
var (
	trashUID      = os.Getuid
	trashAdminUID = 0
	deviceOf      = func(path string, follow bool) (uint64, error) {
		st, err := statx(path, follow)
		if err != nil {
			return 0, err
		}
		return unix.Mkdev(st.Dev_major, st.Dev_minor), nil
	}
	renameAt2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		return ignoringEINTR(func() error { return unix.Renameat2(olddirfd, oldpath, newdirfd, newpath, flags) })
	}
)

// trashResult is what a trash batch did.
type trashResult struct {
	trashed []trashedItem
	// noTrash are the files whose filesystem has no usable trash: the UI may offer to delete
	// them for good. noTrashWhy says, for each, which trash was tried and why it cannot be
	// used; noTrashErr says it as an error, one line per file.
	noTrash    []file
	noTrashWhy []*noTrashError
	noTrashErr error
	err        error // One line per other file that was not trashed
}

// trashFiles trashes files of src, a local source, one by one as a job: it reports to prog
// and stops before the next file once ctx is cancelled. It goes on after a failure. See the
// top of this file for what a partial batch leaves.
func trashFiles(ctx context.Context, src Source, files []file, prog progress) trashResult {
	return trashBatch(ctx, src, files, nil, prog)
}

// trashFilesIn is trashFiles for entries of the open folder dir, a folder a walk checked:
// each is renamed into the trash relative to dir's descriptor, and only while the folder
// its path leads to is dir itself (see trashFileAt).
func trashFilesIn(ctx context.Context, dir *dirHandle, files []file, prog progress) trashResult {
	return trashBatch(ctx, localFS{}, files, dir, prog)
}

// trashBatch is trashFiles, relative to the folder at when it is not nil.
func trashBatch(ctx context.Context, src Source, files []file, at *dirHandle, prog progress) trashResult {
	var res trashResult
	if err := localOnly("Trash", src); err != nil {
		res.err = err
		return res
	}
	prog.start(0, int64(len(files)))
	var errs, noTrash []error
	for i, f := range files {
		if f.IsParent {
			continue // Never the parent through its ".." entry
		}
		if err := prog.wait(ctx); err != nil {
			errs = append(errs, cancelLine("trash cancelled: %d of %d items not trashed", len(files)-i, len(files)))
			break
		}
		prog.current(f.Name)
		it, err := trashFileAt(ctx, f, at)
		switch {
		case isCancel(err):
			errs = append(errs, cancelLine("trash cancelled: %d of %d items not trashed", len(files)-i, len(files)))
		case errors.Is(err, errNoTrashHere):
			var why *noTrashError
			errors.As(err, &why)
			res.noTrash = append(res.noTrash, f)
			res.noTrashWhy = append(res.noTrashWhy, why)
			noTrash = append(noTrash, err)
			continue
		case err != nil:
			errs = append(errs, err)
			continue
		default:
			res.trashed = append(res.trashed, it)
			prog.addFiles(1)
			continue
		}
		break // Cancelled
	}
	res.err = errors.Join(errs...)
	res.noTrashErr = errors.Join(noTrash...)
	return res
}

// openTrash is a trash directory open for trashing into it.
type openTrash struct {
	dir, top    string // As in trashedItem
	files, info *os.File
}

func (t *openTrash) close() {
	t.files.Close()
	t.info.Close()
}

// trashFile moves f, a local file, directory or symlink (the link itself), into the trash
// of its filesystem by one rename, with its .trashinfo. It returns errNoTrashHere (wrapped)
// when that filesystem has no usable trash.
func trashFile(ctx context.Context, f file) (trashedItem, error) {
	return trashFileAt(ctx, f, nil)
}

// errTrashFolderMoved is a folder whose path no longer leads to the folder that was checked.
var errTrashFolderMoved = errors.New("is no longer the folder that was checked; nothing was trashed")

// trashFileAt is trashFile; when at is not nil, f is the entry f.Name of the open folder at,
// which is checked and renamed relative to at's descriptor, and only while the folder f's
// path resolves to is at itself: so what goes to the trash, and the path its record keeps,
// are the entry of the folder checked, never one reached through a folder swapped since.
func trashFileAt(ctx context.Context, f file, at *dirHandle) (trashedItem, error) {
	if f.IsParent {
		return trashedItem{}, fmt.Errorf("trash %s: cannot operate on the parent entry", f.Name)
	}
	if err := ctx.Err(); err != nil {
		return trashedItem{}, fmt.Errorf("trash %s: %w", f.Name, err)
	}
	abs, err := filepath.Abs(f.Path)
	if err != nil {
		return trashedItem{}, fmt.Errorf("trash %s: %w", f.Name, err)
	}
	path := resolvePath(abs) // Where it really is, so that it is found under its topdir
	dir := filepath.Dir(path)
	if path == dir {
		return trashedItem{}, fmt.Errorf("trash %s: cannot trash the root directory", f.Name)
	}
	// checkFolder: the path f's record keeps still leads to the folder checked.
	checkFolder := func() error {
		st, err := statx(dir, true)
		if err != nil {
			return fmt.Errorf("trash %s: %w", f.Name, err)
		}
		if statxKey(st) != at.node.key || filepath.Base(path) != f.Name {
			return fmt.Errorf("trash %s: %s %w", f.Name, dir, errTrashFolderMoved)
		}
		return nil
	}
	if at != nil {
		if err := checkFolder(); err != nil {
			return trashedItem{}, err
		}
	}
	dirDev, err := deviceOf(dir, true)
	if err != nil {
		return trashedItem{}, fmt.Errorf("trash %s: %w", f.Name, err)
	}
	if f.IsDir && !f.IsSymlink {
		if dev, err := deviceOf(abs, false); err == nil && dev != dirDev {
			return trashedItem{}, fmt.Errorf("trash %s: it is a mount point; unmount it instead", f.Name)
		}
	}

	t, err := trashFor(dir, dirDev)
	if err != nil {
		return trashedItem{}, fmt.Errorf("trash %s: %w", f.Name, err)
	}
	defer t.close()
	trash := t.dir
	if t.top == "" { // The home trash may be reached through a symlink, which is the user's
		if real, err := filepath.EvalSymlinks(trash); err == nil {
			trash = real
		}
	}
	switch {
	case trash == path || strings.HasPrefix(trash, path+"/"):
		return trashedItem{}, fmt.Errorf("trash %s: it holds the trash itself; delete it for good instead", f.Name)
	case strings.HasPrefix(path, trash+"/"):
		return trashedItem{}, fmt.Errorf("trash %s: it is already in the trash", f.Name)
	}

	original := path // The home trash keeps absolute paths, a filesystem's trash relative ones
	if t.top != "" {
		rel, err := filepath.Rel(t.top, path)
		if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
			return trashedItem{}, fmt.Errorf("trash %s: %w", f.Name, &noTrashError{trash: t.dir, reason: noTrashOutside, err: fmt.Errorf("it is not under %s", t.top)})
		}
		original = rel
	}
	record := "[Trash Info]\nPath=" + encodeTrashPath(original) +
		"\nDeletionDate=" + time.Now().Format(trashDateLayout) + "\n"

	filesFD, infoFD := int(t.files.Fd()), int(t.info.Fd())
	base := filepath.Base(path)
	for n := 1; n <= 1000; n++ {
		item := trashedItem{trashDir: t.dir, top: t.top, name: trashName(base, n), originalPath: path}
		if _, err := statxAt(filesFD, item.name); err == nil {
			continue // Taken, maybe by a file left without its .trashinfo: never touched
		} else if !errors.Is(err, unix.ENOENT) {
			return trashedItem{}, fmt.Errorf("trash %s: %w", f.Name, err)
		}
		infoName := item.name + ".trashinfo"
		infoID, err := writeTrashInfo(t.info, infoName, record)
		if errors.Is(err, unix.EEXIST) {
			continue // Another item of that name, or one being trashed right now
		}
		if err != nil {
			return trashedItem{}, fmt.Errorf("trash %s: %w", f.Name, err) // Not structural: a plain error
		}
		// dropInfo takes the .trashinfo back off when the item stays where it is.
		dropInfo := func(err error) error {
			rmErr := removeTrashInfo(infoFD, infoName, infoID)
			if err == nil || rmErr == nil {
				return errors.Join(err, rmErr) // nil when both are
			}
			return fmt.Errorf("%w; %w", err, rmErr)
		}
		if err := ctx.Err(); err != nil {
			return trashedItem{}, fmt.Errorf("trash %s: %w", f.Name, dropInfo(err))
		}
		fromFD, from := unix.AT_FDCWD, f.Path
		if at != nil { // The entry of the folder checked, by its descriptor
			fromFD, from = at.fd(), f.Name
			if f.ID.known() && !stillUnchanged(f.ID, idAt(fromFD, from)) {
				return trashedItem{}, dropInfo(changedSinceListed(f.Name))
			}
			if err := checkFolder(); err != nil { // Again, right before: the record's path is the item's
				return trashedItem{}, dropInfo(err)
			}
		} else if err := unchanged(f); err != nil { // Never a file the user did not see
			return trashedItem{}, dropInfo(err)
		}
		err = renameNoReplaceAt(fromFD, from, filesFD, item.name)
		switch {
		case errors.Is(err, errAppeared):
			// Something took the name in files/ meanwhile: try the next one.
			if err := dropInfo(nil); err != nil {
				return trashedItem{}, fmt.Errorf("trash %s: %w", f.Name, err)
			}
			continue
		case errors.Is(err, unix.EXDEV):
			return trashedItem{}, fmt.Errorf("trash %s: %w", f.Name, &noTrashError{trash: t.dir, reason: noTrashCrossDevice, err: dropInfo(err)})
		case err != nil:
			return trashedItem{}, fmt.Errorf("trash %s: %w", f.Name, dropInfo(err))
		}
		if st, err := statxAt(filesFD, item.name); err == nil {
			item.id = statxID(st)
		}
		item.infoID = infoID
		return item, nil
	}
	return trashedItem{}, fmt.Errorf("trash %s: too many items of that name in %s", f.Name, t.dir)
}

// trashDateLayout is DeletionDate's format, in local time.
const trashDateLayout = "2006-01-02T15:04:05"

// trashFor opens the trash directory for items of dir, which is on device dirDev, with its
// files/ and info/, making what is missing.
func trashFor(dir string, dirDev uint64) (*openTrash, error) {
	if home, err := homeTrashDir(); err == nil {
		if dev, err := deviceOf(existingAncestor(home), true); err == nil && dev == dirDev {
			// The home trash that cannot be made is a plain error: its permissions can be fixed
			// (a ~/.local/share made by root through sudo), and the user's files are never
			// offered for a permanent delete for that.
			if err := os.MkdirAll(home, 0700); err != nil {
				return nil, noTrashOr(home, false, err)
			}
			d, err := openTrashDirAt(unix.AT_FDCWD, home, true, false)
			if err != nil {
				return nil, noTrashOr(home, false, err)
			}
			defer d.Close()
			if err := checkDir(d, trashUID(), false); err != nil {
				return nil, noTrashOr(home, false, fmt.Errorf("%s %w", home, err))
			}
			return trashSubdirs(d, home, "", true)
		}
	}
	top := mountTop(dir, dirDev)
	d, trash, err := mountTrash(top, trashUID(), true)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return trashSubdirs(d, trash, top, true)
}

// trashPlaces names, without making or opening anything, where items of the directory dir
// would be trashed: the trash directories trashFor may pick (the home trash, or both of a
// filesystem's), for the job queue's overlap rule, and the top of dir's filesystem. It
// reads the disk. On an error the home trash is all it names, and top is
// dir.
func trashPlaces(dir string) (dirs []string, top string) {
	dir = resolvePath(dir)
	home, homeErr := homeTrashDir()
	dirDev, err := deviceOf(dir, true)
	if err != nil {
		if homeErr == nil {
			dirs = append(dirs, home)
		}
		return dirs, dir
	}
	top = mountTop(dir, dirDev)
	if homeErr == nil {
		if dev, err := deviceOf(existingAncestor(home), true); err == nil && dev == dirDev {
			return []string{home}, top
		}
	}
	uid := strconv.Itoa(trashUID())
	return []string{filepath.Join(top, ".Trash", uid), filepath.Join(top, ".Trash-"+uid)}, top
}

// homeTrashDir is the user's home trash: $XDG_DATA_HOME/Trash, or ~/.local/share/Trash when
// XDG_DATA_HOME is unset or not absolute (as the base directory spec says).
func homeTrashDir() (string, error) {
	if data := os.Getenv("XDG_DATA_HOME"); filepath.IsAbs(data) {
		return filepath.Join(filepath.Clean(data), "Trash"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "Trash"), nil
}

// trashDirs lists the trash directories to show: the home trash, and those of the mounted
// filesystems (see trashMountTops) that exist and pass the checks (see mountTrash), each
// once: a filesystem mounted at two places (a bind mount) shows its trash once. The error
// is the mount list's: the home trash is listed without it.
func trashDirs() ([]string, error) {
	var dirs []string
	var ids []fileID
	add := func(dir string) {
		id := localID(dir, true)
		if slices.Contains(dirs, dir) || slices.ContainsFunc(ids, id.same) {
			return
		}
		dirs, ids = append(dirs, dir), append(ids, id)
	}
	if home, err := homeTrashDir(); err == nil {
		add(home)
	}
	tops, err := trashMountTops()
	for _, top := range tops {
		for _, dir := range mountTrashDirs(top, trashUID()) {
			add(dir)
		}
	}
	return dirs, err
}

// mountTrashDirs lists the trash directories of uid at top that exist and pass the checks:
// $top/.Trash/$uid and $top/.Trash-$uid, both if both are there, as the spec asks.
func mountTrashDirs(top string, uid int) []string {
	topFD, err := openTrashDirAt(unix.AT_FDCWD, top, true, false)
	if err != nil {
		return nil
	}
	defer topFD.Close()
	var dirs []string
	for _, open := range []func(*os.File, int, bool) (*os.File, string, error){openSharedTrash, openOwnTrash} {
		if d, rel, err := open(topFD, uid, false); err == nil {
			d.Close()
			dirs = append(dirs, filepath.Join(top, rel))
		}
	}
	return dirs
}

// existingAncestor is path or its closest ancestor that exists: where a directory made at
// path would be.
func existingAncestor(path string) string {
	for {
		if _, err := os.Stat(path); err == nil {
			return path
		}
		parent := filepath.Dir(path)
		if parent == path {
			return path
		}
		path = parent
	}
}

// mountTop is the top of the filesystem dir is on: dir or its highest ancestor on device dev,
// found walking up until the device changes. dir must have no symlinks in it.
func mountTop(dir string, dev uint64) string {
	for {
		parent := filepath.Dir(dir)
		if parent == dir {
			return dir
		}
		if d, err := deviceOf(parent, true); err != nil || d != dev {
			return dir
		}
		dir = parent
	}
}

// mountTrash opens the user uid's trash directory at topdir, by the spec's rules, and
// returns it with its path: $topdir/.Trash/$uid if it passes openSharedTrash's checks, else
// $topdir/.Trash-$uid. If create, the one it uses is made when missing.
func mountTrash(topdir string, uid int, create bool) (*os.File, string, error) {
	own := filepath.Join(topdir, ".Trash-"+strconv.Itoa(uid)) // Tried last: named in errors
	topFD, err := openTrashDirAt(unix.AT_FDCWD, topdir, true, false)
	if err != nil {
		return nil, "", noTrashOr(own, false, err)
	}
	defer topFD.Close()
	if d, rel, err := openSharedTrash(topFD, uid, create); err == nil {
		return d, filepath.Join(topdir, rel), nil
	}
	d, rel, err := openOwnTrash(topFD, uid, create)
	if err != nil {
		return nil, "", noTrashOr(own, true, err)
	}
	return d, filepath.Join(topdir, rel), nil
}

// openSharedTrash opens .Trash/$uid in the directory top: .Trash must be a directory owned
// by root (trashAdminUID), not a symlink, with the sticky bit, and $uid a private directory
// of uid (see checkDir). It returns the path relative to top.
func openSharedTrash(top *os.File, uid int, create bool) (*os.File, string, error) {
	shared, err := openTrashDirAt(int(top.Fd()), ".Trash", false, false)
	if err != nil {
		return nil, "", err
	}
	defer shared.Close()
	st, err := statxAt(int(shared.Fd()), "")
	if err != nil {
		return nil, "", err
	}
	if int64(st.Uid) != int64(trashAdminUID) || st.Mode&unix.S_ISVTX == 0 {
		return nil, "", checkError{".Trash is not owned by root with the sticky bit"}
	}
	name := strconv.Itoa(uid)
	d, err := openTrashDirAt(int(shared.Fd()), name, false, create)
	if err != nil {
		return nil, "", err
	}
	if err := checkDir(d, uid, true); err != nil {
		d.Close()
		return nil, "", err
	}
	return d, filepath.Join(".Trash", name), nil
}

// openOwnTrash opens .Trash-$uid in the directory top, which must be a private directory of
// uid (see checkDir), made 0700 if create and missing.
func openOwnTrash(top *os.File, uid int, create bool) (*os.File, string, error) {
	name := ".Trash-" + strconv.Itoa(uid)
	d, err := openTrashDirAt(int(top.Fd()), name, false, create)
	if err != nil {
		return nil, "", err
	}
	if err := checkDir(d, uid, true); err != nil {
		d.Close()
		return nil, "", fmt.Errorf("%s %w", name, err)
	}
	return d, name, nil
}

// openTrashDirAt opens the directory name relative to dirfd, through a symlink only if
// follow (name is then a path; otherwise it should be one name). If create, it is first
// made, 0700, when missing.
func openTrashDirAt(dirfd int, name string, follow, create bool) (*os.File, error) {
	if create {
		err := ignoringEINTR(func() error { return unix.Mkdirat(dirfd, name, 0700) })
		if err != nil && !errors.Is(err, unix.EEXIST) {
			return nil, &fs.PathError{Op: "mkdir", Path: name, Err: err}
		}
	}
	flags := unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
	if !follow {
		flags |= unix.O_NOFOLLOW
	}
	var fd int
	err := ignoringEINTR(func() (err error) {
		fd, err = unix.Openat(dirfd, name, flags, 0)
		return err
	})
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return nil, checkError{name + " is a symlink or not a directory"}
	}
	if err != nil {
		return nil, &fs.PathError{Op: "open", Path: name, Err: err}
	}
	return os.NewFile(uintptr(fd), name), nil
}

// checkDir returns an error unless the open directory d is owned by uid and, if private,
// gives no access to anyone else.
func checkDir(d *os.File, uid int, private bool) error {
	st, err := statxAt(int(d.Fd()), "")
	if err != nil {
		return err
	}
	switch {
	case st.Mask&unix.STATX_UID == 0 || int64(st.Uid) != int64(uid):
		return checkError{fmt.Sprintf("is not owned by user %d", uid)}
	case private && st.Mode&0077 != 0:
		return checkError{fmt.Sprintf("is open to other users (mode %04o)", st.Mode&07777)}
	}
	return nil
}

// trashSubdirs opens files/ and info/ of the open trash directory d, at path, making them
// where missing if create; each must be a directory of ours, not a symlink.
func trashSubdirs(d *os.File, path, top string, create bool) (*openTrash, error) {
	t := &openTrash{dir: path, top: top}
	for _, sub := range []struct {
		name string
		f    **os.File
	}{{"files", &t.files}, {"info", &t.info}} {
		s, err := openTrashDirAt(int(d.Fd()), sub.name, false, create)
		if err == nil {
			if err = checkDir(s, trashUID(), false); err != nil {
				s.Close()
				err = fmt.Errorf("%s %w", sub.name, err)
			}
		}
		if err != nil {
			if t.files != nil {
				t.files.Close()
			}
			return nil, noTrashOr(path, false, fmt.Errorf("%s: %w", path, err))
		}
		*sub.f = s
	}
	return t, nil
}

// statxAt describes name in the directory dirfd without following a symlink, or dirfd
// itself when name is empty.
func statxAt(dirfd int, name string) (*unix.Statx_t, error) {
	flags := unix.AT_SYMLINK_NOFOLLOW
	if name == "" {
		flags |= unix.AT_EMPTY_PATH
	}
	var st unix.Statx_t
	if err := ignoringEINTR(func() error {
		return unix.Statx(dirfd, name, flags, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &st)
	}); err != nil {
		return nil, err
	}
	return &st, nil
}

// idAt is the identity of name in the directory dirfd, or zero if it cannot be read.
func idAt(dirfd int, name string) fileID {
	st, err := statxAt(dirfd, name)
	if err != nil {
		return fileID{}
	}
	return statxID(st)
}

// renameNoReplaceAt renames oldpath (relative to olddirfd) to newpath (relative to newdirfd)
// only if nothing is at newpath; if something is, it stays and the error is errAppeared.
// On a filesystem without RENAME_NOREPLACE it reserves newpath first, as
// renameIntoReservation does, never replacing silently.
func renameNoReplaceAt(olddirfd int, oldpath string, newdirfd int, newpath string) error {
	err := renameAt2(olddirfd, oldpath, newdirfd, newpath, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		err = renameIntoReservationAt(olddirfd, oldpath, newdirfd, newpath)
	}
	if errors.Is(err, unix.EEXIST) {
		return errAppeared
	}
	return err
}

// renameIntoReservationAt is renameIntoReservation relative to directory descriptors: it
// creates newpath exclusively (an empty file, or an empty directory for a directory), then
// renames oldpath over this placeholder of its own, which it removes again if the rename
// fails and it is still the one it made.
func renameIntoReservationAt(olddirfd int, oldpath string, newdirfd int, newpath string) error {
	st, err := statxAt(olddirfd, oldpath)
	if err != nil {
		return err
	}
	isDir := st.Mode&unix.S_IFMT == unix.S_IFDIR
	if isDir {
		err = ignoringEINTR(func() error { return unix.Mkdirat(newdirfd, newpath, 0700) })
	} else {
		var fd int
		err = ignoringEINTR(func() (err error) {
			fd, err = unix.Openat(newdirfd, newpath, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
			return err
		})
		if err == nil {
			err = unix.Close(fd)
		}
	}
	if err != nil {
		return err
	}
	reserved := idAt(newdirfd, newpath)
	err = renameAt2(olddirfd, oldpath, newdirfd, newpath, 0)
	if err != nil && reserved.known() && idAt(newdirfd, newpath) == reserved {
		flags := 0
		if isDir {
			flags = unix.AT_REMOVEDIR
		}
		if rmErr := unix.Unlinkat(newdirfd, newpath, flags); rmErr != nil {
			err = fmt.Errorf("%w; removing the placeholder: %w", err, rmErr)
		}
	}
	return err
}

// trashName is the n-th name tried for base in a trash: base, then base.2, base.3… cut short
// (at a character boundary) so that its .trashinfo name fits in a directory entry.
func trashName(base string, n int) string {
	suffix := ""
	if n > 1 {
		suffix = "." + strconv.Itoa(n)
	}
	limit := 255 - len(".trashinfo") - len(suffix)
	if len(base) > limit {
		cut := limit
		for cut > 0 && !utf8.RuneStart(base[cut]) {
			cut--
		}
		if cut == 0 { // Not UTF-8: cut anywhere
			cut = limit
		}
		base = base[:cut]
	}
	return base + suffix
}

// writeTrashInfo creates the .trashinfo name in the directory info exclusively (an
// existing one is EEXIST), writes content and flushes it and info to disk, so that the item
// never reaches the trash before its record. It returns the identity of the file it made,
// read from its descriptor. On failure, what it made is removed.
func writeTrashInfo(info *os.File, name, content string) (fileID, error) {
	var fd int
	err := ignoringEINTR(func() (err error) {
		fd, err = unix.Openat(int(info.Fd()), name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
		return err
	})
	if err != nil {
		return fileID{}, err
	}
	f := os.NewFile(uintptr(fd), name)
	var id fileID
	_, err = f.WriteString(content)
	if err == nil {
		err = f.Sync()
	}
	// Once written (or failed), so that its change time is final; also the identity by
	// which a failed one is removed below.
	if st, statErr := statxAt(fd, ""); statErr == nil {
		id = statxID(st)
	} else if err == nil {
		err = statErr
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = info.Sync() // The record's directory entry
	}
	if err != nil {
		if rmErr := removeTrashInfo(int(info.Fd()), name, id); rmErr != nil {
			err = fmt.Errorf("%w; %w", err, rmErr)
		}
		return fileID{}, err
	}
	return id, nil
}

// removeTrashInfo removes the .trashinfo name of the directory infoFD if it is still id,
// the one Twin made.
func removeTrashInfo(infoFD int, name string, id fileID) error {
	if !id.known() || idAt(infoFD, name) != id {
		return nil // Not ours any more: never removed
	}
	if err := unix.Unlinkat(infoFD, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("removing %s: %w", name, err)
	}
	return nil
}

// untrash puts it back at its original path by one rename that replaces nothing: it is
// refused if something is there now, if the item in the trash is no longer the one trashed,
// if its folder is gone (errOriginGone) or inside the trash, if it is on another filesystem
// (it is never copied), or, from a filesystem's trash, if the path leads outside that
// filesystem's top.
// Then its .trashinfo is removed.
func untrash(it trashedItem) error {
	if !filepath.IsAbs(it.originalPath) {
		return fmt.Errorf("restore %s: its original location is unknown", it.name)
	}
	folder, base := filepath.Dir(it.originalPath), filepath.Base(it.originalPath)
	// The folder is opened once, and the item renamed into it through that descriptor, so a
	// folder swapped for a symlink after the checks is never followed.
	dir, err := openTrashDirAt(unix.AT_FDCWD, folder, true, false)
	if errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("restore %s: %w (%s)", it.originalPath, errOriginGone, folder)
	} else if err != nil {
		return fmt.Errorf("restore %s: %w", it.originalPath, err)
	}
	defer dir.Close()
	if it.top != "" {
		real, err := fdPath(dir)
		if err != nil {
			return fmt.Errorf("restore %s: %w", it.originalPath, err)
		}
		if !insideDir(real, it.top) { // Which a top of "/" holds everything of
			return fmt.Errorf("restore %s: it leads outside %s, the filesystem of its trash", it.originalPath, it.top)
		}
	}

	t, err := reopenTrash(it)
	if err != nil {
		return fmt.Errorf("restore %s: %w", it.originalPath, err)
	}
	defer t.close()
	// Never back into the trash itself (a record saying it came from inside the trash).
	if err := notInside(dir, t.files); err != nil {
		return fmt.Errorf("restore %s: %w", it.originalPath, err)
	}
	filesFD := int(t.files.Fd())
	if !it.id.known() {
		return fmt.Errorf("restore %s: the item in the trash cannot be told from another one put there under its name; copy it out instead", it.originalPath)
	}
	if !stillUnchanged(it.id, idAt(filesFD, it.name)) {
		return fmt.Errorf("restore %s: it changed in the trash since it was trashed", it.originalPath)
	}
	// The record to remove once it is out: the one made or listed, or else the one there now,
	// before the rename (no other item can make one of its name while it is in files/).
	infoName := it.name + ".trashinfo"
	record := it.infoID
	if !record.known() {
		record = idAt(int(t.info.Fd()), infoName)
	}
	if sameDev(t.files, dir) != nil {
		return fmt.Errorf("restore %s: it is on another filesystem than the trash; copy it out instead", it.originalPath)
	}
	err = renameNoReplaceAt(filesFD, it.name, int(dir.Fd()), base)
	switch {
	case errors.Is(err, errAppeared):
		return fmt.Errorf("restore %s: something else is there now; nothing was overwritten", it.originalPath)
	case errors.Is(err, unix.EXDEV):
		return fmt.Errorf("restore %s: it is on another filesystem than the trash; copy it out instead", it.originalPath)
	case errors.Is(err, unix.ENOENT) && idAt(filesFD, it.name).known():
		return fmt.Errorf("restore %s: %w (%s)", it.originalPath, errOriginGone, folder)
	case err != nil:
		return fmt.Errorf("restore %s: %w", it.originalPath, err)
	}
	// Only while it is still that record: one made since is another item's.
	if err := removeTrashInfo(int(t.info.Fd()), infoName, record); err != nil {
		return fmt.Errorf("restore %s: restored, but its record %s is left: %w", it.originalPath, it.infoPath(), err)
	}
	return nil
}

// notInside returns an error if the open directory dir is the trash directory that holds the
// open files/ directory files, or is inside it. It compares identities (device and inode),
// walking up from dir through ".." one directory at a time, so neither a symlink nor
// another name of the same directory (a bind mount) gets past it.
func notInside(dir, files *os.File) error {
	trashFD, err := openTrashDirAt(int(files.Fd()), "..", false, false)
	if err != nil {
		return err
	}
	defer trashFD.Close()
	st, err := statxAt(int(trashFD.Fd()), "")
	if err != nil {
		return err
	}
	trash := statxID(st)
	if !trash.known() {
		return errors.New("cannot tell the trash directory's identity")
	}
	cur := dir
	defer func() {
		if cur != dir {
			cur.Close()
		}
	}()
	for range 4096 {
		st, err := statxAt(int(cur.Fd()), "")
		if err != nil {
			return err
		}
		id := statxID(st)
		if id.same(trash) {
			return errors.New("its folder is inside the trash")
		}
		parent, err := openTrashDirAt(int(cur.Fd()), "..", false, false)
		if err != nil {
			return err
		}
		if cur != dir {
			cur.Close()
		}
		cur = parent
		pst, err := statxAt(int(parent.Fd()), "")
		if err != nil {
			return err
		}
		if statxID(pst).same(id) { // The root: its ".." is itself
			return nil
		}
	}
	return errors.New("its folder is too deep to tell whether it is inside the trash")
}

// fdPath is the path the open directory d is at now, as the kernel tells it.
func fdPath(d *os.File) (string, error) {
	p, err := os.Readlink("/proc/self/fd/" + strconv.Itoa(int(d.Fd())))
	if err != nil {
		return "", fmt.Errorf("cannot tell where %s is: %w", d.Name(), err)
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("cannot tell where %s is: %q", d.Name(), p)
	}
	return p, nil
}

// sameDev returns an error unless the open files a and b are on the same device.
func sameDev(a, b *os.File) error {
	sa, err := statxAt(int(a.Fd()), "")
	if err != nil {
		return err
	}
	sb, err := statxAt(int(b.Fd()), "")
	if err != nil {
		return err
	}
	if sa.Dev_major != sb.Dev_major || sa.Dev_minor != sb.Dev_minor {
		return unix.EXDEV
	}
	return nil
}

// reopenTrash opens the trash of it, with the same checks as when trashing into it, and
// without making anything.
func reopenTrash(it trashedItem) (*openTrash, error) {
	if it.top == "" {
		d, err := openTrashDirAt(unix.AT_FDCWD, it.trashDir, true, false)
		if err != nil {
			return nil, err
		}
		defer d.Close()
		if err := checkDir(d, trashUID(), false); err != nil {
			return nil, fmt.Errorf("%s %w", it.trashDir, err)
		}
		return trashSubdirs(d, it.trashDir, "", false)
	}
	topFD, err := openTrashDirAt(unix.AT_FDCWD, it.top, true, false)
	if err != nil {
		return nil, err
	}
	defer topFD.Close()
	rel, err := filepath.Rel(it.top, it.trashDir)
	if err != nil {
		return nil, err
	}
	open := openOwnTrash
	if rel == filepath.Join(".Trash", strconv.Itoa(trashUID())) {
		open = openSharedTrash
	}
	d, got, err := open(topFD, trashUID(), false)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	if got != rel {
		return nil, fmt.Errorf("%s is not a trash directory of user %d", it.trashDir, trashUID())
	}
	return trashSubdirs(d, it.trashDir, it.top, false)
}

// listTrash reads the entries of the trash directory trash, sorted by name. It is tolerant:
// a .trashinfo that cannot be read or parsed, one without its file and a file without its
// .trashinfo are listed with their err set. The trash is read through descriptors opened
// with the checks of trashing (see reopenTrash), so a files/ or info/ that is a symlink is
// never followed. The error is for a trash that cannot be read at all or fails the checks;
// a trash that does not exist is empty.
func listTrash(trash string) ([]trashEntry, error) {
	trash = filepath.Clean(trash)
	// Relative paths start from top, or for the home trash from $XDG_DATA_HOME.
	top, from := trashTop(trash), filepath.Dir(trash)
	if home, err := homeTrashDir(); err == nil && home == trash {
		top = ""
	} else {
		from = top
	}
	t, err := reopenTrash(trashedItem{trashDir: trash, top: top})
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("list the trash %s: %w", trash, err)
	}
	defer t.close()
	infos, err := t.info.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("list the trash %s: %w", trash, err)
	}
	files, err := t.files.Readdirnames(-1)
	if err != nil {
		return nil, fmt.Errorf("list the trash %s: %w", trash, err)
	}
	inFiles := make(map[string]bool, len(files))
	for _, f := range files {
		inFiles[f] = true
	}

	filesFD := int(t.files.Fd())
	var entries []trashEntry
	for _, info := range infos {
		name, ok := strings.CutSuffix(info, ".trashinfo")
		if !ok || name == "" {
			continue // Not a record
		}
		e := trashEntry{trashedItem: trashedItem{trashDir: trash, top: top, name: name}}
		e.infoID = idAt(int(t.info.Fd()), info)
		e.originalPath, e.deleted, e.err = readTrashInfo(t.info, info, e.infoPath(), from, top != "")
		if !inFiles[name] {
			e.err = errors.Join(e.err, errors.New("its file is missing from the trash"))
		} else {
			e.id = idAt(filesFD, name)
		}
		delete(inFiles, name)
		entries = append(entries, e)
	}
	for name := range inFiles {
		e := trashEntry{trashedItem: trashedItem{trashDir: trash, top: top, name: name}}
		e.id = idAt(filesFD, name)
		e.err = errors.New("it has no .trashinfo: its original location is unknown")
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b trashEntry) int { return strings.Compare(a.name, b.name) })
	return entries, nil
}

// trashTop is the top of the filesystem whose trash is trash: the parent of $topdir/.Trash-$uid,
// the grandparent of $topdir/.Trash/$uid.
func trashTop(trash string) string {
	parent := filepath.Dir(trash)
	if filepath.Base(parent) == ".Trash" {
		return filepath.Dir(parent)
	}
	return parent
}

// trashInfoMax is the largest .trashinfo readTrashInfo reads; a bigger one is not one of ours.
const trashInfoMax = 64 << 10

// readTrashInfo reads the .trashinfo name of the open directory info, at path: the original path,
// absolute (a relative one is from from), and the deletion date, zero if missing or
// malformed. In a filesystem's trash (relativeOnly) an absolute path is refused: it could
// send a restore anywhere.
func readTrashInfo(info *os.File, name, path, from string, relativeOnly bool) (string, time.Time, error) {
	var fd int
	err := ignoringEINTR(func() (err error) {
		fd, err = unix.Openat(int(info.Fd()), name, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		return err
	})
	if err != nil {
		return "", time.Time{}, &fs.PathError{Op: "open", Path: path, Err: err}
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, trashInfoMax+1))
	if err != nil {
		return "", time.Time{}, err
	}
	if len(data) > trashInfoMax {
		return "", time.Time{}, fmt.Errorf("%s is too large for a .trashinfo", path)
	}
	original, deleted, err := parseTrashInfo(string(data))
	if err != nil {
		return "", deleted, fmt.Errorf("%s: %w", path, err)
	}
	if filepath.IsAbs(original) {
		if relativeOnly {
			return "", deleted, fmt.Errorf("%s: an absolute Path in a filesystem's trash", path)
		}
		return filepath.Clean(original), deleted, nil
	}
	return filepath.Join(from, original), deleted, nil
}

// parseTrashInfo parses a .trashinfo: its first line must be "[Trash Info]", and the first
// Path= and DeletionDate= of that group count. The path is decoded but may be relative.
func parseTrashInfo(content string) (string, time.Time, error) {
	lines := strings.Split(strings.TrimPrefix(content, "\xef\xbb\xbf"), "\n")
	if strings.TrimSpace(lines[0]) != "[Trash Info]" {
		return "", time.Time{}, errors.New(`does not start with "[Trash Info]"`)
	}
	var rawPath, rawDate string
	var hasPath, hasDate bool
	for _, line := range lines[1:] {
		line = strings.TrimRight(line, "\r")
		if strings.HasPrefix(line, "[") {
			break // Another group
		}
		if v, ok := strings.CutPrefix(line, "Path="); ok && !hasPath {
			rawPath, hasPath = v, true
		} else if v, ok := strings.CutPrefix(line, "DeletionDate="); ok && !hasDate {
			rawDate, hasDate = v, true
		}
	}
	var deleted time.Time
	// The second layout is the one of the spec's own example, which some trashes wrote.
	for _, layout := range []string{trashDateLayout, "20060102T15:04:05"} {
		if t, err := time.ParseInLocation(layout, strings.TrimSpace(rawDate), time.Local); err == nil {
			deleted = t
			break
		}
	}
	if !hasPath || rawPath == "" {
		return "", deleted, errors.New("has no Path")
	}
	original, err := url.PathUnescape(rawPath)
	if err != nil {
		return "", deleted, fmt.Errorf("bad Path: %w", err)
	}
	if strings.ContainsRune(original, 0) {
		return "", deleted, errors.New("has a NUL in its Path")
	}
	if !filepath.IsAbs(original) && slices.Contains(strings.Split(original, "/"), "..") {
		return "", deleted, errors.New(`has ".." in its relative Path`)
	}
	return original, deleted, nil
}

// encodeTrashPath percent-encodes p for a .trashinfo, byte by byte as URLs do: every byte
// but the unreserved ones and "/" (a stricter set than RFC 2396's, which any decoder reads).
func encodeTrashPath(p string) string {
	const hex = "0123456789ABCDEF"
	var b strings.Builder
	for i := 0; i < len(p); i++ {
		c := p[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' || strings.IndexByte("-._~/", c) >= 0 {
			b.WriteByte(c)
			continue
		}
		b.WriteByte('%')
		b.WriteByte(hex[c>>4])
		b.WriteByte(hex[c&15])
	}
	return b.String()
}
