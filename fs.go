package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
)

// batchPlan is the result of checking a copy/move batch against its destination.
type batchPlan struct {
	clean     []file         // Destination is free
	conflicts []fileConflict // Destination already exists
	rejected  []string       // Why individual files can never be transferred
	// taken are the names in the destination directory when the batch was planned, read
	// only when there are conflicts: the conflict dialog picks a new name for a file renamed
	// among the free ones. A name taken since is refused when the batch runs (see place).
	taken map[string]bool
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

// planBatch sorts a copy/move batch of files of from into files that can go straight to
// destDir, a local directory, files that would overwrite something, and files that must be
// refused: "..", a file onto itself, a folder into itself, and every file whose name
// another file of the batch has (search results and the trash list such files), which
// would go to the same place. It touches nothing. A conflict carries the identity of what
// is at the destination, so that the batch replaces it only if it is still that file (see
// place).
//
// The files of a source that is not local (an importSource: an archive, a remote
// filesystem) have paths of their own, never looked at on the disk: no identity check, no
// "same file" or "into itself", which cannot happen across sources. Their names come from
// the source and are checked instead (checkFileName): one that would lead elsewhere is
// refused. Duplicate names and the destination's conflicts are checked as for any batch.
func planBatch(from Source, sources []file, destDir string) batchPlan {
	var plan batchPlan
	local := readsLocal(from)
	names := make(map[string]int, len(sources))
	for _, src := range sources {
		names[src.Name]++
	}
	for _, src := range sources {
		if !local {
			if err := checkImported(src); err != nil {
				plan.rejected = append(plan.rejected, err.Error())
				continue
			}
		}
		dst := filepath.Join(destDir, src.Name)
		if names[src.Name] > 1 { // Search results, the trash: both would go to the same place
			plan.rejected = append(plan.rejected, errSameName(src.Name, names[src.Name]).Error())
			continue
		}
		if local {
			if err := checkTransfer(src, dst); err != nil {
				plan.rejected = append(plan.rejected, err.Error())
				continue
			}
		}
		st, err := statx(dst, false)
		switch {
		case err == nil:
			plan.conflicts = append(plan.conflicts, fileConflict{
				Source: src, Destination: dst, DestinationID: statxID(st), Existing: existingFile(dst, st),
			})
		case errors.Is(err, fs.ErrNotExist):
			plan.clean = append(plan.clean, src)
		default:
			plan.rejected = append(plan.rejected, fmt.Sprintf("%s: %v", src.Name, err))
		}
	}
	if len(plan.conflicts) > 0 {
		plan.taken = takenNames(destDir, plan.conflicts)
	}
	return plan
}

// errSameName is why an item of a batch that n items go to under name is refused.
func errSameName(name string, n int) error {
	return fmt.Errorf("%s: %d items of the batch are called that, and would go to the same place; copy them one at a time", name, n)
}

// existingFile describes the entry at path, as statx found it, for the conflict dialog:
// a symlink as a symlink, whatever it points at.
func existingFile(path string, st *unix.Statx_t) file {
	mode := statxMode(st.Mode)
	return file{
		Name:      filepath.Base(path),
		Path:      path,
		Size:      int64(st.Size),
		Mode:      mode,
		ModTime:   statxMtime(st),
		IsDir:     mode.IsDir(),
		IsSymlink: mode&fs.ModeSymlink != 0,
		ID:        statxID(st),
	}
}

// takenNames are the names in dir, and those of the conflicts, which are there too even if
// dir cannot be read: then a new name for a renamed file is only checked when the batch
// runs, which never replaces what it did not plan to.
func takenNames(dir string, conflicts []fileConflict) map[string]bool {
	taken := make(map[string]bool)
	if d, err := os.Open(dir); err == nil {
		// What was read, even after an error: a name missed here is refused when the batch
		// runs, since a renamed file is only created (place), never put over anything.
		names, _ := d.Readdirnames(-1)
		d.Close()
		for _, name := range names {
			taken[name] = true
		}
	}
	for _, c := range conflicts {
		taken[c.Source.Name] = true
	}
	return taken
}

// readDirectory lists the entries of a local directory, in no particular order (see listDir):
// the order the filesystem gives them, which sortFiles replaces. An entry removed while
// the directory is read is left out. One that cannot be read otherwise is listed with only
// its name and type, and the error says which and how many.
//
// The folder is opened once (O_DIRECTORY, so a FIFO put in its place is refused rather
// than opened, which would block) and read by getdents; every entry is looked at with a
// statx relative to that descriptor. So the whole listing describes the one folder that
// was opened, even if its path is changed meanwhile, and the kernel does not walk the
// path again for every entry.
//
// A long listing is described while it is read: once listParallelMin entries are read,
// a few workers (listWorkers) take them a part (listChunk) at a time and getdents goes on
// meanwhile. Each part keeps its place, so the result is the same as one goroutine's,
// entry for entry (TestReadDirectoryParallelSameAsSerial), and every worker is done
// before readDirectory returns, whatever happened.
func readDirectory(dirPath string) ([]file, error) {
	files, _, err := readDirectoryID(dirPath)
	return files, err
}

// readDirectoryID is readDirectory, and the identity of the folder it opened and read
// (zero if it cannot tell): a pane records that one, not the identity its path has a
// moment later, so a folder put in the place of another while it was listed is never
// taken for it (see listCmd).
func readDirectoryID(dirPath string) ([]file, fileID, error) {
	var fd int
	err := ignoringEINTR(func() (err error) {
		fd, err = unix.Open(dirPath, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		return err
	})
	if err != nil {
		return nil, fileID{}, &fs.PathError{Op: "open", Path: dirPath, Err: err}
	}
	defer unix.Close(fd)
	var id fileID
	if st, err := statxAt(fd, ""); err == nil {
		id = statxID(st)
	}
	// filepath.Join(dirPath, name) is prefix+name for any name an entry can have (no
	// slash, not . or ..).
	joined := filepath.Join(dirPath, "x")
	l := &dirLister{dirfd: fd, prefix: joined[:len(joined)-1]}
	err = l.read()
	l.finish(err != nil) // The workers are done
	if err != nil {
		return nil, fileID{}, &fs.PathError{Op: "readdirent", Path: dirPath, Err: err}
	}
	files, err := assembleListing(dirPath, l.chunks)
	return files, id, err
}

// listParallelMin is the size of a listing from which readDirectory shares the statx calls
// among workers, listWorkers how many at most, and listChunkSize how many entries a worker
// takes at a time. Tests change them.
var (
	listParallelMin = 2000
	listWorkers     = min(runtime.GOMAXPROCS(0), 8)
	listChunkSize   = 1024
)

// direntBufSize is the buffer getdents fills: a few hundred entries a call.
const direntBufSize = 32 << 10

// getdents reads entries of the folder open as fd into buf. Tests replace it, to fail a
// listing halfway through.
var getdents = unix.Getdents

// dirLister is a listing under way: the parts read so far, in order, and the workers once
// started (work, done).
type dirLister struct {
	dirfd  int
	prefix string
	chunks []*listChunk
	cur    *listChunk // The part being filled
	count  int        // Entries read
	sent   int        // Parts given to the workers
	work   chan *listChunk
	done   sync.WaitGroup
	failed atomic.Bool // The read failed: the workers describe nothing more
}

// listChunk is a part of a listing: its entries, and once described the files and what
// was found (states), index for index.
type listChunk struct {
	entries []listEntry
	files   []file
	states  []entryState
}

// describe looks at the entries of c, relative to dirfd.
func (c *listChunk) describe(dirfd int) {
	c.files = make([]file, len(c.entries))
	c.states = make([]entryState, len(c.entries))
	for i := range c.entries {
		c.states[i] = describeEntry(dirfd, c.entries[i], &c.files[i])
	}
}

// add takes an entry just read.
func (l *dirLister) add(e listEntry) {
	if l.cur == nil {
		l.cur = &listChunk{entries: make([]listEntry, 0, min(listChunkSize, 64))}
		l.chunks = append(l.chunks, l.cur)
	}
	l.cur.entries = append(l.cur.entries, e)
	l.count++
	if len(l.cur.entries) >= listChunkSize {
		l.cur = nil
	}
	if l.work == nil && l.count >= listParallelMin {
		l.work = make(chan *listChunk, 64)
		for range max(listWorkers, 1) {
			l.done.Go(func() {
				for c := range l.work {
					if !l.failed.Load() {
						c.describe(l.dirfd)
					}
				}
			})
		}
	}
	if l.work != nil {
		l.send(false)
	}
}

// send gives the workers the parts that are full, and with all the last one too.
func (l *dirLister) send(all bool) {
	for ; l.sent < len(l.chunks); l.sent++ {
		c := l.chunks[l.sent]
		if c == l.cur && !all {
			return
		}
		l.work <- c
	}
}

// finish describes what is left, by the workers when they are started, else here, and
// waits for them. After a failed read nothing more is described: failed is set first, so
// the workers take the parts still in the channel and drop them without a statx.
func (l *dirLister) finish(failed bool) {
	if l.work == nil {
		if !failed {
			for _, c := range l.chunks {
				c.describe(l.dirfd)
			}
		}
		return
	}
	if failed {
		l.failed.Store(true)
	} else {
		l.send(true)
	}
	close(l.work)
	l.done.Wait()
}

// read reads the entries of the folder, each with its path (prefix and the name) and its
// type as the folder gives it (unknownType when it does not), leaving out "." and ".."
// and the entries of inode 0, as os.ReadDir does.
func (l *dirLister) read() error {
	buf := make([]byte, direntBufSize)
	for {
		var n int
		err := ignoringEINTR(func() (err error) {
			n, err = getdents(l.dirfd, buf)
			return err
		})
		if err != nil {
			return err
		}
		if n <= 0 {
			return nil
		}
		for rec := buf[:n]; len(rec) > 0; {
			// struct linux_dirent64: d_ino u64, d_off s64, d_reclen u16, d_type u8, d_name.
			if len(rec) < direntNameOff {
				return unix.EIO
			}
			reclen := int(binary.NativeEndian.Uint16(rec[16:18]))
			if reclen < direntNameOff || reclen > len(rec) {
				return unix.EIO
			}
			ino := binary.NativeEndian.Uint64(rec[0:8])
			typ := rec[18]
			name := rec[direntNameOff:reclen]
			if i := bytes.IndexByte(name, 0); i >= 0 {
				name = name[:i]
			}
			rec = rec[reclen:]
			if ino == 0 || len(name) == 0 || string(name) == "." || string(name) == ".." {
				continue
			}
			l.add(newListEntry(l.prefix, string(name), direntType(typ), true))
		}
	}
}

// direntNameOff is where the name starts in a linux_dirent64.
const direntNameOff = 19

// unknownType is the type of an entry whose folder does not say it (DT_UNKNOWN).
const unknownType = ^fs.FileMode(0)

// direntType is the type d_type gives, as os.ReadDir reads it.
func direntType(t uint8) fs.FileMode {
	switch t {
	case unix.DT_REG:
		return 0
	case unix.DT_DIR:
		return fs.ModeDir
	case unix.DT_LNK:
		return fs.ModeSymlink
	case unix.DT_FIFO:
		return fs.ModeNamedPipe
	case unix.DT_SOCK:
		return fs.ModeSocket
	case unix.DT_CHR:
		return fs.ModeDevice | fs.ModeCharDevice
	case unix.DT_BLK:
		return fs.ModeDevice
	}
	return unknownType
}

// listEntry is an entry to describe: path, its name (the end of path) and at, what the
// calls are given, relative to the folder's descriptor (the name) or to the working
// directory (the path), with a NUL after it for the kernel; typ is its type as the folder
// listed it, or unknownType. The three strings are parts of one, the path with a NUL:
// one allocation an entry.
type listEntry struct {
	path, name, at string
	typ            fs.FileMode
}

// newListEntry is the entry name of the folder whose paths start with prefix; at is the
// name if byName, else the path.
func newListEntry(prefix, name string, typ fs.FileMode, byName bool) listEntry {
	s := prefix + name + "\x00"
	e := listEntry{path: s[:len(s)-1], name: s[len(prefix) : len(s)-1], at: s, typ: typ}
	if byName {
		e.at = s[len(prefix):]
	}
	return e
}

// entryFiles describes the entries of dirPath, as read by os.ReadDir. Each is looked at by
// its path: for a few entries found elsewhere (the trash, search
// results), not for a listing.
func entryFiles(dirPath string, entries []os.DirEntry) ([]file, error) {
	joined := filepath.Join(dirPath, "x")
	c := &listChunk{entries: make([]listEntry, len(entries))}
	for i, entry := range entries {
		c.entries[i] = newListEntry(joined[:len(joined)-1], entry.Name(), entry.Type(), false)
	}
	c.describe(unix.AT_FDCWD)
	return assembleListing(dirPath, []*listChunk{c})
}

// entryState is what describeEntry found besides the file: whether the entry is gone or
// could not be read (err), and its owner's uid, which assembleListing names afterwards, so
// that lookupUser is only ever asked by one goroutine.
type entryState struct {
	gone    bool
	uidRead bool
	uid     uint32
	err     error
}

// assembleListing puts the described parts of a listing of dirPath together, in their
// order, the gone entries left out and the owners named, with the error for the entries
// that could not be read.
func assembleListing(dirPath string, chunks []*listChunk) ([]file, error) {
	n := 0
	for _, c := range chunks {
		n += len(c.files)
	}
	files := make([]file, 0, n)
	var unreadable []error
	var lastUID uint32
	var lastOwner string
	named := false
	for _, c := range chunks {
		for i := range c.states {
			s := &c.states[i]
			switch {
			case s.gone:
				continue
			case s.err != nil:
				unreadable = append(unreadable, s.err)
			case s.uidRead:
				if !named || s.uid != lastUID {
					lastUID, lastOwner, named = s.uid, ownerName(s.uid), true
				}
				c.files[i].Owner = lastOwner
			}
			files = append(files, c.files[i])
		}
	}

	// The first unreadable entry by name, as when the folder was read in that order.
	slices.SortStableFunc(unreadable, func(a, b error) int {
		return strings.Compare(pathOfError(a), pathOfError(b))
	})
	switch len(unreadable) {
	case 0:
		return files, nil
	case 1:
		return files, unreadable[0]
	default:
		return files, fmt.Errorf("%w, and %d more entries of %s", unreadable[0], len(unreadable)-1, dirPath)
	}
}

// pathOfError is the path of a *fs.PathError, "" for another error.
func pathOfError(err error) string {
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Path
	}
	return ""
}

// describeEntry looks at e, relative to dirfd, into f. One statx gives both what the pane
// shows and the identity operations check against, so the two always describe the same
// file.
func describeEntry(dirfd int, e listEntry, f *file) entryState {
	if c := perfHooks.Load(); c != nil {
		c.statx.Add(1)
	}
	var st unix.Statx_t
	err := statxNul(dirfd, e.at, unix.AT_SYMLINK_NOFOLLOW, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &st)
	if errors.Is(err, fs.ErrNotExist) {
		return entryState{gone: true} // Gone since the directory was read
	}
	if err != nil {
		typ := e.typ
		if typ == unknownType {
			typ = 0 // Not known: listed as a file
		}
		*f = file{Name: e.name, Path: e.path, Mode: typ, IsDir: typ.IsDir(), IsSymlink: typ&fs.ModeSymlink != 0}
		return entryState{err: &fs.PathError{Op: "statx", Path: e.path, Err: err}}
	}

	mode := statxMode(st.Mode)
	isSymlink := mode&fs.ModeSymlink != 0
	isDir, broken := mode.IsDir(), false
	var target string
	if isSymlink {
		// A link to a directory is entered like one; a broken link stays a file.
		if c := perfHooks.Load(); c != nil {
			c.linkStat.Add(1)
		}
		var to unix.Statx_t
		err := statxNul(dirfd, e.at, 0, unix.STATX_TYPE, &to)
		if err == nil {
			isDir = to.Mode&unix.S_IFMT == unix.S_IFDIR
		}
		// Gone, a loop, or a path through a file. A target Twin may not look at is not
		// known to be broken.
		broken = errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)
		if c := perfHooks.Load(); c != nil {
			c.readlink.Add(1)
		}
		target, _ = readlinkAt(dirfd, e.at[:len(e.at)-1]) // Only shown: a link that cannot be read shows none
	}
	*f = file{
		Name:       e.name,
		Path:       e.path,
		Size:       int64(st.Size),
		Mode:       mode,
		ModTime:    statxMtime(&st),
		IsDir:      isDir,
		IsSymlink:  isSymlink,
		BrokenLink: broken,
		ID:         statxID(&st),
		LinkTarget: target,
	}
	return entryState{uid: st.Uid, uidRead: st.Mask&unix.STATX_UID != 0}
}

