package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// conflictDirs makes a source and a destination directory with the files given, name →
// content (a name ending in "/" is a directory), and gives each destination file a time
// an hour before the source files', unless it is in newerDst.
func conflictDirs(t *testing.T, src, dst map[string]string, newerDst ...string) (string, string) {
	t.Helper()
	srcDir, dstDir := t.TempDir(), t.TempDir()
	base := time.Now().Add(-24 * time.Hour).Truncate(time.Second)
	create := func(dir string, files map[string]string, at func(name string) time.Time) {
		for name, content := range files {
			p := filepath.Join(dir, name)
			if dirName, ok := strings.CutSuffix(name, "/"); ok {
				p = filepath.Join(dir, dirName)
				if err := os.MkdirAll(p, 0o755); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(p, at(name), at(name)); err != nil {
				t.Fatal(err)
			}
		}
	}
	create(srcDir, src, func(string) time.Time { return base })
	create(dstDir, dst, func(name string) time.Time {
		if slices.Contains(newerDst, name) {
			return base.Add(time.Hour)
		}
		return base.Add(-time.Hour)
	})
	return srcDir, dstDir
}

// startConflicts copies (or moves) every file of the left pane to the right one and
// returns the model with the conflict dialog open.
func startConflicts(t *testing.T, srcDir, dstDir string, move bool) model {
	t.Helper()
	m := newTestModel(t, srcDir, dstDir)
	for _, f := range m.leftPane.files[1:] {
		m.leftPane.selected[f.Path] = f.ID
	}
	op := alt('c')
	if move {
		op = alt('m')
	}
	m = send(t, m, op)
	if _, ok := top(m).(conflictModal); !ok {
		t.Fatalf("no conflict dialog, got %T", top(m))
	}
	return m
}

// dirContents is what dir holds: name → content, "/" for a directory.
func dirContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, e := range entries {
		if e.IsDir() {
			got[e.Name()+"/"] = ""
			continue
		}
		got[e.Name()] = readFile(t, filepath.Join(dir, e.Name()))
	}
	return got
}

func equalContents(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%s: got %v, want %v", what, got, want)
		return
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != v {
			t.Errorf("%s: got %v, want %v", what, got, want)
			return
		}
	}
}

// shift presses Shift+r as a terminal with the Kitty protocol reports it.
func shift(r rune) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: r, ShiftedCode: r - 'a' + 'A', Mod: tea.ModShift, Text: string(r - 'a' + 'A')}
}

// Each answer, for one conflict and for all of them, and what the destination holds after.
func TestConflictChoices(t *testing.T) {
	src := map[string]string{"a": "new a", "b.txt": "new b", "c.txt": "new c"}
	dst := map[string]string{"b.txt": "old b", "c.txt": "old c"}
	tests := []struct {
		name string
		keys []tea.Msg
		want map[string]string
	}{
		{"overwrite each", []tea.Msg{key('o'), key('o')}, map[string]string{"a": "new a", "b.txt": "new b", "c.txt": "new c"}},
		{"skip each", []tea.Msg{key('s'), key('n')}, map[string]string{"a": "new a", "b.txt": "old b", "c.txt": "old c"}},
		{"Enter skips", []tea.Msg{press(tea.KeyEnter), key('o')}, map[string]string{"a": "new a", "b.txt": "old b", "c.txt": "new c"}},
		{"y does not overwrite", []tea.Msg{key('y'), key('Y'), key('s'), key('s')}, map[string]string{"a": "new a", "b.txt": "old b", "c.txt": "old c"}},
		{"skip then overwrite", []tea.Msg{key('n'), key('o')}, map[string]string{"a": "new a", "b.txt": "old b", "c.txt": "new c"}},
		{"capital is one, as with Caps Lock", []tea.Msg{key('O'), key('S')}, map[string]string{"a": "new a", "b.txt": "new b", "c.txt": "old c"}},
		{"shift is one", []tea.Msg{shift('o'), shift('s')}, map[string]string{"a": "new a", "b.txt": "new b", "c.txt": "old c"}},
		{"a does not tick the box", []tea.Msg{key('a'), key('A'), key('o'), key('s')}, map[string]string{"a": "new a", "b.txt": "new b", "c.txt": "old c"}},
		{"overwrite all, box", []tea.Msg{press(tea.KeyTab), key('o')}, map[string]string{"a": "new a", "b.txt": "new b", "c.txt": "new c"}},
		{"box ticked and unticked", []tea.Msg{press(tea.KeyTab), press(tea.KeyTab), key('o'), key('s')}, map[string]string{"a": "new a", "b.txt": "new b", "c.txt": "old c"}},
		{"skip all", []tea.Msg{press(tea.KeyTab), key('S')}, map[string]string{"a": "new a", "b.txt": "old b", "c.txt": "old c"}},
		{"rename, automatic name", []tea.Msg{key('r'), press(tea.KeyEnter), key('s')},
			map[string]string{"a": "new a", "b.txt": "old b", "b (1).txt": "new b", "c.txt": "old c"}},
		{"rename all", []tea.Msg{press(tea.KeyTab), key('R')},
			map[string]string{"a": "new a", "b.txt": "old b", "b (1).txt": "new b", "c.txt": "old c", "c (1).txt": "new c"}},
		{"rename all, box", []tea.Msg{press(tea.KeyTab), key('r')},
			map[string]string{"a": "new a", "b.txt": "old b", "b (1).txt": "new b", "c.txt": "old c", "c (1).txt": "new c"}},
		{"overwrite if older", []tea.Msg{key('u'), key('u')}, map[string]string{"a": "new a", "b.txt": "new b", "c.txt": "new c"}},
		{"overwrite all older", []tea.Msg{press(tea.KeyTab), key('U')}, map[string]string{"a": "new a", "b.txt": "new b", "c.txt": "new c"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srcDir, dstDir := conflictDirs(t, src, dst)
			m := startConflicts(t, srcDir, dstDir, false)
			for _, k := range tt.keys {
				m = send(t, m, k)
			}
			if top(m) != nil {
				t.Fatalf("%T still open", top(m))
			}
			equalContents(t, "destination", dirContents(t, dstDir), tt.want)
			equalContents(t, "source", dirContents(t, srcDir), src)
		})
	}
}

