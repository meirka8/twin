package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/exp/golden"
	"golang.org/x/image/bmp"
	"golang.org/x/image/tiff"
)

// tinyPNG is a 4×4 picture of fixed colours, its bottom right pixel transparent.
func tinyPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 4, 4))
	cols := []color.NRGBA{{255, 0, 0, 255}, {0, 255, 0, 255}, {0, 0, 255, 255}, {255, 255, 255, 255}}
	for y := range 4 {
		for x := range 4 {
			img.SetNRGBA(x, y, cols[(x+y)%4])
		}
	}
	img.SetNRGBA(3, 3, color.NRGBA{})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// bombPNG is a PNG of a few bytes whose header declares w×h RGBA pixels of depth bits.
func bombPNG(w, h uint32, depth byte) []byte {
	chunk := func(kind string, data []byte) []byte {
		var b bytes.Buffer
		_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
		b.WriteString(kind)
		b.Write(data)
		_ = binary.Write(&b, binary.BigEndian, crc32.ChecksumIEEE(append([]byte(kind), data...)))
		return b.Bytes()
	}
	ihdr := make([]byte, 13)
	binary.BigEndian.PutUint32(ihdr[0:], w)
	binary.BigEndian.PutUint32(ihdr[4:], h)
	ihdr[8], ihdr[9] = depth, 6 // RGBA
	out := []byte("\x89PNG\r\n\x1a\n")
	out = append(out, chunk("IHDR", ihdr)...)
	out = append(out, chunk("IDAT", []byte{0x78, 0x9c, 0x03, 0x00})...)
	return append(out, chunk("IEND", nil)...)
}

// fixtureImage is a folder with the tiny picture.
func fixtureImage(t *testing.T) *fixtureFS {
	return newFixtureFS(map[string]string{
		"/home/user/pics/four.png":  string(tinyPNG(t)),
		"/home/user/pics/notes.txt": "x",
		"/home/user/other/x":        "",
	})
}

// previewLocal runs the viewer's preview of dir/name with m's options and styles, in a text
// area of width×height.
func previewLocal(t *testing.T, m model, dir, name string, width, height int) previewDoneMsg {
	t.Helper()
	st := m.styles
	req := previewRequest{source: localFS{}, file: listLocal(t, dir)[name], width: width, height: height, styles: &st}
	req.opts.noImage = !m.imagesOn()
	return newPreviewRunner().start(slotViewer, 1, req)().(previewDoneMsg)
}

func TestGoldenImage(t *testing.T) {
	for _, tt := range []struct {
		name          string
		width, height int
		quick         bool
	}{
		{"viewer_80", 80, 24, false},
		{"quick_80", 80, 24, true},
		{"viewer_40", 40, 10, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := goldenModel(t, tt.width, tt.height, fixtureImage(t), "/home/user/pics", "/home/user/other")
			k := press(tea.KeyF3)
			if tt.quick {
				k = ctrlQ
			}
			m = send(t, cursorTo(t, m, "four.png"), k)
			golden.RequireEqual(t, frame(m))
		})
	}
}

func TestGoldenImageANSI(t *testing.T) {
	for _, tt := range []struct {
		name  string
		quick bool
	}{{"viewer", false}, {"quick", true}} {
		t.Run(tt.name, func(t *testing.T) {
			m := goldenModel(t, 60, 12, fixtureImage(t), "/home/user/pics", "/home/user/other")
			k := press(tea.KeyF3)
			if tt.quick {
				k = ctrlQ
			}
			m = send(t, cursorTo(t, m, "four.png"), k)
			out := m.render()
			if !strings.Contains(out, "▀") || !strings.Contains(out, "\x1b[38;2;255;0;0") {
				t.Fatalf("no picture:\n%s", out)
			}
			for i, l := range strings.Split(out, "\n") {
				if !onlySGR(l) {
					t.Errorf("line %d: %q", i, l)
				}
			}
			golden.RequireEqual(t, out+"\n")
		})
	}
}

