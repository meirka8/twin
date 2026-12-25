package cellgrid

import (
	"slices"
	"unicode/utf8"
)

// Right-to-left text. A frame stores every row in logical order, the order the text is
// read and typed in, and a host that draws each cell at its own column shows it in that
// order: Hebrew and Arabic backwards. ToVisual puts the cells of a parsed grid into the
// order they are seen in, once, so that the host goes on drawing column by column.
//
// A screen row is not a paragraph. It holds two panes, borders, a name padded to its
// column and then other columns, and the Unicode bidirectional algorithm run over all of
// it would move a size to the left of the name before it. So:
//
//   - The program that renders the frame marks each piece of text that is to be read as
//     one, with its base direction, by ECMA-48's SDS, "start directed string": ESC [ 1 ]
//     starts a left-to-right string, ESC [ 2 ] a right-to-left one, ESC [ 0 ] (or
//     ESC [ ]) ends it. ParseInto keeps each as a Field of its row and counts none as
//     Skipped. A field still open at the end of its row ends there, an end with no start
//     says nothing, and a start inside a field ends that field and starts its own: fields
//     do not nest and never overlap. A start or an end with anything else between its
//     brackets is no mark, and is counted; so is one begun by the 8-bit CSI byte, 0x9B.
//   - ToVisual reorders the cells of each field by themselves, at the field's base
//     direction. Cells only ever move within their field.
//   - What no field covers is reordered by a rule that moves as little as it can: the
//     base direction is left to right, and a run of it ends at a box-drawing character or
//     block element, at two blanks or more, at "/" and "|", at an arrow, at a Kitty
//     placeholder and at a field. Which of these a cell is, its first character says: a
//     slash or a blank that a mark of the text after it joined is one all the same. So the Hebrew words of a phrase come out in their
//     order, and nothing crosses a border, a column, a folder of a path or a part of a
//     status line.
//   - A field that holds a placeholder cell is left as it is: a picture's cells are data.
//   - A cluster is one cell and moves as one: a wide cluster's two cells stay together,
//     its head first, and a letter's marks are in its cell already. A cell keeps its
//     style, so a cursor's block stays on its character.
//   - A row with no right-to-left character and no right-to-left field is never looked
//     at: ParseInto notes the others as it reads (rtlRows), on the path of a cluster that
//     is not ASCII only.
//
// The ordering is the Unicode Bidirectional Algorithm (UAX #9) for one run at one
// embedding level: W1 to W7, N0 to N2, I1 and I2, L1, L2 and L4 (the mirrored
// characters, bidi_mirror.go), with the Bidi_Class of each cell's first character
// (bidi_classes.go). P2 and P3, the base direction, are the marking program's. The
// explicit embeddings, overrides and isolates (X1 to X10) are not followed: a program
// that marks its text has no use for them, and Twin never lets one of a file's reach a
// frame. Should one arrive, an embedding, an override or their end counts as a boundary
// neutral, which the rules pass over, and an isolate or its end as a neutral, so the text
// around it is ordered as if it were a symbol.

// Field is a piece of a row that is read as one text: the cells from column X0 to X1,
// X1 not among them, and RTL when its base direction is right to left.
type Field struct {
	X0, X1 int
	RTL    bool
}

// field is a Field with its row.
type field struct {
	row, x0, x1 int32
	rtl         bool
}

// Fields are the fields of row y, from left to right; none outside the grid. The slice is
// the grid's own memory, and unlike a Row it is written over by the next call of Fields:
// a caller that wants two rows' fields at once copies the first.
func (g *Grid) Fields(y int) []Field {
	if y < 0 || y >= g.h {
		return nil
	}
	lo, _ := slices.BinarySearchFunc(g.fields, int32(y), func(f field, y int32) int { return int(f.row - y) })
	hi := lo
	for hi < len(g.fields) && int(g.fields[hi].row) == y {
		hi++
	}
	g.shown = g.shown[:0]
	for _, f := range g.fields[lo:hi] {
		g.shown = append(g.shown, Field{X0: int(f.x0), X1: int(f.x1), RTL: f.rtl})
	}
	return g.shown
}

// Visual reports whether ToVisual has put the grid into visual order.
func (g *Grid) Visual() bool { return g.visual }

