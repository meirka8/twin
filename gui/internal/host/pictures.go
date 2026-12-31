package host

import (
	"bytes"
	"errors"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"runtime/debug"
	"strconv"
	"sync"
	"sync/atomic"

	"github.com/go-gui-org/go-gui/gui"

	"github.com/meirka8/twin/internal/twin"
)

// The rules of pictures:
//
//   - Twin draws a picture as it does in kitty: the frame has a grid of placeholder cells
//     that name an image and each cell's place in it (cellgrid.Cell.Placement), and the
//     pixels come once, apart, through the session's Graphics as the Kitty graphics
//     protocol's bytes. They are read with twin.DecodeGraphics, which sits beside what
//     writes them: nothing here knows the protocol. The cells say what is where, so a
//     dialog over half a picture, a scroll and a resize need nothing of their own
//     (render.go draws the cells).
//   - Twin is asked for more than a terminal gets (app.init: SessionOptions.PicturePixels,
//     PictureSide, PictureUncompressed): picturePixels, so that a picture filling a window
//     of 3840×2160 device pixels is sent pixel for pixel; no side over pictureSideMax,
//     which is all go-gui registers; and a PNG that is not compressed, since its bytes go
//     no further than this process and compressing 8 megapixels takes Twin half a second
//     and this window a quarter to undo.
//   - take, the session's Graphics, only queues the bytes: it runs on the session's
//     goroutine, which must not wait and must not die. One goroutine at a time reads the
//     queue, in order (work), so the pictures held are always what the writes read so
//     far say; it ends when the queue is empty. A panic of a decoder is that picture's
//     refusal, never the session's end, and a panic of anything else here loses what was
//     being read (crashed: after crashesMax of them within one busy spell pictures are
//     given up, which is said), never the lock: no call of go-gui's is made with it held
//     other than under a defer.
//   - The PNG is Twin's own encoding of pixels it decoded, never a file's bytes; it is
//     bounded all the same before it is decoded: its bytes, its header's size against
//     picturePixels and pictureSideMax. It is decoded here (image/png: go-gui's own
//     decoder takes 16 MiB of PNG at most, less than 8 megapixels not compressed are) and
//     its pixels go into go-gui's registry of images in memory (gui.UseImage), under a
//     name used once; go-gui uploads them as one texture when they are first drawn. That
//     registry lets go of what it used least when it is over its budget, which is set to
//     hold all that is held here and as much again as it had (registryBudget); should it
//     let go of a picture all the same, get registers it again, and the registry's
//     count of removals is part of the canvas's version, so the window draws again.
//   - A picture is drawn only where a placeholder cell names an image held: a cell whose
//     image has not come yet, was deleted or refused, is blank. An id names one picture
//     at a time: a new picture under it replaces the old one before it is decoded, so no
//     cell ever shows another picture.
//   - What is held is bounded (picturesMax, pictureBytesMax: the oldest go first) and so
//     are the bytes waiting (pendingBytesMax: what waited is dropped, the write that came
//     last is kept, being the picture on the screen now). When bytes are dropped, or a
//     write cannot be read, the writes no longer say what is held: everything is
//     forgotten, so pictures are blank rather than wrong. The first refusal is said
//     (refused: the app says it on stderr and in Twin's status bar).
//   - A picture is freed (gui.DropImage, after which the backend deletes its texture)
//     when Twin deletes it, which it does for all of them as the session closes, and all
//     that is left when the window's loop has ended (close).

const (
	// picturePixels is the most pixels Twin is asked to send a picture with, and
	// pictureSideMax the longest side: that of an image go-gui registers (its
	// maxMemImageDim). 3840×2160 is 8,294,400 pixels.
	picturePixels  = 1 << 23
	pictureSideMax = 4096
	// picturesMax is the most pictures held, and pictureBytesMax the most bytes of their
	// pixels: two of the largest, one being 4 bytes a pixel, 32 MiB. Twin shows two at
	// once (the viewer's and quick view's) and deletes one before it sends the next.
	picturesMax     = 8
	pictureBytesMax = 2 * 4 * picturePixels
	// pngBytesMax is the most bytes of a PNG that is decoded: more than 8-bit RGBA pixels
	// take when they are not compressed.
	pngBytesMax = 4*picturePixels + 1<<20
	// pendingBytesMax is the most bytes of the protocol waiting to be read: nearly four
	// of the largest pictures as Twin sends them, three bytes a pixel in base64.
	pendingBytesMax = 16 * picturePixels
	// crashesMax is how many times the reader may panic outside a picture's decoding
	// within one busy spell before pictures are given up.
	crashesMax = 3
	// registryBudget is the bytes go-gui's registry of images in memory is let hold: the
	// pictures held here, and its own 32 MiB for whatever else of go-gui's uses it.
	registryBudget = pictureBytesMax + 32<<20
)

