package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

var compareKey = tea.KeyPressMsg{Code: tea.KeyF2, Mod: tea.ModShift}

// picks writes the names of a compareListings result with their reasons, sorted:
// "a:newer b:only".
func picks(p map[string]compareReason) string {
	words := map[compareReason]string{compareOnly: "only", compareNewer: "newer", compareDiffers: "differs"}
	var s []string
	for name, r := range p {
		s = append(s, name+":"+words[r])
	}
	slices.Sort(s)
	return strings.Join(s, " ")
}

func TestCompareListings(t *testing.T) {
	t0 := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	f := func(name string, size int64, at time.Duration) file {
		return file{Name: name, Path: "/x/" + name, Size: size, ModTime: t0.Add(at)}
	}
	dir := func(name string, at time.Duration) file {
		return file{Name: name, Path: "/x/" + name, IsDir: true, ModTime: t0.Add(at)}
	}
	parent := file{Name: "..", Path: "/", IsDir: true, IsParent: true}
	left := []file{
		parent,
		f("only-left", 1, 0),
		f("newer-left", 5, time.Minute),
		f("newer-right", 5, 0),
		f("equal", 7, 0),
		f("within", 7, 1500*time.Millisecond),        // FAT rounded it
		f("edge", 7, 2*time.Second),                  // Exactly the tolerance
		f("past", 7, 2*time.Second+time.Millisecond), // Just past it
		f("size", 3, time.Second),                    // Sizes differ, times within the tolerance
		f("bigger-older", 900, 0),                    // The time decides, not the size
		dir("both-dirs", time.Hour),                  // Times of folders do not count
		dir("dir-left", 0),
		dir("kind", 0),
		f("twice", 1, 0), f("twice", 1, 0), // The trash may list a name twice
	}
	right := []file{
		parent,
		f("only-right", 1, 0),
		f("newer-left", 5, 0),
		f("newer-right", 5, time.Hour),
		f("equal", 7, 0),
		f("within", 7, 0),
		f("edge", 7, 0),
		f("past", 7, 0),
		f("size", 4, 0),
		f("bigger-older", 10, time.Minute),
		dir("both-dirs", 0),
		dir("dir-right", 0),
		f("kind", 0, 0),
		f("twice", 1, 0),
		f("dup-right", 1, 0), f("dup-right", 2, 0), // Only on the right, twice
	}
	l, r, hour := compareListings(left, right)
	if got, want := picks(l), "dir-left:only kind:differs newer-left:newer only-left:only past:newer size:differs twice:differs"; got != want {
		t.Errorf("left picks\n %s\nwant\n %s", got, want)
	}
	if got, want := picks(r), "bigger-older:newer dir-right:only dup-right:only kind:differs newer-right:newer only-right:only size:differs twice:differs"; got != want {
		t.Errorf("right picks\n %s\nwant\n %s", got, want)
	}
	if hour {
		t.Error("newer files a minute apart taken for a DST shift")
	}

	// The same listing on both sides, or two empty ones: nothing to select.
	if l, r, _ := compareListings(left[:10], left[:10]); len(l)+len(r) != 0 {
		t.Errorf("a listing against itself: %s / %s", picks(l), picks(r))
	}
	if l, r, _ := compareListings(nil, []file{parent}); len(l)+len(r) != 0 {
		t.Errorf(".. compared: %s / %s", picks(l), picks(r))
	}
}

