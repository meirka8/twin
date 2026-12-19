package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/sys/unix"
)

// treeSource is an importSource kept in memory whose listings are given whole, so that a
// test can make them say anything a hostile archive or server could: names that are paths,
// modes, sizes that lie, links anywhere.
type treeSource struct {
	dirs map[string][]file // Folder → its listing; a folder with no key cannot be listed
	data map[string]string // File → its content
	// open, if set, gives the reader of a file instead of data.
	open func(p string) (io.ReadCloser, error)
	// listErr fails the listing of a folder, with its entries if any.
	listErr map[string]error
}

var (
	_ importSource = (*treeSource)(nil)
	_              = assertComparable[*treeSource]
)

// treeTime is the time of every entry of a treeSource.
var treeTime = time.Date(2020, 5, 6, 7, 8, 9, 0, time.UTC)

func newTree() *treeSource {
	return &treeSource{dirs: map[string][]file{"/": nil}, data: map[string]string{}, listErr: map[string]error{}}
}

func (s *treeSource) importSource() {}

func (s *treeSource) List(dir string) ([]file, error) {
	files, ok := s.dirs[dir]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return slices.Clone(files), s.listErr[dir]
}

func (s *treeSource) Parent(dir string) (string, bool) { return path.Dir(dir), dir != "/" }

func (s *treeSource) Open(p string) (io.ReadCloser, error) {
	if s.open != nil {
		return s.open(p)
	}
	content, ok := s.data[p]
	if !ok {
		return nil, fs.ErrNotExist
	}
	return io.NopCloser(strings.NewReader(content)), nil
}

// add lists f in dir, its path dir/name unless f has one, and returns it.
func (s *treeSource) add(dir string, f file) file {
	if f.Path == "" {
		f.Path = path.Join(dir, f.Name)
	}
	if f.ModTime.IsZero() {
		f.ModTime = treeTime
	}
	s.dirs[dir] = append(s.dirs[dir], f)
	return f
}

// file lists a file of content with mode in dir.
func (s *treeSource) file(dir, name, content string, mode fs.FileMode) file {
	f := s.add(dir, file{Name: name, Size: int64(len(content)), Mode: mode})
	s.data[f.Path] = content
	return f
}

// dir lists an empty folder name in parent.
func (s *treeSource) dir(parent, name string, mode fs.FileMode) file {
	f := s.add(parent, file{Name: name, IsDir: true, Mode: fs.ModeDir | mode})
	if _, ok := s.dirs[f.Path]; !ok {
		s.dirs[f.Path] = nil
	}
	return f
}

// link lists a symlink to target in dir.
func (s *treeSource) link(dir, name, target string) file {
	return s.add(dir, file{Name: name, IsSymlink: true, Mode: fs.ModeSymlink | 0777, LinkTarget: target})
}

// top is the entry name at the top of s.
func (s *treeSource) top(t *testing.T, name string) file {
	t.Helper()
	for _, f := range s.dirs["/"] {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("%q not at the top", name)
	return file{}
}

// runImport is importBatch with no destination identity to check, and only its error.
func runImport(ctx context.Context, items []transferItem, s Source, dst string, opts copyOptions, prog progress) error {
	_, err := importBatch(ctx, items, s, dst, fileID{}, opts, prog)
	return err
}

// importAll imports the clean items named of s into dst.
func importAll(t *testing.T, s *treeSource, dst string, names ...string) error {
	t.Helper()
	var items []transferItem
	for _, n := range names {
		items = append(items, cleanItem(s.top(t, n)))
	}
	return runImport(context.Background(), items, s, dst, copyOptions{}, noProgress{})
}

// entries lists dir, recursively, as "path mode" lines (links with their target), sorted.
func entries(t *testing.T, dir string) []string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err
		}
		rel, _ := filepath.Rel(dir, p)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		line := rel + " " + info.Mode().String()
		if info.Mode()&fs.ModeSymlink != 0 {
			target, _ := os.Readlink(p)
			line += " -> " + target
		}
		out = append(out, line)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(out)
	return out
}

// assertNoTemp fails if a temporary file of a copy is left anywhere under dir.
func assertNoTemp(t *testing.T, dir string) {
	t.Helper()
	for _, e := range entries(t, dir) {
		if strings.Contains(e, ".twin-copy-") {
			t.Errorf("temporary file left: %s", e)
		}
	}
}

func TestImportCopiesATree(t *testing.T) {
	s := newTree()
	s.dir("/", "d", 0750)
	s.file("/d", "a", "alpha", 0640)
	s.dir("/d", "sub", 0700)
	s.file("/d/sub", "b", "beta", 0600)
	s.link("/d", "l", "sub/b")
	s.file("/", "top", "top!", 0644)
	dst := t.TempDir()
	prog := &progressCounter{}
	items := []transferItem{cleanItem(s.top(t, "d")), cleanItem(s.top(t, "top"))}
	if err := runImport(context.Background(), items, s, dst, copyOptions{verify: true}, prog); err != nil {
		t.Fatal(err)
	}
	want := []string{"d drwxr-x---", "d/a -rw-r-----", "d/l Lrwxrwxrwx -> sub/b", "d/sub drwx------", "d/sub/b -rw-------", "top -rw-r--r--"}
	if got := entries(t, dst); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	if readFile(t, filepath.Join(dst, "d/sub/b")) != "beta" || readFile(t, filepath.Join(dst, "d/l")) != "beta" {
		t.Error("contents")
	}
	for _, p := range []string{"d", "d/a", "d/sub", "top"} {
		if info, err := os.Stat(filepath.Join(dst, p)); err != nil || !info.ModTime().Equal(treeTime) {
			t.Errorf("%s: time %v %v", p, info.ModTime(), err)
		}
	}
	// Bytes count twice with verify; files are the files and links.
	if prog.totalBytes.Load() != 2*int64(len("alphabetatop!")) || prog.bytes.Load() != prog.totalBytes.Load() ||
		prog.totalFiles.Load() != 4 || prog.files.Load() != 4 {
		t.Errorf("progress %d/%d bytes, %d/%d files", prog.bytes.Load(), prog.totalBytes.Load(), prog.files.Load(), prog.totalFiles.Load())
	}
}

