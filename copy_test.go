package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// approveAll makes a batch of files as if planned and every conflict answered "overwrite":
// a file with something at its destination may replace it, if it is still what is there now.
func approveAll(files []file, destDir string) []transferItem {
	items := make([]transferItem, 0, len(files))
	for _, f := range files {
		it := cleanItem(f)
		if st, err := statx(filepath.Join(destDir, f.Name), false); err == nil {
			it.replace, it.dstID = true, statxID(st)
		}
		items = append(items, it)
	}
	return items
}

// transferAll copies or moves files into destDir, overwriting what is there.
func transferAll(files []file, destDir string, move bool) error {
	return transferFiles(context.Background(), approveAll(files, destDir), destDir, move, noProgress{})
}

// cleanBatch makes a batch of files planned with a free destination.
func cleanBatch(files ...file) []transferItem {
	items := make([]transferItem, 0, len(files))
	for _, f := range files {
		items = append(items, cleanItem(f))
	}
	return items
}

// assertNoTemporaryFiles fails the test if a temporary file of a copy is left under dir.
func assertNoTemporaryFiles(t *testing.T, dir string) {
	t.Helper()
	_ = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err == nil && strings.HasPrefix(d.Name(), ".twin-copy-") {
			t.Errorf("temporary file left: %s", path)
		}
		return nil
	})
}

// errorLines returns the lines of err, as the error log shows them.
func errorLines(err error) []string {
	if err == nil {
		return nil
	}
	return strings.Split(err.Error(), "\n")
}

// cancelAt is a progress that cancels its batch once at least at bytes are written.
type cancelAt struct {
	noProgress
	cancel  context.CancelFunc
	at, got int64
}

func (c *cancelAt) addBytes(n int64) {
	if c.got += n; c.got >= c.at {
		c.cancel()
	}
}

// bigFile writes a file of three copy chunks at path, so that a copy of it can be
// cancelled in the middle.
func bigFile(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, bytes.Repeat([]byte("x"), 3*copyChunk), 0644); err != nil {
		t.Fatal(err)
	}
}

func TestCopyCancelledMidFile(t *testing.T) {
	for _, overwrite := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		bigFile(t, filepath.Join(src, "big"))
		if overwrite {
			writeFiles(t, dst, "old", "big")
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		items := approveAll([]file{fileNamed(t, src, "big")}, dst)

		err := transferFiles(ctx, items, dst, false, &cancelAt{cancel: cancel, at: copyChunk})
		if err == nil || !strings.Contains(err.Error(), "Copy cancelled") {
			t.Fatalf("overwrite %v: error %v", overwrite, err)
		}
		if overwrite {
			if got := readFile(t, filepath.Join(dst, "big")); got != "old" {
				t.Errorf("the old file was replaced by %d bytes", len(got))
			}
		} else {
			assertGone(t, filepath.Join(dst, "big"))
		}
		assertNoTemporaryFiles(t, dst)
	}
}

func TestCopyCancelledInADirectoryKeepsTheFilesDone(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "dir")
	writeFiles(t, filepath.Join(src, "dir"), "small", "a")
	bigFile(t, filepath.Join(src, "dir", "big"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err := transferFiles(ctx, cleanBatch(fileNamed(t, src, "dir")), dst, false, &cancelAt{cancel: cancel, at: copyChunk})
	if lines := errorLines(err); len(lines) != 1 || !strings.Contains(lines[0], "Copy cancelled") {
		t.Fatalf("error lines %q", lines)
	}
	if got := readFile(t, filepath.Join(dst, "dir", "a")); got != "small" {
		t.Errorf("a: %q", got)
	}
	assertGone(t, filepath.Join(dst, "dir", "big"))
	assertNoTemporaryFiles(t, dst)
}

func TestMoveCancelledAcrossDevicesKeepsTheSource(t *testing.T) {
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "dir")
	writeFiles(t, filepath.Join(src, "dir"), "small", "a")
	bigFile(t, filepath.Join(src, "dir", "big"))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	err := transferFiles(ctx, cleanBatch(fileNamed(t, src, "dir")), dst, true, &cancelAt{cancel: cancel, at: copyChunk})
	if err == nil || !strings.Contains(err.Error(), "Move cancelled") {
		t.Fatalf("error %v", err)
	}
	assertGone(t, filepath.Join(dst, "dir")) // What the move created is removed again
	if got := readFile(t, filepath.Join(src, "dir", "a")); got != "small" {
		t.Errorf("source a: %q", got)
	}
	if info, err := os.Stat(filepath.Join(src, "dir", "big")); err != nil || info.Size() != 3*copyChunk {
		t.Errorf("source big: %v", err)
	}
}

func TestTransferReportsProgress(t *testing.T) {
	for _, run := range []struct{ move, crossDevice bool }{{false, false}, {true, false}, {true, true}} {
		if run.crossDevice {
			simulateCrossDevice(t)
		}
		src, dst := t.TempDir(), t.TempDir()
		mkdirs(t, src, "dir")
		writeFiles(t, filepath.Join(src, "dir"), "12345", "a", "b")
		if err := os.Symlink("a", filepath.Join(src, "dir", "link")); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, src, "123", "f")

		var p progressCounter
		batch := cleanBatch(fileNamed(t, src, "dir"), fileNamed(t, src, "f"))
		if err := transferFiles(context.Background(), batch, dst, run.move, &p); err != nil {
			t.Fatal(err)
		}
		// a, b, the link and f; directories are not counted.
		if p.totalBytes.Load() != 13 || p.totalFiles.Load() != 4 || p.bytes.Load() != 13 || p.files.Load() != 4 {
			t.Errorf("%+v: %d of %d bytes, %d of %d files", run, p.bytes.Load(), p.totalBytes.Load(), p.files.Load(), p.totalFiles.Load())
		}
		if p.name != "f" {
			t.Errorf("%+v: last current %q", run, p.name)
		}
	}
}

