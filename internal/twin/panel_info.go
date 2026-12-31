package twin

import (
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

// entryInfo is what the info panel shows of an entry besides its listing (see readInfo),
// read in a command. Every field from the filesystem is drawn through safeText.
type entryInfo struct {
	// local: the details below come from the local filesystem (local and localBacked
	// sources); otherwise the panel shows what the listing says and only mime is set.
	local bool
	err   error // Why the local details could not be read
	mode  fs.FileMode
	size  int64
	// owner and group are the names of uid and gid, which info shows after them: "user (1000)".
	owner, group               string
	uid, gid                   uint32
	atime, mtime, ctime, btime time.Time // btime is zero when the filesystem has none
	dev                        string    // "8:2", major and minor
	ino                        uint64
	nlink                      uint32
	linkTarget                 string
	linkErr                    error  // Why the link's target could not be read; linkTarget is the listing's
	mount, fsType              string // The filesystem the entry is on; "" when unknown
	mime                       string // The type of a regular file from its first bytes
}

// readInfo reads the details of f, listed in src. It runs in a command.
func readInfo(src Source, f file) entryInfo {
	var info entryInfo
	if !f.IsDir && !f.BrokenLink {
		if t := detectMIME(src, f.Path); t != nil {
			info.mime = t.String()
		}
	}
	if !readsLocally(src) || !filepath.IsAbs(f.Path) { // The top of the trash has no path of its own
		return info
	}
	info.local = true
	st, err := statx(f.Path, false)
	if err != nil {
		info.err = err
		return info
	}
	info.mode, info.size = statxMode(st.Mode), int64(st.Size)
	info.owner, info.uid = ownerName(st.Uid), st.Uid
	info.group, info.gid = groupName(st.Gid), st.Gid
	stamp := func(t unix.StatxTimestamp) time.Time { return time.Unix(t.Sec, int64(t.Nsec)) }
	info.atime, info.mtime, info.ctime = stamp(st.Atime), stamp(st.Mtime), stamp(st.Ctime)
	if st.Mask&unix.STATX_BTIME != 0 {
		info.btime = stamp(st.Btime)
	}
	info.dev = fmt.Sprintf("%d:%d", st.Dev_major, st.Dev_minor)
	info.ino, info.nlink = st.Ino, st.Nlink
	if info.mode&fs.ModeSymlink != 0 {
		if info.linkTarget, info.linkErr = os.Readlink(f.Path); info.linkErr != nil {
			info.linkTarget = f.LinkTarget
		}
	}
	info.mount, info.fsType = mountFor(f.Path)
	return info
}

// readsLocally reports whether the paths of src are local paths that the info panel may
// look at: the local filesystem, and the localBacked sources (the trash).
func readsLocally(src Source) bool {
	if isLocal(src) {
		return true
	}
	_, ok := src.(localBacked)
	return ok
}

// mountInfoFile describes the mounts with their ids; tests point it at a file of their own.
var mountInfoFile = "/proc/self/mountinfo"

// mountFor is the mount point of the filesystem the local entry at path is on, and its
// type: the mount whose id the kernel gives for the entry (STATX_MNT_ID, see mountOf), from
// mountInfoFile, which tells a bind mount or a mount over another; without an id, the
// longest mount point of the mounts list (mountsFile) the entry's path is in, the folders
// above it resolved, the entry itself not followed. "" when neither tells (a test's empty
// lists).
func mountFor(path string) (point, kind string) {
	if key, err := mountOfPath(path); err == nil && key.hasID {
		if point, kind, ok := mountByID(key.id); ok {
			return point, kind
		}
	}
	dir, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return "", ""
	}
	resolved := filepath.Join(dir, filepath.Base(path))
	mounts, err := readMounts()
	if err != nil {
		return "", ""
	}
	for _, mt := range mounts { // The last of equal points is the one on top
		if insideDir(resolved, mt.point) && len(mt.point) >= len(point) {
			point, kind = mt.point, mt.kind
		}
	}
	return point, kind
}

// mountByID looks the mount with id up in mountInfoFile: its mount point (the fifth field)
// and its type (the first field after "-").
func mountByID(id uint64) (point, kind string, ok bool) {
	content, err := os.ReadFile(mountInfoFile)
	if err != nil {
		return "", "", false
	}
	for line := range strings.Lines(string(content)) {
		if e, ok := parseMountInfoLine(line); ok && e.id == id {
			return e.point, e.kind, true
		}
	}
	return "", "", false
}

