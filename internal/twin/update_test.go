package twin

import (
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func init() {
	toastDuration = 0 // send runs every command synchronously, including the toast timer
	launch = func(_ string, argv []string) error { return fmt.Errorf("tests never start programs: %q", argv) }
	execProcess = func(c *exec.Cmd, _ tea.ExecCallback) tea.Cmd {
		panic("tests never take over the terminal: " + c.String())
	}
	execPlugin = func(tea.ExecCommand, tea.ExecCallback) tea.Cmd {
		panic("tests never take over the terminal for a plugin")
	}
	pluginFlush = func(io.Reader) {}                   // Never the terminal the tests run in
	mountsFile = os.DevNull                            // No drives, unless a test writes its own list (fakeMounts)
	writeClipboard = func(string) error { return nil } // Never the user's clipboard
	// The same owner and free space on every machine, for the status bar and the headers.
	lookupUser = func(string) (string, error) { return "user", nil }
	diskFree = func(string) (int64, error) { return testFreeSpace, nil }
}

// testFreeSpace is the free space of every local directory in the tests.
const testFreeSpace = 41 << 30

// fakeMounts makes the drives the mount points given, in the format of /proc/mounts.
func fakeMounts(t *testing.T, mountPoints ...string) {
	t.Helper()
	var content strings.Builder
	for _, p := range mountPoints {
		fmt.Fprintf(&content, "/dev/sdz1 %s ext4 rw 0 0\n", p)
	}
	path := filepath.Join(t.TempDir(), "mounts")
	if err := os.WriteFile(path, []byte(content.String()), 0644); err != nil {
		t.Fatal(err)
	}
	old := mountsFile
	mountsFile = path
	t.Cleanup(func() { mountsFile = old })
}

// newTestModel builds a model with the left (active) pane on left and the right pane on
// right, both already loaded.
func newTestModel(t *testing.T, left, right string) model {
	t.Helper()
	m := newModel(left, right)
	// Some snapshots are of local files with fixed times (fixLocal), so their ages are fixed too.
	m.now = goldenNow
	m.keyClock = steppingClock()                             // Keys come long enough apart to answer a dialog at once
	m = send(t, m, tea.WindowSizeMsg{Width: 84, Height: 28}) // Panes of 40×24
	return send(t, m, m.Init()())
}

// steppingClock is a clock that moves on a second at every reading, so that every key of
// a test comes past conflictGuard. It is read only by Update, on one goroutine.
func steppingClock() func() time.Time {
	t := goldenNow()
	return func() time.Time {
		t = t.Add(time.Second)
		return t
	}
}

// send feeds msg to Update and keeps running the returned commands, as the Bubble Tea
// runtime would, until nothing is left to do.
func send(t *testing.T, m model, msg tea.Msg) model {
	t.Helper()
	return sendDropping(t, m, msg, nil)
}

// sendDropping is send, except that the messages drop reports are not applied.
func sendDropping(t *testing.T, m model, msg tea.Msg, drop func(tea.Msg) bool) model {
	t.Helper()
	queue := []tea.Msg{msg}
	for len(queue) > 0 {
		msg, queue = queue[0], queue[1:]
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, c := range batch {
				if c != nil {
					queue = append(queue, c())
				}
			}
			continue
		}
		if drop != nil && drop(msg) {
			continue
		}
		next, cmd := m.Update(msg)
		m = next.(model)
		if cmd != nil {
			queue = append(queue, cmd())
		}
	}
	return m
}

// key types r; alt presses Alt+r; press presses a key that types nothing, such as
// tea.KeyEnter or tea.KeyDown.
func key(r rune) tea.KeyPressMsg      { return tea.KeyPressMsg{Code: r, Text: string(r)} }
func alt(r rune) tea.KeyPressMsg      { return tea.KeyPressMsg{Code: r, Mod: tea.ModAlt} }
func press(code rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: code} }

// delKey deletes for good (Shift+F8), trashKey moves to the trash (F8).
var (
	delKey   = tea.KeyPressMsg{Code: tea.KeyF8, Mod: tea.ModShift}
	trashKey = press(tea.KeyF8)
)

// typeText types s one character at a time.
func typeText(t *testing.T, m model, s string) model {
	t.Helper()
	for _, r := range s {
		m = send(t, m, key(r))
	}
	return m
}

// top is the modal that owns the keyboard, nil when the panes do.
func top(m model) modal {
	if len(m.modals) == 0 {
		return nil
	}
	return m.modals[len(m.modals)-1]
}

// cursorTo puts the left pane's cursor on name.
func cursorTo(t *testing.T, m model, name string) model {
	t.Helper()
	for i, f := range m.leftPane.files {
		if f.Name == name {
			m.leftPane.cursor = i
			return m
		}
	}
	t.Fatalf("%s not in left pane", name)
	return m
}

func TestDeleteOnParentEntryDoesNothing(t *testing.T) {
	parent := t.TempDir()
	child := filepath.Join(parent, "child")
	if err := os.Mkdir(child, 0755); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, child, child) // cursor starts on ".."

	m = send(t, m, delKey)
	if top(m) != nil {
		t.Fatalf("%T opened for '..'", top(m))
	}
	send(t, m, key('y')) // Would answer a prompt, had one opened
	if _, err := os.Stat(parent); err != nil {
		t.Fatalf("parent directory gone: %v", err)
	}
}

func TestInsertDoesNotSelectParent(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)

	m = send(t, m, press(tea.KeyInsert))
	if len(m.leftPane.selected) != 0 {
		t.Fatalf("'..' got selected: %v", m.leftPane.selected)
	}
}

func TestCopyWithinSameDirectoryKeepsContent(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "d")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "keep", "a")
	writeFiles(t, parent, "keep", "p")
	m := newTestModel(t, dir, dir)

	for _, name := range []string{"a", ".."} {
		m = cursorTo(t, m, name)
		m = send(t, m, alt('c'))
		if _, ok := top(m).(conflictModal); ok {
			t.Fatalf("%s: offered to overwrite a file with itself", name)
		}
		m = send(t, m, key('y'))
	}
	if got := readFile(t, filepath.Join(dir, "a")); got != "keep" {
		t.Fatalf("a truncated to %q", got)
	}
	if got := readFile(t, filepath.Join(parent, "p")); got != "keep" {
		t.Fatalf("p truncated to %q", got)
	}
}

func TestConflictsAreDecidedPerFile(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "a", "b", "c")
	writeFiles(t, dst, "old", "b", "c")
	m := newTestModel(t, src, dst)
	for _, f := range m.leftPane.files[1:] {
		m.leftPane.selected[f.Path] = f.ID
	}

	m = send(t, m, alt('c'))
	if c, ok := top(m).(conflictModal); !ok || len(c.conflicts) != 2 {
		t.Fatalf("expected two conflicts, got %+v", top(m))
	}
	if _, err := os.Stat(filepath.Join(dst, "a")); err == nil {
		t.Fatal("batch ran before conflicts were resolved")
	}

	m = send(t, m, key('n')) // keep b
	if _, ok := top(m).(conflictModal); !ok {
		t.Fatal("prompt closed after the first answer")
	}
	m = send(t, m, key('o')) // overwrite c
	if top(m) != nil {
		t.Fatal("prompt still open after the last answer")
	}

	want := map[string]string{"a": "new", "b": "old", "c": "new"}
	for name, content := range want {
		if got := readFile(t, filepath.Join(dst, name)); got != content {
			t.Errorf("%s: got %q, want %q", name, got, content)
		}
	}
}

func TestMoveSkipAllStillMovesCleanFiles(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "a", "b", "c")
	writeFiles(t, dst, "old", "b", "c")
	m := newTestModel(t, src, dst)
	for _, f := range m.leftPane.files[1:] {
		m.leftPane.selected[f.Path] = f.ID
	}

	m = send(t, m, alt('m'))
	m = send(t, m, press(tea.KeyTab)) // Apply to all
	m = send(t, m, key('s'))

	if got := readFile(t, filepath.Join(dst, "a")); got != "new" {
		t.Fatalf("a not moved: %q", got)
	}
	for _, name := range []string{"b", "c"} {
		if got := readFile(t, filepath.Join(src, name)); got != "new" {
			t.Errorf("%s should stay in source: %q", name, got)
		}
		if got := readFile(t, filepath.Join(dst, name)); got != "old" {
			t.Errorf("%s overwritten in destination: %q", name, got)
		}
	}
}

func TestEscCancelsWholeBatch(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "a", "b")
	writeFiles(t, dst, "old", "b")
	m := newTestModel(t, src, dst)
	for _, f := range m.leftPane.files[1:] {
		m.leftPane.selected[f.Path] = f.ID
	}

	m = send(t, m, alt('c'))
	m = send(t, m, press(tea.KeyEscape))

	if top(m) != nil {
		t.Fatal("pending operation not cleared")
	}
	if _, err := os.Stat(filepath.Join(dst, "a")); err == nil {
		t.Fatal("a copied despite cancel")
	}
}

func TestEnteringUnreadableDirectoryKeepsPaneWhereItWas(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any directory")
	}
	dir := t.TempDir()
	locked := filepath.Join(dir, "locked")
	if err := os.Mkdir(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0755) })
	m := newTestModel(t, dir, dir)
	before := len(m.leftPane.files)

	m = cursorTo(t, m, "locked")
	m = send(t, m, press(tea.KeyEnter))

	if m.leftPane.path != dir || len(m.leftPane.files) != before {
		t.Fatalf("pane moved to %s with %d entries", m.leftPane.path, len(m.leftPane.files))
	}
	if m.leftPane.files[m.leftPane.cursor].Name != "locked" {
		t.Fatal("cursor lost its place")
	}
	if len(m.errLog) != 1 {
		t.Fatalf("expected the failure in the log, got %+v", m.errLog)
	}
}

func TestFailedReloadStillOffersParent(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "gone")
	if err := os.Mkdir(dir, 0755); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "x", "a", "b")
	m := newTestModel(t, dir, dir)
	m.leftPane.cursor = 2
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}

	m = reload(t, m, "")
	if len(m.leftPane.files) != 1 || !m.leftPane.files[0].IsParent || m.leftPane.cursor != 0 {
		t.Fatalf("expected only '..' under the cursor, got %+v at %d", m.leftPane.files, m.leftPane.cursor)
	}
	m = send(t, m, press(tea.KeyEnter))
	if m.leftPane.path != parent {
		t.Fatalf("could not go up: pane at %s", m.leftPane.path)
	}
}

func TestErrorsAreLoggedAndShownUntilExpired(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	m := newTestModel(t, dir, dir)

	m = cursorTo(t, m, "a")
	m = send(t, m, alt('c')) // Same directory: rejected
	if len(m.errLog) != 1 {
		t.Fatalf("rejected copy not logged: %+v", m.errLog)
	}
	if m.toast != "" {
		t.Fatalf("toast outlived its timer: %q", m.toast)
	}

	// An older timer must not clear a newer toast.
	m.reportError(os.ErrPermission)
	stale := toastExpiredMsg{id: m.toastID}
	m.reportError(os.ErrNotExist)
	next, _ := m.Update(stale)
	if m = next.(model); m.toast == "" {
		t.Fatal("newer toast cleared by an older timer")
	}
}

