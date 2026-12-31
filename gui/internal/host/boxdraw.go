package host

import "math"

// Box drawing (U+2500 to U+257F) and block elements (U+2580 to U+259F) are not drawn from
// the font: a glyph is as wide as the font's advance and as tall as its line, which is not
// the cell, so borders would not join and a picture drawn in half blocks would show seams.
// They are drawn as rectangles in device pixels that reach the cell's edges, the strokes
// in the same bands in every cell, and the rounded corners as a quarter circle between two
// such strokes.
//
// Drawn here: every solid light and heavy line and their junctions and halves, the double
// lines with all arms double, the rounded corners, and every block element. Not drawn here
// (boxDrawn is false, and the cell is drawn as text, for which go-glyph has its own
// procedural glyphs sized to the cell): the dashed lines, the diagonals, and the junctions
// of a single with a double line.

// The weight of one arm of a box-drawing character.
const (
	armNone   = '0'
	armLight  = '1'
	armHeavy  = '2'
	armDouble = '3'
	armArc    = '4' // One end of a rounded corner
)

// boxArms gives each character from U+2500 on the weight of its four arms, left, right, up
// and down, from the cell's centre; "" is a character not drawn here.
var boxArms = [0x80]string{
	0x00: "1100", 0x01: "2200", 0x02: "0011", 0x03: "0022",
	0x0C: "0101", 0x0D: "0201", 0x0E: "0102", 0x0F: "0202",
	0x10: "1001", 0x11: "2001", 0x12: "1002", 0x13: "2002",
	0x14: "0110", 0x15: "0210", 0x16: "0120", 0x17: "0220",
	0x18: "1010", 0x19: "2010", 0x1A: "1020", 0x1B: "2020",
	0x1C: "0111", 0x1D: "0211", 0x1E: "0121", 0x1F: "0112",
	0x20: "0122", 0x21: "0221", 0x22: "0212", 0x23: "0222",
	0x24: "1011", 0x25: "2011", 0x26: "1021", 0x27: "1012",
	0x28: "1022", 0x29: "2021", 0x2A: "2012", 0x2B: "2022",
	0x2C: "1101", 0x2D: "2101", 0x2E: "1201", 0x2F: "2201",
	0x30: "1102", 0x31: "2102", 0x32: "1202", 0x33: "2202",
	0x34: "1110", 0x35: "2110", 0x36: "1210", 0x37: "2210",
	0x38: "1120", 0x39: "2120", 0x3A: "1220", 0x3B: "2220",
	0x3C: "1111", 0x3D: "2111", 0x3E: "1211", 0x3F: "2211",
	0x40: "1121", 0x41: "1112", 0x42: "1122", 0x43: "2121",
	0x44: "1221", 0x45: "2112", 0x46: "1212", 0x47: "2221",
	0x48: "2212", 0x49: "2122", 0x4A: "1222", 0x4B: "2222",
	0x50: "3300", 0x51: "0033", 0x54: "0303", 0x57: "3003",
	0x5A: "0330", 0x5D: "3030", 0x60: "0333", 0x63: "3033",
	0x66: "3303", 0x69: "3330", 0x6C: "3333",
	0x6D: "0404", 0x6E: "4004", 0x6F: "4040", 0x70: "0440",
	0x74: "1000", 0x75: "0010", 0x76: "0100", 0x77: "0001",
	0x78: "2000", 0x79: "0020", 0x7A: "0200", 0x7B: "0002",
	0x7C: "1200", 0x7D: "0012", 0x7E: "2100", 0x7F: "0021",
}

// isBoxRune reports whether r is a box-drawing character or a block element.
func isBoxRune(r rune) bool { return r >= 0x2500 && r <= 0x259F }

// boxDrawn reports whether r is drawn by drawBox rather than as text.
func boxDrawn(r rune) bool {
	switch {
	case r >= 0x2580 && r <= 0x259F:
		return true
	case r >= 0x2500 && r <= 0x257F:
		return boxArms[r-0x2500] != ""
	}
	return false
}