// setRegistryBudget sets go-gui's budget, the process's, once.
var setRegistryBudget = sync.OnceFunc(func() { gui.SetMemImageBudget(registryBudget) })

// pictureSerial numbers the pictures registered in the process: go-gui's registry is the
// process's, and a name there is never used for other pixels.
var pictureSerial atomic.Uint64

// picture is a picture Twin sent, decoded: what its placeholder cells draw.
type picture struct {
	src        string // go-gui's name for its pixels, what a canvas draws
	key        string // The name they are registered under
	pix        []byte // The pixels, 4 bytes each: go-gui's now, never changed
	w, h       int    // Their size
	cols, rows int    // The grid of cells it is fitted into, its shape kept, centred
}

// String is the picture without its pixels, for a message.
func (pic picture) String() string {
	return fmt.Sprintf("%s (%d×%d pixels in %d×%d cells)", pic.key, pic.w, pic.h, pic.cols, pic.rows)
}

// pictures are the pictures Twin has sent and not deleted. take is the session's
// Graphics; get is the renderer's, on the window's thread.
type pictures struct {
	changed func()          // A picture came or went: the window is to draw again
	refused func(why error) // The first picture that is not drawn, and why
	gen     atomic.Uint64   // Grows with every change of what is held
	// parse reads a write, decode makes a picture of a command and bytesMax is the most
	// bytes of pixels held: twin.DecodeGraphics, decodePicture and pictureBytesMax, fields
	// for the tests.
	parse    func([]byte) ([]twin.GraphicsCommand, error)
	decode   func(twin.GraphicsCommand) (picture, error)
	bytesMax int

	mu      sync.Mutex
	pending [][]byte // The writes not read yet, in order
	waiting int      // Their bytes
	lost    bool     // Writes were dropped, before those of pending
	working bool     // A goroutine is reading the writes
	closed  bool
	held    map[uint32]picture
	order   []uint32 // The ids held, the oldest first
	bytes   int      // The bytes of the pixels held
	said    bool     // A refusal has been said
	crashes int      // Panics of the reader in this busy spell: 0 again when it has nothing left to read
	gaveUp  bool     // Pictures are given up, and that was said
}

func newPictures(changed func(), refused func(why error)) *pictures {
	setRegistryBudget()
	return &pictures{changed: changed, refused: refused, parse: twin.DecodeGraphics, decode: decodePicture, bytesMax: pictureBytesMax}
}

// take is the session's Graphics: b is the Kitty graphics protocol's bytes of one write,
// kept and read later, in order. It never waits for a picture to be decoded.
func (p *pictures) take(b []byte) {
	if len(b) == 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	if p.waiting+len(b) > pendingBytesMax {
		// What waited is lost. The write that came last is most likely the picture on
		// the screen now: it is kept, if it is no more than may wait by itself.
		p.pending, p.waiting, p.lost = nil, 0, true
	}
	if len(b) <= pendingBytesMax {
		p.pending, p.waiting = append(p.pending, b), p.waiting+len(b)
	}
	if !p.working {
		p.working = true
		go p.work()
	}
}

// pictureStep is a command to run, or with lost set the news that commands were lost.
type pictureStep struct {
	cmd  twin.GraphicsCommand
	lost error
}

// work reads the writes that wait, until none does. A panic outside a picture's decoding
// (see crashed) ends this goroutine, never the process.
func (p *pictures) work() {
	defer func() {
		if r := recover(); r != nil {
			p.crashed(r, debug.Stack())
		}
	}()
	for p.round() {
	}
}

// round reads the writes that wait now and runs them; false when none waits, or the
// window is gone, and the reader ends.
func (p *pictures) round() bool {
	p.mu.Lock()
	writes, lost := p.pending, p.lost
	p.pending, p.waiting, p.lost = nil, 0, false
	if p.closed || len(writes) == 0 && !lost {
		p.working, p.crashes = false, 0
		p.mu.Unlock()
		return false
	}
	p.mu.Unlock()
	var steps []pictureStep
	if lost {
		steps = append(steps, pictureStep{lost: fmt.Errorf("what Twin sent before it was lost: more than %d MiB were waiting to be read, or the reader failed", pendingBytesMax>>20)})
	}
	for _, w := range writes {
		steps = append(steps, p.read(w)...)
	}
	// The last step about each image, and the last loss: a picture with a step after it
	// is one Twin has moved on from.
	last, lostAt := make(map[uint32]int), -1
	for i, st := range steps {
		if st.lost != nil {
			lostAt = i
		} else {
			last[st.cmd.ID] = i
		}
	}
	for i, st := range steps {
		p.run(st, lostAt > i || st.lost == nil && last[st.cmd.ID] > i)
	}
	return true
}

