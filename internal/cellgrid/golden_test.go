package cellgrid

import (
	"image/color"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"
	// Its -update flag, which `go test ./... -update` gives every package: nothing here
	// is rewritten by it, the golden files being internal/twin's.
	_ "github.com/charmbracelet/x/exp/golden"
)

// The golden frames of Twin, internal/twin/testdata: screens as its render made them, in
// colour (the *ANSI* ones, render's string and a line feed) and as plain text (ansi.Strip
// of it, cut to the terminal by frame in golden_test.go there). They are read here as
// files, so this package needs nothing of Twin's.
const goldenDir = "../twin/testdata"

// goldenFrame is one golden file: its path below goldenDir and the frame in it, without
// the line feed the test that wrote it added.
type goldenFrame struct {
	name, frame string
}

// goldenFrames reads every golden file.
func goldenFrames(tb testing.TB) []goldenFrame {
	tb.Helper()
	var frames []goldenFrame
	err := filepath.WalkDir(goldenDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Ext(path) != ".golden" {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		name, err := filepath.Rel(goldenDir, path)
		frames = append(frames, goldenFrame{filepath.ToSlash(name), strings.TrimSuffix(string(data), "\n")})
		return err
	})
	if err != nil {
		tb.Fatal(err)
	}
	if len(frames) < 200 {
		tb.Fatalf("%d golden files under %s: the folder moved?", len(frames), goldenDir)
	}
	return frames
}

// goldenFrameOf is the frame of one golden file.
func goldenFrameOf(tb testing.TB, name string) string {
	tb.Helper()
	data, err := os.ReadFile(filepath.Join(goldenDir, filepath.FromSlash(name)))
	if err != nil {
		tb.Fatal(err)
	}
	return strings.TrimSuffix(string(data), "\n")
}

// naturalSize is the size a frame fills: its widest line, escape sequences and all, since
// one between two characters keeps them from being one cluster, and its lines.
func naturalSize(frame string) (w, h int) {
	for line := range strings.SplitSeq(frame, "\n") {
		w = max(w, ansi.StringWidth(line))
	}
	return w, strings.Count(ansi.Strip(frame), "\n") + 1
}

// cutPlain is what a terminal of w×h shows of a frame, as text: frame in
// internal/twin/golden_test.go, but for the blank lines at the end.
func cutPlain(frame string, w, h int) string {
	lines := strings.Split(ansi.Strip(frame), "\n")
	if len(lines) > h {
		lines = lines[:h]
	}
	for i, line := range lines {
		lines[i] = strings.TrimRight(ansi.Truncate(line, w, ""), " ")
	}
	return strings.TrimRight(strings.Join(lines, "\n"), "\n")
}

// checkAgainstCanvas compares g with lipgloss's own cell buffer of the same frame (a
// Canvas, which is ultraviolet's screen buffer in grapheme mode): the same cluster, width
// and style in every cell, the style read from the canvas's cell, not through any SGR
// reader of this package. A continuation cell is left out of the styles: the canvas gives
// it none, where the grid gives it its cluster's. Then the same grid again from what the
// canvas renders.
func checkAgainstCanvas(t *testing.T, g *Grid, frame string) {
	t.Helper()
	flags := canvasFlags(t)
	canvas := lipgloss.NewCanvas(g.Width(), g.Height()).Compose(lipgloss.NewLayer(frame))
	for y := range g.Height() {
		for x, c := range g.Row(y) {
			theirs := canvas.CellAt(x, y)
			if theirs.Content != c.Text || theirs.Width != int(c.Width) {
				t.Fatalf("row %d column %d: %q of width %d, lipgloss has %q of width %d", y, x, c.Text, c.Width, theirs.Content, theirs.Width)
			}
			if c.Continuation() {
				continue
			}
			want := Style{
				FG: canvasColor(t, theirs.Style.Fg), BG: canvasColor(t, theirs.Style.Bg), UL: canvasColor(t, theirs.Style.UnderlineColor),
				Attrs: Attrs(0).WithUnderline(UnderlineStyle(theirs.Style.Underline)),
			}
			for bit := uint8(1); bit != 0; bit <<= 1 {
				if theirs.Style.Attrs&bit == 0 {
					continue
				}
				flag, ok := flags[bit]
				if !ok {
					t.Fatalf("row %d column %d: lipgloss's cell has the attribute %08b, which no SGR code here gave", y, x, bit)
				}
				want.Attrs |= flag
			}
			if got := c.Style(); got != want {
				t.Fatalf("row %d column %d %q: style %+v, lipgloss's cell has %+v", y, x, c.Text, got, want)
			}
		}
	}
	if again := Parse(canvas.Render(), g.Width(), g.Height()); !again.Equal(g) {
		t.Errorf("the grid of lipgloss's rendering of its cells differs:\n%s", firstDifference(g, again))
	}
}

