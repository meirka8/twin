package twin

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// dragged is what a drag gave.
type dragged struct {
	paths []string
	note  string
	err   error
}

// askDrag asks m what a drag from cell (x, y) takes, as DragPaths does on the loop, and
// fails if asking changed the cursor, the selection or the notices.
func askDrag(t *testing.T, m model, x, y int) dragged {
	t.Helper()
	state := func(m model) string {
		return fmt.Sprint(m.activeSide(), len(m.modals), m.notice, m.toast, len(m.errLog), len(m.jobs.list()),
			m.leftPane.cursor, m.leftPane.selected, m.leftPane.selectionLost, m.leftPane.path, m.leftPane.search.Value(),
			m.rightPane.cursor, m.rightPane.selected, m.rightPane.path, m.lastClick)
	}
	var got dragged
	n := 0
	after := send(t, m, dragAskMsg{ctx: context.Background(), col: x, row: y, answer: func(paths []string, note string, err error) {
		got = dragged{paths, note, err}
		n++
	}})
	if n != 1 {
		t.Fatalf("%d answers", n)
	}
	if was, is := state(m), state(after); was != is {
		t.Errorf("asking changed the model:\n%s\n%s", was, is)
	}
	if got.err != nil {
		assertInert(t, "the refusal", got.err.Error())
		if len(got.paths) != 0 || got.note != "" {
			t.Errorf("a refusal with %+v", got)
		}
	}
	assertInert(t, "the note", got.note)
	if strings.Contains(got.note, "\n") {
		t.Errorf("a note of several lines: %q", got.note)
	}
	return got
}

// hostClick handles msg as a Session does for a host that drew every frame at once: what
// the panes show counts from when the model last changed (keyClock).
func hostClick(t *testing.T, m model, msg tea.MouseClickMsg) model {
	t.Helper()
	m.onScreen.on = true
	m.syncScreen()
	m.onScreen.published(1)
	m.onScreen.stamp = clickStamp{at: m.keyClock(), settled: 1, painted: true}
	m = send(t, m, msg)
	m.onScreen.stamp = clickStamp{}
	return m
}

// pressOn is a left press on the entry of side's pane at path base name, and its cell.
func pressOn(t *testing.T, m model, side int, name string) (_ model, x, y int) {
	t.Helper()
	i := slices.IndexFunc(m.sidePane(side).files, func(f file) bool { return f.Name == name })
	if i < 0 {
		t.Fatalf("%q not listed: %s", name, names(m.sidePane(side).files))
	}
	x, y = rowCell(m, side, i)
	return hostClick(t, m, clickAt(x, y, 0)), x, y
}

// drag presses on name in the left pane and drags it.
func drag(t *testing.T, m model, name string) dragged {
	t.Helper()
	m, x, y := pressOn(t, m, sideLeft, name)
	return askDrag(t, m, x, y)
}

// wantDrag fails unless got is a drag of exactly paths, with no note.
func wantDrag(t *testing.T, got dragged, paths ...string) {
	t.Helper()
	wantNote(t, got, "", paths...)
}

// wantNote fails unless got is a drag of exactly paths with the note.
func wantNote(t *testing.T, got dragged, note string, paths ...string) {
	t.Helper()
	if got.err != nil || got.note != note || !slices.Equal(got.paths, paths) {
		t.Errorf("dragged %q, note %q, error %v; want %q, note %q", got.paths, got.note, got.err, paths, note)
	}
}

// wantRefused fails unless got is a refusal worth showing that says want.
func wantRefused(t *testing.T, got dragged, want string) {
	t.Helper()
	if got.err == nil || errors.Is(got.err, ErrNothingToDrag) || !strings.HasPrefix(got.err.Error(), "Drag") || !strings.Contains(got.err.Error(), want) {
		t.Errorf("dragged %q, error %v; want a refusal with %q", got.paths, got.err, want)
	}
}

// selecting selects names in the left pane.
func selecting(t *testing.T, m model, names ...string) model {
	t.Helper()
	for _, n := range names {
		m = send(t, cursorTo(t, m, n), press(tea.KeyInsert))
	}
	return m
}

func dragDir(t *testing.T, names ...string) (string, model) {
	t.Helper()
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", names...)
	m := newTestModel(t, dir, dir)
	m.onScreen.on = true
	m.syncScreen()
	return dir, m
}

// No cell but an entry's gives a drag, whatever is there, the quick view and the job strip
// included; and nothing there is worth telling the user, with the mouse off or a quick
// search open too.
func TestDragOnlyFromEntries(t *testing.T) {
	base := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	off := false
	noMouse := base
	noMouse.cfg.View.Mouse = &off
	jobs := base
	jobs.jobList = []jobInfo{{id: 1, kind: jobCopy, title: "Copy", state: jobRunning}}
	jobs.relayout()
	for what, m := range map[string]model{"panes": base, "quick view": send(t, base, ctrlQ), "two tabs": send(t, base, newTabKey),
		"typing": send(t, base, key('n')), "mouse off": noMouse, "job strip": jobs} {
		seen := map[hitKind]bool{}
		for y := -1; y <= m.height; y++ {
			for x := -1; x <= m.width; x++ {
				h := m.hitTest(x, y)
				if h.kind == hitRow {
					continue
				}
				seen[h.kind] = true
				if _, err := m.dragAt(x, y); !errors.Is(err, ErrNothingToDrag) {
					t.Fatalf("%s: a drag from %d,%d (%+v): %v", what, x, y, h, err)
				}
			}
		}
		for _, k := range []hitKind{hitNone, hitPane, hitHeader, hitStatus, hitKey} {
			if !seen[k] {
				t.Errorf("%s: no cell of kind %d", what, k)
			}
		}
		if what == "quick view" && !seen[hitPanel] {
			t.Error("no cell of the quick view")
		}
		if what == "job strip" && !seen[hitStrip] {
			t.Error("no cell of the job strip")
		}
	}
	// Pressed first, as the host does: a border and an empty row.
	for _, c := range [][2]int{{0, 5}, {5, 20}} {
		m := hostClick(t, base, clickAt(c[0], c[1], 0))
		if got := askDrag(t, m, c[0], c[1]); !errors.Is(got.err, ErrNothingToDrag) {
			t.Errorf("a drag from %v: %+v", c, got)
		}
	}
}

func TestDragEntryAndSelection(t *testing.T) {
	dir, m := dragDir(t, "a", "b", "c", "d")
	at := func(n string) string { return filepath.Join(dir, n) }

	wantDrag(t, drag(t, cursorTo(t, m, "b"), "b"), at("b")) // Under the cursor
	wantDrag(t, drag(t, cursorTo(t, m, "a"), "c"), at("c")) // Away from it

	// The other pane's entry, which the press makes active.
	right, x, y := pressOn(t, m, sideRight, "d")
	wantDrag(t, askDrag(t, right, x, y), at("d"))

	sel := selecting(t, m, "d", "a", "b")
	wantNote(t, drag(t, sel, "b"), "Dragging 3 items", at("a"), at("b"), at("d")) // In listing order
	wantDrag(t, drag(t, sel, "c"), at("c"))                                       // Not selected: alone
	if got, _, _ := pressOn(t, sel, sideLeft, "b"); len(got.leftPane.selected) != 3 {
		t.Errorf("the press left %d selected", len(got.leftPane.selected))
	}
}

