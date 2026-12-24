package host

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi/kitty"
	"github.com/go-gui-org/go-gui/gui"
	"github.com/go-gui-org/go-gui/gui/backend/soft"

	"github.com/meirka8/twin/internal/twin"
)

// pictureScales are the device scales pictures are checked at.
var pictureScales = []float32{1, 1.25, 1.5, 2}

// transmit is what Twin writes to send png as the image id for a grid of cols×rows cells,
// and deletion what it writes to delete it (kittyTransmit and kittyDelete of internal/twin,
// which this package cannot call). They are not a second copy to keep in step:
// twin.DecodeGraphics refuses whatever is not written as Twin writes it, and the test fails.
func transmit(tb testing.TB, id uint32, cols, rows int, data []byte) []byte {
	tb.Helper()
	return twinWrites(tb, transmitUnread(id, cols, rows, data))
}

// transmitUnread is transmit without Twin's decoder's word on it: for a picture so large
// that reading it twice shows in the tests' time. The pictures read it all the same.
func transmitUnread(id uint32, cols, rows int, data []byte) []byte {
	text := base64.StdEncoding.EncodeToString(data)
	var b bytes.Buffer
	for i := 0; i == 0 || i < len(text); i += kitty.MaxChunkSize {
		end := min(i+kitty.MaxChunkSize, len(text))
		keys := "q=2"
		if i == 0 {
			keys = fmt.Sprintf("f=100,q=2,i=%d,U=1,c=%d,r=%d,a=T", id, cols, rows)
		}
		switch {
		case end < len(text):
			keys += ",m=1"
		case i > 0:
			keys += ",m=0"
		}
		b.WriteString("\x1b_G" + keys)
		if end > i {
			b.WriteString(";" + text[i:end])
		}
		b.WriteString("\x1b\\")
	}
	return b.Bytes()
}

func deletion(tb testing.TB, id uint32) []byte {
	tb.Helper()
	return twinWrites(tb, fmt.Appendf(nil, "\x1b_Gq=2,i=%d,d=I,a=d\x1b\\", id))
}

// twinWrites is b, which it fails the test for unless Twin's own decoder reads it.
func twinWrites(tb testing.TB, b []byte) []byte {
	tb.Helper()
	if _, err := twin.DecodeGraphics(b); err != nil {
		tb.Fatalf("the test's bytes are not what Twin writes: %v", err)
	}
	return b
}

// patternAt is the colour of pixel x, y of the test's pictures: no two neighbours alike,
// so a picture drawn a pixel off, or smoothed, shows.
func patternAt(x, y int) rgb {
	return rgb{uint8(40 + (x*37+y*11)%200), uint8(40 + (y*53+x*7)%200), uint8(40 + (x*13+y*29)%200)}
}

// testPNG is a picture of w×h pixels of the pattern, as a PNG.
func testPNG(tb testing.TB, w, h int) []byte {
	tb.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			c := patternAt(x, y)
			img.SetNRGBA(x, y, color.NRGBA{c.r, c.g, c.b, 255})
		}
	}
	var b bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&b, img); err != nil {
		tb.Fatal(err)
	}
	return b.Bytes()
}

// flatPNG is a picture of w×h pixels of one colour: quick to make at any size.
func flatPNG(tb testing.TB, w, h int) []byte {
	tb.Helper()
	img := image.NewPaletted(image.Rect(0, 0, w, h), color.Palette{color.NRGBA{10, 200, 90, 255}})
	var b bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&b, img); err != nil {
		tb.Fatal(err)
	}
	return b.Bytes()
}

// said keeps why pictures say a picture is not drawn.
type said struct {
	mu    sync.Mutex
	lines []string
}

func (s *said) say(why error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lines = append(s.lines, why.Error())
}

func (s *said) all() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.lines)
}

// testPictures are pictures of a test's own, freed at its end; what they say is kept.
func testPictures(tb testing.TB) (*pictures, *said) {
	tb.Helper()
	out := &said{}
	p := newPictures(nil, out.say)
	tb.Cleanup(p.close)
	return p, out
}

// settle waits until p has read everything it was given.
func settle(tb testing.TB, p *pictures) {
	tb.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for {
		p.mu.Lock()
		idle := !p.working && len(p.pending) == 0
		p.mu.Unlock()
		if idle {
			return
		}
		if time.Now().After(deadline) {
			tb.Fatal("the pictures were not read in 20 s")
		}
		time.Sleep(time.Millisecond)
	}
}

// ids are the images held, the oldest first, and the bytes of their pixels.
func (p *pictures) ids() ([]uint32, int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.order), p.bytes
}

// scene is a frame made cell by cell: blanks, pictures' placeholders and text over them.
type scene struct {
	w, h  int
	cells []string // Per cell, what the frame has for it: its SGR, its text and a reset; "" is a blank
}

func newScene(w, h int) *scene { return &scene{w: w, h: h, cells: make([]string, w*h)} }

// picture puts the placeholders of the image id, a grid of cols×rows cells, with the
// grid's first cell at x, y, as Twin writes them (kittyImage.placeholders); the cells that
// fall outside the frame are left out, as when a picture is scrolled. sgr is more SGR for
// the cells (";48;2;1;2;3" a background), "" for none.
func (s *scene) picture(id uint32, x, y, cols, rows int, sgr string) {
	for r := range rows {
		for c := range cols {
			s.put(x+c, y+r, fmt.Sprintf("\x1b[38;2;%d;%d;%d%sm%c%c%c\x1b[m", byte(id>>16), byte(id>>8), byte(id), sgr,
				kitty.Placeholder, kitty.Diacritic(r), kitty.Diacritic(c)))
		}
	}
}

// put makes text (with its SGR, if any) the cell x, y, when it is in the frame.
func (s *scene) put(x, y int, text string) {
	if x >= 0 && x < s.w && y >= 0 && y < s.h {
		s.cells[y*s.w+x] = text
	}
}

// cover blanks the cells of a rectangle: a dialog over what was there.
func (s *scene) cover(x0, y0, x1, y1 int) {
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			s.put(x, y, "")
		}
	}
}

func (s *scene) frame() twin.Frame {
	var b strings.Builder
	for y := range s.h {
		if y > 0 {
			b.WriteByte('\n')
		}
		for _, c := range s.cells[y*s.w : (y+1)*s.w] {
			if c == "" {
				c = " "
			}
			b.WriteString(c)
		}
	}
	return twin.Frame{Seq: 1, Text: b.String(), W: s.w, H: s.h}
}

// drawPictures draws f by m with the pictures p on a new recorder.
func drawPictures(m metrics, p *pictures, f twin.Frame) (*recorder, *renderer) {
	r := &renderer{pics: p}
	r.setMetrics(m)
	r.setFrame(f)
	rec := &recorder{}
	r.draw(rec)
	return rec, r
}

// clipOf is the device pixels a backend draws an image in: its clip rounded outwards, as
// go-gui's backends round one. It is a copy of ClipRect of go-gui v0.102.0
// (gui/backend/internal/gpu/cliprect.go: the edges multiplied by the scale as float64, the
// near ones floored and the far ones ceiled; the soft backend's deviceRect rounds the same
// way), which is internal to go-gui and cannot be called from here. It is what pins
// clipInset: the soft backend multiplies in float32 and happens to give whole pixels back
// at these scales, so TestPicturesOnTheScreen passes with no inset at all, where the GL
// backend would let a pixel of the picture out. TestClipRoundingIsGoGUIs fails when
// go-gui's version changes: read its ClipRect again then, and bring this in step.
func clipOf(im recImage, scale float32) devRect {
	s := float64(scale)
	return devRect{
		int(math.Floor(float64(im.clipX) * s)), int(math.Floor(float64(im.clipY) * s)),
		int(math.Ceil((float64(im.clipX) + float64(im.clipW)) * s)), int(math.Ceil((float64(im.clipY) + float64(im.clipH)) * s)),
	}
}

// placeOf is the device pixels the whole picture of an image goes to.
func placeOf(t *testing.T, im recImage, scale float32) devRect {
	t.Helper()
	x, y := device(t, im.x, scale), device(t, im.y, scale)
	return devRect{x, y, x + device(t, im.w, scale), y + device(t, im.h, scale)}
}

