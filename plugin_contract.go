package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"runtime/debug"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// The contract between Twin and a plugin (plugin.go runs it), version pluginAPIVersion.
// Twin writes one JSON object, a pluginRequest, to the plugin's standard input and closes
// it; the plugin writes at most one JSON object, a pluginReply, to its standard output and
// exits. DOCUMENTATION.md ("Plugins") documents it for plugin writers: change the two
// together, and change pluginAPIVersion for anything a plugin of the old version would
// misread. Twin may add fields to either; a plugin, and Twin, ignore the ones they do not
// know.
//
//   - The request describes the panes and nothing else: the folder, the entry under the
//     cursor, the selection (selected: the selected entries the pane shows, maybe none) and
//     the targets (what Twin's own operations act on: the selection, or the entry under the
//     cursor when nothing is selected; pane.targets, after checkSelection).
//   - A path is given as a string only when it is an OS path: a pane on the local
//     filesystem, the trash or search results. Anything else has "path" null and a
//     "location" object of separate fields, never one string to parse (pluginLocation): for
//     SFTP the server and the path on it, for an archive the chain of archive paths (the
//     outermost archive's path, then each nested archive's path inside the one before) and
//     the member's path in the innermost, with the server when the outermost archive is on
//     SFTP. Such panes are sent only to a plugin with sources = "any"; a source of no kind
//     listed here (pluginSourceKind) is never sent. The other pane is null in the request
//     when it is not sent.
//   - Size, mode and time are what the listing has: lstat's for a local entry (a symlink's
//     own; a folder's size as the filesystem gives it).
//   - JSON carries text, not bytes: a name or path that is not UTF-8 would reach the plugin
//     changed (U+FFFD), so the run is refused instead (checkUTF8).
//   - The reply: "version" must be pluginAPIVersion; "notice" is shown in the status bar,
//     "error" is reported as an error (the toast and the log, a line each, at most
//     pluginReplyLines lines of pluginReplyRunes). Both are drawn through safeText, never
//     changed in the model. An empty standard output is no reply: nothing to show. Twin never
//     does a file operation on a plugin's say.

// pluginAPIVersion is the version of the contract this Twin speaks (TWIN_PLUGIN_API).
const pluginAPIVersion = 1

const (
	// pluginReplyLines is how many lines of a reply's error Twin reports.
	pluginReplyLines = 20
	// pluginReplyRunes is how long a line of a reply's notice or error may be.
	pluginReplyRunes = 500
)

// pluginRequest is what a plugin reads on its standard input.
type pluginRequest struct {
	Version     int         `json:"version"`
	Plugin      string      `json:"plugin"` // The entry's name
	TwinVersion string      `json:"twin_version"`
	Active      pluginPane  `json:"active"`
	Other       *pluginPane `json:"other"` // nil (null) when the other pane is not sent
}

// pluginPane is a pane as a plugin sees it.
type pluginPane struct {
	// Source is "local", "trash", "search", "archive" or "sftp" (pluginSourceKind).
	Source string `json:"source"`
	// Folder is the folder the pane shows when it is an OS path (for search results the
	// folder searched); nil (null) at the top of the trash and on a pane whose paths are not
	// OS paths, which have FolderLocation.
	Folder         *string         `json:"folder"`
	FolderLocation *pluginLocation `json:"folder_location"`
	// RealDir is Folder with its symlinks resolved, for a local pane, read when the plugin
	// starts from the folder opened (and still the one listed); "" otherwise.
	RealDir  string       `json:"real_dir"`
	Cursor   *pluginFile  `json:"cursor"`   // nil (null) on ".." or in an empty folder
	Selected []pluginFile `json:"selected"` // The selected entries the pane shows
	Targets  []pluginFile `json:"targets"`  // The selection, or the entry under the cursor
}

// pluginFile is an entry of a pane, as listed.
type pluginFile struct {
	Name      string          `json:"name"`
	Path      *string         `json:"path"`     // An OS path, else nil (null)
	Location  *pluginLocation `json:"location"` // Where it is when Path is nil, else nil
	IsDir     bool            `json:"is_dir"`   // For a symlink, whether it leads to a folder
	IsSymlink bool            `json:"is_symlink"`
	Size      int64           `json:"size"`
	Mode      string          `json:"mode"`  // Permission bits in octal, with setuid, setgid and sticky: "0755"
	Mtime     string          `json:"mtime"` // RFC 3339, UTC; "" when the source does not say
}