// The line on the picture, and each line of half blocks: SGR and '▀' only, centred, the
// colours of the pixels, the transparent one over the theme's background.
func TestImageHalfBlocks(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "four.png"), tinyPNG(t), 0o644); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)
	msg := previewLocal(t, m, dir, "four.png", 10, 3)
	if msg.err != nil || msg.doc.kind != imageKind || msg.doc.image == nil || !msg.doc.sized {
		t.Fatalf("kind %s, image %v, sized %v, %v", msg.doc.kind, msg.doc.image, msg.doc.sized, msg.err)
	}
	if got := strings.Join(msg.doc.lines, "\n"); got != "Image, 4×4, PNG, "+formatBytes(int64(len(tinyPNG(t)))) {
		t.Fatalf("header %q", got)
	}
	lines := imageLines(msg.doc.lines, msg.doc.image, 10, 3) // 2 rows of 4×4 pixels, 3 cells in
	if len(lines) != 3 {
		t.Fatalf("%d lines: %q", len(lines), lines)
	}
	for _, l := range lines {
		if !onlySGR(l) {
			t.Fatalf("not inert: %q", l)
		}
	}
	if !strings.HasPrefix(lines[1], "   \x1b[38;2;255;0;0m\x1b[48;2;0;255;0m▀") || strings.Count(lines[1], "▀") != 4 {
		t.Fatalf("first row %q", lines[1])
	}
	bg := color.RGBAModel.Convert(m.styles.imageBg).(color.RGBA)
	px := msg.doc.image.(halfBlockImage).px
	if got := px.RGBAAt(3, 3); got != bg {
		t.Errorf("transparent pixel %v, background %v", got, bg)
	}
	if got := px.RGBAAt(0, 0); got != (color.RGBA{255, 0, 0, 255}) {
		t.Errorf("red pixel %v", got)
	}
}

func TestFitSize(t *testing.T) {
	for _, tt := range []struct{ w, h, bw, bh, ww, wh int }{
		{4, 4, 10, 4, 4, 4},
		{4, 4, 36, 38, 36, 36},
		{1000, 10, 20, 20, 20, 1},
		{10, 1000, 20, 20, 1, 20},
		{640, 480, 80, 40, 53, 40},
		{4, 4, 0, 10, 0, 0},
		{0, 4, 10, 10, 0, 0},
	} {
		if w, h := fitSize(tt.w, tt.h, tt.bw, tt.bh); w != tt.ww || h != tt.wh {
			t.Errorf("fitSize(%d, %d, %d, %d) = %d×%d, want %d×%d", tt.w, tt.h, tt.bw, tt.bh, w, h, tt.ww, tt.wh)
		}
	}
	if (halfBlockImage{}).halfBlocks(10, 10) != nil || len(fitImageLines(t, 0, 5)) != 0 {
		t.Error("an empty box drew something")
	}
}

// fitImageLines draws the tiny picture in a width×height box.
func fitImageLines(t *testing.T, width, height int) []string {
	img, err := png.Decode(bytes.NewReader(tinyPNG(t)))
	if err != nil {
		t.Fatal(err)
	}
	return halfBlockImage{px: fitImage(img, width, 2*height, color.Black)}.halfBlocks(width, height)
}

