package main

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

// The fake ssh of the SFTP tests: the test binary, run as [ssh] program with fakeSSHEnv
// set, which TestMain hands to fakeSSH first. It reads its argv as ssh would for the parts
// Twin uses, records it in the file fakeSSHLog names (one JSON array a line), and serves
// SFTP on its standard input and output with pkg/sftp's request server over the folder
// fakeSSHRoot names, as if it were "/" (paths are cleaned and put below it). fakeSSHMode
// makes it fail or lie, a comma list of:
//
//   - auth, hostkey, refused: exit 255 with what OpenSSH writes then;
//   - hangdial: never speak (until killed);
//   - hang: never answer a listing of a path with "hang" in it;
//   - badnames: list, besides the folder's entries, names that are not names, and one twice;
//   - bigsize: list every file 5 bytes longer than it is;
//   - flood: a listing of /flood never ends, with new names every time;
//   - deep: /deep has a folder "d", which has a folder "d", and so on forever;
//   - slow: each read of a file whose name starts with "slow" takes fakeSlowRead;
//   - hanglinks: never answer a ReadLink; slowlinks: answer each after fakeSlowRead;
//   - trickle: a file whose name starts with "trickle" comes one byte at a time, fakeTrickle
//     apart, for ever (a read asks again for what it did not get);
//   - noposix: offer no posix-rename@openssh.com; nohardlink: no hardlink@openssh.com;
//   - nosymlink: answer SYMLINK with "unsupported";
//   - failwrite: fail every write past fakeWriteMax bytes of a file;
//   - renamereplaces: RENAME replaces what is at the new name, as some servers do;
//   - otherhome, roothome: the home is owned by someone else, or root;
//   - owner:PATH: the entry PATH itself (LSTAT: a symlink, not what it leads to) is someone
//     else's.
//
// It writes as OpenSSH's server does: RENAME refuses an existing name, posix-rename
// replaces, LINK (hardlink@openssh.com) refuses an existing name, MKDIR fails on an existing
// name, REMOVE never removes a folder, REALPATH resolves symlinks.
//
// fakeSSHRace makes another user of the server race Twin, once (the first of the fake's
// processes to see it, by a marker file beside the log): "METHOD|PREFIX|ACTION|ARG|ARG",
// run right before the fake serves the first request METHOD (as pkg/sftp's request server
// names them: Lstat, Stat, List, RealPath, Open, Setstat, Rename, PosixRename, Link, Mkdir,
// Rmdir, Remove, Symlink) on a path starting with PREFIX; "METHOD#N" waits for the N-th
// such request of the fake's process. ACTION is "swap|DIR|TARGET"
// (DIR renamed to DIR.was and a symlink to TARGET put at DIR), "write|PATH" (a file
// with "raced" made at PATH) or "statdir|PATH|FILE" (the mode of PATH written to the local
// FILE).
const (
	fakeSSHEnv  = "TWIN_FAKE_SSH"
	fakeSSHRoot = "TWIN_FAKE_SSH_ROOT"
	fakeSSHMode = "TWIN_FAKE_SSH_MODE"
	fakeSSHLog  = "TWIN_FAKE_SSH_LOG"
	fakeSSHHome = "TWIN_FAKE_SSH_HOME" // The remote home, "/home/user" if unset
	fakeSSHRace = "TWIN_FAKE_SSH_RACE"
)

