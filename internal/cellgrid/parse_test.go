package cellgrid

import (
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"
)

// checkShape fails unless g is its size all through: as many rows as its height, each of
// as many cells as its width and of widths that sum to it, and every wide cluster followed
// by its continuation cells in its style. No text holds a line feed, and none a control
// character unless it is the broken end of a line, which is not UTF-8.
func checkShape(tb testing.TB, g *Grid) {
	tb.Helper()
	if g.Width() < 0 || g.Height() < 0 || g.Width()*g.Height() > MaxCells {
		tb.Fatalf("size %d×%d", g.Width(), g.Height())
	}
	if g.Row(-1) != nil || g.Row(g.Height()) != nil {
		tb.Fatalf("a row outside the grid is not nil")
	}
	for y := range g.Height() {
		row := g.Row(y)
		if len(row) != g.Width() {
			tb.Fatalf("row %d has %d cells, want %d", y, len(row), g.Width())
		}
		sum := 0
		for x := 0; x < len(row); x++ {
			c := row[x]
			sum += int(c.Width)
			switch {
			case c.Width == 0:
				tb.Fatalf("row %d column %d: a continuation cell with no cluster before it", y, x)
			case c.Text == "":
				tb.Fatalf("row %d column %d: a cluster with no text", y, x)
			case strings.Contains(c.Text, "\n"):
				tb.Fatalf("row %d column %d: a line feed in %q", y, x, c.Text)
			case utf8.ValidString(c.Text) && strings.ContainsFunc(c.Text, func(r rune) bool { return r < 0x20 || r == 0x7f }):
				tb.Fatalf("row %d column %d: a control character in %q", y, x, c.Text)
			case x+int(c.Width) > len(row):
				tb.Fatalf("row %d column %d: width %d runs past the row", y, x, c.Width)
			}
			// A placement is read only from a placeholder written whole: the mark, then the
			// two diacritics of the numbers it gives, under an RGB foreground that is its id.
			if id, r, col, ok := c.Placement(); ok {
				want := placeholder + string(kitty.Diacritic(r)) + string(kitty.Diacritic(col))
				if !c.Placeholder || c.FG.Kind() != ColorRGB || id == 0 || id != uint32(c.FG)&0xffffff ||
					r < 0 || r >= len(diacritics) || col < 0 || col >= len(diacritics) || c.Text != want {
					tb.Fatalf("row %d column %d: %+v gives the placement %#x %d,%d", y, x, c, id, r, col)
				}
			} else if id != 0 || r != 0 || col != 0 {
				tb.Fatalf("row %d column %d: no placement, yet %#x %d,%d", y, x, id, r, col)
			}
			for k := 1; k < int(c.Width); k++ {
				if cont := row[x+k]; cont.Width != 0 || cont.Text != "" || cont.Style() != c.Style() || cont.Placeholder {
					tb.Fatalf("row %d column %d: %+v is no continuation of %+v", y, x+k, cont, c)
				}
			}
			x += int(c.Width) - 1
		}
		if sum != g.Width() {
			tb.Fatalf("row %d: widths sum to %d, want %d", y, sum, g.Width())
		}
		at := 0
		for run := range g.Runs(y) {
			if run.X != at || len(run.Cells) == 0 {
				tb.Fatalf("row %d: a run at %d of %d cells, want one at %d", y, run.X, len(run.Cells), at)
			}
			at += len(run.Cells)
		}
		if at != g.Width() {
			tb.Fatalf("row %d: runs cover %d columns, want %d", y, at, g.Width())
		}
	}
}

// checkRowsAreLines fails unless every row of g, the grid of frame, has the clusters and
// widths of its line read alone, the lines being what strings.Split gives, as lipgloss
// measures a frame: nothing after a line changes how it is read.
func checkRowsAreLines(tb testing.TB, frame string, g *Grid) {
	tb.Helper()
	if g.Truncated || g.Width() == 0 {
		return
	}
	alone := new(Grid)
	for y, line := range strings.Split(frame, "\n") {
		if y >= g.Height() {
			break
		}
		ParseInto(alone, line, g.Width(), 1)
		for x, c := range g.Row(y) {
			if want := alone.Row(0)[x]; c.Text != want.Text || c.Width != want.Width {
				tb.Fatalf("row %d column %d: %q of width %d, the line %q alone has %q of width %d", y, x, c.Text, c.Width, line, want.Text, want.Width)
			}
		}
	}
}

// columns is how many columns Parse gives line, which has no line feed: where the reader
// stands when it has read it, looking at limit columns at most; -1 when it cut the line.
func columns(tb testing.TB, line string, limit int) int {
	tb.Helper()
	p := reader{frame: line, cells: make([]Cell, limit), w: limit, h: 1, last: -1, lastEnd: -1}
	p.read()
	if p.row != 0 {
		tb.Fatalf("%q has a line feed", line)
	}
	if p.cut {
		return -1
	}
	return p.x
}

// widthStrings are texts whose widths differ between ways of counting: by cluster or by
// code point, with or without emoji presentation.
var widthStrings = []string{
	"",
	"plain ASCII, ~ and all",
	"日本語のファイル名がとても長いです.txt",
	"ｆｕｌｌｗｉｄｔｈ ＡＢＣ",
	"ﾊﾝｶｸ ｶﾀｶﾅ",
	"한글 조합", "각",
	"שלום עולם.txt",
	"שָׁלוֹם עֲלֵיכֶם",
	"Привет мир.md",
	"مرحبا بالعالم",
	"नमस्ते", "สวัสดี", "தமிழ்",
	"🎉 party plan.md",
	"👨‍👩‍👧‍👦 family", "👩🏽‍💻", "🧑‍🤝‍🧑", "🏳️‍🌈",
	"❤️ red heart", "❤ text heart", "☺︎ text smile", "☺️",
	"👍🏽 thumbs", "1️⃣ keycap", "#️⃣",
	"🇮🇱🇯🇵🇺🇸", "🇮", "🇮🇱🇯",
	"e\u0301 cafe\u0301", "a\u0300\u0301\u0302\u0303", "Z̷̢͎a̸͈͋l̵̛̲g̶̱̈́o̷̟͝",
	"a\u200bb zero width space", "a\u200db joiner", "a\u00adb soft hyphen", "a\u2060b",
	"\u00a0no-break", "\u3000ideographic space",
	"\ufffd replacement \ufffd\ufffd",
	"┌─┬─┐│ ├─┼─┤ └─┴─┘ ╭╮╰╯ ═║╔╗",
	"▀▄█▌▐░▒▓ ▁▂▃▅▆▇",
	"\uf115 \ue627 \uf489 nerd font icons", "\U000f0214 material",
	"→ ← ↑ ↓ … • ✓ ✗ ≥ ⏎ ⌫",
	"\U0010EEEE\u0305\u030d placeholder",
	"a\ufe0f", "x\u0600a", "ᄀ", "가각",
	"mixed 日本 e\u0301 🎉 שלום \ufffd ┌─┐",
}

