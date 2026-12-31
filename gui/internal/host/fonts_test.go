package host

import (
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-gui-org/go-glyph"
	"github.com/go-gui-org/go-gui/gui"

	"github.com/meirka8/twin/internal/twin"
)

// The font is the look's over the default one, its size in points; the families to fall
// back on are the look's, then the built-in ones, of those installed, each once, and
// never the main one; the families asked for that are not installed are named.
func TestFontsOf(t *testing.T) {
	installed := newCatalogue([]string{"DejaVu Sans", "DejaVu Sans Mono", "Fancy Mono", "Liberation Mono", "Noto Rashi Hebrew", "Noto Sans Hebrew"})
	for _, tc := range []struct {
		name     string
		look     lookFont
		cat      catalogue
		font     font
		fallback []string
		own      int
		missing  []string
	}{
		{name: "nothing asked for", cat: installed, font: font{"monospace", 14},
			fallback: []string{"DejaVu Sans Mono", "Liberation Mono", "DejaVu Sans", "Noto Sans Hebrew"}},
		{name: "a family in another case, and a size", look: lookFont{family: "fancy MONO", size: 12}, cat: installed, font: font{"Fancy Mono", 16},
			fallback: []string{"DejaVu Sans Mono", "Liberation Mono", "DejaVu Sans", "Noto Sans Hebrew"}},
		{name: "the default size is 10.5 points", look: lookFont{size: 10.5}, cat: installed, font: font{"monospace", 14},
			fallback: []string{"DejaVu Sans Mono", "Liberation Mono", "DejaVu Sans", "Noto Sans Hebrew"}},
		{name: "a built-in family as the main one is not fallen back on", look: lookFont{family: "Liberation Mono"}, cat: installed, font: font{"Liberation Mono", 14},
			fallback: []string{"DejaVu Sans Mono", "DejaVu Sans", "Noto Sans Hebrew"}},
		{name: "the look's families first, once each", look: lookFont{fallback: []string{"noto sans hebrew", "Fancy Mono", "Noto Sans Hebrew", "sans-serif"}}, cat: installed, font: font{"monospace", 14},
			fallback: []string{"Noto Sans Hebrew", "Fancy Mono", "sans-serif", "DejaVu Sans Mono", "Liberation Mono", "DejaVu Sans"}, own: 3},
		{name: "a family that is not installed", look: lookFont{family: "Nope Mono", fallback: []string{"Neither", "DejaVu Sans"}}, cat: installed, font: font{"monospace", 14},
			fallback: []string{"DejaVu Sans", "DejaVu Sans Mono", "Liberation Mono", "Noto Sans Hebrew"}, own: 1, missing: []string{"Nope Mono", "Neither"}},
		{name: "a generic name is installed", look: lookFont{family: "Sans-Serif"}, cat: installed, font: font{"sans-serif", 14},
			fallback: []string{"DejaVu Sans Mono", "Liberation Mono", "DejaVu Sans", "Noto Sans Hebrew"}},
		{name: "no catalogue: as written, and nothing built in", look: lookFont{family: "Whatever", fallback: []string{"Any"}}, font: font{"Whatever", 14},
			fallback: []string{"Any"}, own: 1},
	} {
		f, fallback, own, missing := fontsOf(tc.look, tc.cat)
		if f != tc.font || !slices.Equal(fallback, tc.fallback) || own != tc.own || !slices.Equal(missing, tc.missing) {
			t.Errorf("%s: font %+v, fallback %q of which %d are the look's, missing %q; want %+v, %q, %d, %q",
				tc.name, f, fallback, own, missing, tc.font, tc.fallback, tc.own, tc.missing)
		}
	}
	// The built-in families are plain text faces: none of the kinds a Hebrew reader would
	// not want a file's name in.
	for _, fam := range fallbackFamilies {
		for _, no := range []string{"rashi", "serif hebrew", "kufi", "nastaliq", "cursive", "script"} {
			if strings.Contains(strings.ToLower(fam), no) {
				t.Errorf("%q is among the built-in fallback families", fam)
			}
		}
	}
}