// Newer files that are all of one size and an hour apart are the mark of a FAT drive
// across a daylight saving change; one that is not, or of another size, is not.
func TestCompareSpotsAnHourShift(t *testing.T) {
	t0 := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	f := func(name string, size int64, at time.Duration) file {
		return file{Name: name, Path: "/x/" + name, Size: size, ModTime: t0.Add(at)}
	}
	shifted := []file{f("a", 1, time.Hour), f("b", 2, time.Hour+time.Second), f("c", 3, -time.Hour+2*time.Second), f("same", 4, 0)}
	base := []file{f("a", 1, 0), f("b", 2, 0), f("c", 3, 0), f("same", 4, 0), f("only", 5, 0)}
	if _, _, hour := compareListings(shifted, base); !hour {
		t.Error("files all an hour apart not noticed")
	}
	for name, other := range map[string]file{
		"a newer by an hour and a minute": f("a", 1, time.Hour+time.Minute),
		"a newer by an hour, bigger":      f("a", 9, time.Hour),
	} {
		odd := append([]file{other}, shifted[1:]...)
		if _, _, hour := compareListings(odd, base); hour {
			t.Errorf("%s: taken for a DST shift", name)
		}
	}
	if _, _, hour := compareListings(base, base); hour {
		t.Error("no newer files taken for a DST shift")
	}

	// It is added to the notice.
	left, right := t.TempDir(), t.TempDir()
	writeFiles(t, left, "x", "a")
	writeFiles(t, right, "x", "a")
	touchAt(t, left, "a", t0.Add(time.Hour))
	touchAt(t, right, "a", t0)
	m := sendKeepingNotice(t, newTestModel(t, left, right), compareKey)
	if want := "Left: 1 newer · Right: nothing" + hourNote; m.notice != want {
		t.Errorf("notice %q, want %q", m.notice, want)
	}
}

func TestCompareNote(t *testing.T) {
	filter := map[hideCause]bool{hiddenByFilter: true}
	dots := map[hideCause]bool{hiddenDotfile: true}
	for _, c := range []struct {
		left, right compareCount
		want        string
	}{
		{compareCount{}, compareCount{}, "No differences (folders compared by name only)"},
		{compareCount{newer: 3, only: 2}, compareCount{newer: 1, only: 4}, "Left: 3 newer, 2 only here · Right: 1 newer, 4 only here"},
		{compareCount{differs: 1}, compareCount{differs: 1}, "Left: 1 different · Right: 1 different"},
		{compareCount{only: 1}, compareCount{}, "Left: 1 only here · Right: nothing"},
		{compareCount{hidden: 1, causes: dots}, compareCount{}, "No differences shown · not selected: 1 different entry hidden as hidden files"},
		{compareCount{newer: 1, hidden: 1, causes: dots}, compareCount{hidden: 2, causes: filter},
			"Left: 1 newer · Right: nothing · not selected: 3 different entries hidden by the filter and as hidden files"},
	} {
		if got := compareNote(c.left, c.right); got != c.want {
			t.Errorf("compareNote(%+v, %+v)\n = %q\nwant %q", c.left, c.right, got, c.want)
		}
	}
}

// touchAt sets the modification time of name in dir to at.
func touchAt(t *testing.T, dir, name string, at time.Time) {
	t.Helper()
	if err := os.Chtimes(filepath.Join(dir, name), at, at); err != nil {
		t.Fatal(err)
	}
}

// compareFixture makes two directories that differ in every way Compare tells, and returns a
// model on them, the left pane active.
func compareFixture(t *testing.T) (left, right string, m model) {
	t.Helper()
	left, right = t.TempDir(), t.TempDir()
	old := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	writeFiles(t, left, "x", "only-left", "same", "fat", "newer-left", "newer-right")
	writeFiles(t, right, "x", "only-right", "same", "fat", "newer-left", "newer-right")
	writeFiles(t, right, "xyz", "size")
	writeFiles(t, left, "x", "size")
	mkdirs(t, left, "both/inner-left", "dir-left")
	mkdirs(t, right, "both", "dir-right")
	for _, d := range []string{left, right} {
		for _, n := range []string{"same", "fat", "newer-left", "newer-right", "size", "only-left", "only-right"} {
			if _, err := os.Lstat(filepath.Join(d, n)); err == nil {
				touchAt(t, d, n, old)
			}
		}
	}
	touchAt(t, left, "fat", old.Add(time.Second)) // As a FAT drive gives it back
	touchAt(t, left, "newer-left", old.Add(time.Minute))
	touchAt(t, right, "newer-right", old.Add(time.Minute))
	return left, right, newTestModel(t, left, right)
}

