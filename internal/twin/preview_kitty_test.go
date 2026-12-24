package twin

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/ansi/kitty"
	"github.com/charmbracelet/x/exp/golden"
)

// cellRun is the placeholders of row r, columns 0 to cols-1, with the id's high byte as a
// third diacritic when one is given (256 colours).
func cellRun(r, cols int, high ...int) string {
	var b strings.Builder
	for c := range cols {
		b.WriteRune(kitty.Placeholder)
		b.WriteRune(kitty.Diacritic(r))
		b.WriteRune(kitty.Diacritic(c))
		for _, h := range high {
			b.WriteRune(kitty.Diacritic(h))
		}
	}
	return b.String()
}

type quitAtOnce struct{ view string }

func (q quitAtOnce) Init() tea.Cmd                       { return tea.Quit }
func (q quitAtOnce) Update(tea.Msg) (tea.Model, tea.Cmd) { return q, nil }
func (q quitAtOnce) View() tea.View                      { return tea.NewView(q.view) }

// The spike: the renderer measures a placeholder with its two diacritics as one cell, and
// writes it whole, with the colour that is the id, on true colour and on 256 colours.
func TestKittyPlaceholdersThroughRenderer(t *testing.T) {
	for _, tt := range []struct {
		profile colorprofile.Profile
		k       *kittyImage
		sgr     string
		high    []int
	}{
		{colorprofile.TrueColor, &kittyImage{cols: 4, rows: 2, id: 0x0a0b0c}, "\x1b[38;2;10;11;12m", nil},
		{colorprofile.ANSI256, &kittyImage{cols: 4, rows: 2, id: 3<<24 | 42, indexed: true}, "\x1b[38;5;42m", []int{3}},
	} {
		lines, ok := tt.k.placeholders(8, 2)
		if !ok {
			t.Fatal("no grid")
		}
		for _, l := range lines {
			if w := ansi.StringWidth(l); w != 6 {
				t.Errorf("width %d of %q", w, l)
			}
		}
		var out bytes.Buffer
		p := tea.NewProgram(quitAtOnce{view: "ab" + lines[0] + "\n" + lines[1] + "|"}, tea.WithInput(nil), tea.WithOutput(&out),
			tea.WithWindowSize(20, 3), tea.WithoutSignals(), tea.WithColorProfile(tt.profile))
		if _, err := p.Run(); err != nil {
			t.Fatal(err)
		}
		got := out.String()
		for r := range 2 {
			if !strings.Contains(got, tt.sgr+cellRun(r, 4, tt.high...)) {
				t.Errorf("%v: row %d not written whole in %q", tt.profile, r, got)
			}
		}
		if !strings.Contains(got, "ab  "+tt.sgr) || !strings.Contains(got, cellRun(1, 4, tt.high...)+"\x1b[m|") {
			t.Errorf("%v: cells around the grid moved: %q", tt.profile, got)
		}
	}
}

func TestKittyPlaceholderGrid(t *testing.T) {
	k := &kittyImage{cols: 2, rows: 2, id: 0x010203}
	lines, ok := k.placeholders(5, 4) // One line above, one space left
	want := []string{"", " \x1b[38;2;1;2;3m" + cellRun(0, 2) + "\x1b[m", " \x1b[38;2;1;2;3m" + cellRun(1, 2) + "\x1b[m"}
	if !ok || strings.Join(lines, "\n") != strings.Join(want, "\n") {
		t.Errorf("%q", lines)
	}
	if _, ok := k.placeholders(1, 4); ok {
		t.Error("a grid wider than the box")
	}
	if _, ok := k.placeholders(5, 1); ok {
		t.Error("a grid taller than the box")
	}
	// On 256 colours: the low byte in the colour, the high one as a third diacritic
	k = &kittyImage{cols: 1, rows: 1, id: 7<<24 | 200, indexed: true}
	if lines, _ := k.placeholders(1, 1); len(lines) != 1 || lines[0] != "\x1b[38;5;200m"+cellRun(0, 1, 7)+"\x1b[m" {
		t.Errorf("indexed: %q", lines)
	}
	if got := cellRun(1, 2); got != "\U0010EEEE̍̅\U0010EEEE̍̍" {
		t.Errorf("%q", got)
	}
}