// No name a source lists leads anywhere but into the folder it is listed in, at the top of
// the batch (planBatch, and the batch again) or inside a folder.
func TestImportRefusesNamesThatArePaths(t *testing.T) {
	bad := []string{"../x", "/etc/x", "a/b", "", ".", "..", "x\x00y", strings.Repeat("n", 256)}
	s := newTree()
	s.dir("/", "d", 0755)
	for _, n := range bad {
		s.file("/d", n, "evil", 0644)
		s.file("/", n, "evil", 0644)
	}
	s.file("/d", "ok", "fine", 0644)
	root := t.TempDir()
	dst := filepath.Join(root, "dst")
	if err := os.Mkdir(dst, 0755); err != nil {
		t.Fatal(err)
	}

	plan := planBatch(s, s.dirs["/"], dst)
	if len(plan.rejected) != len(bad) || len(plan.clean) != 1 || plan.clean[0].Name != "d" {
		t.Fatalf("plan %+v", plan)
	}

	items := []transferItem{}
	for _, f := range s.dirs["/"] {
		items = append(items, cleanItem(f))
	}
	err := runImport(context.Background(), items, s, dst, copyOptions{}, noProgress{})
	if err == nil {
		t.Fatal("no error")
	}
	for _, n := range bad[:len(bad)-1] {
		if !strings.Contains(err.Error(), fmt.Sprintf("%q is not a file name", n)) {
			t.Errorf("%q not reported: %v", n, err)
		}
	}
	if !strings.Contains(err.Error(), `"nnnn`) || !strings.Contains(err.Error(), "the name is too long") {
		t.Errorf("the long name not reported: %v", err)
	}
	if got := entries(t, root); !slices.Equal(got, []string{"dst drwxr-xr-x", "dst/d drwxr-xr-x", "dst/d/ok -rw-r--r--"}) {
		t.Errorf("got %q", got)
	}
}

// A symlink of the source is a link and nothing else: never gone through, whether the batch
// made it a moment before or it was at the destination already.
func TestImportNeverWritesThroughALink(t *testing.T) {
	outside := t.TempDir()
	t.Run("same name in one listing", func(t *testing.T) {
		s := newTree()
		s.dir("/", "d", 0755)
		s.link("/d", "link", outside)
		s.dir("/d", "link", 0755)
		s.file("/d/link", "x", "evil", 0644)
		s.file("/d", "ok", "fine", 0644)
		dst := t.TempDir()
		err := importAll(t, s, dst, "d")
		if err == nil || !strings.Contains(err.Error(), "d/link: 2 entries of its folder are called that") {
			t.Fatalf("error %v", err)
		}
		if got := entries(t, dst); !slices.Equal(got, []string{"d drwxr-xr-x", "d/ok -rw-r--r--"}) {
			t.Errorf("got %q", got)
		}
	})
	t.Run("link to / then into it", func(t *testing.T) {
		s := newTree()
		s.link("/", "link", "/")
		s.dir("/", "d", 0755)
		s.link("/d", "up", outside)
		dst := t.TempDir()
		if err := importAll(t, s, dst, "link", "d"); err != nil {
			t.Fatal(err)
		}
		// The second batch merges d/up as a folder: up is the link the first made.
		s2 := newTree()
		s2.dir("/", "d", 0755)
		s2.dir("/d", "up", 0755)
		s2.file("/d/up", "x", "evil", 0644)
		plan := planBatch(s2, s2.dirs["/"], dst)
		if len(plan.conflicts) != 1 {
			t.Fatalf("plan %+v", plan)
		}
		err := runImport(context.Background(), []transferItem{plan.conflicts[0].overwrite()}, s2, dst, copyOptions{}, noProgress{})
		if err == nil || !strings.Contains(err.Error(), "d/up: destination is a symlink, not a directory") {
			t.Fatalf("error %v", err)
		}
		if got := entries(t, outside); len(got) != 0 {
			t.Errorf("written through the link: %q", got)
		}
		if got := entries(t, dst); !slices.Equal(got, []string{"d drwxr-xr-x", "d/up Lrwxrwxrwx -> " + outside, "link Lrwxrwxrwx -> /"}) {
			t.Errorf("got %q", got)
		}
	})
	t.Run("link without a target", func(t *testing.T) {
		s := newTree()
		s.add("/", file{Name: "l", IsSymlink: true})
		dst := t.TempDir()
		if err := importAll(t, s, dst, "l"); err == nil || !strings.Contains(err.Error(), "l is a symlink whose target is not known") {
			t.Fatalf("error %v", err)
		}
		if got := entries(t, dst); len(got) != 0 {
			t.Errorf("got %q", got)
		}
	})
}

func TestImportMasksModes(t *testing.T) {
	s := newTree()
	s.file("/", "suid", "x", 0755|fs.ModeSetuid|fs.ModeSetgid)
	s.dir("/", "sticky", 0777|fs.ModeSticky|fs.ModeSetgid)
	s.file("/", "none", "x", 0)
	s.dir("/", "nodir", 0)
	s.add("/", file{Name: "plain", IsDir: true}) // A folder by IsDir alone, as memSource lists one
	s.dirs["/plain"] = nil
	for _, tt := range []struct {
		umask fs.FileMode
		want  []string
	}{
		{0, []string{"nodir drwxr-xr-x", "none -rw-r--r--", "plain drwxr-xr-x", "sticky drwxrwxrwx", "suid -rwxr-xr-x"}},
		{0o027, []string{"nodir drwxr-x---", "none -rw-r-----", "plain drwxr-x---", "sticky drwxr-x---", "suid -rwxr-x---"}},
	} {
		old := processUmask
		processUmask = tt.umask
		dst := t.TempDir()
		err := importAll(t, s, dst, "suid", "sticky", "none", "nodir", "plain")
		processUmask = old
		if err != nil {
			t.Fatal(err)
		}
		if got := entries(t, dst); !slices.Equal(got, tt.want) {
			t.Errorf("umask %o: got %q", tt.umask, got)
		}
	}
}

func TestImportSkipsSpecialFiles(t *testing.T) {
	s := newTree()
	s.dir("/", "d", 0755)
	s.add("/d", file{Name: "dev", Mode: fs.ModeDevice | 0666})
	s.add("/d", file{Name: "chr", Mode: fs.ModeDevice | fs.ModeCharDevice | 0666})
	s.add("/d", file{Name: "fifo", Mode: fs.ModeNamedPipe | 0666})
	s.add("/d", file{Name: "sock", Mode: fs.ModeSocket | 0666})
	s.file("/d", "ok", "fine", 0644)
	s.add("/", file{Name: "topdev", Mode: fs.ModeDevice | 0666})
	dst := t.TempDir()
	err := importAll(t, s, dst, "d", "topdev")
	for _, n := range []string{"d/dev", "d/chr", "d/fifo", "d/sock", "topdev"} {
		if err == nil || !strings.Contains(err.Error(), n+" is a device, FIFO or socket; skipped") {
			t.Errorf("%s not reported: %v", n, err)
		}
	}
	if got := entries(t, dst); !slices.Equal(got, []string{"d drwxr-xr-x", "d/ok -rw-r--r--"}) {
		t.Errorf("got %q", got)
	}
}

// endless is a reader that never ends: what a zip bomb inflates to.
type endless struct{ read *int64 }

