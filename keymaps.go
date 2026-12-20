package main

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// Key presets: [keymap] preset sets which keys the actions start from, before [keys].
//
//   - "twin" (the default) is the keys of defaultActions, unchanged.
//   - "mc" and "tc" bring the keys a Midnight Commander or a Total Commander hand reaches
//     for, where Twin has the action and the terminal can send the key.
//
// A preset is an entry of presetKeys, written as [keys] is: an action it names gets
// exactly the keys it lists (so it lists the default keys it keeps), and any other action
// loses those keys. config.actions applies it to the defaults with applyKeys and then the
// user's [keys] over the result the same way, so the user's keys beat the preset's. A
// preset never binds one of paneKeys, and quit keeps a key; TestPresetsApply checks both
// for every preset. A preset change in the config file applies live, as [keys] does.
//
// What a preset cannot give (chords such as mc's Ctrl+X prefix, F9's menu bar, keys only
// the Kitty keyboard protocol sends without a fallback) is listed in DOCUMENTATION.md.
//
// The vim preset moves with letters (hjkl, g and G, Ctrl+D and Ctrl+U) through the
// navigation actions (cursor_down and the rest, open), which are the pane's own moves as
// actions: the pane's keys stay its own. Beyond that it gives letters only to actions that
// ask first or can be undone (d trash_ask, which always asks, with a guard so that a
// reflexive dd asks once and answers nothing; r rename, v select, o open in other; q quits
// at once, as in ranger and lf, asking only while jobs run). Trash gives up Alt+D (F8 and
// Delete stay): a terminal sends Alt+D as Esc then d, so the Esc a vim hand presses before
// d, read with it at once (a quick hand, tmux, ssh), was Alt+D and trashed without asking.
// It also implies type_to_search = false: a letter no action has does
// nothing rather than start a quick search, which "/" (quick_search) opens; inside the
// search every key that types types, as in any preset (runKey).

// keymapConfig is the [keymap] section.
type keymapConfig struct {
	// Preset is the keys the actions start from: "twin" (the default), "mc", "tc" or "vim".
	Preset string `toml:"preset"`
	// TypeToSearch says whether typing a character no action has starts the quick search;
	// nil is true, except in the vim preset.
	TypeToSearch *bool `toml:"type_to_search"`
}

// presetNames are the presets, in the order of the documentation.
var presetNames = []string{"twin", "mc", "tc", "vim"}

// typeToSearch is TypeToSearch with its default: false for the vim preset, else true.
func (c keymapConfig) typeToSearch() bool {
	if c.TypeToSearch != nil {
		return *c.TypeToSearch
	}
	return c.name() != "vim"
}

// name is the preset chosen, "twin" when none is.
func (c keymapConfig) name() string {
	if c.Preset == "" {
		return "twin"
	}
	return c.Preset
}

// keys returns the keys of the preset chosen, or an error naming the presets there are.
func (c keymapConfig) keys() (map[string][]string, error) {
	keys, ok := presetKeys[c.name()]
	if !ok {
		quoted := make([]string, len(presetNames))
		for i, n := range presetNames {
			quoted[i] = fmt.Sprintf("%q", n)
		}
		return nil, fmt.Errorf("keymap.preset: %q is not a preset; write %s or %s", c.Preset,
			strings.Join(quoted[:len(quoted)-1], ", "), quoted[len(quoted)-1])
	}
	return keys, nil
}

// presetKeys are the presets by name: action name → its keys, as [keys] writes them.
var presetKeys = map[string]map[string][]string{
	"twin": nil,
	// Midnight Commander: Ctrl+T marks (Insert too), Ctrl+U swaps the panels, Ctrl+Space
	// counts a folder, Alt+H is the command history. New Tab and the directory history
	// give their keys up and stay in the palette.
	"mc": {
		"select":          {"insert", "ctrl+t"},
		"swap_panes":      {"ctrl+u"},
		"folder_size":     {"space", "ctrl+space"},
		"command_history": {"alt+h"},
	},
	// Total Commander: Space selects (Folder Size goes to the palette), Ctrl+D the hotlist,
	// Ctrl+S the quick filter, Ctrl+F an FTP (here SFTP) connection, Ctrl+U swaps the
	// panels, Alt+Down the folder history, Ctrl+P and Ctrl+Enter type the folder and the
	// name on the command line, Ctrl+PgUp goes up. The palette keeps F9 for Ctrl+P. TC's
	// Alt+Enter (properties) stays Insert Names, whose key it is in Twin, and which Ctrl+Enter
	// gives only under the Kitty keyboard protocol; Info stays Ctrl+L.
	"tc": {
		"select":       {"insert", "space"},
		"favorites":    {"alt+f", "ctrl+\\", "ctrl+d"},
		"filter":       {"ctrl+s"},
		connectAction:  {"alt+s", "ctrl+f"},
		"swap_panes":   {"ctrl+u"},
		"history":      {"alt+h", "alt+down"},
		"insert_dir":   {"ctrl+p"},
		"insert_names": {"alt+enter", "ctrl+enter"},
		"insert_paths": {"ctrl+shift+enter"},
		"parent":       {"ctrl+pgup"},
	},
	// vim: see the comment at the top. Ctrl+U is half a page here, not swap_panes; F10,
	// Alt+Q and Ctrl+C still quit, and ":" is the command line as in every preset.
	"vim": {
		"cursor_down":    {"j"},
		"cursor_up":      {"k"},
		"parent":         {"h"},
		"open":           {"l"},
		"cursor_top":     {"g"},
		"cursor_bottom":  {"G"},
		"half_page_down": {"ctrl+d"},
		"half_page_up":   {"ctrl+u"},
		"quick_search":   {"/"},
		"quit":           {"alt+q", "f10", "ctrl+c", "q"},
		"trash_ask":      {"d"},
		"trash":          {"f8", "delete"}, // Not Alt+D, which Esc then d arrives as: see above
		"rename":         {"shift+f6", "alt+r", "r"},
		"select":         {"insert", "v"},
		"open_in_other":  {"alt+o", "o"},
	},
}

// cursorAction makes a navigation action of move: it moves the active pane's cursor as the
// pane's keys do (see pane.update), keeping the cursor in view, and an entry newly under
// the cursor ends a lost selection.
func cursorAction(move func(p *pane)) func(m *model) tea.Cmd {
	return func(m *model) tea.Cmd {
		m.movePane(func(p *pane) tea.Cmd { move(p); return nil })
		return nil
	}
}

// movePane runs step on the active pane as pane.update runs a key: a cursor that lands on
// another entry ends a lost selection (selectionLost), and the listing follows the cursor.
func (m *model) movePane(step func(p *pane) tea.Cmd) tea.Cmd {
	p := m.activePane()
	before, _ := p.cursorFile()
	cmd := step(p)
	if after, _ := p.cursorFile(); after.Path != before.Path {
		p.selectionLost = false
	}
	p.followCursor()
	return cmd
}

// openEntry is the open action: Enter on the entry under the cursor (pane.openCursor).
func (m *model) openEntry() tea.Cmd {
	return m.movePane((*pane).openCursor)
}

// typedOff reports whether msg is text the active pane would take for a new quick search
// while [keymap] type_to_search is off: a typed character or a paste with no search open.
// Update drops it, so a letter no action has does nothing.
func (m *model) typedOff(msg tea.Msg) bool {
	if m.cfg.Keymap.typeToSearch() || m.activePane().typing() {
		return false
	}
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		return msg.Text != ""
	case tea.PasteMsg:
		return true
	}
	return false
}