// mayBeRTL reports whether the cluster s may start with a right-to-left character: one of
// the blocks every character of class R, AL or AN is in but U+200F, and that one, read
// off the first bytes. It says yes too often (the marks and digits of those blocks),
// never no for such a character.
func mayBeRTL(s string) bool {
	if len(s) < 2 {
		return false
	}
	switch c := s[0]; {
	case c < 0xd6:
		return false
	case c <= 0xdf: // U+0580 to U+07FF
		return true
	case c == 0xe0: // U+0800 to U+08FF
		return s[1] <= 0xa3
	case c == 0xe2: // U+200F, the right-to-left mark
		return len(s) > 2 && s[1] == 0x80 && s[2] == 0x8f
	case c == 0xef: // U+FB00 to U+FEFF
		return s[1] >= 0xac && s[1] <= 0xbb
	case c == 0xf0: // U+10800 to U+10FFF, U+1E800 to U+1EFFF
		return len(s) > 2 && (s[1] == 0x90 || s[1] == 0x9e) && s[2] >= 0xa0
	}
	return false
}

// rtlRows are the rows that may hold right-to-left text: a bit a row for the first
// rtlRowsKept, and one for all the rows after them, which no window has. No memory of
// its own, so that a grid is still one allocation.
type rtlRows struct {
	rows [rtlRowsKept / 64]uint64
	more bool
}

const rtlRowsKept = 256

func (r *rtlRows) add(y int) {
	if y < rtlRowsKept {
		r.rows[y>>6] |= 1 << (y & 63)
	} else {
		r.more = true
	}
}

func (r *rtlRows) has(y int) bool {
	if y < rtlRowsKept {
		return r.rows[y>>6]&(1<<(y&63)) != 0
	}
	return r.more
}

// class is a Bidi_Class, as far as the rules here tell them apart.
type class uint8

const (
	cL   class = iota // Left to right
	cR                // Right to left
	cAL               // Right to left, Arabic
	cEN               // European number
	cES               // European separator: + -
	cET               // European terminator: # $ %
	cAN               // Arabic number
	cCS               // Common separator: , . / :
	cNSM              // Nonspacing mark
	cBN               // Boundary neutral, and the explicit embeddings and overrides
	cB                // Paragraph separator
	cS                // Segment separator
	cWS               // Whitespace
	cON               // Other neutral, and the isolates
)

// bidiRange is a stretch of code points of one class.
type bidiRange struct {
	lo, hi rune
	c      class
}

// asciiClasses are the classes of the ASCII characters.
var asciiClasses = func() (t [utf8.RuneSelf]class) {
	for r := range t {
		t[r] = rangeClass(rune(r))
	}
	return t
}()

