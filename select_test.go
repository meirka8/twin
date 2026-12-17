package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// selectedNames lists the names of the entries p has selected, shown or not, sorted.
func selectedNames(p pane) string {
	var s []string
	for path := range p.selected {
		s = append(s, filepath.Base(path))
	}
	slices.Sort(s)
	return strings.Join(s, " ")
}

var (
	shiftUp   = tea.KeyPressMsg{Code: tea.KeyUp, Mod: tea.ModShift}
	shiftDown = tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModShift}
)

// topModal is the modal on top of m's stack, nil if none.
func topModal(m model) modal {
	if len(m.modals) == 0 {
		return nil
	}
	return m.modals[len(m.modals)-1]
}

// answerGroup answers the pattern prompt of + or - with pattern, in place of its "*".
func answerGroup(t *testing.T, m model, pattern string) model {
	t.Helper()
	in, ok := topModal(m).(inputModal)
	if !ok || in.input.Value() != "*" {
		t.Fatalf("no pattern prompt filled with *: %#v", topModal(m))
	}
	m = send(t, m, press(tea.KeyBackspace))
	m = typeText(t, m, pattern)
	return send(t, m, press(tea.KeyEnter))
}

// runAction runs the action called name, as the palette does. Its command is left unrun:
// the selection actions only time their notice with it.
func runAction(t *testing.T, m model, name string) model {
	t.Helper()
	i := slices.IndexFunc(m.actions, func(a action) bool { return a.name == name })
	if i < 0 {
		t.Fatalf("no action %s", name)
	}
	m.actions[i].do(&m)
	return m
}

// selectDir is a directory of files and folders to select from: .hidden.go is a dotfile.
func selectDir(t *testing.T) string {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a.go", "b.GO", "c.txt", "README", ".hidden.go")
	mkdirs(t, dir, "pkg.go", "docs")
	return dir
}

func TestSelectGroupTakesShownFilesOnly(t *testing.T) {
	dir := selectDir(t)
	m := newTestModel(t, dir, t.TempDir())
	m = send(t, m, alt('.')) // Hide the dotfiles

	m = send(t, m, key('+'))
	m = answerGroup(t, m, "*.go")
	if got := selectedNames(m.leftPane); got != "a.go b.GO" {
		t.Fatalf("+ *.go selected %q, want the shown files only, in any case", got)
	}
	for path, id := range m.leftPane.selected {
		i := slices.IndexFunc(m.leftPane.files, func(f file) bool { return f.Path == path })
		if !id.same(m.leftPane.files[i].ID) {
			t.Errorf("%s selected without its identity", path)
		}
	}

	m = send(t, m, key('+'))
	m = answerGroup(t, m, "*/")
	if got := selectedNames(m.leftPane); got != "a.go b.GO docs pkg.go" {
		t.Fatalf("+ */ gave %q, want the folders added", got)
	}

	m = send(t, m, key('-'))
	m = answerGroup(t, m, "A*") // In any case
	if got := selectedNames(m.leftPane); got != "b.GO docs pkg.go" {
		t.Fatalf("- A* left %q", got)
	}
	m = send(t, m, key('-'))
	m = answerGroup(t, m, "*/")
	if got := selectedNames(m.leftPane); got != "b.GO" {
		t.Fatalf("- */ left %q", got)
	}

	// Enter on the prompt as it comes selects every shown file; an empty one nothing.
	m = send(t, m, key('+'))
	m = send(t, m, press(tea.KeyEnter))
	if got := selectedNames(m.leftPane); got != "README a.go b.GO c.txt" {
		t.Fatalf("+ * gave %q", got)
	}
	m = send(t, m, key('-'))
	m = send(t, m, press(tea.KeyBackspace))
	m = send(t, m, press(tea.KeyEnter))
	if got := selectedNames(m.leftPane); got != "README a.go b.GO c.txt" || topModal(m) != nil {
		t.Fatalf("an empty - pattern changed the selection to %q", got)
	}
}

func TestInvertSelectionFlipsShownFiles(t *testing.T) {
	dir := selectDir(t)
	m := newTestModel(t, dir, t.TempDir())
	m = send(t, m, alt('.'))
	p := &m.leftPane
	p.mark(true, func(f file) bool { return f.Name == "a.go" || f.Name == "docs" })

	m = send(t, m, key('*'))
	if got := selectedNames(m.leftPane); got != "README b.GO c.txt docs" {
		t.Fatalf("* gave %q, want the files flipped and the folder kept", got)
	}
	m = send(t, m, alt('.')) // .hidden.go shows again, unselected: it was hidden
	if got := selectedNames(m.leftPane); strings.Contains(got, ".hidden") {
		t.Fatalf("* selected a hidden file: %q", got)
	}
}