func TestSymlinkedDirectory(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.Mkdir(target, 0755); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, target, "keep", "inside")
	if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)

	m = cursorTo(t, m, "link")
	m = send(t, m, press(tea.KeyEnter))
	if m.leftPane.path != filepath.Join(dir, "link") {
		t.Fatalf("Enter did not enter the link: pane at %s", m.leftPane.path)
	}
	m = send(t, m, press(tea.KeyEnter)) // ".." back out, focused on the link
	if f := m.leftPane.files[m.leftPane.cursor]; f.Name != "link" {
		t.Fatalf("cursor on %s after going up", f.Name)
	}

	m = send(t, m, delKey)
	m = send(t, m, key('y'))
	if _, err := os.Lstat(filepath.Join(dir, "link")); !os.IsNotExist(err) {
		t.Fatal("link not deleted")
	}
	if got := readFile(t, filepath.Join(target, "inside")); got != "keep" {
		t.Fatalf("deleting the link touched its target: %q", got)
	}
}

func TestModalsOwnTheKeyboard(t *testing.T) {
	// Each of these would act on the panes: move the cursor, delete, quick search, switch
	// panes, add a favorite.
	leaks := []tea.Msg{press(tea.KeyDown), delKey, key('b'), press(tea.KeyTab), alt('a'), tea.PasteMsg{Content: "b"}}

	tests := []struct {
		name string
		keys []tea.Msg // Open the modal, with the cursor on "a"
	}{
		{"new folder", []tea.Msg{alt('n')}},
		{"delete", []tea.Msg{delKey}},
		{"overwrite", []tea.Msg{alt('c')}},
		{"preview", []tea.Msg{alt('v')}},
		{"favorites", []tea.Msg{alt('f')}},
		{"remove favorite", []tea.Msg{alt('f'), key('d')}},
		{"error log", []tea.Msg{alt('l')}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src, dst := t.TempDir(), t.TempDir()
			writeFiles(t, src, "x", "a", "b")
			writeFiles(t, dst, "x", "a")
			m := cursorTo(t, newTestModel(t, src, dst), "a")
			m.favorites = []string{src, dst}
			for _, msg := range tt.keys {
				m = send(t, m, msg)
			}
			opened, depth, cursor := top(m), len(m.modals), m.leftPane.cursor
			if opened == nil {
				t.Fatal("no modal opened")
			}

			for _, msg := range leaks {
				m = send(t, m, msg)
			}
			if got := top(m); len(m.modals) != depth || fmt.Sprintf("%T", got) != fmt.Sprintf("%T", opened) {
				t.Fatalf("stack changed: %d modals, %T on top", len(m.modals), got)
			}
			if m.leftPane.cursor != cursor || m.leftPane.search.Value() != "" || !m.leftPane.active || len(m.favorites) != 2 {
				t.Fatalf("keys leaked to the panes: cursor %d, search %q, favorites %v", m.leftPane.cursor, m.leftPane.search.Value(), m.favorites)
			}
			if _, err := os.Stat(filepath.Join(src, "a")); err != nil {
				t.Fatalf("a gone: %v", err)
			}
		})
	}
}

func TestShortcutsWorkInAnyLayout(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	if !m.View().KeyboardEnhancements.ReportAlternateKeys {
		t.Fatal("the view does not ask the terminal for alternate keys")
	}

	// With the Kitty keyboard protocol and alternate keys, a key reports what it types and
	// the key at the same place on a US layout. Alt+A on AZERTY sits where US has Q.
	m = send(t, m, tea.KeyPressMsg{Code: 'a', BaseCode: 'q', Mod: tea.ModAlt})
	if m.quitting || len(m.favorites) != 1 {
		t.Fatalf("AZERTY Alt+A: quitting %v, favorites %v; want Add Fav", m.quitting, m.favorites)
	}
	// Alt+F on a Hebrew layout types כ.
	m = send(t, m, tea.KeyPressMsg{Code: 'כ', BaseCode: 'f', Mod: tea.ModAlt})
	if _, ok := top(m).(favoritesModal); !ok {
		t.Fatalf("Hebrew Alt+F opened %T, want the favorites", top(m))
	}
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, tea.KeyPressMsg{Code: 'ב', BaseCode: 'c', Mod: tea.ModCtrl})
	if !m.quitting {
		t.Fatal("Hebrew Ctrl+C did not quit")
	}
}

func TestDialogOverFavoritesReturnsToTheList(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "other")
	m := newTestModel(t, dir, dir)
	m.favorites = []string{dir, other}

	m = send(t, m, alt('f'))
	m = send(t, m, press(tea.KeyDown))
	m = send(t, m, key('d'))
	if _, ok := top(m).(confirmModal); !ok || len(m.modals) != 2 {
		t.Fatalf("expected a confirm over the favorites, got %d modals, %T on top", len(m.modals), top(m))
	}
	// The screen is cut to the terminal, and the question names a temporary path of any
	// length: the status bar has it whole.
	if screen := m.render(); !strings.Contains(screen, "Favorites") || !strings.Contains(screen, "Remove '") ||
		!strings.Contains(m.statusBarView(), "Remove '"+other) {
		t.Fatalf("the list and the question should both show:\n%s", screen)
	}

	m = send(t, m, press(tea.KeyEscape)) // No: back to the list, where it was
	if f, ok := top(m).(favoritesModal); !ok || f.cursor != 1 || len(m.favorites) != 2 {
		t.Fatalf("expected the list on %s, got %+v with %v", other, top(m), m.favorites)
	}

	m = send(t, m, key('d'))
	m = send(t, m, key('y'))
	if _, ok := top(m).(favoritesModal); !ok || len(m.favorites) != 1 || m.favorites[0] != dir {
		t.Fatalf("expected the list without %s, got %T with %v", other, top(m), m.favorites)
	}
	m = send(t, m, press(tea.KeyEnter)) // The cursor stayed in the shorter list: on the trash
	if top(m) != nil || m.leftPane.path != trashRoot {
		t.Fatalf("Enter on the trash: %T open, pane at %s", top(m), m.leftPane.path)
	}
}

func TestNewFolderTakesAnyScriptAndPaste(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)

	m = send(t, m, alt('n'))
	m = typeText(t, m, "תיקיה")
	m = send(t, m, press(tea.KeyBackspace))           // One letter, not one byte
	m = send(t, m, tea.PasteMsg{Content: " новая\n"}) // Copied with its line break
	m = send(t, m, press(tea.KeyEnter))

	const want = "תיקי новая"
	if info, err := os.Stat(filepath.Join(dir, want)); err != nil || !info.IsDir() {
		t.Fatalf("%q not created: %v", want, err)
	}
	if f := m.leftPane.files[m.leftPane.cursor]; f.Name != want {
		t.Fatalf("cursor on %q", f.Name)
	}
}

func TestNewFolderWithoutNameDoesNothing(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)

	m = send(t, m, alt('n'))
	m = send(t, m, press(tea.KeyEnter))
	if top(m) != nil || len(m.errLog) != 0 {
		t.Fatalf("empty name: %T open, log %+v", top(m), m.errLog)
	}
}

func TestQuickSearchTakesAnyScript(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "abc", "шум", "שלום")
	m := newTestModel(t, dir, dir)
	cursorName := func() string { return m.leftPane.files[m.leftPane.cursor].Name }

	m = typeText(t, m, "של")
	if cursorName() != "שלום" {
		t.Fatalf("של: cursor on %q", cursorName())
	}
	m = send(t, m, press(tea.KeyBackspace))
	m = send(t, m, press(tea.KeyBackspace))
	if q := m.leftPane.search.Value(); q != "" {
		t.Fatalf("query %q after deleting both letters", q)
	}
	m = send(t, m, tea.PasteMsg{Content: "шу\n"})
	if q := m.leftPane.search.Value(); q != "шу" || cursorName() != "шум" {
		t.Fatalf("pasted шу: query %q, cursor on %q", q, cursorName())
	}
	m = send(t, m, press(tea.KeyEscape))
	if q := m.leftPane.search.Value(); q != "" {
		t.Fatalf("Esc left the query %q", q)
	}
}

func TestStalePreviewIsIgnored(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "first", "a")
	writeFiles(t, dir, "second", "b")
	m := newTestModel(t, dir, dir)

	m = send(t, m, alt('v')) // On "..": nothing to show
	if top(m) != nil {
		t.Fatalf("%T opened on '..'", top(m))
	}
	// The preview of a, closed before its file was read, reports back late.
	var late []tea.Msg
	m = sendDropping(t, cursorTo(t, m, "a"), alt('v'), func(msg tea.Msg) bool {
		if d, ok := msg.(previewDoneMsg); ok {
			late = append(late, d)
			return true
		}
		return false
	})
	m = send(t, m, key('q'))
	m = send(t, cursorTo(t, m, "b"), alt('v'))
	if len(late) != 1 {
		t.Fatalf("%d previews held", len(late))
	}
	m = send(t, m, late[0])
	if p, ok := top(m).(previewModal); !ok || strings.Join(p.content, "\n") != "second" {
		t.Fatalf("expected the preview of b, got %+v", top(m))
	}
	m = send(t, m, key('q'))
	if top(m) != nil {
		t.Fatal("preview did not close")
	}
}

// The screen must fill the terminal exactly: Lip Gloss v2 counts borders in a style's width
// and height, v1 did not. (The hint bar may be wider; the terminal clips it.)
func TestLayoutFillsTheTerminal(t *testing.T) {
	const width, height = 84, 28
	dir := t.TempDir()
	writeFiles(t, dir, "line\n", "a")
	for _, keys := range [][]tea.Msg{nil, {alt('f')}, {alt('l')}, {alt('v')}, {alt('n')}, {delKey}} {
		m := cursorTo(t, newTestModel(t, dir, dir), "a")
		m.favorites = []string{dir}
		for _, msg := range keys {
			m = send(t, m, msg)
		}
		for _, active := range []bool{true, false} {
			m.leftPane.active, m.rightPane.active = active, !active
			if h := lipgloss.Height(m.render()); h != height {
				t.Errorf("%T: %d lines on a %d-line terminal", top(m), h, height)
			}
			panes := m.panesView()
			if w, h := lipgloss.Width(panes), lipgloss.Height(panes); w != width || h != m.leftPane.height+2 {
				t.Errorf("%T: panes are %d×%d, want %d×%d", top(m), w, h, width, m.leftPane.height+2)
			}
		}
	}
}