// Overwrite if older keeps a destination that is newer, one at a time and for all.
func TestConflictOverwriteIfOlderKeepsNewer(t *testing.T) {
	src := map[string]string{"b": "new b", "c": "new c"}
	dst := map[string]string{"b": "old b", "c": "newer c"}
	for _, keys := range [][]tea.Msg{{key('u'), key('U')}, {press(tea.KeyTab), key('u')}} {
		srcDir, dstDir := conflictDirs(t, src, dst, "c")
		m := startConflicts(t, srcDir, dstDir, false)
		c := top(m).(conflictModal)
		for _, k := range keys {
			m = send(t, m, k)
		}
		if top(m) != nil {
			t.Fatalf("%T still open", top(m))
		}
		equalContents(t, "destination", dirContents(t, dstDir), map[string]string{"b": "new b", "c": "newer c"})

		// The batch has b, to overwrite only if still older, and not c.
		items := c.answer(chooseOlder, true).items()
		if len(items) != 1 || items[0].file.Name != "b" || !items[0].replace || !items[0].ifOlder || !items[0].dstID.known() {
			t.Fatalf("items %+v", items)
		}
	}
}

// The batch has exactly the files to transfer: the clean ones to create, the ones to
// overwrite with the identity the plan saw, the renamed ones under their new names, and
// nothing for a skipped one.
func TestConflictBatchItems(t *testing.T) {
	srcDir, dstDir := conflictDirs(t,
		map[string]string{"clean": "1", "b": "2", "c": "3", "d.tar.gz": "4", "e": "5"},
		map[string]string{"b": "x", "c": "x", "d.tar.gz": "x", "d (1).tar.gz": "x", "e": "x"})
	m := startConflicts(t, srcDir, dstDir, false)
	c := top(m).(conflictModal)
	if c.total != 4 || len(c.clean) != 1 {
		t.Fatalf("plan: %d conflicts, %d clean", c.total, len(c.clean))
	}
	for _, k := range []tea.Msg{key('o'), key('s'), key('r'), press(tea.KeyEnter)} {
		next, _ := c.update(&m, k)
		c = next.(conflictModal)
	}
	c = c.answer(chooseOlder, false) // The last answer, without starting the batch
	type item struct {
		name, dst        string
		replace, ifOlder bool
	}
	var got []item
	for _, it := range c.items() {
		got = append(got, item{it.file.Name, it.dstName(), it.replace, it.ifOlder})
		if it.replace && it.dstID != fileNamed(t, dstDir, it.file.Name).ID {
			t.Errorf("%s: overwrites without the identity the plan saw", it.file.Name)
		}
	}
	want := []item{
		{"clean", "clean", false, false},
		{"b", "b", true, false},
		{"d.tar.gz", "d (2).tar.gz", false, false},
		{"e", "e", true, true},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("items\n got %+v\nwant %+v", got, want)
	}
}

// Rename offers the first free name, which can be typed over; a name that is no file name,
// one that exists, or one another file of the batch goes to is refused with a reason, and
// the field stays open.
func TestConflictRenameTyped(t *testing.T) {
	srcDir, dstDir := conflictDirs(t,
		map[string]string{"b.txt": "new b", "b (1).txt": "clean", "c": "new c"},
		map[string]string{"b.txt": "old b", "c": "old c", "taken": "x"})
	m := startConflicts(t, srcDir, dstDir, false)
	m = send(t, m, tea.WindowSizeMsg{Width: 160, Height: 40}) // Room for the errors on one line

	m = send(t, m, key('r'))
	c := top(m).(conflictModal)
	if !c.renaming || c.input.Value() != "b (2).txt" {
		t.Fatalf("renaming %v, field %q: b (1).txt is in the batch", c.renaming, c.input.Value())
	}
	if screen := ansi.Strip(m.render()); !strings.Contains(screen, "New name for b.txt") {
		t.Fatalf("no rename field:\n%s", screen)
	}

	clear := tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl}
	for _, bad := range []struct{ name, err string }{
		{"", `"" is not a file name`},
		{".", `"." is not a file name`},
		{"..", `".." is not a file name`},
		{"sub/x", `"sub/x" is not a file name`},
		{strings.Repeat("n", 256), "too long"},
		{"taken", "taken already exists in the destination"},
		{"c", "c already exists in the destination"},
		{"b.txt", "b.txt already exists in the destination"},
		{"b (1).txt", "another file of this batch goes to b (1).txt"},
	} {
		m = send(t, m, clear)
		m = send(t, m, tea.PasteMsg{Content: bad.name})
		m = send(t, m, press(tea.KeyEnter))
		c = top(m).(conflictModal)
		if !c.renaming || !strings.Contains(c.err, bad.err) {
			t.Fatalf("%q: renaming %v, error %q, want %q", bad.name, c.renaming, c.err, bad.err)
		}
		if bad.name != strings.Repeat("n", 256) && !strings.Contains(ansi.Strip(m.render()), bad.err) {
			t.Fatalf("%q: the error is not shown:\n%s", bad.name, ansi.Strip(m.render()))
		}
	}
	m = send(t, m, key('!')) // A change clears the error
	if c = top(m).(conflictModal); c.err != "" {
		t.Fatalf("error %q kept after an edit", c.err)
	}

	// Esc goes back to the choices, keeping the conflict; a second Esc cancels the batch.
	m = send(t, m, press(tea.KeyEscape))
	if c = top(m).(conflictModal); c.renaming || len(c.conflicts) != 2 {
		t.Fatalf("after Esc: renaming %v, %d conflicts", c.renaming, len(c.conflicts))
	}
	m = send(t, m, key('r'))
	m = send(t, m, clear)
	m = typeText(t, m, "b → שלום.txt")
	m = send(t, m, press(tea.KeyEnter))
	if c = top(m).(conflictModal); c.renaming || len(c.conflicts) != 1 {
		t.Fatalf("after Enter: renaming %v, %d conflicts", c.renaming, len(c.conflicts))
	}
	m = send(t, m, key('s'))
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}
	equalContents(t, "destination", dirContents(t, dstDir),
		map[string]string{"b.txt": "old b", "b → שלום.txt": "new b", "b (1).txt": "clean", "c": "old c", "taken": "x"})
}