// tableFonts is a text measurer whose fonts are the test's: each family is a file with
// the characters it has, and a character a family lacks is drawn, as go-glyph does it,
// from the first file of order that has it, or else as the family's missing-glyph box.
type tableFonts struct {
	files   map[string]string  // A family's file
	has     map[string]string  // A file's characters
	order   []string           // The files go-glyph falls back on, in its order
	ascents map[string]float32 // A family's ascent, 13 without one
	widths  map[string]float32 // A family's advance, 8.4 without one
	layouts *int               // Counts the layouts
}

func (tf tableFonts) file(family string) string {
	if f, ok := tf.files[family]; ok {
		return f
	}
	return tf.files["sans-serif"] // What go-glyph gives a family it does not know
}

func (tf tableFonts) LayoutText(text string, st gui.TextStyle, _ float32) (glyph.Layout, error) {
	if tf.layouts != nil {
		*tf.layouts++
	}
	own := tf.file(st.Family)
	var l glyph.Layout
	for _, r := range text {
		file, id := own, uint32(r)
		if !strings.ContainsRune(tf.has[own], r) {
			id = 0
			for _, f := range tf.order {
				if strings.ContainsRune(tf.has[f], r) {
					file, id = f, uint32(r)
					break
				}
			}
		}
		if n := len(l.Items); n == 0 || l.Items[n-1].FontPath != file {
			l.Items = append(l.Items, glyph.Item{FontPath: file, GlyphStart: len(l.Glyphs)})
		}
		l.Items[len(l.Items)-1].GlyphCount++
		l.Glyphs = append(l.Glyphs, glyph.Glyph{GlyphID: id, Shaped: true})
	}
	return l, nil
}

func (tf tableFonts) TextWidth(text string, st gui.TextStyle) float32 {
	w, ok := tf.widths[st.Family]
	if !ok {
		w = 8.4
	}
	return w * st.Size / fontSize * float32(len([]rune(text)))
}
func (tableFonts) TextHeight(string, gui.TextStyle) float32 { return 16.8 }
func (tableFonts) FontHeight(gui.TextStyle) float32         { return 16.8 }
func (tf tableFonts) FontAscent(st gui.TextStyle) float32 {
	if a, ok := tf.ascents[st.Family]; ok {
		return a * st.Size / fontSize
	}
	return 13 * st.Size / fontSize
}

// hebrewFonts are fonts as a machine with the Noto fonts has them: a monospace font
// without Hebrew, and go-glyph's own order, which finds a Rashi face first.
func hebrewFonts(layouts *int) tableFonts {
	const latin = " abcdefghijklmnopqrstuvwxyz._é"
	const hebrew = "אבגדהוזחטיכלמנסעפצקרשתךםןףץ"
	return tableFonts{
		files: map[string]string{
			"monospace": "/f/mono.ttf", "Main Mono": "/f/mono.ttf", "sans-serif": "/f/sans.ttf", "Plain Sans": "/f/sans.ttf",
			"Rashi Hebrew": "/f/rashi.ttf", "Plain Hebrew": "/f/hebrew.ttf", "Hebrew Mono": "/f/hebrew-mono.ttf",
			"Han Sans": "/f/han.ttf", "Icons": "/f/icons.ttf", "Squatter": "/f/squatter.ttf",
		},
		has: map[string]string{
			"/f/mono.ttf": latin, "/f/sans.ttf": latin + hebrew + "Ω", "/f/rashi.ttf": hebrew + "₪", "/f/hebrew.ttf": " " + hebrew,
			"/f/hebrew-mono.ttf": latin + hebrew, "/f/han.ttf": " 中文", "/f/icons.ttf": " \uf07b", "/f/squatter.ttf": latin + "\uf07b中",
			"/f/emoji.ttf": "😀",
		},
		order:   []string{"/f/emoji.ttf", "/f/han.ttf", "/f/rashi.ttf", "/f/hebrew.ttf", "/f/icons.ttf", "/f/sans.ttf"},
		ascents: map[string]float32{"Plain Hebrew": 15, "Hebrew Mono": 11.5, "Plain Sans": 13},
		widths:  map[string]float32{"Plain Sans": 10.5},
		layouts: layouts,
	}
}

