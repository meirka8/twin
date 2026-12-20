package main

import (
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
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
//     apart, for ever (a read asks again for what it did not get).
const (
	fakeSSHEnv  = "TWIN_FAKE_SSH"
	fakeSSHRoot = "TWIN_FAKE_SSH_ROOT"
	fakeSSHMode = "TWIN_FAKE_SSH_MODE"
	fakeSSHLog  = "TWIN_FAKE_SSH_LOG"
	fakeSSHHome = "TWIN_FAKE_SSH_HOME" // The remote home, "/home/user" if unset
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
	h := &fakeFS{root: os.Getenv(fakeSSHRoot), home: home, mode: mode}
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
	root, home string
	mode       []string
}

func (h *fakeFS) has(mode string) bool { return slices.Contains(h.mode, mode) }

// real is the local path of the remote p.
func (h *fakeFS) real(p string) string { return h.root + path.Clean("/"+p) }

func (h *fakeFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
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

func (h *fakeFS) Filewrite(*sftp.Request) (io.WriterAt, error) {
	return nil, sftp.ErrSSHFxPermissionDenied
}

func (h *fakeFS) Filecmd(*sftp.Request) error { return sftp.ErrSSHFxPermissionDenied }

func (h *fakeFS) StatVFS(*sftp.Request) (*sftp.StatVFS, error) {
	return &sftp.StatVFS{Bsize: 4096, Frsize: 4096, Blocks: 1000, Bfree: 600, Bavail: 500, Namemax: 255}, nil
}

func (h *fakeFS) RealPath(p string) (string, error) {
	if !path.IsAbs(p) {
		p = path.Join(h.home, p)
	}
	return path.Clean(p), nil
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
	if fi, ok := h.deep(r.Filepath); ok {
		return lister{fi}, nil
	}
	fi, err := os.Lstat(h.real(r.Filepath))
	if err != nil {
		return nil, err
	}
	return lister{h.info(fi, path.Base(r.Filepath))}, nil
}

// deep is what the endless tree below /deep says p is.
func (h *fakeFS) deep(p string) (os.FileInfo, bool) {
	if !h.has("deep") || !strings.HasPrefix(p, "/deep") {
		return nil, false
	}
	return fakeInfo{name: path.Base(p), mode: fs.ModeDir | 0o755}, true
}

func (h *fakeFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	switch r.Method {
	case "Stat":
		if fi, ok := h.deep(r.Filepath); ok {
			return lister{fi}, nil
		}
		fi, err := os.Stat(h.real(r.Filepath))
		if err != nil {
			return nil, err
		}
		return lister{h.info(fi, path.Base(r.Filepath))}, nil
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
