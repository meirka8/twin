package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// renameKey is Shift+F6.
var renameKey = tea.KeyPressMsg{Code: tea.KeyF6, Mod: tea.ModShift}

// renamePrompt opens the rename prompt with Shift+F6 and returns it.
func renamePrompt(t *testing.T, m model) (model, inputModal) {
	t.Helper()
	m = send(t, m, renameKey)
	in, ok := top(m).(inputModal)
	if !ok {
		t.Fatalf("Shift+F6 opened %T, notice %q, log %+v", top(m), m.notice, m.errLog)
	}
	return m, in
}

// sendKeepingNotice is send, except that the notice set on the way does not expire, so a
// test can read it.
func sendKeepingNotice(t *testing.T, m model, msg tea.Msg) model {
	t.Helper()
	return sendDropping(t, m, msg, func(msg tea.Msg) bool {
		_, expiry := msg.(noticeExpiredMsg)
		return expiry
	})
}

// renameTo renames the entry under the left pane's cursor to name through the prompt, and
// runs the job.
func renameTo(t *testing.T, m model, name string) model {
	t.Helper()
	m, in := renamePrompt(t, m)
	m.modals[len(m.modals)-1] = in.withValue(name, len([]rune(name)))
	return sendKeepingNotice(t, m, press(tea.KeyEnter))
}

// renameFixture is a resolved temporary directory with files of content "data" called
// names, and a model with both panes on it, the cursor on the first.
func renameFixture(t *testing.T, names ...string) (dir string, m model) {
	t.Helper()
	dir = realDir(t, t.TempDir())
	writeFiles(t, dir, "data", names...)
	return dir, cursorTo(t, newTestModel(t, dir, dir), names[0])
}

func TestRenameCursor(t *testing.T) {
	for _, tt := range []struct {
		name  string
		isDir bool
		want  int
	}{
		{"a.txt", false, 1},
		{"archive.tar.gz", false, 11},
		{".bashrc", false, 7},
		{".config.old", false, 7},
		{"Makefile", false, 8},
		{"été.txt", false, 3},
		{"name.d", true, 6},
		{"", false, 0},
	} {
		if got := renameCursor(tt.name, tt.isDir); got != tt.want {
			t.Errorf("renameCursor(%q, %v) = %d, want %d", tt.name, tt.isDir, got, tt.want)
		}
	}
}

func TestCheckRename(t *testing.T) {
	f := file{Name: "a.txt", Path: "/x/a.txt"}
	if err := checkRename(f, "b.txt"); err != nil {
		t.Fatal(err)
	}
	if err := checkRename(f, "a.txt"); !errors.Is(err, errRenameUnchanged) {
		t.Errorf("same name: %v", err)
	}
	if err := checkRename(f, "A.txt"); err != nil { // Another name, even if only in case
		t.Errorf("case: %v", err)
	}
	for _, name := range []string{"", ".", "..", "b/c", "/b", "b\x00", strings.Repeat("x", maxNameBytes+1)} {
		if err := checkRename(f, name); err == nil || errors.Is(err, errRenameUnchanged) {
			t.Errorf("%q: %v", name, err)
		}
	}
	if err := checkRename(file{Name: "..", Path: "/x", IsParent: true}, "y"); err == nil {
		t.Error("the parent entry can be renamed")
	}
}

func TestRenameKeysAndPrompt(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "archive.tar.gz")
	mkdirs(t, dir, "folder.d")
	m := newTestModel(t, dir, dir)
	for _, k := range []tea.KeyPressMsg{renameKey, alt('r')} {
		if a := m.keymap[k.String()]; a.name != "rename" {
			t.Errorf("%s runs %q", k, a.name)
		}
	}
	for _, tt := range []struct {
		name string
		pos  int
	}{{"archive.tar.gz", 11}, {"folder.d", 8}} {
		m := cursorTo(t, m, tt.name)
		for _, k := range []tea.KeyPressMsg{renameKey, alt('r')} {
			next := send(t, m, k)
			in, ok := top(next).(inputModal)
			if !ok {
				t.Fatalf("%s opened %T", k, top(next))
			}
			if in.input.Value() != tt.name || in.input.Position() != tt.pos || in.input.Prompt != "Rename to: " {
				t.Errorf("%s on %s: %q, cursor at %d, prompt %q", k, tt.name, in.input.Value(), in.input.Position(), in.input.Prompt)
			}
			if next = send(t, next, press(tea.KeyEscape)); top(next) != nil {
				t.Fatalf("Esc left %T open", top(next))
			}
		}
	}
	// Typing goes in at the cursor: the name changes, the extension stays.
	m = cursorTo(t, m, "archive.tar.gz")
	m, _ = renamePrompt(t, m)
	for range len("archive.tar") {
		m = send(t, m, press(tea.KeyBackspace))
	}
	m = send(t, m, key('b'))
	m = send(t, m, press(tea.KeyEnter))
	if readFile(t, filepath.Join(dir, "b.gz")) != "data" || len(m.errLog) != 0 {
		t.Fatalf("not renamed to b.gz, log %+v", m.errLog)
	}
}