// A move that is rolled back takes its bytes and files back from the progress.
func TestRolledBackMoveTakesBackItsProgress(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable files")
	}
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "dir")
	writeFiles(t, filepath.Join(src, "dir"), "12345", "a", "secret")
	if err := os.Chmod(filepath.Join(src, "dir", "secret"), 0); err != nil {
		t.Fatal(err)
	}
	var p progressCounter
	if err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "dir")), dst, true, &p); err == nil {
		t.Fatal("expected the unreadable file to fail the move")
	}
	if p.bytes.Load() != 0 || p.files.Load() != 0 {
		t.Fatalf("after the rollback: %d bytes, %d files", p.bytes.Load(), p.files.Load())
	}
}

// Found by the safety audit: a destination that was free when the batch was planned but
// appears while the conflict dialog is open must not be overwritten.
func TestCleanDestinationThatAppearsMeanwhileIsKept(t *testing.T) {
	for _, move := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		writeFiles(t, src, "new", "a", "b")
		writeFiles(t, dst, "old", "b")
		m := newTestModel(t, src, dst)
		for _, f := range m.leftPane.files[1:] {
			m.leftPane.selected[f.Path] = f.ID
		}
		op := alt('c')
		if move {
			op = alt('m')
		}
		m = send(t, m, op)
		if c, ok := top(m).(conflictModal); !ok || c.conflicts[0].Source.Name != "b" {
			t.Fatalf("move %v: expected the question about b, got %+v", move, top(m))
		}
		writeFiles(t, dst, "precious", "a") // Another program, while the dialog is open
		m = send(t, m, key('n'))

		if got := readFile(t, filepath.Join(dst, "a")); got != "precious" {
			t.Errorf("move %v: dst/a overwritten with %q", move, got)
		}
		if got := readFile(t, filepath.Join(src, "a")); got != "new" {
			t.Errorf("move %v: src/a is %q", move, got)
		}
		if len(m.errLog) != 1 || m.errLog[0].text != "a appeared at the destination; nothing was overwritten" {
			t.Errorf("move %v: log %+v", move, m.errLog)
		}
		assertNoTemporaryFiles(t, dst)
	}
}

// Found by the safety audit: a file the user chose to overwrite that another program
// replaced before the answer must not be overwritten.
func TestOverwriteTargetReplacedMeanwhileIsKept(t *testing.T) {
	for _, move := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		writeFiles(t, src, "new", "b")
		writeFiles(t, dst, "old", "b")
		m := cursorTo(t, newTestModel(t, src, dst), "b")
		op := alt('c')
		if move {
			op = alt('m')
		}
		m = send(t, m, op)
		if _, ok := top(m).(conflictModal); !ok {
			t.Fatalf("move %v: no conflict question", move)
		}
		writeFiles(t, dst, "replacement", "b.tmp") // Another program saves b atomically
		if err := os.Rename(filepath.Join(dst, "b.tmp"), filepath.Join(dst, "b")); err != nil {
			t.Fatal(err)
		}
		m = send(t, m, key('y'))

		if got := readFile(t, filepath.Join(dst, "b")); got != "replacement" {
			t.Errorf("move %v: the replacement was overwritten with %q", move, got)
		}
		if got := readFile(t, filepath.Join(src, "b")); got != "new" {
			t.Errorf("move %v: src/b is %q", move, got)
		}
		if len(m.errLog) != 1 || m.errLog[0].text != "b at the destination changed since the batch was planned; nothing was overwritten" {
			t.Errorf("move %v: log %+v", move, m.errLog)
		}
	}
}

func TestOverwriteTargetGoneMeanwhileIsCreated(t *testing.T) {
	for _, move := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		writeFiles(t, src, "new", "b")
		writeFiles(t, dst, "old", "b")
		items := approveAll([]file{fileNamed(t, src, "b")}, dst)
		if err := os.Remove(filepath.Join(dst, "b")); err != nil {
			t.Fatal(err)
		}
		if err := transferFiles(context.Background(), items, dst, move, noProgress{}); err != nil {
			t.Fatalf("move %v: %v", move, err)
		}
		if got := readFile(t, filepath.Join(dst, "b")); got != "new" {
			t.Errorf("move %v: b is %q", move, got)
		}
	}
}

func TestPlanRecordsTheDestinationsIdentity(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "b")
	writeFiles(t, dst, "old", "b")
	plan := planBatch([]file{fileNamed(t, src, "b")}, dst)
	if len(plan.conflicts) != 1 || plan.conflicts[0].DestinationID != fileNamed(t, dst, "b").ID {
		t.Fatalf("plan %+v", plan)
	}
}

// Each kind of entry created clean refuses to replace one that appeared since the plan.
func TestCleanTransferNeverReplaces(t *testing.T) {
	for _, move := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		mkdirs(t, src, "dir")
		writeFiles(t, src, "new", "f")
		if err := os.Symlink("f", filepath.Join(src, "link")); err != nil {
			t.Fatal(err)
		}
		batch := cleanBatch(fileNamed(t, src, "f"), fileNamed(t, src, "link"), fileNamed(t, src, "dir"))
		mkdirs(t, dst, "dir")
		writeFiles(t, dst, "precious", "f", "link")

		err := transferFiles(context.Background(), batch, dst, move, noProgress{})
		if lines := errorLines(err); len(lines) != 3 {
			t.Fatalf("move %v: error lines %q", move, lines)
		}
		for _, name := range []string{"f", "link"} {
			if got := readFile(t, filepath.Join(dst, name)); got != "precious" {
				t.Errorf("move %v: %s is %q", move, name, got)
			}
			if _, err := os.Lstat(filepath.Join(src, name)); err != nil {
				t.Errorf("move %v: source %s: %v", move, name, err)
			}
		}
		assertNoTemporaryFiles(t, dst)
	}
}