// A picture sent at the pixels of its cells, as Twin sends one, is drawn pixel for pixel:
// its whole rectangle is as large as it is in device pixels, centred in its grid of cells
// on whole pixels, drawn once and clipped to its cells, smoothed (which changes nothing at
// that size). Where the grid is larger than the picture, the cells' own background is
// drawn beside it, and nothing over it. At whole and fractional scales.
func TestPictureGeometry(t *testing.T) {
	const id, cols, rows, px, py = 0x0a0b0c, 6, 3, 3, 2
	for _, scale := range pictureScales {
		for _, bg := range []string{"", ";48;2;9;8;7"} {
			t.Run(fmt.Sprintf("scale %v background %q", scale, bg), func(t *testing.T) {
				m := newMetrics(nil, scale)
				// The width fills the cells; the height is 5 pixels short of them.
				pw, ph := cols*m.cellW, rows*m.cellH-5
				pics, out := testPictures(t)
				pics.take(transmit(t, id, cols, rows, testPNG(t, pw, ph)))
				settle(t, pics)
				pic, held := pics.get(id)
				if !held || pic.w != pw || pic.h != ph || pic.cols != cols || pic.rows != rows || !gui.HasImage(pic.key) || pic.src != "mem:"+pic.key {
					t.Fatalf("held: %v, %+v; said %q", held, pic, out.all())
				}
				sc := newScene(14, 8)
				sc.picture(id, px, py, cols, rows, bg)
				rec, r := drawPictures(m, pics, sc.frame())
				if len(rec.images) != 1 || len(r.tiles) != 1 || len(rec.texts) != 0 || len(rec.arcs) != 0 {
					t.Fatalf("%d images drawn in %d tiles, %d texts, %d arcs", len(rec.images), len(r.tiles), len(rec.texts), len(rec.arcs))
				}
				im := rec.images[0]
				want := devRect{px * m.cellW, py*m.cellH + 2, px*m.cellW + pw, py*m.cellH + 2 + ph} // 5 pixels spare: 2 above, 3 below
				if got := placeOf(t, im, scale); got != want {
					t.Errorf("the picture goes to %+v, want %+v: its %d×%d pixels, one a device pixel", got, want, pw, ph)
				}
				if got := clipOf(im, scale); got != want {
					t.Errorf("the picture is drawn in %+v, want %+v", got, want)
				}
				if im.src != pic.src || im.filter != gui.ImageFilterLinear {
					t.Errorf("image %q with filter %v, want %q smoothed", im.src, im.filter, pic.src)
				}
				// The background: nothing without one; with one, the 2 pixels above the picture
				// and the 3 below, and nothing where the picture is.
				rects := rec.deviceRects(t, scale)
				if bg == "" {
					if len(rects) != 0 {
						t.Errorf("rectangles %+v with no background", rects)
					}
					return
				}
				slices.SortFunc(rects, func(a, b devRect) int { return a.y0 - b.y0 })
				above := devRect{want.x0, py * m.cellH, want.x1, want.y0}
				below := devRect{want.x0, want.y1, want.x1, (py + rows) * m.cellH}
				if !slices.Equal(rects, []devRect{above, below}) {
					t.Errorf("backgrounds %+v, want %+v and %+v", rects, above, below)
				}
				for _, rc := range rec.rects {
					if rc.c != gui.RGB(9, 8, 7) {
						t.Errorf("a background in %v", rc.c)
					}
				}
			})
		}
	}
}

// covered counts, for every cell of a grid of w×h, the images drawn in it: it fails the
// test for a clip that is not on cell edges.
func covered(t *testing.T, rec *recorder, m metrics, w, h int) []int {
	t.Helper()
	count := make([]int, w*h)
	for _, im := range rec.images {
		c := clipOf(im, m.scale)
		if c.x0%m.cellW != 0 || c.x1%m.cellW != 0 || c.y0%m.cellH != 0 || c.y1%m.cellH != 0 || c.x0 < 0 || c.y0 < 0 || c.x1 > w*m.cellW || c.y1 > h*m.cellH {
			t.Fatalf("an image is drawn in %+v: not whole cells of %d×%d in the grid", c, m.cellW, m.cellH)
		}
		for y := c.y0 / m.cellH; y < c.y1/m.cellH; y++ {
			for x := c.x0 / m.cellW; x < c.x1/m.cellW; x++ {
				count[y*w+x]++
			}
		}
	}
	return count
}

// A picture partly under a dialog, and one scrolled partly out of the frame, are drawn
// only in the cells that still name them, each once: every draw puts the whole picture at
// the one place its grid's first cell gives, so a pixel of it is at the same device pixel
// whichever cells show, and the clips are the cells. A picture all in view is one draw.
func TestPicturePartlyCovered(t *testing.T) {
	const id, cols, rows = 0x00ff01, 8, 5
	for _, scale := range pictureScales {
		for _, tc := range []struct {
			name  string
			x, y  int // The grid's first cell
			cover [4]int
			draws int
		}{
			{"all in view", 2, 1, [4]int{}, 1},
			{"under a dialog", 2, 1, [4]int{4, 2, 7, 4}, 4},           // A row above, the two sides, two rows below
			{"under a dialog's corner", 2, 1, [4]int{6, 3, 12, 8}, 2}, // The rows above, and the left of the rest
			{"scrolled up and off the right", 7, -2, [4]int{}, 1},
			{"scrolled off the left and the bottom", -3, 5, [4]int{}, 1},
			{"all under a dialog", 2, 1, [4]int{0, 0, 12, 8}, 0},
		} {
			t.Run(fmt.Sprintf("scale %v %s", scale, tc.name), func(t *testing.T) {
				const w, h = 12, 8
				m := newMetrics(nil, scale)
				pics, _ := testPictures(t)
				pics.take(transmit(t, id, cols, rows, testPNG(t, cols*m.cellW, rows*m.cellH)))
				settle(t, pics)
				sc := newScene(w, h)
				sc.picture(id, tc.x, tc.y, cols, rows, "")
				sc.cover(tc.cover[0], tc.cover[1], tc.cover[2], tc.cover[3])
				rec, r := drawPictures(m, pics, sc.frame())
				if len(rec.images) != tc.draws {
					t.Errorf("%d draws, want %d: %+v", len(rec.images), tc.draws, r.tiles)
				}
				whole := devRect{tc.x * m.cellW, tc.y * m.cellH, (tc.x + cols) * m.cellW, (tc.y + rows) * m.cellH}
				for _, im := range rec.images {
					if got := placeOf(t, im, scale); got != whole {
						t.Errorf("a draw puts the picture at %+v, want %+v", got, whole)
					}
				}
				count := covered(t, rec, m, w, h)
				for y := range h {
					for x := range w {
						shows := x >= tc.x && x < tc.x+cols && y >= tc.y && y < tc.y+rows &&
							(x < tc.cover[0] || x >= tc.cover[2] || y < tc.cover[1] || y >= tc.cover[3])
						if want := map[bool]int{true: 1}[shows]; count[y*w+x] != want {
							t.Errorf("cell %d,%d is drawn in %d times, want %d", x, y, count[y*w+x], want)
						}
					}
				}
				if len(rec.rects) != 0 || len(rec.texts) != 0 {
					t.Errorf("%d rectangles and %d texts drawn", len(rec.rects), len(rec.texts))
				}
			})
		}
	}
}

// A placeholder that names no picture held is blank, its background and nothing else: an
// image not sent, one deleted, a cell outside the image's grid, an id on 256 colours or in
// no colour, a cell with a mark too many. And a picture is never drawn for another id.
func TestPlaceholdersWithNoPictureAreBlank(t *testing.T) {
	const id, cols, rows = 0x010203, 4, 2
	m := newMetrics(nil, 1.5)
	pics, _ := testPictures(t)
	pics.take(transmit(t, id, cols, rows, testPNG(t, cols*m.cellW, rows*m.cellH)))
	settle(t, pics)
	ph := string(kitty.Placeholder)
	for _, tc := range []struct {
		name  string
		scene func(sc *scene)
		blank [][4]int // The cells with a background and no picture: x0, y0, x1, y1
		drawn [][4]int // The cells the picture is drawn in
	}{
		{"an image not sent", func(sc *scene) { sc.picture(0x010204, 1, 1, cols, rows, ";48;2;9;8;7") }, [][4]int{{1, 1, 5, 2}, {1, 2, 5, 3}}, nil},
		{"a grid larger than the image's", func(sc *scene) { sc.picture(id, 1, 1, cols+2, rows+1, ";48;2;9;8;7") },
			[][4]int{{5, 1, 7, 2}, {5, 2, 7, 3}, {1, 3, 7, 4}}, [][4]int{{1, 1, 5, 3}}},
		{"256 colours", func(sc *scene) {
			sc.put(1, 1, "\x1b[38;5;3;48;2;9;8;7m"+ph+"\u0305\u0305\x1b[m")
		}, [][4]int{{1, 1, 2, 2}}, nil},
		{"no colour", func(sc *scene) { sc.put(1, 1, "\x1b[48;2;9;8;7m"+ph+"\u0305\u0305\x1b[m") }, [][4]int{{1, 1, 2, 2}}, nil},
		{"a mark too many", func(sc *scene) {
			sc.put(1, 1, "\x1b[38;2;1;2;3;48;2;9;8;7m"+ph+"\u0305\u0305\u0305\x1b[m")
		}, [][4]int{{1, 1, 2, 2}}, nil},
		{"one diacritic", func(sc *scene) {
			sc.put(1, 1, "\x1b[38;2;1;2;3;48;2;9;8;7m"+ph+"\u0305\x1b[m")
		}, [][4]int{{1, 1, 2, 2}}, nil},
		{"the id as the background", func(sc *scene) { sc.put(1, 1, "\x1b[48;2;1;2;3m"+ph+"\u0305\u0305\x1b[m") }, [][4]int{{1, 1, 2, 2}}, nil},
		{"no background", func(sc *scene) { sc.picture(0x010204, 1, 1, cols, rows, "") }, nil, nil},
		{"concealed", func(sc *scene) { sc.picture(id, 1, 1, cols, 1, ";8;48;2;9;8;7") }, [][4]int{{1, 1, 5, 2}}, nil},
		// The same row of the image twice side by side: two stretches, both drawn, each at its own place.
		{"a row twice", func(sc *scene) { sc.picture(id, 0, 1, cols, 1, ""); sc.picture(id, 4, 1, cols, 1, "") }, nil, [][4]int{{0, 1, 4, 2}, {4, 1, 8, 2}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sc := newScene(8, 5)
			tc.scene(sc)
			rec, _ := drawPictures(m, pics, sc.frame())
			cells := func(list [][4]int) []devRect {
				out := make([]devRect, len(list))
				for i, c := range list {
					out[i] = devRect{c[0] * m.cellW, c[1] * m.cellH, c[2] * m.cellW, c[3] * m.cellH}
				}
				return out
			}
			order := func(a, b devRect) int { return (a.y0-b.y0)*1e6 + a.x0 - b.x0 }
			var clips []devRect
			for _, im := range rec.images {
				clips = append(clips, clipOf(im, m.scale))
			}
			slices.SortFunc(clips, order)
			if want := cells(tc.drawn); !slices.Equal(clips, want) {
				t.Errorf("the picture is drawn in %+v, want %+v", clips, want)
			}
			rects := rec.deviceRects(t, m.scale)
			slices.SortFunc(rects, order)
			if want := cells(tc.blank); !slices.Equal(rects, want) {
				t.Errorf("backgrounds %+v, want %+v", rects, want)
			}
			bg := gui.RGB(9, 8, 7)
			if tc.name == "the id as the background" { // A background like any other, of the colour written
				bg = gui.RGB(1, 2, 3)
			}
			for _, rc := range rec.rects {
				if rc.c != bg {
					t.Errorf("a background in %v, want %v", rc.c, bg)
				}
			}
			if len(rec.texts) != 0 {
				t.Errorf("a placeholder is drawn as text: %+v", rec.texts)
			}
		})
	}
}

