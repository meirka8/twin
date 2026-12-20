package main

import (
	"context"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// undoKey is Ctrl+Z.
var undoKey = tea.KeyPressMsg{Code: 'z', Mod: tea.ModCtrl}

// lastTrashed returns the items of the undo entry on top, if it is a trash's.
func lastTrashed(m model) []trashedItem {
	e, ok := m.undo.last()
	if !ok || e.kind != undoTrash {
		return nil
	}
	return e.trashed
}

// undoConfirmed presses Ctrl+Z, checks that it asks prompt, answers y, runs the undo job
// and applies its result, and returns the model with the notice it set (the commands
// that would expire it and reload the panes are not run).
func undoConfirmed(t *testing.T, m model, prompt string) model {
	t.Helper()
	m = send(t, m, undoKey)
	c, ok := top(m).(confirmModal)
	if !ok {
		t.Fatalf("Ctrl+Z opened %T, log %+v", top(m), m.errLog)
	}
	if c.prompt != prompt {
		t.Fatalf("prompt %q, want %q", c.prompt, prompt)
	}
	next, cmd := m.Update(key('y'))
	m = next.(model)
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}
	next, _ = m.Update(jobResult(t, cmd))
	return next.(model)
}

// logText is the error log as one string.
func logText(m model) string {
	var lines []string
	for _, e := range m.errLog {
		lines = append(lines, e.text)
	}
	return strings.Join(lines, "\n")
}

// sameInode fails unless path is still the inode was.
func sameInode(t *testing.T, path string, was fileID) {
	t.Helper()
	if now := localID(path, false); !now.same(was) {
		t.Errorf("%s is another file now: %+v, was %+v", path, now, was)
	}
}

func TestUndoStackOrderAndBound(t *testing.T) {
	var s undoStack
	if _, ok := s.last(); ok {
		t.Fatal("an empty stack has a last entry")
	}
	for i := range maxUndo + 10 {
		s.push(undoEntry{what: fmt.Sprint(i)})
	}
	if len(s.entries) != maxUndo || s.entries[0].what != "10" {
		t.Fatalf("%d entries, the oldest %q", len(s.entries), s.entries[0].what)
	}
	e, _ := s.last()
	if e.what != fmt.Sprint(maxUndo+9) {
		t.Fatalf("last %q", e.what)
	}
	if s.pop(e.id - 1) {
		t.Fatal("popped an entry that is not on top")
	}
	if !s.pop(e.id) || len(s.entries) != maxUndo-1 {
		t.Fatalf("pop of the top: %d entries", len(s.entries))
	}
	if e2, _ := s.last(); e2.what != fmt.Sprint(maxUndo+8) {
		t.Fatalf("after pop, last %q", e2.what)
	}
	// Copies of the model share nothing they could change under each other.
	c := s
	s.push(undoEntry{what: "new"})
	if last, _ := c.last(); last.what == "new" || len(c.entries) != maxUndo-1 {
		t.Error("a push changed a copy")
	}
}

func TestNothingToUndo(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	m := newTestModel(t, dir, dir)
	if a := m.keymap["ctrl+z"]; a.name != "undo" || !a.available(&m) {
		t.Fatalf("Ctrl+Z runs %q, available %v", a.name, a.available(&m))
	}
	next, _ := m.Update(undoKey)
	m = next.(model)
	if top(m) != nil || len(m.errLog) != 0 || m.notice != "Nothing to undo" {
		t.Fatalf("%T opened, log %+v, notice %q", top(m), m.errLog, m.notice)
	}
	// Ctrl+Z never reaches the quick search.
	if m.leftPane.search.Value() != "" {
		t.Errorf("search %q", m.leftPane.search.Value())
	}
}

func TestUndoTrashRestores(t *testing.T) {
	trash, dir, m := trashFixture(t, "a", "b")
	before := localID(filepath.Join(dir, "a"), false)
	m = send(t, m, trashKey)
	assertGone(t, filepath.Join(dir, "a"))
	m = undoConfirmed(t, m, "Undo: restore a from the trash to "+dir+"?")
	if readFile(t, filepath.Join(dir, "a")) != "data" || len(m.errLog) != 0 {
		t.Fatalf("not restored, log %+v", m.errLog)
	}
	sameInode(t, filepath.Join(dir, "a"), before)
	assertInfos(t, trash)
	if m.notice != "Undone: a restored from the trash" {
		t.Errorf("notice %q", m.notice)
	}
	if len(m.undo.entries) != 0 {
		t.Errorf("stack %+v", m.undo.entries)
	}
}

