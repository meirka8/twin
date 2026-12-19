package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

// openTopT opens dir as the top of a walk, closed when the test ends.
func openTopT(t *testing.T, dir string) *dirHandle {
	t.Helper()
	d, _, err := openTop(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(d.close)
	return d
}

// topNode is the folder dir as the top of a walk, as a journal records it.
func topNode(t *testing.T, dir string) *dirNode {
	t.Helper()
	return &dirNode{name: dir, key: statxKey(statxOf(t, dir))}
}

// childNode is the folder name of parent, as a journal records it.
func childNode(t *testing.T, parent *dirNode, name string) *dirNode {
	t.Helper()
	return &dirNode{parent: parent, name: name, key: statxKey(statxOf(t, filepath.Join(parent.path(), name)))}
}

// onFiles calls f once the batch has done n files.
type onFiles struct {
	noProgress
	n, done int64
	f       func()
}

func (p *onFiles) addFiles(n int64) {
	before := p.done
	p.done += n
	if before < p.n && p.done >= p.n {
		p.f()
	}
}

// swapForLink renames the folder at path aside (to path.real) and puts a symlink to
// target in its place, as another user who may write to its parent could.
func swapForLink(t *testing.T, path, target string) {
	t.Helper()
	if err := os.Rename(path, path+".real"); err != nil {
		t.Fatal(err)
	}
	symlink(t, target, path)
}

// victimDir makes a folder outside the trees with the files names, "victim" in each.
func victimDir(t *testing.T, names ...string) string {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, "victim", names...)
	return dir
}

// assertVictim fails unless dir holds exactly the files names, each still "victim".
func assertVictim(t *testing.T, dir string, names ...string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != len(names) {
		t.Fatalf("%s: %d entries, want %d (%v)", dir, len(entries), len(names), err)
	}
	for _, n := range names {
		if got := readFile(t, filepath.Join(dir, n)); got != "victim" {
			t.Fatalf("%s: %q", n, got)
		}
	}
}

func TestDirOpenerRefusesASwappedFolder(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a/b/c", "other")
	top := topNode(t, root)
	a := childNode(t, top, "a")
	b := childNode(t, a, "b")
	c := childNode(t, b, "c")
	var o dirOpener
	defer o.close()
	for _, n := range []*dirNode{c, b, c, a} { // Back and forth along the chain
		d, err := o.reopen(n)
		if err != nil || d.node != n || d.path() != n.path() {
			t.Fatalf("%s: %v", n.path(), err)
		}
	}
	if len(o.open) != 2 {
		t.Errorf("%d folders held open after reopening a, want 2", len(o.open))
	}

	// b swapped for a symlink to a folder like it: never gone through.
	other := filepath.Join(root, "other")
	mkdirs(t, other, "c")
	swapForLink(t, filepath.Join(root, "a", "b"), other)
	if _, err := o.reopen(c); !errors.Is(err, errFolderReplaced) {
		t.Errorf("through a link: %v", err)
	}
	// b swapped for another folder: refused too.
	if err := os.Remove(filepath.Join(root, "a", "b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(other, filepath.Join(root, "a", "b")); err != nil {
		t.Fatal(err)
	}
	if _, err := o.reopen(c); !errors.Is(err, errFolderReplaced) {
		t.Errorf("another folder: %v", err)
	}
	// The top is the user's: reached by its path, but still checked.
	if _, err := o.reopen(&dirNode{name: root, key: fileKey{}}); !errors.Is(err, errFolderReplaced) {
		t.Errorf("another top: %v", err)
	}
}

// The bug the safety-auditor found, made deterministic: once a move across filesystems has
// copied everything, a folder of the source is swapped for a symlink to a folder outside
// with files of the same names. The sources in it are kept, and nothing outside is removed.
func TestMoveAcrossDevicesKeepsTheSourcesOfASwappedFolder(t *testing.T) {
	simulateCrossDevice(t)
	victim := victimDir(t, "f00", "f01")
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "item/sub")
	writeFiles(t, filepath.Join(src, "item", "sub"), "tree", "f00", "f01")
	sub := filepath.Join(src, "item", "sub")
	prog := &onFiles{n: 2, f: func() { swapForLink(t, sub, victim) }}

	err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "item")), dst, true, copyOptions{}, prog)
	lines := errorLines(err)
	if len(lines) != 3 || !strings.Contains(lines[0], "f01: its folder changed since it was copied") ||
		!strings.Contains(lines[1], "f00: its folder changed since it was copied") ||
		!strings.Contains(lines[2], "it was replaced since it was copied") {
		t.Fatalf("error lines %q", lines)
	}
	assertVictim(t, victim, "f00", "f01")
	for _, n := range []string{"f00", "f01"} {
		if readFile(t, filepath.Join(sub+".real", n)) != "tree" || readFile(t, filepath.Join(dst, "item", "sub", n)) != "tree" {
			t.Errorf("%s: source or copy lost", n)
		}
	}
}