// On an odd width the right pane takes the column the halves leave over, and a terminal
// too small for anything still renders without a panic.
func TestLayoutOnOddAndTinyTerminals(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "line\n", "a")
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	m = send(t, m, tea.WindowSizeMsg{Width: 85, Height: 28})
	if lw, _ := m.leftPane.boxSize(); lw != 42 {
		t.Errorf("left pane is %d wide on 85 columns, want 42", lw)
	}
	if rw, _ := m.rightPane.boxSize(); rw != 43 {
		t.Errorf("right pane is %d wide on 85 columns, want 43", rw)
	}
	if m.leftPane.height != 24 || m.rightPane.height != 24 { // 28 less the bars (2) and the borders (2)
		t.Errorf("panes are %d and %d high on 28 lines, want 24", m.leftPane.height, m.rightPane.height)
	}
	if w, h := lipgloss.Width(m.panesView()), lipgloss.Height(m.render()); w != 85 || h != 28 {
		t.Errorf("screen is %d×%d, want 85×28", w, h)
	}

	m.favorites = []string{dir}
	for _, size := range []tea.WindowSizeMsg{{Width: 20, Height: 5}, {Width: 1, Height: 1}, {}} {
		for _, keys := range [][]tea.Msg{nil, {alt('f')}, {alt('l')}, {alt('v')}, {alt('n')}} {
			m := send(t, m, size)
			for _, msg := range append(keys, press(tea.KeyDown), press(tea.KeyPgDown)) {
				m = send(t, m, msg)
			}
			if m.leftPane.width < 0 || m.leftPane.height < 0 || m.rightPane.width < 0 || m.rightPane.height < 0 {
				t.Errorf("%dx%d: negative pane size %d×%d, %d×%d", size.Width, size.Height,
					m.leftPane.width, m.leftPane.height, m.rightPane.width, m.rightPane.height)
			}
			m.View()
		}
	}
}

// After the terminal shrinks, the cursor is still on a visible row.
func TestShrinkKeepsTheCursorInView(t *testing.T) {
	dir := t.TempDir()
	for i := range 40 {
		writeFiles(t, dir, "", fmt.Sprintf("f%02d", i))
	}
	m := newTestModel(t, dir, dir)
	m.leftPane.cursor = 30
	m.leftPane.followCursor()
	m.rightPane.cursor = 30
	m.rightPane.followCursor()
	m = send(t, m, tea.WindowSizeMsg{Width: 84, Height: 15})
	for _, p := range []pane{m.leftPane, m.rightPane} {
		if p.cursor < p.viewportY || p.cursor >= p.viewportY+p.listRows() {
			t.Errorf("pane %d: cursor %d out of rows %d..%d", p.id, p.cursor, p.viewportY, p.viewportY+p.listRows()-1)
		}
		if !strings.Contains(p.view(&m.styles, m.listing()), "f29") {
			t.Errorf("pane %d: the file under the cursor is not drawn", p.id)
		}
	}
}

// A path wider than the pane is cut at its start, so it takes one line and the screen keeps
// its height.
func TestLongPathKeepsToOneLine(t *testing.T) {
	dir := t.TempDir()
	deep := filepath.Join(dir, strings.Repeat("long-directory-name/", 6), "leaf")
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, deep, deep)
	m = send(t, m, tea.WindowSizeMsg{Width: 60, Height: 20})
	if h := lipgloss.Height(m.render()); h != 20 {
		t.Errorf("%d lines on a 20-line terminal", h)
	}
	header := ansi.Strip(strings.Split(m.leftPane.view(&m.styles, m.listing()), "\n")[0]) // The top border
	if !strings.Contains(header, "/l/l/l/l/l/l/leaf ") {
		t.Errorf("header %q does not shorten the path to its last directory", header)
	}
}

func TestConflictsWaitForTheDialogOpenWhilePlanning(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "new", "b")
	writeFiles(t, dst, "old", "b")
	m := cursorTo(t, newTestModel(t, src, dst), "b")

	next, plan := m.Update(alt('c')) // The batch is still being checked...
	m = send(t, next.(model), alt('n'))
	m = send(t, m, plan()) // ...and the plan comes back while a folder name is typed
	m = typeText(t, m, "archive")

	if got := readFile(t, filepath.Join(dst, "b")); got != "old" {
		t.Fatalf("the folder name answered the overwrite question: b is %q", got)
	}
	if in, ok := top(m).(inputModal); !ok || in.input.Value() != "archive" {
		t.Fatalf("expected the folder prompt with archive, got %+v", top(m))
	}
	if screen := m.render(); strings.Contains(screen, "Overwrite") || strings.Contains(screen, "conflict 1 of 1") || strings.Contains(screen, "b exists") {
		t.Fatal("the overwrite question shows while its keys go to the folder prompt")
	}

	m = send(t, m, press(tea.KeyEnter))
	if _, err := os.Stat(filepath.Join(src, "archive")); err != nil {
		t.Fatalf("folder not created: %v", err)
	}
	if _, ok := top(m).(conflictModal); !ok || !strings.Contains(m.render(), "b exists") {
		t.Fatalf("expected the overwrite question once the prompt closed, got %T", top(m))
	}
	m = send(t, m, key('n'))
	if top(m) != nil || readFile(t, filepath.Join(dst, "b")) != "old" {
		t.Fatalf("after n: %T open, b is %q", top(m), readFile(t, filepath.Join(dst, "b")))
	}
}

func TestOverwriteAll(t *testing.T) {
	for _, move := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		writeFiles(t, src, "new", "a", "b", "c")
		writeFiles(t, dst, "old", "b", "c")
		m := newTestModel(t, src, dst)
		for _, f := range m.leftPane.files[1:] {
			m.leftPane.selected[f.Path] = f.ID
		}

		op := alt('c')
		if move {
			op = alt('m')
		}
		m = send(t, m, op)
		m = send(t, m, key('n'))          // Keep b, then overwrite c and anything after it
		m = send(t, m, press(tea.KeyTab)) // Apply to all
		m = send(t, m, key('o'))

		if top(m) != nil {
			t.Fatalf("move %v: %T still open", move, top(m))
		}
		for name, want := range map[string]string{"a": "new", "b": "old", "c": "new"} {
			if got := readFile(t, filepath.Join(dst, name)); got != want {
				t.Errorf("move %v: %s is %q, want %q", move, name, got, want)
			}
		}
		for name, gone := range map[string]bool{"a": move, "b": false, "c": move} {
			if _, err := os.Stat(filepath.Join(src, name)); os.IsNotExist(err) != gone {
				t.Errorf("move %v: %s left in the source: %v", move, name, !gone)
			}
		}
	}
}

func TestFavoritesDrives(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	m.favorites = []string{dir}
	var drives []string
	for i := range 20 {
		drives = append(drives, fmt.Sprintf("/mnt/drive%02d", i))
	}
	fakeMounts(t, drives...) // Opening the favorites reads the drives

	m = send(t, m, alt('f'))
	m = send(t, m, press(tea.KeyEnd))
	m = send(t, m, key('d'))
	if !strings.Contains(m.render(), "Unmount '/mnt/drive19'? (y/n)") {
		t.Fatalf("no unmount question:\n%s", m.render())
	}
	m = send(t, m, key('n'))
	if f, ok := top(m).(favoritesModal); !ok || f.cursor != 21 { // After the favorite and the trash
		t.Fatalf("n did not return to the list on the drive: %+v", top(m))
	}

	// An unmount rereads the drives: fewer now.
	fakeMounts(t, "/mnt/drive00")
	m = send(t, m, driveUnmountedMsg{mounts: []string{"/mnt/drive19"}})
	if len(m.drives) != 1 {
		t.Fatalf("drives not reread: %v", m.drives)
	}
	if n := strings.Count(m.render(), "> "); n != 1 {
		t.Fatalf("%d entries under the cursor after the list shrank", n)
	}
}

func TestPreviewOfUnreadableFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any file")
	}
	dir := t.TempDir()
	writeFiles(t, dir, "secret", "locked")
	if err := os.Chmod(filepath.Join(dir, "locked"), 0); err != nil {
		t.Fatal(err)
	}
	m := cursorTo(t, newTestModel(t, dir, dir), "locked")

	m = send(t, m, alt('v'))
	if top(m) != nil || len(m.errLog) != 1 {
		t.Fatalf("expected the preview closed and the error logged: %T open, log %+v", top(m), m.errLog)
	}
}

// load lists dir of src in the left pane, or the right one, as navigation does.
func load(t *testing.T, m model, right bool, src Source, dir string) model {
	t.Helper()
	p := &m.leftPane
	if right {
		p = &m.rightPane
	}
	cmd := p.loadDirectoryCmd(src, dir, "") // Numbers the request in m before m is sent
	return send(t, m, cmd())
}

// reload lists the left pane's directory again, with the cursor on focusPath if given.
func reload(t *testing.T, m model, focusPath string) model {
	t.Helper()
	cmd := m.leftPane.reloadCmd(focusPath)
	return send(t, m, cmd())
}

// cursorName is the name of the entry under the cursor of p.
func cursorName(t *testing.T, p pane) string {
	t.Helper()
	f, ok := p.cursorFile()
	if !ok {
		t.Fatal("empty pane")
	}
	return f.Name
}

// hold sends msg to Update and returns the command it gives without running it, so that a
// test can act in between, as a user can while a command runs.
func hold(t *testing.T, m model, msg tea.Msg) (model, tea.Cmd) {
	t.Helper()
	next, cmd := m.Update(msg)
	if cmd == nil {
		t.Fatalf("%v gave no command", msg)
	}
	return next.(model), cmd
}

func TestReloadKeepsTheCursorOnItsFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "c", "d", "e")
	m := cursorTo(t, newTestModel(t, dir, dir), "d")

	writeFiles(t, dir, "x", "a", "b") // Sorted above the cursor
	m = reload(t, m, "")
	if got := cursorName(t, m.leftPane); got != "d" {
		t.Fatalf("cursor moved to %s", got)
	}

	// Gone: the cursor stays where it was, on what took its place.
	if err := os.Remove(filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	m = reload(t, m, "")
	if got := cursorName(t, m.leftPane); got != "e" {
		t.Fatalf("cursor on %s, want e", got)
	}

	// Gone at the end: the cursor stays in the listing.
	if err := os.Remove(filepath.Join(dir, "e")); err != nil {
		t.Fatal(err)
	}
	m = reload(t, m, "")
	if got := cursorName(t, m.leftPane); got != "c" {
		t.Fatalf("cursor on %s, want c", got)
	}

	// focusPath wins.
	m = reload(t, m, filepath.Join(dir, "a"))
	if got := cursorName(t, m.leftPane); got != "a" {
		t.Fatalf("cursor on %s, want a", got)
	}
}

func TestReloadKeepsTheCursorInView(t *testing.T) {
	dir := t.TempDir()
	for i := range 40 {
		writeFiles(t, dir, "x", fmt.Sprintf("f%02d", i))
	}
	m := cursorTo(t, newTestModel(t, dir, dir), "f39")
	m.leftPane.followCursor()

	for i := range 40 { // Push the cursor's file far down
		writeFiles(t, dir, "x", fmt.Sprintf("e%02d", i))
	}
	m = reload(t, m, "")
	p := m.leftPane
	if cursorName(t, p) != "f39" || p.cursor < p.viewportY || p.cursor >= p.viewportY+p.listRows() {
		t.Fatalf("cursor %d on %s, rows %d to %d", p.cursor, cursorName(t, p), p.viewportY, p.viewportY+p.listRows())
	}
}

