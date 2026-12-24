package twin

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"math"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"
	"golang.org/x/sys/unix"
)

// Pictures through the Kitty graphics protocol (5.7), on kitty and Ghostty: the picture is
// sent to the terminal once, as a virtual placement, and the view draws it as text, a grid
// of Unicode placeholders (U+10EEEE), each with its row and column as combining marks
// (kitty.Diacritic) and the image's id in its foreground colour. Bubble Tea's renderer
// moves, cuts and clears those cells like any other text, so a dialog over the picture, a
// scroll or a resize need nothing of their own.
//
// Rules:
//
//   - Which terminals: terminalEnv.kitty (TERM=xterm-kitty or xterm-ghostty, KITTY_WINDOW_ID,
//     TERM_PROGRAM=ghostty) with [preview] images = "auto", or any with images = "kitty".
//     Only with true colour (an unknown profile counts) or 256 colours: the renderer brings
//     a 24-bit colour down to what the terminal has, which would change the id, and on 16
//     colours there is no id to give. WezTerm and Konsole get half blocks. Under tmux
//     (terminalEnv.tmux) every sequence goes through tmux's passthrough, which needs
//     `set -g allow-passthrough on`. Forcing "kitty" on a terminal or multiplexer that does
//     not know the protocol (screen, or tmux without TMUX in the environment) can show the
//     picture's base64 as text or in the title: that is what the setting asks for.
//   - Ids: on true colour, 1 to 2^24-1, all in the colour. On 256 colours the low byte is
//     the colour (16 to 255: the 16 below are the palette's, which the renderer may write as
//     short codes) and the high byte a third diacritic, so ids have 16 bits there too. They
//     count on from a random start (kittyNextID), so two Twins in one terminal hardly meet;
//     an id that is already placed with another picture (pictureLines) is drawn in half
//     blocks instead, so one id never shows two pictures.
//   - The document (preview_image.go) holds a *kittyImage, made in the command: the escape
//     that sends it (base64 PNG in chunks, wrapped for tmux when the request was), so that
//     Update only copies bytes; its grid in cells; its id; and its half blocks, drawn when
//     the box it gets is smaller than the grid or the colours changed under it. The PNG is
//     Twin's own encoding of the decoded picture, scaled to the pixels of its box (the cell
//     size from TIOCGWINSZ, cellSizeMsg; else 10×20) but never enlarged and at most
//     kittyMaxPixels, so the terminal never decodes the file's own bytes. A Session's host
//     may ask for more pixels, for a longest side and for a PNG that is not compressed
//     (graphicsSpec.maxPixels, maxSide and uncompressed, from SessionOptions.PicturePixels,
//     PictureSide and PictureUncompressed): a window that draws the picture at its own
//     pixels, in this process, where compressing 8 megapixels costs half a second and the
//     bytes cost nothing. twin-fm has none of them, and writes what it always wrote.
//   - The view draws placeholders only where pictureLines placed a *kittyImage (the
//     viewers' and quick view's placed field). Sending is state: syncImages, after every
//     message, compares what is placed with m.kitty.sent and queues the deletion of what is
//     no longer placed (a=d,d=I) and the sending of what is new (a=T,U=1, quiet). The queue
//     goes out as one tea.RawMsg at a time (kittyWrite): the next only once Update has seen
//     the last, which Bubble Tea hands to Update right after writing it, so deletions and
//     sends reach the terminal in the order they were decided. A picture taken from the
//     cache again is sent again. A program run in the terminal (programExitedMsg) makes
//     every image be deleted and sent again (stale). When the graphics change (a cell size,
//     a colour profile, the setting), open pictures are asked for again.
//   - main deletes what is sent, queued or under way when Twin ends (graphicsGoodbye). After
//     a crash (a panic recovered in Update leaves no model, so no goodbye) or a kill, the images stay in the
//     terminal until its own quota evicts them; they are not shown, as no placeholder names
//     them.
//   - The placeholder lines are made by Twin from numbers alone and do not go through
//     sgrOnly; nothing from a file reaches them. Text from files never draws a placeholder:
//     unsafeRune refuses U+10EEEE.

