package cellgrid

import (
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
