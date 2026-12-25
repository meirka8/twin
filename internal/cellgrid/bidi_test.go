package cellgrid

import (
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// The marks of a field, as a frame writes them.
const (
	ltrMark = "\x1b[1]"
	rtlMark = "\x1b[2]"
	endMark = "\x1b[0]"
)

// rtl and ltr are s as a field read from the right, and from the left.
func rtl(s string) string { return rtlMark + s + endMark }
func ltr(s string) string { return ltrMark + s + endMark }

// visual is the frame as it is seen: parsed at the size it fills, in visual order.
func visual(tb testing.TB, frame string) *Grid {
	tb.Helper()
	w, h := naturalSize(frame)
	g := Parse(frame, w, h)
	if g.Skipped != 0 {
		tb.Fatalf("%q: %d things of the frame are left out", frame, g.Skipped)
	}
	g.ToVisual(new(Bidi))
	checkShape(tb, g)
	return g
}

// reversed is s with its characters in the other order: how a word of Hebrew is seen from
// the left.
func reversed(s string) string {
	r := []rune(s)
	slices.Reverse(r)
	return string(r)
}

// bidiCase is a line of testdata/bidi/cases.txt.
type bidiCase struct {
	base   uint8
	text   []rune
	levels []uint8
	order  []int32
}

// bidiCases reads testdata/bidi/cases.txt: what GNU FriBidi makes of each text.
func bidiCases(tb testing.TB) []bidiCase {
	tb.Helper()
	data, err := os.ReadFile("testdata/bidi/cases.txt")
	if err != nil {
		tb.Fatal(err)
	}
	var out []bidiCase
	for n, line := range strings.Split(strings.TrimSpace(string(data)), "\n") {
		if strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, ";")
		if len(parts) != 4 || parts[0] != "L" && parts[0] != "R" {
			tb.Fatalf("line %d: %q", n+1, line)
		}
		c := bidiCase{}
		if parts[0] == "R" {
			c.base = 1
		}
		for _, f := range strings.Fields(parts[1]) {
			r, err := strconv.ParseInt(f, 16, 32)
			if err != nil {
				tb.Fatalf("line %d: %v", n+1, err)
			}
			c.text = append(c.text, rune(r))
		}
		for _, f := range strings.Fields(parts[2]) {
			lv, err := strconv.Atoi(f)
			if err != nil {
				tb.Fatalf("line %d: %v", n+1, err)
			}
			c.levels = append(c.levels, uint8(lv))
		}
		for _, f := range strings.Fields(parts[3]) {
			at, err := strconv.Atoi(f)
			if err != nil {
				tb.Fatalf("line %d: %v", n+1, err)
			}
			c.order = append(c.order, int32(at))
		}
		if len(c.levels) != len(c.text) || len(c.order) != len(c.text) {
			tb.Fatalf("line %d: %d characters, %d levels, %d places", n+1, len(c.text), len(c.levels), len(c.order))
		}
		out = append(out, c)
	}
	if len(out) < 2000 {
		tb.Fatalf("%d cases", len(out))
	}
	return out
}

// classNames are the classes as UAX #9 writes them.
var classNames = [...]string{cL: "L", cR: "R", cAL: "AL", cEN: "EN", cES: "ES", cET: "ET", cAN: "AN", cCS: "CS", cNSM: "NSM", cBN: "BN", cB: "B", cS: "S", cWS: "WS", cON: "ON"}

// The rules give every text of testdata/bidi/cases.txt the levels and the visual order
// GNU FriBidi gives it, at both base directions: some 2000 texts, a character an item,
// those written by hand for each rule and those made at random of characters of every
// class. Every level is compared, a boundary neutral's too, and the whole order. FriBidi
// is no oracle for a mark after a bracket: those texts are not in the file (make.py), and
// TestBidiMarkAfterBracket has them.
func TestBidiCases(t *testing.T) {
	var b Bidi
	classes := map[class]int{}
	failed := 0
	for _, c := range bidiCases(t) {
		b.items, b.runes, b.orig = b.items[:0], b.runes[:0], b.orig[:0]
		var names []string
		for i, r := range c.text {
			k := classOf(r)
			classes[k]++
			names = append(names, classNames[k])
			b.items, b.runes, b.orig = append(b.items, int32(i)), append(b.runes, r), append(b.orig, k)
		}
		b.resolve(c.base)
		if !slices.Equal(b.level, c.levels) || !slices.Equal(b.order, c.order) {
			if failed++; failed <= 10 {
				t.Errorf("%q at base %d (%s):\nlevels %v\n  want %v\norder  %v\n  want %v", string(c.text), c.base, strings.Join(names, " "), b.level, c.levels, b.order, c.order)
			}
		}
	}
	if failed > 10 {
		t.Errorf("and %d more", failed-10)
	}
	for k, name := range classNames {
		if class(k) != cB && classes[class(k)] < 100 {
			t.Errorf("the cases have %d characters of the class %s", classes[class(k)], name)
		}
	}
}