// The family of a cluster the main font lacks is the first of the list that has it all
// by itself, whatever go-glyph would fall back on; a cluster the main font has, an icon
// and one nothing in the list has are left alone; a cluster of two cells is only looked
// for in the config's families.
func TestFallbackFamilyOfACluster(t *testing.T) {
	tm := hebrewFonts(nil)
	main := font{"Main Mono", 14}
	// What go-glyph does by itself: the Rashi face, the first in its order that has it.
	if l, _ := tm.LayoutText("ש", main.style(), 0); len(l.Items) != 1 || l.Items[0].FontPath != "/f/rashi.ttf" {
		t.Fatalf("the test's go-glyph draws ש from %+v", l.Items)
	}
	f := newFaces(tm, main, []string{"Han Sans", "monospace", "Hebrew Mono", "Plain Hebrew", "Plain Sans", "Squatter"}, 1)
	if f == nil {
		t.Fatal("no faces")
	}
	// The main font under another name is not asked.
	if want := []string{"Han Sans", "Hebrew Mono", "Plain Hebrew", "Plain Sans", "Squatter"}; !slices.Equal(f.fallback, want) || f.own != 1 {
		t.Errorf("the families asked are %q, %d of them the config's; want %q, 1", f.fallback, f.own, want)
	}
	for _, tc := range []struct {
		text   string
		wide   bool
		family string
		ascent float32
	}{
		{"a", false, "", 0},               // The main font's
		{"é", false, "", 0},               //
		{"ש", false, "Hebrew Mono", 11.5}, // The first family that has it, not the Rashi face
		{"ם", false, "Hebrew Mono", 11.5}, //
		{"Ω", false, "Plain Sans", 13},    // Further down the list
		{"₪", false, "", 0},               // Only a family that is not in the list has it: go-glyph's
		{"\uf07b", false, "", 0},          // An icon is go-glyph's, whoever else has the character
		{"中", true, "Han Sans", 13},       // Two cells: the config's family
		{"文", true, "Han Sans", 13},       //
		{"😀", true, "", 0},                // Nothing in the list has it
		{"ש\u05b8", false, "", 0},         // A mark no family has: not drawn in two fonts by a choice made here
		{"\u2603", false, "", 0},          // Nothing has it at all
		{"", false, "", 0},                //
	} {
		if fam, asc := f.family(tc.text, tc.wide); fam != tc.family || asc != tc.ascent {
			t.Errorf("%q (wide %v): %q with ascent %v, want %q with %v", tc.text, tc.wide, fam, asc, tc.family, tc.ascent)
		}
	}
	// A wide cluster is not asked of the built-in families, which have none.
	if fam, _ := f.family("中", false); fam != "Han Sans" {
		t.Errorf("中 in one cell: %q", fam)
	}
	g := newFaces(tm, main, []string{"Squatter", "Hebrew Mono"}, 0)
	if fam, _ := g.family("中", true); fam != "" {
		t.Errorf("中 with no family of the config's: %q, want go-glyph's", fam)
	}
	if fam, _ := g.family("ש", false); fam != "Hebrew Mono" {
		t.Errorf("ש with built-in families only: %q", fam)
	}
	// Nothing to choose from, or nothing to measure with: no choice is made.
	for name, none := range map[string]*faces{
		"no families": newFaces(tm, main, nil, 0), "no measurer": newFaces(nil, main, []string{"Hebrew Mono"}, 0),
		"only the main font": newFaces(tm, main, []string{"monospace", "Main Mono"}, 0),
	} {
		if none != nil {
			t.Errorf("%s: faces %+v", name, none)
		}
		if fam, _ := none.family("ש", false); fam != "" {
			t.Errorf("%s: ש is drawn in %q", name, fam)
		}
	}
}