// Selected entries the pane hides are not dragged, and the note says so.
func TestDragHiddenSelection(t *testing.T) {
	dir, m := dragDir(t, ".hid", "a", "b", "c")
	m = selecting(t, m, ".hid", "a", "b")
	m.leftPane.hideHidden = true
	m.leftPane.arrange()
	m.syncScreen() // As Update does
	a, b := filepath.Join(dir, "a"), filepath.Join(dir, "b")
	wantNote(t, drag(t, m, "a"), "Dragging 2 items; 1 selected item hidden as hidden files left out, still selected", a, b)
	wantDrag(t, drag(t, m, "c"), filepath.Join(dir, "c")) // No part of the selection: no note
	delete(m.leftPane.selected, b)
	wantNote(t, drag(t, m, "a"), "Drag: 1 selected item hidden as hidden files left out, still selected", a)
}

// The note counts the entries dragged that are scrolled out of view, in both modes.
func TestDragNoteOutOfView(t *testing.T) {
	names := make([]string, 200)
	for i := range names {
		names[i] = fmt.Sprintf("f%03d", i)
	}
	_, m := dragDir(t, names...)
	m.leftPane.mark(true, func(file) bool { return true })
	want := func(m model) string { // The first page has ".." too
		return fmt.Sprintf("Dragging 200 items, %d not in view", 200-(m.leftPane.pageSize()-1))
	}
	if got := drag(t, m, "f000"); got.err != nil || got.note != want(m) {
		t.Errorf("%q, %v; want %q", got.note, got.err, want(m))
	}
	brief := send(t, m, alt('t'))
	if got := drag(t, brief, "f030"); got.err != nil || got.note != want(brief) || want(m) == want(brief) {
		t.Errorf("Brief: %q, %v; want %q", got.note, got.err, want(brief))
	}
}

// A selection whose files are gone refuses, until the user picks another entry.
func TestDragSelectionLost(t *testing.T) {
	dir, m := dragDir(t, "a", "b", "c")
	m = selecting(t, m, "b")
	if err := os.Remove(filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, m.leftPane.reloadCmd("")())
	f, _ := m.leftPane.cursorFile()
	if !m.leftPane.selectionLost || f.IsParent {
		t.Fatalf("lost %v, cursor on %q", m.leftPane.selectionLost, f.Name)
	}
	wantRefused(t, drag(t, m, f.Name), "Drag: the selection changed on disk; select again")
	other := map[string]string{"a": "c", "c": "a"}[f.Name]
	wantDrag(t, drag(t, m, other), filepath.Join(dir, other))
}

func TestDragParentAndOddFiles(t *testing.T) {
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "folder")
	writeFiles(t, dir, "data", "file")
	for link, to := range map[string]string{"broken": "nowhere", "link": "file", "linkdir": "folder", "tofifo": "fifo"} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	if err := unix.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)
	wantRefused(t, drag(t, m, ".."), "the folder above")
	wantRefused(t, drag(t, m, "broken"), "broken is a broken link")
	wantRefused(t, drag(t, m, "fifo"), "fifo is neither a file nor a folder")
	wantRefused(t, drag(t, m, "tofifo"), "a link to neither a file nor a folder: tofifo")
	wantDrag(t, drag(t, m, "folder"), filepath.Join(dir, "folder"))
	// A link as its own path, the note saying where it leads.
	wantNote(t, drag(t, m, "link"), "Link: link → file", filepath.Join(dir, "link"))
	wantNote(t, drag(t, m, "linkdir"), "Link: linkdir → folder", filepath.Join(dir, "linkdir"))
	// One bad entry refuses the selection whole.
	wantRefused(t, drag(t, selecting(t, m, "file", "broken"), "file"), "broken is a broken link")
	// A link broken since it was listed.
	if err := os.Remove(filepath.Join(dir, "file")); err != nil {
		t.Fatal(err)
	}
	m.leftPane.selected = nil
	wantRefused(t, drag(t, m, "link"), "a link that leads nowhere now: link")
	// And one that leads to a folder where it led to a file.
	mkdirs(t, dir, "file")
	wantRefused(t, drag(t, m, "link"), "what the link link leads to changed")
}