// infoField is a line of the info panel: a label and its value, safe to draw. kind says
// what of the value is a file's text, for a window (bidi.go): all of it but lead bytes at
// its start and tail bytes at its end, which are Twin's own words.
type infoField struct {
	label, value string
	kind         infoKind
	lead, tail   int
}

// infoKind is what an info value is, as far as marking it goes.
type infoKind int8

const (
	infoPlain infoKind = iota // Twin's own text, numbers, times: not marked
	infoName                  // A file's name
	infoPath                  // A path: a folder at a time
	infoText                  // Other text of the filesystem: an owner, a branch
)

// marked is the field's value as a window draws it: its file text marked, before it is
// wrapped (see panelLines).
func (f infoField) marked(marks bidiMarks) string {
	if !marks || f.kind == infoPlain || f.lead+f.tail > len(f.value) {
		return f.value
	}
	lead, body, tail := f.value[:f.lead], f.value[f.lead:len(f.value)-f.tail], f.value[len(f.value)-f.tail:]
	switch f.kind {
	case infoName:
		body = marks.name(body)
	case infoPath:
		body = marks.path(body)
	default:
		body = marks.text(body)
	}
	return lead + body + tail
}

// infoFields are the fields the info panel shows of f, listed in pane p, with the details
// info read. What the model holds is taken from it as it is now: a folder's counted size
// (see dirsize.go) and the git mark. sizeKey names the key that counts a folder.
func infoFields(f file, info entryInfo, p *pane, sizeKey string, ascii bool) []infoField {
	var out []infoField
	add := func(label, value string) {
		if value != "" {
			out = append(out, infoField{label: label, value: safeText(value)})
		}
	}
	// file adds a value that is a file's text of the kind given, with Twin's own words
	// before and after it.
	file := func(kind infoKind, label, lead, value, tail string) {
		if value != "" {
			lead, tail = safeText(lead), safeText(tail)
			out = append(out, infoField{label: label, value: lead + safeText(value) + tail, kind: kind, lead: len(lead), tail: len(tail)})
		}
	}
	switch {
	case f.IsParent:
		file(infoName, "Name", "", filepath.Base(f.Path), " (..)")
	case f.Shown != "": // A search result: its path below the folder searched
		file(infoPath, "Name", "", f.Shown, "")
	default:
		file(infoName, "Name", "", f.Name, "")
	}
	file(infoPath, "Path", "", f.Path, "")
	mode, size, target := f.Mode, f.Size, f.LinkTarget
	if info.local && info.err == nil {
		mode, size, target = info.mode, info.size, info.linkTarget
	}
	add("Type", kindText(f, mode))
	add("Size", sizeText(f, size, p, sizeKey, ascii))
	add("Mode", modeText(mode))
	if info.local && info.err == nil {
		file(infoText, "Owner", "", info.owner, fmt.Sprintf(" (%d)", info.uid)) // The name alone is the text
		file(infoText, "Group", "", info.group, fmt.Sprintf(" (%d)", info.gid))
	} else {
		file(infoText, "Owner", "", f.Owner, "")
	}
	if f.IsSymlink || mode&fs.ModeSymlink != 0 {
		file(infoPath, "Target", "", target, "")
		if info.linkErr != nil {
			add("Link", "target not read: "+strings.ReplaceAll(info.linkErr.Error(), "\n", "; "))
		}
	}
	if f.Trash != nil {
		file(infoPath, "From", "", f.Trash.originalPath, "")
		if !f.Trash.deleted.IsZero() {
			add("Trashed", infoTime(f.Trash.deleted))
		}
	}
	if info.local && info.err == nil {
		add("Modified", infoTime(info.mtime))
		add("Accessed", infoTime(info.atime))
		add("Changed", infoTime(info.ctime))
		if !info.btime.IsZero() {
			add("Born", infoTime(info.btime))
		}
		add("Device", info.dev)
		add("Inode", strconv.FormatUint(info.ino, 10))
		add("Links", strconv.FormatUint(uint64(info.nlink), 10))
		if info.mount != "" {
			file(infoPath, "Mount", "", info.mount, " ("+info.fsType+")")
		}
	} else if !f.ModTime.IsZero() {
		add("Modified", infoTime(f.ModTime))
	}
	add("MIME", info.mime)
	if state, branch := gitText(f, p); branch != "" {
		file(infoText, "Git", state+", on ", branch, "") // The branch alone is the text
	} else {
		add("Git", state)
	}
	switch {
	case info.err != nil:
		add("Error", strings.ReplaceAll(info.err.Error(), "\n", "; "))
	case !info.local:
		add("Note", "more details on the local filesystem only")
	}
	return out
}