// quadrants are the quarters of U+2596 to U+259F: upper left 1, upper right 2, lower left
// 4, lower right 8.
var quadrants = [...]uint8{4, 8, 1, 1 | 4 | 8, 1 | 8, 1 | 2 | 4, 1 | 2 | 8, 2, 2 | 4, 2 | 4 | 8}

// eighths is n eighths of size, to the nearest pixel.
func eighths(n, size int) int { return (n*size + 4) / 8 }

// drawBox adds the rectangles of r, a character boxDrawn holds for, in the cell whose top
// left corner is x, y (device pixels), in fg; bg is the cell's background, which a shade
// is mixed with.
func (r *renderer) drawBox(x, y int, ch rune, fg, bg rgb) {
	w, h := r.m.cellW, r.m.cellH
	if ch >= 0x2580 {
		r.drawBlock(x, y, w, h, ch, fg, bg)
		return
	}
	a := boxArms[ch-0x2500]
	switch {
	case a[0] == armArc || a[1] == armArc:
		r.drawCorner(x, y, w, h, a, fg)
	case a[0] == armDouble || a[1] == armDouble || a[2] == armDouble:
		r.drawDouble(x, y, w, h, a, fg)
	default:
		r.drawLines(x, y, w, h, a, fg)
	}
}

// band is where a stroke of thickness t lies across a cell of the given size: centred,
// the odd pixel after it. Every cell uses it, so a stroke goes on in the next cell.
func band(size, t int) (lo, hi int) {
	lo = max(0, (size-t)/2)
	return lo, min(size, lo+t)
}

// drawLines draws the light and heavy arms of a: each from its edge to the far side of
// the strokes it meets in the middle, so corners are square and nothing is left open.
func (r *renderer) drawLines(x, y, w, h int, a string, fg rgb) {
	weight := func(arm byte) int { return int(arm-armNone) * r.m.lineT }
	left, right, up, down := weight(a[0]), weight(a[1]), weight(a[2]), weight(a[3])
	vx0, vx1 := band(w, max(up, down))    // Where the vertical strokes cross the cell
	hy0, hy1 := band(h, max(left, right)) // And the horizontal ones
	switch {
	case left != 0 && left == right:
		y0, y1 := band(h, left)
		r.mark(x, y+y0, x+w, y+y1, fg)
	default:
		if left != 0 {
			y0, y1 := band(h, left)
			r.mark(x, y+y0, x+vx1, y+y1, fg)
		}
		if right != 0 {
			y0, y1 := band(h, right)
			r.mark(x+vx0, y+y0, x+w, y+y1, fg)
		}
	}
	switch {
	case up != 0 && up == down:
		x0, x1 := band(w, up)
		r.mark(x+x0, y, x+x1, y+h, fg)
	default:
		if up != 0 {
			x0, x1 := band(w, up)
			r.mark(x+x0, y, x+x1, y+hy1, fg)
		}
		if down != 0 {
			x0, x1 := band(w, down)
			r.mark(x+x0, y+hy0, x+x1, y+h, fg)
		}
	}
}

// drawDouble draws a character whose arms are all double. The cell is cut into five bands
// each way, the middle three as thick as a light stroke: the picture is the arms and the
// middle drawn three bands thick, less the same drawn one band thick, which leaves two
// strokes with the gap between them, joined as the junction needs.
func (r *renderer) drawDouble(x, y, w, h int, a string, fg rgb) {
	t := r.m.lineT
	cut := func(size int) [6]int {
		lo, _ := band(size, t)
		return [6]int{0, clamp(lo-t, 0, size), lo, min(size, lo+t), min(size, lo+2*t), size}
	}
	xs, ys := cut(w), cut(h)
	left, right, up, down := a[0] != armNone, a[1] != armNone, a[2] != armNone, a[3] != armNone
	mid := func(i int) bool { return i >= 1 && i <= 3 }
	filled := func(i, j int) bool {
		thick := mid(i) && mid(j) || mid(j) && (left && i == 0 || right && i == 4) ||
			mid(i) && (up && j == 0 || down && j == 4)
		thin := i == 2 && j == 2 || j == 2 && (left && i < 2 || right && i > 2) ||
			i == 2 && (up && j < 2 || down && j > 2)
		return thick && !thin
	}
	for j := range 5 {
		for i := 0; i < 5; {
			if !filled(i, j) {
				i++
				continue
			}
			end := i + 1
			for end < 5 && filled(end, j) {
				end++
			}
			r.mark(x+xs[i], y+ys[j], x+xs[end], y+ys[j+1], fg)
			i = end
		}
	}
}