const (
	// kittyMaxPixels is the most pixels a picture is sent with: 1920×1080 fits.
	kittyMaxPixels = 1 << 21
	// kittyMaxCells is the most rows or columns of placeholders: the diacritics there are.
	kittyMaxCells = 297
	// The cell size assumed when the terminal does not say it, in pixels.
	kittyCellW, kittyCellH = 10, 20
	// kittyFirstIndexed is the lowest colour of an id on 256 colours; see the rules.
	kittyFirstIndexed = 16
)

// kittyNextID is the number the last id was made from; it starts at random.
var kittyNextID atomic.Uint32

func init() { kittyNextID.Store(rand.Uint32()) } //nolint:gosec // Not a secret: only unlikely to meet another Twin's

// newKittyID is a new image id: on 256 colours (indexed) a low byte of 16 to 255 and any
// high byte, nothing between; else 1 to 2^24-1.
func newKittyID(indexed bool) uint32 {
	n := kittyNextID.Add(1)
	if indexed {
		const colours = 256 - kittyFirstIndexed
		n %= colours * 256 // Each of the ids in turn
		return (n/colours)<<24 | (kittyFirstIndexed + n%colours)
	}
	return 1 + n%(1<<24-1)
}

// graphicsSpec is how pictures are sent to the terminal, part of the preview options (and
// so of the cache key): the zero value is half blocks.
type graphicsSpec struct {
	kitty   bool // Through the Kitty graphics protocol
	indexed bool // On 256 colours: see newKittyID
	tmux    bool // Through tmux's passthrough
	// The size of a cell in pixels, 0 when unknown
	cellW, cellH int
	// maxPixels is the most pixels a picture is sent with, 0 for kittyMaxPixels, and
	// maxSide its longest side in pixels, 0 for any; uncompressed sends a PNG that is not
	// compressed. A Session's host's: see the rules.
	maxPixels, maxSide int
	uncompressed       bool
}

// graphics is how pictures are sent to this terminal now; see the rules at the top.
func (m *model) graphics() graphicsSpec {
	if !m.imagesOn() {
		return graphicsSpec{}
	}
	switch m.cfg.Preview.Images {
	case "kitty":
	case "", "auto":
		if !m.env.kitty {
			return graphicsSpec{}
		}
	default:
		return graphicsSpec{}
	}
	g := graphicsSpec{kitty: true, tmux: m.env.tmux, cellW: m.kitty.cellW, cellH: m.kitty.cellH,
		maxPixels: m.env.picturePixels, maxSide: m.env.pictureSide, uncompressed: m.env.pictureUncompressed}
	switch m.profile {
	case colorprofile.TrueColor, colorprofile.Unknown:
	case colorprofile.ANSI256:
		g.indexed = true
	default:
		return graphicsSpec{}
	}
	return g
}

// kittyState is what the model knows of the pictures in the terminal. Its maps and slices
// are new at every change, as the model is copied.
type kittyState struct {
	sent  map[uint32]*kittyImage // The images the terminal holds, or will once the queue is written
	stale bool                   // The terminal may have lost them: delete and send all again
	// queue is what is to be written next, in order; writing says a kittyWrite is on its
	// way, and the next waits for it. queued and flying are the ids whose deletion is in
	// the queue and in the kittyWrite, for graphicsGoodbye.
	queue          [][]byte
	queued, flying []uint32
	writing        bool
	// cellW, cellH is the size of a cell in pixels, as the terminal said (cellSizeMsg); 0
	// when unknown.
	cellW, cellH int
}

// kittyImage is a picture to send through the Kitty graphics protocol, and its half blocks
// for a box too small for it. Shared between the cache and the views: never changed once made.
type kittyImage struct {
	halfBlockImage
	transmit   []byte // The escape that sends it and places it (kittyTransmit)
	cols, rows int    // Its grid of placeholders, in cells
	id         uint32
	indexed    bool // Made for 256 colours (newKittyID)
}