// The keys come from the config like any action's.
func TestRenameKeysFromConfig(t *testing.T) {
	_, actions, err := loadConfig(writeConfig(t, "[keys]\nrename = [\"F2\"]"))
	if err != nil {
		t.Fatal(err)
	}
	if got := keysOf(actions, "rename"); !slices.Equal(got, []string{"f2"}) {
		t.Errorf("keys %q", got)
	}
	_, actions, err = loadConfig(writeConfig(t, "[keys]\ncopy = [\"alt+r\"]"))
	if err != nil {
		t.Fatal(err)
	}
	if got := keysOf(actions, "rename"); !slices.Equal(got, []string{"shift+f6"}) {
		t.Errorf("rename keeps %q after copy took Alt+R", got)
	}
}

func TestRenameFile(t *testing.T) {
	dir, m := renameFixture(t, "a.txt", "z")
	before := localID(filepath.Join(dir, "a.txt"), false)
	m = renameTo(t, m, "b.txt")
	if len(m.errLog) != 0 {
		t.Fatalf("log %+v", m.errLog)
	}
	assertGone(t, filepath.Join(dir, "a.txt"))
	sameInode(t, filepath.Join(dir, "b.txt"), before)
	if m.notice != "Renamed a.txt to b.txt" {
		t.Errorf("notice %q", m.notice)
	}
	// The cursor follows the item, in both panes on the folder.
	if cursorName(t, m.leftPane) != "b.txt" || names(m.rightPane.files) != ".. b.txt z" {
		t.Errorf("cursor on %s, right pane %q", cursorName(t, m.leftPane), names(m.rightPane.files))
	}
	e, ok := m.undo.last()
	if !ok || e.kind != undoRename || e.what != "rename b.txt back to a.txt" || e.caveat != "" {
		t.Fatalf("undo entry %+v", e)
	}
	assertNoRenameTemp(t, dir)
}

// The other pane's cursor follows the item too, and a selected item stays selected.
func TestRenameKeepsCursorAndSelection(t *testing.T) {
	dir, m := renameFixture(t, "a", "b", "c")
	m.rightPane.cursor = slices.IndexFunc(m.rightPane.files, func(f file) bool { return f.Name == "b" })
	m = cursorTo(t, m, "b")
	m.leftPane.toggleSelection() // One selected: the one renamed
	m = cursorTo(t, m, "a")
	m = renameTo(t, m, "bb")
	if len(m.errLog) != 0 {
		t.Fatalf("log %+v", m.errLog)
	}
	if readFile(t, filepath.Join(dir, "bb")) != "data" || readFile(t, filepath.Join(dir, "a")) != "data" {
		t.Fatal("the selected entry was not the one renamed")
	}
	if cursorName(t, m.leftPane) != "bb" || cursorName(t, m.rightPane) != "bb" {
		t.Errorf("cursors on %s and %s", cursorName(t, m.leftPane), cursorName(t, m.rightPane))
	}
	if _, ok := m.leftPane.selected[filepath.Join(dir, "bb")]; !ok || len(m.leftPane.selected) != 1 || m.leftPane.selectionLost {
		t.Errorf("selection %v, lost %v", m.leftPane.selected, m.leftPane.selectionLost)
	}
}

func TestRenameFolderMovesAPaneInsideIt(t *testing.T) {
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "old/sub")
	writeFiles(t, filepath.Join(dir, "old", "sub"), "data", "f")
	m := cursorTo(t, newTestModel(t, dir, filepath.Join(dir, "old", "sub")), "old")
	m, in := renamePrompt(t, m)
	if in.input.Position() != 3 {
		t.Errorf("cursor at %d in a folder's name", in.input.Position())
	}
	m.modals[len(m.modals)-1] = in.withValue("new", 3)
	m = send(t, m, press(tea.KeyEnter))
	if len(m.errLog) != 0 {
		t.Fatalf("log %+v", m.errLog)
	}
	if readFile(t, filepath.Join(dir, "new", "sub", "f")) != "data" {
		t.Fatal("not renamed")
	}
	if m.rightPane.path != filepath.Join(dir, "new", "sub") || names(m.rightPane.files) != ".. f" {
		t.Errorf("right pane on %s: %q", m.rightPane.path, names(m.rightPane.files))
	}
}

// A symlink is renamed itself; what it points to is not touched.
func TestRenameSymlink(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "target")
	mkdirs(t, dir, "folder")
	for _, l := range [][2]string{{"l", "target"}, {"dl", "folder"}, {"dangling", "nowhere"}} {
		if err := os.Symlink(l[1], filepath.Join(dir, l[0])); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestModel(t, dir, dir)
	for _, l := range [][2]string{{"l", "target"}, {"dl", "folder"}, {"dangling", "nowhere"}} {
		m = renameTo(t, cursorTo(t, m, l[0]), l[0]+"2")
		if len(m.errLog) != 0 {
			t.Fatalf("log %+v", m.errLog)
		}
		if got, err := os.Readlink(filepath.Join(dir, l[0]+"2")); err != nil || got != l[1] {
			t.Errorf("%s2 → %q, %v", l[0], got, err)
		}
		assertGone(t, filepath.Join(dir, l[0]))
	}
	if readFile(t, filepath.Join(dir, "target")) != "data" {
		t.Error("target changed")
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "folder")); len(entries) != 0 {
		t.Error("something went into the linked folder")
	}
}

