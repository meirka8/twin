package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// uploadModel is sftpModel with the left pane on the fake's "/" and the right one, active,
// on the local folder, listed again.
func uploadModel(t *testing.T, mode string) (m model, root, local string) {
	t.Helper()
	m, root, _, local = sftpModel(t, mode)
	m = connectLeft(t, m, fakeHost, "/")
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, m.rightPane.reloadCmd("")())
	return m, root, local
}

// connectedSource is a connected source on the fake with mode, and the folder it serves.
func connectedSource(t *testing.T, mode string) (*sftpSource, string) {
	t.Helper()
	_, root, _ := sftpReg(t, mode)
	_, s := newFakeSource(t)
	if err := s.connect(); err != nil {
		t.Fatal(err)
	}
	return s, root
}

// assertNoUploadTemp fails if an upload's temporary entry is left under dir.
func assertNoUploadTemp(t *testing.T, dir string) {
	t.Helper()
	for _, e := range entries(t, dir) {
		if strings.Contains(e, ".twin-up-") {
			t.Errorf("temporary file left: %s", e)
		}
	}
}

var uploadTime = time.Date(2021, 3, 4, 5, 6, 7, 0, time.UTC)

// F5 from a local pane into an SFTP pane copies a tree: files with their modes (permission
// bits only) and times, folders, symlinks as links with their targets, names the server
// takes whatever they hold; a FIFO is skipped and said.
func TestUploadTree(t *testing.T) {
	m, root, local := uploadModel(t, "")
	tree := filepath.Join(local, "tree")
	mkdirs(t, local, "tree/sub")
	writeFiles(t, tree, "alpha", "a", "new\nline", "\xff")
	writeFiles(t, filepath.Join(tree, "sub"), "beta", "b")
	writeFiles(t, tree, "run", "setuid")
	if err := os.Chmod(filepath.Join(tree, "setuid"), 0o4755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(tree, "a"), 0o640); err != nil {
		t.Fatal(err)
	}
	for _, l := range [][2]string{{"a", "l"}, {"sub", "dl"}, {"/nowhere", "broken"}} {
		if err := os.Symlink(l[0], filepath.Join(tree, l[1])); err != nil {
			t.Fatal(err)
		}
	}
	if err := syscall.Mkfifo(filepath.Join(tree, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"a", "sub", "."} {
		if err := os.Chtimes(filepath.Join(tree, p), uploadTime, uploadTime); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Chmod(tree, 0o750); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, m.rightPane.reloadCmd("")())
	m = send(t, cursorTo2(t, m, "tree"), press(tea.KeyF5))

	want := []string{
		"tree drwxr-x---",
		"tree/a -rw-r-----",
		"tree/broken Lrwxrwxrwx -> /nowhere",
		"tree/dl Lrwxrwxrwx -> sub",
		"tree/l Lrwxrwxrwx -> a",
		"tree/new\nline -rw-r--r--",
		"tree/setuid -rwxr-xr-x",
		"tree/sub drwxr-xr-x",
		"tree/sub/b -rw-r--r--",
		"tree/\xff -rw-r--r--",
	}
	if got := entries(t, root); !slices.Equal(got, want) {
		t.Errorf("got %q", got)
	}
	if readFile(t, filepath.Join(root, "tree", "sub", "b")) != "beta" || readFile(t, filepath.Join(root, "tree", "new\nline")) != "alpha" {
		t.Error("contents differ")
	}
	for _, p := range []string{"tree", "tree/a", "tree/sub"} {
		if info, err := os.Lstat(filepath.Join(root, p)); err != nil || !info.ModTime().Equal(uploadTime) {
			t.Errorf("%s: time %v %v", p, info.ModTime(), err)
		}
	}
	assertLog(t, m, "tree/fifo is a device, FIFO or socket; skipped")
	assertNoUploadTemp(t, root)
	if len(m.undo.entries) != 0 {
		t.Errorf("an upload pushed an undo entry: %+v", m.undo.entries)
	}
	if n := m.jobs.list(); len(n) != 1 || !strings.Contains(n[0].title, "fakehost:/") {
		t.Errorf("jobs %+v", n)
	}
}

// Where the server makes no symlinks, a link is skipped and said; the rest goes.
func TestUploadWithoutSymlinks(t *testing.T) {
	s, root := connectedSource(t, "nosymlink")
	local := t.TempDir()
	writeFiles(t, local, "x", "f")
	if err := os.Symlink("f", filepath.Join(local, "l")); err != nil {
		t.Fatal(err)
	}
	_, err := uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, "f"), fileNamed(t, local, "l")), s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "l is a symlink, and the server does not make symlinks; skipped") {
		t.Errorf("error %v", err)
	}
	if got := entries(t, root); !slices.Equal(got, []string{"f -rw-r--r--"}) {
		t.Errorf("got %q", got)
	}
}

