package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// A folder a pane listed that leads elsewhere by the time an operation runs (another user
// swapped it for a symlink to the user's own files) is never acted in.

// redirectTree makes, on the server, /tmp (sticky, writable by all), /tmp/xdir (writable by
// all: someone else's, in effect) holding proj/a and notes, and the user's /home/u with
// proj/a and notes of its own.
func redirectTree(t *testing.T, root string) {
	t.Helper()
	mkdirs(t, root, "tmp/xdir/proj", "home/u/proj")
	if err := os.Chmod(filepath.Join(root, "tmp"), os.ModeSticky|0o777); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(root, "tmp", "xdir"), 0o777); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, filepath.Join(root, "tmp", "xdir"), "theirs", "notes")
	writeFiles(t, filepath.Join(root, "tmp", "xdir", "proj"), "theirs", "a")
	writeFiles(t, filepath.Join(root, "home", "u"), "precious", "notes")
	writeFiles(t, filepath.Join(root, "home", "u", "proj"), "precious", "a")
}

// assertPrecious fails if the user's own files changed.
func assertPrecious(t *testing.T, root string) {
	t.Helper()
	for _, p := range []string{"home/u/notes", "home/u/proj/a"} {
		if got := readFile(t, filepath.Join(root, p)); got != "precious" {
			t.Errorf("%s: %q", p, got)
		}
	}
}

// Listed, then swapped: a delete is refused before it asks, and the job refuses it too.
func TestSFTPDeleteRedirectedSinceListed(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	redirectTree(t, root)
	m = connectLeft(t, m, fakeHost, "/tmp/xdir")
	if m.leftPane.realDir != "/tmp/xdir" {
		t.Fatalf("realDir %q", m.leftPane.realDir)
	}
	proj := remoteEntry(t, m.leftPane, "proj")
	swapForLink(t, filepath.Join(root, "tmp/xdir"), "../home/u")
	for _, k := range []tea.KeyPressMsg{delKey, trashKey} {
		m.errLog = nil
		m = send(t, cursorTo(t, m, "proj"), k)
		assertLog(t, m, "fakehost:/tmp/xdir changed since it was listed: it leads to another folder now; Ctrl+R")
		if top(m) != nil {
			t.Errorf("%s asked: %T", k, top(m))
		}
	}
	s := m.leftPane.source.(*sftpSource)
	msg := s.deleteFiles(context.Background(), "/tmp/xdir", m.leftPane.realDir, []file{proj}, noProgress{})
	if msg.err == nil || !strings.Contains(msg.err.Error(), "changed since it was listed") || len(msg.deleted) != 0 {
		t.Errorf("job: %v", msg.err)
	}
	assertPrecious(t, root)
}

// A pane on a symlink someone else owns in a sticky folder (which they can swap at any time)
// deletes nothing, though the folder it leads to is the user's; through the user's own link
// there, it asks.
func TestSFTPDeleteThroughSomeoneElsesLink(t *testing.T) {
	for _, theirs := range []bool{true, false} {
		mode := ""
		if theirs {
			mode = "owner:/tmp/xlink"
		}
		m, root, _ := remoteModel(t, mode)
		redirectTree(t, root)
		if err := os.Symlink("../home/u", filepath.Join(root, "tmp", "xlink")); err != nil {
			t.Fatal(err)
		}
		m = connectLeft(t, m, fakeHost, "/tmp/xlink")
		if m.leftPane.realDir != "/home/u" {
			t.Fatalf("realDir %q", m.leftPane.realDir)
		}
		m = send(t, cursorTo(t, m, "proj"), delKey)
		if theirs {
			assertLog(t, m, "other users can change folders on fakehost:/tmp/xlink; Twin does not delete there")
			if top(m) != nil {
				t.Errorf("asked: %T", top(m))
			}
		} else if _, ok := top(m).(confirmModal); !ok {
			t.Errorf("not asked: %T %+v", top(m), m.errLog)
		}
		assertPrecious(t, root)
	}
}

// Listed, then swapped: a rename is refused.
func TestSFTPRenameRedirectedSinceListed(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	redirectTree(t, root)
	m = connectLeft(t, m, fakeHost, "/tmp/xdir")
	swapForLink(t, filepath.Join(root, "tmp/xdir"), "../home/u")
	m = send(t, cursorTo(t, m, "notes"), tea.KeyPressMsg{Code: tea.KeyF6, Mod: tea.ModShift})
	m = send(t, m, key('2'))
	m = send(t, m, press(tea.KeyEnter))
	assertLog(t, m, "fakehost:/tmp/xdir changed since it was listed")
	assertGone(t, filepath.Join(root, "home", "u", "notes2"))
	assertPrecious(t, root)
}

// Listed, then swapped: a copy into it, its plan and its batch, overwrites nothing in the
// folder it leads to now.
func TestUploadRedirectedSinceListed(t *testing.T) {
	m, root, local := uploadModel(t, "")
	redirectTree(t, root)
	mkdirs(t, root, "shared/u")
	writeFiles(t, filepath.Join(root, "shared", "u"), "shared", "notes")
	writeFiles(t, local, "local", "notes")
	m = send(t, m, press(tea.KeyTab)) // To the remote pane
	m = send(t, m, m.leftPane.loadDirectoryCmd(m.leftPane.source, "/shared/u", "")())
	if m.leftPane.realDir != "/shared/u" {
		t.Fatalf("realDir %q", m.leftPane.realDir)
	}
	s := m.leftPane.source.(*sftpSource)
	byName := conflictsByName(t, planUpload(localFS{}, []file{fileNamed(t, local, "notes")}, s, "/shared/u", "/shared/u"))
	swapForLink(t, filepath.Join(root, "shared/u"), "../home/u")

	m = send(t, m, press(tea.KeyTab)) // Back to the local pane
	m = send(t, m, m.rightPane.reloadCmd("")())
	m.errLog = nil
	m = send(t, cursorTo2(t, m, "notes"), press(tea.KeyF5))
	assertLog(t, m, "fakehost:/shared/u changed since it was listed")
	if top(m) != nil {
		t.Errorf("%T opened", top(m))
	}
	_, err := uploadBatch(context.Background(), []transferItem{byName["notes"].overwrite()}, s, "/shared/u", "/shared/u", noProgress{})
	if err == nil || !strings.Contains(err.Error(), "changed since it was listed") || !strings.Contains(err.Error(), "nothing was copied") {
		t.Errorf("batch: %v", err)
	}
	assertPrecious(t, root)
}

