package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// trashed trashes the files names of dir, failing the test if one does not go.
func trashed(t *testing.T, dir string, names ...string) []trashedItem {
	t.Helper()
	var items []trashedItem
	for _, n := range names {
		it, err := trashFile(context.Background(), fileNamed(t, dir, n))
		if err != nil {
			t.Fatal(err)
		}
		items = append(items, it)
	}
	return items
}

// trashBrowser is a home trash holding the files names, trashed from dir, and a model whose
// left pane is on the trash (opened from the favorites) and right pane on other, an empty
// directory.
func trashBrowser(t *testing.T, names ...string) (trash, dir, other string, m model) {
	t.Helper()
	trash = homeTrash(t)
	dir, other = realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, dir, "data", names...)
	trashed(t, dir, names...)
	m = newTestModel(t, dir, other)
	return trash, dir, other, openTrashPane(t, m)
}

// openTrashPane opens the trash in the left pane through the favorites, where it comes
// after the favorites (none here).
func openTrashPane(t *testing.T, m model) model {
	t.Helper()
	m.favorites = nil
	m = send(t, m, alt('f'))
	m = send(t, m, press(tea.KeyEnter))
	if top(m) != nil || !isTrash(m.leftPane.source) || m.leftPane.path != trashRoot {
		t.Fatalf("trash not opened: %T open, pane on %#v at %s, log %+v", top(m), m.leftPane.source, m.leftPane.path, m.errLog)
	}
	return m
}

// entryNamed is the entry of the left pane called name.
func entryNamed(t *testing.T, m model, name string) file {
	t.Helper()
	for _, f := range m.leftPane.files {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("%s not in the left pane: %s", name, names(m.leftPane.files))
	return file{}
}

// assertLog fails unless the log has a line containing want.
func assertLog(t *testing.T, m model, want string) {
	t.Helper()
	if !slices.ContainsFunc(m.errLog, func(e logEntry) bool { return strings.Contains(e.text, want) }) {
		t.Errorf("no %q in the log %+v", want, m.errLog)
	}
}

func TestTrashListsHomeAndMountTrashesWithBadRecords(t *testing.T) {
	home := homeTrash(t)
	dir := realDir(t, t.TempDir())
	top := realDir(t, t.TempDir())
	onMount := filepath.Join(top, "docs")
	mkdirs(t, top, "docs")
	writeFiles(t, dir, "home data", "a")
	writeFiles(t, onMount, "mount data", "b")
	fakeTop(t, top)
	fakeMounts(t, top)
	trashed(t, dir, "a")
	mounted := trashed(t, onMount, "b")[0]
	own := filepath.Join(top, ".Trash-"+strconv.Itoa(os.Getuid()))
	if mounted.trashDir != own {
		t.Fatalf("b went to %s", mounted.trashDir)
	}
	// Bad records: one that does not parse, one without its file, a file without one.
	writeFiles(t, filepath.Join(home, "files"), "x", "bad", "orphan")
	writeFiles(t, filepath.Join(home, "info"), "garbage", "bad.trashinfo")
	writeFiles(t, filepath.Join(home, "info"), "[Trash Info]\nPath=/gone/ghost\nDeletionDate=2026-01-02T03:04:05\n", "ghost.trashinfo")

	m := openTrashPane(t, newTestModel(t, dir, dir))
	if got := names(m.leftPane.files); got != ".. a b bad ghost orphan" {
		t.Fatalf("listing %q", got)
	}
	a, b := entryNamed(t, m, "a"), entryNamed(t, m, "b")
	if a.Path != filepath.Join(home, "files", "a") || a.Trash.originalPath != filepath.Join(dir, "a") || a.Trash.err != nil || a.Trash.deleted.IsZero() {
		t.Errorf("a: %+v %+v", a, a.Trash)
	}
	if b.Path != mounted.filesPath() || b.Trash.originalPath != filepath.Join(onMount, "b") || b.Trash.top != top || !b.ID.same(mounted.id) {
		t.Errorf("b: %+v %+v", b, b.Trash)
	}
	for _, n := range []string{"bad", "ghost", "orphan"} {
		if f := entryNamed(t, m, n); f.Trash == nil || f.Trash.err == nil {
			t.Errorf("%s has no error: %+v", n, f.Trash)
		}
	}
	if ghost := entryNamed(t, m, "ghost"); ghost.Trash.originalPath != "/gone/ghost" || ghost.ID.known() {
		t.Errorf("ghost %+v", ghost)
	}
	m.width = 200 // The status line whole
	m = cursorTo(t, m, "bad")
	if status := ansi.Strip(m.statusBarView()); !strings.Contains(status, "! ") || !strings.Contains(status, "Trash Info") {
		t.Errorf("status of bad: %q", status)
	}
	m = cursorTo(t, m, "a")
	if status := ansi.Strip(m.statusBarView()); !strings.Contains(status, "from "+filepath.Join(dir, "a")) || !strings.Contains(status, "trashed ") {
		t.Errorf("status of a: %q", status)
	}
	if screen := ansi.Strip(m.render()); !strings.Contains(screen, "!bad") || !strings.Contains(screen, "!orphan") {
		t.Errorf("no error marks:\n%s", screen)
	}
	if !strings.Contains(ansi.Strip(m.render()), "┌─ Trash ") {
		t.Errorf("header:\n%s", m.render())
	}
}

func TestTrashOriginColumnInAWidePane(t *testing.T) {
	_, dir, _, m := trashBrowser(t, "a")
	m = send(t, m, tea.WindowSizeMsg{Width: 140, Height: 20})
	m.home = filepath.Dir(dir)
	screen := ansi.Strip(m.render())
	if !strings.Contains(screen, "~/"+filepath.Base(dir)) || strings.Contains(screen, "-rw") {
		t.Errorf("no origin column in place of the permissions:\n%s", screen)
	}
}

func TestTrashPaneLeavesBackToWhereItCameFrom(t *testing.T) {
	for _, k := range []tea.KeyPressMsg{press(tea.KeyEscape), press(tea.KeyBackspace), press(tea.KeyEnter)} {
		t.Run(k.String(), func(t *testing.T) {
			_, dir, _, m := trashBrowser(t, "a")
			m.leftPane.cursor = 0 // ".." for Enter
			m = send(t, m, k)
			if _, ok := m.leftPane.source.(localFS); !ok || m.leftPane.path != dir {
				t.Errorf("pane on %#v at %s", m.leftPane.source, m.leftPane.path)
			}
		})
	}
	t.Run("gone", func(t *testing.T) {
		_, dir, _, m := trashBrowser(t, "a")
		if err := os.Remove(dir); err != nil {
			t.Fatal(err)
		}
		m = send(t, m, press(tea.KeyEscape))
		if _, ok := m.leftPane.source.(localFS); !ok || m.leftPane.path != filepath.Dir(dir) {
			t.Errorf("pane on %#v at %s", m.leftPane.source, m.leftPane.path)
		}
	})
	t.Run("search", func(t *testing.T) { // Esc clears a search first
		_, _, _, m := trashBrowser(t, "a")
		m = send(t, m, key('a'))
		m = send(t, m, press(tea.KeyEscape))
		if !isTrash(m.leftPane.source) || m.leftPane.search.Value() != "" {
			t.Errorf("pane on %#v, search %q", m.leftPane.source, m.leftPane.search.Value())
		}
	})
}

func TestTrashedFolderCanBeBrowsedAndLeft(t *testing.T) {
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "d/sub")
	writeFiles(t, filepath.Join(dir, "d"), "inner", "f")
	trashed(t, dir, "d")
	m := cursorTo(t, openTrashPane(t, newTestModel(t, dir, dir)), "d")
	m = send(t, m, press(tea.KeyEnter))
	inside := filepath.Join(trash, "files", "d")
	if m.leftPane.path != inside || names(m.leftPane.files) != ".. sub f" {
		t.Fatalf("pane at %s: %s, log %+v", m.leftPane.path, names(m.leftPane.files), m.errLog)
	}
	// Only whole items are restored or deleted for good.
	m = cursorTo(t, m, "f")
	m = send(t, m, alt('z'))
	assertLog(t, m, "inside a trashed folder")
	m = send(t, m, delKey)
	if top(m) != nil {
		t.Fatalf("%T open", top(m))
	}
	assertLog(t, m, "Delete: f is inside a trashed folder")
	// F3 views a file in it.
	m = send(t, m, press(tea.KeyF3))
	if p, ok := top(m).(previewModal); !ok || !strings.Contains(strings.Join(p.lines, "\n"), "inner") {
		t.Fatalf("preview %#v", top(m))
	}
	m = send(t, m, press(tea.KeyEscape))
	m.leftPane.cursor = 0
	m = send(t, m, press(tea.KeyEnter))
	if m.leftPane.path != trashRoot || cursorName(t, m.leftPane) != "d" { // On the folder it left
		t.Errorf("up to %s, on %s", m.leftPane.path, cursorName(t, m.leftPane))
	}
	if p, ok := (trashSource{}).Parent(filepath.Join(inside, "sub")); !ok || p != inside {
		t.Errorf("parent %s", p)
	}
	if _, err := (trashSource{}).List(dir); err == nil {
		t.Error("the trash listed a folder outside it")
	}
}

