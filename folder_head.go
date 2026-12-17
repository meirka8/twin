package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// Folder branches: the checked-out branch of each listed subfolder that is the top of a git
// repository or worktree ([view] folder_branches), read by folderHeadSource.FolderHeads.
//
// The folders are browsed, so untrusted (see Trust in git.go): this reads the file HEAD and
// nothing else. It never reads a repository's configuration, never runs git or any other
// program, and never reports an error: whatever goes wrong, the folder shows no branch.
// Listing a folder must never hang on, mount or reach out to another filesystem, so nothing
// is opened before its mount is known to be one this may stand on (headWalk.allowed).
//
//   - The listed folder is opened from its path (openTop) and given up if it is no longer
//     dirID, or if its filesystem is not one of headFSTypes (local disks and tmpfs; FUSE,
//     NFS and CIFS could hang a read, so they get nothing).
//   - At most folderHeadLimit folders, within folderHeadBudget and the context; the folders
//     after that get nothing. Only real folders: not "..", not a symlink to one. Each is
//     looked at first (headStatx: AT_SYMLINK_NOFOLLOW, AT_NO_AUTOMOUNT, AT_STATX_DONT_SYNC)
//     and left alone unless it is a directory on the listed folder's mount that is not the
//     root of a mount: an automount point (autofs) is never triggered and a FUSE mount never
//     gets an open. Only then is it opened relative to the listed folder with
//     O_PATH|O_NOFOLLOW (not O_DIRECTORY, which would trigger an automount), and the same is
//     checked again on that descriptor, so a mount point put there in between is left alone
//     too. Everything after is relative to it.
//   - Its .git is looked at without following a symlink or triggering an automount, and
//     left alone if it is the root of a mount. A directory is the git directory (opened
//     O_PATH|O_NOFOLLOW relative to the folder, on a mount it may stand on). A regular file,
//     on the folder's mount, of at most gitFileLimit bytes (a worktree, a submodule) names it on a
//     "gitdir: X" line. X, absolute (from "/") or relative to the folder, is resolved by
//     hand (headWalk.resolve), one component at a time with O_PATH|O_NOFOLLOW, so the
//     kernel never automounts anything on the way: "." is skipped, ".." is the kernel's (at
//     "/" it stays), a symlink's target is put in place of it in the rest of the path, as
//     git follows it (at most gitdirHops symlinks), and every other component must be a
//     directory. Each time the walk enters another mount than the one it stood on, that
//     mount must be allowed, else the folder gets nothing (see headWalk.allowed). The
//     folder reached is checked against headFSTypes again. A symlink .git, a FIFO or
//     anything else gives nothing. Bare repositories (no .git) give nothing.
//   - A mount is allowed when it is the listed folder's; else when /proc/self/mountinfo
//     (mountInfoFile, read once per call) gives it a type of headFSNames; a mount
//     mountinfo does not list is allowed only if it is one the listed folder's own path goes
//     through (its ancestors, found by ".." from it), which the listing just walked. So a
//     gitdir under /net, /run/user/*/gvfs, an NFS or a FUSE mount gives nothing and is
//     never looked into.
//   - HEAD is opened O_PATH|O_NOFOLLOW relative to the git directory, so a FIFO or a device
//     is never opened for reading; it must be a regular file of at most headLimit bytes, on
//     the git directory's mount and not the root of one (a FUSE file bind-mounted there),
//     and only then is it reopened through /proc/self/fd for reading, non-blocking, and checked
//     to be the same file. The same goes for a .git file.
//   - "ref: refs/heads/NAME" is the branch NAME, another "ref: refs/X" is X, 40 or 64 hex
//     digits are a detached HEAD shown by its first 7. The reftable placeholder
//     (refs/heads/.invalid) and anything else give nothing. The text is kept as read: it is
//     drawn through safeText.
//
// Lookups happen only in folders on allowed mounts, and every statx asks AT_STATX_DONT_SYNC,
// so a dead server behind a mount point is never asked. The panes start at most one
// FolderHeads at a time each (see headsCmd), so a call that does hang anyway holds one
// goroutine, not one per reload; that pane then shows no new heads until it returns.
//
// Known limits: a mount id the kernel reuses for a new mount between two looks is taken for
// the old one (the window is one call); and ".." out of a listed folder that is on an
// ancestor mount of NFS revalidates on the server, as the listing itself did; and a listed
// folder on an overlay whose lower layer is FUSE or NFS is read through to that layer, so a
// server that lists but stalls on open or read holds the pane's call. Overlay stays allowed
// for the listed folder because a container's root is one.