// How a picture is fitted into its cells, and how it is sampled.
func TestFitPicture(t *testing.T) {
	for _, tc := range []struct{ pw, ph, bw, bh, w, h int }{
		{600, 400, 600, 425, 600, 400},       // As Twin sends one: the width fills, pixel for pixel
		{400, 600, 425, 600, 400, 600},       // The height fills
		{600, 400, 600, 400, 600, 400},       // Both do
		{4, 4, 80, 60, 60, 60},               // A small one is enlarged to its cells
		{4, 2, 80, 60, 80, 40},               // By its width
		{1600, 900, 800, 600, 800, 450},      // One made for larger cells is brought down
		{1, 5000, 80, 60, 1, 60},             // Never narrower than a pixel
		{5000, 1, 80, 60, 80, 1},             // Nor lower
		{3, 3, 2147483647, 5, 5, 5},          // No overflow
		{0, 4, 80, 60, 0, 0},                 // Nothing to fit
		{4, 4, 0, 60, 0, 0},                  // Nothing to fit into
		{-4, 4, 80, 60, 0, 0},                // A size that is none
		{1448, 1448, 2896, 2896, 2896, 2896}, // Twin's largest, twice as large
	} {
		if w, h := fitPicture(tc.pw, tc.ph, tc.bw, tc.bh); w != tc.w || h != tc.h {
			t.Errorf("%d×%d in %d×%d is %d×%d, want %d×%d", tc.pw, tc.ph, tc.bw, tc.bh, w, h, tc.w, tc.h)
		}
	}
	for _, tc := range []struct {
		pw, ph, w int
		want      gui.ImageFilter
	}{
		{600, 400, 600, gui.ImageFilterLinear},    // Pixel for pixel
		{600, 400, 300, gui.ImageFilterLinear},    // Smaller
		{400, 300, 1600, gui.ImageFilterLinear},   // A small photo in a large pane: smoothed, as in a terminal
		{16, 16, 480, gui.ImageFilterNearest},     // An icon: its pixels as they are
		{128, 128, 512, gui.ImageFilterNearest},   // The largest tiny picture, four times
		{128, 128, 511, gui.ImageFilterLinear},    // Not quite four times
		{129, 100, 1290, gui.ImageFilterLinear},   // A side too long to be tiny
		{100, 129, 1000, gui.ImageFilterLinear},   // Either side
		{1, 1, 4, gui.ImageFilterNearest},         // One pixel
		{2896, 2896, 2896, gui.ImageFilterLinear}, // The largest Twin is asked for
	} {
		if got := pictureFilter(tc.pw, tc.ph, tc.w); got != tc.want {
			t.Errorf("%d×%d drawn %d wide: filter %v, want %v", tc.pw, tc.ph, tc.w, got, tc.want)
		}
	}
}

// A deletion stops the drawing and frees the pixels; a picture sent again under the same
// id is the new one; the session's goodbye, the deletion of all, frees all; and what is
// held changes the canvas's version each time, so the window draws again.
func TestPictureDeleted(t *testing.T) {
	m := newMetrics(nil, 1)
	woken := 0
	pics, out := testPictures(t)
	pics.changed = func() { woken++ } // On the worker's goroutine; read once it is idle
	sc := newScene(10, 6)
	sc.picture(7, 1, 1, 4, 2, "")
	sc.picture(8, 5, 3, 4, 2, "")
	frame := sc.frame()
	draws := func() []string {
		rec, _ := drawPictures(m, pics, frame)
		var srcs []string
		for _, im := range rec.images {
			srcs = append(srcs, im.src)
		}
		return srcs
	}
	if got := draws(); len(got) != 0 {
		t.Fatalf("drawn before anything is sent: %v", got)
	}
	gen := pics.gen.Load()
	changed := func(what string, wakes int) {
		t.Helper()
		settle(t, pics)
		if now := pics.gen.Load(); now == gen || woken != wakes {
			t.Errorf("%s: the version went from %d to %d and the window was woken %d times, want a change and %d", what, gen, now, woken, wakes)
		}
		gen = pics.gen.Load()
	}
	pics.take(transmit(t, 7, 4, 2, testPNG(t, 32, 34)))
	changed("a picture", 1)
	pics.take(transmit(t, 8, 4, 2, testPNG(t, 30, 34)))
	changed("another", 2)
	first, _ := pics.get(7)
	second, _ := pics.get(8)
	if got := draws(); !slices.Equal(got, []string{first.src, second.src}) || first.src == second.src {
		t.Fatalf("drawn %v, want %q and %q", got, first.src, second.src)
	}

	pics.take(deletion(t, 7))
	changed("a deletion", 3)
	if got := draws(); !slices.Equal(got, []string{second.src}) {
		t.Errorf("after the deletion of the first: drawn %v, want %q", got, second.src)
	}
	if _, held := pics.get(7); held || gui.HasImage(first.key) || !gui.HasImage(second.key) {
		t.Errorf("the first is held: %v, registered: %v; the second registered: %v", held, gui.HasImage(first.key), gui.HasImage(second.key))
	}
	if _, ok := gui.LookupImage(first.src); ok {
		t.Error("the deleted picture's pixels can still be drawn")
	}
	pics.take(deletion(t, 7)) // Twice does no harm, and changes nothing
	settle(t, pics)
	if pics.gen.Load() != gen || woken != 3 {
		t.Errorf("a deletion of nothing changed the version or woke the window (%d times)", woken)
	}

	// The same id again, as after Twin sends everything again: another picture, under a new name.
	pics.take(slices.Concat(deletion(t, 8), transmit(t, 8, 4, 2, testPNG(t, 32, 30))))
	settle(t, pics)
	again, held := pics.get(8)
	if !held || again.key == second.key || again.h != 30 || gui.HasImage(second.key) || !slices.Equal(draws(), []string{again.src}) {
		t.Errorf("sent again: held %v as %+v after %+v, drawn %v", held, again, second, draws())
	}
	gen, woken = pics.gen.Load(), 0

	// The goodbye.
	pics.take(slices.Concat(deletion(t, 7), deletion(t, 8)))
	changed("the goodbye", 1)
	if ids, size := pics.ids(); len(ids) != 0 || size != 0 || gui.HasImage(again.key) || len(draws()) != 0 {
		t.Errorf("after the goodbye: %v held, %d bytes, registered: %v, drawn %v", ids, size, gui.HasImage(again.key), draws())
	}
	if lines := out.all(); len(lines) != 0 {
		t.Errorf("said %q", lines)
	}
}