// noReplaceUnsupported makes renameat2 fail as on a filesystem without RENAME_NOREPLACE.
func noReplaceUnsupported(t *testing.T) {
	t.Helper()
	old := renameat2
	renameat2 = func(oldpath, newpath string, flags uint) error {
		if flags&unix.RENAME_NOREPLACE != 0 {
			return syscall.EINVAL
		}
		return old(oldpath, newpath, flags)
	}
	t.Cleanup(func() { renameat2 = old })
}

func TestNoReplaceFallback(t *testing.T) {
	noReplaceUnsupported(t)
	for _, move := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		mkdirs(t, src, "dir")
		writeFiles(t, filepath.Join(src, "dir"), "inner", "g")
		writeFiles(t, src, "new", "f", "taken")
		if err := os.Symlink("f", filepath.Join(src, "link")); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, dst, "precious", "taken")
		batch := cleanBatch(fileNamed(t, src, "f"), fileNamed(t, src, "link"), fileNamed(t, src, "dir"), fileNamed(t, src, "taken"))

		err := transferFiles(context.Background(), batch, dst, move, noProgress{})
		if lines := errorLines(err); len(lines) != 1 || lines[0] != "taken appeared at the destination; nothing was overwritten" {
			t.Fatalf("move %v: error lines %q", move, lines)
		}
		for path, want := range map[string]string{"f": "new", "dir/g": "inner", "taken": "precious"} {
			if got := readFile(t, filepath.Join(dst, path)); got != want {
				t.Errorf("move %v: %s is %q, want %q", move, path, got, want)
			}
		}
		if got, err := os.Readlink(filepath.Join(dst, "link")); err != nil || got != "f" {
			t.Errorf("move %v: link: %q, %v", move, got, err)
		}
		if entries, _ := os.ReadDir(dst); len(entries) != 4 {
			t.Errorf("move %v: placeholders or temporary files left: %v", move, entries)
		}
		if _, err := os.Stat(filepath.Join(src, "taken")); err != nil {
			t.Errorf("move %v: source of the refused file: %v", move, err)
		}
	}
}

// fullDisk makes statfs report free bytes on every filesystem, and counts its calls.
func fullDisk(t *testing.T, free uint64) *int {
	t.Helper()
	calls := 0
	old := statfs
	statfs = func(path string, buf *unix.Statfs_t) error {
		calls++
		*buf = unix.Statfs_t{Bsize: 1, Blocks: 1 << 40, Bavail: free}
		return nil
	}
	t.Cleanup(func() { statfs = old })
	return &calls
}

func TestTransferRefusesWhatDoesNotFit(t *testing.T) {
	calls := fullDisk(t, 9)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "dir")
	writeFiles(t, src, "12345", "a")
	writeFiles(t, filepath.Join(src, "dir"), "12345", "b")
	for _, move := range []bool{false, true} {
		if move {
			simulateCrossDevice(t) // The pre-check runs by the real devices: one here
		}
		err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "a"), fileNamed(t, src, "dir")), dst, move, noProgress{})
		if move {
			// Same filesystem: a rename needs no room, so it is not checked.
			if err != nil || *calls != 1 {
				t.Fatalf("move: %v, %d checks in all", err, *calls)
			}
			continue
		}
		want := "Copy: " + dst + " does not have room for this: it needs 10 B, and 9 B is free; nothing was copied"
		if err == nil || err.Error() != want {
			t.Fatalf("error %v", err)
		}
		if entries, _ := os.ReadDir(dst); len(entries) != 0 {
			t.Fatalf("copied despite the refusal: %v", entries)
		}
	}
}

func TestByteCount(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 3 << 19: "1.5 MiB", 5 << 40: "5.0 TiB"} {
		if got := byteCount(n); got != want {
			t.Errorf("byteCount(%d) = %q, want %q", n, got, want)
		}
	}
}

// Found by QA in 2.7: a directory that holds an unreadable entry left a partial tree.
func TestUnreadableSubdirectoryIsReportedAndTheRestCopied(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable directories")
	}
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "dir/bad")
	writeFiles(t, filepath.Join(src, "dir"), "data", "a", "c")
	writeFiles(t, filepath.Join(src, "dir", "bad"), "data", "x")
	bad := filepath.Join(src, "dir", "bad")
	if err := os.Chmod(bad, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bad, 0755) })

	err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "dir")), dst, false, noProgress{})
	lines := errorLines(err)
	if len(lines) != 1 || !strings.HasPrefix(lines[0], "dir/bad: ") || !strings.Contains(lines[0], "permission denied") {
		t.Fatalf("error lines %q", lines)
	}
	for _, name := range []string{"a", "c"} {
		if got := readFile(t, filepath.Join(dst, "dir", name)); got != "data" {
			t.Errorf("%s: %q", name, got)
		}
	}
	assertGone(t, filepath.Join(dst, "dir", "bad")) // Not even an empty directory
	assertNoTemporaryFiles(t, dst)
}

func TestMoveWithUnreadableSubdirectoryKeepsTheSource(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable directories")
	}
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "dir/bad")
	writeFiles(t, filepath.Join(src, "dir"), "data", "a", "c")
	bad := filepath.Join(src, "dir", "bad")
	if err := os.Chmod(bad, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(bad, 0755) })

	err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "dir")), dst, true, noProgress{})
	lines := errorLines(err)
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "dir/bad: ") || !strings.HasPrefix(lines[1], "dir: not all of it could be moved") {
		t.Fatalf("error lines %q", lines)
	}
	assertGone(t, filepath.Join(dst, "dir"))
	for _, name := range []string{"a", "c"} {
		if got := readFile(t, filepath.Join(src, "dir", name)); got != "data" {
			t.Errorf("source %s: %q", name, got)
		}
	}
}

