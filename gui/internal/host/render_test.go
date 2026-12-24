package host

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/go-gui-org/go-glyph"
	"github.com/go-gui-org/go-gui/gui"
	"github.com/go-gui-org/go-gui/gui/backend/soft"

	"github.com/meirka8/twin/internal/cellgrid"
	"github.com/meirka8/twin/internal/twin"
)

// scales are the device scales the geometry is checked at: whole and fractional.
var scales = []float32{1, 1.25, 1.5, 1.75, 2}

// softWindow is a test window with the soft backend's text measurer at scale: the fonts
// of this machine, with no window on screen and no GPU.
func softWindow(t *testing.T, scale float32) *gui.Window {
	t.Helper()
	w := gui.NewTestWindow(t, gui.WindowCfg{Width: 100, Height: 100})
	lr, err := soft.NewRenderer(w, scale)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lr.Release)
	return w
}

func softMeasurer(t *testing.T, scale float32) gui.TextMeasurer {
	t.Helper()
	return softWindow(t, scale).TextMeasurer()
}

// A line that mixes Latin, CJK, Hebrew, an emoji and a Nerd Font icon: every cluster is
// drawn at exactly its column × the cell's width, whatever its font's advance is, and
// every background and underline lies on cell edges. With no measurer and with this
// machine's fonts, at whole and fractional scales.
func TestCellGeometry(t *testing.T) {
	const line = "ab\x1b[41m中文\x1b[m \x1b[4mשלום\x1b[m \x1b[48;2;10;20;30m😀\x1b[m \uf07b\x1b[7m x\x1b[m"
	frame := twin.Frame{Seq: 1, Text: "\n" + line, W: 20, H: 2} // On the second row
	type cluster struct {
		text string
		col  int
	}
	want := []cluster{
		{"a", 0}, {"b", 1}, {"中", 2}, {"文", 4}, {"ש", 7}, {"ל", 8}, {"ו", 9}, {"ם", 10},
		{"😀", 12}, {"\uf07b", 15}, {"x", 17},
	}
	type span struct {
		col0, col1 int
		c          rgb
	}
	backgrounds := []span{{2, 6, ansi16[1]}, {12, 14, rgb{10, 20, 30}}, {16, 18, defaultFG}}
	for _, scale := range scales {
		for _, measured := range []bool{false, true} {
			t.Run(fmt.Sprintf("scale %v measured %v", scale, measured), func(t *testing.T) {
				var tm gui.TextMeasurer
				if measured {
					tm = softMeasurer(t, scale)
				}
				m := newMetrics(tm, scale)
				if m.measured != measured {
					t.Fatalf("the cell is measured from a font: %v, want %v: %s", m.measured, measured, needsFont)
				}
				rec, _ := drawFrame(m, tm, frame)

				if len(rec.texts) != len(want) {
					t.Fatalf("%d clusters drawn, want %d: %+v", len(rec.texts), len(want), rec.texts)
				}
				for i, got := range rec.texts {
					if got.text != want[i].text {
						t.Errorf("cluster %d is %q, want %q", i, got.text, want[i].text)
					}
					if x := device(t, got.x, scale); x != want[i].col*m.cellW {
						t.Errorf("%q is drawn at device pixel %d, want column %d × %d = %d", got.text, x, want[i].col, m.cellW, want[i].col*m.cellW)
					}
					if got.st.Size > fontSize || got.st.Size <= 0 {
						t.Errorf("%q is drawn at size %v, above the font's %v", got.text, got.st.Size, float32(fontSize))
					}
				}

				rects := rec.deviceRects(t, scale)
				row := devRect{0, m.cellH, 0, 2 * m.cellH}
				var bgs []span
				underlines := 0
				for i, r := range rects {
					c := rec.rects[i].c
					col := rgb{c.R, c.G, c.B}
					if r.x0%m.cellW != 0 || r.x1%m.cellW != 0 {
						t.Errorf("rectangle %+v is not on column edges (cell %d wide)", r, m.cellW)
					}
					switch {
					case r.y0 == row.y0 && r.y1 == row.y1:
						bgs = append(bgs, span{r.x0 / m.cellW, r.x1 / m.cellW, col})
					case r.y0 == row.y0+m.underlineY && r.y1 == r.y0+m.lineT:
						underlines++
						if r.x0 != 7*m.cellW || r.x1 != 11*m.cellW || col != defaultFG {
							t.Errorf("the underline is %+v in %v, want columns 7 to 11 in the foreground", r, col)
						}
					default:
						t.Errorf("rectangle %+v is neither a background of the row nor its underline", r)
					}
				}
				slices.SortFunc(bgs, func(a, b span) int { return a.col0 - b.col0 })
				if !slices.Equal(bgs, backgrounds) {
					t.Errorf("backgrounds %+v, want %+v", bgs, backgrounds)
				}
				if underlines != 1 {
					t.Errorf("%d underlines, want 1", underlines)
				}
				// Rectangles first, text last: a canvas that paints in order shows the text.
				if order := string(rec.order); strings.Contains(order, "tr") {
					t.Errorf("a rectangle is drawn after text: %s", order)
				}
			})
		}
	}
}

