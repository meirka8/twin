package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
)

// packed is an entry of an archive as read back.
type packed struct {
	kind  byte // tar's type: TypeReg, TypeDir, TypeSymlink, TypeLink
	mode  fs.FileMode
	mtime time.Time
	data  string
	link  string // A symlink's target, a hard link's first name
	utf8  bool   // zip: the UTF-8 flag
}

// readArchive reads the archive at path, of format f, by name.
func readPacked(t *testing.T, path string, f packFormat) map[string]packed {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]packed{}
	if f == packZip {
		zr, err := zip.NewReader(bytes.NewReader(raw), int64(len(raw)))
		if err != nil {
			t.Fatal(err)
		}
		for _, zf := range zr.File {
			rc, err := zf.Open()
			if err != nil {
				t.Fatal(err)
			}
			data, err := io.ReadAll(rc)
			rc.Close()
			if err != nil {
				t.Fatalf("%s: %v", zf.Name, err)
			}
			e := packed{mode: zf.Mode(), mtime: zf.Modified, utf8: zf.Flags&0x800 != 0}
			switch {
			case zf.Mode()&fs.ModeSymlink != 0:
				e.kind, e.link = tar.TypeSymlink, string(data)
			case zf.Mode().IsDir():
				e.kind = tar.TypeDir
			default:
				e.kind, e.data = tar.TypeReg, string(data)
			}
			out[zf.Name] = e
		}
		return out
	}
	var r io.Reader = bytes.NewReader(raw)
	switch f {
	case packTarGz:
		gz, err := gzip.NewReader(r)
		if err != nil {
			t.Fatal(err)
		}
		r = gz
	case packTarZst:
		zr, err := zstd.NewReader(r)
		if err != nil {
			t.Fatal(err)
		}
		defer zr.Close()
		r = zr
	}
	tr := tar.NewReader(r)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		data, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		out[h.Name] = packed{kind: h.Typeflag, mode: fs.FileMode(h.Mode), mtime: h.ModTime, data: string(data), link: h.Linkname}
	}
	return out
}

// packHere packs the entries names of dir into the archive name of format f in dest.
func packHere(t *testing.T, ctx context.Context, dir, dest, name string, f packFormat, prog progress, names ...string) (bool, int, error) {
	t.Helper()
	files := make([]file, len(names))
	for i, n := range names {
		files[i] = fileNamed(t, dir, n)
	}
	req := packRequest{src: localFS{}, dir: dir, dirID: localID(dir, true), files: files,
		dst: localFS{}, dest: dest, destID: localID(dest, true), name: name, format: f}
	return packFiles(ctx, req, prog)
}