// fakeSSH is the fake ssh's main; it returns the exit status.
func fakeSSH() int {
	args := os.Args[1:]
	if log := os.Getenv(fakeSSHLog); log != "" {
		if f, err := os.OpenFile(log, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600); err == nil {
			b, _ := json.Marshal(args)
			_, _ = f.Write(append(b, '\n'))
			_ = f.Close()
		}
	}
	var host, control string
	subsystem := false
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "-o", "-l", "-p":
			i++
		case "-O":
			i++
			control = args[i]
		case "-s":
			subsystem = true
		case "-f", "-N":
		case "--":
			if i+1 < len(args) {
				host = args[i+1]
			}
			i = len(args)
		default:
			fmt.Fprintf(os.Stderr, "fake ssh: unexpected argument %q\n", a)
			return 255
		}
	}
	mode := strings.Split(os.Getenv(fakeSSHMode), ",")
	switch {
	case host == "":
		fmt.Fprintln(os.Stderr, "fake ssh: no host after --")
		return 255
	case control != "" || !subsystem: // -O exit, or the login of connectInTerminal
		return 0
	case slices.Contains(mode, "auth"):
		fmt.Fprintf(os.Stderr, "Warning: Permanently added '%s' (ED25519) to the list of known hosts.\r\nuser@%s: Permission denied (publickey).\r\n", host, host)
		return 255
	case slices.Contains(mode, "hostkey"):
		fmt.Fprint(os.Stderr, "No ED25519 host key is known for "+host+" and you have requested strict checking.\r\nHost key verification failed.\r\n")
		return 255
	case slices.Contains(mode, "refused"):
		fmt.Fprintf(os.Stderr, "ssh: connect to host %s port 22: Connection refused\r\n", host)
		return 255
	case slices.Contains(mode, "hangdial"):
		time.Sleep(time.Hour)
		return 255
	}
	home := os.Getenv(fakeSSHHome)
	if home == "" {
		home = "/home/user"
	}
	exts := []string{"statvfs@openssh.com"}
	if !slices.Contains(mode, "noposix") {
		exts = append(exts, "posix-rename@openssh.com")
	}
	if !slices.Contains(mode, "nohardlink") {
		exts = append(exts, "hardlink@openssh.com")
	}
	if err := sftp.SetSFTPExtensions(exts...); err != nil {
		fmt.Fprintf(os.Stderr, "fake ssh: %v\n", err)
		return 1
	}
	h := &fakeFS{root: os.Getenv(fakeSSHRoot), home: home, mode: mode, race: os.Getenv(fakeSSHRace), marker: os.Getenv(fakeSSHLog) + ".race"}
	srv := sftp.NewRequestServer(stdio{}, sftp.Handlers{FileGet: h, FilePut: h, FileCmd: h, FileList: h})
	if err := srv.Serve(); err != nil && err != io.EOF {
		fmt.Fprintf(os.Stderr, "fake ssh: %v\n", err)
		return 1
	}
	return 0
}

// stdio is the fake's standard input and output.
type stdio struct{}

func (stdio) Read(p []byte) (int, error)  { return os.Stdin.Read(p) }
func (stdio) Write(p []byte) (int, error) { return os.Stdout.Write(p) }
func (stdio) Close() error                { return os.Stdout.Close() }

// fakeFS serves the folder root as "/".
type fakeFS struct {
	root, home   string
	mode         []string
	race, marker string       // See fakeSSHRace
	seen         atomic.Int32 // Requests that matched the race so far
}

// raced runs the race of fakeSSHRace if method on p is its trigger, once.
func (h *fakeFS) raced(method, p string) {
	parts := strings.Split(h.race, "|")
	if len(parts) < 4 {
		return
	}
	want, nth, _ := strings.Cut(parts[0], "#")
	if want != method || !strings.HasPrefix(p, parts[1]) {
		return
	}
	seen := h.seen.Add(1)
	if n, err := strconv.Atoi(nth); err == nil && int(seen) < n {
		return
	}
	f, err := os.OpenFile(h.marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return // Raced already
	}
	_ = f.Close()
	switch parts[2] {
	case "swap":
		if len(parts) == 5 {
			_ = os.Rename(h.real(parts[3]), h.real(parts[3])+".was")
			_ = os.Symlink(parts[4], h.real(parts[3]))
		}
	case "write":
		_ = os.WriteFile(h.real(parts[3]), []byte("raced"), 0o644)
	case "statdir": // What the folder is right then, into a local file
		if len(parts) == 5 {
			if fi, err := os.Lstat(h.real(parts[3])); err == nil {
				_ = os.WriteFile(parts[4], []byte(fi.Mode().String()), 0o600)
			}
		}
	}
}