// Esc cancels the whole batch: nothing is copied, not even the clean files, and so does it
// after some conflicts were answered.
func TestConflictEscCancels(t *testing.T) {
	for _, before := range [][]tea.Msg{nil, {key('o')}, {key('r'), press(tea.KeyEscape)}} {
		srcDir, dstDir := conflictDirs(t, map[string]string{"a": "new", "b": "new", "c": "new"}, map[string]string{"b": "old", "c": "old"})
		m := startConflicts(t, srcDir, dstDir, true)
		for _, k := range before {
			m = send(t, m, k)
		}
		m = send(t, m, press(tea.KeyEscape))
		if top(m) != nil {
			t.Fatalf("%T still open", top(m))
		}
		equalContents(t, "destination", dirContents(t, dstDir), map[string]string{"b": "old", "c": "old"})
		equalContents(t, "source", dirContents(t, srcDir), map[string]string{"a": "new", "b": "new", "c": "new"})
	}
}

// A folder onto a folder is merged, and the dialog says so; it is not compared by age.
func TestConflictDirectoryMerge(t *testing.T) {
	srcDir, dstDir := conflictDirs(t, map[string]string{"photos/": ""}, map[string]string{"photos/": ""})
	writeFiles(t, filepath.Join(srcDir, "photos"), "new", "1.jpg")
	writeFiles(t, filepath.Join(dstDir, "photos"), "old", "2.jpg")
	m := startConflicts(t, srcDir, dstDir, false)

	screen := ansi.Strip(m.render())
	for _, want := range []string{"o Merge", "s Skip", "r Rename…", "folder exists in the destination"} {
		if !strings.Contains(screen, want) {
			t.Errorf("%q not shown:\n%s", want, screen)
		}
	}
	if strings.Contains(screen, "Overwrite") {
		t.Errorf("a folder merge worded as overwrite:\n%s", screen)
	}
	m = send(t, m, key('u'))
	if c, ok := top(m).(conflictModal); !ok || !strings.Contains(c.note, "merged, not compared by age") {
		t.Fatalf("u on a folder: %+v", top(m))
	}
	m = send(t, m, key('o'))
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}
	equalContents(t, "merged", dirContents(t, filepath.Join(dstDir, "photos")), map[string]string{"1.jpg": "new", "2.jpg": "old"})
}

// A file and a folder of the same name cannot replace one another: only Skip and Rename
// are offered, and an answer for all stops there.
func TestConflictTypeClash(t *testing.T) {
	srcDir, dstDir := conflictDirs(t,
		map[string]string{"a": "new a", "notes": "a file", "z": "new z"},
		map[string]string{"a": "old a", "notes/": "", "z": "old z"})
	m := startConflicts(t, srcDir, dstDir, false)

	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, key('o')) // Overwrites a, then stops at notes
	c, ok := top(m).(conflictModal)
	if !ok || c.conflicts[0].Source.Name != "notes" || c.all {
		t.Fatalf("overwrite all did not stop at the clash: %+v", top(m))
	}
	if !strings.Contains(c.note, "Answered 1 conflict") || !strings.Contains(c.note, "A file cannot replace a folder") {
		t.Fatalf("note %q", c.note)
	}
	screen := ansi.Strip(m.render())
	if strings.Contains(screen, "o Overwrite") || strings.Contains(screen, "u Overwrite") || !strings.Contains(screen, "s Skip") || !strings.Contains(screen, "r Rename") {
		t.Fatalf("choices of a clash:\n%s", screen)
	}
	for _, k := range []tea.Msg{key('o'), key('y'), key('u'), key('U')} {
		m = send(t, m, k)
		if c = top(m).(conflictModal); c.conflicts[0].Source.Name != "notes" {
			t.Fatalf("%s answered a clash", k)
		}
	}
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, key('r'))
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}
	equalContents(t, "destination", dirContents(t, dstDir),
		map[string]string{"a": "new a", "notes/": "", "notes (1)": "a file", "z": "old z", "z (1)": "new z"})
}

// A renamed file whose new name was taken meanwhile is refused, never overwriting it; one
// to overwrite if older is refused once its destination is no longer older.
func TestConflictDecisionsCheckedWhenRun(t *testing.T) {
	srcDir, dstDir := conflictDirs(t, map[string]string{"b": "new b", "c": "new c"}, map[string]string{"b": "old b", "c": "old c"})
	for _, move := range []bool{false, true} {
		plan := planBatch(localFS{}, []file{fileNamed(t, srcDir, "b"), fileNamed(t, srcDir, "c")}, dstDir)
		c := newConflictModal(transferPlannedMsg{plan: plan, src: localFS{}, dst: localFS{}, destPath: dstDir, move: move})
		c = c.decide(c.conflicts[0], chooseRename)
		c = c.decide(c.conflicts[0], chooseOlder)
		items := c.items()
		if len(items) != 2 || items[0].dstName() != "b (1)" || !items[1].ifOlder {
			t.Fatalf("items %+v", items)
		}

		writeFiles(t, dstDir, "appeared", "b (1)")
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(filepath.Join(dstDir, "c"), later, later); err != nil { // Same file, newer now
			t.Fatal(err)
		}
		err := transferFiles(context.Background(), items, dstDir, move, copyOptions{}, noProgress{})
		if !errors.Is(err, errAppeared) || !errors.Is(err, errNotOlder) {
			t.Fatalf("move %v: %v", move, err)
		}
		for _, want := range []string{"b (as b (1)) appeared at the destination", "c at the destination is no longer older"} {
			if !strings.Contains(err.Error(), want) {
				t.Errorf("move %v: %q not in %v", move, want, err)
			}
		}
		equalContents(t, "destination", dirContents(t, dstDir), map[string]string{"b": "old b", "b (1)": "appeared", "c": "old c"})
		equalContents(t, "source", dirContents(t, srcDir), map[string]string{"b": "new b", "c": "new c"})
		if err := os.Remove(filepath.Join(dstDir, "b (1)")); err != nil {
			t.Fatal(err)
		}
		earlier := time.Now().Add(-48 * time.Hour)
		if err := os.Chtimes(filepath.Join(dstDir, "c"), earlier, earlier); err != nil {
			t.Fatal(err)
		}
	}
}