// A picture that declares a huge size in a tiny file is refused from its header, at once;
// so is a file over the size limit.
func TestImageBombRefused(t *testing.T) {
	dir := t.TempDir()
	for name, data := range map[string][]byte{
		"bomb.png": bombPNG(100_000, 100_000, 8),
		"wide.png": bombPNG(1<<30, 1, 8),
		"zero.png": bombPNG(0, 5, 8),
		"deep.png": bombPNG(6000, 6600, 16), // Under 40 Mpx, but 8 bytes a pixel
	} {
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeSparse(t, filepath.Join(dir, "huge.png"), imageMaxBytes+10, 0, string(tinyPNG(t)))
	m := newTestModel(t, dir, dir)
	for name, want := range map[string]string{
		"bomb.png": "Image, 100000×100000, PNG",
		"wide.png": "Image, 1073741824×1, PNG",
		"zero.png": "",
		"huge.png": "Too large to preview: over 64",
		"deep.png": "Too large to preview: over 256",
	} {
		start := time.Now()
		msg := previewLocal(t, m, dir, name, 80, 20)
		text := strings.Join(msg.doc.lines, "\n")
		if time.Since(start) > time.Second || msg.doc.image != nil || msg.doc.kind != imageKind || !strings.Contains(text, want) {
			t.Errorf("%s: %v, image %v, %q, %v", name, time.Since(start), msg.doc.image, text, msg.err)
		}
		if (name == "bomb.png" || name == "wide.png") && !strings.Contains(text, "Too large to preview: over 40 megapixels") {
			t.Errorf("%s: %q", name, text)
		}
	}
}

// A truncated or garbled file gets a line on why, never a panic.
func TestImageTruncated(t *testing.T) {
	dir := t.TempDir()
	data := tinyPNG(t)
	big := bytes.Repeat([]byte{0}, previewLimit+10) // Past the head: read in full
	files := map[string][]byte{
		"half.png":   data[:len(data)*2/3],
		"header.png": data[:30],
		"long.png":   append(append([]byte(nil), data[:len(data)-12]...), big...),
	}
	for name, b := range files {
		if err := os.WriteFile(filepath.Join(dir, name), b, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestModel(t, dir, dir)
	for name := range files {
		msg := previewLocal(t, m, dir, name, 80, 20)
		text := strings.Join(msg.doc.lines, "\n")
		if msg.doc.kind != imageKind || msg.doc.image != nil || !strings.Contains(text, "Could not") {
			t.Errorf("%s: kind %s, %q, %v", name, msg.doc.kind, text, msg.err)
		}
	}
}

// A decode over its time budget is told and leaves the line on the picture.
func TestImageTimeBudget(t *testing.T) {
	saved := imageBudget
	t.Cleanup(func() { imageBudget = saved })
	imageBudget = 0
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "four.png"), tinyPNG(t), 0o644); err != nil {
		t.Fatal(err)
	}
	msg := previewLocal(t, newTestModel(t, dir, dir), dir, "four.png", 80, 20)
	if !msg.kept || msg.doc.kind != imageKind || !strings.Contains(strings.Join(msg.doc.lines, "\n"), "too long") {
		t.Fatalf("kept %v, %q, %v", msg.kept, msg.doc.lines, msg.err)
	}
}

// No picture without colour, with ASCII only, or with images = "none": the line alone.
func TestImageNone(t *testing.T) {
	for _, tt := range []struct {
		name string
		set  func(m *model)
	}{
		{"config", func(m *model) { m.cfg.Preview.Images = "none" }},
		{"mono", func(m *model) { m.cfg.Theme.Name = monoTheme; m.restyle() }},
		{"ascii", func(m *model) { m.env.asciiOnly = true }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := goldenModel(t, 80, 24, fixtureImage(t), "/home/user/pics", "/home/user/other")
			tt.set(&m)
			m = send(t, cursorTo(t, m, "four.png"), press(tea.KeyF3))
			if s := frame(m); strings.Contains(s, "▀") || !strings.Contains(s, "Image, 4×4, PNG") {
				t.Fatalf("viewer:\n%s", s)
			}
			m = send(t, send(t, m, press(tea.KeyEscape)), ctrlQ)
			if s := panelText(m); strings.Contains(s, "▀") || !strings.Contains(s, "Image, 4×4, PNG") {
				t.Fatalf("quick view:\n%s", s)
			}
		})
	}
}

