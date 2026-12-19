package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// writeFiles creates each name in dir with the given content.
func writeFiles(t *testing.T, dir string, content string, names ...string) {
	t.Helper()
	for _, name := range names {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
}

// readFile returns the content of path, failing the test if it cannot be read.
func readFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// fileNamed returns the entry of dir called name.
func fileNamed(t *testing.T, dir, name string) file {
	t.Helper()
	files, err := readDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("%s not found in %s", name, dir)
	return file{}
}

func TestPlanBatch(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "clean", "conflict")
	writeFiles(t, dst, "old", "conflict")
	if err := os.Mkdir(filepath.Join(src, "dir"), 0755); err != nil {
		t.Fatal(err)
	}
	files, _, _ := listDir(localFS{}, src, defaultSort) // .., dir, clean, conflict

	plan := planBatch(localFS{}, files, dst)
	if len(plan.clean) != 2 || len(plan.conflicts) != 1 || len(plan.rejected) != 1 {
		t.Fatalf("unexpected plan: %+v", plan)
	}
	if plan.conflicts[0].Source.Name != "conflict" {
		t.Fatalf("wrong conflict: %+v", plan.conflicts)
	}
}

func TestPlanBatchRejectsSameDirectory(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "keep", "a")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}

	for _, dest := range []string{dir, link} {
		plan := planBatch(localFS{}, []file{fileNamed(t, dir, "a")}, dest)
		if len(plan.rejected) != 1 || len(plan.clean)+len(plan.conflicts) != 0 {
			t.Fatalf("dest %s: expected rejection, got %+v", dest, plan)
		}
	}
}

func TestPlanBatchRejectsDirectoryIntoItself(t *testing.T) {
	root := t.TempDir()
	sub := filepath.Join(root, "dir", "sub")
	if err := os.MkdirAll(sub, 0755); err != nil {
		t.Fatal(err)
	}

	plan := planBatch(localFS{}, []file{fileNamed(t, root, "dir")}, sub)
	if len(plan.rejected) != 1 {
		t.Fatalf("expected rejection, got %+v", plan)
	}
	// A sibling whose name merely starts with the source name is fine.
	if err := os.Mkdir(filepath.Join(root, "dir2"), 0755); err != nil {
		t.Fatal(err)
	}
	plan = planBatch(localFS{}, []file{fileNamed(t, root, "dir")}, filepath.Join(root, "dir2"))
	if len(plan.clean) != 1 {
		t.Fatalf("expected clean, got %+v", plan)
	}
}

func TestTransferFilesRefusesUnsafeTargets(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "keep", "a")
	a := fileNamed(t, dir, "a")

	if err := transferAll([]file{a}, dir, false); err == nil {
		t.Fatal("copying a file onto itself must fail")
	}
	if got := readFile(t, a.Path); got != "keep" {
		t.Fatalf("source content changed to %q", got)
	}
}

func TestTransferFilesKeepsGoingAfterError(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b")
	missing := file{Name: "missing", Path: filepath.Join(src, "missing")}

	err := transferAll([]file{missing, fileNamed(t, src, "a"), fileNamed(t, src, "b")}, dst, false)
	if err == nil {
		t.Fatal("expected an error for the missing file")
	}
	for _, name := range []string{"a", "b"} {
		if got := readFile(t, filepath.Join(dst, name)); got != "data" {
			t.Fatalf("%s: got %q", name, got)
		}
	}
}

func TestReadDirectoryResolvesSymlinks(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "d"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "d"), filepath.Join(dir, "to-dir")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "missing"), filepath.Join(dir, "broken")); err != nil {
		t.Fatal(err)
	}

	if f := fileNamed(t, dir, "to-dir"); !f.IsDir || !f.IsSymlink {
		t.Errorf("link to a directory: %+v", f)
	}
	if f := fileNamed(t, dir, "broken"); f.IsDir || !f.IsSymlink {
		t.Errorf("broken link: %+v", f)
	}
}

