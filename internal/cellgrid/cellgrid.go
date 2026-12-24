// Package cellgrid turns a rendered terminal frame, lines of text with SGR escape
// sequences as Twin's render gives them to the terminal, into a grid of styled cells, for
// a host that draws each cell itself at its column and row.
//
// Rules:
//
//   - One cell per column. A grapheme cluster is one cell holding its text, with the Width
//     it takes; the columns after the first of a wide cluster are continuation cells
//     (Width 0, no text, the cluster's style). So a row is always as many cells as the grid
//     is wide, row[x] is column x, and the Widths of a row sum to the grid's.
//   - Clusters and widths are the ones lipgloss laid the frame out with: ansi.StringWidth,
//     which is grapheme mode (ansi.FirstGraphemeCluster with ansi.GraphemeWidth), read
//     through the same state table (ansi/parser), line by line as lipgloss measures: a
//     line feed byte ends a line wherever it stands, an escape sequence under way with
//     it, and only the style goes on to the next line. So every row takes the columns
//     ansi.StringWidth gives its line, whatever the line holds, and a column never
//     shifts. (For a line that ends in a UTF-8 sequence cut short, that function takes
//     the bytes left as one cluster; so does the grid, and that cell's text is not
//     UTF-8.)
//   - A cluster of no width (a combining mark after an escape sequence, a zero-width space)
//     joins the cell before it on its row, while that keeps the cell's text within 256
//     bytes; past that, or with no cell before it, it is left out and counted.
//   - A row shorter than W ends in blank cells of the default style, and so do the rows a
//     short frame leaves; what is past the width or the height is cut, a wide cluster
//     that does not fit whole included, and with it the rest of its line: the column it
//     leaves is a space in its style.
//   - Only SGR changes anything a cell shows. Every other escape sequence, a control
//     character other than the line feed, a byte that is no text and an SGR parameter the
//     grid has no field for are left out and counted in Grid.Skipped: a frame that is all
//     drawn has 0. The one other sequence read is SDS, which marks a piece of a row as a
//     text of one direction (Grid.Fields): it changes no cell and is not counted, and the
//     cells stay in the frame's order until ToVisual is asked for (bidi.go).
//   - Colours are kept as written: Default, one of the 256 indexed colours, or RGB. The
//     host decides what Default is. Reverse and Faint are attributes, never worked into the
//     colours: with a default colour swapped, only the host knows the result
//     (Style.Resolve does it once it does).
//   - A Kitty graphics placeholder (U+10EEEE with its diacritics) is one cell of Width 1
//     with Placeholder set: its text and foreground colour are data, not a glyph.
//     Cell.Placement reads them, with the table the frame was written with
//     (kitty.Diacritic), and only as Twin writes them on true colour: any other
//     placeholder names no picture.
//   - Parse never panics, whatever the frame and the size. The cells are at most MaxCells,
//     the bytes read at most a multiple of them (Grid.Truncated says the rows needed
//     more), and the work is linear in those bytes.
package cellgrid

import (
	"iter"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"
)

// Color is a colour as an SGR sequence names it: the terminal's default, one of the 256
// indexed colours (0 to 7 the ANSI colours, 8 to 15 the bright ones), or RGB. It is
// comparable, and its zero value is Default. The short codes and the long ones give one
// colour: 34 and 38;5;4 are both Indexed(4).
type Color uint32

// Default is the terminal's default foreground, background or underline colour: the host
// has its own.
const Default Color = 0

// ColorKind tells the three kinds of Color apart.
type ColorKind uint8

// The kinds of Color.
const (
	ColorDefault ColorKind = iota
	ColorIndexed
	ColorRGB
)

const colorKindShift = 24

// Indexed is the colour n of the 256-colour palette.
func Indexed(n uint8) Color { return Color(ColorIndexed)<<colorKindShift | Color(n) }

// RGB is a 24-bit colour.
func RGB(r, g, b uint8) Color {
	return Color(ColorRGB)<<colorKindShift | Color(r)<<16 | Color(g)<<8 | Color(b)
}

// Kind is which of the three c is.
func (c Color) Kind() ColorKind {
	switch ColorKind(c >> colorKindShift) {
	case ColorIndexed:
		return ColorIndexed
	case ColorRGB:
		return ColorRGB
	}
	return ColorDefault
}

// Index is the palette index of an indexed colour, 0 of another.
func (c Color) Index() uint8 {
	if c.Kind() != ColorIndexed {
		return 0
	}
	return uint8(c)
}

// RGB is the red, green and blue of an RGB colour, zeros of another.
func (c Color) RGB() (r, g, b uint8) {
	if c.Kind() != ColorRGB {
		return 0, 0, 0
	}
	return uint8(c >> 16), uint8(c >> 8), uint8(c)
}