// packTemps returns Pack's temporary files in dir.
func packTemps(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, ".twin-pack-*"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// packTree makes the tree every format packs: files with their modes and a fixed time, an
// empty folder, symlinks (one broken, one to a folder), hard links and a name that is not
// UTF-8.
func packTree(t *testing.T) (root string, mtime time.Time) {
	t.Helper()
	root = realDir(t, t.TempDir())
	mkdirs(t, root, "d/sub/empty")
	d := filepath.Join(root, "d")
	writeFiles(t, d, "alpha", "a")
	writeFiles(t, filepath.Join(d, "sub"), "beta", "b", "n\xffme")
	if err := os.Chmod(filepath.Join(d, "a"), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(d, "run"), []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	for link, target := range map[string]string{"l": "a", "broken": "nowhere", "ld": "sub"} {
		if err := os.Symlink(target, filepath.Join(d, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Link(filepath.Join(d, "a"), filepath.Join(d, "z-hard")); err != nil {
		t.Fatal(err)
	}
	mtime = time.Date(2024, 3, 4, 5, 6, 7, 0, time.UTC)
	for _, p := range []string{"d/a", "d/run", "d/sub/b", "d/sub/n\xffme", "d/sub/empty", "d/sub", "d"} {
		if err := os.Chtimes(filepath.Join(root, p), mtime, mtime); err != nil {
			t.Fatal(err)
		}
	}
	return root, mtime
}

func TestPackEveryFormat(t *testing.T) {
	root, mtime := packTree(t)
	for _, f := range packFormats {
		t.Run(f.String(), func(t *testing.T) {
			dest := realDir(t, t.TempDir())
			name := "out" + f.ext()
			made, left, err := packHere(t, context.Background(), root, dest, name, f, noProgress{}, "d")
			if err != nil || !made || left != 0 {
				t.Fatalf("made %v, left %d, err %v", made, left, err)
			}
			st, err := os.Lstat(filepath.Join(dest, name))
			if err != nil || st.Mode().Perm() != 0o666&^processUmask {
				t.Fatalf("archive %v, %v", st, err)
			}
			if tmp := packTemps(t, dest); len(tmp) != 0 {
				t.Errorf("temporary files left: %v", tmp)
			}
			got := readPacked(t, filepath.Join(dest, name), f)
			want := map[string]packed{
				"d/":            {kind: tar.TypeDir},
				"d/a":           {kind: tar.TypeReg, data: "alpha", mode: 0o640},
				"d/run":         {kind: tar.TypeReg, data: "#!/bin/sh\n", mode: 0o755},
				"d/l":           {kind: tar.TypeSymlink, link: "a"},
				"d/broken":      {kind: tar.TypeSymlink, link: "nowhere"},
				"d/ld":          {kind: tar.TypeSymlink, link: "sub"},
				"d/sub/":        {kind: tar.TypeDir},
				"d/sub/empty/":  {kind: tar.TypeDir},
				"d/sub/b":       {kind: tar.TypeReg, data: "beta", mode: 0o644},
				"d/sub/n\xffme": {kind: tar.TypeReg, data: "beta", mode: 0o644},
				"d/z-hard":      {kind: tar.TypeLink, link: "d/a"},
			}
			if f == packZip {
				want["d/z-hard"] = packed{kind: tar.TypeReg, data: "alpha", mode: 0o640} // A zip stores it again
			}
			if len(got) != len(want) {
				t.Errorf("entries %v", slices.Sorted(func(yield func(string) bool) {
					for k := range got {
						if !yield(k) {
							return
						}
					}
				}))
			}
			for n, w := range want {
				g, ok := got[n]
				switch {
				case !ok:
					t.Errorf("%q missing", n)
					continue
				case g.kind != w.kind || g.data != w.data || g.link != w.link:
					t.Errorf("%q: %+v, want %+v", n, g, w)
				case w.mode != 0 && g.mode.Perm() != w.mode:
					t.Errorf("%q: mode %v, want %v", n, g.mode, w.mode)
				}
				if w.kind == tar.TypeReg || w.kind == tar.TypeDir {
					if !g.mtime.Equal(mtime) {
						t.Errorf("%q: time %v, want %v", n, g.mtime, mtime)
					}
				}
			}
			if f == packZip && (got["d/sub/n\xffme"].utf8 || !strings.Contains(string(mustRead(t, filepath.Join(dest, name))), "n\xffme")) {
				t.Error("a name that is not UTF-8 is not stored as its bytes")
			}
			if f == packTar && strings.Contains(string(mustRead(t, filepath.Join(dest, name))), "path=") {
				t.Error("a PAX header holds a name that is not UTF-8")
			}
		})
	}
}

func mustRead(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestPackNames(t *testing.T) {
	for _, tt := range []struct {
		name string
		f    packFormat
		ext  string // withPackExt
		typ  string // packName
	}{
		{"a", packZip, "a.zip", "a.zip"},
		{"a.zip", packTarGz, "a.tar.gz", "a.tar.gz"},
		{"a.tar.gz", packTarZst, "a.tar.zst", "a.tar.zst"},
		{"a.TGZ", packTarGz, "a.tar.gz", "a.TGZ"},
		{"a.tar", packTarGz, "a.tar.gz", "a.tar.gz"},
		{"a.tar.zst", packTar, "a.tar", "a.tar"},
		{".zip", packTar, ".zip.tar", ".zip.tar"},
		{"x.tzst", packTarZst, "x.tar.zst", "x.tzst"},
	} {
		if got := withPackExt(tt.name, tt.f); got != tt.ext {
			t.Errorf("withPackExt(%q, %v) = %q, want %q", tt.name, tt.f, got, tt.ext)
		}
		if got := packName(tt.name, tt.f); got != tt.typ {
			t.Errorf("packName(%q, %v) = %q, want %q", tt.name, tt.f, got, tt.typ)
		}
	}
	one := []file{{Name: "report.txt", Path: "/x/report.txt"}}
	two := append(one, file{Name: "b", Path: "/x/b"})
	if got := defaultPackName(one, "/x", packTarGz); got != "report.txt.tar.gz" {
		t.Errorf("one: %q", got)
	}
	if got := defaultPackName(two, "/x", packZip); got != "x.zip" {
		t.Errorf("two: %q", got)
	}
	if got := defaultPackName(two, "/", packZip); got != "archive.zip" {
		t.Errorf("root: %q", got)
	}
}

func TestCheckPack(t *testing.T) {
	a := file{Name: "a", Path: "/x/a"}
	for _, tt := range []struct {
		files []file
		name  string
		err   string
	}{
		{[]file{a}, "a.zip", ""},
		{nil, "a.zip", "nothing to pack"},
		{[]file{a}, "x/y.zip", "x/y.zip: "},
		{[]file{a}, "", ": "},
		{[]file{{Name: "..", Path: "/", IsParent: true}}, "a.zip", ".. is the parent entry"},
		{[]file{a, {Name: "sub/a", Path: "/x/sub/a"}}, "a.zip", "more than one item is called a"},
	} {
		err := checkPack(tt.files, tt.name)
		switch {
		case tt.err == "" && err != nil:
			t.Errorf("%q: %v", tt.name, err)
		case tt.err != "" && (err == nil || !strings.HasPrefix(err.Error(), tt.err)):
			t.Errorf("%q: %v, want %q", tt.name, err, tt.err)
		}
	}
}

// Refusals: a taken name, a destination replaced since it was listed, a source folder
// replaced, a target changed, a source or destination that is not local. Each leaves no
// archive and no temporary file.
func TestPackRefusals(t *testing.T) {
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a")
	writeFiles(t, dest, "theirs", "taken.zip")
	f := fileNamed(t, src, "a")
	ok := packRequest{src: localFS{}, dir: src, dirID: localID(src, true), files: []file{f},
		dst: localFS{}, dest: dest, destID: localID(dest, true), name: "new.zip", format: packZip}
	changed := f
	changed.ID.ino++
	for _, tt := range []struct {
		what string
		edit func(r *packRequest)
		want string
	}{
		{"taken name", func(r *packRequest) { r.name = "taken.zip" }, "taken.zip already exists"},
		{"destination replaced", func(r *packRequest) { r.destID = localID(src, true) }, errDestReplaced.Error()},
		{"destination unknown", func(r *packRequest) { r.destID = fileID{} }, errDestReplaced.Error()},
		{"source folder replaced", func(r *packRequest) { r.dirID = localID(dest, true) }, "no longer the folder listed"},
		{"target changed", func(r *packRequest) { r.files = []file{changed} }, "changed"},
		{"trash source", func(r *packRequest) { r.src = trashSource{} }, errTrashReadOnly.Error()},
		{"trash destination", func(r *packRequest) { r.dst = trashSource{} }, errTrashReadOnly.Error()},
		{"memory destination", func(r *packRequest) { r.dst = &memSource{} }, "local filesystem only"},
	} {
		req := ok
		tt.edit(&req)
		made, _, err := packFiles(context.Background(), req, noProgress{})
		if made || err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: made %v, err %v; want %q", tt.what, made, err, tt.want)
		}
		if tmp := packTemps(t, dest); len(tmp) != 0 {
			t.Errorf("%s: temporary files left: %v", tt.what, tmp)
		}
		if _, err := os.Lstat(filepath.Join(dest, "new.zip")); err == nil {
			t.Errorf("%s: an archive was made", tt.what)
		}
	}
	if readFile(t, filepath.Join(dest, "taken.zip")) != "theirs" {
		t.Error("the taken name was written over")
	}
}

// A name taken while the archive is written: the rename refuses it and keeps what is there.
func TestPackNameTakenMeanwhile(t *testing.T) {
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a")
	prog := &hooked{progress: noProgress{}, onName: func(string) { writeFiles(t, dest, "theirs", "out.tar") }}
	made, _, err := packHere(t, context.Background(), src, dest, "out.tar", packTar, prog, "a")
	if made || !errors.Is(err, errNameTaken) {
		t.Fatalf("made %v, err %v", made, err)
	}
	if readFile(t, filepath.Join(dest, "out.tar")) != "theirs" || len(packTemps(t, dest)) != 0 {
		t.Error("the newcomer was replaced, or the temporary file left")
	}
}

// Devices, FIFOs and sockets, a folder on another mount and an unreadable file are left
// out and named; the archive holds the rest.
func TestPackSkipsWhatItCannotHold(t *testing.T) {
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "d/mnt/inner")
	d := filepath.Join(root, "d")
	writeFiles(t, d, "ok", "a", "secret")
	writeFiles(t, filepath.Join(d, "mnt", "inner"), "elsewhere", "x")
	if err := unix.Mkfifo(filepath.Join(d, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	sock, err := net.Listen("unix", filepath.Join(d, "sock"))
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	fakeMountPoints(t, filepath.Join(d, "mnt"))
	unreadable := os.Getuid() != 0
	if unreadable {
		if err := os.Chmod(filepath.Join(d, "secret"), 0); err != nil {
			t.Fatal(err)
		}
	}
	dest := realDir(t, t.TempDir())
	made, left, err := packHere(t, context.Background(), root, dest, "out.tar", packTar, noProgress{}, "d")
	if !made || err == nil {
		t.Fatalf("made %v, err %v", made, err)
	}
	for _, line := range []string{"d/fifo " + errPackSpecial.Error(), "d/sock " + errPackSpecial.Error(), "d/mnt " + errMountPoint.Error()} {
		if !strings.Contains(err.Error(), line) {
			t.Errorf("no line %q in %v", line, err)
		}
	}
	wantLeft := 3
	if unreadable {
		wantLeft++
		if !strings.Contains(err.Error(), "d/secret: not packed: ") {
			t.Errorf("unreadable file not named: %v", err)
		}
	}
	if left != wantLeft {
		t.Errorf("left %d, want %d", left, wantLeft)
	}
	got := readPacked(t, filepath.Join(dest, "out.tar"), packTar)
	if got["d/a"].data != "ok" {
		t.Errorf("entries %v", got)
	}
	for _, n := range []string{"d/fifo", "d/sock", "d/mnt/", "d/mnt/inner/x"} {
		if _, ok := got[n]; ok {
			t.Errorf("%s packed", n)
		}
	}
}

// A folder packed into itself: the archive being written is never one of its entries.
func TestPackIntoItself(t *testing.T) {
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "d")
	d := filepath.Join(root, "d")
	writeFiles(t, d, strings.Repeat("x", 3*copyChunk), "big")
	for _, f := range packFormats {
		name := "self" + f.ext()
		made, _, err := packHere(t, context.Background(), root, d, name, f, noProgress{}, "d")
		if !made || err != nil {
			t.Fatalf("%v: made %v, err %v", f, made, err)
		}
		for n := range readPacked(t, filepath.Join(d, name), f) {
			if strings.Contains(n, ".twin-pack-") || strings.HasPrefix(path.Base(n), "self") {
				t.Errorf("%v: the archive holds %s", f, n)
			}
		}
		if err := os.Remove(filepath.Join(d, name)); err != nil {
			t.Fatal(err)
		}
	}
}

// A top item that is a symlink to a folder is packed as the link, never followed.
func TestPackLinkItemIsALink(t *testing.T) {
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "real")
	writeFiles(t, filepath.Join(root, "real"), "inside", "f")
	if err := os.Symlink("real", filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	dest := realDir(t, t.TempDir())
	if made, _, err := packHere(t, context.Background(), root, dest, "l.zip", packZip, noProgress{}, "link"); !made || err != nil {
		t.Fatalf("made %v, err %v", made, err)
	}
	got := readPacked(t, filepath.Join(dest, "l.zip"), packZip)
	if len(got) != 1 || got["link"].kind != tar.TypeSymlink || got["link"].link != "real" {
		t.Errorf("entries %+v", got)
	}
}

// A file that grows or shrinks while it is read fails the whole pack, and leaves nothing.
func TestPackFileChangingMidRead(t *testing.T) {
	for _, change := range []string{"grow", "shrink"} {
		for _, f := range []packFormat{packZip, packTarGz} {
			src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
			big := filepath.Join(src, "big")
			writeFiles(t, src, strings.Repeat("y", 3*copyChunk), "big")
			done := false
			prog := &hooked{progress: noProgress{}, onBytes: func(int64) {
				if done {
					return
				}
				done = true
				size := int64(5 * copyChunk)
				if change == "shrink" {
					size = copyChunk / 2
				}
				if err := os.Truncate(big, size); err != nil {
					t.Error(err)
				}
			}}
			made, _, err := packHere(t, context.Background(), src, dest, "out"+f.ext(), f, prog, "big")
			if made || !errors.Is(err, errPackChanged) || !strings.Contains(err.Error(), "big changed while") {
				t.Errorf("%s %v: made %v, err %v", change, f, made, err)
			}
			if entries, _ := os.ReadDir(dest); len(entries) != 0 {
				t.Errorf("%s %v: left %v", change, f, entries)
			}
		}
	}
}

// Cancel within a file, and while paused between entries: nothing is left.
func TestPackCancel(t *testing.T) {
	src := realDir(t, t.TempDir())
	writeFiles(t, src, strings.Repeat("z", 3*copyChunk), "a", "b")
	for _, at := range []string{"chunk", "entry"} {
		dest := realDir(t, t.TempDir())
		ctx, cancel := context.WithCancel(context.Background())
		prog := &hooked{progress: noProgress{}}
		if at == "chunk" {
			prog.onBytes = func(int64) { cancel() }
		} else {
			prog.onName = func(name string) {
				if name == "b" {
					cancel()
				}
			}
		}
		made, _, err := packHere(t, ctx, src, dest, "out.tar.zst", packTarZst, prog, "a", "b")
		cancel()
		if made || !isCancel(err) || !strings.Contains(err.Error(), "Pack cancelled: nothing was packed") {
			t.Errorf("%s: made %v, err %v", at, made, err)
		}
		if entries, _ := os.ReadDir(dest); len(entries) != 0 {
			t.Errorf("%s: left %v", at, entries)
		}
	}
}

// A full destination: a tar that cannot fit is refused before anything is written; a
// write that fails with ENOSPC fails the pack, naming the folder, and leaves nothing.
func TestPackFullDestination(t *testing.T) {
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, strings.Repeat("q", 4096), "a")
	old := fstatfs
	fstatfs = func(fd int, buf *unix.Statfs_t) error {
		if err := old(fd, buf); err != nil {
			return err
		}
		buf.Bavail = 1
		return nil
	}
	made, _, err := packHere(t, context.Background(), src, dest, "out.tar", packTar, noProgress{}, "a")
	fstatfs = old
	if made || err == nil || !strings.Contains(err.Error(), "does not have room for the archive") {
		t.Errorf("tar: made %v, err %v", made, err)
	}
	oldSync := syncFile
	syncFile = func(*os.File) error { return syscall.ENOSPC }
	t.Cleanup(func() { syncFile = oldSync })
	made, _, err = packHere(t, context.Background(), src, dest, "out.zip", packZip, noProgress{}, "a")
	if made || err == nil || !strings.Contains(err.Error(), dest+" is full") {
		t.Errorf("zip: made %v, err %v", made, err)
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Errorf("left %v", entries)
	}
}

// A read-only destination: the temporary file cannot be made, and nothing is.
func TestPackReadOnlyDestination(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes into a read-only folder")
	}
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a")
	if err := os.Chmod(dest, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dest, 0o755) })
	made, _, err := packHere(t, context.Background(), src, dest, "out.zip", packZip, noProgress{}, "a")
	if made || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("made %v, err %v", made, err)
	}
}