// A link is dragged only while every step it takes stays below the folder listed, or
// searched; many are named in part.
func TestDragLinks(t *testing.T) {
	base := realDir(t, t.TempDir())
	mkdirs(t, base, "in/sub", "in/.ssh", "in-not", "outside", "mid")
	writeFiles(t, filepath.Join(base, "outside"), "SECRET", "secret")
	writeFiles(t, filepath.Join(base, "in-not"), "x", "f")
	writeFiles(t, filepath.Join(base, "in", "sub"), "x", "f")
	writeFiles(t, filepath.Join(base, "in", ".ssh"), "key", "id")
	dir := filepath.Join(base, "in")
	for link, to := range map[string]string{
		"notes.txt": "../outside/secret", "abs": filepath.Join(base, "outside"), "prefix": "../in-not/f", "up": "..",
		"hop": "sub/out", "sub/out": "../../outside/secret",
		"cwd":      "/proc/self/cwd/.ssh/id", // Inside, but only for Twin
		"viamid":   "../mid/m",               // Ends inside, by a link outside
		"absin":    filepath.Join(dir, "sub", "f"),
		"back":     "../in/sub/f",
		"../mid/m": "../in/sub/f",
		"l1":       "sub/f", "l2": "sub", "l3": "l1", "l4": "sub/../sub/f", "self": ".",
	} {
		if err := os.Symlink(to, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	m := newTestModel(t, dir, dir)
	for _, n := range []string{"notes.txt", "abs", "prefix", "up", "hop", "cwd", "viamid", "absin", "back"} {
		wantRefused(t, drag(t, m, n), "Drag: a link that is absolute or leaves this folder cannot be dragged: "+n+" → ")
	}
	sel := selecting(t, m, "l1", "l2", "l3", "l4")
	at := func(n string) string { return filepath.Join(dir, n) }
	wantNote(t, drag(t, sel, "l1"), "Dragging 4 items; Links: l2 → sub, l1 → sub/f, l3 → sub/f and 1 more", at("l2"), at("l1"), at("l3"), at("l4"))
	sel.leftPane.selected = nil
	wantNote(t, drag(t, m, "self"), "Link: self → .", at("self")) // The folder itself

	// A pane on a link to the folder: below is below the real one.
	way := filepath.Join(base, "way")
	if err := os.Symlink(dir, way); err != nil {
		t.Fatal(err)
	}
	wantNote(t, drag(t, newTestModel(t, way, way), "l1"), "Link: l1 → sub/f", filepath.Join(way, "l1"))

	// Search results: below the folder searched, not only the result's own.
	if err := os.Symlink("../l1", at("sub/upin")); err != nil {
		t.Fatal(err)
	}
	found := findFor(t, newTestModel(t, dir, dir), "upin")
	wantNote(t, drag(t, found, "upin"), "Link: sub/upin → sub/f", at("sub/upin"))
	wantRefused(t, drag(t, newTestModel(t, at("sub"), dir), "upin"), "leaves this folder") // But not from there
	for _, n := range []string{"out", "cwd", "viamid"} {
		wantRefused(t, drag(t, findFor(t, newTestModel(t, dir, dir), n), n), "leaves this folder")
	}

	m.leftPane.selected = nil
	old := openBeneath
	defer func() { openBeneath = old }()
	for _, tt := range []struct {
		err  error
		want string
	}{{unix.ENOSYS, "links cannot be checked on this kernel"}, {unix.EPERM, "cannot check where the link l1 leads"}, {unix.EAGAIN, "cannot check"}} {
		openBeneath = func(int, string) (int, error) { return -1, tt.err }
		wantRefused(t, drag(t, m, "l1"), tt.want)
	}
}

// Files of the kernel are refused by their filesystem, and so is a link on it.
func TestDragKernelFiles(t *testing.T) {
	_, m := dragDir(t, "a")
	old := fsType
	defer func() { fsType = old }()
	for magic := range kernelFS {
		fsType = func(*os.File) (int64, error) { return magic, nil }
		wantRefused(t, drag(t, m, "a"), "a file of the kernel or a device's")
	}
	fsType = func(*os.File) (int64, error) { return 0, unix.EIO }
	wantRefused(t, drag(t, m, "a"), "cannot tell the filesystem of a")
	fsType = old
	for _, p := range []string{"/proc/self/status", "/proc/self/exe", "/dev", "/dev/null"} { // The real thing
		f, err := os.Lstat(p)
		if err != nil {
			t.Skip(err)
		}
		if err := checkOnDisk(file{Name: f.Name(), Path: p, ID: localID(p, false)}); err == nil || !strings.Contains(err.Error(), "of the kernel") {
			t.Errorf("%s: %v", p, err)
		}
	}
	// By the path alone, as devtmpfs may say it is a tmpfs; /dev/shm is one for files.
	fsType = func(*os.File) (int64, error) { return unix.TMPFS_MAGIC, nil }
	for p, refused := range map[string]bool{"/dev": true, "/dev/shm": false} {
		f, err := os.Open(p)
		if err != nil {
			continue
		}
		if err := notKernelFS(file{Name: "x"}, f); (err != nil) != refused {
			t.Errorf("%s: %v", p, err)
		}
		f.Close()
	}
}

// A file or a folder replaced since it was listed is not dragged.
func TestDragReplaced(t *testing.T) {
	dir, m := dragDir(t, "a", "b", "c")
	if err := os.Rename(filepath.Join(dir, "c"), filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, drag(t, m, "b"), "b changed since it was listed")
	wantDrag(t, drag(t, m, "a"), filepath.Join(dir, "a"))
	wantRefused(t, drag(t, selecting(t, m, "a", "b"), "a"), "b changed since it was listed") // Halfway
	wantRefused(t, drag(t, m, "c"), "c changed since it was listed")                         // Gone
	m.leftPane.selected = nil

	// Another folder at the path, holding the same file (a hard link of it).
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, dir, ".")
	if err := os.Link(filepath.Join(dir+".old", "a"), filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	wantRefused(t, drag(t, m, "a"), "is no longer the folder listed")
}

// The press must still be on the same file: a listing that moved under the pointer, a
// double click, another button, another cell or no press at all refuse.
func TestDragNeedsItsPress(t *testing.T) {
	dir, m := dragDir(t, "b", "c")
	x, y := rowCell(m, sideLeft, 1) // b
	wantRefused(t, askDrag(t, m, x, y), "press on the entry again")

	pressed := hostClick(t, m, clickAt(x, y, 0))
	wantRefused(t, askDrag(t, pressed, x, y+1), "press on the entry again")
	writeFiles(t, dir, "new", "a") // Listed where b was
	moved := send(t, pressed, pressed.leftPane.reloadCmd("")())
	if moved.leftPane.files[1].Name != "a" {
		t.Fatalf("listed %s", names(moved.leftPane.files))
	}
	wantRefused(t, askDrag(t, moved, x, y), "the entry under the pointer changed")

	right := hostClick(t, m, tea.MouseClickMsg{X: x, Y: y, Button: tea.MouseRight})
	wantRefused(t, askDrag(t, right, x, y), "only the left button")
	// Ctrl deselects the entry, Shift selects up to it: neither press drags.
	for _, mod := range []tea.KeyMod{tea.ModCtrl, tea.ModShift, tea.ModAlt, tea.ModCtrl | tea.ModShift} {
		held := hostClick(t, selecting(t, newTestModel(t, dir, dir), "b", "c"), clickAt(x, y, mod))
		wantRefused(t, askDrag(t, held, x, y), "Ctrl, Shift or Alt does not drag")
	}
	locked := hostClick(t, m, clickAt(x, y, tea.ModCapsLock|tea.ModNumLock))
	wantDrag(t, askDrag(t, locked, x, y), filepath.Join(dir, "b"))

	// The second press of a double click on a folder entered it.
	mkdirs(t, dir, "0dir/in")
	now := goldenNow().Add(time.Hour)
	twice := fixedClock(newTestModel(t, dir, dir), &now)
	twice, x, y = pressOn(t, twice, sideLeft, "0dir")
	twice = hostClick(t, twice, clickAt(x, y, 0))
	if twice.leftPane.path != filepath.Join(dir, "0dir") {
		t.Fatalf("pane at %s", twice.leftPane.path)
	}
	wantRefused(t, askDrag(t, twice, x, y), "press on the entry again")

	off := false
	m.cfg.View.Mouse = &off
	wantRefused(t, askDrag(t, m, x, y), "the mouse is off")
}

// A press on a row that came to show its entry just before is no aim at it: the user saw
// the list as it was. After the guard, and on a row that did not change, it drags.
func TestDragListChangedBeforeThePress(t *testing.T) {
	const changed = "the list or the selection just changed"
	now := goldenNow().Add(time.Hour)
	setup := func(t *testing.T) (string, model) {
		dir, m := dragDir(t, "b", "c", ".z")
		return dir, fixedClock(m, &now)
	}
	try := func(t *testing.T, m model, name string, wait time.Duration) dragged {
		t.Helper()
		now = now.Add(wait)
		return drag(t, m, name)
	}
	almost := dragRowGuard - time.Millisecond

	t.Run("listing", func(t *testing.T) {
		dir, m := setup(t)
		writeFiles(t, dir, "new", "a") // Where b was
		m = send(t, m, m.leftPane.reloadCmd("")())
		wantRefused(t, try(t, m, "a", almost), changed)
		m.lastClick = clickMemo{}
		wantDrag(t, try(t, m, "a", time.Millisecond), filepath.Join(dir, "a"))

		writeFiles(t, dir, "new", "d") // Below c: its row shows the same
		m = send(t, m, m.leftPane.reloadCmd("")())
		wantDrag(t, try(t, m, "c", 0), filepath.Join(dir, "c"))
		wantRefused(t, try(t, m, "d", 0), changed)
	})
	for what, change := range map[string]func(t *testing.T, m model) model{
		"sort": func(t *testing.T, m model) model {
			cmd := m.leftPane.sortBy(m.leftPane.sort.key) // Again: the other way round
			return send(t, m, cmd())
		},
		"hidden": func(t *testing.T, m model) model { return runAction(t, m, "toggle_hidden") },
		"filter": func(t *testing.T, m model) model {
			return send(t, send(t, runAction(t, m, "filter"), key('b')), press(tea.KeyEnter))
		},
		"tab":   func(t *testing.T, m model) model { return send(t, m, newTabKey) },
		"brief": func(t *testing.T, m model) model { return send(t, m, alt('t')) },
		"swap":  func(t *testing.T, m model) model { return runAction(t, m, "swap_panes") },
		"dialog": func(t *testing.T, m model) model {
			return send(t, send(t, m, press(tea.KeyF1)), press(tea.KeyEscape))
		},
	} {
		t.Run(what, func(t *testing.T) {
			dir, m := setup(t)
			m = change(t, m)
			if len(m.modals) > 0 {
				t.Fatalf("%T open", top(m))
			}
			m.activate(sideLeft)
			m.syncScreen() // As Update does after the action
			name := "b"
			if what == "sort" {
				name = "c" // b, in the middle, stays where it was
			}
			wantRefused(t, try(t, m, name, almost), changed)
			m.lastClick = clickMemo{}
			wantDrag(t, try(t, m, name, time.Millisecond), filepath.Join(dir, name))
		})
	}
	t.Run("job strip", func(t *testing.T) { // Takes lines from the panes, moves no row
		dir, m := setup(t)
		m.jobList = []jobInfo{{id: 1, kind: jobCopy, title: "Copy", state: jobRunning}}
		m.relayout()
		m.syncScreen()
		wantDrag(t, try(t, m, "b", 0), filepath.Join(dir, "b"))
	})
}

// What moves the rows without changing the list holds a drag too; what leaves them does not.
func TestDragRowsMovedBeforeThePress(t *testing.T) {
	files := make([]string, 200)
	for i := range files {
		files[i] = fmt.Sprintf("f%03d", i)
	}
	resize := func(w, h int) func(*testing.T, model) model {
		return func(t *testing.T, m model) model { return send(t, m, tea.WindowSizeMsg{Width: w, Height: h}) }
	}
	does := func(msg tea.Msg) func(*testing.T, model) model {
		return func(t *testing.T, m model) model { return send(t, m, msg) }
	}
	for _, tt := range []struct {
		what   string
		before func(*testing.T, model) model // Long before
		change func(*testing.T, model) model
		side   int
		held   bool
	}{
		{"wheel", nil, does(wheelAt(3, 3, true)), sideLeft, true},
		{"page down", nil, does(press(tea.KeyPgDown)), sideLeft, true},
		{"width", nil, resize(90, 28), sideLeft, true},
		{"quick view off", does(ctrlQ), does(ctrlQ), sideRight, true},
		{"height, Brief", does(alt('t')), resize(84, 24), sideLeft, true},
		{"height, Full", nil, resize(84, 24), sideLeft, false},
		{"cursor", nil, does(press(tea.KeyDown)), sideLeft, false},
		{"other pane", nil, func(t *testing.T, m model) model { return send(t, m, wheelAt(60, 3, true)) }, sideLeft, false},
	} {
		t.Run(tt.what, func(t *testing.T) {
			_, m := dragDir(t, files...)
			now := goldenNow().Add(time.Hour)
			m = fixedClock(m, &now)
			if tt.before != nil {
				m = tt.before(t, m)
			}
			now = now.Add(time.Hour)
			m = tt.change(t, m)
			p := m.sidePane(tt.side)
			name := p.files[p.viewportY+2].Name
			now = now.Add(dragRowGuard - time.Millisecond)
			pressed, x, y := pressOn(t, m, tt.side, name)
			if got := askDrag(t, pressed, x, y); tt.held {
				wantRefused(t, got, "just changed")
			} else if got.err != nil {
				t.Error(got.err)
			}
			now = now.Add(time.Millisecond)
			pressed, x, y = pressOn(t, m, tt.side, name)
			if got := askDrag(t, pressed, x, y); got.err != nil {
				t.Errorf("after the guard: %v", got.err)
			}
		})
	}
}

// A selection that changed just before the press, out of view too, is not one the user saw.
func TestDragSelectionChangedBeforeThePress(t *testing.T) {
	const changed = "the list or the selection just changed"
	files := make([]string, 100)
	for i := range files {
		files[i] = fmt.Sprintf("f%03d", i)
	}
	setup := func(t *testing.T) (string, model, *time.Time) {
		dir, m := dragDir(t, files...)
		now := goldenNow().Add(time.Hour)
		m = fixedClock(m, &now)
		m = selecting(t, m, "f001", "f099")
		m = send(t, m, press(tea.KeyHome))
		now = now.Add(time.Hour)
		return dir, m, &now
	}
	check := func(t *testing.T, m model, now *time.Time, want int) {
		t.Helper()
		*now = now.Add(20 * time.Millisecond)
		wantRefused(t, drag(t, m, "f001"), changed)
		m.lastClick = clickMemo{}
		*now = now.Add(dragRowGuard)
		if got := drag(t, m, "f001"); got.err != nil || len(got.paths) != want {
			t.Errorf("after the guard: %+v", got)
		}
	}
	t.Run("grown", func(t *testing.T) {
		_, m, now := setup(t)
		p := &m.leftPane
		m.reselect(p.source, p.path, p.dirID, p.files[90:92])
		m.syncScreen() // As Update does
		check(t, m, now, 4)
	})
	t.Run("shrunk", func(t *testing.T) {
		dir, m, now := setup(t)
		if err := os.Remove(filepath.Join(dir, "f099")); err != nil {
			t.Fatal(err)
		}
		m = send(t, m, m.leftPane.reloadCmd("")())
		check(t, m, now, 1)
	})
}

// The set dragged is the one selected when the button went down: one that grew or shrank
// since refuses.
func TestDragSelectionChangedSinceThePress(t *testing.T) {
	const changed = "the selection changed since the press"
	dir, m := dragDir(t, "a", "b", "c")
	grown, x, y := pressOn(t, m, sideLeft, "a")
	p := &grown.leftPane
	grown.reselect(p.source, p.path, p.dirID, p.files[1:]) // As a job that could not trash them does
	if len(p.selected) != 3 {
		t.Fatalf("%d selected", len(p.selected))
	}
	wantRefused(t, askDrag(t, grown, x, y), changed)

	shrunk, x, y := pressOn(t, selecting(t, newTestModel(t, dir, dir), "a", "c"), sideLeft, "a")
	if err := os.Remove(filepath.Join(dir, "c")); err != nil {
		t.Fatal(err)
	}
	shrunk = send(t, shrunk, shrunk.leftPane.reloadCmd("")())
	if len(shrunk.leftPane.selected) != 1 {
		t.Fatalf("%d selected", len(shrunk.leftPane.selected))
	}
	wantRefused(t, askDrag(t, shrunk, x, y), changed)
}

// A file still being written is the same file: a reload between the press and the drag,
// with its new change time, does not refuse it.
func TestDragFileBeingWritten(t *testing.T) {
	dir, m := dragDir(t, "a", "b")
	m, x, y := pressOn(t, m, sideLeft, "a")
	was := m.leftPane.files[1].ID
	if err := os.Chmod(filepath.Join(dir, "a"), 0o600); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, m.leftPane.reloadCmd("")())
	m.leftPane.files[1].ID.ctime++ // Whatever the clock's grain
	if now := m.leftPane.files[1].ID; now == was || !now.same(was) {
		t.Fatalf("was %+v, now %+v", was, now)
	}
	if m.leftPane.files[1].ID.btime == 0 {
		t.Skip("no birth times here: unchanged compares the change time")
	}
	wantDrag(t, askDrag(t, m, x, y), filepath.Join(dir, "a"))
}

// Outside a Session nothing is kept for drags, and nothing is dragged.
func TestDragNotKeptWithoutASession(t *testing.T) {
	dir, _ := dragDir(t, "a")
	m := selecting(t, newTestModel(t, dir, dir), "a")
	x, y := rowCell(m, sideLeft, 1)
	m = send(t, m, clickAt(x, y, 0))
	if sc := m.onScreen; sc.on || sc.fresh || sc.rows[0].rows != nil || sc.sel[0].sel != nil || m.lastClick.press.on {
		t.Errorf("kept %+v, press %+v", sc, m.lastClick.press)
	}
	wantRefused(t, askDrag(t, m, x, y), "press on the entry again")
}

// The log of paints: the last frame on the screen for the guard, whatever came since, and
// never too early when it overflows.
func TestDragPaintLog(t *testing.T) {
	at := func(ms int) time.Time { return goldenNow().Add(time.Duration(ms) * time.Millisecond) }
	var l paintLog
	if c := l.stamp(at(0)); c.painted || c.settled != 0 {
		t.Errorf("empty: %+v", c)
	}
	l.add(1, at(0))
	l.add(3, at(100))
	l.add(3, at(400)) // Drawn again
	l.add(2, at(450)) // Late
	for ms, want := range map[int]uint64{499: 0, 500: 1, 599: 1, 600: 3, 9999: 3} {
		if c := l.stamp(at(ms)); !c.painted || c.settled != want {
			t.Errorf("at %d ms: %+v, want frame %d", ms, c, want)
		}
	}
	for i := range 10 * paintsKept { // All within a tenth of a second
		l.add(uint64(4+i), at(1000).Add(time.Duration(i)*30*time.Microsecond))
	}
	if len(l.paints) > paintsKept {
		t.Errorf("%d kept", len(l.paints))
	}
	if c := l.stamp(at(1200)); c.settled != 3 {
		t.Errorf("full: %+v", c)
	}
	last := l.paints[len(l.paints)-1]
	if c := l.stamp(last.at.Add(dragRowGuard)); c.settled != uint64(3+10*paintsKept) {
		t.Errorf("full, settled: %+v", c)
	}
}

// A plugin that moved the panes around the press holds the drag, as it holds the actions.
func TestDragHeldAfterAPlugin(t *testing.T) {
	_, m := dragDir(t, "a")
	m, x, y := pressOn(t, m, sideLeft, "a")
	for _, d := range []time.Duration{-pluginMoveGuard / 2, time.Second} { // Before the press, and since
		m.pluginMoved = m.lastClick.press.stamp.at.Add(d)
		wantRefused(t, askDrag(t, m, x, y), "Drag: a plugin just changed the panes; press again")
	}
	m.pluginMoved = m.lastClick.press.stamp.at.Add(-pluginMoveGuard)
	if got := askDrag(t, m, x, y); got.err != nil {
		t.Error(got.err)
	}
}

func TestDragBehindADialogOrASearch(t *testing.T) {
	_, m := dragDir(t, "a", "b")
	m, x, y := pressOn(t, m, sideLeft, "a")
	help := send(t, m, press(tea.KeyF1))
	if top(help) == nil {
		t.Fatal("no dialog")
	}
	if got := askDrag(t, help, x, y); !errors.Is(got.err, ErrNothingToDrag) || !strings.Contains(got.err.Error(), "a dialog is open") {
		t.Errorf("behind a dialog: %+v", got)
	}
	for what, s := range map[string]model{"typed": send(t, m, key('b')), "opened": runAction(t, m, "quick_search")} {
		if !s.leftPane.typing() {
			t.Fatalf("%s: not typing", what)
		}
		wantRefused(t, askDrag(t, s, x, y), "the quick search is open")
	}
	// The press ends a search, so a drag from it goes.
	if got := drag(t, send(t, m, key('b')), "a"); got.err != nil {
		t.Error(got.err)
	}
}

// The trash refuses, whole items and what is inside a trashed folder.
func TestDragFromTheTrash(t *testing.T) {
	homeTrash(t)
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "d")
	writeFiles(t, filepath.Join(dir, "d"), "inner", "f")
	trashed(t, dir, "d")
	m := openTrashPane(t, newTestModel(t, dir, dir))
	wantRefused(t, drag(t, m, "d"), "Drag: "+errTrashReadOnly.Error())
	in := send(t, cursorTo(t, m, "d"), press(tea.KeyEnter))
	wantRefused(t, drag(t, in, "f"), "Drag: "+errTrashReadOnly.Error())
}