// String writes c for a test's message: "default", "#5", "#rrggbb".
func (c Color) String() string {
	switch c.Kind() {
	case ColorIndexed:
		return "#" + strconv.Itoa(int(c.Index()))
	case ColorRGB:
		const hex = "0123456789abcdef"
		r, g, b := c.RGB()
		return string([]byte{'#', hex[r>>4], hex[r&15], hex[g>>4], hex[g&15], hex[b>>4], hex[b&15]})
	}
	return "default"
}

// Attrs are the attributes of a cell: flags, and the underline's style in three bits.
type Attrs uint16

// The attribute flags.
const (
	Bold Attrs = 1 << iota
	Faint
	Italic
	Blink
	Reverse
	Conceal
	Strikethrough
)

const (
	underlineShift       = 8
	underlineMask  Attrs = 7 << underlineShift
)

// UnderlineStyle is how a cell is underlined.
type UnderlineStyle uint8

// The underline styles, numbered as in SGR 4:n.
const (
	UnderlineNone UnderlineStyle = iota
	UnderlineSingle
	UnderlineDouble
	UnderlineCurly
	UnderlineDotted
	UnderlineDashed
)

// Has reports whether every flag of f is set.
func (a Attrs) Has(f Attrs) bool { return a&f == f }

// Underline is the underline's style, UnderlineNone without one.
func (a Attrs) Underline() UnderlineStyle {
	return UnderlineStyle((a & underlineMask) >> underlineShift)
}

// WithUnderline is a with the underline u.
func (a Attrs) WithUnderline(u UnderlineStyle) Attrs {
	if u > UnderlineDashed {
		u = UnderlineSingle
	}
	return a&^underlineMask | Attrs(u)<<underlineShift
}

// Style is how a cell is drawn: its colours as written and its attributes. It is
// comparable, and the zero value is the default style.
type Style struct {
	FG, BG Color
	UL     Color // The underline's colour; Default is the foreground's
	Attrs  Attrs
}

// Resolve gives the two colours to draw with, once the host has chosen fg and bg for
// Default: the style's own, the host's in place of Default, and the two exchanged for
// Reverse. Faint, Conceal and the underline stay the host's to draw.
func (s Style) Resolve(fg, bg Color) (Color, Color) {
	if s.FG != Default {
		fg = s.FG
	}
	if s.BG != Default {
		bg = s.BG
	}
	if s.Attrs.Has(Reverse) {
		return bg, fg
	}
	return fg, bg
}

// Cell is one column of a row.
type Cell struct {
	// Text is the grapheme cluster drawn from this column on, a part of the frame; " " in
	// a blank cell and "" in a continuation cell.
	Text   string
	FG, BG Color
	UL     Color
	Attrs  Attrs
	// Width is the columns the cluster takes, 1 or 2; 0 marks a continuation cell, a
	// column a wide cluster to its left covers.
	Width uint8
	// Placeholder marks a Kitty graphics placeholder, to decode, not to draw as a glyph:
	// Text is U+10EEEE with the row and the column as diacritics, and FG is the image's
	// id. On 256 colours FG is Indexed, the id's low byte, and a third diacritic is its
	// high byte (kittyImage.placeholders in internal/twin/preview_kitty.go).
	Placeholder bool
}

// Style is the cell's style.
func (c Cell) Style() Style { return Style{FG: c.FG, BG: c.BG, UL: c.UL, Attrs: c.Attrs} }

// Continuation reports whether c is a column a wide cluster to its left covers.
func (c Cell) Continuation() bool { return c.Width == 0 }

// Placement is what a Kitty placeholder cell says: the id of the image, which is the 24
// bits of its RGB foreground and never 0, and the row and the column, from 0, of the
// image's grid of cells that this cell shows. ok is false for a cell that is no
// placeholder, and for one that is not as Twin writes it on true colour: a foreground that
// is not RGB (on 256 colours the id's high byte is a third diacritic, and a window has
// true colour), or anything but two of the protocol's diacritics after U+10EEEE. Such a
// cell names no picture. A cell made by hand is read the same way: one marked Placeholder
// whose Text does not start with U+10EEEE names none.
func (c Cell) Placement() (id uint32, row, col int, ok bool) {
	marks, marked := strings.CutPrefix(c.Text, placeholder)
	if !c.Placeholder || !marked || c.FG.Kind() != ColorRGB {
		return 0, 0, 0, false
	}
	row, rest, rowOK := diacritic(marks)
	col, rest, colOK := diacritic(rest)
	id = uint32(c.FG) & (1<<colorKindShift - 1)
	if !rowOK || !colOK || rest != "" || id == 0 {
		return 0, 0, 0, false
	}
	return id, row, col, true
}