// A trash item whose place is taken now stays in the trash; the others come back.
func TestUndoTrashRefusesAnOccupiedPlace(t *testing.T) {
	trash, dir, m := trashFixture(t, "a", "b")
	m = send(t, selectAll(m), trashKey)
	writeFiles(t, dir, "newcomer", "a")
	m = undoConfirmed(t, m, "Undo: restore 2 items from the trash to "+dir+"?")
	if readFile(t, filepath.Join(dir, "a")) != "newcomer" || readFile(t, filepath.Join(dir, "b")) != "data" {
		t.Fatal("a overwritten or b not restored")
	}
	inTrash(t, trash, "a")
	if want := "restore " + filepath.Join(dir, "a") + ": something else is there now; nothing was overwritten"; logText(m) != want {
		t.Errorf("log %q, want %q", logText(m), want)
	}
	if m.notice != "Undone in part: 1 of 2 items restored from the trash" {
		t.Errorf("notice %q", m.notice)
	}
}

// An item no longer in the trash (restored or emptied meanwhile) is said to be so.
func TestUndoTrashOfAnItemGoneFromTheTrash(t *testing.T) {
	_, dir, m := trashFixture(t, "a")
	m = send(t, m, trashKey)
	it := lastTrashed(m)[0]
	if err := os.Remove(it.filesPath()); err != nil {
		t.Fatal(err)
	}
	m = undoConfirmed(t, m, "Undo: restore a from the trash to "+dir+"?")
	if want := "restore " + filepath.Join(dir, "a") + ": it is no longer in the trash"; logText(m) != want {
		t.Errorf("log %q", logText(m))
	}
	if m.notice != "" {
		t.Errorf("notice %q", m.notice)
	}
}

// moveFixture is a source directory holding a file, a folder with a file and a symlink,
// an empty destination, and a model with the left pane on the source, everything selected.
func moveFixture(t *testing.T, dst string) (src string, ids map[string]fileID, m model) {
	t.Helper()
	src = t.TempDir()
	writeFiles(t, src, "data", "a")
	mkdirs(t, src, "d")
	writeFiles(t, filepath.Join(src, "d"), "inner", "f")
	if err := os.Symlink("a", filepath.Join(src, "l")); err != nil {
		t.Fatal(err)
	}
	ids = make(map[string]fileID)
	for _, n := range []string{"a", "d", "l"} {
		ids[n] = localID(filepath.Join(src, n), false)
	}
	return src, ids, selectAll(newTestModel(t, src, dst))
}

// assertMovedBack fails unless a, d/f and the link l are back in src and gone from dst.
func assertMovedBack(t *testing.T, src, dst string) {
	t.Helper()
	if readFile(t, filepath.Join(src, "a")) != "data" || readFile(t, filepath.Join(src, "d", "f")) != "inner" {
		t.Error("content not back")
	}
	if target, err := os.Readlink(filepath.Join(src, "l")); err != nil || target != "a" {
		t.Errorf("link: %q, %v", target, err)
	}
	for _, n := range []string{"a", "d", "l"} {
		assertGone(t, filepath.Join(dst, n))
	}
	assertNoTemporaryFiles(t, src)
}

func TestUndoMoveOnOneFilesystem(t *testing.T) {
	dst := t.TempDir()
	src, ids, m := moveFixture(t, dst)
	m = send(t, m, press(tea.KeyF6))
	if readFile(t, filepath.Join(dst, "a")) != "data" || len(m.errLog) != 0 {
		t.Fatalf("not moved, log %+v", m.errLog)
	}
	m = undoConfirmed(t, m, "Undo: move 3 items back to "+src+"?")
	if len(m.errLog) != 0 {
		t.Fatalf("log %+v", m.errLog)
	}
	assertMovedBack(t, src, dst)
	for n, id := range ids { // Renamed back: the very same files
		sameInode(t, filepath.Join(src, n), id)
	}
	if m.notice != "Undone: 3 items moved back" {
		t.Errorf("notice %q", m.notice)
	}
	if len(m.undo.entries) != 0 {
		t.Errorf("the undo pushed %+v", m.undo.entries)
	}
}