func TestCopySymlinksAsLinks(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "d"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("d", filepath.Join(src, "top")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(src, "tree"), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../d", filepath.Join(src, "tree", "nested")); err != nil {
		t.Fatal(err)
	}

	err := transferAll([]file{fileNamed(t, src, "top"), fileNamed(t, src, "tree")}, dst, false)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"top": "d", "tree/nested": "../d"} {
		if got, err := os.Readlink(filepath.Join(dst, path)); err != nil || got != want {
			t.Errorf("%s: got link to %q (%v), want %q", path, got, err, want)
		}
	}
}

func TestTransferRefusesOverwritingSourceUnderAnotherName(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	writeFiles(t, b, "keep", "f", "g")
	// a/f is a symlink to b/f: copying it into b would replace b/f with a link to itself.
	if err := os.Symlink(filepath.Join(b, "f"), filepath.Join(a, "f")); err != nil {
		t.Fatal(err)
	}
	// a/g is a hard link to b/g: copying it into b would truncate both.
	if err := os.Link(filepath.Join(b, "g"), filepath.Join(a, "g")); err != nil {
		t.Fatal(err)
	}

	sources := []file{fileNamed(t, a, "f"), fileNamed(t, a, "g")}
	if plan := planBatch(localFS{}, sources, b); len(plan.rejected) != 2 {
		t.Fatalf("expected both rejected, got %+v", plan)
	}
	for _, move := range []bool{false, true} {
		if err := transferAll(sources, b, move); err == nil {
			t.Fatal("transferFiles accepted the batch")
		}
	}
	for _, name := range []string{"f", "g"} {
		if got := readFile(t, filepath.Join(b, name)); got != "keep" {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

// simulateCrossDevice makes the rename of every move fail as it does between two
// filesystems. It swaps the package-level moveRename, so tests that move files must not
// run in parallel.
func simulateCrossDevice(t *testing.T) {
	t.Helper()
	old := moveRename
	moveRename = func(_ int, oldName string, _ int, newName string, _ bool) error {
		return &os.LinkError{Op: "rename", Old: oldName, New: newName, Err: syscall.EXDEV}
	}
	t.Cleanup(func() { moveRename = old })
}

// mkdirs creates each directory path under root.
func mkdirs(t *testing.T, root string, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.MkdirAll(filepath.Join(root, p), 0755); err != nil {
			t.Fatal(err)
		}
	}
}

// assertGone fails the test if path still exists.
func assertGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Errorf("%s still exists (%v)", path, err)
	}
}

func TestCopyPreservesModeAndModTime(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "dir")
	writeFiles(t, filepath.Join(src, "dir"), "data", "f")
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	f, d := filepath.Join(src, "dir", "f"), filepath.Join(src, "dir")
	if err := os.Chmod(f, 0640); err != nil {
		t.Fatal(err)
	}
	// A read-only source directory must still be copyable.
	for _, p := range []string{f, d} {
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(d, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(d, 0755); _ = os.Chmod(filepath.Join(dst, "dir"), 0755) })

	if err := transferAll([]file{fileNamed(t, src, "dir")}, dst, false); err != nil {
		t.Fatal(err)
	}
	for path, mode := range map[string]os.FileMode{"dir": 0555, "dir/f": 0640} {
		info, err := os.Stat(filepath.Join(dst, path))
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != mode || !info.ModTime().Equal(old) {
			t.Errorf("%s: mode %v, mtime %v", path, info.Mode().Perm(), info.ModTime())
		}
	}
}

func TestCopyOverwriteLeavesNoTemporaryFiles(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "f")
	writeFiles(t, dst, "old", "f")

	if err := transferAll([]file{fileNamed(t, src, "f")}, dst, false); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dst, "f")); got != "new" {
		t.Fatalf("got %q", got)
	}
	if entries, _ := os.ReadDir(dst); len(entries) != 1 {
		t.Fatalf("expected only f in destination, got %v", entries)
	}
}

