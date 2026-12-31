package twin

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"

	"github.com/meirka8/twin/internal/cellgrid"
)

// sameCommands reports whether got are the commands want, a picture of no bytes being nil
// or empty.
func sameCommands(got, want []GraphicsCommand) bool {
	return slices.EqualFunc(got, want, func(a, b GraphicsCommand) bool {
		return a.ID == b.ID && a.Delete == b.Delete && a.Cols == b.Cols && a.Rows == b.Rows && bytes.Equal(a.PNG, b.PNG)
	})
}

// written is cmds as Twin writes them: each by the function that makes it.
func written(cmds []GraphicsCommand) []byte {
	var b bytes.Buffer
	for _, c := range cmds {
		if c.Delete {
			b.WriteString(kittyDelete(c.ID, false))
		} else {
			b.Write(kittyTransmit(c.ID, c.Cols, c.Rows, c.PNG, false))
		}
	}
	return b.Bytes()
}

// What kittyTransmit and kittyDelete write reads back as what they were given: one command,
// several in one write as a kittyWrite joins them, a picture of one sequence and of many,
// with its data ending on a chunk's edge or not, and the goodbye.
func TestDecodeGraphics(t *testing.T) {
	data := func(n int) []byte {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(i*7 + i>>8)
		}
		return b
	}
	for _, n := range []int{0, 1, 2, 3, 3071, 3072, 3073, 3075, 6144, 6145, 20000} { // 3072 bytes are one chunk of 4096
		want := []GraphicsCommand{{ID: 0xabcdef, Cols: 60, Rows: 25, PNG: data(n)}}
		got, err := DecodeGraphics(written(want))
		if err != nil || !sameCommands(got, want) {
			t.Errorf("a picture of %d bytes: %v, %d commands", n, err, len(got))
		}
	}
	want := []GraphicsCommand{
		{ID: 7, Delete: true},
		{ID: 0xabcdef, Cols: 60, Rows: 25, PNG: data(20000)},
		{ID: 1, Cols: 1, Rows: 1, PNG: []byte("x")},
		{ID: 1<<24 - 1, Delete: true},
		{ID: 3<<24 | 42, Cols: kittyMaxCells, Rows: kittyMaxCells, PNG: data(5000)}, // An id of 256 colours
		{ID: 3<<24 | 42, Delete: true},
		{ID: 1<<32 - 1, Delete: true},
	}
	chunks := make([][]byte, len(want))
	for i, c := range want {
		chunks[i] = written([]GraphicsCommand{c})
	}
	raw := []byte(fmt.Sprint(tea.RawMsg{Msg: kittyWrite{chunks: chunks}}.Msg)) // As the session hands it to Graphics
	got, err := DecodeGraphics(raw)
	if err != nil || !sameCommands(got, want) {
		t.Fatalf("a write of %d commands: %v, got %d", len(want), err, len(got))
	}
	if got, err := DecodeGraphics(nil); err != nil || len(got) != 0 {
		t.Errorf("an empty write: %v, %d commands", err, len(got))
	}

	// Cut anywhere but between two commands, the write is refused whole.
	small := []GraphicsCommand{{ID: 7, Delete: true}, {ID: 9, Cols: 4, Rows: 2, PNG: data(3100)}, {ID: 9, Delete: true}}
	raw = written(small)
	edges := map[int]int{0: 0}
	for i := range small {
		edges[len(written(small[:i+1]))] = i + 1
	}
	for n := range len(raw) + 1 {
		got, err := DecodeGraphics(raw[:n])
		if count, whole := edges[n]; whole != (err == nil) || len(got) != count || err == nil && !sameCommands(got, small[:count]) {
			t.Fatalf("the first %d bytes of %d: %v, %d commands; between two commands: %v", n, len(raw), err, len(got), whole)
		}
	}

	// The goodbye: the deletion of everything sent, queued or under way.
	m := newModel("/", "/")
	m.kitty.sent = map[uint32]*kittyImage{5: {}, 300: {}}
	m.kitty.queued, m.kitty.flying = []uint32{9}, []uint32{2, 5}
	got, err = DecodeGraphics([]byte(m.graphicsGoodbye()))
	if bye := []GraphicsCommand{{ID: 2, Delete: true}, {ID: 5, Delete: true}, {ID: 9, Delete: true}, {ID: 300, Delete: true}}; err != nil || !sameCommands(got, bye) {
		t.Errorf("the goodbye: %v, %+v", err, got)
	}
}

