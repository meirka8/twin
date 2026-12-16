package main

import (
	"errors"
	"fmt"

	"golang.org/x/sys/unix"
)

// Mount points inside a tree. A delete never descends into a directory on another mount
// than its parent, and a copy or move never walks into one, as `cp -x` and `rm
// --one-file-system` do: a USB stick mounted under a folder, or a bind mount of the home
// directory, is not part of the folder, and emptying it would lose data that has nothing
// to do with the batch.

// mountKey identifies the mount a file is on: the mount ID where the kernel reports one
// (STATX_MNT_ID, Linux 5.8), which tells a bind mount from the filesystem it shows, else
// the device, which tells only another filesystem.
type mountKey struct {
	id    uint64
	dev   uint64
	hasID bool
}

// mountOf returns the mount of the entry path relative to the directory open as dirfd,
// never following a symlink at path; with path "" (and AT_EMPTY_PATH), of dirfd itself.
// Tests replace it to make a directory look like a mount point.
var mountOf = func(dirfd int, path string) (mountKey, error) {
	flags := unix.AT_SYMLINK_NOFOLLOW
	if path == "" {
		flags |= unix.AT_EMPTY_PATH
	}
	var st unix.Statx_t
	if err := ignoringEINTR(func() error {
		return unix.Statx(dirfd, path, flags, unix.STATX_INO|unix.STATX_MNT_ID, &st)
	}); err != nil {
		return mountKey{}, err
	}
	key := mountKey{dev: unix.Mkdev(st.Dev_major, st.Dev_minor)}
	if st.Mask&unix.STATX_MNT_ID != 0 {
		key.id, key.hasID = st.Mnt_id, true
	}
	return key, nil
}

// mountOfPath is mountOf for a path, relative to the working directory or absolute.
func mountOfPath(path string) (mountKey, error) { return mountOf(unix.AT_FDCWD, path) }

// errMountPoint is the reason a directory on another mount is left alone.
var errMountPoint = errors.New("is a mount point")

// otherMount returns an error naming name if child is on another mount than parent; nil
// if it is on the same one.
func otherMount(name string, parent, child mountKey) error {
	same := parent.dev == child.dev
	if parent.hasID && child.hasID {
		same = parent.id == child.id
	}
	if same {
		return nil
	}
	return fmt.Errorf("%s %w", name, errMountPoint)
}