// altF5 is the Pack key.
var altF5 = tea.KeyPressMsg{Code: tea.KeyF5, Mod: tea.ModAlt}

// The dialog through Update: Alt+F5 offers the target's name as a zip; the format follows
// the arrows and the name its extension; a taken name is refused in the dialog; Enter runs
// the job, which leaves the archive in the other pane with the cursor on it; Esc closes.
func TestPackDialog(t *testing.T) {
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a")
	writeFiles(t, dest, "theirs", "a.tar.gz")
	m := cursorTo(t, newTestModel(t, src, dest), "a")
	m = send(t, m, altF5)
	c, ok := top(m).(packModal)
	if !ok || c.name.Value() != "a.zip" || c.req.format != packZip {
		t.Fatalf("opened %T %+v, log %q", top(m), c, logText(m))
	}
	m = send(t, m, press(tea.KeyRight)) // On the name: moves its cursor only
	if c := top(m).(packModal); c.req.format != packZip {
		t.Fatalf("format %v", c.req.format)
	}
	m = send(t, send(t, m, press(tea.KeyTab)), press(tea.KeyRight))
	if c := top(m).(packModal); c.req.format != packTarGz || c.name.Value() != "a.tar.gz" {
		t.Fatalf("format %v, name %q", c.req.format, c.name.Value())
	}
	m = send(t, m, press(tea.KeyEnter))
	c, ok = top(m).(packModal)
	if !ok || !strings.Contains(c.note, "a.tar.gz already exists") {
		t.Fatalf("taken name: %T %q", top(m), c.note)
	}
	if !strings.Contains(m.render(), "already exists") {
		t.Error("the note is not drawn")
	}
	m = send(t, send(t, m, press(tea.KeyRight)), press(tea.KeyLeft)) // tar.zst, back to tar.gz
	m = send(t, m, press(tea.KeyLeft))                               // zip
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	m = send(t, m, tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl}) // Clears the name
	m = typeText(t, m, "backup")
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if top(m) != nil || len(m.errLog) != 0 {
		t.Fatalf("modal %T, log %q", top(m), logText(m))
	}
	archive := filepath.Join(dest, "backup.zip")
	if got := readPacked(t, archive, packZip); got["a"].data != "data" {
		t.Errorf("archive %+v", got)
	}
	if m.notice != "Packed "+archive {
		t.Errorf("notice %q", m.notice)
	}
	if f := m.rightPane.files[m.rightPane.cursor]; f.Path != archive {
		t.Errorf("the other pane's cursor on %q", f.Path)
	}
	m = send(t, m, altF5)
	if _, ok := top(m).(packModal); !ok {
		t.Fatalf("opened %T", top(m))
	}
	if m = send(t, m, press(tea.KeyEscape)); top(m) != nil {
		t.Errorf("Esc left %T", top(m))
	}
}