func TestStaleListingIsDropped(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "a", "b")
	m := newTestModel(t, dir, dir)

	slow := m.leftPane.loadDirectoryCmd(localFS{}, filepath.Join(dir, "a"), "")
	fast := m.leftPane.loadDirectoryCmd(localFS{}, filepath.Join(dir, "b"), "")
	m = send(t, m, fast())
	m = send(t, m, slow()) // Arrives last, but was asked for first
	if m.leftPane.path != filepath.Join(dir, "b") {
		t.Fatalf("pane moved back to %s", m.leftPane.path)
	}

	// A stale listing's error is still reported.
	missing := m.leftPane.loadDirectoryCmd(localFS{}, filepath.Join(dir, "missing"), "")
	m = reload(t, m, "")
	m = send(t, m, missing())
	if m.leftPane.path != filepath.Join(dir, "b") || len(m.errLog) != 1 {
		t.Fatalf("pane at %s, log %+v", m.leftPane.path, m.errLog)
	}

	// A stale reload does not undo a newer one either.
	writeFiles(t, filepath.Join(dir, "b"), "x", "old")
	stale := m.leftPane.reloadCmd("")().(directoryLoadedMsg)
	writeFiles(t, filepath.Join(dir, "b"), "x", "new")
	m = reload(t, m, "")
	m = send(t, m, stale)
	if got := names(m.leftPane.files); got != ".. new old" {
		t.Fatalf("listing %q", got)
	}
}

func TestDeleteReloadsItsPaneAfterSwitching(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	writeFiles(t, dir, "x", "a", "b", "c")
	writeFiles(t, other, "x", "o1", "o2")
	m := cursorTo(t, newTestModel(t, dir, other), "b")
	m.rightPane.cursor = 2 // o2

	m = send(t, m, delKey)
	m, cmd := hold(t, m, key('y'))
	m = send(t, m, press(tea.KeyTab)) // The right pane is active when the result arrives
	m = send(t, m, cmd())

	if got := names(m.leftPane.files); got != ".. a c" {
		t.Fatalf("left pane not reloaded: %q", got)
	}
	if got := cursorName(t, m.leftPane); got != "c" {
		t.Fatalf("cursor on %s, want the next file c", got)
	}
	if got := cursorName(t, m.rightPane); got != "o2" {
		t.Fatalf("right pane's cursor moved to %s", got)
	}
}

func TestDeleteFocusesTheNearestSurvivor(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b", "c", "d")
	m := newTestModel(t, dir, dir) // Both panes on the directory

	// The last file: the cursor goes up.
	m = cursorTo(t, m, "d")
	m.rightPane.cursor = 3 // c, which stays
	m = send(t, m, delKey)
	m = send(t, m, key('y'))
	if got := cursorName(t, m.leftPane); got != "c" {
		t.Fatalf("cursor on %s, want c", got)
	}
	if got := names(m.rightPane.files); got != ".. a b c" || cursorName(t, m.rightPane) != "c" {
		t.Fatalf("other pane on the directory: %q, cursor on %s", got, cursorName(t, m.rightPane))
	}

	// A selection around the cursor: the next file left below it is too far, the one above
	// is nearer.
	m = cursorTo(t, m, "b")
	m = send(t, m, press(tea.KeyInsert)) // b
	m = send(t, m, press(tea.KeyInsert)) // c
	m = cursorTo(t, m, "b")
	m = send(t, m, delKey)
	m = send(t, m, key('y'))
	if got := cursorName(t, m.leftPane); got != "a" {
		t.Fatalf("cursor on %s, want a", got)
	}

	// A file deleted above the cursor shifts the listing: the cursor follows its neighbour,
	// not its place.
	writeFiles(t, dir, "x", "b", "c", "d", "e")
	m = reload(t, m, "")
	m = cursorTo(t, m, "a")
	m = send(t, m, press(tea.KeyInsert)) // a
	m = cursorTo(t, m, "c")
	m = send(t, m, press(tea.KeyInsert)) // c
	m = cursorTo(t, m, "c")
	m = send(t, m, delKey)
	m = send(t, m, key('y'))
	if got := cursorName(t, m.leftPane); got != "d" {
		t.Fatalf("cursor on %s, want d", got)
	}
}

func TestDeleteFailuresAreLoggedOneEach(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete anything")
	}
	dir := t.TempDir()
	mkdirs(t, dir, "x/inside", "y/inside")
	writeFiles(t, dir, "z", "z")
	for _, d := range []string{"x", "y"} {
		path := filepath.Join(dir, d)
		if err := os.Chmod(path, 0555); err != nil { // Its entry cannot be removed
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(path, 0755) })
	}
	m := newTestModel(t, dir, dir)
	for _, name := range []string{"x", "y", "z"} {
		m = cursorTo(t, m, name)
		m = send(t, m, press(tea.KeyInsert))
	}

	m = send(t, m, delKey)
	m = send(t, m, key('y'))
	if len(m.errLog) != 2 || !strings.HasPrefix(m.errLog[0].text, "delete x: ") || !strings.HasPrefix(m.errLog[1].text, "delete y: ") {
		t.Fatalf("expected a log line for x and one for y, got %+v", m.errLog)
	}
	if _, err := os.Lstat(filepath.Join(dir, "z")); !os.IsNotExist(err) {
		t.Fatalf("z not deleted after the failures: %v", err)
	}
	if got := names(m.leftPane.files); got != ".. x y" {
		t.Fatalf("listing %q", got)
	}
}

func TestNewFolderReloadsItsPaneAfterSwitching(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	m := newTestModel(t, dir, other)

	m = send(t, m, alt('n'))
	m = typeText(t, m, "new")
	m, cmd := hold(t, m, press(tea.KeyEnter))
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, cmd())

	if got := cursorName(t, m.leftPane); got != "new" {
		t.Fatalf("left pane's cursor on %s, want new", got)
	}
	if got := names(m.rightPane.files); got != ".." {
		t.Fatalf("right pane got %q", got)
	}
}

func TestSelectionOfVanishedFileIsDropped(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	m = send(t, m, press(tea.KeyInsert))

	a := filepath.Join(dir, "a")
	if err := os.Remove(a); err != nil {
		t.Fatal(err)
	}
	m = reload(t, m, "")
	writeFiles(t, dir, "other", "a") // Another file under the same name
	m = reload(t, m, "")
	if len(m.leftPane.selected) != 0 {
		t.Fatalf("the new a came back selected: %v", m.leftPane.selected)
	}
}

func TestFavoritesReadTheDrivesWhenOpened(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	fakeMounts(t, `/run/media/me/USB\040Stick`)

	m = send(t, m, alt('f'))
	if len(m.drives) != 1 || m.drives[0] != "/run/media/me/USB Stick" || !strings.Contains(m.render(), "/run/media/me/USB Stick") {
		t.Fatalf("drives %q", m.drives)
	}
}

func TestReloadIsNotLostToAFailedNavigation(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	m := newTestModel(t, dir, dir)

	writeFiles(t, dir, "x", "b")
	reloaded := m.leftPane.reloadCmd("")
	failed := m.leftPane.loadDirectoryCmd(localFS{}, filepath.Join(dir, "missing"), "")
	m = send(t, m, reloaded()) // Older than the navigation still on its way
	m = send(t, m, failed())
	if m.leftPane.path != dir || names(m.leftPane.files) != ".. a b" {
		t.Fatalf("pane at %s with %q", m.leftPane.path, names(m.leftPane.files))
	}
	if len(m.errLog) != 1 {
		t.Fatalf("failed navigation not reported: %+v", m.errLog)
	}
}

func TestEnterInstallsTheListing(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "sub")
	writeFiles(t, filepath.Join(dir, "sub"), "x", "inner")
	m := cursorTo(t, newTestModel(t, dir, dir), "sub")

	m = send(t, m, press(tea.KeyEnter))
	if p := m.leftPane; p.path != filepath.Join(dir, "sub") || names(p.files) != ".. inner" || p.shownSeq != p.loadSeq {
		t.Fatalf("Enter: pane at %s with %q, request %d shown %d", p.path, names(p.files), p.loadSeq, p.shownSeq)
	}
	m = send(t, m, press(tea.KeyEnter)) // On ".."
	if p := m.leftPane; p.path != dir || cursorName(t, p) != "sub" || p.shownSeq != p.loadSeq {
		t.Fatalf("'..': pane at %s on %s, request %d shown %d", p.path, cursorName(t, p), p.loadSeq, p.shownSeq)
	}
}

func TestPartialListingOnNavigation(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any directory")
	}
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	mkdirs(t, dir, "sub")
	writeFiles(t, sub, "x", "a")
	m := cursorTo(t, newTestModel(t, dir, dir), "sub")
	if err := os.Chmod(sub, 0444); err != nil { // Names readable, entries not
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0755) })

	m = send(t, m, press(tea.KeyEnter))
	if m.leftPane.path != sub || names(m.leftPane.files) != ".. a" || len(m.errLog) != 1 {
		t.Fatalf("pane at %s with %q, log %+v", m.leftPane.path, names(m.leftPane.files), m.errLog)
	}
}

func TestSelectionFollowsTheFileNotTheName(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	m = send(t, m, press(tea.KeyInsert)) // a
	m = send(t, m, press(tea.KeyInsert)) // b

	// Unchanged files stay selected.
	m = reload(t, m, "")
	if len(m.leftPane.selected) != 2 {
		t.Fatalf("selection lost on a reload: %v", m.leftPane.selected)
	}

	// a replaced between two listings.
	replace(t, filepath.Join(dir, "a"), "other")
	m = reload(t, m, "")
	if _, ok := m.leftPane.selected[filepath.Join(dir, "a")]; ok || len(m.leftPane.selected) != 1 {
		t.Fatalf("the new a is selected: %v", m.leftPane.selected)
	}
	if len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "1 selected file") || !strings.Contains(m.errLog[0].text, "deselected") {
		t.Fatalf("deselection not reported: %+v", m.errLog)
	}
}

// The safety auditor's case: a stale selection in the pane on a symlink to the directory
// deleted the new file that took the selected one's name.
func TestDeleteThroughTheOtherPathDropsTheSelection(t *testing.T) {
	dir := t.TempDir()
	real := filepath.Join(dir, "real")
	mkdirs(t, dir, "real")
	writeFiles(t, real, "old", "a.txt", "foo.txt", "keep", "zed")
	link := filepath.Join(dir, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	m := cursorTo(t, newTestModel(t, link, real), "foo.txt")
	m = send(t, m, press(tea.KeyInsert)) // Left: link/foo.txt selected
	m = cursorTo(t, m, "foo.txt")

	m = send(t, m, press(tea.KeyTab))
	for _, name := range []string{"a.txt", "foo.txt"} {
		m.rightPane.cursor = slices.IndexFunc(m.rightPane.files, func(f file) bool { return f.Name == name })
		m = send(t, m, press(tea.KeyInsert))
	}
	m = send(t, m, delKey)
	m, cmd := hold(t, m, key('y'))
	deleted := jobResult(t, cmd)

	// The deleted files leave both selections as soon as the result comes, before any reload.
	next, _ := m.Update(deleted)
	if sel := next.(model).leftPane.selected; len(sel) != 0 {
		t.Fatalf("left keeps the deleted file selected: %v", sel)
	}
	m = send(t, m, deleted)
	if len(m.leftPane.selected) != 0 {
		t.Fatalf("left keeps the deleted file selected: %v", m.leftPane.selected)
	}
	// The left pane shows the directory too: its cursor goes to foo.txt's neighbour, not to
	// the place foo.txt had, now zed's.
	if got := cursorName(t, m.leftPane); got != "keep" {
		t.Fatalf("left cursor on %s, want the neighbour keep", got)
	}

	writeFiles(t, real, "new", "foo.txt")
	m = send(t, m, press(tea.KeyTab))
	m = reload(t, m, "")
	m = cursorTo(t, m, "..")
	if m.leftPane.targets() != nil {
		t.Fatalf("left would act on %v", m.leftPane.targets())
	}
}

func TestFailedReloadDropsTheSelection(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "d")
	mkdirs(t, parent, "d")
	writeFiles(t, dir, "x", "a")
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	m = send(t, m, press(tea.KeyInsert))
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	m = reload(t, m, "")
	if len(m.leftPane.selected) != 0 {
		t.Fatalf("selection kept on an unreadable directory: %v", m.leftPane.selected)
	}
}

