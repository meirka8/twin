package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/sys/unix"
)

// multiRenameKey is Ctrl+M, as a terminal with the Kitty protocol reports it.
var multiRenameKey = ctrl('m')

func TestRenameRuleNewName(t *testing.T) {
	photo := file{Name: "photo.jpg"}
	for _, tt := range []struct {
		name string
		rule func(r *renameRule)
		f    file
		i    int
		want string
	}{
		{"default", nil, photo, 0, "photo.jpg"},
		{"no extension", func(r *renameRule) { r.extMask = "" }, photo, 0, "photo"},
		{"counter", func(r *renameRule) { r.nameMask, r.width = "[N]_[C]", 3 }, photo, 0, "photo_001.jpg"},
		{"counter third", func(r *renameRule) { r.nameMask, r.width = "[N]_[C]", 3 }, photo, 2, "photo_003.jpg"},
		{"counter start and step", func(r *renameRule) { r.nameMask, r.start, r.step = "[C]", 10, 5 }, photo, 2, "20.jpg"},
		{"counter negative", func(r *renameRule) { r.nameMask, r.start, r.width = "[C]", -1, 2 }, photo, 0, "-01.jpg"},
		{"counter unpadded", func(r *renameRule) { r.nameMask, r.width = "[C]", 0 }, photo, 11, "12.jpg"},
		{"range", func(r *renameRule) { r.nameMask = "[N2-4]" }, photo, 0, "hot.jpg"},
		{"one character", func(r *renameRule) { r.nameMask = "[N3]" }, photo, 0, "o.jpg"},
		{"open range", func(r *renameRule) { r.nameMask = "[N2-]" }, photo, 0, "hoto.jpg"},
		{"range past the end", func(r *renameRule) { r.nameMask = "[N4-99]" }, photo, 0, "to.jpg"},
		{"range after the end", func(r *renameRule) { r.nameMask = "x[N9]" }, photo, 0, "x.jpg"},
		{"extension range", func(r *renameRule) { r.extMask = "[E1-2]" }, photo, 0, "photo.jp"},
		{"extension in the name", func(r *renameRule) { r.nameMask, r.extMask = "[N]-[E]", "txt" }, photo, 0, "photo-jpg.txt"},
		{"folder", func(r *renameRule) { r.nameMask = "[P]-[N]" }, photo, 0, "trip-photo.jpg"},
		{"brackets", func(r *renameRule) { r.nameMask = "[[][N][]]" }, photo, 0, "[photo].jpg"},
		{"a folder has no extension", func(r *renameRule) { r.nameMask = "[N]_x" }, file{Name: "dir.d", IsDir: true}, 0, "dir.d_x"},
		{"hidden file", func(r *renameRule) { r.nameMask = "[N]_x" }, file{Name: ".bashrc"}, 0, ".bashrc_x"},
		{"last dot", func(r *renameRule) { r.nameMask = "[N]_x" }, file{Name: "a.tar.gz"}, 0, "a.tar_x.gz"},
		{"replace", func(r *renameRule) { r.find, r.replace = "o", "0" }, photo, 0, "ph0t0.jpg"},
		{"replace takes the regex characters as text", func(r *renameRule) { r.find, r.replace = ".", "_" }, photo, 0, "photo_jpg"},
		{"regex", func(r *renameRule) { r.find, r.replace, r.regex = `^(\w+)\.jpg$`, "$1.jpeg", true }, photo, 0, "photo.jpeg"},
		{"regex groups", func(r *renameRule) { r.find, r.replace, r.regex = `(\w)(\w+)`, "${2}${1}", true }, photo, 0, "hotop.pgj"},
		{"lower", func(r *renameRule) { r.letterCase = caseLower }, file{Name: "Photo.JPG"}, 0, "photo.jpg"},
		{"upper", func(r *renameRule) { r.letterCase = caseUpper }, file{Name: "привет.md"}, 0, "ПРИВЕТ.MD"},
		{"title", func(r *renameRule) { r.letterCase = caseTitle }, file{Name: "my HOLIDAY photo_x-y (z).jpg"}, 0, "My Holiday Photo_X-Y (Z).jpg"},
		{"hebrew range", func(r *renameRule) { r.nameMask = "[N2-3]" }, file{Name: "שלום.txt"}, 0, "לו.txt"},
		{"emoji", func(r *renameRule) { r.nameMask = "[N1]" }, file{Name: "🎉party.md"}, 0, "🎉.md"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r := defaultRule()
			if tt.rule != nil {
				tt.rule(&r)
			}
			c, err := r.compile()
			if err != nil {
				t.Fatal(err)
			}
			if got := c.newName(tt.f, tt.i, "trip"); got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRenameRuleErrors(t *testing.T) {
	for _, tt := range []struct {
		rule func(r *renameRule)
		want string
	}{
		{func(r *renameRule) { r.nameMask = "[N" }, "name: [N has no ] after it; [[] is a ["},
		{func(r *renameRule) { r.nameMask = "[X]" }, "name: [X] is not a placeholder"},
		{func(r *renameRule) { r.nameMask = "[]" }, "name: [] is not a placeholder"},
		{func(r *renameRule) { r.nameMask = "[N0]" }, "name: [N0] is not"},
		{func(r *renameRule) { r.nameMask = "[N5-2]" }, "name: [N5-2] is not"},
		{func(r *renameRule) { r.nameMask = "[Nx]" }, "name: [Nx] is not"},
		{func(r *renameRule) { r.nameMask = "[C2]" }, "name: [C2] is not"},
		{func(r *renameRule) { r.extMask = "[P1]" }, "extension: [P1] is not"},
		{func(r *renameRule) { r.find, r.regex = "(", true }, "find: error parsing regexp"},
		{func(r *renameRule) { r.width = maxCounterWidth + 1 }, "counter width: from 0 to 10"},
		{func(r *renameRule) { r.width = -1 }, "counter width"},
	} {
		r := defaultRule()
		tt.rule(&r)
		if _, err := r.compile(); err == nil || !strings.HasPrefix(err.Error(), tt.want) {
			t.Errorf("%+v: %v, want %q", r, err, tt.want)
		}
	}
	// "(" is only a pattern with the regex box on.
	r := defaultRule()
	r.find = "("
	if _, err := r.compile(); err != nil {
		t.Error(err)
	}
}

func TestPlanRenames(t *testing.T) {
	files := []file{{Name: "a"}, {Name: "b"}, {Name: "c"}}
	type want struct {
		problem renameProblem
		why     string
	}
	for _, tt := range []struct {
		name  string
		news  []string
		taken []string
		want  []want
	}{
		{"swap", []string{"b", "a", "c"}, nil, []want{{renameOK, ""}, {renameOK, ""}, {renameSame, ""}}},
		{"cycle", []string{"b", "c", "a"}, nil, []want{{renameOK, ""}, {renameOK, ""}, {renameOK, ""}}},
		{"duplicate", []string{"x", "x", "c"}, nil, []want{{renameDuplicate, "another entry gets x too"}, {renameDuplicate, "another entry gets x too"}, {renameSame, ""}}},
		{"keeps its name", []string{"c", "b", "c"}, nil, []want{{renameDuplicate, "c keeps that name"}, {renameSame, ""}, {renameSame, ""}}},
		{"taken", []string{"z", "y", "c"}, []string{"z"}, []want{{renameTaken, "z already exists"}, {renameOK, ""}, {renameSame, ""}}},
		{"invalid", []string{"", "x/y", ".."}, nil, []want{
			{renameInvalid, `"" is not a file name`}, {renameInvalid, `"x/y" is not a file name`}, {renameInvalid, `".." is not a file name`}}},
		{"too long", []string{strings.Repeat("x", maxNameBytes+1), "b", "c"}, nil, []want{
			{renameInvalid, "the name is too long: 256 bytes, and a file name takes at most 255"}, {renameSame, ""}, {renameSame, ""}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			taken := map[string]bool{}
			for _, n := range tt.taken {
				taken[n] = true
			}
			got := planRenames(files, tt.news, taken)
			for i, c := range got {
				if c.to != tt.news[i] || c.problem != tt.want[i].problem || c.why != tt.want[i].why {
					t.Errorf("%d: %+v, want %+v", i, c, tt.want[i])
				}
			}
		})
	}
}

// fakeDir is a folder for renameBatch: names to identities, on a case-insensitive
// filesystem when fold is set.
type fakeDir struct {
	entries map[string]fileID
	fold    bool
	fail    func(from, to string) error // Before each rename; nil lets it run
	renames []string                    // "from>to", in order
}

func newFakeDir(names ...string) *fakeDir {
	d := &fakeDir{entries: map[string]fileID{}}
	for i, n := range names {
		d.entries[n] = fileID{dev: 1, ino: uint64(i + 1), btime: 1}
	}
	return d
}

func (d *fakeDir) find(name string) (string, bool) {
	if _, ok := d.entries[name]; ok {
		return name, true
	}
	for k := range d.entries {
		if d.fold && strings.EqualFold(k, name) {
			return k, true
		}
	}
	return "", false
}

func (d *fakeDir) id(name string) (fileID, error) {
	k, ok := d.find(name)
	if !ok {
		return fileID{}, fs.ErrNotExist
	}
	return d.entries[k], nil
}

func (d *fakeDir) rename(from, to string) error {
	if d.fail != nil {
		if err := d.fail(from, to); err != nil {
			return err
		}
	}
	k, ok := d.find(from)
	if !ok {
		return fs.ErrNotExist
	}
	if _, ok := d.find(to); ok {
		return fmt.Errorf("%s %w", to, errNameTaken)
	}
	id := d.entries[k]
	delete(d.entries, k)
	d.entries[to] = id
	d.renames = append(d.renames, from+">"+to)
	return nil
}

// state is the folder as "name=ino ...", sorted by name.
func (d *fakeDir) state() string {
	var s []string
	for n, id := range d.entries {
		s = append(s, fmt.Sprintf("%s=%d", n, id.ino))
	}
	slices.Sort(s)
	return strings.Join(s, " ")
}

// stubTemp makes renameTemp give .tmp1, .tmp2...
func stubTemp(t *testing.T) {
	t.Helper()
	old, n := renameTemp, 0
	renameTemp = func() string { n++; return fmt.Sprintf(".twin-rename-%d", n) }
	t.Cleanup(func() { renameTemp = old })
}

// opsOf makes ops "a>b" of d, each with the identity d has.
func opsOf(d *fakeDir, pairs ...string) []renameOp {
	var ops []renameOp
	for _, p := range pairs {
		from, to, _ := strings.Cut(p, ">")
		ops = append(ops, renameOp{from: from, to: to, was: d.entries[from]})
	}
	return ops
}

func TestRenameBatchOrder(t *testing.T) {
	stubTemp(t)
	for _, tt := range []struct {
		name    string
		names   []string
		fold    bool
		ops     []string
		state   string
		renames string
	}{
		{"chain", []string{"a", "b"}, false, []string{"a>b", "b>c"}, "b=1 c=2", "b>c a>b"},
		{"swap", []string{"a", "b"}, false, []string{"a>b", "b>a"}, "a=2 b=1", "a>.twin-rename-1 b>a .twin-rename-1>b"},
		{"cycle", []string{"a", "b", "c"}, false, []string{"a>b", "b>c", "c>a"}, "a=3 b=1 c=2", "a>.twin-rename-2 c>a b>c .twin-rename-2>b"},
		{"case only", []string{"Foo"}, true, []string{"Foo>foo"}, "foo=1", "Foo>.twin-rename-3 .twin-rename-3>foo"},
		{"case swap", []string{"a", "B"}, true, []string{"a>b", "B>A"}, "A=2 b=1", "a>.twin-rename-4 B>A .twin-rename-4>b"},
		{"apart", []string{"a", "b"}, false, []string{"a>x", "b>y"}, "x=1 y=2", "a>x b>y"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			d := newFakeDir(tt.names...)
			d.fold = tt.fold
			ids, err := renameBatch(context.Background(), d, opsOf(d, tt.ops...), "changed")
			if err != nil {
				t.Fatal(err)
			}
			if d.state() != tt.state || strings.Join(d.renames, " ") != tt.renames {
				t.Errorf("state %q, renames %q", d.state(), strings.Join(d.renames, " "))
			}
			for i, op := range opsOf(newFakeDir(tt.names...), tt.ops...) {
				if ids[i].ino != op.was.ino {
					t.Errorf("id %d: %+v", i, ids[i])
				}
			}
		})
	}
}

// A batch refused before it starts changes nothing.
func TestRenameBatchRefusesFirst(t *testing.T) {
	for _, tt := range []struct {
		name string
		prep func(d *fakeDir, ops []renameOp)
		want string
	}{
		{"changed", func(d *fakeDir, ops []renameOp) { d.entries["b"] = fileID{dev: 1, ino: 99, btime: 1} }, "b: changed; nothing was renamed"},
		{"gone", func(d *fakeDir, ops []renameOp) { delete(d.entries, "b") }, "b: it is gone; nothing was renamed"},
		{"taken", func(d *fakeDir, ops []renameOp) { d.entries["y"] = fileID{dev: 1, ino: 99, btime: 1} }, "y already exists; nothing was renamed"},
		// A hard link of a under the new name: it finds a itself, so it waits, goes to a
		// temporary name and then finds the name taken; a goes back.
		{"hard link", func(d *fakeDir, ops []renameOp) { d.entries["y"] = d.entries["b"] }, "y already exists; every entry was put back"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			stubTemp(t)
			d := newFakeDir("a", "b", "c")
			ops := opsOf(d, "a>x", "b>y")
			tt.prep(d, ops)
			before := d.state()
			_, err := renameBatch(context.Background(), d, ops, "changed")
			if err == nil || err.Error() != tt.want {
				t.Errorf("err %v, want %q", err, tt.want)
			}
			if d.state() != before {
				t.Errorf("state %q, was %q", d.state(), before)
			}
		})
	}
}

// A rename that fails half way puts back what was done, in reverse; what it cannot put
// back, it names.
func TestRenameBatchRollsBack(t *testing.T) {
	stubTemp(t)
	d := newFakeDir("a", "b", "c")
	d.fail = func(from, to string) error {
		if from == "c" {
			return unix.EIO
		}
		return nil
	}
	_, err := renameBatch(context.Background(), d, opsOf(d, "a>b", "b>c", "c>a"), "changed")
	if err == nil || err.Error() != "rename c: input/output error; every entry was put back" {
		t.Fatalf("err %v", err)
	}
	if d.state() != "a=1 b=2 c=3" {
		t.Errorf("state %q, renames %q", d.state(), d.renames)
	}

	// The step back of one entry fails: it stays where it is and is named; the others go
	// back.
	d = newFakeDir("a", "b", "c")
	d.fail = func(from, to string) error {
		if from == "b" && to == "y" || from == "y" {
			return unix.EIO
		}
		return nil
	}
	_, err = renameBatch(context.Background(), d, opsOf(d, "a>x", "b>y", "c>z"), "changed")
	if err == nil || err.Error() != "rename b: input/output error; every entry was put back" {
		t.Fatalf("err %v", err)
	}
	d = newFakeDir("a", "b", "c")
	d.fail = func(from, to string) error {
		if from == "c" || from == "x" {
			return unix.EIO
		}
		return nil
	}
	_, err = renameBatch(context.Background(), d, opsOf(d, "a>x", "b>y", "c>z"), "changed")
	if err == nil || err.Error() != "rename c: input/output error; not put back: a is now called x (input/output error)" {
		t.Fatalf("err %v", err)
	}
	if d.state() != "b=2 c=3 x=1" {
		t.Errorf("state %q", d.state())
	}
}

// An entry replaced, or a new name taken, after the batch started: what was done goes back.
func TestRenameBatchChangesMeanwhile(t *testing.T) {
	stubTemp(t)
	d := newFakeDir("a", "b")
	d.fail = func(from, to string) error {
		if from == "a" {
			d.entries["b"] = fileID{dev: 1, ino: 99, btime: 1} // b replaced
		}
		return nil
	}
	_, err := renameBatch(context.Background(), d, opsOf(d, "a>x", "b>y"), "changed")
	if err == nil || err.Error() != "b: changed; every entry was put back" {
		t.Fatalf("err %v", err)
	}
	if d.state() != "a=1 b=99" {
		t.Errorf("state %q", d.state())
	}

	d = newFakeDir("a", "b")
	d.fail = func(from, to string) error {
		if from == "a" {
			d.entries["y"] = fileID{dev: 1, ino: 99, btime: 1} // y appears
		}
		return nil
	}
	_, err = renameBatch(context.Background(), d, opsOf(d, "a>x", "b>y"), "changed")
	if err == nil || err.Error() != "y already exists; every entry was put back" || !errors.Is(err, errNameTaken) {
		t.Fatalf("err %v", err)
	}
	if d.state() != "a=1 b=2 y=99" {
		t.Errorf("state %q", d.state())
	}

	// The old name taken while the entry was away: it cannot go back, and is named.
	d = newFakeDir("a", "b")
	d.fail = func(from, to string) error {
		switch from {
		case "a":
			d.entries["late"] = fileID{dev: 1, ino: 98, btime: 1}
		case "b":
			delete(d.entries, "late")
			d.entries["a"] = fileID{dev: 1, ino: 99, btime: 1} // a appears where a was
			return unix.EIO
		}
		return nil
	}
	_, err = renameBatch(context.Background(), d, opsOf(d, "a>x", "b>y"), "changed")
	if err == nil || !strings.HasPrefix(err.Error(), "rename b: input/output error; not put back: a is now called x (a already exists)") {
		t.Fatalf("err %v", err)
	}
	if d.state() != "a=99 b=2 x=1" {
		t.Errorf("state %q", d.state())
	}
}

func TestRenameBatchCancelled(t *testing.T) {
	d := newFakeDir("a", "b")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := renameBatch(ctx, d, opsOf(d, "a>x", "b>y"), "changed")
	if !isCancel(err) || err.Error() != "rename cancelled; nothing was renamed" {
		t.Fatalf("err %v", err)
	}
	if d.state() != "a=1 b=2" {
		t.Errorf("state %q", d.state())
	}
}

// The dialog, on a real folder.

// multiRenameDialog opens the dialog with Ctrl+M and returns it.
func multiRenameDialog(t *testing.T, m model) (model, multiRenameModal) {
	t.Helper()
	m = send(t, m, multiRenameKey)
	mr, ok := top(m).(multiRenameModal)
	if !ok {
		t.Fatalf("Ctrl+M opened %T, log %q", top(m), logText(m))
	}
	return m, mr
}

// setField puts value in the dialog's text field.
func setField(t *testing.T, m model, field int, value string) model {
	t.Helper()
	mr, ok := top(m).(multiRenameModal)
	if !ok {
		t.Fatalf("no dialog: %T", top(m))
	}
	mr.inputs[field].SetValue(value)
	m.modals[len(m.modals)-1] = mr.refresh()
	return m
}

// newNames are the new names the dialog shows.
func newNames(m model) string {
	mr := top(m).(multiRenameModal)
	var s []string
	for _, c := range mr.checks {
		s = append(s, c.to)
	}
	return strings.Join(s, " ")
}

// dirState is dir as "name=content ...".
func dirState(t *testing.T, dir string) string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var s []string
	for _, e := range entries {
		s = append(s, e.Name()+"="+readFile(t, filepath.Join(dir, e.Name())))
	}
	return strings.Join(s, " ")
}