// drawWith draws frame by m with the fonts of tm, falling back on the families given.
func drawWith(m metrics, tm gui.TextMeasurer, fallback []string, own int, f twin.Frame) (*recorder, *renderer) {
	r := &renderer{}
	r.setMetrics(m)
	r.setFaces(newFaces(tm, m.font, fallback, own))
	r.setFrame(f)
	rec := &recorder{tm: tm}
	r.draw(rec)
	return rec, r
}

// A Hebrew name and a name that mixes Latin and Hebrew are drawn a cluster a cell, each
// at its column × the cell's width, the Hebrew ones in the fallback family and the others
// in the main font: the family's advance moves nothing, its ascent keeps the baseline on
// the row's, and one too wide for its cell is drawn smaller. The choice is made once a
// cluster. With fonts of the test's own.
func TestFallbackIsDrawnOnTheGrid(t *testing.T) {
	layouts := 0
	tm := hebrewFonts(&layouts)
	main := font{"Main Mono", 14}
	for _, scale := range scales {
		for _, tc := range []struct {
			family string
			ascent float32 // Its ascent at the font's size
			width  float32 // Its advance at the font's size
		}{{"Hebrew Mono", 11.5, 8.4}, {"Plain Hebrew", 15, 8.4}, {"Plain Sans", 13, 10.5}} {
			m := measure(tm, scale, main)
			// The cell in logical pixels, or the font's advance when that is more: a letter
			// wider than it is drawn smaller by as much.
			room := max(m.advance, m.px(m.cellW))
			k := min(1, room/tc.width)
			const name = "mixed_קובץ_file.txt" // 19 clusters, 4 of them Hebrew
			frame := twin.Frame{Seq: 1, Text: "שלום\n \x1b[1m" + name, W: 24, H: 2}
			layouts = 0
			rec, r := drawWith(m, tm, []string{tc.family}, 0, frame)
			if len(rec.texts) != 4+19 {
				t.Fatalf("scale %v, %s: %d clusters drawn, want 23", scale, tc.family, len(rec.texts))
			}
			for i, got := range rec.texts {
				col, row, text := i, 0, string([]rune("שלום")[min(i, 3)])
				if i >= 4 {
					col, row, text = i-4+1, 1, string([]rune(name)[i-4])
				}
				hebrew := strings.ContainsAny(text, "שלוםקבץ")
				if got.text != text {
					t.Fatalf("scale %v, %s: cluster %d is %q, want %q", scale, tc.family, i, got.text, text)
				}
				if x := device(t, got.x, scale); x != col*m.cellW {
					t.Errorf("scale %v, %s: %q is drawn at pixel %d, want column %d × %d", scale, tc.family, text, x, col, m.cellW)
				}
				wantFamily, wantSize, wantY := "Main Mono", float32(14), m.px(row*m.cellH)
				if hebrew {
					wantFamily, wantSize = tc.family, 14*k
					wantY += m.ascent - tc.ascent*k // Its baseline is the row's
				}
				if got.st.Family != wantFamily || math.Abs(float64(got.st.Size-wantSize)) > 1e-3 || math.Abs(float64(got.y-wantY)) > 1e-3 {
					t.Errorf("scale %v: %q is drawn in %q at size %v, %v below the window's top; want %q, %v, %v",
						scale, text, got.st.Family, got.st.Size, got.y, wantFamily, wantSize, wantY)
				}
				if bold := got.st.Typeface == glyph.TypefaceBold; bold != (row == 1) {
					t.Errorf("scale %v: %q bold: %v", scale, text, bold)
				}
				if hebrew && tm.TextWidth(text, got.st) > room+1e-3 {
					t.Errorf("scale %v, %s: %q is %v wide as drawn, in a cell of %v", scale, tc.family, text, tm.TextWidth(text, got.st), room)
				}
			}
			// The same frame again asks the fonts nothing more.
			asked := layouts
			r.draw(&recorder{tm: tm})
			if layouts != asked {
				t.Errorf("scale %v, %s: the second draw laid out %d more texts", scale, tc.family, layouts-asked)
			}
			// New families are asked again: what was chosen for the old ones is forgotten.
			r.setFaces(nil)
			again := &recorder{tm: tm}
			r.draw(again)
			if st := again.texts[0].st; st.Family != "Main Mono" {
				t.Errorf("scale %v: with no family to fall back on ש is drawn in %q", scale, st.Family)
			}
		}
	}
}