// Pack does nothing on the parent entry, and refuses an other pane that is not local,
// before the dialog.
func TestPackActionRefuses(t *testing.T) {
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a")
	m := newTestModel(t, src, dest)
	m.leftPane.cursor = 0 // ..
	if m = send(t, m, altF5); top(m) != nil {
		t.Errorf("..: %T opened", top(m))
	}
	m = cursorTo(t, newTestModel(t, src, dest), "a")
	m.rightPane.source = trashSource{}
	if m = send(t, m, altF5); top(m) != nil || !strings.Contains(logText(m), errTrashReadOnly.Error()) {
		t.Errorf("trash: %T, log %q", top(m), logText(m))
	}
}

// Search results are packed from their own folders, each under its name; two of one name
// are refused, and so is a pane of results as the destination.
func TestPackSearchResults(t *testing.T) {
	root, other := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	mkdirs(t, root, "a", "b")
	writeFiles(t, filepath.Join(root, "a"), "from a", "x.txt", "y.txt")
	writeFiles(t, filepath.Join(root, "b"), "from b", "x.txt", "z.txt")
	m := findFor(t, newTestModel(t, root, other), ".txt")
	m = send(t, resultTo(t, m, "a/y.txt"), press(tea.KeyInsert))
	m = send(t, resultTo(t, m, "b/z.txt"), press(tea.KeyInsert))
	m = send(t, m, altF5)
	if c, ok := top(m).(packModal); !ok || c.name.Value() != filepath.Base(root)+".zip" {
		t.Fatalf("opened %T, log %q", top(m), logText(m))
	}
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if len(m.errLog) != 0 {
		t.Fatalf("log %q", logText(m))
	}
	archives, _ := filepath.Glob(filepath.Join(other, "*.zip"))
	if len(archives) != 1 || filepath.Base(archives[0]) != filepath.Base(root)+".zip" {
		t.Fatalf("archives %v", archives)
	}
	got := readPacked(t, archives[0], packZip)
	if len(got) != 2 || got["y.txt"].data != "from a" || got["z.txt"].data != "from b" {
		t.Errorf("entries %+v", got)
	}

	m.leftPane.selected, m.leftPane.selectionLost = map[string]fileID{}, false
	m = send(t, resultTo(t, m, "a/x.txt"), press(tea.KeyInsert))
	m = send(t, resultTo(t, m, "b/x.txt"), press(tea.KeyInsert))
	if m = send(t, m, altF5); top(m) != nil {
		t.Fatalf("opened %T", top(m))
	}
	assertLog(t, m, "Pack: more than one item is called x.txt")

	into := send(t, send(t, m, press(tea.KeyTab)), altF5) // From the local pane into the results
	if top(into) != nil {
		t.Fatalf("opened %T", top(into))
	}
	assertLog(t, into, errSearchReadOnly.Error())
}

