package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"golang.org/x/sys/unix"
)

// homeTrash points XDG_DATA_HOME into a new temporary directory and returns the home trash
// it implies. Tests that use it must not run in parallel.
func homeTrash(t *testing.T) string {
	t.Helper()
	data := realDir(t, t.TempDir())
	t.Setenv("XDG_DATA_HOME", data)
	return filepath.Join(data, "Trash")
}

// realDir is dir with its symlinks resolved, as trash paths are recorded.
func realDir(t *testing.T, dir string) string {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return real
}

// trashInfoOf returns the .trashinfo of it, failing if it is missing.
func trashInfoOf(t *testing.T, it trashedItem) string {
	t.Helper()
	return readFile(t, it.infoPath())
}

// assertInfos fails unless the info/ of trash holds exactly the names given.
func assertInfos(t *testing.T, trash string, want ...string) {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(trash, "info"))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		got = append(got, e.Name())
	}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("info/ holds %q, want %q", got, want)
	}
}

// fakeTop makes top (and everything under it) look like the top of another filesystem
// than the rest, by device numbers. It swaps deviceOf, so the test must not run in parallel.
func fakeTop(t *testing.T, top string) {
	t.Helper()
	old := deviceOf
	deviceOf = func(path string, follow bool) (uint64, error) {
		if _, err := statx(path, follow); err != nil {
			return 0, err
		}
		if path == top || strings.HasPrefix(path, top+"/") {
			return 2, nil
		}
		return 1, nil
	}
	t.Cleanup(func() { deviceOf = old })
}

func TestTrashHomeRecordsThePathEncoded(t *testing.T) {
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	name := "a b é%#?.txt"
	writeFiles(t, dir, "data", name)
	before := time.Now().Truncate(time.Second)

	it, err := trashFile(context.Background(), fileNamed(t, dir, name))
	if err != nil {
		t.Fatal(err)
	}
	assertGone(t, filepath.Join(dir, name))
	if it.trashDir != trash || it.name != name || it.originalPath != filepath.Join(dir, name) {
		t.Errorf("item %+v", it)
	}
	if got := readFile(t, filepath.Join(trash, "files", name)); got != "data" {
		t.Errorf("trashed content %q", got)
	}
	if it.infoPath() != filepath.Join(trash, "info", name+".trashinfo") {
		t.Errorf("info at %s", it.infoPath())
	}
	encoded := encodeTrashPath(dir) + "/a%20b%20%C3%A9%25%23%3F.txt"
	re := regexp.MustCompile(`^\[Trash Info\]\nPath=` + regexp.QuoteMeta(encoded) +
		`\nDeletionDate=(\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d)\n$`)
	info := trashInfoOf(t, it)
	m := re.FindStringSubmatch(info)
	if m == nil {
		t.Fatalf("trashinfo:\n%s\nwant Path=%s", info, encoded)
	}
	when, err := time.ParseInLocation(trashDateLayout, m[1], time.Local)
	if err != nil || when.Before(before) || when.After(time.Now()) {
		t.Errorf("DeletionDate %s (%v), want local time now", m[1], err)
	}
	for _, sub := range []string{trash, filepath.Join(trash, "files"), filepath.Join(trash, "info")} {
		if info, err := os.Stat(sub); err != nil || info.Mode().Perm() != 0700 {
			t.Errorf("%s: %v %v, want a directory 0700", sub, info.Mode(), err)
		}
	}

	entries, err := listTrash(trash)
	if err != nil || len(entries) != 1 {
		t.Fatalf("listTrash: %+v %v", entries, err)
	}
	e := entries[0]
	if e.err != nil || e.originalPath != it.originalPath || !e.deleted.Equal(when) || e.trashedItem != it {
		t.Errorf("entry %+v, want %+v deleted %v", e, it, when)
	}
}

func TestTrashPathEncodingRoundTrips(t *testing.T) {
	var all []byte
	for c := 1; c < 256; c++ {
		all = append(all, byte(c))
	}
	for _, p := range []string{"/plain/path-1_2.~x", "/a b/é/100%", "rel/x y", "/" + string(all)} {
		enc := encodeTrashPath(p)
		if !regexp.MustCompile(`^[A-Za-z0-9\-._~/%]*$`).MatchString(enc) {
			t.Errorf("%q encoded as %q", p, enc)
		}
		if dec, _, err := parseTrashInfo("[Trash Info]\nPath=" + enc + "\n"); err != nil && p != "/"+string(all) || err == nil && dec != p {
			t.Errorf("%q -> %q -> %q, %v", p, enc, dec, err)
		}
	}
	if got := encodeTrashPath("/a b/é%"); got != "/a%20b/%C3%A9%25" {
		t.Errorf("encoded %q", got)
	}
	for _, bad := range []string{"a%", "a%2", "a%zz", "%+1"} {
		if _, _, err := parseTrashInfo("[Trash Info]\nPath=" + bad + "\n"); err == nil {
			t.Errorf("%q decoded", bad)
		}
	}
	if got, _, err := parseTrashInfo("[Trash Info]\nPath=a+b%2Bc\n"); err != nil || got != "a+b+c" {
		t.Errorf("plus decoded as %q, %v", got, err)
	}
}

