package main

import (
	"io/fs"
	"os/user"
	"strconv"
	"sync"
	"syscall"
)

// lookupUser returns the name of the user with the uid given. Tests replace it, so that
// what a pane shows does not depend on who runs them.
var lookupUser = func(uid string) (string, error) {
	u, err := user.LookupId(uid)
	if err != nil {
		return "", err
	}
	return u.Username, nil
}

// ownerNames caches ownerName: uid → name. A lookup may read /etc/passwd or ask a
// directory service, so each uid is looked up once per run. Only names found are kept: a
// failure may be passing (a directory service that did not answer), so the uid is asked
// again at the next listing.
//
// A build without cgo (CGO_ENABLED=0, as the release builds are) reads only /etc/passwd:
// users known only to a directory service (LDAP, SSSD, NIS) show as their uid.
var ownerNames sync.Map

// ownerName is the name of the user with uid, or the uid itself when it has none. It does
// I/O the first time it sees a uid, so it runs in a command (the listing), never in View.
func ownerName(uid uint32) string {
	if name, ok := ownerNames.Load(uid); ok {
		return name.(string)
	}
	id := strconv.FormatUint(uint64(uid), 10)
	name, err := lookupUser(id)
	if err != nil || name == "" {
		return id
	}
	ownerNames.Store(uid, name)
	return name
}

// ownerOf is the owner of the file info describes, if it comes from the local filesystem;
// "" otherwise.
func ownerOf(info fs.FileInfo) string {
	if st, ok := info.Sys().(*syscall.Stat_t); ok {
		return ownerName(st.Uid)
	}
	return ""
}

// lookupGroup returns the name of the group with the gid given. Tests replace it, as they
// do lookupUser.
var lookupGroup = func(gid string) (string, error) {
	g, err := user.LookupGroupId(gid)
	if err != nil {
		return "", err
	}
	return g.Name, nil
}

// groupNames caches groupName as ownerNames caches ownerName: gid → name.
var groupNames sync.Map

// groupName is the name of the group with gid, or the gid itself when it has none. Like
// ownerName, it does I/O the first time it sees a gid, so it runs in a command (the info
// panel's read), never in View.
func groupName(gid uint32) string {
	if name, ok := groupNames.Load(gid); ok {
		return name.(string)
	}
	id := strconv.FormatUint(uint64(gid), 10)
	name, err := lookupGroup(id)
	if err != nil || name == "" {
		return id
	}
	groupNames.Store(gid, name)
	return name
}