// Every text takes the columns ansi.StringWidth says, the function lipgloss lays a frame
// out with, alone and inside SGR sequences; and one cluster of it is one cell.
func TestWidthsAreStringWidth(t *testing.T) {
	for _, s := range widthStrings {
		want := ansi.StringWidth(s)
		if got := columns(t, s, want+4); got != want {
			t.Errorf("%q: %d columns, ansi.StringWidth says %d", s, got, want)
		}
		styled := "\x1b[1;38;2;1;2;3m" + s + "\x1b[m"
		if got := columns(t, styled, want+4); got != want {
			t.Errorf("%q styled: %d columns, want %d", s, got, want)
		}
		g := Parse(styled, want, 1)
		checkShape(t, g)
		if g.Skipped != 0 {
			t.Errorf("%q: skipped %d", s, g.Skipped)
		}
		if got := g.Plain(); got != strings.TrimRight(s, " ") {
			t.Errorf("%q: the grid's text is %q", s, got)
		}
		// Cluster by cluster, as ansi.StringWidth goes: each of some width is one cell.
		x := 0
		for rest := s; rest != ""; {
			cluster, w := ansi.FirstGraphemeCluster(rest, ansi.GraphemeWidth)
			rest = rest[len(cluster):]
			if w == 0 {
				continue
			}
			c := g.Row(0)[x]
			if int(c.Width) != w || !strings.HasPrefix(c.Text, cluster) {
				t.Errorf("%q column %d: cell %q of width %d, want %q of width %d", s, x, c.Text, c.Width, cluster, w)
			}
			x += w
		}
	}
}

// Grapheme mode, not wcwidth: the two differ, and the grid follows the first.
func TestWidthModeIsGrapheme(t *testing.T) {
	for _, s := range []string{"👨‍👩‍👧‍👦", "❤️", "1️⃣", "👍🏽"} {
		if ansi.StringWidth(s) == ansi.StringWidthWc(s) {
			t.Fatalf("%q: both modes give %d, so it tells nothing", s, ansi.StringWidth(s))
		}
		g := Parse(s, 8, 1)
		if row := g.Row(0); row[0].Text != s || row[0].Width != 2 || row[1].Width != 0 || row[2] != blank {
			t.Errorf("%q: cells %+v", s, row[:3])
		}
	}
}

func TestSizeAndCut(t *testing.T) {
	t.Run("padded", func(t *testing.T) {
		g := Parse("\x1b[41mab\x1b[m\ncd", 4, 3)
		checkShape(t, g)
		if got := g.Plain(); got != "ab\ncd\n" {
			t.Errorf("text %q", got)
		}
		red := Cell{Text: "a", BG: Indexed(1), Width: 1}
		if g.Row(0)[0] != red || g.Row(0)[2] != blank || g.Row(1)[3] != blank || g.Row(2)[0] != blank {
			t.Errorf("rows %+v", g.cells)
		}
	})
	t.Run("a style left open does not colour the padding", func(t *testing.T) {
		g := Parse("\x1b[41ma\nb", 3, 2)
		if g.Row(0)[1] != blank || g.Row(1)[0].BG != Indexed(1) || g.Row(1)[1] != blank {
			t.Errorf("rows %+v", g.cells)
		}
	})
	t.Run("cut", func(t *testing.T) {
		g := Parse("abcdef\nghi\njkl\nmno", 4, 3)
		checkShape(t, g)
		if got := g.Plain(); got != "abcd\nghi\njkl" {
			t.Errorf("text %q", got)
		}
	})
	t.Run("a wide cluster that does not fit takes the rest of its line", func(t *testing.T) {
		g := Parse("ab日c\nd", 3, 2)
		checkShape(t, g)
		if got := g.Plain(); got != "ab\nd" {
			t.Errorf("text %q", got)
		}
		if want := ansi.Truncate("ab日c", 3, ""); want != "ab" {
			t.Fatalf("ansi.Truncate gives %q", want)
		}
	})
	t.Run("the column a cut wide cluster leaves is a space in its style", func(t *testing.T) {
		g := Parse("\x1b[41mab日c\x1b[m\n\x1b[1;4m日本語", 3, 2)
		checkShape(t, g)
		red := Style{BG: Indexed(1)}
		for x, c := range g.Row(0) {
			if c.Style() != red || c.Width != 1 {
				t.Errorf("column %d: %+v", x, c)
			}
		}
		if last := g.Row(0)[2]; last.Text != " " || g.Plain() != "ab\n日" || g.Skipped != 0 {
			t.Errorf("last cell %+v, text %q, skipped %d", last, g.Plain(), g.Skipped)
		}
		if last, want := g.Row(1)[2], (Cell{Text: " ", Attrs: Bold.WithUnderline(UnderlineSingle), Width: 1}); last != want {
			t.Errorf("last cell %+v, want %+v", last, want)
		}
		// With no column left there is nothing to fill.
		g = Parse("\x1b[41mabc日", 3, 1)
		if got := g.Row(0)[2]; got.Text != "c" {
			t.Errorf("last cell %+v", got)
		}
	})
	t.Run("a wide cluster at the edge", func(t *testing.T) {
		g := Parse("a日", 3, 1)
		row := g.Row(0)
		if row[1].Text != "日" || row[1].Width != 2 || !row[2].Continuation() || row[2].Text != "" {
			t.Errorf("row %+v", row)
		}
	})
	t.Run("a mark after the last column stays with it", func(t *testing.T) {
		g := Parse("abe\u0301f", 3, 1)
		if got := g.Row(0)[2].Text; got != "e\u0301" {
			t.Errorf("last cell %q", got)
		}
		g = Parse("abcd\u0301", 3, 1) // The mark of a cluster that was cut goes with it
		if got := g.Plain(); got != "abc" {
			t.Errorf("text %q", got)
		}
	})
	t.Run("a trailing line feed is an empty last line", func(t *testing.T) {
		g := Parse("a\n", 2, 2)
		if got := g.Plain(); got != "a\n" || g.Skipped != 0 {
			t.Errorf("text %q, skipped %d", got, g.Skipped)
		}
	})
	for _, size := range [][2]int{{0, 0}, {0, 5}, {5, 0}, {-1, 5}, {5, -1}, {-3, -3}} {
		g := Parse("abc\n\x1b[31mdef", size[0], size[1])
		checkShape(t, g)
		if g.Width() != max(size[0], 0) || g.Height() != max(size[1], 0) || len(g.cells) != 0 || g.Skipped != 0 {
			t.Errorf("size %v: a grid of %d×%d with %d cells", size, g.Width(), g.Height(), len(g.cells))
		}
		if got := g.Plain(); strings.Trim(got, "\n") != "" {
			t.Errorf("size %v: text %q", size, got)
		}
		_ = g.ANSI()
	}
	t.Run("a huge size is cut to MaxCells", func(t *testing.T) {
		for _, size := range [][2]int{{1 << 40, 1 << 40}, {1 << 62, 3}, {3, 1 << 62}, {MaxCells + 1, 1}, {2000, 2000}} {
			w, h := clampSize(size[0], size[1])
			if w*h > MaxCells || w < 1 || h < 1 || w > size[0] || h > size[1] {
				t.Errorf("size %v gives %d×%d", size, w, h)
			}
		}
		g := Parse("x", MaxCells+7, 9)
		if g.Width() != MaxCells || g.Height() != 1 || g.Row(0)[0].Text != "x" {
			t.Errorf("a grid of %d×%d", g.Width(), g.Height())
		}
	})
}

