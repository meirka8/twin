package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

// The trash browser's source: a pane on the trash lists, at its top (trashRoot), every item
// of every trash directory (trashDirs) in one listing, each under the name it had and with
// where it came from and when it was trashed (file.Trash). A trashed folder can be entered
// and browsed. Its paths are real local paths, in files/ of a trash directory, so it is
// localBacked: its files can be viewed and copied out to a local pane. Nothing is ever
// written into it, and nothing in it is changed through it except by the trash's own
// operations (trash_browser.go): restore, delete for good, empty.

// trashRoot is the path of the trash's top in a trash pane. It is no local path: the
// header shows it as it is.
const trashRoot = "Trash"

// errTrashReadOnly is why an operation that writes refuses a trash pane.
var errTrashReadOnly = errors.New("the trash can only be restored from or copied out of")

// trashSource is the trash, as a pane shows it. Every trash pane is on the same source;
// where "..", Esc and Backspace at its top take a pane back is the pane's own (pane.back).
type trashSource struct{}

var (
	_              = assertComparable[trashSource]
	_ statSource   = trashSource{}
	_ localBacked  = trashSource{}
	_ nestedSource = trashSource{}
)

func (trashSource) localBacked() {}

// isTrash reports whether src is the trash.
func isTrash(src Source) bool {
	_, ok := src.(trashSource)
	return ok
}

// List lists the top of the trash, or a folder inside a trashed folder. The top merges
// every trash directory; one that cannot be read is an error, and the others are still
// listed.
func (trashSource) List(dir string) ([]file, error) {
	if dir == trashRoot {
		return listTrashRoot()
	}
	if !insideTrashFiles(dir) {
		// Not a trash's path (one whose trash is gone lists as gone): the pane climbs out.
		return nil, fmt.Errorf("%s is not in the trash: %w", dir, fs.ErrNotExist)
	}
	return readDirectory(dir)
}

// Parent is the top for a trashed item, and the folder above anywhere deeper. At the top
// it is "", which is no directory of the trash: the ".." there leaves the trash (see
// Leave), for the pane knows where to.
func (trashSource) Parent(dir string) (string, bool) {
	if dir == trashRoot {
		return "", true
	}
	parent := filepath.Dir(dir)
	if isTrashFilesDir(parent) {
		return trashRoot, true
	}
	return parent, parent != dir
}

// Open opens a file of the trash for reading, as localFS does.
func (trashSource) Open(path string) (io.ReadCloser, error) { return localFS{}.Open(path) }

// Stat describes a path inside the trash, or where the pane came from; the top has no
// description.
func (trashSource) Stat(path string) (fs.FileInfo, error) {
	if path == trashRoot || path == "" {
		return nil, fmt.Errorf("%q: %w", path, fs.ErrInvalid)
	}
	return os.Stat(path)
}

// Leave takes a pane at the top back to the local filesystem.
func (trashSource) Leave(dir string) (Source, string, string, bool) {
	if dir != trashRoot {
		return nil, "", "", false
	}
	return localFS{}, "", "", true // To pane.back
}

// listTrashRoot lists the items of every trash directory (see trashEntryFile).
func listTrashRoot() ([]file, error) {
	var files []file
	dirs, err := trashDirs()
	errs := []error{err} // Without the mounts, the home trash is still listed
	for _, dir := range dirs {
		entries, err := listTrash(dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			files = append(files, trashEntryFile(e))
		}
	}
	return files, errors.Join(errs...)
}

// trashEntryFile is the entry e of the trash as a pane lists it: its file in files/,
// described as a local listing would (a symlink as a link), under the name it had before it
// was trashed (the name in files/ when that is not known), with e as its Trash record. Its
// identity is the one listTrash read through the trash's descriptors, so that every
// operation acts on that file only. An entry whose file is missing is listed with what is
// known, its record saying what is wrong.
func trashEntryFile(e trashEntry) file {
	path := e.filesPath()
	f := file{Name: e.name, Path: path}
	if info, err := os.Lstat(path); err == nil {
		if listed, _ := entryFiles(filepath.Dir(path), []os.DirEntry{fs.FileInfoToDirEntry(info)}); len(listed) == 1 {
			f = listed[0]
		}
		if e.id.known() && f.ID.known() && !f.ID.same(e.id) {
			e.err = errors.Join(e.err, errors.New("it changed while the trash was read; reread it"))
		}
	}
	f.ID = e.id
	if e.originalPath != "" {
		if base := filepath.Base(e.originalPath); base != "/" && base != "." {
			f.Name = base
		}
	}
	f.Trash = &e
	return f
}