// With this machine's fonts: a Hebrew name is drawn in the family the config falls back
// on, DejaVu Sans, which CI installs, and with no setting in one of the built-in plain
// families, whatever go-glyph would take by itself (a Rashi face, where the Noto fonts
// are installed). go-glyph is asked what it draws the cluster from, as it is drawn: the
// family's own file. Every cluster is at its cell.
func TestHebrewIsDrawnInAPlainFace(t *testing.T) {
	const name = "mixed_קובץ_file.txt"
	for _, scale := range []float32{1, 1.5} {
		w := softWindow(t, scale)
		tm := w.TextMeasurer()
		cat := newCatalogue(gui.ListSystemFonts(w))
		if _, ok := cat.family("DejaVu Sans"); !ok || cat == nil {
			t.Fatalf("DejaVu Sans is not installed where go-glyph looks: %s", needsFont)
		}
		for _, tc := range []struct {
			what   string
			look   lookFont
			family func(string) bool
		}{
			{"the config's family", lookFont{fallback: []string{"dejavu sans"}}, func(f string) bool { return f == "DejaVu Sans" }},
			{"the built-in families", lookFont{}, func(f string) bool { return slices.Contains(fallbackFamilies, f) }},
		} {
			f, fallback, own, missing := fontsOf(tc.look, cat)
			if len(missing) != 0 {
				t.Fatalf("%s: %q are not installed", tc.what, missing)
			}
			m := measure(tm, scale, f)
			if !m.measured {
				t.Fatal(needsFont)
			}
			fc := newFaces(tm, f, fallback, own)
			if fc == nil {
				t.Fatalf("%s: no family to fall back on of %q", tc.what, fallback)
			}
			mainFile := fc.fileOf(f.family)
			rec, _ := drawWith(m, tm, fallback, own, twin.Frame{Seq: 1, Text: "שלום עולם\n" + name, W: 24, H: 2})
			if len(rec.texts) != 8+19 {
				t.Fatalf("%s: %d clusters drawn", tc.what, len(rec.texts))
			}
			for i, got := range rec.texts {
				col, row := i, 0
				switch {
				case i >= 8:
					col, row = i-8, 1
				case i >= 4:
					col = i + 1 // After the space
				}
				if x, y := device(t, got.x, scale), int(math.Round(float64(got.y*scale))); x != col*m.cellW || y < row*m.cellH-m.cellH/2 || y > row*m.cellH+m.cellH/2 {
					t.Errorf("%s, scale %v: %q is drawn at pixel %d,%d, want column %d of row %d", tc.what, scale, got.text, x, y, col, row)
				}
				hebrew := strings.ContainsAny(got.text, "שלוםעקבץ")
				l, err := tm.LayoutText(got.text, got.st, 0)
				if err != nil || len(l.Items) != 1 {
					t.Fatalf("%s: go-glyph lays %q out as %d items: %v", tc.what, got.text, len(l.Items), err)
				}
				file := l.Items[0].FontPath
				switch {
				case !hebrew && (got.st.Family != f.family || file != mainFile):
					t.Errorf("%s: %q is drawn in %q, from %s; want the main font %q, %s", tc.what, got.text, got.st.Family, file, f.family, mainFile)
				case hebrew && (!tc.family(got.st.Family) || file != fc.fileOf(got.st.Family) || file == mainFile):
					t.Errorf("%s: %q is drawn in %q, from %s", tc.what, got.text, got.st.Family, file)
				case hebrew && strings.Contains(strings.ToLower(filepath.Base(file)), "rashi"):
					t.Errorf("%s: %q is drawn from %s", tc.what, got.text, file)
				}
				if got.st.Size > f.size+1e-3 || got.st.Size <= 0 {
					t.Errorf("%s: %q is drawn at size %v, above the font's %v", tc.what, got.text, got.st.Size, f.size)
				}
			}
		}
	}
}