func TestSGR(t *testing.T) {
	ul := func(u UnderlineStyle) Attrs { return Attrs(0).WithUnderline(u) }
	for _, tt := range []struct {
		sgr  string // What stands between ESC [ and m, several sequences divided by a space
		want Style
	}{
		{"", Style{}},
		{"0", Style{}},
		{"1", Style{Attrs: Bold}},
		{"2", Style{Attrs: Faint}},
		{"3", Style{Attrs: Italic}},
		{"4", Style{Attrs: ul(UnderlineSingle)}},
		{"5", Style{Attrs: Blink}},
		{"6", Style{Attrs: Blink}},
		{"7", Style{Attrs: Reverse}},
		{"8", Style{Attrs: Conceal}},
		{"9", Style{Attrs: Strikethrough}},
		{"4:0", Style{}},
		{"4:1", Style{Attrs: ul(UnderlineSingle)}},
		{"4:2", Style{Attrs: ul(UnderlineDouble)}},
		{"4:3", Style{Attrs: ul(UnderlineCurly)}},
		{"4:4", Style{Attrs: ul(UnderlineDotted)}},
		{"4:5", Style{Attrs: ul(UnderlineDashed)}},
		{"1;2;3;4;5;7;8;9", Style{Attrs: Bold | Faint | Italic | Blink | Reverse | Conceal | Strikethrough | ul(UnderlineSingle)}},
		{"1;2;3;4;5;7;8;9 22", Style{Attrs: Italic | Blink | Reverse | Conceal | Strikethrough | ul(UnderlineSingle)}},
		{"1;2;3;4;5;7;8;9 23", Style{Attrs: Bold | Faint | Blink | Reverse | Conceal | Strikethrough | ul(UnderlineSingle)}},
		{"1;2;3;4:3;5;7;8;9 24", Style{Attrs: Bold | Faint | Italic | Blink | Reverse | Conceal | Strikethrough}},
		{"1;2;3;4;5;7;8;9 25", Style{Attrs: Bold | Faint | Italic | Reverse | Conceal | Strikethrough | ul(UnderlineSingle)}},
		{"1;2;3;4;5;7;8;9 27", Style{Attrs: Bold | Faint | Italic | Blink | Conceal | Strikethrough | ul(UnderlineSingle)}},
		{"1;2;3;4;5;7;8;9 28", Style{Attrs: Bold | Faint | Italic | Blink | Reverse | Strikethrough | ul(UnderlineSingle)}},
		{"1;2;3;4;5;7;8;9 29", Style{Attrs: Bold | Faint | Italic | Blink | Reverse | Conceal | ul(UnderlineSingle)}},
		{"1;31;42 0", Style{}},
		{"1;31;42 ", Style{}},
		{"1;31;42;0;3", Style{Attrs: Italic}},
		{"1;;3", Style{Attrs: Italic}}, // An empty parameter is 0
		{"30", Style{FG: Indexed(0)}},
		{"37", Style{FG: Indexed(7)}},
		{"90", Style{FG: Indexed(8)}},
		{"97", Style{FG: Indexed(15)}},
		{"40", Style{BG: Indexed(0)}},
		{"47", Style{BG: Indexed(7)}},
		{"100", Style{BG: Indexed(8)}},
		{"107", Style{BG: Indexed(15)}},
		{"38;5;0", Style{FG: Indexed(0)}},
		{"38;5;208", Style{FG: Indexed(208)}},
		{"48;5;255", Style{BG: Indexed(255)}},
		{"38:5:208", Style{FG: Indexed(208)}},
		{"48:5:17", Style{BG: Indexed(17)}},
		{"38;2;1;2;3", Style{FG: RGB(1, 2, 3)}},
		{"48;2;255;128;0", Style{BG: RGB(255, 128, 0)}},
		{"38:2:1:2:3", Style{FG: RGB(1, 2, 3)}},
		{"38:2::1:2:3", Style{FG: RGB(1, 2, 3)}},
		{"48:2:0:10:20:30", Style{BG: RGB(10, 20, 30)}},
		{"38;2;0;0;0", Style{FG: RGB(0, 0, 0)}}, // Black, not the default
		{"38;2;300;2;3", Style{FG: RGB(255, 2, 3)}},
		{"58;5;9", Style{UL: Indexed(9)}},
		{"58;2;1;2;3", Style{UL: RGB(1, 2, 3)}},
		{"58:2::1:2:3", Style{UL: RGB(1, 2, 3)}},
		{"4:3;58:5:1 59", Style{Attrs: ul(UnderlineCurly)}},
		{"31;42 39", Style{BG: Indexed(2)}},
		{"31;42 49", Style{FG: Indexed(1)}},
		{"1;38;2;1;2;3;48;5;4;3", Style{FG: RGB(1, 2, 3), BG: Indexed(4), Attrs: Bold | Italic}},
		{"1;38:2::1:2:3;48:5:4;3", Style{FG: RGB(1, 2, 3), BG: Indexed(4), Attrs: Bold | Italic}},
		{"38;2;1;2;3 38;5;7 31", Style{FG: Indexed(1)}},
		{"00001;0031", Style{FG: Indexed(1), Attrs: Bold}},
	} {
		frame := ""
		for _, seq := range strings.Split(tt.sgr, " ") {
			frame += "\x1b[" + seq + "m"
		}
		g := Parse(frame+"x", 2, 1)
		if got := g.Row(0)[0].Style(); got != tt.want || g.Skipped != 0 {
			t.Errorf("SGR %q: %+v (skipped %d), want %+v", tt.sgr, got, g.Skipped, tt.want)
		}
		// The C1 form of CSI means the same.
		g = Parse(strings.ReplaceAll(frame, "\x1b[", "\x9b")+"x", 2, 1)
		if got := g.Row(0)[0].Style(); got != tt.want || g.Skipped != 0 {
			t.Errorf("SGR %q after a C1 CSI: %+v (skipped %d), want %+v", tt.sgr, got, g.Skipped, tt.want)
		}
	}
}