func TestTrashNameCollisions(t *testing.T) {
	trash := homeTrash(t)
	ctx := context.Background()
	one, two, three := realDir(t, t.TempDir()), realDir(t, t.TempDir()), realDir(t, t.TempDir())
	for _, dir := range []string{one, two, three} {
		writeFiles(t, dir, dir, "a")
	}
	writeFiles(t, two, "b", "b")

	first, err := trashFile(ctx, fileNamed(t, one, "a"))
	if err != nil {
		t.Fatal(err)
	}
	// Another program is trashing an "a" right now: it holds a.2.trashinfo, not yet its file.
	writeFiles(t, filepath.Join(trash, "info"), "theirs", "a.2.trashinfo")
	// And a file left in the trash without its record: its name is not used either.
	writeFiles(t, filepath.Join(trash, "files"), "orphan", "a.3", "b")

	second, err := trashFile(ctx, fileNamed(t, two, "a"))
	if err != nil {
		t.Fatal(err)
	}
	third, err := trashFile(ctx, fileNamed(t, three, "a"))
	if err != nil {
		t.Fatal(err)
	}
	b, err := trashFile(ctx, fileNamed(t, two, "b"))
	if err != nil {
		t.Fatal(err)
	}
	if first.name != "a" || second.name != "a.4" || third.name != "a.5" || b.name != "b.2" {
		t.Errorf("names %q %q %q %q", first.name, second.name, third.name, b.name)
	}
	for _, it := range []trashedItem{first, second, third} {
		if got := readFile(t, it.filesPath()); got != filepath.Dir(it.originalPath) {
			t.Errorf("%s holds %q", it.name, got)
		}
	}
	if readFile(t, filepath.Join(trash, "info", "a.2.trashinfo")) != "theirs" ||
		readFile(t, filepath.Join(trash, "files", "a.3")) != "orphan" ||
		readFile(t, filepath.Join(trash, "files", "b")) != "orphan" {
		t.Error("another program's trash entries were touched")
	}
	assertInfos(t, trash, "a.2.trashinfo", "a.4.trashinfo", "a.5.trashinfo", "a.trashinfo", "b.2.trashinfo")
}

func TestTrashNameFitsADirectoryEntry(t *testing.T) {
	long := strings.Repeat("é", 150) // 300 bytes
	for _, n := range []int{1, 2, 1000} {
		name := trashName(long, n)
		if len(name+".trashinfo") > 255 || !utf8.ValidString(name) {
			t.Errorf("name %d: %d bytes, valid %v", n, len(name), utf8.ValidString(name))
		}
		if n > 1 && !strings.HasSuffix(name, "."+strconv.Itoa(n)) {
			t.Errorf("name %d is %q", n, name)
		}
	}
	if trashName("a", 1) != "a" || trashName("a", 3) != "a.3" {
		t.Error("short names are changed")
	}

	homeTrash(t)
	dir := t.TempDir()
	base := strings.Repeat("x", 250)
	writeFiles(t, dir, "data", base)
	it, err := trashFile(context.Background(), fileNamed(t, dir, base))
	if err != nil {
		t.Fatal(err)
	}
	if readFile(t, it.filesPath()) != "data" || !strings.HasSuffix(trashInfoOf(t, it), "\n") {
		t.Error("long name not trashed")
	}
	entries, err := listTrash(it.trashDir)
	if err != nil || len(entries) != 1 || entries[0].originalPath != filepath.Join(realDir(t, dir), base) {
		t.Errorf("entries %+v %v", entries, err)
	}
}

func TestTrashSymlinksAndDirectories(t *testing.T) {
	trash := homeTrash(t)
	dir := t.TempDir()
	mkdirs(t, dir, "target/sub", "tree/inner")
	writeFiles(t, filepath.Join(dir, "target"), "kept", "f")
	writeFiles(t, filepath.Join(dir, "tree", "inner"), "deep", "g")
	if err := os.Symlink("target", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(dir, "broken")); err != nil {
		t.Fatal(err)
	}
	res := trashFiles(context.Background(), localFS{}, []file{fileNamed(t, dir, "link"), fileNamed(t, dir, "broken"), fileNamed(t, dir, "tree")}, noProgress{})
	if res.err != nil || len(res.trashed) != 3 {
		t.Fatal(res)
	}
	items := res.trashed
	if got, err := os.Readlink(items[0].filesPath()); err != nil || got != "target" {
		t.Errorf("link in the trash points to %q (%v)", got, err)
	}
	if got, err := os.Readlink(items[1].filesPath()); err != nil || got != "nowhere" {
		t.Errorf("broken link in the trash points to %q (%v)", got, err)
	}
	if readFile(t, filepath.Join(dir, "target", "f")) != "kept" {
		t.Error("the link's target was touched")
	}
	if readFile(t, filepath.Join(items[2].filesPath(), "inner", "g")) != "deep" {
		t.Error("directory not trashed whole")
	}
	assertGone(t, filepath.Join(dir, "link"))
	assertGone(t, filepath.Join(dir, "tree"))
	assertInfos(t, trash, "broken.trashinfo", "link.trashinfo", "tree.trashinfo")
}

func TestTrashRefusals(t *testing.T) {
	trash := homeTrash(t)
	ctx := context.Background()
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "seen")

	if _, err := trashFile(ctx, file{Name: "..", Path: filepath.Dir(dir), IsParent: true, IsDir: true}); err == nil {
		t.Error("the parent entry was trashed")
	}

	// Replaced by another program after it was listed.
	seen := fileNamed(t, dir, "seen")
	if err := os.Remove(seen.Path); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "other", "seen")
	if _, err := trashFile(ctx, seen); err == nil || !strings.Contains(err.Error(), "changed since it was listed") {
		t.Errorf("replaced file: %v", err)
	}
	if readFile(t, seen.Path) != "other" {
		t.Error("the newcomer was touched")
	}
	assertInfos(t, trash) // Its .trashinfo was taken back

	// The trash itself, what holds it, and what is in it.
	writeFiles(t, dir, "data", "x")
	if _, err := trashFile(ctx, fileNamed(t, dir, "x")); err != nil {
		t.Fatal(err)
	}
	data := filepath.Dir(trash)
	for _, f := range []file{
		fileNamed(t, data, "Trash"),
		fileNamed(t, filepath.Dir(data), filepath.Base(data)),
		fileNamed(t, filepath.Join(trash, "files"), "x"),
		fileNamed(t, filepath.Join(trash, "info"), "x.trashinfo"),
	} {
		if _, err := trashFile(ctx, f); err == nil {
			t.Errorf("%s was trashed", f.Path)
		} else if errors.Is(err, errNoTrashHere) {
			t.Errorf("%s: %v must not offer to delete for good", f.Path, err)
		}
	}
	assertInfos(t, trash, "x.trashinfo")

	// A mount point.
	mkdirs(t, dir, "mnt")
	mnt := filepath.Join(dir, "mnt")
	fakeTop(t, mnt)
	if _, err := trashFile(ctx, fileNamed(t, dir, "mnt")); err == nil || !strings.Contains(err.Error(), "mount point") {
		t.Errorf("mount point: %v", err)
	}
}