// A picture is made for its box: quick view and the viewer read it again for a new size,
// a new height too.
func TestImageFollowsTheSize(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureImage(t), "/home/user/pics", "/home/user/other")
	m = send(t, cursorTo(t, m, "four.png"), ctrlQ)
	rows := func(s string) int { return strings.Count(s, "▀") }
	before := rows(panelText(m))
	if !m.panel.sized || before == 0 {
		t.Fatalf("sized %v, %d blocks", m.panel.sized, before)
	}
	seq := m.panel.seq
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 12})
	if after := rows(panelText(m)); m.panel.seq == seq || after >= before {
		t.Fatalf("quick view not drawn again: %d → %d blocks", before, after)
	}
	m = send(t, send(t, m, ctrlQ), press(tea.KeyF3))
	before = rows(frame(m))
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 30})
	if after := rows(frame(m)); after <= before {
		t.Fatalf("viewer not drawn again for a taller box: %d → %d blocks\n%s", before, after, frame(m))
	}
}

func TestPreviewConfigImages(t *testing.T) {
	for _, v := range []string{"", "auto", "halfblocks", "none"} {
		if err := (previewConfig{Images: v}).check(); err != nil {
			t.Errorf("%q: %v", v, err)
		}
	}
	if err := (previewConfig{Images: "sixel"}).check(); err == nil || !strings.Contains(err.Error(), "preview.images") {
		t.Errorf("sixel: %v", err)
	}
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("[preview]\nimages = \"kitty\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadConfig(path); err == nil {
		t.Error("an unknown value was taken")
	}
}

// writeImage writes data to dir/name.
func writeImage(t *testing.T, dir, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// fixtureImageFile is the content of testdata/images/name.
func fixtureImageFile(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "images", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// solid is a w×h picture of one colour.
func solid(w, h int, c color.Color) *image.NRGBA {
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.Set(x, y, c)
		}
	}
	return img
}

// Every format draws: a GIF its first frame, BMP, TIFF, WebP, a CMYK JPEG. A WebP whose
// frame is not its canvas, and an animated one, are told, not drawn.
func TestImageFormats(t *testing.T) {
	dir := t.TempDir()
	red, blue := color.RGBA{255, 0, 0, 255}, color.RGBA{0, 0, 255, 255}
	pal := color.Palette{red, blue}
	frame := func(c uint8) *image.Paletted {
		f := image.NewPaletted(image.Rect(0, 0, 4, 4), pal)
		for i := range f.Pix {
			f.Pix[i] = c
		}
		return f
	}
	var g bytes.Buffer
	if err := gif.EncodeAll(&g, &gif.GIF{Image: []*image.Paletted{frame(0), frame(1)}, Delay: []int{10, 10}}); err != nil {
		t.Fatal(err)
	}
	writeImage(t, dir, "anim.gif", g.Bytes())
	var b bytes.Buffer
	if err := bmp.Encode(&b, solid(4, 4, blue)); err != nil {
		t.Fatal(err)
	}
	writeImage(t, dir, "pic.bmp", b.Bytes())
	b.Reset()
	if err := tiff.Encode(&b, solid(4, 4, blue), nil); err != nil {
		t.Fatal(err)
	}
	writeImage(t, dir, "pic.tiff", b.Bytes())
	webp := fixtureImageFile(t, "gopher-doc.1bpp.lossless.webp")
	writeImage(t, dir, "gopher.webp", webp)
	writeImage(t, dir, "cmyk.jpeg", fixtureImageFile(t, "video-001.cmyk.jpeg"))
	// The gopher's VP8L frame under a VP8X header that declares a 1×1 canvas.
	vp8x := []byte("VP8X\x0a\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00\x00")
	body := append(append([]byte("WEBP"), vp8x...), webp[12:]...)
	canvas := binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body)))
	writeImage(t, dir, "canvas.webp", append(canvas, body...))
	animated := []byte("RIFF\x16\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x02\x00\x00\x00\x03\x00\x00\x03\x00\x00")
	writeImage(t, dir, "anim.webp", animated)

	m := newTestModel(t, dir, dir)
	for name, want := range map[string]string{
		"anim.gif":    "Image, 4×4, GIF",
		"pic.bmp":     "Image, 4×4, BMP",
		"pic.tiff":    "Image, 4×4, TIFF",
		"gopher.webp": "Image, 75×100, WEBP",
		"cmyk.jpeg":   "Image, 150×103, JPEG",
	} {
		msg := previewLocal(t, m, dir, name, 20, 11)
		if msg.err != nil || msg.doc.image == nil || strings.Join(msg.doc.lines, "\n") != want+", "+formatBytes(listLocal(t, dir)[name].Size) {
			t.Errorf("%s: kind %s, image %v, %q, %v", name, msg.doc.kind, msg.doc.image != nil, msg.doc.lines, msg.err)
		}
	}
	msg := previewLocal(t, m, dir, "anim.gif", 20, 11)
	if got := msg.doc.image.(halfBlockImage).px.RGBAAt(0, 0); got != red {
		t.Errorf("a GIF shows %v, not its first frame", got)
	}
	for name, want := range map[string]string{"canvas.webp": "Could not decode it", "anim.webp": "Animated WebP: not shown"} {
		msg := previewLocal(t, m, dir, name, 20, 11)
		if msg.doc.kind != imageKind || msg.doc.image != nil || !strings.Contains(strings.Join(msg.doc.lines, "\n"), want) {
			t.Errorf("%s: kind %s, %q, %v", name, msg.doc.kind, msg.doc.lines, msg.err)
		}
	}
}

