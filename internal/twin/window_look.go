package twin

import (
	"errors"
	"fmt"
	"image/color"
	"math"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// How the window of a Session (twin-gui) is to look. Twin decides, the host draws:
//
//   - The window's own colours are the theme's text and background (palette.Fg and Bg):
//     what a cell with no colour of its own is drawn in and on, and what the window is
//     cleared with. Every Frame carries them in its Look, published with its text, so a
//     host that draws a frame with that frame's Look never puts one theme's cells on
//     another theme's window.
//   - Light or dark is the host's to say, from the desktop's colour scheme
//     (SessionOptions.Light at the start, Session.SetLight on a change), and [theme] mode
//     decides over it, exactly as over a terminal's background (themeVariants.mode).
//     SetLight names no colour: a session's pictures lie over the theme's background, so
//     it forgets one a tea.BackgroundColorMsg named (model.termBg).
//   - The font is the config's: [gui] font, font_size and fallback_fonts, checked here
//     (guiConfig.checkFont) by both programs. Twin knows nothing of the fonts installed:
//     the host says when a family is not there. twin-fm uses none of it.
//   - Right-to-left text is put into its visual order by the window when Look.Bidi says
//     so ([gui] bidi, on unless the config says false), from the marks the frame then
//     carries (bidi.go).

// The bounds of the [gui] font settings: a size in points, the bytes of a family's name,
// and the families of fallback_fonts.
const (
	fontSizeMin, fontSizeMax = 6, 72
	fontNameMax              = 128
	fallbackFontsMax         = 16
)

// Look is how the window is to look, from the theme and the [gui] section. A host reads
// it from Frame.Look and never changes it: the frames share it.
type Look struct {
	// Light: the theme is in its light mode.
	Light bool
	// FG and BG are the theme's text and background: the window's own colours.
	FG, BG LookColor
	// Font is the family text is drawn in, "" for the host's own, and FontSize its size
	// in points (1/72 inch, 4/3 of a logical pixel), 0 for the host's own. FallbackFonts
	// are the families to try, in this order, for a character the font lacks, before
	// the host's own.
	Font          string
	FontSize      float64
	FallbackFonts []string
	// Bidi: the window is to put right-to-left text into the order it is seen in
	// (cellgrid.Grid.ToVisual), and the frame marks what is one text for it (bidi.go);
	// [gui] bidi. Without it the frame has no marks, and its cells are drawn as they are.
	Bidi bool
}

// LookColor is a colour of a Look: one of a terminal's 256 colours by its number
// (Indexed and Index), which the host draws as it draws a cell of that colour, or else
// red, green and blue.
type LookColor struct {
	Indexed bool
	Index   uint8
	R, G, B uint8
}

// equal reports whether l and o are the same look.
func (l Look) equal(o Look) bool {
	return l.Light == o.Light && l.FG == o.FG && l.BG == o.BG && l.Font == o.Font &&
		l.FontSize == o.FontSize && slices.Equal(l.FallbackFonts, o.FallbackFonts) && l.Bidi == o.Bidi
}

// The window's colours with a theme that has none (mono, or no colour at all): text and
// background, dark and light.
var (
	monoDark  = [2]LookColor{{R: 0xd7, G: 0xda, B: 0xe0}, {R: 0x16, G: 0x18, B: 0x1d}}
	monoLight = [2]LookColor{{R: 0x1c, G: 0x1e, B: 0x24}, {R: 0xf5, G: 0xf5, B: 0xf7}}
)

// lookColor is c as a LookColor: a basic or indexed colour keeps its number.
func lookColor(c color.Color) LookColor {
	switch c := c.(type) {
	case ansi.BasicColor:
		return LookColor{Indexed: true, Index: uint8(c)}
	case ansi.IndexedColor:
		return LookColor{Indexed: true, Index: uint8(c)}
	}
	r, g, b, _ := c.RGBA()
	return LookColor{R: uint8(r >> 8), G: uint8(g >> 8), B: uint8(b >> 8)}
}

// look is how the window is to look now: the colours of the palette restyle picks, and
// the config's font.
func (m *model) look() Look {
	t := m.cfg.Theme
	l := Look{
		Light:         t.Mode == "light" || (t.Mode != "dark" && m.lightBG),
		Font:          m.cfg.GUI.font,
		FontSize:      m.cfg.GUI.fontSize,
		FallbackFonts: m.cfg.GUI.fallback,
		Bidi:          bool(m.bidi()),
	}
	p, plain, _ := t.pick(m.profile, m.lightBG)
	switch {
	case plain || p.Fg == nil || p.Bg == nil:
		mono := monoDark
		if l.Light {
			mono = monoLight
		}
		l.FG, l.BG = mono[0], mono[1]
	default:
		l.FG, l.BG = lookColor(p.Fg), lookColor(p.Bg)
	}
	return l
}

// SetLight tells Twin the desktop's colour scheme: light, or else dark. With [theme] mode
// at auto the theme follows it, and the frames that come carry the new colours
// (Frame.Look); a mode the config names stays. Safe from any goroutine.
func (s *Session) SetLight(light bool) { s.enqueue(lightMsg{light: light}) }

// lightMsg is SetLight on the loop's goroutine. What changes nothing does nothing: a
// restyle is a new generation of styles, which the preview cache is keyed by.
type lightMsg struct{ light bool }

func (msg lightMsg) apply(m *model) tea.Cmd {
	if m.lightBG == msg.light && m.termBg == nil {
		return nil
	}
	m.lightBG, m.termBg = msg.light, nil
	m.restyle()
	return nil
}

// checkFont reports the font settings Twin cannot use, each of them, and parses the
// others into font, fontSize and fallback.
func (c *guiConfig) checkFont() error {
	var errs []error
	c.font, c.fontSize, c.fallback = "", 0, nil
	if c.Font != nil {
		name, err := fontFamily(c.Font)
		if err != nil {
			errs = append(errs, fmt.Errorf("gui.font: %w; leave it out for the window's own font", err))
		}
		c.font = name
	}
	if c.FontSize != nil {
		size, err := fontSize(c.FontSize)
		if err != nil {
			errs = append(errs, fmt.Errorf("gui.font_size: %w", err))
		}
		c.fontSize = size
	}
	switch list := c.FallbackFonts.(type) {
	case nil:
	case []any:
		if len(list) > fallbackFontsMax {
			errs = append(errs, fmt.Errorf("gui.fallback_fonts: %d families; at most %d are tried", len(list), fallbackFontsMax))
			break
		}
		for i, v := range list {
			name, err := fontFamily(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("gui.fallback_fonts[%d]: %w", i, err))
				continue
			}
			c.fallback = append(c.fallback, name)
		}
	default:
		errs = append(errs, fmt.Errorf("gui.fallback_fonts: %v is not a list; write the families as [\"DejaVu Sans\", \"Noto Sans Hebrew\"]", c.FallbackFonts))
	}
	if err := errors.Join(errs...); err != nil {
		c.font, c.fontSize, c.fallback = "", 0, nil
		return err
	}
	return nil
}