// A key that types runs its action only while the quick search is empty.
func TestTypingKeysTypeOnceTheSearchHasText(t *testing.T) {
	dir := selectDir(t)
	m := newTestModel(t, dir, t.TempDir())

	m = send(t, m, key('b'))
	for _, r := range "+-*" {
		m = send(t, m, key(r))
		if topModal(m) != nil || len(m.leftPane.selected) > 0 {
			t.Fatalf("%c ran its action while the search had text", r)
		}
	}
	if q := m.leftPane.search.Value(); q != "b+-*" {
		t.Fatalf("the search is %q, want b+-*", q)
	}
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, key('*'))
	if m.leftPane.search.Value() != "" || len(m.leftPane.selected) == 0 {
		t.Fatalf("* with an empty search: search %q, %d selected", m.leftPane.search.Value(), len(m.leftPane.selected))
	}
	m = send(t, m, key('+'))
	if _, ok := topModal(m).(inputModal); !ok {
		t.Fatal("+ with an empty search opened no prompt")
	}
}

// The config may give a typing key to an action, and take + from select_group.
func TestConfigRemapsTypingKeys(t *testing.T) {
	_, actions, err := loadConfig(writeConfig(t, `[keys]
select_group = ["="]
invert_selection = ["shift+i"]`))
	if err != nil {
		t.Fatal(err)
	}
	if k := keysOf(actions, "select_group"); !slices.Equal(k, []string{"="}) {
		t.Fatalf("select_group keys %v", k)
	}
	if k := keysOf(actions, "invert_selection"); !slices.Equal(k, []string{"I"}) {
		t.Fatalf("invert_selection keys %v, want I", k)
	}
	dir := selectDir(t)
	m := newTestModel(t, dir, t.TempDir())
	m.setActions(actions)

	m = send(t, m, key('+'))
	if topModal(m) != nil || m.leftPane.search.Value() != "+" {
		t.Fatalf("+ without its action: modal %#v, search %q; want it typed", topModal(m), m.leftPane.search.Value())
	}
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, key('='))
	if _, ok := topModal(m).(inputModal); !ok {
		t.Fatal("= did not open the select prompt")
	}
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, key('I'))
	if len(m.leftPane.selected) == 0 {
		t.Fatal("I did not invert")
	}
	m = send(t, m, key('r'))
	m = send(t, m, key('I'))
	if q := m.leftPane.search.Value(); q != "rI" {
		t.Fatalf("I with a search typed %q, want rI", q)
	}
}

func TestShiftArrowsSelectARange(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b", "c", "d")
	m := newTestModel(t, dir, t.TempDir()) // .. a b c d

	t.Run("down, then up over ..", func(t *testing.T) {
		m := m
		m.leftPane.cursor = 0
		m = send(t, m, shiftDown) // .. is passed over
		m = send(t, m, shiftDown)
		m = send(t, m, shiftDown)
		if got := selectedNames(m.leftPane); got != "a b" || cursorName(t, m.leftPane) != "c" {
			t.Fatalf("selected %q, cursor on %s; want a b, c", got, cursorName(t, m.leftPane))
		}
		m = send(t, m, press(tea.KeyUp)) // Ends the range
		m = send(t, m, shiftUp)          // b is selected: this range deselects
		m = send(t, m, shiftUp)
		m = send(t, m, shiftUp) // On ..: nothing to deselect, and the cursor stays at the top
		m = send(t, m, shiftUp)
		if got := selectedNames(m.leftPane); got != "" || m.leftPane.cursor != 0 {
			t.Fatalf("selected %q, cursor %d; want none, at the top", got, m.leftPane.cursor)
		}
	})

	t.Run("a range keeps to its first state", func(t *testing.T) {
		m := m
		m.leftPane.mark(true, func(f file) bool { return f.Name == "b" || f.Name == "d" })
		m.leftPane.cursor = 1     // a, not selected: the range selects
		m = send(t, m, shiftDown) // a
		m = send(t, m, shiftDown) // b stays selected
		m = send(t, m, shiftDown) // c
		m = send(t, m, shiftDown) // d stays selected, and the cursor stays on it
		m = send(t, m, shiftDown)
		if got := selectedNames(m.leftPane); got != "a b c d" || cursorName(t, m.leftPane) != "d" {
			t.Fatalf("selected %q, cursor on %s", got, cursorName(t, m.leftPane))
		}
		m = send(t, m, key('*')) // An action ends the range too
		if m.leftPane.ranging != rangeNone {
			t.Fatal("the range outlived an action")
		}
		m = send(t, m, shiftDown)
		m = send(t, m, space) // Disabled on a file, and still ends the range
		if m.leftPane.ranging != rangeNone {
			t.Fatal("the range outlived a disabled action's key")
		}
	})

	t.Run("filtered entries are skipped", func(t *testing.T) {
		m := m
		m = send(t, m, filterKey)
		m = typeText(t, m, "[ac]")
		m = send(t, m, press(tea.KeyEnter)) // .. a c
		m.leftPane.cursor = 1
		m = send(t, m, shiftDown)
		m = send(t, m, shiftDown)
		if got := selectedNames(m.leftPane); got != "a c" {
			t.Fatalf("selected %q under the filter, want a c", got)
		}
	})
}