func TestTrashCrossDeviceRenameIsRefused(t *testing.T) {
	trash := homeTrash(t)
	dir := t.TempDir()
	writeFiles(t, dir, "data", "f")
	stubRename(t, func(int, string, int, string, uint) error { return syscall.EXDEV })

	_, err := trashFile(context.Background(), fileNamed(t, dir, "f"))
	if !errors.Is(err, errNoTrashHere) || !strings.HasPrefix(err.Error(), "trash f: ") {
		t.Fatalf("error %v, want errNoTrashHere", err)
	}
	if readFile(t, filepath.Join(dir, "f")) != "data" {
		t.Error("the file was touched")
	}
	assertInfos(t, trash)
}

// stubRename swaps renameAt2 for f, which may call the real one it gets back.
func stubRename(t *testing.T, f func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error) func(int, string, int, string, uint) error {
	t.Helper()
	old := renameAt2
	renameAt2 = f
	t.Cleanup(func() { renameAt2 = old })
	return old
}

func TestTrashWithoutNoReplaceReserves(t *testing.T) {
	trash := homeTrash(t)
	dir := t.TempDir()
	mkdirs(t, dir, "d")
	writeFiles(t, dir, "data", "f")
	var real func(int, string, int, string, uint) error
	real = stubRename(t, func(oldfd int, oldpath string, newfd int, newpath string, flags uint) error {
		if flags&unix.RENAME_NOREPLACE != 0 {
			return syscall.EINVAL
		}
		return real(oldfd, oldpath, newfd, newpath, flags)
	})
	mkdirs(t, trash, "files")
	writeFiles(t, filepath.Join(trash, "files"), "theirs", "x")
	for _, name := range []string{"f", "d"} {
		it, err := trashFile(context.Background(), fileNamed(t, dir, name))
		if err != nil || it.name != name {
			t.Fatalf("%s: %+v %v", name, it, err)
		}
		assertGone(t, filepath.Join(dir, name))
	}
	if err := renameNoReplaceAt(unix.AT_FDCWD, filepath.Join(trash, "files", "f"), unix.AT_FDCWD, filepath.Join(trash, "files", "x")); !errors.Is(err, errAppeared) {
		t.Errorf("onto an existing file: %v", err)
	}
	if readFile(t, filepath.Join(trash, "files", "x")) != "theirs" || readFile(t, filepath.Join(trash, "files", "f")) != "data" {
		t.Error("the reservation replaced a file")
	}
}

// A trash that is there but cannot be written into is a plain error, not errNoTrashHere:
// the trash is the right place, and deleting for good is no answer.
func TestTrashIntoUnwritableTrashIsAPlainError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	trash := homeTrash(t)
	dir := t.TempDir()
	writeFiles(t, dir, "data", "f")
	mkdirs(t, trash, "files", "info")
	if err := os.Chmod(filepath.Join(trash, "info"), 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(trash, "info"), 0700) })

	if _, err := trashFile(context.Background(), fileNamed(t, dir, "f")); errors.Is(err, errNoTrashHere) || !errors.Is(err, fs.ErrPermission) {
		t.Errorf("error %v, want a plain permission error", err)
	}
	if readFile(t, filepath.Join(dir, "f")) != "data" {
		t.Error("the file was touched")
	}
}

func TestTrashFilesRefusesOtherSources(t *testing.T) {
	res := trashFiles(context.Background(), &memSource{}, []file{{Name: "a", Path: "/a"}}, noProgress{})
	if res.err == nil || len(res.trashed) != 0 {
		t.Errorf("result %+v", res)
	}
}

func TestTrashBatchGoesOnAfterAFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	trash := homeTrash(t)
	dir := t.TempDir()
	mkdirs(t, dir, "locked")
	writeFiles(t, dir, "data", "a", "c")
	writeFiles(t, filepath.Join(dir, "locked"), "data", "b")
	parent := file{Name: "..", Path: filepath.Dir(dir), IsDir: true, IsParent: true}
	files := []file{parent, fileNamed(t, dir, "a"), fileNamed(t, filepath.Join(dir, "locked"), "b"), fileNamed(t, dir, "c")}
	if err := os.Chmod(filepath.Join(dir, "locked"), 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "locked"), 0700) })

	prog := &progressCounter{}
	res := trashFiles(context.Background(), localFS{}, files, prog)
	if len(res.trashed) != 2 || res.trashed[0].name != "a" || res.trashed[1].name != "c" || prog.files.Load() != 2 {
		t.Errorf("trashed %+v, counted %d", res.trashed, prog.files.Load())
	}
	if lines := errorLines(res.err); len(lines) != 1 || !strings.HasPrefix(lines[0], "trash b: ") ||
		!errors.Is(res.err, fs.ErrPermission) || errors.Is(res.err, errNoTrashHere) || res.noTrash != nil {
		t.Errorf("errors %q, noTrash %v", lines, res.noTrash)
	}
	if readFile(t, filepath.Join(dir, "locked", "b")) != "data" {
		t.Error("b was touched")
	}
	assertInfos(t, trash, "a.trashinfo", "c.trashinfo")
}