func TestCopyRefusesSpecialFiles(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "dir")
	if err := unix.Mkfifo(filepath.Join(src, "dir", "fifo"), 0644); err != nil {
		t.Skip("cannot create a FIFO:", err)
	}

	// Opening the FIFO for reading would block forever.
	done := make(chan error, 1)
	go func() { done <- transferAll([]file{fileNamed(t, src, "dir")}, dst, false) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("copying a FIFO must fail")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("copying a FIFO blocked")
	}
}

func TestMoveMergesIntoExistingDirectory(t *testing.T) {
	for _, crossDevice := range []bool{false, true} {
		t.Run(fmt.Sprint("crossDevice=", crossDevice), func(t *testing.T) {
			testMoveMerges(t, crossDevice)
		})
	}
}

// testMoveMerges moves a directory onto an existing one, by rename or across devices.
func testMoveMerges(t *testing.T, crossDevice bool) {
	src, dst := t.TempDir(), t.TempDir()
	if crossDevice {
		simulateCrossDevice(t)
	}
	mkdirs(t, src, "dir/sub")
	mkdirs(t, dst, "dir/sub")
	writeFiles(t, filepath.Join(src, "dir"), "new", "moved", "both")
	writeFiles(t, filepath.Join(src, "dir", "sub"), "new", "deep")
	writeFiles(t, filepath.Join(dst, "dir"), "old", "kept", "both")

	if err := transferAll([]file{fileNamed(t, src, "dir")}, dst, true); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{"moved": "new", "both": "new", "kept": "old", "sub/deep": "new"} {
		if got := readFile(t, filepath.Join(dst, "dir", path)); got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
	assertGone(t, filepath.Join(src, "dir"))
}

func TestMoveAcrossDevices(t *testing.T) {
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "dir/sub")
	writeFiles(t, src, "new", "f")
	writeFiles(t, filepath.Join(src, "dir", "sub"), "deep", "g")
	if err := os.Symlink("sub/g", filepath.Join(src, "dir", "link")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dst, "old", "f") // Overwritten, as if confirmed
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(filepath.Join(src, "f"), old, old); err != nil {
		t.Fatal(err)
	}

	sources := []file{fileNamed(t, src, "f"), fileNamed(t, src, "dir")}
	if err := transferAll(sources, dst, true); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dst, "f")); got != "new" {
		t.Errorf("f: got %q", got)
	}
	if info, err := os.Stat(filepath.Join(dst, "f")); err != nil || !info.ModTime().Equal(old) {
		t.Errorf("f: mtime not kept (%v)", err)
	}
	if got := readFile(t, filepath.Join(dst, "dir", "sub", "g")); got != "deep" {
		t.Errorf("dir/sub/g: got %q", got)
	}
	if got, err := os.Readlink(filepath.Join(dst, "dir", "link")); err != nil || got != "sub/g" {
		t.Errorf("dir/link: got %q (%v)", got, err)
	}
	assertGone(t, filepath.Join(src, "f"))
	assertGone(t, filepath.Join(src, "dir"))
}

func TestFailedMoveAcrossDevicesKeepsSource(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read the unreadable file")
	}
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "dir")
	writeFiles(t, filepath.Join(src, "dir"), "data", "a", "secret")
	if err := os.Chmod(filepath.Join(src, "dir", "secret"), 0); err != nil {
		t.Fatal(err)
	}

	if err := transferAll([]file{fileNamed(t, src, "dir")}, dst, true); err == nil {
		t.Fatal("expected the unreadable file to fail the move")
	}
	if got := readFile(t, filepath.Join(src, "dir", "a")); got != "data" {
		t.Errorf("source changed: %q", got)
	}
	assertGone(t, filepath.Join(dst, "dir")) // No partial copy left behind
}