// countingCanvas is a recorder that counts the widths it is asked for.
type countingCanvas struct {
	*recorder
	widths *int
}

func (c countingCanvas) TextWidth(text string, st gui.TextStyle) float32 {
	*c.widths++
	return c.recorder.TextWidth(text, st)
}

// ideographs is a frame of n ideographs from first on, a hundred a row.
func ideographs(seq uint64, first rune, n int) twin.Frame {
	var b strings.Builder
	for i := range n {
		if i > 0 && i%100 == 0 {
			b.WriteByte('\n')
		}
		b.WriteRune(first + rune(i))
	}
	return twin.Frame{Seq: seq, Text: b.String(), W: 200, H: (n + 99) / 100}
}

// A frame with more distinct clusters than the placings remembered are bounded by is
// measured once: the second draw, and every one after, asks the fonts nothing, where
// forgetting inside the frame would measure it all again at every draw. Clusters no frame
// uses any more are forgotten, so what is remembered stays bounded.
func TestPlacingsOutliveALargeFrame(t *testing.T) {
	const n = fitCacheMax + 204 // 43 rows
	layouts, widths := 0, 0
	tm := hebrewFonts(&layouts)
	m := measure(tm, 1, font{"Main Mono", 14})
	r := &renderer{}
	r.setMetrics(m)
	r.setFaces(newFaces(tm, m.font, []string{"Han Sans"}, 1)) // Asked about every ideograph, as the main font is
	draw := func(what string, f twin.Frame, wantWidths, wantLayouts int) *recorder {
		t.Helper()
		layouts, widths = 0, 0
		r.setFrame(f)
		rec := &recorder{tm: tm}
		r.draw(countingCanvas{rec, &widths})
		if len(rec.texts) != n {
			t.Fatalf("%s: %d clusters drawn, want %d", what, len(rec.texts), n)
		}
		if widths != wantWidths || layouts != wantLayouts {
			t.Errorf("%s: %d widths measured and %d texts laid out, want %d and %d", what, widths, layouts, wantWidths, wantLayouts)
		}
		if len(r.fit) > fitCacheMax+n || len(r.fitOld) > fitCacheMax+n {
			t.Errorf("%s: %d and %d placings are remembered, above %d and a frame's %d", what, len(r.fit), len(r.fitOld), fitCacheMax, n)
		}
		return rec
	}
	a, b := ideographs(1, 0x4e00, n), ideographs(2, 0x7000, n)
	first := draw("the first draw", a, n, 2*n)
	for i := range 3 {
		again := draw(fmt.Sprintf("draw %d of the same frame", i+2), a, 0, 0)
		for j := range again.texts {
			if again.texts[j] != first.texts[j] {
				t.Fatalf("draw %d: cluster %d is drawn as %+v, was %+v", i+2, j, again.texts[j], first.texts[j])
			}
		}
	}
	// Another frame as large: measured once too, and the first one's clusters go.
	draw("another frame", b, n, 2*n)
	draw("it again", b, 0, 0)
	draw("and again", b, 0, 0)
	draw("the first frame, forgotten by now", a, n, 2*n)
	draw("it again", a, 0, 0)
	// A frame under the bound is never thinned at all.
	small := ideographs(3, 0x5000, 100)
	r.setFaces(r.faces) // Forgets everything
	layouts, widths = 0, 0
	r.setFrame(small)
	for range 3 {
		r.draw(countingCanvas{&recorder{tm: tm}, &widths})
	}
	if widths != 100 || len(r.fit) != 100 || len(r.fitOld) != 0 {
		t.Errorf("a small frame drawn three times: %d widths measured, %d and %d placings", widths, len(r.fit), len(r.fitOld))
	}
}

