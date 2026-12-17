package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
)

func init() {
	panelDelay = 0             // send runs the delay's timer synchronously
	mountInfoFile = os.DevNull // No mounts by id, unless a test writes its own (fakeMountInfo)
	lookupGroup = func(string) (string, error) { return "group", nil }
}

// The keys of the panel.
var (
	ctrlQ = tea.KeyPressMsg{Code: 'q', Mod: tea.ModCtrl}
	ctrlL = tea.KeyPressMsg{Code: 'l', Mod: tea.ModCtrl}
)

// panelText is the inactive side of the screen of m as plain text.
func panelText(m model) string {
	w, h := m.inactivePane().boxSize()
	return ansi.Strip(m.panelView(w, h))
}

func fixtureModel(t *testing.T) model {
	t.Helper()
	return goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
}

// Ctrl+Q shows the file under the cursor in place of the other pane, and again shows the
// pane as it was: its directory, its selection, its cursor.
func TestQuickViewTogglesInPlaceOfTheOtherPane(t *testing.T) {
	m := fixtureModel(t)
	m = send(t, m, press(tea.KeyTab))
	cursorToIn(t, &m.rightPane, "notes.txt")
	m = send(t, m, press(tea.KeyInsert))
	m = send(t, m, press(tea.KeyTab))
	right := m.rightPane

	m = send(t, cursorTo(t, m, "notes.txt"), ctrlQ)
	if m.panel.mode != panelQuick {
		t.Fatalf("mode %v after Ctrl+Q", m.panel.mode)
	}
	screen := frame(m)
	if !strings.Contains(screen, "Quick view: notes.txt") || !strings.Contains(screen, "Copy goes from the active pane") {
		t.Fatalf("no quick view of notes.txt:\n%s", screen)
	}
	if strings.Contains(screen, "report.pdf") || !strings.Contains(screen, "→ /home/user/backup") {
		t.Errorf("the other pane is drawn, or its directory is not named:\n%s", screen)
	}
	if !m.leftPane.active {
		t.Error("the active pane changed")
	}

	m = send(t, m, ctrlQ)
	if m.panel.mode != panelOff {
		t.Fatalf("mode %v after Ctrl+Q again", m.panel.mode)
	}
	if m.rightPane.path != right.path || m.rightPane.cursor != right.cursor || len(m.rightPane.selected) != 1 {
		t.Errorf("the pane came back changed: %s, cursor %d, %d selected", m.rightPane.path, m.rightPane.cursor, len(m.rightPane.selected))
	}
	if screen := frame(m); !strings.Contains(screen, "1 selected") || strings.Contains(screen, "Quick view") {
		t.Errorf("the pane is not back:\n%s", screen)
	}
}

// cursorToIn puts the cursor of p on name.
func cursorToIn(t *testing.T, p *pane, name string) {
	t.Helper()
	for i, f := range p.files {
		if f.Name == name {
			p.cursor = i
			return
		}
	}
	t.Fatalf("no %s in %s", name, p.path)
}

// Ctrl+L turns quick view into info and Ctrl+Q back; the panel follows the cursor.
func TestPanelFollowsTheCursor(t *testing.T) {
	m := send(t, cursorTo(t, fixtureModel(t), "go.mod"), ctrlQ)
	if got := panelText(m); !strings.Contains(got, "module example") {
		t.Fatalf("go.mod not shown:\n%s", got)
	}
	m = send(t, cursorTo(t, m, "docs"), press(tea.KeyHome))
	m = send(t, m, press(tea.KeyDown)) // docs, the first entry after ..
	got := panelText(m)
	if !strings.Contains(got, "Quick view: docs") || !strings.Contains(got, "0 folders, 1 file of 7 B") || !strings.Contains(got, "readme.md") {
		t.Fatalf("no summary of docs:\n%s", got)
	}
	m = send(t, m, ctrlL)
	if got := panelText(m); m.panel.mode != panelInfo || !strings.Contains(got, "Info: docs") || !strings.Contains(got, "/home/user/projects/docs") {
		t.Fatalf("no info of docs:\n%s", got)
	}
	m = send(t, m, ctrlL)
	if m.panel.mode != panelOff {
		t.Fatalf("Ctrl+L again left mode %v", m.panel.mode)
	}
}

