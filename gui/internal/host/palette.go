package host

import (
	"github.com/meirka8/twin/internal/cellgrid"
	"github.com/meirka8/twin/internal/twin"
)

// rgb is an opaque colour.
type rgb struct{ r, g, b uint8 }

// ansi16 are the indexed colours 0 to 15 (the Tango palette): 0 to 7 the ANSI colours, 8
// to 15 the bright ones. A constant: Twin's themes name their colours in full, but for
// the ansi theme and a [theme.colors] written as a number.
var ansi16 = [16]rgb{
	{0x2e, 0x34, 0x36}, {0xcc, 0x00, 0x00}, {0x4e, 0x9a, 0x06}, {0xc4, 0xa0, 0x00},
	{0x34, 0x65, 0xa4}, {0x75, 0x50, 0x7b}, {0x06, 0x98, 0x9a}, {0xd3, 0xd7, 0xcf},
	{0x55, 0x57, 0x53}, {0xef, 0x29, 0x29}, {0x8a, 0xe2, 0x34}, {0xfc, 0xe9, 0x4f},
	{0x72, 0x9f, 0xcf}, {0xad, 0x7f, 0xa8}, {0x34, 0xe2, 0xe2}, {0xee, 0xee, 0xec},
}

// indexed is colour n of the 256-colour palette: the 16 above, then xterm's 6×6×6 cube
// (16 to 231) and its ramp of 24 greys (232 to 255).
func indexed(n uint8) rgb {
	switch {
	case n < 16:
		return ansi16[n]
	case n < 232:
		n -= 16
		return rgb{cubeLevel(n / 36), cubeLevel(n / 6 % 6), cubeLevel(n % 6)}
	}
	v := 8 + 10*(n-232)
	return rgb{v, v, v}
}

// cubeLevel is the brightness of step v (0 to 5) of the colour cube: 0, 95, 135, 175, 215,
// 255.
func cubeLevel(v uint8) uint8 {
	if v == 0 {
		return 0
	}
	return 55 + 40*v
}

// colorOf is c as a colour to draw: def for Default.
func colorOf(c cellgrid.Color, def rgb) rgb {
	switch c.Kind() {
	case cellgrid.ColorIndexed:
		return indexed(c.Index())
	case cellgrid.ColorRGB:
		r, g, b := c.RGB()
		return rgb{r, g, b}
	}
	return def
}

// lookColor is a colour of Twin's look as a colour to draw: an indexed one as a cell of
// that colour is drawn.
func lookColor(c twin.LookColor) rgb {
	if c.Indexed {
		return indexed(c.Index)
	}
	return rgb{c.R, c.G, c.B}
}

// windowColors are the window's own colours under a frame with the look l: the theme's
// text and background, or the defaults for a frame that has no look.
func windowColors(l *twin.Look) (fg, bg rgb) {
	if l == nil {
		return defaultFG, defaultBG
	}
	return lookColor(l.FG), lookColor(l.BG)
}

// resolve gives the foreground and background a style is drawn with in a window whose
// own colours are winFG and winBG: its colours, the window's in place of Default, the two
// exchanged for Reverse (Style.Resolve, which is given the window's colours so that a
// reversed default is the window's other colour), and the foreground half way to the
// background for Faint.
func resolve(s cellgrid.Style, winFG, winBG rgb) (fg, bg rgb) {
	f, b := s.Resolve(
		cellgrid.RGB(winFG.r, winFG.g, winFG.b),
		cellgrid.RGB(winBG.r, winBG.g, winBG.b),
	)
	fg, bg = colorOf(f, winFG), colorOf(b, winBG)
	if s.Attrs.Has(cellgrid.Faint) {
		fg = mix(fg, bg, 1, 2)
	}
	return fg, bg
}

// mix is a moved num/den of the way to b.
func mix(a, b rgb, num, den int) rgb {
	ch := func(x, y uint8) uint8 { return uint8((int(x)*(den-num) + int(y)*num + den/2) / den) }
	return rgb{ch(a.r, b.r), ch(a.g, b.g), ch(a.b, b.b)}
}