// A name that is taken is refused, whatever holds it, and nothing changes.
func TestRenameRefusesATakenName(t *testing.T) {
	dir, m := renameFixture(t, "a", "b")
	if err := os.Symlink("nowhere", filepath.Join(dir, "dangling")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, "hard")); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, dir, "d")
	writeFiles(t, dir, "other", "b")
	m = reload(t, m, "")
	for _, name := range []string{"b", "dangling", "hard", "d"} {
		m.errLog = nil
		m = renameTo(t, cursorTo(t, m, "a"), name)
		want := "rename a: " + name + " already exists; nothing was renamed"
		if logText(m) != want {
			t.Errorf("log %q, want %q", logText(m), want)
		}
		if readFile(t, filepath.Join(dir, "a")) != "data" {
			t.Fatal("a changed")
		}
	}
	if readFile(t, filepath.Join(dir, "b")) != "other" || readFile(t, filepath.Join(dir, "hard")) != "data" {
		t.Error("b or hard changed")
	}
	if got, _ := os.Readlink(filepath.Join(dir, "dangling")); got != "nowhere" {
		t.Error("dangling changed")
	}
	if len(m.undo.entries) != 0 {
		t.Errorf("undo entries %+v", m.undo.entries)
	}
}

// A name that appears between the check and the rename is not replaced (RENAME_NOREPLACE),
// with renameat2 and with the fallback for filesystems without it.
func TestRenameNeverReplacesANameThatAppears(t *testing.T) {
	for _, fallback := range []bool{false, true} {
		t.Run(map[bool]string{false: "renameat2", true: "fallback"}[fallback], func(t *testing.T) {
			dir, m := renameFixture(t, "a")
			if fallback {
				noReplaceUnsupported(t)
			}
			old := renameAt2
			renameAt2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
				if filepath.Base(newpath) == "b" {
					writeFiles(t, dir, "newcomer", "b")
				}
				return old(olddirfd, oldpath, newdirfd, newpath, flags)
			}
			t.Cleanup(func() { renameAt2 = old })
			m = renameTo(t, m, "b")
			if logText(m) != "rename a: b already exists; nothing was renamed" {
				t.Errorf("log %q", logText(m))
			}
			if readFile(t, filepath.Join(dir, "a")) != "data" || readFile(t, filepath.Join(dir, "b")) != "newcomer" {
				t.Error("a or b changed")
			}
		})
	}
}

// Without RENAME_NOREPLACE, a rename to a free name still works.
func TestRenameWithoutNoReplace(t *testing.T) {
	noReplaceUnsupported(t)
	dir, m := renameFixture(t, "a")
	mkdirs(t, dir, "d")
	m = renameTo(t, m, "b")
	m = renameTo(t, cursorTo(t, m, "d"), "e")
	if len(m.errLog) != 0 || readFile(t, filepath.Join(dir, "b")) != "data" {
		t.Fatalf("log %+v", m.errLog)
	}
	if info, err := os.Stat(filepath.Join(dir, "e")); err != nil || !info.IsDir() {
		t.Errorf("e: %v", err)
	}
}