func TestRestore(t *testing.T) {
	trash, dir, _, m := trashBrowser(t, "a", "b", "c")
	m = send(t, cursorTo(t, m, "a"), alt('z'))
	if readFile(t, filepath.Join(dir, "a")) != "data" || len(m.errLog) != 0 {
		t.Fatalf("a not restored: log %+v", m.errLog)
	}
	assertGone(t, filepath.Join(trash, "files", "a"))
	assertGone(t, filepath.Join(trash, "info", "a.trashinfo"))
	if in := m.jobs.list(); in[len(in)-1].kind != jobRestore || in[len(in)-1].state != jobDone {
		t.Errorf("job %+v", in[len(in)-1])
	}
	if names(m.leftPane.files) != ".. b c" {
		t.Errorf("trash pane %s", names(m.leftPane.files))
	}

	// A selection, all of it.
	m = send(t, cursorTo(t, m, "b"), press(tea.KeyInsert))
	m = send(t, m, press(tea.KeyInsert))
	m = send(t, m, alt('z'))
	assertKept(t, dir, "a", "b", "c")
	assertInfos(t, trash)
	if len(m.errLog) != 0 || len(m.leftPane.selected) != 0 || names(m.leftPane.files) != ".." {
		t.Errorf("log %+v, selection %v, pane %s", m.errLog, m.leftPane.selected, names(m.leftPane.files))
	}
}

func TestRestoreRefusesAnOccupiedPlaceAndGoesOn(t *testing.T) {
	trash, dir, _, m := trashBrowser(t, "a", "b")
	writeFiles(t, dir, "new", "a")
	m = send(t, m, press(tea.KeyInsert)) // ..: not selected
	m = send(t, cursorTo(t, m, "a"), press(tea.KeyInsert))
	m = send(t, m, press(tea.KeyInsert)) // b
	m = send(t, m, alt('z'))
	if readFile(t, filepath.Join(dir, "a")) != "new" || readFile(t, filepath.Join(dir, "b")) != "data" {
		t.Error("a overwritten or b not restored")
	}
	inTrash(t, trash, "a")
	assertLog(t, m, "something else is there now; nothing was overwritten")
	if in := m.jobs.list(); in[len(in)-1].state != jobFailed {
		t.Errorf("job %v", in[len(in)-1].state)
	}
}

func TestRestoreSymlinkRestoresTheLink(t *testing.T) {
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "target", "t")
	if err := os.Symlink("t", filepath.Join(dir, "l")); err != nil {
		t.Fatal(err)
	}
	trashed(t, dir, "l")
	m := cursorTo(t, openTrashPane(t, newTestModel(t, dir, dir)), "l")
	if f := entryNamed(t, m, "l"); !f.IsSymlink {
		t.Errorf("l listed as %+v", f)
	}
	m = send(t, m, alt('z'))
	if target, err := os.Readlink(filepath.Join(dir, "l")); err != nil || target != "t" {
		t.Errorf("l: %q %v, log %+v", target, err, m.errLog)
	}
	assertInfos(t, trash)
}