func TestKittyEscapes(t *testing.T) {
	if got := string(kittyTransmit(258, 3, 2, []byte("abc"), false)); got != "\x1b_Gf=100,q=2,i=258,U=1,c=3,r=2,a=T;YWJj\x1b\\" {
		t.Errorf("%q", got)
	}
	// 3075 bytes are 4100 of base64: a chunk of 4096 and one of 4
	got := string(kittyTransmit(258, 3, 2, bytes.Repeat([]byte{0}, 3075), false))
	want := "\x1b_Gf=100,q=2,i=258,U=1,c=3,r=2,a=T,m=1;" + strings.Repeat("A", 4096) + "\x1b\\" + "\x1b_Gq=2,m=0;AAAA\x1b\\"
	if got != want {
		t.Errorf("chunks: %q", got[len(got)-40:])
	}
	if got := kittyDelete(258, false); got != "\x1b_Gq=2,i=258,d=I,a=d\x1b\\" {
		t.Errorf("%q", got)
	}
	// Under tmux each sequence goes through its passthrough, its ESCs doubled
	if got := kittyDelete(7, true); got != "\x1bPtmux;\x1b\x1b_Gq=2,i=7,d=I,a=d\x1b\x1b\\\x1b\\" {
		t.Errorf("tmux: %q", got)
	}
	if got := string(kittyTransmit(258, 3, 2, []byte("abc"), true)); got != "\x1bPtmux;\x1b\x1b_Gf=100,q=2,i=258,U=1,c=3,r=2,a=T;YWJj\x1b\x1b\\\x1b\\" {
		t.Errorf("tmux: %q", got)
	}
}

func TestKittyIDs(t *testing.T) {
	saved := kittyNextID.Load()
	t.Cleanup(func() { kittyNextID.Store(saved) })
	kittyNextID.Store(1000)
	seen := map[uint32]bool{}
	for range 240 * 256 { // Every one once
		id := newKittyID(true)
		if lo := id & 0xff; lo < 16 || id&0xffff00 != 0 || seen[id] {
			t.Fatalf("indexed id %#x", id)
		}
		seen[id] = true
	}
	kittyNextID.Store(1<<32 - 2) // Across the counter's wrap
	for range 4 {
		if id := newKittyID(true); id&0xff < 16 || id&0xffff00 != 0 {
			t.Fatalf("indexed id %#x", id)
		}
		if id := newKittyID(false); id == 0 || id >= 1<<24 {
			t.Fatalf("id %d", id)
		}
	}
}

func TestKittyDetection(t *testing.T) {
	for _, tt := range []struct {
		env         map[string]string
		kitty, tmux bool
	}{
		{map[string]string{"TERM": "xterm-kitty"}, true, false},
		{map[string]string{"TERM": "tmux-256color", "KITTY_WINDOW_ID": "3", "TMUX": "/tmp/tmux-1000/default,1,0"}, true, true},
		{map[string]string{"TERM": "xterm-ghostty"}, true, false},
		{map[string]string{"TERM": "xterm-256color", "TERM_PROGRAM": "ghostty"}, true, false},
		{map[string]string{"TERM": "xterm-256color", "TERM_PROGRAM": "WezTerm"}, false, false},
		{map[string]string{"TERM": "xterm-256color", "KONSOLE_VERSION": "240802"}, false, false},
		{map[string]string{"TERM": "screen", "TMUX": "x"}, false, true},
	} {
		env := readTerminalEnv(func(k string) string { return tt.env[k] })
		if env.kitty != tt.kitty || env.tmux != tt.tmux {
			t.Errorf("%v: kitty %v, tmux %v", tt.env, env.kitty, env.tmux)
		}
	}
}