func TestShiftF2SelectsWhatDiffersOnBothSides(t *testing.T) {
	_, _, m := compareFixture(t)
	// Selections from before are dropped, on both sides.
	m.leftPane.mark(true, func(f file) bool { return f.Name == "same" })
	m.rightPane.mark(true, func(f file) bool { return f.Name == "both" })

	m = sendKeepingNotice(t, m, compareKey)
	if got, want := selectedNames(m.leftPane), "dir-left newer-left only-left size"; got != want {
		t.Errorf("left selected %q, want %q", got, want)
	}
	if got, want := selectedNames(m.rightPane), "dir-right newer-right only-right size"; got != want {
		t.Errorf("right selected %q, want %q", got, want)
	}
	if want := "Left: 1 newer, 1 different, 2 only here · Right: 1 newer, 1 different, 2 only here"; m.notice != want {
		t.Errorf("notice %q, want %q", m.notice, want)
	}
	for _, p := range m.panes() {
		for path, id := range p.selected {
			i := slices.IndexFunc(p.files, func(f file) bool { return f.Path == path })
			if i < 0 || !id.known() || !id.same(p.files[i].ID) {
				t.Errorf("%s selected without its identity", path)
			}
		}
	}
	if len(m.errLog) != 0 {
		t.Errorf("log %v", m.errLog)
	}

	// From the right pane it does the same: it compares both panes, not the active one
	// against the other.
	m = send(t, m, press(tea.KeyTab))
	m = sendKeepingNotice(t, m, compareKey)
	if got := selectedNames(m.leftPane) + " | " + selectedNames(m.rightPane); got != "dir-left newer-left only-left size | dir-right newer-right only-right size" {
		t.Errorf("from the right pane: %q", got)
	}
}

func TestCompareSameDirectories(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	at := time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)
	for _, d := range []string{left, right} {
		writeFiles(t, d, "x", "a", "b")
		mkdirs(t, d, "sub")
		touchAt(t, d, "a", at)
		touchAt(t, d, "b", at)
	}
	m := newTestModel(t, left, right)
	m.leftPane.mark(true, func(f file) bool { return f.Name == "a" })
	m = sendKeepingNotice(t, m, compareKey)
	if m.notice != "No differences (folders compared by name only)" || len(m.leftPane.selected)+len(m.rightPane.selected) != 0 {
		t.Errorf("notice %q, selected %q / %q", m.notice, selectedNames(m.leftPane), selectedNames(m.rightPane))
	}

	// One directory in both panes, also through a symlink: nothing to compare, and the
	// selections stay.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(left, link); err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{left, link} {
		m := newTestModel(t, left, other)
		m.rightPane.mark(true, func(f file) bool { return f.Name == "b" })
		m = sendKeepingNotice(t, m, compareKey)
		if m.notice != "Both panes show the same directory" || selectedNames(m.leftPane) != "" || selectedNames(m.rightPane) != "b" {
			t.Errorf("%s: notice %q, selected %q / %q", other, m.notice, selectedNames(m.leftPane), selectedNames(m.rightPane))
		}
	}
}

// A symlink is compared as what it leads to, as the pane lists it: a link to a folder
// against a folder is the same.
func TestCompareSymlinks(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	mkdirs(t, left, "real")
	mkdirs(t, right, "d")
	if err := os.Symlink(filepath.Join(left, "real"), filepath.Join(left, "d")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(left, "gone"), filepath.Join(right, "broken")); err != nil {
		t.Fatal(err)
	}
	m := sendKeepingNotice(t, newTestModel(t, left, right), compareKey)
	if got := selectedNames(m.leftPane) + " | " + selectedNames(m.rightPane); got != "real | broken" {
		t.Errorf("selected %q", got)
	}
}

// Entries the panes hide (the filter, hidden files) are never selected, but the notice
// counts them.
func TestCompareLeavesHiddenEntriesAlone(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeFiles(t, left, "x", ".dot", "a.go", "b.txt")
	writeFiles(t, right, "x", "c.txt")
	m := newTestModel(t, left, right)
	m = send(t, m, alt('.')) // The left pane hides .dot
	m = send(t, m, press(tea.KeyTab))
	m.rightPane.filter.SetValue("*.go") // The right pane shows no .txt
	m.rightPane.arrange()
	m = send(t, m, press(tea.KeyTab))

	m = sendKeepingNotice(t, m, compareKey)
	if got := selectedNames(m.leftPane) + " | " + selectedNames(m.rightPane); got != "a.go b.txt | " {
		t.Errorf("selected %q", got)
	}
	want := "Left: 2 only here · Right: nothing · not selected: 2 different entries hidden by the filter and as hidden files"
	if m.notice != want {
		t.Errorf("notice %q\nwant   %q", m.notice, want)
	}

	// Shown again, they are still not selected.
	m = send(t, m, alt('.'))
	if got := selectedNames(m.leftPane); got != "a.go b.txt" {
		t.Errorf("after showing hidden files: %q", got)
	}
}