func TestRestoreWhoseFolderIsGoneOffersTheOtherPane(t *testing.T) {
	setup := func(t *testing.T) (trash, other string, m model) {
		trash = homeTrash(t)
		dir, other := realDir(t, t.TempDir()), realDir(t, t.TempDir())
		mkdirs(t, dir, "sub")
		writeFiles(t, filepath.Join(dir, "sub"), "data", "x")
		trashed(t, filepath.Join(dir, "sub"), "x")
		if err := os.Remove(filepath.Join(dir, "sub")); err != nil {
			t.Fatal(err)
		}
		m = cursorTo(t, openTrashPane(t, newTestModel(t, dir, other)), "x")
		m = send(t, m, alt('z'))
		c, ok := top(m).(confirmModal)
		if !ok || !strings.Contains(c.prompt, "The folder of x is gone. Restore it into "+other+" instead?") {
			t.Fatalf("asked %#v", top(m))
		}
		assertLog(t, m, "its folder is gone")
		return trash, other, m
	}
	t.Run("yes", func(t *testing.T) {
		trash, other, m := setup(t)
		m = send(t, m, key('y'))
		if readFile(t, filepath.Join(other, "x")) != "data" || top(m) != nil {
			t.Errorf("not restored into %s: %T open, log %+v", other, top(m), m.errLog)
		}
		assertInfos(t, trash)
	})
	t.Run("no", func(t *testing.T) {
		trash, other, m := setup(t)
		m = send(t, m, key('n'))
		if top(m) != nil {
			t.Errorf("%T still open", top(m))
		}
		assertGone(t, filepath.Join(other, "x"))
		inTrash(t, trash, "x")
	})
	t.Run("keys typed before it came up", func(t *testing.T) {
		trash, other, m := setup(t)
		m.modals = nil
		advance := fakeKeyClock(&m)
		m.openBelow(newConfirmModal("Restore?", func(*model) tea.Cmd { t.Error("answered"); return nil }))
		m = send(t, m, key('y')) // Within the quiet spell
		advance(surfaceDelay / 2)
		m = send(t, m, key('y'))
		if _, ok := top(m).(confirmModal); !ok {
			t.Errorf("answered by keys typed too soon: %#v", top(m))
		}
		assertGone(t, filepath.Join(other, "x"))
		inTrash(t, trash, "x")
	})
	t.Run("other pane not local", func(t *testing.T) {
		trash := homeTrash(t)
		dir := realDir(t, t.TempDir())
		mkdirs(t, dir, "sub")
		writeFiles(t, filepath.Join(dir, "sub"), "data", "x")
		trashed(t, filepath.Join(dir, "sub"), "x")
		if err := os.Remove(filepath.Join(dir, "sub")); err != nil {
			t.Fatal(err)
		}
		m := openTrashPane(t, newTestModel(t, dir, dir))
		m = send(t, m, alt('i')) // Sync: the other pane on the trash too
		m = send(t, cursorTo(t, m, "x"), alt('z'))
		if top(m) != nil {
			t.Fatalf("asked %#v", top(m))
		}
		assertLog(t, m, "its folder is gone")
		inTrash(t, trash, "x")
	})
}

func TestCopyOutOfTheTrash(t *testing.T) {
	trash, dir, other, m := trashBrowser(t, "a")
	m = send(t, cursorTo(t, m, "a"), press(tea.KeyF5))
	if readFile(t, filepath.Join(other, "a")) != "data" || len(m.errLog) != 0 {
		t.Fatalf("not copied out: log %+v", m.errLog)
	}
	inTrash(t, trash, "a") // Still there: a copy
	assertGone(t, filepath.Join(dir, "a"))

	// Two items of the same name are refused, as they would land on the same place.
	writeFiles(t, dir, "second", "a")
	trashed(t, dir, "a")
	m = reload(t, m, "")
	for i, f := range m.leftPane.files {
		if !f.IsParent {
			m.leftPane.cursor = i
			m = send(t, m, press(tea.KeyInsert))
		}
	}
	m = send(t, m, press(tea.KeyF5))
	assertLog(t, m, "Copy: more than one of the items is called a")
	if readFile(t, filepath.Join(other, "a")) != "data" {
		t.Error("overwritten")
	}

	// Moving out is refused: that is restoring.
	m = send(t, cursorTo(t, m, "a"), press(tea.KeyF6))
	assertLog(t, m, "Move: the trash can only be restored from or copied out of")
	inTrash(t, trash, "a")
}

func TestNothingGoesIntoTheTrash(t *testing.T) {
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a", "b")
	trashed(t, dir, "a")
	m := load(t, newTestModel(t, dir, dir), true, trashSource{}, trashRoot) // The other pane on the trash
	m = cursorTo(t, m, "b")
	for _, k := range []tea.KeyPressMsg{press(tea.KeyF5), press(tea.KeyF6)} {
		m = send(t, m, k)
		if top(m) != nil {
			t.Fatalf("%T open", top(m))
		}
	}
	assertLog(t, m, "Copy: the trash can only be restored from")
	assertLog(t, m, "Move: the trash can only be restored from")
	assertKept(t, dir, "b")
	if _, err := os.Lstat(filepath.Join(trash, "files", "b")); err == nil {
		t.Error("b went into the trash")
	}
}

func TestTrashKeyInTheTrashExplains(t *testing.T) {
	trash, _, _, m := trashBrowser(t, "a")
	m, _ = hold(t, cursorTo(t, m, "a"), trashKey) // The notice, before it expires
	if top(m) != nil || !strings.Contains(m.notice, "in the trash already") || len(m.jobs.list()) != 0 {
		t.Errorf("%T open, notice %q, jobs %+v", top(m), m.notice, m.jobs.list())
	}
	inTrash(t, trash, "a")
	m = send(t, m, press(tea.KeyF7)) // Nor a folder made in it
	if top(m) != nil {
		t.Errorf("%T open", top(m))
	}
	assertLog(t, m, "MkDir: the trash can only be restored from")
}