func TestKittyGraphicsSetting(t *testing.T) {
	for _, tt := range []struct {
		images  string
		kitty   bool
		profile colorprofile.Profile
		want    graphicsSpec
	}{
		{"", true, colorprofile.Unknown, graphicsSpec{kitty: true}},
		{"auto", true, colorprofile.TrueColor, graphicsSpec{kitty: true}},
		{"auto", true, colorprofile.ANSI256, graphicsSpec{kitty: true, indexed: true}},
		{"auto", true, colorprofile.ANSI, graphicsSpec{}},
		{"kitty", true, colorprofile.ANSI, graphicsSpec{}},
		{"kitty", true, colorprofile.NoTTY, graphicsSpec{}},
		{"kitty", true, colorprofile.ASCII, graphicsSpec{}},
		{"auto", false, colorprofile.TrueColor, graphicsSpec{}},
		{"kitty", false, colorprofile.TrueColor, graphicsSpec{kitty: true}},
		{"halfblocks", true, colorprofile.TrueColor, graphicsSpec{}},
		{"none", true, colorprofile.TrueColor, graphicsSpec{}},
	} {
		m := newModel("/", "/")
		m.cfg.Preview.Images, m.env.kitty = tt.images, tt.kitty
		m.setTerminalColors(tea.ColorProfileMsg{Profile: tt.profile})
		if got := m.graphics(); got != tt.want {
			t.Errorf("%q, kitty %v, %v: %+v", tt.images, tt.kitty, tt.profile, got)
		}
	}
	m := newModel("/", "/")
	m.env.kitty, m.env.asciiOnly = true, true
	if m.graphics().kitty {
		t.Error("kitty on an ASCII terminal")
	}
	m = newModel("/", "/")
	m.env.kitty, m.env.tmux = true, true
	if g := m.graphics(); !g.kitty || !g.tmux {
		t.Errorf("tmux: %+v", g)
	}
	if err := (previewConfig{Images: "kitty"}).check(); err != nil {
		t.Error(err)
	}
	if err := (previewConfig{Images: "sixel"}).check(); err == nil || !strings.Contains(err.Error(), `"kitty"`) {
		t.Error(err)
	}
}

// A picture made for kitty: PNG scaled to the box's pixels, never enlarged, its grid as
// tight as its shape and the cell size allow.
func TestKittyImageSize(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 400, 100))
	g := graphicsSpec{kitty: true, cellW: 8, cellH: 16}
	ctx := context.Background()
	k, err := newKittyImage(ctx, img, halfBlockImage{}, 40, 20, g, color.Black)
	if err != nil {
		t.Fatal(err)
	}
	// 40×20 cells are 320×320 pixels: 320×80 shown, 40×5 cells
	if k.cols != 40 || k.rows != 5 {
		t.Errorf("grid %d×%d", k.cols, k.rows)
	}
	if !bytes.HasPrefix(k.transmit, []byte("\x1b_Gf=100,q=2,i=")) || !bytes.Contains(k.transmit, []byte(",U=1,c=40,r=5,a=T")) {
		t.Errorf("escape %q", k.transmit[:40])
	}
	sent, err := png.DecodeConfig(bytes.NewReader(sentPNG(t, k.transmit)))
	if err != nil || sent.Width != 320 || sent.Height != 80 {
		t.Errorf("sent %d×%d, %v", sent.Width, sent.Height, err)
	}
	k, _ = newKittyImage(ctx, image.NewRGBA(image.Rect(0, 0, 4, 4)), halfBlockImage{}, 40, 20, graphicsSpec{kitty: true, tmux: true}, color.Black)
	if !bytes.HasPrefix(k.transmit, []byte("\x1bPtmux;")) {
		t.Errorf("not for tmux: %q", k.transmit[:20])
	}
	sent, _ = png.DecodeConfig(bytes.NewReader(sentPNG(t, k.transmit)))
	if sent.Width != 4 || k.cols != 40 || k.rows != 20 { // 10×20 cells assumed: 400×400 shown
		t.Errorf("small: sent %d, grid %d×%d", sent.Width, k.cols, k.rows)
	}
	if w, h := sendSize(4000, 3000, 4000, 3000, 0, 0); w*h > kittyMaxPixels || w != 1672 || h != 1254 {
		t.Errorf("large: %d×%d", w, h)
	}
	if k, _ := newKittyImage(ctx, img, halfBlockImage{}, 0, 5, g, color.Black); k != nil {
		t.Error("a picture for an empty box")
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if k, err := newKittyImage(cancelled, img, halfBlockImage{}, 40, 20, g, color.Black); k != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v", err)
	}
}