// A new cell and new fallback families forget every placing, those set aside by the
// thinning too: a placing is for one font at one size, and one taken back from before
// would draw a cluster as the old font fitted it.
func TestNewMetricsForgetEveryPlacing(t *testing.T) {
	const n = fitCacheMax + 204
	widths := 0
	tm := hebrewFonts(nil)
	r := &renderer{}
	r.setMetrics(measure(tm, 1, font{"Main Mono", 14}))
	r.setFrame(ideographs(1, 0x4e00, n))
	draw := func() int {
		widths = 0
		r.draw(countingCanvas{&recorder{tm: tm}, &widths})
		return widths
	}
	// Two draws: the second thins the placings, and takes them all back.
	filled := func(when string) {
		t.Helper()
		if first, second := draw(), draw(); first != n || second != 0 || len(r.fit) != n || len(r.fitOld) != n {
			t.Fatalf("%s: %d and %d widths measured in two draws, %d placings and %d set aside; want %d, 0, %d, %d", when, first, second, len(r.fit), len(r.fitOld), n, n, n)
		}
	}
	filled("at first")
	if !r.setMetrics(measure(tm, 1.5, font{"Main Mono", 14})) {
		t.Fatal("another scale is the same metrics")
	}
	if len(r.fit) != 0 || len(r.fitOld) != 0 {
		t.Errorf("after new metrics %d placings are left and %d set aside", len(r.fit), len(r.fitOld))
	}
	filled("after new metrics")
	if r.setMetrics(r.m) {
		t.Error("the same metrics again are new ones")
	}
	if got := draw(); got != 0 {
		t.Errorf("the same metrics again: %d widths measured", got)
	}
	r.setFaces(nil)
	if len(r.fit) != 0 || len(r.fitOld) != 0 {
		t.Errorf("after new families %d placings are left and %d set aside", len(r.fit), len(r.fitOld))
	}
	filled("after new families")
}

// A font whose letters differ in width is not drawn letter over letter: a cell is as
// wide as its M, and an ASCII letter wider than that is drawn smaller, like any cluster
// that is too wide; in a monospace font no ASCII character is touched. With this
// machine's DejaVu Sans, which CI installs.
func TestProportionalFontIsFittedToo(t *testing.T) {
	const line = "WiMm@.lW"
	for _, scale := range []float32{1, 1.5} {
		w := softWindow(t, scale)
		tm := w.TextMeasurer()
		cat := newCatalogue(gui.ListSystemFonts(w))
		for _, tc := range []struct {
			family string
			mono   bool
		}{{"DejaVu Sans Mono", true}, {"DejaVu Sans", false}} {
			if _, ok := cat.family(tc.family); !ok || cat == nil {
				t.Fatalf("%s is not installed where go-glyph looks: %s", tc.family, needsFont)
			}
			m := measure(tm, scale, font{tc.family, 14})
			if !m.measured || m.mono != tc.mono {
				t.Fatalf("%s at scale %v: measured %v, monospace %v", tc.family, scale, m.measured, m.mono)
			}
			rec, _ := drawFrame(m, tm, twin.Frame{Seq: 1, Text: line, W: 10, H: 1})
			if len(rec.texts) != len(line) {
				t.Fatalf("%s: %d clusters drawn", tc.family, len(rec.texts))
			}
			room := max(m.advance, m.px(m.cellW))
			smaller := ""
			for i, got := range rec.texts {
				if got.text != line[i:i+1] || device(t, got.x, scale) != i*m.cellW || got.st.Family != tc.family {
					t.Errorf("%s: cluster %d is %q in %q at %v, want %q at column %d", tc.family, i, got.text, got.st.Family, got.x, line[i:i+1], i)
				}
				if width := tm.TextWidth(got.text, got.st); width > room+0.5+1e-3 {
					t.Errorf("%s at scale %v: %q is %v wide as drawn, in a cell of %v", tc.family, scale, got.text, width, room)
				}
				switch {
				case got.st.Size > 14+1e-3 || got.st.Size <= 0:
					t.Errorf("%s: %q is drawn at size %v", tc.family, got.text, got.st.Size)
				case got.st.Size < 14-1e-3:
					smaller += got.text
				}
			}
			// The wide letters of DejaVu Sans are W, m and @; its M is the cell.
			if want := map[bool]string{true: "", false: "Wm@W"}[tc.mono]; smaller != want {
				t.Errorf("%s at scale %v: %q are drawn smaller, want %q", tc.family, scale, smaller, want)
			}
		}
	}
}
