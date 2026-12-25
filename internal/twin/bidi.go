package twin

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

// Right-to-left text in a Session's window (twin-gui). A terminal puts Hebrew and Arabic
// into the order they are seen in itself, so twin-fm writes nothing for them and its
// frames are the same bytes as ever. A window draws each cell where the frame has it, so
// there the frame must say what is one text: a row holds a name, then its size and its
// age, then a border and the other pane, and only the name is to be turned round.
//
//   - In a session, and with [gui] bidi on (it is, unless the config says false), Twin
//     marks each piece of a file's text that has a right-to-left letter with ECMA-48's
//     SDS, "start directed string": ESC [ 2 ] before a text read from the right, ESC [ 1 ]
//     before one read from the left, ESC [ 0 ] after it. internal/cellgrid reads the marks
//     as the fields of a row and puts the cells of each into visual order by itself (its
//     bidi.go has that side's rules); the host draws as before.
//   - A mark takes no cell: ansi.StringWidth counts none for it, ansi.Truncate cuts a row
//     through it and keeps its end, ansi.Strip takes it out, and a lipgloss style, a
//     border, a join and MaxWidth leave it where it is (TestBidiMarksSurvive). It never
//     stands inside a grapheme cluster (marked), so a marked text takes the very cells
//     it takes unmarked, whatever a name starts or ends with. Wrapping
//     does not: it leaves a mark open over a line's end. So a text that is wrapped is
//     either marked after it, or marked before it and its lines mended (lines), which
//     gives every line of a wrapped text the direction of the whole.
//   - A row keeps its marks only if they are whole on it (whole): a box that wraps a row
//     of its own accord, because it measures the row wider than Twin laid it out, would
//     leave a field open over its border. Such a row is drawn without marks.
//   - Marks go on last, around text that is cut to its cells already, and around the
//     text alone: an icon, a link's "@" and a wrong record's "!" stay outside, where they
//     are in any script. A path is marked a folder at a time, the slashes outside.
//   - The base direction of a name is its first letter's (UAX #9, P2 and P3): a Hebrew
//     name is read from the right all through, digits and a Latin extension included, so
//     "א.exe" is seen as "exe.א". A name with no character of a direction (Arabic-Indic
//     digits alone) is not marked, and is drawn as it is stored.
//   - Where two things a click tells apart stand side by side with nothing between them
//     that ends a run of unmarked text (the keys of the key bar), each text is a field
//     whatever it holds (field): then nothing between two fields can move, whether or not
//     Twin and the grid agree on what a right-to-left character is.
//   - A file cannot forge a mark: its text is drawn through safeText or sgrOnly, which
//     leave no ESC of it (TestBidiMarksCannotBeForged). The directional controls of
//     Unicode never reach a frame either (unsafeRune).
//   - Marked: the names in a pane's rows with a folder's branch and the columns after
//     them, the key bar's titles, a pane's header (its path, its branch, its tabs), the
//     status line's name, owner and link target, the side panel's borders and the values
//     of info, the viewer's title and the folders of a job's line; the documents the
//     viewer and quick view show, line by line, by what each is (bidi_doc.go); the value
//     of every text field (bidi_input.go); and what a dialog draws as a value of its own:
//     the conflict dialog's name, folders and "New name for NAME", the two names of a
//     multi-rename row, the paths of the favorites, Recent and the history, the entry a
//     job works on in the jobs panel, the paths of the sync plan and its two folders, the
//     name or folder in the titles of the find, pack, owner and permissions dialogs and
//     of the user menu, the drive picker's models, labels, types, mount points and hosts,
//     the Connect dialog's targets and folders with the line under its field, the user
//     menu's keys and titles, and a plugin's title and help in the palette and on the
//     help screen. Twin's own English is never marked.
//   - A dialog's value is marked by what it is, where it is drawn, after it is cut: a
//     name (name), a path (path), a host as ssh writes it (target), a text of the config
//     (text), the lines a help text wraps into (paragraph), the keys of an action (keys).
//     Where Twin cuts a whole line that holds one value ("Owner of NAME"), the cut stays
//     the line's and the value is found in what is left (inside). Two values on a row are
//     two texts, with Twin's separator outside both. The "…" of a cut is inside the text
//     it fell in, as in a pane's name, and outside at the left of a path that lost its
//     start, as in a header.
//   - Not marked, on purpose: a sentence that holds a name, built in the model or in an
//     error (a notice, an error, a line of the log, a question, a prompt's label, a job's
//     title and its errors). It is reordered by cellgrid's rule for loose text, which
//     keeps to the words of a phrase and so keeps a path's folders in their order, where
//     one field around the sentence would swap them.
//
// Which characters are right-to-left is asked of the unicode package and a short list,
// by blocks (rtlBlock, rtlWeak): Twin's own programs must not come to depend on a table of
// classes. What the marks need is that whatever the grid would turn round, Twin marks:
// TestBidiDirectionIsTheGrids holds direction to the grid's classes, every code point.