// contentFixture is a folder with a file per name whose content is its name, and a model
// on it with every file selected.
func contentFixture(t *testing.T, names ...string) (string, model) {
	t.Helper()
	dir := realDir(t, t.TempDir())
	for _, n := range names {
		writeFiles(t, dir, n, n)
	}
	m := newTestModel(t, dir, dir)
	return dir, selectAll(m)
}

func TestMultiRenameCounterAndUndo(t *testing.T) {
	dir, m := contentFixture(t, "a.txt", "b.txt", "c.md")
	ids := map[string]fileID{}
	for _, n := range []string{"a.txt", "b.txt", "c.md"} {
		ids[n] = localID(filepath.Join(dir, n), false)
	}
	m = cursorTo(t, m, "b.txt")
	m, mr := multiRenameDialog(t, m)
	if len(mr.files) != 3 || newNames(m) != "a.txt b.txt c.md" {
		t.Fatalf("files %d, names %q", len(mr.files), newNames(m))
	}
	// Typed: Ctrl+U clears the name mask, then a new one.
	m = send(t, m, tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
	m = typeText(t, m, "file_[C]")
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
	m = send(t, m, tea.PasteMsg{Content: "[E]\n"})
	for range mrWidth - mrExt {
		m = send(t, m, press(tea.KeyTab))
	}
	m = send(t, m, press(tea.KeyBackspace))
	m = typeText(t, m, "2")
	if newNames(m) != "file_01.txt file_02.txt file_03.md" {
		t.Fatalf("names %q", newNames(m))
	}
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if top(m) != nil || len(m.errLog) != 0 || m.notice != "Renamed 3 items" {
		t.Fatalf("%T open, log %q, notice %q", top(m), logText(m), m.notice)
	}
	if dirState(t, dir) != "file_01.txt=a.txt file_02.txt=b.txt file_03.md=c.md" {
		t.Fatalf("dir %q", dirState(t, dir))
	}
	sameInode(t, filepath.Join(dir, "file_02.txt"), ids["b.txt"])
	// The cursor follows its entry, and the selection stays on the entries.
	if cursorName(t, m.leftPane) != "file_02.txt" || len(m.leftPane.selectedFiles()) != 3 {
		t.Errorf("cursor on %s, %d selected", cursorName(t, m.leftPane), len(m.leftPane.selectedFiles()))
	}
	e, ok := m.undo.last()
	if !ok || e.kind != undoRename || len(e.moved) != 3 || e.what != "rename 3 items back in "+dir {
		t.Fatalf("undo entry %+v", e)
	}
	m = undoConfirmed(t, m, "Undo: rename 3 items back in "+dir+"?")
	if len(m.errLog) != 0 || m.notice != "Undone: 3 items renamed back" {
		t.Fatalf("log %q, notice %q", logText(m), m.notice)
	}
	if dirState(t, dir) != "a.txt=a.txt b.txt=b.txt c.md=c.md" {
		t.Fatalf("dir %q", dirState(t, dir))
	}
	sameInode(t, filepath.Join(dir, "b.txt"), ids["b.txt"])
	// The selection follows the entries back.
	m = reload(t, m, "")
	if len(m.errLog) != 0 || len(m.leftPane.selectedFiles()) != 3 {
		t.Errorf("log %q, %d selected", logText(m), len(m.leftPane.selectedFiles()))
	}
}

// A swap goes through a temporary name, and so does its undo.
func TestMultiRenameSwap(t *testing.T) {
	dir, m := contentFixture(t, "1", "2")
	m, _ = multiRenameDialog(t, m)
	m = setField(t, m, mrName, "[C]")
	m = setField(t, m, mrStart, "2")
	m = setField(t, m, mrStep, "-1")
	if newNames(m) != "2 1" {
		t.Fatalf("names %q", newNames(m))
	}
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if len(m.errLog) != 0 || dirState(t, dir) != "1=2 2=1" {
		t.Fatalf("log %q, dir %q", logText(m), dirState(t, dir))
	}
	m = undoConfirmed(t, m, "Undo: rename 2 items back in "+dir+"?")
	if len(m.errLog) != 0 || dirState(t, dir) != "1=1 2=2" {
		t.Fatalf("log %q, dir %q", logText(m), dirState(t, dir))
	}
	assertNoRenameTemp(t, dir)
}

// A cycle of three, run as a job straight away, and a chain.
func TestMultiRenameCycleJob(t *testing.T) {
	dir := realDir(t, t.TempDir())
	for _, n := range []string{"a", "b", "c"} {
		writeFiles(t, dir, n, n)
	}
	items := []renameItem{{fileNamed(t, dir, "a"), "b"}, {fileNamed(t, dir, "b"), "c"}, {fileNamed(t, dir, "c"), "a"}}
	res, err := multiRenameJob(0, localFS{}, dir, localID(dir, true), items).work(context.Background(), noProgress{})
	if err != nil {
		t.Fatal(err)
	}
	if dirState(t, dir) != "a=c b=a c=b" {
		t.Fatalf("dir %q", dirState(t, dir))
	}
	msg := res.(multiRenamedMsg)
	if !msg.undoable || len(msg.placed) != 3 || msg.placed[0].dst != filepath.Join(dir, "b") {
		t.Errorf("result %+v", msg)
	}
	assertNoRenameTemp(t, dir)

	items = []renameItem{{fileNamed(t, dir, "a"), "b"}, {fileNamed(t, dir, "b"), "z"}}
	if _, err := multiRenameJob(0, localFS{}, dir, localID(dir, true), items).work(context.Background(), noProgress{}); err != nil {
		t.Fatal(err)
	}
	if dirState(t, dir) != "b=c c=b z=a" {
		t.Fatalf("dir %q", dirState(t, dir))
	}
}

// An entry replaced after it was listed: the batch is refused, nothing renamed.
func TestMultiRenameRefusesAReplacedEntry(t *testing.T) {
	dir, m := contentFixture(t, "a", "b")
	m, _ = multiRenameDialog(t, m)
	m = setField(t, m, mrName, "x[N]")
	if err := os.Remove(filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "impostor", "b")
	m = send(t, m, press(tea.KeyEnter))
	if first, _, _ := strings.Cut(logText(m), "\n"); first != "rename: b: it changed since it was listed; reload and try again; nothing was renamed" {
		t.Errorf("log %q", logText(m))
	}
	if dirState(t, dir) != "a=a b=impostor" || len(m.undo.entries) != 0 {
		t.Errorf("dir %q, undo %+v", dirState(t, dir), m.undo.entries)
	}
}

// A new name taken after the dialog showed it: the batch is refused, nothing renamed.
func TestMultiRenameRefusesANameTakenMeanwhile(t *testing.T) {
	dir, m := contentFixture(t, "a", "b")
	m, _ = multiRenameDialog(t, m)
	m = setField(t, m, mrName, "x[N]")
	writeFiles(t, dir, "late", "xb")
	m = send(t, m, press(tea.KeyEnter))
	if logText(m) != "rename: xb already exists; nothing was renamed" {
		t.Errorf("log %q", logText(m))
	}
	if dirState(t, dir) != "a=a b=b xb=late" {
		t.Errorf("dir %q", dirState(t, dir))
	}
}

// stubRenameAt2 runs before before each rename(2) of the batch.
func stubRenameAt2(t *testing.T, before func(oldpath, newpath string) error) {
	t.Helper()
	old := renameAt2
	renameAt2 = func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		if err := before(oldpath, newpath); err != nil {
			return err
		}
		return old(olddirfd, oldpath, newdirfd, newpath, flags)
	}
	t.Cleanup(func() { renameAt2 = old })
}

