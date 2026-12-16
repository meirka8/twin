package main

import (
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// batchPlan is the result of checking a copy/move batch against its destination.
type batchPlan struct {
	clean     []file         // Destination is free
	conflicts []fileConflict // Destination already exists
	rejected  []string       // Why individual files can never be transferred
}

// resolvePath resolves symlinks in the parent directories of path, so that two paths
// reaching the same location through different links compare equal. The last element
// is kept as is: a symlink being copied is the link itself, not its target.
func resolvePath(path string) string {
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return filepath.Clean(path)
	}
	return filepath.Join(dir, filepath.Base(path))
}

// checkTransfer returns an error if src must never be copied or moved to dst.
func checkTransfer(src file, dst string) error {
	if src.IsParent {
		return fmt.Errorf("%s: cannot operate on the parent entry", src.Name)
	}
	if err := unchanged(src); err != nil {
		return err
	}
	srcPath := resolvePath(src.Path)
	dstPath := resolvePath(dst)
	if srcPath == dstPath {
		return fmt.Errorf("%s: source and destination are the same", src.Name)
	}
	if src.IsDir && !src.IsSymlink && strings.HasPrefix(dstPath, srcPath+string(filepath.Separator)) {
		return fmt.Errorf("%s: cannot copy a directory into itself", src.Name)
	}
	if sameFile(src, dst) {
		return fmt.Errorf("%s: destination is the same file as the source", src.Name)
	}
	return nil
}

// sameFile reports whether writing src to dst would overwrite src itself under another
// name: a hard link, or a symlink on either side. A symlink source is copied as a link,
// so for it only dst being the link's own target is a problem.
func sameFile(src file, dst string) bool {
	srcInfo, err := os.Stat(src.Path)
	if err != nil {
		return false
	}
	stat := os.Stat
	if src.IsSymlink {
		stat = os.Lstat
	}
	dstInfo, err := stat(dst)
	return err == nil && os.SameFile(srcInfo, dstInfo)
}

// planBatch sorts a copy/move batch into files that can go straight to destDir, files
// that would overwrite something, and files that must be refused. It touches nothing.
func planBatch(sources []file, destDir string) batchPlan {
	var plan batchPlan
	for _, src := range sources {
		dst := filepath.Join(destDir, src.Name)
		if err := checkTransfer(src, dst); err != nil {
			plan.rejected = append(plan.rejected, err.Error())
			continue
		}
		_, err := os.Lstat(dst)
		switch {
		case err == nil:
			plan.conflicts = append(plan.conflicts, fileConflict{Source: src, Destination: dst})
		case os.IsNotExist(err):
			plan.clean = append(plan.clean, src)
		default:
			plan.rejected = append(plan.rejected, fmt.Sprintf("%s: %v", src.Name, err))
		}
	}
	return plan
}

// transferFiles copies or moves every file into destDir, overwriting existing entries.
// It keeps going after a failure and returns all errors joined.
func transferFiles(files []file, destDir string, move bool) error {
	var errs []error
	for _, src := range files {
		dst := filepath.Join(destDir, src.Name)
		if err := checkTransfer(src, dst); err != nil {
			errs = append(errs, err)
			continue
		}
		var err error
		switch {
		case move:
			err = moveFile(src.Path, dst)
		case src.IsSymlink:
			err = copySymlink(src.Path, dst)
		case src.IsDir:
			err = copyDir(src.Path, dst)
		default:
			err = copyFile(src.Path, dst)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", src.Name, err))
		}
	}
	return errors.Join(errs...)
}

// rename is os.Rename, swapped out in tests to simulate a move across filesystems.
var rename = os.Rename

// moveFile moves src to dst. A directory moved onto an existing directory is merged into
// it entry by entry. Across filesystems, where rename fails with EXDEV, src is copied,
// the copy is flushed to disk, and only then is src removed.
func moveFile(src, dst string) error {
	err := rename(src, dst)
	if err == nil {
		return nil
	}
	srcInfo, statErr := os.Lstat(src)
	if statErr != nil {
		return err
	}
	dstInfo, statErr := os.Lstat(dst)
	dstExists := statErr == nil
	// Rename refuses to replace a non-empty directory, and cannot cross filesystems.
	mergeable := errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.EXDEV)
	if mergeable && srcInfo.IsDir() && dstExists && dstInfo.IsDir() {
		return mergeDir(src, dst)
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	return moveAcrossDevices(src, dst, srcInfo, dstExists)
}