func TestUndoMoveAcrossDevices(t *testing.T) {
	dst := t.TempDir()
	src, _, m := moveFixture(t, dst)
	simulateCrossDevice(t)
	m = send(t, m, press(tea.KeyF6))
	if len(m.errLog) != 0 || len(m.undo.entries) != 1 {
		t.Fatalf("log %+v, stack %d", m.errLog, len(m.undo.entries))
	}
	m = undoConfirmed(t, m, "Undo: move 3 items back to "+src+"?")
	if len(m.errLog) != 0 {
		t.Fatalf("log %+v", m.errLog)
	}
	assertMovedBack(t, src, dst)
}

func TestUndoMoveAcrossRealDevices(t *testing.T) {
	dst := xdevDir(t)
	src, _, m := moveFixture(t, dst)
	m = send(t, m, press(tea.KeyF6))
	if len(m.errLog) != 0 || len(m.undo.entries) != 1 {
		t.Fatalf("log %+v, stack %d", m.errLog, len(m.undo.entries))
	}
	m = undoConfirmed(t, m, "Undo: move 3 items back to "+src+"?")
	if len(m.errLog) != 0 {
		t.Fatalf("log %+v", m.errLog)
	}
	assertMovedBack(t, src, dst)
	assertNoTemporaryFiles(t, dst)
}

// An item replaced at its new place, or whose old place is taken, stays where it is; the
// others go back.
func TestUndoMoveRefusesWhatChanged(t *testing.T) {
	for _, xdev := range []bool{false, true} {
		t.Run(fmt.Sprintf("xdev=%v", xdev), func(t *testing.T) {
			dst := t.TempDir()
			src, _, m := moveFixture(t, dst)
			if xdev {
				simulateCrossDevice(t)
			}
			m = send(t, m, press(tea.KeyF6))
			// a is replaced by another file at the destination, l's old place is taken.
			if err := os.Remove(filepath.Join(dst, "a")); err != nil {
				t.Fatal(err)
			}
			writeFiles(t, dst, "other", "a")
			writeFiles(t, src, "newcomer", "l")
			m = undoConfirmed(t, m, "Undo: move 3 items back to "+src+"?")
			want := "a: not moved back: " + filepath.Join(dst, "a") + " is no longer what the move left there\n" +
				"l appeared at the destination; nothing was overwritten"
			if logText(m) != want {
				t.Errorf("log %q, want %q", logText(m), want)
			}
			if readFile(t, filepath.Join(dst, "a")) != "other" || readFile(t, filepath.Join(src, "l")) != "newcomer" {
				t.Error("a or l touched")
			}
			if _, err := os.Readlink(filepath.Join(dst, "l")); err != nil {
				t.Errorf("l left its place: %v", err)
			}
			assertGone(t, filepath.Join(src, "a"))
			if readFile(t, filepath.Join(src, "d", "f")) != "inner" {
				t.Error("d not moved back")
			}
			if m.notice != "Undone in part: 1 of 3 items moved back" {
				t.Errorf("notice %q", m.notice)
			}
		})
	}
}

// A moved item that was moved on again, or whose folder is gone, is reported.
func TestUndoMoveOfAnItemGone(t *testing.T) {
	dst := t.TempDir()
	src, _, m := moveFixture(t, dst)
	m = send(t, m, press(tea.KeyF6))
	if err := os.Rename(filepath.Join(dst, "a"), filepath.Join(dst, "a2")); err != nil {
		t.Fatal(err)
	}
	m = undoConfirmed(t, m, "Undo: move 3 items back to "+src+"?")
	if want := "a: not moved back: it is no longer at " + filepath.Join(dst, "a"); logText(m) != want {
		t.Errorf("log %q", logText(m))
	}

	// The folder they came from is gone.
	if err := os.Mkdir(dst+"2", 0755); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = removeTree(dst + "2") })
	src2, _, m2 := moveFixture(t, dst+"2")
	m2 = send(t, m2, press(tea.KeyF6))
	if len(m2.errLog) != 0 {
		t.Fatalf("log %+v", m2.errLog)
	}
	if err := os.Remove(src2); err != nil {
		t.Fatal(err)
	}
	m2 = undoConfirmed(t, m2, "Undo: move 3 items back to "+src2+"?")
	if lines := strings.Split(logText(m2), "\n"); len(lines) != 3 || lines[1] != "a: not moved back: its folder "+src2+" is gone" { // The folder d comes first
		t.Errorf("log %q", lines)
	}
	if readFile(t, filepath.Join(dst+"2", "a")) != "data" {
		t.Error("a left the destination")
	}
}