// diacritic is the number the diacritic s starts with stands for, and the rest of s; false
// when s does not start with one.
func diacritic(s string) (n int, rest string, ok bool) {
	r, size := utf8.DecodeRuneInString(s)
	n, ok = diacritics[r]
	return n, s[size:], ok
}

// diacritics is the number each of the protocol's row and column diacritics stands for:
// kitty.Diacritic the other way round, so that what a frame was written with is what it is
// read with.
var diacritics = func() map[rune]int {
	first := kitty.Diacritic(0)
	table := map[rune]int{first: 0}
	// Past the last one kitty.Diacritic gives the first again; the bound is for a table
	// that would not.
	for i := 1; i < 1<<12; i++ {
		r := kitty.Diacritic(i)
		if r == first {
			break
		}
		table[r] = i
	}
	return table
}()

// blank is the cell of a column nothing was written to.
var blank = Cell{Text: " ", Width: 1}

// sameLook reports whether a and b are drawn alike but for their text.
func sameLook(a, b *Cell) bool {
	return a.FG == b.FG && a.BG == b.BG && a.UL == b.UL && a.Attrs == b.Attrs && a.Placeholder == b.Placeholder
}

// Grid is a frame as cells, Width columns by Height rows. Parse makes one; the zero value
// is a grid of no cells, for ParseInto. A Grid is not to be copied: the copy would share
// its cells.
type Grid struct {
	// Skipped counts what the frame held and the grid does not show: escape sequences
	// other than SGR (whole, cut short or a bare ESC), control characters other than the
	// line feed, bytes that are no text, clusters of no width with no cell to join or
	// with one that is full, SGR parameters without a field here, and 1 for a frame that
	// was Truncated. What the size cuts is not counted, since the size does that and not
	// the frame: clusters past the right edge, and everything past the last row, which is
	// not read at all. A grid of no cells reads nothing, so counts nothing.
	Skipped int
	// Truncated says Parse stopped reading before the last row ended: the frame has more
	// bytes than a grid of this size is read for. A frame that is only taller than the
	// grid is not truncated.
	Truncated bool

	w, h  int
	cells []Cell // w*h, row after row

	// What ToVisual works by (bidi.go): the fields the frame marked, row after row and
	// left to right, the rows that may hold right-to-left text, and whether the cells
	// are in visual order already.
	fields []field
	shown  []Field // What Fields hands out
	rtl    rtlRows
	visual bool
}

// Width is the columns of the grid.
func (g *Grid) Width() int { return g.w }

// Height is the rows of the grid.
func (g *Grid) Height() int { return g.h }

// Row is the cells of row y, one per column; nil outside the grid. It is the grid's own
// memory: not to be changed, and gone with the next ParseInto of the grid.
func (g *Grid) Row(y int) []Cell {
	if y < 0 || y >= g.h {
		return nil
	}
	return g.cells[y*g.w : (y+1)*g.w : (y+1)*g.w]
}

// Equal reports whether g and o show the same: the same size and the same cells. No grid
// equals nil.
func (g *Grid) Equal(o *Grid) bool {
	if g == nil || o == nil || g.w != o.w || g.h != o.h || len(g.cells) != len(o.cells) {
		return false
	}
	for i := range g.cells {
		if g.cells[i] != o.cells[i] {
			return false
		}
	}
	return true
}

// Plain is the text of the grid: its rows joined by "\n", each without the spaces at its
// end. But for blank lines at the end, it is ansi.Strip of the frame cut to the grid's
// size line by line (ansi.Truncate) with the spaces at each line's end dropped.
func (g *Grid) Plain() string {
	var b strings.Builder
	b.Grow(len(g.cells) + g.h)
	for y := range g.h {
		if y > 0 {
			b.WriteByte('\n')
		}
		row := g.Row(y)
		end := len(row)
		for end > 0 && (row[end-1].Text == " " || row[end-1].Text == "") {
			end--
		}
		for i := range row[:end] {
			text := row[i].Text
			if i == end-1 { // A cluster of no width that joined the cell may end in a space
				text = strings.TrimRight(text, " ")
			}
			b.WriteString(text)
		}
	}
	return b.String()
}

// Run is a stretch of a row whose cells are drawn alike: one style, and all placeholders or
// none.
type Run struct {
	X int // The column of the first cell
	// Cells are the run's cells, one per column, so len(Cells) is its width in columns
	// and Cells[i] is column X+i; a wide cluster's continuation cells are among them.
	Cells       []Cell
	Style       Style
	Placeholder bool
}