func TestDeleteForGoodFromTheTrash(t *testing.T) {
	trash, dir, _, m := trashBrowser(t, "a", "b")
	m = send(t, cursorTo(t, m, "a"), delKey)
	c, ok := top(m).(confirmModal)
	if !ok || c.prompt != "Delete a from the trash for good?" {
		t.Fatalf("asked %#v", top(m))
	}
	m = send(t, m, key('y'))
	assertGone(t, filepath.Join(trash, "files", "a"))
	assertInfos(t, trash, "b.trashinfo")
	assertGone(t, filepath.Join(dir, "a"))
	if len(m.errLog) != 0 || names(m.leftPane.files) != ".. b" {
		t.Errorf("log %+v, pane %s", m.errLog, names(m.leftPane.files))
	}
}

func TestDeleteForGoodRecordsWithoutFiles(t *testing.T) {
	trash, _, _, m := trashBrowser(t, "a")
	writeFiles(t, filepath.Join(trash, "info"), "[Trash Info]\nPath=/gone/ghost\n", "ghost.trashinfo")
	writeFiles(t, filepath.Join(trash, "files"), "x", "orphan")
	m = reload(t, m, "")
	for _, n := range []string{"ghost", "orphan"} {
		m = send(t, cursorTo(t, m, n), delKey)
		m = send(t, m, key('y'))
	}
	assertInfos(t, trash, "a.trashinfo")
	assertGone(t, filepath.Join(trash, "files", "orphan"))
	if len(m.errLog) != 0 {
		t.Errorf("log %+v", m.errLog)
	}

	// A record whose file appears after it was listed keeps both.
	writeFiles(t, filepath.Join(trash, "info"), "[Trash Info]\nPath=/gone/late\n", "late.trashinfo")
	m = reload(t, m, "")
	writeFiles(t, filepath.Join(trash, "files"), "x", "late")
	m = send(t, cursorTo(t, m, "late"), delKey)
	m = send(t, m, key('y'))
	inTrash(t, trash, "late")
	assertLog(t, m, "listed without a file")
}

func TestDeleteFromTheTrashRefusesAnItemChangedSinceListed(t *testing.T) {
	trash, _, _, m := trashBrowser(t, "a", "b")
	m = send(t, cursorTo(t, m, "a"), press(tea.KeyInsert))
	m = send(t, m, press(tea.KeyInsert)) // b
	replace(t, filepath.Join(trash, "files", "a"), "swapped")
	m = send(t, m, delKey)
	m = send(t, m, key('y'))
	if readFile(t, filepath.Join(trash, "files", "a")) != "swapped" {
		t.Error("a replaced in the trash was deleted")
	}
	assertInfos(t, trash, "a.trashinfo")
	assertGone(t, filepath.Join(trash, "files", "b"))
	assertLog(t, m, "delete a from the trash: it changed in the trash since it was listed")
}

func TestDeleteFromTheTrashFailureHalfway(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root deletes anything")
	}
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "d/locked")
	writeFiles(t, filepath.Join(dir, "d", "locked"), "x", "f")
	writeFiles(t, dir, "data", "a", "z")
	trashed(t, dir, "a", "d", "z")
	locked := filepath.Join(trash, "files", "d", "locked")
	if err := os.Chmod(locked, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0700) })
	entries, err := listTrash(trash)
	if err != nil {
		t.Fatal(err)
	}
	_, err = removeTrashEntries(context.Background(), entries, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "delete d from the trash") || strings.Count(err.Error(), "\n") != 0 {
		t.Fatalf("err %v", err)
	}
	assertInfos(t, trash, "d.trashinfo") // What is left of d is still listed
	assertGone(t, filepath.Join(trash, "files", "a"))
	assertGone(t, filepath.Join(trash, "files", "z"))
	assertKept(t, locked, "f")
}

func TestTrashJobsStopOnCancel(t *testing.T) {
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a", "b")
	items := trashed(t, dir, "a", "b")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	msg := restoreItems(ctx, items, "", "restore", noProgress{})
	if !isCancel(msg.err) || msg.restored != 0 || !strings.Contains(msg.err.Error(), "2 of 2 items not restored") {
		t.Errorf("restore: %+v", msg)
	}
	entries, err := listTrash(trash)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := removeTrashEntries(ctx, entries, noProgress{}); !isCancel(err) || !strings.Contains(err.Error(), "2 of 2 items not deleted") {
		t.Errorf("delete: %v", err)
	}
	inTrash(t, trash, "a")
	inTrash(t, trash, "b")
}

func TestEmptyTrash(t *testing.T) {
	trash := homeTrash(t)
	dir, outside := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, outside, "keep", "precious")
	mkdirs(t, dir, "d")
	writeFiles(t, filepath.Join(dir, "d"), "12345", "f")
	if err := os.Symlink(outside, filepath.Join(dir, "d", "out")); err != nil { // Into a folder outside
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "precious"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "abc", "a", "b")
	trashed(t, dir, "a", "b", "d", "link")
	writeFiles(t, trash, "not an item", "beside") // In the trash directory, not in files/

	m := newTestModel(t, dir, dir)
	advance := fakeKeyClock(&m)
	m = emptyTrashKeys(t, m)
	c, ok := top(m).(asyncConfirm)
	if !ok {
		t.Fatalf("asked %#v, log %+v", top(m), m.errLog)
	}
	if body := strings.Join(c.body, "\n"); !strings.Contains(body, "4 items, ") || !strings.Contains(body, "in all, in "+trash+".") {
		t.Errorf("body:\n%s", body)
	}
	if c.title != "Empty the trash?" {
		t.Errorf("title %q", c.title)
	}
	// y does not empty it; only the permanent-delete keys do.
	advance(surfaceDelay)
	m = send(t, m, key('y'))
	inTrash(t, trash, "a")

	// Meanwhile b is swapped in the trash, and c trashed: both stay.
	replace(t, filepath.Join(trash, "files", "b"), "swapped")
	writeFiles(t, dir, "late", "c")
	trashed(t, dir, "c")
	m = confirmForGood(t, m, advance)
	assertInfos(t, trash, "b.trashinfo", "c.trashinfo")
	for _, gone := range []string{"a", "d", "link"} {
		assertGone(t, filepath.Join(trash, "files", gone))
	}
	assertLog(t, m, "delete b from the trash: it changed in the trash since it was listed")
	if readFile(t, filepath.Join(outside, "precious")) != "keep" || readFile(t, filepath.Join(trash, "beside")) != "not an item" {
		t.Error("something outside files/ and info/ was deleted")
	}
	if in := m.jobs.list(); in[len(in)-1].kind != jobDelete || !strings.HasPrefix(in[len(in)-1].title, "Empty the trash") {
		t.Errorf("job %+v", in[len(in)-1])
	}
}