// isTrashFilesDir reports, by its path alone, whether dir is the files/ of a trash
// directory: the home trash's, or one at a filesystem's top (.Trash-$uid or .Trash/$uid).
func isTrashFilesDir(dir string) bool {
	if filepath.Base(dir) != "files" {
		return false
	}
	trash := filepath.Dir(dir)
	if home, err := homeTrashDir(); err == nil && trash == home {
		return true
	}
	uid := strconv.Itoa(trashUID())
	return filepath.Base(trash) == ".Trash-"+uid ||
		filepath.Base(trash) == uid && filepath.Base(filepath.Dir(trash)) == ".Trash"
}

// insideTrashFiles reports, by its path alone, whether dir is inside an item of a trash
// directory: below its files/ (see isTrashFilesDir).
func insideTrashFiles(dir string) bool {
	dir = filepath.Clean(dir)
	for at := filepath.Dir(dir); at != dir; dir, at = at, filepath.Dir(at) {
		if isTrashFilesDir(at) {
			return true
		}
	}
	return false
}

// trashMountTypes are the filesystem types whose mounts may hold a trash the browser lists:
// local disk filesystems and tmpfs. Anything else (the kernel's own, read-only images,
// container layers, network and FUSE filesystems, which could hang the listing) is never
// looked at, even under the drive folders.
var trashMountTypes = []string{
	"ext2", "ext3", "ext4", "xfs", "btrfs", "f2fs", "bcachefs", "zfs", "vfat", "exfat",
	"ntfs", "ntfs3", "fuseblk", "hfsplus", "jfs", "nilfs2", "tmpfs",
}

// mountEntry is a line of /proc/mounts: where a filesystem is mounted, and its type.
type mountEntry struct {
	point, kind string
}

// readMounts reads the mounts from mountsFile.
func readMounts() ([]mountEntry, error) {
	content, err := os.ReadFile(mountsFile)
	if err != nil {
		return nil, fmt.Errorf("list the mounts: %w", err)
	}
	var mounts []mountEntry
	for line := range strings.Lines(string(content)) {
		if fields := strings.Fields(line); len(fields) >= 3 {
			mounts = append(mounts, mountEntry{point: unescapeMount(fields[1]), kind: fields[2]})
		}
	}
	return mounts, nil
}

// trashMountTops are the tops of the filesystems whose trash directories the browser looks
// for: every mount of a type in trashMountTypes (the drives, a separate /data partition,
// /tmp), sorted, each once.
func trashMountTops() ([]string, error) {
	mounts, err := readMounts()
	var tops []string
	for _, mt := range mounts {
		if slices.Contains(trashMountTypes, mt.kind) && filepath.IsAbs(mt.point) && !slices.Contains(tops, mt.point) {
			tops = append(tops, mt.point)
		}
	}
	slices.Sort(tops)
	return tops, err
}

// uniqueNames refuses a batch of action in which two files have the same name: they would
// go to the same place. Only the trash lists such files.
func uniqueNames(action string, files []file) error {
	seen := make(map[string]bool, len(files))
	var twice []string
	for _, f := range files {
		if seen[f.Name] && !slices.Contains(twice, f.Name) {
			twice = append(twice, f.Name)
		}
		seen[f.Name] = true
	}
	switch len(twice) {
	case 0:
		return nil
	case 1:
		return fmt.Errorf("%s: more than one of the items is called %s; take them one at a time", action, twice[0])
	}
	return fmt.Errorf("%s: more than one of the items is called %s and more; take them one at a time", action, twice[0])
}