func TestTrashBatchSetsAsideWhatHasNoTrash(t *testing.T) {
	homeTrash(t)
	dir := t.TempDir()
	writeFiles(t, dir, "data", "a", "b")
	stubRename(t, func(int, string, int, string, uint) error { return syscall.EXDEV })
	files := []file{fileNamed(t, dir, "a"), fileNamed(t, dir, "b")}
	res := trashFiles(context.Background(), localFS{}, files, noProgress{})
	if res.err != nil || len(res.trashed) != 0 || len(res.noTrash) != 2 || len(errorLines(res.noTrashErr)) != 2 ||
		!errors.Is(res.noTrashErr, errNoTrashHere) {
		t.Errorf("result %+v", res)
	}
}

// cancelOnWait is a progress that cancels its batch at the n-th wait.
type cancelOnWait struct {
	noProgress
	n      int
	cancel context.CancelFunc
}

func (c *cancelOnWait) wait(ctx context.Context) error {
	if c.n--; c.n == 0 {
		c.cancel()
	}
	return ctx.Err()
}

func TestTrashCancel(t *testing.T) {
	for _, during := range []bool{false, true} {
		t.Run(map[bool]string{false: "between files", true: "during a file"}[during], func(t *testing.T) {
			trash := homeTrash(t)
			one, two := realDir(t, t.TempDir()), realDir(t, t.TempDir())
			writeFiles(t, one, "data", "a")
			writeFiles(t, two, "data", "b", "c")
			files := []file{fileNamed(t, one, "a"), fileNamed(t, two, "b"), fileNamed(t, two, "c")}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var prog progress = &cancelOnWait{n: 2, cancel: cancel}
			if during {
				// Cancelled while b is on its way: after its trash was chosen, before its
				// .trashinfo is written and its rename.
				prog = noProgress{}
				old := deviceOf
				deviceOf = func(path string, follow bool) (uint64, error) {
					if path == two && trashStarted(trash, "a") {
						cancel()
					}
					return old(path, follow)
				}
				t.Cleanup(func() { deviceOf = old })
			}

			res := trashFiles(ctx, localFS{}, files, prog)
			if len(res.trashed) != 1 || res.trashed[0].name != "a" {
				t.Errorf("trashed %+v", res.trashed)
			}
			if lines := errorLines(res.err); len(lines) != 1 || lines[0] != "trash cancelled: 2 of 3 items not trashed" {
				t.Errorf("errors %q", lines)
			}
			if readFile(t, filepath.Join(two, "b")) != "data" || readFile(t, filepath.Join(two, "c")) != "data" {
				t.Error("files after the cancel were touched")
			}
			assertInfos(t, trash, "a.trashinfo")
		})
	}
}

// trashStarted reports whether name is in the files/ of trash yet.
func trashStarted(trash, name string) bool {
	_, err := os.Lstat(filepath.Join(trash, "files", name))
	return err == nil
}

// asAdmin makes the tests' own user the one a shared .Trash must belong to, standing in for
// root.
func asAdmin(t *testing.T) {
	t.Helper()
	old := trashAdminUID
	trashAdminUID = os.Getuid()
	t.Cleanup(func() { trashAdminUID = old })
}

