package main

import (
	"fmt"
	"strings"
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
// The vim preset (Phase 8.2) adds an entry here, and with it what it needs beyond keys
// (letters that never start a quick search; "/" is quick_search).

// keymapConfig is the [keymap] section.
type keymapConfig struct {
	// Preset is the keys the actions start from: "twin" (the default), "mc" or "tc".
	Preset string `toml:"preset"`
}

// presetNames are the presets, in the order of the documentation.
var presetNames = []string{"twin", "mc", "tc"}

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
}