// resolved are the levels and the visual order the rules give text at base, a character
// an item.
func resolved(text string, base uint8) (levels []uint8, order []int32) {
	var b Bidi
	for i, r := range []rune(text) {
		b.items, b.runes, b.orig = append(b.items, int32(i)), append(b.runes, r), append(b.orig, classOf(r))
	}
	b.resolve(base)
	return b.level, b.order
}

// A combining mark after a bracket. W1 makes the mark a neutral, the bracket is one still,
// and BD16 pairs brackets by what they are then: so the pair that follows an unmatched
// bracket and its mark is a pair, and takes the direction of the text before it (N0). GNU
// FriBidi 1.0.18 leaves the last bracket of the first two texts at the base's level, where
// UAX #9, and golang.org/x/text's reference implementation of it, give what is here; so
// such texts are no part of cases.txt. The others are what all three agree on.
func TestBidiMarkAfterBracket(t *testing.T) {
	for _, tc := range []struct {
		text   string
		base   uint8
		levels []uint8
		order  []int32
	}{
		{"ב)\u0301(א)", 0, []uint8{1, 1, 1, 1, 1, 1}, []int32{5, 4, 3, 2, 1, 0}},
		{"ב]\u0301(א)", 0, []uint8{1, 1, 1, 1, 1, 1}, []int32{5, 4, 3, 2, 1, 0}},
		{"ב)\u0301(א)", 1, []uint8{1, 1, 1, 1, 1, 1}, []int32{5, 4, 3, 2, 1, 0}},
		{"ב)(א)", 0, []uint8{1, 1, 1, 1, 1}, []int32{4, 3, 2, 1, 0}},
		{"ב(\u0301א)", 0, []uint8{1, 1, 1, 1, 1}, []int32{4, 3, 2, 1, 0}},
		{"בx\u0301(א)", 0, []uint8{1, 0, 0, 0, 1, 0}, []int32{0, 1, 2, 3, 4, 5}},
		{"בx\u0301(א)", 1, []uint8{1, 2, 2, 1, 1, 1}, []int32{5, 4, 3, 1, 2, 0}},
		// N0's last sentence: the mark on a bracket that took a direction takes it too.
		{"a(\u0301א)\u0301 b", 1, []uint8{2, 1, 1, 1, 1, 1, 1, 2}, []int32{7, 6, 5, 4, 3, 2, 1, 0}},
		{"(\u0301א)", 0, []uint8{0, 0, 1, 0}, []int32{0, 1, 2, 3}},
	} {
		if levels, order := resolved(tc.text, tc.base); !slices.Equal(levels, tc.levels) || !slices.Equal(order, tc.order) {
			t.Errorf("%+q at base %d: levels %v and order %v, want %v and %v", tc.text, tc.base, levels, order, tc.levels, tc.order)
		}
	}
}

// U+2329 and U+232A are the same brackets as U+3008 and U+3009 (BD16: canonical
// equivalents pair with each other), so any opening one of the four pairs with any closing
// one, and with no other bracket. A pair after Hebrew, around Hebrew, is read from the
// right with it; a bracket with no pair before a Latin letter stays where it is.
func TestBidiCanonicalBrackets(t *testing.T) {
	if canonical(0x2329) != 0x3008 || canonical(0x232a) != 0x3009 || canonical(0x3008) != 0x3008 || canonical(0x3009) != 0x3009 || canonical('(') != '(' {
		t.Errorf("canonical: %U %U %U %U", canonical(0x2329), canonical(0x232a), canonical(0x3008), canonical(0x3009))
	}
	mirrored := map[rune]string{0x2329: "\u232a", 0x232a: "\u2329", 0x3008: "\u3009", 0x3009: "\u3008"}
	for _, open := range []rune{0x2329, 0x3008} {
		for _, shut := range []rune{0x232a, 0x3009} {
			frame := ltr("א " + string(open) + "ב" + string(shut) + " c")
			if got, want := visual(t, frame).Plain(), mirrored[shut]+"ב"+mirrored[open]+" א c"; got != want {
				t.Errorf("%+q is seen as %+q, want the pair turned round with the Hebrew: %+q", frame, got, want)
			}
		}
		for _, shut := range []rune{')', ']', 0x300d} {
			frame := ltr("א " + string(open) + "ב" + string(shut) + " c")
			if got, want := visual(t, frame).Plain(), "ב"+mirrored[open]+" א"+string(shut)+" c"; got != want {
				t.Errorf("%+q is seen as %+q, want no pair: %+q", frame, got, want)
			}
		}
	}
}