// A read of an entry the cursor has left never replaces the read of the one it is on, even
// when it comes last.
func TestPanelDropsAStaleRead(t *testing.T) {
	m := send(t, cursorTo(t, fixtureModel(t), "go.mod"), ctrlQ)
	var late []tea.Msg
	hold := holdReads(&late)
	m = sendDropping(t, cursorTo(t, m, "notes.txt"), press(tea.KeyRight), hold) // Moves nothing in Full mode: the cursor was set
	if len(late) != 1 {
		t.Fatalf("%d reads held, want 1", len(late))
	}
	m = send(t, cursorTo(t, m, "go.mod"), press(tea.KeyRight)) // Back on what is shown: nothing to read
	if got := panelText(m); !strings.Contains(got, "module example") {
		t.Fatalf("go.mod not shown:\n%s", got)
	}
	m = send(t, m, late[0]) // notes.txt, read for a cursor that has moved on
	if got := panelText(m); !strings.Contains(got, "module example") || strings.Contains(got, "Twin notes") {
		t.Fatalf("the stale read was shown:\n%s", got)
	}

	// A move and a read on their way: the read of the first entry is dropped. (Not
	// notes.txt again: its read, dropped above, is cached, and would show at once.)
	late = nil
	m = sendDropping(t, cursorTo(t, m, "日本語のファイル.txt"), press(tea.KeyRight), hold)
	m = send(t, cursorTo(t, m, "שלום עולם.txt"), press(tea.KeyRight))
	m = cursorTo(t, m, "Привет мир.md")
	m = send(t, m, press(tea.KeyRight))
	m = send(t, m, late[0])
	if got := panelText(m); !strings.Contains(got, "Russian") {
		t.Fatalf("not the entry under the cursor:\n%s", got)
	}
}

// Tab gives the keyboard to the panel, which scrolls; the active pane stays the one it was.
// Tab or Esc gives it back, and the pane takes the keys again.
func TestTabFocusesThePanelToScrollIt(t *testing.T) {
	files := map[string]string{"/d/long.txt": strings.Repeat("line\n", 99) + "last", "/d/a": "", "/e/x": ""}
	m := goldenModel(t, 80, 24, newFixtureFS(files), "/d", "/e")
	m = send(t, cursorTo(t, m, "long.txt"), ctrlQ)
	cursor := m.leftPane.cursor

	m = send(t, m, press(tea.KeyTab))
	if !m.panel.focused || !m.leftPane.active || m.rightPane.active {
		t.Fatalf("Tab: focused %v, left active %v", m.panel.focused, m.leftPane.active)
	}
	m = send(t, m, press(tea.KeyDown))
	m = send(t, m, press(tea.KeyPgDown))
	if m.panel.scrollY != 1+m.rightPane.height || m.leftPane.cursor != cursor {
		t.Fatalf("scroll %d, cursor %d; want %d and %d", m.panel.scrollY, m.leftPane.cursor, 1+m.rightPane.height, cursor)
	}
	m = send(t, m, press(tea.KeyEnd))
	if got := panelText(m); !strings.Contains(got, "last") || !strings.Contains(got, "/100") {
		t.Fatalf("End did not show the end:\n%s", got)
	}
	m = send(t, m, key('x')) // Types nothing: no quick search in the pane out of focus
	if m.leftPane.search.Value() != "" {
		t.Fatalf("typed %q into the pane", m.leftPane.search.Value())
	}
	m = send(t, m, press(tea.KeyHome))
	if m.panel.scrollY != 0 {
		t.Fatalf("Home left scroll %d", m.panel.scrollY)
	}

	m = send(t, m, press(tea.KeyTab))
	if m.panel.focused || !m.leftPane.active {
		t.Fatalf("Tab again: focused %v, left active %v", m.panel.focused, m.leftPane.active)
	}
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, press(tea.KeyEscape))
	if m.panel.focused {
		t.Fatal("Esc left the panel the keyboard")
	}
	m = send(t, m, press(tea.KeyUp))
	if m.leftPane.cursor != cursor-1 {
		t.Fatalf("Up after the panel: cursor %d, want %d", m.leftPane.cursor, cursor-1)
	}

	// Off, Tab switches the panes again.
	m = send(t, m, ctrlQ)
	m = send(t, m, press(tea.KeyTab))
	if !m.rightPane.active {
		t.Fatal("Tab without the panel did not switch the panes")
	}
}

