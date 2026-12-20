package main

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// The races of another user of the server (fakeSSHRace), and the other ways a remote
// write can go wrong halfway.

// racedSource is connectedSource with the race of fakeSSHRace set to race.
func racedSource(t *testing.T, mode, race string) (*sftpSource, string) {
	t.Helper()
	t.Setenv(fakeSSHRace, race)
	return connectedSource(t, mode)
}

// listedEntry is the entry name of the remote folder dir, as s lists it.
func listedEntry(t *testing.T, s *sftpSource, dir, name string) file {
	t.Helper()
	listed, _ := s.List(dir)
	for _, f := range listed {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("%s not listed in %s", name, dir)
	return file{}
}

// A folder swapped for a symlink while it is being deleted is not deleted through: what the
// link leads to stays whole, and the delete says the folder changed.
func TestSFTPDeleteRaceSwapsAFolder(t *testing.T) {
	s, root := racedSource(t, "", "List|/d/sub|swap|/d/sub|../precious")
	remoteTree(t, root)
	mkdirs(t, root, "precious")
	writeFiles(t, filepath.Join(root, "precious"), "gold", "p1", "p2")
	d := listedEntry(t, s, "/", "d")
	msg := s.deleteFiles(context.Background(), "/", "/", []file{d}, noProgress{})
	if msg.err == nil || !strings.Contains(msg.err.Error(), "fakehost:/d/sub changed since it was listed") || len(msg.deleted) != 0 {
		t.Errorf("error %v", msg.err)
	}
	for _, p := range []string{"p1", "p2"} {
		if readFile(t, filepath.Join(root, "precious", p)) != "gold" {
			t.Errorf("%s deleted through the link", p)
		}
	}
	if readFile(t, filepath.Join(root, "d", "sub.was", "b")) != "beta" {
		t.Error("the swapped folder lost its file")
	}
}

// A folder being merged into, swapped for a symlink to another folder, gets nothing more:
// no file lands in the other folder.
func TestUploadRaceSwapsTheMergedFolder(t *testing.T) {
	s, root := racedSource(t, "", "Open|/m/.twin-up|swap|/m|other")
	mkdirs(t, root, "m", "other")
	local := t.TempDir()
	mkdirs(t, local, "m")
	writeFiles(t, filepath.Join(local, "m"), "local", "x", "y")
	byName := conflictsByName(t, planUpload(localFS{}, []file{fileNamed(t, local, "m")}, s, "/", "/"))
	_, err := uploadBatch(context.Background(), []transferItem{byName["m"].overwrite()}, s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "changed since it was listed") || !strings.Contains(err.Error(), "staging folder fakehost:/m/.twin-up-") {
		t.Fatalf("error %v", err)
	}
	if got := entries(t, filepath.Join(root, "other")); len(got) != 0 {
		t.Errorf("landed in the other folder: %q", got)
	}
}

// A new folder swapped for a symlink while it is filled is not given its mode or time
// through the link.
func TestUploadRaceSwapsANewFolder(t *testing.T) {
	s, root := racedSource(t, "", "Open|/n/.twin-up|swap|/n|vdir")
	mkdirs(t, root, "vdir")
	if err := os.Chmod(filepath.Join(root, "vdir"), 0o711); err != nil {
		t.Fatal(err)
	}
	local := t.TempDir()
	mkdirs(t, local, "n")
	writeFiles(t, filepath.Join(local, "n"), "local", "x")
	if err := os.Chtimes(filepath.Join(local, "n"), uploadTime, uploadTime); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(local, "n"), 0o750); err != nil {
		t.Fatal(err)
	}
	_, err := uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, "n")), s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "fakehost:/n changed since it was listed") {
		t.Fatalf("error %v", err)
	}
	// Its time is its own (the temporary file made in it through the link changed it), never
	// the uploaded folder's.
	info, err := os.Lstat(filepath.Join(root, "vdir"))
	if n := fileNamed(t, local, "n"); err != nil || info.Mode().Perm() != 0o711 || info.ModTime().Unix() == n.ModTime.Unix() {
		t.Errorf("the other folder changed: %v %v %v", info.Mode(), info.ModTime(), err)
	}
}