func TestDragSearchResults(t *testing.T) {
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "p", "q")
	writeFiles(t, filepath.Join(root, "p"), "p", "one.txt")
	writeFiles(t, filepath.Join(root, "q"), "q", "two.txt")
	m := findFor(t, newTestModel(t, root, root), ".txt")
	wantDrag(t, drag(t, m, "two.txt"), filepath.Join(root, "q", "two.txt"))
	wantNote(t, drag(t, selecting(t, m, "one.txt", "two.txt"), "two.txt"), "Dragging 2 items", filepath.Join(root, "p", "one.txt"), filepath.Join(root, "q", "two.txt"))

	swapped, _, _, _ := swappedResult(t)
	wantRefused(t, drag(t, swapped, "x.txt"), errFoundElsewhere.Error())
}

func TestDragRefusesOtherSources(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	writeArchive(t, dir, "z.zip", zipBytes(t, zm{name: "a.txt", body: "a"}))
	m := enterArchive(t, newTestModel(t, dir, other), "z.zip")
	if _, ok := m.leftPane.source.(*archiveSource); !ok {
		t.Fatalf("pane on %T", m.leftPane.source)
	}
	wantRefused(t, drag(t, m, "a.txt"), "Drag: files in an archive cannot be dragged; copy them out first")

	fixture := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	fixture.keyClock = steppingClock()
	fixture.lastClick = clickMemo{}
	wantRefused(t, drag(t, fixture, "notes.txt"), "Drag works on the local filesystem only")

	remote, root, _, _ := sftpModel(t, "")
	writeFiles(t, root, "hello", "a.txt")
	remote = connectLeft(t, remote, fakeHost, "/")
	if !isSFTP(remote.leftPane.source) {
		t.Fatalf("pane on %T, log %+v", remote.leftPane.source, remote.errLog)
	}
	wantRefused(t, drag(t, remote, "a.txt"), "Drag works on the local filesystem only, not on fakehost")

	// The command asks again, whatever the plan says.
	if _, _, err := (dragPlan{src: remote.leftPane.source}).check(context.Background()); err == nil {
		t.Error("the check let a remote source through")
	}
}