// A file written to while it is moved across filesystems is kept in the source.
func TestMoveKeepsASourceThatChangedWhileCopied(t *testing.T) {
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "f")
	path := filepath.Join(src, "f")
	appender := onBytes(func() {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(" and more")
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	})

	err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "f")), dst, true, appender)
	if err == nil || !strings.Contains(err.Error(), "changed while it was moved") {
		t.Fatalf("error %v", err)
	}
	if got := readFile(t, path); got != "data and more" {
		t.Errorf("source: %q", got)
	}
}

// onBytes is a progress that calls f whenever bytes are written.
func onBytes(f func()) progress { return &bytesHook{f: f} }

type bytesHook struct {
	noProgress
	f func()
}

func (h *bytesHook) addBytes(n int64) {
	if n > 0 {
		h.f()
	}
}

func TestCopyIntoReadOnlyDestination(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b")
	mkdirs(t, src, "dir")
	if err := os.Chmod(dst, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dst, 0755) })

	err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "a"), fileNamed(t, src, "b"), fileNamed(t, src, "dir")), dst, false, noProgress{})
	lines := errorLines(err)
	if len(lines) != 3 {
		t.Fatalf("error lines %q", lines)
	}
	for i, name := range []string{"a", "b", "dir"} {
		if !strings.HasPrefix(lines[i], name+": ") || !strings.Contains(lines[i], "permission denied") {
			t.Errorf("line %d: %q", i, lines[i])
		}
	}
	if entries, _ := os.ReadDir(dst); len(entries) != 0 {
		t.Fatalf("left in the destination: %v", entries)
	}
}

func TestOverwriteNeverWritesThroughASymlink(t *testing.T) {
	src, dst, other := t.TempDir(), t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "f")
	writeFiles(t, other, "precious", "f")
	if err := os.Symlink(filepath.Join(other, "f"), filepath.Join(dst, "f")); err != nil {
		t.Fatal(err)
	}
	if err := transferAll([]file{fileNamed(t, src, "f")}, dst, false); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(other, "f")); got != "precious" {
		t.Errorf("link target overwritten: %q", got)
	}
	if info, err := os.Lstat(filepath.Join(dst, "f")); err != nil || !info.Mode().IsRegular() {
		t.Errorf("dst/f: %v, %v", info, err)
	}
}

func TestJobSetStopCancelsAndWaits(t *testing.T) {
	s := newJobSet()
	ctx, end := s.begin()
	ended := make(chan struct{})
	go func() {
		<-ctx.Done() // A job that only ends once cancelled
		end()
		close(ended)
	}()
	if !s.stop(time.Minute) {
		t.Fatal("stop did not wait for the job")
	}
	<-ended
	if later, _ := s.begin(); later.Err() == nil {
		t.Fatal("a job begun after stop runs")
	}

	stuck := newJobSet()
	_, endStuck := stuck.begin()
	if stuck.stop(0) {
		t.Fatal("stop reported a job that has not ended as ended")
	}
	endStuck()
}

// After quitting, a copy whose command had not started yet copies nothing.
func TestTransferAfterQuitDoesNothing(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a")
	m := newTestModel(t, src, dst)
	cmd := transferFilesCmd(m.jobs, localFS{}, cleanBatch(fileNamed(t, src, "a")), localFS{}, dst, false)
	m.jobs.stop(time.Minute)
	msg := cmd().(fileOperationMsg)
	if msg.err == nil || !strings.Contains(msg.err.Error(), "cancelled") {
		t.Fatalf("error %v", msg.err)
	}
	assertGone(t, filepath.Join(dst, "a"))
}

// xdevDir returns a new directory under $TWIN_XDEV_DIR, which must be on another
// filesystem than the system temp directory (e.g. a tmpfs mount in CI), or skips the test.
func xdevDir(t *testing.T) string {
	t.Helper()
	root := os.Getenv("TWIN_XDEV_DIR")
	if root == "" {
		t.Skip("TWIN_XDEV_DIR not set")
	}
	dir, err := os.MkdirTemp(root, "twin-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeTree(dir) })
	var a, b unix.Stat_t
	if unix.Stat(t.TempDir(), &a) != nil || unix.Stat(dir, &b) != nil || a.Dev == b.Dev {
		t.Skip("TWIN_XDEV_DIR is on the same filesystem as the temp directory")
	}
	return dir
}

func TestCopyAcrossRealDevices(t *testing.T) {
	dst := xdevDir(t)
	src := t.TempDir()
	mkdirs(t, src, "dir")
	writeFiles(t, filepath.Join(src, "dir"), "data", "f")
	if err := os.Symlink("f", filepath.Join(src, "dir", "link")); err != nil {
		t.Fatal(err)
	}
	bigFile(t, filepath.Join(src, "big"))
	writeFiles(t, dst, "old", "big")

	if err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "dir")), dst, false, noProgress{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(dst, "dir", "f")); got != "data" {
		t.Errorf("f: %q", got)
	}
	if got, err := os.Readlink(filepath.Join(dst, "dir", "link")); err != nil || got != "f" {
		t.Errorf("link: %q, %v", got, err)
	}

	// Cancelled while overwriting: the old file stays, and no temporary file.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	err := transferFiles(ctx, approveAll([]file{fileNamed(t, src, "big")}, dst), dst, false, &cancelAt{cancel: cancel, at: copyChunk})
	if err == nil || readFile(t, filepath.Join(dst, "big")) != "old" {
		t.Fatalf("cancelled overwrite: %v", err)
	}
	assertNoTemporaryFiles(t, dst)
}

func TestMoveAcrossRealDevicesNeverReplaces(t *testing.T) {
	dst := xdevDir(t)
	src := t.TempDir()
	writeFiles(t, src, "new", "f", "g")
	batch := cleanBatch(fileNamed(t, src, "f"), fileNamed(t, src, "g"))
	writeFiles(t, dst, "precious", "f") // Appeared since the plan

	err := transferFiles(context.Background(), batch, dst, true, noProgress{})
	if lines := errorLines(err); len(lines) != 1 || lines[0] != "f appeared at the destination; nothing was overwritten" {
		t.Fatalf("error lines %q", lines)
	}
	if readFile(t, filepath.Join(dst, "f")) != "precious" || readFile(t, filepath.Join(src, "f")) != "new" {
		t.Error("f overwritten or its source removed")
	}
	if readFile(t, filepath.Join(dst, "g")) != "new" {
		t.Error("g not moved")
	}
	assertGone(t, filepath.Join(src, "g"))
	assertNoTemporaryFiles(t, dst)
}