// A new name taken, or an entry replaced, half way: what was renamed is put back.
func TestMultiRenameRollsBackATakenName(t *testing.T) {
	dir, m := contentFixture(t, "a", "b")
	m, _ = multiRenameDialog(t, m)
	m = setField(t, m, mrName, "x[N]")
	stubRenameAt2(t, func(oldpath, _ string) error {
		if oldpath == "a" {
			writeFiles(t, dir, "late", "xb")
		}
		return nil
	})
	m = send(t, m, press(tea.KeyEnter))
	if logText(m) != "rename: xb already exists; every entry was put back" {
		t.Errorf("log %q", logText(m))
	}
	if dirState(t, dir) != "a=a b=b xb=late" || len(m.undo.entries) != 0 {
		t.Errorf("dir %q, undo %+v", dirState(t, dir), m.undo.entries)
	}
}

func TestMultiRenameRollsBackAReplacedEntry(t *testing.T) {
	dir, m := contentFixture(t, "a", "b")
	m, _ = multiRenameDialog(t, m)
	m = setField(t, m, mrName, "x[N]")
	stubRenameAt2(t, func(oldpath, _ string) error {
		if oldpath == "a" {
			if err := os.Remove(filepath.Join(dir, "b")); err != nil {
				return err
			}
			writeFiles(t, dir, "impostor", "b")
		}
		return nil
	})
	m = send(t, m, press(tea.KeyEnter))
	if first, _, _ := strings.Cut(logText(m), "\n"); first != "rename: b: it changed since it was listed; reload and try again; every entry was put back" {
		t.Errorf("log %q", logText(m))
	}
	if dirState(t, dir) != "a=a b=impostor" {
		t.Errorf("dir %q", dirState(t, dir))
	}
	assertNoRenameTemp(t, dir)
}