// bidiMarks says whether a view marks right-to-left text for the window: false, the zero
// value, marks nothing, which is twin-fm's.
type bidiMarks bool

const (
	bidiOff bidiMarks = false
	bidiOn  bidiMarks = true
)

// The marks: SDS with its parameter.
const (
	sdsLTR = "\x1b[1]"
	sdsRTL = "\x1b[2]"
	sdsEnd = "\x1b[0]"
)

// rtlBlock reports whether r is in a block of right-to-left scripts: Hebrew, Arabic,
// Syriac, Thaana, N'Ko and the others up to U+08FF, their presentation forms, and the
// two ranges of the supplementary plane Unicode keeps for such scripts.
func rtlBlock(r rune) bool {
	switch {
	case r < 0x0590:
		return false
	case r <= 0x08ff, r >= 0xfb1d && r <= 0xfdff, r >= 0xfe70 && r <= 0xfeff:
		return true
	}
	return r >= 0x10800 && r <= 0x10fff || r >= 0x1e800 && r <= 0x1efff
}

// rtlWeak are the characters of those blocks that are no text of a direction, besides the
// combining marks: digits (the Arabic-Indic ones are numbers, not letters, to UAX #9),
// their separators and signs, ornaments, and code points that are no characters; as of
// Unicode 17, in order.
var rtlWeak = [...][2]rune{
	{0x0600, 0x0607}, {0x0609, 0x060a}, {0x060c, 0x060c}, {0x060e, 0x060f}, {0x0660, 0x066c}, {0x06dd, 0x06de},
	{0x06e9, 0x06e9}, {0x06f0, 0x06f9}, {0x07f6, 0x07f9}, {0x0890, 0x0891}, {0x08e2, 0x08e2}, {0xfb29, 0xfb29},
	{0xfbc3, 0xfbd2}, {0xfd3e, 0xfd4f}, {0xfd90, 0xfd91}, {0xfdc8, 0xfdef}, {0xfdfd, 0xfdff}, {0xfeff, 0xfeff},
	{0x1091f, 0x1091f}, {0x10b39, 0x10b3f}, {0x10d30, 0x10d39}, {0x10d40, 0x10d49}, {0x10d6e, 0x10d6e},
	{0x10e60, 0x10e7e}, {0x10ed0, 0x10ed8}, {0x1eef0, 0x1eef1},
}

// rtlStrong reports whether r is a character read from the right: a letter, a digit of
// N'Ko or a mark of punctuation of a right-to-left script, the classes R and AL of
// UAX #9. Not a combining mark, which is what its letter is, nor a character of rtlWeak.
func rtlStrong(r rune) bool {
	if !rtlBlock(r) {
		return r == 0x200f // The right-to-left mark, which safeText never lets through
	}
	if unicode.Is(unicode.M, r) {
		return false
	}
	for _, w := range rtlWeak {
		if r <= w[1] {
			return r < w[0]
		}
	}
	return true
}

// ltrLetter reports whether r is a letter read from the left. The modifier letters are
// left out: Unicode has many of them as symbols of no direction.
func ltrLetter(r rune) bool {
	if r < utf8.RuneSelf {
		return r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z'
	}
	return !rtlBlock(r) && unicode.IsLetter(r) && !unicode.Is(unicode.Lm, r)
}

// direction looks through s for the characters that have a direction: rtl says it has one
// read from the right, and first that no letter read from the left comes before it.
func direction(s string) (rtl, first bool) {
	rtl, first, _ = directionAfter(s, false)
	return rtl, first
}

// directionAfter is direction for s, a part of a text that goes on: found says a letter
// read from the left came before s, and after says one has by its end.
func directionAfter(s string, found bool) (rtl, first, after bool) {
	for _, r := range s {
		switch {
		case r < 0x0590:
			found = found || ltrLetter(r)
		case rtlStrong(r):
			return true, !found, found
		case !found && ltrLetter(r):
			found = true
		}
	}
	return false, false, found
}