// canvasFlags is what a canvas's cell calls each attribute: its bit for the flag here,
// asked of a canvas, the constants being ultraviolet's, which this module does not import.
func canvasFlags(t *testing.T) map[uint8]Attrs {
	t.Helper()
	flags := map[uint8]Attrs{}
	for _, a := range []struct {
		code string
		flag Attrs
	}{{"1", Bold}, {"2", Faint}, {"3", Italic}, {"5", Blink}, {"6", Blink}, {"7", Reverse}, {"8", Conceal}, {"9", Strikethrough}} {
		bits := lipgloss.NewCanvas(1, 1).Compose(lipgloss.NewLayer("\x1b["+a.code+"mx")).CellAt(0, 0).Style.Attrs
		if bits == 0 || bits&(bits-1) != 0 {
			t.Fatalf("SGR %s gives a canvas cell the attributes %08b, want one bit", a.code, bits)
		}
		flags[bits] = a.flag
	}
	return flags
}

// canvasColor is a colour of a canvas's cell as a Color.
func canvasColor(t *testing.T, c color.Color) Color {
	t.Helper()
	switch c := c.(type) {
	case nil:
		return Default
	case ansi.BasicColor:
		return Indexed(uint8(c))
	case ansi.IndexedColor:
		return Indexed(uint8(c))
	case color.RGBA:
		return RGB(c.R, c.G, c.B)
	}
	t.Fatalf("a canvas cell's colour is a %T", c)
	return Default
}

// Every attribute and every form of colour, against lipgloss's cells: the golden frames
// have only the ones Twin's themes use.
func TestStylesAgainstCanvas(t *testing.T) {
	frame := strings.Join([]string{
		"\x1b[1ma\x1b[m\x1b[2mb\x1b[m\x1b[3mc\x1b[m\x1b[5md\x1b[m\x1b[6me\x1b[m\x1b[7mf\x1b[m\x1b[8mg\x1b[m\x1b[9mh\x1b[m",
		"\x1b[4mi\x1b[4:2mj\x1b[4:3mk\x1b[4:4ml\x1b[4:5mm\x1b[24mn\x1b[m\x1b[58;5;9;4mp\x1b[58;2;1;2;3mq\x1b[59mr\x1b[m",
		"\x1b[30ma\x1b[31mb\x1b[37mc\x1b[90md\x1b[97me\x1b[39mf\x1b[40mg\x1b[47mh\x1b[100mi\x1b[107mj\x1b[49mk\x1b[m",
		"\x1b[38;5;3ma\x1b[38;5;200mb\x1b[48;5;17mc\x1b[38;2;1;2;3md\x1b[48;2;255;128;0me\x1b[m\x1b[38:5:99mf\x1b[38:2::9:8:7mg\x1b[48:2:1:2:3mh\x1b[m",
		"\x1b[1;2;3;4;5;7;8;9;31;42mall\x1b[22mb\x1b[23mc\x1b[24md\x1b[25me\x1b[27mf\x1b[28mg\x1b[29mh\x1b[m",
		"\x1b[1;4;38;2;10;20;30;48;5;4m日本 e\u0301 🎉\x1b[0;7mש\x1b[m",
	}, "\n")
	w, h := naturalSize(frame)
	g := Parse(frame, w, h)
	checkShape(t, g)
	if g.Skipped != 0 {
		t.Errorf("skipped %d", g.Skipped)
	}
	checkAgainstCanvas(t, g, frame)
}