func TestGroupOperationsSkipFilteredEntries(t *testing.T) {
	dir := selectDir(t)
	m := newTestModel(t, dir, t.TempDir())
	m = send(t, m, filterKey)
	m = typeText(t, m, "*.go")
	m = send(t, m, press(tea.KeyEnter)) // .. pkg.go .hidden.go a.go b.GO

	m = send(t, m, key('+'))
	m = send(t, m, press(tea.KeyEnter))
	if got := selectedNames(m.leftPane); got != ".hidden.go a.go b.GO" {
		t.Fatalf("+ * under the filter gave %q", got)
	}
	m = send(t, m, press(tea.KeyEscape)) // Clears the filter: the selection stays
	m = send(t, m, key('*'))
	if got := selectedNames(m.leftPane); got != "README c.txt" {
		t.Fatalf("* gave %q", got)
	}
	m = send(t, m, filterKey)
	m = typeText(t, m, "c")
	m = send(t, m, press(tea.KeyEnter)) // .. docs c.txt
	m = send(t, m, key('-'))
	m = send(t, m, press(tea.KeyEnter))
	if got := selectedNames(m.leftPane); got != "README" {
		t.Fatalf("- * under the filter left %q, want the hidden README kept", got)
	}
}

func TestSelectByExtension(t *testing.T) {
	dir := selectDir(t)
	writeFiles(t, dir, "x", "Makefile")
	m := newTestModel(t, dir, t.TempDir())
	m = send(t, m, alt('.'))
	m.leftPane.cursor = slices.IndexFunc(m.leftPane.files, func(f file) bool { return f.Name == "a.go" })
	m = runAction(t, m, "select_extension")
	if got := selectedNames(m.leftPane); got != "a.go b.GO" {
		t.Fatalf("by the extension of a.go: %q, want no folder and no hidden file", got)
	}
	if !strings.Contains(m.notice, "2 more files with .go") {
		t.Errorf("notice %q", m.notice)
	}
	m.leftPane.cursor = slices.IndexFunc(m.leftPane.files, func(f file) bool { return f.Name == "README" })
	m = runAction(t, m, "select_extension")
	if got := selectedNames(m.leftPane); got != "Makefile README a.go b.GO" {
		t.Fatalf("by no extension: %q", got)
	}
	m.leftPane.cursor = slices.IndexFunc(m.leftPane.files, func(f file) bool { return f.Name == "docs" })
	if onFile(&m) {
		t.Error("select_extension is enabled on a folder")
	}
}

func TestSelectSameAsOtherPane(t *testing.T) {
	dir, other := selectDir(t), t.TempDir()
	writeFiles(t, other, "y", "a.go", "c.txt", "docs") // docs is a file there
	mkdirs(t, other, "pkg.go")
	m := newTestModel(t, dir, other)
	m = send(t, m, filterKey)
	m = typeText(t, m, "*.*")
	m = send(t, m, press(tea.KeyEnter)) // c.txt shown, README and docs hidden
	m.leftPane.mark(true, func(f file) bool { return f.Name == "b.GO" })
	m = runAction(t, m, "select_same")
	if got := selectedNames(m.leftPane); got != "a.go b.GO c.txt pkg.go" {
		t.Fatalf("same as the other pane: %q", got)
	}
}

