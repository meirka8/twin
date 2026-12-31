package host

import (
	"context"
	"fmt"
	"image"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/go-gui-org/go-gui/gui"
	"github.com/go-gui-org/go-gui/gui/backend/soft"

	"github.com/meirka8/twin/internal/cellgrid"
	"github.com/meirka8/twin/internal/twin"
)

// steered is a colour scheme source the test steers: it reports what the test puts in
// its channel, in order, until the window's loop ends.
type steered struct{ ch chan scheme }

func newSteered(first ...scheme) *steered {
	s := &steered{ch: make(chan scheme, 16)}
	for _, v := range first {
		s.ch <- v
	}
	return s
}

func (s *steered) source(ctx context.Context, report func(scheme)) {
	for {
		select {
		case <-ctx.Done():
			return
		case v := <-s.ch:
			report(v)
		}
	}
}

// watching makes src the app's colour scheme source and starts it, as Main does before
// the window is made. The window's start waits for its first answer as long as it takes:
// a test's source answers at once, and the test must not depend on how soon that is.
func watching(src schemeSource) func(a *app) {
	return func(a *app) {
		a.schemes, a.schemeWait = src, time.Hour
		a.watchScheme()
	}
}

// eventually waits until cond holds; it fails the test when it never does.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not in 20 s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// The desktop's colour scheme reaches Twin: the one known as the window starts is what
// the session is opened with, and every change after it is told the session, once. No
// preference is dark, Twin's default.
func TestSchemeAtStartAndOnChange(t *testing.T) {
	for _, tc := range []struct {
		first scheme
		light bool
	}{{schemeLight, true}, {schemeDark, false}, {schemeNone, false}} {
		src := newSteered(tc.first)
		s := newFakeSession(twin.Frame{})
		fakeAppWith(t, s, 800, 600, watching(src.source))
		s.mu.Lock()
		opened := s.opts.Light
		s.mu.Unlock()
		if opened != tc.light {
			t.Errorf("with the desktop at %v the session was opened light: %v", tc.first, opened)
		}
		if got := s.lit(); len(got) != 0 {
			t.Errorf("with the desktop at %v the session was told %v after it opened", tc.first, got)
		}
		// Each report that differs from the one before is told, and no other. The last one
		// is a change, to wait for.
		reports := []scheme{tc.first, schemeLight, schemeLight, schemeNone, schemeDark, schemeLight, schemeDark, schemeNone, schemeLight}
		var want []bool
		light := tc.light
		for _, now := range reports {
			if l := now == schemeLight; l != light {
				want, light = append(want, l), l
			}
			src.ch <- now
		}
		eventually(t, "the last change", func() bool { return len(s.lit()) >= len(want) })
		if got := s.lit(); !slices.Equal(got, want) {
			t.Errorf("from %v the session was told %v, want %v", tc.first, got, want)
		}
	}
}

// With nothing to ask, the session is opened dark, as before there was anything to ask,
// and the window's start waits for nobody.
func TestNoSchemeSource(t *testing.T) {
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.opts.Light || len(s.lights) != 0 || a.schemeKnown != nil {
		t.Errorf("with no source: opened light %v, told %v", s.opts.Light, s.lights)
	}
}

