package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// The [copy] settings: symlinks = "follow", preserve_owner and verify.

var (
	follow       = copyOptions{follow: true}
	verifyOn     = copyOptions{verify: true}
	keepOwnerOpt = copyOptions{preserveOwner: true}
)

// transferWith copies or moves the clean batch of files into dst with opts.
func transferWith(t *testing.T, opts copyOptions, dst string, move bool, files ...file) error {
	t.Helper()
	_, err := transferBatch(context.Background(), cleanBatch(files...), dst, move, opts, noProgress{})
	return err
}

// symlink makes a symlink at path to target.
func symlink(t *testing.T, target, path string) {
	t.Helper()
	if err := os.Symlink(target, path); err != nil {
		t.Fatal(err)
	}
}

// isLink reports whether path is a symlink.
func isLink(t *testing.T, path string) bool {
	t.Helper()
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	return info.Mode()&fs.ModeSymlink != 0
}

// hasLine fails the test unless one of err's lines contains want.
func hasLine(t *testing.T, err error, want string) {
	t.Helper()
	if !slices.ContainsFunc(errorLines(err), func(l string) bool { return strings.Contains(l, want) }) {
		t.Errorf("no line with %q in:\n%v", want, err)
	}
}

// followTree makes, under root: a directory "d" with a file, a link to a file outside it,
// a link to a directory outside it (holding "inner") and a relative link inside it.
func followTree(t *testing.T, root string) {
	t.Helper()
	mkdirs(t, root, "d", "out/sub")
	writeFiles(t, filepath.Join(root, "d"), "own", "f")
	writeFiles(t, filepath.Join(root, "out"), "target", "t")
	writeFiles(t, filepath.Join(root, "out", "sub"), "inner", "i")
	symlink(t, filepath.Join(root, "out", "t"), filepath.Join(root, "d", "tl"))
	symlink(t, "../out/sub", filepath.Join(root, "d", "sl"))
	symlink(t, "f", filepath.Join(root, "d", "fl"))
}

func TestFollowCopiesWhatLinksLeadTo(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	followTree(t, src)
	symlink(t, filepath.Join(src, "out"), filepath.Join(src, "top")) // An item that is a link

	if err := transferWith(t, follow, dst, false, fileNamed(t, src, "d"), fileNamed(t, src, "top")); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		"d/f": "own", "d/tl": "target", "d/sl/i": "inner", "d/fl": "own", "top/t": "target", "top/sub/i": "inner",
	} {
		p := filepath.Join(dst, path)
		if isLink(t, p) || readFile(t, p) != want {
			t.Errorf("%s: not a copy of %q", path, want)
		}
	}
	if isLink(t, filepath.Join(dst, "d", "sl")) || isLink(t, filepath.Join(dst, "top")) {
		t.Error("a directory link was copied as a link")
	}

	// The default copies the links themselves.
	dst2 := t.TempDir()
	if err := transferWith(t, copyOptions{}, dst2, false, fileNamed(t, src, "d")); err != nil {
		t.Fatal(err)
	}
	if !isLink(t, filepath.Join(dst2, "d", "sl")) || !isLink(t, filepath.Join(dst2, "d", "tl")) {
		t.Error("link mode followed a link")
	}
}

// Loops end, each reported once by name, and the rest is copied.
func TestFollowStopsAtLoops(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "d/a", "d/b")
	writeFiles(t, filepath.Join(src, "d"), "x", "f")
	symlink(t, "self", filepath.Join(src, "d", "self")) // ELOOP
	symlink(t, "..", filepath.Join(src, "d", "up"))     // The folder holding the item
	symlink(t, ".", filepath.Join(src, "d", "here"))    // The item itself
	symlink(t, "../b", filepath.Join(src, "d", "a", "tob"))
	symlink(t, "../a", filepath.Join(src, "d", "b", "toa")) // a → b → a

	err := transferWith(t, follow, dst, false, fileNamed(t, src, "d"))
	hasLine(t, err, "d/self is a symlink loop; skipped")
	hasLine(t, err, "d/up points to a folder that holds it")
	hasLine(t, err, "d/here points to a folder that holds it")
	hasLine(t, err, "d/a/tob/toa points to a folder that holds it") // a, then b through tob, then a again
	hasLine(t, err, "d/b/toa/tob points to a folder that holds it")
	if n := len(errorLines(err)); n != 5 {
		t.Errorf("%d lines: %v", n, err)
	}
	if readFile(t, filepath.Join(dst, "d", "f")) != "x" {
		t.Error("the rest was not copied")
	}
	if _, err := os.Stat(filepath.Join(dst, "d", "a", "tob")); err != nil {
		t.Errorf("a/tob, the first visit of b: %v", err)
	}
	assertNoTemporaryFiles(t, dst)

	// Measuring ends too, and counts each file once per path the copy takes.
	if n := followedSize(context.Background(), filepath.Join(src, "d")); n.files != 1 {
		t.Errorf("followedSize %+v", n)
	}
}