// The quick search ends when an action runs or its entry leaves the listing, so its text
// never stays in the status bar for a file that is gone.
func TestQuickSearchEndsWithItsEntry(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "apple", "banana", "cherry")
	m := newTestModel(t, dir, t.TempDir())

	m = typeText(t, m, "ban")
	m = send(t, m, m.leftPane.reloadCmd("")())
	if m.leftPane.search.Value() != "ban" {
		t.Fatal("a reload that kept the entry ended the search")
	}
	if err := os.Rename(filepath.Join(dir, "banana"), filepath.Join(t.TempDir(), "banana")); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, m.leftPane.reloadCmd("")())
	if q := m.leftPane.search.Value(); q != "" {
		t.Fatalf("the search %q stayed after banana was moved away", q)
	}
	if strings.Contains(m.render(), "Search:") {
		t.Error("the status bar still shows the search")
	}

	m = typeText(t, m, "che")
	m = send(t, m, alt('t')) // Any action
	if q := m.leftPane.search.Value(); q != "" {
		t.Fatalf("the search %q outlived an action", q)
	}
}

// arrange ends the quick search when the entry it found is hidden, and keeps it otherwise.
func TestArrangeEndsTheSearchOfAHiddenEntry(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "apple", "banana", "cherry")
	m := newTestModel(t, dir, t.TempDir())
	m = typeText(t, m, "che")
	p := &m.leftPane
	p.filter.SetValue("e") // apple and cherry
	p.arrange()
	if p.search.Value() != "che" || cursorName(t, *p) != "cherry" {
		t.Fatalf("a filter that shows cherry: search %q, cursor on %s", p.search.Value(), cursorName(t, *p))
	}
	p.filter.SetValue("app")
	p.arrange()
	if q := p.search.Value(); q != "" {
		t.Fatalf("the search %q outlived the filter hiding its entry", q)
	}
}

// A key that types never closes a modal, even when the config gave it to the action that
// opened it: in the palette it types into the query.
func TestTypingKeysTypeIntoModals(t *testing.T) {
	_, actions, err := loadConfig(writeConfig(t, `[keys]
palette = ["p", "ctrl+p"]`))
	if err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.setActions(actions)
	m = send(t, m, key('p'))
	m = typeText(t, m, "ap")
	pal, ok := topModal(m).(paletteModal)
	if !ok || pal.input.Value() != "ap" {
		t.Fatalf("p in the palette: modal %#v; want it typed", topModal(m))
	}
	m = send(t, m, tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	if topModal(m) != nil {
		t.Fatal("Ctrl+P did not close the palette")
	}
}

// The keypad's + - * run their actions, whether the terminal sends their text or, in
// application keypad mode, only the key.
func TestKeypadKeysSelect(t *testing.T) {
	dir := selectDir(t)
	for _, tt := range []struct {
		name string
		key  tea.KeyPressMsg
	}{
		{"with text", tea.KeyPressMsg{Code: tea.KeyKpPlus, Text: "+"}},
		{"application keypad", tea.KeyPressMsg{Code: tea.KeyKpPlus}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestModel(t, dir, t.TempDir())
			m = send(t, m, tt.key)
			if _, ok := topModal(m).(inputModal); !ok {
				t.Fatal("keypad + opened no prompt")
			}
			m = send(t, m, press(tea.KeyEscape))
			m = send(t, m, tea.KeyPressMsg{Code: tea.KeyKpMultiply})
			if len(m.leftPane.selected) == 0 {
				t.Fatal("keypad * did not invert")
			}
			m = send(t, m, key('r'))
			m = send(t, m, tea.KeyPressMsg{Code: tea.KeyKpMinus})
			if q := m.leftPane.search.Value(); q != "r-" {
				t.Fatalf("keypad - with a search typed %q, want r-", q)
			}
		})
	}
	for in, want := range map[string]string{"plus": "+", "minus": "-", "mul": "*", "shift+plus": "+", "ctrl+plus": "ctrl+plus", "div": "/"} {
		if got, err := normalizeKey(in); err != nil || got != want {
			t.Errorf("normalizeKey(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
}

// Moving the file found by the quick search ends the search.
func TestQuickSearchEndsWhenItsFileMoves(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	writeFiles(t, dir, "x", "apple", "banana")
	m := newTestModel(t, dir, other)
	m = typeText(t, m, "ban")
	m = send(t, m, press(tea.KeyF6))
	if _, err := os.Stat(filepath.Join(other, "banana")); err != nil {
		t.Fatalf("not moved: %v", err)
	}
	if q := m.leftPane.search.Value(); q != "" {
		t.Fatalf("the search %q stayed after its file moved", q)
	}
}