func TestNavigationDropsTheSelection(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "sub")
	writeFiles(t, dir, "x", "a")
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	m = send(t, m, press(tea.KeyInsert))
	m = cursorTo(t, m, "sub")
	m = send(t, m, press(tea.KeyEnter))
	m = send(t, m, press(tea.KeyEnter)) // Back up through ".."
	if m.leftPane.path != dir || len(m.leftPane.selected) != 0 {
		t.Fatalf("pane at %s with %v selected", m.leftPane.path, m.leftPane.selected)
	}
}

func TestNewFolderRefusesNamesOutsideTheDirectory(t *testing.T) {
	parent := t.TempDir()
	dir := filepath.Join(parent, "d")
	mkdirs(t, parent, "d")
	for i, name := range []string{"a/b", "../x", ".", "..", "/"} {
		m := newTestModel(t, dir, dir)
		m = send(t, m, alt('n'))
		m = send(t, m, tea.PasteMsg{Content: name})
		m = send(t, m, press(tea.KeyEnter))
		if top(m) != nil || len(m.errLog) != 1 {
			t.Fatalf("%q: %T open, log %+v", name, top(m), m.errLog)
		}
		if i == 1 {
			assertGone(t, filepath.Join(parent, "x"))
		}
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("created %v (%v)", entries, err)
	}

	// The command checks again.
	for _, name := range []string{"", "..", "../x", "a/b"} {
		if msg := createFolderCmd(0, localFS{}, dir, name)().(folderCreatedMsg); msg.err == nil {
			t.Fatalf("%q accepted", name)
		}
	}
	assertGone(t, filepath.Join(parent, "x"))
}

func TestPaneInsideADeletedDirectoryGoesUp(t *testing.T) {
	dir := t.TempDir()
	deep := filepath.Join(dir, "a", "b", "c")
	mkdirs(t, dir, "a/b/c", "other")
	m := cursorTo(t, newTestModel(t, dir, deep), "a")

	m = send(t, m, delKey)
	m = send(t, m, key('y'))
	if m.rightPane.path != dir || names(m.rightPane.files) != ".. other" {
		t.Fatalf("right pane at %s with %q", m.rightPane.path, names(m.rightPane.files))
	}
	if len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "is gone") {
		t.Fatalf("expected the move up reported, got %+v", m.errLog)
	}

	// The same after a copy or move, for a directory removed by another program.
	mkdirs(t, dir, "x/y")
	m = load(t, m, true, localFS{}, filepath.Join(dir, "x", "y"))
	if err := os.RemoveAll(filepath.Join(dir, "x", "y")); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, fileOperationMsg{})
	if m.rightPane.path != filepath.Join(dir, "x") {
		t.Fatalf("right pane at %s", m.rightPane.path)
	}
}

// replace puts a new file with content at path, the way an editor saves: a file written
// beside it and renamed over it, so it can never get the old one's inode.
func replace(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path+".new", []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

func TestDeleteRefusesAFileReplacedSinceListed(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "old", "a", "b")
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	m = send(t, m, press(tea.KeyInsert)) // a
	m = send(t, m, press(tea.KeyInsert)) // b

	replace(t, filepath.Join(dir, "a"), "new") // By another program, after the listing
	m = send(t, m, delKey)
	m = send(t, m, key('y'))
	if got := readFile(t, filepath.Join(dir, "a")); got != "new" {
		t.Fatalf("a holds %q", got)
	}
	assertGone(t, filepath.Join(dir, "b")) // The rest of the batch goes on
	if len(m.errLog) != 1 || m.errLog[0].text != "a changed since it was listed; reload (or re-enter the directory) and try again" {
		t.Fatalf("log %+v", m.errLog)
	}
}

func TestTransferRefusesAFileReplacedSinceListed(t *testing.T) {
	for _, move := range []bool{false, true} {
		src, dst := t.TempDir(), t.TempDir()
		writeFiles(t, src, "old", "a")
		m := cursorTo(t, newTestModel(t, src, dst), "a")

		replace(t, filepath.Join(src, "a"), "new")
		m = send(t, m, transferKey(move))
		assertGone(t, filepath.Join(dst, "a"))
		if got := readFile(t, filepath.Join(src, "a")); got != "new" {
			t.Fatalf("move %v: a holds %q", move, got)
		}
		if len(m.errLog) != 1 || m.errLog[0].text != "a changed since it was listed; reload (or re-enter the directory) and try again" {
			t.Fatalf("move %v: log %+v", move, m.errLog)
		}
	}
}

// transferKey is the key of a move, or of a copy.
func transferKey(move bool) tea.KeyPressMsg {
	if move {
		return alt('m')
	}
	return alt('c')
}

// Changes to a file's content and attributes leave it selected: a selection emptied by a
// chmod made Alt+M fall back to the file under the cursor, which nobody had selected.
func TestSelectionSurvivesChangesToTheFile(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "x", "a", "b")
	a := filepath.Join(src, "a")
	m := cursorTo(t, newTestModel(t, src, dst), "a")
	m = send(t, m, press(tea.KeyInsert)) // a; the cursor moves on to b

	if err := os.Chmod(a, 0600); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(a, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("more"); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(a, filepath.Join(t.TempDir(), "link")); err != nil {
		t.Fatal(err)
	}
	m = reload(t, m, "")
	if _, ok := m.leftPane.selected[a]; !ok || len(m.errLog) != 0 {
		t.Fatalf("a deselected by a change of its content or attributes: %v, log %+v", m.leftPane.selected, m.errLog)
	}

	m = send(t, m, alt('m'))
	assertGone(t, a)
	if got := readFile(t, filepath.Join(dst, "a")); got != "xmore" {
		t.Fatalf("moved a holds %q", got)
	}
	if _, err := os.Stat(filepath.Join(src, "b")); err != nil {
		t.Fatalf("b, under the cursor but not selected, was moved: %v", err)
	}
}

// Deleting a file says nothing about its hard links: they are other entries, still there.
func TestDeleteLeavesHardLinksAlone(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "c")
	if err := os.Link(filepath.Join(dir, "a"), filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	m.rightPane.cursor = 2 // b
	m.rightPane.toggleSelection()
	m.rightPane.cursor = 2

	m = send(t, m, delKey)
	m = send(t, m, key('y'))
	if got := cursorName(t, m.rightPane); got != "b" {
		t.Fatalf("right cursor moved off the hard link to %s", got)
	}
	if _, ok := m.rightPane.selected[filepath.Join(dir, "b")]; !ok || len(m.errLog) != 0 {
		t.Fatalf("hard link deselected: %v, log %+v", m.rightPane.selected, m.errLog)
	}
}

// A move takes away the directory a pane is in (a pane can be there through another path,
// or tabs will put one there): the pane goes up to what is left.
func TestPaneInsideAMovedDirectoryGoesUp(t *testing.T) {
	dir, dst := t.TempDir(), t.TempDir()
	mkdirs(t, dir, "sub/inner")
	m := newTestModel(t, dir, dst)
	m = load(t, m, true, localFS{}, filepath.Join(dir, "sub", "inner"))

	sub := fileNamed(t, dir, "sub")
	m = send(t, m, m.startJob(transferJobTo(localFS{}, []transferItem{cleanItem(sub)}, localFS{}, dst, fileID{}, "", true, copyOptions{}))())
	if _, err := os.Stat(filepath.Join(dst, "sub", "inner")); err != nil {
		t.Fatalf("not moved: %v", err)
	}
	if m.rightPane.path != dir || len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "is gone") {
		t.Fatalf("right pane at %s, log %+v", m.rightPane.path, m.errLog)
	}
}

func TestNewFolderShowsInThePaneOnASymlinkToTheDirectory(t *testing.T) {
	parent := t.TempDir()
	real := filepath.Join(parent, "real")
	mkdirs(t, parent, "real")
	writeFiles(t, real, "x", "a")
	link := filepath.Join(parent, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, real, link)
	m.rightPane.cursor = 1 // a

	m = send(t, m, alt('n'))
	m = typeText(t, m, "new")
	m = send(t, m, press(tea.KeyEnter))
	if got := names(m.rightPane.files); got != ".. new a" {
		t.Fatalf("right pane on the link lists %q", got)
	}
	if got := cursorName(t, m.rightPane); got != "a" {
		t.Fatalf("right cursor on %s, want a", got)
	}
	if got := cursorName(t, m.leftPane); got != "new" {
		t.Fatalf("left cursor on %s, want new", got)
	}
}

// paletteOpen opens the palette on m and types query into it.
func paletteOpen(t *testing.T, m model, query string) model {
	t.Helper()
	m = typeText(t, send(t, m, press(tea.KeyF9)), query)
	if _, ok := top(m).(paletteModal); !ok {
		t.Fatalf("no palette, got %T", top(m))
	}
	return m
}

// paletteMatchesOf are the indexes of the actions the open palette lists now.
func paletteMatchesOf(m model) []int {
	return m.paletteMatches(top(m).(paletteModal).input.Value())
}

// paletteNames are the names of the actions the palette lists now, in its order.
func paletteNames(m model) []string {
	var names []string
	for _, i := range paletteMatchesOf(m) {
		names = append(names, m.actions[i].name)
	}
	return names
}

