package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	_ "image/gif" // Registers its decoder with image
	_ "image/jpeg"
	_ "image/png"
	"io"
	"strconv"
	"strings"
	"time"

	_ "golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	_ "golang.org/x/image/tiff"
	_ "golang.org/x/image/webp"
)

// Pictures (5.6): PNG, JPEG, GIF (its first frame), WebP, BMP and TIFF, told by their content
// (registerMIMEs), drawn in half blocks: each cell a '▀' whose foreground is the upper pixel
// and whose background the lower one, so a cell is two square pixels of a terminal whose
// cells are about twice as tall as wide.
//
// Rules:
//
//   - The document is a line on the picture ("Image, 640×480, PNG, 12.5 KB") and the picture
//     (previewDoc.image), which the consumer draws under it in its text area (imageLines):
//     scaled to fit, its shape kept, centred. A document is made for the text area's size
//     (bySize): a new size reads it again.
//   - The colours are 24-bit SGR; Bubble Tea's renderer brings them down to what the
//     terminal has (256 or 16 colours). A terminal without colour, one with ASCII only, and
//     [preview] images = "none" get the line alone (previewOptions.noImage), and the file is
//     read only as far as its size needs.
//   - On a terminal with the Kitty graphics protocol (previewOptions.graphics), the picture
//     is a *kittyImage, sent to the terminal and drawn as placeholders, its half blocks kept
//     for a box too small for it: see preview_kitty.go.
//   - Transparent parts, and the lower half of an odd last row, are drawn over the
//     terminal's background as it reported it, else the theme's (styles.imageBg).
//   - Decompression bombs: the size the header declares is read first (image.DecodeConfig),
//     from the head and again from the whole file, and a picture of more than
//     imageMaxPixels, or a file of more than imageMaxBytes, is refused with a line saying
//     so, as is one whose decoding would hold more than imageMaxDecoded (bytesPerPixel),
//     before it is decoded. A decoder's panic is caught (guarded) and told as a failure. The file is read through req.open (so it is checked to be the
//     one listed), decoding stops once the request is cancelled or imageBudget is over, and a
//     file that does not decode gets a line on why, never a panic.

// imageKind is the kind of a picture.
const imageKind previewKind = "image"

const (
	imageMaxPixels = 40_000_000 // The most pixels a picture may declare
	imageMaxBytes  = 64 << 20   // The largest file decoded
	// imageMaxDecoded is the most memory a decoded picture may take, as its colour model
	// says (bytesPerPixel): a 16-bit PNG holds 8 bytes a pixel.
	imageMaxDecoded = 256 << 20
	// imageHeaderLines is how many lines the document has above the picture.
	imageHeaderLines = 1
)

// imageBudget is how long a picture may take to read, decode and scale. Tests lower it.
var imageBudget = 5 * time.Second

// errImageSlow is the error of a picture that took longer than imageBudget.
var errImageSlow = errors.New("took too long to decode")

func init() {
	registerPreviewer(imageKind, imagePreviewer{})
	registerMIMEs(imageKind, "image/png", "image/jpeg", "image/gif", "image/webp", "image/bmp", "image/tiff")
}

// imagePreviewer makes the documents of pictures.
type imagePreviewer struct{}

func (imagePreviewer) traits() previewTraits { return previewTraits{bySize: true, wholeFile: true} }