// statxNul is unix.Statx for a path that ends in a NUL already (a listEntry's at), which
// is handed to the kernel as it is rather than copied into a new C string.
func statxNul(dirfd int, at string, flags, mask int, st *unix.Statx_t) error {
	if !strings.HasSuffix(at, "\x00") || strings.IndexByte(at, 0) != len(at)-1 {
		return unix.EINVAL
	}
	return ignoringEINTR(func() error {
		_, _, errno := unix.Syscall6(unix.SYS_STATX, uintptr(dirfd), uintptr(unsafe.Pointer(unsafe.StringData(at))),
			uintptr(flags), uintptr(mask), uintptr(unsafe.Pointer(st)), 0)
		if errno != 0 {
			return errno
		}
		return nil
	})
}

// readlinkAt is the target of the symlink name in the folder dirfd, as os.Readlink reads
// one: in a buffer that grows until the target fits.
func readlinkAt(dirfd int, name string) (string, error) {
	for size := 128; ; size *= 2 {
		buf := make([]byte, size)
		var n int
		err := ignoringEINTR(func() (err error) {
			n, err = unix.Readlinkat(dirfd, name, buf)
			return err
		})
		if err != nil {
			return "", err
		}
		if n < size {
			return string(buf[:n]), nil
		}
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
	if err := ignoringEINTR(func() error {
		return unix.Statx(unix.AT_FDCWD, path, flags, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &st)
	}); err != nil {
		return nil, err
	}
	return &st, nil
}

// statxMtime is the modification time in st.
func statxMtime(st *unix.Statx_t) time.Time {
	return time.Unix(st.Mtime.Sec, int64(st.Mtime.Nsec))
}

// ignoringEINTR calls f again for as long as a signal interrupts it. The os package does
// this for its own calls; raw unix calls need it.
func ignoringEINTR(f func() error) error {
	for {
		if err := f(); !errors.Is(err, unix.EINTR) {
			return err
		}
	}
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
	if !stillUnchanged(f.ID, localID(f.Path, false)) {
		return changedSinceListed(f.Name)
	}
	return nil
}

// changedSinceListed is the refusal of an entry that is no longer as it was listed.
func changedSinceListed(name string) error {
	return fmt.Errorf("%s changed since it was listed; reload (or re-enter the directory) and try again", name)
}

// stillUnchanged reports whether now, a known identity, is the file that was seen as was,
// by the rules of unchanged: the same file, and without a birth time on either side, the
// same change time too.
func stillUnchanged(was, now fileID) bool {
	same := was.same(now)
	if same && (was.btime == 0 || now.btime == 0) {
		same = was.ctime == now.ctime
	}
	return same
}

// maxNameBytes is the longest name a Linux filesystem takes (NAME_MAX).
const maxNameBytes = 255

// checkFileName returns an error unless name can be the name of an entry in a directory:
// not empty, ".", ".." or longer than a filesystem takes, without a "/" that would put the
// entry somewhere else, and without a NUL.
func checkFileName(name string) error {
	switch {
	case name == "" || name == "." || name == ".." || strings.ContainsAny(name, "/\x00"):
		return fmt.Errorf("%q is not a file name", name)
	case len(name) > maxNameBytes:
		return fmt.Errorf("the name is too long: %d bytes, and a file name takes at most %d", len(name), maxNameBytes)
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
