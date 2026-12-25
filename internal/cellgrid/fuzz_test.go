package cellgrid

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"
)

// whole reports whether every cell of g holds one cluster of its width, in UTF-8 and with
// nothing Parse joined to it: the grids ANSI writes back exactly. (What a broken UTF-8
// sequence clusters with depends on the bytes after it.)
func whole(g *Grid) bool {
	for i := range g.cells {
		c := &g.cells[i]
		if c.Width == 0 {
			continue
		}
		if cluster, w := ansi.FirstGraphemeCluster(c.Text, ansi.GraphemeWidth); len(cluster) != len(c.Text) || w != int(c.Width) || !utf8.ValidString(c.Text) {
			return false
		}
	}
	return true
}

// FuzzParse: whatever the frame and the size, Parse does not panic and gives a grid of
// that size all through, the same into a grid that held another frame; every row is its
// line read alone, and every line takes the columns ansi.StringWidth gives it; a grid with
// nothing left out has the text of ansi.Strip; and a grid of whole cells written back as a
// frame reads as itself.
func FuzzParse(f *testing.F) {
	for _, g := range goldenFrames(f) {
		if w, h := naturalSize(g.frame); strings.Contains(g.frame, "\x1b") || strings.Contains(g.name, "Kitty") || strings.Contains(g.name, "Columns") {
			f.Add(g.frame, w, h)
		}
	}
	for _, s := range widthStrings {
		f.Add(s, 20, 1)
		f.Add("\x1b[1;38;2;1;2;3m"+s+"\x1b[m\n"+s, 9, 3)
	}
	for _, s := range []string{
		"\x1b[38:2::1:2:3;4:3;58:5:9mcurly\x1b[m", "\x1b]8;;https://example.com\x1b\\link\x1b]8;;\x07", "a\x1b_Gi=1;AAAA\x1b\\b",
		"\x1b[2J\x1b[H\x1b[?25l", "\x1bPq#0\x1b\\", "tab\there\r\n", "\xff\xc3\x1b[\xe6\x97", "e\x1b[31m\u0301", "\x9b31m\x9d0;t\x9c",
		"0\xe2", "0\xd7", "\xe2\n", "\xf0\x1b[", "ab\xf0\x9f\n\n",
		"\x1b[" + strings.Repeat("9", 400) + ";" + strings.Repeat("1;", 80) + "m", "\x1b[3\n1mx", "ab\x1b", "\U0010EEEE\u0305\u0305", "\x1b[38;2;1;2;3m\U0010EEEE\u0305\u030d\U0010EEEE\u0305\u030e\x1b[m", "\x1b[38;2;0;0;9m\U0010EEEE\u0305\u0305\u0301\U0010EEEE\u0305",
		// What the fuzzing found to matter: UTF-8 cut short at the end, before a line feed
		// or a control character; a cluster of no width that ends in a space; two
		// characters an escape sequence keeps from being one cluster.
		"0\xe2", "0\xd7", "\xe2\n", "\x1e", "\xf0\x130", "0\u0604 ", "🇮\x1b[m🇮",
		// What the review found: UTF-8 cut short at a line's end with more lines after it,
		// a line feed inside a sequence, a wide cluster cut in a coloured row, and marks
		// parted from their letter without end (TestJoinedTextIsBounded has the long one:
		// a seed of its size would slow the fuzzing down).
		"ok\xf0ab\nxyz", "a \xe2\nb", "a\x1b]0;x\nb", "\x1b[41mab日c\x1b[m",
		"e" + strings.Repeat("\u0301\x00", 400), "e" + strings.Repeat("\u0301\x1b[m", 400),
		// The marks of a field (bidi.go), whole, cut short, with other parameters, one in
		// another, over a line feed, and with what joins the cell before a mark.
		"a\x1b[2]אב\x1b[0]c", "\x1b[1]ab\x1b[]", "\x1b[2]\x1b[1]א\x1b[0]\x1b[0]", "\x1b[2]א\nב\x1b[0]", "\x1b[3]a\x1b[2;1]b\x1b[02]c\x1b[2 ]d",
		"\x1b[2", "ab\x1b[2]", "e\x1b[2]\u0301\x1b[0]", "\x9b2]אב\x9b0]", "\x1b[2]日本\x1b[0]語",
	} {
		f.Add(s, 10, 2)
		f.Add(s, 0, 0)
		f.Add(s, -1, 300)
	}
	f.Fuzz(func(t *testing.T, frame string, w, h int) {
		w, h = int(int16(w))%300, int(int16(h))%120
		g := Parse(frame, w, h)
		if g.Width() != max(w, 0) || g.Height() != max(h, 0) {
			t.Fatalf("a grid of %d×%d for %d×%d", g.Width(), g.Height(), w, h)
		}
		checkShape(t, g)
		// A cell made by hand of what the frame holds, marked a placeholder whatever its
		// text, cut short at either end: Placement never panics, and reads only a whole one.
		for _, c := range g.cells {
			for cut := range min(len(c.Text), 8) + 1 {
				for _, text := range [2]string{c.Text[:cut], c.Text[cut:]} {
					hand := Cell{Text: text, FG: RGB(1, 2, 3), Width: 1, Placeholder: true}
					if _, row, col, ok := hand.Placement(); ok && text != placeholder+string(kitty.Diacritic(row))+string(kitty.Diacritic(col)) {
						t.Fatalf("the hand-made cell %q gives the placement %d,%d", text, row, col)
					}
				}
			}
		}
		plain := g.Plain()
		if n := strings.Count(plain, "\n"); g.Height() > 0 && n != g.Height()-1 {
			t.Fatalf("the text has %d lines, the grid %d rows", n+1, g.Height())
		}
		// Into a grid that held a frame of another size, larger or smaller: the same grid,
		// and nothing of the old one left past it.
		for _, old := range [][2]int{{w + 3, h + 2}, {w / 2, h / 2}, {0, 0}} {
			again := Parse("\x1b[1;41m日本語 e\u0301\x1b[2Jx\nold", old[0], old[1])
			ParseInto(again, frame, w, h)
			if !again.Equal(g) || again.Skipped != g.Skipped || again.Truncated != g.Truncated {
				t.Fatalf("into a grid that was %d×%d: %s, skipped %d and %d", old[0], old[1], firstDifference(g, again), g.Skipped, again.Skipped)
			}
			checkShape(t, again)
			for _, c := range again.cells[len(again.cells):cap(again.cells)] {
				if c != (Cell{}) {
					t.Fatalf("into a grid that was %d×%d: a cell past the grid still holds %+v", old[0], old[1], c)
				}
			}
		}
		checkRowsAreLines(t, frame, g)
		if whole(g) {
			back := Parse(g.ANSI(), g.Width(), g.Height())
			if !back.Equal(g) {
				t.Fatalf("written and read again the grid differs: %s\n%q", firstDifference(g, back), g.ANSI())
			}
		}
		if len(frame) > 1<<14 {
			return
		}
		// The columns of each line, whatever is in it.
		for _, line := range strings.Split(frame, "\n") {
			if want := ansi.StringWidth(line); want < 4096 {
				if got := columns(t, line, want+2); got != want {
					t.Fatalf("%q takes %d columns, ansi.StringWidth says %d", line, got, want)
				}
			}
		}
		// The text, when all of the frame is text and SGR: at the size the frame fills, the
		// grid has all of it, and each row fills the columns of its line. (ansi.Strip reads
		// a broken UTF-8 sequence its own way.)
		if nw, nh := naturalSize(frame); utf8.ValidString(frame) && nw > 0 && nw*nh <= 1<<16 { // A grid of no cells reads nothing
			full := Parse(frame, nw, nh)
			checkShape(t, full)
			checkRowsAreLines(t, frame, full)
			if full.Skipped != 0 {
				return
			}
			lines := strings.Split(ansi.Strip(frame), "\n")
			for i := range lines {
				lines[i] = strings.TrimRight(lines[i], " ")
			}
			if got, want := full.Plain(), strings.Join(lines, "\n"); got != want {
				t.Fatalf("the grid's text is %q, ansi.Strip gives %q", got, want)
			}
		}
	})
}

