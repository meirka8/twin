package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/pkg/sftp"
)

// The safe-path rule: folders the user or root owns, writable by no one else, but for a
// sticky one, whose next folder must be the user's or root's as well.
func TestSafePath(t *testing.T) {
	const me, other = 1000, 1001
	dir := func(perm fs.FileMode, uid uint32) pathFolder { return pathFolder{mode: fs.ModeDir | perm, uid: uid} }
	for _, c := range []struct {
		name    string
		folders []pathFolder
		safe    bool
	}{
		{"root then mine", []pathFolder{dir(0o755, 0), dir(0o755, 0), dir(0o700, me)}, true},
		{"mine all the way", []pathFolder{dir(0o755, me)}, true},
		{"nothing", nil, false},
		{"another user's folder", []pathFolder{dir(0o755, 0), dir(0o755, other), dir(0o700, me)}, false},
		{"group-writable", []pathFolder{dir(0o755, 0), dir(0o775, me)}, false},
		{"writable by others", []pathFolder{dir(0o755, 0), dir(0o777, me), dir(0o700, me)}, false},
		{"a /tmp without the sticky bit, then mine", []pathFolder{dir(0o755, 0), dir(0o777, 0), dir(0o700, me)}, false},
		{"sticky /tmp, then mine", []pathFolder{dir(0o755, 0), {mode: fs.ModeDir | fs.ModeSticky | 0o777, uid: 0}, dir(0o700, me)}, true},
		{"sticky /tmp, then another user's", []pathFolder{dir(0o755, 0), {mode: fs.ModeDir | fs.ModeSticky | 0o777, uid: 0}, dir(0o700, other)}, false},
		{"working in sticky /tmp itself", []pathFolder{dir(0o755, 0), {mode: fs.ModeDir | fs.ModeSticky | 0o777, uid: 0}}, true},
		{"a symlink on the way", []pathFolder{dir(0o755, 0), {mode: fs.ModeSymlink | 0o777, uid: me}}, false},
		{"a file on the way", []pathFolder{dir(0o755, 0), {mode: 0o644, uid: me}}, false},
	} {
		if got := safePath(c.folders, me); got != c.safe {
			t.Errorf("%s: %v", c.name, got)
		}
	}
}

// unsafeFolder makes name in root writable by everyone: other users of the server could
// swap what is in it.
func unsafeFolder(t *testing.T, root, name string, perm fs.FileMode) {
	t.Helper()
	mkdirs(t, root, name)
	if err := os.Chmod(filepath.Join(root, name), perm); err != nil {
		t.Fatal(err)
	}
}

// A delete does not enter a folder others can change, and says so; the rest goes.
func TestSFTPDeleteLeavesUnguardedFolders(t *testing.T) {
	s, root := connectedSource(t, "")
	mkdirs(t, root, "d")
	writeFiles(t, filepath.Join(root, "d"), "a", "a")
	unsafeFolder(t, filepath.Join(root, "d"), "pub", 0o777)
	writeFiles(t, filepath.Join(root, "d", "pub"), "x", "x")
	msg := s.deleteFiles(context.Background(), "/", "/", []file{listedEntry(t, s, "/", "d")}, noProgress{})
	if msg.err == nil || !strings.Contains(msg.err.Error(), "delete d/pub: left: other users can change it") || len(msg.deleted) != 0 {
		t.Errorf("error %v", msg.err)
	}
	assertGone(t, filepath.Join(root, "d", "a"))
	if readFile(t, filepath.Join(root, "d", "pub", "x")) != "x" {
		t.Error("deleted inside it")
	}
}