// A link to a folder holding the destination, or to the copy being made, is not followed.
func TestFollowNeverCopiesIntoItself(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "src/d", "dst")
	writeFiles(t, filepath.Join(root, "src", "d"), "x", "f")
	symlink(t, root, filepath.Join(root, "src", "d", "root"))
	symlink(t, filepath.Join(root, "dst"), filepath.Join(root, "src", "d", "dst"))
	symlink(t, filepath.Join(root, "dst", "d"), filepath.Join(root, "src", "d", "copy")) // The copy, once made

	err := transferWith(t, follow, filepath.Join(root, "dst"), false, fileNamed(t, filepath.Join(root, "src"), "d"))
	hasLine(t, err, "d/root points to a folder that holds") // It holds the link too
	hasLine(t, err, "d/dst points to a folder that holds the destination")
	hasLine(t, err, "d/copy points into the copy being made")
	if readFile(t, filepath.Join(root, "dst", "d", "f")) != "x" {
		t.Error("the rest was not copied")
	}
}

// What cannot be followed is reported and skipped: a link to nothing, or to a folder on
// another mount inside a tree. The item itself may lead to another mount, as a mount point
// picked is copied.
func TestFollowSkipsDanglingLinksAndOtherMounts(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "d", "mnt")
	writeFiles(t, filepath.Join(src, "d"), "x", "f")
	writeFiles(t, filepath.Join(src, "mnt"), "on the drive", "m")
	symlink(t, "nowhere", filepath.Join(src, "d", "gone"))
	symlink(t, "../mnt", filepath.Join(src, "d", "drive"))
	symlink(t, "nowhere", filepath.Join(src, "gone"))
	symlink(t, "mnt", filepath.Join(src, "drive"))
	fakeMountPoints(t, filepath.Join(src, "mnt"))

	err := transferWith(t, follow, dst, false, fileNamed(t, src, "d"), fileNamed(t, src, "gone"), fileNamed(t, src, "drive"))
	hasLine(t, err, "d/gone is a symlink to nothing; skipped")
	hasLine(t, err, "d/drive points to a folder on another mount; skipped")
	hasLine(t, err, "gone is a symlink to nothing; skipped")
	if n := len(errorLines(err)); n != 3 {
		t.Errorf("%d lines: %v", n, err)
	}
	assertGone(t, filepath.Join(dst, "d", "gone"))
	assertGone(t, filepath.Join(dst, "d", "drive"))
	assertGone(t, filepath.Join(dst, "gone"))
	if readFile(t, filepath.Join(dst, "d", "f")) != "x" || readFile(t, filepath.Join(dst, "drive", "m")) != "on the drive" {
		t.Error("the rest was not copied")
	}
	if n := followedSize(context.Background(), filepath.Join(src, "d")); n.files != 1 {
		t.Errorf("followedSize counts what is skipped: %+v", n)
	}
}

// A move on one filesystem renames: the link itself moves, followed or not.
func TestFollowLeavesASameFilesystemMoveAlone(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	followTree(t, src)
	if err := transferWith(t, follow, dst, true, fileNamed(t, filepath.Join(src, "d"), "sl"), fileNamed(t, src, "d")); err != nil {
		t.Fatal(err)
	}
	if !isLink(t, filepath.Join(dst, "sl")) || !isLink(t, filepath.Join(dst, "d", "tl")) {
		t.Error("a link was replaced by a copy")
	}
}