// remoteFile writes content at name of root with the time at.
func remoteFile(t *testing.T, root, name, content string, at time.Time) {
	t.Helper()
	p := filepath.Join(root, name)
	if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, at, at); err != nil {
		t.Fatal(err)
	}
}

// conflictsByName are plan's conflicts by name.
func conflictsByName(t *testing.T, plan batchPlan) map[string]fileConflict {
	t.Helper()
	if len(plan.rejected) > 0 {
		t.Fatalf("rejected %q", plan.rejected)
	}
	out := map[string]fileConflict{}
	for _, c := range plan.conflicts {
		out[c.Source.Name] = c
	}
	return out
}

// The plan finds the names taken on the server; the batch overwrites what the user chose
// (posix-rename), only if older where asked and still older, merges a folder, puts a
// renamed file under its new name, and leaves what was skipped.
func TestUploadConflicts(t *testing.T) {
	s, root := connectedSource(t, "")
	local := t.TempDir()
	old, now := time.Now().Add(-48*time.Hour), time.Now().Add(-time.Hour)
	mkdirs(t, root, "d")
	remoteFile(t, root, "over", "old over", old)
	remoteFile(t, root, "keep", "remote keep", old)
	remoteFile(t, root, "newer", "remote newer", time.Now())
	remoteFile(t, root, "d/x", "old x", old)
	remoteFile(t, root, "d/y", "remote y", old)
	mkdirs(t, local, "d")
	writeFiles(t, local, "local", "over", "keep", "newer", "fresh")
	writeFiles(t, filepath.Join(local, "d"), "local", "x", "z")
	for _, n := range []string{"over", "keep", "newer"} {
		if err := os.Chtimes(filepath.Join(local, n), now, now); err != nil {
			t.Fatal(err)
		}
	}
	var files []file
	for _, n := range []string{"over", "keep", "newer", "d", "fresh"} {
		files = append(files, fileNamed(t, local, n))
	}
	plan := planUpload(localFS{}, files, s, "/", "/")
	byName := conflictsByName(t, plan)
	if len(byName) != 4 || len(plan.clean) != 1 || plan.clean[0].Name != "fresh" {
		t.Fatalf("plan %+v", plan)
	}
	if e := byName["d"].Existing; !e.IsDir || e.IsSymlink || byName["over"].Existing.Size != int64(len("old over")) {
		t.Errorf("existing %+v", byName["d"].Existing)
	}
	if !plan.taken["over"] || !plan.taken["d"] {
		t.Errorf("taken %v", plan.taken)
	}
	newer := byName["newer"].overwrite()
	newer.ifOlder = true // As if it had been older when decided: the batch looks again
	items := []transferItem{
		cleanItem(plan.clean[0]),
		byName["over"].overwrite(),
		renamedItem(byName["keep"].Source, "keep (1)"),
		newer,
		byName["d"].overwrite(),
	}
	_, err := uploadBatch(context.Background(), items, s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "newer at the destination is no longer older") || strings.Count(err.Error(), "\n") != 0 {
		t.Errorf("error %v", err)
	}
	for name, want := range map[string]string{
		"over": "local", "keep": "remote keep", "keep (1)": "local", "newer": "remote newer",
		"fresh": "local", "d/x": "local", "d/y": "remote y", "d/z": "local",
	} {
		if got := readFile(t, filepath.Join(root, name)); got != want {
			t.Errorf("%s: %q", name, got)
		}
	}
	assertNoUploadTemp(t, root)
}

// Without posix-rename@openssh.com nothing is overwritten, at the top or in a merge; what
// is new still goes.
func TestUploadOverwriteNeedsPosixRename(t *testing.T) {
	s, root := connectedSource(t, "noposix")
	local := t.TempDir()
	mkdirs(t, root, "d")
	remoteFile(t, root, "f", "remote", uploadTime)
	remoteFile(t, root, "d/x", "remote x", uploadTime)
	mkdirs(t, local, "d")
	writeFiles(t, local, "local", "f")
	writeFiles(t, filepath.Join(local, "d"), "local", "x", "new")
	byName := conflictsByName(t, planUpload(localFS{}, []file{fileNamed(t, local, "f"), fileNamed(t, local, "d")}, s, "/", "/"))
	_, err := uploadBatch(context.Background(), []transferItem{byName["f"].overwrite(), byName["d"].overwrite()}, s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "f at the destination was not overwritten: the server cannot replace a file in one step") ||
		!strings.Contains(err.Error(), "d/x at the destination was not overwritten") {
		t.Errorf("error %v", err)
	}
	if readFile(t, filepath.Join(root, "f")) != "remote" || readFile(t, filepath.Join(root, "d", "x")) != "remote x" || readFile(t, filepath.Join(root, "d", "new")) != "local" {
		t.Error("overwritten, or the new file not copied")
	}
	assertNoUploadTemp(t, root)
}