// A source with nothing to say, one that is slow and one that never answers do not hold
// the window: it opens dark, at once or after the wait it allows, and an answer that
// comes later is a change.
func TestSchemeNeverHoldsTheWindow(t *testing.T) {
	t.Run("nothing to say", func(t *testing.T) {
		s := newFakeSession(twin.Frame{})
		// The wait is an hour: only the source's return ends it.
		fakeAppWith(t, s, 800, 600, watching(func(context.Context, func(scheme)) {}))
		if s.opts.Light || len(s.lit()) != 0 {
			t.Errorf("opened light %v, told %v", s.opts.Light, s.lit())
		}
	})
	t.Run("slow", func(t *testing.T) {
		release := make(chan struct{})
		s := newFakeSession(twin.Frame{})
		fakeAppWith(t, s, 800, 600, func(a *app) {
			a.schemes = func(ctx context.Context, report func(scheme)) {
				select {
				case <-release:
					report(schemeLight)
				case <-ctx.Done():
				}
			}
			a.schemeWait = time.Millisecond
			a.watchScheme()
		})
		// The window is open, and the source has not said a word.
		if s.opts.Light || len(s.lit()) != 0 {
			t.Fatalf("opened light %v, told %v", s.opts.Light, s.lit())
		}
		close(release)
		eventually(t, "the late answer", func() bool { return len(s.lit()) > 0 })
		if got := s.lit(); !slices.Equal(got, []bool{true}) {
			t.Errorf("the late answer told the session %v", got)
		}
	})
	t.Run("ends with the window", func(t *testing.T) {
		ended := make(chan struct{})
		s := newFakeSession(twin.Frame{})
		a := fakeAppWith(t, s, 800, 600, func(a *app) {
			a.schemes = func(ctx context.Context, _ func(scheme)) {
				<-ctx.Done()
				close(ended)
			}
			a.schemeWait = 0
			a.watchScheme()
		})
		a.loopEnded()
		select {
		case <-ended:
		case <-time.After(20 * time.Second):
			t.Fatal("the source was not told the window's loop ended")
		}
	})
}

// Looks of the test's own.
var (
	mochaLook = &twin.Look{FG: twin.LookColor{R: 0xcd, G: 0xd6, B: 0xf4}, BG: twin.LookColor{R: 0x1e, G: 0x1e, B: 0x2e}}
	latteLook = &twin.Look{Light: true, FG: twin.LookColor{R: 0x4c, G: 0x4f, B: 0x69}, BG: twin.LookColor{R: 0xef, G: 0xf1, B: 0xf5}}
	ansiLook  = &twin.Look{Light: true, FG: twin.LookColor{Indexed: true, Index: 0}, BG: twin.LookColor{Indexed: true, Index: 15}}
	cubeLook  = &twin.Look{FG: twin.LookColor{Indexed: true, Index: 231}, BG: twin.LookColor{Indexed: true, Index: 17}}
)

