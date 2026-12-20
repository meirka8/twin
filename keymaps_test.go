package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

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
	for _, want := range []string{"keymap.preset", `"emacs"`, `"twin", "mc" or "tc"`} {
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