// A mark is ESC [ … ] and nothing else: the same parameters after the 8-bit CSI byte
// 0x9B, which Twin never writes and safeText never lets through, are a sequence the grid
// does not know, counted like any other, and make no field.
func TestMarkOnlyAfterESC(t *testing.T) {
	for frame, skipped := range map[string]int{
		"\x9b2]אב\x9b0]cd": 2, "ab\x9b2]אב": 1, "\x9b1]ab\x9b]": 2, "\x1b[2]אב\x9b0]cd": 1, "\x9b2]אב\x1b[0]cd": 1,
		"\x1b\x9b2]אב": 2, "\x1b[2\x9b]אב": 2,
	} {
		g := Parse(frame, 8, 1)
		checkShape(t, g)
		fields := slices.Clone(g.Fields(0))
		if strings.HasPrefix(frame, "\x1b[2]") { // Its own start is a mark, and the row's end its end
			if len(fields) != 1 || fields[0] != (Field{0, 4, true}) || g.Skipped != skipped {
				t.Errorf("%+q: the fields %v, %d skipped; want the one ESC [ began, and %d", frame, fields, g.Skipped, skipped)
			}
			continue
		}
		if len(fields) != 0 || g.Skipped != skipped {
			t.Errorf("%+q: the fields %v, %d skipped; want none, and %d", frame, fields, g.Skipped, skipped)
		}
		was := Parse(frame, 8, 1)
		g.ToVisual(new(Bidi))
		if text := g.Plain(); !strings.Contains(text, "בא") && strings.Contains(was.Plain(), "אב") {
			t.Errorf("%+q: its Hebrew is not turned round as loose text: %q", frame, text)
		}
	}
}

// The table of classes: a few characters by hand, every right-to-left character in the
// blocks ParseInto notes a row for, and the ASCII table as the ranges have it.
func TestBidiClasses(t *testing.T) {
	for r, want := range map[rune]class{
		'a': cL, 'Z': cL, 'я': cL, '日': cL, 'א': cR, 'ת': cR, '\u05be': cR, 'ا': cAL, 'ي': cAL, '\ufb1d': cR, '\ufe8d': cAL,
		'0': cEN, '9': cEN, '٣': cAN, '+': cES, '-': cES, '#': cET, '$': cET, '%': cET, '°': cET, ',': cCS, '.': cCS, ':': cCS, '/': cCS,
		'\u0301': cNSM, '\u05b8': cNSM, '\u00ad': cBN, '\u200b': cBN, '\t': cS, ' ': cWS, '(': cON, '!': cON, '…': cON, '│': cON, '→': cON,
		'\u202b': cBN, '\u202e': cBN, '\u202c': cBN, '\u2067': cON, '\u2069': cON, '\u200f': cR, '\u200e': cL, '\U0010eeee': cL,
		unicode.ReplacementChar: cON, 0x10ffff: cBN, -1: cL,
	} {
		if got := classOf(r); got != want {
			t.Errorf("%U is %s, want %s", r, classNames[got], classNames[want])
		}
	}
	if major, _, _ := strings.Cut(bidiUnicode, "."); len(major) != 2 {
		t.Errorf("the tables are of Unicode %q", bidiUnicode)
	}
	for r := rune(0); r <= unicode.MaxRune; r++ {
		k := rangeClass(r)
		if classOf(r) != k {
			t.Fatalf("%U is %s by the ranges and %s by classOf", r, classNames[k], classNames[classOf(r)])
		}
		if (k == cR || k == cAL || k == cAN) && utf8.ValidRune(r) && !mayBeRTL(string(r)) {
			t.Fatalf("%U is %s, and a row that holds it would not be looked at", r, classNames[k])
		}
	}
	for _, s := range []string{"", "a", "é", "я", "│", "→", "日", "😀", "\u0301", "\xd7", "\xff"} {
		if mayBeRTL(s) {
			t.Errorf("%q may be right-to-left", s)
		}
	}
	// The mirrors: in order, each the mirror of its mirror, a bracket's pair the other kind.
	for i, m := range mirrors {
		to, size := utf8.DecodeRuneInString(m.to)
		back := mirrorOf(to)
		if i > 0 && mirrors[i-1].r >= m.r || size != len(m.to) || back == nil || back.to != string(m.r) || back.bracket != -m.bracket || classOf(m.r) != cON {
			t.Errorf("the mirror %U: %+v, and back %+v", m.r, m, back)
		}
	}
	if m := mirrorOf('('); m == nil || m.to != ")" || m.bracket != 1 || mirrorOf('a') != nil || mirrorOf(-1) != nil {
		t.Errorf("the mirror of ( is %+v", m)
	}
}