// folderHead is the HEAD of a repository whose top is a listed folder.
type folderHead struct {
	ref      string // branch name, other ref without "refs/", or 7-hex short hash
	detached bool
}

// folderHeadSource is an optional Source interface: the HEADs of the listed subfolders that
// are tops of git repositories or worktrees, by f.Path. Missing means nothing to show.
type folderHeadSource interface {
	FolderHeads(ctx context.Context, dir string, dirID fileID, folders []file) map[string]folderHead
}

var _ folderHeadSource = localFS{}

// folderHeadBudget is how long one listing's HEADs may take; folderHeadLimit how many
// folders are looked at. Tests lower them.
var (
	folderHeadBudget = 250 * time.Millisecond
	folderHeadLimit  = 300
)

const (
	headLimit    = 256  // The largest HEAD read
	gitFileLimit = 1024 // The largest .git file read
)

// headFSTypes are the filesystem types (statfs f_type) whose folders' HEADs are read: the
// local disk filesystems of trashMountTypes, tmpfs and overlay.
var headFSTypes = map[int64]bool{
	unix.EXT4_SUPER_MAGIC:      true, // ext2, ext3, ext4
	unix.XFS_SUPER_MAGIC:       true,
	unix.BTRFS_SUPER_MAGIC:     true,
	unix.F2FS_SUPER_MAGIC:      true,
	unix.BCACHEFS_SUPER_MAGIC:  true,
	0x2fc12fc1:                 true, // ZFS
	unix.TMPFS_MAGIC:           true,
	unix.OVERLAYFS_SUPER_MAGIC: true,
	unix.MSDOS_SUPER_MAGIC:     true, // vfat
	unix.EXFAT_SUPER_MAGIC:     true,
	0x7366746e:                 true, // ntfs3
	0x5346544e:                 true, // ntfs (the old driver)
}

// headFSNames are the types (as /proc/self/mountinfo names them) of the mounts a gitdir may
// lead through or onto: those of headFSTypes but overlay, which may stack anything below it
// and is allowed only as the listed folder's own mount.
var headFSNames = map[string]bool{
	"ext2": true, "ext3": true, "ext4": true, "xfs": true, "btrfs": true, "f2fs": true,
	"bcachefs": true, "zfs": true, "tmpfs": true, "vfat": true,
	"msdos": true, "exfat": true, "ntfs3": true, "ntfs": true,
}

// gitdirHops is the most symlinks a gitdir's path may go through, as the kernel's 40.
const gitdirHops = 40

// headFSOK reports whether the open folder f is on a filesystem of headFSTypes.
func headFSOK(f *os.File) bool {
	t, err := fsType(f)
	return err == nil && headFSTypes[t]
}

// headStatx is statx of name relative to dirfd (with AT_EMPTY_PATH and "", of dirfd), with
// flags and AT_STATX_DONT_SYNC, for the type, the size, the inode and the mount. Tests
// replace it to make a folder look like a mount point or another mount.
var headStatx = func(dirfd int, name string, flags int) (unix.Statx_t, error) {
	var st unix.Statx_t
	err := ignoringEINTR(func() error {
		return unix.Statx(dirfd, name, flags|unix.AT_STATX_DONT_SYNC,
			unix.STATX_TYPE|unix.STATX_SIZE|unix.STATX_INO|unix.STATX_MNT_ID, &st)
	})
	return st, err
}

// headOpenDir opens the listed folder's entry name to look at its .git: O_PATH|O_NOFOLLOW,
// and without O_DIRECTORY, which would make the kernel mount an automount point there. All
// that follows is relative to it. Tests replace it to see which are opened.
var headOpenDir = openPath

// isMountRoot reports whether st is of the root of a mount, where the kernel tells.
func isMountRoot(st *unix.Statx_t) bool {
	return st.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT != 0 && st.Attributes&unix.STATX_ATTR_MOUNT_ROOT != 0
}

// statxMount is the mount st is on, as mountOf tells it.
func statxMount(st *unix.Statx_t) mountKey {
	key := mountKey{dev: unix.Mkdev(st.Dev_major, st.Dev_minor)}
	if st.Mask&unix.STATX_MNT_ID != 0 {
		key.id, key.hasID = st.Mnt_id, true
	}
	return key
}

// openPath opens name relative to dirfd with O_PATH|O_NOFOLLOW: nothing is read, and as the
// last component of the path, an automount point is not mounted.
func openPath(dirfd int, name string) (int, error) {
	var fd int
	err := ignoringEINTR(func() (err error) {
		fd, err = unix.Openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		return err
	})
	return fd, err
}