// With the right pane active, the panel takes the left side.
func TestPanelTakesTheInactiveSide(t *testing.T) {
	m := send(t, fixtureModel(t), press(tea.KeyTab))
	m = send(t, m, press(tea.KeyDown))
	m = send(t, m, ctrlQ)
	lines := strings.Split(frame(m), "\n")
	if !strings.HasPrefix(lines[0], "┌─ Quick view") || !strings.Contains(lines[0], "~/backup") && !strings.Contains(lines[0], "/home/user/backup") {
		t.Fatalf("the panel is not on the left:\n%s", strings.Join(lines, "\n"))
	}
}

// Copy goes to the directory of the pane under the panel, which keeps reloading: shown
// again, it lists what came.
func TestCopyGoesUnderTheQuickView(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a.txt")
	m := newTestModel(t, src, dst)
	m = send(t, cursorTo(t, m, "a.txt"), ctrlQ)
	m = send(t, m, press(tea.KeyF5))
	if got := readFile(t, filepath.Join(dst, "a.txt")); got != "data" {
		t.Fatalf("copied %q", got)
	}
	if !strings.Contains(frame(m), "Quick view: a.txt") {
		t.Fatalf("the panel went:\n%s", frame(m))
	}
	m = send(t, m, ctrlQ)
	found := false
	for _, f := range m.rightPane.files {
		found = found || f.Name == "a.txt"
	}
	if !found {
		t.Fatal("the pane under the panel was not read again after the copy")
	}
}

// Quick view says what a file it does not show is, and shows an empty file and a large one.
func TestQuickViewOfFilesThatAreNotText(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "bin"), []byte{0x7f, 'E', 'L', 'F', 0, 1, 2}, 0o644); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "", "empty")
	writeFiles(t, dir, strings.Repeat("x", previewLimit+10), "big")
	if err := os.Symlink("gone", filepath.Join(dir, "broken")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(dir, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)
	for name, want := range map[string]string{
		"bin":    "Binary file, application/x-elf, 7 B",
		"empty":  "(empty file)",
		"big":    "--- The first 100 KB of 100K ---",
		"broken": "Broken link → gone",
		"fifo":   "No preview:",
	} {
		m := send(t, cursorTo(t, m, name), ctrlQ)
		if got := panelText(m); !strings.Contains(got, want) {
			t.Errorf("%s: want %q in\n%s", name, want, got)
		}
	}
}