// What each rule does, seen: a field at its base direction, written in the order it is
// read and compared with what is seen from the left. Hebrew letters are written in the
// tests through reversed where it helps the reading.
func TestBidiRules(t *testing.T) {
	const (
		shalom = "שלום" // Seen: םולש
		olam   = "עולם"
		doch   = "דוח"
	)
	for _, tc := range []struct {
		name, frame, want string
	}{
		{"a word", rtl(shalom), reversed(shalom)},
		{"two words", rtl(shalom + " " + olam), reversed(olam) + " " + reversed(shalom)},
		{"a field read from the left keeps its words in place", ltr(shalom + " " + olam + " x"), reversed(olam) + " " + reversed(shalom) + " x"},
		{"Latin in Hebrew", rtl(shalom + " world " + olam), reversed(olam) + " world " + reversed(shalom)},
		{"Hebrew in Latin", ltr("hello " + shalom + " world"), "hello " + reversed(shalom) + " world"},
		// W7, I1, I2: a number after Hebrew keeps its digits' order and stands to its left.
		{"a number after Hebrew", rtl(doch + " 2024"), "2024 " + reversed(doch)},
		{"a name with an extension", rtl(doch + " 2024.pdf"), "pdf.2024 " + reversed(doch)},
		{"the same read from the left", ltr(doch + " 2024.pdf"), "2024 " + reversed(doch) + ".pdf"},
		{"an extension alone", rtl("א.exe"), "exe.א"},
		{"a number first", rtl("2024 " + doch), reversed(doch) + " 2024"},
		// W4: a separator between two digits is of the number; W5: so is a terminator beside it.
		{"a decimal point", rtl(doch + " 1.5"), "1.5 " + reversed(doch)},
		{"a thousands separator", rtl(doch + " 1,234.5"), "1,234.5 " + reversed(doch)},
		{"a percent sign", rtl(doch + " 50%"), "50% " + reversed(doch)},
		{"a currency sign", rtl(doch + " $5"), "$5 " + reversed(doch)},
		{"a minus between numbers", rtl("א 1-2 ב"), "ב 1-2 א"},
		// W6: a separator that is not between two digits is a neutral, and takes the text's direction.
		{"a point after a number", rtl(doch + " 5. " + shalom), reversed(shalom) + " .5 " + reversed(doch)},
		{"a colon between numbers", rtl("12:30"), "12:30"},
		// W2: after an Arabic letter a European number is an Arabic one, and a minus between two is no part of them.
		{"Arabic with a range", rtl("ا 1-2"), "2-1 ا"},
		{"Hebrew with a range", rtl("א 1-2"), "1-2 א"},
		// N1, N2: neutrals between two texts of a direction take it, others the base's.
		{"a hyphen between Hebrew", rtl("א-ב"), "ב-א"},
		{"a space between Hebrew and Latin", rtl("א b"), "b א"},
		{"punctuation at the end", rtl(shalom + "!"), "!" + reversed(shalom)},
		{"punctuation at the end, read from the left", ltr(shalom + "!"), reversed(shalom) + "!"},
		{"punctuation at the start", rtl("!" + shalom), reversed(shalom) + "!"},
		{"an ellipsis in a cut name", rtl("של…ום.txt"), "txt.םו…לש"},
		// N0 and L4: brackets are a pair, and are mirrored where the text runs from the right.
		{"brackets around a number", rtl("תמונה (3).jpg"), "jpg.(3) " + reversed("תמונה")},
		{"brackets around Hebrew", rtl("א (ב) ג"), "ג (ב) א"},
		{"brackets around Latin in Hebrew", rtl("א (b) ג"), "ג (b) א"},
		{"brackets around Hebrew in Latin", ltr("a (ב) c"), "a (ב) c"},
		{"brackets around Hebrew after Hebrew, read from the left", ltr("א (ב) c"), "(ב) א c"},
		{"square and curly", rtl("א [ב] {ג}"), "{ג} [ב] א"},
		{"nested", rtl("א [b (ג) d] ה"), "ה [d (ג) b] א"}, // b and d are each a word of their own in the Hebrew
		{"a bracket with no pair", rtl("א) ב"), "ב (א"},
		{"angle quotes", rtl("«א» <ב>"), "<ב> «א»"},
		// L1: spaces at the end are at the base's level, so they are at its end.
		{"spaces at the end", rtl(shalom + "  "), "  " + reversed(shalom)},
		{"spaces at the end, read from the left", ltr(shalom+"  ") + "|", reversed(shalom) + "  |"},
		// W1: a mark by itself is what the character before it is.
		{"a mark in a cell of its own", rtl("א") + "\x1b[m" + rtl("\u05b8ב"), "א\u05b8ב"},
	} {
		if got := visual(t, tc.frame).Plain(); got != tc.want {
			t.Errorf("%s: %q is seen as %q, want %q", tc.name, tc.frame, got, tc.want)
		}
	}
}