// boxArmsOracle says, for the characters the tests draw, which edges of the cell a
// stroke reaches: l, r, u, d. It is written by hand, apart from the table that draws.
var boxArmsOracle = map[rune]string{
	'─': "lr", '│': "ud", '┌': "rd", '┐': "ld", '└': "ru", '┘': "lu",
	'├': "udr", '┤': "udl", '┬': "lrd", '┴': "lru", '┼': "lrud",
	'━': "lr", '┃': "ud", '┏': "rd", '┓': "ld", '┗': "ru", '┛': "lu",
	'┣': "udr", '┫': "udl", '┳': "lrd", '┻': "lru", '╋': "lrud",
	'═': "lr", '║': "ud", '╔': "rd", '╗': "ld", '╚': "ru", '╝': "lu",
	'╠': "udr", '╣': "udl", '╦': "lrd", '╩': "lru", '╬': "lrud",
	'╭': "rd", '╮': "ld", '╯': "lu", '╰': "ru",
	'╸': "l", '╺': "r", '╹': "u", '╻': "d",
}

// interval is a stretch along a cell's edge, in device pixels.
type interval struct{ lo, hi int }

// edgeSpans are the stretches of the four edges of cell col, row that the marks of its
// own colour reach: rectangles inside the cell that end on the edge, and the ends of an
// arc.
func edgeSpans(t *testing.T, rec *recorder, m metrics, col, row int, fg rgb) map[byte][]interval {
	t.Helper()
	x0, y0 := col*m.cellW, row*m.cellH
	x1, y1 := x0+m.cellW, y0+m.cellH
	spans := map[byte][]interval{}
	add := func(edge byte, lo, hi int) { spans[edge] = append(spans[edge], interval{lo, hi}) }
	for i, r := range rec.deviceRects(t, m.scale) {
		c := rec.rects[i].c
		if (rgb{c.R, c.G, c.B}) != fg || r.x0 < x0 || r.x1 > x1 || r.y0 < y0 || r.y1 > y1 {
			continue
		}
		if r.x0 == x0 {
			add('l', r.y0-y0, r.y1-y0)
		}
		if r.x1 == x1 {
			add('r', r.y0-y0, r.y1-y0)
		}
		if r.y0 == y0 {
			add('u', r.x0-x0, r.x1-x0)
		}
		if r.y1 == y1 {
			add('d', r.x0-x0, r.x1-x0)
		}
	}
	for _, a := range rec.arcs {
		half := float64(a.width) * float64(m.scale) / 2
		// The arc is this cell's when its middle is inside it: its ends are on edges.
		mid := float64(a.start + a.sweep/2)
		if mx, my := (float64(a.cx)+float64(a.rx)*math.Cos(mid))*float64(m.scale), (float64(a.cy)+float64(a.ry)*math.Sin(mid))*float64(m.scale); mx < float64(x0) || mx > float64(x1) || my < float64(y0) || my > float64(y1) {
			continue
		}
		for _, angle := range []float64{float64(a.start), float64(a.start + a.sweep)} {
			px := (float64(a.cx) + float64(a.rx)*math.Cos(angle)) * float64(m.scale)
			py := (float64(a.cy) + float64(a.ry)*math.Sin(angle)) * float64(m.scale)
			if px < float64(x0)-0.01 || px > float64(x1)+0.01 || py < float64(y0)-0.01 || py > float64(y1)+0.01 {
				continue
			}
			across := func(p float64, origin int) (int, int) {
				return int(math.Round(p - half - float64(origin))), int(math.Round(p + half - float64(origin)))
			}
			switch {
			case math.Abs(px-float64(x0)) < 0.01:
				lo, hi := across(py, y0)
				add('l', lo, hi)
			case math.Abs(px-float64(x1)) < 0.01:
				lo, hi := across(py, y0)
				add('r', lo, hi)
			case math.Abs(py-float64(y0)) < 0.01:
				lo, hi := across(px, x0)
				add('u', lo, hi)
			case math.Abs(py-float64(y1)) < 0.01:
				lo, hi := across(px, x0)
				add('d', lo, hi)
			}
		}
	}
	for edge := range spans {
		slices.SortFunc(spans[edge], func(a, b interval) int { return a.lo - b.lo })
		spans[edge] = slices.Compact(spans[edge])
	}
	return spans
}