func (e endless) Read(p []byte) (int, error) {
	*e.read += int64(len(p))
	return len(p), nil
}

// A file is read to its listed size and one byte over, never more; one that is longer or
// shorter than listed is refused and leaves nothing.
func TestImportRefusesAFileOfAnotherSize(t *testing.T) {
	s := newTree()
	s.add("/", file{Name: "longer", Size: 3})
	s.data["/longer"] = "0123456789"
	s.add("/", file{Name: "shorter", Size: 30})
	s.data["/shorter"] = "0123456789"
	s.add("/", file{Name: "negative", Size: -1})
	s.add("/", file{Name: "bomb", Size: 10})
	s.file("/", "ok", "fine", 0644)
	var read int64
	s.open = s.openAgain(&read)
	dst := t.TempDir()
	err := importAll(t, s, dst, "longer", "shorter", "negative", "bomb", "ok")
	for _, line := range []string{"longer is longer than its listing says", "shorter is shorter than its listing says",
		"negative is listed with a negative size", "bomb is longer than its listing says"} {
		if err == nil || !strings.Contains(err.Error(), line) {
			t.Errorf("%q not reported: %v", line, err)
		}
	}
	if got := entries(t, dst); !slices.Equal(got, []string{"ok -rw-r--r--"}) {
		t.Errorf("got %q", got)
	}
	if read > copyChunk+11 { // At most one chunk's read of the reader; the limit cuts it
		t.Errorf("read %d bytes of the bomb", read)
	}
}

// openAgain is the Open of s that gives the endless reader for "/bomb".
func (s *treeSource) openAgain(read *int64) func(string) (io.ReadCloser, error) {
	return func(p string) (io.ReadCloser, error) {
		if p == "/bomb" {
			return io.NopCloser(endless{read}), nil
		}
		content, ok := s.data[p]
		if !ok {
			return nil, fs.ErrNotExist
		}
		return io.NopCloser(strings.NewReader(content)), nil
	}
}

func TestImportNonUTF8Name(t *testing.T) {
	s := newTree()
	s.file("/", "\xff\xfe.txt", "bytes", 0644)
	dst := t.TempDir()
	if err := importAll(t, s, dst, "\xff\xfe.txt"); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dst, "\xff\xfe.txt")) != "bytes" {
		t.Error("not copied")
	}
}

// Overwrite, overwrite if older, rename and merge, as the conflict dialog decides; an
// approved overwrite replaces only what the plan saw.
func TestImportConflicts(t *testing.T) {
	s := newTree()
	s.file("/", "a", "new a", 0644)
	s.file("/", "b", "new b", 0644)
	s.file("/", "old", "new old", 0644)
	s.file("/", "young", "new young", 0644)
	s.file("/", "r", "new r", 0644)
	s.dir("/", "d", 0755)
	s.file("/d", "in", "new in", 0644)
	s.file("/d", "added", "added", 0644)
	dst := t.TempDir()
	writeFiles(t, dst, "old", "a", "b", "old", "young", "r")
	mkdirs(t, dst, "d")
	writeFiles(t, filepath.Join(dst, "d"), "old in", "in", "kept")
	setTime(t, filepath.Join(dst, "old"), treeTime.Add(-time.Hour))
	setTime(t, filepath.Join(dst, "young"), treeTime.Add(time.Hour))

	plan := planBatch(s, s.dirs["/"], dst)
	if len(plan.conflicts) != 6 || len(plan.clean) != 0 || !plan.taken["a"] {
		t.Fatalf("plan %+v", plan)
	}
	byName := map[string]fileConflict{}
	for _, c := range plan.conflicts {
		byName[c.Source.Name] = c
		if c.Existing.Path != filepath.Join(dst, c.Source.Name) || !c.DestinationID.known() {
			t.Errorf("conflict %+v", c)
		}
	}
	older := func(c fileConflict) transferItem { it := c.overwrite(); it.ifOlder = true; return it }
	items := []transferItem{
		byName["a"].overwrite(),
		byName["b"].overwrite(), // Changed below: kept
		older(byName["old"]),
		older(byName["young"]),
		renamedItem(byName["r"].Source, "r (1)"),
		byName["d"].overwrite(),
	}
	writeFiles(t, dst, "changed b", "b")
	err := runImport(context.Background(), items, s, dst, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "b at the destination changed since") || !strings.Contains(err.Error(), "young at the destination is no longer older") {
		t.Fatalf("error %v", err)
	}
	for name, want := range map[string]string{"a": "new a", "b": "changed b", "old": "new old", "young": "old", "r": "old", "r (1)": "new r",
		"d/in": "new in", "d/kept": "old in", "d/added": "added"} {
		if got := readFile(t, filepath.Join(dst, name)); got != want {
			t.Errorf("%s: %q, want %q", name, got, want)
		}
	}
	assertNoTemp(t, dst)

	// A clean item whose name was taken meanwhile is not created over it.
	s.file("/", "late", "new late", 0644)
	writeFiles(t, dst, "first", "late")
	if err := importAll(t, s, dst, "late"); err == nil || !strings.Contains(err.Error(), "late appeared at the destination") {
		t.Fatalf("error %v", err)
	}
	if readFile(t, filepath.Join(dst, "late")) != "first" {
		t.Error("replaced")
	}
}

func setTime(t *testing.T, p string, when time.Time) {
	t.Helper()
	if err := os.Chtimes(p, when, when); err != nil {
		t.Fatal(err)
	}
}

// cancelOnRead cancels the batch when the file is first read, and then gives its content.
type cancelOnRead struct {
	r      io.Reader
	cancel func()
}

func (c *cancelOnRead) Read(p []byte) (int, error) {
	c.cancel()
	return c.r.Read(p)
}

// A cancelled import keeps what it finished, leaves no temporary file and does nothing more.
func TestImportCancel(t *testing.T) {
	s := newTree()
	s.file("/", "a", "alpha", 0644)
	s.file("/", "b", strings.Repeat("b", 3*copyChunk), 0644)
	s.file("/", "c", "gamma", 0644)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s.open = func(p string) (io.ReadCloser, error) {
		r := strings.NewReader(s.data[p])
		if p == "/b" {
			return io.NopCloser(&cancelOnRead{r: r, cancel: cancel}), nil
		}
		return io.NopCloser(r), nil
	}
	dst := t.TempDir()
	items := []transferItem{cleanItem(s.top(t, "a")), cleanItem(s.top(t, "b")), cleanItem(s.top(t, "c"))}
	err := runImport(ctx, items, s, dst, copyOptions{}, noProgress{})
	if !isCancel(err) || !strings.Contains(err.Error(), "Copy cancelled: copied files are kept; 2 of 3 items not done") {
		t.Fatalf("error %v", err)
	}
	if got := entries(t, dst); !slices.Equal(got, []string{"a -rw-r--r--"}) {
		t.Errorf("got %q", got)
	}

	// Cancelled before it starts: nothing is listed or written.
	err = runImport(ctx, items, s, dst, copyOptions{}, noProgress{})
	if !isCancel(err) || len(entries(t, dst)) != 1 {
		t.Errorf("error %v, %q", err, entries(t, dst))
	}
}