// Every frame is drawn in its own colours, whole: the cells with no colour of their own,
// the window around the grid and what is under a reversed cell are the look's of the frame
// drawn, whichever frame was drawn before, and a frame with no look is drawn in the
// defaults. The window is cleared with the same colour. Pixels of the soft backend.
func TestFrameIsDrawnInItsOwnColours(t *testing.T) {
	// A full block, a blank, two reversed blanks, two cells of a colour of their own; and
	// a row of blanks.
	const text = "█ \x1b[7m  \x1b[m\x1b[48;2;1;2;3m  \x1b[m\n"
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 200, 100)
	t.Cleanup(func() { soft.Release(a.win) })
	seq := uint64(0)
	draw := func(what string, look *twin.Look) {
		t.Helper()
		seq++
		s.set(twin.Frame{Seq: seq, Text: text, W: 6, H: 2, Look: look})
		img := renderPixels(t, a, 1)
		m := a.r.m
		if !m.measured {
			t.Fatal(needsFont)
		}
		fg, bg := defaultFG, defaultBG
		if look != nil {
			fg, bg = lookColor(look.FG), lookColor(look.BG)
		}
		at := func(col, row int) rgb { return pixel(img, col*m.cellW+m.cellW/2, row*m.cellH+m.cellH/2) }
		b := img.Bounds()
		for name, got := range map[string][2]rgb{
			"the full block":             {at(0, 0), fg},
			"the blank cell":             {at(1, 0), bg},
			"the reversed cell":          {at(2, 0), fg},
			"the cell of its own":        {at(4, 0), {1, 2, 3}},
			"the blank row":              {at(3, 1), bg},
			"the window beside the grid": {pixel(img, 6*m.cellW+20, m.cellH/2), bg},
			"the window below the grid":  {pixel(img, 10, 2*m.cellH+20), bg},
			"the window's corner":        {pixel(img, b.Dx()-1, b.Dy()-1), bg},
		} {
			if got[0] != got[1] {
				t.Errorf("%s: %s is %v, want %v", what, name, got[0], got[1])
			}
		}
		if a.r.fg != fg || a.r.bg != bg || a.win.Config.BgColor != guiColor(bg) {
			t.Errorf("%s: the renderer's colours are %v on %v and the window is cleared with %v; want %v on %v", what, a.r.fg, a.r.bg, a.win.Config.BgColor, fg, bg)
		}
	}
	draw("a frame with no look", nil)
	sizes := len(s.sizes())
	draw("a dark look", mochaLook)
	draw("a light look", latteLook)
	draw("back to dark", mochaLook)
	draw("indexed colours", ansiLook)
	draw("colours of the cube", cubeLook)
	draw("no look again", nil)
	for i := range 6 { // To and fro: never one's cells on the other's window
		draw(fmt.Sprintf("switch %d", i), []*twin.Look{latteLook, mochaLook}[i%2])
	}
	if lookColor(ansiLook.BG) != ansi16[15] || lookColor(ansiLook.FG) != ansi16[0] || lookColor(cubeLook.BG) != (rgb{0, 0, 95}) {
		t.Errorf("indexed colours are drawn as %v, %v, %v", lookColor(ansiLook.BG), lookColor(ansiLook.FG), lookColor(cubeLook.BG))
	}
	// The look alone changes nothing that is laid out: no size was sent after the font's
	// own cell was measured, with the first picture.
	if got := s.sizes(); len(got) != sizes {
		t.Errorf("sizes sent: %v", got)
	}
}

// The window is cleared with the background of the frame it parsed and drew, not of one
// Twin has rendered since: a frame published between the moment the window read the
// frame to draw and the moment it draws is the next pass's, whole.
func TestClearColourIsTheDrawnFrames(t *testing.T) {
	const text = "█ \n"
	dark := twin.Frame{Seq: 1, Text: text, W: 2, H: 2, Look: mochaLook}
	light := twin.Frame{Seq: 2, Text: text, W: 2, H: 2, Look: latteLook}
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 200, 100)
	t.Cleanup(func() { soft.Release(a.win) })
	renderPixels(t, a, 1) // The backend is there, and the cell is its font's
	check := func(what string, f twin.Frame, img *image.RGBA) {
		t.Helper()
		m := a.r.m
		fg, bg := lookColor(f.Look.FG), lookColor(f.Look.BG)
		if a.r.seq != f.Seq {
			t.Fatalf("%s: frame %d was drawn, want %d", what, a.r.seq, f.Seq)
		}
		b := img.Bounds()
		for name, got := range map[string][2]rgb{
			"the full block":      {pixel(img, m.cellW/2, m.cellH/2), fg},
			"the blank cell":      {pixel(img, m.cellW+m.cellW/2, m.cellH/2), bg},
			"the window's corner": {pixel(img, b.Dx()-1, b.Dy()-1), bg},
		} {
			if got[0] != got[1] {
				t.Errorf("%s: %s is %v, want %v", what, name, got[0], got[1])
			}
		}
		if a.win.Config.BgColor != guiColor(bg) {
			t.Errorf("%s: the window is cleared with %v, want %v", what, a.win.Config.BgColor, guiColor(bg))
		}
	}
	// The dark frame is the one the window reads; by the time it draws, Twin has a light one.
	s.mu.Lock()
	s.frame, s.after = dark, &light
	s.mu.Unlock()
	img := renderPixels(t, a, 1)
	if got := s.Frame(); got.Seq != light.Seq {
		t.Fatalf("the session's frame after the pass is %d: nothing was rendered meanwhile", got.Seq)
	}
	check("the frame read", dark, img)
	check("the frame rendered meanwhile, at the next pass", light, renderPixels(t, a, 1))
}