func (imagePreviewer) preview(req previewRequest) (previewStage, error) {
	ctx, cancel := context.WithTimeout(req.ctx, imageBudget)
	defer cancel()
	req.ctx = ctx // So req.open's reads stop with it
	info := imageInfo{size: max(req.file.Size, int64(len(req.head)))}
	if animatedWebP(req.head) {
		info.format = "WEBP"
		return info.note("Animated WebP: not shown"), nil
	}
	cfg, format, cfgErr := decodeConfig(req.head)
	if cfgErr == nil {
		info.setConfig(cfg, format)
		if refused := info.refusal(); refused != "" {
			return info.note(refused), nil
		}
	}
	if !req.more && cfgErr != nil {
		return info.note("Could not read it: " + cfgErr.Error()), nil
	}
	if req.opts.noImage && cfgErr == nil {
		return info.note(""), nil
	}
	data := req.head
	if req.more {
		if info.size > imageMaxBytes {
			return info.note(info.refusal()), nil
		}
		var err error
		if data, err = readImage(req); err != nil {
			return imageFailed(ctx, info, "Could not read it", err)
		}
		info.size = int64(len(data))
		if cfg, format, cfgErr = decodeConfig(data); cfgErr != nil {
			return info.note("Could not read it: " + cfgErr.Error()), nil
		}
		info.setConfig(cfg, format)
		if refused := info.refusal(); refused != "" {
			return info.note(refused), nil
		}
		if req.opts.noImage {
			return info.note(""), nil
		}
	}
	var img image.Image
	err := guarded(func() (err error) {
		img, _, err = decodeImage(ctxReader{ctx: ctx, r: bytes.NewReader(data)})
		return err
	})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return imageFailed(ctx, info, "Could not decode it", err)
	}
	bg := imageBackground(req.styles)
	var px *image.RGBA
	err = guarded(func() error {
		px = scaleImage(img, req.width, 2*max(req.height-imageHeaderLines, 0), bg)
		return nil
	})
	if err == nil {
		err = ctx.Err()
	}
	if err != nil {
		return imageFailed(ctx, info, "Could not scale it", err)
	}
	stage := info.note("")
	hb := halfBlockImage{px: px, bg: rgbOf(bg)}
	stage.doc.image = hb
	if g := req.opts.graphics; g.kitty && px != nil {
		var k *kittyImage
		err = guarded(func() (err error) {
			k, err = newKittyImage(ctx, img, hb, req.width, max(req.height-imageHeaderLines, 0), g, bg)
			return err
		})
		if err == nil {
			err = ctx.Err()
		}
		if err != nil {
			return imageFailed(ctx, info, "Could not encode it", err)
		}
		if k != nil {
			stage.doc.image = k
		}
	}
	return stage, nil
}

// The decoding and the scaling, variables so that tests can make them fail, panic or take
// long.
var (
	decodeImage = image.Decode
	scaleImage  = fitImage
)

// decodeConfig is the picture's declared size and colour model, from data.
func decodeConfig(data []byte) (cfg image.Config, format string, err error) {
	err = guarded(func() (err error) {
		cfg, format, err = image.DecodeConfig(bytes.NewReader(data))
		return err
	})
	return cfg, format, err
}

// guarded runs f, turning a panic in it (a decoder's bug on a hostile file) into an error,
// since a panic in a command would end Twin.
func guarded(f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("decoder failed: %v", r)
		}
	}()
	return f()
}

// animatedWebP reports whether head is an animated WebP: a VP8X chunk first with its
// animation flag. x/image decodes none.
func animatedWebP(head []byte) bool {
	return len(head) > 20 && string(head[:4]) == "RIFF" && string(head[8:16]) == "WEBPVP8X" && head[20]&2 != 0
}

// imageBackground is what a picture's transparent parts are drawn over: styles.imageBg, or
// black.
func imageBackground(st *styles) color.Color {
	if st != nil && st.imageBg != nil {
		return st.imageBg
	}
	return color.Black
}

// rgbOf is c without its alpha.
func rgbOf(c color.Color) [3]byte {
	r, g, b, _ := c.RGBA()
	return [3]byte{byte(r >> 8), byte(g >> 8), byte(b >> 8)}
}