// checkJoins draws f and checks its box-drawing characters: none is drawn as a glyph,
// each reaches exactly the edges the oracle names, and where two neighbours have arms
// towards each other the strokes meet on the shared edge at the same pixels.
func checkJoins(t *testing.T, f twin.Frame, scale float32, wantChars int) {
	t.Helper()
	m := newMetrics(nil, scale)
	rec, r := drawFrame(m, nil, f)
	for _, text := range rec.texts {
		if ch, _ := utf8.DecodeRuneInString(text.text); isBoxRune(ch) {
			t.Errorf("%q is drawn as a glyph", text.text)
		}
	}
	g := &r.grid
	type cellEdges struct {
		spans map[byte][]interval
		arms  string
	}
	cells := map[[2]int]cellEdges{}
	for y := range g.Height() {
		for x, c := range g.Row(y) {
			ch, _ := utf8.DecodeRuneInString(c.Text)
			if !isBoxRune(ch) || ch >= 0x2580 {
				continue
			}
			arms, known := boxArmsOracle[ch]
			if !known {
				t.Fatalf("%q at %d,%d is not in the test's table of arms", c.Text, x, y)
			}
			fg, _ := resolve(c.Style(), defaultFG, defaultBG)
			spans := edgeSpans(t, rec, m, x, y, fg)
			for _, edge := range []byte("lrud") {
				if has := strings.IndexByte(arms, edge) >= 0; has != (len(spans[edge]) > 0) {
					t.Errorf("%q at %d,%d reaches its %c edge at %v, but has that arm: %v", c.Text, x, y, edge, spans[edge], has)
				}
			}
			cells[[2]int{x, y}] = cellEdges{spans, arms}
		}
	}
	if len(cells) < wantChars {
		t.Fatalf("%d box-drawing characters in the frame, want at least %d", len(cells), wantChars)
	}
	joins := 0
	for at, c := range cells {
		for _, n := range []struct {
			dx, dy     int
			mine, your byte
		}{{1, 0, 'r', 'l'}, {0, 1, 'd', 'u'}} {
			other, ok := cells[[2]int{at[0] + n.dx, at[1] + n.dy}]
			if !ok || len(c.spans[n.mine]) == 0 || len(other.spans[n.your]) == 0 {
				continue
			}
			joins++
			if !slices.Equal(c.spans[n.mine], other.spans[n.your]) {
				t.Errorf("at %v the strokes reach the %c edge at %v, and the neighbour's reach it at %v: they do not join",
					at, n.mine, c.spans[n.mine], other.spans[n.your])
			}
		}
	}
	if joins < wantChars/2 {
		t.Errorf("only %d joins among %d characters", joins, len(cells))
	}
}

// The borders of a real frame, and a frame of every kind of line drawn here, are
// rectangles (and quarter circles) that meet at the cells' edges, at every scale.
func TestBoxDrawingJoins(t *testing.T) {
	kinds := strings.Join([]string{
		"╭─╮┌─┬─┐╔═╦═╗┏━┳━┓",
		"│ ││ │ │║ ║ ║┃ ┃ ┃",
		"│ │├─┼─┤╠═╬═╣┣━╋━┫",
		"│ ││ │ │║ ║ ║┃ ┃ ┃",
		"╰─╯└─┴─┘╚═╩═╝┗━┻━┛",
	}, "\n")
	for _, scale := range scales {
		t.Run(fmt.Sprintf("golden at %v", scale), func(t *testing.T) {
			checkJoins(t, startupGolden(t), scale, 150)
		})
		t.Run(fmt.Sprintf("kinds at %v", scale), func(t *testing.T) {
			checkJoins(t, twin.Frame{Seq: 1, Text: "\x1b[38;2;200;100;50m" + kinds, W: 18, H: 5}, scale, 70)
		})
	}
}