func TestEmptyTrashWhenEmpty(t *testing.T) {
	homeTrash(t)
	m, _ := hold(t, newTestModel(t, t.TempDir(), t.TempDir()), planEmptyTrash(context.Background(), noProgress{}))
	if top(m) != nil || m.notice != "The trash is empty" {
		t.Errorf("%T open, notice %q", top(m), m.notice)
	}
}

// emptyTrashKeys runs Empty Trash from the palette.
func emptyTrashKeys(t *testing.T, m model) model {
	t.Helper()
	m = send(t, m, tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	m = typeText(t, m, "empty trash")
	return send(t, m, press(tea.KeyEnter))
}

func TestEmptyTrashCountIsAJobThatCanBeCancelled(t *testing.T) {
	trash, dir, _, m := trashBrowser(t, "a")
	// Started, not run: a second Empty Trash says so and starts nothing.
	m = send(t, m, tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	m = typeText(t, m, "empty trash")
	m, run := hold(t, m, press(tea.KeyEnter))
	in := m.jobs.list()
	if len(in) != 1 || in[0].kind != jobCount || !in[0].state.active() {
		t.Fatalf("jobs %+v", in)
	}
	m = send(t, m, tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	m = typeText(t, m, "empty trash")
	m, _ = hold(t, m, press(tea.KeyEnter))
	if len(m.jobs.list()) != 1 || !strings.Contains(m.notice, "Already counting") {
		t.Errorf("second count: jobs %+v, notice %q", m.jobs.list(), m.notice)
	}
	// Cancelled from the jobs panel's engine: nothing is asked, nothing deleted.
	m.jobs.cancel(in[0].id)
	m = send(t, m, run())
	if top(m) != nil {
		t.Errorf("asked %#v", top(m))
	}
	inTrash(t, trash, "a")
	assertGone(t, filepath.Join(dir, "a"))
	if got := m.jobs.list(); got[0].state != jobCancelled {
		t.Errorf("count job %v", got[0].state)
	}

	// A count cancelled while it walks stops and asks nothing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if msg := planEmptyTrash(ctx, noProgress{}); !isCancel(msg.err) || len(msg.entries) != 0 {
		t.Errorf("cancelled count %+v", msg)
	}
}

func TestDeletePromptWithAQuestionMarkInTheName(t *testing.T) {
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "why?")
	trashed(t, dir, "why?")
	m := send(t, cursorTo(t, openTrashPane(t, newTestModel(t, dir, dir)), "why?"), delKey)
	if c, ok := top(m).(confirmModal); !ok || c.prompt != "Delete why? from the trash for good?" {
		t.Fatalf("asked %#v", top(m))
	}
	if m = send(t, m, key('y')); len(m.errLog) != 0 {
		t.Errorf("log %+v", m.errLog)
	}
	assertInfos(t, trash)
}

func TestTrashPaneClimbsOutOfAFolderWhoseTrashIsGone(t *testing.T) {
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "d/sub")
	trashed(t, dir, "d")
	m := cursorTo(t, openTrashPane(t, newTestModel(t, dir, dir)), "d")
	m = send(t, m, press(tea.KeyEnter))
	m = send(t, cursorTo(t, m, "sub"), press(tea.KeyEnter))
	if m.leftPane.path != filepath.Join(trash, "files", "d", "sub") {
		t.Fatalf("pane at %s", m.leftPane.path)
	}
	if err := removeTree(trash); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	if !isTrash(m.leftPane.source) || m.leftPane.path != trashRoot {
		t.Errorf("pane at %s, log %+v", m.leftPane.path, m.errLog)
	}
	if _, err := (trashSource{}).List(filepath.Join(trash, "files", "d")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("listing a gone trash: %v", err)
	}
	if _, err := (trashSource{}).List(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("listing outside the trash: %v", err)
	}
}

func TestTwoTrashPanesAreTheSameSourceAndLeaveToTheirOwn(t *testing.T) {
	_, dir, other, m := trashBrowser(t, "a")
	m = send(t, m, press(tea.KeyTab))
	m = openTrashPane(t, m)
	// openTrashPane checks the left pane; the right one is the active one here.
	if m.rightPane.source != m.leftPane.source || m.rightPane.path != trashRoot {
		t.Fatalf("right pane on %#v at %s", m.rightPane.source, m.rightPane.path)
	}
	m = send(t, m, press(tea.KeyEscape))
	if !isLocal(m.rightPane.source) || m.rightPane.path != other {
		t.Errorf("right pane back to %s", m.rightPane.path)
	}
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, press(tea.KeyEscape))
	if !isLocal(m.leftPane.source) || m.leftPane.path != dir {
		t.Errorf("left pane back to %s", m.leftPane.path)
	}
}