// What is held is bounded: by count and by the bytes of the pixels, the oldest going
// first and freed; a picture alone is kept whatever its size.
func TestPicturesAreBounded(t *testing.T) {
	pics, out := testPictures(t)
	keys := map[uint32]string{}
	for id := uint32(1); id <= picturesMax+3; id++ {
		pics.take(transmit(t, id, 2, 1, flatPNG(t, 16, 17)))
		settle(t, pics)
		pic, held := pics.get(id)
		if !held {
			t.Fatalf("picture %d is not held", id)
		}
		keys[id] = pic.key
	}
	ids, size := pics.ids()
	if want := []uint32{4, 5, 6, 7, 8, 9, 10, 11}; !slices.Equal(ids, want) || size != picturesMax*16*17*4 {
		t.Errorf("held %v, %d bytes; want the last %d: %v", ids, size, picturesMax, want)
	}
	for id, key := range keys {
		if held := slices.Contains(ids, id); gui.HasImage(key) != held {
			t.Errorf("picture %d: held %v, registered %v", id, held, gui.HasImage(key))
		}
	}

	// By bytes: with room for three of these and a half, the fourth lets the first go.
	one := 4 * 16 * 17
	pics.bytesMax = 3*one + one/2
	for id := uint32(21); id <= 24; id++ {
		pics.take(transmit(t, id, 2, 1, flatPNG(t, 16, 17)))
		settle(t, pics)
	}
	if ids, size = pics.ids(); !slices.Equal(ids, []uint32{22, 23, 24}) || size != 3*one {
		t.Errorf("held %v, %d bytes of %d allowed; want the last three", ids, size, pics.bytesMax)
	}
	// A picture alone is kept whatever its size.
	pics.bytesMax = one / 2
	pics.take(transmit(t, 25, 2, 1, flatPNG(t, 16, 17)))
	settle(t, pics)
	if ids, _ = pics.ids(); !slices.Equal(ids, []uint32{25}) {
		t.Errorf("held %v, want the last alone", ids)
	}
	if lines := out.all(); len(lines) != 0 {
		t.Errorf("said %q", lines)
	}
	// The bound itself: two of the largest Twin is asked for, the viewer's and quick view's.
	if pictureBytesMax != 2*4*picturePixels || pngBytesMax <= 4*picturePixels || registryBudget < pictureBytesMax+32<<20 {
		t.Errorf("%d bytes of pixels held at most, %d of a PNG, %d in go-gui's registry", pictureBytesMax, pngBytesMax, registryBudget)
	}
}

// Large pictures as Twin is asked to send them, not compressed: more bytes of PNG than
// go-gui's own decoder of images takes (16 MiB), and together more pixels than go-gui's
// registry holds unless told (32 MiB). Both are decoded, held and registered.
func TestLargePictures(t *testing.T) {
	pics, out := testPictures(t)
	const w, h = 2200, 2000 // 4.4 megapixels: 17.6 MB of pixels, and of PNG
	var raw bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&raw, image.NewRGBA(image.Rect(0, 0, w, h))); err != nil {
		t.Fatal(err)
	}
	if raw.Len() < 16<<20 || raw.Len() > pngBytesMax || 2*4*w*h <= 32<<20 || 2*4*w*h > pictureBytesMax {
		t.Fatalf("the test's picture is %d bytes of PNG", raw.Len())
	}
	// One write made, and the same picture under another id: the id is in its first bytes.
	first := transmitUnread(101, 100, 50, raw.Bytes())
	second := slices.Clone(first)
	n := bytes.Index(second[:64], []byte("i=101,"))
	if n < 0 {
		t.Fatalf("no id in %q", second[:64])
	}
	copy(second[n+2:], "102")
	registry := gui.ImageRegistryGen() // Grows when an image leaves go-gui's registry
	pics.take(first)
	pics.take(second)
	settle(t, pics)
	ids, size := pics.ids()
	if !slices.Equal(ids, []uint32{101, 102}) || size != 2*4*w*h || len(out.all()) != 0 {
		t.Fatalf("held %v, %d bytes; said %q", ids, size, out.all())
	}
	// go-gui's registry has room for both: neither left it for the other as they came, nor
	// as they are drawn, which would have every frame register one again and draw again.
	if now := gui.ImageRegistryGen(); now != registry {
		t.Fatalf("%d images left go-gui's registry as two large pictures came", now-registry)
	}
	sc := newScene(20, 6) // Rows 10 to 15 of each picture's grid: the first rows are above it, centred
	sc.picture(101, 0, -10, 8, 16, "")
	sc.picture(102, 10, -10, 8, 16, "")
	for range 3 {
		if rec, _ := drawPictures(newMetrics(nil, 1), pics, sc.frame()); len(rec.images) != 2 {
			t.Fatalf("%d pictures drawn, want both", len(rec.images))
		}
	}
	if now := gui.ImageRegistryGen(); now != registry {
		t.Errorf("%d images left go-gui's registry as the pictures were drawn", now-registry)
	}
	for _, id := range ids {
		pic, _ := pics.get(id)
		if img, ok := gui.LookupImage(pic.src); !ok || img.W != w || img.H != h || pic.cols != 100 || pic.rows != 50 {
			t.Errorf("image %d (%v) is registered: %v, as %d×%d", id, pic, ok, img.W, img.H)
		}
	}
}

// A picture that is not what Twin sends is refused before it is decoded, and one whose
// decoding fails or panics is refused too: nothing is held under its id, not even the
// picture that had it; the next picture is taken as ever; and stderr says so once.
func TestPicturesRefused(t *testing.T) {
	var jpg bytes.Buffer
	if err := jpeg.Encode(&jpg, image.NewNRGBA(image.Rect(0, 0, 8, 8)), nil); err != nil {
		t.Fatal(err)
	}
	good := testPNG(t, 16, 17)
	for name, data := range map[string][]byte{
		"no picture":             nil,
		"text":                   []byte("not a picture"),
		"a JPEG":                 jpg.Bytes(),
		"more pixels than sent":  flatPNG(t, 4000, 2098), // 8,392,000: over picturePixels by 3,392
		"a side too long":        flatPNG(t, pictureSideMax+1, 2),
		"a header for more":      bombPNG(60000, 60000),
		"a header for nothing":   bombPNG(0, 16),
		"cut short":              good[:len(good)-30],
		"a header and no pixels": bombPNG(16, 17),
	} {
		t.Run(name, func(t *testing.T) {
			pics, out := testPictures(t)
			before := pictureSerial.Load()
			pics.take(transmit(t, 5, 2, 1, good))
			pics.take(transmit(t, 6, 2, 1, good))
			settle(t, pics)
			old, _ := pics.get(5)
			pics.take(transmit(t, 5, 2, 1, data)) // Over the picture that has the id
			pics.take(transmit(t, 5, 2, 1, data)) // Twice: said once
			settle(t, pics)
			if _, held := pics.get(5); held || gui.HasImage(old.key) {
				t.Errorf("image 5 is held: %v, the picture it had registered: %v", held, gui.HasImage(old.key))
			}
			if _, held := pics.get(6); !held {
				t.Error("the other picture is gone")
			}
			if lines := out.all(); len(lines) != 1 || lines[0] == "" {
				t.Errorf("said %q", lines)
			}
			// Nothing of the refused ones is left registered.
			six, _ := pics.get(6)
			for n := before + 1; n <= pictureSerial.Load(); n++ {
				if key := fmt.Sprintf("twin-gui/picture/%d", n); gui.HasImage(key) && key != six.key {
					t.Errorf("%s is registered and not held", key)
				}
			}
			pics.take(transmit(t, 5, 2, 1, good))
			settle(t, pics)
			if _, held := pics.get(5); !held || len(out.all()) != 1 {
				t.Errorf("a good picture after it: held %v, said %q", held, out.all())
			}
		})
	}

	t.Run("a decoder that panics", func(t *testing.T) {
		pics, out := testPictures(t)
		pics.take(transmit(t, 5, 2, 1, good))
		settle(t, pics)
		pics.decode = func(cmd twin.GraphicsCommand) (picture, error) {
			if cmd.ID == 5 {
				panic("boom in the decoder")
			}
			return decodePicture(cmd)
		}
		pics.take(slices.Concat(transmit(t, 5, 2, 1, good), transmit(t, 6, 2, 1, good)))
		settle(t, pics)
		if ids, _ := pics.ids(); !slices.Equal(ids, []uint32{6}) {
			t.Errorf("held %v, want the picture sent after the one that panicked", ids)
		}
		if lines := out.all(); len(lines) != 1 || !strings.Contains(lines[0], "boom in the decoder") {
			t.Errorf("said %q", lines)
		}
	})

	t.Run("a decoder that fails", func(t *testing.T) {
		pics, out := testPictures(t)
		pics.decode = func(twin.GraphicsCommand) (picture, error) { return picture{}, errors.New("no") }
		pics.take(transmit(t, 5, 2, 1, good))
		settle(t, pics)
		if ids, _ := pics.ids(); len(ids) != 0 || len(out.all()) != 1 {
			t.Errorf("held %v, said %q", ids, out.all())
		}
	})
}

// bombPNG is a PNG of a few bytes whose header says w×h pixels of RGBA, and no more.
func bombPNG(w, h uint32) []byte {
	ihdr := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32([]byte("IHDR"), w), h)
	ihdr = append(ihdr, 8, 6, 0, 0, 0)
	b := append([]byte("\x89PNG\r\n\x1a\n\x00\x00\x00\r"), ihdr...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(ihdr))
}

