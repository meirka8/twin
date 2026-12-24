package twin

import (
	"fmt"
	"image/color"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// The [gui] font settings are read by both programs: a family, a size in points, whole or
// not, and the families to fall back on, in their order.
func TestGUIFontConfig(t *testing.T) {
	c, _, err := loadConfig(writeConfig(t, "[gui]\nfont = \" JetBrains Mono \"\nfont_size = 11\nfallback_fonts = [\"DejaVu Sans\", \"Noto Sans Hebrew\"]\n"))
	if err != nil {
		t.Fatal(err)
	}
	if g := c.GUI; g.font != "JetBrains Mono" || g.fontSize != 11 || !slices.Equal(g.fallback, []string{"DejaVu Sans", "Noto Sans Hebrew"}) {
		t.Errorf("read %q, %v points, %q", g.font, g.fontSize, g.fallback)
	}
	c, _, err = loadConfig(writeConfig(t, "[gui]\nfont_size = 10.5\nfallback_fonts = []\n"))
	if err != nil {
		t.Fatal(err)
	}
	if g := c.GUI; g.font != "" || g.fontSize != 10.5 || len(g.fallback) != 0 {
		t.Errorf("read %q, %v points, %q", g.font, g.fontSize, g.fallback)
	}
	for _, size := range []string{"6", "72", "72.0"} {
		if _, _, err := loadConfig(writeConfig(t, "[gui]\nfont_size = "+size+"\n")); err != nil {
			t.Errorf("font_size = %s: %v", size, err)
		}
	}
	if c, _, err = loadConfig(writeConfig(t, "")); err != nil || c.GUI.font != "" || c.GUI.fontSize != 0 || c.GUI.fallback != nil {
		t.Errorf("no [gui]: %v, %+v", err, c.GUI)
	}

	long := strings.Repeat("x", fontNameMax+1)
	many := strings.TrimSuffix(strings.Repeat("\"A\", ", fallbackFontsMax+1), ", ")
	for text, want := range map[string]string{
		"font = 12":                             "gui.font: 12 is not a font's name",
		"font = [\"DejaVu Sans Mono\"]":         "gui.font: [DejaVu Sans Mono] is not a font's name",
		"font = \"  \"":                         "gui.font: it is blank",
		"font = \"a\\u0007b\"":                  "gui.font: \"a\\ab\" holds a character that is not text",
		"font = \"a\\u202eb\"":                  "holds a character that is not text",
		"font = \"" + long + "\"":               "gui.font: a name of 129 bytes",
		"font_size = \"big\"":                   "gui.font_size: big is not a size",
		"font_size = true":                      "gui.font_size: true is not a size",
		"font_size = 5.9":                       "gui.font_size: 5.9 points is not a size Twin draws; it takes 6 to 72",
		"font_size = 73":                        "gui.font_size: 73 points is not a size",
		"font_size = 0":                         "gui.font_size: 0 points is not a size",
		"font_size = -11":                       "gui.font_size: -11 points is not a size",
		"font_size = nan":                       "gui.font_size: NaN points is not a size",
		"font_size = inf":                       "gui.font_size: +Inf points is not a size",
		"fallback_fonts = \"DejaVu Sans\"":      "gui.fallback_fonts: DejaVu Sans is not a list",
		"fallback_fonts = [\"DejaVu Sans\", 3]": "gui.fallback_fonts[1]: 3 is not a font's name",
		"fallback_fonts = [\"\"]":               "gui.fallback_fonts[0]: it is blank",
		"fallback_fonts = [" + many + "]":       "gui.fallback_fonts: 17 families; at most 16 are tried",
		"fonts = \"DejaVu Sans\"":               "unknown setting gui.fonts",
		"fontsize = 11":                         "unknown setting gui.fontsize",
	} {
		if _, _, err := loadConfig(writeConfig(t, "[gui]\n"+text+"\n")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want an error with %q", text, err, want)
		}
	}
	// Every mistake of the section is said, the terminal's too.
	_, _, err = loadConfig(writeConfig(t, "[gui]\nterminal = \"\"\nfont = 1\nfont_size = 1\nfallback_fonts = 1\n"))
	for _, want := range []string{"gui.terminal: ", "gui.font: ", "gui.font_size: ", "gui.fallback_fonts: "} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("four mistakes: %v, want one with %q", err, want)
		}
	}
}

// themed is a fixture model with the config text read, as loadConfig reads it.
func themed(t *testing.T, text string) model {
	t.Helper()
	c, actions, err := loadConfig(writeConfig(t, text))
	if err != nil {
		t.Fatal(err)
	}
	m := newModel("/home/user/projects", "/home/user/backup")
	m.now = goldenNow
	src := fixtureHome()
	m.leftPane = newPane(0, src, "/home/user/projects")
	m.leftPane.active = true
	m.rightPane = newPane(1, src, "/home/user/backup")
	m.setConfig(c, actions)
	return m
}