func TestDragCount(t *testing.T) {
	names := make([]string, dragMax+1)
	for i := range names {
		names[i] = fmt.Sprintf("f%04d", i)
	}
	dir, m := dragDir(t, names...)
	m.leftPane.mark(true, func(f file) bool { return f.Name != names[dragMax] })
	if got := drag(t, m, names[0]); got.err != nil || len(got.paths) != dragMax {
		t.Errorf("%d paths, %v", len(got.paths), got.err)
	}
	m.leftPane.mark(true, func(file) bool { return true })
	wantRefused(t, drag(t, m, names[0]), "1001 items are selected, and a drag takes at most 1000")

	// Nobody waits any more: the check stops.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	p := m.leftPane
	if _, _, err := (dragPlan{src: localFS{}, dir: dir, dirID: p.dirID, files: p.selectedFiles()}).check(ctx); !errors.Is(err, errDragSlow) {
		t.Errorf("a cancelled check: %v", err)
	}
}

// A name in any bytes is dragged as it is, and names in refusals and notices are drawn
// inert; a path no file can have is refused.
func TestDragNames(t *testing.T) {
	dir, m := dragDir(t, hostileNames...)
	for _, n := range hostileNames {
		wantDrag(t, drag(t, m, n), filepath.Join(dir, n))
	}
	for _, n := range hostileNames {
		if err := os.Remove(filepath.Join(dir, n)); err != nil {
			t.Fatal(err)
		}
		got := drag(t, m, n)
		wantRefused(t, got, "changed since it was listed")
		next, _ := m.Update(sessionNoticeMsg{text: got.err.Error() + n}) // A host's text, whatever is in it
		if shown := next.(model); shown.notice == "" || !strings.Contains(shown.statusBarView(), "Drag: ") {
			t.Errorf("not shown: %q", shown.notice)
		} else {
			assertInert(t, "a notice of the host", shown.render())
		}
	}
	hostile := "l\x1b]52;c;eA==\x07\u202e\n"
	target := "t\x1b[2J\u2028\nx"
	writeFiles(t, dir, "x", target)
	if err := os.Symlink(target, filepath.Join(dir, hostile)); err != nil {
		t.Fatal(err)
	}
	m = newTestModel(t, dir, dir)
	wantNote(t, drag(t, m, hostile), "Link: l?]52;c;eA==??? → t?[2J??x", filepath.Join(dir, hostile))
	if err := os.Symlink("../"+target, filepath.Join(dir, "out"+hostile)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(filepath.Dir(dir), target), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m = newTestModel(t, dir, dir)
	wantRefused(t, drag(t, m, "out"+hostile), "leaves this folder cannot be dragged: outl?]52;c;eA==??? → ../t?[2J??x")
	id := fileID{dev: 1, ino: 1}
	for _, p := range []string{"/a\x00b", "a", "", "/a/../b", "/a/"} {
		if err := checkDragged(file{Name: "f", Path: p, ID: id}); err == nil {
			t.Errorf("%q may be dragged", p)
		}
	}
	if err := checkDragged(file{Name: "f", Path: "/f"}); err == nil {
		t.Error("a file of no known identity may be dragged")
	}
	if got := dragFailed(changedSinceListed("Drag: x")).Error(); !strings.HasPrefix(got, "Drag: Drag: x changed") {
		t.Errorf("%q", got)
	}
}

// testClock is a clock that a test moves, read from any goroutine.
type testClock struct {
	mu sync.Mutex
	at time.Time
}

func (c *testClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.at
}

func (c *testClock) add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.at = c.at.Add(d)
}