// payload is the escape that sends the picture: what the document holds of it.
func (k *kittyImage) payload() (string, []byte) { return "kitty", k.transmit }

// newKittyImage is img to send for a box of cols×rows cells, with hb the half blocks drawn
// in its place when it cannot be; nil for an empty box. Transparent parts are drawn over bg.
// It stops with ctx's error once ctx ends.
func newKittyImage(ctx context.Context, img image.Image, hb halfBlockImage, cols, rows int, g graphicsSpec, bg color.Color) (*kittyImage, error) {
	cw, ch := g.cellW, g.cellH
	if cw <= 0 || ch <= 0 {
		cw, ch = kittyCellW, kittyCellH
	}
	cols, rows = min(cols, kittyMaxCells), min(rows, kittyMaxCells)
	sb := img.Bounds()
	dw, dh := fitSize(sb.Dx(), sb.Dy(), cols*cw, rows*ch) // As it is shown
	if dw == 0 {
		return nil, nil
	}
	k := &kittyImage{halfBlockImage: hb, cols: min((dw+cw-1)/cw, cols), rows: min((dh+ch-1)/ch, rows),
		id: newKittyID(g.indexed), indexed: g.indexed}
	tw, th := sendSize(sb.Dx(), sb.Dy(), dw, dh, g.maxPixels, g.maxSide)
	px := fitImage(img, tw, th, bg)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	level := png.BestSpeed
	if g.uncompressed {
		level = png.NoCompression
	}
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: level}).Encode(&buf, px); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	k.transmit = kittyTransmit(k.id, k.cols, k.rows, buf.Bytes(), g.tmux)
	return k, nil
}

// sendSize is the size a w×h picture shown at dw×dh pixels is sent at: dw×dh, but not larger
// than it is (the terminal enlarges it), nor than maxPixels (kittyMaxPixels for 0), nor with
// a side over maxSide (any side for 0).
func sendSize(w, h, dw, dh, maxPixels, maxSide int) (int, int) {
	if dw > w || dh > h {
		dw, dh = w, h
	}
	if maxPixels <= 0 {
		maxPixels = kittyMaxPixels
	}
	if dw*dh > maxPixels {
		s := math.Sqrt(float64(maxPixels) / float64(dw*dh))
		dw, dh = max(int(float64(dw)*s), 1), max(int(float64(dh)*s), 1)
	}
	if side := max(dw, dh); maxSide > 0 && side > maxSide {
		dw, dh = max(dw*maxSide/side, 1), max(dh*maxSide/side, 1)
	}
	return dw, dh
}

// placeholders are the lines that draw k in a box of width×height cells, centred, with no
// padding right of it; false when its grid does not fit. Each cell is U+10EEEE with its row
// and its column as diacritics, and on 256 colours the id's high byte as a third; the
// line's colour is the rest of the id, ended at the end of the line.
func (k *kittyImage) placeholders(width, height int) ([]string, bool) {
	if k.cols <= 0 || k.rows <= 0 || k.cols > width || k.rows > height {
		return nil, false
	}
	lines := make([]string, (height-k.rows)/2, (height-k.rows)/2+k.rows)
	pad := strings.Repeat(" ", (width-k.cols)/2)
	fg := k.idColor()
	var b strings.Builder
	for r := range k.rows {
		b.Reset()
		b.WriteString(pad)
		b.WriteString(fg)
		for c := range k.cols {
			b.WriteRune(kitty.Placeholder)
			b.WriteRune(kitty.Diacritic(r))
			b.WriteRune(kitty.Diacritic(c))
			if k.indexed {
				b.WriteRune(kitty.Diacritic(int(k.id >> 24)))
			}
		}
		b.WriteString(sgrReset)
		lines = append(lines, b.String())
	}
	return lines, true
}

// idColor is the SGR that gives the placeholders k's id: its low byte as a 256-colour
// index, or its 24 bits.
func (k *kittyImage) idColor() string {
	if k.indexed {
		return "\x1b[38;5;" + strconv.Itoa(int(k.id&0xff)) + "m"
	}
	return string(appendSGRColor(nil, 38, [3]byte{byte(k.id >> 16), byte(k.id >> 8), byte(k.id)}))
}

