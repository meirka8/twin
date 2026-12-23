package host

import (
	"cmp"
	"math"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/go-gui-org/go-glyph"
	"github.com/go-gui-org/go-gui/gui"

	"github.com/meirka8/twin/internal/cellgrid"
	"github.com/meirka8/twin/internal/twin"
)

// The rules of drawing a frame:
//
//   - A frame is parsed into the grid only when its Seq is not the one parsed (setFrame),
//     and drawn only when go-gui asks (app.onDraw: the frame, the canvas's size or the
//     scale changed). Both are counted, for the test that nothing is done twice.
//   - Everything is placed by the cell, column × cell width and row × cell height in
//     whole device pixels: a run's background is one rectangle on cell edges, and each
//     cluster is drawn alone at its cell's corner. A font's advance never moves anything,
//     so a column is straight whatever the script, and since a cluster is drawn by itself
//     no bidi reordering crosses cells.
//   - A cluster is fitted to its 1 or 2 cells: the cell is declared to go-glyph, which
//     sizes ideographs to two cells and scales a colour emoji into its box, and a cluster
//     that still measures wider than its cells is drawn smaller (fitScale). A canvas has
//     no clip for one text, so fitting is the only bound.
//   - Order: backgrounds, then the marks (box drawing, block elements, underlines,
//     strikethroughs), then text. Rectangles of one colour are given to the canvas
//     together, so that it makes one batch of them: the order within a layer is free,
//     since its rectangles do not overlap.
//   - A Kitty placeholder cell is not text: it is left blank in this step. A concealed
//     run is drawn as its background only. Blink is ignored.
//   - Nothing is allocated per cell: the lists are kept between frames, and the grid is
//     parsed into the one before.

// canvas is what a frame is drawn on, in logical pixels: go-gui's *gui.DrawContext, or a
// test's recorder.
type canvas interface {
	FilledRect(x, y, w, h float32, c gui.Color)
	Arc(cx, cy, rx, ry, start, sweep float32, c gui.Color, width float32)
	Text(x, y float32, text string, style gui.TextStyle)
	TextWidth(text string, style gui.TextStyle) float32
}

// fill is a rectangle of one colour, in device pixels.
type fill struct {
	x0, y0, x1, y1 int32
	c              rgb
}

// arc is a quarter circle of a rounded corner, in device pixels; its sweep is a quarter
// turn.
type arc struct {
	cx, cy, r, start, width float32
	c                       rgb
}

// fitKey names a cluster as it is measured.
type fitKey struct {
	text     string
	typeface glyph.Typeface
	cells    uint8
}

// fitCacheMax bounds the clusters whose fit is remembered.
const fitCacheMax = 4096

// renderer draws frames. It belongs to the window's thread.
type renderer struct {
	m         metrics
	grid      cellgrid.Grid
	seq       uint64 // The frame the grid holds
	parsed    bool
	fills     []fill // Backgrounds, then (reused) the marks
	arcs      []arc
	fit       map[fitKey]float32 // How much smaller a cluster is drawn, 1 for most
	parses    int                // Frames parsed
	draws     int                // Frames drawn
	skipped   int                // Grid.Skipped of the last frame parsed: what it held that is not drawn
	truncated bool               // Grid.Truncated of it: its last rows were not read
}

// setMetrics makes m the sizes to draw by; it reports whether they changed.
func (r *renderer) setMetrics(m metrics) bool {
	if m == r.m {
		return false
	}
	r.m = m
	clear(r.fit)
	return true
}

// setFrame makes f the frame drawn, parsing it unless it is the one already parsed.
func (r *renderer) setFrame(f twin.Frame) {
	if r.parsed && f.Seq == r.seq {
		return
	}
	cellgrid.ParseInto(&r.grid, f.Text, f.W, f.H)
	r.seq, r.parsed, r.skipped, r.truncated = f.Seq, true, r.grid.Skipped, r.grid.Truncated
	r.parses++
}