func TestConfirmIgnoresKeysTypedOnAfterAnIgnoredOne(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	advance := fakeKeyClock(&m)
	answered := false
	m.openBelow(newConfirmModal("Restore?", func(*model) tea.Cmd { answered = true; return nil }))
	advance(surfaceDelay) // Seen
	m = send(t, m, key('x'))
	advance(surfaceDelay / 2)
	m = send(t, m, key('y')) // Typed on after the ignored key: not an answer
	if answered || top(m) == nil {
		t.Fatalf("answered by a key typed on, %T open", top(m))
	}
	advance(surfaceDelay)
	m = send(t, m, key('y'))
	if !answered || top(m) != nil {
		t.Errorf("not answered after the quiet spell: %T open", top(m))
	}
	// One opened by a key answers at once.
	answered = false
	m.openModal(newConfirmModal("Now?", func(*model) tea.Cmd { answered = true; return nil }))
	advance(keyGap)
	if m = send(t, m, key('y')); !answered {
		t.Error("a question opened by a key did not take y")
	}
}

func TestTrashSourceGuards(t *testing.T) {
	mem := &memSource{files: map[string]string{"/a": "x"}}
	src := trashSource{}
	for _, tt := range []struct {
		move     bool
		src, dst Source
		ok       bool
	}{
		{false, localFS{}, localFS{}, true},
		{true, localFS{}, localFS{}, true},
		{false, src, localFS{}, true},
		{true, src, localFS{}, false},
		{false, localFS{}, src, false},
		{false, src, src, false},
		{false, mem, localFS{}, false},
		{false, localFS{}, mem, false},
	} {
		if err := transferSources(tt.move, tt.src, tt.dst); (err == nil) != tt.ok {
			t.Errorf("%T → %T (move %v): %v", tt.src, tt.dst, tt.move, err)
		}
	}
	if err := localOnly("Delete", src); !errors.Is(err, errTrashReadOnly) {
		t.Errorf("localOnly: %v", err)
	}
	// The work of the jobs checks again.
	res := trashFiles(context.Background(), src, []file{{Name: "a", Path: "/a"}}, noProgress{})
	if !errors.Is(res.err, errTrashReadOnly) {
		t.Errorf("trash from the trash: %v", res.err)
	}
	if msg := deleteFiles(context.Background(), src, trashRoot, []file{{Name: "a", Path: "/a"}}, noProgress{}); !errors.Is(msg.err, errTrashReadOnly) {
		t.Errorf("delete through the trash source: %v", msg.err)
	}
	// Restore is disabled outside the trash: its key does nothing.
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	m := send(t, cursorTo(t, newTestModel(t, dir, dir), "a"), alt('z'))
	if len(m.errLog) != 0 || len(m.jobs.list()) != 0 {
		t.Errorf("log %+v", m.errLog)
	}
	if p, ok := src.Parent(trashRoot); !ok || p != "" {
		t.Errorf("parent of the top %q %v", p, ok)
	}
	if out, outDir, _, ok := src.Leave(trashRoot); !ok || out != (localFS{}) || outDir != "" {
		t.Errorf("leave %v %v", out, ok)
	}
	if _, _, _, ok := src.Leave("/home/x"); ok {
		t.Error("left from inside")
	}
}

func TestUniqueNames(t *testing.T) {
	if err := uniqueNames("Copy", []file{{Name: "a"}, {Name: "b"}}); err != nil {
		t.Error(err)
	}
	if err := uniqueNames("Copy", []file{{Name: "a"}, {Name: "a"}, {Name: "a"}}); err == nil || !strings.Contains(err.Error(), "called a;") {
		t.Errorf("%v", err)
	}
}

func TestIsTrashFilesDir(t *testing.T) {
	home := homeTrash(t)
	uid := strconv.Itoa(os.Getuid())
	for dir, want := range map[string]bool{
		filepath.Join(home, "files"):                   true,
		"/mnt/usb/.Trash-" + uid + "/files":            true,
		"/mnt/usb/.Trash/" + uid + "/files":            true,
		"/mnt/usb/.Trash/" + uid + "/info":             false,
		"/mnt/usb/.Trash-0/files":                      uid == "0",
		filepath.Join(home, "files", "Trash", "files"): false,
		"/home/user/files":                             false,
	} {
		if got := isTrashFilesDir(dir); got != want {
			t.Errorf("%s: %v", dir, got)
		}
	}
}

