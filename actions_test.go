package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestActionsAreComplete(t *testing.T) {
	names := make(map[string]bool)
	keys := make(map[string]string) // Key -> the action it runs
	for _, a := range defaultActions() {
		if a.name == "" || a.title == "" || a.help == "" || (len(a.keys) == 0) != slices.Contains(paletteOnly, a.name) || a.run == nil {
			t.Errorf("%q lacks a name, title, help line, key or run function", a.name)
		}
		if (a.enabled == nil) != (a.needs == "") {
			t.Errorf("%q has a condition without saying what it needs, or the other way round", a.name)
		}
		if !slices.Contains(helpGroups, a.group) {
			t.Errorf("%q is in group %q, which the help screen does not list", a.name, a.group)
		}
		if names[a.name] {
			t.Errorf("two actions are called %q", a.name)
		}
		names[a.name] = true
		for _, k := range a.keys {
			if other, ok := keys[k]; ok {
				t.Errorf("%s runs both %s and %s", k, other, a.name)
			}
			keys[k] = a.name
		}
	}
	for _, name := range []string{"error_log", "favorites", "help", "palette"} { // Named by keyOf and keyRuns calls
		if !names[name] {
			t.Errorf("no action is called %q", name)
		}
	}
}

// paletteOnly are the actions without a default key: they run from the palette.
var paletteOnly = []string{"shell_split", "edit_split", "empty_trash", "select_extension", "select_same", "size_all", "chmod", "chown", "symlink", "symlink_relative", "hardlink", "sync_dirs", "command_history", "insert_paths", "insert_dir", "insert_other_dir", "swap_panes", "parent", "quick_search", "cursor_down", "cursor_up", "cursor_top", "cursor_bottom", "half_page_down", "half_page_up", "open", "trash_ask"}

func TestKeysReachTheirActions(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	for _, tt := range []struct {
		key  rune
		want modal
	}{
		{tea.KeyF3, previewModal{}},
		{tea.KeyF7, inputModal{}},
	} {
		m := cursorTo(t, newTestModel(t, dir, dir), "a")
		m = send(t, m, press(tt.key))
		if got, want := fmt.Sprintf("%T", top(m)), fmt.Sprintf("%T", tt.want); got != want {
			t.Errorf("F%d opened %s, want %s", tt.key-tea.KeyF1+1, got, want)
		}
	}
	for _, k := range []tea.KeyPressMsg{delKey, {Code: tea.KeyDelete, Mod: tea.ModShift}} {
		m := cursorTo(t, newTestModel(t, dir, dir), "a")
		if m = send(t, m, k); fmt.Sprintf("%T", top(m)) != "main.confirmModal" {
			t.Errorf("%s opened %T, want the delete question", k, top(m))
		}
	}

	// F5 copies a to the other pane, F6 moves b there.
	src, other := t.TempDir(), t.TempDir()
	writeFiles(t, src, "x", "a", "b")
	m := send(t, cursorTo(t, newTestModel(t, src, other), "a"), press(tea.KeyF5))
	m = send(t, cursorTo(t, m, "b"), press(tea.KeyF6))
	for _, name := range []string{"a", "b"} {
		if _, err := os.Stat(filepath.Join(other, name)); err != nil {
			t.Errorf("%s not in the other pane: %v", name, err)
		}
	}
	_, errA := os.Stat(filepath.Join(src, "a"))
	_, errB := os.Stat(filepath.Join(src, "b"))
	if errA != nil || !errors.Is(errB, os.ErrNotExist) {
		t.Errorf("after F5 on a and F6 on b, the source has a: %v, b: %v", errA, errB)
	}
	if m = send(t, m, press(tea.KeyTab)); !m.rightPane.active || m.leftPane.active {
		t.Error("Tab did not switch panes")
	}

	// Alt+P copies the path; its command is not run, so the test leaves the clipboard alone.
	if _, cmd := cursorTo(t, newTestModel(t, dir, dir), "a").Update(alt('p')); cmd == nil {
		t.Error("Alt+P did not copy the path")
	}
	// F1 opens the help, F9 and Ctrl+P the palette.
	for k, want := range map[tea.KeyPressMsg]modal{
		press(tea.KeyF1):              helpModal{},
		press(tea.KeyF9):              paletteModal{},
		{Code: 'p', Mod: tea.ModCtrl}: paletteModal{},
	} {
		m := send(t, newTestModel(t, dir, dir), k)
		if got, want := fmt.Sprintf("%T", top(m)), fmt.Sprintf("%T", want); got != want {
			t.Errorf("%s opened %s, want %s", k, got, want)
		}
	}
	for _, k := range []tea.KeyPressMsg{press(tea.KeyF10), {Code: 'c', Mod: tea.ModCtrl}} {
		if m := send(t, newTestModel(t, dir, dir), k); !m.quitting {
			t.Errorf("%s did not quit", k)
		}
	}
}