// firstDifference names the first cell two grids of one size differ in.
func firstDifference(a, b *Grid) string {
	for y := range min(a.Height(), b.Height()) {
		for x := range min(a.Width(), b.Width()) {
			if a.Row(y)[x] != b.Row(y)[x] {
				return "row " + strconv.Itoa(y) + " column " + strconv.Itoa(x) + ": " + describe(a.Row(y)[x]) + " and " + describe(b.Row(y)[x])
			}
		}
	}
	return "sizes " + strconv.Itoa(a.Width()) + "×" + strconv.Itoa(a.Height()) + " and " + strconv.Itoa(b.Width()) + "×" + strconv.Itoa(b.Height())
}

func describe(c Cell) string {
	return "{" + c.Text + " " + strconv.Itoa(int(c.Width)) + " fg " + c.FG.String() + " bg " + c.BG.String() + " ul " + c.UL.String() + " attrs " + strconv.Itoa(int(c.Attrs)) + "}"
}

// sizedGoldens are the colour goldens with the terminal size their tests give them
// (goldenModel's width and height in internal/twin).
var sizedGoldens = map[string][2]int{
	"TestGoldenStartupANSI.golden":         {80, 24},
	"TestGoldenCmdlineANSI.golden":         {80, 24},
	"TestGoldenInsertMenuANSI.golden":      {80, 24},
	"TestGoldenColumnsANSI.golden":         {120, 20},
	"TestGoldenIconsLSColorsANSI.golden":   {120, 20},
	"TestGoldenThemes/ansi_dark.golden":    {80, 24},
	"TestGoldenThemes/ansi_light.golden":   {80, 24},
	"TestGoldenThemes/mono.golden":         {80, 24},
	"TestGoldenThemes/nord_dark.golden":    {80, 24},
	"TestGoldenThemes/nord_light.golden":   {80, 24},
	"TestGoldenThemes/gruvbox_dark.golden": {80, 24},
}

// The parity proof on the frames in colour: the grid of each shows the text the terminal
// shows (ansi.Strip of the frame, cut as Twin's golden tests cut it), in the same columns,
// with nothing left out, and agrees cell by cell with lipgloss's own cell buffer.
func TestParseGoldenANSI(t *testing.T) {
	seen, themes := 0, 0
	for _, f := range goldenFrames(t) {
		if !strings.Contains(f.frame, "\x1b") {
			continue
		}
		seen++
		theme := strings.HasPrefix(f.name, "TestGoldenThemes/")
		if theme {
			themes++
		}
		t.Run(f.name, func(t *testing.T) {
			w, h := naturalSize(f.frame)
			if theme && (w != 80 || h != 24) {
				t.Fatalf("a theme's frame of %d×%d, want 80×24", w, h)
			}
			if size, ok := sizedGoldens[f.name]; ok {
				if w != size[0] || h != size[1] {
					t.Fatalf("the frame fills %d×%d, its terminal is %d×%d", w, h, size[0], size[1])
				}
			}
			g := Parse(f.frame, w, h)
			checkShape(t, g)
			if g.Skipped != 0 || g.Truncated {
				t.Errorf("skipped %d, truncated %v", g.Skipped, g.Truncated)
			}
			if got, want := strings.TrimRight(g.Plain(), "\n"), cutPlain(f.frame, w, h); got != want {
				t.Errorf("the grid's text is not the frame's:\n%s\nwant:\n%s", got, want)
			}
			for y, line := range strings.Split(f.frame, "\n") {
				if got, want := columns(t, line, w), ansi.StringWidth(line); got != want {
					t.Errorf("line %d takes %d columns, ansi.StringWidth says %d", y, got, want)
				}
			}
			checkRowsAreLines(t, f.frame, g)
			checkAgainstCanvas(t, g, f.frame)
			if again := Parse(g.ANSI(), w, h); !again.Equal(g) || again.Skipped != 0 {
				t.Errorf("written and read again the grid differs: %s", firstDifference(g, again))
			}
			// A smaller terminal cuts the frame as ansi.Truncate does.
			for _, size := range [][2]int{{w - 1, h - 1}, {w / 2, h / 2}, {7, 3}, {1, 1}} {
				cut := Parse(f.frame, size[0], size[1])
				checkShape(t, cut)
				checkRowsAreLines(t, f.frame, cut)
				if cut.Skipped != 0 || cut.Truncated {
					t.Errorf("cut to %d×%d: skipped %d, truncated %v", size[0], size[1], cut.Skipped, cut.Truncated)
				}
				if got, want := strings.TrimRight(cut.Plain(), "\n"), cutPlain(f.frame, size[0], size[1]); got != want {
					t.Errorf("cut to %d×%d the grid's text is not the frame's:\n%s\nwant:\n%s", size[0], size[1], got, want)
				}
			}
		})
	}
	if seen < 40 || themes < 11 {
		t.Errorf("%d frames in colour, %d of them themes: fewer than there are", seen, themes)
	}
	for name := range sizedGoldens {
		if _, err := os.Stat(filepath.Join(goldenDir, filepath.FromSlash(name))); err != nil {
			t.Errorf("a golden file with a size here is gone: %v", err)
		}
	}
}