// readImage reads req's whole file, at most imageMaxBytes; a longer one is an error.
func readImage(req previewRequest) ([]byte, error) {
	rc, err := req.open()
	if err != nil {
		return nil, err
	}
	defer rc.Close()
	data, err := io.ReadAll(io.LimitReader(rc, imageMaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > imageMaxBytes {
		return nil, fmt.Errorf("over %s", formatBytes(imageMaxBytes))
	}
	return data, nil
}

// imageFailed is what a failure to read or decode gives, under the time budget's context
// ctx: the request's cancellation as it is; a picture over its time budget, its line with
// the error (told, not cached); any other failure, its line on why, what failing to do.
func imageFailed(ctx context.Context, info imageInfo, what string, err error) (previewStage, error) {
	switch {
	case errors.Is(ctx.Err(), context.Canceled):
		return previewStage{}, context.Canceled
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return info.note("Not shown: it " + errImageSlow.Error()), errImageSlow
	}
	return info.note(what + ": " + err.Error()), nil
}

// imageInfo is what the line on a picture says.
type imageInfo struct {
	format        string // "PNG"; empty when unknown
	width, height int    // As declared; 0 when unknown
	size          int64  // Of the file
	bytesPerPixel int    // What decoding holds per pixel (bytesPerPixel)
}

func (i *imageInfo) setConfig(cfg image.Config, format string) {
	i.width, i.height, i.format = cfg.Width, cfg.Height, strings.ToUpper(format)
	i.bytesPerPixel = bytesPerPixel(cfg.ColorModel)
}

// refusal is why the picture is not decoded, or "".
func (i imageInfo) refusal() string {
	switch {
	case i.size > imageMaxBytes:
		return fmt.Sprintf("Too large to preview: over %s", formatBytes(imageMaxBytes))
	case i.width <= 0 || i.height <= 0:
		return "Not shown: it declares no pixels"
	case int64(i.width)*int64(i.height) > imageMaxPixels:
		return fmt.Sprintf("Too large to preview: over %d megapixels", imageMaxPixels/1_000_000)
	case int64(i.width)*int64(i.height)*int64(i.bytesPerPixel) > imageMaxDecoded:
		return fmt.Sprintf("Too large to preview: over %s to decode", formatBytes(imageMaxDecoded))
	}
	return ""
}

// bytesPerPixel is about how many bytes a decoder holds per pixel of a picture of model m:
// what its image type stores, rounded up (a JPEG's chroma is taken as full size).
func bytesPerPixel(m color.Model) int {
	if _, ok := m.(color.Palette); ok {
		return 1
	}
	switch m {
	case color.RGBA64Model, color.NRGBA64Model:
		return 8
	case color.Gray16Model, color.Alpha16Model:
		return 2
	case color.GrayModel, color.AlphaModel:
		return 1
	case color.YCbCrModel:
		return 3
	case color.NYCbCrAModel:
		return 4
	}
	return 4 // RGBA, NRGBA, CMYK, and any other
}

// header is the line on the picture: "Image, 640×480, PNG, 12.5 KB".
func (i imageInfo) header() string {
	parts := []string{"Image"}
	if i.width > 0 || i.height > 0 {
		parts = append(parts, fmt.Sprintf("%d×%d", i.width, i.height))
	}
	if i.format != "" {
		parts = append(parts, i.format)
	}
	return strings.Join(append(parts, formatBytes(i.size)), ", ")
}

// note is the document of the picture with no image: its line, and why under it, if a why
// is given.
func (i imageInfo) note(why string) previewStage {
	lines := []string{safeText(i.header())}
	if why != "" {
		lines = append(lines, safeText(why))
	}
	return previewStage{doc: previewDoc{kind: imageKind, lines: lines}}
}

// fitSize is the size of a w×h picture scaled to fit a box of bw×bh pixels, its shape kept:
// at least 1×1, unless the box is empty.
func fitSize(w, h, bw, bh int) (int, int) {
	if w <= 0 || h <= 0 || bw <= 0 || bh <= 0 {
		return 0, 0
	}
	if w*bh <= h*bw { // Its height fills the box
		return min(max((w*bh+h/2)/h, 1), bw), bh
	}
	return bw, min(max((h*bw+w/2)/w, 1), bh)
}

// fitImage is img scaled to fit a box of bw×bh pixels, its shape kept, over bg: nil for an
// empty box. A picture far larger than the box is first brought down to 4 times its size
// with a cheap filter, so that the good one (Catmull-Rom) works on few pixels; one smaller
// than the box is enlarged without smoothing, as its pixels are.
func fitImage(img image.Image, bw, bh int, bg color.Color) *image.RGBA {
	sb := img.Bounds()
	w, h := fitSize(sb.Dx(), sb.Dy(), bw, bh)
	if w == 0 {
		return nil
	}
	src := img
	if sb.Dx() > 4*w || sb.Dy() > 4*h {
		mid := image.NewRGBA(image.Rect(0, 0, min(sb.Dx(), 4*w), min(sb.Dy(), 4*h)))
		draw.ApproxBiLinear.Scale(mid, mid.Bounds(), img, sb, draw.Src, nil)
		src = mid
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(bg), image.Point{}, draw.Src)
	var scaler draw.Scaler = draw.CatmullRom
	if w >= src.Bounds().Dx() {
		scaler = draw.NearestNeighbor
	}
	scaler.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)
	return dst
}

// halfBlockImage is a picture scaled for the box it was asked for, opaque. Its pixels never
// change once made, so it is safe to share between the cache and the views.
type halfBlockImage struct {
	px *image.RGBA // Nil when the box was empty
	bg [3]byte     // What it was drawn over: the lower half of an odd last row
}

// cost is about how many bytes the picture holds, for the preview cache.
func (im halfBlockImage) cost() int64 {
	if im.px == nil {
		return 0
	}
	return int64(len(im.px.Pix))
}

// halfBlocks draws the picture in half blocks in a box of width×height cells: as it was
// made, or scaled again (without smoothing) for another box; centred, with no padding
// right of it. Each line is SGR and '▀' only and leaves its colours on: pass it through
// sgrLines.
func (im halfBlockImage) halfBlocks(width, height int) []string {
	px := im.px
	if px == nil || width <= 0 || height <= 0 {
		return nil
	}
	w, h := fitSize(px.Rect.Dx(), px.Rect.Dy(), width, 2*height)
	if w != px.Rect.Dx() || h != px.Rect.Dy() {
		scaled := image.NewRGBA(image.Rect(0, 0, w, h))
		draw.NearestNeighbor.Scale(scaled, scaled.Bounds(), px, px.Rect, draw.Src, nil)
		px = scaled
	}
	rows := (h + 1) / 2
	lines := make([]string, (height-rows)/2, (height-rows)/2+rows)
	pad := strings.Repeat(" ", (width-w)/2)
	var b []byte
	for y := 0; y < h; y += 2 {
		b = append(b[:0], pad...)
		var fg, bg [3]byte
		first := true
		for x := range w {
			top := rgbAt(px, x, y)
			if first || top != fg {
				b = appendSGRColor(b, 38, top)
				fg = top
			}
			if y+1 < h {
				if low := rgbAt(px, x, y+1); first || low != bg {
					b = appendSGRColor(b, 48, low)
					bg = low
				}
			} else if first || bg != im.bg { // An odd last row: its lower half is the background
				b = appendSGRColor(b, 48, im.bg)
				bg = im.bg
			}
			first = false
			b = append(b, "▀"...)
		}
		lines = append(lines, string(b))
	}
	return lines
}

// payload is nil: the half blocks are all there is (see kittyImage for the Kitty protocol).
func (halfBlockImage) payload() (string, []byte) { return "png", nil }

// rgbAt is the colour of the pixel at x, y of an opaque px.
func rgbAt(px *image.RGBA, x, y int) [3]byte {
	i := px.PixOffset(px.Rect.Min.X+x, px.Rect.Min.Y+y)
	return [3]byte{px.Pix[i], px.Pix[i+1], px.Pix[i+2]}
}

// appendSGRColor appends the SGR that sets the 24-bit foreground (38) or background (48).
func appendSGRColor(b []byte, which int, c [3]byte) []byte {
	b = append(b, "\x1b["...)
	b = strconv.AppendInt(b, int64(which), 10)
	b = append(b, ";2"...)
	for _, v := range c {
		b = append(b, ';')
		b = strconv.AppendInt(b, int64(v), 10)
	}
	return append(b, 'm')
}

// imageLines are lines, a document's, with its picture, if it has one, drawn under them in
// the rest of a text area of width×height cells: as Kitty placeholders when it is a
// *kittyImage whose grid fits and g, the terminal now, can draw it (placed is then the
// picture, which syncImages sends), else in half blocks made safe (sgrLines). lines is
// never changed: a cached document's lines are shared.
func imageLines(lines []string, img previewImage, g graphicsSpec, width, height int) (out []string, placed *kittyImage) {
	if img == nil {
		return lines, nil
	}
	out = append([]string(nil), lines...)
	rest := max(height-len(lines), 0)
	if k, ok := img.(*kittyImage); ok && g.placeable(k) {
		if grid, ok := k.placeholders(width, rest); ok {
			return append(out, grid...), k
		}
	}
	return append(out, sgrLines(img.halfBlocks(width, rest))...), nil
}

// imagesOn reports whether pictures are drawn: [preview] images is not "none", and the
// terminal has colour and more than ASCII.
func (m *model) imagesOn() bool {
	return m.cfg.Preview.Images != "none" && !m.styles.plain && !m.env.asciiOnly
}
