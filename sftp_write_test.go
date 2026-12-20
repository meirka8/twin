package main

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// remoteModel is sftpModel with the left pane, active, on the fake's "/".
func remoteModel(t *testing.T, mode string) (m model, root, local string) {
	t.Helper()
	m, root, _, local = sftpModel(t, mode)
	return m, root, local
}

// F7 on an SFTP pane makes the folder on the server, with the cursor on it; a taken name is
// refused, and nothing goes on the undo stack.
func TestSFTPMkdir(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	writeFiles(t, root, "x", "taken")
	m = connectLeft(t, m, fakeHost, "/")
	m = send(t, m, press(tea.KeyF7))
	for _, r := range "new" {
		m = send(t, m, key(r))
	}
	m = send(t, m, press(tea.KeyEnter))
	if info, err := os.Lstat(filepath.Join(root, "new")); err != nil || !info.IsDir() {
		t.Fatalf("not made: %v %+v", err, m.errLog)
	}
	if f, ok := m.leftPane.cursorFile(); !ok || f.Name != "new" {
		t.Errorf("cursor on %+v", f)
	}
	if len(m.undo.entries) != 0 {
		t.Errorf("undo %+v", m.undo.entries)
	}
	s := m.leftPane.source.(*sftpSource)
	for _, name := range []string{"taken", "new"} {
		if err := s.mkdir(context.Background(), "/", name); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := s.mkdir(context.Background(), "/", "a\x00b"); err == nil {
		t.Error("a NUL went to the server")
	}
	if readFile(t, filepath.Join(root, "taken")) != "x" {
		t.Error("the file changed")
	}
}

// Shift+F6 on an SFTP pane renames the entry on the server; a taken name, an entry changed
// since it was listed and two entries at once are refused.
func TestSFTPRename(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	writeFiles(t, root, "x", "f", "taken")
	m = connectLeft(t, m, fakeHost, "/")
	m = send(t, cursorTo(t, m, "f"), tea.KeyPressMsg{Code: tea.KeyF6, Mod: tea.ModShift})
	m = send(t, m, press(tea.KeyBackspace))
	m = send(t, m, key('g'))
	m = send(t, m, press(tea.KeyEnter))
	if readFile(t, filepath.Join(root, "g")) != "x" {
		t.Fatalf("not renamed: %+v", m.errLog)
	}
	assertGone(t, filepath.Join(root, "f"))
	if f, ok := m.leftPane.cursorFile(); !ok || f.Name != "g" || len(m.undo.entries) != 0 {
		t.Errorf("cursor on %+v, undo %+v", f, m.undo.entries)
	}
	if jobs := m.jobs.list(); len(jobs) == 0 || jobs[len(jobs)-1].kind != jobRename {
		t.Errorf("jobs %+v, want a rename", jobs)
	} else if row := m.jobRow(jobs[len(jobs)-1]); row.what != "rename in " || !strings.HasSuffix(row.where, ":/") {
		t.Errorf("the strip says %q %q, want rename in host:/", row.what, row.where)
	}

	s := m.leftPane.source.(*sftpSource)
	g := remoteEntry(t, m.leftPane, "g")
	if err := s.rename(context.Background(), g, "/", "taken"); err == nil || !strings.Contains(err.Error(), "taken already exists; nothing was renamed") {
		t.Errorf("taken: %v", err)
	}
	writeFiles(t, root, "longer now", "g")
	if err := s.rename(context.Background(), g, "/", "h"); err == nil || !strings.Contains(err.Error(), "changed since it was listed") {
		t.Errorf("changed: %v", err)
	}
	assertGone(t, filepath.Join(root, "h"))
	if readFile(t, filepath.Join(root, "taken")) != "x" {
		t.Error("taken was replaced")
	}

	m = send(t, m, m.leftPane.reloadCmd("")())
	m.errLog = nil
	m = send(t, cursorTo(t, m, "g"), press(tea.KeyInsert))
	m = send(t, cursorTo(t, m, "taken"), press(tea.KeyInsert))
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyF6, Mod: tea.ModShift})
	assertLog(t, m, "Multi-Rename works on the local filesystem only, not on fakehost")
	if top(m) != nil {
		t.Errorf("%T opened", top(m))
	}
}

// remoteTree makes d/{a, sub/b, ln → ../outside} and outside/keep on the server.
func remoteTree(t *testing.T, root string) {
	t.Helper()
	mkdirs(t, root, "d/sub", "outside")
	writeFiles(t, filepath.Join(root, "d"), "alpha", "a")
	writeFiles(t, filepath.Join(root, "d", "sub"), "beta", "b")
	writeFiles(t, filepath.Join(root, "outside"), "keep", "keep")
	if err := os.Symlink("../outside", filepath.Join(root, "d", "ln")); err != nil {
		t.Fatal(err)
	}
}

// Shift+F8 on an SFTP pane asks, saying there is no trash, and deletes a folder with all in
// it; a symlink to a folder inside goes as a link, what it points to stays.
func TestSFTPDelete(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	remoteTree(t, root)
	m = connectLeft(t, m, fakeHost, "/")
	m = send(t, cursorTo(t, m, "d"), delKey)
	c, ok := top(m).(confirmModal)
	if !ok || !strings.Contains(c.prompt, "Delete folder d and everything in it? There is no trash on fakehost") {
		t.Fatalf("%T on top: %+v", top(m), c)
	}
	m = send(t, m, key('y'))
	assertGone(t, filepath.Join(root, "d"))
	if readFile(t, filepath.Join(root, "outside", "keep")) != "keep" {
		t.Error("deleted through the link")
	}
	if len(m.errLog) != 0 {
		t.Errorf("log %+v", m.errLog)
	}
	if f, ok := m.leftPane.cursorFile(); !ok || f.Name != "outside" {
		t.Errorf("cursor on %+v", f)
	}
}