func TestRenameValidation(t *testing.T) {
	dir, m := renameFixture(t, "a.txt")
	for _, tt := range []struct{ name, log string }{
		{"", `rename a.txt: "" is not a file name`},
		{".", `rename a.txt: "." is not a file name`},
		{"..", `rename a.txt: ".." is not a file name`},
		{"x/y", `rename a.txt: "x/y" is not a file name`},
		{"../a", `rename a.txt: "../a" is not a file name`},
	} {
		m.errLog = nil
		m = renameTo(t, m, tt.name)
		if logText(m) != tt.log {
			t.Errorf("%q: log %q, want %q", tt.name, logText(m), tt.log)
		}
	}
	m.errLog = nil
	m = renameTo(t, m, "a.txt")
	if len(m.errLog) != 0 || m.notice != "Not renamed: the name is unchanged" {
		t.Errorf("unchanged: log %+v, notice %q", m.errLog, m.notice)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 1 || readFile(t, filepath.Join(dir, "a.txt")) != "data" {
		t.Errorf("the folder changed: %v", entries)
	}
	if len(m.undo.entries) != 0 {
		t.Errorf("undo entries %+v", m.undo.entries)
	}
}

// An entry replaced or removed after it was listed is not renamed.
func TestRenameRefusesAChangedSource(t *testing.T) {
	dir, m := renameFixture(t, "a")
	m, in := renamePrompt(t, m)
	if err := os.Remove(filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "impostor", "a")
	m.modals[len(m.modals)-1] = in.withValue("b", 1)
	m = send(t, m, press(tea.KeyEnter))
	if logText(m) != "rename a: it changed since it was listed; reload and try again" {
		t.Errorf("log %q", logText(m))
	}
	assertGone(t, filepath.Join(dir, "b"))
	if readFile(t, filepath.Join(dir, "a")) != "impostor" {
		t.Error("a changed")
	}

	m = reload(t, m, "")
	m, in = renamePrompt(t, cursorTo(t, m, "a"))
	if err := os.Remove(filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	m.errLog = nil
	m.modals[len(m.modals)-1] = in.withValue("b", 1)
	m = send(t, m, press(tea.KeyEnter))
	if logText(m) != "rename a: it is gone" {
		t.Errorf("log %q", logText(m))
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Errorf("entries %v", entries)
	}
}

// A read-only folder: the rename fails, says why, and nothing changes.
func TestRenameInAReadOnlyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	dir, m := renameFixture(t, "a")
	if err := os.Chmod(dir, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0755) })
	m = renameTo(t, m, "b")
	if !strings.HasPrefix(logText(m), "rename a: ") || !strings.Contains(logText(m), "permission denied") {
		t.Errorf("log %q", logText(m))
	}
	if readFile(t, filepath.Join(dir, "a")) != "data" {
		t.Error("a changed")
	}
	assertGone(t, filepath.Join(dir, "b"))
	if len(m.undo.entries) != 0 {
		t.Errorf("undo entries %+v", m.undo.entries)
	}
}

// A rename never copies: a rename that fails with EXDEV is an error.
func TestRenameNeverCopies(t *testing.T) {
	dir, m := renameFixture(t, "a")
	old := renameAt2
	renameAt2 = func(int, string, int, string, uint) error { return syscall.EXDEV }
	t.Cleanup(func() { renameAt2 = old })
	m = renameTo(t, m, "b")
	if !strings.Contains(logText(m), "cross-device") {
		t.Errorf("log %q", logText(m))
	}
	if readFile(t, filepath.Join(dir, "a")) != "data" {
		t.Error("a changed")
	}
	assertGone(t, filepath.Join(dir, "b"))
}

// A job cancelled before it starts renames nothing.
func TestRenameCancelled(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	res, err := renameJobIn(0, localFS{}, fileNamed(t, dir, "a"), localID(dir, true), "", "b").work(ctx, noProgress{})
	if !isCancel(err) || res.(renamedMsg).err == nil {
		t.Fatalf("err %v", err)
	}
	if readFile(t, filepath.Join(dir, "a")) != "data" {
		t.Error("a changed")
	}
	assertGone(t, filepath.Join(dir, "b"))
}

func TestRenameRefusesTheParentEntryAndOtherSources(t *testing.T) {
	dir, m := renameFixture(t, "a")
	m.leftPane.cursor = 0 // ".."
	if m = send(t, m, renameKey); top(m) != nil || len(m.errLog) != 0 {
		t.Fatalf("on ..: %T opened, log %+v", top(m), m.errLog)
	}
	parent := m.leftPane.files[0]
	if _, err := renameJobIn(0, localFS{}, parent, m.leftPane.dirID, "", "x").work(context.Background(), noProgress{}); err == nil {
		t.Error("the job renamed the parent entry")
	}

	mem := &memSource{files: map[string]string{"/docs/a.txt": "x"}}
	m = load(t, m, false, mem, "/docs")
	m = cursorTo(t, m, "a.txt")
	m = send(t, m, renameKey)
	if top(m) != nil || logText(m) != "Rename works on the local filesystem only" {
		t.Errorf("%T opened, log %q", top(m), logText(m))
	}
	// The job checks again, and refuses a local-looking path of another source.
	f := fileNamed(t, dir, "a")
	for _, src := range []Source{mem, trashSource{}} {
		if _, err := renameJobIn(0, src, f, localID(dir, true), "", "b").work(context.Background(), noProgress{}); err == nil {
			t.Errorf("%T: renamed", src)
		}
	}
	if readFile(t, filepath.Join(dir, "a")) != "data" {
		t.Error("a changed")
	}
	assertGone(t, filepath.Join(dir, "b"))
}

// With two or more selected, rename is multi-rename: its dialog opens, for them.
func TestRenameManySelected(t *testing.T) {
	dir, m := renameFixture(t, "a", "b")
	m = selectAll(m)
	m = send(t, m, renameKey)
	mr, ok := top(m).(multiRenameModal)
	if !ok || len(mr.files) != 2 {
		t.Fatalf("%T opened, notice %q", top(m), m.notice)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("entries %v", entries)
	}
}

