package twin

import (
	"cmp"
	"errors"
	"fmt"
	"image/color"
	"maps"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
)

// palette is a theme in one mode: a colour for every semantic token. Views never name a
// colour; they take a style from styles.go, built from these. Each colour says what
// something is (a directory, an error, the focus), not how it should look.
type palette struct {
	Accent color.Color // The focus: active border, hint keys, the search chip
	Fg     color.Color // Text on the theme's own surfaces
	Muted  color.Color // Secondary text: separators, the modifier chip, old files
	Subtle color.Color // Text one step quieter than Fg: status bar, hint labels
	// Bg is the theme's background, used as text on a coloured chip (cursor, toast).
	Bg      color.Color
	Surface color.Color // Bars: the status bar, hint keys, prompts
	Overlay color.Color // A second surface: hint labels, popups

	Border       color.Color // Border of the inactive pane
	BorderActive color.Color // Border of the active pane and of what replaces it

	Dir           color.Color
	Exec          color.Color
	Symlink       color.Color
	BrokenSymlink color.Color

	Selected       color.Color // Name of a selected entry
	Cursor         color.Color // Background of the cursor row in the active pane
	CursorFg       color.Color // Text on Cursor of an entry without a colour of its own
	CursorInactive color.Color // Background of the cursor row in the inactive pane

	Error   color.Color
	Warning color.Color // Questions: confirm, overwrite
	Info    color.Color
	Success color.Color

	GitModified   color.Color
	GitStaged     color.Color
	GitUntracked  color.Color
	GitConflicted color.Color
	GitIgnored    color.Color

	// The size heat scale, from bytes to gigabytes and more.
	SizeB, SizeKB, SizeMB, SizeGB color.Color
	// The age gradient: changed within the hour, the day, the month, and before.
	AgeHour, AgeDay, AgeMonth, AgeOlder color.Color

	HintKey   color.Color
	HintLabel color.Color
}

// colorToken is a palette colour with the name [theme.colors] gives it.
type colorToken struct {
	name  string
	color *color.Color
}

// tokens lists the palette's colours by name, in the order DOCUMENTATION.md gives them.
func (p *palette) tokens() []colorToken {
	return []colorToken{
		{"accent", &p.Accent}, {"fg", &p.Fg}, {"muted", &p.Muted}, {"subtle", &p.Subtle},
		{"bg", &p.Bg}, {"surface", &p.Surface}, {"overlay", &p.Overlay},
		{"border", &p.Border}, {"border.active", &p.BorderActive},
		{"dir", &p.Dir}, {"exec", &p.Exec}, {"symlink", &p.Symlink}, {"symlink.broken", &p.BrokenSymlink},
		{"selected", &p.Selected}, {"cursor", &p.Cursor}, {"cursor.fg", &p.CursorFg}, {"cursor.inactive", &p.CursorInactive},
		{"error", &p.Error}, {"warning", &p.Warning}, {"info", &p.Info}, {"success", &p.Success},
		{"git.modified", &p.GitModified}, {"git.staged", &p.GitStaged}, {"git.untracked", &p.GitUntracked},
		{"git.conflicted", &p.GitConflicted}, {"git.ignored", &p.GitIgnored},
		{"size.b", &p.SizeB}, {"size.kb", &p.SizeKB}, {"size.mb", &p.SizeMB}, {"size.gb", &p.SizeGB},
		{"age.hour", &p.AgeHour}, {"age.day", &p.AgeDay}, {"age.month", &p.AgeMonth}, {"age.older", &p.AgeOlder},
		{"hint.key", &p.HintKey}, {"hint.label", &p.HintLabel},
	}
}

// swatch is the colours a theme is made of. fromSwatch turns it into a palette, so that
// every theme gives each token the same kind of colour.
type swatch struct {
	bg, surface, overlay, cursor, border           string // Backgrounds, darkest to lightest in a dark theme
	fg, subtle, muted                              string // Text, loudest first
	cursorFg                                       string // Text on cursor where fg does not read on it; "" is fg
	accent                                         string
	red, orange, yellow, green, cyan, blue, purple string
}