// Undo of a batch puts back all or none: one entry replaced since, none goes back.
func TestUndoMultiRenameRefusesWhatChanged(t *testing.T) {
	dir, m := contentFixture(t, "a", "b")
	m, _ = multiRenameDialog(t, m)
	m = setField(t, m, mrName, "x[N]")
	m = send(t, m, press(tea.KeyEnter))
	if err := os.Remove(filepath.Join(dir, "xb")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "impostor", "xb")
	m = undoConfirmed(t, m, "Undo: rename 2 items back in "+dir+"?")
	if logText(m) != "not renamed back: xb: it changed since it was renamed; it is kept as it is; nothing was renamed" {
		t.Errorf("log %q", logText(m))
	}
	if dirState(t, dir) != "xa=a xb=impostor" {
		t.Errorf("dir %q", dirState(t, dir))
	}
}

// The dialog refuses what it marks, and a batch that changes nothing; it stays open.
func TestMultiRenameDialogRefuses(t *testing.T) {
	dir, m := contentFixture(t, "a", "b", "c")
	m = send(t, m, tea.WindowSizeMsg{Width: 200, Height: 40}) // Room for the whole status line
	m = cursorTo(t, m, "c")
	m.leftPane.toggleSelection() // a and b selected; c is another entry of the folder
	m, _ = multiRenameDialog(t, m)
	m = send(t, m, press(tea.KeyEnter))
	if mr, ok := top(m).(multiRenameModal); !ok || mr.note != "Nothing to rename: every name stays as it is" {
		t.Fatalf("%T, %+v", top(m), top(m))
	}
	for _, tt := range []struct{ mask, names, status string }{
		{"c", "c c", "! 2 names cannot be used: another entry gets c too"},
		{"[N]x", "ax bx", "2 of 2 names change"},
		{"[C]", "1 2", "2 of 2 names change"},
		{"[N", "1 2", "name: [N has no ] after it; [[] is a ["},
		{"[C]c", "1c 2c", "2 of 2 names change"},
		{"[N]/", "a/ b/", `! 2 names cannot be used: "a/" is not a file name`},
	} {
		m = setField(t, m, mrName, tt.mask)
		mr := top(m).(multiRenameModal)
		if newNames(m) != tt.names || !strings.Contains(frameOf(m), tt.status) {
			t.Errorf("%q: names %q, status not %q:\n%s", tt.mask, newNames(m), tt.status, frameOf(m))
		}
		if mr.ruleErr != "" || strings.Contains(tt.status, "cannot") {
			m = send(t, m, press(tea.KeyEnter))
			if _, ok := top(m).(multiRenameModal); !ok {
				t.Fatalf("%q: Enter closed the dialog", tt.mask)
			}
		}
	}
	// A name of the folder outside the batch is taken.
	m = setField(t, m, mrName, "[N]")
	m = setField(t, m, mrExt, "")
	m = setField(t, m, mrFind, "b")
	m = setField(t, m, mrReplace, "c")
	if newNames(m) != "a c" || !strings.Contains(frameOf(m), "! c already exists") {
		t.Errorf("names %q:\n%s", newNames(m), frameOf(m))
	}
	m = send(t, m, press(tea.KeyEnter))
	if mr := top(m).(multiRenameModal); !strings.Contains(mr.note, "1 name marked ! cannot be used") {
		t.Errorf("note %q", mr.note)
	}
	if m = send(t, m, press(tea.KeyEscape)); top(m) != nil {
		t.Errorf("Esc left %T", top(m))
	}
	if dirState(t, dir) != "a=a b=b c=c" {
		t.Errorf("dir %q", dirState(t, dir))
	}
}