// A parameter the grid has no field for is counted and the rest of the sequence applies; a
// colour cut short takes what is left of it.
func TestSGRUnknown(t *testing.T) {
	for _, tt := range []struct {
		sgr     string
		want    Style
		skipped int
	}{
		{"1;53;3", Style{Attrs: Bold | Italic}, 1},
		{"1;21;3", Style{Attrs: Bold | Italic}, 1}, // Double underline or bold off, by the terminal: lipgloss's cells take neither
		{"10;11;26;50;51;73;999", Style{}, 7},
		{"1;38", Style{Attrs: Bold}, 1},
		{"1;38;5", Style{Attrs: Bold}, 1},
		{"1;38;2;1;2", Style{Attrs: Bold}, 1},
		{"1;38;7;3", Style{Attrs: Bold}, 1},
		{"38;5;256;3", Style{Attrs: Italic}, 1},
		{"38:5:256;3", Style{Attrs: Italic}, 1},
		{"38:5;3", Style{Attrs: Italic}, 1},
		{"38:3:1:2:3;3", Style{Attrs: Italic}, 1},
		{"4:9;3", Style{Attrs: Italic}, 1},
		{"1:2;3", Style{Attrs: Italic}, 1},
		{"99999999999999999999999999999999;1", Style{Attrs: Bold}, 1},
		{"38;5;99999999999999999999999999999999;1", Style{Attrs: Bold}, 1},
		{strings.Repeat("1;", 100) + "3", Style{Attrs: Bold}, 1}, // Past maxParams, the rest is not read
	} {
		g := Parse("\x1b["+tt.sgr+"mx", 2, 1)
		if got := g.Row(0)[0].Style(); got != tt.want || g.Skipped != tt.skipped {
			t.Errorf("SGR %q: %+v, skipped %d; want %+v, skipped %d", tt.sgr, got, g.Skipped, tt.want, tt.skipped)
		}
	}
}

// What is not an SGR sequence, a line feed or text is left out and counted, and the text
// around it stays where it was.
func TestSkipped(t *testing.T) {
	for _, tt := range []struct {
		name, frame, plain string
		skipped            int
	}{
		{"cursor movement", "a\x1b[2;5Hb\x1b[Ac\x1b[2Kd", "abcd", 3},
		{"private modes", "\x1b[?25la\x1b[?1049hb", "ab", 2},
		{"not an SGR: a private m", "\x1b[>4;1ma\x1b[?4mb", "ab", 2},
		{"not an SGR: an intermediate", "\x1b[1 mab", "ab", 1},
		{"hyperlink, BEL", "\x1b]8;;https://example.com\x07link\x1b]8;;\x07!", "link!", 2},
		{"hyperlink, ST", "\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x1b\\!", "link!", 2},
		{"title", "\x1b]0;a title é\x07ab", "ab", 1},
		{"Kitty graphics", "a\x1b_Gf=100,a=T,i=7;AAAA\x1b\\b", "ab", 1},
		{"DCS", "a\x1bP1$r0m\x1b\\b", "ab", 1},
		{"tmux passthrough", "a\x1bPtmux;\x1b\x1b_Gi=1;AA\x1b\x1b\\\x1b\\b", "ab", 6},
		{"SOS and PM", "a\x1bXsos\x1b\\b\x1b^pm\x1b\\c", "abc", 2},
		{"two-byte escapes", "a\x1b7b\x1b8c\x1bMd\x1b(Be", "abcde", 4},
		{"a bare ESC at the end", "ab\x1b", "ab", 1},
		{"a bare ESC before text", "a\x1b\u00e9", "a\u00e9", 1},
		{"a bare ESC before an SGR", "\x1b\x1b[ma", "a", 1},
		{"a CSI cut short by the end", "ab\x1b[38;2;1", "ab", 1},
		{"a CSI cut short by an ESC", "\x1b[38;2\x1b[mab", "ab", 1},
		{"a CSI cut short by text", "\x1b[31\u00e9a", "\u00e9a", 1},
		{"a CSI cut short by CAN", "\x1b[31\x18ma", "ma", 1},
		{"an OSC with no end", "ab\x1b]0;title", "ab", 1},
		{"a string ended by an ESC that starts an SGR", "\x1b]0;t\x1b[ma", "a", 1},
		{"tab", "a\tb", "ab", 1},
		{"carriage return", "ab\r\ncd", "ab\ncd", 1},
		{"other controls", "a\x00b\x07c\x08d\x7fe", "abcde", 4},
		{"C1 controls", "a\x85b\x8dc", "abc", 2},
		{"bytes that are no text", "a\xa0b\xffc\xc0d", "abcd", 3},
		{"a mark with nothing before it", "\u0301ab\n\u200bcd", "ab\ncd", 2},
	} {
		g := Parse(tt.frame, 12, 2)
		checkShape(t, g)
		if got := strings.TrimRight(g.Plain(), "\n"); got != tt.plain || g.Skipped != tt.skipped {
			t.Errorf("%s: text %q, skipped %d; want %q, skipped %d", tt.name, got, g.Skipped, tt.plain, tt.skipped)
		}
		for y := range g.Height() {
			for _, c := range g.Row(y) {
				if c.Style() != (Style{}) {
					t.Errorf("%s: a cell %+v with a style", tt.name, c)
				}
			}
		}
	}
	// The SGR state outlives what is skipped.
	g := Parse("\x1b[1m\x1b[5Ca\x1b]0;t\x07b", 3, 1)
	if a, b := g.Row(0)[0], g.Row(0)[1]; a.Attrs != Bold || b.Attrs != Bold || g.Skipped != 2 {
		t.Errorf("cells %+v %+v, skipped %d", a, b, g.Skipped)
	}
}

