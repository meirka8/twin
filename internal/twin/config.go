package twin

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/BurntSushi/toml"
)

// configPollInterval is how often Twin checks the config file for changes.
var configPollInterval = 2 * time.Second

// config is the contents of config.toml. A section comes with the feature it sets up.
type config struct {
	// Keys gives actions, by name, the keys that run them instead of their default ones
	// (or the preset's).
	Keys map[string][]string `toml:"keys"`
	// Keymap is the [keymap] section: the preset the keys start from; see keymaps.go.
	Keymap keymapConfig `toml:"keymap"`
	// Theme chooses the colours; see theme.go.
	Theme themeConfig `toml:"theme"`
	// View sets how the panes list their entries; see pane_view.go.
	View viewConfig `toml:"view"`
	// Jobs sets how copies, moves and deletes run; see jobs.go.
	Jobs jobsConfig `toml:"jobs"`
	// Copy sets what a copy keeps and checks; see copy.go.
	Copy copyConfig `toml:"copy"`
	// Panes sets how the panes sort and whether they show hidden files; see sort.go.
	Panes panesConfig `toml:"panes"`
	// Open are the [[open]] rules: which program opens which files; see open.go.
	Open []openRule `toml:"open"`
	// Menu are the [[menu]] entries: the commands of the user menu (F2); see menu.go.
	Menu []menuEntry `toml:"menu"`
	// Plugins are the [[plugin]] entries: programs run as actions plugin.NAME; see plugin.go.
	Plugins []pluginEntry `toml:"plugin"`
	// History sets where the favorites' Recent section comes from; see history.go.
	History historyConfig `toml:"history"`
	// Preview sets what the viewer (F3) and quick view do with a file; see preview.go.
	Preview previewConfig `toml:"preview"`
	// Shell is the [shell] section; see shell.go and cmdline_history.go.
	Shell shellConfig `toml:"shell"`
	// Archives is the [archives] section; see archive_source.go.
	Archives archivesConfig `toml:"archives"`
	// SSH is the [ssh] section: the ssh program of SFTP panes; see ssh_transport.go.
	SSH sshConfig `toml:"ssh"`
	// GUI is the [gui] section, for twin-gui; twin-fm checks it and leaves it be. See
	// terminal_emulator.go.
	GUI guiConfig `toml:"gui"`

	// renamed are the notices for settings the file gives under an old name (renamedSettings).
	renamed []string
}

// archivesConfig is the [archives] section.
type archivesConfig struct {
	// Enter: Enter on a zip or a tar enters it, as a folder (unless an [[open]] rule
	// matches it by name). nil is true.
	Enter *bool `toml:"enter"`
}

// enterOn reports whether Enter enters an archive.
func (c archivesConfig) enterOn() bool { return c.Enter == nil || *c.Enter }

// previewConfig is the [preview] section.
type previewConfig struct {
	// Syntax highlights source code and config files (JSON is laid out either way). nil is
	// true. See preview_text.go.
	Syntax *bool `toml:"syntax"`
	// Markdown renders Markdown files; without it they are highlighted as source. nil is
	// true. See preview_markdown.go.
	Markdown *bool `toml:"markdown"`
	// Programs lets a preview run a program on the file (pdftotext for a PDF, ffprobe for
	// audio and video): false never runs one. nil is true. See preview_tools.go.
	Programs *bool `toml:"programs"`
	// Images is how a picture is drawn: "auto" (the default: the Kitty graphics protocol on
	// kitty and Ghostty, else half blocks), "kitty" (the protocol on any terminal),
	// "halfblocks", or "none" (a line on it, no picture). See preview_image.go and
	// preview_kitty.go.
	Images string `toml:"images"`
}

// options are the preview options the section sets.
func (c previewConfig) options() previewOptions {
	return previewOptions{noSyntax: c.Syntax != nil && !*c.Syntax, noMarkdown: c.Markdown != nil && !*c.Markdown,
		noPrograms: c.Programs != nil && !*c.Programs}
}

// check reports a [preview] setting Twin does not know.
func (c previewConfig) check() error {
	switch c.Images {
	case "", "auto", "kitty", "halfblocks", "none":
		return nil
	}
	return fmt.Errorf("preview.images: %q is not a choice; write \"auto\", \"kitty\", \"halfblocks\" or \"none\"", c.Images)
}