func TestMountTrashSelection(t *testing.T) {
	uid := os.Getuid()
	own := ".Trash-" + strconv.Itoa(uid)
	shared := filepath.Join(".Trash", strconv.Itoa(uid))
	private := func(t *testing.T, top, dir string) {
		mkdirs(t, top, dir)
		if err := os.Chmod(filepath.Join(top, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	tests := []struct {
		name    string
		admin   bool // The shared .Trash is owned by the admin
		setup   func(t *testing.T, top string)
		want    string // Relative to the top; empty for a refusal
		created bool   // want was made, 0700
	}{
		{"nothing there", false, func(*testing.T, string) {}, own, true},
		{"sticky .Trash", true, func(t *testing.T, top string) { sharedTrash(t, top, 01777) }, shared, true},
		{"sticky .Trash with ours", true, func(t *testing.T, top string) {
			sharedTrash(t, top, 01777)
			private(t, top, shared)
		}, shared, false},
		{"sticky .Trash with ours open to others", true, func(t *testing.T, top string) {
			sharedTrash(t, top, 01777)
			mkdirs(t, top, shared) // 0755
		}, own, true},
		{"sticky .Trash not owned by root", false, func(t *testing.T, top string) { sharedTrash(t, top, 01777) }, own, true},
		{".Trash without the sticky bit", true, func(t *testing.T, top string) { sharedTrash(t, top, 0777) }, own, true},
		{".Trash a symlink to a sticky directory", true, func(t *testing.T, top string) {
			sharedTrash(t, top, 01777)
			if err := os.Rename(filepath.Join(top, ".Trash"), filepath.Join(top, "real")); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("real", filepath.Join(top, ".Trash")); err != nil {
				t.Fatal(err)
			}
		}, own, true},
		{".Trash a file", true, func(t *testing.T, top string) { writeFiles(t, top, "", ".Trash") }, own, true},
		{"sticky .Trash whose $uid is a symlink", true, func(t *testing.T, top string) {
			sharedTrash(t, top, 01777)
			private(t, top, "elsewhere")
			if err := os.Symlink("../elsewhere", filepath.Join(top, shared)); err != nil {
				t.Fatal(err)
			}
		}, own, true},
		{"existing .Trash-$uid", false, func(t *testing.T, top string) { private(t, top, own) }, own, false},
		{".Trash-$uid open to others", false, func(t *testing.T, top string) { mkdirs(t, top, own) }, "", false},
		{".Trash-$uid a symlink", false, func(t *testing.T, top string) {
			private(t, top, "elsewhere")
			if err := os.Symlink("elsewhere", filepath.Join(top, own)); err != nil {
				t.Fatal(err)
			}
		}, "", false},
		{".Trash-$uid a file", false, func(t *testing.T, top string) { writeFiles(t, top, "", own) }, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if tt.admin {
				asAdmin(t)
			}
			top := t.TempDir()
			tt.setup(t, top)
			d, got, err := mountTrash(top, uid, true)
			if tt.want == "" {
				if !errors.Is(err, errNoTrashHere) {
					t.Errorf("got %s, %v; want errNoTrashHere", got, err)
				}
				if entries, _ := os.ReadDir(filepath.Join(top, "elsewhere")); len(entries) != 0 {
					t.Error("wrote through the symlink")
				}
				return
			}
			if err != nil || got != filepath.Join(top, tt.want) {
				t.Fatalf("got %s, %v; want %s", got, err, tt.want)
			}
			defer d.Close()
			if info, err := os.Lstat(got); err != nil || !info.IsDir() || tt.created && info.Mode().Perm() != 0700 {
				t.Errorf("%s: %v %v", got, info.Mode(), err)
			}
			if entries, _ := os.ReadDir(filepath.Join(top, "real")); len(entries) != 0 {
				t.Error("used the .Trash behind a symlink")
			}
			if dirs := mountTrashDirs(top, uid); len(dirs) == 0 || dirs[len(dirs)-1] != got && dirs[0] != got {
				t.Errorf("mountTrashDirs %q, want %s among them", dirs, got)
			}
		})
	}

	t.Run("not ours", func(t *testing.T) {
		asAdmin(t)
		top := t.TempDir()
		sharedTrash(t, top, 01777)
		other := uid + 1
		mkdirs(t, top, ".Trash-"+strconv.Itoa(other)) // Ours, not other's
		if _, got, err := mountTrash(top, other, true); !errors.Is(err, errNoTrashHere) || !strings.Contains(err.Error(), "not owned") {
			t.Errorf("got %s, %v", got, err)
		}
	})
	t.Run("read-only top", func(t *testing.T) {
		if os.Geteuid() == 0 {
			t.Skip("root writes anywhere")
		}
		top := t.TempDir()
		if err := os.Chmod(top, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(top, 0700) })
		if _, got, err := mountTrash(top, uid, true); !errors.Is(err, errNoTrashHere) {
			t.Errorf("got %s, %v", got, err)
		}
	})
	t.Run("both listed, nothing made", func(t *testing.T) {
		asAdmin(t)
		top := t.TempDir()
		if dirs := mountTrashDirs(top, uid); len(dirs) != 0 {
			t.Errorf("dirs %q", dirs)
		}
		sharedTrash(t, top, 01777)
		assertGone(t, filepath.Join(top, shared))
		private(t, top, shared)
		private(t, top, own)
		if dirs := mountTrashDirs(top, uid); strings.Join(dirs, ",") != filepath.Join(top, shared)+","+filepath.Join(top, own) {
			t.Errorf("dirs %q", dirs)
		}
	})
}

func TestTrashDirsListsTheDrives(t *testing.T) {
	trash := homeTrash(t)
	drive := realDir(t, t.TempDir())
	fakeMounts(t, drive)
	old := driveRoots
	driveRoots = []string{filepath.Dir(drive)}
	t.Cleanup(func() { driveRoots = old })
	if dirs, _ := trashDirs(); strings.Join(dirs, ",") != trash {
		t.Errorf("dirs %q", dirs)
	}
	own := filepath.Join(drive, ".Trash-"+strconv.Itoa(os.Getuid()))
	if err := os.Mkdir(own, 0700); err != nil {
		t.Fatal(err)
	}
	if dirs, _ := trashDirs(); strings.Join(dirs, ",") != trash+","+own {
		t.Errorf("dirs %q", dirs)
	}
}

// trashStarted reports whether name is in the files/ of trash yet.
// sharedTrash makes the administrator's $top/.Trash with mode.
func sharedTrash(t *testing.T, top string, mode uint32) {
	t.Helper()
	mkdirs(t, top, ".Trash")
	if err := unix.Chmod(filepath.Join(top, ".Trash"), mode); err != nil {
		t.Fatal(err)
	}
}

func TestTrashOnAnotherFilesystemUsesItsTop(t *testing.T) {
	homeTrash(t)
	top := realDir(t, t.TempDir())
	fakeTop(t, top)
	mkdirs(t, top, "sub dir")
	writeFiles(t, filepath.Join(top, "sub dir"), "data", "f")

	it, err := trashFile(context.Background(), fileNamed(t, filepath.Join(top, "sub dir"), "f"))
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(top, ".Trash-"+strconv.Itoa(os.Getuid()))
	if it.trashDir != want || readFile(t, it.filesPath()) != "data" {
		t.Errorf("trashed to %+v, want %s", it, want)
	}
	if info := trashInfoOf(t, it); !strings.Contains(info, "\nPath=sub%20dir/f\n") {
		t.Errorf("trashinfo:\n%s", info)
	}
	entries, err := listTrash(it.trashDir)
	if err != nil || len(entries) != 1 || entries[0].originalPath != filepath.Join(top, "sub dir", "f") || entries[0].err != nil {
		t.Errorf("entries %+v %v", entries, err)
	}
	if err := untrash(entries[0].trashedItem); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(top, "sub dir", "f")) != "data" {
		t.Error("not restored")
	}

	// A top whose trash cannot be made: deleting for good is the only way.
	if os.Geteuid() != 0 {
		other := realDir(t, t.TempDir())
		fakeTop(t, other)
		writeFiles(t, other, "data", "g")
		if err := os.Chmod(other, 0500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(other, 0700) })
		if _, err := trashFile(context.Background(), fileNamed(t, other, "g")); !errors.Is(err, errNoTrashHere) {
			t.Errorf("error %v, want errNoTrashHere", err)
		}
	}
}