// A renamed item goes where its new name says, and only there.
func TestRenamedItemIsCreated(t *testing.T) {
	for _, move := range []bool{false, true} {
		srcDir, dstDir := conflictDirs(t, map[string]string{"b": "new b", "d/": ""}, map[string]string{"b": "old b", "d/": ""})
		writeFiles(t, filepath.Join(srcDir, "d"), "inside", "x")
		items := []transferItem{renamedItem(fileNamed(t, srcDir, "b"), "b (1)"), renamedItem(fileNamed(t, srcDir, "d"), "d (1)")}
		if err := transferFiles(context.Background(), items, dstDir, move, copyOptions{}, noProgress{}); err != nil {
			t.Fatalf("move %v: %v", move, err)
		}
		equalContents(t, "destination", dirContents(t, dstDir), map[string]string{"b": "old b", "b (1)": "new b", "d/": "", "d (1)/": ""})
		equalContents(t, "renamed folder", dirContents(t, filepath.Join(dstDir, "d (1)")), map[string]string{"x": "inside"})
	}
	// A new name that would lead out of the destination is refused, whatever made it.
	srcDir, dstDir := conflictDirs(t, map[string]string{"b": "new b"}, nil)
	for _, name := range []string{"../b", ".", "..", "a/b"} {
		err := transferFiles(context.Background(), []transferItem{renamedItem(fileNamed(t, srcDir, "b"), name)}, dstDir, false, copyOptions{}, noProgress{})
		if err == nil || !strings.Contains(err.Error(), "is not a file name") {
			t.Errorf("%q: %v", name, err)
		}
	}
	equalContents(t, "destination", dirContents(t, dstDir), map[string]string{})
}

func TestAutoName(t *testing.T) {
	c := conflictModal{taken: map[string]bool{"a.txt": true, "a (1).txt": true, "x (3).txt": true, "dir.d": true}}
	long := strings.Repeat("я", 126) + ".txt" // 256 bytes with the suffix: cut before it
	tests := []struct {
		f    file
		want string
	}{
		{file{Name: "a.txt"}, "a (2).txt"},
		{file{Name: "x (3).txt"}, "x (4).txt"}, // Counts on
		{file{Name: "archive.tar.gz"}, "archive (1).tar.gz"},
		{file{Name: ".bashrc"}, ".bashrc (1)"},
		{file{Name: "trailing."}, "trailing. (1)"},
		{file{Name: "dir.d", IsDir: true}, "dir.d (1)"},
		{file{Name: "link.d", IsDir: true, IsSymlink: true}, "link (1).d"},
		{file{Name: "(1)"}, "(1) (1)"},
		{file{Name: "שלום (12).txt"}, "שלום (13).txt"},
		{file{Name: "v1.2 of the long notes"}, "v1.2 of the long notes (1)"},
	}
	for _, tt := range tests {
		if got := c.autoName(tt.f.Name, isRealDir(tt.f)); got != tt.want {
			t.Errorf("%q: got %q, want %q", tt.f.Name, got, tt.want)
		}
	}
	got := c.autoName(long, false)
	if len(got) > maxNameBytes || !strings.HasSuffix(got, " (1).txt") || checkFileName(got) != nil {
		t.Errorf("long name: %q (%d bytes)", got, len(got))
	}
	longExt := "a." + strings.Repeat("e", 252)
	if got := c.autoName(longExt, false); len(got) > maxNameBytes || !strings.HasSuffix(got, " (1)") {
		t.Errorf("long extension: %q (%d bytes)", got, len(got))
	}
}

func TestCheckFileName(t *testing.T) {
	for _, name := range []string{"a", "a b", "שלום", ".hidden", "...", "a\\b"} {
		if err := checkFileName(name); err != nil {
			t.Errorf("%q: %v", name, err)
		}
	}
	for _, name := range []string{"", ".", "..", "/", "a/b", "a\x00b", strings.Repeat("x", 256)} {
		if err := checkFileName(name); err == nil {
			t.Errorf("%q accepted", name)
		}
	}
}

// The dialog shows both sides, which is newer and larger, how many conflicts there are,
// and draws every name through safeText.
func TestConflictDialogShowsBothSides(t *testing.T) {
	srcDir, dstDir := conflictDirs(t,
		map[string]string{"big\x1b]0;evil\x07.txt": strings.Repeat("x", 4096), "c": "c"},
		map[string]string{"big\x1b]0;evil\x07.txt": "small", "c": "c"})
	m := startConflicts(t, srcDir, dstDir, false)
	m = send(t, m, tea.WindowSizeMsg{Width: 120, Height: 30})
	m.now = time.Now
	screen := m.render()
	if strings.Contains(screen, "\x1b]0;") || strings.Contains(screen, "\x07") {
		t.Fatal("a control sequence of the name reached the screen")
	}
	plain := ansi.Strip(screen)
	for _, want := range []string{"Copy: conflict 1 of 2", "big?]0;evil?.txt", "Source", "Destination", "4.0K larger", "5 B", "1d ago newer", "1d ago", "[ ] Apply to all 2 remaining"} {
		if !strings.Contains(plain, want) {
			t.Errorf("%q not shown:\n%s", want, plain)
		}
	}
	m = send(t, m, press(tea.KeyTab))
	plain = ansi.Strip(m.render())
	for _, want := range []string{"[x] Apply to all", "o Overwrite all", "s Skip all", "r Rename all", "u Overwrite all older"} {
		if !strings.Contains(plain, want) {
			t.Errorf("%q not shown with the box ticked:\n%s", want, plain)
		}
	}
	// The name offered for a rename is drawn in the field, so it is the safe one.
	m = send(t, m, press(tea.KeyTab)) // Untick, or r renames all
	m = send(t, m, key('r'))
	if c := top(m).(conflictModal); c.input.Value() != "big?]0;evil? (1).txt" {
		t.Fatalf("rename offers %q", c.input.Value())
	}
	if screen := m.render(); strings.Contains(screen, "\x1b]0;") || strings.Contains(screen, "\x07") {
		t.Fatal("a control sequence of the name reached the screen in the rename field")
	}
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, key('s'))
	m = send(t, m, key('s'))
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}
}