// refusedGraphics are bytes that are not what Twin writes; the fuzz target's seeds too.
func refusedGraphics() map[string]string {
	const pic = "\x1b_Gf=100,q=2,i=258,U=1,c=3,r=2,a=T"
	return map[string]string{
		"text":                         "hello",
		"a bare escape":                "\x1b",
		"no end":                       "\x1b_Gq=2,i=7,d=I,a=d",
		"no keys":                      "\x1b_G\x1b\\",
		"a bell for an end":            "\x1b_Gq=2,i=7,d=I,a=d\a",
		"an 8-bit start":               "\x9fGq=2,i=7,d=I,a=d\x1b\\",
		"text before":                  "x" + kittyDelete(7, false),
		"text after":                   kittyDelete(7, false) + "x",
		"a line feed between":          kittyDelete(7, false) + "\n" + kittyDelete(8, false),
		"through tmux, a deletion":     kittyDelete(7, true),
		"through tmux, a picture":      string(kittyTransmit(258, 3, 2, []byte("abc"), true)),
		"keys in another order":        "\x1b_Ga=d,d=I,i=7,q=2\x1b\\",
		"a key more":                   "\x1b_Gq=2,i=7,p=1,d=I,a=d\x1b\\",
		"a key less":                   "\x1b_Gi=7,d=I,a=d\x1b\\",
		"a key twice":                  "\x1b_Gq=2,i=7,i=7,d=I,a=d\x1b\\",
		"a key with no value":          "\x1b_Gq=2,i=,d=I,a=d\x1b\\",
		"a key with no name":           "\x1b_Gq=2,=7,d=I,a=d\x1b\\",
		"a long key":                   "\x1b_Gq=2,id=7,d=I,a=d\x1b\\",
		"no id":                        "\x1b_Gq=2,d=I,a=d\x1b\\",
		"id 0":                         "\x1b_Gq=2,i=0,d=I,a=d\x1b\\",
		"an id with a sign":            "\x1b_Gq=2,i=+7,d=I,a=d\x1b\\",
		"an id with a zero in front":   "\x1b_Gq=2,i=07,d=I,a=d\x1b\\",
		"an id past 32 bits":           "\x1b_Gq=2,i=4294967296,d=I,a=d\x1b\\",
		"a negative id":                "\x1b_Gq=2,i=-7,d=I,a=d\x1b\\",
		"a deletion that keeps data":   "\x1b_Gq=2,i=7,d=i,a=d\x1b\\",
		"a deletion of everything":     "\x1b_Gq=2,d=A,a=d\x1b\\",
		"a deletion with data":         "\x1b_Gq=2,i=7,d=I,a=d;AAAA\x1b\\",
		"answers asked for":            "\x1b_Gi=7,d=I,a=d\x1b\\",
		"a query":                      "\x1b_Gi=7,a=q\x1b\\",
		"a transmit that places none":  "\x1b_Gf=100,q=2,i=258,a=t;YWJj\x1b\\",
		"a placement":                  "\x1b_Gq=2,i=258,U=1,c=3,r=2,a=p\x1b\\",
		"raw pixels":                   "\x1b_Gq=2,i=258,s=1,v=1,U=1,c=3,r=2,a=T;AAAAAA==\x1b\\",
		"a file to read":               "\x1b_Gf=100,q=2,i=258,t=f,U=1,c=3,r=2,a=T;L2V0Yy9wYXNzd2Q=\x1b\\",
		"no columns":                   "\x1b_Gf=100,q=2,i=258,U=1,r=2,a=T;YWJj\x1b\\",
		"0 rows":                       "\x1b_Gf=100,q=2,i=258,U=1,c=3,r=0,a=T;YWJj\x1b\\",
		"298 columns":                  "\x1b_Gf=100,q=2,i=258,U=1,c=298,r=2,a=T;YWJj\x1b\\",
		"a huge grid":                  "\x1b_Gf=100,q=2,i=258,U=1,c=4294967295,r=4294967295,a=T;YWJj\x1b\\",
		"not base64":                   pic + ";!!!!\x1b\\",
		"base64 with no padding":       pic + ";YWI\x1b\\",
		"base64 with a line feed":      pic + ";YW\nJj\x1b\\",
		"base64 with bits left over":   pic + ";YWJ=\x1b\\",
		"two semicolons":               pic + ";;YWJj\x1b\\",
		"more announced, none comes":   pic + ",m=1;YWJj\x1b\\",
		"more announced, then another": pic + ",m=1;YWJj\x1b\\" + kittyDelete(7, false),
		"more announced, cut short":    pic + ",m=1;YWJj\x1b\\\x1b_Gq=2,m=0;YW",
		"chunks of the wrong size":     pic + ",m=1;YWJj\x1b\\\x1b_Gq=2,m=0;YWJj\x1b\\",
		"a last chunk alone":           "\x1b_Gq=2,m=0;YWJj\x1b\\",
		"a last chunk after a picture": pic + ";YWJj\x1b\\\x1b_Gq=2,m=0;YWJj\x1b\\",
		"m=0 on a picture of one":      pic + ",m=0;YWJj\x1b\\",
		"a NUL in the keys":            "\x1b_Gq=2,i=7\x00,d=I,a=d\x1b\\",
		"an escape in the data":        pic + ";YW\x1bJj\x1b\\",
	}
}