// A name that cannot be shown is offered made safe; Enter on it as offered changes
// nothing, an edit renames to what was typed.
func TestRenameUnsafeName(t *testing.T) {
	name := "a\x1b]0;x\a.txt"
	dir, m := renameFixture(t, name)
	m, in := renamePrompt(t, m)
	if in.input.Value() != safeText(name) || !strings.Contains(in.input.Prompt, "cannot be shown") {
		t.Fatalf("value %q, prompt %q", in.input.Value(), in.input.Prompt)
	}
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if m.notice != "Not renamed: the name is unchanged" || readFile(t, filepath.Join(dir, name)) != "data" {
		t.Fatalf("notice %q, log %+v", m.notice, m.errLog)
	}
	m = renameTo(t, m, "clean.txt")
	if readFile(t, filepath.Join(dir, "clean.txt")) != "data" || !strings.Contains(m.notice, "Renamed a?]0;x?.txt to clean.txt") {
		t.Errorf("notice %q, log %+v", m.notice, m.errLog)
	}
}

func TestUndoRename(t *testing.T) {
	dir, m := renameFixture(t, "a")
	mkdirs(t, dir, "d")
	writeFiles(t, filepath.Join(dir, "d"), "inside", "f")
	ids := map[string]fileID{"a": localID(filepath.Join(dir, "a"), false), "d": localID(filepath.Join(dir, "d"), false)}
	m = renameTo(t, m, "b")
	m = undoConfirmed(t, m, "Undo: rename b back to a?")
	if len(m.errLog) != 0 || m.notice != "Undone: a renamed back" {
		t.Fatalf("log %+v, notice %q", m.errLog, m.notice)
	}
	sameInode(t, filepath.Join(dir, "a"), ids["a"])
	assertGone(t, filepath.Join(dir, "b"))
	m = reload(t, m, "")
	m = renameTo(t, cursorTo(t, m, "d"), "e")
	m = undoConfirmed(t, m, "Undo: rename e back to d?")
	if len(m.errLog) != 0 || readFile(t, filepath.Join(dir, "d", "f")) != "inside" {
		t.Fatalf("log %+v", m.errLog)
	}
	sameInode(t, filepath.Join(dir, "d"), ids["d"])
	if len(m.undo.entries) != 0 {
		t.Errorf("undo entries %+v", m.undo.entries)
	}
}

// Undo refuses when the old name was taken meanwhile, or the item was replaced, and
// changes nothing.
func TestUndoRenameRefusesWhatChanged(t *testing.T) {
	dir, m := renameFixture(t, "a")
	m = renameTo(t, m, "b")
	writeFiles(t, dir, "newcomer", "a")
	m = undoConfirmed(t, m, "Undo: rename b back to a?")
	if logText(m) != "b: not renamed back: a already exists" {
		t.Errorf("log %q", logText(m))
	}
	if readFile(t, filepath.Join(dir, "a")) != "newcomer" || readFile(t, filepath.Join(dir, "b")) != "data" {
		t.Error("a or b changed")
	}

	dir, m = renameFixture(t, "a")
	m = renameTo(t, m, "b")
	if err := os.Remove(filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "impostor", "b")
	m = undoConfirmed(t, m, "Undo: rename b back to a?")
	if logText(m) != "b: not renamed back: it changed since it was renamed; it is kept as it is" {
		t.Errorf("log %q", logText(m))
	}
	assertGone(t, filepath.Join(dir, "a"))
	if readFile(t, filepath.Join(dir, "b")) != "impostor" {
		t.Error("b changed")
	}
}

// Undo waits for a rename that is not over.
func TestUndoWaitsForARename(t *testing.T) {
	_, m := renameFixture(t, "a")
	m, in := renamePrompt(t, m)
	m.modals[len(m.modals)-1] = in.withValue("b", 1)
	next, _ := m.Update(press(tea.KeyEnter)) // The job is not run
	m = next.(model)
	if m.undo.busy() != "Rename a to b" {
		t.Errorf("undo waits for %q", m.undo.busy())
	}
}

// On a case-sensitive filesystem, a change of case is a rename to another name.
func TestRenameCaseOnCaseSensitiveFilesystem(t *testing.T) {
	dir, m := renameFixture(t, "foo")
	m = renameTo(t, m, "Foo")
	if len(m.errLog) != 0 || readFile(t, filepath.Join(dir, "Foo")) != "data" {
		t.Fatalf("log %+v", m.errLog)
	}
	if e, _ := m.undo.last(); e.kind != undoRename {
		t.Errorf("undo kind %v", e.kind)
	}
	writeFiles(t, dir, "other", "foo")
	m = reload(t, m, "")
	m = renameTo(t, cursorTo(t, m, "Foo"), "foo")
	if logText(m) != "rename Foo: foo already exists; nothing was renamed" {
		t.Errorf("log %q", logText(m))
	}
}

