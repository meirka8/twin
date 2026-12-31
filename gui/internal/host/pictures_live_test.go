package host

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-gui-org/go-gui/gui"
)

// placeholders are the placeholder cells on the screen: how many there are, and how many
// of them show a picture held, in a tile of the frame drawn.
func (l *live) placeholders() (cells, shown int) {
	g := &l.a.r.grid
	for y := range g.Height() {
		for x, c := range g.Row(y) {
			if !c.Placeholder {
				continue
			}
			cells++
			id, _, _, ok := c.Placement()
			if !ok {
				continue
			}
			for _, t := range l.a.r.tiles {
				if t.id == id && x >= t.x0 && x < t.x1 && y >= t.y0 && y < t.y1 {
					shown++
					break
				}
			}
		}
	}
	return cells, shown
}

// status is the status line.
func (l *live) status() string { return l.rowText(l.a.rows-2, 0, l.a.cols) }

// hostile is text that would draw a picture if it reached the screen as it is: the
// protocol's placeholder with a row and a column, under a colour that is an image's id.
const hostile = "\U0010EEEE\u0305\u0305\x1b[38;2;0;0;1m\U0010EEEE\u0305\u030d"

// Twin itself in the window, with pictures: quick view and the viewer show a picture as
// placeholder cells, Twin sends its pixels, and the window holds and draws it, in the
// cells that name it, never enlarged by Twin; moving on to another file deletes it and
// frees it, and its cells are gone from the frame with it; a file whose name or text has
// the protocol's placeholder draws no picture and no placeholder cell; quitting frees what
// was still shown; and nothing is said on stderr (runLive checks).
func TestLivePictures(t *testing.T) {
	isolate(t)
	const pw, ph = 300, 200
	for name, data := range map[string][]byte{
		"a-picture.png":                testPNG(t, pw, ph),
		"b-words.txt":                  []byte("plain words " + hostile + "\n" + hostile + "\n"),
		"c" + hostile[:8] + "name.txt": []byte("named to draw\n"),
	} {
		if err := os.WriteFile(name, data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var keys []string // The names of every picture registered
	var quick uint32  // The image quick view showed last
	held := func(l *live) []uint32 { ids, _ := l.a.pics.ids(); return ids }
	// noPicture checks a screen that is to show no picture.
	noPicture := func(l *live, what string) {
		t.Helper()
		if cells, _ := l.placeholders(); cells != 0 || len(l.a.r.tiles) != 0 || len(held(l)) != 0 {
			t.Errorf("%s: %d placeholder cells, %d tiles, images %v held; the screen is\n%s", what, cells, len(l.a.r.tiles), held(l), l.screen())
		}
		for _, key := range keys {
			if gui.HasImage(key) {
				t.Errorf("%s: %s is still registered", what, key)
			}
		}
	}
	// onePicture checks the picture of a tile: all of it in view, held, and as Twin sent it.
	onePicture := func(l *live, tl tile, what string) {
		t.Helper()
		pic, ok := l.a.pics.get(tl.id)
		if !ok || pic.key != tl.pic.key || !gui.HasImage(pic.key) {
			t.Fatalf("%s: image %#x is held: %v, as %+v; drawn as %+v", what, tl.id, ok, pic, tl.pic)
		}
		keys = append(keys, pic.key)
		// Smaller than its cells: sent as it is, for the window to enlarge.
		if m := l.a.r.m; pic.w != pw || pic.h != ph || pic.cols*m.cellW < pw || pic.rows*m.cellH < ph {
			t.Errorf("%s: the picture is %d×%d pixels for %d×%d cells of %d×%d, want its own %d×%d", what, pic.w, pic.h, pic.cols, pic.rows, m.cellW, m.cellH, pw, ph)
		}
		if tl.x1-tl.x0 != pic.cols || tl.y1-tl.y0 != pic.rows || tl.ox != tl.x0 || tl.oy != tl.y0 {
			t.Errorf("%s: the tile %+v is not the picture's whole grid of %d×%d", what, tl, pic.cols, pic.rows)
		}
	}
	l := runLive(t, 1000, 700, []step{
		{name: "the listing", when: func(l *live) bool { return l.inBoth("a-picture.png") }, do: func(l *live) {
			noPicture(l, "before a preview")
			l.press(t, "down") // Onto the picture
		}},
		{name: "the cursor on the picture", when: func(l *live) bool { return strings.HasPrefix(l.status(), " a-picture.png |") }, do: func(l *live) {
			l.press(t, "ctrl+q")
		}},
		{name: "quick view draws the picture", when: func(l *live) bool { return len(l.a.r.tiles) == 1 }, do: func(l *live) {
			tl := l.a.r.tiles[0]
			onePicture(l, tl, "quick view")
			quick = tl.id
			if cells, shown := l.placeholders(); cells != tl.pic.cols*tl.pic.rows || shown != cells {
				t.Errorf("quick view: %d placeholder cells, %d of them drawn, for a grid of %d×%d", cells, shown, tl.pic.cols, tl.pic.rows)
			}
			if tl.x0 < l.a.cols/2 {
				t.Errorf("quick view's picture starts at column %d, in the active pane", tl.x0)
			}
			if !slices.Equal(held(l), []uint32{tl.id}) {
				t.Errorf("held %v", held(l))
			}
			l.press(t, "down") // Onto the text file
		}},
		{name: "the text file, and the picture gone", when: func(l *live) bool {
			return l.shows("plain words") && len(l.a.r.tiles) == 0 && len(held(l)) == 0
		}, do: func(l *live) {
			noPicture(l, "a text with the placeholder in it")
			l.press(t, "down") // Onto the file named with it
		}},
		{name: "the file named with a placeholder", when: func(l *live) bool { return l.shows("named to draw") }, do: func(l *live) {
			noPicture(l, "a name with the placeholder in it")
			l.press(t, "up")
			l.press(t, "up") // Back onto the picture
		}},
		{name: "the picture again", when: func(l *live) bool { return len(l.a.r.tiles) == 1 && len(held(l)) == 1 }, do: func(l *live) {
			tl := l.a.r.tiles[0]
			onePicture(l, tl, "quick view again")
			quick = tl.id
			l.press(t, "f3")
		}},
		{name: "the viewer's picture", when: func(l *live) bool {
			return len(held(l)) == 2 && slices.ContainsFunc(l.a.r.tiles, func(tl tile) bool { return tl.id != quick })
		}, do: func(l *live) {
			for _, tl := range l.a.r.tiles {
				what := "the viewer"
				if tl.id == quick {
					what = "quick view beside the viewer"
				}
				pic, ok := l.a.pics.get(tl.id)
				if !ok || pic.key != tl.pic.key {
					t.Errorf("%s: image %#x is held: %v", what, tl.id, ok)
				}
				keys = append(keys, pic.key)
			}
			if cells, shown := l.placeholders(); cells == 0 || shown != cells {
				t.Errorf("the viewer: %d placeholder cells, %d of them drawn", cells, shown)
			}
			l.press(t, "esc")
		}},
		{name: "the viewer closed", when: func(l *live) bool { return len(held(l)) == 1 && len(l.a.r.tiles) == 1 }, do: func(l *live) {
			if tl := l.a.r.tiles[0]; tl.id != quick {
				t.Errorf("image %#x is left, want quick view's %#x", tl.id, quick)
			}
		}},
	})
	// Twin quit with quick view open: its picture is freed with the window.
	if ids, size := l.a.pics.ids(); len(ids) != 0 || size != 0 {
		t.Errorf("after Twin quit: images %v held, %d bytes", ids, size)
	}
	if len(keys) < 3 {
		t.Errorf("%d pictures were registered, want quick view's two and the viewer's", len(keys))
	}
	for _, key := range keys {
		if gui.HasImage(key) {
			t.Errorf("after Twin quit: %s is still registered", key)
		}
	}
}

// A picture that cannot be drawn is said in Twin's status bar, by the real session, from
// the goroutine that reads the pictures; and on stderr, once. After the session closed,
// saying one more does no harm.
func TestLivePictureRefusalIsSaid(t *testing.T) {
	isolate(t)
	if err := os.WriteFile("a-picture.png", testPNG(t, 30, 20), 0o600); err != nil {
		t.Fatal(err)
	}
	l := runLiveSaying(t, 1000, 400, []step{
		{name: "the listing", when: func(l *live) bool { return l.inBoth("a-picture.png") }, do: func(l *live) {
			l.a.pics.take([]byte("not the protocol"))
			l.a.pics.take(transmit(t, 9, 2, 1, []byte("no picture"))) // Another: not said
		}},
		{name: "the notice", when: func(l *live) bool { return l.shows("A picture is not drawn: ") }, do: func(l *live) {
			if got := l.status(); !strings.Contains(got, "A picture is not drawn: twin: not the Kitty graphics commands Twin writes") {
				t.Errorf("the status bar says %q", got)
			}
		}},
	}, func(stderr string) {
		if !strings.HasPrefix(stderr, "twin-gui: a picture is not drawn: twin: not the Kitty graphics commands Twin writes") || strings.Count(stderr, "\n") != 1 {
			t.Errorf("stderr %q", stderr)
		}
	})
	l.a.pictureRefused(errors.New("after the end")) // The session is closed: Notify takes it, and drops it
}

// [preview] images still says how pictures are drawn: "halfblocks" draws them in half
// blocks, which the window draws as rectangles, and "none" draws none; neither sends the
// window a picture.
func TestLivePicturesSetting(t *testing.T) {
	for _, tc := range []struct {
		setting string
		blocks  bool
	}{{"halfblocks", true}, {"none", false}} {
		t.Run(tc.setting, func(t *testing.T) {
			isolate(t)
			config := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "twin", "config.toml")
			if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(config, []byte("[preview]\nimages = \""+tc.setting+"\"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile("a-picture.png", testPNG(t, 300, 200), 0o600); err != nil {
				t.Fatal(err)
			}
			sent := pictureSerial.Load()
			blocks := func(l *live) int {
				return strings.Count(l.screen(), "▀") + strings.Count(l.screen(), "▄")
			}
			l := runLive(t, 1000, 700, []step{
				{name: "the listing", when: func(l *live) bool { return l.inBoth("a-picture.png") }, do: func(l *live) {
					l.press(t, "down")
				}},
				{name: "the cursor on the picture", when: func(l *live) bool { return strings.HasPrefix(l.status(), " a-picture.png |") }, do: func(l *live) {
					l.press(t, "ctrl+q")
				}},
				{name: "quick view", when: func(l *live) bool { return l.shows("300×200") && (blocks(l) > 0) == tc.blocks }, do: func(l *live) {
					if cells, _ := l.placeholders(); cells != 0 || len(l.a.r.tiles) != 0 {
						t.Errorf("%d placeholder cells, %d tiles", cells, len(l.a.r.tiles))
					}
					if n := blocks(l); tc.blocks && n < 20 {
						t.Errorf("%d half blocks on the screen", n)
					}
				}},
			})
			if ids, _ := l.a.pics.ids(); len(ids) != 0 || pictureSerial.Load() != sent {
				t.Errorf("images %v held, %d registered", ids, pictureSerial.Load()-sent)
			}
		})
	}
}
