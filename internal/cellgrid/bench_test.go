package cellgrid

import (
	"strings"
	"testing"

	"github.com/charmbracelet/x/ansi"
)

// benchFrame is a 200×60 frame of Twin's own screens: the 120×20 columns screen (sizes,
// ages, names in four scripts) beside the 80×24 startup screen, three times over.
func benchFrame(tb testing.TB) string {
	tb.Helper()
	left := strings.Split(goldenFrameOf(tb, "TestGoldenColumnsANSI.golden"), "\n")
	right := strings.Split(goldenFrameOf(tb, "TestGoldenStartupANSI.golden"), "\n")
	var lines []string
	for i := range 60 {
		lines = append(lines, left[i%len(left)]+right[i%len(right)])
	}
	frame := strings.Join(lines, "\n")
	if w, h := naturalSize(frame); w != 200 || h != 60 {
		tb.Fatalf("the frame is %d×%d", w, h)
	}
	return frame
}

// A frame Twin rendered parses without one allocation into a grid that is there already.
func TestParseAllocations(t *testing.T) {
	frame := benchFrame(t)
	g := new(Grid)
	ParseInto(g, frame, 200, 60)
	if g.Skipped != 0 || strings.TrimRight(g.Plain(), "\n") != cutPlain(frame, 200, 60) {
		t.Fatalf("skipped %d", g.Skipped)
	}
	if n := testing.AllocsPerRun(20, func() { ParseInto(g, frame, 200, 60) }); n != 0 {
		t.Errorf("ParseInto allocates %v times", n)
	}
	if n := testing.AllocsPerRun(20, func() { _ = Parse(frame, 200, 60) }); n > 1 {
		t.Errorf("Parse allocates %v times, want once, for the cells", n)
	}
}

func BenchmarkParse200x60(b *testing.B) {
	frame := benchFrame(b)
	b.SetBytes(int64(len(frame)))
	b.ReportAllocs()
	for b.Loop() {
		g := Parse(frame, 200, 60)
		_ = g
	}
}

func BenchmarkParseInto200x60(b *testing.B) {
	frame := benchFrame(b)
	g := new(Grid)
	b.SetBytes(int64(len(frame)))
	b.ReportAllocs()
	for b.Loop() {
		ParseInto(g, frame, 200, 60)
	}
}

func BenchmarkParseInto80x24(b *testing.B) {
	frame := goldenFrameOf(b, "TestGoldenStartupANSI.golden")
	g := new(Grid)
	b.SetBytes(int64(len(frame)))
	b.ReportAllocs()
	for b.Loop() {
		ParseInto(g, frame, 80, 24)
	}
}

// What the frame costs the terminal path, to compare: its width alone.
func BenchmarkStringWidth200x60(b *testing.B) {
	frame := benchFrame(b)
	b.SetBytes(int64(len(frame)))
	for b.Loop() {
		for line := range strings.SplitSeq(frame, "\n") {
			_ = ansi.StringWidth(line)
		}
	}
}

func BenchmarkRuns200x60(b *testing.B) {
	g := Parse(benchFrame(b), 200, 60)
	b.ReportAllocs()
	for b.Loop() {
		n := 0
		for y := range g.Height() {
			for run := range g.Runs(y) {
				n += len(run.Cells)
			}
		}
		if n != 200*60 {
			b.Fatal(n)
		}
	}
}

// benchFrameLTR is benchFrame with its Hebrew letters as Cyrillic ones: the same bytes
// and columns, and no right-to-left character at all.
func benchFrameLTR(tb testing.TB) string {
	tb.Helper()
	frame := strings.Map(func(r rune) rune {
		if r >= 0x0590 && r <= 0x05ff {
			return r - 0x05d0 + 0x0430
		}
		return r
	}, benchFrame(tb))
	if w, h := naturalSize(frame); w != 200 || h != 60 {
		tb.Fatalf("the frame is %d×%d", w, h)
	}
	return frame
}

func BenchmarkParseInto200x60LTR(b *testing.B) {
	frame := benchFrameLTR(b)
	g := new(Grid)
	b.SetBytes(int64(len(frame)))
	b.ReportAllocs()
	for b.Loop() {
		ParseInto(g, frame, 200, 60)
	}
}