// Across filesystems, a move copies what the links lead to and removes the links, never
// what they lead to; it is not undoable. A link it cannot follow keeps the item whole.
func TestFollowMoveAcrossDevices(t *testing.T) {
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	followTree(t, src)
	symlink(t, filepath.Join(src, "out"), filepath.Join(src, "top"))

	res, err := transferBatch(context.Background(), cleanBatch(fileNamed(t, src, "d"), fileNamed(t, src, "top")), dst, true, follow, noProgress{})
	if err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dst, "d", "sl", "i")) != "inner" || readFile(t, filepath.Join(dst, "top", "t")) != "target" {
		t.Fatal("not copied")
	}
	assertGone(t, filepath.Join(src, "d"))
	assertGone(t, filepath.Join(src, "top"))
	if readFile(t, filepath.Join(src, "out", "t")) != "target" || readFile(t, filepath.Join(src, "out", "sub", "i")) != "inner" {
		t.Fatal("what a link leads to was removed")
	}
	if len(res.placed) != 0 {
		t.Errorf("undoable: %+v", res.placed)
	}

	// A dangling link in the tree: rolled back, the source whole.
	symlink(t, "nowhere", filepath.Join(src, "out", "gone"))
	dst2 := t.TempDir()
	err = transferWith(t, follow, dst2, true, fileNamed(t, src, "out"))
	hasLine(t, err, "out/gone is a symlink to nothing; skipped")
	hasLine(t, err, "what was not is still in the source")
	assertGone(t, filepath.Join(dst2, "out"))
	if readFile(t, filepath.Join(src, "out", "sub", "i")) != "inner" || !isLink(t, filepath.Join(src, "out", "gone")) {
		t.Fatal("source not kept whole")
	}
}

// The link a move removes is the one copied: if it was changed meanwhile, it is kept.
func TestFollowMoveKeepsALinkChangedMeanwhile(t *testing.T) {
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "a", "t")
	writeFiles(t, src, "b", "u")
	symlink(t, "t", filepath.Join(src, "l"))
	hook := onBytes(func() {
		_ = os.Remove(filepath.Join(src, "l"))
		_ = os.Symlink("u", filepath.Join(src, "l"))
	})
	_, err := transferBatch(context.Background(), cleanBatch(fileNamed(t, src, "l")), dst, true, follow, hook)
	hasLine(t, err, "changed while it was moved")
	if got, _ := os.Readlink(filepath.Join(src, "l")); got != "u" {
		t.Errorf("link now %q", got)
	}
	if readFile(t, filepath.Join(src, "t")) != "a" {
		t.Error("the target was removed")
	}
}

// The free-space check counts what the links lead to.
func TestFollowCountsTargetsForSpace(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "out")
	bigFile(t, filepath.Join(src, "out", "big"))
	symlink(t, "out", filepath.Join(src, "l"))
	fullDisk(t, copyChunk)
	if err := transferWith(t, copyOptions{}, dst, false, fileNamed(t, src, "l")); err != nil {
		t.Fatalf("a link alone: %v", err)
	}
	err := transferWith(t, follow, t.TempDir(), false, fileNamed(t, src, "l"))
	if err == nil || !strings.Contains(err.Error(), "does not have room") {
		t.Fatalf("follow: %v", err)
	}
}

// An unreadable file a link leads to fails that entry only.
func TestFollowUnreadableTarget(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads anything")
	}
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "d")
	writeFiles(t, src, "secret", "s")
	writeFiles(t, filepath.Join(src, "d"), "x", "f")
	if err := os.Chmod(filepath.Join(src, "s"), 0); err != nil {
		t.Fatal(err)
	}
	symlink(t, "../s", filepath.Join(src, "d", "sl"))
	err := transferWith(t, follow, dst, false, fileNamed(t, src, "d"))
	hasLine(t, err, "d/sl: open")
	if readFile(t, filepath.Join(dst, "d", "f")) != "x" {
		t.Error("the rest was not copied")
	}
	assertGone(t, filepath.Join(dst, "d", "sl"))
	assertNoTemporaryFiles(t, dst)
}

// recordingProgress keeps what a batch reports.
type recordingProgress struct {
	progressCounter
	mu    sync.Mutex
	names []string
	onCur func(string)
}

func (p *recordingProgress) current(name string) {
	p.mu.Lock()
	p.names = append(p.names, name)
	p.mu.Unlock()
	p.progressCounter.current(name)
	if p.onCur != nil {
		p.onCur(name)
	}
}

func TestVerifyPasses(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	bigFile(t, filepath.Join(src, "big"))
	writeFiles(t, src, "small", "s")
	var p recordingProgress
	_, err := transferBatch(context.Background(), cleanBatch(fileNamed(t, src, "big"), fileNamed(t, src, "s")), dst, false, verifyOn, &p)
	if err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dst, "s")) != "small" || len(readFile(t, filepath.Join(dst, "big"))) != 3*copyChunk {
		t.Fatal("not copied")
	}
	want := int64(2 * (3*copyChunk + 5))
	if p.totalBytes.Load() != want || p.bytes.Load() != want || p.files.Load() != 2 {
		t.Errorf("progress %d of %d bytes, %d files", p.bytes.Load(), p.totalBytes.Load(), p.files.Load())
	}
	if !slices.Contains(p.names, "big (verifying)") || !slices.Contains(p.names, "s (verifying)") {
		t.Errorf("names %q", p.names)
	}

	// A move on one filesystem renames, and counts as the totals say.
	var q progressCounter
	if _, err := transferBatch(context.Background(), cleanBatch(fileNamed(t, dst, "big")), t.TempDir(), true, verifyOn, &q); err != nil {
		t.Fatal(err)
	}
	if q.bytes.Load() != q.totalBytes.Load() || q.totalBytes.Load() != 2*3*copyChunk {
		t.Errorf("rename: %d of %d", q.bytes.Load(), q.totalBytes.Load())
	}
}