// A batch goes on after a failure: a file that cannot be opened, a folder that cannot be
// listed (not made at all) or only in part, a destination folder that cannot be written.
func TestImportFailsHalfway(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	s := newTree()
	s.file("/", "a", "alpha", 0644)
	s.add("/", file{Name: "gone", Size: 1})
	s.dir("/", "unlisted", 0755)
	delete(s.dirs, "/unlisted")
	s.dir("/", "part", 0755)
	s.file("/part", "p", "p", 0644)
	s.listErr["/part"] = errors.New("some unreadable")
	s.dir("/", "ro", 0755)
	s.file("/ro", "x", "x", 0644)
	s.file("/", "z", "zeta", 0644)
	dst := t.TempDir()
	mkdirs(t, dst, "ro")
	if err := os.Chmod(filepath.Join(dst, "ro"), 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dst, "ro"), 0755) })
	plan := planBatch(s, s.dirs["/"], dst)
	items := []transferItem{}
	for _, f := range plan.clean {
		items = append(items, cleanItem(f))
	}
	for _, c := range plan.conflicts {
		items = append(items, c.overwrite())
	}
	err := runImport(context.Background(), items, s, dst, copyOptions{}, noProgress{})
	for _, line := range []string{"gone: file does not exist", "unlisted: file does not exist", "part: some unreadable", "ro/x: open"} {
		if err == nil || !strings.Contains(err.Error(), line) {
			t.Errorf("%q not reported: %v", line, err)
		}
	}
	want := []string{"a -rw-r--r--", "part drwxr-xr-x", "part/p -rw-r--r--", "ro dr-xr-xr-x", "z -rw-r--r--"}
	if got := entries(t, dst); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
}

// A batch that does not fit is refused whole, before anything is written.
func TestImportChecksTheFreeSpace(t *testing.T) {
	s := newTree()
	s.file("/", "a", "alpha", 0644)
	old := fstatfs
	fstatfs = func(_ int, buf *unix.Statfs_t) error {
		*buf = unix.Statfs_t{Blocks: 100, Bavail: 1, Bsize: 2}
		return nil
	}
	t.Cleanup(func() { fstatfs = old })
	dst := t.TempDir()
	if err := importAll(t, s, dst, "a"); err == nil || !strings.Contains(err.Error(), "does not have room for this") {
		t.Fatalf("error %v", err)
	}
	if len(entries(t, dst)) != 0 {
		t.Error("written")
	}
}

// A listing that leads back to a folder above, a tree too deep or too big is refused.
func TestImportBounds(t *testing.T) {
	t.Run("loop", func(t *testing.T) {
		s := newTree()
		s.dir("/", "d", 0755)
		s.add("/d", file{Name: "again", Path: "/d", IsDir: true})
		s.file("/d", "ok", "ok", 0644)
		dst := t.TempDir()
		if err := importAll(t, s, dst, "d"); err == nil || !strings.Contains(err.Error(), "d/again lists a folder above it again") {
			t.Fatalf("error %v", err)
		}
		if got := entries(t, dst); !slices.Equal(got, []string{"d drwxr-xr-x", "d/ok -rw-r--r--"}) {
			t.Errorf("got %q", got)
		}
	})
	t.Run("depth", func(t *testing.T) {
		s := newTree()
		s.dir("/", "d", 0755)
		dir := "/d"
		for range importMaxDepth + 5 {
			dir = s.dir(dir, "d", 0755).Path
		}
		dst := t.TempDir()
		if err := importAll(t, s, dst, "d"); err == nil || !strings.Contains(err.Error(), "folders deep; not copied") {
			t.Fatalf("error %v", err)
		}
		// What is above the cut is copied, descriptors bounded on the way (descend).
		if _, err := os.Stat(filepath.Join(dst, strings.Repeat("d/", importMaxDepth))); err != nil {
			t.Error(err)
		}
	})
	t.Run("entries", func(t *testing.T) {
		old := importMaxEntries
		importMaxEntries = 3
		t.Cleanup(func() { importMaxEntries = old })
		s := newTree()
		s.dir("/", "d", 0755)
		s.dir("/d", "e", 0755)
		for _, n := range []string{"1", "2", "3"} {
			s.file("/d/e", n, n, 0644)
		}
		s.file("/", "small", "s", 0644)
		dst := t.TempDir()
		if err := importAll(t, s, dst, "d", "small"); err == nil || !strings.Contains(err.Error(), "d takes the batch past its limit of entries") {
			t.Fatalf("error %v", err)
		}
		if got := entries(t, dst); !slices.Equal(got, []string{"small -rw-r--r--"}) {
			t.Errorf("got %q", got)
		}
	})
}

// uploadSource stands in for a source files may be copied into (SFTP, to come).
type uploadSource struct{ memSource }

func (*uploadSource) uploadDest() {}

var _ uploadDest = (*uploadSource)(nil)

func TestTransferRoute(t *testing.T) {
	local, tree, upload, mem := localFS{}, newTree(), &uploadSource{}, &memSource{}
	search := &searchSource{}
	for _, tt := range []struct {
		name     string
		move     bool
		src, dst Source
		route    transferRoute
		err      string
	}{
		{"local copy", false, local, local, routeCopy, ""},
		{"local move", true, local, local, routeCopy, ""},
		{"trash copy", false, trashSource{}, local, routeCopy, ""},
		{"trash move", true, trashSource{}, local, routeRefused, "Move: the trash"},
		{"search copy", false, search, local, routeCopy, ""},
		{"search move", true, search, local, routeRefused, "Move: search results"},
		{"import copy", false, tree, local, routeImport, ""},
		{"import move", true, tree, local, routeRefused, "Move: files there can only be copied"},
		{"into an import source", false, local, tree, routeRefused, "Copy: files there can only be viewed and copied out"},
		{"upload", false, local, upload, routeRefused, "Copy: copying into it is not supported yet"},
		{"upload move", true, local, upload, routeRefused, "Move works on the local filesystem only"},
		{"upload from an import", false, tree, upload, routeRefused, "Copy works on the local filesystem only"},
		{"import to import", false, tree, tree, routeRefused, "Copy: files there can only be viewed and copied out"},
		{"other source", false, mem, local, routeRefused, "Copy works on the local filesystem only"},
		{"into the trash", false, local, trashSource{}, routeRefused, "Copy: the trash can only be"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			route, err := transferRouteFor(tt.move, tt.src, tt.dst)
			if route != tt.route || (err == nil) != (tt.err == "") || err != nil && !strings.HasPrefix(err.Error(), tt.err) {
				t.Errorf("route %d, error %v", route, err)
			}
			if (transferSources(tt.move, tt.src, tt.dst) == nil) != (tt.err == "") {
				t.Error("transferSources disagrees")
			}
		})
	}
	// Nothing else is let through for an import source: it changes no file.
	for _, action := range []string{"Delete", "Trash", "MkDir"} {
		if err := localOnly(action, tree); err == nil || err.Error() != action+": files there can only be viewed and copied out" || localFiles(action, tree) == nil {
			t.Errorf("%s: %v", action, err)
		}
	}
}