// A folder whose mode or owner changed since it was listed is not deleted.
func TestListedStillComparesModeAndOwner(t *testing.T) {
	s, root := connectedSource(t, "")
	mkdirs(t, root, "d")
	d := listedEntry(t, s, "/", "d")
	if err := os.Chmod(filepath.Join(root, "d"), 0o700); err != nil {
		t.Fatal(err)
	}
	msg := s.deleteFiles(context.Background(), "/", "/", []file{d}, noProgress{})
	if msg.err == nil || !strings.Contains(msg.err.Error(), "d changed since it was listed") {
		t.Errorf("mode: %v", msg.err)
	}
	other := d
	other.Owner = "4242"
	other.Mode = d.Mode&^0o777 | 0o700
	msg = s.deleteFiles(context.Background(), "/", "/", []file{other}, noProgress{})
	if msg.err == nil || !strings.Contains(msg.err.Error(), "d changed since it was listed") {
		t.Errorf("owner: %v", msg.err)
	}
	if _, err := os.Lstat(filepath.Join(root, "d")); err != nil {
		t.Error("deleted")
	}
}

// chainTree makes /home/u/{A,B}/build, the user's /home/u/link → ../x/foo, and in /home/x,
// writable by all (someone else's, in effect), foo → ../u/B; and the user's own /home/u/own
// → B.
func chainTree(t *testing.T, root string) {
	t.Helper()
	mkdirs(t, root, "home/u/A/build", "home/u/B/build", "home/x")
	writeFiles(t, filepath.Join(root, "home", "u", "A", "build"), "A", "out")
	writeFiles(t, filepath.Join(root, "home", "u", "B", "build"), "B", "out")
	if err := os.Chmod(filepath.Join(root, "home", "x"), 0o777); err != nil {
		t.Fatal(err)
	}
	for _, l := range [][2]string{{"../x/foo", "home/u/link"}, {"../u/B", "home/x/foo"}, {"B", "home/u/own"}} {
		if err := os.Symlink(l[0], filepath.Join(root, l[1])); err != nil {
			t.Fatal(err)
		}
	}
}

// assertBuilds fails unless both build folders are whole.
func assertBuilds(t *testing.T, root string) {
	t.Helper()
	for _, d := range []string{"A", "B"} {
		if got := readFile(t, filepath.Join(root, "home", "u", d, "build", "out")); got != d {
			t.Errorf("%s/build: %q", d, got)
		}
	}
}

// A path through the user's link to a link in someone else's folder is refused, whatever it
// leads to: they can re-point it at any time.
func TestSFTPDeleteThroughALinkChain(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	chainTree(t, root)
	m = connectLeft(t, m, fakeHost, "/home/u/link")
	if m.leftPane.realDir != "/home/u/B" {
		t.Fatalf("realDir %q", m.leftPane.realDir)
	}
	if f := remoteEntry(t, m.leftPane, "build"); f.Path != "/home/u/link/build" {
		t.Errorf("shown as %q", f.Path)
	}
	m = send(t, cursorTo(t, m, "build"), delKey)
	assertLog(t, m, "other users can change folders on fakehost:/home/u/link; Twin does not delete there")
	if top(m) != nil {
		t.Errorf("asked: %T", top(m))
	}
	assertBuilds(t, root)
}

// The link re-pointed while the folder is listed: the listing says so, records no folder,
// and nothing is deleted in either.
func TestSFTPLinkRepointedWhileListed(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	t.Setenv(fakeSSHRace, "List|/home/u/|swap|/home/x/foo|../u/A")
	chainTree(t, root)
	m = connectLeft(t, m, fakeHost, "/home/u/link")
	if m.leftPane.realDir != "" {
		t.Fatalf("realDir %q", m.leftPane.realDir)
	}
	assertLog(t, m, "/home/u/link changed while it was listed; Ctrl+R lists it again")
	m.errLog = nil
	m = send(t, cursorTo(t, m, "build"), delKey)
	assertLog(t, m, "fakehost:/home/u/link: could not tell which folder this is")
	if top(m) != nil {
		t.Errorf("asked: %T", top(m))
	}
	assertBuilds(t, root)
}

// Through the user's own link in the user's own folder, the folder listed is the one acted
// in: B's build goes, A's stays.
func TestSFTPDeleteThroughTheUsersOwnLink(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	chainTree(t, root)
	m = connectLeft(t, m, fakeHost, "/home/u/own")
	m = send(t, cursorTo(t, m, "build"), delKey)
	if _, ok := top(m).(confirmModal); !ok {
		t.Fatalf("not asked: %T %+v", top(m), m.errLog)
	}
	m = send(t, m, key('y'))
	assertGone(t, filepath.Join(root, "home", "u", "B", "build"))
	if readFile(t, filepath.Join(root, "home", "u", "A", "build", "out")) != "A" {
		t.Error("A's build went")
	}
	if len(m.errLog) != 0 {
		t.Errorf("log %+v", m.errLog)
	}
}