// A new folder swapped right as its time is set is found out afterwards, and said.
func TestUploadRaceAtAFolderTime(t *testing.T) {
	// Setstat on /n: the owner-only mode, the folder's own mode, then its time.
	s, root := racedSource(t, "", "Setstat#3|/n|swap|/n|vdir")
	mkdirs(t, root, "vdir")
	local := t.TempDir()
	mkdirs(t, local, "n")
	if err := os.Chmod(filepath.Join(local, "n"), 0o750); err != nil {
		t.Fatal(err)
	}
	_, err := uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, "n")), s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "n did not get its time") {
		t.Fatalf("error %v", err)
	}
	if info, err := os.Lstat(filepath.Join(root, "vdir")); err != nil || info.Mode().Perm() == 0o750 {
		t.Errorf("the other folder got the mode: %v %v", info.Mode(), err)
	}
}

// Where the server's RENAME would replace, a free name is taken with a hard link, which
// keeps a file that appears meanwhile.
func TestUploadPlacesByHardLink(t *testing.T) {
	s, root := racedSource(t, "renamereplaces", "Link|/.twin-up|write|/f")
	local := t.TempDir()
	writeFiles(t, local, "local", "f", "g")
	_, err := uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, "f"), fileNamed(t, local, "g")), s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "f appeared at the destination") {
		t.Errorf("error %v", err)
	}
	if readFile(t, filepath.Join(root, "f")) != "raced" || readFile(t, filepath.Join(root, "g")) != "local" {
		t.Error("replaced, or not copied")
	}
	assertNoUploadTemp(t, root)
}

// A lost connection in the middle of a file stops the batch; the temporary file is removed
// over a new connection.
func TestUploadConnectionLost(t *testing.T) {
	s, root := connectedSource(t, "")
	local := t.TempDir()
	writeFiles(t, local, strings.Repeat("h", copyChunk+copyChunk/2), "chunks")
	writeFiles(t, local, "gamma", "c")
	kill := &killOnBytes{t: t, s: s}
	_, err := uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, "chunks"), fileNamed(t, local, "c")), s, "/", "/", kill)
	if err == nil || !transportError(err) || !strings.Contains(err.Error(), "1 of 2 items not copied") {
		t.Errorf("error %v", err)
	}
	if got := entries(t, root); len(got) != 0 {
		t.Errorf("left %q", got)
	}
}

// killOnBytes is a progress that kills the connection's links once bytes are written.
type killOnBytes struct {
	noProgress
	t      *testing.T
	s      *sftpSource
	killed bool
}

func (k *killOnBytes) addBytes(n int64) {
	if n > 0 && !k.killed {
		k.killed = true
		killLinks(k.t, k.s)
	}
}

// A plan against a server that is gone stops at the first name, saying nothing was copied.
func TestPlanUploadDeadServer(t *testing.T) {
	s, _ := connectedSource(t, "")
	local := t.TempDir()
	writeFiles(t, local, "x", "a", "b", "c")
	killLinks(t, s)
	t.Setenv(fakeSSHMode, "refused")
	plan := planUpload(localFS{}, []file{fileNamed(t, local, "a"), fileNamed(t, local, "b"), fileNamed(t, local, "c")}, s, "/", "/")
	if len(plan.rejected) != 1 || !strings.Contains(plan.rejected[0], "nothing was copied") || len(plan.clean)+len(plan.conflicts) != 0 {
		t.Errorf("plan %+v", plan)
	}
}

// A remote delete goes at most importMaxDepth folders deep.
func TestSFTPDeleteDepth(t *testing.T) {
	s, _ := connectedSource(t, "deep")
	deep := file{Name: "deep", Path: "/deep", Mode: fs.ModeDir | 0o755, IsDir: true}
	msg := s.deleteFiles(context.Background(), "/", "/", []file{deep}, noProgress{})
	if msg.err == nil || !strings.Contains(msg.err.Error(), "folders deep; not deleted") {
		t.Errorf("error %v", msg.err)
	}
}