// TestTrashAcrossRealDevices trashes a file on $TWIN_XDEV_DIR's filesystem, which is not the
// home trash's: it goes to that filesystem's own .Trash-$uid at its top.
func TestTrashAcrossRealDevices(t *testing.T) {
	homeTrash(t)
	dir := realDir(t, xdevDir(t))
	dev, err := deviceOf(dir, true)
	if err != nil {
		t.Fatal(err)
	}
	top := mountTop(dir, dev)
	own := filepath.Join(top, ".Trash-"+strconv.Itoa(os.Getuid()))
	if _, err := os.Lstat(filepath.Join(top, ".Trash")); err == nil {
		t.Skip("the administrator's .Trash at " + top + " would be used; not touching it")
	}
	if _, err := os.Lstat(own); errors.Is(err, fs.ErrNotExist) {
		t.Cleanup(func() { _ = os.RemoveAll(own) }) // Made by this test
	}
	writeFiles(t, dir, "data", "f")

	it, err := trashFile(context.Background(), fileNamed(t, dir, "f"))
	if errors.Is(err, errNoTrashHere) {
		t.Skipf("%s has no usable trash: %v", top, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(it.filesPath()); _ = os.Remove(it.infoPath()) })
	if it.trashDir != own || readFile(t, it.filesPath()) != "data" {
		t.Errorf("trashed to %+v, want %s", it, own)
	}
	rel, _ := filepath.Rel(top, filepath.Join(dir, "f"))
	if info := trashInfoOf(t, it); !strings.Contains(info, "\nPath="+encodeTrashPath(rel)+"\n") {
		t.Errorf("trashinfo:\n%s\nwant Path=%s", info, rel)
	}
	if err := untrash(it); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dir, "f")) != "data" {
		t.Error("not restored")
	}
	assertGone(t, it.infoPath())
}

