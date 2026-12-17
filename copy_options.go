package main

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"

	"golang.org/x/sys/unix"
)

// The [copy] settings a batch runs with (copyOptions). A job takes them from the config when
// it is made, so a config reloaded meanwhile applies to the next job. Following symlinks
// (symlinks = "follow") is in copy_follow.go.
//
//   - preserve_owner = true gives each copy the owner and group of its source (a file or a
//     directory through its descriptor, a link by fchownat without following it), best
//     effort: an entry whose owner could not be kept is still copied, and the batch ends
//     with a notice counting those copies that stayed (not an error: the job is done). The
//     kernel clears setuid and setgid when an owner changes, so the mode is set after.
//   - Whatever preserve_owner says, a copy keeps setuid only if it has the source's owner,
//     and setgid only if it has the source's group: a setuid program of someone else's
//     copied as the user's own is not left setuid. The sticky bit is kept.
//   - verify = true hashes (sha256) each file as it is read and, before its temporary file
//     is closed and renamed into place, syncs it (every file, not only those of a move or an
//     overwrite), asks the kernel to drop its pages from the cache (FADV_DONTNEED) and reads
//     it back. The data is read by Twin to be hashed, so the kernel's copy_file_range and
//     reflinks are not used. A mismatch fails that file like any other error: the temporary
//     file is removed, the destination is what it was, and a move keeps its source (the
//     sources of a move are removed only at the end of the batch, after every copy was
//     verified). Symlinks and directories have no contents to verify. The reading back
//     counts as progress: the batch's byte total is twice its size, and the entry's name
//     gets " (verifying)".
//
// What verify catches: on a disk filesystem (ext4, xfs, btrfs and the like) the pages are
// clean after the fsync and are dropped, so the read comes from the drive: it catches what
// went wrong on the way there (memory, the filesystem, the driver, the cable or the USB
// bridge), but not what the drive itself only holds in its own cache. On tmpfs, FUSE
// (exfat-fuse, ntfs-3g) and network filesystems the kernel may keep or serve the pages
// from its cache, so verify there only compares the page cache with the source.

// copyOptions are the [copy] settings of a batch (see the top of the file).
type copyOptions struct {
	follow        bool // symlinks = "follow": copy what a link points at
	preserveOwner bool
	verify        bool
}

// noFollow is o with symlinks copied as links, for what must put back or take out exactly
// what is there: undo's move back, a copy out of the trash.
func (o copyOptions) noFollow() copyOptions {
	o.follow = false
	return o
}

// byteFactor is how many times each byte of the batch counts in its progress: twice when
// it is read back to verify.
func (o copyOptions) byteFactor() int64 {
	if o.verify {
		return 2
	}
	return 1
}

var errVerify = errors.New("verify failed: the copy read back differs from the source (sha256); the copy was removed and the destination is as it was")

// readBack returns a reader of the file f, which was just synced, from its start. It first
// asks the kernel to drop f's pages from the cache, so that what is read comes from the
// device where the filesystem allows it (see the top of the file). Tests swap it to
// simulate a copy that reads back wrong.
var readBack = func(f *os.File) (io.Reader, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	if rc, err := f.SyscallConn(); err == nil {
		_ = rc.Control(func(fd uintptr) {
			_ = unix.Fadvise(int(fd), 0, 0, unix.FADV_DONTNEED) // An advice: a failure only means a read from the cache
		})
	}
	return f, nil
}

// buffer is the copier's buffer of copyChunk bytes, for the copies it reads itself.
func (c *copier) buffer() []byte {
	if c.buf == nil {
		c.buf = make([]byte, copyChunk)
	}
	return c.buf
}

// readChunks reads r to its end a chunk at a time into the copier's buffer, giving each
// chunk to use, and stops within a chunk once the batch is cancelled. It returns what it
// read; an error of r or of use is returned as is.
func (c *copier) readChunks(r io.Reader, use func([]byte) error) (read int64, err error) {
	buf := c.buffer()
	for {
		if err := c.prog.wait(c.ctx); err != nil {
			return read, err
		}
		n, rerr := io.ReadFull(r, buf)
		if n > 0 {
			if err := use(buf[:n]); err != nil {
				return read, err
			}
			read += int64(n)
			c.prog.addBytes(int64(n))
		}
		if rerr == io.EOF || rerr == io.ErrUnexpectedEOF {
			return read, nil
		}
		if rerr != nil {
			return read, rerr
		}
	}
}