// stubImage replaces the decoder or the scaler until the test ends.
func stubImage[F any](t *testing.T, v *F, f F) {
	saved := *v
	t.Cleanup(func() { *v = saved })
	*v = f
}

// A decoder that panics is a failure told in the document, not the end of Twin.
func TestImageDecoderPanic(t *testing.T) {
	dir := t.TempDir()
	writeImage(t, dir, "four.png", tinyPNG(t))
	stubImage(t, &decodeImage, func(io.Reader) (image.Image, string, error) { panic("index out of range") })
	msg := previewLocal(t, newTestModel(t, dir, dir), dir, "four.png", 20, 10)
	if msg.doc.image != nil || !strings.Contains(strings.Join(msg.doc.lines, "\n"), "decoder failed: index out of range") {
		t.Fatalf("%q, %v", msg.doc.lines, msg.err)
	}
	stubImage(t, &scaleImage, func(image.Image, int, int, color.Color) *image.RGBA { panic("scaler") })
	stubImage(t, &decodeImage, image.Decode)
	msg = previewLocal(t, newTestModel(t, dir, dir), dir, "four.png", 20, 10)
	if msg.doc.image != nil || !strings.Contains(strings.Join(msg.doc.lines, "\n"), "Could not scale it: decoder failed: scaler") {
		t.Fatalf("%q, %v", msg.doc.lines, msg.err)
	}
}

// Cancelled while it decodes: nothing to show and nothing cached.
func TestImageCancelledMidDecode(t *testing.T) {
	dir := t.TempDir()
	writeImage(t, dir, "four.png", tinyPNG(t))
	m := newTestModel(t, dir, dir)
	r := newPreviewRunner()
	stubImage(t, &decodeImage, func(rd io.Reader) (image.Image, string, error) {
		r.cancel(slotPanel)
		return image.Decode(rd)
	})
	st := m.styles
	req := m.folderOptions(m.activePane(), previewRequest{source: localFS{}, file: listLocal(t, dir)["four.png"], width: 20, height: 10, styles: &st})
	msg := r.start(slotPanel, 1, req)().(previewDoneMsg)
	if !errors.Is(msg.err, context.Canceled) || msg.doc.image != nil {
		t.Fatalf("image %v, %v", msg.doc.image != nil, msg.err)
	}
	if _, ok := r.lookup(req); ok {
		t.Fatal("a cancelled picture was cached")
	}
}