func TestDecodeGraphicsRefuses(t *testing.T) {
	for name, raw := range refusedGraphics() {
		if got, err := DecodeGraphics([]byte(raw)); err == nil || got != nil {
			t.Errorf("%s (%q): read as %+v", name, raw, got)
		}
		// And after a command that reads: nothing of the write is kept.
		if got, err := DecodeGraphics([]byte(kittyDelete(7, false) + raw)); err == nil || got != nil {
			t.Errorf("%s after a deletion: read as %+v", name, got)
		}
	}
}

// DecodeGraphics never panics, and what it reads is exactly what Twin writes for it: the
// commands written again are the bytes read.
func FuzzDecodeGraphics(f *testing.F) {
	f.Add([]byte(nil))
	f.Add([]byte(kittyDelete(7, false)))
	f.Add(kittyTransmit(258, 3, 2, []byte("abc"), false))
	f.Add(kittyTransmit(258, 3, 2, nil, false))
	f.Add(kittyTransmit(1<<24-1, kittyMaxCells, kittyMaxCells, bytes.Repeat([]byte{0, 200}, 4000), false))
	f.Add(written([]GraphicsCommand{{ID: 7, Delete: true}, {ID: 9, Cols: 4, Rows: 2, PNG: bytes.Repeat([]byte("ab"), 1600)}, {ID: 9, Delete: true}}))
	for _, raw := range refusedGraphics() {
		f.Add([]byte(raw))
	}
	f.Fuzz(func(t *testing.T, raw []byte) {
		cmds, err := DecodeGraphics(raw)
		if err != nil {
			if cmds != nil {
				t.Fatalf("an error with commands: %v, %+v", err, cmds)
			}
			return
		}
		for _, c := range cmds {
			switch {
			case c.ID == 0:
				t.Fatalf("id 0: %+v", c)
			case c.Delete && (c.Cols != 0 || c.Rows != 0 || c.PNG != nil):
				t.Fatalf("a deletion with a picture: %+v", c)
			case !c.Delete && (c.Cols < 1 || c.Cols > kittyMaxCells || c.Rows < 1 || c.Rows > kittyMaxCells):
				t.Fatalf("a grid of %d×%d cells", c.Cols, c.Rows)
			}
		}
		if again := written(cmds); !bytes.Equal(again, raw) {
			t.Fatalf("read %q as %+v, which Twin writes as %q", raw, cmds, again)
		}
	})
}