// A line feed ends the line wherever it stands, an escape sequence under way with it, as
// strings.Split gives lipgloss its lines: only the style goes on to the next line.
func TestLineFeedEndsTheLine(t *testing.T) {
	for _, tt := range []struct {
		name, frame, plain string
		skipped            int
	}{
		{"inside a CSI", "\x1b[1mab\x1b[3\n1mc", "ab\n1mc", 1},
		{"inside an OSC", "a\x1b]0;x\nb", "a\nb", 1},
		{"inside an APC", "a\x1b_Gxx\nb", "a\nb", 1},
		{"inside a DCS", "a\x1bPq\nb", "a\nb", 1},
		{"after a bare ESC", "a\x1b\nb", "a\nb", 1},
		{"after a cut UTF-8 sequence", "a\xe2\nb", "a\xe2\nb", 0},
	} {
		g := Parse(tt.frame, 4, 2)
		checkShape(t, g)
		checkRowsAreLines(t, tt.frame, g)
		if got := g.Plain(); got != tt.plain || g.Skipped != tt.skipped {
			t.Errorf("%s: text %q, skipped %d; want %q, skipped %d", tt.name, got, g.Skipped, tt.plain, tt.skipped)
		}
	}
	g := Parse("\x1b[1;31ma\x1b[3\nb\n\x1b[mc", 2, 3)
	if a, b, c := g.Row(0)[0], g.Row(1)[0], g.Row(2)[0]; a.Style() != b.Style() || b.Attrs != Bold || b.FG != Indexed(1) || c.Style() != (Style{}) {
		t.Errorf("cells %+v %+v %+v", a, b, c)
	}
}

// A mark that an escape sequence parts from its letter still joins it, as on a terminal.
func TestZeroWidthJoins(t *testing.T) {
	g := Parse("e\x1b[31m\u0301\u0302\x1b[mx 日\x1b[1m\u200d!", 6, 1)
	checkShape(t, g)
	row := g.Row(0)
	if row[0].Text != "e\u0301\u0302" || row[0].Style() != (Style{}) || row[1].Text != "x" {
		t.Errorf("cells %+v", row[:2])
	}
	if row[3].Text != "日\u200d" || row[3].Width != 2 || !row[4].Continuation() || row[5].Text != "!" || row[5].Attrs != Bold {
		t.Errorf("cells %+v", row[3:])
	}
	if g.Skipped != 0 {
		t.Errorf("skipped %d", g.Skipped)
	}
	// A cluster of no width can hold a space (U+0604 goes before what follows it): the text
	// of the row still ends without one.
	g = Parse("0\u0604 ", 4, 1)
	if got := g.Row(0)[0].Text; got != "0\u0604 " || g.Plain() != "0\u0604" {
		t.Errorf("cell %q, text %q", got, g.Plain())
	}
	// Side by side they are parts of the frame, not copies.
	frame := "ab\u200b\u200bc"
	g = Parse(frame, 3, 1)
	if got := g.Row(0)[1].Text; got != "b\u200b\u200b" {
		t.Errorf("cell %q", got)
	}
	if n := testing.AllocsPerRun(10, func() { ParseInto(g, frame, 3, 1) }); n != 0 {
		t.Errorf("%v allocations", n)
	}
}

// The clusters of no width that join a cell stop at maxJoined bytes of text, so a frame of
// marks parted by escape sequences or by bytes left out is read in linear time: without
// the limit each join copied the text so far, and this frame took 15 seconds.
func TestJoinedTextIsBounded(t *testing.T) {
	const marks = 256341
	joined := (maxJoined - 1) / len("\u0301") // The marks a cell of one letter takes
	for _, tt := range []struct {
		unit    string
		skipped int
	}{
		{"\u0301\x00", marks - joined + marks}, // The marks left out, and the NUL after each
		{"\u0301\x1b[m", marks - joined},
	} {
		frame := "e" + strings.Repeat(tt.unit, marks)
		start := time.Now()
		g := Parse(frame, 200, 60)
		elapsed := time.Since(start)
		checkShape(t, g)
		c := g.Row(0)[0]
		if want := "e" + strings.Repeat("\u0301", joined); c.Text != want || c.Width != 1 || len(c.Text) > maxJoined {
			t.Errorf("unit %q: a cell of %d bytes, want %d", tt.unit, len(c.Text), len(want))
		}
		if g.Skipped != tt.skipped || g.Truncated || g.Row(0)[1] != blank {
			t.Errorf("unit %q: skipped %d, want %d; truncated %v", tt.unit, g.Skipped, tt.skipped, g.Truncated)
		}
		if elapsed > 5*time.Second {
			t.Errorf("unit %q: %d bytes took %v", tt.unit, len(frame), elapsed)
		}
	}
	// A cluster the frame has in one piece is kept whole, a part of the frame: no copy.
	frame := "e" + strings.Repeat("\u0301", 1000) + "x"
	g := Parse(frame, 3, 1)
	if c := g.Row(0)[0]; c.Text != frame[:len(frame)-1] || g.Skipped != 0 || g.Row(0)[1].Text != "x" {
		t.Errorf("a cell of %d bytes, skipped %d", len(c.Text), g.Skipped)
	}
	// A mark after it finds the cell full.
	g = Parse(frame[:len(frame)-1]+"\x1b[m\u0302x", 3, 1)
	if c := g.Row(0)[0]; c.Text != frame[:len(frame)-1] || g.Skipped != 1 {
		t.Errorf("a cell of %d bytes, skipped %d", len(c.Text), g.Skipped)
	}
}

// An escape sequence between two characters keeps them two clusters, as it does for
// ansi.StringWidth: two regional indicators side by side are one flag, two columns wide,
// and apart they are two characters of two columns each.
func TestEscapeKeepsClustersApart(t *testing.T) {
	const apart, together = "🇮\x1b[m🇱", "🇮🇱"
	if a, b := ansi.StringWidth(apart), ansi.StringWidth(together); a != 4 || b != 2 {
		t.Fatalf("ansi.StringWidth gives %d and %d", a, b)
	}
	g := Parse(apart+"\n"+together, 4, 2)
	checkShape(t, g)
	if row := g.Row(0); row[0].Text != "🇮" || row[0].Width != 2 || row[2].Text != "🇱" || row[2].Width != 2 {
		t.Errorf("apart: %+v", row)
	}
	if row := g.Row(1); row[0].Text != together || row[0].Width != 2 || row[2] != blank {
		t.Errorf("together: %+v", row)
	}
	// Written back, they stay apart.
	if again := Parse(g.ANSI(), 4, 2); !again.Equal(g) {
		t.Errorf("written and read again: %q", g.ANSI())
	}
}

// placeholderLine is a line of Kitty placeholders as kittyImage.placeholders in
// internal/twin/preview_kitty.go writes one: padding, the id as the foreground colour, then
// per cell U+10EEEE with its row and column as diacritics and, on 256 colours, the id's
// high byte as a third; then a reset.
func placeholderLine(pad int, color string, row, cols int, third int) string {
	var b strings.Builder
	b.WriteString(strings.Repeat(" ", pad))
	b.WriteString(color)
	for c := range cols {
		b.WriteRune(kitty.Placeholder)
		b.WriteRune(kitty.Diacritic(row))
		b.WriteRune(kitty.Diacritic(c))
		if third >= 0 {
			b.WriteRune(kitty.Diacritic(third))
		}
	}
	b.WriteString("\x1b[m")
	return b.String()
}