// placeable reports whether k may be drawn as placeholders under g, the terminal now: the
// protocol is on and the ids are drawn the same way.
func (g graphicsSpec) placeable(k *kittyImage) bool {
	return g.kitty && g.indexed == k.indexed
}

// kittyTransmit is the escape that sends png as image id and makes its virtual placement of
// cols×rows cells: base64 in chunks of kitty.MaxChunkSize, no answer asked for; each chunk
// wrapped for tmux when tmux. DecodeGraphics (preview_kitty_decode.go) reads it and
// kittyDelete's back for a window, by writing them again: what either is given more of, it
// must learn to read.
func kittyTransmit(id uint32, cols, rows int, png []byte, tmux bool) []byte {
	data := make([]byte, base64.StdEncoding.EncodedLen(len(png)))
	base64.StdEncoding.Encode(data, png)
	first := (&kitty.Options{Action: kitty.TransmitAndPut, Format: kitty.PNG, ID: int(id), Quiet: 2,
		VirtualPlacement: true, Columns: cols, Rows: rows}).Options()
	var b bytes.Buffer
	// Room for all of it at once: the data, and each chunk's keys and ends (and tmux's).
	b.Grow(len(data) + (len(data)/kitty.MaxChunkSize+1)*32 + 64)
	for i := 0; i == 0 || i < len(data); i += kitty.MaxChunkSize {
		chunk := data[i:min(i+kitty.MaxChunkSize, len(data))]
		last := i+kitty.MaxChunkSize >= len(data)
		opts := []string{"q=2"}
		if i == 0 {
			opts = first
		}
		switch {
		case !last:
			opts = append(opts, "m=1")
		case i > 0:
			opts = append(opts, "m=0")
		}
		b.WriteString(wrapTmux(ansi.KittyGraphics(chunk, opts...), tmux))
	}
	return b.Bytes()
}

// kittyDelete is the escape that deletes image id and its data from the terminal.
func kittyDelete(id uint32, tmux bool) string {
	opts := (&kitty.Options{Action: kitty.Delete, Delete: kitty.DeleteID, DeleteResources: true, ID: int(id), Quiet: 2}).Options()
	return wrapTmux(ansi.KittyGraphics(nil, opts...), tmux)
}

// wrapTmux is seq through tmux's passthrough when tmux.
func wrapTmux(seq string, tmux bool) string {
	if tmux {
		return ansi.TmuxPassthrough(seq)
	}
	return seq
}

// placedImages are the pictures the view draws as placeholders, by id: the viewers' and
// quick view's. Of two different pictures with one id, which pictureLines never places,
// the first is taken.
func (m *model) placedImages() map[uint32]*kittyImage {
	var placed map[uint32]*kittyImage
	add := func(k *kittyImage) {
		if k == nil {
			return
		}
		if placed == nil {
			placed = map[uint32]*kittyImage{}
		}
		if _, taken := placed[k.id]; !taken {
			placed[k.id] = k
		}
	}
	for _, md := range m.modals {
		if p, ok := md.(previewModal); ok {
			add(p.placed)
		}
	}
	if m.panel.mode == panelQuick {
		add(m.panel.placed)
	}
	return placed
}

// pictureLines are imageLines for a consumer whose picture placed now is own: under the
// graphics now, but in half blocks when another picture placed has its id.
func (m *model) pictureLines(lines []string, img previewImage, own *kittyImage, width, height int) ([]string, *kittyImage) {
	g := m.graphics()
	if k, ok := img.(*kittyImage); ok {
		if other, taken := m.placedImages()[k.id]; taken && other != k && other != own {
			g = graphicsSpec{}
		}
	}
	return imageLines(lines, img, g, width, height)
}