// marked is s between start and the end mark, the one place a text gets its marks. A mark
// never stands inside a grapheme cluster: the text before s and after it is drawn where
// the marks are not there (twin-fm, and every width Twin lays out by), and a mark between
// two characters that are one cluster would make them two, of other cells. So what s
// starts with that joins the character before it (a combining or spacing mark, a joiner,
// a variation selector, an emoji modifier) stays before the start, and what it ends with
// that joins the character after it (a prepended mark) stays after the end: they are
// outside the text, parts of the neighbours' cells, as they are without the marks.
// Nothing inside s is touched, so its own clusters are what they were. A text of nothing
// else gets no mark. What joins is asked of the clustering the widths are counted with
// (ansi.StringWidth's), with a letter for the neighbour: Twin puts a text after "/", a
// blank, a digit, "…" or "[" and before "/", ":", a blank, "@" or "]", none of which
// joins otherwise. Two marked texts never stand side by side with nothing between them.
func marked(start, s string) string {
	lead, trail := joinedEnds(s)
	if lead+trail >= len(s) {
		return s
	}
	if lead == 0 && trail == 0 {
		return start + s + sdsEnd
	}
	return s[:lead] + start + s[lead:len(s)-trail] + sdsEnd + s[len(s)-trail:]
}

// joinedEnds is how many bytes at the start of s are of the cluster of a character before
// s, and how many at its end are of the cluster of a character after it.
func joinedEnds(s string) (lead, trail int) {
	if s == "" {
		return 0, 0
	}
	if _, size := utf8.DecodeRuneInString(s); joinsLetter(s[:size], false) { // Seldom: then the cluster is measured whole
		first, _ := ansi.FirstGraphemeCluster("a"+s, ansi.GraphemeWidth)
		lead = len(first) - 1
	}
	for lead+trail < len(s) {
		_, size := utf8.DecodeLastRuneInString(s[:len(s)-trail])
		if !joinsLetter(s[len(s)-trail-size:len(s)-trail], true) {
			break
		}
		trail += size
	}
	return lead, trail
}

// joinsLetter reports whether c, one character, is of one cluster with a letter beside
// it: after it (c joins what is before it), or with before set, before it. An ASCII
// character never is.
func joinsLetter(c string, before bool) bool {
	if c == "" || c[0] < utf8.RuneSelf {
		return false
	}
	var probe [utf8.UTFMax + 1]byte
	if before {
		n := copy(probe[:], c)
		probe[n] = 'a'
		first, _ := ansi.FirstGraphemeCluster(probe[:n+1], ansi.GraphemeWidth)
		return len(first) > n
	}
	probe[0] = 'a'
	n := 1 + copy(probe[1:], c)
	first, _ := ansi.FirstGraphemeCluster(probe[:n], ansi.GraphemeWidth)
	return len(first) > 1
}

// text marks s as one text, read from the side of its first letter. It is s itself when
// the marks are off or s has no right-to-left character.
func (b bidiMarks) text(s string) string {
	if !b {
		return s
	}
	switch rtl, first := direction(s); {
	case !rtl:
		return s
	case first:
		return marked(sdsRTL, s)
	}
	return marked(sdsLTR, s)
}

// field marks s as one text whatever it holds, read from the side of its first letter and
// from the left when it has no right-to-left character at all: for a text that stands
// right beside what a click tells apart from it (see the top of the file). It is s itself
// when the marks are off or s is empty.
func (b bidiMarks) field(s string) string {
	if !b || s == "" {
		return s
	}
	if rtl, first := direction(s); rtl && first {
		return marked(sdsRTL, s)
	}
	return marked(sdsLTR, s)
}

// name marks s, the name of a file or a folder as it is cut to its cells, as one text.
// Every name Twin draws goes through here, a folder of a path too (path), so this is the
// one place that says how a name is read: from the side of its first letter.
func (b bidiMarks) name(s string) string { return b.text(s) }

// path marks each folder of the path s by itself, as a name, with the slashes outside
// the marks: a path is read from the left, folder after folder, in any script. So the
// "…" of a path cut at its start (truncateStart) stays at its left, outside the marks:
// it says the path's start is gone, whatever is left of the folder after it.
func (b bidiMarks) path(s string) string {
	if !b {
		return s
	}
	if rtl, _ := direction(s); !rtl {
		return s
	}
	if rest, cut := strings.CutPrefix(s, pathCut); cut {
		return pathCut + b.path(rest)
	}
	parts := strings.Split(s, "/")
	for i, p := range parts {
		parts[i] = b.name(p)
	}
	return strings.Join(parts, "/")
}