// The styles of one frame, by hand: the startup screen's borders, cursor row and key bar
// in the default theme.
func TestParseGoldenStartupStyles(t *testing.T) {
	g := Parse(goldenFrameOf(t, "TestGoldenStartupANSI.golden"), 80, 24)
	kinds := map[ColorKind]int{}
	attrs := Attrs(0)
	styles := map[Style]bool{}
	for y := range g.Height() {
		for _, c := range g.Row(y) {
			kinds[c.FG.Kind()]++
			attrs |= c.Attrs
			styles[c.Style()] = true
		}
	}
	if kinds[ColorRGB] == 0 || kinds[ColorDefault] == 0 || len(styles) < 6 || !attrs.Has(Bold) {
		t.Errorf("foregrounds %v, %d styles, attributes %b", kinds, len(styles), attrs)
	}
	// The top left corner of the active pane's border, and the cursor row under it: one
	// background from the border's inside to the other border.
	if c := g.Row(0)[0]; c.Text != "┌" || c.FG.Kind() != ColorRGB {
		t.Errorf("corner %s", describe(c))
	}
	cursor := g.Row(1)
	if cursor[0].Text != "│" || cursor[1].BG.Kind() != ColorRGB || cursor[1].BG != cursor[38].BG || cursor[0].BG != Default {
		t.Errorf("cursor row: %s, %s, %s", describe(cursor[0]), describe(cursor[1]), describe(cursor[38]))
	}
}

// Every golden frame, the plain ones too (names in Hebrew, Russian, Japanese, emoji, Kitty
// placeholders written by the real preview): the grid's text is the file's, line by line,
// and each line takes the columns ansi.StringWidth says.
func TestParseGoldenFiles(t *testing.T) {
	placeholders := 0
	for _, f := range goldenFrames(t) {
		w, h := naturalSize(f.frame)
		g := Parse(f.frame, w, h)
		checkShape(t, g)
		if g.Skipped != 0 || g.Truncated {
			t.Errorf("%s: skipped %d, truncated %v", f.name, g.Skipped, g.Truncated)
		}
		if got, want := strings.TrimRight(g.Plain(), "\n"), cutPlain(f.frame, w, h); got != want {
			t.Errorf("%s: the grid's text is not the frame's:\n%s\nwant:\n%s", f.name, got, want)
		}
		for y, line := range strings.Split(f.frame, "\n") {
			if got, want := columns(t, line, w), ansi.StringWidth(line); got != want {
				t.Errorf("%s: line %d takes %d columns, ansi.StringWidth says %d", f.name, y, got, want)
			}
		}
		marked := 0
		for y := range g.Height() {
			for _, c := range g.Row(y) {
				if c.Placeholder {
					marked++
					if c.Width != 1 || len([]rune(c.Text)) < 3 {
						t.Errorf("%s: placeholder %q of width %d", f.name, c.Text, c.Width)
					}
				}
			}
		}
		if want := strings.Count(f.frame, string(kitty.Placeholder)); marked != want {
			t.Errorf("%s: %d placeholder cells, the frame has %d", f.name, marked, want)
		}
		placeholders += marked
	}
	if placeholders == 0 {
		t.Error("no golden frame with Kitty placeholders: TestGoldenKittyViewer had some")
	}
}