// F8 on an SFTP pane never deletes at once: it asks "delete for good?", which y does not
// answer, and only Shift+Delete confirms.
func TestSFTPTrashKeyAsks(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	writeFiles(t, root, "x", "f")
	m = connectLeft(t, m, fakeHost, "/")
	m = send(t, cursorTo(t, m, "f"), trashKey)
	c, ok := top(m).(asyncConfirm)
	if !ok || c.title != "No trash on fakehost: delete for good?" {
		t.Fatalf("%T on top", top(m))
	}
	for _, k := range []tea.KeyPressMsg{key('y'), trashKey, press(tea.KeyF8)} {
		m = send(t, m, k)
	}
	if readFile(t, filepath.Join(root, "f")) != "x" {
		t.Fatal("deleted without the delete key")
	}
	if _, ok := top(m).(asyncConfirm); !ok {
		t.Fatalf("%T on top", top(m))
	}
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyDelete, Mod: tea.ModShift})
	assertGone(t, filepath.Join(root, "f"))
	if top(m) != nil {
		t.Errorf("%T on top", top(m))
	}
	// Esc keeps it.
	writeFiles(t, root, "x", "g")
	m = send(t, m, m.leftPane.reloadCmd("")())
	m = send(t, cursorTo(t, m, "g"), trashKey)
	m = send(t, m, press(tea.KeyEscape))
	if readFile(t, filepath.Join(root, "g")) != "x" || top(m) != nil {
		t.Error("not kept")
	}
}

// A remote delete refuses an entry changed since it was listed, a file or one inside a
// folder (which then stays with it), stops between entries when cancelled, and at its cap.
func TestSFTPDeleteRefusesAndStops(t *testing.T) {
	s, root := connectedSource(t, "")
	remoteTree(t, root)
	writeFiles(t, root, "x", "f")
	listed, err := s.List("/")
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]file{}
	for _, f := range listed {
		byName[f.Name] = f
	}
	writeFiles(t, root, "longer", "f")
	msg := s.deleteFiles(context.Background(), "/", "/", []file{byName["f"]}, noProgress{})
	if msg.err == nil || !strings.Contains(msg.err.Error(), "delete f: f changed since it was listed") || len(msg.deleted) != 0 {
		t.Errorf("changed: %+v", msg)
	}
	if readFile(t, filepath.Join(root, "f")) != "longer" {
		t.Error("deleted")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	msg = s.deleteFiles(ctx, "/", "/", []file{byName["d"], byName["f"]}, noProgress{})
	if !isCancel(msg.err) || len(msg.deleted) != 0 {
		t.Errorf("cancelled: %+v", msg)
	}

	old := sftpDeleteMax
	sftpDeleteMax = 3
	t.Cleanup(func() { sftpDeleteMax = old })
	msg = s.deleteFiles(context.Background(), "/", "/", []file{byName["d"], byName["outside"]}, noProgress{})
	if msg.err == nil || !strings.Contains(msg.err.Error(), "stopped") || !strings.Contains(msg.err.Error(), "2 of 2 items not deleted") {
		t.Errorf("cap: %v", msg.err)
	}
	if readFile(t, filepath.Join(root, "outside", "keep")) != "keep" {
		t.Error("went past the cap")
	}
	sftpDeleteMax = old

	// A file of the folder unreadable to the server's listing is no matter; one that cannot
	// be removed keeps its folder.
	if os.Geteuid() != 0 {
		sub := filepath.Join(root, "d", "sub")
		if err := os.Chmod(sub, 0o555); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(sub, 0o755) })
		msg = s.deleteFiles(context.Background(), "/", "/", []file{byName["d"]}, noProgress{})
		if msg.err == nil || !strings.Contains(msg.err.Error(), "delete d/sub/b: remove fakehost:/d/sub/b") || !strings.Contains(msg.err.Error(), "delete d: not all of it") {
			t.Errorf("error %v", msg.err)
		}
		if readFile(t, filepath.Join(sub, "b")) != "beta" {
			t.Error("b went")
		}
		assertGone(t, filepath.Join(root, "d", "a"))
	}
}

// What an SFTP pane does not do is refused: chmod, links, packing into it, a move out.
func TestSFTPRefusesTheRest(t *testing.T) {
	m, root, local := remoteModel(t, "")
	writeFiles(t, root, "x", "f")
	writeFiles(t, local, "y", "g")
	m = send(t, m, m.rightPane.reloadCmd("")())
	m = connectLeft(t, m, fakeHost, "/")
	m = cursorTo(t, m, "f")
	for _, name := range []string{"chmod", "chown", "symlink", "hardlink", "new_file", "multi_rename", "edit", "shell"} {
		i := slices.IndexFunc(m.actions, func(a action) bool { return a.name == name })
		if i < 0 {
			t.Fatalf("no action %s", name)
		}
		m2 := m
		m2.errLog = nil
		cmd := m2.actions[i].run(&m2)
		if cmd != nil {
			m2 = send(t, m2, cmd())
		}
		assertLog(t, m2, "works on the local filesystem only, not on fakehost")
		if top(m2) != nil {
			t.Errorf("%s opened %T", name, top(m2))
		}
	}
	// Pack from the local pane into the server.
	m = send(t, m, press(tea.KeyTab))
	m.errLog = nil
	m = send(t, cursorTo2(t, m, "g"), tea.KeyPressMsg{Code: tea.KeyF5, Mod: tea.ModAlt})
	assertLog(t, m, "works on the local filesystem only, not on fakehost")
	if top(m) != nil {
		t.Errorf("%T opened", top(m))
	}
}