// fontFamily reads a font's family as the config writes it: a name in quotes, of text
// only.
func fontFamily(v any) (string, error) {
	s, ok := v.(string)
	if !ok {
		return "", fmt.Errorf("%v is not a font's name; write its family in quotes, as \"JetBrains Mono\"", v)
	}
	name := strings.TrimSpace(s)
	switch {
	case name == "":
		return "", errors.New("it is blank")
	case len(name) > fontNameMax:
		return "", fmt.Errorf("a name of %d bytes; a font's family has at most %d", len(name), fontNameMax)
	case !pluginText(name):
		return "", fmt.Errorf("%q holds a character that is not text", name)
	}
	return name, nil
}

// fontSize reads a size in points as the config writes it: a number, whole or not, from
// fontSizeMin to fontSizeMax.
func fontSize(v any) (float64, error) {
	var size float64
	switch v := v.(type) {
	case int64:
		size = float64(v)
	case float64:
		size = v
	default:
		return 0, fmt.Errorf("%v is not a size; write a number of points from %d to %d, as 11 or 10.5", v, fontSizeMin, fontSizeMax)
	}
	if math.IsNaN(size) || size < fontSizeMin || size > fontSizeMax {
		return 0, fmt.Errorf("%v points is not a size Twin draws; it takes %d to %d", v, fontSizeMin, fontSizeMax)
	}
	return size, nil
}