func fromSwatch(s swatch) palette {
	c := lipgloss.Color
	return palette{
		Accent: c(s.accent), Fg: c(s.fg), Muted: c(s.muted), Subtle: c(s.subtle),
		Bg: c(s.bg), Surface: c(s.surface), Overlay: c(s.overlay),
		Border: c(s.border), BorderActive: c(s.accent),
		Dir: c(s.blue), Exec: c(s.green), Symlink: c(s.cyan), BrokenSymlink: c(s.red),
		Selected: c(s.yellow), Cursor: c(s.cursor), CursorFg: c(cmp.Or(s.cursorFg, s.fg)), CursorInactive: c(s.surface),
		Error: c(s.red), Warning: c(s.orange), Info: c(s.blue), Success: c(s.green),
		GitModified: c(s.yellow), GitStaged: c(s.green), GitUntracked: c(s.purple),
		GitConflicted: c(s.red), GitIgnored: c(s.muted),
		SizeB: c(s.muted), SizeKB: c(s.green), SizeMB: c(s.yellow), SizeGB: c(s.red),
		AgeHour: c(s.green), AgeDay: c(s.fg), AgeMonth: c(s.subtle), AgeOlder: c(s.muted),
		HintKey: c(s.accent), HintLabel: c(s.subtle),
	}
}

// themeVariants is a theme in its dark and its light mode.
type themeVariants struct {
	dark, light palette
}

// defaultTheme is the theme without a [theme] name.
const defaultTheme = "catppuccin"