func TestKittyPlaceholders(t *testing.T) {
	if kitty.Placeholder != '\U0010EEEE' || placeholder != string(kitty.Placeholder) {
		t.Fatalf("the placeholder is %U", kitty.Placeholder)
	}
	for _, tt := range []struct {
		name, color string
		third       int
		fg          Color
	}{
		{"true colour", "\x1b[38;2;18;52;86m", -1, RGB(0x12, 0x34, 0x56)},
		{"256 colours", "\x1b[38;5;200m", 7, Indexed(200)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			const pad, cols, rows = 3, 5, 3
			var lines []string
			for r := range rows {
				lines = append(lines, placeholderLine(pad, tt.color, r, cols, tt.third))
			}
			frame := strings.Join(lines, "\n")
			g := Parse(frame, pad+cols+2, rows)
			checkShape(t, g)
			if g.Skipped != 0 {
				t.Errorf("skipped %d", g.Skipped)
			}
			for y := range rows {
				row := g.Row(y)
				for x, c := range row {
					in := x >= pad && x < pad+cols
					if c.Placeholder != in || c.Width != 1 {
						t.Fatalf("row %d column %d: %+v", y, x, c)
					}
					if !in {
						if c != blank {
							t.Errorf("row %d column %d: %+v, want a blank cell", y, x, c)
						}
						continue
					}
					want := string(kitty.Placeholder) + string(kitty.Diacritic(y)) + string(kitty.Diacritic(x-pad))
					if tt.third >= 0 {
						want += string(kitty.Diacritic(tt.third))
					}
					if c.Text != want || c.FG != tt.fg || c.BG != Default || c.Attrs != 0 {
						t.Errorf("row %d column %d: %+v, want the text %q and the colour %v", y, x, c, want, tt.fg)
					}
					// What the cell says: on true colour the id and its place in the image's
					// grid; on 256 colours nothing a window reads.
					id, r, col, ok := c.Placement()
					if tt.third < 0 && (!ok || id != 0x123456 || r != y || col != x-pad) {
						t.Errorf("row %d column %d: placement %#x %d,%d %v", y, x, id, r, col, ok)
					}
					if tt.third >= 0 && (ok || id != 0 || r != 0 || col != 0) {
						t.Errorf("row %d column %d: a placement on 256 colours: %#x %d,%d %v", y, x, id, r, col, ok)
					}
				}
				var runs []Run
				for run := range g.Runs(y) {
					runs = append(runs, run)
				}
				if len(runs) != 3 || runs[0].Placeholder || !runs[1].Placeholder || runs[1].X != pad || len(runs[1].Cells) != cols || runs[2].Placeholder {
					t.Errorf("row %d: runs %+v", y, runs)
				}
			}
			if again := Parse(g.ANSI(), g.Width(), g.Height()); !again.Equal(g) {
				t.Errorf("written and read again it differs:\n%q", g.ANSI())
			}
		})
	}
	// A placeholder in the default colour is still one: the mark is the character.
	g := Parse(string(kitty.Placeholder)+"x", 2, 1)
	if !g.Row(0)[0].Placeholder || g.Row(0)[1].Placeholder {
		t.Errorf("cells %+v", g.Row(0))
	}
}

// Placement reads a placeholder only as Twin writes one on true colour: every row and
// column the protocol has a diacritic for, and nothing from a cell that is anything else.
func TestPlacement(t *testing.T) {
	if len(diacritics) != 297 {
		t.Fatalf("%d diacritics, want the protocol's 297", len(diacritics))
	}
	const sgr = "\x1b[38;2;1;2;3m"
	cell := func(frame string) Cell {
		t.Helper()
		g := Parse(frame, 2, 1)
		checkShape(t, g)
		return g.Row(0)[0]
	}
	for i := range len(diacritics) {
		j := len(diacritics) - 1 - i
		c := cell(sgr + string(kitty.Placeholder) + string(kitty.Diacritic(i)) + string(kitty.Diacritic(j)))
		if id, row, col, ok := c.Placement(); !ok || id != 0x010203 || row != i || col != j {
			t.Fatalf("row %d column %d: placement %#x %d,%d %v", i, j, id, row, col, ok)
		}
	}
	// The whole 24 bits are the id.
	if id, _, _, ok := cell("\x1b[38;2;255;254;253m" + string(kitty.Placeholder) + "\u0305\u0305").Placement(); !ok || id != 0xfffefd {
		t.Errorf("id %#x %v", id, ok)
	}
	ph := string(kitty.Placeholder)
	for name, frame := range map[string]string{
		"not a placeholder":            sgr + "x",
		"a blank":                      sgr + " ",
		"the default colour":           ph + "\u0305\u0305",
		"an indexed colour":            "\x1b[38;5;200m" + ph + "\u0305\u0305",
		"a short code":                 "\x1b[31m" + ph + "\u0305\u0305",
		"black: id 0":                  "\x1b[38;2;0;0;0m" + ph + "\u0305\u0305",
		"no diacritic":                 sgr + ph,
		"one diacritic":                sgr + ph + "\u0305",
		"three diacritics":             sgr + ph + "\u0305\u0305\u0305",
		"a mark that is no diacritic":  sgr + ph + "\u0305\u0301",
		"a mark before the diacritics": sgr + ph + "\u0301\u0305\u0305",
		"a mark after the diacritics":  sgr + ph + "\u0305\u0305\u0301",
		"a letter after":               sgr + ph + "\u0305\u0305\u200d",
		"the colour as the background": "\x1b[48;2;1;2;3m" + ph + "\u0305\u0305",
		"broken UTF-8 after":           sgr + ph + "\u0305\xcc",
		"two placeholders in one cell": sgr + ph + "\u0305\u0305\u200d" + ph,
	} {
		c := cell(frame)
		if id, row, col, ok := c.Placement(); ok || id != 0 || row != 0 || col != 0 {
			t.Errorf("%s (%q): placement %#x %d,%d %v", name, c.Text, id, row, col, ok)
		}
	}
	// Reversed, the foreground as written is still the id: the colours drawn are not asked.
	if id, _, _, ok := cell("\x1b[7;38;2;1;2;3m" + ph + "\u0305\u0305").Placement(); !ok || id != 0x010203 {
		t.Errorf("reversed: id %#x %v", id, ok)
	}
	// A continuation cell and the zero cell say nothing.
	if _, _, _, ok := (Cell{}).Placement(); ok {
		t.Error("the zero cell has a placement")
	}
	if _, _, _, ok := (Cell{Placeholder: true, FG: RGB(1, 2, 3), Text: ph}).Placement(); ok {
		t.Error("a placeholder with no diacritics has a placement")
	}
	// A cell made by hand, marked a placeholder with a text that is none: no panic, no
	// placement.
	for _, text := range []string{"", "x", ph[:1], ph[:3], "\u0305\u0305", "x" + ph + "\u0305\u0305", "\u0305" + ph + "\u0305"} {
		if id, row, col, ok := (Cell{Placeholder: true, FG: RGB(1, 2, 3), Text: text, Width: 1}).Placement(); ok || id != 0 || row != 0 || col != 0 {
			t.Errorf("a cell marked a placeholder with the text %q: placement %#x %d,%d %v", text, id, row, col, ok)
		}
	}
	// And one not marked, with a placeholder's text.
	if _, _, _, ok := (Cell{FG: RGB(1, 2, 3), Text: ph + "\u0305\u0305", Width: 1}).Placement(); ok {
		t.Error("a cell not marked a placeholder has a placement")
	}
}