// corruptReadBack makes every copy read back with its first byte changed.
func corruptReadBack(t *testing.T) {
	t.Helper()
	old := readBack
	readBack = func(f *os.File) (io.Reader, error) {
		r, err := old(f)
		if err != nil {
			return nil, err
		}
		first := make([]byte, 1)
		if _, err := io.ReadFull(r, first); err != nil {
			return nil, err
		}
		return io.MultiReader(bytes.NewReader([]byte{first[0] ^ 1}), r), nil
	}
	t.Cleanup(func() { readBack = old })
}

// A copy that reads back wrong is removed: the destination stays as it was, a move keeps
// its source, and the progress is taken back.
func TestVerifyMismatch(t *testing.T) {
	corruptReadBack(t)
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "f")
	writeFiles(t, dst, "old", "f")
	var p progressCounter
	_, err := transferBatch(context.Background(), approveAll([]file{fileNamed(t, src, "f")}, dst), dst, false, verifyOn, &p)
	hasLine(t, err, "f: verify failed")
	if readFile(t, filepath.Join(dst, "f")) != "old" {
		t.Error("destination changed")
	}
	if p.bytes.Load() != 0 || p.files.Load() != 0 {
		t.Errorf("progress %d bytes, %d files", p.bytes.Load(), p.files.Load())
	}
	assertNoTemporaryFiles(t, dst)

	// Clean, in a directory, and moved across filesystems: nothing left, the source whole.
	simulateCrossDevice(t)
	mkdirs(t, src, "d")
	writeFiles(t, filepath.Join(src, "d"), "x", "a", "b")
	dst2 := t.TempDir()
	err = transferWith(t, verifyOn, dst2, true, fileNamed(t, src, "d"), fileNamed(t, src, "f"))
	hasLine(t, err, "d/a: verify failed")
	hasLine(t, err, "d/b: verify failed")
	hasLine(t, err, "f: verify failed")
	for _, p := range []string{"d/a", "d/b", "f"} {
		if _, err := os.Stat(filepath.Join(src, p)); err != nil {
			t.Errorf("source %s: %v", p, err)
		}
	}
	assertGone(t, filepath.Join(dst2, "d"))
	assertGone(t, filepath.Join(dst2, "f"))
	assertNoTemporaryFiles(t, dst2)
}

// Cancelled while reading back: the temporary file goes, and the destination stays.
func TestVerifyCancelled(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	bigFile(t, filepath.Join(src, "big"))
	writeFiles(t, dst, "old", "big")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p := &recordingProgress{onCur: func(name string) {
		if strings.HasSuffix(name, "(verifying)") {
			cancel()
		}
	}}
	_, err := transferBatch(ctx, approveAll([]file{fileNamed(t, src, "big")}, dst), dst, false, verifyOn, p)
	if !isCancel(err) {
		t.Fatalf("err %v", err)
	}
	if readFile(t, filepath.Join(dst, "big")) != "old" {
		t.Error("destination changed")
	}
	if p.bytes.Load() != 0 {
		t.Errorf("progress %d", p.bytes.Load())
	}
	assertNoTemporaryFiles(t, dst)
}

// A failure reading back fails the file, as a mismatch does.
func TestVerifyReadError(t *testing.T) {
	old := readBack
	readBack = func(*os.File) (io.Reader, error) { return nil, syscall.EIO }
	t.Cleanup(func() { readBack = old })
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "x", "f")
	err := transferWith(t, verifyOn, dst, false, fileNamed(t, src, "f"))
	hasLine(t, err, "f: reading back the copy to verify it")
	assertGone(t, filepath.Join(dst, "f"))
	assertNoTemporaryFiles(t, dst)
}

// someoneElses returns a regular file the test user can read but does not own, or skips.
func someoneElses(t *testing.T) string {
	t.Helper()
	for _, p := range []string{"/etc/passwd", "/etc/hostname", "/etc/os-release"} {
		st, err := statx(p, true)
		if err == nil && int(st.Uid) != os.Geteuid() && statxMode(st.Mode).IsRegular() {
			if real, err := filepath.EvalSymlinks(p); err == nil {
				return real
			}
		}
	}
	t.Skip("no readable file owned by another user")
	return ""
}