func (h *fakeFS) has(mode string) bool { return slices.Contains(h.mode, mode) }

// real is the local path of the remote p.
func (h *fakeFS) real(p string) string { return h.root + path.Clean("/"+p) }

func (h *fakeFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	h.raced("Open", r.Filepath)
	f, err := os.Open(h.real(r.Filepath))
	if err == nil && h.has("slow") && strings.HasPrefix(path.Base(r.Filepath), "slow") {
		return slowReader{f}, nil
	}
	if err == nil && h.has("trickle") && strings.HasPrefix(path.Base(r.Filepath), "trickle") {
		return trickleReader{f}, nil
	}
	return f, err
}

// trickleReader gives one byte a read, fakeTrickle apart: never silent for long, never
// done.
type trickleReader struct{ *os.File }

// fakeTrickle is how far apart the trickle mode's bytes come.
const fakeTrickle = 50 * time.Millisecond

func (s trickleReader) ReadAt(p []byte, off int64) (int, error) {
	time.Sleep(fakeTrickle)
	return s.File.ReadAt(p[:min(len(p), 1)], off)
}

// slowReader takes fakeSlowRead over each read.
type slowReader struct{ *os.File }

// fakeSlowRead is how long the slow mode takes over each read of a file.
const fakeSlowRead = 100 * time.Millisecond

func (s slowReader) ReadAt(p []byte, off int64) (int, error) {
	time.Sleep(fakeSlowRead)
	return s.File.ReadAt(p, off)
}

// fakeWriteMax is how much of a file the failwrite mode lets through.
const fakeWriteMax = 256 << 10

func (h *fakeFS) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	h.raced("Open", r.Filepath)
	fl := r.Pflags()
	flags := os.O_WRONLY
	if fl.Creat {
		flags |= os.O_CREATE
	}
	if fl.Excl {
		flags |= os.O_EXCL
	}
	if fl.Trunc {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(h.real(r.Filepath), flags, 0o644)
	if err == nil && h.has("failwrite") {
		return failingWriter{f}, nil
	}
	return f, err
}

// failingWriter fails a write past fakeWriteMax.
type failingWriter struct{ *os.File }

func (w failingWriter) WriteAt(p []byte, off int64) (int, error) {
	if off+int64(len(p)) > fakeWriteMax {
		return 0, syscall.ENOSPC
	}
	return w.File.WriteAt(p, off)
}

func (h *fakeFS) Filecmd(r *sftp.Request) error {
	h.raced(r.Method, r.Filepath)
	p := h.real(r.Filepath)
	switch r.Method {
	case "Setstat":
		attrs, flags := r.Attributes(), r.AttrFlags()
		if flags.Permissions {
			if err := os.Chmod(p, attrs.FileMode().Perm()); err != nil {
				return err
			}
		}
		if flags.Acmodtime {
			if err := os.Chtimes(p, time.Unix(int64(attrs.Atime), 0), time.Unix(int64(attrs.Mtime), 0)); err != nil {
				return err
			}
		}
		if flags.Size {
			return os.Truncate(p, int64(attrs.Size))
		}
		return nil
	case "Rename": // As OpenSSH's: never over an existing name
		if _, err := os.Lstat(h.real(r.Target)); err == nil && !h.has("renamereplaces") {
			return &os.LinkError{Op: "rename", Old: r.Filepath, New: r.Target, Err: syscall.EEXIST}
		}
		return os.Rename(p, h.real(r.Target))
	case "Link": // hardlink@openssh.com: link(2), never over an existing name
		return os.Link(p, h.real(r.Target))
	case "Mkdir":
		return os.Mkdir(p, 0o755)
	case "Rmdir":
		return syscall.Rmdir(p)
	case "Remove":
		return syscall.Unlink(p)
	case "Symlink": // Filepath is the target, Target the link (see sftp.Request)
		if h.has("nosymlink") {
			return sftp.ErrSSHFxOpUnsupported
		}
		return os.Symlink(r.Filepath, h.real(r.Target))
	}
	return sftp.ErrSSHFxOpUnsupported
}