// Bytes that are not what Twin writes, and more bytes than may wait, mean the writes no
// longer say what is held: everything is forgotten, so placeholders are blank, never
// another picture; what comes after is read as ever.
func TestPicturesLostWrites(t *testing.T) {
	good := testPNG(t, 16, 17)
	for name, bad := range map[string][]byte{
		"not the protocol":      []byte("hello"),
		"a picture cut short":   transmit(t, 9, 2, 1, good)[:200],
		"through tmux":          []byte("\x1bPtmux;\x1b\x1b_Gq=2,i=7,d=I,a=d\x1b\x1b\\\x1b\\"),
		"a deletion and a word": append(deletion(t, 6), "x"...),
	} {
		t.Run(name, func(t *testing.T) {
			pics, out := testPictures(t)
			pics.take(transmit(t, 5, 2, 1, good))
			pics.take(transmit(t, 6, 2, 1, good))
			settle(t, pics)
			five, _ := pics.get(5)
			pics.take(bad)
			pics.take(transmit(t, 7, 2, 1, good))
			settle(t, pics)
			if ids, _ := pics.ids(); !slices.Equal(ids, []uint32{7}) || gui.HasImage(five.key) {
				t.Errorf("held %v, want only what came after; the first registered: %v", ids, gui.HasImage(five.key))
			}
			if lines := out.all(); len(lines) != 1 || !strings.Contains(lines[0], "not the Kitty graphics commands Twin writes") {
				t.Errorf("said %q", lines)
			}
		})
	}

	// More than may wait: what waited is dropped and everything held forgotten, but the
	// write that was one too many, the picture on the screen now, is kept and drawn.
	t.Run("more than may wait", func(t *testing.T) {
		pics, out := testPictures(t)
		pics.take(transmit(t, 5, 2, 1, good))
		settle(t, pics)
		// The reader is held, so that the writes pile up.
		entered, release := make(chan struct{}, 4), make(chan struct{})
		pics.decode = func(cmd twin.GraphicsCommand) (picture, error) {
			entered <- struct{}{}
			<-release
			return decodePicture(cmd)
		}
		pics.take(transmit(t, 6, 2, 1, good))
		<-entered
		pics.take(transmit(t, 8, 2, 1, good)) // Waits, and is lost with the rest
		one := deletion(t, 99)
		chunk := bytes.Repeat(one, 1<<16) // Some 1.4 MiB a write
		waiting := func() (bytes, writes int, lost bool) {
			pics.mu.Lock()
			defer pics.mu.Unlock()
			return pics.waiting, len(pics.pending), pics.lost
		}
		for n, _, _ := waiting(); n+len(chunk) <= pendingBytesMax; n += len(chunk) {
			pics.take(chunk)
		}
		n, _, _ := waiting()
		pics.take(bytes.Repeat(one, (pendingBytesMax-n)/len(one))) // Up to less than a deletion short of the most
		if n, writes, lost := waiting(); n > pendingBytesMax || pendingBytesMax-n >= len(one) || writes < 90 || lost {
			t.Fatalf("%d bytes wait in %d writes, lost: %v; want just under %d", n, writes, lost, pendingBytesMax)
		}
		last := transmit(t, 7, 2, 1, good)
		pics.take(last)
		if n, writes, lost := waiting(); n != len(last) || writes != 1 || !lost {
			t.Fatalf("after one write too many: %d bytes wait in %d writes, lost: %v; want that write alone, %d bytes", n, writes, lost, len(last))
		}
		close(release)
		settle(t, pics)
		if ids, _ := pics.ids(); !slices.Equal(ids, []uint32{7}) {
			t.Errorf("held %v, want only the picture that came last", ids)
		}
		if lines := out.all(); len(lines) != 1 || !strings.Contains(lines[0], "waiting to be read") {
			t.Errorf("said %q", lines)
		}
	})
}

// The reader's own failures never take the session or the lock with them: a panic while a
// write is read forgets everything, as a write that cannot be read does; a panic outside a
// picture's decoding (here: of what says the refusal) ends that reader and another goes on
// with what waits; and after crashesMax of them in a row pictures are given up, blank
// and taking nothing, with the lock free.
func TestPicturesReaderPanics(t *testing.T) {
	good := testPNG(t, 16, 17)
	t.Run("reading a write", func(t *testing.T) {
		pics, out := testPictures(t)
		pics.take(transmit(t, 5, 2, 1, good))
		settle(t, pics)
		pics.parse = func(b []byte) ([]twin.GraphicsCommand, error) {
			if bytes.Contains(b, []byte("i=6,")) {
				panic("boom in the reader")
			}
			return twin.DecodeGraphics(b)
		}
		pics.take(transmit(t, 6, 2, 1, good))
		pics.take(transmit(t, 7, 2, 1, good))
		settle(t, pics)
		if ids, _ := pics.ids(); !slices.Equal(ids, []uint32{7}) {
			t.Errorf("held %v, want only the picture read after the panic", ids)
		}
		if lines := out.all(); len(lines) != 1 || !strings.Contains(lines[0], "boom in the reader") {
			t.Errorf("said %q", lines)
		}
	})

	t.Run("saying a refusal", func(t *testing.T) {
		pics, _ := testPictures(t)
		pics.take(transmit(t, 5, 2, 1, good))
		settle(t, pics)
		var refusals int
		pics.refused = func(error) { refusals++; panic("boom in what says it") }
		pics.decode = func(cmd twin.GraphicsCommand) (picture, error) {
			if cmd.ID == 6 {
				panic("boom in the decoder")
			}
			return decodePicture(cmd)
		}
		gen := pics.gen.Load()
		pics.take(transmit(t, 6, 2, 1, good)) // Its decoder panics, and then the refusal does
		settle(t, pics)
		if ids, _ := pics.ids(); len(ids) != 0 || refusals != 1 || pics.gen.Load() == gen {
			t.Errorf("held %v after the reader panicked, %d refusals, version changed: %v; want everything forgotten", ids, refusals, pics.gen.Load() != gen)
		}
		pics.mu.Lock() // Free, or the test hangs here
		crashes, closed := pics.crashes, pics.closed
		pics.mu.Unlock()
		if crashes != 0 || closed {
			t.Errorf("%d panics counted after a round that ended well, closed: %v", crashes, closed)
		}
		pics.take(transmit(t, 7, 2, 1, good))
		settle(t, pics)
		if ids, _ := pics.ids(); !slices.Equal(ids, []uint32{7}) {
			t.Errorf("held %v, want the picture sent after", ids)
		}
	})

	t.Run("again and again", func(t *testing.T) {
		pics, out := testPictures(t)
		pics.take(transmit(t, 5, 2, 1, good))
		settle(t, pics)
		five, _ := pics.get(5)
		reading := func(crashes int) { // As in a reader that came after so many panics
			pics.mu.Lock()
			pics.crashes, pics.working = crashes, true
			pics.mu.Unlock()
		}
		reading(0)
		pics.crashed("boom", nil)
		settle(t, pics) // Another reader took over, and forgot everything
		if ids, _ := pics.ids(); len(ids) != 0 || gui.HasImage(five.key) || pics.isClosed() {
			t.Fatalf("after one panic: held %v, the picture registered: %v, closed: %v", ids, gui.HasImage(five.key), pics.isClosed())
		}
		pics.take(transmit(t, 6, 2, 1, good))
		settle(t, pics)
		six, held := pics.get(6)
		if !held {
			t.Fatal("no picture is taken after one panic")
		}
		t.Cleanup(func() { gui.DropImage(six.key) }) // Given up, it is left to go-gui
		reading(crashesMax - 1)
		pics.crashed("boom", nil)
		settle(t, pics)
		pics.take(transmit(t, 7, 2, 1, good))
		settle(t, pics)
		if ids, size := pics.ids(); len(ids) != 0 || size != 0 || !pics.isClosed() {
			t.Errorf("held %v, %d bytes, closed: %v; want pictures given up", ids, size, pics.isClosed())
		}
		// Given up is said, though a refusal was said before it.
		lines := out.all()
		if len(lines) != 2 || !strings.Contains(lines[0], "reading the pictures panicked: boom") ||
			!strings.Contains(lines[1], "no picture is drawn from now on") || !strings.Contains(lines[1], "boom") {
			t.Errorf("said %q", lines)
		}
		pics.crashed("boom", nil) // No reader is left to come to this; were one, it is said once
		if again := out.all(); len(again) != 2 {
			t.Errorf("said again: %q", again)
		}
	})
}

