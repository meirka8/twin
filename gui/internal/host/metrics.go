package host

import (
	"math"

	"github.com/go-gui-org/go-gui/gui"
)

// metrics are the sizes the grid is drawn by, for one device scale. go-gui lays out and
// draws in logical pixels and the backend multiplies by the scale (1.25 or 1.5 on a
// fractionally scaled display), so everything here is counted in whole device pixels and
// turned into logical ones only when it is drawn (px): cell edges then fall on pixel
// edges at any scale, and neighbouring cells meet with no seam.
type metrics struct {
	font         font    // What text is drawn in: the cell is its
	scale        float32 // Device pixels per logical pixel, above 0
	cellW, cellH int     // The cell: the advance of "M" by the line height, in device pixels
	advance      float32 // The font's own advance of "M", in logical pixels
	ascent       float32 // From the top of a line to its baseline, in logical pixels
	lineT        int     // The thickness of a light line: box drawing, underline, strikethrough
	underlineY   int     // From a cell's top to the top of an underline
	strikeY      int     // From a cell's top to the top of a strikethrough
	measured     bool    // From the font; false is a guess made with no text measurer
	mono         bool    // Every printable ASCII character is as wide as "M": none needs fitting
}

// newMetrics measures the cell of the default font with tm at scale: see measure.
func newMetrics(tm gui.TextMeasurer, scale float32) metrics { return measure(tm, scale, defaultFont) }

// measure measures the cell of f with tm at scale. A scale that is not a positive number
// counts as 1 (the backend has not said yet), and with no measurer (before a backend
// exists, and in a test with none) the cell is a guess of the usual proportions of a
// monospace font.
func measure(tm gui.TextMeasurer, scale float32, f font) metrics {
	if !(scale > 0) || math.IsInf(float64(scale), 0) {
		scale = 1
	}
	m := metrics{font: f, scale: scale, advance: 0.6 * f.size, ascent: 0.8 * f.size, mono: true}
	lineH := 1.2 * f.size
	if tm != nil {
		st := f.style()
		adv, h := tm.TextWidth("M", st), tm.FontHeight(st)
		if adv > 0 && h > 0 {
			m.advance, lineH, m.ascent, m.measured = adv, h, tm.FontAscent(st), true
			m.mono = uniform(tm, st, adv)
		}
	}
	m.cellW = max(1, roundPx(m.advance*scale))
	m.cellH = max(1, roundPx(lineH*scale))
	m.lineT = max(1, (m.cellH+8)/16)
	// A line of text starts at its cell's top: the cell is the line's height to the
	// nearest pixel, so centring it would move it by less than half a pixel.
	baseline := roundPx(m.ascent * scale)
	m.underlineY = clamp(baseline+m.lineT, 0, m.cellH-m.lineT)
	m.strikeY = clamp(baseline-roundPx(0.3*f.size*scale), 0, m.cellH-m.lineT)
	return m
}

// uniform reports whether every printable ASCII character of the font of st is adv wide,
// as in a monospace font. A font that is not ([gui] font may name any family) has letters
// wider than the cell, which is the width of its "M".
func uniform(tm gui.TextMeasurer, st gui.TextStyle, adv float32) bool {
	var one [1]byte
	for c := byte('!'); c <= '~'; c++ {
		one[0] = c
		if w := tm.TextWidth(string(one[:]), st); w > adv+0.05 || w < adv-0.05 {
			return false
		}
	}
	return true
}

// roundPx is v to the nearest whole pixel.
func roundPx(v float32) int { return int(math.Floor(float64(v) + 0.5)) }

// clamp is v within lo and hi; lo when hi is below it.
func clamp(v, lo, hi int) int { return max(lo, min(v, hi)) }

// px is a length of v device pixels in logical pixels, what a canvas draws in.
func (m metrics) px(v int) float32 { return float32(v) / m.scale }

// gridSize is the columns and rows that fit whole in a window of w by h logical pixels,
// never below 0.
func (m metrics) gridSize(w, h int) (cols, rows int) {
	return max(0, roundPx(float32(w)*m.scale)/m.cellW), max(0, roundPx(float32(h)*m.scale)/m.cellH)
}

// windowSize is the logical size of a window that holds cols by rows cells, rounded up.
func (m metrics) windowSize(cols, rows int) (w, h int) {
	return int(math.Ceil(float64(m.px(cols * m.cellW)))), int(math.Ceil(float64(m.px(rows * m.cellH))))
}