// entry marks s, what a pane shows for f, cut to its cells: its name, or for a search
// result its path below the folder searched.
func (b bidiMarks) entry(f file, s string) string {
	if f.Shown != "" {
		return b.path(s)
	}
	return b.name(s)
}

// inside marks the value in s, a line of Twin's that was made of the words before, a value
// and the words after, and then cut to its cells: what stands after before, and ahead of
// after when uncut says the cut took nothing (else the line's end is the value's, with the
// "…" of its cut), goes through mark; Twin's words stay outside. A line that lost its
// first words to the cut is s itself, left to the rule for unmarked text. So the cut is
// twin-fm's, of the whole line, and the value is still a text of its own: "Owner of א.txt",
// "New name for א.txt:".
func (b bidiMarks) inside(s, before, after string, uncut bool, mark func(string) string) string {
	rest, ok := strings.CutPrefix(s, before)
	if !bool(b) || !ok {
		return s
	}
	end := ""
	if value, ok := strings.CutSuffix(rest, after); ok && uncut {
		rest, end = value, after
	}
	return before + mark(rest) + end
}

// paragraph marks lines, the lines a text of its own was wrapped into (a plugin's help, as
// the config has it), each as a piece of the whole: read from the side of the first letter
// of whole, the text before it was wrapped, as a paragraph is. The blanks a box pads a
// line with stay outside. It returns lines itself, changed in place.
func (b bidiMarks) paragraph(lines []string, whole string) []string {
	if !b {
		return lines
	}
	rtl, first := direction(whole)
	if !rtl {
		return lines
	}
	start := sdsLTR
	if first {
		start = sdsRTL
	}
	for i, line := range lines {
		body := strings.TrimRight(line, " ")
		if has, _ := direction(body); has {
			lines[i] = marked(start, body) + line[len(body):]
		}
	}
	return lines
}

// keys marks s, the keys of an action as Twin lists them ("Alt+C F5"), as one text read
// from the left: the list is Twin's, in Twin's order, and only a key bound to a letter of
// a right-to-left script ([keys]) would turn the keys beside it round.
func (b bidiMarks) keys(s string) string {
	if !b {
		return s
	}
	if rtl, _ := direction(s); !rtl {
		return s
	}
	return marked(sdsLTR, s)
}

// target marks s, a host as ssh writes one, "user@host:port", or what is left of it once
// it is cut: the user and the host are each a name of its own, and the "@" and the ":"
// stay outside the marks, as a path's slashes do. It is read from the left in any script.
func (b bidiMarks) target(s string) string {
	if !b {
		return s
	}
	if rtl, _ := direction(s); !rtl {
		return s
	}
	var out strings.Builder
	for s != "" {
		i := strings.IndexAny(s, "@:")
		if i < 0 {
			out.WriteString(b.name(s))
			break
		}
		out.WriteString(b.name(s[:i]) + s[i:i+1])
		s = s[i+1:]
	}
	return out.String()
}

// pathCut is what stands for the start of a path that was cut (truncateStart).
const pathCut = "…"

// crumb marks s, a pane's directory as a border writes it (pane.breadcrumb): a path, a
// folder at a time, the "…" of one cut at its start outside. The label bytes after that
// are a name of their own, the archive's or the host's before the ":" of
// "x.zip:/in/side", or what is left of it; the last tail bytes are no path, what a search
// looked for; and the spaces at its end stay outside every mark, as a field's spaces at
// its end are drawn at its other end.
func (b bidiMarks) crumb(s string, label, tail int) string {
	if !b {
		return s
	}
	body := strings.TrimRight(s, " ")
	spaces := s[len(body):]
	start, end := "", ""
	if rest, cut := strings.CutPrefix(body, pathCut); cut {
		start, body = pathCut, rest
	}
	if tail > 0 && tail <= len(body) {
		body, end = body[:len(body)-tail], body[len(body)-tail:]
	}
	if label > 0 && label <= len(body) {
		start, body = start+b.name(body[:label]), body[label:]
	}
	return start + b.path(body) + end + spaces
}