// A move back that fails halfway, into a folder made read-only since, leaves each item
// whole at one place and reports it.
func TestUndoMoveIntoAReadOnlyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	for _, xdev := range []bool{false, true} {
		t.Run(fmt.Sprintf("xdev=%v", xdev), func(t *testing.T) {
			dst := t.TempDir()
			src, _, m := moveFixture(t, dst)
			if xdev {
				simulateCrossDevice(t)
			}
			m = send(t, m, press(tea.KeyF6))
			if err := os.Chmod(src, 0555); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(src, 0755) })
			m = undoConfirmed(t, m, "Undo: move 3 items back to "+src+"?")
			if lines := strings.Split(logText(m), "\n"); len(lines) != 3 {
				t.Errorf("log %q", lines)
			}
			if readFile(t, filepath.Join(dst, "a")) != "data" || readFile(t, filepath.Join(dst, "d", "f")) != "inner" {
				t.Error("the items left the destination")
			}
			if entries, _ := os.ReadDir(src); len(entries) != 0 {
				t.Errorf("source holds %v", entries)
			}
			if m.notice != "" {
				t.Errorf("notice %q", m.notice)
			}
		})
	}
}

// An undo cancelled before it starts, or between items, changes nothing more.
func TestUndoCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	dst := t.TempDir()
	src := t.TempDir()
	writeFiles(t, src, "data", "a", "b")
	res, err := transferBatch(context.Background(), cleanBatch(fileNamed(t, src, "a"), fileNamed(t, src, "b")), dst, true, copyOptions{}, noProgress{})
	placed := res.placed
	if err != nil || len(placed) != 2 {
		t.Fatalf("placed %+v, %v", placed, err)
	}
	done, _, err := moveBack(ctx, placed, copyOptions{}, noProgress{})
	if done != 0 || !isCancel(err) || err.Error() != "undo cancelled: 2 items not moved back" {
		t.Fatalf("done %d, %v", done, err)
	}
	for _, n := range []string{"a", "b"} {
		assertGone(t, filepath.Join(src, n))
	}

	_, dir, m := trashFixture(t, "c", "e")
	m = send(t, selectAll(m), trashKey)
	out := restoreItems(ctx, lastTrashed(m), "", "undo", noProgress{})
	if n, err := out.restored, out.err; n != 0 || !isCancel(err) || err.Error() != "undo cancelled: 2 of 2 items not restored" {
		t.Fatalf("restored %d, %v", n, err)
	}
	assertGone(t, filepath.Join(dir, "c"))

	// Cancelled in the queue: the job's result says so, and nothing moved.
	j, run := m.jobs.add(moveUndo(placed, 0).job(copyOptions{}))
	m.jobs.cancel(j.id)
	got := run().(jobDoneMsg).res.(undoDoneMsg)
	if got.done != 0 || !strings.Contains(got.err.Error(), "cancelled before it started") {
		t.Errorf("result %+v", got)
	}
	assertGone(t, filepath.Join(src, "a"))
}