// transferNotice copies or moves the clean batch of files into dst with opts, and returns
// the batch's notice with its error.
func transferNotice(t *testing.T, opts copyOptions, dst string, move bool, files ...file) (string, error) {
	t.Helper()
	res, err := transferBatch(context.Background(), cleanBatch(files...), dst, move, opts, noProgress{})
	return res.notice, err
}

// As a user, the owner of someone else's file cannot be kept: the copies are made, and a
// notice counts them; it is not an error.
func TestPreserveOwnerNotPermitted(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root may give a file away")
	}
	other := someoneElses(t)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "d")
	for _, n := range []string{"a", "b"} {
		symlink(t, other, filepath.Join(src, "d", n))
	}
	writeFiles(t, filepath.Join(src, "d"), "mine", "mine")
	notice, err := transferNotice(t, copyOptions{follow: true, preserveOwner: true}, dst, false, fileNamed(t, src, "d"))
	if err != nil || notice != "Owner not kept on 2 copies (not permitted); they were made, owned by you" {
		t.Fatalf("notice %q, err %v", notice, err)
	}
	if readFile(t, filepath.Join(dst, "d", "a")) != readFile(t, other) || readFile(t, filepath.Join(dst, "d", "mine")) != "mine" {
		t.Error("not copied")
	}
	// Off, nothing is said.
	if notice, err := transferNotice(t, follow, t.TempDir(), false, fileNamed(t, src, "d")); err != nil || notice != "" {
		t.Errorf("preserve_owner off: %q, %v", notice, err)
	}
}

// stubChown records the calls to lchownAt and fchown, by kind, and answers them with err.
func stubChown(t *testing.T, err error) *[]string {
	t.Helper()
	var calls []string
	oldL, oldF := lchownAt, fchown
	lchownAt = func(int, string, int, int) error {
		calls = append(calls, "link")
		return err
	}
	fchown = func(*os.File, int, int) error {
		calls = append(calls, "file")
		return err
	}
	t.Cleanup(func() { lchownAt, fchown = oldL, oldF })
	return &calls
}

// preserve_owner chowns what is not the source's already: a file through its open
// temporary file, a directory through its descriptor, a link relative to its folder
// (fchownat, never through the link). Another failure than EPERM is named.
func TestPreserveOwnerChownsEachKind(t *testing.T) {
	other := someoneElses(t)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "d")
	writeFiles(t, filepath.Join(src, "d"), "mine", "mine")
	symlink(t, other, filepath.Join(src, "d", "f"))
	symlink(t, "mine", filepath.Join(src, "d", "l"))

	calls := stubChown(t, syscall.EINVAL)
	// Links are copied as links: ours, as the folder and the file are.
	if notice, err := transferNotice(t, keepOwnerOpt, dst, false, fileNamed(t, src, "d")); err != nil || notice != "" || len(*calls) != 0 {
		t.Fatalf("calls %q, notice %q, err %v", *calls, notice, err)
	}

	notice, err := transferNotice(t, copyOptions{follow: true, preserveOwner: true}, t.TempDir(), false, fileNamed(t, src, "d"))
	if !slices.Equal(*calls, []string{"file", "file"}) { // f, then its group alone
		t.Errorf("calls %q", *calls)
	}
	if err != nil || notice != "Owner not kept on 1 copy (invalid argument); it was made, owned by you" {
		t.Errorf("notice %q, err %v", notice, err)
	}

	// A link of someone else's is chowned relative to its folder.
	*calls = nil
	if os.Geteuid() != 0 {
		var st unix.Statx_t
		st.Uid, st.Gid = 0, 0
		symlink(t, "x", filepath.Join(dst, "ln"))
		c := &copier{ctx: context.Background(), prog: noProgress{}, opts: keepOwnerOpt}
		if _, _, missed := c.keepLinkOwner(openTopT(t, dst), "ln", &st); !missed || !slices.Equal(*calls, []string{"link", "link"}) {
			t.Errorf("link: missed %v, calls %q", missed, *calls)
		}
	}

	// A chown that works on what is someone else's.
	ok := stubChown(t, nil)
	if notice, err := transferNotice(t, copyOptions{follow: true, preserveOwner: true}, t.TempDir(), false, fileNamed(t, src, "d")); err != nil || notice != "" {
		t.Errorf("chown permitted: %q, %v", notice, err)
	}
	if len(*ok) != 1 {
		t.Errorf("calls %q", *ok)
	}
}