// frameOf is the screen of m as plain text.
func frameOf(m model) string { return frame(m) }

// Tab goes through the fields; Space and the arrows change the regex box and the case.
func TestMultiRenameDialogKeys(t *testing.T) {
	_, m := contentFixture(t, "Ab.TXT")
	m, mr := multiRenameDialog(t, m)
	if mr.focus != mrName {
		t.Fatalf("focus %d", mr.focus)
	}
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, press(tea.KeyTab))
	m = typeText(t, m, `(\w)b`)
	m = send(t, m, press(tea.KeyTab))
	m = typeText(t, m, "${1}c")
	if newNames(m) != "Ab.TXT" {
		t.Fatalf("plain text replaced: %q", newNames(m))
	}
	m = send(t, m, press(tea.KeyTab)) // Regex
	m = send(t, m, key(' '))
	if newNames(m) != "Ac.TXT" {
		t.Fatalf("names %q", newNames(m))
	}
	m = send(t, m, press(tea.KeyDown)) // Case
	m = send(t, m, key(' '))
	if newNames(m) != "ac.txt" {
		t.Fatalf("lower: %q", newNames(m))
	}
	m = send(t, m, press(tea.KeyRight))
	m = send(t, m, press(tea.KeyRight))
	if newNames(m) != "Ac.txt" {
		t.Fatalf("title: %q", newNames(m))
	}
	m = send(t, m, press(tea.KeyLeft))
	if newNames(m) != "AC.TXT" {
		t.Fatalf("upper: %q", newNames(m))
	}
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	m = send(t, m, press(tea.KeyUp))
	m = send(t, m, press(tea.KeyUp))
	if mr := top(m).(multiRenameModal); mr.focus != mrFind || !mr.inputs[mrFind].Focused() || mr.inputs[mrReplace].Focused() {
		t.Errorf("focus %d", mr.focus)
	}
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModShift})
	if mr := top(m).(multiRenameModal); mr.focus != mrWidth {
		t.Errorf("Shift+Tab from the first field: focus %d", mr.focus)
	}
}