// What changed on the server between the plan and the batch is never overwritten: a file
// of another size, a folder that got an entry, a name that was free and is taken now, a
// file put where a folder was planned to be merged.
func TestUploadRefusesWhatChangedSinceThePlan(t *testing.T) {
	s, root := connectedSource(t, "")
	local := t.TempDir()
	mkdirs(t, root, "d", "e")
	remoteFile(t, root, "f", "remote", uploadTime)
	for _, d := range []string{"d", "e"} {
		if err := os.Chtimes(filepath.Join(root, d), uploadTime, uploadTime); err != nil {
			t.Fatal(err)
		}
	}
	mkdirs(t, local, "d", "e")
	writeFiles(t, local, "local", "f", "g")
	writeFiles(t, filepath.Join(local, "d"), "local", "x")
	writeFiles(t, filepath.Join(local, "e"), "local", "x")
	var files []file
	for _, n := range []string{"f", "g", "d", "e"} {
		files = append(files, fileNamed(t, local, n))
	}
	plan := planUpload(localFS{}, files, s, "/", "/")
	byName := conflictsByName(t, plan)
	remoteFile(t, root, "f", "remote, longer", uploadTime) // Another size
	remoteFile(t, root, "g", "appeared", uploadTime)       // Taken since
	remoteFile(t, root, "d/other", "", uploadTime)         // The folder changed
	if err := os.Chtimes(filepath.Join(root, "d"), time.Now(), time.Now()); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(root, "e")); err != nil {
		t.Fatal(err)
	}
	remoteFile(t, root, "e", "a file now", uploadTime)
	items := []transferItem{byName["f"].overwrite(), cleanItem(plan.clean[0]), byName["d"].overwrite(), byName["e"].overwrite()}
	_, err := uploadBatch(context.Background(), items, s, "/", "/", noProgress{})
	for _, want := range []string{"f at the destination changed since", "g appeared at the destination", "d at the destination changed since", "e at the destination changed since"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in %v", want, err)
		}
	}
	if readFile(t, filepath.Join(root, "f")) != "remote, longer" || readFile(t, filepath.Join(root, "g")) != "appeared" || readFile(t, filepath.Join(root, "e")) != "a file now" {
		t.Error("overwritten")
	}
	assertGone(t, filepath.Join(root, "d", "x"))
	assertNoUploadTemp(t, root)
}

// A cancel in the middle of a file leaves no temporary file on the server, and not the
// file; one the server fails to write halfway is not left either, and the others go; so
// does one that cannot be read, locally.
func TestUploadFailsHalfwayAndCancels(t *testing.T) {
	s, root := connectedSource(t, "failwrite")
	local := t.TempDir()
	writeFiles(t, local, strings.Repeat("b", 2*fakeWriteMax), "big")
	writeFiles(t, local, "alpha", "a")
	writeFiles(t, local, "gamma", "c")
	writeFiles(t, local, "secret", "locked")
	if err := os.Chmod(filepath.Join(local, "locked"), 0); err != nil {
		t.Fatal(err)
	}
	items := cleanBatch(fileNamed(t, local, "a"), fileNamed(t, local, "big"), fileNamed(t, local, "locked"), fileNamed(t, local, "c"))
	_, err := uploadBatch(context.Background(), items, s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "big:") || os.Geteuid() != 0 && !strings.Contains(err.Error(), "locked:") || strings.Contains(err.Error(), "a:") {
		t.Errorf("error %v", err)
	}
	if readFile(t, filepath.Join(root, "a")) != "alpha" || readFile(t, filepath.Join(root, "c")) != "gamma" {
		t.Error("the others were not copied")
	}
	assertGone(t, filepath.Join(root, "big"))
	assertNoUploadTemp(t, root)

	s, root = connectedSource(t, "")
	writeFiles(t, local, strings.Repeat("h", copyChunk+copyChunk/2), "chunks") // Cancelled after the first
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = uploadBatch(ctx, cleanBatch(fileNamed(t, local, "chunks"), fileNamed(t, local, "c")), s, "/", "/", cancelAfterBytes{cancel: cancel})
	if !isCancel(err) {
		t.Fatalf("error %v", err)
	}
	if got := entries(t, root); len(got) != 0 {
		t.Errorf("left %q", got)
	}
}