// drawCorner draws a rounded corner: a quarter circle about a point inside the cell, and
// a straight stroke from each of its ends to the cell's edge, in the bands of the light
// lines it joins.
func (r *renderer) drawCorner(x, y, w, h int, a string, fg rgb) {
	t := r.m.lineT
	vx0, vx1 := band(w, t)
	hy0, hy1 := band(h, t)
	cx, cy := float64(vx0+vx1)/2, float64(hy0+hy1)/2 // The middle of the strokes
	rad := min(cx, float64(w)-cx, cy, float64(h)-cy)
	sx, sy := 1.0, 1.0 // Towards the arms: right and down
	if a[0] == armArc {
		sx = -1
	}
	if a[2] == armArc {
		sy = -1
	}
	// The straight parts, from where the arc ends to the edges.
	if ax := int(math.Round(cx + sx*rad)); sx > 0 {
		r.mark(x+ax, y+hy0, x+w, y+hy1, fg)
	} else {
		r.mark(x, y+hy0, x+ax, y+hy1, fg)
	}
	if ay := int(math.Round(cy + sy*rad)); sy > 0 {
		r.mark(x+vx0, y+ay, x+vx1, y+h, fg)
	} else {
		r.mark(x+vx0, y, x+vx1, y+ay, fg)
	}
	// The quarter turn, from the vertical stroke's end to the horizontal one's. Angles
	// grow clockwise from the right, as the canvas draws them (y grows downwards).
	var start float64
	switch {
	case sx > 0 && sy > 0: // ╭: the circle's centre is below and to the right
		start = math.Pi
	case sx < 0 && sy > 0: // ╮
		start = 1.5 * math.Pi
	case sx < 0 && sy < 0: // ╯
		start = 0
	default: // ╰
		start = 0.5 * math.Pi
	}
	r.arcs = append(r.arcs, arc{
		cx: float32(float64(x) + cx + sx*rad), cy: float32(float64(y) + cy + sy*rad),
		r: float32(rad), start: float32(start), width: float32(t), c: fg,
	})
}

// drawBlock draws a block element: halves, eighths and quarters of the cell, to the
// nearest pixel, so that a part and its complement meet with no gap and no overlap.
func (r *renderer) drawBlock(x, y, w, h int, ch rune, fg, bg rgb) {
	xm, ym := eighths(4, w), h-eighths(4, h) // The middle: left of xm and above ym are the first halves
	switch {
	case ch == 0x2580: // Upper half
		r.mark(x, y, x+w, y+ym, fg)
	case ch <= 0x2588: // Lower one eighth to the full block
		r.mark(x, y+h-eighths(int(ch-0x2580), h), x+w, y+h, fg)
	case ch <= 0x258F: // Left seven eighths to one eighth
		r.mark(x, y, x+eighths(int(0x2590-ch), w), y+h, fg)
	case ch == 0x2590: // Right half
		r.mark(x+xm, y, x+w, y+h, fg)
	case ch <= 0x2593: // Light, medium and dark shade
		r.mark(x, y, x+w, y+h, mix(bg, fg, int(ch-0x2590), 4))
	case ch == 0x2594: // Upper one eighth
		r.mark(x, y, x+w, y+eighths(1, h), fg)
	case ch == 0x2595: // Right one eighth
		r.mark(x+w-eighths(1, w), y, x+w, y+h, fg)
	default:
		q := quadrants[ch-0x2596]
		if q&1 != 0 {
			r.mark(x, y, x+xm, y+ym, fg)
		}
		if q&2 != 0 {
			r.mark(x+xm, y, x+w, y+ym, fg)
		}
		if q&4 != 0 {
			r.mark(x, y+ym, x+xm, y+h, fg)
		}
		if q&8 != 0 {
			r.mark(x+xm, y+ym, x+w, y+h, fg)
		}
	}
}