// A look with another font measures the cell again and tells Twin the size, changed or
// not, as after any change of the cell; the same font again, and a look that differs in
// its colours only, tell it nothing. Without a backend: the cell is the guess for the
// size, the same on every machine.
func TestFontChangeMeasuresAgain(t *testing.T) {
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	want := []tea.WindowSizeMsg{{Width: 100, Height: 35}}
	seq := uint64(0)
	check := func(step string, look *twin.Look, size float32, cw, ch int, sent ...tea.WindowSizeMsg) {
		t.Helper()
		seq++
		s.show(twin.Frame{Seq: seq, Look: look})
		woken(t, a)
		want = append(want, sent...)
		if got := s.sizes(); !slices.Equal(got, want) {
			t.Fatalf("%s: sizes sent %v, want %v", step, got, want)
		}
		if w, h := a.cellSize(); w != cw || h != ch || a.r.m.font.size != size {
			t.Fatalf("%s: the cell is %d×%d for a font of %v pixels, want %d×%d for %v", step, w, h, a.r.m.font.size, cw, ch, size)
		}
	}
	check("the default font", mochaLook, 14, 8, 17)
	big := &twin.Look{FG: mochaLook.FG, BG: mochaLook.BG, FontSize: 21}
	check("21 points", big, 28, 17, 34, tea.WindowSizeMsg{Width: 47, Height: 17})
	check("the same look again", big, 28, 17, 34)
	same := *big
	same.Light, same.BG = true, latteLook.BG
	check("the same font in other colours", &same, 28, 17, 34)
	named := same
	named.Font, named.FallbackFonts = "Some Mono", []string{"Some Sans"}
	check("a family whose cell is the same: nothing to say", &named, 28, 17, 34)
	if a.r.m.font.family != "Some Mono" {
		t.Errorf("the family is %q", a.r.m.font.family)
	}
	check("the default again", mochaLook, 14, 8, 17, tea.WindowSizeMsg{Width: 100, Height: 35})
	check("a frame with no look", nil, 14, 8, 17)
	// As many cells as before, of another size: said all the same.
	resizeWindow(a, 5, 5)
	want = append(want, tea.WindowSizeMsg{})
	check("a window smaller than a cell", nil, 14, 8, 17)
	check("21 points in it", big, 28, 17, 34, tea.WindowSizeMsg{})
	if got := s.noticed(); len(got) != 0 {
		t.Errorf("notices %q", got)
	}
}