// sentPNG is the PNG an escape of kittyTransmit sends (not wrapped for tmux).
func sentPNG(t *testing.T, transmit []byte) []byte {
	t.Helper()
	var data []byte
	s := string(bytes.ReplaceAll(transmit, []byte("\x1b\x1b"), []byte("\x1b"))) // Unwrap tmux
	for _, apc := range strings.Split(s, "\x1b_G")[1:] {
		_, body, _ := strings.Cut(apc, ";")
		body, _, _ = strings.Cut(body, "\x1b\\")
		data = append(data, body...)
	}
	out, err := base64.StdEncoding.DecodeString(string(data))
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// sendRaw is send that collects what the model writes to the terminal (tea.Raw).
func sendRaw(t *testing.T, m model, msg tea.Msg) (model, string) {
	t.Helper()
	var raw strings.Builder
	m = sendDropping(t, m, msg, func(msg tea.Msg) bool {
		if r, ok := msg.(tea.RawMsg); ok {
			fmt.Fprint(&raw, r.Msg) // As Bubble Tea writes it; Update then sees it
		}
		return false
	})
	return m, raw.String()
}

func kittyModel(t *testing.T, width, height int) model {
	t.Helper()
	m := goldenModel(t, width, height, fixtureImage(t), "/home/user/pics", "/home/user/other")
	m.env.kitty = true
	return cursorTo(t, m, "four.png")
}

// The viewer shows a picture as placeholders and sends it once; it is deleted when the
// viewer closes, and the panel's once quick view goes.
func TestKittyViewerSendsAndDeletes(t *testing.T) {
	m := kittyModel(t, 80, 24)
	m, raw := sendRaw(t, m, press(tea.KeyF3))
	p := m.modals[len(m.modals)-1].(previewModal)
	width, height := previewArea(&m)
	// A square picture in the text area under its line, 10×20 pixels a cell
	if p.placed == nil || p.placed.rows != height-1 || p.placed.cols != 2*(height-1) || p.placed.cols > width {
		t.Fatalf("placed %d×%d in %d×%d", p.placed.cols, p.placed.rows, width, height)
	}
	id, cols, rows := p.placed.id, p.placed.cols, p.placed.rows
	head := fmt.Sprintf("\x1b_Gf=100,q=2,i=%d,U=1,c=%d,r=%d,a=T;", id, cols, rows)
	if !strings.HasPrefix(raw, head) || strings.Count(raw, "\x1b_G") != 1 {
		t.Errorf("sent %q", raw)
	}
	if !strings.Contains(m.render(), cellRun(rows-1, cols)) {
		t.Error("no grid drawn")
	}
	m, raw = sendRaw(t, m, key('w')) // A key that changes nothing sends nothing
	if raw != "" {
		t.Errorf("sent again: %q", raw)
	}
	if got := m.graphicsGoodbye(); got != kittyDelete(id, false) {
		t.Errorf("goodbye %q", got)
	}
	m, raw = sendRaw(t, m, press(tea.KeyEscape))
	if raw != kittyDelete(id, false) || len(m.kitty.sent) != 0 || m.graphicsGoodbye() != "" {
		t.Errorf("closed: %q, %v", raw, m.kitty.sent)
	}

	m, raw = sendRaw(t, m, ctrlQ)
	if m.panel.placed == nil || !strings.Contains(raw, "a=T") {
		t.Fatalf("quick view: %q", raw)
	}
	id = m.panel.placed.id
	m, raw = sendRaw(t, m, press(tea.KeyDown)) // To notes.txt
	if raw != kittyDelete(id, false) || m.panel.placed != nil {
		t.Errorf("moved on: %q", raw)
	}
	m, raw = sendRaw(t, m, press(tea.KeyUp)) // Back: from the cache, sent again
	if m.panel.placed == nil || m.panel.placed.id != id || !strings.Contains(raw, "a=T") {
		t.Errorf("back: %q", raw)
	}
	m.resendImages() // After a program ran in the terminal
	m, raw = sendRaw(t, m, press(tea.KeyRight))
	if !strings.Contains(raw, kittyDelete(id, false)+"\x1b_Gf=100") {
		t.Errorf("resend: %q", raw)
	}
	m.quitting = true
	m.panel = sidePanel{}
	if m.syncImages() != nil || m.graphicsGoodbye() != kittyDelete(id, false) {
		t.Error("quitting")
	}
}

// A box smaller than the grid, or a terminal whose colours changed, gets the half blocks.
func TestKittyFallsBackToHalfBlocks(t *testing.T) {
	hb := halfBlockImage{px: image.NewRGBA(image.Rect(0, 0, 2, 2))}
	k := &kittyImage{halfBlockImage: hb, cols: 10, rows: 5, id: 99}
	lines, placed := imageLines([]string{"Image"}, k, graphicsSpec{kitty: true}, 10, 6)
	if placed != k || len(lines) != 6 {
		t.Errorf("placed %v, %q", placed, lines)
	}
	for _, g := range []graphicsSpec{{}, {kitty: true, indexed: true}} {
		lines, placed = imageLines([]string{"Image"}, k, g, 10, 6)
		if placed != nil || !strings.Contains(strings.Join(lines, ""), "▀") {
			t.Errorf("%+v: placed %v, %q", g, placed, lines)
		}
	}
	lines, placed = imageLines(nil, k, graphicsSpec{kitty: true}, 9, 6)
	if placed != nil || !strings.Contains(strings.Join(lines, ""), "▀") {
		t.Errorf("narrow: %q", lines)
	}
}

// The placeholder lines fill their cells exactly: the screen is as wide as the terminal.
func TestGoldenKittyViewer(t *testing.T) {
	for _, tt := range []struct {
		name  string
		quick bool
	}{{"viewer", false}, {"quick", true}} {
		t.Run(tt.name, func(t *testing.T) {
			m := kittyModel(t, 60, 16)
			k := press(tea.KeyF3)
			if tt.quick {
				k = ctrlQ
			}
			m = send(t, m, k)
			out := frame(m)
			if !strings.ContainsRune(out, kitty.Placeholder) {
				t.Fatalf("no grid:\n%s", out)
			}
			for i, l := range strings.Split(ansi.Strip(m.render()), "\n") {
				if w := ansi.StringWidth(l); w != 60 {
					t.Errorf("line %d is %d cells: %q", i, w, l)
				}
			}
			golden.RequireEqual(t, out)
		})
	}
}

// Text from a file or a name never draws a placeholder, so it cannot show a picture sent.
func TestKittyPlaceholderNotFromFiles(t *testing.T) {
	dir := t.TempDir()
	evil := "\U0010EEEE̅̅\x1b[38;2;0;0;1m\U0010EEEE"
	for name, body := range map[string]string{"a" + evil + ".txt": "x", "b.txt": evil + "\n" + evil, "c.md": "# " + evil + "\n\n`" + evil + "`"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestModel(t, dir, dir)
	m.env.kitty = true
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})
	for _, name := range []string{"a" + evil + ".txt", "b.txt", "c.md"} {
		m = cursorTo(t, m, name)
		for _, k := range []tea.Msg{press(tea.KeyF3), press(tea.KeyEscape), ctrlQ} {
			m = send(t, m, k)
			if out := m.render(); strings.ContainsRune(out, kitty.Placeholder) {
				t.Errorf("%q: a placeholder drawn", name)
			}
		}
		m = send(t, m, ctrlQ)
	}
	if len(m.kitty.sent) != 0 {
		t.Error("an image sent")
	}
}

