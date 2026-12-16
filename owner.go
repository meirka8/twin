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