// When every target is left out, no archive is made, and the reasons are named.
func TestPackNothingPacked(t *testing.T) {
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	if err := unix.Mkfifo(filepath.Join(src, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	made, left, err := packHere(t, context.Background(), src, dest, "out.tar.zst", packTarZst, noProgress{}, "fifo")
	if made || left != 1 || err == nil || !strings.Contains(err.Error(), "fifo "+errPackSpecial.Error()) ||
		!strings.Contains(err.Error(), "Pack: nothing could be packed; no archive was made") {
		t.Errorf("made %v, left %d, err %v", made, left, err)
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Errorf("left %v", entries)
	}
}

// A procfs file lists a size of 0 whatever it holds: it is left out, never packed empty.
func TestPackProcFile(t *testing.T) {
	if _, err := os.Stat("/proc/cpuinfo"); err != nil {
		t.Skip("no /proc/cpuinfo")
	}
	dest := realDir(t, t.TempDir())
	made, _, err := packHere(t, context.Background(), "/proc", dest, "cpu.tar", packTar, noProgress{}, "cpuinfo")
	if made || err == nil || !strings.Contains(err.Error(), "cpuinfo "+errPackLonger.Error()) ||
		!strings.Contains(err.Error(), "nothing could be packed") {
		t.Errorf("made %v, err %v", made, err)
	}
	if entries, _ := os.ReadDir(dest); len(entries) != 0 {
		t.Errorf("left %v", entries)
	}
}

// sizeHolds on a file shorter and one longer than the size given, and one just right.
func TestPackSizeHolds(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "four", "f")
	in, err := os.Open(filepath.Join(dir, "f"))
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	for size, want := range map[int64]error{4: nil, 0: errPackLonger, 3: errPackLonger, 5: errPackShorter, 4096: errPackShorter} {
		if err := sizeHolds(in, size); !errors.Is(err, want) || (want == nil) != (err == nil) {
			t.Errorf("size %d: %v, want %v", size, err, want)
		}
	}
	const sys = "/sys/kernel/mm/transparent_hugepage/enabled"
	if f, err := os.Open(sys); err == nil {
		defer f.Close()
		if st, err := f.Stat(); err == nil {
			if err := sizeHolds(f, st.Size()); !errors.Is(err, errPackShorter) {
				t.Errorf("%s (size %d): %v", sys, st.Size(), err)
			}
		}
	}
}

// Names a tar's USTAR header cannot hold: UTF-8 beyond ASCII, or longer than 100 bytes, go in
// PAX records; a long name that is not UTF-8 goes in a GNU long name, byte for byte.
func TestPackTarLongAndForeignNames(t *testing.T) {
	root := realDir(t, t.TempDir())
	long := strings.Repeat("l", 150)
	foreign := strings.Repeat("\xff", 120)
	writeFiles(t, root, "x", "ünïcødé", long, foreign)
	dest := realDir(t, t.TempDir())
	if made, _, err := packHere(t, context.Background(), root, dest, "n.tar", packTar, noProgress{}, "ünïcødé", long, foreign); !made || err != nil {
		t.Fatalf("made %v, err %v", made, err)
	}
	raw := mustRead(t, filepath.Join(dest, "n.tar"))
	tr := tar.NewReader(bytes.NewReader(raw))
	formats := map[string]tar.Format{}
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		formats[h.Name] = h.Format
	}
	for name, want := range map[string]tar.Format{"ünïcødé": tar.FormatPAX, long: tar.FormatPAX, foreign: tar.FormatGNU} {
		if got, ok := formats[name]; !ok || got&want == 0 {
			t.Errorf("%q: format %v (listed %v), want %v", name, got, ok, want)
		}
	}
	if !bytes.Contains(raw, []byte("././@LongLink")) || !bytes.Contains(raw, []byte(foreign)) {
		t.Error("the long name that is not UTF-8 is not a GNU long name of its bytes")
	}
}