// Writes go into the folders the copy made, held open: a destination folder swapped for a
// symlink while the copy fills it never sends a file through the link.
func TestCopyNeverWritesThroughASwappedDestinationFolder(t *testing.T) {
	victim := victimDir(t)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "item/a", "item/b")
	writeFiles(t, filepath.Join(src, "item", "a"), "1", "f1")
	writeFiles(t, filepath.Join(src, "item", "b"), "2", "f2")
	hook := &onCurrent{name: filepath.Join("item", "a", "f1"), f: func() { swapForLink(t, filepath.Join(dst, "item"), victim) }}

	if err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "item")), dst, false, copyOptions{}, hook); err != nil {
		t.Fatal(err)
	}
	assertVictim(t, victim)
	if readFile(t, filepath.Join(dst, "item.real", "a", "f1")) != "1" || readFile(t, filepath.Join(dst, "item.real", "b", "f2")) != "2" {
		t.Error("the copy did not go into the folder it made")
	}
}

// A rollback removes a copy only through its folder as the copy made it: one swapped for a
// symlink since is left, and said so, and nothing outside is removed.
func TestRollbackNeverRemovesThroughASwappedFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads anything")
	}
	simulateCrossDevice(t)
	victim := victimDir(t, "f1")
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "item/a")
	writeFiles(t, filepath.Join(src, "item", "a"), "tree", "f1")
	writeFiles(t, filepath.Join(src, "item"), "secret", "z")
	if err := os.Chmod(filepath.Join(src, "item", "z"), 0); err != nil { // Fails the item, after a/f1
		t.Fatal(err)
	}
	prog := &onFiles{n: 1, f: func() { swapForLink(t, filepath.Join(dst, "item", "a"), victim) }}

	err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "item")), dst, true, copyOptions{}, prog)
	if err == nil || !strings.Contains(err.Error(), "partial copy "+filepath.Join(dst, "item", "a", "f1")+" is left") ||
		!strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("error %v", err)
	}
	assertVictim(t, victim, "f1")
	if readFile(t, filepath.Join(src, "item", "a", "f1")) != "tree" {
		t.Error("source lost")
	}
}

// Undo moves items back only into the folder they left: one put at its path since is
// refused before anything moves.
func TestTransferIntoRefusesAnotherFolder(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "x", "f")
	other := localID(src, true)
	_, err := transferBatchInto(context.Background(), cleanBatch(fileNamed(t, src, "f")), dst, other, true, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "is not the folder it was any more") {
		t.Fatalf("error %v", err)
	}
	if readFile(t, filepath.Join(src, "f")) != "x" {
		t.Error("moved")
	}
	assertGone(t, filepath.Join(dst, "f"))
}

// A folder the batch writes into is never copied, in any mode: a destination inside the
// source (a bind mount, see TestRealMountsUnderUnshare) would otherwise be copied into
// itself until the descriptors run out.
func TestCopyRefusesAFolderItWritesInto(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	into := openTopT(t, dst)
	c := newCopier()
	c.wrote(into)
	if err := c.copyDir(nil, src, openTopT(t, dst), statxOf(t, dst), into, "x", "x", target{}); !errors.Is(err, errFolderAgain) {
		t.Errorf("copy of the destination into itself: %v", err)
	}
	assertGone(t, filepath.Join(dst, "x"))
}

// A directory makeDir made but could not open (too many open files, or swapped) is not
// left behind, unless what is there is not the one it made any more.
func TestMakeDirRemovesWhatItCouldNotOpen(t *testing.T) {
	dir := t.TempDir()
	d := openTopT(t, dir)
	old := openMade
	t.Cleanup(func() { openMade = old })
	openMade = func(*dirHandle, string, *unix.Statx_t) (*dirHandle, *unix.Statx_t, error) {
		return nil, nil, &os.PathError{Op: "open", Path: "x", Err: unix.EMFILE}
	}
	if _, _, err := makeDir(d, "x", target{}); !errors.Is(err, unix.EMFILE) {
		t.Fatalf("err %v", err)
	}
	assertGone(t, filepath.Join(dir, "x"))

	// Swapped for another directory meanwhile: that one stays. The other directory exists
	// before the swap, so it cannot get the removed one's inode number back.
	mkdirs(t, dir, "other")
	openMade = func(dst *dirHandle, name string, made *unix.Statx_t) (*dirHandle, *unix.Statx_t, error) {
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(dir, "other"), filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
		return old(dst, name, made)
	}
	if _, _, err := makeDir(d, "y", target{}); !errors.Is(err, errDestChanged) {
		t.Fatalf("err %v", err)
	}
	if info, err := os.Stat(filepath.Join(dir, "y")); err != nil || !info.IsDir() {
		t.Errorf("the other directory was removed: %v", err)
	}
}