// The copy of go-gui's clip rounding in clipOf is of the version the module pins: when
// go-gui changes, read gui/backend/internal/gpu/cliprect.go again, bring clipOf in step,
// and then this test.
func TestClipRoundingIsGoGUIs(t *testing.T) {
	const pinned = "github.com/go-gui-org/go-gui v0.102.0"
	mod, err := os.ReadFile(filepath.Join("..", "..", "go.mod"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(mod), "\t"+pinned+"\n") {
		t.Errorf("gui/go.mod no longer requires %s: clipOf copies that version's ClipRect, which clipInset is held to", pinned)
	}
	// What the copy says of an edge a hair to either side of a pixel's: a pixel more.
	for _, tc := range []struct {
		x, w  float32
		scale float32
		want  devRect
	}{
		{10, 10, 1, devRect{10, 0, 20, 1}},
		{9.999999, 10.000002, 1, devRect{9, 0, 21, 1}},
		{10.25, 9.5, 1, devRect{10, 0, 20, 1}},
		{8, 8, 1.25, devRect{10, 0, 20, 2}},
	} {
		if got := clipOf(recImage{clipX: tc.x, clipW: tc.w, clipH: 1}, tc.scale); got != tc.want {
			t.Errorf("a clip from %v, %v wide, at scale %v is %+v, want %+v", tc.x, tc.w, tc.scale, got, tc.want)
		}
	}
}

// Cells that name one image but do not go on from one another are not one tile: a row of
// the image drawn on two rows of the screen, a grid shifted by a column from one row to
// the next, and a grid with its rows the wrong way round. Each cell is drawn once, and
// each draw puts the picture where its own cells say, (column − the image's column, row −
// the image's row), so every cell shows the part of the picture it names.
func TestPictureCellsOutOfPlace(t *testing.T) {
	const id, cols, rows, w, h = 0x0a0b0c, 4, 3, 8, 6
	ph := func(row, col int) string {
		return fmt.Sprintf("\x1b[38;2;10;11;12m%c%c%c\x1b[m", kitty.Placeholder, kitty.Diacritic(row), kitty.Diacritic(col))
	}
	for _, scale := range pictureScales {
		for _, tc := range []struct {
			name  string
			at    func(x, y int) (row, col int, ok bool) // What the cell x, y names
			draws int
		}{
			{"a row twice, one under the other", func(x, y int) (int, int, bool) { return 0, x - 2, x >= 2 && x < 6 && (y == 1 || y == 2) }, 2},
			{"shifted by a column", func(x, y int) (int, int, bool) { return y - 1, x - 1 - (y - 1), y >= 1 && y < 4 && x >= 3 && x < 5 }, 3},
			{"rows the wrong way round", func(x, y int) (int, int, bool) { return 3 - y, x - 2, x >= 2 && x < 6 && y >= 1 && y < 4 }, 3},
			{"columns the wrong way round", func(x, y int) (int, int, bool) { return y - 1, 5 - x, x >= 2 && x < 6 && y == 1 }, 4},
		} {
			t.Run(fmt.Sprintf("scale %v %s", scale, tc.name), func(t *testing.T) {
				m := newMetrics(nil, scale)
				pics, _ := testPictures(t)
				pics.take(transmit(t, id, cols, rows, testPNG(t, cols*m.cellW, rows*m.cellH)))
				settle(t, pics)
				sc := newScene(w, h)
				for y := range h {
					for x := range w {
						if row, col, ok := tc.at(x, y); ok {
							sc.put(x, y, ph(row, col))
						}
					}
				}
				rec, r := drawPictures(m, pics, sc.frame())
				if len(rec.images) != tc.draws {
					t.Errorf("%d draws, want %d: %+v", len(rec.images), tc.draws, r.tiles)
				}
				// Each draw: every cell of its clip names the place the draw gives it.
				seen := make([]int, w*h)
				for _, im := range rec.images {
					place, clip := placeOf(t, im, scale), clipOf(im, scale)
					if clip.x0%m.cellW != 0 || clip.x1%m.cellW != 0 || clip.y0%m.cellH != 0 || clip.y1%m.cellH != 0 || place.x0%m.cellW != 0 || place.y0%m.cellH != 0 {
						t.Fatalf("a draw at %+v clipped to %+v is not on cell edges", place, clip)
					}
					for y := clip.y0 / m.cellH; y < clip.y1/m.cellH; y++ {
						for x := clip.x0 / m.cellW; x < clip.x1/m.cellW; x++ {
							seen[y*w+x]++
							row, col, ok := tc.at(x, y)
							if gotCol, gotRow := x-place.x0/m.cellW, y-place.y0/m.cellH; !ok || gotCol != col || gotRow != row {
								t.Errorf("cell %d,%d shows row %d, column %d of the picture; it names row %d, column %d (a placeholder: %v)", x, y, gotRow, gotCol, row, col, ok)
							}
						}
					}
				}
				for y := range h {
					for x := range w {
						_, _, ok := tc.at(x, y)
						if want := map[bool]int{true: 1}[ok]; seen[y*w+x] != want {
							t.Errorf("cell %d,%d is drawn in %d times, want %d", x, y, seen[y*w+x], want)
						}
					}
				}
			})
		}
	}
}

// A picture Twin deletes, replaces or loses before it is read is never decoded: holding a
// key down over a folder of pictures decodes the one the cursor stops on.
func TestPicturesSkipWhatIsGone(t *testing.T) {
	pics, out := testPictures(t)
	good := testPNG(t, 16, 17)
	var decoded []uint32
	pics.decode = func(cmd twin.GraphicsCommand) (picture, error) {
		decoded = append(decoded, cmd.ID) // On the worker's goroutine; read once it is idle
		return decodePicture(cmd)
	}
	var writes []byte
	for id := uint32(1); id <= 20; id++ {
		if id > 1 {
			writes = append(writes, deletion(t, id-1)...)
		}
		writes = append(writes, transmit(t, id, 2, 1, good)...)
	}
	pics.take(writes)
	// And over several writes read together.
	entered, release := make(chan struct{}, 4), make(chan struct{})
	pics.take(transmit(t, 30, 2, 1, good))
	settle(t, pics)
	pics.decode = func(cmd twin.GraphicsCommand) (picture, error) {
		entered <- struct{}{}
		<-release
		decoded = append(decoded, cmd.ID)
		return decodePicture(cmd)
	}
	pics.take(transmit(t, 31, 2, 1, good)) // Being decoded while the rest arrives
	<-entered
	for id := uint32(32); id <= 40; id++ {
		pics.take(deletion(t, id-1))
		pics.take(transmit(t, id, 2, 1, good))
	}
	pics.take(transmit(t, 40, 2, 1, testPNG(t, 16, 9))) // Replaced
	close(release)
	settle(t, pics)
	if want := []uint32{20, 30, 31, 40}; !slices.Equal(decoded, want) {
		t.Errorf("decoded %v, want %v", decoded, want)
	}
	ids, _ := pics.ids()
	last, _ := pics.get(40)
	if !slices.Equal(ids, []uint32{20, 30, 40}) || last.h != 9 || len(out.all()) != 0 {
		t.Errorf("held %v, image 40 is %d pixels high (want the second sent, 9); said %q", ids, last.h, out.all())
	}
}

// Once closed, pictures hold nothing and take nothing, whatever is still being read.
func TestPicturesClosed(t *testing.T) {
	pics, _ := testPictures(t)
	good := testPNG(t, 16, 17)
	pics.take(transmit(t, 5, 2, 1, good))
	settle(t, pics)
	five, _ := pics.get(5)
	entered, release := make(chan struct{}, 1), make(chan struct{})
	var late picture
	pics.decode = func(cmd twin.GraphicsCommand) (picture, error) {
		entered <- struct{}{}
		<-release
		pic, err := decodePicture(cmd)
		late = pic
		return pic, err
	}
	pics.take(transmit(t, 6, 2, 1, good)) // Being decoded as the window goes
	<-entered
	pics.close()
	close(release)
	settle(t, pics)
	pics.take(transmit(t, 7, 2, 1, good))
	settle(t, pics)
	if ids, size := pics.ids(); len(ids) != 0 || size != 0 || gui.HasImage(five.key) || late.key == "" || gui.HasImage(late.key) {
		t.Errorf("held %v, %d bytes; registered: the first %v, the one decoded meanwhile (%q) %v", ids, size, gui.HasImage(five.key), late.key, gui.HasImage(late.key))
	}
	var none *pictures
	if _, held := none.get(5); held {
		t.Error("no pictures hold a picture")
	}
}

// Drawing a frame with pictures allocates nothing either.
func TestDrawingPicturesAllocatesNothing(t *testing.T) {
	m := newMetrics(nil, 1.5)
	pics, _ := testPictures(t)
	pics.take(transmit(t, 7, 60, 20, testPNG(t, 60*m.cellW, 20*m.cellH)))
	pics.take(transmit(t, 8, 30, 10, testPNG(t, 30*m.cellW, 10*m.cellH-7)))
	settle(t, pics)
	sc := newScene(200, 60)
	sc.picture(7, 5, 3, 60, 20, ";48;2;9;8;7")
	sc.picture(8, 100, 20, 30, 10, ";48;2;9;8;7")
	sc.picture(9, 100, 40, 30, 10, ";48;2;9;8;7") // Not sent: blank
	sc.cover(20, 10, 40, 18)
	f := sc.frame()
	r := &renderer{pics: pics}
	r.setMetrics(m)
	r.setFrame(f)
	r.draw(nullCanvas{})
	if len(r.tiles) != 5 {
		t.Fatalf("%d tiles, want the first picture's four around the dialog and the second", len(r.tiles))
	}
	if n := allocsPerRun(func() { r.draw(nullCanvas{}) }); n != 0 {
		t.Errorf("drawing a frame with pictures allocates %v times", n)
	}
}

// near reports whether two colours are the same to within what a rasterizer's rounding
// of an edge's coverage gives; two neighbours of the pattern are far further apart.
func near(a, b rgb) bool {
	d := func(x, y uint8) int { return max(int(x)-int(y), int(y)-int(x)) }
	return d(a.r, b.r) <= 2 && d(a.g, b.g) <= 2 && d(a.b, b.b) <= 2
}

// renderPixels draws a's window with the soft backend at scale.
func renderPixels(t *testing.T, a *app, scale float32) *image.RGBA {
	t.Helper()
	img, err := soft.RenderToImage(a.win, scale)
	if err != nil {
		t.Fatal(err)
	}
	return img
}

// The window's pixels, drawn by the soft backend with this machine's fonts at whole and
// fractional scales: a picture sent at the pixels of its cells is on the screen pixel for
// pixel, each pixel of it at its own device pixel, under a dialog only the dialog's cells
// are not the picture's, and not a pixel of it is outside its cells (a fractional scale
// must not let its edge out over the next cell). A small picture is enlarged with its
// pixels as they are. A deletion leaves the cells blank. With TWIN_GUI_SHOTS set to a
// folder, the pictures of the window are saved there.
func TestPicturesOnTheScreen(t *testing.T) {
	const (
		id, cols, rows, px, py = 0x123456, 20, 8, 5, 3
		small, scols, srows    = 0x654321, 12, 4 // 4×4 pixels in 12×4 cells
		sx, sy                 = 40, 3
	)
	cover := [4]int{12, 5, 18, 7}
	for _, scale := range pictureScales {
		t.Run(fmt.Sprintf("scale %v", scale), func(t *testing.T) {
			sc := newScene(80, 24)
			sc.picture(id, px, py, cols, rows, "")
			sc.cover(cover[0], cover[1], cover[2], cover[3])
			sc.picture(small, sx, sy, scols, srows, "")
			s := newFakeSession(sc.frame())
			a := fakeApp(t, s, 760, 460)
			t.Cleanup(func() { soft.Release(a.win) })
			img := renderPixels(t, a, scale)
			m := a.r.m
			if !m.measured || m.scale != scale {
				t.Fatalf("the metrics are not a font's at scale %v: %+v: %s", scale, m, needsFont)
			}
			blank := func(what string, img *image.RGBA) {
				t.Helper()
				b := img.Bounds()
				for y := range b.Dy() {
					for x := range b.Dx() {
						if got := pixel(img, x, y); got != defaultBG {
							t.Fatalf("%s: pixel %d,%d is %v, want the window's background", what, x, y, got)
						}
					}
				}
			}
			blank("before the pictures come", img)
			if cw, ch := a.cellSize(); cw != m.cellW || ch != m.cellH {
				t.Fatalf("Twin is told a cell of %d×%d, the grid's is %d×%d", cw, ch, m.cellW, m.cellH)
			}

			// As Twin sends it for these cells: the width fills them, the height is 3 short.
			pw, ph := cols*m.cellW, rows*m.cellH-3
			draws := a.r.draws
			a.pics.take(transmit(t, id, cols, rows, testPNG(t, pw, ph)))
			a.pics.take(transmit(t, small, scols, srows, testPNG(t, 4, 4)))
			settle(t, a.pics)
			woken(t, a) // The pictures woke the window: its next pass draws them
			if a.r.draws != draws+1 || len(a.r.tiles) != 5 {
				t.Fatalf("%d frames drawn after the pictures came, %d tiles", a.r.draws-draws, len(a.r.tiles))
			}
			img = renderPixels(t, a, scale)
			if dir := os.Getenv("TWIN_GUI_SHOTS"); dir != "" {
				var buf bytes.Buffer
				if err := png.Encode(&buf, img); err != nil {
					t.Fatal(err)
				}
				path := filepath.Join(dir, fmt.Sprintf("twin-gui-pictures-%vx.png", scale))
				if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
					t.Fatal(err)
				}
				t.Logf("saved %s", path)
			}

			x0, y0 := px*m.cellW, py*m.cellH+1 // 3 pixels spare: 1 above, 2 below
			under := image.Rect(cover[0]*m.cellW, cover[1]*m.cellH, cover[2]*m.cellW, cover[3]*m.cellH)
			// The small one: its height fills its 4 rows, so a pixel of it is a cell's
			// height square, centred in the 12 columns.
			block := m.cellH
			bx0, by0 := sx*m.cellW+(scols*m.cellW-4*block)/2, sy*m.cellH
			check := func(what string, img *image.RGBA) {
				t.Helper()
				b := img.Bounds()
				wrong := 0
				for y := range b.Dy() {
					for x := range b.Dx() {
						at := image.Pt(x, y)
						want := defaultBG
						switch {
						case at.In(under):
						case at.In(image.Rect(x0, y0, x0+pw, y0+ph)):
							want = patternAt(x-x0, y-y0)
						case at.In(image.Rect(bx0, by0, bx0+4*block, by0+4*block)):
							want = patternAt((x-bx0)/block, (y-by0)/block)
						}
						if got := pixel(img, x, y); !near(got, want) {
							if wrong++; wrong <= 5 {
								t.Errorf("%s: pixel %d,%d (cell %d,%d) is %v, want %v", what, x, y, x/m.cellW, y/m.cellH, got, want)
							}
						}
					}
				}
				if wrong > 0 {
					t.Fatalf("%s: %d pixels are not as the pictures and their cells say", what, wrong)
				}
			}
			check("the pictures", img)

			// go-gui lets go of the pictures, as it does of what it used least when its
			// registry is over its budget: the window draws again, and they are back.
			draws = a.r.draws
			for _, which := range []uint32{id, small} {
				pic, _ := a.pics.get(which)
				gui.DropImage(pic.key)
				if gui.HasImage(pic.key) {
					t.Fatalf("%s is registered after it was dropped", pic.key)
				}
			}
			img = renderPixels(t, a, scale)
			if a.r.draws != draws+1 {
				t.Errorf("%d frames drawn after go-gui let go of the pictures", a.r.draws-draws)
			}
			check("after go-gui let go of the pictures", img)

			a.pics.take(slices.Concat(deletion(t, id), deletion(t, small)))
			settle(t, a.pics)
			woken(t, a)
			blank("after the deletions", renderPixels(t, a, scale))
			if ids, size := a.pics.ids(); len(ids) != 0 || size != 0 {
				t.Errorf("held %v, %d bytes", ids, size)
			}
		})
	}
}