// copyConfig is the [copy] section. A job takes it when it is made, so a change applies to
// the jobs started after it.
type copyConfig struct {
	// Symlinks is "link" (the default: a symlink is copied as a link) or "follow" (what it
	// points at is copied).
	Symlinks string `toml:"symlinks"`
	// PreserveOwner gives each copy its source's owner and group, where permitted.
	PreserveOwner bool `toml:"preserve_owner"`
	// Verify reads each copied file back and compares its sha256 with the source's.
	Verify bool `toml:"verify"`
}

// check reports a [copy] setting Twin does not know.
func (c copyConfig) check() error {
	switch c.Symlinks {
	case "", "link", "follow":
		return nil
	}
	return fmt.Errorf("copy.symlinks: %q is not a choice; write \"link\" or \"follow\"", c.Symlinks)
}

// options are the settings a copy or move job runs with.
func (c copyConfig) options() copyOptions {
	return copyOptions{follow: c.Symlinks == "follow", preserveOwner: c.PreserveOwner, verify: c.Verify}
}

// jobsConfig is the [jobs] section.
type jobsConfig struct {
	// Concurrency is how many jobs run at once, 1 to maxJobConcurrency; unset, the default.
	Concurrency *int `toml:"concurrency"`
}

// concurrency is how many jobs may run at once.
func (j jobsConfig) concurrency() int {
	if j.Concurrency == nil {
		return defaultJobConcurrency
	}
	return *j.Concurrency
}

// check reports a [jobs] setting out of range.
func (j jobsConfig) check() error {
	if n := j.Concurrency; n != nil && (*n < 1 || *n > maxJobConcurrency) {
		return fmt.Errorf("jobs.concurrency: %d is out of range; write a number from 1 to %d", *n, maxJobConcurrency)
	}
	return nil
}

// configPath returns $XDG_CONFIG_HOME/twin/config.toml, or ~/.config/twin/config.toml.
func configPath() (string, error) {
	dir, err := xdgDir("XDG_CONFIG_HOME", ".config")
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "twin", "config.toml"), nil
}

// xdgDir returns the directory in the environment variable env, or ~/fallback when it is
// unset or relative, which the XDG spec says to ignore.
func xdgDir(env, fallback string) (string, error) {
	if dir := os.Getenv(env); filepath.IsAbs(dir) {
		return dir, nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, fallback), nil
}

// readConfig reads the config file at path; a missing file is an empty config. A setting
// Twin does not know is an error, so that a typo does not go unnoticed. One that is in
// renamedSettings works under its old name, with a notice.
func readConfig(path string) (config, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return config{}, nil
	}
	if err != nil {
		return config{}, err
	}
	var c config
	md, err := toml.Decode(string(data), &c)
	if err != nil {
		if dotted := dottedKeys(path); dotted != nil {
			return config{}, dotted
		}
		return config{}, err
	}
	if old := renamedIn(md); len(old) > 0 {
		return readRenamed(string(data), old)
	}
	return c, unknownSettings(md)
}

// renamedSetting says what a setting that was renamed is now: to is its dotted name now
// (bare names only, no quoting), or empty for one that cannot be mapped, which why explains.
type renamedSetting struct {
	to, why string
}

// renamedSettings are the names config settings had in earlier versions, by dotted name
// ("view.watch", as toml.Key.String writes it). A config that still uses one works, with a
// notice that names the new one, for the whole minor series after the rename (see Stability
// in DOCUMENTATION.md); one that cannot be mapped is an error that says what to write. A
// setting inside an array of tables ([[open]], [[menu]], [[plugin]]) cannot be listed here.
// No setting has been renamed yet.
var renamedSettings = map[string]renamedSetting{}

// renamedIn returns the settings of the file that md did not decode and that are in
// renamedSettings, as their keys, sorted by name.
func renamedIn(md toml.MetaData) []toml.Key {
	var old []toml.Key
	for _, key := range md.Undecoded() {
		if _, ok := renamedSettings[key.String()]; ok {
			old = append(old, key)
		}
	}
	slices.SortFunc(old, func(a, b toml.Key) int { return strings.Compare(a.String(), b.String()) })
	return old
}