// On a folder others can change, a delete is refused before anything is asked, and the
// job refuses it again, files too.
func TestSFTPDeleteRefusedOnAnUnsafePath(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	unsafeFolder(t, root, "pub", 0o777)
	writeFiles(t, filepath.Join(root, "pub"), "x", "f")
	m = connectLeft(t, m, fakeHost, "/pub")
	refusal := "other users can change folders on fakehost:/pub; Twin does not delete there: do it in a shell on the server"
	for _, k := range []tea.KeyPressMsg{delKey, trashKey} {
		m.errLog = nil
		m = send(t, cursorTo(t, m, "f"), k)
		assertLog(t, m, refusal)
		if top(m) != nil {
			t.Errorf("%s asked: %T", k, top(m))
		}
	}
	if len(m.planning) != 0 {
		t.Errorf("planning %v", m.planning)
	}
	s := m.leftPane.source.(*sftpSource)
	msg := s.deleteFiles(context.Background(), "/pub", "/pub", []file{remoteEntry(t, m.leftPane, "f")}, noProgress{})
	if msg.err == nil || !strings.Contains(msg.err.Error(), refusal) || len(msg.deleted) != 0 {
		t.Errorf("job: %v", msg.err)
	}
	if readFile(t, filepath.Join(root, "pub", "f")) != "x" {
		t.Error("deleted")
	}
}

// Into a folder others can change, nothing is copied: the plan and the batch refuse it; into
// a sticky one, files are copied and overwritten; a folder others can change is never
// merged into.
func TestUploadIntoAnUnsafeFolder(t *testing.T) {
	s, root := connectedSource(t, "")
	local := t.TempDir()
	writeFiles(t, local, "local", "f", "g")
	mkdirs(t, local, "n", "m")
	writeFiles(t, filepath.Join(local, "m"), "local", "x")

	unsafeFolder(t, root, "pub", 0o777)
	plan := planUpload(localFS{}, []file{fileNamed(t, local, "g")}, s, "/pub", "/pub")
	refusal := "other users can change folders on fakehost:/pub; Twin does not copy there"
	if len(plan.rejected) != 1 || !strings.Contains(plan.rejected[0], refusal) || len(plan.clean) != 0 {
		t.Errorf("plan %+v", plan)
	}
	_, err := uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, "g"), fileNamed(t, local, "n")), s, "/pub", "/pub", noProgress{})
	if err == nil || !strings.Contains(err.Error(), refusal) || !strings.Contains(err.Error(), "nothing was copied") {
		t.Errorf("error %v", err)
	}
	if got := entries(t, filepath.Join(root, "pub")); len(got) != 0 {
		t.Errorf("copied %q", got)
	}

	unsafeFolder(t, root, "tmp", 0o777)
	if err := os.Chmod(filepath.Join(root, "tmp"), os.ModeSticky|0o777); err != nil {
		t.Fatal(err)
	}
	remoteFile(t, root, "tmp/f", "remote", uploadTime)
	byName := conflictsByName(t, planUpload(localFS{}, []file{fileNamed(t, local, "f")}, s, "/tmp", "/tmp"))
	_, err = uploadBatch(context.Background(), []transferItem{byName["f"].overwrite(), cleanItem(fileNamed(t, local, "n"))}, s, "/tmp", "/tmp", noProgress{})
	if info, serr := os.Lstat(filepath.Join(root, "tmp", "n")); err != nil || serr != nil || readFile(t, filepath.Join(root, "tmp", "f")) != "local" || info.Mode().Perm() != 0o755 {
		t.Errorf("sticky: %v %v", err, serr)
	}

	unsafeFolder(t, root, "m", 0o777) // In "/", which is safe
	byName = conflictsByName(t, planUpload(localFS{}, []file{fileNamed(t, local, "m")}, s, "/", "/"))
	_, err = uploadBatch(context.Background(), []transferItem{byName["m"].overwrite()}, s, "/", "/", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "m at the destination is a folder other users can change; Twin does not copy into it") {
		t.Errorf("merge: %v", err)
	}
	assertGone(t, filepath.Join(root, "m", "x"))
	assertNoUploadTemp(t, root)
}

// A rename in a folder others can change is refused.
func TestSFTPRenameOnAnUnsafePath(t *testing.T) {
	s, root := connectedSource(t, "")
	unsafeFolder(t, root, "pub", 0o777)
	writeFiles(t, filepath.Join(root, "pub"), "x", "f")
	err := s.rename(context.Background(), listedEntry(t, s, "/pub", "f"), "/pub", "g")
	if err == nil || !strings.Contains(err.Error(), "rename f: other users can change folders on fakehost:/pub; Twin does not rename there") {
		t.Errorf("error %v", err)
	}
	assertGone(t, filepath.Join(root, "pub", "g"))
}