// The cell size is asked for only where the Kitty protocol may be used, and goes into the
// requests' options.
func TestKittyCellSize(t *testing.T) {
	saved := readCellSize
	t.Cleanup(func() { readCellSize = saved })
	readCellSize = func() (int, int) { return 9, 18 }
	m := newModel("/", "/")
	if m.cellSizeCmd() != nil {
		t.Error("asked on a terminal without the protocol")
	}
	m.env.kitty = true
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	if g := m.graphics(); g.cellW != 9 || g.cellH != 18 {
		t.Errorf("%+v", g)
	}
}

// sendHolding is send that holds back the writes to the terminal: they are returned, not
// handed to Update, as if Bubble Tea had not written them yet.
func sendHolding(t *testing.T, m model, msg tea.Msg) (model, []tea.RawMsg) {
	t.Helper()
	var held []tea.RawMsg
	m = sendDropping(t, m, msg, func(msg tea.Msg) bool {
		r, ok := msg.(tea.RawMsg)
		if ok {
			held = append(held, r)
		}
		return ok
	})
	return m, held
}

// One write at a time: a deletion decided while a send is on its way goes out after it.
func TestKittyWritesInOrder(t *testing.T) {
	m := kittyModel(t, 80, 24)
	m, held := sendHolding(t, m, press(tea.KeyF3))
	if len(held) != 1 || !strings.Contains(fmt.Sprint(held[0].Msg), "a=T") {
		t.Fatalf("held %v", len(held))
	}
	id := m.modals[len(m.modals)-1].(previewModal).placed.id
	m, more := sendHolding(t, m, press(tea.KeyEscape))
	if len(more) != 0 || len(m.kitty.queue) != 1 {
		t.Fatalf("a second write while one is on its way: %d, queue %d", len(more), len(m.kitty.queue))
	}
	if got := m.graphicsGoodbye(); got != kittyDelete(id, false) {
		t.Errorf("goodbye with the deletion queued: %q", got)
	}
	m, raw := sendRaw(t, m, held[0]) // Written (sendRaw records it too): the deletion follows
	if raw != fmt.Sprint(held[0].Msg)+kittyDelete(id, false) || m.kitty.writing || len(m.kitty.queue) != 0 {
		t.Errorf("after: %q", raw)
	}
}

