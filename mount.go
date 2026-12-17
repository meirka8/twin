package main

import (
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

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

// mountInfoEntry is a line of mountInfoFile: the mount's id, its device (devOK when the
// line gives one), its mount point and its type.
type mountInfoEntry struct {
	id, dev     uint64
	devOK       bool
	point, kind string
}

// parseMountInfoLine reads a line of mountInfoFile: the id (first field), the device
// (major:minor, third), the mount point (fifth) and the type (the first field after "-").
// ok is false for a line it cannot read.
func parseMountInfoLine(line string) (e mountInfoEntry, ok bool) {
	fields := strings.Fields(line)
	if len(fields) < 5 {
		return e, false
	}
	id, err := strconv.ParseUint(fields[0], 10, 64)
	if err != nil {
		return e, false
	}
	e.id, e.point = id, unescapeMount(fields[4])
	if major, minor, found := strings.Cut(fields[2], ":"); found {
		ma, err1 := strconv.ParseUint(major, 10, 32)
		mi, err2 := strconv.ParseUint(minor, 10, 32)
		if err1 == nil && err2 == nil {
			e.dev, e.devOK = unix.Mkdev(uint32(ma), uint32(mi)), true
		}
	}
	for i, f := range fields[5:] {
		if f == "-" && 5+i+1 < len(fields) {
			e.kind = fields[5+i+1]
			return e, true
		}
	}
	return e, false
}

// mountKinds are the types of the mounts of mountInfoFile, by mount id and by device (for a
// kernel without STATX_MNT_ID).
type mountKinds struct {
	byID, byDev map[uint64]string
}

// of returns the type of the mount key, by its id where it has one, else by its device; ok
// is false for a mount the list does not have.
func (k mountKinds) of(key mountKey) (kind string, ok bool) {
	if key.hasID {
		kind, ok = k.byID[key.id]
	} else {
		kind, ok = k.byDev[key.dev]
	}
	return kind, ok
}

// readMountKinds reads mountInfoFile into mountKinds; empty when it cannot be read. Tests
// replace it.
var readMountKinds = func() mountKinds {
	k := mountKinds{byID: map[uint64]string{}, byDev: map[uint64]string{}}
	content, err := os.ReadFile(mountInfoFile)
	if err != nil {
		return k
	}
	for line := range strings.Lines(string(content)) {
		e, ok := parseMountInfoLine(line)
		if !ok {
			continue
		}
		k.byID[e.id] = e.kind
		if e.devOK {
			k.byDev[e.dev] = e.kind
		}
	}
	return k
}