// dragSession is a session on a folder of the files names, settled, its frame not drawn yet,
// and the cell of the first of them; clock is the time for the model and the session. An
// answer has a minute, so that none is late on a slow machine.
func dragSession(t *testing.T, opts SessionOptions, files ...string) (s *Session, clock *testClock, dir string, x, y int) {
	t.Helper()
	dir = realDir(t, t.TempDir())
	writeFiles(t, dir, "data", files...)
	was := dragWait
	dragWait = time.Minute
	t.Cleanup(func() { dragWait = was })
	clock = &testClock{at: goldenNow()}
	m := newModel(dir, dir)
	m.keyClock = clock.now
	s = mustStart(t, m, opts)
	s.now = clock.now // Read by Send of a click and Painted only
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	waitIdle(t, s)
	inspect(t, s, func(m *model) { x, y = rowCell(*m, sideLeft, 1) })
	return s, clock, dir, x, y
}

// paint is the host drawing the session's frame.
func paint(s *Session) { s.Painted(s.Frame().Seq) }

// asked is the answer of DragPaths.
func asked(s *Session, x, y int) dragged {
	paths, note, err := s.DragPaths(x, y)
	return dragged{paths, note, err}
}

// reloadLeft reads the left pane again and waits for its frame.
func reloadLeft(t *testing.T, s *Session) {
	t.Helper()
	act(t, s, func(m *model) tea.Cmd { return m.leftPane.reloadCmd("") })
	waitIdle(t, s)
}

// The press sent before is handled before the answer; the refusal reaches the status bar.
func TestSessionDragPaths(t *testing.T) {
	s, clock, dir, x, y := dragSession(t, SessionOptions{}, "a", "b")
	paint(s)
	clock.add(time.Minute)
	if got := asked(s, x, y); got.err == nil {
		t.Error("a drag without its press")
	} else {
		s.Notify(got.err.Error())
		inspect(t, s, func(m *model) {
			if m.notice != got.err.Error() || len(m.errLog) != 0 {
				t.Errorf("notice %q, log %v", m.notice, m.errLog)
			}
		})
	}
	sendOK(t, s, clickAt(x, y+1, 0))
	waitIdle(t, s)
	seq := s.Frame().Seq
	wantDrag(t, asked(s, x, y+1), filepath.Join(dir, "b"))
	waitIdle(t, s)
	if now := s.Frame().Seq; now != seq {
		t.Errorf("asking drew frame %d after %d", now, seq)
	}
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if got := asked(s, x, y+1); !errors.Is(got.err, ErrSessionEnded) || got.paths != nil {
		t.Errorf("after Close: %+v", got)
	}
	s.Notify("late") // Nothing, and no panic
	s.Painted(1)
}