func TestRuns(t *testing.T) {
	g := Parse("ab\x1b[1mcd\x1b[m \x1b[41m日本\x1b[m", 12, 1)
	type run struct {
		x     int
		text  string
		style Style
	}
	var got []run
	for r := range g.Runs(0) {
		got = append(got, run{r.X, r.Text(), r.Style})
	}
	want := []run{
		{0, "ab", Style{}},
		{2, "cd", Style{Attrs: Bold}},
		{4, " ", Style{}},
		{5, "日本", Style{BG: Indexed(1)}},
		{9, "   ", Style{}},
	}
	if len(got) != len(want) {
		t.Fatalf("runs %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("run %d: %+v, want %+v", i, got[i], want[i])
		}
	}
	for r := range g.Runs(0) { // Stopping early
		if r.X != 0 {
			t.Errorf("first run at %d", r.X)
		}
		break
	}
	for range g.Runs(5) {
		t.Error("a run of a row outside the grid")
	}
	if n := testing.AllocsPerRun(10, func() {
		for r := range g.Runs(0) {
			_ = r
		}
	}); n != 0 {
		t.Errorf("Runs allocates %v times", n)
	}
}

func TestColor(t *testing.T) {
	if Default.Kind() != ColorDefault || Indexed(0).Kind() != ColorIndexed || RGB(0, 0, 0).Kind() != ColorRGB {
		t.Error("kinds")
	}
	if Indexed(0) == Default || RGB(0, 0, 0) == Default || Indexed(0) == RGB(0, 0, 0) {
		t.Error("black, colour 0 and the default are three colours")
	}
	if got := Indexed(200).Index(); got != 200 {
		t.Errorf("index %d", got)
	}
	if r, g, b := RGB(1, 2, 3).RGB(); r != 1 || g != 2 || b != 3 {
		t.Errorf("RGB %d %d %d", r, g, b)
	}
	if r, g, b := Indexed(9).RGB(); r|g|b != 0 || RGB(1, 2, 3).Index() != 0 {
		t.Error("the parts of another kind are not zero")
	}
	for c, want := range map[Color]string{Default: "default", Indexed(5): "#5", RGB(0x12, 0xab, 0xff): "#12abff", Color(9 << colorKindShift): "default"} {
		if got := c.String(); got != want {
			t.Errorf("%d: %q, want %q", c, got, want)
		}
	}
}

func TestResolve(t *testing.T) {
	fg, bg := RGB(200, 200, 200), RGB(10, 10, 10)
	for _, tt := range []struct {
		style          Style
		wantFG, wantBG Color
	}{
		{Style{}, fg, bg},
		{Style{FG: Indexed(1)}, Indexed(1), bg},
		{Style{BG: RGB(1, 2, 3)}, fg, RGB(1, 2, 3)},
		{Style{Attrs: Reverse}, bg, fg},
		{Style{FG: Indexed(1), Attrs: Reverse | Bold}, bg, Indexed(1)},
		{Style{FG: Indexed(1), BG: Indexed(2), Attrs: Reverse}, Indexed(2), Indexed(1)},
	} {
		if gotFG, gotBG := tt.style.Resolve(fg, bg); gotFG != tt.wantFG || gotBG != tt.wantBG {
			t.Errorf("%+v: %v on %v, want %v on %v", tt.style, gotFG, gotBG, tt.wantFG, tt.wantBG)
		}
	}
}

func TestAttrs(t *testing.T) {
	a := Bold | Italic
	if !a.Has(Bold) || !a.Has(Bold|Italic) || a.Has(Bold|Faint) || a.Underline() != UnderlineNone {
		t.Errorf("flags of %b", a)
	}
	a = a.WithUnderline(UnderlineCurly)
	if a.Underline() != UnderlineCurly || !a.Has(Bold|Italic) {
		t.Errorf("underline of %b", a)
	}
	if a = a.WithUnderline(UnderlineNone); a != Bold|Italic {
		t.Errorf("without the underline %b", a)
	}
	if got := Attrs(0).WithUnderline(200).Underline(); got != UnderlineSingle {
		t.Errorf("an unknown underline gives %d", got)
	}
}

// ParseInto uses the grid's memory again, and leaves nothing of the frame before.
func TestParseInto(t *testing.T) {
	g := new(Grid)
	ParseInto(g, "\x1b[1mabcdef\nghijkl\nmnopqr", 6, 3)
	first := &g.cells[0]
	ParseInto(g, "xy", 3, 1)
	checkShape(t, g)
	if &g.cells[0] != first {
		t.Error("new memory for a smaller grid")
	}
	if g.Plain() != "xy" || g.Row(0)[0] != (Cell{Text: "x", Width: 1}) || g.Row(0)[2] != blank {
		t.Errorf("cells %+v", g.Row(0))
	}
	for i, c := range g.cells[:cap(g.cells)][3:] {
		if c != (Cell{}) {
			t.Fatalf("cell %d past the grid still holds %+v", i+3, c)
		}
	}
	ParseInto(g, "\x1b[2Jq", 2, 2)
	if g.Skipped != 1 {
		t.Errorf("skipped %d", g.Skipped)
	}
	ParseInto(g, "q", 2, 2)
	if g.Skipped != 0 || g.Truncated {
		t.Errorf("skipped %d, truncated %v after a clean frame", g.Skipped, g.Truncated)
	}
	want := Parse("q", 2, 2)
	if !g.Equal(want) || g.Equal(&Grid{}) {
		t.Error("Equal")
	}
	other := Parse("q", 4, 1)
	if g.Equal(other) {
		t.Error("grids of two sizes are equal")
	}
	if g.Equal(nil) || (*Grid)(nil).Equal(g) || (*Grid)(nil).Equal(nil) {
		t.Error("a grid equals nil")
	}
	if empty := new(Grid); !empty.Equal(Parse("abc", 0, 0)) || empty.Width() != 0 || empty.Height() != 0 || empty.Row(0) != nil || empty.Plain() != "" {
		t.Error("the zero grid is not a grid of no cells")
	}
}