// The placeholder of renameIntoReservation goes again when the rename fails, here because
// it crosses filesystems.
func TestNoReplaceFallbackAcrossRealDevices(t *testing.T) {
	dst := xdevDir(t)
	noReplaceUnsupported(t)
	src := t.TempDir()
	mkdirs(t, src, "dir")
	writeFiles(t, src, "new", "f")
	for _, name := range []string{"f", "dir"} {
		err := renameNoReplace(filepath.Join(src, name), filepath.Join(dst, name))
		if !errors.Is(err, syscall.EXDEV) {
			t.Fatalf("%s: error %v", name, err)
		}
		assertGone(t, filepath.Join(dst, name))
	}

	// A whole move still works, by copying.
	if err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "f"), fileNamed(t, src, "dir")), dst, true, noProgress{}); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dst, "f")) != "new" {
		t.Error("f not moved")
	}
	assertGone(t, filepath.Join(src, "f"))
	assertGone(t, filepath.Join(src, "dir"))
}

// removeTree removes path like os.RemoveAll. If that fails, it makes every directory
// under path owner-writable, since read-only directories (which copies recreate)
// cannot be emptied, and tries again.
func removeTree(path string) error {
	if err := os.RemoveAll(path); err == nil {
		return nil
	}
	// WalkDir visits a directory before reading it, so it is readable by then.
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			if info, err := d.Info(); err == nil {
				_ = os.Chmod(p, info.Mode()|0700)
			}
		}
		return nil // Best effort: RemoveAll below reports what is still in the way
	})
	return os.RemoveAll(path)
}

// Found by the safety audit: merging a directory whose source holds a symlink to the
// destination's file of the same name (or a hard link of it) wrote that file over itself.
func TestMergeRefusesAnEntryThatIsItsOwnDestination(t *testing.T) {
	for _, run := range []struct{ move, crossDevice bool }{{false, false}, {true, false}, {true, true}} {
		if run.crossDevice {
			simulateCrossDevice(t)
		}
		src, dst := t.TempDir(), t.TempDir()
		mkdirs(t, src, "A")
		mkdirs(t, dst, "A")
		writeFiles(t, filepath.Join(dst, "A"), "precious", "x", "h")
		writeFiles(t, filepath.Join(src, "A"), "new", "y")
		if err := os.Symlink(filepath.Join(dst, "A", "x"), filepath.Join(src, "A", "x")); err != nil {
			t.Fatal(err)
		}
		if err := os.Link(filepath.Join(dst, "A", "h"), filepath.Join(src, "A", "h")); err != nil {
			t.Fatal(err)
		}

		lines := errorLines(transferAll([]file{fileNamed(t, src, "A")}, dst, run.move))
		want := []string{"A/h: destination is the same file as the source", "A/x: destination is the same file as the source"}
		if run.move {
			want = append(want, "A: not all of it could be moved; what was not is still in the source")
		}
		if !slices.Equal(lines, want) {
			t.Errorf("%+v: error lines %q", run, lines)
		}
		for _, name := range []string{"x", "h"} {
			info, err := os.Lstat(filepath.Join(dst, "A", name))
			if err != nil || !info.Mode().IsRegular() || readFile(t, filepath.Join(dst, "A", name)) != "precious" {
				t.Errorf("%+v: dst/A/%s replaced (%v, %v)", run, name, info, err)
			}
		}
		if got := readFile(t, filepath.Join(dst, "A", "y")); got != "new" {
			t.Errorf("%+v: y: %q", run, got)
		}
	}
}

// sourceOf describes the file at path as a move would have copied it.
func sourceOf(t *testing.T, path string) sourceState {
	t.Helper()
	st, err := statx(path, false)
	if err != nil {
		t.Fatal(err)
	}
	return sourceState{id: statxID(st), size: int64(st.Size), mtime: statxMtime(st), stable: true}
}

func TestSourceUnchangedAt(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "data", "f")
	path := filepath.Join(dir, "f")
	s := sourceOf(t, path)
	if !s.unchangedAt(path) {
		t.Fatal("the same file is taken for changed")
	}
	// A filesystem with a coarse change time (vfat) shows a write only in size or mtime.
	for what, changed := range map[string]sourceState{
		"size":     {id: s.id, size: s.size - 1, mtime: s.mtime, stable: true},
		"mtime":    {id: s.id, size: s.size, mtime: s.mtime.Add(-time.Second), stable: true},
		"ctime":    {id: fileID{dev: s.id.dev, ino: s.id.ino, btime: s.id.btime, ctime: s.id.ctime - 1}, size: s.size, mtime: s.mtime, stable: true},
		"unstable": {id: s.id, size: s.size, mtime: s.mtime},
	} {
		if changed.unchangedAt(path) {
			t.Errorf("a change in %s is not seen", what)
		}
	}
}

// newCopier returns a copier for testing its parts.
func newCopier() *copier { return &copier{ctx: context.Background(), prog: noProgress{}} }