// readRenamed decodes data again with the settings of old moved to their new names, which
// is how they decode, and returns the config with a notice for each. A setting that cannot
// be mapped, or that the file also gives under its new name, is an error.
func readRenamed(data string, old []toml.Key) (config, error) {
	var raw map[string]any
	if _, err := toml.Decode(data, &raw); err != nil {
		return config{}, err
	}
	var errs []error
	var notices, moved []string
	for _, key := range old {
		name := key.String()
		r := renamedSettings[name]
		if r.to == "" {
			errs = append(errs, fmt.Errorf("setting %s is not used any more: %s", name, r.why))
			continue
		}
		to := strings.Split(r.to, ".")
		if _, there := lookupSetting(raw, to); there {
			errs = append(errs, fmt.Errorf("setting %s is now %s, and the file gives both; keep %s", name, r.to, r.to))
			continue
		}
		v, ok := lookupSetting(raw, key)
		if !ok {
			errs = append(errs, fmt.Errorf("setting %s cannot be renamed automatically; write it as %s", name, r.to))
			continue
		}
		removeSetting(raw, key)
		if err := storeSetting(raw, to, v); err != nil {
			errs = append(errs, fmt.Errorf("setting %s is now %s: %w", name, r.to, err))
			continue
		}
		moved = append(moved, fmt.Sprintf("%s (now %s)", name, r.to))
		notices = append(notices, fmt.Sprintf("setting %s is now called %s; the old name still works for now", name, r.to))
	}
	if len(errs) > 0 {
		return config{}, errors.Join(errs...)
	}
	what := "setting " + strings.Join(moved, ", ")
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(raw); err != nil {
		return config{}, fmt.Errorf("%s: %w", what, err)
	}
	var c config
	md, err := toml.Decode(buf.String(), &c) // The positions in buf mean nothing to the user
	if err != nil {
		err = errors.New(tomlPosition.ReplaceAllString(err.Error(), ""))
		return config{}, fmt.Errorf("%s: %w", what, err)
	}
	if err := unknownSettings(md); err != nil {
		return config{}, err
	}
	c.renamed = notices
	return c, nil
}

// tomlPosition is the "toml: line 2 (last key "view.watch"): " the decoder starts an error
// with, which in text made from a map points nowhere in the user's file.
var tomlPosition = regexp.MustCompile(`^toml: (line \d+( \(last key "[^"]*"\))?: )?`)

// lookupSetting finds the setting with these key parts in the decoded file; false when a
// part is missing or is not a table (an array of tables is not walked).
func lookupSetting(raw map[string]any, parts []string) (any, bool) {
	cur := raw
	for _, part := range parts[:len(parts)-1] {
		next, ok := cur[part].(map[string]any)
		if !ok {
			return nil, false
		}
		cur = next
	}
	v, ok := cur[parts[len(parts)-1]]
	return v, ok
}

// removeSetting deletes the setting with these key parts, and the tables it leaves empty.
func removeSetting(raw map[string]any, parts []string) {
	if len(parts) == 1 {
		delete(raw, parts[0])
		return
	}
	if sub, ok := raw[parts[0]].(map[string]any); ok {
		removeSetting(sub, parts[1:])
		if len(sub) == 0 {
			delete(raw, parts[0])
		}
	}
}

// storeSetting sets the setting with these key parts, making the tables on the way.
func storeSetting(raw map[string]any, parts []string, v any) error {
	cur := raw
	for _, part := range parts[:len(parts)-1] {
		switch next := cur[part].(type) {
		case nil:
			sub := make(map[string]any)
			cur[part] = sub
			cur = sub
		case map[string]any:
			cur = next
		default:
			return fmt.Errorf("%s is not a section", part)
		}
	}
	cur[parts[len(parts)-1]] = v
	return nil
}

// unknownSettings returns an error for each setting of the file that Twin does not know.
func unknownSettings(md toml.MetaData) error {
	var errs []error
	unknown := make(map[string]bool)
	for _, key := range md.Undecoded() {
		if len(key) > 2 && key[0] == "theme" && key[1] == "colors" {
			continue // A dotted colour, such as git.modified, which themeConfig.check reads
		}
		unknown[key.String()] = true
		if len(key) > 1 && unknown[key[:len(key)-1].String()] {
			continue // In an unknown section, which is reported already
		}
		errs = append(errs, fmt.Errorf("unknown setting %s", key))
	}
	return errors.Join(errs...)
}