// Ctrl+M works on the entry under the cursor too, never on "..", and only on the local
// filesystem; the palette has it.
func TestMultiRenameTargets(t *testing.T) {
	dir, m := renameFixture(t, "a", "b")
	if a := m.keymap["ctrl+m"]; a.name != "multi_rename" {
		t.Errorf("Ctrl+M runs %q", a.name)
	}
	_, mr := multiRenameDialog(t, m)
	if len(mr.files) != 1 || mr.files[0].Name != "a" {
		t.Errorf("files %+v", mr.files)
	}
	m.leftPane.cursor = 0
	if next := send(t, m, multiRenameKey); top(next) != nil {
		t.Errorf("on ..: %T", top(next))
	}
	mem := &memSource{files: map[string]string{"/docs/a.txt": "x"}}
	m = cursorTo(t, load(t, m, false, mem, "/docs"), "a.txt")
	m = send(t, m, multiRenameKey)
	if top(m) != nil || logText(m) != "Rename works on the local filesystem only" {
		t.Errorf("%T opened, log %q", top(m), logText(m))
	}
	// The job checks again.
	items := []renameItem{{fileNamed(t, dir, "a"), "x"}}
	for _, src := range []Source{mem, trashSource{}} {
		if _, err := multiRenameJob(0, src, dir, localID(dir, true), items).work(context.Background(), noProgress{}); err == nil {
			t.Errorf("%T: renamed", src)
		}
	}
	parent := file{Name: "..", Path: filepath.Dir(dir), IsParent: true}
	if _, err := multiRenameJob(0, localFS{}, dir, localID(dir, true), []renameItem{{parent, "x"}}).work(context.Background(), noProgress{}); err == nil {
		t.Error("renamed the parent entry")
	}
	dup := []renameItem{{fileNamed(t, dir, "a"), "x"}, {fileNamed(t, dir, "b"), "x"}}
	if _, err := multiRenameJob(0, localFS{}, dir, localID(dir, true), dup).work(context.Background(), noProgress{}); err == nil {
		t.Error("renamed two entries to one name")
	}
	if dirState(t, dir) != "a=data b=data" {
		t.Errorf("dir %q", dirState(t, dir))
	}
}