func TestUndoMkdir(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	path := filepath.Join(dir, "new")
	mkdir := func(m model) model {
		m = send(t, m, press(tea.KeyF7))
		m = typeText(t, m, "new")
		return send(t, m, press(tea.KeyEnter))
	}

	m := mkdir(newTestModel(t, dir, dir))
	m = undoConfirmed(t, m, "Undo: remove the new folder "+path+"?")
	assertGone(t, path)
	if m.notice != "Undone: new removed" || len(m.errLog) != 0 {
		t.Errorf("notice %q, log %+v", m.notice, m.errLog)
	}

	// Not empty: kept.
	m = mkdir(m)
	writeFiles(t, path, "x", "inside")
	m = undoConfirmed(t, m, "Undo: remove the new folder "+path+"?")
	if readFile(t, filepath.Join(path, "inside")) != "x" {
		t.Fatal("removed")
	}
	if want := "remove " + path + ": it is not empty any more; it is kept"; logText(m) != want {
		t.Errorf("log %q", logText(m))
	}
	if err := os.Remove(filepath.Join(path, "inside")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}

	// Replaced by another folder (empty, too), or by a symlink: kept.
	for _, replace := range []func() error{
		func() error { return os.Mkdir(path, 0755) },
		func() error { return os.Symlink(dir, path) },
	} {
		m = mkdir(newTestModel(t, dir, dir))
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, dir, "x", "spacer") // Another inode for the newcomer
		if err := replace(); err != nil {
			t.Fatal(err)
		}
		m = undoConfirmed(t, m, "Undo: remove the new folder "+path+"?")
		if _, err := os.Lstat(path); err != nil {
			t.Fatalf("removed: %v", err)
		}
		if want := "remove " + path + ": it is no longer the folder Twin made; it is kept"; logText(m) != want {
			t.Errorf("log %q", logText(m))
		}
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(filepath.Join(dir, "spacer")); err != nil {
			t.Fatal(err)
		}
	}
}

// Undo puts back the latest operation first; n keeps it on the stack.
func TestUndoOrderAndNo(t *testing.T) {
	_, dir, m := trashFixture(t, "a", "b")
	m = send(t, m, trashKey) // a
	m = cursorTo(t, m, "b")
	m = send(t, m, trashKey) // b
	m = send(t, m, undoKey)
	if c, ok := top(m).(confirmModal); !ok || c.prompt != "Undo: restore b from the trash to "+dir+"?" {
		t.Fatalf("%+v", top(m))
	}
	m = send(t, m, key('n'))
	if top(m) != nil || len(m.undo.entries) != 2 {
		t.Fatalf("after n: %T, %d entries", top(m), len(m.undo.entries))
	}
	assertGone(t, filepath.Join(dir, "b"))
	m = undoConfirmed(t, m, "Undo: restore b from the trash to "+dir+"?")
	m = undoConfirmed(t, m, "Undo: restore a from the trash to "+dir+"?")
	if readFile(t, filepath.Join(dir, "a")) != "data" || readFile(t, filepath.Join(dir, "b")) != "data" {
		t.Error("not both back")
	}
	if len(m.undo.entries) != 0 {
		t.Error("still something to undo")
	}
}

// While a move or a trash job is not over, Undo says it waits, and opens nothing; once the
// job's result is in, its entry is the one offered.
func TestUndoWaitsForARunningJob(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a")
	m := newTestModel(t, src, dst)
	m = send(t, m, press(tea.KeyF7))
	m = typeText(t, m, "older")
	m = send(t, m, press(tea.KeyEnter))

	cmd := m.startJob(transferJobTo(localFS{}, cleanBatch(fileNamed(t, src, "a")), localFS{}, dst, fileID{}, "", true, copyOptions{}))
	next, _ := m.Update(undoKey)
	m = next.(model)
	if top(m) != nil || m.notice != "Undo waits until this is over: Move a to "+dst {
		t.Fatalf("%T, notice %q", top(m), m.notice)
	}
	next, _ = m.Update(jobResult(t, cmd))
	m = next.(model)
	m = undoConfirmed(t, m, "Undo: move a back to "+src+"?")
	if readFile(t, filepath.Join(src, "a")) != "data" {
		t.Error("a not back")
	}

	// A job started while the question is open: yes waits, and the entry stays.
	m = send(t, m, undoKey)
	if _, ok := top(m).(confirmModal); !ok {
		t.Fatalf("%T", top(m))
	}
	cmd = m.startJob(trashJob(localFS{}, src, []file{fileNamed(t, src, "a")}))
	next, _ = m.Update(key('y'))
	m = next.(model)
	if !strings.HasPrefix(m.notice, "Undo waits until this is over: Trash a in ") || len(m.undo.entries) != 1 {
		t.Errorf("notice %q, %d entries", m.notice, len(m.undo.entries))
	}
	if _, err := os.Stat(filepath.Join(src, "older")); err != nil {
		t.Errorf("older removed: %v", err)
	}
	next, _ = m.Update(jobResult(t, cmd))
	m = next.(model)
	if len(lastTrashed(m)) != 1 || len(m.undo.waits) != 0 {
		t.Errorf("waits %+v", m.undo.waits)
	}
}

