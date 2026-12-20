package main

import (
	"fmt"
	"image/color"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/exp/golden"
)

// Every theme gives every token a colour in both modes, and the light mode is not the dark
// one.
func TestThemesColourEveryToken(t *testing.T) {
	for _, name := range themeNames() {
		if name == monoTheme {
			continue
		}
		v := themes[name]
		for mode, p := range map[string]palette{"dark": v.dark, "light": v.light} {
			for _, tk := range p.tokens() {
				if *tk.color == nil || *tk.color == (lipgloss.NoColor{}) {
					t.Errorf("%s %s: no colour for %s", name, mode, tk.name)
				}
			}
		}
		if v.dark == v.light {
			t.Errorf("%s: the light mode is the dark one", name)
		}
	}
}

// Every field of the palette has a token, so that [theme.colors] can set each one.
func TestEveryPaletteColourHasAToken(t *testing.T) {
	p := themes[defaultTheme].dark
	seen := make(map[string]bool)
	for _, tk := range p.tokens() {
		if seen[tk.name] {
			t.Errorf("token %s listed twice", tk.name)
		}
		seen[tk.name] = true
		*tk.color = nil
	}
	if p != (palette{}) {
		t.Errorf("colours left without a token: %+v", p)
	}
}

func TestThemeColorsOverrideTokens(t *testing.T) {
	c, _, err := loadConfig(writeConfig(t, `[theme]
name = "nord"
[theme.colors]
dir = "#123456"
"git.modified" = "#abc"
size.gb = "9"`))
	if err != nil {
		t.Fatal(err)
	}
	p, plain, dropped := c.Theme.pick(colorprofile.TrueColor, false)
	if plain || dropped {
		t.Fatalf("nord: drawn without colour %v, the config's colours left out %v", plain, dropped)
	}
	want := themes["nord"].dark
	want.Dir, want.GitModified, want.SizeGB = lipgloss.Color("#123456"), lipgloss.Color("#abc"), lipgloss.Color("9")
	if p != want {
		t.Errorf("got %+v, want nord with three colours changed", p)
	}
	if p, _, dropped := c.Theme.pick(colorprofile.ANSI, false); p != themes["ansi"].dark || !dropped {
		t.Errorf("16 colours: got %+v, dropped %v; want the ansi theme without the config's colours", p, dropped)
	}
	if _, plain, dropped := c.Theme.pick(colorprofile.ASCII, false); !plain || !dropped {
		t.Errorf("no colours: plain %v, dropped %v", plain, dropped)
	}
}

// A config that names the ansi theme keeps its colours on a terminal of 16 colours.
func TestNamedANSIThemeKeepsTheConfigsColours(t *testing.T) {
	c, _, err := loadConfig(writeConfig(t, "[theme]\nname = \"ansi\"\n[theme.colors]\ndir = 13\n"))
	if err != nil {
		t.Fatal(err)
	}
	p, plain, dropped := c.Theme.pick(colorprofile.ANSI, false)
	if plain || dropped || p.Dir != lipgloss.BrightMagenta {
		t.Errorf("directories in %v (plain %v, dropped %v), want the config's 13", p.Dir, plain, dropped)
	}
}

func TestParseColor(t *testing.T) {
	for _, tt := range []struct {
		in   any
		want color.Color
	}{
		{"#ABC", lipgloss.Color("#aabbcc")},
		{"#89b4fa", lipgloss.Color("#89b4fa")},
		{"0", lipgloss.Black},
		{"255", lipgloss.Color("255")},
		{int64(0), lipgloss.Black},
		{int64(255), lipgloss.Color("255")},
	} {
		if got, err := parseColor(tt.in); err != nil || got != tt.want {
			t.Errorf("parseColor(%#v) = %v, %v; want %v", tt.in, got, err, tt.want)
		}
	}
	for _, in := range []any{"#abcd", "#ggg", "-1", "256", "red", "", int64(-1), int64(256), 1.5, true} {
		if _, err := parseColor(in); err == nil {
			t.Errorf("parseColor(%#v) took it for a colour", in)
		}
	}
}

// When the terminal leaves the config's colours out, the log says so once, without a toast,
// and again only after the config is read anew.
func TestDroppedColoursAreLoggedOnce(t *testing.T) {
	c, actions, err := loadConfig(writeConfig(t, "[theme.colors]\ndir = \"#ff0000\"\n"))
	if err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.setConfig(c, actions)
	m = send(t, m, tea.ColorProfileMsg{Profile: colorprofile.ANSI})
	m = send(t, m, tea.BackgroundColorMsg{Color: lipgloss.Color("#ffffff")})
	m = send(t, m, tea.ColorProfileMsg{Profile: colorprofile.ASCII})
	if len(m.errLog) != 1 || m.toast != "" || !strings.Contains(m.errLog[0].text, "[theme.colors] not used") {
		t.Fatalf("log %v, toast %q; want one notice and no toast", m.errLog, m.toast)
	}
	m.setConfig(c, actions)
	if len(m.errLog) != 2 {
		t.Errorf("after the config was read again: log %v, want a second notice", m.errLog)
	}
}