// keyedSource names its paths for the job queue: under a local archive, or opaque.
type keyedSource struct {
	treeSource
	archive string // "" for opaque keys
}

func (s *keyedSource) JobKey(p string) (string, bool) {
	if s.archive != "" {
		return filepath.Join(s.archive, p), true
	}
	return "sftp://host" + p, false
}

func TestJobPathsOfSources(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "zip", "a.zip")
	archive := filepath.Join(dir, "a.zip")
	remote := &keyedSource{}
	inArchive := &keyedSource{archive: archive}
	tree := newTree()

	if local, keys := sourceJobPaths(localFS{}, []string{"/x"}); !slices.Equal(local, []string{"/x"}) || keys != nil {
		t.Errorf("local %q %q", local, keys)
	}
	if local, keys := sourceJobPaths(trashSource{}, []string{"/x"}); !slices.Equal(local, []string{"/x"}) || keys != nil {
		t.Errorf("trash %q %q", local, keys)
	}
	if local, keys := sourceJobPaths(remote, []string{"/x"}); local != nil || !slices.Equal(keys, []string{"sftp://host/x"}) {
		t.Errorf("remote %q %q", local, keys)
	}
	if local, keys := sourceJobPaths(inArchive, []string{"/m/x"}); !slices.Equal(local, []string{archive + "/m/x"}) || keys != nil {
		t.Errorf("archive %q %q", local, keys)
	}
	if local, keys := sourceJobPaths(tree, []string{"/x"}); local != nil || !slices.Equal(keys, []string{"*main.treeSource:/x"}) {
		t.Errorf("tree %q %q", local, keys)
	}

	// A keyer that says local for a key that is not an absolute path is taken at its word
	// only as far as an opaque key: never looked up relative to Twin's working directory.
	relative := &keyedSource{archive: "rel"}
	if local, keys := sourceJobPaths(relative, []string{"/x"}); local != nil || !slices.Equal(keys, []string{"rel/x"}) {
		t.Errorf("relative %q %q", local, keys)
	}

	resolve := func(src Source, paths ...string) []jobPath {
		local, keys := sourceJobPaths(src, paths)
		return append(resolveJobPaths(local), virtualJobPaths(keys)...)
	}
	for _, tt := range []struct {
		name string
		a, b []jobPath
		want bool
	}{
		{"same remote file", resolve(remote, "/x"), resolve(remote, "/x"), true},
		{"remote folder and its file", resolve(remote, "/d"), resolve(remote, "/d/x"), true},
		{"other remote files", resolve(remote, "/d"), resolve(remote, "/e"), false},
		{"remote and the local root", resolve(remote, "/x"), resolve(localFS{}, "/"), false},
		{"remote and a local path alike", resolve(remote, "/x"), resolve(localFS{}, "/x"), false},
		{"a member and its archive", resolve(inArchive, "/m/x"), resolve(localFS{}, archive), true},
		{"a member and the archive's folder", resolve(inArchive, "/m/x"), resolve(localFS{}, dir), true},
		{"a member and another file", resolve(inArchive, "/m/x"), resolve(localFS{}, filepath.Join(dir, "b")), false},
		{"a source without keys and a keyed one", resolve(tree, "/x"), resolve(remote, "/x"), false},
		{"two paths of a source without keys", resolve(tree, "/d"), resolve(tree, "/d/x"), true},
		{"a source without keys and local", resolve(tree, "/x"), resolve(localFS{}, "/"), false},
	} {
		if got := overlap(tt.a, tt.b); got != tt.want {
			t.Errorf("%s: overlap %v", tt.name, got)
		}
	}

	// An import job holds the destination by path, and the source by its keys.
	spec := transferJob(remote, []transferItem{cleanItem(file{Name: "x", Path: "/x"})}, localFS{}, dir, fileID{}, false, copyOptions{})
	if !slices.Equal(spec.paths, []string{filepath.Join(dir, "x")}) || !slices.Equal(spec.keys, []string{"sftp://host/x"}) || spec.kind != jobCopy {
		t.Errorf("spec %q %q %v", spec.paths, spec.keys, spec.kind)
	}
}

// Two imports into the same folder run one after the other; the queue sees their
// destination as it sees a copy's.
func TestImportJobsIntoOneFolderQueue(t *testing.T) {
	s := newTree()
	s.file("/", "a", "alpha", 0644)
	dst := t.TempDir()
	m := newTestModel(t, dst, dst)
	m.jobs.setLimit(4)
	a := m.startJob(transferJob(s, []transferItem{cleanItem(s.top(t, "a"))}, localFS{}, dst, fileID{}, false, copyOptions{}))
	b := m.startJob(transferJob(s, []transferItem{cleanItem(s.top(t, "a"))}, localFS{}, dst, fileID{}, false, copyOptions{}))
	m = drive(t, m, tea.Batch(a, b))
	in := m.jobs.list()
	if len(in) != 2 || readFile(t, filepath.Join(dst, "a")) != "alpha" {
		t.Fatalf("jobs %+v", in)
	}
	// One went first and copied; the other found the name taken (it was planned free).
	failed := 0
	for _, j := range in {
		if j.state == jobFailed {
			failed++
		}
	}
	if failed != 1 {
		t.Errorf("jobs %+v", in)
	}
}