// A newer operation that comes on top while the question is open is not undone in place
// of the one asked about, nor is the one asked about undone out of order.
func TestUndoRefusesWhenSomethingNewerCame(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	m = send(t, m, press(tea.KeyF7))
	m = typeText(t, m, "one")
	m = send(t, m, press(tea.KeyEnter))
	m = send(t, m, undoKey)
	if err := os.Mkdir(filepath.Join(dir, "two"), 0755); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, folderCreatedMsg{source: localFS{}, folderPath: filepath.Join(dir, "two"), folderID: localID(filepath.Join(dir, "two"), false)})
	next, _ := m.Update(key('y'))
	m = next.(model)
	if !strings.HasPrefix(m.notice, "Not undone: something newer was done meanwhile") || len(m.undo.entries) != 2 {
		t.Errorf("notice %q, %d entries", m.notice, len(m.undo.entries))
	}
	for _, n := range []string{"one", "two"} {
		if _, err := os.Stat(filepath.Join(dir, n)); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
}

// A copy and a permanent delete push nothing; nor does an operation on another source.
func TestWhatIsNotUndoable(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b")
	m := cursorTo(t, newTestModel(t, src, dst), "a")
	m = send(t, m, press(tea.KeyF5))
	if readFile(t, filepath.Join(dst, "a")) != "data" {
		t.Fatal("not copied")
	}
	m = send(t, m, delKey)
	m = send(t, m, key('y'))
	assertGone(t, filepath.Join(src, "a"))
	if len(m.undo.entries) != 0 {
		t.Errorf("stack %+v", m.undo.entries)
	}
	m = send(t, m, fileOperationMsg{move: false, placed: []placedItem{{src: "x", dst: "y"}}})
	m = send(t, m, trashDoneMsg{source: &memSource{}, trashed: []trashedItem{{name: "x"}}})
	if len(m.undo.entries) != 0 {
		t.Errorf("stack %+v", m.undo.entries)
	}
}

// transferBatch reports exactly the items that went through whole.
func TestTransferBatchReportsWhatWasPlaced(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b", "c")
	mkdirs(t, src, "m")
	writeFiles(t, filepath.Join(src, "m"), "data", "inner")
	mkdirs(t, dst, "m")
	writeFiles(t, dst, "there", "b")
	a := fileNamed(t, src, "a")
	items := []transferItem{
		cleanItem(a),
		cleanItem(fileNamed(t, src, "b")), // Appeared: refused
		renamedItem(fileNamed(t, src, "c"), "c2"),
		{file: fileNamed(t, src, "m"), replace: true, dstID: localID(filepath.Join(dst, "m"), false)}, // Merged
	}
	res, err := transferBatch(context.Background(), items, dst, true, copyOptions{}, noProgress{})
	placed := res.placed
	if lines := errorLines(err); len(lines) != 1 || !strings.HasPrefix(lines[0], "b appeared") || res.merged != 1 {
		t.Fatalf("errors %q, merged %d", lines, res.merged)
	}
	if len(placed) != 2 || placed[0].src != a.Path || placed[0].dst != filepath.Join(dst, "a") || !placed[0].id.same(a.ID) ||
		placed[1].dst != filepath.Join(dst, "c2") || placed[1].src != filepath.Join(src, "c") {
		t.Fatalf("placed %+v", placed)
	}

	// Across filesystems, an item whose source was kept is not placed.
	simulateCrossDevice(t)
	writeFiles(t, src, "data", "d", "e")
	path := filepath.Join(src, "d")
	appender := onBytes(func() {
		f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString("more")
		_ = f.Close()
	})
	res, err = transferBatch(context.Background(), cleanBatch(fileNamed(t, src, "d")), dst, true, copyOptions{}, appender)
	if err == nil || len(res.placed) != 0 {
		t.Fatalf("placed %+v, %v", res.placed, err)
	}
	res, err = transferBatch(context.Background(), cleanBatch(fileNamed(t, src, "e")), dst, true, copyOptions{}, noProgress{})
	if err != nil || len(res.placed) != 1 || res.placed[0].id != localID(filepath.Join(dst, "e"), false) {
		t.Fatalf("placed %+v, %v", res.placed, err)
	}

	// A failed flush keeps every source: nothing placed.
	old := syncFS
	syncFS = func(*os.File) error { return fs.ErrInvalid }
	t.Cleanup(func() { syncFS = old })
	writeFiles(t, src, "data", "g")
	res, err = transferBatch(context.Background(), cleanBatch(fileNamed(t, src, "g")), dst, true, copyOptions{}, noProgress{})
	if err == nil || len(res.placed) != 0 {
		t.Fatalf("placed %+v, %v", res.placed, err)
	}
}