// TestMoveAcrossRealDevices moves into $TWIN_XDEV_DIR, which must be on another
// filesystem than the system temp directory (e.g. a tmpfs mount in CI).
func TestMoveAcrossRealDevices(t *testing.T) {
	root := os.Getenv("TWIN_XDEV_DIR")
	if root == "" {
		t.Skip("TWIN_XDEV_DIR not set")
	}
	src := t.TempDir()
	dst, err := os.MkdirTemp(root, "twin-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dst) })
	var srcStat, dstStat unix.Stat_t
	if unix.Stat(src, &srcStat) != nil || unix.Stat(dst, &dstStat) != nil || srcStat.Dev == dstStat.Dev {
		t.Skip("TWIN_XDEV_DIR is on the same filesystem as the temp directory")
	}
	mkdirs(t, src, "dir")
	writeFiles(t, filepath.Join(src, "dir"), "data", "f")

	if err := transferAll([]file{fileNamed(t, src, "dir")}, dst, true); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dst, "dir", "f")); got != "data" {
		t.Errorf("got %q", got)
	}
	assertGone(t, filepath.Join(src, "dir"))
}

func TestMoveAcrossDevicesOntoSymlinkDoesNotWriteThroughIt(t *testing.T) {
	simulateCrossDevice(t)
	src, dst, other := t.TempDir(), t.TempDir(), t.TempDir()
	mkdirs(t, src, "proj")
	writeFiles(t, filepath.Join(src, "proj"), "new", "f")
	writeFiles(t, other, "precious", "f")
	if err := os.Symlink(other, filepath.Join(dst, "proj")); err != nil {
		t.Fatal(err)
	}

	if err := transferAll([]file{fileNamed(t, src, "proj")}, dst, true); err == nil {
		t.Fatal("expected the move onto a symlink to fail")
	}
	if got := readFile(t, filepath.Join(other, "f")); got != "precious" {
		t.Errorf("link target overwritten: %q", got)
	}
	if got := readFile(t, filepath.Join(src, "proj", "f")); got != "new" {
		t.Errorf("source changed: %q", got)
	}
}

func TestMoveAcrossDevicesWithReadOnlyDirectories(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "ok/ro", "bad/ro")
	writeFiles(t, filepath.Join(src, "ok", "ro"), "data", "f")
	writeFiles(t, filepath.Join(src, "bad", "ro"), "data", "f")
	writeFiles(t, filepath.Join(src, "bad"), "data", "secret") // Copied after ro/
	if err := os.Chmod(filepath.Join(src, "bad", "secret"), 0); err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"ok/ro", "bad/ro"} {
		if err := os.Chmod(filepath.Join(src, d), 0555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = removeTree(src); _ = removeTree(dst) })

	// The source is removed even though it holds a read-only directory.
	if err := transferAll([]file{fileNamed(t, src, "ok")}, dst, true); err != nil {
		t.Fatal(err)
	}
	assertGone(t, filepath.Join(src, "ok"))
	if got := readFile(t, filepath.Join(dst, "ok", "ro", "f")); got != "data" {
		t.Errorf("ok/ro/f: got %q", got)
	}

	// A failed copy is cleaned up even though it holds a read-only directory.
	if err := transferAll([]file{fileNamed(t, src, "bad")}, dst, true); err == nil {
		t.Fatal("expected the unreadable file to fail the move")
	}
	assertGone(t, filepath.Join(dst, "bad"))
}

func TestCopyLongFileName(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	name := strings.Repeat("n", 250)
	writeFiles(t, src, "data", name)
	writeFiles(t, dst, "old", name)

	if err := transferAll([]file{fileNamed(t, src, name)}, dst, false); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dst, name)); got != "data" {
		t.Errorf("got %q", got)
	}
}

func TestReadDirectorySkipsVanishedEntries(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, "a")); err != nil { // Between ReadDir and Lstat
		t.Fatal(err)
	}

	files, err := entryFiles(dir, entries)
	if err != nil || names(files) != "b" {
		t.Fatalf("expected b alone and no error, got %q, %v", names(files), err)
	}
}