// Fields: what ParseInto reads of the marks.
func TestFields(t *testing.T) {
	type fields = []Field
	for _, tc := range []struct {
		name, frame string
		w           int
		want        fields
		skipped     int
	}{
		{"none", "abc", 5, nil, 0},
		{"both directions", "a" + rtl("bc") + " " + ltr("d"), 8, fields{{1, 3, true}, {4, 5, false}}, 0},
		{"the end with no parameter", "\x1b[2]ab\x1b[]c", 5, fields{{0, 2, true}}, 0},
		{"open at the end of the row", "a\x1b[2]bc", 6, fields{{1, 3, true}}, 0},
		{"an end with no start", "ab" + endMark + "c", 5, nil, 0},
		{"a start in a field ends it", rtlMark + "ab" + ltrMark + "cd" + endMark + "e" + endMark, 8, fields{{0, 2, true}, {2, 4, false}}, 0},
		{"of no cell", "a" + rtlMark + endMark + "b" + ltrMark + "\x1b[1m" + endMark, 5, nil, 0},
		{"of a wide cluster", rtl("日本"), 6, fields{{0, 4, true}}, 0},
		{"cut by the width", "ab" + rtl("cdef") + "g", 4, fields{{2, 4, true}}, 0},
		{"cut with a wide cluster", "abc" + rtl("日本"), 4, fields{{3, 4, true}}, 0},
		{"past the width", "abcd" + rtl("ef"), 4, nil, 0},
		{"around styles", "\x1b[1m" + rtlMark + "\x1b[31ma\x1b[mb" + endMark + "\x1b[m", 4, fields{{0, 2, true}}, 0},
		{"not a mark: another parameter", "\x1b[3]ab\x1b[0]", 4, nil, 1},
		{"not a mark: two parameters", "\x1b[2;1]ab", 4, nil, 1},
		{"not a mark: a longer number", "\x1b[02]ab", 4, nil, 1},
		{"not a mark: an intermediate byte", "\x1b[2 ]ab", 4, nil, 1},
		{"not a mark: a private prefix", "\x1b[?2]ab", 4, nil, 1},
		{"not a mark: an OSC", "\x1b]2;ab\x07cd", 4, nil, 1},
	} {
		g := Parse(tc.frame, tc.w, 1)
		checkShape(t, g)
		if got := g.Fields(0); !slices.Equal(got, tc.want) || g.Skipped != tc.skipped {
			t.Errorf("%s: %q gives the fields %v and skips %d, want %v and %d", tc.name, tc.frame, got, g.Skipped, tc.want, tc.skipped)
		}
		// A mark takes no column and changes no cell.
		plain := Parse(strings.NewReplacer(rtlMark, "", ltrMark, "", endMark, "", "\x1b[]", "").Replace(tc.frame), tc.w, 1)
		if tc.skipped == 0 && !g.Equal(plain) {
			t.Errorf("%s: the cells differ from those of the frame without its marks: %s", tc.name, firstDifference(g, plain))
		}
	}
	// Each row has its own, a field ends with its row, and the next frame starts with none.
	g := Parse("ab\n"+rtlMark+"cd\nef"+endMark+"\n"+ltr("g")+ltr("h"), 3, 5)
	for y, want := range []fields{nil, {{0, 2, true}}, nil, {{0, 1, false}, {1, 2, false}}, nil} {
		if got := g.Fields(y); !slices.Equal(got, want) {
			t.Errorf("row %d has the fields %v, want %v", y, got, want)
		}
	}
	if g.Fields(-1) != nil || g.Fields(5) != nil || g.Skipped != 0 {
		t.Errorf("fields outside the grid, or %d skipped", g.Skipped)
	}
	ParseInto(g, "xy", 3, 5)
	for y := range 5 {
		if got := g.Fields(y); len(got) != 0 {
			t.Errorf("after a frame with no mark, row %d has the fields %v", y, got)
		}
	}
}