// The whole flow through Update: F5 on an import source plans, asks about the conflict
// and runs the import as a copy job; F6 is refused.
func TestImportThroughTheKeys(t *testing.T) {
	s := newTree()
	s.file("/", "a", "new a", 0644)
	s.dir("/", "d", 0755)
	s.file("/d", "x", "x", 0644)
	dst := t.TempDir()
	writeFiles(t, dst, "old a", "a")
	m := newTestModel(t, dst, dst)
	m = send(t, m, m.leftPane.loadDirectoryCmd(s, "/", "")())
	if m.leftPane.source != Source(s) {
		t.Fatalf("pane on %T", m.leftPane.source)
	}

	m = send(t, cursorTo(t, m, "d"), press(tea.KeyF6))
	assertLog(t, m, "Move: files there can only be copied")
	assertGone(t, filepath.Join(dst, "d"))

	m = send(t, cursorTo(t, m, "d"), delKey)
	assertLog(t, m, "Delete: files there can only be viewed and copied out")
	m = send(t, cursorTo(t, m, "d"), press(tea.KeyF5))
	if readFile(t, filepath.Join(dst, "d", "x")) != "x" {
		t.Fatalf("not copied: %+v", m.errLog)
	}
	m = send(t, cursorTo(t, m, "a"), press(tea.KeyF5))
	if _, ok := top(m).(conflictModal); !ok {
		t.Fatalf("%T on top", top(m))
	}
	screen := ansi.Strip(m.render())
	if !strings.Contains(screen, "conflict 1 of 1") {
		t.Errorf("no conflict dialog:\n%s", screen)
	}
	m = send(t, m, key('o'))
	if readFile(t, filepath.Join(dst, "a")) != "new a" || top(m) != nil {
		t.Fatalf("not overwritten: %+v", m.errLog)
	}
	if len(m.undo.entries) != 0 {
		t.Errorf("an import pushed an undo entry: %+v", m.undo.entries)
	}
	assertNoTemp(t, dst)
}

// nestSource is a nested source entered from another: leaving its top goes to out at
// outDir, with the cursor on focus; with outDir "", to the local folder it came from.
type nestSource struct {
	memSource
	out          Source
	outDir, focs string
}

func (s *nestSource) Leave(dir string) (Source, string, string, bool) {
	if dir != "/" {
		return nil, "", "", false
	}
	return s.out, s.outDir, s.focs, true
}

// Parent at the top is "", as the trash's: the ".." there leaves.
func (s *nestSource) Parent(dir string) (string, bool) {
	if dir == "/" {
		return "", true
	}
	return path.Dir(dir), true
}

var _ nestedSource = (*nestSource)(nil)

// A source nested in another nested source is left one level at a time: to the outer one,
// on the entry it was entered by, then to the local folder the outer one was entered from.
func TestLeaveNestedSourcesOneLevelAtATime(t *testing.T) {
	for _, k := range []tea.KeyPressMsg{press(tea.KeyEscape), press(tea.KeyBackspace), press(tea.KeyEnter)} {
		t.Run(k.String(), func(t *testing.T) {
			local := t.TempDir()
			writeFiles(t, local, "outer archive", "outer.zip")
			outer := &nestSource{memSource: memSource{files: map[string]string{"/in/inner.zip": "", "/in/z": "", "/a": ""}}, out: localFS{}}
			inner := &nestSource{memSource: memSource{files: map[string]string{"/m": ""}}, out: outer, outDir: "/in", focs: "/in/inner.zip"}
			m := newTestModel(t, local, local)
			m = send(t, m, m.leftPane.loadDirectoryCmd(outer, "/", "")())
			m = send(t, m, m.leftPane.loadDirectoryCmd(outer, "/in", "")())
			m = send(t, m, m.leftPane.loadDirectoryCmd(inner, "/", "")())
			if m.leftPane.source != Source(inner) || m.leftPane.back != local {
				t.Fatalf("pane on %T at %s, back %q", m.leftPane.source, m.leftPane.path, m.leftPane.back)
			}
			m.leftPane.cursor = 0 // ".." for Enter
			m = send(t, m, k)
			if f, _ := m.leftPane.cursorFile(); m.leftPane.source != Source(outer) || m.leftPane.path != "/in" || f.Name != "inner.zip" {
				t.Fatalf("pane on %T at %s, cursor on %q", m.leftPane.source, m.leftPane.path, f.Name)
			}
			m = send(t, m, m.leftPane.loadDirectoryCmd(outer, "/", "")())
			m.leftPane.cursor = 0
			m = send(t, m, k)
			if !isLocal(m.leftPane.source) || m.leftPane.path != local {
				t.Fatalf("pane on %T at %s", m.leftPane.source, m.leftPane.path)
			}
		})
	}
}

// Sizes that add up past what an int64 holds never wrap the free-space check round.
func TestImportSizesNeverOverflow(t *testing.T) {
	s := newTree()
	s.add("/", file{Name: "half", Size: importMaxBytes})
	s.add("/", file{Name: "more", Size: 10})
	s.add("/", file{Name: "max", Size: math.MaxInt64})
	s.dir("/", "d", 0755)
	s.add("/d", file{Name: "inner", Size: math.MaxInt64 - 5})
	opened := 0
	s.open = func(string) (io.ReadCloser, error) { opened++; return nil, fs.ErrNotExist }
	dst := t.TempDir()
	err := importAll(t, s, dst, "half", "more", "max", "d")
	for _, line := range []string{"more is too big for one batch", "max is too big for one batch", "d is too big for one batch", "does not have room for this"} {
		if err == nil || !strings.Contains(err.Error(), line) {
			t.Errorf("%q not reported: %v", line, err)
		}
	}
	if opened != 0 || len(entries(t, dst)) != 0 {
		t.Errorf("opened %d, wrote %q", opened, entries(t, dst))
	}
}

// The paths a batch keeps in memory are bounded too; an item past the bound is refused,
// and the ones after it still go if they fit.
func TestImportBoundsThePathsKept(t *testing.T) {
	old := importMaxPathBytes
	importMaxPathBytes = 64
	t.Cleanup(func() { importMaxPathBytes = old })
	s := newTree()
	s.dir("/", "d", 0755)
	s.file("/d", strings.Repeat("n", 60), "x", 0644)
	s.file("/", "small", "s", 0644)
	dst := t.TempDir()
	if err := importAll(t, s, dst, "d", "small"); err == nil || !strings.Contains(err.Error(), "d takes the batch past its limit") {
		t.Fatalf("error %v", err)
	}
	if got := entries(t, dst); !slices.Equal(got, []string{"small -rw-r--r--"}) {
		t.Errorf("got %q", got)
	}
}

// On a case-insensitive destination "A" and "a" of one folder are one entry: the second
// never replaces what the batch put there under the first. Simulated by giving the second
// name to the first's inode (a hard link) right before the second is placed.
func TestImportNeverReplacesItsOwnEntry(t *testing.T) {
	s := newTree()
	s.dir("/", "d", 0755)
	s.file("/d", "x", "first", 0644)
	s.file("/d", "y", "second", 0644)
	dst := t.TempDir()
	mkdirs(t, dst, "d")
	s.open = func(p string) (io.ReadCloser, error) {
		if p == "/d/y" {
			if err := os.Link(filepath.Join(dst, "d", "x"), filepath.Join(dst, "d", "y")); err != nil {
				t.Fatal(err)
			}
		}
		return io.NopCloser(strings.NewReader(s.data[p])), nil
	}
	plan := planBatch(s, s.dirs["/"], dst)
	err := runImport(context.Background(), []transferItem{plan.conflicts[0].overwrite()}, s, dst, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "d/y at the destination is what this batch wrote under another name") {
		t.Fatalf("error %v", err)
	}
	if readFile(t, filepath.Join(dst, "d", "x")) != "first" {
		t.Error("the first was replaced")
	}
	assertNoTemp(t, dst)
}