// verifyCopy reads back the temporary file tmp of name, size bytes long by the copy, and
// returns errVerify unless its sha256 is want. It counts what it reads as progress, which
// the caller takes back if the copy fails, and stops within a chunk once ctx is cancelled.
func (c *copier) verifyCopy(tmp *os.File, name string, size int64, want []byte) (read int64, err error) {
	c.prog.current(name + " (verifying)")
	r, err := readBack(tmp)
	if err != nil {
		return 0, fmt.Errorf("reading back the copy to verify it: %w", err)
	}
	sum := sha256.New()
	read, err = c.readChunks(r, func(b []byte) error { _, err := sum.Write(b); return err })
	switch {
	case isCancel(err):
		return read, err
	case err != nil:
		return read, fmt.Errorf("reading back the copy to verify it: %w", err)
	case read != size || !bytes.Equal(sum.Sum(nil), want):
		return read, errVerify
	}
	return read, nil
}

// lchownAt changes the owner of the entry name of the folder dirfd, never through a symlink
// (fchownat AT_SYMLINK_NOFOLLOW), for links; fchown is (*os.File).Chown, for the temporary
// file of a copy and a directory made. Tests swap them.
var (
	lchownAt = func(dirfd int, name string, uid, gid int) error {
		return ignoringEINTR(func() error { return unix.Fchownat(dirfd, name, uid, gid, unix.AT_SYMLINK_NOFOLLOW) })
	}
	fchown = (*os.File).Chown
)

// owners is the owner and group of a file.
type owners struct{ uid, gid uint32 }

// keepOwner gives a copy the owner and group of its source (src) if preserve_owner is on.
// now is the copy's, chown changes them and reread looks again. Where the change fails, it
// tries the group alone (a user may give a file any group they are in). It returns
// whether the copy now has the source's owner and its group, whatever preserve_owner says,
// for keptMode, and whether preserve_owner did not get both, for the batch's notice.
func (c *copier) keepOwner(now owners, src *unix.Statx_t, chown func(uid, gid int) error, reread func() (owners, error)) (uidKept, gidKept, missed bool) {
	want := owners{src.Uid, src.Gid}
	if c.opts.preserveOwner && now != want {
		if err := chown(int(want.uid), int(want.gid)); err != nil {
			missed = true
			if !errors.Is(err, fs.ErrPermission) && c.ownerErr == nil {
				c.ownerErr = err
			}
			if now.gid != want.gid {
				_ = chown(-1, int(want.gid)) // Best effort; the copy is counted either way
			}
		}
		var err error
		if now, err = reread(); err != nil {
			return false, false, true
		}
	}
	return now.uid == want.uid, now.gid == want.gid, missed
}

// keepLinkOwner is keepOwner for the link name of the folder d, never following it.
func (c *copier) keepLinkOwner(d *dirHandle, name string, src *unix.Statx_t) (uidKept, gidKept, missed bool) {
	reread := func() (owners, error) {
		st, err := statxAt(d.fd(), name)
		if err != nil {
			return owners{}, err
		}
		return owners{st.Uid, st.Gid}, nil
	}
	now, err := reread()
	if err != nil {
		return false, false, c.opts.preserveOwner
	}
	return c.keepOwner(now, src, func(uid, gid int) error { return lchownAt(d.fd(), name, uid, gid) }, reread)
}

// keepFileOwner is keepOwner for the open file f: the temporary file of a copy, or a
// directory made.
func (c *copier) keepFileOwner(f *os.File, src *unix.Statx_t) (uidKept, gidKept, missed bool) {
	reread := func() (owners, error) {
		st, err := fstatx(f)
		if err != nil {
			return owners{}, err
		}
		return owners{st.Uid, st.Gid}, nil
	}
	now, err := reread()
	if err != nil {
		return false, false, c.opts.preserveOwner
	}
	return c.keepOwner(now, src, func(uid, gid int) error { return fchown(f, uid, gid) }, reread)
}

// ownerMissed records that the copy at dst did not get its source's owner, if missed;
// a rollback that removes the copy forgets it (see rollback).
func (c *copier) ownerMissed(dst string, missed bool) {
	if !missed {
		return
	}
	if c.ownersMissed == nil {
		c.ownersMissed = make(map[string]bool)
	}
	c.ownersMissed[dst] = true
}

// keptMode is the mode a copy gets from its source's mode: setuid only if the copy has the
// source's owner, setgid only if it has its group (see the top of the file).
func keptMode(mode fs.FileMode, uidKept, gidKept bool) fs.FileMode {
	if !uidKept {
		mode &^= fs.ModeSetuid
	}
	if !gidKept {
		mode &^= fs.ModeSetgid
	}
	return mode
}

// ownerNotice says on how many of the copies the batch left preserve_owner could not keep
// the owner, or "" if on none.
func (c *copier) ownerNotice() string {
	n := len(c.ownersMissed)
	if n == 0 {
		return ""
	}
	copies, made := "1 copy", "it was made"
	if n > 1 {
		copies, made = fmt.Sprintf("%d copies", n), "they were made"
	}
	why := "not permitted"
	if c.ownerErr != nil {
		why = c.ownerErr.Error()
	}
	return fmt.Sprintf("Owner not kept on %s (%s); %s, owned by you", copies, why, made)
}