// The dialog never takes more than the pane, whatever the terminal, and never panics.
func TestConflictDialogFits(t *testing.T) {
	srcDir, dstDir := conflictDirs(t, map[string]string{"日本語のファイル名がとても長いです.txt": "new", "b": "b"}, map[string]string{"日本語のファイル名がとても長いです.txt": "old", "b": "b"})
	m := startConflicts(t, srcDir, dstDir, false)
	for _, renaming := range []bool{false, true} {
		if renaming {
			m = send(t, m, key('r'))
		}
		for _, size := range [][2]int{{120, 30}, {80, 24}, {50, 20}, {40, 12}, {20, 5}, {20, 3}, {1, 1}} {
			m = send(t, m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			screen := m.render()
			if w, h := lipgloss.Width(screen), lipgloss.Height(screen); w > size[0] || h > size[1] {
				t.Errorf("renaming %v, %dx%d: the screen is %dx%d", renaming, size[0], size[1], w, h)
			}
			width, height := m.activePane().boxSize()
			c := top(m).(conflictModal)
			for i, line := range strings.Split(c.paneView(&m, width, height), "\n") {
				if ansi.StringWidth(line) > width || i >= max(height, 1) {
					t.Errorf("renaming %v, %dx%d: line %d %q is out of the %dx%d box", renaming, size[0], size[1], i, ansi.Strip(line), width, height)
				}
			}
		}
	}
}

// A move across filesystems puts a renamed file and folder under their new names, never
// over what is there, and an overwrite if older checks the destination's time there too.
func TestMoveAcrossRealDevicesRenamedAndOlder(t *testing.T) {
	dst := xdevDir(t)
	src := t.TempDir()
	writeFiles(t, src, "new", "f", "g")
	mkdirs(t, src, "d")
	writeFiles(t, filepath.Join(src, "d"), "inside", "x")
	writeFiles(t, dst, "old", "f", "g")
	mkdirs(t, dst, "d")
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(filepath.Join(dst, "g"), later, later); err != nil {
		t.Fatal(err)
	}
	g := transferItem{file: fileNamed(t, src, "g"), replace: true, dstID: fileNamed(t, dst, "g").ID, ifOlder: true}
	items := []transferItem{renamedItem(fileNamed(t, src, "f"), "f (1)"), renamedItem(fileNamed(t, src, "d"), "d (1)"), g}
	err := transferFiles(context.Background(), items, dst, true, copyOptions{}, noProgress{})
	if lines := errorLines(err); len(lines) != 1 || lines[0] != "g at the destination is no longer older than the source; nothing was overwritten" {
		t.Fatalf("error lines %q", lines)
	}
	equalContents(t, "destination", dirContents(t, dst), map[string]string{"f": "old", "f (1)": "new", "g": "old", "d/": "", "d (1)/": ""})
	equalContents(t, "source", dirContents(t, src), map[string]string{"g": "new"})
	equalContents(t, "renamed folder", dirContents(t, filepath.Join(dst, "d (1)")), map[string]string{"x": "inside"})
}

// guardedConflicts opens the dialog for n conflicting files with a clock the test moves,
// and returns the model, the clock, and the destination.
func guardedConflicts(t *testing.T, n int) (model, *time.Time, string) {
	t.Helper()
	src, dst := map[string]string{}, map[string]string{}
	for i := range n {
		name := string(rune('b' + i))
		src[name], dst[name] = "new", "old"
	}
	srcDir, dstDir := conflictDirs(t, src, dst)
	m := newTestModel(t, srcDir, dstDir)
	now := new(time.Time)
	*now = goldenNow()
	m.keyClock = func() time.Time { return *now }
	for _, f := range m.leftPane.files[1:] {
		m.leftPane.selected[f.Path] = f.ID
	}
	m = send(t, m, alt('c'))
	if _, ok := top(m).(conflictModal); !ok {
		t.Fatalf("no conflict dialog, got %T", top(m))
	}
	return m, now, dstDir
}

// overwritten counts the files of dir overwritten with "new".
func overwritten(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	for _, content := range dirContents(t, dir) {
		if content == "new" {
			n++
		}
	}
	return n
}

// The dialog comes up by itself, once the batch is checked: for surfaceDelay after, no key
// that acts answers it; and after each answer a key counts only keyGap after the one before
// it. Skipping and cancelling act on nothing, and are never held back (see
// TestConflictDialogTakesSafeKeysAtOnce).
func TestConflictDialogIgnoresEarlyKeys(t *testing.T) {
	m, now, dstDir := guardedConflicts(t, 2)
	left := func() int { return len(top(m).(conflictModal).conflicts) }
	for _, k := range []tea.Msg{key('y'), key('o'), key('O'), key('U'), key('r'), press(tea.KeyTab)} {
		*now = now.Add(50 * time.Millisecond) // Still within surfaceDelay at the last one
		m = send(t, m, k)
		if c, ok := top(m).(conflictModal); !ok || len(c.conflicts) != 2 || c.renaming || c.all {
			t.Fatalf("%s within 500 ms was taken: %T", k, top(m))
		}
	}
	*now = now.Add(time.Second)
	m = send(t, m, key('o')) // Now it answers
	if left() != 1 {
		t.Fatal("o did not answer")
	}
	*now = now.Add(100 * time.Millisecond)
	m = send(t, m, key('o')) // Too soon after the answer: a double press
	if left() != 1 {
		t.Fatal("a second o 100 ms after the first answered too")
	}
	*now = now.Add(300 * time.Millisecond)
	m = send(t, m, key('s'))
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}
	if n := overwritten(t, dstDir); n != 1 {
		t.Fatalf("%d files overwritten, want 1", n)
	}
}