// headWalk is what one FolderHeads call knows of the mounts: the listed folder, its mount,
// and the others, read once when first needed.
type headWalk struct {
	listed    *dirHandle
	top       mountKey // The listed folder's mount, by headStatx
	opened    mountKey // The same, by mountOf: what an opened folder is checked against
	kinds     *mountKinds
	ancestors map[mountKey]bool
}

// allowed reports whether a walk may stand on the mount key (see the top of the file).
func (w *headWalk) allowed(key mountKey) bool {
	if otherMount("", w.top, key) == nil {
		return true
	}
	if w.kinds == nil {
		k := readMountKinds()
		w.kinds = &k
	}
	if kind, ok := w.kinds.of(key); ok {
		return headFSNames[kind]
	}
	return w.ancestor(key)
}

// ancestorLimit is the most folders ancestor climbs.
const ancestorLimit = 4096

// ancestor reports whether key is the mount of the listed folder or of a folder above it,
// found by ".." from it, which leaves a mount for the one it is mounted on.
func (w *headWalk) ancestor(key mountKey) bool {
	if w.ancestors == nil {
		w.ancestors = map[mountKey]bool{}
		fd, err := openPath(w.listed.fd(), ".")
		for i := 0; err == nil && i < ancestorLimit; i++ {
			st, serr := headStatx(fd, "", unix.AT_EMPTY_PATH)
			if serr != nil {
				break
			}
			w.ancestors[statxMount(&st)] = true
			up, uerr := openPath(fd, "..")
			if uerr != nil {
				break
			}
			ust, serr := headStatx(up, "", unix.AT_EMPTY_PATH)
			unix.Close(fd)
			fd = up
			if serr != nil || (ust.Ino == st.Ino && statxMount(&ust) == statxMount(&st)) {
				break // "/", whose ".." is itself
			}
		}
		if err == nil {
			unix.Close(fd)
		}
	}
	return w.ancestors[key]
}

// mayOpen reports whether the entry name of the listed folder may be opened: a directory
// on the listed folder's mount and not the root of one, looked at without following a
// symlink or triggering an automount.
func (w *headWalk) mayOpen(name string) bool {
	st, err := headStatx(w.listed.fd(), name, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT)
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		return false
	}
	if isMountRoot(&st) {
		return false
	}
	return otherMount(name, w.top, statxMount(&st)) == nil
}

// FolderHeads reads the HEADs of the folders of dir that are tops of repositories (see the
// top of the file). It returns nil when dir is no longer dirID or not on a local filesystem.
func (localFS) FolderHeads(ctx context.Context, dir string, dirID fileID, folders []file) map[string]folderHead {
	if !dirID.known() {
		return nil
	}
	d, st, err := openTop(dir)
	if err != nil {
		return nil
	}
	defer d.close()
	if !dirID.same(statxID(st)) || !headFSOK(d.f) {
		return nil
	}
	opened, err := mountOf(d.fd(), "")
	if err != nil {
		return nil
	}
	here, err := headStatx(d.fd(), "", unix.AT_EMPTY_PATH)
	if err != nil {
		return nil
	}
	w := &headWalk{listed: d, top: statxMount(&here), opened: opened}
	ctx, cancel := context.WithTimeout(ctx, folderHeadBudget)
	defer cancel()
	heads := map[string]folderHead{}
	looked := 0
	for _, f := range folders {
		if !f.IsDir || f.IsSymlink || f.IsParent || !plainName(f.Name) {
			continue
		}
		if looked >= folderHeadLimit || ctx.Err() != nil {
			break
		}
		looked++
		if h, ok := w.headOf(f.Name); ok {
			heads[f.Path] = h
		}
	}
	return heads
}

// plainName reports whether name is one entry of a folder: not empty, ".", ".." or a path.
func plainName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.Contains(name, "/")
}

// headOf reads the HEAD of the repository whose top is the folder name of the listed
// folder.
func (w *headWalk) headOf(name string) (folderHead, bool) {
	if !w.mayOpen(name) {
		return folderHead{}, false
	}
	sub, err := headOpenDir(w.listed.fd(), name)
	if err != nil {
		return folderHead{}, false
	}
	defer unix.Close(sub)
	// Again on the descriptor: since mayOpen looked, the name may have become a mount point.
	st, err := headStatx(sub, "", unix.AT_EMPTY_PATH)
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR || isMountRoot(&st) ||
		otherMount(name, w.top, statxMount(&st)) != nil {
		return folderHead{}, false
	}
	here, err := mountOf(sub, "")
	if err != nil || otherMount(name, w.opened, here) != nil {
		return folderHead{}, false
	}
	gitDir, gitMount, ok := w.openGitDir(sub, statxMount(&st))
	if !ok {
		return folderHead{}, false
	}
	defer gitDir.Close()
	content, ok := readSmallAt(int(gitDir.Fd()), gitMount, "HEAD", headLimit)
	if !ok {
		return folderHead{}, false
	}
	return parseHead(content)
}

