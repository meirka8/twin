package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/exp/golden"
	"golang.org/x/sys/unix"
)

// writeSized writes a file of n bytes at dir/name, making its folders.
func writeSized(t *testing.T, dir, name string, n int) {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
}

// walkSize counts dir to the end, as one slice.
func walkSize(t *testing.T, dir string) *sizeWalk {
	t.Helper()
	w, err := openSizeWalk(dir, localID(dir, false))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(w.close)
	if !w.step(context.Background(), time.Hour) {
		t.Fatal("the walk did not end")
	}
	if len(w.stack) != 0 {
		t.Fatalf("%d folders left open", len(w.stack))
	}
	return w
}

func TestSizeWalkCountsATree(t *testing.T) {
	dir := t.TempDir()
	writeSized(t, dir, "a", 100)
	writeSized(t, dir, "sub/b", 2000)
	writeSized(t, dir, "sub/deeper/c", 30)
	mkdirs(t, dir, "empty")
	w := walkSize(t, dir)
	if w.bytes != 2130 || w.partial || w.over || w.unreadable != 0 {
		t.Fatalf("got %d bytes (partial %v, over %v, unreadable %d), want 2130 exactly", w.bytes, w.partial, w.over, w.unreadable)
	}
}

func TestSizeWalkCountsHardLinksOnce(t *testing.T) {
	dir := t.TempDir()
	writeSized(t, dir, "a", 1000)
	mkdirs(t, dir, "sub")
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, "sub", "a-again")); err != nil {
		t.Fatal(err)
	}
	if w := walkSize(t, dir); w.bytes != 1000 || w.over {
		t.Fatalf("got %d bytes (over %v), want the file once: 1000", w.bytes, w.over)
	}

	// Past the cap, every link counts, and the size says it may count one twice.
	old := maxHardLinks
	maxHardLinks = 0
	t.Cleanup(func() { maxHardLinks = old })
	if w := walkSize(t, dir); w.bytes != 2000 || !w.over || w.partial {
		t.Fatalf("past the cap: got %d bytes (over %v, partial %v), want 2000, over", w.bytes, w.over, w.partial)
	}
}

func TestSizeWalkDoesNotFollowSymlinks(t *testing.T) {
	outside := t.TempDir()
	writeSized(t, outside, "big", 1<<20)
	dir := t.TempDir()
	writeSized(t, dir, "small", 10)
	for _, link := range []string{"to-file", "to-dir"} {
		target := filepath.Join(outside, "big")
		if link == "to-dir" {
			target = outside
		}
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	want := int64(10 + len(filepath.Join(outside, "big")) + len(outside)) // The links' own sizes
	if w := walkSize(t, dir); w.bytes != want || w.partial {
		t.Fatalf("got %d bytes (partial %v), want %d: the links themselves, never their targets", w.bytes, w.partial, want)
	}

	// A folder that is a symlink by the time its walk starts is not counted.
	if _, err := openSizeWalk(filepath.Join(dir, "to-dir"), fileID{}); err == nil {
		t.Fatal("a walk started through a symlink")
	}
}

func TestSizeWalkRefusesAnotherFolder(t *testing.T) {
	base := t.TempDir()
	mkdirs(t, base, "d", "other")
	id := localID(filepath.Join(base, "other"), false)
	if _, err := openSizeWalk(filepath.Join(base, "d"), id); err == nil || !strings.Contains(err.Error(), "another folder") {
		t.Fatalf("a folder that is not the one listed was counted: %v", err)
	}
}

func TestSizeWalkStaysOnOneFilesystem(t *testing.T) {
	dir := t.TempDir()
	writeSized(t, dir, "a", 10)
	writeSized(t, dir, "mnt/huge", 5000)
	fakeMountPoints(t, filepath.Join(dir, "mnt"))
	if w := walkSize(t, dir); w.bytes != 10 || !w.partial || w.unreadable != 0 {
		t.Fatalf("got %d bytes (partial %v, unreadable %d), want 10, partial, nothing unreadable", w.bytes, w.partial, w.unreadable)
	}

	// The folder counted may be a mount point itself: it is counted from its own filesystem.
	if w := walkSize(t, filepath.Join(dir, "mnt")); w.bytes != 5000 || w.partial {
		t.Fatalf("a mount point: got %d bytes (partial %v), want 5000", w.bytes, w.partial)
	}
}

// skipAsRoot skips a test of a permission that root does not have to ask for.
func skipAsRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root reads unreadable folders")
	}
}