// The guard is about what was on the screen as the button went down.
func TestSessionDragOnScreen(t *testing.T) {
	const changed = "just changed"
	// b and c on the screen for a minute, then a comes where b was, in the model only.
	moved := func(t *testing.T) (s *Session, clock *testClock, dir string, x, y int) {
		s, clock, dir, x, y = dragSession(t, SessionOptions{}, "b", "c")
		paint(s)
		clock.add(time.Minute)
		writeFiles(t, dir, "new", "a")
		reloadLeft(t, s)
		return s, clock, dir, x, y
	}
	t.Run("slow host", func(t *testing.T) { // Pressed on the old frame, 700 ms after the change
		s, clock, _, x, y := moved(t)
		clock.add(700 * time.Millisecond)
		sendOK(t, s, clickAt(x, y, 0))
		paint(s)
		clock.add(time.Minute)
		wantRefused(t, asked(s, x, y), changed)
	})
	t.Run("late paint", func(t *testing.T) { // Drawn 100 ms before the press
		s, clock, dir, x, y := moved(t)
		clock.add(410 * time.Millisecond)
		paint(s)
		clock.add(100 * time.Millisecond)
		sendOK(t, s, clickAt(x, y, 0))
		wantRefused(t, asked(s, x, y), changed)
		clock.add(dragRowGuard) // Drawn for long enough now
		sendOK(t, s, clickAt(x, y, 0))
		wantDrag(t, asked(s, x, y), filepath.Join(dir, "a"))
	})
	t.Run("click handled late", func(t *testing.T) { // Its stamp is of when it was sent
		s, clock, _, x, y := moved(t)
		paint(s)
		clock.add(100 * time.Millisecond)
		reached, release := make(chan struct{}), make(chan struct{})
		s.enqueue(probeMsg{done: make(chan struct{}), f: func(*model) tea.Cmd {
			close(reached)
			<-release
			return nil
		}})
		waitClosed(t, reached, "the loop")
		sendOK(t, s, clickAt(x, y, 0))
		clock.add(time.Minute)
		close(release)
		wantRefused(t, asked(s, x, y), changed)
	})
	t.Run("changed after it was sent", func(t *testing.T) { // Sent on b, handled on a
		s, clock, dir, x, y := dragSession(t, SessionOptions{}, "b", "c")
		paint(s)
		clock.add(time.Minute)
		writeFiles(t, dir, "new", "a")
		reached, release := make(chan struct{}), make(chan struct{})
		s.enqueue(probeMsg{done: make(chan struct{}), f: func(m *model) tea.Cmd {
			close(reached)
			<-release
			p := &m.leftPane
			p.applyListing(p.reloadCmd("")().(directoryLoadedMsg))
			return nil
		}})
		waitClosed(t, reached, "the loop")
		sendOK(t, s, clickAt(x, y, 0))
		close(release)
		wantRefused(t, asked(s, x, y), changed)
	})
	t.Run("never painted", func(t *testing.T) {
		s, clock, _, x, y := dragSession(t, SessionOptions{}, "a")
		s.Painted(s.Frame().Seq + 1) // No such frame
		clock.add(time.Minute)
		sendOK(t, s, clickAt(x, y, 0))
		if got := asked(s, x, y); !errors.Is(got.err, errNotPainted) {
			t.Errorf("%+v", got)
		}
	})
	t.Run("another change just before", func(t *testing.T) { // Another row, and a notice
		s, clock, dir, x, y := dragSession(t, SessionOptions{}, "a", "b")
		paint(s)
		clock.add(time.Minute)
		seq := s.Frame().Seq
		writeFiles(t, dir, "new", "z")
		reloadLeft(t, s)
		s.Notify("something else")
		inspect(t, s, func(*model) {})
		if s.Frame().Seq == seq {
			t.Fatal("no new frame")
		}
		paint(s)
		clock.add(10 * time.Millisecond)
		sendOK(t, s, clickAt(x, y, 0))
		wantDrag(t, asked(s, x, y), filepath.Join(dir, "a"))
	})
	t.Run("the same look", func(t *testing.T) { // Another file under the name: no new frame
		s, clock, dir, x, y := dragSession(t, SessionOptions{}, "a", "b")
		paint(s)
		clock.add(time.Minute)
		var at time.Time
		inspect(t, s, func(m *model) { at = m.leftPane.files[1].ModTime })
		writeFiles(t, dir, "atad", ".tmp")
		if err := os.Chtimes(filepath.Join(dir, ".tmp"), at, at); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(filepath.Join(dir, ".tmp"), filepath.Join(dir, "a")); err != nil {
			t.Fatal(err)
		}
		reloadLeft(t, s)
		clock.add(10 * time.Millisecond)
		sendOK(t, s, clickAt(x, y, 0))
		wantRefused(t, asked(s, x, y), changed)
		clock.add(dragRowGuard)
		paint(s)
		sendOK(t, s, clickAt(x, y, 0))
		wantDrag(t, asked(s, x, y), filepath.Join(dir, "a"))
	})
	t.Run("selection", func(t *testing.T) { // Selected in the model, not on the screen yet
		s, clock, dir, x, y := dragSession(t, SessionOptions{}, "a", "b", "c")
		paint(s)
		clock.add(time.Minute)
		act(t, s, func(m *model) tea.Cmd {
			p := &m.leftPane
			m.reselect(p.source, p.path, p.dirID, p.files[1:])
			return nil
		})
		waitIdle(t, s)
		clock.add(time.Minute)
		sendOK(t, s, clickAt(x, y, 0))
		wantRefused(t, asked(s, x, y), changed)
		paint(s)
		clock.add(dragRowGuard)
		sendOK(t, s, clickAt(x, y, 0))
		wantNote(t, asked(s, x, y), "Dragging 3 items", filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "c"))
	})
}

// Once the host says a press became a drag attempt, the click after it is a first click,
// whatever became of the drag, where it would have been the second of a double click and
// entered the folder; and the press is still the one a drag is taken from.
func TestSessionDragTried(t *testing.T) {
	for _, tried := range []bool{true, false} {
		t.Run(fmt.Sprintf("tried %v", tried), func(t *testing.T) { // A session each: one a process
			s, clock, dir, x, y := dragSession(t, SessionOptions{}, "a")
			if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
				t.Fatal(err)
			}
			reloadLeft(t, s)
			paint(s)
			clock.add(time.Minute)
			folder := filepath.Join(dir, "d")
			at := func() (path string) {
				waitIdle(t, s)
				inspect(t, s, func(m *model) { path = m.leftPane.path })
				return path
			}
			sendOK(t, s, clickAt(x, y, 0))
			if tried {
				s.DragTried()
			}
			wantDrag(t, asked(s, x, y), folder) // Asked after it, and answered for the press
			waitIdle(t, s)
			inspect(t, s, func(m *model) {
				if len(m.leftPane.selected) != 0 || m.notice != "" || len(m.errLog) != 0 || !m.lastClick.press.on {
					t.Errorf("selected %v, notice %q, log %v, the press kept %v", m.leftPane.selected, m.notice, m.errLog, m.lastClick.press.on)
				}
			})
			sendOK(t, s, clickAt(x, y, 0)) // At once: within a double click of the press
			if got, want := at(), map[bool]string{true: dir, false: folder}[tried]; got != want {
				t.Fatalf("after the next click the pane is in %q, want %q", got, want)
			}
			if !tried {
				return
			}
			wantDrag(t, asked(s, x, y), folder) // A press like any other
			sendOK(t, s, clickAt(x, y, 0))      // And the first of a double click
			if got := at(); got != folder {
				t.Errorf("after a double click the pane is in %q", got)
			}
			s.DragTried() // With no click to mark: nothing
			waitIdle(t, s)
		})
	}
}