// The lines a picture is drawn with say, cell by cell, the image and the place in its grid:
// read as a window reads them (cellgrid), every cell names the picture's id and its own
// row and column, up to the largest grid; on 256 colours no cell is read.
func TestKittyPlaceholdersRead(t *testing.T) {
	for _, k := range []*kittyImage{
		{cols: 1, rows: 1, id: 1},
		{cols: 7, rows: 3, id: 0x0a0b0c},
		{cols: kittyMaxCells, rows: kittyMaxCells, id: 1<<24 - 1},
		{cols: 5, rows: 4, id: 3<<24 | 42, indexed: true},
	} {
		width, height := k.cols+5, k.rows+3 // Centred: two spaces left, a line above
		lines, ok := k.placeholders(width, height)
		if !ok {
			t.Fatalf("no grid of %d×%d", k.cols, k.rows)
		}
		g := cellgrid.Parse(strings.Join(lines, "\n"), width, height)
		if g.Skipped != 0 {
			t.Errorf("%d×%d: the grid leaves %d things out", k.cols, k.rows, g.Skipped)
		}
		cells := 0
		for y := range g.Height() {
			for x, c := range g.Row(y) {
				id, row, col, ok := c.Placement()
				in := x >= 2 && x < 2+k.cols && y >= 1 && y < 1+k.rows
				if c.Placeholder != in {
					t.Fatalf("%d×%d: cell %d,%d is a placeholder: %v", k.cols, k.rows, x, y, c.Placeholder)
				}
				switch {
				case !in || k.indexed:
					if ok {
						t.Fatalf("%d×%d: cell %d,%d is read as image %#x at %d,%d", k.cols, k.rows, x, y, id, row, col)
					}
				case !ok || id != k.id || row != y-1 || col != x-2:
					t.Fatalf("%d×%d: cell %d,%d is read as image %#x at %d,%d (%v), want %#x at %d,%d", k.cols, k.rows, x, y, id, row, col, ok, k.id, y-1, x-2)
				default:
					cells++
				}
			}
		}
		if want := k.cols * k.rows; !k.indexed && cells != want {
			t.Errorf("%d×%d: %d cells read, want %d", k.cols, k.rows, cells, want)
		}
	}
}

// graphicsLog is a Graphics that keeps what it is given, read back as commands.
type graphicsLog struct {
	t    *testing.T
	mu   sync.Mutex
	cmds []GraphicsCommand
}

func (l *graphicsLog) take(b []byte) {
	cmds, err := DecodeGraphics(b)
	if err != nil {
		l.t.Errorf("Graphics was given %q: %v", b, err)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cmds = append(l.cmds, cmds...)
}

// since are the commands after the first n.
func (l *graphicsLog) since(n int) []GraphicsCommand {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.cmds[n:])
}