// Info reads a local file's details: mode, owner and group, times, identity, type.
func TestInfoOfALocalFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "plain text\n", "notes.txt")
	path := filepath.Join(dir, "notes.txt")
	if err := os.Chmod(path, 0o750|os.ModeSetuid); err != nil {
		t.Fatal(err)
	}
	when := time.Date(2025, 1, 2, 3, 4, 5, 0, time.UTC)
	// An access time in the future: reading the file (its MIME type) leaves it alone even
	// under relatime, which moves an access time older than the change time or a day.
	accessed := time.Now().UTC().Add(time.Hour).Truncate(time.Millisecond)
	if err := os.Chtimes(path, accessed, when); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("notes.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, dir, "sub")
	writeFiles(t, filepath.Join(dir, "sub"), strings.Repeat("z", 1500), "inner")
	var st syscall.Stat_t
	if err := syscall.Lstat(path, &st); err != nil {
		t.Fatal(err)
	}

	m := newTestModel(t, dir, dir)
	m = send(t, cursorTo(t, m, "notes.txt"), ctrlL)
	got := strings.Join(m.panelLines(200), "\n")
	got = ansi.Strip(got)
	for _, want := range []string{
		"Path     " + path,
		"Type     file, executable",
		"Size     11 B",
		"Mode     -rwsr-x--- 4750",
		"Owner    user (" + strconv.Itoa(int(st.Uid)) + ")",
		"Group    group (" + strconv.Itoa(int(st.Gid)) + ")",
		"Modified 2025-01-02 03:04:05.000",
		"Accessed " + accessed.Format("2006-01-02 15:04:05.000"),
		"Inode    " + strconv.FormatUint(st.Ino, 10),
		"Links    1",
		"MIME     text/plain; charset=utf-8",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}

	m = send(t, cursorTo(t, m, "link"), press(tea.KeyRight))
	if got := ansi.Strip(strings.Join(m.panelLines(200), "\n")); !strings.Contains(got, "Type     symbolic link") || !strings.Contains(got, "Target   notes.txt") {
		t.Errorf("no link in\n%s", got)
	}

	// A folder: its size once Space counted it.
	m = send(t, cursorTo(t, m, "sub"), press(tea.KeyRight))
	if got := ansi.Strip(strings.Join(m.panelLines(200), "\n")); !strings.Contains(got, "Size     not counted; Space counts it") {
		t.Errorf("no hint to count in\n%s", got)
	}
	m = send(t, m, key(' '))
	m = send(t, cursorTo(t, m, "sub"), press(tea.KeyRight))
	if got := ansi.Strip(strings.Join(m.panelLines(200), "\n")); !strings.Contains(got, "Size     1.5K (1,500 bytes)") {
		t.Errorf("no counted size in\n%s", got)
	}
}

// Without a mount id, the mount list names the filesystem the entry is on: the longest
// mount point it is under.
func TestInfoNamesTheMount(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "f")
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	fakeMounts(t, "/", filepath.Dir(resolved), "/elsewhere")
	point, kind := mountFor(filepath.Join(dir, "f"))
	if point != filepath.Dir(resolved) || kind != "ext4" {
		t.Fatalf("mount %q (%q), want %q", point, kind, filepath.Dir(resolved))
	}
}

// fakeMountInfo makes mountInfoFile hold content.
func fakeMountInfo(t *testing.T, content string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mountinfo")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	old := mountInfoFile
	mountInfoFile = path
	t.Cleanup(func() { mountInfoFile = old })
}

// With a mount id, mountinfo names the mount by it, not by the longest path: here a mount
// point shorter than another one the entry's path is under.
func TestInfoNamesTheMountByID(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "f")
	path := filepath.Join(dir, "f")
	key, err := mountOfPath(path)
	if err != nil || !key.hasID {
		t.Skip("no STATX_MNT_ID on this kernel")
	}
	resolved, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	fakeMounts(t, filepath.Dir(resolved)) // What the longest-path match would take
	fakeMountInfo(t, fmt.Sprintf("1 0 8:1 / / rw - ext4 /dev/sda1 rw\n%d 1 0:9 / /short\\040way rw shared:2 - btrfs /dev/sdb rw\n%d 1 0:5 / %s rw - ext4 /dev/sdc rw\n",
		key.id, key.id+1, filepath.Dir(resolved)))
	if point, kind := mountFor(path); point != "/short way" || kind != "btrfs" {
		t.Fatalf("mount %q (%q), want /short way (btrfs)", point, kind)
	}
}