// Every box-drawing character and block element, at cells from one pixel up: what is
// drawn stays inside its cell, a character not drawn here is drawn as text (with the cell
// declared, for go-glyph's own box glyphs), and a block and its complement fill the cell
// with no gap and no overlap.
func TestBoxAndBlockCells(t *testing.T) {
	for _, size := range [][2]int{{1, 1}, {2, 3}, {5, 9}, {8, 16}, {9, 17}, {13, 25}, {17, 33}} {
		m := newMetrics(nil, 1)
		m.cellW, m.cellH = size[0], size[1]
		m.lineT = max(1, (m.cellH+8)/16)
		for ch := rune(0x2500); ch <= 0x259F; ch++ {
			rec, _ := drawFrame(m, nil, twin.Frame{Seq: 1, Text: " " + string(ch), W: 3, H: 1})
			if boxDrawn(ch) == (len(rec.texts) > 0) {
				t.Errorf("%c (U+%04X): drawn as box %v, and as text %d times", ch, ch, boxDrawn(ch), len(rec.texts))
			}
			if !boxDrawn(ch) {
				if st := rec.texts[0].st; st.CellWidth != float32(m.cellW) || st.CellHeight != float32(m.cellH) {
					t.Errorf("%c is drawn as text with the cell %v×%v declared, want %d×%d", ch, st.CellWidth, st.CellHeight, m.cellW, m.cellH)
				}
				continue
			}
			if len(rec.rects)+len(rec.arcs) == 0 && m.cellW > 2 {
				t.Errorf("%c (U+%04X) draws nothing in a %d×%d cell", ch, ch, m.cellW, m.cellH)
			}
			for _, r := range rec.deviceRects(t, 1) {
				if r.x0 < m.cellW || r.x1 > 2*m.cellW || r.y0 < 0 || r.y1 > m.cellH {
					t.Errorf("%c (U+%04X) draws %+v outside its %d×%d cell", ch, ch, r, m.cellW, m.cellH)
				}
			}
		}
		// A part and its complement.
		for _, pair := range []string{"▀▄", "▌▐", "▘▟", "▝▙", "▖▜", "▗▛", "▚▞"} {
			area := 0
			var all []devRect
			for _, ch := range pair {
				rec, _ := drawFrame(m, nil, twin.Frame{Seq: 1, Text: string(ch), W: 1, H: 1})
				for _, r := range rec.deviceRects(t, 1) {
					area += (r.x1 - r.x0) * (r.y1 - r.y0)
					all = append(all, r)
				}
			}
			if area != m.cellW*m.cellH {
				t.Errorf("%s cover %d pixels of a %d×%d cell: %+v", pair, area, m.cellW, m.cellH, all)
			}
			for i, a := range all {
				for _, b := range all[i+1:] {
					if a.x0 < b.x1 && b.x0 < a.x1 && a.y0 < b.y1 && b.y0 < a.y1 {
						t.Errorf("%s overlap: %+v and %+v", pair, a, b)
					}
				}
			}
		}
		rec, _ := drawFrame(m, nil, twin.Frame{Seq: 1, Text: "█", W: 1, H: 1})
		if got := rec.deviceRects(t, 1); len(got) != 1 || got[0] != (devRect{0, 0, m.cellW, m.cellH}) {
			t.Errorf("the full block is %+v in a %d×%d cell", got, m.cellW, m.cellH)
		}
	}
}

