package twin

import (
	"strings"
	"unicode"
	"unicode/utf8"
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
//     border, a join and MaxWidth leave it where it is (TestBidiMarksSurvive). Wrapping
//     does not: a text that is wrapped is marked line by line after it, never before.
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
//   - Text that is not marked yet (the header, the status line, the viewer, dialogs and
//     text fields) is reordered by cellgrid's rule for loose text, which keeps to the
//     words of a phrase.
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
	found := false // A letter read from the left came first
	for _, r := range s {
		switch {
		case r < 0x0590:
			found = found || ltrLetter(r)
		case rtlStrong(r):
			return true, !found
		case !found && ltrLetter(r):
			found = true
		}
	}
	return false, false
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
		return sdsRTL + s + sdsEnd
	}
	return sdsLTR + s + sdsEnd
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
		return sdsRTL + s + sdsEnd
	}
	return sdsLTR + s + sdsEnd
}

// path marks each folder of the path s by itself, as text does, with the slashes outside
// the marks: a path is read from the left, folder after folder, in any script.
func (b bidiMarks) path(s string) string {
	if !b {
		return s
	}
	if rtl, _ := direction(s); !rtl {
		return s
	}
	parts := strings.Split(s, "/")
	for i, p := range parts {
		parts[i] = b.text(p)
	}
	return strings.Join(parts, "/")
}

// bidiOn reports whether the window is to put right-to-left text into its visual order:
// [gui] bidi, true when not set.
func (c guiConfig) bidiOn() bool { return c.Bidi == nil || *c.Bidi }

// bidi is how the model's views mark right-to-left text: not at all outside a session.
func (m *model) bidi() bidiMarks { return bidiMarks(m.onScreen.on && m.cfg.GUI.bidiOn()) }