// The temporary file of a copy swapped by another user who may write to the destination
// folder is never taken for the copy: a move keeps its source, and the other user's file
// is left where it is.
func TestMoveRefusesATemporaryFileSwappedAtTheDestination(t *testing.T) {
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "mine", "f")
	old := syncFile
	t.Cleanup(func() { syncFile = old })
	var tmp string
	syncFile = func(f *os.File) error {
		tmp = f.Name()
		writeFiles(t, dst, "theirs", "planted")
		if err := os.Rename(filepath.Join(dst, "planted"), tmp); err != nil {
			t.Fatal(err)
		}
		return old(f)
	}
	err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "f")), dst, true, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "f was replaced at the destination by another program") {
		t.Fatalf("err %v", err)
	}
	if readFile(t, filepath.Join(src, "f")) != "mine" {
		t.Error("source lost")
	}
	assertGone(t, filepath.Join(dst, "f"))
	if readFile(t, tmp) != "theirs" {
		t.Error("the other user's file was removed")
	}
}

// What a copy reads is what it looked at: a file replaced, or swapped for a symlink to a
// file outside, between the look (statx) and the open is refused, and nothing of it is
// left at the destination.
func TestCopyEntryRefusesASourceSwappedBeforeItIsOpened(t *testing.T) {
	victim := victimDir(t, "v")
	for _, swap := range []struct {
		name string
		do   func(path string)
	}{
		{"another file", func(path string) {
			writeFiles(t, filepath.Dir(path), "other", "new")
			if err := os.Rename(filepath.Join(filepath.Dir(path), "new"), path); err != nil {
				t.Fatal(err)
			}
		}},
		{"a link outside", func(path string) {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
			symlink(t, filepath.Join(victim, "v"), path)
		}},
	} {
		src, dst := t.TempDir(), t.TempDir()
		mkdirs(t, src, "item")
		writeFiles(t, filepath.Join(src, "item"), "tree", "f")
		f := filepath.Join(src, "item", "f")
		hook := &onCurrent{name: filepath.Join("item", "f"), f: func() { swap.do(f) }}
		err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "item")), dst, false, copyOptions{}, hook)
		if !errors.Is(err, errSourceChanged) {
			t.Errorf("%s: %v", swap.name, err)
		}
		assertGone(t, filepath.Join(dst, "item", "f"))
		assertNoTemporaryFiles(t, filepath.Join(dst, "item"))
	}
	assertVictim(t, victim, "v")
}

// A tree deeper than any limit of open files allows at two descriptors a folder still
// goes through: past fdDepth a walk keeps the folders above closed (descend). Run in a
// child process whose limit is lowered to 64 once it runs (the Go runtime raises the soft
// limit to the hard one only as it starts), and put back for the cleanup of its temporary
// folders, which os.RemoveAll could not remove with 64.
func TestDeepTreeUnderALowLimitOfOpenFiles(t *testing.T) {
	const depth = 300
	if os.Getenv("TWIN_LOW_NOFILE") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestDeepTreeUnderALowLimitOfOpenFiles$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), "TWIN_LOW_NOFILE=1")
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS") {
			t.Fatalf("in the child: %v\n%s", err, out)
		}
		return
	}
	src, dst, moved := t.TempDir(), t.TempDir(), t.TempDir()
	var was unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &was); err != nil {
		t.Fatal(err)
	}
	low := unix.Rlimit{Cur: 64, Max: was.Max}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &low); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Setrlimit(unix.RLIMIT_NOFILE, &was) }) // Runs before the TempDir ones
	deep := src
	for i := range depth {
		deep = filepath.Join(deep, "d")
		if err := os.Mkdir(deep, 0755); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, deep, fmt.Sprint(i), "f")
	}
	if n := treeSize(context.Background(), filepath.Join(src, "d")); n.files != depth {
		t.Errorf("treeSize: %+v", n)
	}
	if n := followedSize(context.Background(), filepath.Join(src, "d")); n.files != depth {
		t.Errorf("followedSize: %+v", n)
	}
	bottom := func(root string) string {
		return filepath.Join(root, strings.Repeat("d/", depth), "f")
	}

	if err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "d")), dst, false, copyOptions{}, noProgress{}); err != nil {
		t.Fatalf("copy: %v", err)
	}
	if readFile(t, bottom(dst)) != fmt.Sprint(depth-1) {
		t.Fatal("copy: the bottom is not there")
	}

	simulateCrossDevice(t)
	if err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "d")), moved, true, copyOptions{}, noProgress{}); err != nil {
		t.Fatalf("move across devices: %v", err)
	}
	if readFile(t, bottom(moved)) != fmt.Sprint(depth-1) {
		t.Fatal("move: the bottom is not there")
	}
	assertGone(t, filepath.Join(src, "d"))
}