// loadConfig reads the config file at path and returns it with the actions it gives keys
// to. A mistake anywhere in the file returns an error and nothing else, so that a config is
// only ever taken whole.
func loadConfig(path string) (config, []action, error) {
	c, err := readConfig(path)
	if err != nil {
		return config{}, nil, inFile(path, err)
	}
	c = c.withRenamedActions()
	actions, keysErr := c.actions()
	if err := joinFlat(keysErr, c.Theme.check(), c.View.check(), c.Jobs.check(), c.Copy.check(), c.Panes.check(), checkOpenRules(c.Open), checkMenu(c.Menu), checkPlugins(c.Plugins), c.Preview.check(), c.Shell.check(), c.SSH.check(), c.GUI.check()); err != nil {
		return config{}, nil, inFile(path, err)
	}
	c.Theme.eza = c.Theme.loadEza(os.Getenv) // Its mistakes are its own: see eza_theme.go
	return c, actions, nil
}

// setConfig makes c the config, with the actions it gives keys to (from loadConfig).
// A new [view] mode sets every tab's mode; a config that leaves it as it was keeps the
// modes Alt+T gave them. So with [panes]: its order and hidden files, as Ctrl+F3 to
// Ctrl+F6 and Alt+. set them.
func (m *model) setConfig(c config, actions []action) {
	if mode := c.View.listingMode(); mode != m.cfg.View.listingMode() {
		for _, p := range m.everyPane() {
			p.mode = mode
		}
	}
	m.applyPanes(m.cfg.Panes, c.Panes)
	m.cfg = c
	m.ezaNotices()
	for _, note := range c.renamed {
		m.logNotice(note)
	}
	m.jobs.setLimit(c.Jobs.concurrency())
	m.setHistoryLimit()
	m.setActions(actions)
	m.colorsDropped = false
	m.restyle()
	m.relayout() // The hint bar may have changed, and the panes' modes
}

// joinFlat joins errs, taking apart the ones that join several, so that inFile names the
// file on every line.
func joinFlat(errs ...error) error {
	var flat []error
	for _, err := range errs {
		if joined, ok := err.(interface{ Unwrap() []error }); ok {
			flat = append(flat, joined.Unwrap()...)
		} else if err != nil {
			flat = append(flat, err)
		}
	}
	return errors.Join(flat...)
}

// inFile puts path in front of err, or of each error err joins, so that every line of the
// error log says which file it is about.
func inFile(path string, err error) error {
	joined, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return fmt.Errorf("%s: %w", path, err)
	}
	var errs []error
	for _, e := range joined.Unwrap() {
		errs = append(errs, fmt.Errorf("%s: %w", path, e))
	}
	return errors.Join(errs...)
}

// renamedAction says what an action that was renamed is now: to is its name now, or empty
// for one that cannot be mapped, which why explains.
type renamedAction struct {
	to, why string
}

// renamedActions are the names actions had in earlier versions. A [keys] entry that still
// uses one gives its keys to the action named by to, with a notice (see withRenamedActions),
// for the whole minor series after the rename; one with no to is an error that says what to
// write, since no single action replaces it.
var renamedActions = map[string]renamedAction{
	"delete":      {why: `it is now "trash" (move to the trash) or "delete_permanently"`},
	"select_size": {to: "folder_size"},
}

// withRenamedActions returns c with the [keys] entries that use a renamed action's old name
// moved to the new name, and a notice for each (c.renamed). An old name that is an action
// again, or whose new name is in [keys] too, is left for actions to report; so is one that
// has no replacement, which gets its reason.
func (c config) withRenamedActions() config {
	if len(c.Keys) == 0 {
		return c
	}
	current := make(map[string]bool)
	for _, a := range defaultActions() {
		current[a.name] = true
	}
	keys := maps.Clone(c.Keys)
	notices := slices.Clone(c.renamed)
	for _, old := range slices.Sorted(maps.Keys(c.Keys)) {
		r, ok := renamedActions[old]
		if !ok || current[old] || r.to == "" {
			continue
		}
		if _, both := keys[r.to]; both {
			continue // actions reports the old name, which names the new one
		}
		keys[r.to] = keys[old]
		delete(keys, old)
		notices = append(notices, fmt.Sprintf("action %s is now called %s; the old name in [keys] still works for now", old, r.to))
	}
	c.Keys, c.renamed = keys, notices
	return c
}