// A new cell size is said to Twin even when the window holds as many cells as before:
// Twin asks for the cell only when it is told a size, and its pictures are made for the
// pixels of the cells it knows.
func TestCellChangeIsSaid(t *testing.T) {
	s := newFakeSession(twin.Frame{})
	var opts twin.SessionOptions
	a := newApp(os.Stderr)
	a.open = func(o twin.SessionOptions) (session, error) {
		opts = o
		return s, nil
	}
	a.win = gui.NewTestWindow(t, a.windowCfg())
	t.Cleanup(func() {
		_ = a.closeSession()
		a.loopEnded()
	})
	// The session is told to draw pictures through the protocol, and gets the seams for it;
	// and it is asked for pictures a window of 3840×2160 device pixels shows pixel for
	// pixel, none with a side go-gui cannot register, and not compressed.
	if !opts.Kitty || opts.Graphics == nil || opts.CellSize == nil {
		t.Fatalf("the session's options: Kitty %v, Graphics set %v, CellSize set %v", opts.Kitty, opts.Graphics != nil, opts.CellSize != nil)
	}
	if opts.PicturePixels != picturePixels || opts.PictureSide != pictureSideMax || !opts.PictureUncompressed ||
		picturePixels < 3840*2160 || picturePixels > twin.PicturePixelsMax || pictureSideMax != 4096 {
		t.Errorf("pictures asked for: %d pixels, a side of %d at most, not compressed: %v", opts.PicturePixels, opts.PictureSide, opts.PictureUncompressed)
	}
	resizeWindow(a, 17, 170) // 2×10 cells of 8×17 pixels, and of 17×34 at twice the scale
	s.mu.Lock()
	s.sent = nil
	s.mu.Unlock()
	var want []tea.WindowSizeMsg
	check := func(step string, cw, ch int) {
		t.Helper()
		if got := s.sizes(); !slices.Equal(got, want) {
			t.Fatalf("%s: sizes sent %v, want %v", step, got, want)
		}
		if w, h := a.cellSize(); w != cw || h != ch {
			t.Fatalf("%s: the cell Twin is told is %d×%d, want %d×%d", step, w, h, cw, ch)
		}
	}
	check("the start", 8, 17)
	a.win.TestRender(nil)
	check("the same scale", 8, 17)
	a.win.BackingScale = 2
	a.win.TestRender(nil)
	want = append(want, tea.WindowSizeMsg{Width: 2, Height: 10})
	check("twice the scale, as many cells", 17, 34)
	a.win.TestRender(nil)
	check("the same scale again", 17, 34)
	a.win.BackingScale = 1
	a.win.TestRender(nil)
	want = append(want, tea.WindowSizeMsg{Width: 2, Height: 10})
	check("back", 8, 17)
}