// Text that no field covers: its base is left to right, and nothing crosses a border, a
// column of blanks, a slash, a bar, an arrow, a picture or a field.
func TestBidiLoose(t *testing.T) {
	const a, b = "אב", "גד" // Seen: בא, דג
	for _, tc := range []struct {
		name, frame, want string
	}{
		{"a word", "x " + a + " y", "x " + reversed(a) + " y"},
		{"a phrase", a + " " + b + " end", reversed(b) + " " + reversed(a) + " end"},
		{"a name with its extension", a + " 12.txt", "12 " + reversed(a) + ".txt"},
		{"two blanks", a + "  " + b, reversed(a) + "  " + reversed(b)},
		{"three blanks", a + "   " + b, reversed(a) + "   " + reversed(b)},
		{"a slash", a + "/" + b, reversed(a) + "/" + reversed(b)},
		{"a bar", a + " | " + b, reversed(a) + " | " + reversed(b)},
		{"a box line", a + "│" + b, reversed(a) + "│" + reversed(b)},
		{"a line of a border", "─ " + a + " ─ " + b + " ─", "─ " + reversed(a) + " ─ " + reversed(b) + " ─"},
		{"a block element", a + "▌" + b, reversed(a) + "▌" + reversed(b)},
		{"an arrow", a + " → " + b, reversed(a) + " → " + reversed(b)},
		{"a field", a + " " + rtl(b+" 1") + " " + a, reversed(a) + " 1 " + reversed(b) + " " + reversed(a)},
		{"a field read from the left", a + ltr("x") + b, reversed(a) + "x" + reversed(b)},
		{"a size after a field", rtl(a) + " 1.5K", reversed(a) + " 1.5K"},
		{"a size after loose text", a + " 1.5K", "1.5 " + reversed(a) + "K"}, // Why names are marked
		{"no letter of the right", "abc 123 (x) → y", "abc 123 (x) → y"},
		// A separator is one by its first character: a spacing mark, a combining mark or a
		// variation selector that joined it is of its cell, and it ends the run all the same.
		{"a slash with a spacing mark", a + "/\u093e" + b, reversed(a) + "/\u093e" + reversed(b)},
		{"a slash with a combining mark", a + "/\u0301" + b, reversed(a) + "/\u0301" + reversed(b)},
		{"a bar with a combining mark", a + "|\u0301" + b, reversed(a) + "|\u0301" + reversed(b)},
		{"a box line with a combining mark", a + "│\u0301" + b, reversed(a) + "│\u0301" + reversed(b)},
		{"an arrow with a variation selector", a + "→\ufe0f" + b, reversed(a) + "→\ufe0f" + reversed(b)},
		{"an arrow with a variation selector, spaced", a + " ↔\ufe0f " + b, reversed(a) + " ↔\ufe0f " + reversed(b)},
		{"two blanks, a mark on the second", a + "  \u0301" + b, reversed(a) + "  \u0301" + reversed(b)},
		{"two blanks, a mark on the first", a + " \u0301 " + b, reversed(a) + " \u0301 " + reversed(b)},
		{"one blank with a mark is no separator", a + " \u0301" + b, reversed(b) + " \u0301" + reversed(a)},
		{"Arabic numbers alone", "٣٤ ٥٦", "٣٤ ٥٦"}, // Not UAX #9's order: see run
		{"Arabic numbers and symbols", "$٣٤-٥٦% 12 ٣٤", "$٣٤-٥٦% 12 ٣٤"},
		{"Arabic numbers in a field read from the left", ltr("a ٣٤%٥٦"), "a ٣٤%٥٦"},
		{"brackets are not mirrored at the left's level", "(" + a + ") x", "(" + reversed(a) + ") x"},
	} {
		if got := visual(t, tc.frame).Plain(); got != tc.want {
			t.Errorf("%s: %q is seen as %q, want %q", tc.name, tc.frame, got, tc.want)
		}
	}
}