// A symlink whose name is taken by the time it is placed is refused, and its temporary link
// removed.
func TestUploadLinkRefusedLeavesNoTemp(t *testing.T) {
	s, root := connectedSource(t, "")
	local := t.TempDir()
	if err := os.Symlink("target", filepath.Join(local, "l")); err != nil {
		t.Fatal(err)
	}
	l := fileNamed(t, local, "l")
	remoteFile(t, root, "l", "there", uploadTime) // After the plan: the item is clean
	_, err := uploadBatch(context.Background(), cleanBatch(l), s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "l appeared at the destination") {
		t.Errorf("error %v", err)
	}
	assertNoUploadTemp(t, root)
	if readFile(t, filepath.Join(root, "l")) != "there" {
		t.Error("replaced")
	}
}

// What the batch made itself is never replaced (errAlias).
func TestUploadNeverReplacesItsOwn(t *testing.T) {
	s, root := connectedSource(t, "")
	remoteFile(t, root, "x", "mine", uploadTime)
	remoteFile(t, root, "tmp", "new", uploadTime)
	u := &uploader{copier: &copier{ctx: context.Background(), prog: noProgress{}}, s: s, caps: uploadCaps{posixRename: true},
		mine: map[string]bool{"/x": true}, folders: map[string]folderState{}}
	if err := u.place("/tmp", "/x", remoteTarget{replace: true}, false); err != errAlias {
		t.Errorf("error %v", err)
	}
	if readFile(t, filepath.Join(root, "x")) != "mine" {
		t.Error("replaced")
	}
}

// A name with a backslash never goes to a server: in an upload, a new folder or a rename.
func TestRemoteNamesWithABackslash(t *testing.T) {
	s, root := connectedSource(t, "")
	local := t.TempDir()
	mkdirs(t, local, "t")
	writeFiles(t, filepath.Join(local, "t"), "x", `..\x`, "ok")
	writeFiles(t, local, "x", `a\b`)
	plan := planUpload(localFS{}, []file{fileNamed(t, local, `a\b`)}, s, "/", "/")
	if len(plan.rejected) != 1 || !strings.Contains(plan.rejected[0], "backslash") {
		t.Errorf("plan %+v", plan)
	}
	_, err := uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, "t")), s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), `t/..\x has a backslash`) {
		t.Errorf("error %v", err)
	}
	if got := entries(t, root); !slices.Equal(got, []string{"t drwxr-xr-x", "t/ok -rw-r--r--"}) {
		t.Errorf("got %q", got)
	}
	if err := s.mkdir(context.Background(), "/", `c\d`); err == nil || !strings.Contains(err.Error(), "backslash") {
		t.Errorf("mkdir %v", err)
	}
	if err := s.rename(context.Background(), listedEntry(t, s, "/", "t"), "/", `e\f`); err == nil || !strings.Contains(err.Error(), "backslash") {
		t.Errorf("rename %v", err)
	}
}

// A remote job's folder is "host:/dir": the jobs strip shows it so, and it is never taken for
// a local path (an unmount would wait for it).
func TestRemoteJobDest(t *testing.T) {
	m, _, local := uploadModel(t, "")
	writeFiles(t, local, "x", "f")
	s := m.leftPane.source.(*sftpSource)
	for _, spec := range []jobSpec{
		transferJobTo(localFS{}, cleanBatch(fileNamed(t, local, "f")), s, "/home", fileID{}, "", false, copyOptions{}),
		deleteJob(s, "/home", []file{{Name: "g", Path: "/home/g"}}),
		renameJobIn(m.leftPane.id, s, file{Name: "g", Path: "/home/g"}, fileID{}, "", "h"),
	} {
		if spec.dest != "fakehost:/home" {
			t.Errorf("%s: dest %q", spec.title, spec.dest)
		}
	}
	m.home = "/home"
	if got := m.displayPath("fakehost:/home"); got != "fakehost:/home" {
		t.Errorf("shown as %q", got)
	}
}

// While a folder is made on a server, the connection is held; and let go after.
func TestSFTPMkdirHoldsTheConnection(t *testing.T) {
	m, _, _ := remoteModel(t, "")
	m = connectLeft(t, m, fakeHost, "/")
	m = send(t, m, press(tea.KeyF7))
	m = send(t, m, key('n'))
	next, cmd := m.Update(press(tea.KeyEnter))
	m = next.(model)
	if !slices.Contains(m.planning, m.leftPane.source) {
		t.Errorf("planning %v", m.planning)
	}
	m = send(t, m, cmd())
	if len(m.planning) != 0 {
		t.Errorf("planning %v", m.planning)
	}
}