// After a program ran, an image no longer placed is deleted, and one still placed is
// deleted and sent again.
func TestKittyStaleImages(t *testing.T) {
	m := kittyModel(t, 80, 24)
	m, _ = sendRaw(t, m, ctrlQ)
	k := m.panel.placed
	if k == nil {
		t.Fatal("not placed")
	}
	_ = programExitedMsg{}.apply(&m)
	if !m.kitty.stale {
		t.Fatal("programExitedMsg leaves the images as sent")
	}
	gone := m
	gone.panel.placed = nil // The cursor moved on in the same Update
	if raw := fmt.Sprint(gone.syncImages()().(tea.RawMsg).Msg); raw != kittyDelete(k.id, false) {
		t.Errorf("moved on: %q", raw)
	}
	if raw := fmt.Sprint(m.syncImages()().(tea.RawMsg).Msg); raw != kittyDelete(k.id, false)+string(k.transmit) {
		t.Errorf("still placed: %q", raw[:min(len(raw), 80)])
	}
	if m.kitty.stale {
		t.Error("still stale")
	}
}

// Two different pictures never share an id on screen: the second is drawn in half blocks.
func TestKittySameIDPlacedOnce(t *testing.T) {
	m := kittyModel(t, 80, 24)
	m, _ = sendRaw(t, m, ctrlQ)
	k := m.panel.placed
	other := &kittyImage{halfBlockImage: halfBlockImage{px: image.NewRGBA(image.Rect(0, 0, 2, 2))}, cols: 2, rows: 1, id: k.id}
	lines, placed := m.pictureLines(nil, other, nil, 10, 4)
	if placed != nil || strings.ContainsRune(strings.Join(lines, ""), kitty.Placeholder) {
		t.Errorf("placed %v, %q", placed, lines)
	}
	if _, placed := m.pictureLines(nil, other, k, 10, 4); placed != other {
		t.Error("its own id refused: the picture it replaces had it")
	}
	if _, placed := m.pictureLines(nil, k, nil, 80, 40); placed != k {
		t.Error("the same picture refused")
	}
	m.panel.placed = other
	m.modals = append(m.modals, previewModal{placed: k})
	if got := m.placedImages(); len(got) != 1 || got[k.id] != k {
		t.Errorf("%v", got)
	}
}

// Quick view's picture is deleted when the panel turns to info or goes.
func TestKittyPanelModes(t *testing.T) {
	for _, keys := range [][]tea.Msg{{ctrlL}, {ctrlQ}} {
		m := kittyModel(t, 80, 24)
		m, _ = sendRaw(t, m, ctrlQ)
		id := m.panel.placed.id
		var raw string
		for _, k := range keys {
			m, raw = sendRaw(t, m, k)
		}
		if raw != kittyDelete(id, false) || len(m.kitty.sent) != 0 {
			t.Errorf("%v: %q", keys, raw)
		}
	}
}