// On a source other than the local filesystem, info shows what the listing says.
func TestInfoOnAnotherSource(t *testing.T) {
	m := send(t, cursorTo(t, fixtureModel(t), "notes.txt"), ctrlL)
	got := panelText(m)
	for _, want := range []string{"Mode     -rw-r--r-- 0644", "Owner    user", "Modified 2026-03-14 15:09:26.000", "MIME     text/plain", "more details on the local"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if !readsLocally(trashSource{}) || !readsLocally(localFS{}) || readsLocally(fixtureHome()) {
		t.Error("readsLocally: the trash and the local filesystem only")
	}
}

func TestGroupDigits(t *testing.T) {
	for n, want := range map[int64]string{0: "0", 999: "999", 1000: "1,000", 1234567: "1,234,567", -1234: "-1,234"} {
		if got := groupDigits(n); got != want {
			t.Errorf("groupDigits(%d) = %q, want %q", n, got, want)
		}
	}
}

// The panel in colour, with the keyboard: its border is the active one's, the pane's the
// inactive one's, and the info labels are secondary text.
func TestGoldenPanelANSI(t *testing.T) {
	m := goldenModel(t, 80, 12, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, cursorTo(t, m, "notes.txt"), ctrlL)
	m = send(t, m, press(tea.KeyTab))
	golden.RequireEqual(t, m.render()+"\n")
}

// In the trash, quick view reads the trashed file and info gives its local details and
// where it came from.
func TestPanelInTheTrash(t *testing.T) {
	_, dir, _, m := trashBrowser(t, "kept.txt")
	m = send(t, cursorTo(t, m, "kept.txt"), ctrlQ)
	if got := panelText(m); !strings.Contains(got, "data") {
		t.Fatalf("no quick view of the trashed file:\n%s", got)
	}
	m = send(t, m, ctrlL)
	got := ansi.Strip(strings.Join(m.panelLines(200), "\n"))
	for _, want := range []string{"From     " + filepath.Join(dir, "kept.txt"), "Owner    user (", "Inode    "} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
}

// holdReads is a drop for sendDropping that keeps the panel's reads in *held.
func holdReads(held *[]tea.Msg) func(tea.Msg) bool {
	return func(msg tea.Msg) bool {
		switch msg.(type) {
		case panelReadMsg, previewDoneMsg:
			*held = append(*held, msg)
			return true
		}
		return false
	}
}

// A read asked for before the panel was turned off and on again, or in the other mode, is
// never shown.
func TestPanelDropsAReadOfAnEarlierToggle(t *testing.T) {
	var held []tea.Msg
	m := sendDropping(t, cursorTo(t, fixtureModel(t), "notes.txt"), ctrlQ, holdReads(&held))
	m = send(t, m, ctrlQ) // Off
	m = send(t, cursorTo(t, m, "go.mod"), ctrlQ)
	if len(held) != 1 || !strings.Contains(panelText(m), "module example") {
		t.Fatalf("%d held, panel:\n%s", len(held), panelText(m))
	}
	m = send(t, m, held[0])
	if got := panelText(m); !strings.Contains(got, "module example") || strings.Contains(got, "Twin notes") {
		t.Fatalf("the read of the earlier toggle was shown:\n%s", got)
	}

	// Ctrl+Q, then Ctrl+L with the quick view's read on its way. An empty cache, so that
	// go.mod is read, not shown at once.
	held = nil
	m.previews = newPreviewRunner()
	m = sendDropping(t, send(t, m, ctrlQ), ctrlQ, holdReads(&held))
	m = send(t, m, ctrlL)
	m = send(t, m, held[0])
	if m.panel.mode != panelInfo || m.panel.key.mode != panelInfo || m.panel.quick != "" || !strings.Contains(panelText(m), "Info: go.mod") {
		t.Fatalf("mode %v, shown %v, quick %q:\n%s", m.panel.mode, m.panel.key.mode, m.panel.quick, panelText(m))
	}
}

// Tabs change what the cursor is on: the panel reads it.
func TestPanelFollowsTabs(t *testing.T) {
	ctrlT := tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl}
	ctrlW := tea.KeyPressMsg{Code: 'w', Mod: tea.ModCtrl}
	ctrlTab := tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModCtrl}
	m := send(t, cursorTo(t, fixtureModel(t), "notes.txt"), ctrlQ)
	m = send(t, m, ctrlT)
	if got := panelText(m); !strings.Contains(got, "Twin notes") {
		t.Fatalf("new tab:\n%s", got)
	}
	m = send(t, cursorTo(t, m, "go.mod"), press(tea.KeyRight))
	if got := panelText(m); !strings.Contains(got, "module example") {
		t.Fatalf("go.mod in the new tab:\n%s", got)
	}
	m = send(t, m, ctrlTab) // The first tab, on notes.txt
	if got := panelText(m); !strings.Contains(got, "Twin notes") {
		t.Fatalf("Ctrl+Tab:\n%s", got)
	}
	m = send(t, m, ctrlW) // Closes it: the other tab, on go.mod
	if got := panelText(m); !strings.Contains(got, "module example") {
		t.Fatalf("Ctrl+W:\n%s", got)
	}
}

