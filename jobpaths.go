package main

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"golang.org/x/sys/unix"
)

// The overlap rule of the job queue (see the top of jobs.go): which paths two jobs touch
// in common. A path is compared both by its name, with the symlinks of its directories
// resolved, and by the identity (device and inode) of what is there, so that the same
// directory reached under two names (a bind mount, a case-insensitive filesystem, a hard
// link to a file) is recognised.

// fileKey is the device and inode of a file.
type fileKey struct{ dev, ino uint64 }

// jobPath is a path a job touches, as the overlap rule compares it.
type jobPath struct {
	path string // Clean and absolute, with its directories' symlinks resolved
	// virtual: path is the opaque key of a file of a source that is not local (see
	// jobKeyer), compared only with other such keys, by name, and never looked up on disk.
	virtual bool
	// base is the identity of the path itself if it exists (a symlink's own), else of its
	// nearest existing directory; rest is what of the path lies below base, "" when the
	// path exists. known is false when not even "/" could be looked at.
	base  fileKey
	rest  string
	known bool
	// chain is base and every directory above it, up to the root.
	chain []fileKey
}

// resolveJobPaths works out the jobPath of each of paths. It reads the disk; tests
// replace it to simulate a hung mount.
var resolveJobPaths = func(paths []string) []jobPath {
	chains := make(map[string][]fileKey) // Directory → its chain, shared by its entries
	resolved := make([]jobPath, 0, len(paths))
	for _, p := range paths {
		p = filepath.Clean(p)
		if dir, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
			p = filepath.Join(dir, filepath.Base(p))
		}
		jp := jobPath{path: p}
		// The path itself, or its nearest existing directory.
		at, rest := p, ""
		for {
			if key, ok := keyOf(at); ok {
				jp.base, jp.rest, jp.known = key, rest, true
				jp.chain = append([]fileKey{key}, dirChain(filepath.Dir(at), at, chains)...)
				break
			}
			up := filepath.Dir(at)
			if up == at {
				break
			}
			rest = filepath.Join(filepath.Base(at), rest)
			at = up
		}
		resolved = append(resolved, jp)
	}
	return resolved
}

// virtualJobPaths are the jobPaths of keys, the opaque keys of files of sources that are
// not local (see jobKeyer). Nothing is read.
func virtualJobPaths(keys []string) []jobPath {
	paths := make([]jobPath, len(keys))
	for i, k := range keys {
		paths[i] = jobPath{path: k, virtual: true}
	}
	return paths
}

// sourceJobPaths sorts paths of src into what the overlap rule compares: local paths, which
// resolveJobPaths resolves, and opaque keys. The paths of the local filesystem and of a
// localBacked source are local; a jobKeyer says for each of its own; any other source's
// path is an opaque key of its type and the path (sourceJobKey).
func sourceJobPaths(src Source, paths []string) (local, keys []string) {
	if readsLocal(src) {
		return paths, nil
	}
	k, isKeyer := src.(jobKeyer)
	for _, p := range paths {
		if !isKeyer {
			keys = append(keys, sourceJobKey(src, p))
			continue
		}
		key, isLocal := k.JobKey(p)
		if isLocal && filepath.IsAbs(key) {
			local = append(local, key)
		} else {
			keys = append(keys, key)
		}
	}
	return local, keys
}

// sourceJobKey is the key of path of a source that is not local and names none: its type
// and the path. Two sources of one type share keys, which at worst runs their jobs one
// after the other.
func sourceJobKey(src Source, path string) string {
	return fmt.Sprintf("%T:%s", src, path)
}

// keyOf is the identity of what is at path, not following a symlink there.
func keyOf(path string) (fileKey, bool) {
	var st unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Lstat(path, &st) }); err != nil {
		return fileKey{}, false
	}
	return fileKey{dev: uint64(st.Dev), ino: st.Ino}, true
}

// dirChain returns the identities of dir and of every directory above it, remembered in
// chains; child is the path below dir, so that the walk stops at the root.
func dirChain(dir, child string, chains map[string][]fileKey) []fileKey {
	if dir == child {
		return nil // Above the root
	}
	if c, ok := chains[dir]; ok {
		return c
	}
	var c []fileKey
	if key, ok := keyOf(dir); ok {
		c = append(c, key)
	}
	c = append(c, dirChain(filepath.Dir(dir), dir, chains)...)
	chains[dir] = c
	return c
}

// overlap reports whether a path of a and a path of b are the same, or one is inside the
// other, by name or by identity.
func overlap(a, b []jobPath) bool {
	for _, p := range a {
		for _, q := range b {
			if p.overlaps(q) {
				return true
			}
		}
	}
	return false
}

// overlaps reports whether p and q are the same, or one is inside the other.
func (p jobPath) overlaps(q jobPath) bool {
	if p.virtual || q.virtual {
		return p.virtual == q.virtual && (within(p.path, q.path) || within(q.path, p.path))
	}
	if within(p.path, q.path) || within(q.path, p.path) {
		return true
	}
	if !p.known || !q.known {
		return false
	}
	if p.base == q.base {
		return relWithin(p.rest, q.rest) || relWithin(q.rest, p.rest)
	}
	// One's existing part is a directory above the other's: they overlap if the first is
	// that directory itself. (If it is a name not there yet below it, nothing below that
	// name exists either.)
	return (p.rest == "" && slices.Contains(q.chain, p.base)) ||
		(q.rest == "" && slices.Contains(p.chain, q.base))
}

// within reports whether path is dir or inside it; both are clean and absolute.
func within(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

// relWithin reports whether the relative path rel is dir or inside it, "" being the
// directory both are relative to. Case is ignored, as a case-insensitive filesystem would.
func relWithin(rel, dir string) bool {
	if dir == "" {
		return true
	}
	rel, dir = strings.ToLower(rel), strings.ToLower(dir)
	return rel == dir || strings.HasPrefix(rel, dir+"/")
}