// actions returns the default actions with the keys of c's preset ([keymap] preset, see
// keymaps.go), then the keys c's [keys] gives them, which beat the preset's. A mistake
// anywhere returns an error and no actions, so that the keys never end up half changed.
// Quit must keep a key.
func (c config) actions() ([]action, error) {
	actions := append(defaultActions(), pluginActions(c.Plugins)...)
	preset, err := c.Keymap.keys()
	if err != nil {
		return nil, err
	}
	actions, presetErrs := applyKeys(actions, preset, "keymap."+c.Keymap.name())
	actions, errs := applyKeys(actions, c.Keys, "keys")
	errs = append(presetErrs, errs...)
	for _, a := range actions {
		if a.name == "quit" && len(a.keys) == 0 {
			errs = append(errs, errors.New("keys: quit must keep a key, or Twin could not be left"))
		}
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return actions, nil
}

// applyKeys returns actions with the keys given (action name → keys) applied; section
// names where they come from in an error ("keys", "keymap.mc"). An action given names gets
// exactly the keys it lists, none for an empty list, and any other action that has one of
// those keys loses it. The keys of the pane (paneKeys) stay its own. A key that types
// (typesText), such as + or a letter, may run an action: it does only while the quick
// search is empty, and types into the search once it has text (see runKey), so a name
// cannot start with it.
func applyKeys(actions []action, given map[string][]string, section string) ([]action, []error) {
	actions = slices.Clone(actions)
	var errs []error
	keys := make(map[string][]string) // Action name → its keys, normalized
	taken := make(map[string]string)  // Key → the action given it
	for _, name := range slices.Sorted(maps.Keys(given)) {
		if !slices.ContainsFunc(actions, func(a action) bool { return a.name == name }) {
			if r, ok := renamedActions[name]; ok && r.to != "" {
				errs = append(errs, fmt.Errorf("%s: no action is called %q any more; it is now %q", section, name, r.to))
			} else if ok {
				errs = append(errs, fmt.Errorf("%s: no action is called %q any more; %s", section, name, r.why))
			} else if plugin, ok := strings.CutPrefix(name, pluginPrefix); ok {
				errs = append(errs, fmt.Errorf("%s: no [[plugin]] is called %q", section, plugin))
			} else {
				errs = append(errs, fmt.Errorf("%s: no action is called %q", section, name))
			}
		}
		keys[name] = []string{}
		for _, k := range given[name] {
			k, err := normalizeKey(k)
			switch other, ok := taken[k]; {
			case err != nil:
				errs = append(errs, fmt.Errorf("%s.%s: %w", section, name, err))
			case slices.Contains(paneKeys, k):
				errs = append(errs, fmt.Errorf("%s.%s: %s moves around the pane, so it cannot run an action yet", section, name, k))
			case ok && other == name:
				errs = append(errs, fmt.Errorf("%s.%s: %s is listed twice", section, name, k))
			case ok:
				errs = append(errs, fmt.Errorf("%s: %s is given to both %s and %s", section, k, other, name))
			default:
				taken[k] = name
				keys[name] = append(keys[name], k)
			}
		}
	}
	for i, a := range actions {
		if k, ok := keys[a.name]; ok {
			actions[i].keys = k
		} else {
			actions[i].keys = slices.DeleteFunc(slices.Clone(a.keys), func(k string) bool { _, ok := taken[k]; return ok })
		}
	}
	return actions, errs
}

// keyModifiers are the modifiers in the order Bubble Tea writes them, as in "ctrl+alt+x".
var keyModifiers = []string{"ctrl", "alt", "shift", "meta", "hyper", "super"}

// keyNames are the names Bubble Tea gives the keys a terminal reports without being asked
// to report every key, such as "enter", "pgdown", "f5" and "space". Caps Lock, Num Lock and
// the modifier keys themselves are left out, since Twin does not ask for them.
var keyNames = keyNamesOf(
	[]rune{tea.KeyEnter, tea.KeyTab, tea.KeyBackspace, tea.KeyEscape, tea.KeySpace},
	codes(tea.KeyUp, tea.KeyEnd),
	codes(tea.KeyKpEnter, tea.KeyKpBegin),
	codes(tea.KeyF1, tea.KeyF63),
	codes(tea.KeyPrintScreen, tea.KeyMute),
)

// keypadText are the names of the keypad keys that type a character, such as "plus": on its
// own, such a key types into the quick search.
var keypadText = keyNamesOf(codes(tea.KeyKpEqual, tea.KeyKpSep))

// keypadChars are the characters the keypad keys type. A terminal in application keypad
// mode sends such a key without its text ("\eOk" for +), and Kitty may too: keypadKey gives
// it the text, so that keypad + selects and types as + does, and normalizeKey spells a
// keypad key's name ("plus") as its character, which is how a key press then reads.
var keypadChars = map[rune]string{
	tea.KeyKpEqual: "=", tea.KeyKpMultiply: "*", tea.KeyKpPlus: "+", tea.KeyKpComma: ",",
	tea.KeyKpMinus: "-", tea.KeyKpDecimal: ".", tea.KeyKpDivide: "/",
	tea.KeyKp0: "0", tea.KeyKp1: "1", tea.KeyKp2: "2", tea.KeyKp3: "3", tea.KeyKp4: "4",
	tea.KeyKp5: "5", tea.KeyKp6: "6", tea.KeyKp7: "7", tea.KeyKp8: "8", tea.KeyKp9: "9",
}

// keypadCharOf is keypadChars by the key's name: "plus" is "+".
var keypadCharOf = func() map[string]string {
	byName := make(map[string]string)
	for code, char := range keypadChars {
		byName[tea.Key{Code: code}.Keystroke()] = char
	}
	return byName
}()

// keypadKey gives a keypad key that came without its text, and without a modifier other
// than Shift, the character it types.
func keypadKey(key tea.KeyPressMsg) tea.KeyPressMsg {
	if char, ok := keypadChars[key.Code]; ok && key.Text == "" && key.Mod&^tea.ModShift == 0 {
		key.Text = char
	}
	return key
}

// codes returns the key codes from first to last.
func codes(first, last rune) []rune {
	var c []rune
	for code := first; code <= last; code++ {
		c = append(c, code)
	}
	return c
}

// keyNamesOf returns the names Bubble Tea gives the keys with these codes.
func keyNamesOf(codes ...[]rune) map[string]bool {
	names := make(map[string]bool)
	for _, code := range slices.Concat(codes...) {
		names[tea.Key{Code: code}.Keystroke()] = true
	}
	return names
}

// normalizeKey spells key the way Bubble Tea's key strings do, so that it can match a key
// press, or fails for a key no key press could match. Modifiers come in lower case and in
// Bubble Tea's order, a key's name in lower case: "Alt+F5" becomes "alt+f5" and
// "shift+CTRL+x" "ctrl+shift+x". A letter with a modifier is lower case, because Bubble Tea
// reports a capital as the small letter with Shift: "Alt+D" becomes "alt+d". Shift and a
// letter alone type the capital, so "shift+q" becomes "Q", and a character on its own keeps
// its case, since it is matched as typed.
func normalizeKey(key string) (string, error) {
	if key == "" {
		return "", errors.New("an empty key")
	}
	mods, name := "", key
	if i := strings.LastIndex(key[:len(key)-1], "+"); i >= 0 { // The last "+" is the key itself in "alt++"
		mods, name = key[:i], key[i+1:]
	}
	if name == " " {
		name = "space"
	}
	if name != "+" && strings.Contains(name, "+") {
		return "", fmt.Errorf("%q has no key after its modifier", key)
	}
	var given []string
	if mods != "" {
		given = strings.Split(strings.ToLower(mods), "+")
	}
	for _, mod := range given {
		if !slices.Contains(keyModifiers, mod) {
			return "", fmt.Errorf("unknown modifier %q in %q; the modifiers are %s", mod, key, strings.Join(keyModifiers, ", "))
		}
	}

	r, size := utf8.DecodeRuneInString(name)
	switch {
	case size < len(name): // A name, not a character
		name = strings.ToLower(name)
		if !keyNames[name] {
			return "", fmt.Errorf("unknown key %q in %q; the names of keys are listed in DOCUMENTATION.md", name, key)
		}
		if char, ok := keypadCharOf[name]; ok && (len(given) == 0 || slices.Equal(given, []string{"shift"})) {
			return char, nil // A keypad key on its own reads as the character it types
		}
	case len(given) > 0 && r > unicode.MaxASCII:
		return "", fmt.Errorf("%q: Alt and Ctrl shortcuts are read by the key's place on a US layout, so write the Latin letter on that key", key)
	case len(given) > 0:
		name = strings.ToLower(name)
		if slices.Equal(given, []string{"shift"}) {
			if !unicode.IsLetter(r) {
				return "", fmt.Errorf("%q types a character: write that character instead", key)
			}
			return strings.ToUpper(name), nil
		}
	}
	var s strings.Builder
	for _, mod := range keyModifiers {
		if slices.Contains(given, mod) {
			s.WriteString(mod + "+")
		}
	}
	return s.String() + name, nil
}

// typesText reports whether the normalized key types something, which the pane takes for
// quick search: a character, Space or a keypad character, on its own or with Shift.
func typesText(key string) bool {
	name, _ := strings.CutPrefix(key, "shift+")
	return name == "space" || keypadText[name] || utf8.RuneCountInString(name) == 1
}

// fileStamp tells whether a file changed: a new stamp differs from the old one when the
// file appears, disappears or is written.
type fileStamp struct {
	exists      bool
	size, mtime int64
}

func stampOf(path string) fileStamp {
	info, err := os.Stat(path)
	if err != nil {
		return fileStamp{}
	}
	return fileStamp{exists: true, size: info.Size(), mtime: info.ModTime().UnixNano()}
}

// configMsg reports a check of the config file. changed says whether the file changed
// since the last check; if it did and has a mistake, err says which and the config stays as
// it was.
type configMsg struct {
	stamp fileStamp
	eza   ezaStamp // The eza theme file's, with [theme] eza
	// ezaOnly: only the eza theme file changed, so a mistake in config.toml is the one
	// reported already, and is not reported again.
	ezaOnly bool
	changed bool
	cfg     config
	actions []action // The actions with the keys cfg gives them
	err     error
}

// apply takes the new config, or reports its mistake, and schedules the next check.
func (msg configMsg) apply(m *model) tea.Cmd {
	var cmd tea.Cmd
	if msg.err != nil && !msg.ezaOnly {
		cmd = m.reportError(msg.err)
	} else if msg.err == nil && msg.changed {
		was, watched, branches := m.cfg.View.gitOn(), m.cfg.View.watchOn(), m.cfg.View.folderBranchesOn()
		m.setConfig(msg.cfg, msg.actions)
		cmd = tea.Batch(m.setGit(was), m.setWatch(watched), m.setFolderBranches(branches), m.importZoxide(), m.cellSizeCmd(),
			m.reportError(msg.cfg.Theme.eza.err))
	}
	m.configStamp, m.ezaStamp = msg.stamp, msg.eza // A mistake is reported once, not at every check
	return tea.Batch(cmd, watchConfigCmd(m.configPath, m.configStamp, m.ezaStamp))
}

// watchConfigCmd checks the config file at path, and the eza theme file of eza, after
// configPollInterval, and reads the config again if either changed since its stamp. Update
// applies the result and starts the next check.
func watchConfigCmd(path string, stamp fileStamp, eza ezaStamp) tea.Cmd {
	return tea.Tick(configPollInterval, func(time.Time) tea.Msg {
		now, ezaNow := stampOf(path), eza.now()
		if now == stamp && ezaNow == eza {
			return configMsg{stamp: stamp, eza: eza}
		}
		c, actions, err := loadConfig(path)
		if err == nil {
			ezaNow = c.Theme.eza.stamp // The paths the new config looks at
		}
		return configMsg{stamp: now, eza: ezaNow, ezaOnly: now == stamp, changed: true, cfg: c, actions: actions, err: err}
	})
}