// Once the host says its drag has started, the press is used up: nothing is dragged from it
// again, and the click that follows is a first click, where it would have been the second of
// a double click and entered the folder. Nothing else changes.
func TestSessionDragStarted(t *testing.T) {
	for _, started := range []bool{true, false} {
		t.Run(fmt.Sprintf("started %v", started), func(t *testing.T) { // A session each: one a process
			s, clock, dir, x, y := dragSession(t, SessionOptions{}, "a")
			if err := os.Mkdir(filepath.Join(dir, "d"), 0o755); err != nil {
				t.Fatal(err)
			}
			reloadLeft(t, s)
			paint(s)
			clock.add(time.Minute)
			folder := filepath.Join(dir, "d")
			at := func() (path string) {
				waitIdle(t, s)
				inspect(t, s, func(m *model) { path = m.leftPane.path })
				return path
			}
			sendOK(t, s, clickAt(x, y, 0))
			wantDrag(t, asked(s, x, y), folder)
			waitIdle(t, s)
			seq := s.Frame().Seq
			if started {
				s.DragStarted()
				wantRefused(t, asked(s, x, y), "press on the entry again")
				waitIdle(t, s)
			}
			var cursor string
			inspect(t, s, func(m *model) {
				f, _ := m.leftPane.cursorFile()
				cursor = f.Path
				if len(m.leftPane.selected) != 0 || m.notice != "" || len(m.errLog) != 0 {
					t.Errorf("selected %v, notice %q, log %v", m.leftPane.selected, m.notice, m.errLog)
				}
			})
			if cursor != folder || s.Frame().Seq != seq {
				t.Errorf("the cursor is on %q, frame %d after %d", cursor, s.Frame().Seq, seq)
			}
			sendOK(t, s, clickAt(x, y, 0)) // At once: within a double click of the press
			if got, want := at(), map[bool]string{true: dir, false: folder}[started]; got != want {
				t.Fatalf("after the next click the pane is in %q, want %q", got, want)
			}
			if !started {
				return
			}
			wantDrag(t, asked(s, x, y), folder) // A press like any other
			sendOK(t, s, clickAt(x, y, 0))      // And the first of a double click
			if got := at(); got != folder {
				t.Errorf("after a double click the pane is in %q", got)
			}
		})
	}
}

// Input sent from other goroutines meanwhile: every answer is the file pressed or a refusal.
func TestSessionDragConcurrent(t *testing.T) {
	s, clock, dir, x, y := dragSession(t, SessionOptions{Wake: func() {}}, "a", "b", "c")
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for n := range 50 {
				_ = s.Send(tea.MouseMotionMsg{X: n, Y: i})
				_ = s.Send(wheelAt(x, y, n%2 == 0))
				_ = s.Send(tea.WindowSizeMsg{Width: 80 + n%3, Height: 24})
				paint(s)
				clock.add(dragRowGuard)
			}
		})
	}
	for range 4 {
		wg.Go(func() {
			for range 25 {
				_ = s.Send(clickAt(x, y, 0))
				_ = s.Send(clickAt(x, y, tea.ModAlt)) // So that the next plain click is a first one
				if got := asked(s, x, y); got.err == nil && !slices.Equal(got.paths, []string{filepath.Join(dir, "a")}) {
					t.Errorf("dragged %q", got.paths)
				}
			}
		})
	}
	wg.Wait()
	waitIdle(t, s)
	paint(s)
	clock.add(time.Minute)
	sendOK(t, s, clickAt(x, y, 0))
	wantDrag(t, asked(s, x, y), filepath.Join(dir, "a"))
}

// A Wake that waits for the thread asking: the ask gives up in time, and at once when the
// session is told to close.
func TestSessionDragWhileWakeBlocks(t *testing.T) {
	ui, blocked := make(chan struct{}), make(chan struct{})
	var block atomic.Bool
	var once sync.Once
	s, _, _, x, y := dragSession(t, SessionOptions{Wake: func() {
		if block.Load() {
			once.Do(func() { close(blocked) })
			<-ui
		}
	}}, "a")
	defer close(ui)
	block.Store(true)
	sendOK(t, s, press(tea.KeyF1))
	waitClosed(t, blocked, "Wake")

	dragWait = 20 * time.Millisecond
	if _, _, err := s.DragPaths(x, y); !errors.Is(err, errDragSlow) {
		t.Errorf("behind a blocked Wake: %v", err)
	}
	dragWait = time.Minute
	answer := make(chan error, 1)
	go func() {
		_, _, err := s.DragPaths(x, y)
		answer <- err
	}()
	if err := s.Close(0); !errors.Is(err, errLoopStuck) {
		t.Errorf("Close: %v", err)
	}
	select {
	case err := <-answer:
		if !errors.Is(err, ErrSessionEnded) {
			t.Errorf("while closing: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DragPaths still waits after Close")
	}
	block.Store(false)
}

// The loop's end ends an ask that waits, and a later one is refused.
func TestSessionDragWhenItQuits(t *testing.T) {
	s, _, _, x, y := dragSession(t, SessionOptions{}, "a")
	reached, release := make(chan struct{}), make(chan struct{})
	s.enqueue(probeMsg{done: make(chan struct{}), f: func(*model) tea.Cmd { // Holds the loop
		close(reached)
		<-release
		return nil
	}})
	waitClosed(t, reached, "the loop")
	s.enqueue(tea.QuitMsg{})
	answer := make(chan error, 1)
	go func() {
		_, _, err := s.DragPaths(x, y)
		answer <- err
	}()
	s.mu.Lock()
	for len(s.queue) < 2 { // The ask waits behind the quit
		s.cond.Wait()
	}
	s.mu.Unlock()
	close(release)
	select {
	case err := <-answer:
		if !errors.Is(err, ErrSessionEnded) {
			t.Errorf("waiting while it quit: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("DragPaths still waits after the end")
	}
	waitClosed(t, s.Done(), "the end")
	if _, _, err := s.DragPaths(x, y); !errors.Is(err, ErrSessionEnded) {
		t.Errorf("after quitting: %v", err)
	}
}