// separatesText reports whether a cell of this text ends a run of loose text, as the
// package comment of bidi.go lists them: written again here, not asked of separates.
func separatesText(c Cell) bool {
	r, _ := utf8.DecodeRuneInString(c.Text) // Its first character, whatever joined it
	return c.Placeholder || c.Text != "" && (r == '/' || r == '|' || r >= 0x2500 && r <= 0x259f || r >= 0x2190 && r <= 0x21ff)
}

// FuzzToVisual: whatever the frame, its marks and the size, ToVisual does not panic and
// leaves a grid of the same shape with the same fields; every row holds the cells it held,
// each once, a mirrored character in place of the one it mirrors; no cell leaves its field,
// and one outside every field crosses no field, no separator and no two blanks; a row with
// no right-to-left character and no field read from the right is untouched; the cells put
// back where they came from are the frame's again; a second call changes nothing; and a
// grid and a memory that held another frame give the same.
func FuzzToVisual(f *testing.F) {
	for _, g := range goldenFrames(f) {
		if w, h := naturalSize(g.frame); strings.ContainsFunc(g.frame, func(r rune) bool { return r >= 0x590 && r <= 0x8ff }) && len(g.frame) < 1<<14 {
			f.Add(g.frame, w, h)
		}
	}
	for i, c := range bidiCases(f) {
		if i%40 == 0 {
			f.Add(rtl(string(c.text))+" "+string(c.text)+" "+ltr(string(c.text)), 3*len(c.text)+2, 1)
		}
	}
	for _, s := range []string{
		"\x1b[2]", "\x1b[2", "\x1b[2]\x1b[1]\x1b[0]\x1b[0]", "\x1b[2]א\nב\x1b[0]", "\x1b[22]אב", "\x1b[2;]אב", "\x9b2]אב\x9b0]", "\x1b[2]אב\x1b[", "\x1b[2]\x1b[2]\x1b[2]אב",
		"אב\x1b[2]", "\x1b[0]אב", "\x1b[1]אב גד\x1b[0]  הו", "אב  גד │ הו/זח | טי → כל", "\x1b[2]日本א😀\x1b[0]ב日", "א\x1b[2]\u05b8ב\x1b[0]", "\x1b[2]a(b[c)d]\x1b[0]",
		"\x1b[2]" + strings.Repeat("(", 70) + "א" + strings.Repeat(")", 70), "\x1b[2]א\U0010EEEE\u0305\u0305ב\x1b[0]", "א\U0010EEEE\u0305\u0305ב", "\x1b[2]ab  cd\x1b[0]",
		"\x1b[7m\x1b[2]א\x1b[27mב\x1b[0]", "\x1b[2]\u00adא\u200bב\u00ad", "\x1b[2]ا 1-2 ٣,٤ $5%\x1b[0]", "\xd7\x1b[2]\xd7\x90\xd7", "\x1b[2]א\tב\x1b[0]",
	} {
		f.Add(s, 12, 2)
		f.Add(s, 3, 1)
		f.Add(s, 0, 0)
	}
	used, memory := Parse("\x1b[2]שלום (עולם) 12\x1b[0] אב", 9, 3), new(Bidi)
	f.Fuzz(func(t *testing.T, frame string, w, h int) {
		w, h = int(int16(w))%300, int(int16(h))%120
		g, was := Parse(frame, w, h), Parse(frame, w, h)
		w, h = g.Width(), g.Height()
		src := make([]int, w*h) // The column each cell came from, row after row
		for i := range src {
			src[i] = i % max(w, 1)
		}
		b := Bidi{Moved: func(y, from, to int) {
			if y < 0 || y >= h || from < 0 || from >= w || to < 0 || to >= w || from == to || src[y*w+to] != to {
				t.Fatalf("moved from column %d to %d of row %d, of %d×%d", from, to, y, w, h)
			}
			src[y*w+to] = from
		}}
		g.ToVisual(&b)
		checkShape(t, g)
		if !g.Visual() || g.Skipped != was.Skipped || g.Truncated != was.Truncated {
			t.Fatalf("visual %v, skipped %d and %d", g.Visual(), g.Skipped, was.Skipped)
		}
		for y := range h {
			row, old, from := g.Row(y), was.Row(y), src[y*w:(y+1)*w]
			fields := slices.Clone(was.Fields(y))
			if !slices.Equal(g.Fields(y), fields) {
				t.Fatalf("row %d has the fields %v, had %v", y, g.Fields(y), fields)
			}
			fieldOf := func(x int) int {
				for i, f := range fields {
					if x >= f.X0 && x < f.X1 {
						return i
					}
				}
				return -1
			}
			for i, f := range fields {
				if f.X0 < 0 || f.X0 >= f.X1 || f.X1 > w || i > 0 && f.X0 < fields[i-1].X1 {
					t.Fatalf("row %d has the fields %v", y, fields)
				}
			}
			taken := make([]bool, w)
			back := make([]Cell, w)
			quiet := !slices.ContainsFunc(fields, func(f Field) bool { return f.RTL })
			for x, c := range row {
				s := from[x]
				if taken[s] {
					t.Fatalf("row %d: column %d is seen twice", y, s)
				}
				taken[s] = true
				// The cell it was, or its mirror.
				back[s] = c
				if o := old[s]; c != o {
					r, size := utf8.DecodeRuneInString(o.Text)
					m := mirrorOf(r)
					back[s].Text = o.Text
					if size != len(o.Text) || m == nil || m.to != c.Text || back[s] != o {
						t.Fatalf("row %d: column %d holds %s, which is not %s of column %d", y, x, describe(c), describe(o), s)
					}
				}
				if r, _ := utf8.DecodeRuneInString(old[x].Text); classOf(r) == cR || classOf(r) == cAL {
					quiet = false
				}
				if s == x {
					continue
				}
				// Where it may have come from.
				lo, hi := min(s, x), max(s, x)
				if fi := fieldOf(s); fi >= 0 {
					if fieldOf(x) != fi {
						t.Fatalf("row %d: the cell of column %d left its field %v for column %d", y, s, fields[fi], x)
					}
					continue
				}
				for i := lo; i <= hi; i++ {
					if fieldOf(i) >= 0 || separatesText(old[i]) || i < hi && strings.HasPrefix(old[i].Text, " ") && strings.HasPrefix(old[i+1].Text, " ") {
						t.Fatalf("row %d: the cell of column %d went to column %d, past column %d (%s)", y, s, x, i, describe(old[i]))
					}
				}
			}
			if !slices.Equal(back, old) {
				t.Fatalf("row %d put back is not the frame's", y)
			}
			if quiet && !slices.Equal(row, old) {
				t.Fatalf("row %d has no right-to-left text and changed", y)
			}
		}
		// Twice is once.
		once := slices.Clone(g.cells)
		g.ToVisual(&b)
		if !slices.Equal(g.cells, once) {
			t.Fatal("a second call changed the grid")
		}
		// Into a grid, and with a memory, that held other frames.
		ParseInto(used, frame, w, h)
		used.ToVisual(memory)
		if !used.Equal(g) {
			t.Fatalf("a grid and a memory used before give another order: %s", firstDifference(g, used))
		}
	})
}