// Copies a move rolled back are not counted in the notice.
func TestOwnerNoticeLeavesOutRolledBackCopies(t *testing.T) {
	other := someoneElses(t)
	simulateCrossDevice(t)
	stubChown(t, syscall.EPERM)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "d", "e")
	symlink(t, other, filepath.Join(src, "d", "a"))
	symlink(t, "nowhere", filepath.Join(src, "d", "z")) // Fails the item: rolled back
	symlink(t, other, filepath.Join(src, "e", "b"))
	notice, err := transferNotice(t, copyOptions{follow: true, preserveOwner: true}, dst, true, fileNamed(t, src, "d"), fileNamed(t, src, "e"))
	hasLine(t, err, "d/z is a symlink to nothing")
	if notice != "Owner not kept on 1 copy (not permitted); it was made, owned by you" {
		t.Errorf("notice %q", notice)
	}
	assertGone(t, filepath.Join(dst, "d"))
}

// The notice reaches the status bar, not the error log, and the job is done.
func TestOwnerNoticeThroughTheModel(t *testing.T) {
	other := someoneElses(t)
	stubChown(t, syscall.EPERM)
	src, dst := t.TempDir(), t.TempDir()
	symlink(t, other, filepath.Join(src, "l"))
	m := newTestModel(t, src, dst)
	c, actions, err := loadConfig(writeConfig(t, "[copy]\nsymlinks = \"follow\"\npreserve_owner = true\n"))
	if err != nil {
		t.Fatal(err)
	}
	m.setConfig(c, actions)
	// Not through send, which would run the notice's timer at once.
	job := transferJobTo(localFS{}, cleanBatch(fileNamed(t, src, "l")), localFS{}, dst, fileID{}, "", false, m.cfg.Copy.options())
	next, _ := m.Update(jobResult(t, m.startJob(job)))
	m = next.(model)
	if readFile(t, filepath.Join(dst, "l")) != readFile(t, other) {
		t.Fatal("not copied")
	}
	if len(m.errLog) != 0 || !strings.HasPrefix(m.notice, "Owner not kept on 1 copy (not permitted)") {
		t.Errorf("log %v, notice %q", m.errLog, m.notice)
	}
}

// A setgid folder copied with preserve_owner gets its source's group first, then its mode,
// setgid included.
func TestPreserveOwnerOnASetgidFolder(t *testing.T) {
	groups, err := os.Getgroups()
	if err != nil {
		t.Fatal(err)
	}
	gid := -1
	for _, g := range groups {
		if g != os.Getegid() {
			gid = g
			break
		}
	}
	if gid < 0 {
		t.Skip("the user is in no other group")
	}
	src := t.TempDir()
	mkdirs(t, src, "d")
	d := filepath.Join(src, "d")
	if err := os.Lchown(d, -1, gid); err != nil {
		t.Skipf("chgrp: %v", err)
	}
	if err := os.Chmod(d, 0750|os.ModeSetgid); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []copyOptions{keepOwnerOpt, {}} {
		out := t.TempDir()
		if notice, err := transferNotice(t, opts, out, false, fileNamed(t, src, "d")); err != nil || notice != "" {
			t.Fatalf("%+v: %q, %v", opts, notice, err)
		}
		st, err := statx(filepath.Join(out, "d"), false)
		if err != nil {
			t.Fatal(err)
		}
		kept := int(st.Gid) == gid && statxMode(st.Mode)&fs.ModeSetgid != 0
		if kept != opts.preserveOwner {
			t.Errorf("%+v: group %d, mode %v", opts, st.Gid, statxMode(st.Mode))
		}
	}
}

// setuid and setgid stay only on a copy with the source's owner and group.
func TestKeptMode(t *testing.T) {
	all := fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky | 0755
	for _, tt := range []struct {
		uid, gid bool
		want     fs.FileMode
	}{
		{true, true, all},
		{false, true, fs.ModeSetgid | fs.ModeSticky | 0755},
		{true, false, fs.ModeSetuid | fs.ModeSticky | 0755},
		{false, false, fs.ModeSticky | 0755},
	} {
		if got := keptMode(all, tt.uid, tt.gid); got != tt.want {
			t.Errorf("keptMode(%v, %v) = %v, want %v", tt.uid, tt.gid, got, tt.want)
		}
	}

	// The user's own setuid file keeps it; someone else's, copied as the user's, does not.
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "x", "own")
	if err := os.Chmod(filepath.Join(src, "own"), 0755|os.ModeSetuid); err != nil {
		t.Fatal(err)
	}
	if err := transferWith(t, copyOptions{}, dst, false, fileNamed(t, src, "own")); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(filepath.Join(dst, "own")); err != nil || info.Mode()&os.ModeSetuid == 0 {
		t.Errorf("own setuid file: %v, %v", info.Mode(), err)
	}
	if os.Geteuid() != 0 {
		var st unix.Statx_t
		st.Uid, st.Gid = uint32(os.Geteuid())+1, uint32(os.Getegid())
		uid, gid, _ := newCopier().keepLinkOwner(openTopT(t, dst), "own", &st)
		if uid || !gid {
			t.Errorf("keepOwner of another's: %v %v", uid, gid)
		}
	}
}