func TestUntrash(t *testing.T) {
	trash := homeTrash(t)
	dir := t.TempDir()
	writeFiles(t, dir, "data", "f", "g", "h")
	ctx := context.Background()
	trash3 := func() []trashedItem {
		res := trashFiles(ctx, localFS{}, []file{fileNamed(t, dir, "f"), fileNamed(t, dir, "g"), fileNamed(t, dir, "h")}, noProgress{})
		if res.err != nil || len(res.trashed) != 3 {
			t.Fatal(res)
		}
		return res.trashed
	}
	items := trash3()

	if err := untrash(items[0]); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dir, "f")) != "data" {
		t.Error("f not restored")
	}
	assertGone(t, items[0].filesPath())

	// Occupied: refused, both kept.
	writeFiles(t, dir, "new", "g")
	if err := untrash(items[1]); err == nil || !strings.Contains(err.Error(), "nothing was overwritten") {
		t.Errorf("occupied: %v", err)
	}
	if readFile(t, filepath.Join(dir, "g")) != "new" || readFile(t, items[1].filesPath()) != "data" {
		t.Error("occupied restore touched a file")
	}

	// Replaced in the trash since: refused.
	if err := os.Remove(items[2].filesPath()); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, filepath.Join(trash, "files"), "other", "h")
	if err := untrash(items[2]); err == nil {
		t.Error("restored a file that replaced the trashed one")
	}
	assertGone(t, filepath.Join(dir, "h"))
	assertInfos(t, trash, "g.trashinfo", "h.trashinfo")

	// Its directory gone: refused, kept in the trash.
	sub := filepath.Join(dir, "sub")
	mkdirs(t, dir, "sub")
	writeFiles(t, sub, "data", "x")
	it, err := trashFile(ctx, fileNamed(t, sub, "x"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	if err := untrash(it); !errors.Is(err, errOriginGone) || !strings.Contains(err.Error(), sub) {
		t.Errorf("restored into a missing directory: %v", err)
	}
	if readFile(t, it.filesPath()) != "data" {
		t.Error("lost from the trash")
	}
}

func TestListTrashToleratesBadEntries(t *testing.T) {
	if entries, err := listTrash(filepath.Join(t.TempDir(), "none")); err != nil || len(entries) != 0 {
		t.Errorf("missing trash: %+v %v", entries, err)
	}

	homeTrash(t)
	top := t.TempDir()
	trash := filepath.Join(top, ".Trash-"+strconv.Itoa(os.Getuid()))
	mkdirs(t, trash, "files/dir", "info")
	if err := os.Chmod(trash, 0700); err != nil {
		t.Fatal(err)
	}
	info := filepath.Join(trash, "info")
	files := filepath.Join(trash, "files")
	records := map[string]string{
		"good":     "[Trash Info]\nPath=a%20b/c\nDeletionDate=2024-08-31T22:32:08\n",
		"crlf":     "\uFEFF[Trash Info]\r\nX=1\r\nPath=x/y%25\r\nPath=second\r\nDeletionDate=garbage\r\n",
		"abs":      "[Trash Info]\nPath=/etc/x\n", // Never absolute in a filesystem's trash
		"spec":     "[Trash Info]\nPath=foo/bar\nDeletionDate=20040831T22:32:08\n[Other]\nPath=/no\n",
		"header":   "Path=/x\n",
		"nopath":   "[Trash Info]\nDeletionDate=2024-08-31T22:32:08\n",
		"grouped":  "[Trash Info]\n[Other]\nPath=/x\n",
		"escape":   "[Trash Info]\nPath=a%zz\n",
		"dotdot":   "[Trash Info]\nPath=../etc/passwd\n",
		"nul":      "[Trash Info]\nPath=a%00b\n",
		"big":      "[Trash Info]\nPath=/x\n" + strings.Repeat("#", trashInfoMax),
		"noitem":   "[Trash Info]\nPath=gone\n",
		"dir":      "[Trash Info]\nPath=d\n",
		"linked":   "",
		"unreadab": "[Trash Info]\nPath=/u\n",
	}
	for name, content := range records {
		if name != "noitem" && name != "dir" {
			writeFiles(t, files, "x", name)
		}
		if name != "linked" && name != "dir" {
			writeFiles(t, info, content, name+".trashinfo")
		}
	}
	writeFiles(t, info, records["dir"], "dir.trashinfo")
	if err := os.Symlink("good.trashinfo", filepath.Join(info, "linked.trashinfo")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, info, "not a record", "README")
	writeFiles(t, files, "x", "orphan")
	if os.Geteuid() != 0 {
		if err := os.Chmod(filepath.Join(info, "unreadab.trashinfo"), 0); err != nil {
			t.Fatal(err)
		}
	}

	entries, err := listTrash(trash)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]trashEntry{}
	var order []string
	for _, e := range entries {
		got[e.name] = e
		order = append(order, e.name)
	}
	if strings.Join(order, " ") != "abs big crlf dir dotdot escape good grouped header linked noitem nopath nul orphan spec unreadab" {
		t.Errorf("entries %s", order)
	}
	ok := map[string]string{
		"good": filepath.Join(top, "a b/c"),
		"crlf": filepath.Join(top, "x/y%"),
		"spec": filepath.Join(top, "foo/bar"),
		"dir":  filepath.Join(top, "d"),
	}
	for name, path := range ok {
		if e := got[name]; e.err != nil || e.originalPath != path || !e.id.known() || e.top != top {
			t.Errorf("%s: %q %v, want %q", name, e.originalPath, e.err, path)
		}
	}
	if want := time.Date(2024, 8, 31, 22, 32, 8, 0, time.Local); !got["good"].deleted.Equal(want) {
		t.Errorf("good deleted %v", got["good"].deleted)
	}
	if want := time.Date(2004, 8, 31, 22, 32, 8, 0, time.Local); !got["spec"].deleted.Equal(want) {
		t.Errorf("spec deleted %v", got["spec"].deleted)
	}
	if !got["crlf"].deleted.IsZero() {
		t.Errorf("crlf deleted %v", got["crlf"].deleted)
	}
	bad := []string{"abs", "header", "nopath", "grouped", "escape", "dotdot", "nul", "big", "noitem", "linked", "orphan"}
	if os.Geteuid() != 0 {
		bad = append(bad, "unreadab")
	}
	for _, name := range bad {
		if e := got[name]; e.err == nil || e.originalPath != "" && name != "noitem" {
			t.Errorf("%s: %q %v, want an error", name, e.originalPath, e.err)
		}
	}
	if e := got["noitem"]; e.originalPath != filepath.Join(top, "gone") || !strings.Contains(e.err.Error(), "missing") {
		t.Errorf("noitem: %+v", e)
	}
	if e := got["orphan"]; e.name != "orphan" || !strings.Contains(e.err.Error(), "no .trashinfo") {
		t.Errorf("orphan: %+v", e)
	}
	if err := untrash(got["orphan"].trashedItem); err == nil {
		t.Error("restored an entry whose location is unknown")
	}
}

func TestListHomeTrashTakesAbsolutePaths(t *testing.T) {
	trash := homeTrash(t)
	mkdirs(t, trash, "files", "info")
	writeFiles(t, filepath.Join(trash, "files"), "x", "abs", "rel")
	writeFiles(t, filepath.Join(trash, "info"), "[Trash Info]\nPath=/x/y%25\n", "abs.trashinfo")
	writeFiles(t, filepath.Join(trash, "info"), "[Trash Info]\nPath=r\n", "rel.trashinfo")
	entries, err := listTrash(trash)
	if err != nil || len(entries) != 2 {
		t.Fatal(entries, err)
	}
	if e := entries[0]; e.err != nil || e.originalPath != "/x/y%" || e.top != "" {
		t.Errorf("abs: %+v", e)
	}
	if e := entries[1]; e.err != nil || e.originalPath != filepath.Join(filepath.Dir(trash), "r") {
		t.Errorf("rel: %+v", e)
	}
}

// Found by the safety audit: a record planted in a filesystem's trash (on a USB stick, say)
// must not restore a file outside that filesystem.
func TestUntrashStaysOnTheFilesystemOfItsTrash(t *testing.T) {
	homeTrash(t)
	top := realDir(t, t.TempDir())
	outside := realDir(t, t.TempDir())
	fakeTop(t, top)
	if err := os.Symlink(outside, filepath.Join(top, "link")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, top, "data", "f")
	it, err := trashFile(context.Background(), fileNamed(t, top, "f"))
	if err != nil {
		t.Fatal(err)
	}
	// The record now says it came from link/f, which leads outside.
	if err := os.WriteFile(it.infoPath(), []byte("[Trash Info]\nPath=link/f\n"), 0600); err != nil {
		t.Fatal(err)
	}
	entries, err := listTrash(it.trashDir)
	if err != nil || len(entries) != 1 || entries[0].originalPath != filepath.Join(top, "link", "f") {
		t.Fatal(entries, err)
	}
	if err := untrash(entries[0].trashedItem); err == nil || !strings.Contains(err.Error(), "leads outside") {
		t.Errorf("restored outside: %v", err)
	}
	assertGone(t, filepath.Join(outside, "f"))
	if readFile(t, it.filesPath()) != "data" {
		t.Error("lost from the trash")
	}
}