// The table of arms against the characters' names, for one of each family and the
// mirror pairs: a slip in one of its four digits shows here.
func TestBoxArmsTable(t *testing.T) {
	for ch, arms := range boxArmsOracle {
		spec := boxArms[ch-0x2500]
		if spec == "" {
			t.Errorf("%c is not drawn here", ch)
			continue
		}
		for i, edge := range []byte("lrud") {
			if has := strings.IndexByte(arms, edge) >= 0; has != (spec[i] != armNone) {
				t.Errorf("%c: the table gives the %c arm %c, the name says %v", ch, edge, spec[i], has)
			}
		}
	}
	weights := map[rune]string{
		'┍': "0201", '┎': "0102", '┑': "2001", '┒': "1002", '┕': "0210", '┖': "0120", '┙': "2010", '┚': "1020",
		'┝': "0211", '┠': "0122", '┥': "2011", '┨': "1022", '┯': "2201", '┰': "1102", '┷': "2210", '┸': "1120",
		'┿': "2211", '╂': "1122", '╼': "1200", '╽': "0012", '╾': "2100", '╿': "0021",
		'┞': "0121", '┟': "0112", '┡': "0221", '┢': "0212", '┦': "1021", '┧': "1012", '┩': "2021", '┪': "2012",
		'┭': "2101", '┮': "1201", '┱': "2102", '┲': "1202", '┵': "2110", '┶': "1210", '┹': "2120", '┺': "1220",
		'┽': "2111", '┾': "1211", '╀': "1121", '╁': "1112", '╃': "2121", '╄': "1221", '╅': "2112", '╆': "1212",
		'╇': "2221", '╈': "2212", '╉': "2122", '╊': "1222",
	}
	for ch, want := range weights {
		if got := boxArms[ch-0x2500]; got != want {
			t.Errorf("%c (U+%04X): arms %q, want %q", ch, ch, got, want)
		}
	}
	for _, ch := range "┄┅┆┇┈┉┊┋╌╍╎╏╱╲╳╒╓╕╖╘╙╛╜╞╟╡╢╤╥╧╨╪╫" {
		if boxDrawn(ch) {
			t.Errorf("%c is drawn here, and should be left to its glyph", ch)
		}
	}
}

// Default, indexed and RGB colours, and Reverse and Faint, as the colours drawn.
func TestColours(t *testing.T) {
	for _, tc := range []struct {
		n    uint8
		want rgb
	}{
		{0, rgb{0x2e, 0x34, 0x36}}, {15, rgb{0xee, 0xee, 0xec}}, {16, rgb{0, 0, 0}}, {231, rgb{255, 255, 255}},
		{255, rgb{238, 238, 238}}, {232, rgb{8, 8, 8}}, {196, rgb{255, 0, 0}}, {21, rgb{0, 0, 255}}, {46, rgb{0, 255, 0}},
		{67, rgb{95, 135, 175}}, {244, rgb{128, 128, 128}},
	} {
		if got := indexed(tc.n); got != tc.want {
			t.Errorf("indexed colour %d is %v, want %v", tc.n, got, tc.want)
		}
	}
	red, blue := cellgrid.RGB(200, 10, 20), cellgrid.Indexed(21)
	for _, tc := range []struct {
		name   string
		style  cellgrid.Style
		fg, bg rgb
	}{
		{"default", cellgrid.Style{}, defaultFG, defaultBG},
		{"rgb on indexed", cellgrid.Style{FG: red, BG: blue}, rgb{200, 10, 20}, rgb{0, 0, 255}},
		{"indexed on default", cellgrid.Style{FG: cellgrid.Indexed(15)}, ansi16[15], defaultBG},
		{"reverse of defaults", cellgrid.Style{Attrs: cellgrid.Reverse}, defaultBG, defaultFG},
		{"reverse with a foreground", cellgrid.Style{FG: red, Attrs: cellgrid.Reverse}, defaultBG, rgb{200, 10, 20}},
		{"reverse with a background", cellgrid.Style{BG: blue, Attrs: cellgrid.Reverse}, rgb{0, 0, 255}, defaultFG},
		{"reverse with both", cellgrid.Style{FG: red, BG: blue, Attrs: cellgrid.Reverse}, rgb{0, 0, 255}, rgb{200, 10, 20}},
		{"faint", cellgrid.Style{FG: cellgrid.RGB(200, 100, 0), BG: cellgrid.RGB(0, 0, 0), Attrs: cellgrid.Faint}, rgb{100, 50, 0}, rgb{0, 0, 0}},
		{"faint and reverse", cellgrid.Style{FG: cellgrid.RGB(0, 0, 0), BG: cellgrid.RGB(200, 100, 0), Attrs: cellgrid.Faint | cellgrid.Reverse}, rgb{100, 50, 0}, rgb{0, 0, 0}},
	} {
		fg, bg := resolve(tc.style, defaultFG, defaultBG)
		if fg != tc.fg || bg != tc.bg {
			t.Errorf("%s: drawn %v on %v, want %v on %v", tc.name, fg, bg, tc.fg, tc.bg)
		}
	}
	// What reaches the canvas is opaque RGBA: white on colour 16, then the defaults
	// reversed. The backgrounds come sorted by colour.
	rec, _ := drawFrame(newMetrics(nil, 1), nil, twin.Frame{Seq: 1, Text: "\x1b[38;5;231;48;5;16mx\x1b[m\x1b[7my", W: 2, H: 1})
	if len(rec.rects) != 2 || rec.rects[0].c != gui.RGBA(0, 0, 0, 255) || rec.rects[1].c != gui.RGBA(defaultFG.r, defaultFG.g, defaultFG.b, 255) {
		t.Errorf("backgrounds %+v: want black, then the default foreground", rec.rects)
	}
	if len(rec.texts) != 2 || rec.texts[0].st.Color != gui.RGBA(255, 255, 255, 255) || rec.texts[1].st.Color != gui.RGBA(defaultBG.r, defaultBG.g, defaultBG.b, 255) {
		t.Errorf("texts %+v", rec.texts)
	}
}