// pluginLocation is where an entry or folder is that has no OS path.
type pluginLocation struct {
	Source string `json:"source"` // "sftp" or "archive"
	// Server is the SFTP server: of the entry for "sftp", of the outermost archive for
	// "archive" (absent when that archive is an OS path).
	Server *pluginServer `json:"server,omitempty"`
	Path   string        `json:"path,omitempty"` // "sftp": the path on the server
	// Archive ("archive") is the outermost archive's path, then the path of each archive
	// inside the one before; Member the path inside the last.
	Archive []string `json:"archive,omitempty"`
	Member  string   `json:"member,omitempty"`
}

// pluginServer is an SFTP server as the user named it: User "" and Port 0 when ssh's own
// configuration decides.
type pluginServer struct {
	User string `json:"user"`
	Host string `json:"host"`
	Port int    `json:"port"`
}

// pluginReply is what a plugin may write on its standard output.
type pluginReply struct {
	Version *int   `json:"version"`
	Notice  string `json:"notice"`
	Error   string `json:"error"`
}

// twinVersion is this Twin's version, as --version prints it.
func twinVersion() string {
	info, _ := debug.ReadBuildInfo()
	return versionString(version, info)
}

// pluginSourceKind names the kind of src for a request; ok is false for a source a request
// cannot describe (it is not sent).
func pluginSourceKind(src Source) (kind string, ok bool) {
	switch s := src.(type) {
	case localFS:
		return "local", true
	case trashSource:
		return "trash", true
	case *searchSource:
		return "search", true
	case *sftpSource:
		return "sftp", true
	case *archiveSource:
		if _, ok := pluginLocationOf(s, "/"); ok {
			return "archive", true
		}
	}
	return "", false
}

// pluginServerOf is the server s is connected to.
func pluginServerOf(s *sftpSource) *pluginServer {
	if s.conn == nil { // Not connected yet: what the label says
		return &pluginServer{Host: s.label}
	}
	t := s.conn.target
	return &pluginServer{User: t.user, Host: t.host, Port: t.port}
}

// pluginLocationOf is where the path p of src is when it is not an OS path: nil with ok for
// an OS path (local, trash, search results), and ok false for a source a request cannot
// describe.
func pluginLocationOf(src Source, p string) (*pluginLocation, bool) {
	switch s := src.(type) {
	case *sftpSource:
		return &pluginLocation{Source: "sftp", Server: pluginServerOf(s), Path: p}, true
	case *archiveSource:
		loc := &pluginLocation{Source: "archive", Member: p}
		var base Source = s
		for a, ok := base.(*archiveSource); ok; a, ok = base.(*archiveSource) {
			loc.Archive = append(loc.Archive, a.path)
			base = a.outer
		}
		slices.Reverse(loc.Archive)
		switch b := base.(type) {
		case *sftpSource:
			loc.Server = pluginServerOf(b)
		default:
			if !readsLocal(b) {
				return nil, false
			}
		}
		return loc, true
	}
	return nil, readsLocal(src)
}

// pluginMode writes the permission bits of mode in octal, as chmod reads them.
func pluginMode(mode fs.FileMode) string {
	bits := uint32(mode.Perm())
	if mode&fs.ModeSetuid != 0 {
		bits |= 0o4000
	}
	if mode&fs.ModeSetgid != 0 {
		bits |= 0o2000
	}
	if mode&fs.ModeSticky != 0 {
		bits |= 0o1000
	}
	return fmt.Sprintf("%04o", bits)
}

// pluginFileOf is f of src as a request gives it; src is one pluginSourceKind takes.
func pluginFileOf(src Source, f file) pluginFile {
	mtime := ""
	if !f.ModTime.IsZero() {
		mtime = f.ModTime.UTC().Format(time.RFC3339)
	}
	out := pluginFile{Name: f.Name, IsDir: f.IsDir, IsSymlink: f.IsSymlink, Size: f.Size, Mode: pluginMode(f.Mode), Mtime: mtime}
	if loc, _ := pluginLocationOf(src, f.Path); loc != nil {
		out.Location = loc
	} else {
		path := f.Path
		out.Path = &path
	}
	return out
}

// pluginFiles is files of src as a request gives them, [] for none.
func pluginFiles(src Source, files []file) []pluginFile {
	out := make([]pluginFile, 0, len(files))
	for _, f := range files {
		out = append(out, pluginFileOf(src, f))
	}
	return out
}