// A family the config names that is not installed is said once, on stderr and in Twin's
// status bar, and the window's own font is used; one that is installed is taken whatever
// the case it is written in. With this machine's fonts.
func TestMissingFontIsSaid(t *testing.T) {
	var stderr strings.Builder
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	a.stderr = &stderr
	lr, err := soft.NewRenderer(a.win, 1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(lr.Release)
	a.win.TestRender(nil)
	if !a.r.m.measured {
		t.Fatal(needsFont)
	}
	if _, ok := newCatalogue(gui.ListSystemFonts(a.win)).family("DejaVu Sans Mono"); !ok {
		t.Fatalf("DejaVu Sans Mono is not installed where go-glyph looks: %s", needsFont)
	}
	seq := uint64(0)
	show := func(look *twin.Look) {
		t.Helper()
		seq++
		s.show(twin.Frame{Seq: seq, Look: look})
		woken(t, a)
	}
	show(&twin.Look{Font: "No Such Mono", FontSize: 12, FallbackFonts: []string{"Neither This", "dejavu sans"}})
	const said = `[gui]: the fonts "No Such Mono", "Neither This" are not installed`
	if got := s.noticed(); !slices.Equal(got, []string{said}) || stderr.String() != "twin-gui: "+said+"\n" {
		t.Fatalf("notices %q, stderr %q", got, stderr.String())
	}
	if f := a.r.m.font; f.family != fontFamily || f.size != 16 {
		t.Errorf("the font is %+v, want the window's own at 16 pixels", f)
	}
	if a.r.faces == nil || len(a.r.faces.fallback) == 0 || a.r.faces.fallback[0] != "DejaVu Sans" || a.r.faces.own != 1 {
		t.Errorf("the families fallen back on: %+v", a.r.faces)
	}
	// The same families at another size, and at another scale: not said again.
	show(&twin.Look{Font: "No Such Mono", FontSize: 13, FallbackFonts: []string{"Neither This", "dejavu sans"}})
	a.win.BackingScale = 2
	a.win.TestRender(nil)
	if got := s.noticed(); len(got) != 1 {
		t.Errorf("said again: %q", got)
	}
	// One more that is missing is said, alone.
	show(&twin.Look{Font: "No Such Mono", FallbackFonts: []string{"Neither This", "Nor That"}})
	if got := s.noticed(); len(got) != 2 || got[1] != `[gui]: the font "Nor That" is not installed` {
		t.Errorf("notices %q", got)
	}
	// A family that is installed, in another case.
	show(&twin.Look{Font: "dejavu SANS mono"})
	if f := a.r.m.font; f.family != "DejaVu Sans Mono" || f.size != fontSize {
		t.Errorf("the font is %+v", f)
	}
	if got := s.noticed(); len(got) != 2 {
		t.Errorf("notices %q", got)
	}
}

// config writes Twin's config file in the folders isolate made.
func config(t *testing.T, text string) {
	t.Helper()
	path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "twin", "config.toml")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// hex is a colour written as rrggbb.
func hex(s string) rgb {
	var c rgb
	if _, err := fmt.Sscanf(s, "%02x%02x%02x", &c.r, &c.g, &c.b); err != nil {
		panic(err)
	}
	return c
}

// Twin itself in the window: for every theme in both modes the window's own colours are
// the theme's text and background, the mode the desktop's colour scheme with [theme] mode
// at auto and the config's otherwise, and [theme.colors] over them. The colours are
// written out here, as the themes' own pages give them; the window is checked by its
// pixels.
func TestWindowColoursAreTheThemes(t *testing.T) {
	type pair struct{ fg, bg rgb }
	themes := map[string][2]pair{ // Dark, light
		"catppuccin": {{hex("cdd6f4"), hex("1e1e2e")}, {hex("4c4f69"), hex("eff1f5")}},
		"tokyonight": {{hex("c0caf5"), hex("1a1b26")}, {hex("3760bf"), hex("e1e2e7")}},
		"gruvbox":    {{hex("ebdbb2"), hex("282828")}, {hex("3c3836"), hex("fbf1c7")}},
		"nord":       {{hex("eceff4"), hex("2e3440")}, {hex("2e3440"), hex("eceff4")}},
		"ansi":       {{ansi16[7], ansi16[0]}, {ansi16[0], ansi16[15]}},
		"mono":       {{hex("d7dae0"), hex("16181d")}, {hex("1c1e24"), hex("f5f5f7")}},
	}
	type run struct {
		name    string
		config  string
		desktop scheme
		light   bool
		want    pair
	}
	var runs []run
	for name, modes := range themes {
		for i, desktop := range []scheme{schemeDark, schemeLight} {
			runs = append(runs, run{fmt.Sprintf("%s, the desktop %v", name, desktop), "[theme]\nname = \"" + name + "\"\n", desktop, i == 1, modes[i]})
		}
	}
	runs = append(runs,
		run{"no config, no preference", "", schemeNone, false, themes["catppuccin"][0]},
		run{"mode = dark on a light desktop", "[theme]\nmode = \"dark\"\n", schemeLight, false, themes["catppuccin"][0]},
		run{"mode = light on a dark desktop", "[theme]\nmode = \"light\"\n", schemeDark, true, themes["catppuccin"][1]},
		run{"mode = auto on a light desktop", "[theme]\nmode = \"auto\"\n", schemeLight, true, themes["catppuccin"][1]},
		run{"[theme.colors] over the theme", "[theme.colors]\nbg = \"#102030\"\nfg = \"#fefefe\"\n", schemeDark, false, pair{hex("fefefe"), hex("102030")}},
		run{"[theme.colors] as numbers", "[theme]\nname = \"gruvbox\"\n[theme.colors]\nbg = 17\nfg = 15\n", schemeLight, true, pair{ansi16[15], rgb{0, 0, 95}}},
	)
	for _, tc := range runs {
		t.Run(tc.name, func(t *testing.T) {
			isolate(t)
			if tc.config != "" {
				config(t, tc.config)
			}
			if err := os.WriteFile("a-file.txt", []byte("text"), 0o600); err != nil {
				t.Fatal(err)
			}
			var last *image.RGBA
			runLiveWith(t, 760, 460, liveHooks{
				prepare: watching(newSteered(tc.desktop).source),
				shown:   func(_ *live, img *image.RGBA) { last = img },
			}, []step{{name: "the listing, in the theme", when: func(l *live) bool {
				look := l.cs.Frame().Look
				return l.inBoth("a-file.txt") && look != nil && look.Light == tc.light
			}, do: func(l *live) {
				a, m := l.a, l.a.r.m
				if a.r.fg != tc.want.fg || a.r.bg != tc.want.bg {
					t.Errorf("the window's own colours are %v on %v, want %v on %v", a.r.fg, a.r.bg, tc.want.fg, tc.want.bg)
				}
				if last == nil {
					t.Fatal("nothing was shown")
				}
				b := last.Bounds()
				// A blank cell of the left pane, and the window's last pixel.
				if got := pixel(last, 20*m.cellW+m.cellW/2, 12*m.cellH+m.cellH/2); got != tc.want.bg {
					t.Errorf("a blank cell is %v, want the theme's background %v", got, tc.want.bg)
				}
				if got := pixel(last, b.Dx()-1, b.Dy()-1); got != tc.want.bg {
					t.Errorf("the window's corner is %v, want the theme's background %v", got, tc.want.bg)
				}
			}}})
		})
	}
}

// The desktop turns light and dark again while Twin runs: every picture the window
// shows, from its first, is one theme's whole. The cursor's row, which Twin draws in a
// colour of the theme's, is never seen on the other theme's window.
func TestThemeSwitchDrawsNoMixedFrame(t *testing.T) {
	isolate(t)
	if err := os.WriteFile("a-file.txt", []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	var (
		darkBG, darkCursor   = hex("1e1e2e"), hex("45475a")
		lightBG, lightCursor = hex("eff1f5"), hex("ccd0da")
	)
	src := newSteered(schemeDark)
	shown := map[string]int{}
	isLight := func(l *live) bool { return l.cs.Frame().Look.Light }
	runLiveWith(t, 760, 460, liveHooks{
		prepare: watching(src.source),
		shown: func(l *live, img *image.RGBA) {
			m := l.a.r.m
			blank := pixel(img, 20*m.cellW+m.cellW/2, 12*m.cellH+m.cellH/2) // The window under a blank cell
			cursor := pixel(img, 20*m.cellW+m.cellW/2, m.cellH+m.cellH/2)   // The cursor's row, where it is blank
			// What the frame drawn has there: the cursor's row while Twin shows its panes,
			// and nothing before its first frame and in its last, the goodbye.
			own := false
			if g := &l.a.r.grid; g.Width() > 20 && g.Height() > 1 {
				own = g.Row(1)[20].Style().BG.Kind() == cellgrid.ColorRGB
			}
			switch {
			case !own && cursor == blank && (blank == darkBG || blank == lightBG):
				shown["no cursor"]++
			case own && blank == darkBG && cursor == darkCursor:
				shown["dark"]++
			case own && blank == lightBG && cursor == lightCursor:
				shown["light"]++
			default:
				t.Errorf("frame %d was shown with the cursor's row %v on a window of %v", l.a.r.seq, cursor, blank)
			}
		},
	}, []step{
		{name: "dark", when: func(l *live) bool { return l.inBoth("a-file.txt") && !isLight(l) }, do: func(*live) { src.ch <- schemeLight }},
		{name: "light", when: func(l *live) bool { return isLight(l) }, do: func(*live) { src.ch <- schemeDark }},
		{name: "dark again", when: func(l *live) bool { return !isLight(l) }, do: func(*live) { src.ch <- schemeLight }},
		{name: "light again", when: func(l *live) bool { return isLight(l) }},
	})
	if shown["dark"] < 2 || shown["light"] < 2 {
		t.Errorf("the window was shown %v", shown)
	}
}

// The config changes while Twin runs: its watcher reads it, and the window follows, the
// theme's mode and the font together. The cell is measured again and the grid is of the
// new cells. A config with a mistake changes nothing, and Twin says that it has one.
func TestLiveConfigChangesTheWindow(t *testing.T) {
	isolate(t)
	if err := os.WriteFile("a-file.txt", []byte("text"), 0o600); err != nil {
		t.Fatal(err)
	}
	var cols, rows, cellW, cellH int
	l := runLive(t, 1000, 700, []step{
		{name: "the listing", when: func(l *live) bool { return l.inBoth("a-file.txt") }, do: func(l *live) {
			cols, rows = l.a.cols, l.a.rows
			cellW, cellH = l.a.cellSize()
			if f := l.a.r.m.font; f != defaultFont || l.a.r.bg != hex("1e1e2e") {
				t.Errorf("at the start: font %+v, background %v", f, l.a.r.bg)
			}
			config(t, "[theme]\nmode = \"light\"\n[gui]\nfont_size = 16\n")
		}},
		{name: "the new config", when: func(l *live) bool {
			f := l.cs.Frame()
			return f.Look.Light && f.Look.FontSize == 16 && f.W == l.a.cols && f.W < cols && l.inBoth("a-file.txt")
		}, do: func(l *live) {
			w, h := l.a.cellSize()
			if f := l.a.r.m.font; f.family != fontFamily || f.size < 21.3 || f.size > 21.4 || w <= cellW || h <= cellH || l.a.rows >= rows {
				t.Errorf("after the change: font %+v, a cell of %d×%d (was %d×%d), %d×%d cells (were %d×%d)", f, w, h, cellW, cellH, l.a.cols, l.a.rows, cols, rows)
			}
			if l.a.r.bg != hex("eff1f5") || l.a.r.fg != hex("4c4f69") {
				t.Errorf("after the change: %v on %v", l.a.r.fg, l.a.r.bg)
			}
			cols, rows = l.a.cols, l.a.rows
			config(t, "[gui]\nfont_size = 500\n")
		}},
		{name: "a config with a mistake", when: func(l *live) bool {
			// Twin's error, in the status bar: the file's path, and as much of what is wrong
			// with it as the bar is wide (the words are Twin's: TestGUIFontConfig).
			st := l.status()
			return strings.HasPrefix(st, " ! ") && strings.Contains(st, "/config/twin/config.to")
		}, do: func(l *live) {
			if f := l.cs.Frame(); !f.Look.Light || f.Look.FontSize != 16 || l.a.cols != cols || l.a.rows != rows {
				t.Errorf("after a config with a mistake: look %+v, %d×%d cells (were %d×%d)", f.Look, l.a.cols, l.a.rows, cols, rows)
			}
		}},
	})
	if f := l.a.r.m.font; f.size < 21.3 || f.size > 21.4 {
		t.Errorf("at the end the font is %+v", f)
	}
}