// TestRenameCaseOnlyCasefold renames on a case-insensitive filesystem: $TWIN_CASEFOLD_DIR,
// a casefolded folder. Without root, for example:
//
//	unshare -rm sh -c 'mount -t tmpfs -o casefold tmpfs /some/dir && mkdir /some/dir/cf &&
//	  chattr +F /some/dir/cf && TWIN_CASEFOLD_DIR=/some/dir/cf go test -run Casefold .'
func TestRenameCaseOnlyCasefold(t *testing.T) {
	root := os.Getenv("TWIN_CASEFOLD_DIR")
	if root == "" {
		t.Skip("TWIN_CASEFOLD_DIR not set")
	}
	dir, err := os.MkdirTemp(root, "rename-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	writeFiles(t, dir, "data", "Foo", "bar")
	if _, err := os.Stat(filepath.Join(dir, "FOO")); err != nil {
		t.Fatalf("%s is not case-insensitive: %v", root, err)
	}
	before := localID(filepath.Join(dir, "Foo"), false)
	m := cursorTo(t, newTestModel(t, dir, dir), "Foo")
	m = renameTo(t, m, "foo")
	if len(m.errLog) != 0 {
		t.Fatalf("log %+v", m.errLog)
	}
	if names(m.leftPane.files) != ".. bar foo" || cursorName(t, m.leftPane) != "foo" {
		t.Errorf("pane %q, cursor on %s", names(m.leftPane.files), cursorName(t, m.leftPane))
	}
	sameInode(t, filepath.Join(dir, "foo"), before)
	e, _ := m.undo.last()
	if e.kind != undoRename || e.what != "rename foo back to Foo" {
		t.Fatalf("undo entry %+v", e)
	}
	assertNoRenameTemp(t, dir)

	// Another entry's name in another case is taken.
	m = renameTo(t, cursorTo(t, m, "foo"), "BAR")
	if logText(m) != "rename foo: BAR already exists; nothing was renamed" {
		t.Errorf("log %q", logText(m))
	}
	m.errLog = nil

	m = undoConfirmed(t, m, "Undo: rename foo back to Foo?")
	if len(m.errLog) != 0 || m.notice != "Undone: Foo renamed back" {
		t.Fatalf("log %+v, notice %q", m.errLog, m.notice)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 || entries[0].Name() != "Foo" {
		t.Errorf("entries %v", entries)
	}
	sameInode(t, filepath.Join(dir, "Foo"), before)
	assertNoRenameTemp(t, dir)
}

// A case-only rename whose second step fails puts the entry back under its old name.
func TestRenameThroughTempPutsBackOnFailure(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "Foo")
	old := renameAt2
	renameAt2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		if filepath.Base(newpath) == "foo" {
			return unix.EIO
		}
		return old(olddirfd, oldpath, newdirfd, newpath, flags)
	}
	t.Cleanup(func() { renameAt2 = old })
	d := openTopT(t, dir)
	err := renameThroughTemp(d, "Foo", "foo", errors.New("taken"))
	if err == nil || !strings.Contains(err.Error(), "input/output error") {
		t.Fatalf("err %v", err)
	}
	if readFile(t, filepath.Join(dir, "Foo")) != "data" {
		t.Error("Foo not back")
	}
	assertNoRenameTemp(t, dir)

	// And names the temporary name if putting it back fails too.
	renameAt2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		if filepath.Base(oldpath) != "Foo" {
			return unix.EIO
		}
		return old(olddirfd, oldpath, newdirfd, newpath, flags)
	}
	err = renameThroughTemp(d, "Foo", "foo", errors.New("taken"))
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Fatalf("entries %v", entries)
	}
	want := "it is now called " + entries[0].Name() + "; rename it back by hand ("
	if err == nil || !strings.HasPrefix(err.Error(), want) || !strings.Contains(err.Error(), "input/output error; putting it back: ") ||
		strings.Contains(err.Error(), "nothing was renamed") {
		t.Fatalf("err %v", err)
	}
	if err := os.Rename(filepath.Join(dir, entries[0].Name()), filepath.Join(dir, "Foo")); err != nil {
		t.Fatal(err)
	}

	// Taken in the second step, and not put back: no "nothing was renamed" either.
	renameAt2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		switch {
		case filepath.Base(newpath) == "foo":
			return unix.EEXIST
		case filepath.Base(oldpath) != "Foo":
			return unix.EIO
		}
		return old(olddirfd, oldpath, newdirfd, newpath, flags)
	}
	err = renameThroughTemp(d, "Foo", "foo", fmt.Errorf("foo %w", errNameTaken))
	entries, _ = os.ReadDir(dir)
	want = "it is now called " + entries[0].Name() + "; rename it back by hand (foo already exists; putting it back: "
	if err == nil || !strings.HasPrefix(err.Error(), want) {
		t.Fatalf("err %v", err)
	}
}