// mergeDir moves every entry of the directory src into the existing directory dst,
// then removes src. It stops at the first entry that fails.
func mergeDir(src, dst string) error {
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := moveFile(filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())); err != nil {
			return err
		}
	}
	return os.Remove(src)
}

// moveAcrossDevices copies src to dst on another filesystem and removes src once the
// copy is on disk. If the copy fails, src is untouched and a dst that did not exist
// before is removed again, so no partial copy is left behind.
func moveAcrossDevices(src, dst string, srcInfo os.FileInfo, dstExists bool) error {
	var err error
	switch {
	case srcInfo.Mode()&os.ModeSymlink != 0:
		err = copySymlink(src, dst)
	case srcInfo.IsDir():
		err = copyDir(src, dst)
	default:
		err = copyFile(src, dst)
	}
	if err == nil {
		err = syncFS(filepath.Dir(dst))
	}
	if err != nil {
		if !dstExists {
			if rmErr := removeTree(dst); rmErr != nil {
				err = errors.Join(err, fmt.Errorf("removing the partial copy %s: %w", dst, rmErr))
			}
		}
		return err
	}
	if err := removeTree(src); err != nil {
		return fmt.Errorf("copied to %s, but removing the source failed: %w", dst, err)
	}
	return nil
}

// removeTree removes path like os.RemoveAll. If that fails, it makes every directory
// under path owner-writable, since read-only directories (which copyDir recreates)
// cannot be emptied, and tries again.
func removeTree(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	// WalkDir visits a directory before reading it, so it is readable by then.
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			if info, err := d.Info(); err == nil {
				_ = os.Chmod(p, info.Mode()|0700)
			}
		}
		return nil // Best effort: RemoveAll below reports what is still in the way
	})
	return os.RemoveAll(path)
}

// syncFS flushes the filesystem holding dir to disk.
func syncFS(dir string) error {
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer f.Close()
	return unix.Syncfs(int(f.Fd()))
}

// copyFile copies the regular file src to dst, keeping its mode and modification time.
// It writes a temporary file next to dst and renames it into place, so an existing dst
// is either replaced whole or left as it was, never half-written. Replacing means an
// existing dst is a new file: it is owned by the user, loses its ACLs and xattrs, a
// symlink there is replaced rather than written through, other hard links to it keep
// the old content, and the destination directory must be writable.
func copyFile(src, dst string) (err error) {
	info, err := os.Lstat(src)
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() { // Opening a FIFO would block, a device would never end
		return fmt.Errorf("%s: not a regular file", src)
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	// Not named after dst: a long name plus a suffix could exceed NAME_MAX.
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".twin-copy-*")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			tmp.Close()
			if rmErr := os.Remove(tmp.Name()); rmErr != nil {
				err = errors.Join(err, rmErr)
			}
		}
	}()

	if _, err = io.Copy(tmp, in); err != nil {
		return err
	}
	if err = tmp.Chmod(info.Mode()); err != nil {
		return err
	}
	if err = tmp.Close(); err != nil { // Delayed write errors surface here
		return err
	}
	if err = os.Chtimes(tmp.Name(), time.Time{}, info.ModTime()); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), dst)
}

// copyDir recursively copies a directory from src to dst, merging into dst if it exists.
// A directory it creates gets the mode and modification time of src.
func copyDir(src, dst string) error {
	sourceInfo, err := os.Stat(src)
	if err != nil {
		return err
	}
	dstInfo, err := os.Lstat(dst)
	created := os.IsNotExist(err)
	if err == nil && dstInfo.Mode()&os.ModeSymlink != 0 {
		// MkdirAll would follow it and merge into whatever the link points at.
		return fmt.Errorf("%s: destination is a symlink, not a directory", dst)
	}

	// Owner-writable while it is filled, so a read-only source can still be copied.
	if err := os.MkdirAll(dst, 0700); err != nil {
		return err
	}

	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}

	for _, entry := range entries {
		srcPath := filepath.Join(src, entry.Name())
		dstPath := filepath.Join(dst, entry.Name())

		switch {
		case entry.Type()&os.ModeSymlink != 0:
			err = copySymlink(srcPath, dstPath)
		case entry.IsDir():
			err = copyDir(srcPath, dstPath)
		default:
			err = copyFile(srcPath, dstPath)
		}
		if err != nil {
			return err
		}
	}
	if !created {
		return nil // Merged into an existing directory: leave its own attributes alone
	}
	if err := os.Chmod(dst, sourceInfo.Mode()); err != nil {
		return err
	}
	// Last, since adding the entries above updated the modification time.
	return os.Chtimes(dst, time.Time{}, sourceInfo.ModTime())
}