// A tree deeper than fdDepth: the walk closes the folders above and opens them again, and
// every level is packed.
func TestPackDeepTree(t *testing.T) {
	root := realDir(t, t.TempDir())
	parts := make([]string, fdDepth+5)
	for i := range parts {
		parts[i] = "d"
	}
	deep := filepath.Join(parts...)
	mkdirs(t, root, deep)
	writeFiles(t, filepath.Join(root, deep), "bottom", "f")
	writeFiles(t, filepath.Join(root, "d"), "top", "g")
	dest := realDir(t, t.TempDir())
	if made, left, err := packHere(t, context.Background(), root, dest, "deep.zip", packZip, noProgress{}, "d"); !made || left != 0 || err != nil {
		t.Fatalf("made %v, left %d, err %v", made, left, err)
	}
	got := readPacked(t, filepath.Join(dest, "deep.zip"), packZip)
	if got[strings.Join(parts, "/")+"/f"].data != "bottom" || got["d/g"].data != "top" || len(got) != len(parts)+2 {
		t.Errorf("%d entries", len(got))
	}
}

// Pause through the job engine stops a pack at its next chunk; resume lets it end.
func TestPackPauseAndResume(t *testing.T) {
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	data := strings.Repeat("p", 3*copyChunk+7)
	writeFiles(t, src, data, "big")
	m := newTestModel(t, src, dest)
	r := newJobRunner(t, m)
	reached, release := make(chan struct{}), make(chan struct{})
	waiting := make(chan int64, 16)
	var once sync.Once
	var jobID atomic.Int64
	jm := r.m.jobs
	req := packRequest{src: localFS{}, dir: src, dirID: localID(src, true), files: []file{fileNamed(t, src, "big")},
		dst: localFS{}, dest: dest, destID: localID(dest, true), name: "big.tar.gz", format: packTarGz}
	spec := hook(packJob(req), func(p progress) progress {
		return &hooked{progress: p,
			onBytes: func(int64) { once.Do(func() { close(reached); <-release }) },
			onWait: func(total int64) {
				for _, in := range jm.list() {
					if in.id == int(jobID.Load()) && in.state == jobPaused {
						waiting <- total
					}
				}
			},
		}
	})
	j, run := r.m.jobs.add(spec)
	jobID.Store(int64(j.id))
	r.start(run)
	r.start(r.m.jobs.listen())
	<-reached
	if !jm.pause(j.id) {
		t.Fatal("not paused")
	}
	close(release)
	if got := <-waiting; got != copyChunk {
		t.Fatalf("paused after %d bytes, want %d", got, copyChunk)
	}
	if tmp := packTemps(t, dest); len(tmp) != 1 {
		t.Fatalf("while paused: %v", tmp)
	}
	if !jm.resume(j.id) {
		t.Fatal("not resumed")
	}
	m = r.finish()
	if in := jobListed(t, m, j.id); in.state != jobDone {
		t.Fatalf("at the end: %+v", in)
	}
	if got := readPacked(t, filepath.Join(dest, "big.tar.gz"), packTarGz); got["big"].data != data {
		t.Error("the archive does not hold the file")
	}
	if tmp := packTemps(t, dest); len(tmp) != 0 {
		t.Errorf("temporary files left: %v", tmp)
	}
}