// placedCells are the placeholder cells of f as a window reads them: the image they name,
// the cell where its grid starts and the rows and columns of it they show. It fails the
// test unless they are one whole grid of one image, each of its cells once, in place.
func placedCells(t *testing.T, f Frame) (id uint32, cols, rows int) {
	t.Helper()
	g := cellgrid.Parse(f.Text, f.W, f.H)
	seen := map[[2]int]bool{}
	var ox, oy int
	for y := range g.Height() {
		for x, c := range g.Row(y) {
			if !c.Placeholder {
				continue
			}
			cid, row, col, ok := c.Placement()
			if !ok {
				t.Fatalf("the placeholder at %d,%d (%q, %v) names no picture", x, y, c.Text, c.FG)
			}
			if len(seen) == 0 {
				id, ox, oy = cid, x-col, y-row
			}
			if cid != id || x-col != ox || y-row != oy || seen[[2]int{row, col}] {
				t.Fatalf("the placeholder at %d,%d is image %#x at %d,%d: not of the grid of image %#x that starts at %d,%d, or there twice", x, y, cid, row, col, id, ox, oy)
			}
			seen[[2]int{row, col}] = true
			cols, rows = max(cols, col+1), max(rows, row+1)
		}
	}
	if len(seen) != cols*rows {
		t.Fatalf("%d placeholder cells of a grid of %d×%d", len(seen), cols, rows)
	}
	return id, cols, rows
}

// A picture previewed in a session whose host draws pictures: what Graphics gets reads back
// as the picture (Twin's PNG, with the grid it is fitted into) and the frame's placeholder
// cells name that picture, each its own cell of that grid. Closing the viewer deletes it; a
// new cell size (said by the size sent again, the same) asks for the picture again, for the
// new cells; and Close deletes what is still shown.
func TestSessionPictureReachesHost(t *testing.T) {
	var cell atomic.Int64
	cell.Store(9<<32 | 18)
	log := &graphicsLog{t: t}
	m := newModel("/home/user/pics", "/home/user/other")
	m.now = goldenNow
	src := fixtureImage(t)
	m.leftPane = newPane(0, src, "/home/user/pics")
	m.leftPane.active = true
	m.rightPane = newPane(1, src, "/home/user/other")
	m.env.kitty = true // What SessionOptions.Kitty sets
	s := mustStart(t, m, SessionOptions{
		Graphics: log.take,
		CellSize: func() (int, int) { v := cell.Load(); return int(v >> 32), int(uint32(v)) },
	})
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	waitIdle(t, s)
	sendOK(t, s, press(tea.KeyDown)) // From ".." to four.png
	sendOK(t, s, press(tea.KeyF3))
	waitIdle(t, s)

	shown := func(what string, n int) GraphicsCommand {
		t.Helper()
		cmds := log.since(n)
		if len(cmds) == 0 || cmds[len(cmds)-1].Delete {
			t.Fatalf("%s: Graphics got %+v, want a picture last", what, cmds)
		}
		pic := cmds[len(cmds)-1]
		id, cols, rows := placedCells(t, s.Frame())
		if id != pic.ID || cols != pic.Cols || rows != pic.Rows {
			t.Fatalf("%s: the frame draws image %#x in %d×%d cells, Graphics got image %#x for %d×%d", what, id, cols, rows, pic.ID, pic.Cols, pic.Rows)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(pic.PNG))
		if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width*cfg.Height > kittyMaxPixels {
			t.Fatalf("%s: the picture is %d×%d pixels: %v", what, cfg.Width, cfg.Height, err)
		}
		// Never enlarged: no larger than the pixels of its cells.
		v := cell.Load()
		if cfg.Width > cols*int(v>>32) || cfg.Height > rows*int(uint32(v)) {
			t.Errorf("%s: %d×%d pixels for %d×%d cells of %d×%d", what, cfg.Width, cfg.Height, cols, rows, v>>32, uint32(v))
		}
		return pic
	}
	first := shown("the viewer", 0)
	if cmds := log.since(0); len(cmds) != 1 {
		t.Errorf("the viewer: %d commands, want the one picture", len(cmds))
	}
	// A square picture in cells twice as tall as wide.
	if first.Cols != 2*first.Rows {
		t.Errorf("a square picture in %d×%d cells of 9×18", first.Cols, first.Rows)
	}

	// Another cell: the same size is sent again, and the picture comes again for it.
	cell.Store(18<<32 | 18)
	sent := len(log.since(0))
	sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
	waitIdle(t, s)
	second := shown("after a new cell size", sent)
	if second.ID == first.ID || second.Cols != second.Rows {
		t.Errorf("a square picture in %d×%d cells of 18×18, image %#x after %#x", second.Cols, second.Rows, second.ID, first.ID)
	}
	if cmds := log.since(sent); !slices.ContainsFunc(cmds, func(c GraphicsCommand) bool { return c.Delete && c.ID == first.ID }) {
		t.Errorf("the first picture is not deleted: %+v", cmds)
	}

	sent = len(log.since(0))
	sendOK(t, s, press(tea.KeyEscape))
	waitIdle(t, s)
	if cmds := log.since(sent); len(cmds) != 1 || !cmds[0].Delete || cmds[0].ID != second.ID {
		t.Errorf("the viewer closed: %+v, want the deletion of image %#x", cmds, second.ID)
	}
	if g := cellgrid.Parse(s.Frame().Text, 80, 24); strings.Contains(g.Plain(), "\U0010EEEE") {
		t.Error("placeholders are left on the screen")
	}

	sent = len(log.since(0))
	sendOK(t, s, ctrlQ)
	waitIdle(t, s)
	quick := shown("quick view", sent)
	sent = len(log.since(0))
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if cmds := log.since(sent); len(cmds) != 1 || !cmds[0].Delete || cmds[0].ID != quick.ID {
		t.Errorf("the goodbye: %+v, want the deletion of image %#x", cmds, quick.ID)
	}
}