// A key held down repeats about every 33 ms, and terminals do not say it repeats: it
// answers at most the first conflict, never the ones after it.
func TestConflictDialogHeldKeyAnswersOnce(t *testing.T) {
	hold := func(m model, now *time.Time, k tea.Msg, presses int) model {
		for range presses {
			m = send(t, m, k)
			*now = now.Add(33 * time.Millisecond)
		}
		return m
	}

	m, now, dstDir := guardedConflicts(t, 4)
	*now = now.Add(time.Second) // The dialog has been there a while
	m = hold(m, now, key('o'), 60)
	if c, ok := top(m).(conflictModal); !ok || len(c.conflicts) != 3 {
		t.Fatalf("held o: %T", top(m))
	}
	if n := overwritten(t, dstDir); n != 0 {
		t.Fatalf("%d files written before the batch was decided", n)
	}
	*now = now.Add(time.Second)
	m = send(t, m, press(tea.KeyEscape))
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}

	// Held since before the dialog came up: it never answers.
	m, now, _ = guardedConflicts(t, 3)
	m = hold(m, now, key('o'), 60)
	if c, ok := top(m).(conflictModal); !ok || len(c.conflicts) != 3 {
		t.Fatalf("held from the start: %T", top(m))
	}

	// With the box ticked, one press answers all of them.
	m, now, _ = guardedConflicts(t, 4)
	*now = now.Add(time.Second)
	m = send(t, m, press(tea.KeyTab))
	*now = now.Add(time.Second)
	m = send(t, m, key('s')) // Skip all
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}

	// Holding o then lifting it: exactly one file is overwritten.
	m, now, dstDir = guardedConflicts(t, 3)
	*now = now.Add(time.Second)
	m = hold(m, now, key('o'), 30)
	*now = now.Add(time.Second)
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, key('s'))
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}
	if n := overwritten(t, dstDir); n != 1 {
		t.Fatalf("held o overwrote %d files, want 1", n)
	}
}

// A dialog that was under another one takes no key for surfaceDelay after that one
// closes: the key that closed it, or the next one meant for it, does not answer this.
func TestConflictDialogGuardsAfterTheDialogOverItCloses(t *testing.T) {
	srcDir, dstDir := conflictDirs(t, map[string]string{"b": "new b"}, map[string]string{"b": "old b"})
	m := cursorTo(t, newTestModel(t, srcDir, dstDir), "b")
	now := goldenNow()
	m.keyClock = func() time.Time { return now }

	next, plan := m.Update(alt('c')) // The batch is still being checked...
	m = send(t, next.(model), alt('n'))
	m = send(t, m, plan()) // ...and comes back under the folder prompt
	now = now.Add(time.Minute)
	m = typeText(t, m, "o")
	m = send(t, m, press(tea.KeyEnter)) // Creates the folder "o"
	if _, ok := top(m).(conflictModal); !ok {
		t.Fatalf("expected the conflict dialog, got %T", top(m))
	}
	m = send(t, m, key('o')) // Typed on for the prompt, which is gone
	m = send(t, m, key('y'))
	if c, ok := top(m).(conflictModal); !ok || len(c.conflicts) != 1 {
		t.Fatalf("a key right after the prompt closed answered the dialog: %+v", top(m))
	}
	now = now.Add(surfaceDelay)
	m = send(t, m, key('o'))
	if top(m) != nil || readFile(t, filepath.Join(dstDir, "b")) != "new b" {
		t.Fatalf("o after the guard: %T open, b is %q", top(m), readFile(t, filepath.Join(dstDir, "b")))
	}
}

// Overwriting all files never merges a folder, and merging all folders never overwrites a
// file: each kind needs its own answer.
func TestConflictAllStopsAtAnotherKind(t *testing.T) {
	srcDir, dstDir := conflictDirs(t,
		map[string]string{"a": "new a", "d/": "", "e/": "", "z": "new z"},
		map[string]string{"a": "old a", "d/": "", "e/": "", "z": "old z"})
	writeFiles(t, filepath.Join(srcDir, "d"), "new", "x")
	writeFiles(t, filepath.Join(srcDir, "e"), "new", "y")
	m := startConflicts(t, srcDir, dstDir, false) // Folders first: d, e, then a, z
	if c := top(m).(conflictModal); c.conflicts[0].Source.Name != "d" {
		t.Fatalf("first conflict %s", c.conflicts[0].Source.Name)
	}
	m = send(t, m, press(tea.KeyTab))
	if screen := ansi.Strip(m.render()); !strings.Contains(screen, "o Merge all folders") {
		t.Fatalf("all-folders label missing:\n%s", screen)
	}
	m = send(t, m, key('o')) // Merges d and e, stops at the file a
	c, ok := top(m).(conflictModal)
	if !ok || c.conflicts[0].Source.Name != "a" || c.all || !strings.Contains(c.note, "Merging folders does not overwrite files") {
		t.Fatalf("merge all went on to a file: %+v", top(m))
	}
	m = send(t, m, press(tea.KeyTab))
	if screen := ansi.Strip(m.render()); !strings.Contains(screen, "o Overwrite all files") {
		t.Fatalf("all-files label missing:\n%s", screen)
	}
	m = send(t, m, key('o'))
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}
	equalContents(t, "destination", dirContents(t, dstDir), map[string]string{"a": "new a", "d/": "", "e/": "", "z": "new z"})

	// Files first: overwrite all stops at the first folder.
	srcDir, dstDir = conflictDirs(t, map[string]string{"a": "new a", "z/": ""}, map[string]string{"a": "old a", "z/": ""})
	plan := planBatch(localFS{}, []file{fileNamed(t, srcDir, "a"), fileNamed(t, srcDir, "z")}, dstDir)
	c = newConflictModal(transferPlannedMsg{plan: plan, src: localFS{}, dst: localFS{}, destPath: dstDir})
	c = c.answer(chooseOverwrite, true)
	if len(c.conflicts) != 1 || c.conflicts[0].Source.Name != "z" || !strings.Contains(c.note, "merged only when you say so") {
		t.Fatalf("overwrite all went on to a folder: %d left, note %q", len(c.conflicts), c.note)
	}
	if items := c.items(); len(items) != 1 || items[0].file.Name != "a" {
		t.Fatalf("items %+v", items)
	}
}

// editingProgress runs edit once, at the nth look at the batch's progress: the second is
// the first chunk of the first file, after the checks before the copy and before the
// replacing rename.
type editingProgress struct {
	noProgress
	n    int
	edit func()
}