// The cells: a wide cluster moves whole, a letter's marks are in its cell, every cell keeps
// its style, a field with a picture's cells is left alone, and a picture's cell ends a run.
func TestBidiCells(t *testing.T) {
	texts := func(g *Grid) []string {
		var out []string
		for _, c := range g.Row(0) {
			out = append(out, c.Text)
		}
		return out
	}
	// Wide clusters in a field read from the right: each with its continuation cell after it.
	g := visual(t, rtl("א日本ב"))
	if got, want := texts(g), []string{"ב", "日", "", "本", "", "א"}; !slices.Equal(got, want) {
		t.Errorf("wide clusters: %q, want %q", got, want)
	}
	g = visual(t, rtl("א😀ב"))
	if got, want := texts(g), []string{"ב", "😀", "", "א"}; !slices.Equal(got, want) {
		t.Errorf("an emoji: %q, want %q", got, want)
	}
	// Niqqud: with its letter.
	g = visual(t, rtl("שָׁלוֹם"))
	if got, want := texts(g), []string{"ם", "וֹ", "ל", "שָׁ"}; !slices.Equal(got, want) {
		t.Errorf("niqqud: %q, want %q", got, want)
	}
	// Styles: a cursor's block (reverse) on the second letter stays on that letter.
	g = visual(t, "\x1b[31m"+rtlMark+"א\x1b[7mב\x1b[27mג"+endMark+"\x1b[m x")
	row := g.Row(0)
	if row[0].Text != "ג" || row[1].Text != "ב" || row[2].Text != "א" || !row[1].Attrs.Has(Reverse) || row[0].Attrs.Has(Reverse) || row[2].Attrs.Has(Reverse) ||
		row[0].FG != Indexed(1) || row[2].FG != Indexed(1) || row[4].FG != Default {
		t.Errorf("styles: %s %s %s", describe(row[0]), describe(row[1]), describe(row[2]))
	}
	// A field that holds a placeholder is as it was; loose text stops at one.
	ph := "\x1b[38;2;0;0;7m" + placeholder + "\u0305\u0305\x1b[m"
	for _, frame := range []string{rtl("אב" + ph + "גד"), "אב" + ph + "גד"} {
		w, _ := naturalSize(frame)
		g, was := Parse(frame, w, 1), Parse(frame, w, 1)
		g.ToVisual(new(Bidi))
		marked := len(g.Fields(0)) > 0
		switch {
		case !g.Row(0)[2].Placeholder:
			t.Errorf("%q: the placeholder moved: %q", frame, texts(g))
		case marked && !g.Equal(was):
			t.Errorf("a field with a placeholder was reordered: %q", texts(g))
		case !marked && !slices.Equal(texts(g), []string{"ב", "א", g.Row(0)[2].Text, "ד", "ג"}):
			t.Errorf("loose text around a placeholder: %q", texts(g))
		}
	}
	// Twice is once, and the next frame is in the frame's order again.
	g = visual(t, rtl("אב"))
	g.ToVisual(new(Bidi))
	if got := g.Plain(); got != "בא" || !g.Visual() {
		t.Errorf("twice in visual order: %q", got)
	}
	ParseInto(g, rtl("אב"), 2, 1)
	if got := g.Plain(); got != "אב" || g.Visual() {
		t.Errorf("parsed again: %q", got)
	}
	// Rows past those the grid keeps a note of are all looked at.
	tall := strings.Repeat("x\n", rtlRowsKept+3) + "אב"
	g = Parse(tall, 2, rtlRowsKept+4)
	g.ToVisual(new(Bidi))
	if got := g.Row(rtlRowsKept + 3); got[0].Text != "ב" {
		t.Errorf("row %d is %q", rtlRowsKept+3, got[0].Text)
	}
}

// Moved is told of every cell that moved, and of no other.
func TestBidiMoved(t *testing.T) {
	frame := "ab " + rtl("אב 12") + " │ " + "גד x"
	w, _ := naturalSize(frame)
	g, was := Parse(frame, w, 1), Parse(frame, w, 1)
	src := make([]int, w)
	for x := range src {
		src[x] = x
	}
	b := Bidi{Moved: func(y, from, to int) {
		if y != 0 || src[to] != to {
			t.Errorf("moved %d to %d in row %d", from, to, y)
		}
		src[to] = from
	}}
	g.ToVisual(&b)
	if got, want := g.Plain(), "ab 12 בא │ דג x"; got != want {
		t.Fatalf("seen as %q, want %q", got, want)
	}
	if want := []int{0, 1, 2, 6, 7, 5, 4, 3, 8, 9, 10, 12, 11, 13, 14}; !slices.Equal(src, want) {
		t.Errorf("the cells came from %v, want %v", src, want)
	}
	for x, from := range src {
		if g.Row(0)[x] != was.Row(0)[from] {
			t.Errorf("column %d holds %s, column %d held %s", x, describe(g.Row(0)[x]), from, describe(was.Row(0)[from]))
		}
	}
}