// lookOf is the look of s's frame once it settled.
func lookOf(t *testing.T, s *Session) Look {
	t.Helper()
	waitIdle(t, s)
	f := s.Frame()
	if f.Look == nil {
		t.Fatalf("frame %d has no look", f.Seq)
	}
	return *f.Look
}

// The window's own colours are the theme's text and background, for every theme in both
// modes: the mode follows what the host says of the desktop with [theme] mode at auto, and
// the config's mode decides over it.
func TestSessionLookIsTheThemes(t *testing.T) {
	for _, name := range themeNames() {
		for _, light := range []bool{false, true} {
			for _, mode := range []string{"", "auto", "dark", "light"} {
				t.Run(fmt.Sprintf("%s light=%v mode=%q", name, light, mode), func(t *testing.T) {
					text := "[theme]\nname = \"" + name + "\"\n"
					if mode != "" {
						text += "mode = \"" + mode + "\"\n"
					}
					s := mustStart(t, themed(t, text), SessionOptions{Light: light})
					isLight := mode == "light" || (mode != "dark" && light)
					want := Look{Light: isLight, Bidi: true} // A window puts right-to-left text in order unless the config says no
					switch {
					case name == monoTheme && isLight:
						want.FG, want.BG = monoLight[0], monoLight[1]
					case name == monoTheme:
						want.FG, want.BG = monoDark[0], monoDark[1]
					case isLight:
						want.FG, want.BG = lookColor(themes[name].light.Fg), lookColor(themes[name].light.Bg)
					default:
						want.FG, want.BG = lookColor(themes[name].dark.Fg), lookColor(themes[name].dark.Bg)
					}
					// As the session opens, before any size, and after the first frame.
					if f := s.Frame(); f.Look == nil || !f.Look.equal(want) {
						t.Fatalf("the look as the session opens is %+v, want %+v", f.Look, want)
					}
					sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
					if got := lookOf(t, s); !got.equal(want) {
						t.Errorf("the look of the first frame is %+v, want %+v", got, want)
					}
					if want.FG == want.BG {
						t.Errorf("text and background are both %+v", want.FG)
					}
				})
			}
		}
	}
	// Every theme with colours has two modes that differ, the ansi theme too
	// (DOCUMENTATION.md says so).
	for name, v := range themes {
		if v.dark == v.light {
			t.Errorf("the %s theme is the same dark and light", name)
		}
	}
	// What the built-in themes give, spelled out for two of them.
	t.Run("the default theme, dark", func(t *testing.T) {
		dark := lookOf(t, mustStart(t, themed(t, ""), SessionOptions{}))
		if dark.BG != (LookColor{R: 0x1e, G: 0x1e, B: 0x2e}) || dark.FG != (LookColor{R: 0xcd, G: 0xd6, B: 0xf4}) || dark.Light {
			t.Errorf("%+v", dark)
		}
	})
	t.Run("the ansi theme, light", func(t *testing.T) {
		light := lookOf(t, mustStart(t, themed(t, "[theme]\nname = \"ansi\"\n"), SessionOptions{Light: true}))
		if light.BG != (LookColor{Indexed: true, Index: 15}) || light.FG != (LookColor{Indexed: true, Index: 0}) || !light.Light {
			t.Errorf("%+v", light)
		}
	})
}