// rangeClass is r's class, from bidiRanges: L for a code point in none of them.
func rangeClass(r rune) class {
	lo, hi := 0, len(bidiRanges)
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if bidiRanges[mid].hi < r {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if lo < len(bidiRanges) && bidiRanges[lo].lo <= r {
		return bidiRanges[lo].c
	}
	return cL
}

// classOf is r's class.
func classOf(r rune) class {
	switch {
	case r < utf8.RuneSelf && r >= 0:
		return asciiClasses[r]
	case r >= 0x5d0 && r <= 0x5ea: // The Hebrew letters
		return cR
	}
	return rangeClass(r)
}

// mirror is a character that is drawn as another in right-to-left text, and what it is
// to a pair of brackets.
type mirror struct {
	r       rune
	to      string // The character it is drawn as
	bracket int8   // +1 an opening bracket, -1 a closing one (to is the other of the pair), 0 neither
}

// mirrorOf is r's entry of mirrors; nil for a character with none.
func mirrorOf(r rune) *mirror {
	i, ok := slices.BinarySearchFunc(mirrors[:], r, func(m mirror, r rune) int { return int(m.r - r) })
	if !ok {
		return nil
	}
	return &mirrors[i]
}

// canonical is the bracket r pairs as: U+2329 and U+232A are the same brackets as U+3008
// and U+3009 (UAX #9, BD16).
func canonical(r rune) rune {
	switch r {
	case 0x2329:
		return 0x3008
	case 0x232a:
		return 0x3009
	}
	return r
}

// maxBrackets is how deep brackets nest before the rest of a run pairs none (BD16).
const maxBrackets = 63

// Bidi is the memory ToVisual works in, kept from one frame to the next so that a frame
// costs no allocation. The zero value is ready; it is not to be used by two goroutines
// at once.
type Bidi struct {
	// Moved, when set, is told every cell ToVisual moves: the cell of column from of row y
	// is at column to afterwards. For the tests.
	Moved func(y, from, to int)

	items []int32 // The cell each item of the run starts at: a cluster, with the cells it covers
	runes []rune  // Its first character
	orig  []class // Its class
	level []uint8 // Its level, once resolved
	order []int32 // The items in visual order
	at    []int32 // The items the rules see: all but the boundary neutrals
	cls   []class // Their classes, as the rules change them
	was   []class // Their classes as they were
	pairs [][2]int32
	cells []Cell
}

// ToVisual puts the cells of every row into visual order: see the top of the file. It
// does so once: a second call on the same parsed frame changes nothing. The fields stay
// where they are, since no cell leaves its own.
func (g *Grid) ToVisual(b *Bidi) {
	if g.visual {
		return
	}
	g.visual = true
	next := 0 // The first field not yet passed
	for y := range g.h {
		from := next
		for next < len(g.fields) && int(g.fields[next].row) == y {
			next++
		}
		if !g.rtl.has(y) {
			continue
		}
		row := g.Row(y)
		x := 0
		for _, f := range g.fields[from:next] {
			b.loose(row, y, x, int(f.x0))
			base := uint8(0)
			if f.rtl {
				base = 1
			}
			b.run(row, y, int(f.x0), int(f.x1), base)
			x = int(f.x1)
		}
		b.loose(row, y, x, len(row))
	}
}

// separates reports whether c ends a run of text that no field covers. It is the cell's
// first character that says so: a mark that joined a slash, a variation selector after
// an arrow, are of the same cell and change nothing of what it is.
func separates(c *Cell) bool {
	t := c.Text
	switch {
	case c.Placeholder:
		return true
	case t == "":
		return false
	case t[0] == '/' || t[0] == '|':
		return true
	case t[0] != 0xe2 || len(t) < 3:
		return false
	}
	r, _ := utf8.DecodeRuneInString(t)
	return r >= 0x2500 && r <= 0x259f || r >= 0x2190 && r <= 0x21ff // Box drawing and block elements, arrows
}

// blankCell reports whether c is a blank: a space, with whatever joined it.
func blankCell(c *Cell) bool { return c.Text != "" && c.Text[0] == ' ' }

// loose reorders the cells of row y from column x0 to x1, which no field covers: each
// run between two separators by itself, left to right at its base.
func (b *Bidi) loose(row []Cell, y, x0, x1 int) {
	blank := func(i int) bool { return i >= x0 && i < x1 && blankCell(&row[i]) }
	start, rtl := x0, false
	for i := x0; i <= x1; i++ {
		end := i == x1 || separates(&row[i]) || blank(i) && (blank(i-1) || blank(i+1))
		if !end {
			rtl = rtl || mayBeRTL(row[i].Text)
			continue
		}
		if rtl {
			b.run(row, y, start, i, 0)
		}
		start, rtl = i+1, false
	}
}

// run reorders the cells of row y from column x0 to x1 as one text at the base level
// given (0 left to right, 1 right to left).
func (b *Bidi) run(row []Cell, y, x0, x1 int, base uint8) {
	cells := row[x0:x1]
	b.items, b.runes, b.orig = b.items[:0], b.runes[:0], b.orig[:0]
	rtl := base == 1
	for i := range cells {
		c := &cells[i]
		if c.Placeholder {
			return // A field with a picture's cells; a placeholder ends a run of loose text
		}
		if c.Width == 0 && i > 0 {
			continue // A column of the cluster before it
		}
		r, k := rune(' '), cON
		switch {
		case len(c.Text) == 1:
			r = rune(c.Text[0])
			k = classOf(r)
		case c.Text != "":
			r, _ = utf8.DecodeRuneInString(c.Text)
			k = classOf(r)
		}
		rtl = rtl || k == cR || k == cAL
		b.items, b.runes, b.orig = append(b.items, int32(i)), append(b.runes, r), append(b.orig, k)
	}
	if !rtl {
		// No letter read from the right: nothing moves. For Arabic-Indic digits alone (class
		// AN) that is a departure from UAX #9, which would swap the two numbers of "٣٤ ٥٦"
		// at a left-to-right base, and it is meant: Twin marks only text with such a letter,
		// so numbers it leaves unmarked must stay where they are (TestBidiLoose).
		return
	}
	if !b.resolve(base) {
		return
	}
	// The cells, item by item in visual order.
	n := len(b.items)
	b.cells = append(b.cells[:0], cells...)
	at := 0
	for _, it := range b.order {
		from, to := int(b.items[it]), len(cells)
		if int(it)+1 < n {
			to = int(b.items[it+1])
		}
		copy(cells[at:], b.cells[from:to])
		// L4: a mirrored character at a right-to-left level. Every one of them is a neutral
		// (TestBidiClasses), so a letter is not looked up.
		if b.level[it]&1 == 1 && b.orig[it] == cON {
			if m := mirrorOf(b.runes[it]); m != nil && len(cells[at].Text) == utf8.RuneLen(m.r) {
				cells[at].Text = m.to
			}
		}
		if b.Moved != nil && at != from {
			for k := range to - from {
				b.Moved(y, x0+from+k, x0+at+k)
			}
		}
		at += to - from
	}
	clear(b.cells) // Lets go of the frame the cells' Text are parts of
}

// strong is the direction a resolved class counts as beside a neutral: its own for L and
// R, R for a number (N0, N1), and cON for anything else.
func strong(c class) class {
	switch c {
	case cL:
		return cL
	case cR, cEN, cAN:
		return cR
	}
	return cON
}

// resolve gives the items of the run their levels (b.level) and their visual order
// (b.order), at the base level given. It reports whether the order is any other than the
// one they are in.
func (b *Bidi) resolve(base uint8) bool {
	n := len(b.items)
	e := cL // The direction of the base level, which is also what lies before and after the run (sos, eos)
	if base&1 == 1 {
		e = cR
	}
	// X9: the boundary neutrals are out of the rules' sight.
	b.at, b.cls = b.at[:0], b.cls[:0]
	for i, k := range b.orig {
		if k != cBN {
			b.at, b.cls = append(b.at, int32(i)), append(b.cls, k)
		}
	}
	cls := b.cls
	b.was = append(b.was[:0], cls...)
	m := len(cls)

	// W1: a nonspacing mark is what the character before it is.
	prev := e
	for i, k := range cls {
		if k == cNSM {
			cls[i] = prev
		}
		prev = cls[i]
	}
	// W2: a European number after an Arabic letter is an Arabic number. W3: an Arabic
	// letter is R.
	last := e
	for i, k := range cls {
		switch k {
		case cL, cR:
			last = k
		case cAL:
			last, cls[i] = cAL, cR
		case cEN:
			if last == cAL {
				cls[i] = cAN
			}
		}
	}
	// W4: one separator between two numbers of a kind is a number of that kind.
	for i := 1; i+1 < m; i++ {
		switch a := cls[i-1]; {
		case cls[i] == cES && a == cEN && cls[i+1] == cEN:
			cls[i] = cEN
		case cls[i] == cCS && (a == cEN || a == cAN) && cls[i+1] == a:
			cls[i] = a
		}
	}
	// W5: terminators beside a European number are European numbers. W6: the separators
	// and terminators left are neutrals.
	for i := 0; i < m; i++ {
		if cls[i] != cET {
			continue
		}
		j := i
		for j < m && cls[j] == cET {
			j++
		}
		to := cON
		if i > 0 && cls[i-1] == cEN || j < m && cls[j] == cEN {
			to = cEN
		}
		for ; i < j; i++ {
			cls[i] = to
		}
		i--
	}
	// W7: a European number after an L is L.
	last = e
	for i, k := range cls {
		switch k {
		case cES, cCS:
			cls[i] = cON
		case cL, cR:
			last = k
		case cEN:
			if last == cL {
				cls[i] = cL
			}
		}
	}

	b.brackets(e)

	// N1: neutrals between two texts of one direction take it. N2: the others take the
	// base's.
	for i := 0; i < m; {
		if strong(cls[i]) != cON {
			i++
			continue
		}
		j := i
		for j < m && strong(cls[j]) == cON {
			j++
		}
		before, after := e, e
		if i > 0 {
			before = strong(cls[i-1])
		}
		if j < m {
			after = strong(cls[j])
		}
		to := e
		if before == after {
			to = before
		}
		for ; i < j; i++ {
			cls[i] = to
		}
	}

	// I1 and I2: the levels. A boundary neutral has the level of what is before it.
	b.level = b.level[:0]
	for range n {
		b.level = append(b.level, base)
	}
	for i, k := range cls {
		lv := base
		switch {
		case base&1 == 0 && k == cR, base&1 == 1 && k != cR:
			lv++
		case base&1 == 0 && k != cL:
			lv += 2
		}
		b.level[b.at[i]] = lv
	}
	for i, k := range b.orig {
		if k == cBN && i > 0 {
			b.level[i] = b.level[i-1]
		}
	}
	// L1: separators, and the whitespace before one or at the end, are at the base level.
	end := true
	for i := n - 1; i >= 0; i-- {
		switch b.orig[i] {
		case cS, cB:
			b.level[i], end = base, true
		case cWS, cBN:
			if end {
				b.level[i] = base
			}
		default:
			end = false
		}
	}

	// L2: from the highest level down to the lowest odd one, every stretch of items at
	// that level or above is reversed.
	highest, lowest := uint8(0), uint8(255)
	b.order = b.order[:0]
	for i, lv := range b.level {
		b.order = append(b.order, int32(i))
		highest = max(highest, lv)
		if lv&1 == 1 {
			lowest = min(lowest, lv)
		}
	}
	if lowest == 255 {
		return false // No right-to-left level: nothing moves and nothing is mirrored
	}
	for lv := highest; lv >= lowest; lv-- {
		for i := 0; i < n; i++ {
			if b.level[i] < lv {
				continue
			}
			j := i
			for j < n && b.level[j] >= lv {
				j++
			}
			slices.Reverse(b.order[i:j])
			i = j
		}
	}
	return true
}

// brackets is N0: the two brackets of a pair take one direction, by what is between
// them and before them.
func (b *Bidi) brackets(e class) {
	cls := b.cls
	m := len(cls)
	// BD16: the pairs.
	var stack [maxBrackets]struct {
		closing rune
		at      int32
	}
	depth := 0
	b.pairs = b.pairs[:0]
pairing:
	for i := range m {
		if cls[i] != cON {
			continue
		}
		r := b.runes[b.at[i]]
		if r < '(' {
			continue
		}
		mr := mirrorOf(r)
		if mr == nil || mr.bracket == 0 {
			continue
		}
		if mr.bracket > 0 {
			if depth == maxBrackets {
				break pairing
			}
			closing, _ := utf8.DecodeRuneInString(mr.to)
			stack[depth].closing, stack[depth].at = canonical(closing), int32(i)
			depth++
			continue
		}
		for d := depth - 1; d >= 0; d-- {
			if stack[d].closing == canonical(r) {
				b.pairs = append(b.pairs, [2]int32{stack[d].at, int32(i)})
				depth = d
				break
			}
		}
	}
	if len(b.pairs) == 0 {
		return
	}
	slices.SortFunc(b.pairs, func(x, y [2]int32) int { return int(x[0] - y[0]) })
	other := cL
	if e == cL {
		other = cR
	}
	for _, p := range b.pairs {
		open, shut := int(p[0]), int(p[1])
		inside := cON // The base's direction if it is between them, else the other if that is
		for i := open + 1; i < shut && inside != e; i++ {
			if d := strong(cls[i]); d != cON {
				inside = d
			}
		}
		var to class
		switch inside {
		case cON:
			continue // Nothing strong between them: they stay neutrals
		case e:
			to = e
		default:
			// The other direction only: the brackets take it when the text before them
			// has it too, and the base's otherwise.
			before := e
			for i := open - 1; i >= 0; i-- {
				if d := strong(cls[i]); d != cON {
					before = d
					break
				}
			}
			to = e
			if before == other {
				to = other
			}
		}
		cls[open], cls[shut] = to, to
		// The marks on a bracket go with it.
		for _, at := range [2]int{open, shut} {
			for i := at + 1; i < m && b.was[i] == cNSM; i++ {
				cls[i] = to
			}
		}
	}
}