func (h *fakeFS) PosixRename(r *sftp.Request) error {
	h.raced("PosixRename", r.Filepath)
	return os.Rename(h.real(r.Filepath), h.real(r.Target))
}

func (h *fakeFS) StatVFS(*sftp.Request) (*sftp.StatVFS, error) {
	return &sftp.StatVFS{Bsize: 4096, Frsize: 4096, Blocks: 1000, Bfree: 600, Bavail: 500, Namemax: 255}, nil
}

// RealPath resolves p's symlinks, as realpath(3) does, inside the root; a path that is not
// there is given back cleaned.
func (h *fakeFS) RealPath(p string) (string, error) {
	if !path.IsAbs(p) {
		p = path.Join(h.home, p)
	}
	p = path.Clean(p)
	h.raced("RealPath", p)
	root, err := filepath.EvalSymlinks(h.root)
	if err != nil {
		return p, nil
	}
	real, err := filepath.EvalSymlinks(h.real(p))
	if err != nil {
		return p, nil
	}
	rel, err := filepath.Rel(root, real)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return p, nil
	}
	return path.Clean("/" + rel), nil
}

func (h *fakeFS) Readlink(p string) (string, error) {
	if h.has("hanglinks") {
		time.Sleep(time.Hour)
	}
	if h.has("slowlinks") {
		time.Sleep(fakeSlowRead)
	}
	return os.Readlink(h.real(p))
}

func (h *fakeFS) Lstat(r *sftp.Request) (sftp.ListerAt, error) {
	h.raced("Lstat", r.Filepath)
	if fi, ok := h.deep(r.Filepath); ok {
		return lister{fi}, nil
	}
	fi, err := os.Lstat(h.atHome(r.Filepath))
	if err != nil {
		return nil, err
	}
	return lister{h.homeInfo(r.Filepath, h.info(fi, path.Base(r.Filepath)), true)}, nil
}

// homeInfo is info, of the remote p, with the owner the owner:PATH, otherhome and roothome
// modes say: someone else's, or root's.
func (h *fakeFS) homeInfo(p string, info os.FileInfo, lstat bool) os.FileInfo {
	fi, ok := info.(fakeInfo)
	if !ok {
		return info
	}
	if lstat && h.has("owner:"+path.Clean(p)) {
		fi.uid++
		return fi
	}
	if path.Clean(p) != path.Clean(h.home) {
		return info
	}
	switch {
	case h.has("otherhome"):
		fi.uid++
	case h.has("roothome"):
		fi.uid = 0
	}
	return fi
}

// atHome is the local path of the remote p, the root's for the home when it is not there:
// so the home's owner, the user Twin tells by it, is the test's user.
func (h *fakeFS) atHome(p string) string {
	if real := h.real(p); path.Clean(p) != path.Clean(h.home) {
		return real
	} else if _, err := os.Lstat(real); err == nil {
		return real
	}
	return h.root
}

// deep is what the endless tree below /deep says p is.
func (h *fakeFS) deep(p string) (os.FileInfo, bool) {
	if !h.has("deep") || !strings.HasPrefix(p, "/deep") {
		return nil, false
	}
	return fakeInfo{name: path.Base(p), mode: fs.ModeDir | 0o755}, true
}