func TestCompareRefusesOtherSources(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	m := newTestModel(t, dir, t.TempDir())
	m = load(t, m, false, &memSource{files: map[string]string{"/docs/a": "x", "/docs/b": "y"}}, "/docs")
	m.leftPane.mark(true, func(f file) bool { return f.Name == "b" })

	m = send(t, m, compareKey)
	assertLog(t, m, "Compare works on the local filesystem only")
	if got := selectedNames(m.leftPane); got != "b" {
		t.Errorf("the refused compare changed the selection to %q", got)
	}
}

// The trash lists local paths: it can be compared, read only. It may hold two items of
// one name, which cannot be paired: both are selected.
func TestCompareTheTrash(t *testing.T) {
	_, dir, other, m := trashBrowser(t, "gone.txt", "dup")
	writeFiles(t, dir, "y", "dup")
	trashed(t, dir, "dup")
	writeFiles(t, other, "x", "kept")
	m = send(t, m, ctrlR) // Both items called dup (the second kept in the trash as dup.2)
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, ctrlR)
	m = send(t, m, press(tea.KeyTab))

	m = sendKeepingNotice(t, m, compareKey)
	if got := selectedNames(m.leftPane) + " | " + selectedNames(m.rightPane); got != "dup dup.2 gone.txt | kept" || len(m.errLog) != 0 {
		t.Errorf("selected %q, log %v", got, m.errLog)
	}
	if want := "Left: 3 only here · Right: 1 only here"; m.notice != want {
		t.Errorf("notice %q, want %q", m.notice, want)
	}

	// With dup on the other side too, all three differ.
	writeFiles(t, other, "x", "dup")
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, ctrlR)
	m = sendKeepingNotice(t, m, compareKey)
	if got := selectedNames(m.leftPane) + " | " + selectedNames(m.rightPane); got != "dup dup.2 gone.txt | dup kept" {
		t.Errorf("selected %q", got)
	}

	// The trash in both panes is one directory.
	m = load(t, m, true, m.leftPane.source, m.leftPane.path)
	m = sendKeepingNotice(t, m, compareKey)
	if m.notice != "Both panes show the same directory" || selectedNames(m.leftPane) != "dup dup.2 gone.txt" || len(m.errLog) != 0 {
		t.Errorf("trash against trash: notice %q, selected %q, log %v", m.notice, selectedNames(m.leftPane), m.errLog)
	}
}

var ctrlR = tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl}

// While a pane waits for a listing, or has none yet, Compare waits too, rather than
// compare the old one or an empty one; the selections stay.
func TestCompareWaitsForAListing(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeFiles(t, left, "x", "a", "b")
	writeFiles(t, right, "x", "b")
	check := func(what string, m model) {
		t.Helper()
		m.leftPane.selected = map[string]fileID{filepath.Join(left, "b"): {}}
		m = sendKeepingNotice(t, m, compareKey)
		if !strings.Contains(m.notice, "still being read") || selectedNames(m.leftPane) != "b" || len(m.rightPane.selected) != 0 {
			t.Errorf("%s: notice %q, selected %q / %q", what, m.notice, selectedNames(m.leftPane), selectedNames(m.rightPane))
		}
	}
	for _, onRight := range []bool{false, true} {
		m := newTestModel(t, left, right)
		p := &m.leftPane
		if onRight {
			p = &m.rightPane
		}
		p.reloadCmd("") // Asked for, never answered
		check(fmt.Sprintf("pending, right %v", onRight), m)
	}
	// Before the first listing (Init's are not numbered, so nothing is pending).
	m := newModel(left, right)
	m.keyClock = steppingClock()
	m = send(t, m, tea.WindowSizeMsg{Width: 84, Height: 28})
	check("before the first listing", m)
}

