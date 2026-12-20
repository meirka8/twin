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

// A remote pane whose folder is gone climbs to its parent and records that real folder, so
// it can act there.
func TestSFTPClimbRecordsTheRealFolder(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	mkdirs(t, root, "a/b")
	writeFiles(t, filepath.Join(root, "a"), "x", "f")
	m = connectLeft(t, m, fakeHost, "/a/b")
	if err := os.Remove(filepath.Join(root, "a", "b")); err != nil {
		t.Fatal(err)
	}
	cmd := m.leftPane.refreshCmd("")
	m = send(t, m, cmd())
	if m.leftPane.path != "/a" || m.leftPane.realDir != "/a" {
		t.Fatalf("pane on %q, realDir %q", m.leftPane.path, m.leftPane.realDir)
	}
	m = send(t, cursorTo(t, m, "f"), delKey)
	if _, ok := top(m).(confirmModal); !ok {
		t.Errorf("not asked: %T %+v", top(m), m.errLog)
	}
}

// A reload whose first REALPATH fails for the connection keeps what the pane shows, says
// why, and lists nothing over another link.
func TestSFTPListingStopsAtALostConnection(t *testing.T) {
	m, root, log, _ := sftpModel(t, "")
	writeFiles(t, root, "x", "f")
	m = connectLeft(t, m, fakeHost, "/")
	s := m.leftPane.source.(*sftpSource)
	killLinks(t, s)
	t.Setenv(fakeSSHMode, "refused")
	before := len(fakeArgvs(t, log))
	m.errLog = nil
	cmd := m.leftPane.reloadCmd("")
	m = send(t, m, cmd())
	if !slices.ContainsFunc(m.leftPane.all, func(f file) bool { return f.Name == "f" }) {
		t.Error("the listing was dropped")
	}
	if len(m.errLog) == 0 {
		t.Error("nothing said")
	}
	// The dead link fails the REALPATH; no listing is tried over another one.
	if n := len(fakeArgvs(t, log)) - before; n != 0 {
		t.Errorf("%d dials", n)
	}
	if !slices.ContainsFunc(m.errLog, func(e logEntry) bool { return strings.Contains(e.text, "connection was lost") }) {
		t.Errorf("log %+v", m.errLog)
	}
}

// A pane on a symlinked folder lists its entries under the pane's own path, ".." goes to the
// path's parent, and a new folder or a renamed entry gets the cursor.
func TestSFTPPaneOnALinkedFolder(t *testing.T) {
	m, root, _ := remoteModel(t, "")
	mkdirs(t, root, "p/real", "q")
	writeFiles(t, filepath.Join(root, "p", "real"), "x", "f")
	if err := os.Symlink("../p/real", filepath.Join(root, "q", "lnk")); err != nil {
		t.Fatal(err)
	}
	m = connectLeft(t, m, fakeHost, "/q/lnk")
	if m.leftPane.realDir != "/p/real" {
		t.Fatalf("realDir %q", m.leftPane.realDir)
	}
	if f := remoteEntry(t, m.leftPane, "f"); f.Path != "/q/lnk/f" {
		t.Errorf("f at %q", f.Path)
	}
	if up := m.leftPane.files[0]; !up.IsParent || up.Path != "/q" {
		t.Errorf(".. is %+v", up)
	}

	m = send(t, m, press(tea.KeyF7))
	for _, r := range "new" {
		m = send(t, m, key(r))
	}
	m = send(t, m, press(tea.KeyEnter))
	if f, ok := m.leftPane.cursorFile(); !ok || f.Path != "/q/lnk/new" {
		t.Errorf("cursor on %+v %+v", f, m.errLog)
	}
	if info, err := os.Lstat(filepath.Join(root, "p", "real", "new")); err != nil || !info.IsDir() {
		t.Errorf("not made: %v", err)
	}

	m = send(t, cursorTo(t, m, "f"), tea.KeyPressMsg{Code: tea.KeyF6, Mod: tea.ModShift})
	m = send(t, m, press(tea.KeyBackspace))
	m = send(t, m, key('g'))
	m = send(t, m, press(tea.KeyEnter))
	if f, ok := m.leftPane.cursorFile(); !ok || f.Path != "/q/lnk/g" {
		t.Errorf("cursor on %+v %+v", f, m.errLog)
	}
	if readFile(t, filepath.Join(root, "p", "real", "g")) != "x" {
		t.Error("not renamed")
	}

	m = send(t, cursorTo(t, m, ".."), press(tea.KeyEnter))
	if m.leftPane.path != "/q" {
		t.Errorf("went up to %q", m.leftPane.path)
	}
}

// A top-level item with a backslash is refused, and named once.
func TestUploadBackslashItemNamedOnce(t *testing.T) {
	s, root := connectedSource(t, "")
	local := t.TempDir()
	writeFiles(t, local, "x", `a\b`)
	_, err := uploadBatch(context.Background(), cleanBatch(fileNamed(t, local, `a\b`)), s, "/", "/", noProgress{})
	if err == nil || strings.Count(err.Error(), `a\b`) != 1 || !strings.Contains(err.Error(), `a\b has a backslash`) {
		t.Errorf("error %v", err)
	}
	if got := entries(t, root); len(got) != 0 {
		t.Errorf("copied %q", got)
	}
}

// Remote jobs are keyed by the real folder listed, so jobs on one folder under two paths
// wait for each other.
func TestRemoteJobsKeyedByTheRealFolder(t *testing.T) {
	s, _ := connectedSource(t, "")
	local := t.TempDir()
	writeFiles(t, local, "x", "f")
	up := transferJobTo(localFS{}, cleanBatch(fileNamed(t, local, "f")), s, "/q/lnk", fileID{}, "/p/real", false, copyOptions{})
	del := deleteJobIn(s, "/p/real", "/p/real", []file{{Name: "f", Path: "/p/real/f"}})
	ren := renameJobIn(0, s, file{Name: "f", Path: "/q/lnk/f"}, fileID{}, "/p/real", "g")
	for _, k := range []string{"sftp://fakehost/p/real", "sftp://fakehost/p/real/f"} {
		if !slices.Contains(up.keys, k) {
			t.Errorf("upload keys %v", up.keys)
		}
	}
	if !slices.Contains(ren.keys, "sftp://fakehost/p/real/f") || !slices.Contains(ren.keys, "sftp://fakehost/p/real/g") {
		t.Errorf("rename keys %v", ren.keys)
	}
	if !overlap(virtualJobPaths(up.keys), virtualJobPaths(del.keys)) || !overlap(virtualJobPaths(ren.keys), virtualJobPaths(del.keys)) {
		t.Error("they do not overlap")
	}
}