// openGitDir opens (O_PATH) the git directory of the folder open as sub, on the mount
// subMount, from its .git: the directory itself, or the one a .git file names. It returns
// the directory's mount too; ok is false for anything else. A .git that is the root of a
// mount (a bind mount, a FUSE mount) is never looked into.
func (w *headWalk) openGitDir(sub int, subMount mountKey) (_ *os.File, _ mountKey, ok bool) {
	st, err := headStatx(sub, ".git", unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT)
	if err != nil || isMountRoot(&st) {
		return nil, mountKey{}, false
	}
	var fd int
	var mount mountKey
	label := ".git"
	switch st.Mode & unix.S_IFMT {
	case unix.S_IFDIR:
		pfd, err := openPath(sub, ".git")
		if err != nil {
			return nil, mountKey{}, false
		}
		gst, err := headStatx(pfd, "", unix.AT_EMPTY_PATH)
		if err != nil || gst.Mode&unix.S_IFMT != unix.S_IFDIR || isMountRoot(&gst) || !w.allowed(statxMount(&gst)) {
			unix.Close(pfd)
			return nil, mountKey{}, false
		}
		fd, mount = pfd, statxMount(&gst)
	case unix.S_IFREG:
		if otherMount(".git", subMount, statxMount(&st)) != nil {
			return nil, mountKey{}, false
		}
		content, ok := readSmallAt(sub, subMount, ".git", gitFileLimit)
		if !ok {
			return nil, mountKey{}, false
		}
		target, ok := gitdirLine(content)
		if !ok {
			return nil, mountKey{}, false
		}
		if fd, mount, ok = w.resolve(sub, target); !ok {
			return nil, mountKey{}, false
		}
		label = target
	default:
		return nil, mountKey{}, false
	}
	git := os.NewFile(uintptr(fd), label)
	if !headFSOK(git) {
		git.Close()
		return nil, mountKey{}, false
	}
	return git, mount, true
}

// resolve finds the folder target names, absolute or relative to the folder open as sub,
// as the top of the file says, and returns it open with O_PATH, with its mount. ok is
// false, and nothing open, if it is not a folder, leads through or onto a mount the walk may not stand on,
// or takes more than gitdirHops symlinks.
func (w *headWalk) resolve(sub int, target string) (fd int, mount mountKey, ok bool) {
	cur := -1
	var curMount mountKey
	defer func() {
		if !ok && cur >= 0 {
			unix.Close(cur)
		}
	}()
	// enter makes the folder open as next, of which st is the statx, the one the walk
	// stands on, if it may; it closes next if not.
	enter := func(next int, st *unix.Statx_t) bool {
		key := statxMount(st)
		if st.Mode&unix.S_IFMT != unix.S_IFDIR ||
			((cur < 0 || otherMount("", curMount, key) != nil) && !w.allowed(key)) {
			unix.Close(next)
			return false
		}
		if cur >= 0 {
			unix.Close(cur)
		}
		cur, curMount = next, key
		return true
	}
	// start makes the walk stand on name relative to dirfd: "/" or the folder itself.
	start := func(dirfd int, name string) bool {
		next, err := openPath(dirfd, name)
		if err != nil {
			return false
		}
		st, err := headStatx(next, "", unix.AT_EMPTY_PATH)
		if err != nil {
			unix.Close(next)
			return false
		}
		return enter(next, &st)
	}
	if strings.HasPrefix(target, "/") {
		if !start(unix.AT_FDCWD, "/") {
			return -1, mountKey{}, false
		}
	} else if !start(sub, ".") {
		return -1, mountKey{}, false
	}
	rest, hops := target, 0
	for {
		rest = strings.TrimLeft(rest, "/")
		if rest == "" {
			return cur, curMount, true
		}
		name, after, _ := strings.Cut(rest, "/")
		rest = after
		if name == "." {
			continue
		}
		next, err := openPath(cur, name) // ".." too: the kernel's, which stays at "/"
		if err != nil {
			return -1, mountKey{}, false
		}
		st, err := headStatx(next, "", unix.AT_EMPTY_PATH)
		if err != nil {
			unix.Close(next)
			return -1, mountKey{}, false
		}
		switch st.Mode & unix.S_IFMT {
		case unix.S_IFDIR:
			if !enter(next, &st) {
				return -1, mountKey{}, false
			}
		case unix.S_IFLNK:
			hops++
			link, ok := readlinkPath(next)
			unix.Close(next)
			if !ok || hops > gitdirHops {
				return -1, mountKey{}, false
			}
			rest = link + "/" + rest
			if strings.HasPrefix(link, "/") && !start(unix.AT_FDCWD, "/") {
				return -1, mountKey{}, false
			}
		default:
			unix.Close(next)
			return -1, mountKey{}, false
		}
	}
}