func (p *editingProgress) wait(ctx context.Context) error {
	if p.n--; p.n == 0 {
		p.edit()
	}
	return ctx.Err()
}

// A destination to overwrite that is edited in place while its replacement is copied (same
// inode, so the identity alone would pass) is kept: refused as changed, or as no longer
// older for an overwrite if older, by the check right before the replacing rename.
func TestOverwriteRefusesDestinationEditedDuringTheCopy(t *testing.T) {
	for _, tt := range []struct {
		name    string
		ifOlder bool
		newer   bool // The edit leaves the destination newer than the source
		want    error
	}{
		{"overwrite, content edited", false, false, errDestChanged},
		{"if older, content edited, still older", true, false, errDestChanged},
		{"if older, touched newer", true, true, errNotOlder},
	} {
		t.Run(tt.name, func(t *testing.T) {
			srcDir, dstDir := conflictDirs(t, map[string]string{"b": "new b"}, map[string]string{"b": "old b"})
			dst := filepath.Join(dstDir, "b")
			old := fileNamed(t, dstDir, "b")
			it := transferItem{file: fileNamed(t, srcDir, "b"), replace: true, dstID: old.ID, ifOlder: tt.ifOlder}
			prog := &editingProgress{n: 2, edit: func() {
				f, err := os.OpenFile(dst, os.O_WRONLY|os.O_APPEND, 0)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := f.WriteString(" edited"); err != nil {
					t.Fatal(err)
				}
				if err := f.Close(); err != nil {
					t.Fatal(err)
				}
				at := old.ModTime // Kept older...
				if tt.newer {
					at = time.Now().Add(time.Hour) // ...or not
				}
				if err := os.Chtimes(dst, at, at); err != nil {
					t.Fatal(err)
				}
			}}
			err := transferFiles(context.Background(), []transferItem{it}, dstDir, false, copyOptions{}, prog)
			if !errors.Is(err, tt.want) {
				t.Fatalf("got %v, want %v", err, tt.want)
			}
			if got := readFile(t, dst); got != "old b edited" {
				t.Fatalf("the edited destination was overwritten: %q", got)
			}
			if fileNamed(t, dstDir, "b").ID.ino != old.ID.ino {
				t.Fatal("the destination was replaced")
			}
			if entries, _ := os.ReadDir(dstDir); len(entries) != 1 {
				t.Fatalf("left behind: %v", entries)
			}
		})
	}
}

// The same across filesystems, where a move copies: the check right before the rename
// keeps an edited destination and the source.
func TestMoveAcrossRealDevicesRefusesEditedDestination(t *testing.T) {
	dstDir := xdevDir(t)
	srcDir := t.TempDir()
	writeFiles(t, srcDir, "new", "b")
	writeFiles(t, dstDir, "old", "b")
	past := time.Now().Add(-time.Hour)
	if err := os.Chtimes(filepath.Join(dstDir, "b"), past, past); err != nil {
		t.Fatal(err)
	}
	old := fileNamed(t, dstDir, "b")
	it := transferItem{file: fileNamed(t, srcDir, "b"), replace: true, dstID: old.ID, ifOlder: true}
	prog := &editingProgress{n: 2, edit: func() {
		later := time.Now().Add(time.Hour)
		if err := os.Chtimes(filepath.Join(dstDir, "b"), later, later); err != nil {
			t.Fatal(err)
		}
	}}
	err := transferFiles(context.Background(), []transferItem{it}, dstDir, true, copyOptions{}, prog)
	if !errors.Is(err, errNotOlder) {
		t.Fatalf("got %v", err)
	}
	if readFile(t, filepath.Join(dstDir, "b")) != "old" || readFile(t, filepath.Join(srcDir, "b")) != "new" {
		t.Fatal("the destination was replaced or the source removed")
	}
}

// The rename field takes no key while the guard holds: a key typed right as the dialog
// comes up neither opens it nor types into it.
func TestConflictRenameFieldWithTheGuard(t *testing.T) {
	m, now, dstDir := guardedConflicts(t, 1)
	m = send(t, m, key('r'))
	if top(m).(conflictModal).renaming {
		t.Fatal("r within 500 ms opened the rename field")
	}
	*now = now.Add(time.Second)
	m = send(t, m, key('r'))
	*now = now.Add(10 * time.Millisecond) // Typing fast in the field is fine
	m = send(t, m, key('x'))
	*now = now.Add(10 * time.Millisecond)
	m = send(t, m, press(tea.KeyEnter))
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}
	equalContents(t, "destination", dirContents(t, dstDir), map[string]string{"b": "old", "b (1)x": "new"})
}

// A folder renamed in the dialog whose new name appeared meanwhile is refused, and what
// appeared kept, for a copy and a move.
func TestRenamedDirectoryNameAppeared(t *testing.T) {
	for _, move := range []bool{false, true} {
		srcDir, dstDir := conflictDirs(t, map[string]string{"d/": ""}, map[string]string{"d/": ""})
		writeFiles(t, filepath.Join(srcDir, "d"), "inside", "x")
		m := startConflicts(t, srcDir, dstDir, move)
		m = send(t, m, key('r'))
		if c := top(m).(conflictModal); c.input.Value() != "d (1)" {
			t.Fatalf("offered %q", c.input.Value())
		}
		mkdirs(t, dstDir, "d (1)") // Another program makes it meanwhile
		writeFiles(t, filepath.Join(dstDir, "d (1)"), "theirs", "x")
		m = send(t, m, press(tea.KeyEnter))
		if top(m) != nil {
			t.Fatalf("%T still open", top(m))
		}
		if len(m.errLog) == 0 || !strings.Contains(m.errLog[len(m.errLog)-1].text, "d (as d (1)) appeared at the destination") {
			t.Fatalf("move %v: log %+v", move, m.errLog)
		}
		equalContents(t, "theirs", dirContents(t, filepath.Join(dstDir, "d (1)")), map[string]string{"x": "theirs"})
		equalContents(t, "source", dirContents(t, filepath.Join(srcDir, "d")), map[string]string{"x": "inside"})
	}
}

