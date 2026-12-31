package host

import (
	"maps"
	"math/rand/v2"
	"slices"
	"testing"

	"golang.org/x/text/unicode/bidi"

	"github.com/meirka8/twin/internal/cellgrid"
)

// xtextOrder is the visual order golang.org/x/text gives text at the base direction: the
// index of the character at each place from the left. Its public API (Paragraph, Order,
// Run) tells of every character only whether its level is odd: the runs are in the
// text's order, each with a direction. That is the whole order when the levels are two
// that follow one another, so ok is false where they are not: at a left-to-right base a
// number after Hebrew is at level 2, which the API cannot tell from the 0 of the Latin
// beside it, so a text with a digit is not compared there. The base can be forced to the
// right only (DefaultDirection); from the left it is the first letter's, so ok is false
// too for a text read from the left whose first letter is read from the right.
func xtextOrder(t *testing.T, text []rune, rtl bool) (order []int, ok bool) {
	t.Helper()
	if !rtl {
		strong := false
		for _, r := range text {
			props, _ := bidi.LookupRune(r)
			switch c := props.Class(); {
			case c == bidi.EN || c == bidi.AN:
				return nil, false
			case c == bidi.L:
				strong = true
			case (c == bidi.R || c == bidi.AL) && !strong:
				return nil, false
			}
		}
	}
	var p bidi.Paragraph
	var opts []bidi.Option
	if rtl {
		opts = append(opts, bidi.DefaultDirection(bidi.RightToLeft))
	}
	if _, err := p.SetString(string(text), opts...); err != nil {
		t.Fatal(err)
	}
	o, err := p.Order()
	if err != nil {
		t.Fatal(err)
	}
	levels := make([]int, len(text)) // 0 and 1 from the left, 1 and 2 from the right
	for i := range o.NumRuns() {
		run := o.Run(i)
		start, end := run.Pos()
		for at := start; at <= end; at++ {
			switch {
			case run.Direction() == bidi.RightToLeft:
				levels[at] = 1
			case rtl:
				levels[at] = 2
			}
		}
	}
	// L2: from the highest level to the lowest odd one, every stretch at it or above is
	// reversed.
	order = make([]int, len(text))
	for i := range order {
		order[i] = i
	}
	for lv := 2; lv >= 1; lv-- {
		for i := 0; i < len(levels); i++ {
			if levels[i] < lv {
				continue
			}
			j := i
			for j < len(levels) && levels[j] >= lv {
				j++
			}
			slices.Reverse(order[i:j])
			i = j
		}
	}
	return order, true
}

// gridOrder is the visual order the grid gives text as one field at the base direction;
// ok is false when the grid does not hold it a character a cell.
func gridOrder(text []rune, rtl bool) (order []int, ok bool) {
	mark := ltrMark
	if rtl {
		mark = rtlMark
	}
	n := len(text)
	g := cellgrid.Parse(mark+string(text)+endMark, n, 1)
	if f := g.Fields(0); g.Skipped != 0 || len(f) != 1 || f[0].X0 != 0 || f[0].X1 != n {
		return nil, false
	}
	for x, c := range g.Row(0) {
		if c.Text != string(text[x]) {
			return nil, false
		}
	}
	order = make([]int, n)
	for i := range order {
		order[i] = i
	}
	g.ToVisual(&cellgrid.Bidi{Moved: func(_, from, to int) { order[to] = from }})
	return order, true
}

// The grid's reordering against golang.org/x/text's, which is the reference
// implementation of UAX #9 in Go, through its public API: some ten thousand texts made
// at random, with a fixed seed, of characters whose class is the same in every Unicode
// from 15 on (x/text's tables are those of the Go that builds it), each as one field at
// both base directions, a character a cell. Every order must be the same.
//
// What the API lets through (xtextOrder): every text read from the right, and those read
// from the left that have no digit and start with no right-to-left letter. What it cannot
// compare at all is left out of the alphabets: brackets, since Paragraph never pairs them
// (it gives the core each bracket itself as its pair's value, where the core pairs equal
// values, so N0 does nothing there), and combining marks, which the grid keeps in their
// letter's cell. internal/cellgrid holds both itself, to GNU FriBidi's answers and by
// hand (TestBidiCases, TestBidiMarkAfterBracket, TestBidiCanonicalBrackets).
func TestBidiAgainstXText(t *testing.T) {
	alphabets := map[string]string{
		"general": "abcxyz" + "אבגדהו" + "אבגדהו" + "ابتث" + "0123456789" + "٠١٢٣" + "+-" + "#$%" + ",.:/" + "        " + "!?&*_=;'\"" + "<>«»",
		"letters": "abcabc" + "אבגאבג" + "ابت" + "+-" + "#$%" + ",.:/" + "      " + "!?&_=" + "<>«»",
		"numbers": "a" + "אב" + "اب" + "0123456789012345" + "٠١٢٣٠١٢٣" + "+-+-" + "#$%#$%" + ",.:/,.:/" + "   ",
		"spaces":  "aa" + "אבג" + "ا" + "1" + "          " + "!.",
	}
	for _, name := range slices.Sorted(maps.Keys(alphabets)) {
		letters := []rune(alphabets[name])
		rnd := rand.New(rand.NewPCG(20261225, uint64(len(letters))))
		compared := [2]int{}
		failed := 0
		for _, n := range []int{1, 2, 3, 4, 5, 6, 8, 12, 20, 40} {
			for range 200 {
				text := make([]rune, n)
				for i := range text {
					text[i] = letters[rnd.IntN(len(letters))]
				}
				for side, rtl := range []bool{false, true} {
					want, ok := xtextOrder(t, text, rtl)
					if !ok {
						continue
					}
					got, cells := gridOrder(text, rtl)
					if !cells {
						t.Fatalf("%s: the grid does not hold %+q a character a cell", name, string(text))
					}
					compared[side]++
					if !slices.Equal(got, want) {
						if failed++; failed <= 5 {
							t.Errorf("%s: %+q read from the right (%v) is seen in the order %v, and by x/text %s in %v", name, string(text), rtl, got, bidi.UnicodeVersion, want)
						}
					}
				}
			}
		}
		if failed > 5 {
			t.Errorf("%s: and %d more", name, failed-5)
		}
		if compared[0] < 150 || compared[1] != 2000 {
			t.Errorf("%s: %d texts compared from the left and %d from the right", name, compared[0], compared[1])
		}
	}
	// The API and this reading of it, on texts whose order is known: a number after Hebrew
	// read from the right, and Hebrew in Latin read from the left.
	for text, want := range map[string][]int{"אב 12 c": {6, 5, 3, 4, 2, 1, 0}, "אב-c.": {4, 3, 2, 1, 0}} {
		if got, ok := xtextOrder(t, []rune(text), true); !ok || !slices.Equal(got, want) {
			t.Errorf("x/text orders %+q read from the right as %v, want %v", text, got, want)
		}
	}
	if got, ok := xtextOrder(t, []rune("a אב, גד c"), false); !ok || !slices.Equal(got, []int{0, 1, 7, 6, 5, 4, 3, 2, 8, 9}) {
		t.Errorf("x/text orders Hebrew in Latin as %v", got)
	}
	if _, ok := xtextOrder(t, []rune("a אב 1"), false); ok {
		t.Error("a text with a digit is compared from the left")
	}
}