// The look changes with the desktop and with the config while Twin runs, each time with a
// new frame, and only then: [theme.colors] over the theme, the font settings, and
// SetLight.
func TestSessionLookChanges(t *testing.T) {
	w := newWaiter()
	s := mustStart(t, themed(t, "[theme.colors]\nbg = \"#102030\"\nfg = 7\n"), SessionOptions{Wake: w.wake})
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	first := lookOf(t, s)
	if first.BG != (LookColor{R: 0x10, G: 0x20, B: 0x30}) || first.FG != (LookColor{Indexed: true, Index: 7}) || first.Light {
		t.Fatalf("[theme.colors] gave %+v", first)
	}
	if first.Font != "" || first.FontSize != 0 || first.FallbackFonts != nil {
		t.Errorf("no [gui] font gave %+v", first)
	}
	// A host with a background of its own named it, as a terminal does: the pictures lie
	// over it, until the host says the desktop's scheme instead.
	named := color.RGBA{R: 1, G: 2, B: 3, A: 255}
	sendOK(t, s, tea.BackgroundColorMsg{Color: named})
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		if m.termBg != named || m.styles.imageBg != named || m.lightBG {
			t.Fatalf("after a background was named: termBg %v, under the pictures %v, lightBG %v", m.termBg, m.styles.imageBg, m.lightBG)
		}
	})
	// The scheme it has already, said by SetLight: only the colour named is forgotten.
	s.SetLight(false)
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		if m.termBg != nil || m.styles.imageBg == named || m.lightBG {
			t.Errorf("after SetLight(false) over a named background: termBg %v, under the pictures %v, lightBG %v", m.termBg, m.styles.imageBg, m.lightBG)
		}
	})
	sendOK(t, s, tea.BackgroundColorMsg{Color: named})
	f := s.Frame()

	// The desktop turns light: the theme's light mode, with the config's colours over it.
	s.SetLight(true)
	light := lookOf(t, s)
	g := s.Frame()
	if !light.Light || light.BG != first.BG || g.Seq <= f.Seq || g.Look == f.Look || g.Text == f.Text {
		t.Errorf("after SetLight(true): %+v, frame %d (was %d), the same look: %v, the same text: %v", light, g.Seq, f.Seq, g.Look == f.Look, g.Text == f.Text)
	}
	// No colour the host named is left under the pictures: they lie over the theme's.
	var styled int
	inspect(t, s, func(m *model) {
		if m.termBg != nil || !m.lightBG || m.styles.imageBg == named {
			t.Errorf("after SetLight(true): termBg %v, under the pictures %v, lightBG %v", m.termBg, m.styles.imageBg, m.lightBG)
		}
		styled = m.styleGen
	})
	// The same again is no new frame, and no new styles: the previews made stay good.
	woke := w.count.Load()
	s.SetLight(true)
	waitIdle(t, s)
	if h := s.Frame(); h.Seq != g.Seq || h.Look != g.Look || w.count.Load() != woke {
		t.Errorf("SetLight(true) again made frame %d (was %d)", h.Seq, g.Seq)
	}
	inspect(t, s, func(m *model) {
		if m.styleGen != styled {
			t.Errorf("SetLight(true) again restyled: generation %d, was %d", m.styleGen, styled)
		}
	})

	// The config changes, as its watcher reports it: the font, and a mode that decides.
	reread := func(text string) {
		t.Helper()
		c, actions, err := loadConfig(writeConfig(t, text))
		if err != nil {
			t.Fatal(err)
		}
		act(t, s, func(m *model) tea.Cmd {
			configMsg{changed: true, cfg: c, actions: actions}.apply(m) // Not the next check
			return nil
		})
	}
	reread("[theme]\nmode = \"dark\"\n[gui]\nfont = \"Liberation Mono\"\nfont_size = 12.5\nfallback_fonts = [\"Noto Sans Hebrew\"]\n")
	got := lookOf(t, s)
	want := Look{FG: lookColor(themes[defaultTheme].dark.Fg), BG: lookColor(themes[defaultTheme].dark.Bg),
		Font: "Liberation Mono", FontSize: 12.5, FallbackFonts: []string{"Noto Sans Hebrew"}, Bidi: true}
	if !got.equal(want) {
		t.Errorf("after the config changed: %+v, want %+v", got, want)
	}
	h := s.Frame()
	if h.Seq <= g.Seq {
		t.Errorf("the new look came with frame %d (was %d)", h.Seq, g.Seq)
	}
	// Only the font: the frame's text is the same, and the frame is new all the same.
	reread("[theme]\nmode = \"dark\"\n[gui]\nfont = \"Liberation Mono\"\nfont_size = 13\nfallback_fonts = [\"Noto Sans Hebrew\"]\n")
	if got := lookOf(t, s); got.FontSize != 13 {
		t.Errorf("the size is %v, want 13", got.FontSize)
	}
	if i := s.Frame(); i.Seq <= h.Seq || i.Text != h.Text || i.Look == h.Look {
		t.Errorf("a new size alone: frame %d (was %d), the same text: %v, the same look: %v", i.Seq, h.Seq, i.Text == h.Text, i.Look == h.Look)
	}
	// A config with a mistake is not taken: the look stays.
	if _, _, err := loadConfig(writeConfig(t, "[gui]\nfont_size = 900\n")); err == nil {
		t.Fatal("a size of 900 was read")
	} else {
		act(t, s, func(m *model) tea.Cmd { configMsg{changed: true, err: err}.apply(m); return nil })
	}
	if got := lookOf(t, s); got.FontSize != 13 || got.Font != "Liberation Mono" {
		t.Errorf("after a config with a mistake: %+v", got)
	}
}

// twin-fm takes the [gui] settings and does nothing with them: the frame it renders is
// the one without.
func TestGUIFontLeavesTheFrame(t *testing.T) {
	plain := themed(t, "")
	with := themed(t, "[gui]\nfont = \"JetBrains Mono\"\nfont_size = 20\nfallback_fonts = [\"DejaVu Sans\"]\n")
	for _, m := range []*model{&plain, &with} {
		m.resize(80, 24)
	}
	if plain.render() != with.render() {
		t.Error("the [gui] font settings changed what Twin renders")
	}
}