func TestReadDirectoryReportsUnreadableEntries(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any directory")
	}
	dir := filepath.Join(t.TempDir(), "d")
	mkdirs(t, dir, "sub")
	writeFiles(t, dir, "x", "a", "b")
	if err := os.Chmod(dir, 0444); err != nil { // Its names can be read, but not looked up
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0755) })

	files, err := readDirectory(dir)
	if err == nil || !errors.Is(err, fs.ErrPermission) || !strings.HasSuffix(err.Error(), ", and 2 more entries of "+dir) {
		t.Fatalf("expected one error naming the unreadable entries, got %v", err)
	}
	if len(files) != 3 {
		t.Fatalf("expected the three entries by name, got %+v", files)
	}
	for _, f := range files {
		if f.IsDir != (f.Name == "sub") {
			t.Errorf("%s: IsDir %v", f.Name, f.IsDir)
		}
	}

	// The pane still lists them, and reports the error once.
	m := newTestModel(t, dir, dir)
	if got := names(m.leftPane.files); got != ".. sub a b" {
		t.Fatalf("listing %q", got)
	}
	if len(m.errLog) != 2 { // One for each pane
		t.Fatalf("expected the error once per pane, got %+v", m.errLog)
	}
}

func TestParseMounts(t *testing.T) {
	content := strings.Join([]string{
		`/dev/sda1 / ext4 rw 0 0`,
		`/dev/sdb1 /run/media/me/My\040Disk vfat rw 0 0`,
		`/dev/sdc1 /media/tab\011and\012newline ext4 rw 0 0`,
		`/dev/sdd1 /mnt/back\134slash\303\251 ext4 rw 0 0`,
		`/dev/sde1 /mnt/odd\0\9\400\04 ext4 rw 0 0`,
		`/dev/sdf1 /mnt ext4 rw 0 0`,
		`/dev/sdf1 /mnt ext4 rw 0 0`,
		`/dev/sdg1 /mediafiles ext4 rw 0 0`,
		``,
		`garbage`,
	}, "\n")
	want := []string{
		"/media/tab\tand\nnewline",
		"/mnt",
		`/mnt/back\slashé`,
		`/mnt/odd\0\9\400\04`, // Not three octal digits of a byte: kept as written
		"/run/media/me/My Disk",
	}
	if got := parseMounts(content); !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestMountedDrivesReportsUnreadableList(t *testing.T) {
	old := mountsFile
	mountsFile = filepath.Join(t.TempDir(), "missing")
	t.Cleanup(func() { mountsFile = old })
	if _, err := getMountedDrives(); err == nil {
		t.Fatal("expected an error")
	}
}

func TestParentEntryTakesTheParentsTime(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "d")
	mkdirs(t, parent, "d")
	old := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	if err := os.Chtimes(parent, old, old); err != nil {
		t.Fatal(err)
	}
	files, _, err := listDir(localFS{}, dir, defaultSort)
	if err != nil || !files[0].IsParent || !files[0].ModTime.Equal(old) {
		t.Fatalf("'..' at %v, want %v (%v)", files[0].ModTime, old, err)
	}

	// A source that cannot tell gives no time, rather than the time of the listing.
	mem := &memSource{files: map[string]string{"/docs/a": ""}}
	files, _, _ = listDir(mem, "/docs", defaultSort)
	if !files[0].IsParent || !files[0].ModTime.IsZero() {
		t.Fatalf("'..' of a memory source at %v", files[0].ModTime)
	}
}

func TestTransferChecksTheFileIsStillTheOneListed(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "old", "a", "b")
	a, b := fileNamed(t, src, "a"), fileNamed(t, src, "b")
	if !a.ID.known() {
		t.Fatal("no identity from the listing")
	}
	if err := os.WriteFile(filepath.Join(src, "a.new"), []byte("new"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(src, "a.new"), a.Path); err != nil {
		t.Fatal(err)
	}

	if plan := planBatch(localFS{}, []file{a, b}, dst); len(plan.rejected) != 1 || len(plan.clean) != 1 {
		t.Fatalf("plan %+v", plan)
	}
	err := transferAll([]file{a, b}, dst, false)
	if err == nil || err.Error() != "a changed since it was listed; reload (or re-enter the directory) and try again" {
		t.Fatalf("error %v", err)
	}
	assertGone(t, filepath.Join(dst, "a"))
	if readFile(t, filepath.Join(dst, "b")) != "old" {
		t.Fatal("b not copied")
	}
}