// The attributes: bold and italic pick the typeface, faint dims, underlines of every
// style and the strikethrough are rectangles under the whole run (blanks and the second
// cell of a wide cluster included) in the underline's colour or the foreground, a
// concealed run and a Kitty placeholder draw no glyph, blink changes nothing, and text
// that is not UTF-8 is drawn as U+FFFD.
func TestAttributes(t *testing.T) {
	m := newMetrics(nil, 1)
	draw := func(text string, w int) *recorder {
		rec, _ := drawFrame(m, nil, twin.Frame{Seq: 1, Text: text, W: w, H: 1})
		return rec
	}
	for _, tc := range []struct {
		sgr  string
		face glyph.Typeface
	}{{"1", glyph.TypefaceBold}, {"3", glyph.TypefaceItalic}, {"1;3", glyph.TypefaceBoldItalic}, {"5", glyph.TypefaceRegular}, {"22", glyph.TypefaceRegular}} {
		rec := draw("\x1b["+tc.sgr+"mx", 1)
		if len(rec.texts) != 1 || rec.texts[0].st.Typeface != tc.face {
			t.Errorf("SGR %s: %+v, want typeface %v", tc.sgr, rec.texts, tc.face)
		}
	}
	if rec := draw("\x1b[2;38;2;200;100;0;48;2;0;0;0mx", 1); len(rec.texts) != 1 || rec.texts[0].st.Color != gui.RGB(100, 50, 0) {
		t.Errorf("faint: %+v", rec.texts)
	}
	if rec := draw("\x1b[8msecret", 6); len(rec.texts) != 0 || len(rec.rects) != 0 {
		t.Errorf("a concealed run draws %+v %+v", rec.texts, rec.rects)
	}
	// A cell's text is not UTF-8 only where a line ends in a sequence cut short, which
	// the grid joins to the cell before it (a byte that is no text at all it leaves out).
	if rec := draw("ab\xe4\xb8", 3); len(rec.texts) != 2 || rec.texts[1].text != "\uFFFD" || rec.texts[1].x != 8 {
		t.Errorf("text that is not UTF-8: %+v", rec.texts)
	}
	if rec := draw("\x1b[38;5;7m\U0010EEEE\u0305\u0305\x1b[m", 1); len(rec.texts) != 0 || len(rec.rects) != 0 {
		t.Errorf("a Kitty placeholder draws %+v %+v", rec.texts, rec.rects)
	}

	// "a 中" underlined: 4 cells, one line under all of them.
	for _, tc := range []struct {
		sgr   string
		rects int
	}{{"4", 1}, {"4:2", 2}, {"4:3", 0}, {"4:4", 0}, {"4:5", 0}, {"9", 1}} {
		rec := draw("\x1b["+tc.sgr+";58;2;1;2;3ma 中\x1b[m", 5)
		rects := rec.deviceRects(t, 1)
		if tc.rects != 0 && len(rects) != tc.rects {
			t.Errorf("SGR %s: %d rectangles, want %d: %+v", tc.sgr, len(rects), tc.rects, rects)
		}
		if len(rects) == 0 {
			t.Errorf("SGR %s draws no line", tc.sgr)
			continue
		}
		lo, hi := rects[0].x0, rects[0].x1
		want := gui.RGB(1, 2, 3)
		if tc.sgr == "9" {
			want = guiColor(defaultFG) // A strikethrough is in the text's colour
		}
		for i, r := range rects {
			lo, hi = min(lo, r.x0), max(hi, r.x1)
			if r.y0 < 0 || r.y1 > m.cellH || r.y1-r.y0 != m.lineT {
				t.Errorf("SGR %s: %+v is not a stroke inside the row", tc.sgr, r)
			}
			if rec.rects[i].c != want {
				t.Errorf("SGR %s: drawn in %v, want %v", tc.sgr, rec.rects[i].c, want)
			}
		}
		gap := 0 // A dotted or dashed line may end in a gap
		switch tc.sgr {
		case "4:4":
			gap = m.lineT
		case "4:5":
			gap = 2 * m.lineT
		}
		if lo != 0 || hi > 4*m.cellW || hi < 4*m.cellW-gap {
			t.Errorf("SGR %s: the line goes from %d to %d, want the run's 4 cells, 0 to %d", tc.sgr, lo, hi, 4*m.cellW)
		}
	}
	// Under blanks too, and from one run on to the next.
	if rects := draw("\x1b[4m  \x1b[1m  ", 4).deviceRects(t, 1); len(rects) != 2 || rects[0].x1 != rects[1].x0 && rects[1].x1 != rects[0].x0 {
		t.Errorf("an underline under blanks of two runs: %+v", rects)
	}
}