func TestCopyConfig(t *testing.T) {
	c, _, err := loadConfig(writeConfig(t, "[copy]\nsymlinks = \"follow\"\npreserve_owner = true\nverify = true\n"))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Copy.options(); got != (copyOptions{follow: true, preserveOwner: true, verify: true}) {
		t.Errorf("options %+v", got)
	}
	if c, _, err := loadConfig(writeConfig(t, "[copy]\nsymlinks = \"link\"\n")); err != nil || c.Copy.options() != (copyOptions{}) {
		t.Errorf("link: %+v, %v", c.Copy, err)
	}
	if c, _, err := loadConfig(writeConfig(t, "")); err != nil || c.Copy.options() != (copyOptions{}) {
		t.Errorf("default: %+v, %v", c.Copy, err)
	}
	for content, want := range map[string]string{
		"[copy]\nsymlinks = \"deref\"\n": `copy.symlinks: "deref" is not a choice`,
		"[copy]\nverify = \"yes\"\n":     "verify",
		"[copy]\npreserve_owner = 1\n":   "preserve_owner",
		"[copy]\nchecksum = true\n":      "unknown setting copy.checksum",
	} {
		if _, _, err := loadConfig(writeConfig(t, content)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v, want %q", content, err, want)
		}
	}
}

// F5 copies with the settings of the config as it is when the copy starts.
func TestCopyKeyTakesTheConfig(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "out")
	writeFiles(t, filepath.Join(src, "out"), "x", "f")
	symlink(t, "out", filepath.Join(src, "l"))
	symlink(t, "out", filepath.Join(src, "m"))

	m := newTestModel(t, src, dst)
	m = send(t, cursorTo(t, m, "l"), press(tea.KeyF5))
	if !isLink(t, filepath.Join(dst, "l")) {
		t.Error("the default followed the link")
	}
	path := writeConfig(t, "[copy]\nsymlinks = \"follow\"\n")
	c, actions, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m.setConfig(c, actions)
	m = send(t, cursorTo(t, m, "m"), press(tea.KeyF5))
	if isLink(t, filepath.Join(dst, "m")) || readFile(t, filepath.Join(dst, "m", "f")) != "x" {
		t.Error("follow was not applied")
	}
	if len(m.errLog) != 0 {
		t.Errorf("errors: %v", m.errLog)
	}
}

// With TWIN_XDEV_DIR: a real move across filesystems, following links and verifying.
func TestFollowAndVerifyAcrossRealDevices(t *testing.T) {
	dst := xdevDir(t)
	src := t.TempDir()
	followTree(t, src)
	bigFile(t, filepath.Join(src, "d", "big"))
	var p progressCounter
	_, err := transferBatch(context.Background(), cleanBatch(fileNamed(t, src, "d")), dst, true, copyOptions{follow: true, verify: true}, &p)
	if err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dst, "d", "sl", "i")) != "inner" || len(readFile(t, filepath.Join(dst, "d", "big"))) != 3*copyChunk {
		t.Fatal("not copied")
	}
	assertGone(t, filepath.Join(src, "d"))
	if readFile(t, filepath.Join(src, "out", "sub", "i")) != "inner" {
		t.Fatal("what a link leads to was removed")
	}
	if p.bytes.Load() != p.totalBytes.Load() {
		t.Errorf("progress %d of %d", p.bytes.Load(), p.totalBytes.Load())
	}

	// A mismatch keeps the source.
	corruptReadBack(t)
	writeFiles(t, src, "keep", "g")
	err = transferWith(t, verifyOn, dst, true, fileNamed(t, src, "g"))
	hasLine(t, err, "g: verify failed")
	if readFile(t, filepath.Join(src, "g")) != "keep" {
		t.Fatal("source removed")
	}
	assertGone(t, filepath.Join(dst, "g"))
	assertNoTemporaryFiles(t, dst)
}