func TestThemeMode(t *testing.T) {
	for _, tt := range []struct {
		mode    string
		lightBG bool
		want    palette
	}{
		{"", false, themes["gruvbox"].dark},
		{"", true, themes["gruvbox"].light},
		{"auto", true, themes["gruvbox"].light},
		{"dark", true, themes["gruvbox"].dark},
		{"light", false, themes["gruvbox"].light},
	} {
		if p, _, _ := (themeConfig{Name: "gruvbox", Mode: tt.mode}).pick(colorprofile.TrueColor, tt.lightBG); p != tt.want {
			t.Errorf("mode %q, light background %v: wrong palette", tt.mode, tt.lightBG)
		}
	}
}

// dirColour is the colour m draws directories in.
func dirColour(m model) color.Color { return m.styles.names[kindDir].GetForeground() }

// The colours follow the terminal: its background picks the mode, 256 colours keep the
// theme, 16 take the ansi theme and none draws without colour.
func TestStylesFollowTheTerminal(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	if got := dirColour(m); got != themes[defaultTheme].dark.Dir {
		t.Fatalf("at start: directories in %v, want Catppuccin's dark blue", got)
	}
	m = send(t, m, tea.BackgroundColorMsg{Color: lipgloss.Color("#ffffff")})
	if got := dirColour(m); got != themes[defaultTheme].light.Dir {
		t.Errorf("on a white background: directories in %v, want Catppuccin's light blue", got)
	}
	m = send(t, m, tea.BackgroundColorMsg{Color: lipgloss.Color("#000000")})
	m = send(t, m, tea.ColorProfileMsg{Profile: colorprofile.ANSI256})
	if got := dirColour(m); got != themes[defaultTheme].dark.Dir {
		t.Errorf("256 colours: directories in %v, want the theme's own (the renderer converts it)", got)
	}
	m = send(t, m, tea.ColorProfileMsg{Profile: colorprofile.ANSI})
	if got := dirColour(m); got != themes["ansi"].dark.Dir {
		t.Errorf("16 colours: directories in %v, want the ansi theme's", got)
	}
	m = send(t, m, tea.ColorProfileMsg{Profile: colorprofile.ASCII})
	if !m.styles.cursor.GetReverse() {
		t.Error("no colours: the cursor is not drawn in reverse video")
	}
	if !reverseVideo.MatchString(m.leftPane.view(&m.styles, m.listing())) {
		t.Error("no colours: the pane does not show its cursor in reverse video")
	}
}

// reverseVideo matches an SGR sequence that turns reverse video on.
var reverseVideo = regexp.MustCompile(`\x1b\[(?:[0-9]+;)*7m`)

// The cursor row is drawn in the theme's colour.
func TestPaneDrawsTheThemesCursor(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	r, g, b, _ := themes[defaultTheme].dark.Cursor.RGBA()
	sgr := fmt.Sprintf("48;2;%d;%d;%d", r>>8, g>>8, b>>8)
	if !strings.Contains(m.leftPane.view(&m.styles, m.listing()), sgr) {
		t.Errorf("the active pane's cursor is not on %s", sgr)
	}
}

// Init asks the terminal for its background colour.
func TestInitAsksForTheBackground(t *testing.T) {
	m := newModel(t.TempDir(), t.TempDir())
	batch, ok := m.Init()().(tea.BatchMsg)
	if !ok {
		t.Fatal("Init returned a single command")
	}
	want := fmt.Sprintf("%T", tea.RequestBackgroundColor())
	for _, cmd := range batch {
		if cmd != nil && fmt.Sprintf("%T", cmd()) == want {
			return
		}
	}
	t.Fatal("Init does not ask for the background colour")
}

// A change of [theme] in the config file restyles the screen; a mistake in it changes
// nothing.
func TestConfigChangeRestyles(t *testing.T) {
	defer func(d time.Duration) { configPollInterval = d }(configPollInterval)
	configPollInterval = 0

	path := filepath.Join(t.TempDir(), "config.toml")
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.configPath, m.configStamp = path, stampOf(path)
	check := func(content string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		next, _ := m.Update(watchConfigCmd(m.configPath, m.configStamp, m.ezaStamp)())
		m = next.(model)
	}

	check("[theme]\nname = \"tokyonight\"\n")
	if got := dirColour(m); got != themes["tokyonight"].dark.Dir {
		t.Fatalf("after choosing Tokyo Night: directories in %v", got)
	}
	check("[theme]\nname = \"tokyonight\"\nmode = \"light\"\n[theme.colors]\nborder.active = \"#ff0000\"\n")
	if got := m.styles.paneActive.GetBorderTopForeground(); got != lipgloss.Color("#ff0000") {
		t.Errorf("active border in %v, want the config's #ff0000", got)
	}
	if got := dirColour(m); got != themes["tokyonight"].light.Dir {
		t.Errorf("light mode: directories in %v", got)
	}
	check("[theme]\nname = \"solarized\"\n")
	if got := dirColour(m); got != themes["tokyonight"].light.Dir || len(m.errLog) != 1 {
		t.Errorf("a mistake: directories in %v, log %v; want the colours kept and the mistake logged", got, m.errLog)
	}
	check("[theme]\nname = \"mono\"\n")
	if !m.styles.cursor.GetReverse() {
		t.Error("mono: the cursor is not in reverse video")
	}
}