// The copier keeps the same rule in a merge, for a copy and for a move.
func TestMergeNeverReplacesItsOwnEntry(t *testing.T) {
	for _, move := range []bool{false, true} {
		t.Run(transferAction(move), func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			mkdirs(t, src, "d")
			writeFiles(t, filepath.Join(src, "d"), "first", "A")
			writeFiles(t, filepath.Join(src, "d"), "second", "a")
			mkdirs(t, dst, "d")
			alias := func() {
				if err := os.Link(filepath.Join(dst, "d", "A"), filepath.Join(dst, "d", "a")); err != nil {
					t.Fatal(err)
				}
			}
			if move {
				old := moveRename
				moveRename = func(olddirfd int, oldName string, newdirfd int, newName string, replace bool) error {
					err := old(olddirfd, oldName, newdirfd, newName, replace)
					if err == nil && oldName == "A" {
						alias()
					}
					return err
				}
				t.Cleanup(func() { moveRename = old })
			} else {
				old, calls := syncFile, 0
				syncFile = func(f *os.File) error {
					if calls++; calls == 2 { // The temporary file of a: A is in place
						alias()
					}
					return old(f)
				}
				t.Cleanup(func() { syncFile = old })
			}
			plan := planBatch(localFS{}, []file{fileNamed(t, src, "d")}, dst)
			_, err := transferBatch(context.Background(), []transferItem{plan.conflicts[0].overwrite()}, dst, move, copyOptions{}, noProgress{})
			if err == nil || !strings.Contains(err.Error(), "d/a at the destination is what this batch wrote under another name") {
				t.Fatalf("error %v", err)
			}
			if readFile(t, filepath.Join(dst, "d", "A")) != "first" || readFile(t, filepath.Join(src, "d", "a")) != "second" {
				t.Error("the first was replaced, or the second's source lost")
			}
			assertNoTemp(t, dst)
		})
	}
}

// A merge by a move on one filesystem replaces a name that was a hard link of a moved
// entry at the destination before the batch, as it always did: only another case of the
// name the entry was moved to is that entry again.
func TestMergeMoveReplacesAnOlderHardLink(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "src/d", "dst/d")
	src, dst := filepath.Join(root, "src"), filepath.Join(root, "dst")
	writeFiles(t, filepath.Join(src, "d"), "moved a", "a")
	writeFiles(t, filepath.Join(src, "d"), "new b", "b")
	if err := os.Link(filepath.Join(src, "d", "a"), filepath.Join(dst, "d", "b")); err != nil {
		t.Fatal(err)
	}
	plan := planBatch(localFS{}, []file{fileNamed(t, src, "d")}, dst)
	if _, err := transferBatch(context.Background(), []transferItem{plan.conflicts[0].overwrite()}, dst, true, copyOptions{}, noProgress{}); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dst, "d", "a")) != "moved a" || readFile(t, filepath.Join(dst, "d", "b")) != "new b" {
		t.Error("not merged")
	}
	assertGone(t, filepath.Join(src, "d"))
}

// panicky panics in what is named.
type panicky struct {
	r     io.Reader
	where string
}

func (p panicky) Read(b []byte) (int, error) {
	if p.where == "read" {
		panic("bad read")
	}
	return p.r.Read(b)
}

func (p panicky) Close() error {
	if p.where == "close" {
		panic("bad close")
	}
	return nil
}

// A panic of the source's code fails the entry it was for, leaves no temporary file, and
// the batch goes on.
func TestImportSurvivesASourceThatPanics(t *testing.T) {
	s := newTree()
	s.dir("/", "listing", 0755)
	for _, n := range []string{"open", "read", "close", "ok"} {
		s.file("/", n, "data", 0644)
	}
	s.open = func(p string) (io.ReadCloser, error) {
		if p == "/open" {
			panic("bad open")
		}
		return panicky{r: strings.NewReader("data"), where: path.Base(p)}, nil
	}
	list := s.List
	src := &panicList{treeSource: s, list: list}
	dst := t.TempDir()
	var items []transferItem
	for _, n := range []string{"listing", "open", "read", "close", "ok"} {
		items = append(items, cleanItem(s.top(t, n)))
	}
	err := runImport(context.Background(), items, src, dst, copyOptions{}, noProgress{})
	for _, line := range []string{"listing: the source failed (list): bad list", "open: the source failed (open): bad open",
		"read: the source failed (read): bad read", "close: the source failed (close): bad close"} {
		if err == nil || !strings.Contains(err.Error(), line) {
			t.Errorf("%q not reported: %v", line, err)
		}
	}
	if got := entries(t, dst); !slices.Equal(got, []string{"ok -rw-r--r--"}) {
		t.Errorf("got %q", got)
	}
}

// panicList is a treeSource whose List panics for "/listing".
type panicList struct {
	*treeSource
	list func(string) ([]file, error)
}

func (p *panicList) List(dir string) ([]file, error) {
	if dir == "/listing" {
		panic("bad list")
	}
	return p.list(dir)
}

// An entry with no modification time: copied with the time of now, and never compared by
// age; overwrite if older does not even read it.
func TestImportWithoutAModificationTime(t *testing.T) {
	s := newTree()
	s.add("/", file{Name: "a", Size: 1, ModTime: time.Time{}})
	s.dirs["/"][0].ModTime = time.Time{} // add fills a zero time in
	s.data["/a"] = "a"
	s.file("/", "b", "new b", 0644)
	opened := 0
	s.open = func(p string) (io.ReadCloser, error) {
		opened++
		return io.NopCloser(strings.NewReader(s.data[p])), nil
	}
	dst := t.TempDir()
	before := time.Now().Add(-time.Minute)
	if err := importAll(t, s, dst, "a"); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(dst, "a")); err != nil || info.ModTime().Before(before) {
		t.Errorf("time %v %v", info.ModTime(), err)
	}

	writeFiles(t, dst, "old a", "a")
	writeFiles(t, dst, "newer b", "b")
	setTime(t, filepath.Join(dst, "b"), treeTime.Add(time.Hour))
	plan := planBatch(s, s.dirs["/"], dst)
	opened = 0
	var items []transferItem
	for _, c := range plan.conflicts {
		it := c.overwrite()
		it.ifOlder = true
		items = append(items, it)
	}
	err := runImport(context.Background(), items, s, dst, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "a has no modification time to compare; not copied") ||
		!strings.Contains(err.Error(), "b at the destination is no longer older") {
		t.Fatalf("error %v", err)
	}
	if opened != 0 || readFile(t, filepath.Join(dst, "a")) != "old a" || readFile(t, filepath.Join(dst, "b")) != "newer b" {
		t.Errorf("opened %d", opened)
	}
}