// statxOf is the statx of path, not following a symlink.
func statxOf(t *testing.T, path string) *unix.Statx_t {
	t.Helper()
	st, err := statx(path, false)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// What is copied is what was looked at: a file or folder replaced at its path, or swapped
// for a symlink, between the look and the open is refused, never read through.
func TestCopyRefusesASourceSwappedMeanwhile(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "a", "a")
	writeFiles(t, src, "b", "b")
	mkdirs(t, src, "da", "db")
	symlink(t, "a", filepath.Join(src, "la"))
	symlink(t, "da", filepath.Join(src, "lda"))
	at := func(n string) string { return filepath.Join(src, n) }
	from := openTopT(t, src)
	for _, tt := range []struct {
		name string
		open func() error
	}{
		{"another file", func() error { _, _, err := from.openFile("b", statxOf(t, at("a"))); return err }},
		{"a link to the file", func() error { _, _, err := from.openFile("la", statxOf(t, at("a"))); return err }},
		{"another folder", func() error { _, _, err := from.openChild("db", statxOf(t, at("da"))); return err }},
		{"a link to the folder", func() error { _, _, err := from.openChild("lda", statxOf(t, at("da"))); return err }},
		{"a followed link's folder replaced", func() error { _, _, err := openExact(at("db"), statxOf(t, at("da"))); return err }},
		{"a followed link's folder now a link", func() error { _, _, err := openExact(at("lda"), statxOf(t, at("da"))); return err }},
		{"a followed link's file replaced", func() error { _, _, err := openSource(at("b"), statxOf(t, at("a")), 0); return err }},
	} {
		if err := sourceErr(tt.open()); !errors.Is(err, errSourceChanged) {
			t.Errorf("%s: %v", tt.name, err)
		}
	}

	// A folder that holds the destination, reached some way the link checks did not see.
	f := &copier{ctx: context.Background(), prog: noProgress{}, opts: follow, holdsDest: dirsAbove(dst)}
	into := openTopT(t, dst)
	if err := f.copyDir(nil, dst, openTopT(t, dst), statxOf(t, dst), into, "5", "5", target{}); !errors.Is(err, errFolderAgain) {
		t.Errorf("folder holding the destination: %v", err)
	}
	assertGone(t, filepath.Join(dst, "5"))
}

// An item that is a link to the destination, or to a folder above it, is not followed.
func TestFollowRefusesALinkToTheDestination(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "src", "up/dst")
	dst := filepath.Join(root, "up", "dst")
	symlink(t, dst, filepath.Join(root, "src", "d"))
	symlink(t, filepath.Join(root, "up"), filepath.Join(root, "src", "u"))
	src := filepath.Join(root, "src")
	err := transferWith(t, follow, dst, false, fileNamed(t, src, "d"), fileNamed(t, src, "u"))
	hasLine(t, err, "d points to a folder that holds the destination; skipped")
	hasLine(t, err, "u points to a folder that holds the destination; skipped")
	if entries, _ := os.ReadDir(dst); len(entries) != 0 {
		t.Errorf("destination has %v", entries)
	}
}

// Following links, a move across filesystems of a tree without any is still undoable.
func TestFollowMoveWithoutLinksIsUndoable(t *testing.T) {
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	mkdirs(t, src, "d")
	writeFiles(t, filepath.Join(src, "d"), "x", "f")
	res, err := transferBatch(context.Background(), cleanBatch(fileNamed(t, src, "d")), dst, true, follow, noProgress{})
	if err != nil || len(res.placed) != 1 {
		t.Fatalf("placed %+v, err %v", res.placed, err)
	}
	assertGone(t, filepath.Join(src, "d"))
}

// Undo's move back across filesystems verifies with verify on, and counts its progress as
// the batch does.
func TestMoveBackVerifies(t *testing.T) {
	simulateCrossDevice(t)
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b")
	res, err := transferBatch(context.Background(), cleanBatch(fileNamed(t, src, "a"), fileNamed(t, src, "b")), dst, true, copyOptions{}, noProgress{})
	if err != nil || len(res.placed) != 2 {
		t.Fatalf("placed %+v, err %v", res.placed, err)
	}
	var p progressCounter
	done, notice, err := moveBack(context.Background(), res.placed[:1], verifyOn, &p)
	if done != 1 || notice != "" || err != nil {
		t.Fatalf("done %d, %q, %v", done, notice, err)
	}
	if p.totalBytes.Load() != 8 || p.bytes.Load() != 8 {
		t.Errorf("progress %d of %d", p.bytes.Load(), p.totalBytes.Load())
	}
	corruptReadBack(t)
	done, _, err = moveBack(context.Background(), res.placed[1:], verifyOn, noProgress{})
	hasLine(t, err, "verify failed")
	if done != 0 || readFile(t, filepath.Join(dst, "b")) != "data" {
		t.Errorf("done %d", done)
	}
	assertGone(t, filepath.Join(src, "b"))
}