// themes are the themes [theme] name can choose, besides "mono".
var themes = map[string]themeVariants{
	// Catppuccin Mocha and Latte, https://catppuccin.com/palette
	"catppuccin": {
		dark: fromSwatch(swatch{
			bg: "#1e1e2e", surface: "#313244", overlay: "#181825", cursor: "#45475a", border: "#585b70",
			fg: "#cdd6f4", subtle: "#a6adc8", muted: "#7f849c", accent: "#cba6f7",
			red: "#f38ba8", orange: "#fab387", yellow: "#f9e2af", green: "#a6e3a1",
			cyan: "#94e2d5", blue: "#89b4fa", purple: "#cba6f7",
		}),
		light: fromSwatch(swatch{
			bg: "#eff1f5", surface: "#dce0e8", overlay: "#e6e9ef", cursor: "#ccd0da", border: "#9ca0b0",
			fg: "#4c4f69", subtle: "#6c6f85", muted: "#8c8fa1", accent: "#8839ef",
			red: "#d20f39", orange: "#fe640b", yellow: "#df8e1d", green: "#40a02b",
			cyan: "#179299", blue: "#1e66f5", purple: "#8839ef",
		}),
	},
	// Tokyo Night (Night and Day), https://github.com/folke/tokyonight.nvim
	"tokyonight": {
		dark: fromSwatch(swatch{
			bg: "#1a1b26", surface: "#292e42", overlay: "#16161e", cursor: "#3b4261", border: "#545c7e",
			fg: "#c0caf5", subtle: "#a9b1d6", muted: "#737aa2", accent: "#7aa2f7",
			red: "#f7768e", orange: "#ff9e64", yellow: "#e0af68", green: "#9ece6a",
			cyan: "#7dcfff", blue: "#7aa2f7", purple: "#bb9af7",
		}),
		light: fromSwatch(swatch{
			bg: "#e1e2e7", surface: "#c4c8da", overlay: "#d0d5e3", cursor: "#b7c1e3", border: "#8990b3",
			fg: "#3760bf", subtle: "#6172b0", muted: "#848cb5", accent: "#2e7de9",
			cursorFg: "#343b58", // Tokyo Night Light's text: Day's blue reads at 3.3:1 on the bar
			red:      "#f52a65", orange: "#b15c00", yellow: "#8c6c3e", green: "#587539",
			cyan: "#007197", blue: "#2e7de9", purple: "#9854f1",
		}),
	},
	// Gruvbox dark and light (medium contrast), https://github.com/morhetz/gruvbox
	"gruvbox": {
		dark: fromSwatch(swatch{
			bg: "#282828", surface: "#3c3836", overlay: "#1d2021", cursor: "#504945", border: "#665c54",
			fg: "#ebdbb2", subtle: "#bdae93", muted: "#928374", accent: "#fabd2f",
			red: "#fb4934", orange: "#fe8019", yellow: "#fabd2f", green: "#b8bb26",
			cyan: "#8ec07c", blue: "#83a598", purple: "#d3869b",
		}),
		light: fromSwatch(swatch{
			bg: "#fbf1c7", surface: "#ebdbb2", overlay: "#f2e5bc", cursor: "#d5c4a1", border: "#a89984",
			fg: "#3c3836", subtle: "#665c54", muted: "#928374", accent: "#b57614",
			red: "#9d0006", orange: "#af3a03", yellow: "#b57614", green: "#79740e",
			cyan: "#427b58", blue: "#076678", purple: "#8f3f71",
		}),
	},
	// Nord, https://www.nordtheme.com. Nord has no light theme of its own: the light mode
	// puts Polar Night text on Snow Storm, with the aurora darkened so it reads on white.
	"nord": {
		dark: fromSwatch(swatch{
			bg: "#2e3440", surface: "#3b4252", overlay: "#272c36", cursor: "#434c5e", border: "#4c566a",
			fg: "#eceff4", subtle: "#d8dee9", muted: "#7b88a1", accent: "#88c0d0",
			red: "#bf616a", orange: "#d08770", yellow: "#ebcb8b", green: "#a3be8c",
			cyan: "#8fbcbb", blue: "#81a1c1", purple: "#b48ead",
		}),
		light: fromSwatch(swatch{
			bg: "#eceff4", surface: "#d8dee9", overlay: "#e5e9f0", cursor: "#c2cbdb", border: "#9aa5b9",
			fg: "#2e3440", subtle: "#434c5e", muted: "#6b7891", accent: "#5e81ac",
			red: "#a5424c", orange: "#b3593b", yellow: "#94741f", green: "#5d7a45",
			cyan: "#3f7d7c", blue: "#5e81ac", purple: "#8a5f87",
		}),
	},
	// The terminal's own 16 colours, used whatever the theme when it has no more.
	"ansi": {
		dark: palette{
			Accent: lipgloss.Cyan, Fg: lipgloss.White, Muted: lipgloss.BrightBlack, Subtle: lipgloss.White,
			Bg: lipgloss.Black, Surface: lipgloss.BrightBlack, Overlay: lipgloss.Black,
			Border: lipgloss.BrightBlack, BorderActive: lipgloss.Cyan,
			Dir: lipgloss.BrightBlue, Exec: lipgloss.BrightGreen, Symlink: lipgloss.BrightCyan, BrokenSymlink: lipgloss.BrightRed,
			Selected: lipgloss.BrightYellow, Cursor: lipgloss.Cyan, CursorFg: lipgloss.Black, CursorInactive: lipgloss.BrightBlack,
			Error: lipgloss.Red, Warning: lipgloss.Yellow, Info: lipgloss.Blue, Success: lipgloss.Green,
			GitModified: lipgloss.Yellow, GitStaged: lipgloss.Green, GitUntracked: lipgloss.Magenta,
			GitConflicted: lipgloss.BrightRed, GitIgnored: lipgloss.BrightBlack,
			SizeB: lipgloss.BrightBlack, SizeKB: lipgloss.Green, SizeMB: lipgloss.Yellow, SizeGB: lipgloss.Red,
			AgeHour: lipgloss.BrightGreen, AgeDay: lipgloss.White, AgeMonth: lipgloss.BrightBlack, AgeOlder: lipgloss.BrightBlack,
			HintKey: lipgloss.BrightCyan, HintLabel: lipgloss.White,
		},
		light: palette{
			Accent: lipgloss.Blue, Fg: lipgloss.Black, Muted: lipgloss.BrightBlack, Subtle: lipgloss.Black,
			Bg: lipgloss.BrightWhite, Surface: lipgloss.White, Overlay: lipgloss.BrightWhite,
			Border: lipgloss.BrightBlack, BorderActive: lipgloss.Blue,
			Dir: lipgloss.Blue, Exec: lipgloss.Green, Symlink: lipgloss.Cyan, BrokenSymlink: lipgloss.Red,
			Selected: lipgloss.Magenta, Cursor: lipgloss.Cyan, CursorFg: lipgloss.Black, CursorInactive: lipgloss.White,
			Error: lipgloss.Red, Warning: lipgloss.Yellow, Info: lipgloss.Blue, Success: lipgloss.Green,
			GitModified: lipgloss.Yellow, GitStaged: lipgloss.Green, GitUntracked: lipgloss.Magenta,
			GitConflicted: lipgloss.Red, GitIgnored: lipgloss.BrightBlack,
			SizeB: lipgloss.BrightBlack, SizeKB: lipgloss.Green, SizeMB: lipgloss.Yellow, SizeGB: lipgloss.Red,
			AgeHour: lipgloss.Green, AgeDay: lipgloss.Black, AgeMonth: lipgloss.BrightBlack, AgeOlder: lipgloss.BrightBlack,
			HintKey: lipgloss.Blue, HintLabel: lipgloss.Black,
		},
	},
}

