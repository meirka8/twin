package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// actionKeys returns the keys of the action called name in actions.
func actionKeys(t *testing.T, actions []action, name string) []string {
	t.Helper()
	i := slices.IndexFunc(actions, func(a action) bool { return a.name == name })
	if i < 0 {
		t.Fatalf("no action %q", name)
	}
	return actions[i].keys
}

// withPreset gives m the keys of the preset called name, as a config naming it does.
func withPreset(name string) func(t *testing.T, m model) model {
	return func(t *testing.T, m model) model {
		t.Helper()
		c := m.cfg
		c.Keymap.Preset = name
		actions, err := c.actions()
		if err != nil {
			t.Fatal(err)
		}
		m.setConfig(c, actions)
		return m
	}
}

// Every preset applies over the defaults with no error, is written as normalizeKey spells
// keys, names actions that exist, never takes a key of the pane, and leaves quit a key.
// An action it names gets exactly its keys, and one key runs one action.
func TestPresetsApply(t *testing.T) {
	if len(presetKeys) != len(presetNames) {
		t.Fatalf("presetNames %v and presetKeys disagree", presetNames)
	}
	for _, name := range presetNames {
		t.Run(name, func(t *testing.T) {
			preset, ok := presetKeys[name]
			if !ok {
				t.Fatalf("no preset %q", name)
			}
			actions, err := config{Keymap: keymapConfig{Preset: name}}.actions()
			if err != nil {
				t.Fatal(err)
			}
			for action, keys := range preset {
				for _, k := range keys {
					if n, err := normalizeKey(k); err != nil || n != k {
						t.Errorf("%s: key %q reads as %q, %v", action, k, n, err)
					}
				}
				if got := actionKeys(t, actions, action); !slices.Equal(got, keys) {
					t.Errorf("%s has %v, want %v", action, got, keys)
				}
			}
			seen := map[string]string{}
			for _, a := range actions {
				for _, k := range a.keys {
					if slices.Contains(paneKeys, k) {
						t.Errorf("%s has %s, a key of the pane", a.name, k)
					}
					if other, ok := seen[k]; ok {
						t.Errorf("%s is given to %s and %s", k, other, a.name)
					}
					seen[k] = a.name
				}
				if a.name == "quit" && len(a.keys) == 0 {
					t.Error("quit has no key")
				}
			}
		})
	}
	twin, err := config{Keymap: keymapConfig{Preset: "twin"}}.actions()
	if err != nil {
		t.Fatal(err)
	}
	none, err := config{}.actions()
	if err != nil {
		t.Fatal(err)
	}
	for i := range twin {
		if !slices.Equal(twin[i].keys, defaultActions()[i].keys) || !slices.Equal(none[i].keys, twin[i].keys) {
			t.Errorf("twin changes %s", twin[i].name)
		}
	}
}

// The keys of a preset that the presets document (see keymaps.go) are where they say.
func TestPresetKeys(t *testing.T) {
	tests := []struct {
		preset, action string
		want           []string
	}{
		{"mc", "select", []string{"insert", "ctrl+t"}},
		{"mc", "new_tab", []string{}},
		{"mc", "history", []string{}},
		{"mc", "command_history", []string{"alt+h"}},
		{"mc", "swap_panes", []string{"ctrl+u"}},
		{"tc", "filter", []string{"ctrl+s"}},
		{"tc", connectAction, []string{"alt+s", "ctrl+f"}},
		{"tc", "folder_size", []string{}},
		{"tc", "insert_names", []string{"alt+enter", "ctrl+enter"}},
		{"tc", "info", []string{"ctrl+l"}},
		{"tc", "palette", []string{"f9"}},
		{"tc", "parent", []string{"ctrl+pgup"}},
		{"twin", "swap_panes", nil},
		{"vim", "quit", []string{"alt+q", "f10", "ctrl+c", "q"}},
		{"vim", "cursor_bottom", []string{"G"}},
		{"vim", "half_page_up", []string{"ctrl+u"}},
		{"vim", "swap_panes", nil},
		{"vim", "command_line", []string{":", "alt+x"}},
		{"vim", "trash", []string{"f8", "delete"}},
		{"vim", "trash_ask", []string{"d"}},
		{"vim", "delete_permanently", []string{"shift+f8", "shift+delete"}},
	}
	for _, tt := range tests {
		actions, err := config{Keymap: keymapConfig{Preset: tt.preset}}.actions()
		if err != nil {
			t.Fatal(err)
		}
		if got := actionKeys(t, actions, tt.action); !slices.Equal(got, tt.want) {
			t.Errorf("%s: %s has %v, want %v", tt.preset, tt.action, got, tt.want)
		}
	}
}

