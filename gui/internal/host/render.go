package host

import (
	"cmp"
	"fmt"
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
//     no font engine reorders anything across cells.
//   - Right-to-left text is put into the order it is seen in before anything is drawn,
//     once a frame parsed, when the frame's look asks for it (twin.Look.Bidi, [gui]
//     bidi): cellgrid.Grid.ToVisual moves the cells within the texts Twin marked in the
//     frame, and within the words of what it did not (cellgrid's bidi.go has the rules).
//     Nothing below knows of it: a cell is drawn at its column, with its style. A frame
//     with no look (a test's) is drawn in the order it is written in. Arabic letters are
//     not joined: each cluster is drawn alone, in the form it has by itself.
//   - No cell is asked where it came from. A click's cell is given to Twin as it is: Twin
//     marks no text across two things a click tells apart, and unmarked text moves only
//     within a word or a phrase, so the cell under the pointer is always a part of what
//     Twin takes it for (twin's TestBidiFieldsAreOneHit).
//   - A cluster is fitted to its 1 or 2 cells: the cell is declared to go-glyph, which
//     sizes ideographs to two cells and scales a colour emoji into its box, and a cluster
//     that still measures wider than its cells is drawn smaller (place). A canvas has
//     no clip for one text, so fitting is the only bound. A cluster the main font lacks
//     is drawn in the first fallback family that has it (fonts.go), at the same cell,
//     its baseline on the row's. An ASCII character of a monospace font is its cell
//     already and is not fitted; in a font whose letters differ in width ([gui] font
//     may name one) it is fitted like any other cluster.
//   - A cell with no colour of its own is drawn in the window's own colours, which are
//     the frame's (twin.Look: the theme's text and background), so a frame is never
//     drawn in another frame's colours.
//   - Order: pictures, then backgrounds, then the marks (box drawing, block elements,
//     underlines, strikethroughs), then text. Rectangles of one colour are given to the
//     canvas together, so that it makes one batch of them: the order within a layer is
//     free, since its rectangles do not overlap.
//   - A Kitty placeholder cell is not text: it shows its part of a picture (pictures.go
//     has what a picture is). The cells of a row that name one image and go on from one
//     another are a stretch, and stretches of the same columns in rows that follow one
//     another are a tile: a picture all in view is one tile, one under a dialog a few.
//     The picture is fitted into its grid of cells as a terminal fits it, its shape kept
//     and centred, to whole device pixels (fitPicture; Twin sends it at the pixels of the
//     cells it laid out, so it is then drawn pixel for pixel), and each tile draws it at
//     that one place, clipped to the tile's cells: one texture, a draw a tile. go-gui
//     draws a canvas's images under everything else of it, whatever the order of the
//     calls, so no background is drawn over a picture: a tile's own background is drawn
//     only beside the picture, where its grid is larger than it. A picture is smoothed
//     where it is not drawn pixel for pixel, as a terminal smooths it, but for a tiny one
//     enlarged a lot (an icon, pixel art), whose pixels are drawn as they are
//     (pictureFilter).
//   - A placeholder that names no picture held (not sent yet, deleted, refused, a cell
//     outside its grid, or not as Twin writes one) is blank: its background, never a
//     glyph and never another picture. A concealed run is drawn as its background only,
//     placeholders too. Blink is ignored.
//   - Nothing is allocated per cell: the lists are kept between frames, and the grid is
//     parsed into the one before.

// canvas is what a frame is drawn on, in logical pixels: go-gui's *gui.DrawContext, or a
// test's recorder.
type canvas interface {
	FilledRect(x, y, w, h float32, c gui.Color)
	Arc(cx, cy, rx, ry, start, sweep float32, c gui.Color, width float32)
	Text(x, y float32, text string, style gui.TextStyle)
	TextWidth(text string, style gui.TextStyle) float32
	// SetImageFilter sets how the images drawn after it are sampled, and ImageClipped
	// draws the image src over the rectangle x, y, w, h, only where the clip rectangle is.
	SetImageFilter(f gui.ImageFilter)
	ImageClipped(x, y, w, h float32, src string, bgOpacity gui.Opt[float32], bgColor gui.Color, clipX, clipY, clipW, clipH float32)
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

// tile is a rectangle of cells that show one picture, whole or in part: see the rules.
type tile struct {
	pic            picture
	id             uint32
	ox, oy         int // The cell where the picture's grid starts: off the screen when its first cells are
	x0, y0, x1, y1 int // The cells, x1 and y1 not among them
	bg             rgb // Their background, drawn beside the picture
}

// String is the tile without its picture's pixels, for a message.
func (t tile) String() string {
	return fmt.Sprintf("{image %#x %v, its grid from cell %d,%d, cells %d,%d to %d,%d}", t.id, t.pic, t.ox, t.oy, t.x0, t.y0, t.x1, t.y1)
}

// fitKey names a cluster as it is measured.
type fitKey struct {
	text     string
	typeface glyph.Typeface
	cells    uint8
}

// placing is how a cluster is drawn in its cells: the family, "" for the main font's;
// how much smaller than the font's size, 1 for most; and how far below its row's top,
// which keeps its baseline on the row's. text is the cluster, in memory of its own.
type placing struct {
	text   string
	family string
	k, dy  float32
}

// fitCacheMax bounds the clusters whose placing is remembered: past it, the ones the
// frames drawn since did not use are forgotten, between two frames and never inside one
// (renderer.draw). What is kept is at most it and a frame's cells, twice.
const fitCacheMax = 4096

// renderer draws frames. It belongs to the window's thread.
type renderer struct {
	m         metrics
	grid      cellgrid.Grid
	bidi      cellgrid.Bidi // The memory right-to-left text is put into visual order in
	seq       uint64        // The frame the grid holds
	parsed    bool
	fg, bg    rgb    // The window's own colours under that frame: the theme's (palette.go)
	faces     *faces // Chooses the family of a cluster the main font lacks; nil leaves it to go-glyph
	fills     []fill // Backgrounds, then (reused) the marks
	arcs      []arc
	pics      *pictures          // The pictures Twin sent; nil draws none
	tiles     []tile             // The pictures of the frame drawn last, and where
	lastID    uint32             // The image looked up last while drawing, 0 for none
	lastPic   picture            // Its picture
	lastHeld  bool               // It is held
	fit       map[fitKey]placing // How each cluster seen is drawn
	fitOld    map[fitKey]placing // Those of before fit was last emptied: a cluster found here is not measured again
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
	clear(r.fitOld)
	return true
}

// setFaces makes f what chooses the family of a cluster the main font lacks.
func (r *renderer) setFaces(f *faces) {
	r.faces = f
	clear(r.fit)
	clear(r.fitOld)
}

// setFrame makes f the frame drawn, parsing it unless it is the one already parsed. The
// window's own colours are the frame's: what its cells were rendered for. Its
// right-to-left text is put into visual order when its look says so.
func (r *renderer) setFrame(f twin.Frame) {
	if r.parsed && f.Seq == r.seq {
		return
	}
	r.fg, r.bg = windowColors(f.Look)
	cellgrid.ParseInto(&r.grid, f.Text, f.W, f.H)
	if f.Look != nil && f.Look.Bidi {
		r.grid.ToVisual(&r.bidi)
	}
	r.seq, r.parsed, r.skipped, r.truncated = f.Seq, true, r.grid.Skipped, r.grid.Truncated
	r.parses++
}

// draw draws the grid on c.
func (r *renderer) draw(c canvas) {
	r.draws++
	g := &r.grid
	// The placings are thinned here, between frames, and never while one is drawn: a
	// frame with more clusters than the bound would otherwise measure them all again at
	// every draw, and measuring is what costs. Those of before become the old ones, which
	// place takes back as the frame asks for them; the ones before that are gone.
	if len(r.fit) >= fitCacheMax {
		r.fit, r.fitOld = r.fitOld, r.fit
		clear(r.fit)
	}
	// Backgrounds, and the pictures, which go-gui draws under them. The window's own
	// background is under everything already: the window is cleared with it (app.onDraw).
	r.fills, r.arcs, r.tiles, r.lastID = r.fills[:0], r.arcs[:0], r.tiles[:0], 0
	if !r.parsed { // No frame was ever set: the colours of a window without one
		r.fg, r.bg = windowColors(nil)
	}
	for y := range g.Height() {
		for run := range g.Runs(y) {
			_, bg := r.resolve(run.Style)
			switch {
			case run.Placeholder && !run.Style.Attrs.Has(cellgrid.Conceal):
				r.placeholders(run, y, bg)
			case bg != r.bg:
				r.mark(run.X*r.m.cellW, y*r.m.cellH, (run.X+len(run.Cells))*r.m.cellW, (y+1)*r.m.cellH, bg)
			}
		}
	}
	r.pictures(c)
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

// placed is what a cell shows of a picture: the image it names, held, and the row and
// column of the image's grid that are this cell's. ok is false for a cell that shows none.
func (r *renderer) placed(cell *cellgrid.Cell) (id uint32, row, col int, pic picture, ok bool) {
	id, row, col, ok = cell.Placement()
	if !ok {
		return 0, 0, 0, picture{}, false
	}
	if id != r.lastID { // A run's cells name one image: one lookup a run, at most
		r.lastID = id
		r.lastPic, r.lastHeld = r.pics.get(id)
	}
	if !r.lastHeld || row >= r.lastPic.rows || col >= r.lastPic.cols {
		return 0, 0, 0, picture{}, false
	}
	return id, row, col, r.lastPic, true
}

// placeholders takes a run of placeholder cells of row y apart into its stretches: those
// that show a picture join the tiles, the others are blank, their background bg.
func (r *renderer) placeholders(run cellgrid.Run, y int, bg rgb) {
	for i := 0; i < len(run.Cells); {
		id, row, col, pic, ok := r.placed(&run.Cells[i])
		j := i + 1
		for ; j < len(run.Cells); j++ {
			id2, row2, col2, _, ok2 := r.placed(&run.Cells[j])
			if ok2 != ok || ok && (id2 != id || row2 != row || col2 != col+j-i) {
				break
			}
		}
		x0, x1 := run.X+i, run.X+j
		switch {
		case ok:
			r.tile(tile{pic: pic, id: id, ox: x0 - col, oy: y - row, x0: x0, y0: y, x1: x1, y1: y + 1, bg: bg})
		case bg != r.bg:
			r.mark(x0*r.m.cellW, y*r.m.cellH, x1*r.m.cellW, (y+1)*r.m.cellH, bg)
		}
		i = j
	}
}

// tile adds a stretch of one row to the tiles: to the tile right above it of the same
// picture, place, columns and background, or as a new one.
func (r *renderer) tile(t tile) {
	for i := len(r.tiles) - 1; i >= 0; i-- {
		if up := &r.tiles[i]; up.y1 == t.y0 && up.id == t.id && up.ox == t.ox && up.oy == t.oy && up.x0 == t.x0 && up.x1 == t.x1 && up.bg == t.bg && up.pic.key == t.pic.key {
			up.y1 = t.y1
			return
		}
	}
	r.tiles = append(r.tiles, t)
}

// clipInset is how far inside its cells' edges a picture's clip is given, in device
// pixels: go-gui's backends round a clip outwards to whole pixels, and at a fractional
// scale an edge on a pixel's edge comes back a hair to either side of it, which would
// let a column of the picture out over the cell beside it.
const clipInset = 0.25

// fitPicture is the size a picture of pw×ph pixels is shown at in a box of bw×bh: the
// largest that fits with its shape kept, as a terminal fits an image to its cells.
func fitPicture(pw, ph, bw, bh int) (w, h int) {
	if pw <= 0 || ph <= 0 || bw <= 0 || bh <= 0 {
		return 0, 0
	}
	if int64(pw)*int64(bh) <= int64(ph)*int64(bw) { // Its height fills the box
		return int(min(max((int64(pw)*int64(bh)+int64(ph)/2)/int64(ph), 1), int64(bw))), bh
	}
	return bw, int(min(max((int64(ph)*int64(bw)+int64(pw)/2)/int64(pw), 1), int64(bh)))
}

// tinySide is the longest side of a picture that is tiny, in pixels, and tinyEnlarged how
// many times larger one is drawn for its pixels to be drawn as they are.
const (
	tinySide     = 128
	tinyEnlarged = 4
)

// pictureFilter is how a picture of pw×ph pixels drawn w pixels wide is sampled:
// smoothed, as a terminal draws it, but for a tiny picture (an icon, pixel art) enlarged
// tinyEnlarged times or more, which is drawn with its pixels as they are.
func pictureFilter(pw, ph, w int) gui.ImageFilter {
	if max(pw, ph) <= tinySide && w >= tinyEnlarged*pw {
		return gui.ImageFilterNearest
	}
	return gui.ImageFilterLinear
}

// pictures draws the tiles: each its picture, where the picture is within the tile's
// cells, and its background where the picture is not.
func (r *renderer) pictures(c canvas) {
	m := r.m
	for i := range r.tiles {
		t := &r.tiles[i]
		bw, bh := t.pic.cols*m.cellW, t.pic.rows*m.cellH
		w, h := fitPicture(t.pic.w, t.pic.h, bw, bh)
		// The picture, centred in its grid, and the tile's cells, in device pixels.
		px0, py0 := t.ox*m.cellW+(bw-w)/2, t.oy*m.cellH+(bh-h)/2
		px1, py1 := px0+w, py0+h
		x0, y0, x1, y1 := t.x0*m.cellW, t.y0*m.cellH, t.x1*m.cellW, t.y1*m.cellH
		if t.bg != r.bg {
			r.mark(x0, y0, x1, min(y1, py0), t.bg)                     // Above the picture
			r.mark(x0, max(y0, py1), x1, y1, t.bg)                     // Below it
			r.mark(x0, max(y0, py0), min(x1, px0), min(y1, py1), t.bg) // Left of it
			r.mark(max(x0, px1), max(y0, py0), x1, min(y1, py1), t.bg) // Right of it
		}
		x0, y0, x1, y1 = max(x0, px0), max(y0, py0), min(x1, px1), min(y1, py1)
		if x1 <= x0 || y1 <= y0 {
			continue
		}
		c.SetImageFilter(pictureFilter(t.pic.w, t.pic.h, w))
		c.ImageClipped(m.px(px0), m.px(py0), m.px(w), m.px(h), t.pic.src, gui.Opt[float32]{}, gui.Color{},
			(float32(x0)+clipInset)/m.scale, (float32(y0)+clipInset)/m.scale,
			(float32(x1-x0)-2*clipInset)/m.scale, (float32(y1-y0)-2*clipInset)/m.scale)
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
	fg, bg := r.resolve(run.Style)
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
		if len(text) == 1 && r.m.mono { // ASCII in a monospace font: one glyph of it, as wide as the cell
			c.Text(x, top, text, st)
			continue
		}
		cs := st
		cs.EmojiBoxWidth = r.m.px(int(cell.Width) * r.m.cellW)
		p := r.place(c, text, cs, cell.Width)
		if p.family != "" {
			cs.Family = p.family
		}
		cs.Size *= p.k
		c.Text(x, top+p.dy, text, cs)
	}
}

// textStyle is the style of a run's text.
func (r *renderer) textStyle(s cellgrid.Style) gui.TextStyle {
	fg, _ := r.resolve(s)
	st := r.m.font.style()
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

// resolve gives the colours a style is drawn with in this window (palette.go).
func (r *renderer) resolve(s cellgrid.Style) (fg, bg rgb) { return resolve(s, r.fg, r.bg) }

// place is how text is drawn in its cells: in which family, when the main font lacks it
// and a fallback family has it (fonts.go); how much smaller than the font's size, to fit;
// and how far down, so that its baseline is the row's whatever the family's ascent and
// the size. A cluster fits when it is no wider than its cells, or than they are in the
// font's own advance: the cell is that advance rounded to whole pixels, so a glyph of
// the font itself must never count as too wide. It is worked out once a cluster, and
// remembered (see fitCacheMax).
func (r *renderer) place(c canvas, text string, st gui.TextStyle, cells uint8) placing {
	key := fitKey{text: text, typeface: st.Typeface, cells: cells}
	if p, ok := r.fit[key]; ok {
		return p
	}
	if r.fit == nil {
		r.fit = make(map[fitKey]placing)
	}
	if p, ok := r.fitOld[key]; ok { // Known from before the placings were thinned
		key.text = p.text
		r.fit[key] = p
		return p
	}
	p := placing{k: 1}
	ascent := r.m.ascent
	if family, asc := r.faces.family(text, cells > 1); family != "" {
		p.family, st.Family = family, family
		if asc > 0 {
			ascent = asc
		}
	}
	room := float32(cells) * max(r.m.advance, r.m.px(r.m.cellW))
	if w := c.TextWidth(text, st); w > room+0.5 {
		p.k = room / w
	}
	p.dy = r.m.ascent - ascent*p.k // The baseline stays where the row's is
	p.text = strings.Clone(text)   // The frame's text must not be kept alive by its clusters
	key.text = p.text
	r.fit[key] = p
	return p
}