// pluginPaneOf is p as a request gives it, without RealDir, which the run reads; ok is
// false for a pane a request cannot describe. Pure: what the pane has listed.
func pluginPaneOf(p *pane) (pluginPane, bool) {
	kind, ok := pluginSourceKind(p.source)
	if !ok {
		return pluginPane{}, false
	}
	out := pluginPane{Source: kind, Selected: pluginFiles(p.source, p.selectedFiles()), Targets: pluginFiles(p.source, p.targets())}
	if loc, _ := pluginLocationOf(p.source, p.path); loc != nil {
		out.FolderLocation = loc
	} else {
		folder := p.path
		switch s := p.source.(type) {
		case trashSource:
			if p.path == trashRoot {
				folder = ""
			}
		case *searchSource:
			folder = s.spec.root
		}
		if folder != "" {
			out.Folder = &folder
		}
	}
	if f, ok := p.cursorFile(); ok && !f.IsParent {
		c := pluginFileOf(p.source, f)
		out.Cursor = &c
	}
	return out, true
}

// texts are the strings of l.
func (l *pluginLocation) texts() []string {
	if l == nil {
		return nil
	}
	out := append([]string{l.Path, l.Member}, l.Archive...)
	if l.Server != nil {
		out = append(out, l.Server.User, l.Server.Host)
	}
	return out
}

// texts are the names and paths of f.
func (f pluginFile) texts() []string {
	out := append([]string{f.Name}, f.Location.texts()...)
	if f.Path != nil {
		out = append(out, *f.Path)
	}
	return out
}

// checkUTF8 refuses a request with a name or path that is not UTF-8, which JSON would carry
// changed (see the top of the file).
func (r pluginRequest) checkUTF8() error {
	panes := []*pluginPane{&r.Active}
	if r.Other != nil {
		panes = append(panes, r.Other)
	}
	for _, p := range panes {
		texts := append([]string{p.RealDir}, p.FolderLocation.texts()...)
		if p.Folder != nil {
			texts = append(texts, *p.Folder)
		}
		files := slices.Concat(p.Selected, p.Targets)
		if p.Cursor != nil {
			files = append(files, *p.Cursor)
		}
		for _, f := range files {
			texts = append(texts, f.texts()...)
		}
		for _, s := range texts {
			if !utf8.ValidString(s) {
				return fmt.Errorf("the name or path %q is not UTF-8, which a plugin's JSON cannot carry as it is; rename it first", s)
			}
		}
	}
	return nil
}

// errPluginVersion is a reply without the version this Twin speaks.
var errPluginVersion = errors.New("the reply has no \"version\" this Twin speaks")

// parseReply reads a plugin's standard output: nothing but white space is no reply, else
// one JSON object of version pluginAPIVersion and nothing after it.
func parseReply(out []byte) (pluginReply, error) {
	if len(bytes.TrimSpace(out)) == 0 {
		return pluginReply{}, nil
	}
	dec := json.NewDecoder(bytes.NewReader(out))
	var r pluginReply
	if err := dec.Decode(&r); err != nil {
		return pluginReply{}, fmt.Errorf("the reply is not a JSON object: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return pluginReply{}, errors.New("the reply has more after its JSON object")
	}
	switch {
	case r.Version == nil:
		return pluginReply{}, fmt.Errorf("%w: it has none; write \"version\": %d", errPluginVersion, pluginAPIVersion)
	case *r.Version != pluginAPIVersion:
		return pluginReply{}, fmt.Errorf("%w: it is %d, and this Twin speaks %d", errPluginVersion, *r.Version, pluginAPIVersion)
	}
	r.Notice = cutRunes(strings.TrimSpace(r.Notice), pluginReplyRunes)
	r.Error = replyLines(r.Error)
	return r, nil
}

// replyLines is a reply's error cut to pluginReplyLines non-empty lines of at most
// pluginReplyRunes each, the last saying how many more there were.
func replyLines(s string) string {
	var lines []string
	for line := range strings.SplitSeq(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			lines = append(lines, cutRunes(line, pluginReplyRunes))
		}
	}
	if len(lines) > pluginReplyLines {
		more := len(lines) - pluginReplyLines + 1
		lines = append(lines[:pluginReplyLines-1], fmt.Sprintf("(%d more lines)", more))
	}
	return strings.Join(lines, "\n")
}

// cutRunes is s cut to at most n characters, with "…" when cut.
func cutRunes(s string, n int) string {
	if utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n-1]) + "…"
}
