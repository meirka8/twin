package main

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

func TestNormalizeKey(t *testing.T) {
	for _, tt := range []struct{ key, want string }{
		{"alt+c", "alt+c"},
		{"Alt+F5", "alt+f5"},
		{"shift+CTRL+x", "ctrl+shift+x"},
		{"ENTER", "enter"},
		{"Alt+D", "alt+d"}, // Bubble Tea reports Alt+Shift+D as alt+shift+d
		{"D", "D"},         // A character alone is matched as typed
		{"shift+q", "Q"},   // Bubble Tea reports Shift and a letter as the capital typed
		{" ", "space"},
		{"Shift+Space", "shift+space"},
		{"alt+PgDown", "alt+pgdown"},
		{"MediaPlay", "mediaplay"},
		{"ctrl+ ", "ctrl+space"},
		{"ctrl+Plus", "ctrl+plus"}, // The keypad's +
		{"+", "+"},
		{"alt++", "alt++"},
		{"super+hyper+meta+shift+alt+ctrl+a", "ctrl+alt+shift+meta+hyper+super+a"},
	} {
		if got, err := normalizeKey(tt.key); err != nil || got != tt.want {
			t.Errorf("normalizeKey(%q) = %q, %v; want %q", tt.key, got, err, tt.want)
		}
	}
	for _, key := range []string{
		"", "alt+", "cmd+c", "alt+option+x",
		"escape", "pagedown", "return", "del", "alt+enterr", // Not Bubble Tea's names
		"shift+1",         // Types "!"
		"ctrl+א", "alt+ש", // Read as the US-layout letter in Kitty-protocol terminals
		"capslock", "numlock", "leftshift", "rightalt", // Reported only when a terminal reports every key
	} {
		if got, err := normalizeKey(key); err == nil {
			t.Errorf("normalizeKey(%q) = %q, want an error", key, got)
		}
	}
}

// writeConfig writes content to config.toml in a new directory and returns its path.
func writeConfig(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// keysOf returns the keys of the action called name.
func keysOf(actions []action, name string) []string {
	i := slices.IndexFunc(actions, func(a action) bool { return a.name == name })
	return actions[i].keys
}

func TestConfigKeys(t *testing.T) {
	for _, tt := range []struct {
		name, config string
		want         map[string][]string // Action → its keys; the others keep their defaults
	}{
		{"no file", "", nil},
		{"empty section", "[keys]", nil},
		{"rebind", `[keys]
copy = ["ctrl+k", "F5"]`, map[string][]string{"copy": {"ctrl+k", "f5"}}},
		{"take a key from another action", `[keys]
copy = ["Alt+D"]`, map[string][]string{"copy": {"alt+d"}, "trash_ask": {}, "trash": {"f8", "delete"}}},
		{"alt+d back on trash", `[keys]
trash = ["alt+d"]`, map[string][]string{"trash": {"alt+d"}, "trash_ask": {}}},
		{"unbind", `[keys]
trash = []`, map[string][]string{"trash": {}}},
		{"swap", `[keys]
copy = ["alt+m"]
move = ["alt+c"]`, map[string][]string{"copy": {"alt+m"}, "move": {"alt+c"}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml") // Missing for "no file"
			if tt.config != "" {
				path = writeConfig(t, tt.config)
			}
			_, actions, err := loadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range defaultActions() {
				want, ok := tt.want[d.name]
				if !ok {
					want = d.keys
				}
				if got := keysOf(actions, d.name); !slices.Equal(got, want) {
					t.Errorf("%s: keys %q, want %q", d.name, got, want)
				}
			}
		})
	}
}

func TestConfigPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", "/xdg/config")
	if p, err := configPath(); err != nil || p != "/xdg/config/twin/config.toml" {
		t.Errorf("with XDG_CONFIG_HOME: %q, %v", p, err)
	}
	for _, dir := range []string{"", "relative/config"} { // A relative one is ignored, as the spec says
		t.Setenv("XDG_CONFIG_HOME", dir)
		if p, err := configPath(); err != nil || p != filepath.Join(home, ".config/twin/config.toml") {
			t.Errorf("XDG_CONFIG_HOME=%q: %q, %v", dir, p, err)
		}
	}
}