func TestTrashMountTops(t *testing.T) {
	path := filepath.Join(t.TempDir(), "mounts")
	content := "proc /proc proc rw 0 0\n/dev/sda2 /data ext4 rw 0 0\ntmpfs /tmp tmpfs rw 0 0\n" +
		"server:/x /net nfs4 rw 0 0\nrclone: /cloud fuse.rclone rw 0 0\n/dev/sdb1 /run/media/u/USB\\040STICK vfat rw 0 0\n" +
		"overlay /var/lib/docker/x overlay rw 0 0\n/dev/sda2 /data ext4 rw 0 0\n" +
		"nas:/share /mnt/nas nfs4 rw 0 0\nsshfs#x /run/media/u/remote fuse.sshfs rw 0 0\n"
	if err := os.WriteFile(path, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	old := mountsFile
	mountsFile = path
	t.Cleanup(func() { mountsFile = old })
	if tops, err := trashMountTops(); strings.Join(tops, ",") != "/data,/run/media/u/USB STICK,/tmp" || err != nil {
		t.Errorf("tops %q %v", tops, err)
	}
}

func TestTrashListingReportsAMountListItCannotRead(t *testing.T) {
	trash, _, _, m := trashBrowser(t, "a")
	old := mountsFile
	mountsFile = filepath.Join(t.TempDir(), "missing")
	t.Cleanup(func() { mountsFile = old })
	m = reload(t, m, "")
	if names(m.leftPane.files) != ".. a" {
		t.Errorf("listing %s", names(m.leftPane.files))
	}
	assertLog(t, m, "list the mounts")
	if files, err := (trashSource{}).List(trashRoot); len(files) != 1 || err == nil {
		t.Errorf("%v %v", files, err)
	}
	inTrash(t, trash, "a")
}

// TestTrashBrowserAcrossRealDevices lists, restores and copies out an item of the trash of
// $TWIN_XDEV_DIR's filesystem, which is not the home trash's.
func TestTrashBrowserAcrossRealDevices(t *testing.T) {
	homeTrash(t)
	dir := realDir(t, xdevDir(t))
	dirs, topDir := trashPlaces(dir)
	own := filepath.Join(topDir, ".Trash-"+strconv.Itoa(os.Getuid()))
	if len(dirs) != 2 || dirs[1] != own {
		t.Fatalf("trash places %v", dirs)
	}
	if _, err := os.Lstat(filepath.Join(topDir, ".Trash")); err == nil {
		t.Skip("the administrator's .Trash at " + topDir + " would be used; not touching it")
	}
	if _, err := os.Lstat(own); errors.Is(err, fs.ErrNotExist) {
		t.Cleanup(func() { _ = removeTree(own) }) // Made by this test
	}
	fakeMounts(t, topDir)
	writeFiles(t, dir, "data", "f", "g")
	items := trashed(t, dir, "f", "g")
	t.Cleanup(func() {
		for _, it := range items {
			_ = os.Remove(it.filesPath())
			_ = os.Remove(it.infoPath())
		}
	})
	home := realDir(t, t.TempDir())
	m := openTrashPane(t, newTestModel(t, dir, home))
	m = send(t, cursorTo(t, m, "f"), alt('z'))
	if readFile(t, filepath.Join(dir, "f")) != "data" || len(m.errLog) != 0 {
		t.Fatalf("f not restored: log %+v", m.errLog)
	}
	m = send(t, cursorTo(t, m, "g"), press(tea.KeyF5)) // Out to another filesystem
	if readFile(t, filepath.Join(home, "g")) != "data" || len(m.errLog) != 0 {
		t.Fatalf("g not copied out: log %+v", m.errLog)
	}
	m = send(t, cursorTo(t, m, "g"), delKey)
	m = send(t, m, key('y'))
	assertGone(t, items[1].filesPath())
	assertGone(t, items[1].infoPath())
}

// Deleting an entry whose file went meanwhile never removes a record of the same name made
// since: it is another item's, written before that item is moved in.
func TestDeleteFromTheTrashLeavesANewItemsRecord(t *testing.T) {
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "x")
	trashed(t, dir, "x")
	entries, err := listTrash(trash)
	if err != nil || len(entries) != 1 || !entries[0].infoID.known() {
		t.Fatalf("%+v %v", entries, err)
	}
	if err := untrash(entries[0].trashedItem); err != nil {
		t.Fatal(err)
	}
	newRecord := "[Trash Info]\nPath=/elsewhere/x\n"
	writeFiles(t, filepath.Join(trash, "info"), newRecord, "x.trashinfo")
	if _, err := removeTrashEntry(context.Background(), entries[0], noProgress{}); err == nil || !strings.Contains(err.Error(), "no longer in the trash") {
		t.Errorf("err %v", err)
	}
	if readFile(t, filepath.Join(trash, "info", "x.trashinfo")) != newRecord {
		t.Error("the new item's record was removed")
	}

	// A record listed without its file, replaced since: the new one stays too.
	writeFiles(t, filepath.Join(trash, "info"), "[Trash Info]\nPath=/gone/g\n", "g.trashinfo")
	entries, err = listTrash(trash)
	if err != nil {
		t.Fatal(err)
	}
	g := entries[slices.IndexFunc(entries, func(e trashEntry) bool { return e.name == "g" })]
	replace(t, filepath.Join(trash, "info", "g.trashinfo"), newRecord)
	if _, err := removeTrashEntry(context.Background(), g, noProgress{}); err != nil {
		t.Errorf("err %v", err)
	}
	if readFile(t, filepath.Join(trash, "info", "g.trashinfo")) != newRecord {
		t.Error("a record made since the listing was removed")
	}
}

// The question about restoring elsewhere comes from a job's result: a y typed before it was
// seen (into the quick search) never answers it.
func TestRestoreElsewhereQuestionIgnoresKeysTypedTooSoon(t *testing.T) {
	trash := homeTrash(t)
	dir, other := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	mkdirs(t, dir, "sub")
	writeFiles(t, filepath.Join(dir, "sub"), "data", "yolo")
	trashed(t, filepath.Join(dir, "sub"), "yolo")
	if err := removeTree(filepath.Join(dir, "sub")); err != nil {
		t.Fatal(err)
	}
	m := cursorTo(t, openTrashPane(t, newTestModel(t, dir, other)), "yolo")
	advance := fakeKeyClock(&m)
	m = send(t, m, alt('z'))
	if _, ok := top(m).(confirmModal); !ok {
		t.Fatalf("asked %#v", top(m))
	}
	m = send(t, m, key('y'))
	if top(m) == nil {
		t.Fatal("answered by a key typed as it came up")
	}
	assertGone(t, filepath.Join(other, "yolo"))
	inTrash(t, trash, "yolo")
	advance(surfaceDelay)
	m = send(t, m, key('y'))
	if top(m) != nil || readFile(t, filepath.Join(other, "yolo")) != "data" {
		t.Errorf("not restored after the quiet spell: %T open, log %+v", top(m), m.errLog)
	}
	assertInfos(t, trash)
}

// A filesystem whose top is "/" holds every folder: restoring is not refused as leading
// outside it.
func TestUntrashFromATrashAtTheRoot(t *testing.T) {
	homeTrash(t)
	dir := realDir(t, t.TempDir())
	it := trashedItem{trashDir: "/.Trash-" + strconv.Itoa(os.Getuid()), top: "/", name: "x", originalPath: filepath.Join(dir, "x")}
	if _, err := os.Lstat(it.trashDir); err == nil {
		t.Skip(it.trashDir + " exists: not touching it") // The test relies on it missing
	}
	err := untrash(it)
	if err == nil || strings.Contains(err.Error(), "leads outside") {
		t.Errorf("err %v", err)
	}
	if !insideDir(dir, "/") || insideDir("/ab", "/a") {
		t.Error("insideDir")
	}
}