// syncImages makes the terminal hold the pictures placed now, and only them: it queues the
// deletion of the others and the sending of the new ones, and writes the queue if nothing
// is on its way (flushImages). Not while quitting: graphicsGoodbye deletes what is sent then.
func (m *model) syncImages() tea.Cmd {
	if m.quitting {
		return nil
	}
	placed := m.placedImages()
	same := !m.kitty.stale && len(placed) == len(m.kitty.sent)
	for id, k := range placed {
		same = same && m.kitty.sent[id] == k
	}
	if same {
		return m.flushImages()
	}
	queue, queued := slices.Clip(m.kitty.queue), slices.Clip(m.kitty.queued)
	for id, k := range m.kitty.sent {
		if p, ok := placed[id]; m.kitty.stale || !ok || p != k {
			queue = append(queue, []byte(kittyDelete(id, m.env.tmux)))
			queued = append(queued, id)
		}
	}
	for id, k := range placed {
		if s, ok := m.kitty.sent[id]; m.kitty.stale || !ok || s != k {
			queue = append(queue, k.transmit)
		}
	}
	m.kitty.sent, m.kitty.stale, m.kitty.queue, m.kitty.queued = placed, false, queue, queued
	return m.flushImages()
}

// flushImages writes the queue as one kittyWrite, unless one is on its way: see the rules.
func (m *model) flushImages() tea.Cmd {
	if m.kitty.writing || len(m.kitty.queue) == 0 {
		return nil
	}
	w := kittyWrite{chunks: m.kitty.queue}
	m.kitty.flying, m.kitty.queue, m.kitty.queued, m.kitty.writing = m.kitty.queued, nil, nil, true
	return func() tea.Msg { return tea.RawMsg{Msg: w} }
}

// kittyWrite is escapes of the Kitty protocol for the terminal, in a tea.RawMsg: Bubble Tea
// writes it (String) and then hands the message to Update, which calls written.
type kittyWrite struct{ chunks [][]byte }

func (w kittyWrite) String() string { return string(bytes.Join(w.chunks, nil)) }

// written takes the news that the last kittyWrite went out: the next may.
func (m *model) written() {
	m.kitty.writing, m.kitty.flying = false, nil
}

// resendImages marks every picture the terminal holds to be deleted and sent again: a
// program run in the terminal may have cleared them.
func (m *model) resendImages() {
	m.kitty.stale = len(m.kitty.sent) > 0
}

// graphicsGoodbye is what main writes when Twin ends: the deletion of every picture sent,
// or whose deletion is queued or on its way (deleting twice does no harm).
func (m model) graphicsGoodbye() string {
	ids := slices.Concat(m.kitty.queued, m.kitty.flying)
	for id := range m.kitty.sent {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	var b strings.Builder
	for _, id := range slices.Compact(ids) {
		b.WriteString(kittyDelete(id, m.env.tmux))
	}
	return b.String()
}

// readCellSize is the size of a cell of the terminal on stdout in pixels, from TIOCGWINSZ;
// 0, 0 when it does not say. A variable for tests.
var readCellSize = func() (int, int) {
	ws, err := unix.IoctlGetWinsize(int(os.Stdout.Fd()), unix.TIOCGWINSZ)
	if err != nil || ws.Col == 0 || ws.Row == 0 {
		return 0, 0
	}
	return int(ws.Xpixel) / int(ws.Col), int(ws.Ypixel) / int(ws.Row)
}

// cellSizeCmd asks for the cell size when pictures may go through the Kitty protocol; nil
// otherwise.
func (m *model) cellSizeCmd() tea.Cmd {
	if !m.env.kitty && m.cfg.Preview.Images != "kitty" {
		return nil
	}
	host := activeHost.Load() // In a Session (session.go), its host says: Twin's stdout is not the window
	return func() tea.Msg {
		w, h := cellSizeOf(host)
		return cellSizeMsg{width: w, height: h}
	}
}

// cellSizeMsg is the size of a cell in pixels, 0 when unknown. A change asks for the
// pictures shown again (see Update).
type cellSizeMsg struct{ width, height int }

func (msg cellSizeMsg) apply(m *model) tea.Cmd {
	m.kitty.cellW, m.kitty.cellH = msg.width, msg.height
	return nil
}