// A read-only remote folder fails each entry, and says so; a folder that is not one, or
// a server without room, fails the batch before anything is written.
func TestUploadIntoAReadOnlyOrFullServer(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	s, root := connectedSource(t, "")
	local := t.TempDir()
	writeFiles(t, local, "x", "f")
	if _, err := s.uid(context.Background(), "/"); err != nil { // The fake's home is not there: learnt in "/"
		t.Fatal(err)
	}
	mkdirs(t, root, "ro")
	if err := os.Chmod(filepath.Join(root, "ro"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "ro"), 0o755) })
	_, err := uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, "f")), s, "/ro", "/ro", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "f: mkdir fakehost:/ro/.twin-up-") {
		t.Errorf("error %v", err)
	}
	_, err = uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, "f")), s, "/none", "/none", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "nothing was copied") {
		t.Errorf("error %v", err)
	}
	// The fake says 500 blocks of 4 KiB are free.
	writeFiles(t, local, strings.Repeat("z", 3<<20), "huge")
	_, err = uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, "huge")), s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "does not have room") {
		t.Errorf("error %v", err)
	}
	assertGone(t, filepath.Join(root, "huge"))
}

// The plan refuses "..", a file changed since it was listed and two of one name; a move
// into the server is refused.
func TestPlanUploadRefuses(t *testing.T) {
	s, _ := connectedSource(t, "")
	local := t.TempDir()
	writeFiles(t, local, "x", "f")
	f := fileNamed(t, local, "f")
	writeFiles(t, local, "changed", "f")
	if err := os.Remove(filepath.Join(local, "f")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, local, "new", "f")
	plan := planUpload(localFS{}, []file{{Name: "..", IsParent: true}, f, {Name: "g", Path: "/a/g"}, {Name: "g", Path: "/b/g"}}, s, "/", "/")
	if len(plan.rejected) != 4 || len(plan.clean)+len(plan.conflicts) != 0 {
		t.Errorf("plan %+v", plan)
	}
	if err := transferSources(true, localFS{}, s); err == nil || !strings.Contains(err.Error(), "only be copied there") {
		t.Errorf("move: %v", err)
	}
}

// An upload's job holds the connection, and is keyed by the remote folder and names, so
// that a delete of that folder waits for it.
func TestUploadJobKeys(t *testing.T) {
	s, _ := connectedSource(t, "")
	local := t.TempDir()
	writeFiles(t, local, "x", "f")
	up := transferJobTo(localFS{}, cleanBatch(fileNamed(t, local, "f")), s, "/d", fileID{}, "", false, copyOptions{})
	if !slices.Contains(up.keys, "sftp://fakehost/d") || !slices.Contains(up.keys, "sftp://fakehost/d/f") ||
		!slices.Contains(up.paths, filepath.Join(local, "f")) || !slices.Contains(up.sources, Source(s)) {
		t.Errorf("upload %+v", up)
	}
	del := deleteJob(s, "/", []file{{Name: "d", Path: "/d", IsDir: true, Mode: os.ModeDir}})
	if !slices.Equal(del.keys, []string{"sftp://fakehost/d"}) || len(del.paths) != 0 || !slices.Contains(del.sources, Source(s)) {
		t.Errorf("delete %+v", del)
	}
	if !overlap(virtualJobPaths(up.keys), virtualJobPaths(del.keys)) {
		t.Error("they do not overlap")
	}
}

// F5 into an SFTP pane asks about a name taken there, and o overwrites it.
func TestUploadConflictDialog(t *testing.T) {
	m, root, local := uploadModel(t, "")
	remoteFile(t, root, "f", "remote", uploadTime)
	writeFiles(t, local, "local", "f")
	m = send(t, m, m.rightPane.reloadCmd("")())
	m = send(t, cursorTo2(t, m, "f"), press(tea.KeyF5))
	c, ok := top(m).(conflictModal)
	if !ok {
		t.Fatalf("%T on top: %+v", top(m), m.errLog)
	}
	if c.conflicts[0].Existing.Size != int64(len("remote")) || !m.holdsSource(m.leftPane.source) {
		t.Errorf("conflict %+v", c.conflicts[0])
	}
	m = send(t, m, key('o'))
	if readFile(t, filepath.Join(root, "f")) != "local" || top(m) != nil {
		t.Fatalf("not overwritten: %+v", m.errLog)
	}
	if len(m.planning) != 0 {
		t.Errorf("planning %v", m.planning)
	}
}