func TestPaletteFindsActionsByTitleNameAndHelp(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	// Every action but the palette itself, whatever the spaces around the query.
	for _, query := range []string{"", "  "} {
		if got := paletteNames(paletteOpen(t, m, query)); len(got) != len(m.actions)-1 || slices.Contains(got, "palette") {
			t.Errorf("the palette for %q lists %v, want every action but itself", query, got)
		}
	}
	if got := paletteNames(paletteOpen(t, m, " mkd ")); len(got) == 0 || got[0] != "mkdir" {
		t.Errorf("palette for %q lists %v, want mkdir first", " mkd ", got)
	}
	for query, want := range map[string]string{
		"mkd":       "mkdir",         // The title
		"MKDIR":     "mkdir",         // In any case
		"opin":      "open_in_other", // Fuzzy
		"sync_p":    "sync_panes",    // The name
		"clipboard": "copy_path",     // The help line
		"cop pa":    "copy_path",
	} {
		if got := paletteNames(paletteOpen(t, m, query)); len(got) == 0 || got[0] != want {
			t.Errorf("palette for %q lists %v, want %s first", query, got, want)
		}
	}
	// A title match comes before a match in a help line: "copy" is the title of Copy and
	// Copy Path, and in the help of Sync Panes only through scattered letters.
	if got := paletteNames(paletteOpen(t, m, "copy")); len(got) < 2 || got[0] != "copy" || got[1] != "copy_path" {
		t.Errorf("palette for copy lists %v", got)
	}
	// Text in another script is typed and pasted into the query; it matches nothing here.
	m = paletteOpen(t, m, "שלום")
	m = send(t, m, tea.PasteMsg{Content: " мир\n"})
	if got := top(m).(paletteModal).input.Value(); got != "שלום мир" {
		t.Errorf("query %q", got)
	}
	if got := paletteNames(m); len(got) != 0 {
		t.Errorf("palette for %q lists %v", "שלום мир", got)
	}
	if !strings.Contains(ansi.Strip(m.render()), "No action matches.") {
		t.Error("the palette does not say nothing matches")
	}
	send(t, m, press(tea.KeyEnter)) // Nothing to run: no panic
}

func TestPaletteRunsTheActionUnderTheCursor(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	m := cursorTo(t, newTestModel(t, dir, dir), "a")

	// Enter runs the best match; the dialog it opens takes the palette's place.
	m2 := send(t, paletteOpen(t, m, "mkdir"), press(tea.KeyEnter))
	if _, ok := top(m2).(inputModal); !ok || len(m2.modals) != 1 {
		t.Fatalf("palette Enter on MkDir: modals %T", m2.modals)
	}

	// The arrows pick another match: Down from Copy is Copy Path, Up goes back.
	m2 = paletteOpen(t, m, "copy")
	m2 = send(t, m2, press(tea.KeyDown))
	m2 = send(t, m2, press(tea.KeyDown))
	m2 = send(t, m2, press(tea.KeyUp))
	if _, cmd := m2.Update(press(tea.KeyEnter)); cmd == nil { // Copy Path: a clipboard command, not run
		t.Error("Enter on Copy Path ran nothing")
	}

	// An action that closes things: Switch Pane runs and the palette closes.
	m2 = send(t, paletteOpen(t, m, "switch"), press(tea.KeyEnter))
	if top(m2) != nil || !m2.rightPane.active {
		t.Errorf("after Switch Pane from the palette: %T open, right pane active %v", top(m2), m2.rightPane.active)
	}
}

func TestPaletteClosesWithoutRunningAnything(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	for _, k := range []tea.KeyPressMsg{press(tea.KeyEscape), press(tea.KeyF9), {Code: 'p', Mod: tea.ModCtrl}} {
		next, cmd := paletteOpen(t, m, "del").Update(k)
		if next := next.(model); top(next) != nil || cmd != nil {
			t.Errorf("%s: %T open, command %v", k, top(next), cmd != nil)
		}
	}
	// Keys of actions are text in the palette: q is typed, not Quit.
	if m := paletteOpen(t, m, "q"); m.quitting || top(m).(paletteModal).input.Value() != "q" {
		t.Error("q in the palette did not type")
	}
}

func TestPaletteSaysWhyADisabledActionDoesNotRun(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	m := newTestModel(t, dir, dir) // The cursor is on "..": nothing to copy

	m = paletteOpen(t, m, "copy")
	copyAction := m.actions[paletteMatchesOf(m)[0]]
	if row := paletteRow(&m, copyAction, false, 30); row != m.styles.disabled.Render(ansi.Strip(row)) {
		t.Errorf("Copy is not dimmed in the palette: %q", row)
	}
	next, cmd := m.Update(press(tea.KeyEnter))
	m = next.(model)
	p, ok := top(m).(paletteModal)
	if !ok || cmd != nil {
		t.Fatalf("Enter on a disabled Copy: %T open, command %v", top(m), cmd != nil)
	}
	if want := "Copy needs " + needsTargets + "."; p.note != want {
		t.Errorf("note %q, want %q", p.note, want)
	}
	if !strings.Contains(ansi.Strip(m.render()), "Copy needs selected files") {
		t.Errorf("the palette does not show why:\n%s", ansi.Strip(m.render()))
	}
	// Typing goes on from there, and the note goes.
	if m = send(t, m, key(' ')); top(m).(paletteModal).note != "" {
		t.Error("the note stayed after typing")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 {
		t.Errorf("the directory changed: %v, %v", entries, err)
	}
}

func TestHelpIsGeneratedFromTheActions(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	text := ansi.Strip(strings.Join(m.helpLines(1000), "\n")) // Wide enough not to wrap
	for _, a := range m.actions {
		if !slices.ContainsFunc(strings.Split(text, "\n"), func(line string) bool {
			keys, help, _ := strings.Cut(line, "  ")
			return keys == keysLabel(a) && strings.TrimSpace(help) == a.help
		}) {
			t.Errorf("the help lacks %q with %s", a.help, keysLabel(a))
		}
	}
	for _, k := range paneKeys {
		if paneKeyHelp[k] == "" {
			t.Errorf("no help for the pane key %s", k)
		} else if !strings.Contains(text, paneKeyHelp[k]) {
			t.Errorf("the help lacks %q", paneKeyHelp[k])
		}
	}
	for _, g := range helpGroups {
		if g == groupPlugins {
			continue // Only with [[plugin]] entries: see TestPluginActions
		}
		if !strings.Contains(text, g) {
			t.Errorf("the help lacks the group %s", g)
		}
	}

	// It shows the keys the config gave, and actions it does not know the group of.
	actions := defaultActions()
	for i := range actions {
		if actions[i].name == "copy" {
			actions[i].keys = []string{"ctrl+y"}
		}
	}
	m.setActions(append(actions, action{name: "x", title: "X", help: "Xylophone", keys: []string{"alt+x"}}))
	text = ansi.Strip(strings.Join(m.helpLines(1000), "\n"))
	if !strings.Contains(text, "Ctrl+Y") || strings.Contains(text, "Alt+C") {
		t.Error("the help does not follow the keys of the config")
	}
	if !strings.Contains(text, "Other") || !strings.Contains(text, "Xylophone") {
		t.Error("the help lacks an action of no known group")
	}

	// Narrow, nothing is longer than the width and nothing is lost.
	for _, line := range m.helpLines(30) {
		if w := ansi.StringWidth(line); w > 30 {
			t.Errorf("help line %q is %d wide, want 30 at most", ansi.Strip(line), w)
		}
	}
	if text := ansi.Strip(strings.Join(m.helpLines(30), " ")); !strings.Contains(text, "Alt+Q F10 Ctrl+C") {
		t.Errorf("the keys of Quit are cut on 30 columns:\n%s", text)
	}
}

func TestHelpScrolls(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 16})
	m = send(t, m, press(tea.KeyF1))
	if m.maxHelpScroll() == 0 {
		t.Fatal("the help fits on 16 lines; the test needs it to scroll")
	}
	m = send(t, m, press(tea.KeyEnd))
	if got := top(m).(helpModal).scrollY; got != m.maxHelpScroll() {
		t.Errorf("End scrolled to %d, want %d", got, m.maxHelpScroll())
	}
	if !strings.Contains(ansi.Strip(m.render()), "Error log") {
		t.Error("the end of the help does not show the last action")
	}
	m = send(t, m, press(tea.KeyDown)) // Past the end: stays
	m = send(t, m, press(tea.KeyHome))
	m = send(t, m, press(tea.KeyUp)) // Past the start: stays
	if got := top(m).(helpModal).scrollY; got != 0 {
		t.Errorf("Home then Up scrolled to %d", got)
	}
	if m = send(t, m, press(tea.KeyEscape)); top(m) != nil {
		t.Errorf("Esc left %T open", top(m))
	}
}

// The palette reads keys as the panes do (layoutKey): in a Hebrew layout, Ctrl+פ is Ctrl+P
// and closes it, while ש types itself even though the key is A's.
func TestPaletteKeysInAnotherLayout(t *testing.T) {
	m := paletteOpen(t, newTestModel(t, t.TempDir(), t.TempDir()), "")
	m = send(t, m, tea.KeyPressMsg{Code: 'ש', BaseCode: 'a', Text: "ש"})
	if got := top(m).(paletteModal).input.Value(); got != "ש" {
		t.Errorf("ש on the A key typed %q", got)
	}
	if m = send(t, m, tea.KeyPressMsg{Code: 'פ', BaseCode: 'p', Mod: tea.ModCtrl}); top(m) != nil {
		t.Errorf("Ctrl+פ on the P key left %T open", top(m))
	}
}

func TestPalettePages(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 14}) // Fewer rows than actions
	m = paletteOpen(t, m, "")
	rows, n := m.paletteRows(), len(paletteMatchesOf(m))
	if rows >= n {
		t.Fatalf("%d rows show all %d actions; the test needs fewer", rows, n)
	}
	cursor := func() int { return top(m).(paletteModal).cursor }
	if m = send(t, m, press(tea.KeyPgDown)); cursor() != rows {
		t.Errorf("PgDn moved to %d, want %d", cursor(), rows)
	}
	for range n / rows {
		m = send(t, m, press(tea.KeyPgDown))
	}
	if cursor() != n-1 {
		t.Errorf("PgDn past the end moved to %d, want %d", cursor(), n-1)
	}
	if m = send(t, m, press(tea.KeyPgUp)); cursor() != n-1-rows {
		t.Errorf("PgUp moved to %d, want %d", cursor(), n-1-rows)
	}
	for range n / rows {
		m = send(t, m, press(tea.KeyPgUp))
	}
	if cursor() != 0 {
		t.Errorf("PgUp past the start moved to %d, want 0", cursor())
	}
	// The cursor's row is in view.
	m = send(t, m, press(tea.KeyPgDown))
	title := m.actions[paletteMatchesOf(m)[cursor()]].title
	if !strings.Contains(ansi.Strip(m.render()), title) {
		t.Errorf("%s, under the cursor, is not on the screen", title)
	}
}

func TestHelpLetterKeys(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 16})
	m = send(t, m, press(tea.KeyF1))
	scroll := func() int { return top(m).(helpModal).scrollY }
	for _, step := range []struct {
		key  tea.KeyPressMsg
		want int
	}{
		{key('j'), 1},
		{key('j'), 2},
		{key('k'), 1},
		{key('G'), m.maxHelpScroll()},
		{key('g'), 0},
		{key(' '), m.helpRows()},
	} {
		if m = send(t, m, step.key); scroll() != step.want {
			t.Errorf("%s scrolled to %d, want %d", step.key, scroll(), step.want)
		}
	}
	if m = send(t, m, key('q')); top(m) != nil || m.quitting {
		t.Errorf("q left %T open, quitting %v", top(m), m.quitting)
	}
}