// The Pack dialog fills the active pane's box as the other pane dialogs do, every line of
// it the box's width, at a normal size, a narrow one and a tiny one; a long name is cut in
// its middle and the folder shortened, as a header shortens it.
func TestGoldenPackDialog(t *testing.T) {
	for _, tt := range []struct {
		name          string
		width, height int
	}{
		{"pack_dialog_120", 120, 30},
		{"pack_dialog_50", 50, 16},
		{"pack_dialog_tiny", 20, 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := longTempDir(t)
			mkdirs(t, base, "src", "dst")
			srcDir, dstDir := filepath.Join(base, "src"), filepath.Join(base, "dst")
			report := "Annual report — Отчёт за 2026 год, the long version.pdf"
			writeFiles(t, srcDir, "data", report, "b.txt")
			fixLocal(t, base)
			m := newTestModel(t, srcDir, dstDir)
			m.home = filepath.Dir(base)
			m = send(t, m, tea.WindowSizeMsg{Width: tt.width, Height: tt.height})
			m = send(t, cursorTo(t, m, report), altF5)
			if _, ok := top(m).(packModal); !ok {
				t.Fatalf("no Pack dialog, got %T", top(m))
			}
			w, h := m.activePane().boxSize()
			box := strings.Split(top(m).paneView(&m, w, h), "\n")
			if len(box) != h {
				t.Errorf("%d lines, want the box's %d", len(box), h)
			}
			for i, line := range box {
				if got := ansi.StringWidth(line); got != w {
					t.Errorf("line %d is %d cells, want the box's %d: %q", i, got, w, ansi.Strip(line))
				}
			}
			golden.RequireEqual(t, frame(m))
			if tt.height < 16 {
				return
			}
			c := top(m).(packModal) // A refusal stays when rows run short, the reminder does not
			c.note = "taken.zip already exists"
			if got := ansi.Strip(c.paneView(&m, w, h)); !strings.Contains(got, "already") || strings.Contains(got, "nothing is") {
				t.Errorf("with a note:\n%s", got)
			}
		})
	}
}