// A folder renamed by a batch takes a pane inside it along.
func TestMultiRenameFolderMovesAPaneInsideIt(t *testing.T) {
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "d/sub", "e")
	m := newTestModel(t, dir, filepath.Join(dir, "d", "sub"))
	m = selectAll(m)
	m, _ = multiRenameDialog(t, m)
	m = setField(t, m, mrName, "[N]2")
	m = send(t, m, press(tea.KeyEnter))
	if len(m.errLog) != 0 || m.rightPane.path != filepath.Join(dir, "d2", "sub") {
		t.Errorf("log %q, right pane on %s", logText(m), m.rightPane.path)
	}
}

// Undo waits for a batch that is not over.
func TestUndoWaitsForAMultiRename(t *testing.T) {
	_, m := contentFixture(t, "a", "b")
	m, _ = multiRenameDialog(t, m)
	m = setField(t, m, mrName, "x[N]")
	next, _ := m.Update(press(tea.KeyEnter)) // The job is not run
	m = next.(model)
	if busy := m.undo.busy(); busy != "Rename 2 items" {
		t.Errorf("undo waits for %q", busy)
	}
}

// PgDn and PgUp scroll the table by the rows it shows.
func TestMultiRenameScrolls(t *testing.T) {
	var many []string
	for i := range 40 {
		many = append(many, fmt.Sprintf("f%02d", i))
	}
	_, m := contentFixture(t, many...)
	m, mr := multiRenameDialog(t, m)
	if mr.pageRows < 1 || mr.pageRows >= 40 {
		t.Fatalf("page of %d rows", mr.pageRows)
	}
	m = send(t, m, press(tea.KeyPgDown))
	if got := top(m).(multiRenameModal).scroll; got != mr.pageRows {
		t.Errorf("scroll %d, want %d", got, mr.pageRows)
	}
	w, h := m.leftPane.boxSize()
	if view := ansi.Strip(top(m).paneView(&m, w, h)); !strings.Contains(view, fmt.Sprintf("f%02d", mr.pageRows)) || strings.Contains(view, "f00") {
		t.Errorf("table not scrolled:\n%s", view)
	}
	for range 10 {
		m = send(t, m, press(tea.KeyPgDown))
	}
	if got := top(m).(multiRenameModal).scroll; got != 40-mr.pageRows {
		t.Errorf("scroll %d at the end, want %d", got, 40-mr.pageRows)
	}
	for range 10 {
		m = send(t, m, press(tea.KeyPgUp))
	}
	if got := top(m).(multiRenameModal).scroll; got != 0 {
		t.Errorf("scroll %d at the top", got)
	}
	// A smaller terminal shows fewer rows.
	m = send(t, m, tea.WindowSizeMsg{Width: 84, Height: 20})
	if got := top(m).(multiRenameModal).pageRows; got >= mr.pageRows {
		t.Errorf("%d rows on a smaller terminal, %d before", got, mr.pageRows)
	}
}

// A hidden tab follows a batch: each path moves once, by the rename of its original path.
func TestHiddenTabFollowsRenames(t *testing.T) {
	p := newPane(5, localFS{}, "/x/a/sub")
	p.history = dirHistory{entries: []historyEntry{{path: "/x", focus: "a"}, {path: "/x/a/sub"}}, pos: 1}
	p.followRenames(map[string]string{"/x/a": "/x/b", "/x/b": "/x/c"})
	if p.path != "/x/b/sub" || p.history.entries[0].focus != "b" || p.history.entries[1].path != "/x/b/sub" {
		t.Errorf("path %s, history %+v", p.path, p.history.entries)
	}

	p = newPane(5, localFS{}, "/x")
	p.all = []file{{Name: "a", Path: "/x/a"}, {Name: "b", Path: "/x/b"}, {Name: "z", Path: "/x/z"}}
	p.files = p.all
	ida, idb := fileID{dev: 1, ino: 1}, fileID{dev: 1, ino: 2}
	p.selected = map[string]fileID{"/x/a": ida, "/x/b": idb}
	p.sizing.sizes = map[string]dirSize{"/x/a": {state: sizeDone, bytes: 1}, "/x/b/in": {state: sizeDone, bytes: 2}}
	p.followRenames(map[string]string{"/x/a": "/x/b", "/x/b": "/x/a"})
	if len(p.selected) != 2 || p.selected["/x/b"] != ida || p.selected["/x/a"] != idb {
		t.Errorf("selection %v", p.selected)
	}
	if names(p.all) != "b a z" || p.all[0].Path != "/x/b" || p.all[1].Path != "/x/a" {
		t.Errorf("entries %+v", p.all)
	}
	if p.sizing.sizes["/x/b"].bytes != 1 || p.sizing.sizes["/x/a/in"].bytes != 2 {
		t.Errorf("sizes %v", p.sizing.sizes)
	}
}