// The first picture that is not drawn is said where the user is: on stderr in full, and in
// Twin's status bar in a line, since a window started from a launcher shows no stderr. From
// the goroutine that reads the pictures, once, and after the session closed without harm.
func TestPictureRefusalIsSaid(t *testing.T) {
	var stderr bytes.Buffer
	s := newFakeSession(twin.Frame{})
	a := newApp(&stderr)
	a.open = func(twin.SessionOptions) (session, error) { return s, nil }
	a.win = gui.NewTestWindow(t, a.windowCfg())
	t.Cleanup(func() {
		_ = a.closeSession()
		a.loopEnded()
	})
	a.pics.take(transmit(t, 5, 2, 1, []byte("no picture at all")))
	settle(t, a.pics)
	a.pics.take([]byte("not the protocol")) // Another refusal: not said again
	settle(t, a.pics)
	a.errMu.Lock()
	said := stderr.String()
	a.errMu.Unlock()
	if !strings.HasPrefix(said, "twin-gui: a picture is not drawn: it is no PNG: ") || !strings.HasSuffix(said, "; this is said once\n") || strings.Count(said, "\n") != 1 {
		t.Errorf("stderr %q", said)
	}
	notices := s.noticed()
	if len(notices) != 1 || !strings.HasPrefix(notices[0], "A picture is not drawn: it is no PNG: ") || strings.Contains(notices[0], "\n") {
		t.Errorf("Twin was told %q", notices)
	}
	// A refusal with a stack: the status bar gets its first line.
	a.pictureRefused(errors.New("decoding it panicked: boom\ngoroutine 1 [running]:\nmain.main()"))
	if notices = s.noticed(); len(notices) != 2 || notices[1] != "A picture is not drawn: decoding it panicked: boom" {
		t.Errorf("Twin was told %q", notices)
	}
	// After the session closed, and with no session at all.
	_ = a.closeSession()
	a.pictureRefused(errors.New("late"))
	newApp(&stderr).pictureRefused(errors.New("no session"))
}

// The pixels go-gui is given of a decoded picture: the picture's own memory where it is
// what go-gui takes, as Twin's pictures are (opaque, 8 bits a channel); converted where it
// is not, and a transparent pixel's colour is then not multiplied by its alpha.
func TestPixelsOf(t *testing.T) {
	opaque := image.NewRGBA(image.Rect(0, 0, 3, 2))
	for i := range opaque.Pix {
		opaque.Pix[i] = uint8(10 * i)
	}
	for i := 3; i < len(opaque.Pix); i += 4 {
		opaque.Pix[i] = 255
	}
	if got := pixelsOf(opaque); len(got) != 24 || &got[0] != &opaque.Pix[0] {
		t.Errorf("an opaque RGBA picture is copied: %d bytes", len(got))
	}
	straight := image.NewNRGBA(image.Rect(0, 0, 3, 2))
	straight.SetNRGBA(1, 1, color.NRGBA{200, 100, 50, 128})
	if got := pixelsOf(straight); len(got) != 24 || &got[0] != &straight.Pix[0] {
		t.Errorf("an NRGBA picture is copied: %d bytes", len(got))
	}
	// Half transparent, multiplied in: (100, 50, 25, 128) is the colour (199, 99, 49), about.
	half := image.NewRGBA(image.Rect(0, 0, 2, 1))
	half.SetRGBA(0, 0, color.RGBA{100, 50, 25, 128})
	half.SetRGBA(1, 0, color.RGBA{9, 8, 7, 255})
	if got := pixelsOf(half); !slices.Equal(got, []byte{199, 99, 49, 128, 9, 8, 7, 255}) || &got[0] == &half.Pix[0] {
		t.Errorf("a half transparent RGBA picture: %v", got)
	}
	// A part of a larger picture: its rows are not one after another in its memory.
	whole := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	for y := range 4 {
		for x := range 4 {
			whole.SetNRGBA(x, y, color.NRGBA{uint8(x), uint8(y), 0, 255})
		}
	}
	part := whole.SubImage(image.Rect(1, 2, 3, 4))
	if got := pixelsOf(part); !slices.Equal(got, []byte{1, 2, 0, 255, 2, 2, 0, 255, 1, 3, 0, 255, 2, 3, 0, 255}) {
		t.Errorf("a part of a picture: %v", got)
	}
	grey := image.NewGray(image.Rect(0, 0, 2, 1))
	grey.SetGray(1, 0, color.Gray{77})
	if got := pixelsOf(grey); !slices.Equal(got, []byte{0, 0, 0, 255, 77, 77, 77, 255}) {
		t.Errorf("a grey picture: %v", got)
	}
	if got := pixelsOf(image.NewRGBA(image.Rectangle{})); len(got) != 0 {
		t.Errorf("an empty picture: %d bytes", len(got))
	}
}

// The renderer keeps what it looked up from one frame to the next (the tiles, the picture
// looked up last), and so must never keep a picture's pixels: only the pictures hold
// them, and a picture deleted is let go of by the next frame at the latest.
func TestRendererKeepsNoPixels(t *testing.T) {
	m := newMetrics(nil, 1)
	pics, _ := testPictures(t)
	pics.take(transmit(t, 7, 4, 2, testPNG(t, 32, 34)))
	pics.take(transmit(t, 8, 4, 2, testPNG(t, 32, 34)))
	settle(t, pics)
	pic, held := pics.get(7)
	if !held || pic.pix != nil || pic.src == "" || pic.w != 32 || pic.h != 34 || pic.cols != 4 || pic.rows != 2 {
		t.Fatalf("the picture looked up is held: %v, %v, with %d bytes of pixels: want what is drawn of it, and no pixels", held, pic, len(pic.pix))
	}
	pics.mu.Lock()
	kept := len(pics.held[7].pix)
	pics.mu.Unlock()
	if kept != 4*32*34 {
		t.Fatalf("the pictures hold %d bytes of pixels of image 7", kept)
	}
	sc := newScene(10, 6)
	sc.picture(7, 1, 1, 4, 2, "")
	sc.picture(8, 5, 3, 4, 2, "")
	r := &renderer{pics: pics}
	r.setMetrics(m)
	r.setFrame(sc.frame())
	pixels := func(what string, tiles int) {
		t.Helper()
		rec := &recorder{}
		r.draw(rec)
		if len(r.tiles) != tiles || len(rec.images) != tiles {
			t.Errorf("%s: %d tiles, %d pictures drawn, want %d", what, len(r.tiles), len(rec.images), tiles)
		}
		if r.lastPic.pix != nil {
			t.Errorf("%s: the renderer keeps %d bytes of pixels of the picture it looked up last", what, len(r.lastPic.pix))
		}
		for i, tl := range r.tiles[:cap(r.tiles)] { // Those of frames before too
			if tl.pic.pix != nil {
				t.Errorf("%s: tile %d keeps %d bytes of pixels", what, i, len(tl.pic.pix))
			}
		}
	}
	pixels("two pictures", 2)
	pics.take(slices.Concat(deletion(t, 7), deletion(t, 8)))
	settle(t, pics)
	pixels("after they are deleted", 0)
	pics.mu.Lock()
	left := len(pics.held)
	pics.mu.Unlock()
	if left != 0 || gui.HasImage(pic.key) {
		t.Errorf("%d pictures held after the deletions, the first registered: %v", left, gui.HasImage(pic.key))
	}
}

// The two bounds on bytes: a PNG of more bytes than the largest picture takes is refused
// before anything of it is read, and a write that is by itself more than may wait is not
// kept: what is held is forgotten, as when writes are lost, and the next is read as ever.
func TestPictureBytesBounds(t *testing.T) {
	good := testPNG(t, 16, 17)
	// A PNG that decodes, with bytes after its end to the bound and one past it.
	padded := make([]byte, pngBytesMax+1)
	copy(padded, good)
	pic, err := decodePicture(twin.GraphicsCommand{ID: 1, Cols: 2, Rows: 1, PNG: padded[:pngBytesMax]})
	if err != nil || pic.w != 16 || pic.h != 17 {
		t.Errorf("a PNG of %d bytes: %v, %v", pngBytesMax, pic, err)
	}
	gui.DropImage(pic.key)
	serial := pictureSerial.Load()
	if pic, err = decodePicture(twin.GraphicsCommand{ID: 1, Cols: 2, Rows: 1, PNG: padded}); err == nil || !strings.Contains(err.Error(), "bytes") || pictureSerial.Load() != serial {
		t.Errorf("a PNG of %d bytes: %v, %v; %d registered", len(padded), pic, err, pictureSerial.Load()-serial)
	}

	pics, out := testPictures(t)
	pics.take(transmit(t, 5, 2, 1, good))
	settle(t, pics)
	pics.take(make([]byte, pendingBytesMax+1)) // Whatever it holds: it is not read
	pics.mu.Lock()
	waiting, writes, lost := pics.waiting, len(pics.pending), pics.lost
	pics.mu.Unlock()
	if waiting != 0 || writes != 0 {
		t.Errorf("%d bytes wait in %d writes (lost: %v) after a write too large to wait", waiting, writes, lost)
	}
	settle(t, pics)
	if ids, _ := pics.ids(); len(ids) != 0 {
		t.Errorf("held %v after a write was dropped", ids)
	}
	if lines := out.all(); len(lines) != 1 || !strings.Contains(lines[0], "waiting to be read") {
		t.Errorf("said %q", lines)
	}
	pics.take(transmit(t, 6, 2, 1, good))
	settle(t, pics)
	if ids, _ := pics.ids(); !slices.Equal(ids, []uint32{6}) {
		t.Errorf("held %v, want the picture sent after", ids)
	}
}