// monoTheme is the theme without colour: reverse, bold and underline mark the cursor, the
// selection and directories. It is used on a terminal without colours (or with NO_COLOR
// set), and can be chosen by name.
const monoTheme = "mono"

// themeNames are the names [theme] name takes.
func themeNames() []string {
	return append(slices.Sorted(maps.Keys(themes)), monoTheme)
}

// themeModes are the values of [theme] mode; auto follows the terminal's background.
var themeModes = []string{"auto", "dark", "light"}

// themeConfig is the [theme] section of the config file.
type themeConfig struct {
	Name string `toml:"name"` // One of themeNames; "" is defaultTheme
	Mode string `toml:"mode"` // One of themeModes; "" is auto
	// Colors overrides the theme's tokens: "dir" = "#89b4fa". A token with a dot can be
	// written quoted ("git.modified") or as a dotted key, which TOML makes a table.
	Colors any `toml:"colors"`
	// LSColors gives names the colours of the LS_COLORS variable, as ls draws them,
	// instead of the theme's; see lscolors.go.
	LSColors bool `toml:"ls_colors"`
	// Eza takes colours from eza's theme.yml: true finds it as eza does, a string is its
	// path; see eza_theme.go.
	Eza any `toml:"eza"`

	colors map[string]color.Color // Colors parsed by check
	eza    ezaLoad                // The theme file Eza names, read by loadConfig
}

// check validates the section and parses its colours. Every mistake is reported.
func (t *themeConfig) check() error {
	var errs []error
	if t.Name != "" && !slices.Contains(themeNames(), t.Name) {
		errs = append(errs, fmt.Errorf("theme.name: no theme is called %q; the themes are %s", t.Name, strings.Join(themeNames(), ", ")))
	}
	if t.Mode != "" && !slices.Contains(themeModes, t.Mode) {
		errs = append(errs, fmt.Errorf("theme.mode: %q is not a mode; the modes are %s", t.Mode, strings.Join(themeModes, ", ")))
	}
	errs = append(errs, t.checkEza())
	var p palette
	names := make(map[string]bool)
	for _, tk := range p.tokens() {
		names[tk.name] = true
	}
	flat := make(map[string]any)
	if table, ok := t.Colors.(map[string]any); ok {
		flatten("", table, flat)
	} else if t.Colors != nil {
		errs = append(errs, fmt.Errorf("theme.colors: %v is not a table; write [theme.colors] with a colour on each line", t.Colors))
	}
	t.colors = make(map[string]color.Color)
	for _, name := range slices.Sorted(maps.Keys(flat)) {
		if !names[name] {
			errs = append(errs, fmt.Errorf("theme.colors: no colour is called %q; the colours are listed in DOCUMENTATION.md", name))
			continue
		}
		c, err := parseColor(flat[name])
		if err != nil {
			errs = append(errs, fmt.Errorf("theme.colors.%s: %w", name, err))
			continue
		}
		t.colors[name] = c
	}
	return errors.Join(errs...)
}

// flatten puts the values of table into flat under their dotted names, so that both
// "git.modified" = ... and git.modified = ... name the same token.
func flatten(prefix string, table map[string]any, flat map[string]any) {
	for k, v := range table {
		if sub, ok := v.(map[string]any); ok {
			flatten(prefix+k+".", sub, flat)
		} else {
			flat[prefix+k] = v
		}
	}
}

// parseColor reads a colour of [theme.colors]: "#rrggbb", "#rgb", or a number from 0 to 255,
// bare or in quotes, for one of the terminal's 256 colours (0 to 15 are its 16 basic ones).
func parseColor(v any) (color.Color, error) {
	if n, ok := v.(int64); ok && n >= 0 && n <= 255 {
		return lipgloss.Color(strconv.FormatInt(n, 10)), nil
	}
	s, ok := v.(string)
	if !ok {
		return nil, fmt.Errorf("%v is not a colour; write it as \"#rrggbb\" or a number from 0 to 255", v)
	}
	if hex, ok := strings.CutPrefix(s, "#"); ok {
		if _, err := strconv.ParseUint(hex, 16, 32); err == nil && (len(hex) == 3 || len(hex) == 6) {
			return lipgloss.Color(s), nil
		}
	} else if n, err := strconv.Atoi(s); err == nil && n >= 0 && n <= 255 {
		return lipgloss.Color(s), nil
	}
	return nil, fmt.Errorf("%q is not a colour; write it as \"#rrggbb\" or a number from 0 to 255", s)
}