// A dialog opened while the panel has the keyboard takes the keys; closed, the panel has
// them again.
func TestDialogOverTheFocusedPanel(t *testing.T) {
	files := map[string]string{"/d/long.txt": strings.Repeat("line\n", 99) + "last", "/e/x": ""}
	m := goldenModel(t, 80, 24, newFixtureFS(files), "/d", "/e")
	m = send(t, cursorTo(t, m, "long.txt"), ctrlQ)
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, press(tea.KeyF9))
	m = send(t, m, press(tea.KeyDown))
	if m.panel.scrollY != 0 {
		t.Fatalf("the palette's key scrolled the panel to %d", m.panel.scrollY)
	}
	m = send(t, m, press(tea.KeyEscape))
	if top(m) != nil || !m.panel.focused {
		t.Fatalf("after the palette: %T open, focused %v", top(m), m.panel.focused)
	}
	m = send(t, m, press(tea.KeyDown))
	if m.panel.scrollY != 1 {
		t.Fatalf("Down after the palette: scroll %d", m.panel.scrollY)
	}
}

// A new size wraps the text again and keeps the scroll within it.
func TestPanelResize(t *testing.T) {
	files := map[string]string{"/d/long.txt": strings.Repeat("word ", 400), "/e/x": ""}
	m := goldenModel(t, 80, 24, newFixtureFS(files), "/d", "/e")
	m = send(t, cursorTo(t, m, "long.txt"), ctrlQ)
	m = send(t, send(t, m, press(tea.KeyTab)), press(tea.KeyEnd))
	before, scroll := len(m.panel.lines), m.panel.scrollY
	if scroll == 0 {
		t.Fatal("nothing to scroll")
	}
	m = send(t, m, tea.WindowSizeMsg{Width: 200, Height: 40})
	if m.panel.wrapWidth != m.panelTextWidth() || len(m.panel.lines) >= before {
		t.Fatalf("not wrapped again: width %d for %d, %d lines from %d", m.panel.wrapWidth, m.panelTextWidth(), len(m.panel.lines), before)
	}
	if want := max(len(m.panel.lines)-m.rightPane.height, 0); m.panel.scrollY != want {
		t.Fatalf("scroll %d, want %d", m.panel.scrollY, want)
	}
}

// A reload that finds the file changed reads it again, keeping the scroll.
func TestPanelReadsAChangedFileAgain(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, strings.Repeat("line\n", 100), "long.txt")
	m := newTestModel(t, dir, t.TempDir())
	m = send(t, cursorTo(t, m, "long.txt"), ctrlQ)
	m = send(t, send(t, m, press(tea.KeyTab)), press(tea.KeyPgDown))
	scroll := m.panel.scrollY
	writeFiles(t, dir, strings.Repeat("line\n", 100)+"appended", "long.txt")
	m = send(t, m, ctrlR) // Reread, which the panel lets through
	if !strings.Contains(m.panel.quick, "appended") || m.panel.scrollY != scroll {
		t.Fatalf("scroll %d (was %d), read again: %v", m.panel.scrollY, scroll, strings.Contains(m.panel.quick, "appended"))
	}
}