// crashed takes the news that the reader panicked with r: what it was reading is lost, so
// everything held is to be forgotten, by another reader. After crashesMax of them within
// one busy spell (the count starts again when the reader has nothing left to read) there
// is no other: pictures are given up, blank from then on, and that is said whatever was
// said before.
func (p *pictures) crashed(r any, stack []byte) {
	defer func() { _ = recover() }() // Whatever says it may be what panics
	p.mu.Lock()
	if p.gaveUp {
		p.mu.Unlock()
		return
	}
	p.lost = true
	p.crashes++
	gaveUp := p.crashes >= crashesMax
	if gaveUp {
		// Nothing more is taken or drawn; what go-gui holds of them stays registered.
		p.gaveUp, p.said = true, true
		p.closed, p.working = true, false
		p.pending, p.waiting, p.held, p.order, p.bytes = nil, 0, nil, nil, 0
	} else {
		go p.work()
	}
	p.mu.Unlock()
	p.gen.Add(1)
	if !gaveUp {
		p.refuse(fmt.Errorf("reading the pictures panicked: %v\n%s", r, stack))
		return
	}
	if p.refused != nil {
		p.refused(fmt.Errorf("no picture is drawn from now on: reading them panicked %d times, last: %v\n%s", crashesMax, r, stack))
	}
}

// read is the commands of a write, or the news that it could not be read.
func (p *pictures) read(w []byte) (steps []pictureStep) {
	defer func() {
		if r := recover(); r != nil {
			steps = []pictureStep{{lost: fmt.Errorf("reading what Twin sent panicked: %v\n%s", r, debug.Stack())}}
		}
	}()
	cmds, err := p.parse(w)
	if err != nil {
		return []pictureStep{{lost: err}}
	}
	steps = make([]pictureStep, len(cmds))
	for i, c := range cmds {
		steps[i].cmd = c
	}
	return steps
}

// run does a step. A picture that is gone, one that a later step deletes, replaces or
// loses, is not decoded: Twin has moved on already. Nor is one that comes as the window
// goes.
func (p *pictures) run(st pictureStep, gone bool) {
	defer func() {
		if r := recover(); r != nil {
			p.forget(st.cmd.ID)
			p.refuse(fmt.Errorf("decoding it panicked: %v\n%s", r, debug.Stack()))
		}
	}()
	switch {
	case st.lost != nil:
		p.forgetAll()
		p.refuse(st.lost)
	case st.cmd.Delete:
		p.forget(st.cmd.ID)
	default:
		p.forget(st.cmd.ID) // Whatever had the id is not this picture
		if gone || p.isClosed() {
			return
		}
		pic, err := p.decode(st.cmd)
		if err != nil {
			p.refuse(err)
			return
		}
		p.hold(st.cmd.ID, pic)
	}
}

// decodePicture decodes cmd's picture and registers its pixels with go-gui; see the rules
// for the bounds.
func decodePicture(cmd twin.GraphicsCommand) (picture, error) {
	if len(cmd.PNG) > pngBytesMax {
		return picture{}, fmt.Errorf("its PNG is %d bytes", len(cmd.PNG))
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(cmd.PNG))
	if err != nil {
		return picture{}, fmt.Errorf("it is no PNG: %w", err)
	}
	if cfg.Width < 1 || cfg.Height < 1 || cfg.Width > pictureSideMax || cfg.Height > pictureSideMax || cfg.Width*cfg.Height > picturePixels {
		return picture{}, fmt.Errorf("it is %d×%d pixels: more than the %d Twin was asked for, or a side over %d", cfg.Width, cfg.Height, picturePixels, pictureSideMax)
	}
	img, err := png.Decode(bytes.NewReader(cmd.PNG))
	if err != nil {
		return picture{}, fmt.Errorf("its PNG does not decode: %w", err)
	}
	pix := pixelsOf(img)
	if b := img.Bounds(); b.Dx() != cfg.Width || b.Dy() != cfg.Height || len(pix) != 4*cfg.Width*cfg.Height {
		return picture{}, errors.New("it was not decoded as its header says")
	}
	key := "twin-gui/picture/" + strconv.FormatUint(pictureSerial.Add(1), 10)
	src := gui.UseImage(key, cfg.Width, cfg.Height, pix)
	if src == "" {
		return picture{}, errors.New("go-gui did not take its pixels")
	}
	return picture{src: src, key: key, pix: pix, w: cfg.Width, h: cfg.Height, cols: cmd.Cols, rows: cmd.Rows}, nil
}