// busyFrame is a frame of w by h cells with many runs, borders and wide clusters: more
// work than a real frame of Twin's.
func busyFrame(w, h int) twin.Frame {
	var b strings.Builder
	words := []string{"main.go", "файл.txt", "中文目录", "שלום", "\uf07b docs", "README.md", "😀", "│", "──┼──"}
	for y := range h {
		col := 0
		for i := 0; col < w; i++ {
			word := words[(i+y)%len(words)]
			fmt.Fprintf(&b, "\x1b[%d;38;2;%d;%d;%d;48;2;%d;%d;%dm%s\x1b[m ", i%2, 100+i%100, 150+y%100, 200, (i*7)%60, (y*5)%60, 40+(i+y)%3*20, word)
			col += len([]rune(word)) + 2
		}
		b.WriteByte('\n')
	}
	return twin.Frame{Seq: 1, Text: b.String(), W: w, H: h}
}

// nullCanvas draws nothing: what is left is the renderer's own work.
type nullCanvas struct{}

func (nullCanvas) FilledRect(float32, float32, float32, float32, gui.Color)                     {}
func (nullCanvas) Arc(float32, float32, float32, float32, float32, float32, gui.Color, float32) {}
func (nullCanvas) Text(float32, float32, string, gui.TextStyle)                                 {}
func (nullCanvas) TextWidth(string, gui.TextStyle) float32                                      { return 0 }
func (nullCanvas) SetImageFilter(gui.ImageFilter)                                               {}
func (nullCanvas) ImageClipped(float32, float32, float32, float32, string, gui.Opt[float32], gui.Color, float32, float32, float32, float32) {
}

// allocsPerRun is testing.AllocsPerRun of f, the least of a few tries. It counts the
// allocations of the whole process, and a session that a test before closed may still have
// a command running that ends by itself a second or two later (the poll of the config
// file, a couple of hundred allocations): those are not f's. An allocation of f's own is
// there in every try.
func allocsPerRun(f func()) float64 {
	least := math.Inf(1)
	for range 5 {
		if least = min(least, testing.AllocsPerRun(20, f)); least == 0 {
			break
		}
	}
	return least
}

// Drawing a frame again, and parsing one of the same size again, allocates nothing: no
// list is made per frame, let alone per cell.
func TestDrawAllocatesNothing(t *testing.T) {
	r := &renderer{}
	r.setMetrics(newMetrics(nil, 1.5))
	f := busyFrame(200, 60)
	r.setFrame(f)
	r.draw(nullCanvas{})
	if n := allocsPerRun(func() { r.draw(nullCanvas{}) }); n != 0 {
		t.Errorf("drawing a 200×60 frame allocates %v times", n)
	}
	if n := allocsPerRun(func() {
		f.Seq++
		r.setFrame(f)
		r.draw(nullCanvas{})
	}); n != 0 {
		t.Errorf("parsing and drawing a 200×60 frame allocates %v times", n)
	}
}