// A listing that stands with a note, even empty, is an empty folder and a notice, not a
// failure.
func TestImportListingWithANote(t *testing.T) {
	s := newTree()
	s.dir("/", "empty", 0755)
	s.listErr["/empty"] = listNote{errors.New("nothing here to show")}
	s.dir("/", "some", 0755)
	s.file("/some", "x", "x", 0644)
	s.listErr["/some"] = listNote{errors.New("some left out")}
	dst := t.TempDir()
	var items []transferItem
	for _, n := range []string{"empty", "some"} {
		items = append(items, cleanItem(s.top(t, n)))
	}
	res, err := importBatch(context.Background(), items, s, dst, fileID{}, copyOptions{}, noProgress{})
	if err != nil {
		t.Fatal(err)
	}
	if res.notice != "empty: nothing here to show; some: some left out" {
		t.Errorf("notice %q", res.notice)
	}
	if got := entries(t, dst); !slices.Equal(got, []string{"empty drwxr-xr-x", "some drwxr-xr-x", "some/x -rw-r--r--"}) {
		t.Errorf("got %q", got)
	}
}

// A batch goes only into the folder the destination pane listed: one put at its path since
// (a drive unmounted from under it, a folder replaced) is refused, at plan time and when
// the job runs, for a copy, a move and an import.
func TestTransferRefusesAReplacedDestination(t *testing.T) {
	replace := func(t *testing.T, dir string) {
		t.Helper()
		if err := os.Rename(dir, dir+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	for _, k := range []tea.KeyPressMsg{press(tea.KeyF5), press(tea.KeyF6)} {
		t.Run(k.String(), func(t *testing.T) {
			root := t.TempDir()
			src, dst := filepath.Join(root, "src"), filepath.Join(root, "dst")
			mkdirs(t, root, "src", "dst")
			writeFiles(t, src, "new", "a")
			writeFiles(t, dst, "old", "a")
			m := cursorTo(t, newTestModel(t, src, dst), "a")
			m = send(t, m, k)
			if _, ok := top(m).(conflictModal); !ok {
				t.Fatalf("%T on top", top(m))
			}
			replace(t, dst)
			m = send(t, m, key('o'))
			assertLog(t, m, "is not the folder it was any more")
			if readFile(t, filepath.Join(src, "a")) != "new" || readFile(t, filepath.Join(dst+".old", "a")) != "old" || len(entries(t, dst)) != 0 {
				t.Errorf("written: %q", entries(t, root))
			}
		})
	}
	t.Run("plan", func(t *testing.T) {
		src, dst := t.TempDir(), filepath.Join(t.TempDir(), "dst")
		writeFiles(t, src, "new", "a")
		if err := os.Mkdir(dst, 0755); err != nil {
			t.Fatal(err)
		}
		id := localID(dst, true)
		replace(t, dst)
		msg := planTransferCmd(localFS{}, []file{fileNamed(t, src, "a")}, localFS{}, dst, id, false)().(transferPlannedMsg)
		if len(msg.plan.rejected) != 1 || !strings.Contains(msg.plan.rejected[0], "is not the folder it was any more") || len(msg.plan.clean) != 0 {
			t.Errorf("plan %+v", msg.plan)
		}
	})
	t.Run("import", func(t *testing.T) {
		s := newTree()
		s.file("/", "a", "new", 0644)
		dst := filepath.Join(t.TempDir(), "dst")
		if err := os.Mkdir(dst, 0755); err != nil {
			t.Fatal(err)
		}
		id := localID(dst, true)
		replace(t, dst)
		spec := transferJob(s, []transferItem{cleanItem(s.top(t, "a"))}, localFS{}, dst, id, false, copyOptions{})
		if _, err := spec.work(context.Background(), noProgress{}); err == nil || !strings.Contains(err.Error(), "is not the folder it was any more") {
			t.Fatalf("error %v", err)
		}
		if len(entries(t, dst)) != 0 {
			t.Error("written")
		}
	})
}

// badCount returns more bytes than it was given room for.
type badCount struct{ n int }

func (b badCount) Read(p []byte) (int, error) { return len(p) + b.n, nil }

// A reader that returns a count outside its buffer fails its file, which leaves nothing.
func TestImportReaderWithABadCount(t *testing.T) {
	for _, extra := range []int{5, -len("data") - 3} {
		s := newTree()
		s.file("/", "bad", "data", 0644)
		s.file("/", "ok", "fine", 0644)
		s.open = func(p string) (io.ReadCloser, error) {
			if p == "/bad" {
				return io.NopCloser(badCount{extra}), nil
			}
			return io.NopCloser(strings.NewReader(s.data[p])), nil
		}
		dst := t.TempDir()
		err := importAll(t, s, dst, "bad", "ok")
		if err == nil || !strings.Contains(err.Error(), "bad: the source failed (read): it returned") {
			t.Errorf("error %v", err)
		}
		if got := entries(t, dst); !slices.Equal(got, []string{"ok -rw-r--r--"}) {
			t.Errorf("got %q", got)
		}
	}
}

// Entries a listing has that are refused count towards the batch's bound like any, and
// their error lines stop at importMaxErrLines.
func TestImportBoundsRefusedEntries(t *testing.T) {
	s := newTree()
	s.dir("/", "d", 0755)
	for range importMaxErrLines + 50 {
		s.file("/d", "a/b", "x", 0644) // Refused, and a duplicate too
	}
	s.file("/d", "ok", "fine", 0644)
	dst := t.TempDir()
	err := importAll(t, s, dst, "d")
	if err == nil {
		t.Fatal("no error")
	}
	lines := strings.Split(err.Error(), "\n")
	if len(lines) != importMaxErrLines+1 || lines[len(lines)-1] != "… and 50 more entries not copied" {
		t.Errorf("%d lines, last %q", len(lines), lines[len(lines)-1])
	}
	if got := entries(t, dst); !slices.Equal(got, []string{"d drwxr-xr-x", "d/ok -rw-r--r--"}) {
		t.Errorf("got %q", got)
	}

	old := importMaxEntries
	importMaxEntries = 100
	t.Cleanup(func() { importMaxEntries = old })
	dst = t.TempDir()
	if err := importAll(t, s, dst, "d"); err == nil || !strings.Contains(err.Error(), "d takes the batch past its limit of entries") {
		t.Fatalf("error %v", err)
	}
	if len(entries(t, dst)) != 0 {
		t.Error("written")
	}
}