// A new cell size or colour profile asks for the pictures shown again: the viewer's and
// quick view's.
func TestKittyGraphicsChangeRefits(t *testing.T) {
	m := kittyModel(t, 80, 24)
	m, _ = sendRaw(t, m, ctrlQ)
	m, _ = sendRaw(t, m, press(tea.KeyF3))
	viewer := func() *kittyImage { return m.modals[len(m.modals)-1].(previewModal).placed }
	before, quick := viewer(), m.panel.placed
	var raw string
	m, raw = sendRaw(t, m, cellSizeMsg{width: 8, height: 16})
	if viewer() == before || m.panel.placed == quick {
		t.Fatalf("not asked again: %+v", viewer())
	}
	if !strings.Contains(raw, kittyDelete(before.id, false)) || !strings.Contains(raw, kittyDelete(quick.id, false)) || strings.Count(raw, "a=T") != 2 {
		t.Errorf("raw %q", raw)
	}
	m, _ = sendRaw(t, m, tea.ColorProfileMsg{Profile: colorprofile.ANSI256})
	if v := viewer(); v == nil || !v.indexed || m.panel.placed == nil || !m.panel.placed.indexed {
		t.Errorf("256 colours: %+v", v)
	}
	m, raw = sendRaw(t, m, tea.ColorProfileMsg{Profile: colorprofile.ANSI})
	if viewer() != nil || m.panel.placed != nil || strings.Count(raw, "a=d") != 2 || len(m.kitty.sent) != 0 {
		t.Errorf("16 colours: %q", raw)
	}
}

// Every diacritic a grid may use joins its placeholder: one cell, however measured.
func TestKittyDiacriticsAreOneCell(t *testing.T) {
	for i := range kittyMaxCells {
		cell := string([]rune{kitty.Placeholder, kitty.Diacritic(i), kitty.Diacritic(i), kitty.Diacritic(min(i, 255))})
		if ansi.StringWidth(cell) != 1 || ansi.StringWidthWc(cell) != 1 {
			t.Errorf("diacritic %d (%U): %d, %d cells", i, kitty.Diacritic(i), ansi.StringWidth(cell), ansi.StringWidthWc(cell))
		}
	}
}