// With the terminal's 16 colours, the cursor row's text takes cursor.fg whatever the
// entry's kind; with a theme's own colours, a directory keeps its colour on the bar where it
// reads. A selected entry on the bar is cursor.fg, bold and underlined.
func TestCursorRowColours(t *testing.T) {
	dir := file{Name: "d", IsDir: true}
	ansiDark := themes["ansi"].dark
	s := newStyles(ansiDark, false)
	if got := s.entry(dir, false, true, true).GetForeground(); got != ansiDark.CursorFg {
		t.Errorf("16 colours: a directory under the cursor in %v, want the cursor's text colour", got)
	}
	sel := s.entry(dir, true, true, true)
	if sel.GetForeground() != ansiDark.CursorFg || !sel.GetBold() || !sel.GetUnderline() {
		t.Errorf("16 colours: a selected directory under the cursor in %v, bold %v, underline %v", sel.GetForeground(), sel.GetBold(), sel.GetUnderline())
	}
	mocha := themes[defaultTheme].dark
	s = newStyles(mocha, false)
	if got := s.entry(dir, false, true, true).GetForeground(); got != mocha.Dir {
		t.Errorf("a directory under the cursor in %v, want its own colour", got)
	}
	if got := s.entry(dir, false, true, false).GetBackground(); got != mocha.CursorInactive {
		t.Errorf("the inactive pane's cursor on %v, want cursor.inactive", got)
	}
	latte := themes[defaultTheme].light
	s = newStyles(latte, false)
	if got := s.entry(file{Name: "x", Mode: 0o755}, false, true, true).GetForeground(); contrast(got, latte.Cursor) < minCursorContrast {
		t.Errorf("Latte: an executable under the cursor in %v, which does not read on %v", got, latte.Cursor)
	}
}

// Every colour drawn on a cursor row reads against it: 3:1 for any name, and 4.5:1 for
// cursor.fg itself, in every theme and mode.
func TestCursorRowContrast(t *testing.T) {
	for _, name := range themeNames() {
		if name == monoTheme {
			continue
		}
		for mode, p := range map[string]palette{"dark": themes[name].dark, "light": themes[name].light} {
			s := newStyles(p, false)
			for pane, bg := range [2]color.Color{p.CursorInactive, p.Cursor} {
				// The ansi theme's real shades are the terminal's, so 4.5:1 is not checked
				// against xterm's defaults, where black on cyan has 4.4:1.
				if r := contrast(p.CursorFg, bg); r < 4.5 && name != "ansi" {
					t.Errorf("%s %s: cursor.fg on the cursor of pane %d has %.2f:1, want 4.5:1", name, mode, pane, r)
				}
				rows := append(s.onCursor[pane][:], s.selectedOnCursor[pane])
				for k, st := range rows {
					if r := contrast(st.GetForeground(), st.GetBackground()); r < minCursorContrast {
						t.Errorf("%s %s: style %d on the cursor of pane %d has %.2f:1", name, mode, k, pane, r)
					}
				}
			}
		}
	}
}

// Without colour the inactive pane still shows its cursor, faint in reverse video.
func TestPlainInactiveCursor(t *testing.T) {
	s := newStyles(palette{}, true)
	st := s.entry(file{Name: "x"}, false, true, false)
	if !st.GetReverse() || !st.GetFaint() {
		t.Errorf("inactive cursor without colour: reverse %v, faint %v", st.GetReverse(), st.GetFaint())
	}
}

// One ANSI golden of the startup screen per theme and mode: two entries selected, the
// cursor on the second, and the inactive pane's cursor on "..".
func TestGoldenThemes(t *testing.T) {
	for _, name := range themeNames() {
		modes := []string{"dark", "light"}
		if name == monoTheme {
			modes = []string{""}
		}
		for _, mode := range modes {
			t.Run(strings.Trim(name+"_"+mode, "_"), func(t *testing.T) {
				m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
				m.cfg.Theme = themeConfig{Name: name, Mode: mode}
				m.restyle()
				for _, k := range []tea.Msg{press(tea.KeyDown), press(tea.KeyInsert), press(tea.KeyInsert), press(tea.KeyUp)} {
					m = send(t, m, k)
				}
				golden.RequireEqual(t, m.render()+"\n")
			})
		}
	}
}