// A frame far longer than its grid can show is read only so far, and says so; one that is
// only taller than the grid, or wider, is cut as any frame and says nothing.
func TestTruncated(t *testing.T) {
	const w, h = 4, 2
	limit := bytesPerCell*w*h + bytesSlack
	g := Parse("ab"+strings.Repeat("\x1b[m", limit)+"cd\nef", w, h) // No line ever ends
	checkShape(t, g)
	if !g.Truncated || g.Skipped == 0 || g.Plain() != "ab\n" {
		t.Errorf("truncated %v, skipped %d, text %q", g.Truncated, g.Skipped, g.Plain())
	}
	g = Parse("ab\ncd"+strings.Repeat("\x1b[m", limit)+"ef", w, h) // Nor does the last one
	if !g.Truncated || g.Skipped == 0 || g.Plain() != "ab\ncd" {
		t.Errorf("the last row: truncated %v, skipped %d, text %q", g.Truncated, g.Skipped, g.Plain())
	}
	g = Parse("ab"+strings.Repeat("\x1b[m", limit/3-8)+"cd\nef", w, h)
	if g.Truncated || g.Skipped != 0 || g.Plain() != "abcd\nef" {
		t.Errorf("under the limit: truncated %v, skipped %d, text %q", g.Truncated, g.Skipped, g.Plain())
	}
	// Past the last row nothing is read at all, however much there is.
	g = Parse("ab\ncd\n"+strings.Repeat("\x1b[2J", limit), w, h)
	if g.Truncated || g.Skipped != 0 || g.Plain() != "ab\ncd" {
		t.Errorf("a taller frame: truncated %v, skipped %d, text %q", g.Truncated, g.Skipped, g.Plain())
	}
	g = Parse(strings.Repeat("abc\n", 5000), 3, 1)
	if g.Truncated || g.Skipped != 0 || g.Plain() != "abc" {
		t.Errorf("a far taller frame: truncated %v, skipped %d, text %q", g.Truncated, g.Skipped, g.Plain())
	}
	// A real frame in a window far too small for it: a host that asserts Skipped == 0 is
	// not alarmed.
	for _, frame := range []string{goldenFrameOf(t, "TestGoldenStartupANSI.golden"), benchFrame(t)} {
		for _, size := range [][2]int{{1, 1}, {2, 1}, {10, 3}, {20, 6}, {79, 23}} {
			g = Parse(frame, size[0], size[1])
			checkShape(t, g)
			if g.Truncated || g.Skipped != 0 {
				t.Errorf("a frame of %d bytes at %d×%d: truncated %v, skipped %d", len(frame), size[0], size[1], g.Truncated, g.Skipped)
			}
		}
	}
}

// Every row has the clusters and the columns of its line as lipgloss measures it, alone,
// by ansi.StringWidth, whatever comes after the line: a UTF-8 sequence cut short takes the
// bytes left on its line with it, and none of the next line.
func TestRowsAreTheirLines(t *testing.T) {
	for _, tt := range []struct {
		frame string
		used  []int // The columns of each line
	}{
		{"ok\xf0ab\nxyz", []int{2, 3}},
		{"a \xe2\nb", []int{2, 1}},
		{"\xf0ab\nxyz", []int{1, 3}},
		{"a\xe2\x80\nxyz", []int{1, 3}},
		{"ab\xe2\nb", []int{2, 1}},
		{"a日\xf0\x9f\nbcd", []int{3, 3}},
		{"\x1b[41ma \xe2\x1b[m\nb", []int{3, 1}},
		{"ab\xf0\x130", []int{2}},
		{"ab\xe2\x1b", []int{2}},
		{"0\xd7\n0\xd7x", []int{1, 3}},
		{"\xe2\n\xe2\n\xe2", []int{1, 1, 1}},
	} {
		lines := strings.Split(tt.frame, "\n")
		g := Parse(tt.frame, 8, len(lines))
		checkShape(t, g)
		checkRowsAreLines(t, tt.frame, g)
		for y, line := range lines {
			want := ansi.StringWidth(line)
			if want != tt.used[y] || lipgloss.Width(line) != want {
				t.Errorf("%q: ansi.StringWidth gives %d and lipgloss.Width %d, the test expects %d", line, want, lipgloss.Width(line), tt.used[y])
			}
			if got := columns(t, line, 8); got != want {
				t.Errorf("%q alone takes %d columns, want %d", line, got, want)
			}
			row := g.Row(y)
			used := len(row)
			for used > 0 && row[used-1] == blank {
				used--
			}
			if used != want {
				t.Errorf("frame %q: row %d takes %d columns, its line %q takes %d", tt.frame, y, used, line, want)
			}
		}
	}
}

// Text that is not UTF-8 and sequences cut anywhere give a grid of the right shape.
func TestBrokenInput(t *testing.T) {
	inputs := []string{
		"\xff\xfe\xfd", "\xc3", "a\xc3", "\xe6\x97", "\xf4\x8e\xbb", "\xf4\x8e\xbb\xae", "\xed\xa0\x80", "\xc0\xaf",
		"\x1b", "\x1b[", "\x1b[3", "\x1b[38;2;", "\x1b]", "\x1b]8;;", "\x1bP", "\x1b_", "\x1b\x1b\x1b", "\x9b", "\x9b3", "\x90", "\x9d",
		"\x1b[" + strings.Repeat("9", 5000) + "m", "\x1b[" + strings.Repeat(";", 5000) + "m", "\x1b[" + strings.Repeat(":", 5000) + "m",
		strings.Repeat("\n", 100), strings.Repeat("日", 100), strings.Repeat("\u0301", 100), "a" + strings.Repeat("\u0301", 100),
		"\x1b[31\xc3\x1b[m", "\x1b]0;\xff\x07", "é\x1b", "\x1b[1mé\x9b1mé\x18é",
	}
	for _, in := range inputs {
		for cut := 0; cut <= len(in) && cut < 12; cut++ {
			for _, size := range [][2]int{{1, 1}, {3, 2}, {80, 24}} {
				g := Parse(in[cut:]+"x"+in[:cut], size[0], size[1])
				checkShape(t, g)
				_ = g.Plain()
				again := Parse(g.ANSI(), g.Width(), g.Height())
				checkShape(t, again)
			}
		}
	}
}