// The folder of the pane is checked before the rename: a folder, or a link to one, put in
// its place is never renamed in, even if it holds a hard link of the entry.
func TestRenameRefusesAReplacedFolder(t *testing.T) {
	root := realDir(t, t.TempDir())
	dir, other := filepath.Join(root, "dir"), filepath.Join(root, "other")
	mkdirs(t, root, "dir", "other")
	writeFiles(t, dir, "data", "a")
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(other, "a")); err != nil {
		t.Fatal(err)
	}
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	m, in := renamePrompt(t, m)
	if err := os.Rename(dir, filepath.Join(root, "dir.old")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("other", dir); err != nil {
		t.Fatal(err)
	}
	m.modals[len(m.modals)-1] = in.withValue("b", 1)
	m = send(t, m, press(tea.KeyEnter))
	if want := "rename a: " + dir + " is no longer the folder listed; reload and try again"; m.errLog[0].text != want {
		t.Errorf("log %q, want %q", logText(m), want)
	}
	assertGone(t, filepath.Join(other, "b"))
	if readFile(t, filepath.Join(other, "a")) != "data" || readFile(t, filepath.Join(root, "dir.old", "a")) != "data" {
		t.Error("a changed")
	}
}

// A pane on a linked folder renames in the folder it leads to, and undo goes back there.
func TestRenameInALinkedFolder(t *testing.T) {
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "real")
	writeFiles(t, filepath.Join(root, "real"), "data", "a")
	link := filepath.Join(root, "link")
	if err := os.Symlink("real", link); err != nil {
		t.Fatal(err)
	}
	m := cursorTo(t, newTestModel(t, link, link), "a")
	m = renameTo(t, m, "b")
	if len(m.errLog) != 0 || readFile(t, filepath.Join(root, "real", "b")) != "data" {
		t.Fatalf("log %+v", m.errLog)
	}
	m = undoConfirmed(t, m, "Undo: rename b back to a?")
	if len(m.errLog) != 0 || readFile(t, filepath.Join(root, "real", "a")) != "data" {
		t.Fatalf("log %+v", m.errLog)
	}
}

// Undoing a case-only rename refuses an entry changed since the rename, in its own words.
func TestRenameBackRefusesWhatChanged(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "foo")
	it, ok := renamedPlace(fileNamed(t, dir, "foo"), filepath.Join(dir, "foo"), openTopT(t, dir), localID(dir, true))
	if !ok {
		t.Fatal("no place")
	}
	it.src = filepath.Join(dir, "Foo")
	if err := os.Remove(filepath.Join(dir, "foo")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "impostor", "foo")
	err := renameBack(it)
	if err == nil || err.Error() != "foo: not renamed back: it changed since it was renamed; it is kept as it is" {
		t.Fatalf("err %v", err)
	}
	if readFile(t, filepath.Join(dir, "foo")) != "impostor" {
		t.Error("foo changed")
	}
	assertGone(t, filepath.Join(dir, "Foo"))
}

// assertNoRenameTemp fails if dir holds a temporary name of a case-only rename.
func assertNoRenameTemp(t *testing.T, dir string) {
	t.Helper()
	entries, _ := os.ReadDir(dir)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".twin-rename-") {
			t.Errorf("%s left in %s", e.Name(), dir)
		}
	}
}

func TestMustList(t *testing.T) {
	for _, tt := range []struct {
		isDir bool
		nlink uint32
		want  bool
	}{{false, 1, false}, {false, 2, true}, {true, 1, false}, {true, 3, false}} {
		if got := mustList(tt.isDir, tt.nlink); got != tt.want {
			t.Errorf("mustList(%v, %d) = %v", tt.isDir, tt.nlink, got)
		}
	}
}

// stubHasEntry makes hasEntry answer listed, and counts its calls.
func stubHasEntry(t *testing.T, listed bool) *int {
	t.Helper()
	old, calls := hasEntry, new(int)
	hasEntry = func(*dirHandle, string) (bool, error) { *calls++; return listed, nil }
	t.Cleanup(func() { hasEntry = old })
	return calls
}

// The case-alias branch without a case-insensitive filesystem: a hard link under the new
// name that the listing (stubbed) does not show goes through the temporary name, finds
// the name taken in step two, and puts the entry back under its old name.
func TestRenameCaseAliasStepTwoTakenStepBackWorks(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a")
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	calls := stubHasEntry(t, false)
	id := localID(filepath.Join(dir, "a"), false)
	caseOnly, err := renameLocal(openTopT(t, dir), "a", "b", id, "changed")
	if !caseOnly || !errors.Is(err, errNameTaken) || err.Error() != "b already exists" || *calls != 1 {
		t.Fatalf("caseOnly %v, err %v, %d listings", caseOnly, err, *calls)
	}
	sameInode(t, filepath.Join(dir, "a"), id)
	sameInode(t, filepath.Join(dir, "b"), id)
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Errorf("entries %v", entries)
	}

	// Listed: a hard link, refused as taken without a step.
	calls = stubHasEntry(t, true)
	if caseOnly, err := renameLocal(openTopT(t, dir), "a", "b", localID(filepath.Join(dir, "a"), false), "changed"); caseOnly || !errors.Is(err, errNameTaken) || *calls != 1 {
		t.Fatalf("caseOnly %v, err %v, %d listings", caseOnly, err, *calls)
	}
	assertNoRenameTemp(t, dir)
}