// [keys] beats the preset: an action it names gets exactly its keys, and takes them from
// the actions the preset gave them to.
func TestUserKeysBeatPreset(t *testing.T) {
	c := config{Keymap: keymapConfig{Preset: "tc"}, Keys: map[string][]string{
		"filter":       {"ctrl+f"},     // Back from sftp_connect
		"folder_size":  {"space"},      // Back from select
		"swap_panes":   {},             // The preset's Ctrl+U dropped
		"insert_names": {"ctrl+enter"}, // The preset's Alt+Enter dropped
	}}
	actions, err := c.actions()
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]string{
		"filter":       {"ctrl+f"},
		connectAction:  {"alt+s"},
		"folder_size":  {"space"},
		"select":       {"insert"},
		"swap_panes":   {},
		"insert_names": {"ctrl+enter"},
		"favorites":    {"alt+f", "ctrl+\\", "ctrl+d"}, // Not named: the preset's
	} {
		if got := actionKeys(t, actions, name); !slices.Equal(got, want) {
			t.Errorf("%s has %v, want %v", name, got, want)
		}
	}
}

// An unknown preset is an error naming the presets, and gives no actions.
func TestUnknownPreset(t *testing.T) {
	actions, err := config{Keymap: keymapConfig{Preset: "emacs"}}.actions()
	if err == nil || actions != nil {
		t.Fatalf("got %d actions, %v", len(actions), err)
	}
	for _, want := range []string{"keymap.preset", `"emacs"`, `"twin", "mc", "tc" or "vim"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("%q lacks %q", err, want)
		}
	}
	// So is a quit left keyless over a preset.
	if _, err := (config{Keymap: keymapConfig{Preset: "mc"}, Keys: map[string][]string{"quit": {}}}).actions(); err == nil {
		t.Error("quit lost its keys with no error")
	}
}

// A preset changed in the config file applies when the file is read again.
func TestPresetReloads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	for _, step := range []struct {
		text         string
		ctrlT, ctrlU string
		ctrlUBound   bool
	}{
		{"[keymap]\npreset = \"mc\"\n", "select", "swap_panes", true},
		{"[keymap]\npreset = \"twin\"\n", "new_tab", "", false},
	} {
		if err := os.WriteFile(path, []byte(step.text), 0o600); err != nil {
			t.Fatal(err)
		}
		c, actions, err := loadConfig(path)
		if err != nil {
			t.Fatal(err)
		}
		next, _ := m.Update(configMsg{stamp: stampOf(path), changed: true, cfg: c, actions: actions}) // Not the next check
		m = next.(model)
		if got := m.keymap["ctrl+t"].name; got != step.ctrlT {
			t.Errorf("%q: Ctrl+T runs %q", step.text, got)
		}
		if a, ok := m.keymap["ctrl+u"]; ok != step.ctrlUBound || a.name != step.ctrlU {
			t.Errorf("%q: Ctrl+U runs %q", step.text, a.name)
		}
	}
}

// swap_panes trades the sides' panes with their tabs, keeps the keyboard with the pane it
// was on and lays the panes out again (the right side is a cell wider at an odd width).
func TestSwapPanes(t *testing.T) {
	m := goldenModel(t, 85, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = withPreset("mc")(t, m)
	m = send(t, m, press(tea.KeyDown))
	m.tabs[sideLeft] = tabSet{saved: []pane{m.leftPane, m.leftPane.duplicate(m.newPaneID())}, current: 0}
	leftID, rightID, cursor := m.leftPane.id, m.rightPane.id, m.leftPane.cursor
	lw, rw := m.leftPane.width, m.rightPane.width

	m = send(t, m, ctrl('u'))
	switch {
	case m.leftPane.id != rightID || m.rightPane.id != leftID:
		t.Fatalf("panes %d and %d, want %d and %d", m.leftPane.id, m.rightPane.id, rightID, leftID)
	case m.leftPane.path != "/home/user/backup" || m.rightPane.path != "/home/user/projects":
		t.Errorf("paths %s and %s", m.leftPane.path, m.rightPane.path)
	case m.activePane().id != leftID || m.activeSide() != sideRight:
		t.Errorf("the keyboard is on pane %d, side %d", m.activePane().id, m.activeSide())
	case m.activePane().cursor != cursor:
		t.Errorf("cursor %d, want %d", m.activePane().cursor, cursor)
	case m.tabs[sideRight].count() != 2 || m.tabs[sideLeft].count() != 1:
		t.Errorf("tabs %d and %d", m.tabs[sideLeft].count(), m.tabs[sideRight].count())
	case m.leftPane.width != lw || m.rightPane.width != rw:
		t.Errorf("widths %d and %d, want %d and %d", m.leftPane.width, m.rightPane.width, lw, rw)
	}
	m = send(t, m, ctrl('u')) // And back
	if m.leftPane.id != leftID || !m.leftPane.active || m.tabs[sideLeft].count() != 2 {
		t.Errorf("swapped back: pane %d, active %v, %d tabs", m.leftPane.id, m.leftPane.active, m.tabs[sideLeft].count())
	}
}

// parent goes up with the cursor on the folder left, as Enter on ".." does; at / it is
// disabled.
func TestParentAction(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = withPreset("tc")(t, m)
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyPgUp, Mod: tea.ModCtrl})
	p := m.activePane()
	f, _ := p.cursorFile()
	if p.path != "/home/user" || f.Path != "/home/user/projects" {
		t.Fatalf("at %s on %s", p.path, f.Path)
	}
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyPgUp, Mod: tea.ModCtrl})
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyPgUp, Mod: tea.ModCtrl})
	if p := m.activePane(); p.path != "/" || hasParent(&m) {
		t.Errorf("at %s, parent enabled %v", p.path, hasParent(&m))
	}
}

// quick_search opens the search: + then types instead of selecting, and Esc or Backspace on
// the empty search closes it, after which + is Select Group again.
func TestQuickSearchAction(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	actions, err := config{Keys: map[string][]string{"quick_search": {"ctrl+g"}}}.actions()
	if err != nil {
		t.Fatal(err)
	}
	m.setActions(actions)
	m = send(t, m, ctrl('g'))
	if !m.activePane().typing() || !strings.Contains(m.statusBarView(), "Search:") {
		t.Fatal("no quick search open")
	}
	m = send(t, m, key('+'))
	if len(m.modals) != 0 || m.activePane().search.Value() != "+" {
		t.Fatalf("+ opened %d dialogs, search %q", len(m.modals), m.activePane().search.Value())
	}
	m = send(t, m, press(tea.KeyEscape))
	if m.activePane().typing() {
		t.Fatal("Esc left the search open")
	}
	m = send(t, m, ctrl('g'))
	m = send(t, m, press(tea.KeyBackspace))
	if p := m.activePane(); p.typing() || p.path != "/home/user/projects" {
		t.Fatalf("Backspace: typing %v, at %s", p.typing(), p.path)
	}
	m = send(t, m, key('+'))
	if len(m.modals) != 1 {
		t.Errorf("+ with the search closed opened %d dialogs", len(m.modals))
	}
	// An action ends it too.
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, ctrl('g'))
	m = send(t, m, press(tea.KeyDown))
	if m.activePane().typing() {
		t.Error("a move left the search open")
	}
}

// withKeys gives m's actions the keys of a [keys] section.
func withKeys(t *testing.T, m model, keys map[string][]string) model {
	t.Helper()
	actions, err := config{Keys: keys}.actions()
	if err != nil {
		t.Fatal(err)
	}
	m.setActions(actions)
	return m
}

// parent at the top of an archive leaves it, with the cursor on the archive, as Enter on
// ".." does; inside it goes up a folder. Backspace on an empty quick search, opened by
// quick_search, only closes the search: the pane stays in the archive.
func TestParentAndSearchAtANestedTop(t *testing.T) {
	local, other := t.TempDir(), t.TempDir()
	writeArchive(t, local, "outer.zip", zipBytes(t, zm{name: "in/x.txt", body: "x"}, zm{name: "a.txt", body: "a"}))
	m := withKeys(t, newTestModel(t, local, other), map[string][]string{"parent": {"ctrl+g"}, "quick_search": {"ctrl+y"}})
	m = enterArchive(t, m, "outer.zip")
	m = send(t, cursorTo(t, m, "in"), press(tea.KeyEnter))
	if m.leftPane.path != "/in" {
		t.Fatalf("at %q: %v", m.leftPane.path, m.errLog)
	}
	m = send(t, m, ctrl('g'))
	if f, _ := m.leftPane.cursorFile(); m.leftPane.path != "/" || f.Name != "in" {
		t.Fatalf("parent: at %q on %q", m.leftPane.path, f.Name)
	}

	m = send(t, m, ctrl('y'))
	m = send(t, m, press(tea.KeyBackspace))
	if _, ok := m.leftPane.source.(*archiveSource); !ok || m.leftPane.path != "/" || m.leftPane.typing() {
		t.Fatalf("Backspace on the empty search: %T at %q, typing %v", m.leftPane.source, m.leftPane.path, m.leftPane.typing())
	}

	m = send(t, m, ctrl('g'))
	if f, _ := m.leftPane.cursorFile(); !isLocal(m.leftPane.source) || m.leftPane.path != local || f.Name != "outer.zip" {
		t.Fatalf("parent at the top: %T %q on %q", m.leftPane.source, m.leftPane.path, f.Name)
	}
}

// swap_panes with quick view on: the panel stays in place of the inactive pane, which is
// now on the left, and the active pane is drawn on the right. quick_search with the panel
// holding the keyboard gives it back to the pane.
func TestSwapPanesWithThePanel(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = withKeys(t, m, map[string][]string{"swap_panes": {"ctrl+u"}, "quick_search": {"ctrl+y"}})
	m = send(t, m, ctrl('q'))
	if !m.panelOn() {
		t.Fatal("no quick view")
	}
	m = send(t, m, ctrl('u'))
	top := strings.SplitN(frame(m), "\n", 2)[0]
	left, right := ansiCut(top, 40)
	if !m.panelOn() || m.activeSide() != sideRight || strings.Contains(left, "projects") || !strings.Contains(right, "projects") {
		t.Fatalf("after the swap, side %d, panel %v:\n%s", m.activeSide(), m.panelOn(), frame(m))
	}

	m = send(t, m, press(tea.KeyTab)) // The keyboard to the panel
	if !m.panel.focused {
		t.Fatal("Tab left the keyboard with the pane")
	}
	m = send(t, m, ctrl('y'))
	if m.panel.focused || !m.activePane().typing() {
		t.Fatalf("quick_search: panel focused %v, typing %v", m.panel.focused, m.activePane().typing())
	}
	m = send(t, m, key('n'))
	if m.activePane().search.Value() != "n" {
		t.Errorf("search %q", m.activePane().search.Value())
	}
}

// ansiCut splits a plain line at cell w.
func ansiCut(line string, w int) (string, string) {
	return ansi.Truncate(line, w, ""), ansi.TruncateLeft(line, w, "")
}

// A search quick_search opened ends, as a typed one does, when the entry it found is no
// longer under the cursor after a listing.
func TestKeepSearchEndsAnOpenedSearch(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = withKeys(t, m, map[string][]string{"quick_search": {"ctrl+y"}})
	m = send(t, send(t, m, ctrl('y')), key('g'))
	p := m.activePane()
	f, _ := p.cursorFile()
	p.cursor = 0
	p.keepSearch(f.Path)
	if p.typing() {
		t.Errorf("the search for %s outlived it", f.Name)
	}
}

// vimModel is the golden fixture with the vim preset.
func vimModel(t *testing.T) model {
	t.Helper()
	m := goldenModel(t, 80, 12, fixtureHome(), "/home/user/projects", "/home/user/backup")
	return withPreset("vim")(t, m)
}

// The vim preset moves with letters and never starts a search with one: j and k, g and G,
// Ctrl+D and Ctrl+U by half the rows shown, l into a folder and h back out, onto it.
func TestVimMoves(t *testing.T) {
	m := vimModel(t)
	at := func(step string, want int) {
		t.Helper()
		if p := m.activePane(); p.cursor != want || p.typing() || len(m.modals) != 0 {
			t.Fatalf("%s: cursor %d, want %d; typing %v, %d dialogs", step, p.cursor, want, p.typing(), len(m.modals))
		}
	}
	m = send(t, m, key('j'))
	at("j", 1)
	m = send(t, send(t, m, key('j')), key('k'))
	at("jk", 1)
	m = send(t, m, key('G'))
	at("G", len(m.activePane().files)-1)
	m = send(t, m, key('g'))
	at("g", 0)
	half := m.activePane().pageSize() / 2
	if half < 1 || half >= len(m.activePane().files)-1 {
		t.Fatalf("half a page is %d of %d entries", half, len(m.activePane().files))
	}
	m = send(t, m, ctrl('d'))
	at("Ctrl+D", half)
	m = send(t, m, ctrl('u'))
	at("Ctrl+U", 0)
	m = send(t, m, key('x')) // No action: nothing, no search
	at("x", 0)
	m = send(t, m, tea.PasteMsg{Content: "docs"}) // Nor does a paste start one
	at("paste", 0)

	m = send(t, cursorTo(t, m, "docs"), key('l'))
	if p := m.activePane(); p.path != "/home/user/projects/docs" {
		t.Fatalf("l: at %s", p.path)
	}
	m = send(t, m, key('h'))
	if f, _ := m.activePane().cursorFile(); m.activePane().path != "/home/user/projects" || f.Name != "docs" {
		t.Errorf("h: at %s on %s", m.activePane().path, f.Name)
	}
	// The scroll follows the cursor, as the arrows'.
	m = send(t, m, key('G'))
	if p := m.activePane(); p.cursor < p.viewportY || p.cursor >= p.viewportY+p.listRows() {
		t.Errorf("G: cursor %d out of view at %d, %d rows", p.cursor, p.viewportY, p.listRows())
	}
}

// "/" opens the search, and inside it the letters, Space and Delete type (Delete edits)
// rather than run their actions; Esc ends it, and the letters move again.
func TestVimSearch(t *testing.T) {
	m := vimModel(t)
	m = send(t, m, key('/'))
	m = send(t, send(t, m, key('l')), key('o'))
	p := m.activePane()
	if f, _ := p.cursorFile(); p.search.Value() != "lo" || f.Name != "locked" {
		t.Fatalf("search %q on %s", p.search.Value(), f.Name)
	}
	for _, k := range []tea.KeyPressMsg{key('d'), key('q'), key('v'), {Code: tea.KeySpace, Text: " "}, press(tea.KeyDelete)} {
		m = send(t, m, k)
	}
	if p := m.activePane(); !p.typing() || p.search.Value() != "lodqv " || len(p.selected) != 0 || len(m.modals) != 0 || len(m.jobs.list()) != 0 || m.quitting {
		t.Fatalf("search %q, %d selected, %d dialogs, %d jobs, quitting %v", p.search.Value(), len(p.selected), len(m.modals), len(m.jobs.list()), m.quitting)
	}
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, key('g'))
	if p := m.activePane(); p.typing() || p.cursor != 0 {
		t.Errorf("after Esc: typing %v, cursor %d", p.typing(), p.cursor)
	}
	// A paste goes into an open search.
	m = send(t, send(t, m, key('/')), tea.PasteMsg{Content: "src"})
	if p := m.activePane(); p.search.Value() != "src" {
		t.Errorf("paste: search %q", p.search.Value())
	}
}

// In the twin preset a letter still starts the quick search.
func TestTwinLettersSearch(t *testing.T) {
	m := goldenModel(t, 80, 12, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, key('j'))
	if p := m.activePane(); p.search.Value() != "j" {
		t.Errorf("j: search %q", p.search.Value())
	}
}

// type_to_search applies to any preset: off in twin, a letter does nothing and + still
// runs Select Group; on in vim, a letter no action has starts the search, and j moves.
func TestTypeToSearch(t *testing.T) {
	off, on := false, true
	m := goldenModel(t, 80, 12, fixtureHome(), "/home/user/projects", "/home/user/backup")
	c := m.cfg
	c.Keymap.TypeToSearch = &off
	m.cfg = c
	m = send(t, m, key('n'))
	if p := m.activePane(); p.typing() || p.cursor != 0 {
		t.Fatalf("n: typing %v, cursor %d", p.typing(), p.cursor)
	}
	if m = send(t, m, key('+')); len(m.modals) != 1 {
		t.Fatalf("+ opened %d dialogs", len(m.modals))
	}

	m = vimModel(t)
	c = m.cfg
	c.Keymap.TypeToSearch = &on
	m.cfg = c
	m = send(t, m, key('j'))
	m = send(t, m, key('n'))
	if p := m.activePane(); p.search.Value() != "n" {
		t.Errorf("search %q, cursor %d", p.search.Value(), p.cursor)
	}

	for _, tt := range []struct {
		c    keymapConfig
		want bool
	}{{keymapConfig{}, true}, {keymapConfig{Preset: "mc"}, true}, {keymapConfig{Preset: "vim"}, false}, {keymapConfig{Preset: "vim", TypeToSearch: &on}, true}, {keymapConfig{TypeToSearch: &off}, false}} {
		if got := tt.c.typeToSearch(); got != tt.want {
			t.Errorf("%+v: %v", tt.c, got)
		}
	}
}

// type_to_search is read from the config file.
func TestTypeToSearchInTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[keymap]\npreset = \"vim\"\ntype_to_search = true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	c, _, err := loadConfig(path)
	if err != nil || !c.Keymap.typeToSearch() {
		t.Errorf("type_to_search %v, %v", c.Keymap.TypeToSearch, err)
	}
}

// d is trash_ask: it always asks, with an armed question, so a reflexive dd asks once and
// its second d answers nothing; nor does a y typed at once. y after a still moment trashes,
// and the trash is undone. F8 still trashes at once.
func TestVimTrash(t *testing.T) {
	_, dir, m := trashFixture(t, "a", "b")
	m = withPreset("vim")(t, m)
	now := time.Unix(1000, 0)
	m.keyClock = func() time.Time { return now }
	m = send(t, send(t, m, key('d')), key('d'))
	c, ok := top(m).(confirmModal)
	if !ok || c.prompt != "Move a to the trash?" || len(m.modals) != 1 {
		t.Fatalf("dd opened %d dialogs, %#v", len(m.modals), top(m))
	}
	if m = send(t, m, key('y')); top(m) == nil {
		t.Fatal("a y at once answered the question")
	}
	if _, err := os.Lstat(filepath.Join(dir, "a")); err != nil {
		t.Fatalf("a trashed before the answer: %v", err)
	}
	now = now.Add(time.Second)
	if m = send(t, m, key('y')); top(m) != nil || len(m.errLog) != 0 {
		t.Fatalf("%T still open, log %+v", top(m), m.errLog)
	}
	assertGone(t, filepath.Join(dir, "a"))
	if got := lastTrashed(m); len(got) != 1 || got[0].originalPath != filepath.Join(dir, "a") {
		t.Fatalf("no undo of the trash: %+v", got)
	}
	// n says no at once, guard or not.
	now = now.Add(time.Second)
	if m = send(t, send(t, m, key('d')), key('n')); top(m) != nil {
		t.Fatalf("n left %T open", top(m))
	}
	if m = send(t, m, trashKey); top(m) != nil {
		t.Fatalf("F8 asked: %T", top(m))
	}
	assertGone(t, filepath.Join(dir, "b"))

	if got := trashPrompt([]file{{Name: "a"}, {Name: "b"}}); got != "Move 2 items to the trash?" {
		t.Errorf("prompt %q", got)
	}
}

// The sequence of a QA report, in the vim preset: h, l into an unreadable folder, h, then
// "/", d, Esc, d, a second, Esc. Nothing is trashed: the d typed into the search types, the
// second d asks, and Esc says no. Nor when the terminal reads the Esc and the d after it as
// one key, Alt+D (a quick hand, tmux, ssh): in the vim preset Alt+D is no key, where it
// was Trash, which asks nothing. Esc then d one by one, at once, asks and answers nothing.
func TestVimEscDNeverTrashes(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a folder of mode 000")
	}
	homeTrash(t)
	base := realDir(t, t.TempDir())
	work := filepath.Join(base, "work")
	mkdirs(t, work, "tree/sub", "locked")
	writeFiles(t, filepath.Join(work, "tree"), "data", "f")
	locked := filepath.Join(work, "locked")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	m := withPreset("vim")(t, newTestModel(t, filepath.Join(work, "tree"), base))
	now := time.Unix(1000, 0)
	m.keyClock = func() time.Time { return now }
	step := func(msgs ...tea.Msg) {
		t.Helper()
		for _, msg := range msgs {
			now = now.Add(150 * time.Millisecond) // A quick hand
			m = send(t, m, msg)
		}
	}
	step(key('h'))
	m = cursorTo(t, m, "locked")
	step(key('l'), key('h'))
	if m.activePane().path != base || len(m.errLog) == 0 {
		t.Fatalf("h l h: at %s, log %+v", m.activePane().path, m.errLog)
	}
	step(key('l'))
	m = cursorTo(t, m, "tree")
	stillThere := func(when string) {
		t.Helper()
		for _, name := range []string{"tree", "locked"} {
			if _, err := os.Lstat(filepath.Join(work, name)); err != nil {
				t.Fatalf("%s: %s trashed (%v); jobs %d", when, name, err, len(m.jobs.list()))
			}
		}
		if len(m.jobs.list()) != 0 || lastTrashed(m) != nil {
			t.Fatalf("%s: %d jobs", when, len(m.jobs.list()))
		}
	}

	step(key('/'), key('d'), press(tea.KeyEscape), key('d'))
	if _, ok := top(m).(confirmModal); !ok {
		t.Fatalf("/ d Esc d: %T on top", top(m))
	}
	now = now.Add(time.Second)
	step(press(tea.KeyEscape))
	if top(m) != nil {
		t.Fatalf("Esc left %T open", top(m))
	}
	stillThere("/ d Esc d, Esc")

	m = cursorTo(t, m, "tree")
	step(key('/'), key('d'), alt('d'), press(tea.KeyEscape))
	stillThere("/ d Alt+D Esc")
	step(alt('d'), alt('d'))
	stillThere("Alt+D")
	if top(m) != nil || m.activePane().typing() {
		t.Fatalf("Alt+D: %T on top, typing %v", top(m), m.activePane().typing())
	}

	m = cursorTo(t, m, "tree")
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, key('d')) // At once: the clock does not move
	m = send(t, m, key('y'))
	m = send(t, m, key('d'))
	if _, ok := top(m).(confirmModal); !ok {
		t.Fatalf("Esc d y d: %T on top", top(m))
	}
	stillThere("Esc d y d")
	now = now.Add(time.Second)
	step(key('n'))
	stillThere("n")
}

// r renames, v selects and moves down, o opens the folder in the other pane, q quits.
func TestVimLetters(t *testing.T) {
	dir, other := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	mkdirs(t, dir, "docs", "locked")
	m := withPreset("vim")(t, newTestModel(t, dir, other))
	m = cursorTo(t, m, "docs")
	if m = send(t, m, key('r')); len(m.modals) != 1 {
		t.Fatalf("r opened %d dialogs", len(m.modals))
	}
	if _, ok := top(m).(inputModal); !ok {
		t.Fatalf("r opened %T", top(m))
	}
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, key('o'))
	if m.inactivePane().path != filepath.Join(dir, "docs") {
		t.Errorf("o: the other pane is at %s", m.inactivePane().path)
	}
	m = send(t, m, key('v'))
	if f, _ := m.activePane().cursorFile(); len(m.activePane().selected) != 1 || f.Name != "locked" {
		t.Errorf("v: %d selected, cursor on %s", len(m.activePane().selected), f.Name)
	}
	if next, _ := m.Update(key('q')); !next.(model).quitting {
		t.Error("q did not quit")
	}
}

// While the side panel has the keyboard, h, d, r and w are the panel's even where they do
// not apply (info): they never run what the vim preset gives them. j and k move the pane.
func TestPanelKeepsItsLetters(t *testing.T) {
	_, dir, m := trashFixture(t, "a", "b")
	m = withPreset("vim")(t, m)
	m = send(t, m, ctrl('l')) // Info
	m = send(t, m, press(tea.KeyTab))
	if !m.panel.focused || m.panel.mode != panelInfo {
		t.Fatalf("panel focused %v, mode %v", m.panel.focused, m.panel.mode)
	}
	path := m.activePane().path
	for _, r := range "hdrw" {
		m = send(t, m, key(r))
		if top(m) != nil || m.activePane().path != path || !m.panel.focused {
			t.Fatalf("%c: %T opened, at %s, focused %v", r, top(m), m.activePane().path, m.panel.focused)
		}
	}
	if _, err := os.Lstat(filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	before := m.activePane().cursor
	if m = send(t, m, key('j')); m.activePane().cursor != before+1 {
		t.Errorf("j: cursor %d, was %d", m.activePane().cursor, before)
	}
}

// The navigation actions keep the pane's rules: a move to another entry ends a lost
// selection and a Shift range, g at the top keeps a lost selection, and half a page in Brief
// mode is half of what the columns show.
func TestNavigationActionsKeepThePaneRules(t *testing.T) {
	m := vimModel(t)
	m.activePane().selectionLost = true
	if m = send(t, m, key('g')); !m.activePane().selectionLost {
		t.Error("g at the top ended the lost selection")
	}
	if m = send(t, m, key('j')); m.activePane().selectionLost {
		t.Error("j left the lost selection")
	}
	m = send(t, m, press(tea.KeyHome))
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyDown, Mod: tea.ModShift})
	if m.activePane().ranging == rangeNone {
		t.Fatal("no range")
	}
	if m = send(t, m, key('j')); m.activePane().ranging != rangeNone {
		t.Error("j left the range on")
	}

	m = goldenModel(t, 100, 8, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = withPreset("vim")(t, m)
	m = send(t, m, alt('t')) // Brief
	p := m.activePane()
	if p.mode != listingBrief || p.briefColumns() < 2 {
		t.Fatalf("mode %v, %d columns", p.mode, p.briefColumns())
	}
	half := max(p.pageSize()/2, 1)
	if m = send(t, m, ctrl('d')); m.activePane().cursor != min(half, len(p.files)-1) {
		t.Errorf("Ctrl+D in Brief: cursor %d, want %d (page %d)", m.activePane().cursor, half, p.pageSize())
	}
}

// open is Enter: on ".." at the top of an archive it leaves it, onto the archive; on a
// search result it goes to the result in its folder.
func TestOpenActionNested(t *testing.T) {
	local, other := t.TempDir(), t.TempDir()
	writeArchive(t, local, "outer.zip", zipBytes(t, zm{name: "a.txt", body: "a"}))
	m := withPreset("vim")(t, newTestModel(t, local, other))
	m = enterArchive(t, m, "outer.zip")
	if m.leftPane.path != "/" {
		t.Fatalf("at %q", m.leftPane.path)
	}
	m = send(t, cursorTo(t, m, ".."), key('l'))
	if f, _ := m.leftPane.cursorFile(); !isLocal(m.leftPane.source) || m.leftPane.path != local || f.Name != "outer.zip" {
		t.Fatalf("l on ..: %T %q on %q", m.leftPane.source, m.leftPane.path, f.Name)
	}

	root := findTree(t)
	m = findFor(t, withPreset("vim")(t, newTestModel(t, root, other)), "*.go")
	m = send(t, resultTo(t, m, "sub/c.go"), key('l'))
	if f, _ := m.leftPane.cursorFile(); !isLocal(m.leftPane.source) || m.leftPane.path != filepath.Join(root, "sub") || f.Name != "c.go" {
		t.Errorf("l on a result: %T %q on %q", m.leftPane.source, m.leftPane.path, f.Name)
	}
}