// hebrewFrame is a 200×60 frame of two panes of Hebrew names, each a field, with sizes
// after them: what a folder of Hebrew files gives the grid.
func hebrewFrame(tb testing.TB) string {
	tb.Helper()
	names := []string{"דוח שנתי 2024.pdf", "תמונה (3).jpg", "מסמך חשוב.docx", "שלום עולם.txt", "קובץ ארוך מאוד עם שם.tar.gz", "IMG_2024 חופשה.jpg", "רשימה.md"}
	var b strings.Builder
	for y := range 60 {
		if y > 0 {
			b.WriteByte('\n')
		}
		for side := range 2 {
			name := names[(y+3*side)%len(names)]
			pad := 99 - 2 - 12 - len([]rune(name))
			fmt.Fprintf(&b, "│ \x1b[38;2;%d;200;90m%s\x1b[m%s \x1b[2m%4d\x1b[m \x1b[38;5;244m%s\x1b[m │", 100+y, rtl(name), strings.Repeat(" ", pad), 100+y, "-rw-r")
		}
	}
	frame := b.String()
	if w, h := naturalSize(frame); w != 200 || h != 60 {
		tb.Fatalf("the frame is %d×%d", w, h)
	}
	return frame
}

// Putting a frame into visual order allocates nothing once the memory is there, with or
// without right-to-left text, and a frame with none is left as it is.
func TestToVisualAllocations(t *testing.T) {
	for name, frame := range map[string]string{"Twin's screens": benchFrame(t), "no right-to-left text": benchFrameLTR(t), "Hebrew names": hebrewFrame(t)} {
		g, b := new(Grid), new(Bidi)
		ParseInto(g, frame, 200, 60)
		g.ToVisual(b)
		if n := testing.AllocsPerRun(20, func() {
			ParseInto(g, frame, 200, 60)
			g.ToVisual(b)
		}); n != 0 {
			t.Errorf("%s: parsing and reordering allocates %v times", name, n)
		}
		logical := Parse(frame, 200, 60)
		if g.Skipped != 0 || g.Equal(logical) != (name == "no right-to-left text") {
			t.Errorf("%s: skipped %d, and in the frame's order: %v", name, g.Skipped, g.Equal(logical))
		}
	}
}

// Every golden frame of Twin: in visual order it has the same cells in every row, a row
// with no right-to-left character is as it was, and the frames without one are untouched.
func TestToVisualGoldenFrames(t *testing.T) {
	changed := 0
	for _, gf := range goldenFrames(t) {
		w, h := naturalSize(gf.frame)
		g, was := Parse(gf.frame, w, h), Parse(gf.frame, w, h)
		g.ToVisual(new(Bidi))
		checkShape(t, g)
		for y := range h {
			row, old := g.Row(y), was.Row(y)
			hasRTL := slices.ContainsFunc(old, func(c Cell) bool {
				r, _ := utf8.DecodeRuneInString(c.Text)
				k := classOf(r)
				return k == cR || k == cAL
			})
			if !hasRTL {
				if !slices.Equal(row, old) {
					t.Errorf("%s: row %d has no right-to-left character and changed", gf.name, y)
				}
				continue
			}
			changed++
			if !sameCells(row, old) {
				t.Errorf("%s: row %d does not hold the cells it held", gf.name, y)
			}
		}
	}
	if changed < 20 {
		t.Errorf("%d rows of the golden frames have right-to-left text", changed)
	}
}

// unmirrored is c with the character it was before L4 mirrored it, when it is a mirror.
func unmirrored(c Cell) Cell {
	if r, size := utf8.DecodeRuneInString(c.Text); size == len(c.Text) && size > 0 {
		if m := mirrorOf(r); m != nil && m.to < c.Text {
			c.Text = m.to
		}
	}
	return c
}

// sameCells reports whether a and b hold the same cells in some order, a mirrored
// character counting as the one it mirrors.
func sameCells(a, b []Cell) bool {
	if len(a) != len(b) {
		return false
	}
	count := map[Cell]int{}
	for _, c := range a {
		count[unmirrored(c)]++
	}
	for _, c := range b {
		count[unmirrored(c)]--
	}
	for _, n := range count {
		if n != 0 {
			return false
		}
	}
	return true
}

func BenchmarkParseVisual200x60(b *testing.B) {
	for _, bc := range []struct {
		name  string
		frame string
	}{{"LTR", benchFrameLTR(b)}, {"Screens", benchFrame(b)}, {"Hebrew", hebrewFrame(b)}} {
		b.Run(bc.name, func(b *testing.B) {
			g, bidi := new(Grid), new(Bidi)
			b.SetBytes(int64(len(bc.frame)))
			b.ReportAllocs()
			for b.Loop() {
				ParseInto(g, bc.frame, 200, 60)
				g.ToVisual(bidi)
			}
		})
	}
}

func BenchmarkParseInto200x60Hebrew(b *testing.B) {
	frame := hebrewFrame(b)
	g := new(Grid)
	b.SetBytes(int64(len(frame)))
	b.ReportAllocs()
	for b.Loop() {
		ParseInto(g, frame, 200, 60)
	}
}