// Scaling counts in the time budget too.
func TestImageScaleBudget(t *testing.T) {
	stubImage(t, &imageBudget, 50*time.Millisecond)
	stubImage(t, &scaleImage, func(img image.Image, w, h int, bg color.Color) *image.RGBA {
		time.Sleep(100 * time.Millisecond)
		return fitImage(img, w, h, bg)
	})
	dir := t.TempDir()
	writeImage(t, dir, "four.png", tinyPNG(t))
	msg := previewLocal(t, newTestModel(t, dir, dir), dir, "four.png", 20, 10)
	if !msg.kept || !errors.Is(msg.err, errImageSlow) || msg.doc.image != nil {
		t.Fatalf("kept %v, image %v, %q, %v", msg.kept, msg.doc.image != nil, msg.doc.lines, msg.err)
	}
}

// The cache counts a picture's pixels, so its limit holds for pictures.
func TestImageCostReachesTheCache(t *testing.T) {
	dir := t.TempDir()
	writeImage(t, dir, "four.png", tinyPNG(t))
	m := newTestModel(t, dir, dir)
	st := m.styles
	req := m.folderOptions(m.activePane(), previewRequest{source: localFS{}, file: listLocal(t, dir)["four.png"], width: 100, height: 51, styles: &st})
	r := newPreviewRunner()
	msg := r.start(slotPanel, 1, req)().(previewDoneMsg)
	pix := int64(len(msg.doc.image.(halfBlockImage).px.Pix)) // 100×100 pixels, 4 bytes each
	if pix != 100*100*4 || docCost(msg.doc) < pix || r.cache.bytes < pix {
		t.Fatalf("pixels %d, cost %d, cache %d", pix, docCost(msg.doc), r.cache.bytes)
	}
	saved := previewCacheLimit
	t.Cleanup(func() { previewCacheLimit = saved })
	previewCacheLimit = pix / 2
	r = newPreviewRunner()
	r.start(slotPanel, 1, req)()
	if _, ok := r.lookup(req); ok {
		t.Fatal("a picture larger than the cache was kept")
	}
}

// Transparent parts and an odd last row's lower half take the terminal's background, once
// it has said it.
func TestImageTerminalBackground(t *testing.T) {
	dir := t.TempDir()
	img := solid(4, 3, color.NRGBA{0, 0, 255, 255})
	img.SetNRGBA(0, 0, color.NRGBA{})
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	writeImage(t, dir, "odd.png", b.Bytes())
	m := newTestModel(t, dir, dir)
	m = send(t, m, tea.BackgroundColorMsg{Color: color.RGBA{1, 2, 3, 255}})
	msg := previewLocal(t, m, dir, "odd.png", 4, 3) // 4×3 pixels: two rows, the second half empty
	lines := imageLines(msg.doc.lines, msg.doc.image, 4, 3)
	if len(lines) != 3 || !strings.HasPrefix(lines[1], "\x1b[38;2;1;2;3m") || !strings.Contains(lines[2], "\x1b[48;2;1;2;3m") {
		t.Fatalf("%q", lines)
	}
	m = send(t, m, tea.BackgroundColorMsg{Color: color.RGBA{250, 250, 250, 255}}) // A light one: another theme
	if got := rgbOf(m.styles.imageBg); got != [3]byte{250, 250, 250} {
		t.Fatalf("background %v", got)
	}
}

// The viewer asks again for a picture when the terminal was resized while it was read.
func TestImageViewerResizedWhileReading(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureImage(t), "/home/user/pics", "/home/user/other")
	m = cursorTo(t, m, "four.png")
	_, before := previewArea(&m)
	next, cmd := m.Update(press(tea.KeyF3)) // Its read not run yet
	m = send(t, next.(model), tea.WindowSizeMsg{Width: 80, Height: 30})
	m = send(t, m, cmd())
	p := top(m).(previewModal)
	w, h := previewArea(&m)
	if !p.picture || p.docWidth != w || p.docHeight != h || h == before {
		t.Fatalf("picture %v, made for %d×%d, the box is %d×%d", p.picture, p.docWidth, p.docHeight, w, h)
	}
}