// lines is lines, the lines a marked text was wrapped into, with every mark whole on its
// line: wrapping leaves a text that goes over a line's end with its start on one line and
// its end on another, so each such line gets the end, and the next one the same start.
// The pieces of a wrapped name are thus all read from the side the name is. A line stands
// between blanks, the indent before it and the padding after it, so here too a start goes
// after what the line begins with that joins a blank, and an end before what it ends
// with that does (marked): wrapping breaks a line between an ASCII character and a mark
// on it, and after a blank it drops. It returns lines itself, changed in place.
func (b bidiMarks) lines(lines []string) []string {
	if !b {
		return lines
	}
	open := "" // The start of the text that goes on from the line before
	for i, line := range lines {
		next := open
		for at := 0; ; {
			j := strings.Index(line[at:], sdsEnd[:2])
			if j < 0 || at+j+len(sdsEnd) > len(line) {
				break
			}
			switch mark := line[at+j : at+j+len(sdsEnd)]; mark {
			case sdsLTR, sdsRTL:
				next = mark
			case sdsEnd:
				next = ""
			}
			at += j + 2
		}
		lead, trail := joinedEnds(line)
		if lead+trail > len(line) {
			trail = len(line) - lead
		}
		body := line[lead : len(line)-trail]
		if open != "" {
			if rest, ended := strings.CutPrefix(body, sdsEnd); ended {
				body = rest // The text ended with the line before: no field of nothing
			} else {
				body = open + body
			}
		}
		if next != "" {
			if rest, started := strings.CutSuffix(body, next); started {
				body = rest // The text starts with the next line
			} else {
				body += sdsEnd
			}
		}
		lines[i], open = line[:lead]+body+line[len(line)-trail:], next
	}
	return lines
}

// whole is s, rows of a frame as a box drew them, with every row whose marks are not
// whole drawn without them: a start, then its end, in turn, and none open at the row's end.
// A Lip Gloss box wraps a row it measures wider than itself, and it measures a blank or
// another ASCII character with a spacing mark on it as two cells where the widths Twin
// lays out by (ansi.StringWidth) count one: the start of a text then stays on one row and
// its end goes to the next, and a field open at a row's end runs over the box's border
// and whatever is drawn beside it. So what a box made of its rows is looked at, not
// foretold: marks are kept only on a row that has them whole, and a row that has not is
// left to the rule for unmarked text, which stops at a border. It is twin-fm's row either
// way. panesView does this for each box, and render for the frame.
func (b bidiMarks) whole(s string) string {
	if !b {
		return s
	}
	var out strings.Builder // Written only from the first row that is changed
	changed := false
	for start := 0; ; {
		end := len(s)
		if i := strings.IndexByte(s[start:], '\n'); i >= 0 {
			end = start + i
		}
		row := s[start:end]
		switch {
		case !marksWhole(row):
			if !changed {
				out.Grow(len(s))
				out.WriteString(s[:start])
				changed = true
			}
			out.WriteString(withoutMarks(row))
		case changed:
			out.WriteString(row)
		}
		if end == len(s) {
			break
		}
		if changed {
			out.WriteByte('\n')
		}
		start = end + 1
	}
	if !changed {
		return s
	}
	return out.String()
}

// unmark takes the marks out of a text, in one pass.
var unmark = strings.NewReplacer(sdsRTL, "", sdsLTR, "", sdsEnd, "")

// withoutMarks is row with no mark left in it. Taking a mark out can bring the bytes on its
// two sides together into another one (a start cut short just before a mark), so it is
// done until nothing changes; every pass that changes the row shortens it.
func withoutMarks(row string) string {
	for {
		clean := unmark.Replace(row)
		if clean == row {
			return row
		}
		row = clean
	}
}

// marksWhole reports whether the marks of row are a start and its end, in turn, with
// none open at its end.
func marksWhole(row string) bool {
	open := false
	for i := 0; ; i += 2 {
		j := strings.Index(row[i:], sdsEnd[:2])
		if j < 0 {
			return !open
		}
		if i += j; i+3 >= len(row) || row[i+3] != ']' {
			continue
		}
		switch row[i+2] {
		case sdsLTR[2], sdsRTL[2]:
			if open {
				return false
			}
			open = true
		case sdsEnd[2]:
			if !open {
				return false
			}
			open = false
		}
	}
}

// bidiOn reports whether the window is to put right-to-left text into its visual order:
// [gui] bidi, true when not set.
func (c guiConfig) bidiOn() bool { return c.Bidi == nil || *c.Bidi }

// bidi is how the model's views mark right-to-left text: not at all outside a session.
func (m *model) bidi() bidiMarks { return bidiMarks(m.onScreen.on && m.cfg.GUI.bidiOn()) }