func TestWrapHints(t *testing.T) {
	for _, tt := range []struct {
		width int
		hints []string
		want  []string
	}{
		{40, []string{"[Enter] Go", "[Esc] Close"}, []string{"[Enter] Go  [Esc] Close"}},
		{23, []string{"[Enter] Go", "[Esc] Close"}, []string{"[Enter] Go  [Esc] Close"}}, // Exact fit
		{22, []string{"[Enter] Go", "[Esc] Close"}, []string{"[Enter] Go", "[Esc] Close"}},
		{14, []string{"[Enter] Go", "[Esc] Close", "[Delete/d] Remove"}, []string{"[Enter] Go", "[Esc] Close", "[Delete/d]", "Remove"}},
		{4, []string{"[Delete/d] Remove"}, []string{"[Del", "ete/", "d]", "Remo", "ve"}}, // Words wider than the line break
		{0, []string{"ab"}, []string{"a", "b"}},
		{10, []string{"שלום עולם", "日本語"}, []string{"שלום עולם", "日本語"}},
	} {
		got := wrapHints(tt.width, tt.hints...)
		if !slices.Equal(got, tt.want) {
			t.Errorf("wrapHints(%d, %q) = %q, want %q", tt.width, tt.hints, got, tt.want)
		}
		for _, line := range got {
			if w := ansi.StringWidth(line); w > max(tt.width, 1) {
				t.Errorf("wrapHints(%d, %q): line %q is %d wide", tt.width, tt.hints, line, w)
			}
		}
		if joined := strings.Join(strings.Fields(strings.Join(got, "")), ""); joined != strings.Join(strings.Fields(strings.Join(tt.hints, "")), "") {
			t.Errorf("wrapHints(%d, %q) lost text: %q", tt.width, tt.hints, got)
		}
	}
}

func TestCopyPathSaysWhatItCopied(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	// Wide enough for the whole path, however long the temporary directory's is; the cut of a
	// longer one is TestCopyPathNoticeKeepsTheName's.
	m = send(t, m, tea.WindowSizeMsg{Width: ansi.StringWidth(dir) + 40, Height: 28})
	// The command is not run, so the test leaves the clipboard alone; notify's is the toast's.
	next, _ := m.Update(alt('p'))
	m = next.(model)
	if want := "Copied " + filepath.Join(dir, "a"); m.notice != want {
		t.Errorf("notice %q, want %q", m.notice, want)
	}
	if len(m.errLog) != 0 || m.toast != "" {
		t.Errorf("a notice went to the log (%d entries) or the error toast %q", len(m.errLog), m.toast)
	}
	if !strings.Contains(m.statusBarView(), m.styles.infoToast.Render("Copied "+filepath.Join(dir, "a"))) {
		t.Errorf("the status bar does not show the notice: %q", m.statusBarView())
	}
	m = send(t, m, press(tea.KeyInsert))
	m = send(t, m, press(tea.KeyInsert))
	next, _ = m.Update(alt('p'))
	if got := next.(model).notice; got != "Copied 2 paths" {
		t.Errorf("notice for two selected files %q", got)
	}
	// It goes when it expires, and an error toast hides it meanwhile.
	m = next.(model)
	m.reportError(os.ErrPermission)
	if strings.Contains(m.statusBarView(), "Copied") {
		t.Error("the notice shows over an error")
	}
	m = send(t, m, noticeExpiredMsg{id: m.noticeID})
	if m.notice != "" {
		t.Errorf("notice %q after it expired", m.notice)
	}
}

// A path too long for the status bar keeps its end, the name of what was copied.
func TestCopyPathNoticeKeepsTheName(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "the-file.txt")
	m := cursorTo(t, newTestModel(t, dir, dir), "the-file.txt")
	m = send(t, m, tea.WindowSizeMsg{Width: 30, Height: 20})
	next, _ := m.Update(alt('p'))
	bar := ansi.Strip(next.(model).statusBarView())
	if !strings.HasPrefix(bar, " Copied …") || !strings.Contains(bar, "the-file.txt") || ansi.StringWidth(bar) > 30 {
		t.Errorf("status bar on 30 columns: %q", bar)
	}
}

// replaceFile puts a new file at path, as an editor or a build does: written aside and
// renamed over it, so that it is another file under the same name.
func replaceFile(t *testing.T, path string) {
	t.Helper()
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, path); err != nil {
		t.Fatal(err)
	}
}

// A reload that leaves nothing of the selection never lets copy, move or delete fall back
// on the entry under the cursor, which the user did not choose; a key in the pane, or
// Insert, ends that.
func TestLostSelectionIsNeverTheCursorEntry(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	writeFiles(t, dir, "", "a.o", "b.o")
	mkdirs(t, dir, "precious")
	writeFiles(t, filepath.Join(dir, "precious"), "", "keep")
	m := newTestModel(t, dir, other)
	m = send(t, cursorTo(t, m, "a.o"), press(tea.KeyInsert))
	m = send(t, m, press(tea.KeyInsert)) // b.o
	replaceFile(t, filepath.Join(dir, "a.o"))
	replaceFile(t, filepath.Join(dir, "b.o"))
	m = reload(t, m, "")
	m = cursorTo(t, m, "precious")
	if len(m.leftPane.selected) != 0 || !m.leftPane.selectionLost {
		t.Fatalf("selection %v, lost %v", m.leftPane.selected, m.leftPane.selectionLost)
	}
	logged := len(m.errLog)
	for _, k := range []tea.KeyPressMsg{press(tea.KeyF5), press(tea.KeyF6), trashKey, delKey} {
		m = send(t, m, k)
		if top(m) != nil {
			t.Fatalf("%s opened %T", k, top(m))
		}
	}
	if len(m.errLog) != logged+4 || !strings.Contains(m.errLog[logged].text, "the selection changed on disk; select again") {
		t.Errorf("log %v", m.errLog[logged:])
	}
	if _, err := os.Stat(filepath.Join(dir, "precious", "keep")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(other, "precious")); err == nil {
		t.Fatal("precious was copied or moved")
	}

	// Moving the cursor ends it: Shift+F8 then asks about the entry under the cursor.
	m = send(t, m, press(tea.KeyUp))
	m = send(t, cursorTo(t, m, "precious"), delKey)
	if c, ok := top(m).(confirmModal); !ok || !strings.Contains(c.prompt, "precious") {
		t.Errorf("after a key in the pane, Shift+F8 opened %#v", top(m))
	}
	m = send(t, m, key('n'))

	// So does Insert; and a reload that keeps part of the selection loses nothing.
	m.leftPane.selectionLost = true
	m = send(t, cursorTo(t, m, "a.o"), press(tea.KeyInsert))
	m = send(t, m, press(tea.KeyInsert))
	if m.leftPane.selectionLost || len(m.leftPane.selected) != 2 {
		t.Fatalf("after Insert: lost %v, selected %v", m.leftPane.selectionLost, m.leftPane.selected)
	}
	replaceFile(t, filepath.Join(dir, "a.o"))
	if m = reload(t, m, ""); m.leftPane.selectionLost || len(m.leftPane.selected) != 1 {
		t.Errorf("part of the selection left: lost %v, selected %v", m.leftPane.selectionLost, m.leftPane.selected)
	}
}

// A directory replaced under the pane (here by a symlink to another one) is a new
// location: the cursor does not stay on a file of the same name there, and the selection
// is dropped, with a report.
func TestDirectoryReplacedUnderThePane(t *testing.T) {
	parent, elsewhere := t.TempDir(), t.TempDir()
	dir := filepath.Join(parent, "d")
	mkdirs(t, parent, "d")
	writeFiles(t, dir, "", "notes.txt", "other.txt")
	writeFiles(t, elsewhere, "precious", "notes.txt", "other.txt")
	m := newTestModel(t, dir, t.TempDir())
	m = send(t, cursorTo(t, m, "other.txt"), press(tea.KeyInsert))
	m = cursorTo(t, m, "notes.txt")
	if err := os.RemoveAll(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(elsewhere, dir); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, ctrl('r'))
	if m.leftPane.cursor != 0 || len(m.leftPane.selected) != 0 || !m.leftPane.selectionLost {
		t.Errorf("cursor %d, selected %v", m.leftPane.cursor, m.leftPane.selected)
	}
	if last := m.errLog[len(m.errLog)-1].text; !strings.Contains(last, dir+" is now a different directory") {
		t.Errorf("reported %q", last)
	}
	m = send(t, m, press(tea.KeyF8))
	if top(m) != nil {
		t.Errorf("F8 opened %#v", top(m))
	}
	if readFile(t, filepath.Join(elsewhere, "notes.txt")) != "precious" {
		t.Error("the other directory's file changed")
	}
}

func TestDeletePrompt(t *testing.T) {
	f := file{Name: "a.txt"}
	d := file{Name: "src", IsDir: true}
	l := file{Name: "link", IsDir: true, IsSymlink: true}
	for _, c := range []struct {
		files []file
		want  string
	}{
		{[]file{f}, "Delete a.txt?"},
		{[]file{d}, "Delete folder src and everything in it?"},
		{[]file{l}, "Delete link?"},
		{[]file{f, l}, "Delete 2 items?"},
		{[]file{f, d}, "Delete 2 items, 1 of them a folder with everything in it?"},
		{[]file{d, d, f}, "Delete 3 items, 2 of them folders with everything in them?"},
	} {
		if got := deletePrompt(c.files); got != c.want {
			t.Errorf("deletePrompt(%v) = %q, want %q", c.files, got, c.want)
		}
	}
}