func TestTrashTop(t *testing.T) {
	for trash, want := range map[string]string{
		"/home/u/.local/share/Trash": "/home/u/.local/share",
		"/media/usb/.Trash-1000":     "/media/usb",
		"/media/usb/.Trash/1000":     "/media/usb",
	} {
		if got := trashTop(trash); got != want {
			t.Errorf("trashTop(%s) = %s, want %s", trash, got, want)
		}
	}
}

func TestTrashNeverReplacesWhatAppearsInTheTrash(t *testing.T) {
	trash := homeTrash(t)
	dir := t.TempDir()
	writeFiles(t, dir, "mine", "a")
	// Another program puts its own "a" in files/ between the check and the rename.
	var real func(int, string, int, string, uint) error
	real = stubRename(t, func(oldfd int, oldpath string, newfd int, newpath string, flags uint) error {
		if newfd != unix.AT_FDCWD && newpath == "a" {
			writeFiles(t, filepath.Join(trash, "files"), "theirs", "a")
		}
		return real(oldfd, oldpath, newfd, newpath, flags)
	})

	it, err := trashFile(context.Background(), fileNamed(t, dir, "a"))
	if err != nil {
		t.Fatal(err)
	}
	if it.name != "a.2" || readFile(t, it.filesPath()) != "mine" || readFile(t, filepath.Join(trash, "files", "a")) != "theirs" {
		t.Errorf("trashed as %s", it.name)
	}
	assertInfos(t, trash, "a.2.trashinfo")
}

func TestRemoveTrashInfoOnlyRemovesItsOwn(t *testing.T) {
	dir := t.TempDir()
	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Close()
	fd := int(d.Fd())
	path := filepath.Join(dir, "a.trashinfo")
	id, err := writeTrashInfo(d, "a.trashinfo", "[Trash Info]\n")
	if err != nil || id != localID(path, false) || readFile(t, path) != "[Trash Info]\n" {
		t.Fatal(id, err)
	}
	if _, err := writeTrashInfo(d, "a.trashinfo", "again"); !errors.Is(err, fs.ErrExist) {
		t.Errorf("second create: %v", err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "theirs", "a.trashinfo") // Another program's, under the same name
	if err := removeTrashInfo(fd, "a.trashinfo", id); err != nil || readFile(t, path) != "theirs" {
		t.Errorf("removed another program's record (%v)", err)
	}
	if err := removeTrashInfo(fd, "a.trashinfo", localID(path, false)); err != nil {
		t.Fatal(err)
	}
	assertGone(t, path)
}

// Found by the safety audit: on a filesystem without RENAME_NOREPLACE, a restore whose folder
// is swapped for a symlink between the placeholder and the rename must not overwrite a file
// of the same name where the symlink leads.
func TestUntrashNeverFollowsAFolderSwappedForASymlink(t *testing.T) {
	homeTrash(t)
	root := realDir(t, t.TempDir())
	shared, mine := filepath.Join(root, "shared"), filepath.Join(root, "mine")
	mkdirs(t, root, "shared", "mine")
	writeFiles(t, mine, "VICTIM DATA", "report")
	writeFiles(t, shared, "trashed", "report")
	it, err := trashFile(context.Background(), fileNamed(t, shared, "report"))
	if err != nil {
		t.Fatal(err)
	}

	var real func(int, string, int, string, uint) error
	real = stubRename(t, func(oldfd int, oldpath string, newfd int, newpath string, flags uint) error {
		if flags&unix.RENAME_NOREPLACE != 0 {
			return syscall.EINVAL
		}
		// Between the placeholder and the rename, shared becomes a symlink to mine.
		if err := os.Rename(shared, shared+".old"); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(mine, shared); err != nil {
			t.Fatal(err)
		}
		return real(oldfd, oldpath, newfd, newpath, flags)
	})

	err = untrash(it)
	if got := readFile(t, filepath.Join(mine, "report")); got != "VICTIM DATA" {
		t.Fatalf("mine/report holds %q after the restore (%v)", got, err)
	}
	if err != nil {
		t.Fatal(err)
	}
	// It went to the folder that was opened, wherever that is now.
	if got := readFile(t, filepath.Join(shared+".old", "report")); got != "trashed" {
		t.Errorf("restored file holds %q", got)
	}
}

// Found by the safety audit: listing a trash must not follow a files/ or info/ that is a
// symlink, so nothing built on the listing reaches outside the trash.
func TestListTrashNeverFollowsSymlinkedSubdirectories(t *testing.T) {
	homeTrash(t)
	for _, sub := range []string{"files", "info"} {
		t.Run(sub, func(t *testing.T) {
			top := t.TempDir()
			user := filepath.Join(top, "user")
			mkdirs(t, top, "user")
			writeFiles(t, user, "precious", "doc", "doc.trashinfo")
			trash := filepath.Join(top, ".Trash-"+strconv.Itoa(os.Getuid()))
			if err := os.Mkdir(trash, 0700); err != nil {
				t.Fatal(err)
			}
			other := map[string]string{"files": "info", "info": "files"}[sub]
			mkdirs(t, trash, other)
			if err := os.Symlink(user, filepath.Join(trash, sub)); err != nil {
				t.Fatal(err)
			}
			entries, err := listTrash(trash)
			if err == nil || len(entries) != 0 {
				t.Errorf("listed %+v, %v; want the trash refused", entries, err)
			}
			if readFile(t, filepath.Join(user, "doc")) != "precious" {
				t.Error("the user's folder was touched")
			}
		})
	}
}