// readlinkPath reads the target of the symlink open as fd (O_PATH|O_NOFOLLOW); ok is false
// for an empty one or one too long.
func readlinkPath(fd int) (string, bool) {
	buf := make([]byte, unix.PathMax)
	var n int
	if err := ignoringEINTR(func() (err error) {
		n, err = unix.Readlinkat(fd, "", buf)
		return err
	}); err != nil || n <= 0 || n >= len(buf) {
		return "", false
	}
	return string(buf[:n]), true
}

// gitdirLine returns X of the first "gitdir: X" line of a .git file.
func gitdirLine(content []byte) (string, bool) {
	for line := range strings.Lines(string(content)) {
		if x, ok := strings.CutPrefix(line, "gitdir: "); ok {
			x = strings.TrimRight(x, "\r\n")
			return x, x != "" && !strings.ContainsRune(x, 0)
		}
	}
	return "", false
}

// readSmallAt reads the regular file name of dirfd, which is on the mount mount, and must
// hold at most limit bytes. It is opened O_PATH without following a symlink, looked at
// (headStatx: it must be on that mount and not the root of one, so a FUSE file bind-mounted
// there is never opened), and only then opened for reading (through /proc/self/fd,
// non-blocking) and checked to be the same file: a FIFO or a device is never opened.
func readSmallAt(dirfd int, mount mountKey, name string, limit int) ([]byte, bool) {
	var pfd int
	if err := ignoringEINTR(func() (err error) {
		pfd, err = unix.Openat(dirfd, name, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
		return err
	}); err != nil {
		return nil, false
	}
	defer unix.Close(pfd)
	st, err := headStatx(pfd, "", unix.AT_EMPTY_PATH)
	if err != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mask&unix.STATX_SIZE == 0 ||
		st.Size > uint64(limit) || isMountRoot(&st) || otherMount(name, mount, statxMount(&st)) != nil {
		return nil, false
	}
	var fd int
	if err := ignoringEINTR(func() (err error) {
		fd, err = unix.Open(fmt.Sprintf("/proc/self/fd/%d", pfd), unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		return err
	}); err != nil {
		return nil, false
	}
	f := os.NewFile(uintptr(fd), name)
	defer f.Close()
	var now unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Fstat(fd, &now) }); err != nil ||
		now.Dev != unix.Mkdev(st.Dev_major, st.Dev_minor) || now.Ino != st.Ino || now.Mode&unix.S_IFMT != unix.S_IFREG {
		return nil, false
	}
	buf := make([]byte, limit+1)
	n := 0
	for n < len(buf) {
		k, err := f.Read(buf[n:])
		n += k
		if err != nil || k == 0 {
			break
		}
	}
	if n > limit {
		return nil, false // It grew since it was looked at
	}
	return buf[:n], true
}

// parseHead reads the content of a HEAD (see the top of the file).
func parseHead(content []byte) (folderHead, bool) {
	s := strings.TrimRight(string(content), " \t\r\n")
	if s == "" || strings.ContainsAny(s, "\n\x00") {
		return folderHead{}, false
	}
	if ref, ok := strings.CutPrefix(s, "ref: "); ok {
		rest, ok := strings.CutPrefix(ref, "refs/")
		if !ok || rest == "" || ref == "refs/heads/.invalid" {
			return folderHead{}, false
		}
		if name, ok := strings.CutPrefix(rest, "heads/"); ok {
			if name == "" {
				return folderHead{}, false
			}
			return folderHead{ref: name}, true
		}
		return folderHead{ref: rest}, true
	}
	if (len(s) == 40 || len(s) == 64) && isLowerHex([]byte(s)) {
		return folderHead{ref: s[:7], detached: true}, true
	}
	return folderHead{}, false
}

// isLowerHex reports whether b is only the digits git writes object names with.
func isLowerHex(b []byte) bool {
	return len(bytes.Trim(b, "0123456789abcdef")) == 0
}