// pick returns the palette for a terminal with profile and a light or dark background,
// whether to draw without colour, and whether the config's colours were left out. The
// theme the config names (or the default) gets the config's colours, over the eza theme's
// (eza_theme.go); a terminal with 16 colours gets the ansi theme instead, and one with none
// (or the mono theme) no colour at all, both without the config's colours or the eza
// theme's, which were chosen for another theme. An unknown profile, before the terminal has
// said, counts as true colour.
func (t themeConfig) pick(profile colorprofile.Profile, lightBG bool) (p palette, plain, dropped bool) {
	name := cmp.Or(t.Name, defaultTheme)
	own := len(t.colors) > 0 || t.ezaHas()
	switch {
	case name == monoTheme || profile == colorprofile.NoTTY || profile == colorprofile.ASCII:
		return palette{}, true, own
	case !t.ownColors(profile):
		return themes["ansi"].mode(t.Mode, lightBG), false, own
	}
	p = themes[name].mode(t.Mode, lightBG)
	for _, tk := range p.tokens() {
		if c, ok := t.colors[tk.name]; ok {
			*tk.color = c
		} else if c, ok := t.ezaTokens()[tk.name]; ok {
			*tk.color = c
		}
	}
	return p, false, false
}

// ownColors reports whether a terminal with profile gets the config's own colours
// ([theme.colors] and the eza theme): not without colour, the mono theme or, unless the
// theme is ansi, on 16 colours.
func (t themeConfig) ownColors(profile colorprofile.Profile) bool {
	name := cmp.Or(t.Name, defaultTheme)
	switch {
	case name == monoTheme || profile == colorprofile.NoTTY || profile == colorprofile.ASCII:
		return false
	case profile == colorprofile.ANSI && name != "ansi":
		return false
	}
	return true
}

// ezaHas reports whether the eza theme gives any colour.
func (t themeConfig) ezaHas() bool {
	th := t.eza.theme
	return th != nil && (len(th.tokens) > 0 || th.names != nil)
}

// ezaTokens are the eza theme's colours by token, nil without one.
func (t themeConfig) ezaTokens() map[string]color.Color {
	if t.eza.theme == nil {
		return nil
	}
	return t.eza.theme.tokens
}

// mode returns the theme's dark or light palette for mode ("" is auto).
func (v themeVariants) mode(mode string, lightBG bool) palette {
	if mode == "light" || (mode != "dark" && lightBG) {
		return v.light
	}
	return v.dark
}

// restyle builds the styles from the config's theme for the terminal as known so far, with
// the LS_COLORS of the environment when the config asks for them and there is colour. When
// the terminal leaves the config's [theme.colors] out, the log says so, once for each
// reading of the config (setConfig clears colorsDropped).
func (m *model) restyle() {
	p, plain, dropped := m.cfg.Theme.pick(m.profile, m.lightBG)
	m.styles = newStyles(p, plain)
	if m.termBg != nil && !plain {
		m.styles.imageBg = m.termBg // What the panes are drawn on (preview_image.go)
	}
	m.styleGen++
	if m.cfg.Theme.LSColors && !plain {
		m.styles.ls = parseLSColors(m.env.lsColors)
	}
	if th := m.cfg.Theme.eza.theme; th != nil && m.cfg.Theme.ownColors(m.profile) {
		m.styles.eza = th.names
	}
	m.styles.bidi = m.bidi()
	if dropped && !m.colorsDropped {
		m.colorsDropped = true
		used := "ansi"
		if plain {
			used = "mono"
		}
		var what []string
		if len(m.cfg.Theme.colors) > 0 {
			what = append(what, "[theme.colors]")
		}
		if m.cfg.Theme.ezaHas() {
			what = append(what, "the eza theme")
		}
		m.logNotice(fmt.Sprintf("%s not used: this terminal gets the %s theme (name = \"ansi\" keeps them on 16 colours)", strings.Join(what, " and "), used))
	}
}

// setTerminalColors takes what the terminal says about its colours: how many it has, or
// whether its background is light, and restyles for it.
func (m *model) setTerminalColors(msg tea.Msg) {
	switch msg := msg.(type) {
	case tea.ColorProfileMsg:
		m.profile = msg.Profile
	case tea.BackgroundColorMsg:
		m.lightBG = !msg.IsDark()
		m.termBg = msg.Color
	}
	m.restyle()
}