// copySymlink recreates the symlink src at dst with the same target, replacing an
// existing file, link or empty directory at dst.
func copySymlink(src, dst string) error {
	target, err := os.Readlink(src)
	if err != nil {
		return err
	}
	if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
		return err
	}
	return os.Symlink(target, dst)
}

// readDirectory lists the entries of a local directory, in no particular order (see listDir).
// An entry removed while the directory is read is left out. One that cannot be read
// otherwise is listed with only its name and type, and the error says which and how many.
func readDirectory(dirPath string) ([]file, error) {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil, err
	}
	return entryFiles(dirPath, entries)
}

// entryFiles describes the entries of dirPath, as read by os.ReadDir, for readDirectory.
func entryFiles(dirPath string, entries []os.DirEntry) ([]file, error) {
	var files []file
	var unreadable []error
	for _, entry := range entries {
		path := filepath.Join(dirPath, entry.Name())
		// One statx gives both what the pane shows and the identity operations check
		// against, so the two always describe the same file.
		st, err := statx(path, false)
		if errors.Is(err, fs.ErrNotExist) {
			continue // Gone since the directory was read
		}
		if err != nil {
			unreadable = append(unreadable, &fs.PathError{Op: "statx", Path: path, Err: err})
			files = append(files, file{Name: entry.Name(), Path: path, Mode: entry.Type(), IsDir: entry.IsDir(), IsSymlink: entry.Type()&fs.ModeSymlink != 0})
			continue
		}

		mode := statxMode(st.Mode)
		isSymlink := mode&fs.ModeSymlink != 0
		isDir, broken := mode.IsDir(), false
		if isSymlink {
			// A link to a directory is entered like one; a broken link stays a file.
			target, err := os.Stat(path)
			if err == nil {
				isDir = target.IsDir()
			}
			// Gone, a loop, or a path through a file. A target Twin may not look at is not
			// known to be broken.
			broken = errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ELOOP) || errors.Is(err, syscall.ENOTDIR)
		}

		var target, owner string
		if isSymlink {
			target, _ = os.Readlink(path) // Only shown: a link that cannot be read shows none
		}
		if st.Mask&unix.STATX_UID != 0 {
			owner = ownerName(st.Uid)
		}

		files = append(files, file{
			Name:       entry.Name(),
			Path:       path,
			Size:       int64(st.Size),
			Mode:       mode,
			ModTime:    time.Unix(st.Mtime.Sec, int64(st.Mtime.Nsec)),
			IsDir:      isDir,
			IsSymlink:  isSymlink,
			BrokenLink: broken,
			ID:         statxID(st),
			Owner:      owner,
			LinkTarget: target,
		})
	}

	switch len(unreadable) {
	case 0:
		return files, nil
	case 1:
		return files, unreadable[0]
	default:
		return files, fmt.Errorf("%w, and %d more entries of %s", unreadable[0], len(unreadable)-1, dirPath)
	}
}