// A name offered for a rename is the file's own, numbered, when it can be shown, and
// otherwise made safe, with a note saying so.
func TestConflictRenameNote(t *testing.T) {
	srcDir, dstDir := conflictDirs(t, map[string]string{"a\tb": "new", "c": "new"}, map[string]string{"a\tb": "old", "c": "old"})
	m := startConflicts(t, srcDir, dstDir, false)
	m = send(t, m, key('r'))
	c := top(m).(conflictModal)
	if c.input.Value() != "a→b (1)" || !strings.Contains(ansi.Strip(m.render()), "cannot be shown were") {
		t.Fatalf("offered %q, note %q", c.input.Value(), c.renameNote)
	}
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, key('s'))
	m = send(t, m, key('r'))
	if c = top(m).(conflictModal); c.input.Value() != "c (1)" || c.renameNote != "" {
		t.Fatalf("offered %q, note %q", c.input.Value(), c.renameNote)
	}
}

// Typing on at a steady pace as the dialog appears never answers it: every key within the
// quiet spell starts it over. The first key after a pause of surfaceDelay answers.
func TestConflictDialogWaitsForAQuietSpell(t *testing.T) {
	m, now, dstDir := guardedConflicts(t, 3)
	left := func() int { return len(top(m).(conflictModal).conflicts) }
	start := *now
	for _, at := range []time.Duration{300, 600, 900, 1200} { // The auditor's repro
		*now = start.Add(at * time.Millisecond)
		m = send(t, m, key('o'))
		if left() != 3 {
			t.Fatalf("o at %d ms answered", at)
		}
	}
	*now = now.Add(surfaceDelay - time.Millisecond) // Not quite a pause
	m = send(t, m, key('o'))
	if left() != 3 {
		t.Fatal("o 499 ms after the last key answered")
	}
	*now = now.Add(surfaceDelay)
	m = send(t, m, key('o'))
	if left() != 2 {
		t.Fatal("o after a pause of 500 ms did not answer")
	}
	if n := overwritten(t, dstDir); n != 0 {
		t.Fatalf("%d files written before the batch was decided", n)
	}
}

// A refused key starts the wait for a quiet spell again: an answer that stops short, and a
// name the rename field cannot take.
func TestConflictDialogRearmsAfterARefusal(t *testing.T) {
	srcDir, dstDir := conflictDirs(t,
		map[string]string{"a": "new a", "notes": "a file", "z": "new z"},
		map[string]string{"a": "old a", "notes/": "", "z": "old z"})
	m := newTestModel(t, srcDir, dstDir)
	now := goldenNow()
	m.keyClock = func() time.Time { return now }
	for _, f := range m.leftPane.files[1:] {
		m.leftPane.selected[f.Path] = f.ID
	}
	m = send(t, m, alt('c'))
	conflictsLeft := func() int { return len(top(m).(conflictModal).conflicts) }

	now = now.Add(time.Second)
	m = send(t, m, press(tea.KeyTab))
	now = now.Add(300 * time.Millisecond)
	m = send(t, m, key('o')) // Overwrites a, stops at the clash notes
	if conflictsLeft() != 2 {
		t.Fatalf("%d conflicts left", conflictsLeft())
	}
	now = now.Add(300 * time.Millisecond)
	m = send(t, m, key('r')) // Typed on: not an answer to notes yet
	if conflictsLeft() != 2 || top(m).(conflictModal).renaming {
		t.Fatal("a key right after the note answered")
	}
	now = now.Add(time.Second)
	m = send(t, m, key('r')) // Rename notes
	if !top(m).(conflictModal).renaming {
		t.Fatal("r after a pause did not open the field")
	}
	now = now.Add(300 * time.Millisecond)
	m = send(t, m, tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
	now = now.Add(300 * time.Millisecond)
	m = send(t, m, tea.PasteMsg{Content: "z"})
	now = now.Add(300 * time.Millisecond)
	m = send(t, m, press(tea.KeyEnter)) // z exists: refused
	if c := top(m).(conflictModal); c.err == "" {
		t.Fatal("z was not refused")
	}
	now = now.Add(300 * time.Millisecond)
	m = send(t, m, key('q')) // Typed on: ignored, the field stays as it is
	if c := top(m).(conflictModal); !c.renaming || c.input.Value() != "z" {
		t.Fatal("a key right after the refusal was taken")
	}
	now = now.Add(time.Second)
	m = send(t, m, press(tea.KeyEscape))
	if c := top(m).(conflictModal); c.renaming || conflictsLeft() != 2 {
		t.Fatal("Esc after a pause did not go back to the choices")
	}
	now = now.Add(time.Second)
	m = send(t, m, press(tea.KeyEscape))
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}
	equalContents(t, "destination", dirContents(t, dstDir), map[string]string{"a": "old a", "notes/": "", "z": "old z"})
}

// Esc and the skip keys change nothing on disk, so the guard never holds them back: a
// "no" pressed right after a stray key always counts.
func TestConflictDialogTakesSafeKeysAtOnce(t *testing.T) {
	t.Run("esc", func(t *testing.T) {
		m, now, dstDir := guardedConflicts(t, 2)
		m = send(t, m, key('x')) // Stray, within the quiet spell
		*now = now.Add(50 * time.Millisecond)
		m = send(t, m, press(tea.KeyEscape))
		if top(m) != nil || overwritten(t, dstDir) != 0 {
			t.Fatalf("%T open, %d overwritten", top(m), overwritten(t, dstDir))
		}
	})
	t.Run("skip", func(t *testing.T) {
		m, now, dstDir := guardedConflicts(t, 2)
		m = send(t, m, key('x'))
		*now = now.Add(50 * time.Millisecond)
		m = send(t, m, key('s'))
		if c, ok := top(m).(conflictModal); !ok || len(c.conflicts) != 1 {
			t.Fatalf("s not taken: %#v", top(m))
		}
		m = send(t, m, key('o')) // Acting, too soon: held back
		if c, ok := top(m).(conflictModal); !ok || len(c.conflicts) != 1 || overwritten(t, dstDir) != 0 {
			t.Fatalf("o taken at once: %#v", top(m))
		}
	})
	for k, choice := range conflictKeys {
		if (choice == chooseSkip) != slices.Contains(conflictSkipKeys, k) {
			t.Errorf("%s: skip keys out of step with conflictKeys", k)
		}
	}
}