func TestConfigMistakesChangeNothing(t *testing.T) {
	for _, tt := range []struct{ name, config, want string }{
		{"invalid TOML", "[keys", "toml"},
		{"not a list", `[keys]
copy = "alt+c"`, "keys.copy"},
		{"unknown setting", `[theme]
shade = "nord"`, "unknown setting theme.shade"},
		{"unknown theme", `[theme]
name = "solarized"`, `no theme is called "solarized"`},
		{"unknown mode", `[theme]
mode = "dim"`, `"dim" is not a mode`},
		{"unknown colour", `[theme.colors]
directory = "#123456"`, `no colour is called "directory"`},
		{"unknown dotted colour", `[theme.colors]
git.changed = "#123456"`, `no colour is called "git.changed"`},
		{"bad hex", `[theme.colors]
dir = "#12345g"`, `theme.colors.dir: "#12345g" is not a colour`},
		{"colour out of range", `[theme.colors]
dir = "256"`, `"256" is not a colour`},
		{"colour not a number or string", `[theme.colors]
dir = 4.5`, "theme.colors.dir: 4.5 is not a colour"},
		{"colour number out of range", `[theme.colors]
dir = 300`, "theme.colors.dir: 300 is not a colour"},
		{"colours not a table", `[theme]
colors = 5`, "colors"},
		{"keys and theme", `[keys]
cpy = []
[theme]
name = "x"`, `no theme is called "x"`},
		{"unknown action", `[keys]
cpy = ["alt+c"]`, `no action is called "cpy"`},
		{"unknown modifier", `[keys]
copy = ["cmd+c"]`, `unknown modifier "cmd"`},
		{"key given twice", `[keys]
copy = ["ctrl+k"]
move = ["CTRL+k"]`, "ctrl+k is given to both copy and move"},
		{"key listed twice", `[keys]
copy = ["ctrl+k", "Ctrl+k"]`, "listed twice"},
		{"quit without keys", `[keys]
quit = []`, "quit must keep a key"},
		{"quit's keys taken", `[keys]
copy = ["alt+q", "f10", "ctrl+c"]`, "quit must keep a key"},
		{"a range key of the pane", `[keys]
select = ["shift+down"]`, "shift+down moves around the pane"},
		{"a key of the pane", `[keys]
preview = ["Enter"]`, "enter moves around the pane"},
		{"unknown key name", `[keys]
copy = ["escape"]`, `unknown key "escape"`},
		{"two mistakes", `[keys]
cpy = []
mve = []`, `no action is called "mve"`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := writeConfig(t, tt.config)
			_, actions, err := loadConfig(path)
			if err == nil || actions != nil {
				t.Fatalf("got %d actions, error %v; want no actions and an error", len(actions), err)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not say %q", err, tt.want)
			}
			for _, line := range strings.Split(err.Error(), "\n") {
				if !strings.HasPrefix(line, path+": ") {
					t.Errorf("error line %q does not name the file", line)
				}
			}
		})
	}
}

func TestUnknownSectionIsOneMistake(t *testing.T) {
	_, _, err := loadConfig(writeConfig(t, "[look]\nname = \"nord\"\naccent = 1"))
	if err == nil || strings.Count(err.Error(), "\n") != 0 || !strings.HasSuffix(err.Error(), "unknown setting look") {
		t.Fatalf("error %q, want one line about the look section", err)
	}
}

func TestInitWatchesTheConfig(t *testing.T) {
	defer func(d time.Duration) { configPollInterval = d }(configPollInterval)
	configPollInterval = 0

	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.configPath = writeConfig(t, "[keys]\ncopy = [\"ctrl+k\"]") // Written after Twin started
	batch, ok := m.Init()().(tea.BatchMsg)
	if !ok {
		t.Fatal("Init returned a single command")
	}
	for _, cmd := range batch {
		if msg, ok := cmd().(configMsg); ok {
			if next, _ := m.Update(msg); next.(model).keymap["ctrl+k"].name != "copy" {
				t.Fatal("the config check started by Init did not apply the file")
			}
			return
		}
	}
	t.Fatal("Init does not watch the config file")
}

func TestConfigReloadsWhenItChanges(t *testing.T) {
	defer func(d time.Duration) { configPollInterval = d }(configPollInterval)
	configPollInterval = 0

	path := filepath.Join(t.TempDir(), "config.toml")
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.configPath, m.configStamp = path, stampOf(path)
	// check runs one check of the config file, as Init and every configMsg schedule it.
	check := func(m model) model {
		t.Helper()
		msg := watchConfigCmd(m.configPath, m.configStamp, m.ezaStamp)()
		next, cmd := m.Update(msg)
		if cmd == nil {
			t.Fatal("no next check scheduled")
		}
		return next.(model)
	}
	write := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	if m = check(m); m.keymap["alt+c"].name != "copy" {
		t.Fatal("no config file: Alt+C does not copy")
	}

	write(`[keys]
copy = ["ctrl+k"]`)
	m = check(m)
	if m.keymap["ctrl+k"].name != "copy" || m.keyOf("copy") != "ctrl+k" {
		t.Fatalf("after the change, ctrl+k runs %q and copy is on %q", m.keymap["ctrl+k"].name, m.keyOf("copy"))
	}
	if _, ok := m.keymap["alt+c"]; ok {
		t.Fatal("Alt+C still bound after copy was moved to Ctrl+K")
	}

	write(`[keys]
copy = ["cmd+k"]`) // A mistake: reported once, and the keys stay
	m = check(m)
	if m.toast == "" || len(m.errLog) != 1 || m.keymap["ctrl+k"].name != "copy" {
		t.Fatalf("mistake: toast %q, log %v, ctrl+k runs %q", m.toast, m.errLog, m.keymap["ctrl+k"].name)
	}
	if m = check(m); len(m.errLog) != 1 {
		t.Fatalf("the same mistake was reported again: %v", m.errLog)
	}

	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if m = check(m); m.keymap["alt+c"].name != "copy" {
		t.Fatal("config file removed: Alt+C does not copy again")
	}
}