// draw draws the grid on c.
func (r *renderer) draw(c canvas) {
	r.draws++
	g := &r.grid
	// Backgrounds. The window's own background is under everything already.
	r.fills, r.arcs = r.fills[:0], r.arcs[:0]
	for y := range g.Height() {
		for run := range g.Runs(y) {
			if _, bg := resolve(run.Style); bg != defaultBG {
				r.mark(run.X*r.m.cellW, y*r.m.cellH, (run.X+len(run.Cells))*r.m.cellW, (y+1)*r.m.cellH, bg)
			}
		}
	}
	r.flush(c)
	// Marks.
	for y := range g.Height() {
		for run := range g.Runs(y) {
			r.marks(run, y)
		}
	}
	r.flush(c)
	for i := range r.arcs {
		a := &r.arcs[i]
		rad := a.r / r.m.scale
		c.Arc(a.cx/r.m.scale, a.cy/r.m.scale, rad, rad, a.start, math.Pi/2, guiColor(a.c), a.width/r.m.scale)
	}
	// Text.
	for y := range g.Height() {
		for run := range g.Runs(y) {
			r.text(c, run, y)
		}
	}
}

// mark adds a rectangle, in device pixels; an empty one is left out.
func (r *renderer) mark(x0, y0, x1, y1 int, c rgb) {
	if x1 <= x0 || y1 <= y0 {
		return
	}
	r.fills = append(r.fills, fill{int32(x0), int32(y0), int32(x1), int32(y1), c})
}

// flush draws the rectangles gathered, those of one colour one after another, and empties
// the list.
func (r *renderer) flush(c canvas) {
	slices.SortFunc(r.fills, func(a, b fill) int {
		return cmp.Or(cmp.Compare(a.c.r, b.c.r), cmp.Compare(a.c.g, b.c.g), cmp.Compare(a.c.b, b.c.b),
			cmp.Compare(a.y0, b.y0), cmp.Compare(a.x0, b.x0))
	})
	for i := range r.fills {
		f := &r.fills[i]
		c.FilledRect(r.m.px(int(f.x0)), r.m.px(int(f.y0)), r.m.px(int(f.x1-f.x0)), r.m.px(int(f.y1-f.y0)), guiColor(f.c))
	}
	r.fills = r.fills[:0]
}

// drawnAsBox reports whether cell is a box-drawing character or block element drawn as
// rectangles, and which.
func drawnAsBox(cell *cellgrid.Cell) (rune, bool) {
	if cell.Width != 1 || len(cell.Text) != 3 { // All of them are three bytes of UTF-8
		return 0, false
	}
	ch, size := utf8.DecodeRuneInString(cell.Text)
	return ch, size == 3 && boxDrawn(ch)
}

// marks gathers what a run draws that is not a glyph: its box-drawing characters and
// block elements, and its underline and strikethrough, which go on under the cells a wide
// cluster covers and under blanks.
func (r *renderer) marks(run cellgrid.Run, y int) {
	if run.Placeholder || run.Style.Attrs.Has(cellgrid.Conceal) {
		return
	}
	fg, bg := resolve(run.Style)
	top := y * r.m.cellH
	for i := range run.Cells {
		if ch, ok := drawnAsBox(&run.Cells[i]); ok {
			r.drawBox((run.X+i)*r.m.cellW, top, ch, fg, bg)
		}
	}
	x0, x1 := run.X*r.m.cellW, (run.X+len(run.Cells))*r.m.cellW
	t := r.m.lineT
	if ul := run.Style.Attrs.Underline(); ul != cellgrid.UnderlineNone {
		c := fg
		if run.Style.UL != cellgrid.Default {
			c = colorOf(run.Style.UL, fg)
		}
		r.underline(ul, x0, x1, top+r.m.underlineY, c)
	}
	if run.Style.Attrs.Has(cellgrid.Strikethrough) {
		r.mark(x0, top+r.m.strikeY, x1, top+r.m.strikeY+t, fg)
	}
}