// Text is the run's text, built anew at each call: for a test or a log.
func (r Run) Text() string {
	var b strings.Builder
	for i := range r.Cells {
		b.WriteString(r.Cells[i].Text)
	}
	return b.String()
}

// Runs goes through row y as runs, left to right, covering every column once; it
// allocates nothing. The background of a run is one rectangle; its clusters are still
// placed one by one, each at its own column.
func (g *Grid) Runs(y int) iter.Seq[Run] {
	return func(yield func(Run) bool) {
		row := g.Row(y)
		for start := 0; start < len(row); {
			end := start + 1
			for end < len(row) && sameLook(&row[start], &row[end]) {
				end++
			}
			first := &row[start]
			if !yield(Run{X: start, Cells: row[start:end:end], Style: first.Style(), Placeholder: first.Placeholder}) {
				return
			}
			start = end
		}
	}
}

// ANSI writes the grid as a frame again: its rows joined by "\n", every run after its
// style as one SGR sequence that starts from a reset. Parse of it, at the grid's size,
// gives an Equal grid when every cell holds one cluster of its width in valid UTF-8, as
// the cells of a frame lipgloss rendered do; a cell Parse joined across an escape sequence,
// or one of broken UTF-8, may come back otherwise. It is for tests and for looking at a
// grid.
func (g *Grid) ANSI() string {
	var b strings.Builder
	b.Grow(2 * len(g.cells))
	for y := range g.h {
		if y > 0 {
			b.WriteByte('\n')
		}
		styled, prev := false, ""
		for run := range g.Runs(y) {
			sgr := run.Style.sgr()
			apart := styled || run.Style != (Style{}) // An escape sequence is before the next text
			if apart {
				b.WriteString(sgr)
			}
			styled = run.Style != (Style{})
			for i := range run.Cells {
				text := run.Cells[i].Text
				if text == "" {
					continue
				}
				if !apart && prev != "" && joins(prev, text) {
					b.WriteString(sgr) // Keeps two clusters apart that would be one side by side
				}
				b.WriteString(text)
				prev, apart = text, false
			}
		}
		if styled {
			b.WriteString("\x1b[m")
		}
	}
	return b.String()
}

// joins reports whether b right after a would not start a cluster of its own.
func joins(a, b string) bool {
	if a[len(a)-1] < 0x80 && b[0] < 0x80 {
		return false
	}
	first, _ := ansi.FirstGraphemeCluster(a+b, ansi.GraphemeWidth)
	return len(first) != len(a)
}

// sgr is the SGR sequence that sets s from any style before it.
func (s Style) sgr() string {
	b := make([]byte, 0, 48)
	b = append(b, "\x1b[0"...)
	for _, a := range [...]struct {
		flag Attrs
		code string
	}{{Bold, ";1"}, {Faint, ";2"}, {Italic, ";3"}, {Blink, ";5"}, {Reverse, ";7"}, {Conceal, ";8"}, {Strikethrough, ";9"}} {
		if s.Attrs.Has(a.flag) {
			b = append(b, a.code...)
		}
	}
	switch u := s.Attrs.Underline(); u {
	case UnderlineNone:
	case UnderlineSingle:
		b = append(b, ";4"...)
	default:
		b = append(b, ";4:"...)
		b = strconv.AppendUint(b, uint64(u), 10)
	}
	b = appendColor(b, 38, s.FG)
	b = appendColor(b, 48, s.BG)
	b = appendColor(b, 58, s.UL)
	return string(append(b, 'm'))
}

// appendColor adds the parameters that set c with the extended code given (38, 48 or 58):
// the short codes for the 16 ANSI colours of a foreground or background, as lipgloss
// writes them.
func appendColor(b []byte, code uint64, c Color) []byte {
	switch c.Kind() {
	case ColorIndexed:
		b = append(b, ';')
		if n := uint64(c.Index()); n < 16 && code != 58 {
			short := code - 8 + n // 30 to 37, 40 to 47
			if n >= 8 {
				short += 60 - 8 // 90 to 97, 100 to 107
			}
			return strconv.AppendUint(b, short, 10)
		}
		b = strconv.AppendUint(b, code, 10)
		b = append(b, ";5;"...)
		b = strconv.AppendUint(b, uint64(c.Index()), 10)
	case ColorRGB:
		b = append(b, ';')
		b = strconv.AppendUint(b, code, 10)
		b = append(b, ";2"...)
		r, g, bl := c.RGB()
		for _, v := range [...]uint8{r, g, bl} {
			b = append(b, ';')
			b = strconv.AppendUint(b, uint64(v), 10)
		}
	}
	return b
}