// BenchmarkFrame200x60 is a frame's whole cost on the window's thread before go-gui's own
// work: parsing 200×60 busy cells and drawing them on go-gui's canvas, which tessellates
// the rectangles and keeps the texts.
func BenchmarkFrame200x60(b *testing.B) {
	r := &renderer{}
	r.setMetrics(newMetrics(nil, 1.5))
	f := busyFrame(200, 60)
	b.ReportAllocs()
	for b.Loop() {
		f.Seq++
		r.setFrame(f)
		r.draw(gui.NewDrawContext(2000, 1200, nil))
	}
}

// fixedMeasurer is a text measurer that knows a few widths by heart: a font of the
// test's own, the same on every machine. Anything else is as wide as "M".
type fixedMeasurer struct{ widths map[string]float32 }

func (fm fixedMeasurer) TextWidth(text string, st gui.TextStyle) float32 {
	if w, ok := fm.widths[text]; ok {
		return w * st.Size / fontSize // A glyph drawn smaller is narrower
	}
	return 8.4
}
func (fixedMeasurer) TextHeight(string, gui.TextStyle) float32 { return 16.8 }
func (fixedMeasurer) FontHeight(gui.TextStyle) float32         { return 16.8 }
func (fixedMeasurer) FontAscent(gui.TextStyle) float32         { return 13 }
func (fixedMeasurer) LayoutText(string, gui.TextStyle, float32) (glyph.Layout, error) {
	return glyph.Layout{}, nil
}

// A cluster wider than its cells is drawn smaller, by as much as it takes to fit, with
// its baseline where the row's is; one that fits is drawn at the font's size, a glyph of
// the font itself always (its advance is the cell before rounding, so it may measure a
// little more than the cell), and an ASCII character is not even measured. With a
// measurer of the test's own: what a machine's fonts measure is not the test's to say.
func TestClustersAreFittedToTheirCells(t *testing.T) {
	fm := fixedMeasurer{widths: map[string]float32{
		"é": 8.4,  // The font's own glyph: the cell is 8 pixels, and it is left alone
		"Ω": 12.6, // Half as wide again as a cell
		"中": 16.8, // Two cells exactly
		"文": 25.2, // Half as wide again as two cells
		"😀": 21,   // A quarter more than two cells
		"x": 100,  // ASCII: never asked about
	}}
	// The cell is measured in a font whose ASCII is all of one width, a monospace one; the
	// frame is then drawn with a measurer that would call "x" far too wide, were it asked.
	m := newMetrics(fixedMeasurer{}, 1)
	if !m.measured || !m.mono || m.cellW != 8 || m.cellH != 17 || m.advance != 8.4 {
		t.Fatalf("metrics %+v", m)
	}
	rec, _ := drawFrame(m, fm, twin.Frame{Seq: 1, Text: "éΩ中文😀x", W: 10, H: 1})
	for i, want := range []struct {
		text  string
		col   int
		cells float32
		k     float32 // The part of the font's size it is drawn at
	}{{"é", 0, 1, 1}, {"Ω", 1, 1, 8.4 / 12.6}, {"中", 2, 2, 1}, {"文", 4, 2, 16.8 / 25.2}, {"😀", 6, 2, 16.8 / 21}, {"x", 8, 1, 1}} {
		got := rec.texts[i]
		if got.text != want.text || got.x != float32(want.col*m.cellW) {
			t.Errorf("cluster %d is %q at %v, want %q at column %d", i, got.text, got.x, want.text, want.col)
		}
		if size := fontSize * want.k; math.Abs(float64(got.st.Size-size)) > 1e-3 {
			t.Errorf("%q is drawn at size %v, want %v", want.text, got.st.Size, size)
		}
		if y := m.ascent * (1 - want.k); math.Abs(float64(got.y-y)) > 1e-3 {
			t.Errorf("%q is drawn %v below the row's top, want %v: its baseline moved", want.text, got.y, y)
		}
		if w := fm.TextWidth(want.text, got.st); want.text != "x" && w > want.cells*m.advance+1e-3 {
			t.Errorf("%q is %v wide as drawn, in %v cells of %v", want.text, w, want.cells, m.advance)
		}
	}
}