// The folder a move took items from, replaced since by a link or by another folder, is
// never moved back into; a pane on a linked folder moves back through the same link.
func TestUndoMoveChecksTheOriginalFolder(t *testing.T) {
	for _, c := range []struct {
		name    string
		replace func(t *testing.T, src, elsewhere string)
		want    func(src, elsewhere string) string
	}{
		{"link", func(t *testing.T, src, elsewhere string) {
			if err := os.Symlink(elsewhere, src); err != nil {
				t.Fatal(err)
			}
		}, func(src, elsewhere string) string { return "its folder " + src + " is now a link to " + elsewhere }},
		{"other folder", func(t *testing.T, src, _ string) {
			mkdirs(t, src, ".")
		}, func(src, _ string) string { return src + " is a different folder than the one it was moved from" }},
	} {
		t.Run(c.name, func(t *testing.T) {
			dst, elsewhere := t.TempDir(), t.TempDir()
			src := filepath.Join(t.TempDir(), "src")
			mkdirs(t, src, ".")
			writeFiles(t, src, "data", "a")
			m := cursorTo(t, newTestModel(t, src, dst), "a")
			m = send(t, m, press(tea.KeyF6))
			if err := os.Rename(src, src+".old"); err != nil {
				t.Fatal(err)
			}
			c.replace(t, src, elsewhere)
			m = undoConfirmed(t, m, "Undo: move a back to "+src+"?")
			if want := "a: not moved back: " + c.want(src, elsewhere); logText(m) != want {
				t.Errorf("log %q, want %q", logText(m), want)
			}
			if readFile(t, filepath.Join(dst, "a")) != "data" {
				t.Error("a left the destination")
			}
			assertGone(t, filepath.Join(elsewhere, "a"))
			assertGone(t, filepath.Join(src, "a"))
		})
	}

	t.Run("pane on a link", func(t *testing.T) {
		dst, real := t.TempDir(), t.TempDir()
		link := filepath.Join(t.TempDir(), "link")
		if err := os.Symlink(real, link); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, real, "data", "a")
		m := cursorTo(t, newTestModel(t, link, dst), "a")
		m = send(t, m, press(tea.KeyF6))
		m = undoConfirmed(t, m, "Undo: move a back to "+link+"?")
		if len(m.errLog) != 0 || readFile(t, filepath.Join(real, "a")) != "data" {
			t.Fatalf("log %+v", m.errLog)
		}
	})
}

// The question says what undo cannot put back: what the move overwrote, and folders it
// merged into existing ones. Undo moves back the rest.
func TestUndoPromptSaysWhatCannotComeBack(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "a", "b")
	mkdirs(t, src, "m")
	writeFiles(t, filepath.Join(src, "m"), "x", "inner")
	writeFiles(t, dst, "old", "a")
	mkdirs(t, dst, "m")
	m := newTestModel(t, src, dst)
	items := []transferItem{
		{file: fileNamed(t, src, "a"), replace: true, dstID: localID(filepath.Join(dst, "a"), false)},
		cleanItem(fileNamed(t, src, "b")),
		{file: fileNamed(t, src, "m"), replace: true, dstID: localID(filepath.Join(dst, "m"), false)},
	}
	next, _ := m.Update(jobResult(t, m.startJob(transferJobTo(localFS{}, items, localFS{}, dst, fileID{}, "", true, copyOptions{}))))
	m = next.(model)
	m = undoConfirmed(t, m, "Undo: move 2 items back to "+src+"; the 1 item it overwrote cannot be brought back (1 merged folder cannot be undone)?")
	if len(m.errLog) != 0 || readFile(t, filepath.Join(src, "a")) != "new" || readFile(t, filepath.Join(src, "b")) != "new" {
		t.Fatalf("log %+v", m.errLog)
	}
	assertGone(t, filepath.Join(dst, "a"))
	if readFile(t, filepath.Join(dst, "m", "inner")) != "x" {
		t.Error("the merge was undone")
	}

	// A move that only merged pushes nothing.
	mkdirs(t, src, "m")
	writeFiles(t, filepath.Join(src, "m"), "y", "more")
	items = []transferItem{{file: fileNamed(t, src, "m"), replace: true, dstID: localID(filepath.Join(dst, "m"), false)}}
	next, _ = m.Update(jobResult(t, m.startJob(transferJobTo(localFS{}, items, localFS{}, dst, fileID{}, "", true, copyOptions{}))))
	if m = next.(model); len(m.undo.entries) != 0 {
		t.Errorf("stack %+v", m.undo.entries)
	}
}