// The default rule keeps every name, one that ends in a dot too.
func TestDefaultRuleKeepsNames(t *testing.T) {
	c, err := defaultRule().compile()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range []file{{Name: "file."}, {Name: "a.b."}, {Name: "."}, {Name: ".x"}, {Name: "x"}, {Name: "a.tar.gz"}, {Name: "d.d", IsDir: true}, {Name: "bad\xff.txt"}} {
		if got := c.newName(f, 0, "p"); got != f.Name {
			t.Errorf("%q became %q", f.Name, got)
		}
	}
}

// A name that is not UTF-8 is renamed only by a rule that keeps its bytes.
func TestRenameKeepsBytesItCannotShow(t *testing.T) {
	files := []file{{Name: "bad\xff.txt"}}
	for _, tt := range []struct {
		rule func(r *renameRule)
		ok   bool
	}{
		{func(r *renameRule) { r.nameMask = "[N]_x" }, true},
		{func(r *renameRule) { r.find, r.replace = "bad", "good" }, true},
		{func(r *renameRule) { r.letterCase = caseUpper }, false},
		{func(r *renameRule) { r.nameMask = "[N1-4]" }, false},
		{func(r *renameRule) { r.nameMask = "[N1-3]" }, true}, // Only the valid part
	} {
		r := defaultRule()
		tt.rule(&r)
		c, err := r.compile()
		if err != nil {
			t.Fatal(err)
		}
		check := planRenames(files, []string{c.newName(files[0], 0, "p")}, nil)[0]
		if ok := check.problem == renameOK; ok != tt.ok || !ok && check.why != errMangled.Error() {
			t.Errorf("%+v: %q, %+v", r, check.to, check)
		}
	}
	if err := checkRenameItems([]renameItem{{file{Name: "bad\xff"}, "BAD�"}}); !errors.Is(err, errMangled) {
		t.Errorf("job check: %v", err)
	}
}

// [P] at the root is nothing; the counter's start and step are bounded.
func TestMultiRenameFolderAtRootAndCounterBounds(t *testing.T) {
	if folderName("/") != "" || folderName("/a/b") != "b" {
		t.Errorf("folderName: %q, %q", folderName("/"), folderName("/a/b"))
	}
	_, m := contentFixture(t, "a")
	m, _ = multiRenameDialog(t, m)
	m = setField(t, m, mrStart, "1000000001")
	if mr := top(m).(multiRenameModal); mr.ruleErr != "counter start: from -1000000000 to 1000000000" {
		t.Errorf("rule error %q", mr.ruleErr)
	}
	m = setField(t, m, mrStart, "-1000000000")
	m = setField(t, m, mrStep, "1000000000")
	if mr := top(m).(multiRenameModal); mr.ruleErr != "" {
		t.Errorf("rule error %q", mr.ruleErr)
	}
}

// A paste into the regex box or the case changes nothing.
func TestMultiRenamePasteIntoAToggle(t *testing.T) {
	_, m := contentFixture(t, "a")
	m, before := multiRenameDialog(t, m)
	for range mrRegex {
		m = send(t, m, press(tea.KeyTab))
	}
	for range 2 {
		m = send(t, m, tea.PasteMsg{Content: "[C] x"})
		mr := top(m).(multiRenameModal)
		if mr.regex || mr.letterCase != caseUnchanged || newNames(m) != "a" {
			t.Errorf("paste in field %d: regex %v, case %v, names %q", mr.focus, mr.regex, mr.letterCase, newNames(m))
		}
		for i := range mr.inputs {
			if mr.inputs[i].Value() != before.inputs[i].Value() {
				t.Errorf("field %d: %q", i, mr.inputs[i].Value())
			}
		}
		m = send(t, m, press(tea.KeyTab))
	}
}

// On a box too small for the fields, the status line comes first: a refusal shows.
func TestMultiRenameTinyShowsTheStatus(t *testing.T) {
	_, m := contentFixture(t, "a")
	m, _ = multiRenameDialog(t, m)
	m = send(t, m, press(tea.KeyEnter))
	mr := top(m).(multiRenameModal)
	view := ansi.Strip(mr.paneView(&m, 30, 5))
	if !strings.Contains(view, "Nothing to rename") {
		t.Errorf("no refusal:\n%s", view)
	}
}

// Rolling back finds another file where it left an entry: it says so, and leaves both.
func TestRenameBatchRollbackFindsAnotherFile(t *testing.T) {
	d := newFakeDir("a", "b")
	d.fail = func(from, to string) error {
		switch from {
		case "a":
			d.entries["late"] = fileID{}
		case "b":
			delete(d.entries, "late")
			d.entries["x"] = fileID{dev: 1, ino: 99, btime: 1} // x replaced after a went there
			return unix.EIO
		}
		return nil
	}
	_, err := renameBatch(context.Background(), d, opsOf(d, "a>x", "b>y"), "changed")
	if err == nil || err.Error() != "rename b: input/output error; not put back: another file is now at x; a was not seen again" {
		t.Fatalf("err %v", err)
	}
}