// withRenamedSettings makes table the renamed settings for the test.
func withRenamedSettings(t *testing.T, table map[string]renamedSetting) {
	t.Helper()
	old := renamedSettings
	renamedSettings = table
	t.Cleanup(func() { renamedSettings = old })
}

func TestRenamedSettings(t *testing.T) {
	withRenamedSettings(t, map[string]renamedSetting{
		"view.auto_refresh": {to: "view.watch"},
		"old_section.thing": {to: "panes.show_hidden"},
		"view.gone":         {why: "write [view] mode instead"},
	})
	t.Run("an old name still works, with a notice", func(t *testing.T) {
		c, err := readConfig(writeConfig(t, "[view]\nauto_refresh = false\nicons = \"none\"\n\n[old_section]\nthing = true\n"))
		if err != nil {
			t.Fatal(err)
		}
		if c.View.Watch == nil || *c.View.Watch || c.View.Icons != "none" {
			t.Errorf("view = %+v; want watch = false and icons = none", c.View)
		}
		if c.Panes.ShowHidden == nil || !*c.Panes.ShowHidden {
			t.Errorf("panes = %+v; want show_hidden = true", c.Panes)
		}
		want := []string{
			"setting old_section.thing is now called panes.show_hidden; the old name still works for now",
			"setting view.auto_refresh is now called view.watch; the old name still works for now",
		}
		if !slices.Equal(c.renamed, want) {
			t.Errorf("notices = %q; want %q", c.renamed, want)
		}
	})
	t.Run("the notices are logged when the config is set", func(t *testing.T) {
		m := newModel(t.TempDir(), t.TempDir())
		c, err := readConfig(writeConfig(t, "[view]\nauto_refresh = false\n"))
		if err != nil {
			t.Fatal(err)
		}
		m.setConfig(c, defaultActions())
		if !strings.Contains(fmt.Sprint(m.errLog), "view.auto_refresh is now called view.watch") {
			t.Errorf("log = %v; want the notice", m.errLog)
		}
	})
	t.Run("both names are an error", func(t *testing.T) {
		_, err := readConfig(writeConfig(t, "[view]\nauto_refresh = false\nwatch = true\n"))
		if err == nil || !strings.Contains(err.Error(), "view.auto_refresh is now view.watch") {
			t.Errorf("err = %v; want it to name the new setting", err)
		}
	})
	t.Run("one that cannot be mapped says what to write", func(t *testing.T) {
		_, err := readConfig(writeConfig(t, "[view]\ngone = 1\n"))
		if err == nil || !strings.Contains(err.Error(), "write [view] mode instead") {
			t.Errorf("err = %v; want the reason", err)
		}
	})
	t.Run("a mistake after the move names the old setting without positions", func(t *testing.T) {
		_, err := readConfig(writeConfig(t, "[view]\nauto_refresh = \"yes\"\n"))
		if err == nil || !strings.Contains(err.Error(), "setting view.auto_refresh (now view.watch): ") || strings.Contains(err.Error(), "line") {
			t.Errorf("err = %v; want it to name the setting and no line", err)
		}
	})
	t.Run("an unknown setting is still an error", func(t *testing.T) {
		_, err := readConfig(writeConfig(t, "[view]\nauto_refresh = false\nbogus = 1\n"))
		if err == nil || !strings.Contains(err.Error(), "unknown setting view.bogus") {
			t.Errorf("err = %v; want unknown setting view.bogus", err)
		}
	})
}

// TestRenamedSettingsAreMappable checks that no entry of the real table is inside an array of
// tables, which the mapping does not walk, and that a quoted key part reads as one part.
func TestRenamedSettingsAreMappable(t *testing.T) {
	for old := range renamedSettings {
		switch first, _, _ := strings.Cut(old, "."); first {
		case "open", "menu", "plugin":
			t.Errorf("renamedSettings[%q] is inside an array of tables, which cannot be mapped", old)
		}
	}
	withRenamedSettings(t, map[string]renamedSetting{`view."odd.name"`: {to: "view.watch"}})
	c, err := readConfig(writeConfig(t, "[view]\n\"odd.name\" = false\n"))
	if err != nil || c.View.Watch == nil || *c.View.Watch {
		t.Errorf("config %+v, err %v; want watch = false", c.View, err)
	}
	withRenamedSettings(t, map[string]renamedSetting{"open.x": {to: "view.watch"}})
	if _, err := readConfig(writeConfig(t, "[[open]]\nx = 1\n")); err == nil || !strings.Contains(err.Error(), "cannot be renamed automatically") {
		t.Errorf("err = %v; want a refusal to map inside an array of tables", err)
	}
}

// TestRenamedSettingsAreComplete checks that each entry of the real table says what the
// setting is now, or why it cannot be mapped.
func TestRenamedSettingsAreComplete(t *testing.T) {
	for old, r := range renamedSettings {
		if r.to == "" && r.why == "" {
			t.Errorf("renamedSettings[%q] has neither a new name nor a reason", old)
		}
	}
}