// A new folder that had entries come and go is still the folder made: its change time is
// not compared, also where the filesystem keeps no birth time.
func TestUndoMkdirAfterEntriesCameAndWent(t *testing.T) {
	src, dir := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a")
	m := newTestModel(t, src, dir)
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyTab})
	m = send(t, m, press(tea.KeyF7))
	m = typeText(t, m, "new")
	m = send(t, m, press(tea.KeyEnter))
	path := filepath.Join(dir, "new")
	m.undo.entries = slices.Clone(m.undo.entries)
	m.undo.entries[0].folderID.btime = 0 // As on a filesystem without birth times

	next, _ := m.Update(jobResult(t, m.startJob(transferJobTo(localFS{}, cleanBatch(fileNamed(t, src, "a")), localFS{}, path, fileID{}, "", true, copyOptions{}))))
	m = next.(model)
	m = undoConfirmed(t, m, "Undo: move a back to "+src+"?")
	if readFile(t, filepath.Join(src, "a")) != "data" {
		t.Fatal("a not back")
	}
	m = undoConfirmed(t, m, "Undo: remove the new folder "+path+"?")
	assertGone(t, path)
	if len(m.errLog) != 0 {
		t.Errorf("log %+v", m.errLog)
	}
}

// recordedProgress records the totals a batch starts with, and cancels on the wait call
// numbered cancelAt.
type recordedProgress struct {
	noProgress
	starts   [][2]int64
	waits    int
	cancelAt int
	cancel   context.CancelFunc
}

func (p *recordedProgress) start(bytes, files int64) {
	p.starts = append(p.starts, [2]int64{bytes, files})
}
func (p *recordedProgress) wait(ctx context.Context) error {
	if p.waits++; p.waits == p.cancelAt {
		p.cancel()
	}
	return ctx.Err()
}

// A move back from several folders starts its progress once, with the totals of all,
// and a cancel says so once.
func TestMoveBackProgressAndCancel(t *testing.T) {
	moved := func(t *testing.T) []placedItem {
		dst := t.TempDir()
		var placed []placedItem
		for _, n := range []string{"a", "b", "c"} {
			src := t.TempDir()
			writeFiles(t, src, strings.Repeat(n, 2), n)
			res, err := transferBatch(context.Background(), cleanBatch(fileNamed(t, src, n)), dst, true, copyOptions{}, noProgress{})
			if err != nil {
				t.Fatal(err)
			}
			placed = append(placed, res.placed...)
		}
		return placed
	}
	p := &recordedProgress{}
	if done, _, err := moveBack(context.Background(), moved(t), copyOptions{}, p); done != 3 || err != nil {
		t.Fatalf("done %d, %v", done, err)
	}
	if len(p.starts) != 1 || p.starts[0] != [2]int64{6, 3} {
		t.Errorf("starts %v", p.starts)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p = &recordedProgress{cancelAt: 2, cancel: cancel}
	done, _, err := moveBack(ctx, moved(t), copyOptions{}, p)
	lines := errorLines(err)
	cancels := 0
	for _, l := range lines {
		if strings.Contains(l, "cancelled") {
			cancels++
		}
	}
	if done != 1 || !isCancel(err) || cancels != 1 || len(lines) != 2 || lines[1] != "1 item in other folders not moved back" {
		t.Errorf("done %d, lines %q", done, lines)
	}
}