// statx describes the local file at path, or a symlink's target if follow is set: its
// type, mode, size, times and identity.
func statx(path string, follow bool) (*unix.Statx_t, error) {
	flags := unix.AT_SYMLINK_NOFOLLOW
	if follow {
		flags = 0
	}
	var st unix.Statx_t
	if err := unix.Statx(unix.AT_FDCWD, path, flags, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// statxID is the identity in st; see fileID.
func statxID(st *unix.Statx_t) fileID {
	if st.Mask&unix.STATX_INO == 0 {
		return fileID{}
	}
	id := fileID{dev: unix.Mkdev(st.Dev_major, st.Dev_minor), ino: st.Ino}
	if st.Mask&unix.STATX_BTIME != 0 {
		id.btime = st.Btime.Sec*1e9 + int64(st.Btime.Nsec)
	}
	if st.Mask&unix.STATX_CTIME != 0 {
		id.ctime = st.Ctime.Sec*1e9 + int64(st.Ctime.Nsec)
	}
	return id
}

// statxMode converts the mode of a statx to a FileMode, as os.Lstat does.
func statxMode(m uint16) fs.FileMode {
	mode := fs.FileMode(m & 0777)
	switch m & unix.S_IFMT {
	case unix.S_IFDIR:
		mode |= fs.ModeDir
	case unix.S_IFLNK:
		mode |= fs.ModeSymlink
	case unix.S_IFIFO:
		mode |= fs.ModeNamedPipe
	case unix.S_IFSOCK:
		mode |= fs.ModeSocket
	case unix.S_IFCHR:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case unix.S_IFBLK:
		mode |= fs.ModeDevice
	}
	if m&unix.S_ISUID != 0 {
		mode |= fs.ModeSetuid
	}
	if m&unix.S_ISGID != 0 {
		mode |= fs.ModeSetgid
	}
	if m&unix.S_ISVTX != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}

// localID returns the identity of the local file at path, of a symlink's target if follow
// is set, or the zero fileID if it cannot be read.
func localID(path string, follow bool) fileID {
	st, err := statx(path, follow)
	if err != nil {
		return fileID{}
	}
	return statxID(st)
}

// unchanged returns an error if f is no longer at its path as it was listed: another
// program replaced or removed it since, or it cannot be looked at any more. An operation
// checks it right before it acts on f, so that it never acts on a file the user did not
// see; a file replaced in the instant between the check and the act is the one case left.
//
// Without a birth time on either side, the inode's change time must match too: some
// filesystems give a deleted file's inode number to the next file at once. A file that was
// only chmod'ed or written to is then refused as well, which is the safe mistake; the
// message says how to go on. One such mistake: a batch that deletes a file and a hard link
// of it refuses the second, since removing the first changed their shared inode's change
// time. A file whose identity the listing could not tell (another source, an entry it
// could not read) is not checked.
func unchanged(f file) error {
	if !f.ID.known() {
		return nil
	}
	now := localID(f.Path, false)
	same := f.ID.same(now)
	if same && (f.ID.btime == 0 || now.btime == 0) {
		same = f.ID.ctime == now.ctime
	}
	if !same {
		return fmt.Errorf("%s changed since it was listed; reload (or re-enter the directory) and try again", f.Name)
	}
	return nil
}

// checkFolderName returns an error unless name can be a new folder in the directory where
// it is typed: it must not be empty, ".", ".." or contain a "/", which would put the folder
// somewhere else.
func checkFolderName(name string) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return fmt.Errorf("create folder: %q is not a folder name", name)
	}
	return nil
}

// mountsFile lists the mounted filesystems; tests point it at a file of their own.
var mountsFile = "/proc/mounts"

// getMountedDrives returns the mount points of the removable drives and the other mounts
// under /media, /mnt and /run/media, sorted.
func getMountedDrives() ([]string, error) {
	content, err := os.ReadFile(mountsFile)
	if err != nil {
		return nil, fmt.Errorf("list the drives: %w", err)
	}
	return parseMounts(string(content)), nil
}

// driveRoots are the directories whose mounts are drives.
var driveRoots = []string{"/media", "/mnt", "/run/media"}

// parseMounts returns the drives among the mount points in content, in the format of
// /proc/mounts, sorted and without duplicates.
func parseMounts(content string) []string {
	var drives []string
	seen := make(map[string]struct{})
	for line := range strings.Lines(content) {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		mountPoint := unescapeMount(fields[1])
		isDrive := slices.ContainsFunc(driveRoots, func(root string) bool {
			return mountPoint == root || strings.HasPrefix(mountPoint, root+"/")
		})
		if _, ok := seen[mountPoint]; isDrive && !ok {
			seen[mountPoint] = struct{}{}
			drives = append(drives, mountPoint)
		}
	}
	sort.Strings(drives)
	return drives
}

// unescapeMount undoes the escaping of a field of /proc/mounts, where the kernel writes
// space, tab, newline and backslash (and any byte it chooses) as a backslash and three
// octal digits. Anything else is kept as it is.
func unescapeMount(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) && isOctal(s[i+1]) && isOctal(s[i+2]) && isOctal(s[i+3]) && s[i+1] <= '3' {
			b.WriteByte((s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0'))
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func isOctal(c byte) bool { return '0' <= c && c <= '7' }

// getStandardPaths returns common user directories.
func getStandardPaths() []string {
	home, err := os.UserHomeDir()
	if err != nil {
		return []string{}
	}

	paths := []string{home}
	dirs := []string{"Documents", "Downloads", "Desktop", "Pictures", "Music", "Videos"}

	for _, d := range dirs {
		p := filepath.Join(home, d)
		if _, err := os.Stat(p); err == nil {
			paths = append(paths, p)
		}
	}
	return paths
}