// Only a key that puts the cursor on another entry ends a lost selection: Esc (to dismiss
// the toast), Right in Full mode, Home at the top or Backspace with no search leave the
// cursor where it was, and F6 still refuses; Down then moves the entry it lands on.
func TestLostSelectionNeedsTheCursorToMove(t *testing.T) {
	lost := func(t *testing.T) (model, string, string) {
		t.Helper()
		dir, other := t.TempDir(), t.TempDir()
		writeFiles(t, dir, "", "a.o", "b.o")
		mkdirs(t, dir, "precious")
		m := newTestModel(t, dir, other)
		m = send(t, cursorTo(t, m, "a.o"), press(tea.KeyInsert))
		m = send(t, m, press(tea.KeyInsert))
		replaceFile(t, filepath.Join(dir, "a.o"))
		replaceFile(t, filepath.Join(dir, "b.o"))
		m = cursorTo(t, reload(t, m, ""), "precious")
		if !m.leftPane.selectionLost {
			t.Fatal("selection not lost")
		}
		return m, dir, other
	}
	for _, c := range []struct {
		name string
		keys []tea.KeyPressMsg
	}{
		{"esc", []tea.KeyPressMsg{press(tea.KeyEscape)}},
		{"right in full mode", []tea.KeyPressMsg{press(tea.KeyRight)}},
		{"backspace without a search", []tea.KeyPressMsg{press(tea.KeyBackspace)}},
		{"home then back", []tea.KeyPressMsg{press(tea.KeyHome), press(tea.KeyDown)}}, // Back on precious: still, it moved
	} {
		t.Run(c.name, func(t *testing.T) {
			m, dir, other := lost(t)
			for _, k := range c.keys {
				m = send(t, m, k)
			}
			moved := c.name == "home then back"
			m = send(t, m, press(tea.KeyF6))
			_, err := os.Lstat(filepath.Join(other, "precious"))
			if moved != (err == nil) {
				t.Errorf("precious moved: %v, want %v (log %v)", err == nil, moved, m.errLog)
			}
			if !moved {
				if _, err := os.Stat(filepath.Join(dir, "precious")); err != nil {
					t.Error(err)
				}
				if last := m.errLog[len(m.errLog)-1].text; !strings.Contains(last, "select again") {
					t.Errorf("F6 not refused: %q", last)
				}
			}
		})
	}
	t.Run("home at the top", func(t *testing.T) {
		m, _, _ := lost(t)
		m.leftPane.cursor = 0
		m = send(t, m, press(tea.KeyHome))
		if !m.leftPane.selectionLost {
			t.Error("Home at the top ended the lost selection")
		}
	})
	t.Run("down", func(t *testing.T) {
		m, dir, other := lost(t)
		m = send(t, m, press(tea.KeyDown)) // On a.o
		m = send(t, m, press(tea.KeyF6))
		if _, err := os.Lstat(filepath.Join(other, "a.o")); err != nil {
			t.Errorf("a.o not moved after Down: %v, log %v", err, m.errLog)
		}
		if _, err := os.Stat(filepath.Join(dir, "precious")); err != nil {
			t.Error(err)
		}
	})
	t.Run("quick search jump", func(t *testing.T) {
		m, _, _ := lost(t)
		if m = send(t, m, key('b')); m.leftPane.selectionLost {
			t.Error("a quick-search jump to b.o did not end the lost selection")
		}
	})
}

// branchesFS is a tree of folders, two of them tops of repositories, for the folders'
// branches ([view] folder_branches).
func branchesFS() *fixtureFS {
	s := newFixtureFS(map[string]string{
		"/code/twin/go.mod":         "",
		"/code/website/index.html":  "",
		"/code/repository/README":   "",
		"/code/plain/notes.txt":     "",
		"/code/todo.txt":            "",
		"/elsewhere/inner/x":        "",
		"/elsewhere/inner/y":        "",
		"/elsewhere/other/file.txt": "",
	})
	s.heads = map[string]folderHead{
		"/code/twin":       {ref: "main"},
		"/code/website":    {ref: "feature/a-very-long-branch-name"},
		"/code/repository": {ref: "a1b2c3d", detached: true},
		"/elsewhere/inner": {ref: "dev"},
	}
	return s
}

// branchesModel is a model on src with both panes on dir and [view] folder_branches set
// to on before the first listing.
func branchesModel(t *testing.T, src Source, dir string, on bool) model {
	t.Helper()
	m := newModel(dir, dir)
	m.now = goldenNow
	m.cfg.View.FolderBranches = &on
	m.leftPane = newPane(0, src, dir)
	m.leftPane.active = true
	m.rightPane = newPane(1, src, dir)
	m = send(t, m, tea.WindowSizeMsg{Width: 84, Height: 20})
	return send(t, m, m.Init()())
}

// noHeadsFS is a Source that cannot tell the folders' heads.
type noHeadsFS struct{ mem *memSource }

func (s noHeadsFS) List(dir string) ([]file, error)      { return s.mem.List(dir) }
func (s noHeadsFS) Parent(dir string) (string, bool)     { return s.mem.Parent(dir) }
func (s noHeadsFS) Open(p string) (io.ReadCloser, error) { return s.mem.Open(p) }

// The heads come with a listing, only for the folders that have one, and stay through a
// reload of the same folder.
func TestFolderHeadsInstalledAfterAListing(t *testing.T) {
	m := branchesModel(t, branchesFS(), "/code", true)
	want := map[string]folderHead{"/code/twin": {ref: "main"}, "/code/website": {ref: "feature/a-very-long-branch-name"}, "/code/repository": {ref: "a1b2c3d", detached: true}}
	for _, p := range m.panes() {
		if !maps.Equal(p.heads, want) {
			t.Errorf("pane %d heads %v, want %v", p.id, p.heads, want)
		}
	}
	if !strings.Contains(frame(m), "twin [main]") {
		t.Errorf("no branch after the folder's name:\n%s", frame(m))
	}
	// A reload keeps them until its own come: nothing flickers.
	reload := m.leftPane.reloadCmd("")
	next, _ := m.Update(reload())
	if got := next.(model).leftPane.heads; !maps.Equal(got, want) {
		t.Errorf("heads during a reload %v", got)
	}
}

// A result of an older listing, or of a folder the pane left, is dropped.
func TestFolderHeadsStaleDropped(t *testing.T) {
	src := branchesFS()
	m := branchesModel(t, src, "/code", true)
	m = send(t, m, m.leftPane.reloadCmd("")())
	seq := m.leftPane.headsSeq
	if seq < 1 {
		t.Fatalf("headsSeq %d after a reload", seq)
	}
	stale := map[string]folderHead{"/code/twin": {ref: "old"}}
	m = send(t, m, folderHeadsMsg{paneID: 0, seq: seq - 1, source: src, dir: "/code", heads: stale})
	if m.leftPane.heads["/code/twin"].ref != "main" {
		t.Errorf("an older listing's heads were installed: %v", m.leftPane.heads)
	}
	// The pane goes elsewhere; the heads of /code never come back to it.
	m = sendDropping(t, m, m.leftPane.loadDirectoryCmd(src, "/elsewhere", "")(), func(msg tea.Msg) bool {
		_, ok := msg.(folderHeadsMsg)
		return ok
	})
	if m.leftPane.path != "/elsewhere" || m.leftPane.heads != nil {
		t.Fatalf("after moving: path %s, heads %v", m.leftPane.path, m.leftPane.heads)
	}
	m = send(t, m, folderHeadsMsg{paneID: 0, seq: m.leftPane.shownSeq, source: src, dir: "/code", heads: stale})
	if m.leftPane.heads != nil {
		t.Errorf("the heads of a folder the pane left were installed: %v", m.leftPane.heads)
	}
	m = send(t, m, m.leftPane.reloadCmd("")())
	if want := map[string]folderHead{"/elsewhere/inner": {ref: "dev"}}; !maps.Equal(m.leftPane.heads, want) {
		t.Errorf("heads of /elsewhere %v, want %v", m.leftPane.heads, want)
	}
}

// With the setting off, or on a source that cannot tell, nothing is asked.
func TestFolderHeadsNotProbed(t *testing.T) {
	m := branchesModel(t, branchesFS(), "/code", false)
	if m.leftPane.heads != nil || m.headsCmd(&m.leftPane) != nil {
		t.Errorf("setting off: heads %v, or a probe", m.leftPane.heads)
	}
	if strings.Contains(frame(m), "[main]") {
		t.Errorf("a branch is drawn with the setting off:\n%s", frame(m))
	}
	plain := branchesModel(t, noHeadsFS{mem: branchesFS().memSource}, "/code", true)
	if plain.leftPane.heads != nil || plain.headsCmd(&plain.leftPane) != nil {
		t.Errorf("source without heads: heads %v, or a probe", plain.leftPane.heads)
	}
}

// Turning the setting on in the config reads the heads of the panes shown; off forgets
// them, in hidden tabs too.
func TestFolderBranchesFollowTheConfig(t *testing.T) {
	m := branchesModel(t, branchesFS(), "/code", false)
	m = send(t, m, ctrl('t')) // A second tab on the left; the first one is hidden
	on, off := true, false
	m = applyConfig(t, m, config{View: viewConfig{FolderBranches: &on}})
	for _, p := range m.panes() {
		if p.heads["/code/twin"].ref != "main" {
			t.Errorf("on: pane %d heads %v", p.id, p.heads)
		}
	}
	m = send(t, m, ctrl('t')) // A third: the second one, with heads, is hidden now
	hidden := m.hiddenTabs()
	if len(hidden) != 2 || hidden[1].heads == nil {
		t.Fatalf("hidden tabs %d, the last one's heads %v", len(hidden), hidden[len(hidden)-1].heads)
	}
	m = applyConfig(t, m, config{View: viewConfig{FolderBranches: &off}})
	shown := m.panes()
	for _, p := range append(shown[:], m.hiddenTabs()...) {
		if p.heads != nil {
			t.Errorf("off: pane %d still has heads %v", p.id, p.heads)
		}
	}
	src := m.leftPane.source
	m = send(t, m, folderHeadsMsg{paneID: m.leftPane.id, seq: m.leftPane.shownSeq, source: src, dir: "/code", heads: map[string]folderHead{"/code/twin": {ref: "late"}}})
	if m.leftPane.heads != nil {
		t.Errorf("a result arriving after off was installed: %v", m.leftPane.heads)
	}
}

func TestBranchLabel(t *testing.T) {
	for _, c := range []struct {
		ref   string
		room  int
		icons bool
		want  string
	}{
		{"main", 20, false, " [main]"},
		{"main", 20, true, " \ue0a0 main"},
		{"main", 7, false, " [main]"},
		{"main", 6, false, " [m…n]"},
		{"feature/long", 8, true, " \ue0a0 fea…g"},
		{"main", 5, false, ""}, // " [m…]" says little: left out
		{"main", 4, false, ""},
		{"x", 4, false, " [x]"}, // Not cut: shown in whole
		{"main", 3, false, ""},
		{"main", 3, true, ""},
		{"", 20, false, ""},
		{"日本語ブランチ", 8, false, " [日…チ]"},
		{"x\x1b[2J\u202e", 20, false, " [x?[2J?]"},
	} {
		got := branchLabel(folderHead{ref: c.ref}, c.room, c.icons, bidiOff)
		if got != c.want {
			t.Errorf("branchLabel(%q, %d, %v) = %q, want %q", c.ref, c.room, c.icons, got, c.want)
		}
		if w := ansi.StringWidth(got); w > c.room {
			t.Errorf("branchLabel(%q, %d) is %d cells", c.ref, c.room, w)
		}
	}
}

// [view] folder_branches is read from the config; unset, it is off.
func TestFolderBranchesConfig(t *testing.T) {
	cfg, err := readConfig(writeConfig(t, "[view]\nfolder_branches = true\n"))
	if err != nil || !cfg.View.folderBranchesOn() {
		t.Errorf("folder_branches = true: on %v, err %v", cfg.View.folderBranchesOn(), err)
	}
	if (viewConfig{}).folderBranchesOn() {
		t.Error("folder_branches unset reads as on")
	}
}

// F10 quits at a terminal of 20×5, where the key bar that shows it is gone.
func TestF10QuitsAtTheSmallestSize(t *testing.T) {
	dir := t.TempDir()
	m := send(t, newTestModel(t, dir, dir), tea.WindowSizeMsg{Width: 20, Height: 5})
	_ = m.render()
	next, cmd := m.Update(press(tea.KeyF10))
	if !next.(model).quitting || cmd == nil {
		t.Fatalf("F10: quitting %v", next.(model).quitting)
	}
	if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Error("F10 did not return tea.Quit")
	}
}