// unreadable makes the folder path unreadable until the test ends.
func unreadable(t *testing.T, path string) {
	t.Helper()
	if err := os.Chmod(path, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(path, 0o755) })
}

func TestSizeWalkCountsWhatItCanRead(t *testing.T) {
	skipAsRoot(t)
	dir := t.TempDir()
	writeSized(t, dir, "a", 10)
	writeSized(t, dir, "locked/secret", 5000)
	writeSized(t, dir, "open/b", 20)
	unreadable(t, filepath.Join(dir, "locked"))
	w := walkSize(t, dir)
	if w.bytes != 30 || !w.partial || w.unreadable != 1 || w.firstErr == nil {
		t.Fatalf("got %d bytes (partial %v, unreadable %d, %v), want 30 and the locked folder reported", w.bytes, w.partial, w.unreadable, w.firstErr)
	}
}

func TestSizeWalkStopsOnCancel(t *testing.T) {
	dir := t.TempDir()
	for i := range 200 {
		writeSized(t, dir, filepath.Join("d", string(rune('a'+i%26))+strings.Repeat("x", i/26)), 1)
	}
	w, err := openSizeWalk(dir, fileID{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if w.step(ctx, time.Hour) {
		t.Fatal("a cancelled walk went on to the end")
	}
	if w.bytes >= 200 {
		t.Fatalf("a cancelled walk counted %d bytes", w.bytes)
	}
}

func TestFormatSize3(t *testing.T) {
	for n, want := range map[int64]string{
		0: "0", 999: "999", 1000: "1K", 1536: "2K", 99 << 10: "99K", 512 << 20: ".5G",
		1023 << 20: "1G", 5 << 30: "5G", 150 << 30: ".1T",
	} {
		if got, _ := formatSize3(n); got != want {
			t.Errorf("formatSize3(%d) = %q, want %q", n, got, want)
		}
	}
}

// sizeOf is what the left pane of m knows of the size of its entry name.
func sizeOf(m model, dir, name string) (dirSize, bool) {
	ds, ok := m.leftPane.sizing.sizes[filepath.Join(dir, name)]
	return ds, ok
}

// sizeTree is a folder with two folders of known sizes, a file and a symlink to a folder.
func sizeTree(t *testing.T) string {
	dir := t.TempDir()
	writeSized(t, dir, "alpha/a", 3000)
	writeSized(t, dir, "alpha/x/b", 1000)
	writeSized(t, dir, "beta/c", 50)
	writeSized(t, dir, "file", 7)
	if err := os.Symlink(filepath.Join(dir, "alpha"), filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	return dir
}

var space = tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}

var insert = press(tea.KeyInsert)

func TestSpaceSizesAFolderAndSelectsNothing(t *testing.T) {
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = cursorTo(t, m, "alpha")
	m = send(t, m, space)
	if len(m.leftPane.selected) != 0 {
		t.Fatalf("Space selected %v", m.leftPane.selected)
	}
	if f, _ := m.leftPane.cursorFile(); f.Name != "alpha" {
		t.Fatalf("cursor on %s, want it to stay on alpha", f.Name)
	}
	if ds, ok := sizeOf(m, dir, "alpha"); !ok || ds.state != sizeDone || ds.bytes != 4000 || ds.partial {
		t.Fatalf("alpha: %+v, want 4000 bytes counted", ds)
	}

	// Insert selects it; the footer has its size.
	m = send(t, m, insert)
	if got := borderPlain(m.leftPane.footer(&m.styles, 40)); !strings.HasPrefix(got, "1 selected · 3.9K") {
		t.Fatalf("footer %q, want the folder's size", got)
	}

	// On a file, a symlink to a folder or "..", Space does nothing.
	for _, name := range []string{"file", "link", ".."} {
		m = cursorTo(t, m, name)
		m = send(t, m, space)
		if got := selectedNames(m.leftPane); got != "alpha" {
			t.Fatalf("Space on %s: selected %q, want alpha only", name, got)
		}
		if f, _ := m.leftPane.cursorFile(); f.Name != name {
			t.Fatalf("Space moved the cursor from %s to %s", name, f.Name)
		}
		if v := m.leftPane.search.Value(); v != "" {
			t.Fatalf("Space typed %q", v)
		}
	}
	if _, ok := sizeOf(m, dir, "link"); ok {
		t.Fatal("the symlink was counted")
	}
}

func TestSpaceTypesIntoTheQuickSearch(t *testing.T) {
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = send(t, m, key('b'))
	m = send(t, m, space)
	if got := m.leftPane.search.Value(); got != "b " {
		t.Fatalf("search %q, want the space typed into it", got)
	}
	if len(m.leftPane.selected) != 0 || len(m.leftPane.sizing.sizes) != 0 {
		t.Fatalf("Space selected or sized with a search under way: %v %v", m.leftPane.selected, m.leftPane.sizing.sizes)
	}
}

func TestSizeAllSizesEveryFolderShown(t *testing.T) {
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = paletteOpen(t, m, "size all")
	m = send(t, m, press(tea.KeyEnter))
	for name, want := range map[string]int64{"alpha": 4000, "beta": 50} {
		if ds, ok := sizeOf(m, dir, name); !ok || ds.state != sizeDone || ds.bytes != want {
			t.Errorf("%s: %+v, want %d bytes", name, ds, want)
		}
	}
	if _, ok := sizeOf(m, dir, "link"); ok {
		t.Error("the symlink to a folder was counted")
	}
	if len(m.leftPane.selected) != 0 {
		t.Errorf("Size All Folders selected %v", m.leftPane.selected)
	}

	// The footer counts the folders selected with their sizes, and the files.
	for _, name := range []string{"beta", "file"} {
		m = cursorTo(t, m, name)
		m = send(t, m, press(tea.KeyInsert))
	}
	if got := borderPlain(m.leftPane.footer(&m.styles, 40)); !strings.HasPrefix(got, "2 selected · 57 B") {
		t.Fatalf("footer %q, want 50 + 7 bytes", got)
	}
}

func TestSizeAllRefusesOtherSources(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = runAction(t, m, "size_all")
	if len(m.errLog) == 0 || !strings.Contains(m.errLog[len(m.errLog)-1].text, "local filesystem only") {
		t.Fatalf("no refusal: %v", m.errLog)
	}
	if len(m.leftPane.sizing.sizes) != 0 {
		t.Fatal("sized folders of another source")
	}
}

// slicedSizes makes every slice of a walk one entry long, so that a test sees the walk
// under way.
func slicedSizes(t *testing.T) {
	old := dirSizeSlice
	dirSizeSlice = 0
	t.Cleanup(func() { dirSizeSlice = old })
}

// isSize reports a slice of a size walk.
func isSize(msg tea.Msg) bool {
	_, ok := msg.(dirSizeMsg)
	return ok
}

func TestSizeGrowsSliceBySlice(t *testing.T) {
	slicedSizes(t)
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = cursorTo(t, m, "alpha")
	var held []tea.Msg
	m = sendDropping(t, m, space, func(msg tea.Msg) bool { held = append(held, msg); return isSize(msg) })
	m = runAction(t, m, "size_all") // beta waits its turn
	if ds, _ := sizeOf(m, dir, "beta"); ds.state != sizeQueued {
		t.Fatalf("beta %+v, want it queued", ds)
	}
	var msg tea.Msg
	for _, h := range held {
		if isSize(h) {
			msg = h
		}
	}
	var seen []int64
	for n := 0; msg != nil; n++ {
		if n > 100 {
			t.Fatal("the walk never ended")
		}
		next, cmd := m.Update(msg)
		m, msg = next.(model), nil
		ds, _ := sizeOf(m, dir, "alpha")
		seen = append(seen, ds.bytes)
		if ds.state == sizeDone {
			break
		}
		if ds.state != sizeCounting {
			t.Fatalf("alpha %+v during its walk", ds)
		}
		if cmd != nil {
			msg = cmd()
		}
	}
	if ds, _ := sizeOf(m, dir, "alpha"); ds.state != sizeDone || ds.bytes != 4000 {
		t.Fatalf("alpha %+v, want 4000 bytes", ds)
	}
	if len(seen) < 3 || seen[0] == seen[len(seen)-1] {
		t.Fatalf("the size did not grow slice by slice: %v", seen)
	}
	if m.leftPane.sizing.current != filepath.Join(dir, "beta") {
		t.Fatalf("walking %q after alpha, want beta", m.leftPane.sizing.current)
	}
}

func TestNavigationCancelsTheSizeWalk(t *testing.T) {
	slicedSizes(t)
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = cursorTo(t, m, "alpha")
	var held []dirSizeMsg
	m = sendDropping(t, m, space, func(msg tea.Msg) bool {
		if s, ok := msg.(dirSizeMsg); ok {
			held = append(held, s)
			return true
		}
		return false
	})
	if len(held) != 1 || held[0].walk == nil {
		t.Fatalf("held %v, want the first slice of the walk", held)
	}
	ctx := held[0].ctx

	m = cursorTo(t, m, "beta")
	m = send(t, m, press(tea.KeyEnter)) // Into beta
	if m.leftPane.path != filepath.Join(dir, "beta") {
		t.Fatalf("pane on %s", m.leftPane.path)
	}
	if ctx.Err() == nil {
		t.Fatal("the walk was not cancelled")
	}
	m = send(t, m, held[0]) // Late: dropped, and closes the walk
	if len(m.leftPane.sizing.sizes) != 0 || m.leftPane.sizing.current != "" {
		t.Fatalf("a late slice was applied: %+v", m.leftPane.sizing)
	}
	if held[0].walk.stack != nil {
		t.Fatal("the late walk's folders were left open")
	}
}

func TestQuitCancelsTheSizeWalk(t *testing.T) {
	slicedSizes(t)
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = cursorTo(t, m, "alpha")
	var ctx context.Context
	m = sendDropping(t, m, space, func(msg tea.Msg) bool {
		if s, ok := msg.(dirSizeMsg); ok {
			ctx = s.ctx
			s.walk.close()
			return true
		}
		return false
	})
	m.quitNow()
	if ctx == nil || ctx.Err() == nil {
		t.Fatal("quitting left the walk running")
	}
}

func TestReloadKeepsTheSizesOfUnchangedFolders(t *testing.T) {
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = paletteOpen(t, m, "size all")
	m = send(t, m, press(tea.KeyEnter))
	if ds, _ := sizeOf(m, dir, "beta"); ds.state != sizeDone || ds.bytes != 50 {
		t.Fatalf("beta %+v", ds)
	}

	// beta changes: a reload drops its size, and keeps alpha's.
	writeSized(t, dir, "beta/new", 1)
	later := time.Now().Add(time.Minute)
	if err := os.Chtimes(filepath.Join(dir, "beta"), later, later); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	if _, ok := sizeOf(m, dir, "beta"); ok {
		t.Error("beta changed and kept its size")
	}
	if ds, ok := sizeOf(m, dir, "alpha"); !ok || ds.bytes != 4000 {
		t.Errorf("alpha lost its size on a reload: %+v", ds)
	}
}

func TestSizeOfUnreadableFolderIsMarked(t *testing.T) {
	skipAsRoot(t)
	dir := sizeTree(t)
	unreadable(t, filepath.Join(dir, "alpha", "x"))
	m := newTestModel(t, dir, t.TempDir())
	m = cursorTo(t, m, "alpha")
	m = send(t, m, space)
	m = send(t, m, insert)
	ds, _ := sizeOf(m, dir, "alpha")
	if ds.state != sizeDone || ds.bytes != 3000 || !ds.partial {
		t.Fatalf("alpha %+v, want 3000 bytes counted, partial", ds)
	}
	for ascii, want := range map[bool]string{false: "≥3K", true: ">3K"} {
		if text, _ := sizeCell(m.leftPane.files[1], rowContext{dirSize: ds, sized: true, ascii: ascii}, &m.styles); text != want {
			t.Errorf("cell %q, want %s", text, want)
		}
	}
	if got := borderPlain(m.leftPane.footer(&m.styles, 40)); !strings.HasPrefix(got, "1 selected · ≥2.9K") {
		t.Errorf("footer %q, want a lower bound", got)
	}
	if len(m.errLog) == 0 || !strings.Contains(m.errLog[len(m.errLog)-1].text, "could be read") {
		t.Errorf("the unreadable folder was not reported: %v", m.errLog)
	}

	// A folder that cannot be opened at all is "?", and reported.
	unreadable(t, filepath.Join(dir, "beta"))
	m = cursorTo(t, m, "beta")
	m = send(t, m, space)
	if ds, _ := sizeOf(m, dir, "beta"); ds.state != sizeFailed {
		t.Fatalf("beta %+v, want failed", ds)
	}
	if !strings.Contains(m.errLog[len(m.errLog)-1].text, "size of") {
		t.Errorf("not reported: %v", m.errLog[len(m.errLog)-1])
	}
}

// The size column with folder sizes: counted, a lower bound (another filesystem inside),
// waiting, and being counted; the footer with the selection's total.
func TestGoldenDirSize(t *testing.T) {
	for _, tt := range []struct {
		name string
		ansi bool
		hold bool // The walks stop after their first slice
	}{
		{name: "counted"},
		{name: "counted_ansi", ansi: true},
		{name: "under_way", hold: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := longTempDir(t)
			dir := filepath.Join(base, "src")
			writeSized(t, dir, "alpha/a", 3000)
			writeSized(t, dir, "alpha/x/b", 1<<20)
			writeSized(t, dir, "beta/c", 50)
			writeSized(t, dir, "gamma/mnt/big", 5000)
			writeSized(t, dir, "gamma/d", 12<<10)
			writeSized(t, dir, "notes.txt", 700)
			mkdirs(t, dir, "empty")
			fixLocal(t, base)
			fakeMountPoints(t, filepath.Join(dir, "gamma", "mnt"))
			m := newTestModel(t, dir, base)
			m.home = filepath.Dir(base)
			m = cursorTo(t, m, "alpha")
			if tt.hold {
				// alpha counted to its last slice, the others waiting.
				slicedSizes(t)
				var msg tea.Msg
				m = sendDropping(t, m, space, func(held tea.Msg) bool {
					if isSize(held) {
						msg = held
						return true
					}
					return false
				})
				m = send(t, m, insert)
				m = runAction(t, m, "size_all")
				for n := 0; ; n++ {
					next, cmd := m.Update(msg)
					if ds, _ := sizeOf(next.(model), dir, "alpha"); ds.state != sizeCounting || n > 100 {
						break
					}
					m, msg = next.(model), cmd()
				}
				if ds, _ := sizeOf(m, dir, "alpha"); ds.bytes != 3000+1<<20 {
					t.Fatalf("alpha %+v before its last slice", ds)
				}
			} else {
				m = send(t, m, space)
				m = send(t, m, insert)
				m = paletteOpen(t, m, "size all")
				m = send(t, m, press(tea.KeyEnter))
				m = cursorTo(t, m, "gamma")
				m = send(t, m, press(tea.KeyInsert))
			}
			if tt.ansi {
				golden.RequireEqual(t, m.render()+"\n")
				return
			}
			golden.RequireEqual(t, frame(m))
		})
	}
}

func TestSizeWalkChecksMountsOfFoldersOnly(t *testing.T) {
	// overlayfs and bind-mounted files report another device than their folder: a file is
	// counted wherever it seems to be, a folder on another mount is not entered.
	dir := t.TempDir()
	writeSized(t, dir, "file", 10)
	writeSized(t, dir, "bind/again", 99)
	fakeMountPoints(t, filepath.Join(dir, "file"), filepath.Join(dir, "bind"))
	if w := walkSize(t, dir); w.bytes != 10 || !w.partial || w.unreadable != 0 {
		t.Fatalf("got %d bytes (partial %v, unreadable %d), want the file only, partial", w.bytes, w.partial, w.unreadable)
	}
}

func TestSizeWalkHoldsFewFoldersOpenAtAnyDepth(t *testing.T) {
	dir := t.TempDir()
	const depth = 3*fdDepth + 5
	at := dir
	for range depth {
		at = filepath.Join(at, "d")
		writeSized(t, at, "f", 1)
	}
	slicedSizes(t)
	w, err := openSizeWalk(dir, fileID{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	deepest, most := 0, 0
	for steps := 0; !w.step(context.Background(), 0); steps++ {
		if steps > 100*depth {
			t.Fatal("the walk never ended")
		}
		open := 0
		for _, d := range w.stack {
			if d.h.f != nil {
				open++
			}
		}
		deepest, most = max(deepest, len(w.stack)), max(most, open)
	}
	if w.bytes != depth || w.partial {
		t.Fatalf("got %d bytes (partial %v, %v), want %d", w.bytes, w.partial, w.firstErr, depth)
	}
	if deepest < depth || most > fdDepth+1 {
		t.Fatalf("%d folders deep with %d open at most, want %d deep with at most %d open", deepest, most, depth, fdDepth+1)
	}
}

func TestSizeWalkRefusesAFolderSwappedBeforeItIsEntered(t *testing.T) {
	dir := t.TempDir()
	writeSized(t, dir, "a/inside", 10)
	writeSized(t, dir, "b/elsewhere", 1000)
	w, err := openSizeWalk(dir, fileID{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	other, err := statxAt(unix.AT_FDCWD, filepath.Join(dir, "b"))
	if err != nil {
		t.Fatal(err)
	}
	w.enter(w.stack[0], "a", other) // a was looked at as b: it is not what is there now
	if len(w.stack) != 1 || !w.partial || !errors.Is(w.firstErr, errSwapped) {
		t.Fatalf("entered a swapped folder: %d deep, partial %v, %v", len(w.stack), w.partial, w.firstErr)
	}
}

func TestSizeMarks(t *testing.T) {
	dir := t.TempDir()
	writeSized(t, dir, "a", 1000)
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	writeSized(t, dir, "mnt/x", 5)
	fakeMountPoints(t, filepath.Join(dir, "mnt"))
	old := maxHardLinks
	maxHardLinks = 0
	t.Cleanup(func() { maxHardLinks = old })
	w := walkSize(t, dir)
	if !w.partial || !w.over {
		t.Fatalf("partial %v, over %v, want both", w.partial, w.over)
	}
	st := newModel(dir, dir).styles
	for _, tt := range []struct {
		ds   dirSize
		want string
	}{
		{dirSize{state: sizeDone, bytes: w.bytes, partial: w.partial, over: w.over}, "~2K"},
		{dirSize{state: sizeDone, bytes: 2000, over: true}, "≤2K"},
		{dirSize{state: sizeDone, bytes: 2000, partial: true}, "≥2K"},
		{dirSize{state: sizeDone, bytes: 2000}, "2.0K"},
		{dirSize{state: sizeQueued}, "…"},
		{dirSize{state: sizeFailed}, "?"},
	} {
		if got, _ := dirSizeCell(tt.ds, true, false, &st); got != tt.want {
			t.Errorf("%+v: %q, want %q", tt.ds, got, tt.want)
		}
	}
}

func TestSizeSliceForAnUnknownPaneClosesItsWalk(t *testing.T) {
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	w, err := openSizeWalk(filepath.Join(dir, "alpha"), fileID{})
	if err != nil {
		t.Fatal(err)
	}
	m = send(t, m, dirSizeMsg{paneID: 7, seq: 1, path: filepath.Join(dir, "alpha"), walk: w, ctx: context.Background()})
	if w.stack != nil {
		t.Fatal("the walk of an unknown pane was left open")
	}
	send(t, m, dirSizeMsg{paneID: 7, seq: 1, err: errors.New("x")}) // No walk: nothing to close
}

func TestReloadCancelsTheWalkOfAFolderGone(t *testing.T) {
	slicedSizes(t)
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = cursorTo(t, m, "alpha")
	var held *dirSizeMsg
	hold := func(msg tea.Msg) bool {
		if s, ok := msg.(dirSizeMsg); ok && held == nil {
			held = &s
			return true
		}
		return false
	}
	m = sendDropping(t, m, space, hold)
	m = runAction(t, m, "size_all") // beta waits
	if held == nil {
		t.Fatal("no walk")
	}
	if err := os.Rename(filepath.Join(dir, "alpha"), filepath.Join(dir, "renamed")); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl}) // The next walk runs to its end
	if held.ctx.Err() == nil {
		t.Fatal("the walk of a folder gone goes on")
	}
	if _, ok := sizeOf(m, dir, "alpha"); ok {
		t.Fatal("the folder gone kept a size")
	}
	if ds, _ := sizeOf(m, dir, "beta"); ds.state != sizeDone || ds.bytes != 50 {
		t.Fatalf("beta %+v, want the queue to go on", ds)
	}
	m = send(t, m, *held)
	if held.walk.stack != nil {
		t.Fatal("the late walk's folders were left open")
	}
	if _, ok := sizeOf(m, dir, "alpha"); ok {
		t.Fatal("a late slice was applied")
	}
}

func TestSpaceRestartsAFolderBeingCounted(t *testing.T) {
	slicedSizes(t)
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = runAction(t, m, "size_all") // alpha starts, its command left unrun; beta waits
	first := m.leftPane.sizing.seq
	m = cursorTo(t, m, "beta")
	m = sendDropping(t, m, space, isSize) // beta goes first
	if q := m.leftPane.sizing.queue; len(q) == 0 || q[0] != filepath.Join(dir, "beta") {
		t.Fatalf("queue %v, want beta first", q)
	}
	// Space on alpha, being counted (stuck, say): it starts over, before the others.
	m = cursorTo(t, m, "alpha")
	m = send(t, m, space)
	if m.leftPane.sizing.seq == first {
		t.Fatal("alpha was not started again")
	}
	if ds, _ := sizeOf(m, dir, "alpha"); ds.state != sizeDone || ds.bytes != 4000 {
		t.Fatalf("alpha %+v", ds)
	}
}

func TestFooterMarksAFolderNotCounted(t *testing.T) {
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = cursorTo(t, m, "alpha")
	m = send(t, m, space)
	m = send(t, m, insert)
	m = cursorTo(t, m, "beta")
	m = send(t, m, insert) // Selected, never counted
	if got := borderPlain(m.leftPane.footer(&m.styles, 40)); !strings.HasPrefix(got, "2 selected · ≥3.9K") {
		t.Fatalf("footer %q, want a lower bound", got)
	}
	m.leftPane.sizing.set(filepath.Join(dir, "beta"), dirSize{state: sizeFailed})
	if got := borderPlain(m.leftPane.footer(&m.styles, 40)); !strings.HasPrefix(got, "2 selected · ≥3.9K") {
		t.Fatalf("footer %q with a folder that failed, want a lower bound", got)
	}
}

// fakeMountKeys makes mountOf report change(path, key) for what it reports of path.
func fakeMountKeys(t *testing.T, change func(path string, key mountKey) mountKey) {
	t.Helper()
	old := mountOf
	mountOf = func(dirfd int, path string) (mountKey, error) {
		key, err := old(dirfd, path)
		full := path
		if !filepath.IsAbs(path) {
			base, _ := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", dirfd))
			full = filepath.Join(base, path)
		}
		return change(full, key), err
	}
	t.Cleanup(func() { mountOf = old })
}

func TestSizeWalkStaysOnOneDevice(t *testing.T) {
	// A btrfs subvolume: the same mount, another st_dev.
	dir := t.TempDir()
	writeSized(t, dir, "a", 10)
	writeSized(t, dir, "subvol/x", 500)
	sub, err := filepath.EvalSymlinks(filepath.Join(dir, "subvol"))
	if err != nil {
		t.Fatal(err)
	}
	fakeMountKeys(t, func(path string, key mountKey) mountKey {
		if path == sub {
			key.dev++
		}
		return key
	})
	if w := walkSize(t, dir); w.bytes != 10 || !w.partial {
		t.Fatalf("got %d bytes (partial %v), want the subvolume left out", w.bytes, w.partial)
	}
}

func TestSizeWalkEntersNoFolderTwice(t *testing.T) {
	// Before Linux 5.8 there is no mount ID: a bind mount of the tree inside itself is on the
	// same device, and only the folders on the way down tell it.
	fakeMountKeys(t, func(_ string, key mountKey) mountKey { return mountKey{dev: key.dev} })
	dir := t.TempDir()
	writeSized(t, dir, "a/x", 10)
	w, err := openSizeWalk(dir, fileID{})
	if err != nil {
		t.Fatal(err)
	}
	defer w.close()
	st, err := statxAt(unix.AT_FDCWD, filepath.Join(dir, "a"))
	if err != nil {
		t.Fatal(err)
	}
	w.enter(w.stack[0], "a", st)
	if len(w.stack) != 2 || w.partial {
		t.Fatalf("a not entered: %d deep, partial %v", len(w.stack), w.partial)
	}
	w.enter(w.stack[1], "../a", st) // a again, from inside itself, as a bind mount shows it
	if len(w.stack) != 2 || !w.partial || w.unreadable != 0 {
		t.Fatalf("a entered twice: %d deep, partial %v, unreadable %d", len(w.stack), w.partial, w.unreadable)
	}
}

func TestDeselectingAFolderBeingCountedLetsTheWalkGoOn(t *testing.T) {
	slicedSizes(t)
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = cursorTo(t, m, "alpha")
	m = send(t, m, insert)
	m = cursorTo(t, m, "alpha")
	var held tea.Msg
	m = sendDropping(t, m, space, func(msg tea.Msg) bool {
		if isSize(msg) {
			held = msg
			return true
		}
		return false
	})
	seq := m.leftPane.sizing.seq
	m = send(t, m, insert) // Deselects alpha
	if len(m.leftPane.selected) != 0 {
		t.Fatalf("alpha still selected: %v", m.leftPane.selected)
	}
	if m.leftPane.sizing.seq != seq || held.(dirSizeMsg).ctx.Err() != nil {
		t.Fatal("deselecting stopped the walk")
	}
	m = send(t, m, held)
	if ds, _ := sizeOf(m, dir, "alpha"); ds.state != sizeDone || ds.bytes != 4000 {
		t.Fatalf("alpha %+v, want its walk to go on to 4000 bytes", ds)
	}
}

func TestFooterCountsASymlinkToAFolderAsItself(t *testing.T) {
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = cursorTo(t, m, "link")
	m = send(t, m, insert)
	want := formatBytes(int64(len(filepath.Join(dir, "alpha"))))
	if got := borderPlain(m.leftPane.footer(&m.styles, 60)); !strings.HasPrefix(got, "1 selected · "+want+" ") {
		t.Fatalf("footer %q, want the link's own size %s, exact", got, want)
	}
}

func TestSizeAllInTheTrashSaysLocalOnly(t *testing.T) {
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m.leftPane.source = trashSource{}
	m = runAction(t, m, "size_all")
	if got := m.errLog[len(m.errLog)-1].text; got != "Size All Folders works on the local filesystem only" {
		t.Fatalf("got %q", got)
	}
}

func TestSpaceInTheTrashCountsNothing(t *testing.T) {
	dir := sizeTree(t)
	m := newTestModel(t, dir, t.TempDir())
	m = cursorTo(t, m, "alpha")
	m.leftPane.source = trashSource{}
	if onCountable(&m) {
		t.Fatal("Space is enabled on a folder in the trash")
	}
	m = send(t, m, space)
	if len(m.leftPane.sizing.sizes) != 0 {
		t.Fatalf("sizes %v", m.leftPane.sizing.sizes)
	}
	f, _ := m.leftPane.cursorFile()
	if got := sizeText(f, 0, &m.leftPane, "space", false); got != "not counted" {
		t.Fatalf("info says %q in the trash", got)
	}
}

func TestOldSelectSizeKeyNameStillWorks(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[keys]\nselect_size = [\"ctrl+x\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	c, actions, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(actions, func(a action) bool { return a.name == "folder_size" })
	if i < 0 || !slices.Equal(actions[i].keys, []string{"ctrl+x"}) {
		t.Errorf("folder_size = %+v; want it on ctrl+x", actions[i])
	}
	if want := []string{"action select_size is now called folder_size; the old name in [keys] still works for now"}; !slices.Equal(c.renamed, want) {
		t.Errorf("notices %q; want %q", c.renamed, want)
	}
}

func TestOldAndNewActionNamesTogetherAreAnError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[keys]\nselect_size = [\"ctrl+x\"]\nfolder_size = [\"ctrl+y\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_, _, err := loadConfig(path)
	if err == nil || !strings.Contains(err.Error(), `no action is called "select_size" any more; it is now "folder_size"`) {
		t.Errorf("error %v", err)
	}
}