func TestDisabledActionsDoNothing(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	m := newTestModel(t, dir, dir) // The cursor is on ".."

	check := func(m model, keys ...tea.KeyPressMsg) {
		t.Helper()
		for _, k := range keys {
			next, cmd := m.Update(k)
			if next := next.(model); cmd != nil || top(next) != nil || next.toast != "" || len(next.errLog) != len(m.errLog) ||
				len(next.leftPane.selected) != 0 || next.leftPane.cursor != m.leftPane.cursor {
				t.Errorf("%s: command %v, %T opened, toast %q, selection %v, cursor %d",
					k, cmd != nil, top(next), next.toast, next.leftPane.selected, next.leftPane.cursor)
			}
		}
	}
	// Nothing to view, copy, move or delete on "..".
	check(m, alt('v'), alt('c'), alt('m'), delKey, trashKey)
	// No directory to open in the other pane on a file.
	check(cursorTo(t, m, "a"), alt('o'))
	// Nothing at all in an empty listing.
	empty := load(t, m, false, &memSource{files: map[string]string{}}, "/")
	if len(empty.leftPane.files) != 0 {
		t.Fatalf("listing of an empty source: %q", names(empty.leftPane.files))
	}
	check(empty, alt('v'), alt('c'), alt('m'), delKey, trashKey, alt('p'), press(tea.KeyInsert), alt('o'))
	// On ".." of another source there is nothing to act on, so nothing to refuse either.
	mem := &memSource{files: map[string]string{"/docs/a.txt": "x"}}
	check(load(t, m, false, mem, "/docs"), alt('c'), alt('m'), delKey, trashKey)
}

func TestTheKeyThatOpenedAModalClosesIt(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	for _, k := range []tea.KeyPressMsg{alt('f'), alt('l'), alt('j'), press(tea.KeyF1), press(tea.KeyF9), {Code: 'p', Mod: tea.ModCtrl}} {
		m = send(t, m, k)
		if top(m) == nil {
			t.Fatalf("%s opened nothing", k)
		}
		m = send(t, m, k)
		if top(m) != nil {
			t.Fatalf("%s left %T open", k, top(m))
		}
	}
}

func TestToastNamesTheLogKey(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.reportError(errors.Join(os.ErrPermission, os.ErrNotExist))
	if !strings.Contains(m.toast, "(+1 more, alt+l for the log)") {
		t.Fatalf("toast %q does not point to the log", m.toast)
	}

	// Without a key for the log, the toast still says there is more.
	actions := defaultActions()
	for i := range actions {
		if actions[i].name == "error_log" {
			actions[i].keys = nil
		}
	}
	m.setActions(actions)
	m.reportError(errors.Join(os.ErrPermission, os.ErrNotExist))
	if !strings.HasSuffix(m.toast, "(+1 more in the log)") {
		t.Fatalf("toast %q with no key for the log", m.toast)
	}
}

func TestKeyBarComesFromTheActions(t *testing.T) {
	bar := func(m model) string { return strings.Join(strings.Fields(ansi.Strip(m.keyBarView())), " ") }
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	m := newTestModel(t, dir, dir)
	for _, width := range []int{120, 80, 40} {
		m = send(t, m, tea.WindowSizeMsg{Width: width, Height: 28})
		want := "1Help 2Menu 3View 4Edit 5Copy 6Move 7MkDir 8Trash 9Palette 10Quit"
		if width == 80 {
			want = "1Help 2Menu 3View 4Edit 5Copy 6Move 7MkDir 8Trash 9Palette10Quit" // Every cell taken, as in mc
		}
		if got := bar(m); width >= 80 && got != want {
			t.Errorf("key bar on %d columns:\n%s\nwant:\n%s", width, got, want)
		}
		if w := lipgloss.Width(m.keyBarView()); w != width {
			t.Errorf("key bar is %d wide on %d columns", w, width)
		}
	}
	// On 40 columns every key keeps its number and the start of its label, as in mc.
	if got, want := ansi.Strip(m.keyBarView()), "1Help3View4Edit5Cop6Mov7MkD8Tra9Pal10Qui"; got != want {
		t.Errorf("key bar on 40 columns: %q, want %q", got, want)
	}
	// Narrower still, the keys of the first actions stay: Quit, Help, the palette.
	m = send(t, m, tea.WindowSizeMsg{Width: 20, Height: 28})
	if got, want := ansi.Strip(m.keyBarView()), "1Help3View9Pale10Qui"; got != want {
		t.Errorf("key bar on 20 columns: %q, want %q", got, want)
	}
	m = send(t, m, tea.WindowSizeMsg{Width: 3, Height: 28})
	if got := m.keyBarView(); got != "" {
		t.Errorf("key bar on 3 columns: %q, want none", got)
	}

	// A disabled action is dimmed: on "..", View, Copy, Move and Delete.
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 28})
	dimmed := func(m model, number string) bool {
		return strings.Contains(m.keyBarView(), m.styles.disabled.Render(number))
	}
	for _, k := range []string{"3", "5", "6", "8"} {
		if !dimmed(m, k) {
			t.Errorf("F%s is not dimmed on ..", k)
		}
	}
	if dimmed(m, "7") {
		t.Error("F7 is dimmed on ..")
	}
	if m = cursorTo(t, m, "a"); dimmed(m, "5") {
		t.Error("F5 is dimmed on a file")
	}

	// Only the F-keys bound show, with the titles of their actions.
	m.setActions([]action{
		{name: "x", title: "Xylophone", keys: []string{"alt+x", "f2"}},
		{name: "y", title: "Yodel", keys: []string{"ctrl+y"}}, // No F-key
		{name: "z", title: "Zither", keys: []string{"f12"}},
	})
	if got, want := bar(m), "2Xylophone 12Zither"; got != want {
		t.Errorf("key bar for Xylophone on F2, Yodel on Ctrl+Y and Zither on F12: %q, want %q", got, want)
	}
}