// infoTime writes a time of the info panel.
func infoTime(t time.Time) string { return t.Format("2006-01-02 15:04:05.000") }

// kindText says what kind of entry f is, by its mode (a symlink's own).
func kindText(f file, mode fs.FileMode) string {
	switch {
	case f.BrokenLink:
		return "symbolic link, broken"
	case mode&fs.ModeSymlink != 0 && f.IsDir:
		return "symbolic link to a folder"
	case mode&fs.ModeSymlink != 0:
		return "symbolic link"
	case mode.IsDir() || f.IsDir:
		return "folder"
	case mode&fs.ModeNamedPipe != 0:
		return "named pipe"
	case mode&fs.ModeSocket != 0:
		return "socket"
	case mode&fs.ModeCharDevice != 0:
		return "character device"
	case mode&fs.ModeDevice != 0:
		return "block device"
	case mode&0o111 != 0:
		return "file, executable"
	}
	return "file"
}

// sizeText is the size of f: a file's in bytes too, a folder's as counted by Space (which
// sizeKey names) or how far its count got. A link's size is its own.
func sizeText(f file, size int64, p *pane, sizeKey string, ascii bool) string {
	if !f.IsDir || f.IsSymlink {
		if size < 1000 {
			return formatBytes(size)
		}
		return fmt.Sprintf("%s (%s bytes)", formatBytes(size), groupDigits(size))
	}
	ds, ok := p.sizing.sizes[f.Path]
	switch {
	case f.IsParent || !ok:
		if sizeKey == "" || f.IsParent || !isLocal(p.source) {
			return "not counted"
		}
		return "not counted; " + keyLabel(sizeKey) + " counts it"
	case ds.state == sizeQueued:
		return "waiting to be counted"
	case ds.state == sizeCounting:
		return "counting, " + formatBytes(ds.bytes) + " so far"
	case ds.state == sizeFailed:
		return "could not be counted"
	}
	text := sizeMark(ds.partial, ds.over) + formatBytes(ds.bytes)
	if ascii {
		text = strings.NewReplacer("≥", ">=", "≤", "<=").Replace(text)
	}
	if ds.bytes >= 1000 {
		text += " (" + groupDigits(ds.bytes) + " bytes)"
	}
	return text
}

// modeText is the permissions as ls shows them, then in octal: "-rw-r--r-- 0644".
func modeText(mode fs.FileMode) string {
	octal := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		octal |= 0o4000
	}
	if mode&fs.ModeSetgid != 0 {
		octal |= 0o2000
	}
	if mode&fs.ModeSticky != 0 {
		octal |= 0o1000
	}
	return fmt.Sprintf("%s %04o", permissions(mode), octal)
}

// gitText is f's git status in pane p: its mark and the branch; "" outside a repository.
func gitText(f file, p *pane) (state, branch string) {
	if p.git == nil || f.IsParent {
		return "", ""
	}
	words := [gitMarkCount]string{gitClean: "unchanged", gitUntracked: "untracked", gitStaged: "staged", gitModified: "modified", gitConflicted: "conflicted"}
	state = words[p.gitMarks[f.Name]]
	if head := p.git.Head; head != "" && !p.git.Detached {
		branch = head
	}
	return state, branch
}

// groupDigits writes n with a comma between groups of three digits: "1,234,567".
func groupDigits(n int64) string {
	s := strconv.FormatInt(n, 10)
	var b strings.Builder
	for i, r := range s {
		if i > 0 && (len(s)-i)%3 == 0 && r != '-' && s[i-1] != '-' {
			b.WriteByte(',')
		}
		b.WriteRune(r)
	}
	return b.String()
}