func TestRemoveSourcesKeepsWhatItShouldNotRemove(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	root := t.TempDir()
	mkdirs(t, root, "ro", "locked")
	writeFiles(t, root, "precious", "was-a-dir")
	writeFiles(t, filepath.Join(root, "ro"), "data", "changed")
	writeFiles(t, filepath.Join(root, "locked"), "data", "f")
	ro, locked := filepath.Join(root, "ro"), filepath.Join(root, "locked")
	changed := sourceOf(t, filepath.Join(ro, "changed"))
	changed.size++ // As if written to since it was copied
	f := sourceOf(t, filepath.Join(locked, "f"))
	for _, d := range []string{ro, locked} {
		if err := os.Chmod(d, 0555); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0755); _ = os.Chmod(locked, 0755) })

	dst := t.TempDir() // The copies, as the move left them
	writeFiles(t, dst, "data", "changed", "f")
	placed := func(name string) sourceState { return stateOf(filepath.Join(dst, name)) }

	c := newCopier()
	c.removeSources([][]copied{
		// A directory copied, since replaced by a file: Rmdir never removes the file.
		{{src: filepath.Join(root, "was-a-dir"), dst: dst, dir: true}},
		// A read-only directory kept because its file changed: its mode comes back, and it
		// is not a line of its own.
		{{src: ro, dir: true}, {src: filepath.Join(ro, "changed"), dst: filepath.Join(dst, "changed"), source: changed, placed: placed("changed")}},
		// A file in a directory the move did not copy, which it cannot write.
		{{src: filepath.Join(locked, "f"), dst: filepath.Join(dst, "f"), source: f, placed: placed("f")}},
	})
	if len(c.errs) != 3 {
		t.Fatalf("errors %q", c.errs)
	}
	for i, want := range []string{"not a directory", "changed while it was moved", "permission denied"} {
		if !strings.Contains(c.errs[i].Error(), want) {
			t.Errorf("line %d: %q, want %q", i, c.errs[i], want)
		}
	}
	if readFile(t, filepath.Join(root, "was-a-dir")) != "precious" || readFile(t, filepath.Join(ro, "changed")) != "data" ||
		readFile(t, filepath.Join(locked, "f")) != "data" {
		t.Error("a source was removed")
	}
	for _, d := range []string{ro, locked} {
		if info, err := os.Stat(d); err != nil || info.Mode().Perm() != 0555 {
			t.Errorf("%s: mode %v (%v)", d, info.Mode().Perm(), err)
		}
	}
}

func TestRollbackRemovesOnlyWhatIsStillItsOwn(t *testing.T) {
	dst := t.TempDir()
	writeFiles(t, dst, "copy", "ours", "edited", "replaced")
	mkdirs(t, dst, "dir")
	entry := func(name string, dir bool) copied {
		path := filepath.Join(dst, name)
		return copied{src: "/src/" + name, dst: path, dir: dir, dstID: localID(path, false), bytes: 4}
	}
	ours, edited, replaced, dir := entry("ours", false), entry("edited", false), entry("replaced", false), entry("dir", true)
	edited.dstID.ctime-- // Another program wrote to it since the copy created it
	writeFiles(t, dst, "theirs", "replaced.new")
	if err := os.Rename(filepath.Join(dst, "replaced.new"), filepath.Join(dst, "replaced")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, filepath.Join(dst, "dir"), "theirs", "inside")                // Put in the copied directory
	approved := copied{src: "/src/approved", dst: filepath.Join(dst, "edited")} // Replaced: no dstID

	var p progressCounter
	c := &copier{ctx: context.Background(), prog: &p}
	c.rollback([][]copied{{dir, ours, edited, replaced, approved}})
	assertGone(t, filepath.Join(dst, "ours"))
	for _, name := range []string{"edited", "replaced", "dir/inside"} {
		if _, err := os.Stat(filepath.Join(dst, name)); err != nil {
			t.Errorf("%s removed: %v", name, err)
		}
	}
	if len(c.errs) != 1 || !strings.Contains(c.errs[0].Error(), "directory not empty") {
		t.Errorf("errors %q", c.errs)
	}
	if p.bytes.Load() != -4 || p.files.Load() != -1 {
		t.Errorf("progress taken back: %d bytes, %d files", p.bytes.Load(), p.files.Load())
	}
}

// A failed flush keeps every source and removes the copies the move created, but not an
// approved overwrite, which would leave neither the old file nor the new one.
func TestFailedFlushKeepsTheSources(t *testing.T) {
	simulateCrossDevice(t)
	old := syncFS
	syncFS = func(*os.File) error { return syscall.EIO }
	t.Cleanup(func() { syncFS = old })
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "f", "g")
	writeFiles(t, dst, "old", "f")

	err := transferAll([]file{fileNamed(t, src, "f"), fileNamed(t, src, "g")}, dst, true)
	if lines := errorLines(err); len(lines) != 1 || !strings.Contains(lines[0], "flushing the copies") {
		t.Fatalf("error lines %q", lines)
	}
	if got := readFile(t, filepath.Join(dst, "f")); got != "new" {
		t.Errorf("approved overwrite: dst/f is %q", got)
	}
	assertGone(t, filepath.Join(dst, "g"))
	for _, name := range []string{"f", "g"} {
		if got := readFile(t, filepath.Join(src, name)); got != "new" {
			t.Errorf("source %s: %q", name, got)
		}
	}
}

// Moves across filesystems flush once per batch, before any source goes.
func TestMovesFlushOncePerBatch(t *testing.T) {
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "f", "g", "h")
	old := syncFS
	flushes := 0
	syncFS = func(dir *os.File) error {
		flushes++
		if _, err := os.Stat(filepath.Join(src, "f")); err != nil {
			t.Error("a source was removed before the flush")
		}
		return old(dir)
	}
	t.Cleanup(func() { syncFS = old })

	if err := transferAll([]file{fileNamed(t, src, "f"), fileNamed(t, src, "g"), fileNamed(t, src, "h")}, dst, true); err != nil {
		t.Fatal(err)
	}
	if flushes != 1 {
		t.Errorf("%d flushes", flushes)
	}
	assertGone(t, filepath.Join(src, "f"))
}