// hasEntry reads a folder of more than one batch of names to the end.
func TestHasEntryManyEntries(t *testing.T) {
	dir := t.TempDir()
	var names []string
	for i := range 2500 {
		names = append(names, fmt.Sprintf("f%04d", i))
	}
	writeFiles(t, dir, "", names...)
	d := openTopT(t, dir)
	for _, name := range names {
		if ok, err := hasEntry(d, name); !ok || err != nil {
			t.Fatalf("%s: %v, %v", name, ok, err)
		}
	}
	if ok, err := hasEntry(d, "F0000"); ok || err != nil {
		t.Errorf("F0000: %v, %v", ok, err)
	}
	// A folder that cannot be read.
	if os.Geteuid() != 0 {
		mkdirs(t, dir, "locked")
		locked := openTopT(t, filepath.Join(dir, "locked"))
		if err := os.Chmod(filepath.Join(dir, "locked"), 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "locked"), 0700) })
		if _, err := hasEntry(locked, "x"); err == nil {
			t.Error("no error for a folder that cannot be read")
		}
	}
}

// renamedPlace gives nothing undo could not use: an entry that is not the one renamed, or
// a folder that cannot be looked at.
func TestRenamedPlaceRefusesWhatItCannotTell(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "b", "c")
	f := fileNamed(t, dir, "b")
	f.Path = filepath.Join(dir, "a")
	if _, ok := renamedPlace(f, filepath.Join(dir, "b"), openTopT(t, dir), localID(dir, true)); !ok {
		t.Fatal("the entry renamed is not undoable")
	}
	if _, ok := renamedPlace(f, filepath.Join(dir, "c"), openTopT(t, dir), localID(dir, true)); ok {
		t.Error("another entry is undoable")
	}
	f.Path = filepath.Join(dir, "gone", "a") // Its folder's Lstat fails
	if _, ok := renamedPlace(f, filepath.Join(dir, "b"), openTopT(t, dir), localID(dir, true)); ok {
		t.Error("undoable with a folder that cannot be looked at")
	}
}

// The rename works relative to the folder listedDir checked, held open: a folder swapped
// for a link to another one right after the check is never renamed in.
func TestRenameStaysInTheFolderChecked(t *testing.T) {
	root := realDir(t, t.TempDir())
	dir := filepath.Join(root, "dir")
	mkdirs(t, root, "dir")
	writeFiles(t, dir, "data", "a")
	victim := victimDir(t, "a")
	d, err := listedDir(dir, localID(dir, true))
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	swapForLink(t, dir, victim)
	if _, err := renameLocal(d, "a", "b", localID(filepath.Join(dir+".real", "a"), false), "changed"); err != nil {
		t.Fatal(err)
	}
	assertVictim(t, victim, "a")
	if readFile(t, filepath.Join(dir+".real", "b")) != "data" {
		t.Error("not renamed in the folder checked")
	}
}

// Undo of a rename follows it as the rename did: a selected entry stays selected.
func TestUndoRenameKeepsTheSelection(t *testing.T) {
	dir, m := renameFixture(t, "a", "z")
	m.leftPane.toggleSelection()
	m = cursorTo(t, m, "a")
	m = renameTo(t, m, "b")
	m = reload(t, m, "")
	if len(m.leftPane.selectedFiles()) != 1 {
		t.Fatalf("%d selected after the rename", len(m.leftPane.selectedFiles()))
	}
	m = undoConfirmed(t, m, "Undo: rename b back to a?")
	m = reload(t, m, "")
	if len(m.errLog) != 0 || len(m.leftPane.selectedFiles()) != 1 || m.leftPane.selectedFiles()[0].Path != filepath.Join(dir, "a") {
		t.Errorf("log %q, selected %+v", logText(m), m.leftPane.selectedFiles())
	}
}

// A rename, a multi-rename and their undo are renames in the job strip, never moves: "rename
// in DIR".
func TestRenameJobsAreRenames(t *testing.T) {
	m := newModel("/a", "/b")
	for _, spec := range []jobSpec{
		renameJobIn(0, localFS{}, file{Name: "a", Path: "/d/a"}, fileID{}, "", "b"),
		renameBackJob(placedItem{src: "/d/a", dst: "/d/b"}, "rename"),
		multiRenameJob(0, localFS{}, "/d", fileID{}, []renameItem{{file: file{Name: "a", Path: "/d/a"}, to: "b"}}),
		multiRenameBackJob([]placedItem{{src: "/d/a", dst: "/d/b"}}, "rename"),
	} {
		if spec.kind != jobRename {
			t.Errorf("%s: kind %v", spec.title, spec.kind)
		}
		if row := m.jobRow(jobInfo{kind: spec.kind, dest: spec.dest, state: jobDone}); row.what != "rename in " || row.where != "/d" {
			t.Errorf("%s: the strip says %q %q", spec.title, row.what, row.where)
		}
	}
}
