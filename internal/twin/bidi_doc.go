package twin

import (
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// Right-to-left text in the documents the viewer (F3) and quick view show, in a Session's
// window: bidi.go has the marks and their rules, this file what a document's line is.
//
//   - A document is the same bytes in both programs: the preview cache is keyed by the
//     styles and the options, not by [gui] bidi, and twin-fm draws the same document. So
//     no mark is ever in a previewDoc. The consumers mark the lines they show, when they
//     draw them: after sgrLines, after the wrapping or the cut, each line by itself
//     (docLayout.line). What a document carries for it is not text: how it reads
//     (previewDoc.reads, else by its kind: reading) and where its names are (names).
//   - Text (a plain file, a PDF's text, a Markdown file's source): a line of the file is
//     a paragraph, read from the side of its first letter (UAX #9, P2 and P3), and every
//     line it is wrapped into is read from that side, whatever that piece starts with.
//     A paragraph read from the right is flush right: the line with the blanks that fill
//     the text area's width is the field, and the blanks at a field's end are drawn at
//     its other end. A line cut at the edge (w) keeps its start, at the right. A
//     paragraph read from the left is as it was, a field only if it holds a
//     right-to-left character, so that the whole line is ordered and not word by word.
//   - Source code and laid-out JSON read from the left, every line: a Hebrew comment or
//     string is ordered inside its line by UAX #9 at a left-to-right base, as an editor
//     or a terminal shows it. So does a git diff of source code; the diff of any other
//     file is of a text, and each of its lines is a paragraph as in the file. Either way
//     the diff's first column, "+", "-" or a blank, stays outside the field, at the
//     left, and its headers read from the left.
//   - Rendered Markdown is Twin's own layout (markdownStyle): a paragraph, a heading, a
//     list item with the lines under it and a quote are each read from the side of their
//     first letter, the marker with them, so that a Hebrew list has its "-" at the right.
//     A code block reads from the left. In a table every cell is a text by itself, in
//     its column, so the columns stay where they are in every row (markdownBases).
//   - A folder's tree, its sizes and an archive's listing: each name is a text, as in a
//     pane (bidiMarks.name, a path for a member of an archive), the tree's lines, the
//     columns and the bars outside. The previewer says where the names are, in bytes of
//     the line, and a line that is not the document's any more (cut, wrapped) is left as
//     it is.
//   - Nothing else: hex, a picture, a paged document.
//   - A field never leaves the text area: it starts after the box's padding and ends at
//     the area's width at most, so the border, the title and the position are outside.
//     A line wider than its area (a document made for another width, not asked for again
//     yet) is not marked at all. And no mark stands inside a grapheme cluster (marked):
//     what a line starts with that joins the blank before it stays before the field.
//   - A line is marked only where its box leaves it one row. The box wraps what it
//     measures wider than the area, and it does not measure as the widths do (a spacing
//     mark on a blank is a cell of its own to it): the start would stay on one row and
//     the end go to the next. That is not foretold line by line but looked at once the
//     box is drawn, for every box alike: a row whose marks are not whole is drawn
//     without them (bidiMarks.whole, in panesView), and read by the rule for unmarked
//     text.

// docReading is how the lines of a document are read in a window.
type docReading uint8

const (
	readByKind   docReading = iota // The zero value: as the document's kind says (reading)
	readNothing                    // Nothing is marked
	readText                       // Paragraphs, each from the side of its first letter
	readCode                       // Every line from the left
	readDiff                       // A diff of code: as code, after the first column
	readDiffText                   // A diff of a text: paragraphs after the first column, headers from the left
	readMarkdown                   // Twin's Markdown layout
	readNames                      // Only the names the document points at
)

// reading is how d's lines are read: what its previewer said, else by its kind.
func (d previewDoc) reading() docReading {
	switch {
	case d.pager != nil || d.image != nil:
		return readNothing
	case d.reads != readByKind:
		return d.reads
	}
	switch d.kind {
	case textKind, pdfKind, mediaKind, brokenLinkKind:
		return readText
	case syntaxKind:
		return readCode
	case diffKind:
		return readDiff
	case markdownKind:
		return readMarkdown
	case folderKind, archiveKind:
		return readNames
	}
	return readNothing
}

// docName is where a name stands in a document: bytes from to to of its line number
// line. A path is marked a folder at a time (a member of an archive, a link's target).
type docName struct {
	line, from, to int32
	path           bool
}

// nameAt is the docName of the text name found at byte from of line number line.
func nameAt(line, from int, name string, path bool) docName {
	return docName{line: int32(line), from: int32(from), to: int32(from + len(name)), path: path}
}

// shiftNames is names for a document with by more lines before its first.
func shiftNames(names []docName, by int) []docName {
	if by == 0 || len(names) == 0 {
		return names
	}
	out := make([]docName, len(names))
	for i, n := range names {
		n.line += int32(by)
		out[i] = n
	}
	return out
}

// keptNames is names without those whose line is not what it was: was are the lines the
// names were made for and now the lines as they are (sgrLines).
func keptNames(names []docName, was, now []string) []docName {
	if len(names) == 0 {
		return nil
	}
	var out []docName
	for _, n := range names {
		i, to := int(n.line), int(n.to)
		if i < 0 || i >= len(was) || i >= len(now) || n.from < 0 || n.from >= n.to || to > len(was[i]) || to > len(now[i]) || was[i][:to] != now[i][:to] {
			continue
		}
		out = append(out, n)
	}
	return out
}

// styledAt is where text starts in styled, text as a style rendered it: after the
// sequences the style puts before it; -1 if it is not there whole.
func styledAt(styled, text string) int {
	i := 0
	for i < len(styled) && styled[i] == ansi.ESC {
		i += escapeLen(styled[i:])
	}
	if !strings.HasPrefix(styled[i:], text) {
		return -1
	}
	return i
}

// escapeLen is how many bytes the escape sequence at the start of s takes: a CSI sequence
// (an SGR is one) to its final byte, else the ESC alone.
func escapeLen(s string) int {
	if len(s) < 2 || s[1] != '[' {
		return 1
	}
	for i := 2; i < len(s); i++ {
		if s[i] >= 0x40 && s[i] <= 0x7e {
			return i + 1
		}
	}
	return len(s)
}

// lineDirection is direction for a line of a document, which may hold SGR sequences:
// their bytes are no text.
func lineDirection(s string) (rtl, first bool) {
	found := false
	for len(s) > 0 {
		i := strings.IndexByte(s, ansi.ESC)
		if i < 0 {
			i = len(s)
		}
		if rtl, first, found = directionAfter(s[:i], found); rtl {
			return true, first
		}
		if s = s[i:]; s != "" {
			s = s[escapeLen(s):]
		}
	}
	return false, false
}

// fromRight reports whether s, a paragraph, is read from the right: its first letter is.
func fromRight(s string) bool {
	rtl, first := lineDirection(s)
	return rtl && first
}

// lineBase is how one line of a document as it is shown is read: a kind in its low bits
// and, for a table's row, the table's width in cells above them.
type lineBase uint32

const (
	baseLTR   lineBase = iota // From the left: a field only if it holds a right-to-left character
	baseRTL                   // From the right, flush right: the line and its padding are the field
	baseCells                 // A row of a table: each cell a text by itself
	baseAsIs                  // Not marked: a table's rule
	baseMask  = 3
	basePiece = 4 // Not the first of the lines its paragraph was wrapped into
	baseShift = 3
)

// docLayout is what a consumer keeps of the document it shows to mark its lines: how it
// reads, where its names are, and for each line shown (wrapped or cut) its base. bases is
// nil when every line reads from the left, and until the lines are laid out for a window
// (laid); twin-fm never makes it.
type docLayout struct {
	reads docReading
	names []docName
	bases []lineBase
	// of is, for a document with names whose lines were wrapped, which of the document's
	// lines each line shown is, -1 for a piece of one that was wrapped into several; nil
	// when the lines shown are the document's one to one.
	of   []int32
	laid bidiMarks // The marks the lines were laid out for
}

// layoutOf is the layout of doc as a consumer shows it, with its lines after extra more
// lines of the consumer's own (a note of the part shown).
func layoutOf(doc previewDoc, extra int) docLayout {
	l := docLayout{reads: doc.reading()}
	if l.reads == readNames {
		l.names = shiftNames(doc.names, extra)
	}
	return l
}

// laidOut is d with the bases of lines, content as it is shown width cells wide: wrapped
// into lines, or cut line by line when not. With the marks off it has none.
func (d docLayout) laidOut(marks bidiMarks, content, lines []string, width int, wrapped bool) docLayout {
	d.laid, d.bases, d.of = marks, nil, nil
	if !marks {
		return d
	}
	switch d.reads {
	case readText, readDiffText:
		d.bases = textBases(content, lines, width, wrapped)
	case readMarkdown:
		d.bases = markdownBases(lines)
	case readNames:
		if !wrapped || len(lines) == len(content) {
			break
		}
		if counts := wrapCounts(content, lines, width); counts != nil {
			d.of = make([]int32, 0, len(lines))
			for i, n := range counts {
				for range n {
					if n == 1 {
						d.of = append(d.of, int32(i))
					} else {
						d.of = append(d.of, -1)
					}
				}
			}
		}
	}
	return d
}

// line is line, number i of the lines shown, marked for a window: a text area width
// cells wide. content are the document's lines and same says the lines shown are those,
// one to one (none was wrapped into two), which a name's place needs.
func (d docLayout) line(marks bidiMarks, i int, line string, content []string, same bool, width int) string {
	if !bool(marks) || line == "" {
		return line
	}
	switch d.reads {
	case readByKind, readNothing:
		return line
	case readNames:
		switch {
		case d.of != nil && i < len(d.of):
			i = int(d.of[i])
		case d.of != nil || !same:
			i = -1
		}
		if i < 0 || i >= len(content) {
			return line
		}
		return marks.namesIn(line, content[i], d.namesOf(i))
	}
	base := baseLTR
	if i < len(d.bases) {
		base = d.bases[i]
	}
	// The blanks past the area's width (the wrapping pads every line to the widest, which
	// may be wider) are no part of a field: it ends where the text area does. A line whose
	// text is wider than the area is not marked.
	past := ""
	if over := ansi.StringWidth(line) - width; over > 0 {
		blanks := len(line) - len(strings.TrimRight(line, " "))
		if blanks < over {
			return line
		}
		line, past = line[:len(line)-over], line[len(line)-over:]
	}
	// A diff's line starts with its column, which stays where it is, outside the field;
	// what does not is a header, read from the left whatever it names.
	column := ""
	if d.reads == readDiff || d.reads == readDiffText {
		at := 0
		for at < len(line) && line[at] == ansi.ESC {
			at += escapeLen(line[at:])
		}
		switch {
		case base&basePiece != 0: // The rest of a wrapped line: no column
		case at < len(line) && strings.IndexByte("+- ", line[at]) >= 0:
			column, line = line[:at+1], line[at+1:]
			width--
		default:
			base = baseLTR
		}
	}
	switch base & baseMask {
	case baseAsIs:
		return column + line + past
	case baseRTL:
		return column + marked(sdsRTL, filled(line, width)) + past
	case baseCells:
		return column + cellFields(line, int(base>>baseShift), width) + past
	}
	if rtl, _ := lineDirection(line); !rtl {
		return column + line + past
	}
	return column + marked(sdsLTR, line) + past
}

// filled is line with the blanks after it that fill width cells, the very blanks the box
// it is drawn in puts there: as many as the line alone is short of the width. Where they
// would not come to the width (a line that ends with what joins a blank after it), it is
// line itself, and the box fills it.
func filled(line string, width int) string {
	gap := width - ansi.StringWidth(line)
	if gap <= 0 {
		return line
	}
	if all := line + strings.Repeat(" ", gap); ansi.StringWidth(all) == width {
		return all
	}
	return line
}

// namesOf are the names of line number i.
func (d docLayout) namesOf(i int) []docName {
	from := sort.Search(len(d.names), func(j int) bool { return int(d.names[j].line) >= i })
	to := from
	for to < len(d.names) && int(d.names[to].line) == i {
		to++
	}
	return d.names[from:to]
}

// namesIn is line with the names at spans marked, each as a text of its own. content is
// the document's line the places are of: a place counts only while the line still starts
// with what the document has up to the name's end.
func (b bidiMarks) namesIn(line, content string, spans []docName) string {
	for i := len(spans) - 1; i >= 0; i-- { // From the last, so the places before it hold
		from, to := int(spans[i].from), int(spans[i].to)
		if from < 0 || from >= to || to > len(content) || to > len(line) || line[:to] != content[:to] {
			continue
		}
		name := b.name(line[from:to])
		if spans[i].path {
			name = b.path(line[from:to])
		}
		line = line[:from] + name + line[to:]
	}
	return line
}

// cellFields is line, a row of a Markdown table table cells wide in a text area width
// cells wide, with each of its cells that holds a right-to-left character a field, from
// the side of the cell's first letter: the cell with its blanks, between two "|", so
// that a cell read from the right is flush right in its column. The last cell ends where
// the table does, not where the line's padding does.
func cellFields(line string, table, width int) string {
	if rtl, _ := lineDirection(line); !rtl {
		return line
	}
	body := strings.TrimRight(line, " ")
	after := line[len(body):]
	cells := strings.Split(body, "|")
	last := len(cells) - 1
	if rtl, _ := lineDirection(cells[last]); rtl { // With its blanks, up to the table's end
		to := min(table, width)
		if all := filled(body, to); all != body {
			inside := len(all) - len(body)
			cells[last] += all[len(body):]
			after = after[min(inside, len(after)):]
		}
	}
	for i, c := range cells {
		switch rtl, first := lineDirection(c); {
		case !rtl:
		case first:
			cells[i] = marked(sdsRTL, c)
		default:
			cells[i] = marked(sdsLTR, c)
		}
	}
	return strings.Join(cells, "|") + after
}

// textBases are the bases of lines, the paragraphs of content as they are shown: wrapped
// into lines width cells wide, or each cut to one line. Every line a paragraph is wrapped
// into has the paragraph's base. It is nil when every paragraph reads from the left.
//
// Which lines are a paragraph's is counted (wrapCounts): the wrapping
// (calculateWrappedLines) is of the whole text, as twin-fm does it, and does not say.
// Should the counts not come out even, each line is read by itself.
func textBases(content, lines []string, width int, wrapped bool) []lineBase {
	any := false
	rtl := make([]bool, len(content))
	for i, c := range content {
		rtl[i] = fromRight(c)
		any = any || rtl[i]
	}
	if !any {
		return nil
	}
	bases := make([]lineBase, len(lines))
	if !wrapped {
		for i := range min(len(lines), len(content)) {
			if rtl[i] {
				bases[i] = baseRTL
			}
		}
		return bases
	}
	counts := wrapCounts(content, lines, width)
	if counts == nil {
		for i, l := range lines {
			if fromRight(l) {
				bases[i] = baseRTL
			}
		}
		return bases
	}
	at := 0
	for i, n := range counts {
		for j := at; j < at+n; j++ {
			if rtl[i] {
				bases[j] = baseRTL
			}
			if j > at {
				bases[j] |= basePiece
			}
		}
		at += n
	}
	return bases
}

// wrapCounts is how many of lines each paragraph of content was wrapped into, width cells
// wide: nil if that does not come out even. It is read off the lines, with no wrapping of
// its own: wrapping moves no character but a blank (it drops those at a break, and pads a
// line with them) and the sequences of a style (ended and begun again at a break), so a
// paragraph's lines are those that hold its other bytes, as many as it has (inked).
//
// A line with none of them is a paragraph of blanks, which is always one line, or the
// first line of a paragraph that starts with more blanks than a line holds, or, at a few
// cells' width, the last line of a paragraph. Where there are more such lines after a
// paragraph than paragraphs of blanks, and another paragraph follows that they could be
// of, that one paragraph is wrapped by itself to say how many are its own.
func wrapCounts(content, lines []string, width int) []int {
	need, ink := make([]int, len(content)), make([]int, len(lines))
	for i, c := range content {
		need[i] = inked(c)
	}
	for i, l := range lines {
		ink[i] = inked(l)
	}
	counts := make([]int, len(content))
	at := 0
	for i := range content {
		if at >= len(lines) {
			return nil
		}
		n, got := 1, ink[at]
		for got < need[i] && at+n < len(lines) {
			got += ink[at+n]
			n++
		}
		if got != need[i] {
			return nil
		}
		if need[i] > 0 {
			blank := 0 // The lines after it with no character, and the paragraphs of blanks after it
			for at+n+blank < len(lines) && ink[at+n+blank] == 0 {
				blank++
			}
			next := i + 1
			for next < len(content) && need[next] == 0 {
				next++
			}
			switch spare := blank - (next - i - 1); {
			case spare <= 0: // Each is a paragraph of blanks (fewer: found out further on)
			case next == len(content):
				n += spare
			default:
				own := strings.Count(lipgloss.NewStyle().Width(width).Render(content[i]), "\n") + 1
				if own < n || own > n+spare {
					return nil
				}
				n = own
			}
		}
		counts[i], at = n, at+n
	}
	if at != len(lines) {
		return nil
	}
	return counts
}

// inked is how many bytes of s are neither blanks, as a wrapping takes them (a no-break
// space is none), nor of an escape sequence.
func inked(s string) (n int) {
	for i := 0; i < len(s); {
		switch c := s[i]; {
		case c == ansi.ESC:
			i += escapeLen(s[i:])
		case c < utf8.RuneSelf:
			if c != ' ' && (c < '\t' || c > '\r') {
				n++
			}
			i++
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == 0xa0 || !unicode.IsSpace(r) {
				n += size
			}
			i += size
		}
	}
	return n
}

// markdownBases are the bases of lines, rendered Markdown as it is shown, read off Twin's
// own layout of it (markdownStyle: no margin, "- ", "1. " or a task's box before an item,
// with the lines it is wrapped into under it, "| " before a quote, a code block indented
// by two, a table's cells between "|" under a rule of "-"; blocks apart by an empty line):
//
//   - a paragraph (a heading is one) is read from the side of its first letter, all its
//     lines; so is a list's item with the lines under it, and a quote up to its empty line;
//   - a block that starts indented with no item above it is a code block: from the left;
//   - in a table (its second line is the rule) each row with the rule's count of "|" is
//     read cell by cell, and the rule is left as it is.
//
// It is nil when nothing reads from the right and there is no table.
func markdownBases(lines []string) []lineBase {
	bases := make([]lineBase, len(lines))
	text := make([]string, len(lines))
	for i, l := range lines {
		text[i] = strings.TrimRight(ansi.Strip(l), " ")
	}
	any := false
	for a := 0; a < len(lines); a++ {
		if text[a] == "" {
			continue
		}
		b := a
		for b+1 < len(lines) && text[b+1] != "" {
			b++
		}
		if markdownBlock(text[a:b+1], bases[a:b+1]) {
			any = true
		}
		a = b
	}
	if !any {
		return nil
	}
	return bases
}

// markdownBlock sets the bases of text, the lines of one block of rendered Markdown, and
// reports whether any is not baseLTR.
func markdownBlock(text []string, bases []lineBase) (any bool) {
	if len(text) > 1 && tableRule(text[1]) {
		bars, width := strings.Count(text[1], "|"), ansi.StringWidth(text[1])
		for i, t := range text {
			switch {
			case i == 1:
				bases[i] = baseAsIs
			case strings.Count(t, "|") == bars:
				bases[i] = baseCells | lineBase(width)<<baseShift
			case fromRight(t):
				bases[i] = baseRTL
			}
		}
		return true
	}
	// A group is the lines read as one paragraph: from start, with the base of the first
	// letter found in them.
	start, found, rtl := 0, false, false
	end := func(to int) {
		if rtl {
			any = true
			for i := start; i < to; i++ {
				bases[i] = baseRTL
			}
		}
		start, found, rtl = to, false, false
	}
	look := func(s string) {
		if found {
			return
		}
		if has, first := lineDirection(s); has || hasLetter(s) {
			found, rtl = true, has && first
		}
	}
	items, quote, code := false, false, false
	for i, t := range text {
		rest := strings.TrimLeft(t, " ")
		indent := len(t) - len(rest)
		switch marker := itemMarker(rest); {
		case code:
		case rest == "|" || strings.HasPrefix(rest, "| "): // A quote; its empty line ends a paragraph of it
			if rest = strings.TrimLeft(rest, "| "); !quote || rest == "" {
				end(i)
			}
			quote = true
			look(rest)
		case marker > 0:
			end(i)
			items, quote = true, false
			look(rest[marker:])
		case indent > 0 && !items && i == 0:
			code = true // Left as baseLTR, every line
		default: // A paragraph's line, or one an item was wrapped into, under it
			if quote {
				end(i)
				quote = false
			}
			look(rest)
		}
	}
	end(len(text))
	return any
}

// tableRule reports whether s is the rule under a table's first row: "-" and "|" alone,
// with both.
func tableRule(s string) bool {
	return strings.HasPrefix(s, "-") && strings.Contains(s, "|") && strings.Trim(s, "-|") == ""
}

// itemMarker is how many bytes of s, a line without its indent, are a list item's marker:
// "- ", a number and ". ", or a task's box; 0 for none.
func itemMarker(s string) int {
	n := 0
	switch {
	case strings.HasPrefix(s, "- "):
		n = 2
	case strings.HasPrefix(s, "[x] "), strings.HasPrefix(s, "[ ] "):
		return 4
	default:
		for n < len(s) && s[n] >= '0' && s[n] <= '9' {
			n++
		}
		if n == 0 || !strings.HasPrefix(s[n:], ". ") {
			return 0
		}
		n += 2
	}
	return n
}

// hasLetter reports whether s holds a letter read from the left.
func hasLetter(s string) bool {
	for _, r := range s {
		if ltrLetter(r) {
			return true
		}
	}
	return false
}