func (h *fakeFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	h.raced(r.Method, r.Filepath)
	switch r.Method {
	case "Stat":
		if fi, ok := h.deep(r.Filepath); ok {
			return lister{fi}, nil
		}
		fi, err := os.Stat(h.atHome(r.Filepath))
		if err != nil {
			return nil, err
		}
		return lister{h.homeInfo(r.Filepath, h.info(fi, path.Base(r.Filepath)), false)}, nil
	case "List":
	default:
		return nil, sftp.ErrSSHFxOpUnsupported
	}
	if h.has("hang") && strings.Contains(r.Filepath, "hang") {
		time.Sleep(time.Hour)
	}
	if h.has("flood") && r.Filepath == "/flood" {
		return flood{}, nil
	}
	if _, ok := h.deep(r.Filepath); ok {
		return lister{fakeInfo{name: "d", mode: fs.ModeDir | 0o755}}, nil
	}
	entries, err := os.ReadDir(h.real(r.Filepath))
	if err != nil {
		return nil, err
	}
	var out lister
	for _, e := range entries {
		fi, err := e.Info()
		if err != nil {
			continue
		}
		out = append(out, h.info(fi, e.Name()))
	}
	if h.has("badnames") && len(out) > 0 {
		out = append(out, fakeInfo{name: "x/.."}, fakeInfo{name: "/"}, fakeInfo{name: ""}, fakeInfo{name: "a\x00b"}, out[0])
	}
	return out, nil
}

// info is fi as the fake lists it, named name.
func (h *fakeFS) info(fi os.FileInfo, name string) os.FileInfo {
	out := fakeInfo{name: name, size: fi.Size(), mode: fi.Mode(), mtime: fi.ModTime()}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok {
		out.uid = st.Uid
	}
	if h.has("bigsize") && fi.Mode().IsRegular() {
		out.size += 5
	}
	return out
}

// fakeInfo is an entry as the fake lists it.
type fakeInfo struct {
	name  string
	size  int64
	mode  fs.FileMode
	mtime time.Time
	uid   uint32
}

func (f fakeInfo) Name() string       { return f.name }
func (f fakeInfo) Size() int64        { return f.size }
func (f fakeInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeInfo) ModTime() time.Time { return f.mtime }
func (f fakeInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeInfo) Sys() any           { return nil }
func (f fakeInfo) Uid() uint32        { return f.uid }
func (f fakeInfo) Gid() uint32        { return f.uid }

// lister lists its entries.
type lister []os.FileInfo

func (l lister) ListAt(out []os.FileInfo, off int64) (int, error) {
	if off >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(out, l[off:])
	if off+int64(n) >= int64(len(l)) {
		return n, io.EOF
	}
	return n, nil
}

// flood lists new names for ever.
type flood struct{}

func (flood) ListAt(out []os.FileInfo, off int64) (int, error) {
	for i := range out {
		out[i] = fakeInfo{name: fmt.Sprintf("entry-%d-%s", off+int64(i), strings.Repeat("x", 200)), mode: 0o644}
	}
	return len(out), nil
}

// fakeServer points the SFTP tests' ssh at the fake, serving a new folder with mode, and
// returns the folder and the file the fake records its argv in. The control sockets' folder
// is a new short one ($XDG_RUNTIME_DIR).
func fakeServer(t *testing.T, mode string) (root, log string) {
	t.Helper()
	root = t.TempDir()
	runtime, err := os.MkdirTemp("", "tw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(runtime) })
	log = path.Join(t.TempDir(), "argv")
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	t.Setenv(fakeSSHEnv, "1")
	t.Setenv(fakeSSHRoot, root)
	t.Setenv(fakeSSHMode, mode)
	t.Setenv(fakeSSHLog, log)
	// Under -race, each run of the fake would sleep a second before it exits.
	t.Setenv("GORACE", strings.TrimSpace(os.Getenv("GORACE")+" atexit_sleep_ms=0"))
	return root, log
}

// fakeProgram is the test binary, as [ssh] program.
func fakeProgram(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// fakeArgvs is what the fake recorded: each run's argv.
func fakeArgvs(t *testing.T, log string) [][]string {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatal(err)
	}
	var out [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var argv []string
		if err := json.Unmarshal([]byte(line), &argv); err != nil {
			t.Fatal(err)
		}
		out = append(out, argv)
	}
	return out
}