func TestMakeDirRefuses(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "file", "other")
	mkdirs(t, dir, "d")
	if _, err := makeDir(filepath.Join(dir, "file"), target{replace: true}); err == nil || err.Error() != "destination is a file, not a directory" {
		t.Errorf("onto a file: %v", err)
	}
	other := localID(filepath.Join(dir, "other"), false)
	if _, err := makeDir(filepath.Join(dir, "d"), target{replace: true, id: other}); !errors.Is(err, errDestChanged) {
		t.Errorf("onto a directory that is not the one planned: %v", err)
	}
	if _, err := makeDir(filepath.Join(dir, "d"), target{}); !errors.Is(err, errAppeared) {
		t.Errorf("clean onto a directory: %v", err)
	}
	if created, err := makeDir(filepath.Join(dir, "d"), target{replace: true, id: localID(filepath.Join(dir, "d"), false)}); err != nil || created {
		t.Errorf("merge: created %v, %v", created, err)
	}
}

func TestFreeBytes(t *testing.T) {
	for _, c := range []struct {
		sf   unix.Statfs_t
		want int64
	}{
		{unix.Statfs_t{Blocks: 100, Bsize: 4096, Frsize: 1024, Bavail: 10}, 10240}, // Fragments count
		{unix.Statfs_t{Blocks: 100, Bsize: 4096, Bavail: 10}, 40960},               // No f_frsize
		{unix.Statfs_t{Bsize: 4096, Frsize: 4096, Bavail: 10}, -1},                 // No size: unknown
		{unix.Statfs_t{Blocks: 1, Frsize: 4096, Bavail: math.MaxUint64}, math.MaxInt64},
	} {
		if got := freeBytes(&c.sf); got != c.want {
			t.Errorf("freeBytes(%+v) = %d, want %d", c.sf, got, c.want)
		}
	}
}

// Jobs begin and end while Twin quits: every one is cancelled, and stop waits for those
// that were running.
func TestJobSetStopWhileJobsBegin(t *testing.T) {
	s := newJobSet()
	var wg sync.WaitGroup
	for range 50 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, end := s.begin()
			<-ctx.Done()
			end()
		}()
	}
	if !s.stop(time.Minute) {
		t.Error("stop did not wait for the jobs")
	}
	wg.Wait()
}

// Found by the safety audit: a copy removed or replaced at the destination before the end
// of the batch must not take its source with it.
func TestMoveKeepsTheSourceOfACopyGoneBeforeTheEnd(t *testing.T) {
	simulateCrossDevice(t)
	for _, replaced := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		writeFiles(t, src, "new", "a", "b")
		hook := &onCurrent{name: "b", f: func() {
			path := filepath.Join(dst, "a")
			if replaced { // Another program saves its own a
				writeFiles(t, dst, "theirs", "a.new")
				if err := os.Rename(path+".new", path); err != nil {
					t.Fatal(err)
				}
			} else if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}}
		err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "a"), fileNamed(t, src, "b")), dst, true, hook)
		if lines := errorLines(err); len(lines) != 1 || lines[0] != "a: the copy at the destination changed or is gone; the source was kept" {
			t.Fatalf("replaced %v: error lines %q", replaced, lines)
		}
		if got := readFile(t, filepath.Join(src, "a")); got != "new" {
			t.Errorf("replaced %v: source a: %q", replaced, got)
		}
		assertGone(t, filepath.Join(src, "b"))
	}
}

// The same, on a real other filesystem.
func TestMoveAcrossRealDevicesKeepsTheSourceOfACopyGone(t *testing.T) {
	dst := xdevDir(t)
	src := t.TempDir()
	writeFiles(t, src, "new", "a", "b")
	hook := &onCurrent{name: "b", f: func() {
		if err := os.Remove(filepath.Join(dst, "a")); err != nil {
			t.Fatal(err)
		}
	}}
	err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "a"), fileNamed(t, src, "b")), dst, true, hook)
	if err == nil || readFile(t, filepath.Join(src, "a")) != "new" {
		t.Fatalf("source a removed with its copy gone (%v)", err)
	}
}

// onCurrent is a progress that calls f once, when the batch first names the entry name
// as current.
type onCurrent struct {
	noProgress
	name   string
	f      func()
	called bool
}

func (h *onCurrent) current(name string) {
	if name == h.name && !h.called {
		h.called = true
		h.f()
	}
}

// A copy whose fsync fails is that item's failure: rolled back, its source kept.
func TestMoveFsyncsEachCopy(t *testing.T) {
	simulateCrossDevice(t)
	old := syncFile
	syncFile = func(f *os.File) error {
		if strings.Contains(readFile(t, f.Name()), "bad") {
			return syscall.EIO
		}
		return old(f)
	}
	t.Cleanup(func() { syncFile = old })
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "dir")
	writeFiles(t, filepath.Join(src, "dir"), "good", "a")
	writeFiles(t, filepath.Join(src, "dir"), "bad", "b")
	writeFiles(t, src, "good", "c")

	err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "dir"), fileNamed(t, src, "c")), dst, true, noProgress{})
	lines := errorLines(err)
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "dir/b: ") || !strings.Contains(lines[0], "input/output error") {
		t.Fatalf("error lines %q", lines)
	}
	assertGone(t, filepath.Join(dst, "dir"))
	for _, name := range []string{"dir/a", "dir/b"} {
		if _, err := os.Stat(filepath.Join(src, name)); err != nil {
			t.Errorf("source %s: %v", name, err)
		}
	}
	if readFile(t, filepath.Join(dst, "c")) != "good" {
		t.Error("c not moved")
	}
	assertGone(t, filepath.Join(src, "c"))
	assertNoTemporaryFiles(t, dst)
}