func TestFileIdentity(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	path := filepath.Join(dir, "a")
	id := localID(path, false)
	if !id.known() {
		t.Fatal("unknown")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("changed"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+"2"); err != nil {
		t.Fatal(err)
	}
	if now := localID(path+"2", false); !id.same(now) {
		t.Fatalf("written, chmod'ed and renamed: %+v, then %+v", id, now)
	}
	if !id.same(fileID{dev: id.dev, ino: id.ino}) || id.same(fileID{dev: id.dev, ino: id.ino, btime: id.btime + 1}) {
		t.Fatal("birth time not compared only when both have one")
	}
	if id.same(fileID{}) || (fileID{}).stillIs(id) != true {
		t.Fatal("unknown identities")
	}

	// A symlink is itself, unless followed.
	if err := os.Symlink(path+"2", path+"link"); err != nil {
		t.Fatal(err)
	}
	if localID(path+"link", false).same(id) || !localID(path+"link", true).same(id) {
		t.Fatal("symlink identity")
	}
}

func TestUnchangedRefusesAFileItCannotConfirm(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	a, b := fileNamed(t, dir, "a"), fileNamed(t, dir, "b")
	if err := unchanged(a); err != nil {
		t.Fatalf("untouched file refused: %v", err)
	}

	// Written to and chmod'ed: the same file while both sides have a birth time.
	if err := os.WriteFile(a.Path, []byte("more"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(a.Path, 0600); err != nil {
		t.Fatal(err)
	}
	if err := unchanged(a); err != nil {
		t.Fatalf("file with a birth time refused after a chmod: %v", err)
	}

	// Without a birth time the change time decides: refused after the chmod.
	noBirth := a
	noBirth.ID.btime = 0
	if err := unchanged(noBirth); err == nil || !strings.Contains(err.Error(), "reload (or re-enter the directory) and try again") {
		t.Fatalf("change time not compared without a birth time: %v", err)
	}
	fresh := fileNamed(t, dir, "a")
	fresh.ID.btime = 0
	if err := unchanged(fresh); err != nil {
		t.Fatalf("unchanged file without a birth time refused: %v", err)
	}

	// Gone.
	if err := os.Remove(b.Path); err != nil {
		t.Fatal(err)
	}
	if err := unchanged(b); err == nil {
		t.Fatal("a file that is gone passed")
	}

	// Not unreadable either, unless the listing could not tell what it was.
	if os.Geteuid() != 0 {
		if err := os.Chmod(dir, 0600); err != nil { // No search permission: no stat of a
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(dir, 0755) })
		if err := unchanged(fresh); err == nil {
			t.Fatal("a file that cannot be looked at passed")
		}
	}
	if err := unchanged(file{Name: "x", Path: b.Path}); err != nil {
		t.Fatalf("file without an identity refused: %v", err)
	}
}

// The listing describes each entry from one statx: the same as os.Lstat would.
func TestListingMatchesLstat(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "dir")
	writeFiles(t, dir, "content", "file", "setuid")
	if err := os.Chmod(filepath.Join(dir, "setuid"), 0o4750); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "dir"), 0o1777); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("file", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	files, err := readDirectory(dir)
	if err != nil || len(files) != 5 {
		t.Fatalf("%d entries, %v", len(files), err)
	}
	for _, f := range files {
		info, err := os.Lstat(f.Path)
		if err != nil {
			t.Fatal(err)
		}
		if f.Mode != info.Mode() || f.Size != info.Size() || !f.ModTime.Equal(info.ModTime()) {
			t.Errorf("%s: %v %d %v, Lstat %v %d %v", f.Name, f.Mode, f.Size, f.ModTime, info.Mode(), info.Size(), info.ModTime())
		}
		if !f.ID.same(localID(f.Path, false)) {
			t.Errorf("%s: identity %+v", f.Name, f.ID)
		}
	}
}