// Items that leave the trash through the browser leave the undo entries of the trashes that
// put them there: Ctrl+Z then never offers to restore what is no longer in the trash.
func TestTrashBrowserKeepsUndoInStep(t *testing.T) {
	trashWith := func(t *testing.T, names ...string) (string, string, model) {
		trash := homeTrash(t)
		dir := realDir(t, t.TempDir())
		writeFiles(t, dir, "data", names...)
		m := newTestModel(t, dir, dir)
		for _, n := range names {
			m = send(t, cursorTo(t, m, n), press(tea.KeyInsert))
		}
		m = send(t, m, trashKey) // One trash of them all: one undo entry
		if len(lastTrashed(m)) != len(names) {
			t.Fatalf("undo entry %+v", lastTrashed(m))
		}
		return trash, dir, openTrashPane(t, m)
	}
	t.Run("delete for good", func(t *testing.T) {
		_, dir, m := trashWith(t, "a", "b")
		m = send(t, cursorTo(t, m, "a"), delKey)
		m = send(t, m, key('y'))
		got := lastTrashed(m)
		if len(got) != 1 || got[0].originalPath != filepath.Join(dir, "b") {
			t.Fatalf("undo entry %+v", got)
		}
		if e, _ := m.undo.last(); !strings.Contains(e.what, "restore b from the trash") {
			t.Errorf("what %q", e.what)
		}
	})
	t.Run("restore", func(t *testing.T) {
		_, _, m := trashWith(t, "a")
		m = send(t, cursorTo(t, m, "a"), alt('z'))
		if _, ok := m.undo.last(); ok {
			t.Errorf("undo still has %+v", lastTrashed(m))
		}
	})
	t.Run("empty", func(t *testing.T) {
		trash, _, m := trashWith(t, "a", "b")
		advance := fakeKeyClock(&m)
		m = confirmForGood(t, emptyTrashKeys(t, m), advance)
		assertInfos(t, trash)
		if _, ok := m.undo.last(); ok {
			t.Errorf("undo still has %+v", lastTrashed(m))
		}
	})
	t.Run("same name trashed again", func(t *testing.T) {
		// The entry of the first a goes; the entry of the a trashed since stays.
		trash := homeTrash(t)
		dir := realDir(t, t.TempDir())
		writeFiles(t, dir, "one", "a")
		m := send(t, cursorTo(t, newTestModel(t, dir, dir), "a"), trashKey)
		first := lastTrashed(m)[0]
		writeFiles(t, dir, "two", "a")
		m = send(t, cursorTo(t, reload(t, m, ""), "a"), trashKey)
		m.undo.forgetTrashed([]trashedItem{first})
		if got := lastTrashed(m); len(got) != 1 || got[0].name == first.name || len(m.undo.entries) != 1 {
			t.Errorf("undo %+v", m.undo.entries)
		}
		inTrash(t, trash, "a")
	})
}

// Saying no is never held back: a stray key, then Esc or n at once, closes the question, and
// a y typed after it (a quick search) deletes nothing.
func TestNoAlwaysAnswersAQuestion(t *testing.T) {
	for _, no := range []tea.KeyPressMsg{press(tea.KeyEscape), key('n')} {
		t.Run("confirm "+no.String(), func(t *testing.T) {
			trash, _, _, m := trashBrowser(t, "a")
			advance := fakeKeyClock(&m)
			m = send(t, cursorTo(t, m, "a"), delKey)
			m = send(t, m, key('x')) // Stray: arms the guard
			m = send(t, m, no)
			if top(m) != nil {
				t.Fatalf("%T still open", top(m))
			}
			advance(surfaceDelay)
			m = send(t, m, key('y'))
			inTrash(t, trash, "a")
			if len(m.jobs.list()) != 0 {
				t.Errorf("jobs %+v", m.jobs.list())
			}
		})
	}
	t.Run("asyncConfirm", func(t *testing.T) {
		trash, _, _, m := trashBrowser(t, "a")
		advance := fakeKeyClock(&m)
		m = emptyTrashKeys(t, m)
		if _, ok := top(m).(asyncConfirm); !ok {
			t.Fatalf("asked %#v", top(m))
		}
		m = send(t, m, shiftDel) // Too soon: held back
		if _, ok := top(m).(asyncConfirm); !ok {
			t.Fatal("Shift+Delete taken as it came up")
		}
		m = send(t, m, key('x'))
		m = send(t, m, press(tea.KeyEscape))
		if top(m) != nil {
			t.Fatalf("%T still open", top(m))
		}
		advance(surfaceDelay)
		m = send(t, cursorTo(t, m, "a"), shiftDel) // The pane's own Shift+Delete now: a question of its own
		if c, ok := top(m).(confirmModal); !ok || !strings.Contains(c.prompt, "from the trash for good?") {
			t.Fatalf("asked %#v", top(m))
		}
		inTrash(t, trash, "a")
	})
}

// untrash removes the record it made or listed only: one made since stays. And an item whose
// identity is unknown is refused, rather than whatever is in the trash under its name.
func TestUntrashChecksTheRecordAndTheItem(t *testing.T) {
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a", "b")
	items := trashed(t, dir, "a", "b")
	if !items[0].infoID.known() {
		t.Fatalf("no record identity %+v", items[0])
	}
	newRecord := "[Trash Info]\nPath=/other/a\n"
	replace(t, items[0].infoPath(), newRecord)
	if err := untrash(items[0]); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dir, "a")) != "data" || readFile(t, items[0].infoPath()) != newRecord {
		t.Error("not restored, or a record made since was removed")
	}

	unknown := items[1]
	unknown.id = fileID{}
	if err := untrash(unknown); err == nil || !strings.Contains(err.Error(), "cannot be told") {
		t.Errorf("err %v", err)
	}
	inTrash(t, trash, "b")
	// Without a record identity (an older undo entry), the one there before the rename goes.
	noRecord := items[1]
	noRecord.infoID = fileID{}
	if err := untrash(noRecord); err != nil {
		t.Fatal(err)
	}
	assertInfos(t, trash, "a.trashinfo")
}