// underline draws an underline of the given style from x0 to x1 with its top at y. The
// patterns start from the window's left edge, so they go on from one run to the next.
func (r *renderer) underline(style cellgrid.UnderlineStyle, x0, x1, y int, c rgb) {
	t := r.m.lineT
	pattern := func(on, period, y int) {
		for x := x0 - x0%period; x < x1; x += period {
			r.mark(max(x, x0), y, min(x+on, x1), y+t, c)
		}
	}
	switch style {
	case cellgrid.UnderlineDouble:
		// Two strokes a stroke apart, moved up when the cell's bottom is too near.
		y = min(y, (y-r.m.underlineY)+r.m.cellH-3*t)
		r.mark(x0, y, x1, y+t, c)
		r.mark(x0, y+2*t, x1, y+3*t, c)
	case cellgrid.UnderlineCurly:
		// A square wave, as rectangles: up for two strokes' width, down for two.
		y = min(y, (y-r.m.underlineY)+r.m.cellH-2*t)
		for x := x0 - x0%(4*t); x < x1; x += 4 * t {
			r.mark(max(x, x0), y, min(x+2*t, x1), y+t, c)
			r.mark(max(x+2*t, x0), y+t, min(x+4*t, x1), y+2*t, c)
		}
	case cellgrid.UnderlineDotted:
		pattern(t, 2*t, y)
	case cellgrid.UnderlineDashed:
		pattern(3*t, 5*t, y)
	default:
		r.mark(x0, y, x1, y+t, c)
	}
}

// text draws the clusters of a run, each at its own cell.
func (r *renderer) text(c canvas, run cellgrid.Run, y int) {
	if run.Placeholder || run.Style.Attrs.Has(cellgrid.Conceal) {
		return
	}
	var st gui.TextStyle
	styled := false
	top := r.m.px(y * r.m.cellH)
	for i := range run.Cells {
		cell := &run.Cells[i]
		text := cell.Text
		if cell.Width == 0 || text == "" || text == " " {
			continue
		}
		if _, ok := drawnAsBox(cell); ok {
			continue
		}
		if !styled { // Most runs are blank: the style is made for the first cluster
			st, styled = r.textStyle(run.Style), true
		}
		if !utf8.ValidString(text) {
			text = "\uFFFD"
		}
		x := r.m.px((run.X + i) * r.m.cellW)
		if len(text) == 1 { // ASCII: one glyph of the font, as wide as the cell
			c.Text(x, top, text, st)
			continue
		}
		cs := st
		cs.EmojiBoxWidth = r.m.px(int(cell.Width) * r.m.cellW)
		dy := float32(0)
		if k := r.fitScale(c, text, cs, cell.Width); k < 1 {
			cs.Size *= k
			dy = r.m.ascent * (1 - k) // The baseline stays where it is
		}
		c.Text(x, top+dy, text, cs)
	}
}

// textStyle is the style of a run's text.
func (r *renderer) textStyle(s cellgrid.Style) gui.TextStyle {
	fg, _ := resolve(s)
	st := baseStyle()
	st.Color = guiColor(fg)
	// The cell, for go-glyph: its own box-drawing glyphs (the ones not drawn here) fill
	// it, and a font of ideographs is sized to two cells.
	st.CellWidth, st.CellHeight = r.m.px(r.m.cellW), r.m.px(r.m.cellH)
	bold, italic := s.Attrs.Has(cellgrid.Bold), s.Attrs.Has(cellgrid.Italic)
	switch {
	case bold && italic:
		st.Typeface = glyph.TypefaceBoldItalic
	case bold:
		st.Typeface = glyph.TypefaceBold
	case italic:
		st.Typeface = glyph.TypefaceItalic
	}
	return st
}

// fitScale is how much smaller than the font's size text is drawn to fit its cells: 1
// when it fits. A cluster fits when it is no wider than its cells, or than they are in
// the font's own advance: the cell is that advance rounded to whole pixels, so a glyph
// of the font itself must never count as too wide.
func (r *renderer) fitScale(c canvas, text string, st gui.TextStyle, cells uint8) float32 {
	key := fitKey{text: text, typeface: st.Typeface, cells: cells}
	if k, ok := r.fit[key]; ok {
		return k
	}
	k := float32(1)
	room := float32(cells) * max(r.m.advance, r.m.px(r.m.cellW))
	if w := c.TextWidth(text, st); w > room+0.5 {
		k = room / w
	}
	if r.fit == nil || len(r.fit) >= fitCacheMax {
		r.fit = make(map[fitKey]float32)
	}
	key.text = strings.Clone(text) // The frame's text must not be kept alive by its clusters
	r.fit[key] = k
	return k
}