// pixelsOf is img as go-gui takes pixels: 4 bytes each, red, green, blue and alpha that is
// not multiplied in, row after row with nothing between. The picture's own memory where
// it is that already, which Twin's is: opaque, 8 bits a channel.
func pixelsOf(img image.Image) []byte {
	b := img.Bounds()
	n := 4 * b.Dx() * b.Dy()
	switch m := img.(type) {
	case *image.NRGBA:
		if m.Stride == 4*b.Dx() && len(m.Pix) >= n {
			return m.Pix[:n:n]
		}
	case *image.RGBA: // Multiplied in, which is the same for an opaque picture
		if m.Stride == 4*b.Dx() && len(m.Pix) >= n && m.Opaque() {
			return m.Pix[:n:n]
		}
	}
	out := image.NewNRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Bounds(), img, b.Min, draw.Src)
	return out.Pix
}

// hold makes pic the picture of id, and lets go of the oldest ones over the bounds.
func (p *pictures) hold(id uint32, pic picture) {
	if p.keep(id, pic) {
		p.redraw()
	}
}

// keep is hold under the lock; false when the window is gone, and pic freed.
func (p *pictures) keep(id uint32, pic picture) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		gui.DropImage(pic.key)
		return false
	}
	p.dropLocked(id)
	if p.held == nil {
		p.held = make(map[uint32]picture)
	}
	p.held[id] = pic
	p.order = append(p.order, id)
	p.bytes += 4 * pic.w * pic.h
	for len(p.order) > 1 && (len(p.order) > picturesMax || p.bytes > p.bytesMax) {
		p.dropLocked(p.order[0])
	}
	return true
}

// dropLocked frees the picture of id, if one is held, and reports whether one was. The
// lock is held, by a caller that lets go of it under a defer: the picture is no longer
// held by the time go-gui is asked to free it.
func (p *pictures) dropLocked(id uint32) bool {
	pic, ok := p.held[id]
	if !ok {
		return false
	}
	delete(p.held, id)
	for i, held := range p.order {
		if held == id {
			p.order = append(p.order[:i], p.order[i+1:]...)
			break
		}
	}
	p.bytes -= 4 * pic.w * pic.h
	gui.DropImage(pic.key)
	return true
}

// forget frees the picture of id, if one is held.
func (p *pictures) forget(id uint32) {
	if p.drop(id) {
		p.redraw()
	}
}

// drop is forget under the lock: whether a picture was held.
func (p *pictures) drop(id uint32) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.dropLocked(id)
}

// forgetAll frees every picture held.
func (p *pictures) forgetAll() {
	if p.dropAll() {
		p.redraw()
	}
}

// dropAll is forgetAll under the lock: whether a picture was held.
func (p *pictures) dropAll() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	dropped := len(p.order) > 0
	for len(p.order) > 0 {
		p.dropLocked(p.order[0])
	}
	return dropped
}

// redraw has the window draw again: what is held changed.
func (p *pictures) redraw() {
	p.gen.Add(1)
	if p.changed != nil {
		p.changed()
	}
}

// refuse says why a picture is not drawn, the first time.
func (p *pictures) refuse(why error) {
	p.mu.Lock()
	said := p.said
	p.said = true
	p.mu.Unlock()
	if !said && p.refused != nil {
		p.refused(why)
	}
}

// get is the picture of id, if it is held, registered with go-gui: again, should go-gui
// have let go of it (see the rules). It comes without its pixels, which the renderer does
// not need and keeps from one frame to the next. Safe from any goroutine, and on no
// pictures.
func (p *pictures) get(id uint32) (picture, bool) {
	if p == nil {
		return picture{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	pic, ok := p.held[id]
	if !ok || gui.UseImage(pic.key, pic.w, pic.h, pic.pix) == "" {
		return picture{}, false
	}
	pic.pix = nil // Only what is held here keeps the pixels: a picture deleted is let go of at once
	return pic, true
}

// isClosed reports whether close was called.
func (p *pictures) isClosed() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.closed
}

// close frees everything held and takes nothing more: the window is gone.
func (p *pictures) close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.closed = true
	p.pending, p.waiting = nil, 0
	for len(p.order) > 0 {
		p.dropLocked(p.order[0])
	}
}