// What a Session's host may ask of a picture: more pixels than a terminal gets, no side
// over a length, and a PNG that is not compressed. With none asked, a picture is sent as
// twin-fm always sent it: the same size and the same bytes.
func TestKittyPictureLimits(t *testing.T) {
	for _, tt := range []struct {
		w, h, dw, dh       int // The picture, and the size it is shown at
		maxPixels, maxSide int
		tw, th             int // The size it is sent at
	}{
		{4000, 3000, 4000, 3000, 0, 0, 1672, 1254},          // twin-fm: 2^21 pixels
		{4000, 3000, 4000, 3000, -5, -5, 1672, 1254},        // Nothing asked, however it is written
		{4000, 3000, 1200, 900, 0, 0, 1200, 900},            // Under them: as it is shown
		{640, 480, 2560, 1920, 1 << 23, 4096, 640, 480},     // Never enlarged, whatever is asked
		{4000, 3000, 3840, 2160, 1 << 23, 4096, 3840, 2160}, // A 4K window's pixels: as it is shown
		{8000, 6000, 8000, 6000, 1 << 23, 0, 3344, 2508},    // 2^23 pixels
		{9000, 1000, 9000, 1000, 1 << 23, 0, 8688, 965},     // Under 2^23, with a side of any length
		{9000, 1000, 9000, 1000, 1 << 23, 4096, 4096, 454},  // A side of 4096 at most
		{1000, 9000, 1000, 9000, 1 << 23, 4096, 454, 4096},  // Either side
		{5000, 4000, 5000, 4000, 1 << 24, 4096, 4096, 3276}, // The side, where the pixels allow more
		{4000, 3000, 4000, 3000, 0, 1000, 1000, 750},        // A side alone, under twin-fm's pixels
		{3000, 1, 3000, 1, 0, 100, 100, 1},                  // Never less than a pixel
	} {
		tw, th := sendSize(tt.w, tt.h, tt.dw, tt.dh, tt.maxPixels, tt.maxSide)
		if tw != tt.tw || th != tt.th {
			t.Errorf("%d×%d shown at %d×%d, %d pixels and a side of %d at most: sent at %d×%d, want %d×%d", tt.w, tt.h, tt.dw, tt.dh, tt.maxPixels, tt.maxSide, tw, th, tt.tw, tt.th)
		}
	}

	saved := kittyNextID.Load()
	t.Cleanup(func() { kittyNextID.Store(saved) })
	img := image.NewNRGBA(image.Rect(0, 0, 2400, 1600))
	for y := range 1600 {
		for x := range 2400 {
			img.SetNRGBA(x, y, color.NRGBA{uint8(x*7 + y), uint8(y*3 + x/5), uint8((x * y) >> 6), uint8(200 + (x+y)%56)})
		}
	}
	bg := color.RGBA{22, 24, 29, 255}
	ctx := context.Background()
	const cols, rows = 150, 60 // 2400×1920 pixels of 16×32: the picture fills its width, 2400×1600
	sent := func(g graphicsSpec) (k *kittyImage, data []byte, cfg image.Config) {
		t.Helper()
		kittyNextID.Store(1000)
		k, err := newKittyImage(ctx, img, halfBlockImage{}, cols, rows, g, bg)
		if err != nil {
			t.Fatal(err)
		}
		data = sentPNG(t, k.transmit)
		if cfg, err = png.DecodeConfig(bytes.NewReader(data)); err != nil {
			t.Fatal(err)
		}
		return k, data, cfg
	}
	// twin-fm's: at most 2^21 pixels, compressed for speed; the very bytes of the picture
	// scaled as ever and written as ever.
	plain := graphicsSpec{kitty: true, cellW: 16, cellH: 32}
	k, data, cfg := sent(plain)
	if cfg.Width != 1773 || cfg.Height != 1182 || k.cols != 150 || k.rows != 50 {
		t.Fatalf("twin-fm's: %d×%d pixels in %d×%d cells", cfg.Width, cfg.Height, k.cols, k.rows)
	}
	var want bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.BestSpeed}).Encode(&want, fitImage(img, 1773, 1182, bg)); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, want.Bytes()) || !bytes.Equal(k.transmit, kittyTransmit(k.id, 150, 50, want.Bytes(), false)) {
		t.Errorf("twin-fm's picture is not the bytes it was: %d bytes of PNG, want %d", len(data), want.Len())
	}
	// A window's: its own pixels, the same grid, the same pixels whether compressed or not.
	large := plain
	large.maxPixels, large.maxSide = 1<<23, 4096
	k, data, cfg = sent(large)
	if cfg.Width != 2400 || cfg.Height != 1600 || k.cols != 150 || k.rows != 50 || len(data) >= 3*2400*1600 {
		t.Errorf("a window's: %d×%d pixels in %d×%d cells, %d bytes", cfg.Width, cfg.Height, k.cols, k.rows, len(data))
	}
	raw := large
	raw.uncompressed = true
	_, uncompressed, cfg := sent(raw)
	if cfg.Width != 2400 || cfg.Height != 1600 || len(uncompressed) < 3*2400*1600 || len(uncompressed) > 4*2400*1600+1<<20 {
		t.Errorf("not compressed: %d×%d pixels in %d bytes", cfg.Width, cfg.Height, len(uncompressed))
	}
	a, errA := png.Decode(bytes.NewReader(data))
	b, errB := png.Decode(bytes.NewReader(uncompressed))
	if errA != nil || errB != nil || !bytes.Equal(a.(*image.RGBA).Pix, b.(*image.RGBA).Pix) {
		t.Errorf("the picture differs with the compression: %v, %v", errA, errB)
	}
	side := plain
	side.maxSide = 1000
	if _, _, cfg = sent(side); cfg.Width != 999 || cfg.Height != 666 { // 1000×666 asked, and its shape kept
		t.Errorf("a side of 1000 at most: %d×%d", cfg.Width, cfg.Height)
	}
	// Each is a picture of its own to the preview cache, and twin-fm's key is what it was.
	if plain == large || large == raw || plain != (graphicsSpec{kitty: true, cellW: 16, cellH: 32}) {
		t.Error("the options do not tell the pictures apart")
	}
}