// The flush at the end syncs a descriptor of the destination opened before the first
// copy into it.
func TestFlushUsesADescriptorOpenedBeforeTheCopies(t *testing.T) {
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "f", "g")
	var opened []string
	oldFile := syncFile
	syncFile = func(f *os.File) error {
		// While the first file is copied, the destination is open already.
		if opened == nil {
			opened = []string{}
			entries, _ := os.ReadDir("/proc/self/fd")
			for _, e := range entries {
				if target, err := os.Readlink(filepath.Join("/proc/self/fd", e.Name())); err == nil && target == dst {
					opened = append(opened, target)
				}
			}
		}
		return oldFile(f)
	}
	t.Cleanup(func() { syncFile = oldFile })
	old := syncFS
	var flushed []string
	syncFS = func(dir *os.File) error {
		flushed = append(flushed, dir.Name())
		return old(dir)
	}
	t.Cleanup(func() { syncFS = old })

	if err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "f"), fileNamed(t, src, "g")), dst, true, noProgress{}); err != nil {
		t.Fatal(err)
	}
	if len(opened) == 0 || !slices.Equal(flushed, []string{dst}) {
		t.Fatalf("open before the copy: %q; flushed %q", opened, flushed)
	}
}

// Found by the final audit: hard links inside a tree moved across filesystems were kept,
// since removing one name changes the change time of the other.
func TestMoveAcrossDevicesRemovesHardLinkedSources(t *testing.T) {
	simulateCrossDevice(t)
	testMoveHardLinks(t, t.TempDir())
}

func TestMoveAcrossRealDevicesRemovesHardLinkedSources(t *testing.T) {
	testMoveHardLinks(t, xdevDir(t))
}

func testMoveHardLinks(t *testing.T, dst string) {
	t.Helper()
	src := t.TempDir()
	mkdirs(t, src, "T/sub")
	writeFiles(t, filepath.Join(src, "T"), "data", "f")
	if err := os.Link(filepath.Join(src, "T", "f"), filepath.Join(src, "T", "sub", "hl")); err != nil {
		t.Fatal(err)
	}
	if err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "T")), dst, true, noProgress{}); err != nil {
		t.Fatal(err)
	}
	assertGone(t, filepath.Join(src, "T"))
	for _, name := range []string{"T/f", "T/sub/hl"} {
		if got := readFile(t, filepath.Join(dst, name)); got != "data" {
			t.Errorf("%s: %q", name, got)
		}
	}
}

func TestSourceStateMatches(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "data", "f")
	path := filepath.Join(dir, "f")
	s := sourceOf(t, path)
	otherCtime := s
	otherCtime.id.ctime--
	otherInode := s
	otherInode.id.ino++
	near, far, bigger := s, s, s
	near.mtime = s.mtime.Add(-time.Second)
	far.mtime = s.mtime.Add(-3 * time.Second)
	bigger.size++
	for _, c := range []struct {
		what            string
		s               sourceState
		loose, linkGone bool
		want            bool
	}{
		{"same", s, false, false, true},
		{"ctime moved by a removed hard link", otherCtime, false, true, true},
		{"ctime moved otherwise", otherCtime, false, false, false},
		{"another inode, even with a link removed", otherInode, false, true, false},
		{"inode renumbered on FAT", otherInode, true, false, true},
		{"FAT time rounded", near, true, false, true},
		{"FAT time beyond rounding", far, true, false, false},
		{"FAT size changed", bigger, true, false, false},
		{"mtime off, strict", near, false, false, false},
	} {
		if got := c.s.matches(path, c.loose, c.linkGone); got != c.want {
			t.Errorf("%s: %v, want %v", c.what, got, c.want)
		}
	}
}

// fatAt makes every path under root read as on a vfat filesystem.
func fatAt(t *testing.T, root string) {
	t.Helper()
	old := fsType
	fsType = func(path string) (int64, error) {
		if strings.HasPrefix(path, root) {
			return 0x4d44, nil
		}
		return old(path)
	}
	t.Cleanup(func() { fsType = old })
}

// Found by the final audit: on a USB stick (vfat, exfat) a copy gets a new inode number
// once the kernel forgets it, which must not keep its source; a copy really replaced still
// does.
func TestMoveToFATTrustsSizeAndTime(t *testing.T) {
	simulateCrossDevice(t)
	for _, replaced := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		fatAt(t, dst)
		writeFiles(t, src, "new", "a", "b")
		hook := &onCurrent{name: "b", f: func() {
			// As the kernel shows dst/a once it has forgotten it: another inode, and the
			// time rounded to FAT's 2 s; or another program's file of another size.
			path := filepath.Join(dst, "a")
			info, err := os.Stat(path)
			if err != nil {
				t.Fatal(err)
			}
			content := "new"
			if replaced {
				content = "theirs"
			}
			writeFiles(t, dst, content, "a.new")
			mtime := info.ModTime().Truncate(2 * time.Second)
			if err := os.Chtimes(path+".new", mtime, mtime); err != nil {
				t.Fatal(err)
			}
			if err := os.Rename(path+".new", path); err != nil {
				t.Fatal(err)
			}
		}}
		err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "a"), fileNamed(t, src, "b")), dst, true, hook)
		if replaced {
			if lines := errorLines(err); len(lines) != 1 || !strings.HasPrefix(lines[0], "a: the copy at the destination changed") {
				t.Fatalf("replaced: error lines %q", lines)
			}
			if readFile(t, filepath.Join(src, "a")) != "new" {
				t.Error("replaced: source removed")
			}
			continue
		}
		if err != nil {
			t.Fatalf("renumbered: %v", err)
		}
		assertGone(t, filepath.Join(src, "a"))
	}
}

// Moving off a USB stick: a source renumbered by the kernel while the batch ran still goes.
func TestMoveFromFATTrustsSizeAndTime(t *testing.T) {
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	fatAt(t, src)
	writeFiles(t, src, "new", "a", "b")
	hook := &onCurrent{name: "b", f: func() {
		path := filepath.Join(src, "a") // Another inode, same size and time
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		writeFiles(t, src, "new", "a.new")
		if err := os.Chtimes(path+".new", info.ModTime(), info.ModTime()); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(path+".new", path); err != nil {
			t.Fatal(err)
		}
	}}
	if err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "a"), fileNamed(t, src, "b")), dst, true, hook); err != nil {
		t.Fatal(err)
	}
	assertGone(t, filepath.Join(src, "a"))
}