// The user is learnt from a file Twin makes, never from the home's owner, which may be
// someone else (a shared folder: then not a safe path) or root (a chroot's "/"); the file
// goes again.
func TestSFTPUserFromAFileItMakes(t *testing.T) {
	for _, mode := range []string{"otherhome", "roothome"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv(fakeSSHHome, "/")
			s, root := connectedSource(t, mode)
			info, err := s.Stat("/") // The home, as the server says: not ours
			if err != nil {
				t.Fatal(err)
			}
			if st, ok := info.Sys().(*sftp.FileStat); !ok || st.UID == uint32(os.Getuid()) {
				t.Fatalf("the home is ours: %+v", info.Sys())
			}
			uid, err := s.uid(context.Background(), "/")
			if err != nil || uid != uint32(os.Getuid()) {
				t.Errorf("uid %d, %v", uid, err)
			}
			if got := entries(t, root); len(got) != 0 {
				t.Errorf("left %q", got)
			}
			// A delete there: root's "/" is a safe path, someone else's is not (and was, when
			// the home's owner was taken for the user).
			writeFiles(t, root, "x", "f")
			msg := s.deleteFiles(context.Background(), "/", "/", []file{listedEntry(t, s, "/", "f")}, noProgress{})
			switch mode {
			case "roothome":
				if msg.err != nil {
					t.Error(msg.err)
				}
				assertGone(t, filepath.Join(root, "f"))
			case "otherhome":
				if msg.err == nil || !strings.Contains(msg.err.Error(), "other users can change folders on fakehost:/") {
					t.Errorf("error %v", msg.err)
				}
			}
		})
	}
}

// Where no file can be made to learn the user, nothing counts as safe: a delete is refused,
// saying why.
func TestSFTPUnknownUserRefuses(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	s, root := connectedSource(t, "") // The fake's home is not there
	mkdirs(t, root, "ro")
	writeFiles(t, filepath.Join(root, "ro"), "x", "f")
	if err := os.Chmod(filepath.Join(root, "ro"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "ro"), 0o755) })
	msg := s.deleteFiles(context.Background(), "/ro", "/ro", []file{listedEntry(t, s, "/ro", "f")}, noProgress{})
	if msg.err == nil || !strings.Contains(msg.err.Error(), "fakehost:/ro: could not tell which user you are on the server") || len(msg.deleted) != 0 {
		t.Errorf("error %v", msg.err)
	}
}

// A file is written in an owner-only staging folder of the batch's own, which is gone at
// the end.
func TestUploadWritesInAStagingFolder(t *testing.T) {
	n := 0
	old := uploadTemp
	uploadTemp = func() string { n++; return fmt.Sprintf(".twin-up-%d", n) }
	t.Cleanup(func() { uploadTemp = old })
	out := filepath.Join(t.TempDir(), "mode")
	s, root := racedSource(t, "", "Open|/.twin-up-1/.twin-up-2|statdir|/.twin-up-1|"+out)
	local := t.TempDir()
	writeFiles(t, local, "secret", "f")
	if _, err := uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, "f")), s, "/", "/", noProgress{}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, out); got != "drwx------" {
		t.Errorf("staging folder %q while the file was made in it", got)
	}
	if readFile(t, filepath.Join(root, "f")) != "secret" {
		t.Error("not copied")
	}
	assertNoUploadTemp(t, root)
}

// A new folder whose copy is cancelled is named in the error, with the mode it is left as.
func TestUploadCancelNamesTheFolderLeft(t *testing.T) {
	s, _ := connectedSource(t, "")
	local := t.TempDir()
	mkdirs(t, local, "n")
	writeFiles(t, filepath.Join(local, "n"), strings.Repeat("h", copyChunk+copyChunk/2), "chunks")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := uploadBatch(ctx, cleanBatch(fileNamed(t, local, "n")), s, "/", "/", cancelAfterBytes{cancel: cancel})
	if !isCancel(err) || !strings.Contains(err.Error(), "fakehost:/n was left owner-only (0700) with the time of now") {
		t.Errorf("error %v", err)
	}
}