// partialSource is the local filesystem, local-backed, with a listing that always misses
// an entry, as a directory with an unreadable entry gives.
type partialSource struct{}

var _ localBacked = partialSource{}

func (partialSource) List(dir string) ([]file, error) {
	files, err := readDirectory(dir)
	return files, errors.Join(err, errors.New("an entry could not be read"))
}
func (partialSource) Parent(dir string) (string, bool)        { return localFS{}.Parent(dir) }
func (partialSource) Open(path string) (io.ReadCloser, error) { return localFS{}.Open(path) }
func (partialSource) localBacked()                            {}

// A listing that missed entries would show them as only on the other side: Compare refuses,
// the selections stay.
func TestCompareRefusesAnIncompleteListing(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	writeFiles(t, left, "x", "a", "b")
	writeFiles(t, right, "x", "b")
	refused := func(what string, m model, dir string) {
		t.Helper()
		m.leftPane.selected = map[string]fileID{filepath.Join(left, "b"): {}}
		m = send(t, m, compareKey)
		assertLog(t, m, "Compare: "+dir+" could not be read in full (see the log); reload it with Ctrl+R and compare again")
		if selectedNames(m.leftPane) != "b" || len(m.rightPane.selected) != 0 {
			t.Errorf("%s: selected %q / %q", what, selectedNames(m.leftPane), selectedNames(m.rightPane))
		}
	}
	refused("partial", load(t, newTestModel(t, left, left), true, partialSource{}, right), right)

	if os.Geteuid() != 0 { // Root reads it anyway
		locked := filepath.Join(t.TempDir(), "locked")
		mkdirs(t, filepath.Dir(locked), "locked")
		writeFiles(t, locked, "x", "b")
		if err := os.Chmod(locked, 0); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
		refused("unreadable", newTestModel(t, left, locked), locked)
	}

	// Read in full again, it compares.
	m := load(t, newTestModel(t, left, left), true, localFS{}, right)
	m = sendKeepingNotice(t, m, compareKey)
	if got := selectedNames(m.leftPane); got != "a" {
		t.Errorf("after a full listing: selected %q, notice %q", got, m.notice)
	}
}

// complete is about the directory's entries only: a failed free-space check or a climb up
// from a directory that is gone do not make a listing incomplete; an entry missed does.
func TestListingCompleteness(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	old := diskFree
	diskFree = func(string) (int64, error) { return 0, errors.New("statfs broke") }
	t.Cleanup(func() { diskFree = old })
	p := newPane(0, localFS{}, dir)

	msg := p.listCmd(1, localFS{}, dir, "", false)().(directoryLoadedMsg)
	if !msg.complete || msg.err == nil {
		t.Errorf("free space failed: complete %v, err %v", msg.complete, msg.err)
	}
	msg = p.listCmd(1, localFS{}, filepath.Join(dir, "gone"), "", true)().(directoryLoadedMsg)
	if !msg.complete || msg.path != dir {
		t.Errorf("climbed: complete %v, path %s, err %v", msg.complete, msg.path, msg.err)
	}
	mem := &memSource{files: map[string]string{"/docs/a": "x"}}
	msg = p.listCmd(1, failingList{mem}, "/docs", "", false)().(directoryLoadedMsg)
	if msg.complete || !msg.listed {
		t.Errorf("entries missed: complete %v, listed %v", msg.complete, msg.listed)
	}
}

// failingList lists its source's entries, and an error for one it missed.
type failingList struct{ *memSource }

func (s failingList) List(dir string) ([]file, error) {
	files, _ := s.memSource.List(dir)
	return files, errors.New("an entry could not be read")
}

func TestCompareKeyFromTheConfig(t *testing.T) {
	_, actions, err := loadConfig(writeConfig(t, "[keys]\ncompare = [\"alt+k\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.setActions(actions)
	if got := m.keymap["alt+k"].name; got != "compare" {
		t.Errorf("alt+k runs %q", got)
	}
	if _, ok := m.keymap["shift+f2"]; ok {
		t.Error("shift+f2 still runs compare")
	}
	if got := m.keyOf("compare"); got != "alt+k" {
		t.Errorf("compare's key is %q", got)
	}
}