// What a host asks of pictures reaches the model as its terminal's, within bounds, and
// from there the requests' graphics (and so the preview cache's key); twin-fm's terminal
// asks for nothing. In a session that asks, a picture larger than a terminal gets is sent
// at the pixels of its cells, not compressed; in one that does not, as twin-fm sends it.
func TestSessionPictureOptions(t *testing.T) {
	for _, tt := range []struct {
		opts         SessionOptions
		pixels, side int
		raw          bool
	}{
		{SessionOptions{Kitty: true}, 0, 0, false},
		{SessionOptions{Kitty: true, PicturePixels: 1 << 23, PictureSide: 4096, PictureUncompressed: true}, 1 << 23, 4096, true},
		{SessionOptions{PicturePixels: -1, PictureSide: -1}, 0, 0, false},
		{SessionOptions{PicturePixels: 1 << 40, PictureSide: 1 << 20}, PicturePixelsMax, 1 << 20, false},
	} {
		env := sessionEnv(tt.opts)
		if env.picturePixels != tt.pixels || env.pictureSide != tt.side || env.pictureUncompressed != tt.raw || env.kitty != tt.opts.Kitty || env.tmux {
			t.Errorf("%+v: the terminal is %+v", tt.opts, env)
		}
	}
	if env := readTerminalEnv(func(string) string { return "xterm-kitty" }); env.picturePixels != 0 || env.pictureSide != 0 || env.pictureUncompressed {
		t.Errorf("twin-fm's terminal asks for pictures of %d pixels, a side of %d, not compressed: %v", env.picturePixels, env.pictureSide, env.pictureUncompressed)
	}

	// Through NewSession itself: its model's terminal is the one the options make, and
	// its requests' graphics ask for what the host asked.
	startIn(t, "", "")
	asked := SessionOptions{Kitty: true, PicturePixels: 1 << 23, PictureSide: 4096, PictureUncompressed: true}
	real, err := NewSession(asked)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = real.Close(5 * time.Second)
		freeHost()
	})
	inspect(t, real, func(m *model) {
		if m.env != sessionEnv(asked) || m.env.picturePixels != 1<<23 || m.env.pictureSide != 4096 || !m.env.pictureUncompressed || !m.env.kitty {
			t.Errorf("NewSession's model has the terminal %+v", m.env)
		}
		if g := m.graphics(); !g.kitty || g.maxPixels != 1<<23 || g.maxSide != 4096 || !g.uncompressed {
			t.Errorf("NewSession's model asks for pictures as %+v", g)
		}
	})
	if err := real.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	freeHost()

	// The sizes are what is checked, not the time: under the race detector a picture this
	// large takes longer to read, scale and write than the budget a user's has.
	stubImage(t, &imageBudget, time.Minute)
	big := image.NewNRGBA(image.Rect(0, 0, 1760, 1760))
	for y := range 1760 {
		for x := range 1760 {
			big.SetNRGBA(x, y, color.NRGBA{uint8(x*7 + y), uint8(y*3 + x/5), uint8((x * y) >> 6), 255})
		}
	}
	var file bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&file, big); err != nil {
		t.Fatal(err)
	}
	for _, opts := range []SessionOptions{
		{Kitty: true},
		{Kitty: true, PicturePixels: 1 << 23, PictureSide: 4096, PictureUncompressed: true},
	} {
		log := &graphicsLog{t: t}
		opts.Graphics = log.take
		opts.CellSize = func() (int, int) { return 44, 88 } // The viewer's 34×17 cells are then 1496×1496 pixels, over 2^21
		m := newModel("/home/user/pics", "/home/user/other")
		m.now = goldenNow
		src := newFixtureFS(map[string]string{"/home/user/pics/big.png": file.String(), "/home/user/other/x": ""})
		m.leftPane = newPane(0, src, "/home/user/pics")
		m.leftPane.active = true
		m.rightPane = newPane(1, src, "/home/user/other")
		m.env = sessionEnv(opts) // As NewSession's model has it
		s := mustStart(t, m, opts)
		sendOK(t, s, tea.WindowSizeMsg{Width: 80, Height: 24})
		waitIdle(t, s)
		sendOK(t, s, press(tea.KeyDown))
		sendOK(t, s, press(tea.KeyF3))
		waitIdleFor(t, s, time.Minute)
		cmds := log.since(0)
		if len(cmds) != 1 || cmds[0].Delete {
			t.Fatalf("%d pixels asked: Graphics got %+v, want one picture", opts.PicturePixels, cmds)
		}
		pic := cmds[0]
		if id, cols, rows := placedCells(t, s.Frame()); id != pic.ID || cols != pic.Cols || rows != pic.Rows {
			t.Errorf("the frame draws image %#x in %d×%d cells, Graphics got image %#x for %d×%d", id, cols, rows, pic.ID, pic.Cols, pic.Rows)
		}
		cfg, err := png.DecodeConfig(bytes.NewReader(pic.PNG))
		if err != nil {
			t.Fatal(err)
		}
		pixels := cfg.Width * cfg.Height
		// A square picture: its side is the pixels of the cells across, or of those down.
		whole := cfg.Width == cfg.Height && (cfg.Width == pic.Cols*44 || cfg.Height == pic.Rows*88)
		if opts.PicturePixels == 0 {
			if pixels > kittyMaxPixels || pixels < kittyMaxPixels*9/10 || whole || len(pic.PNG) >= 3*pixels {
				t.Errorf("as twin-fm: sent %d×%d in %d bytes for %d×%d cells: want 2^21 pixels at most, compressed", cfg.Width, cfg.Height, len(pic.PNG), pic.Cols, pic.Rows)
			}
		} else if pixels <= kittyMaxPixels || !whole || len(pic.PNG) < 3*pixels {
			t.Errorf("for a window: sent %d×%d in %d bytes for %d×%d cells: want the pixels of its cells, not compressed", cfg.Width, cfg.Height, len(pic.PNG), pic.Cols, pic.Rows)
		}
		if err := s.Close(5 * time.Second); err != nil {
			t.Fatal(err)
		}
		freeHost()
	}
}
