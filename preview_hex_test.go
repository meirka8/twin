package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
)

// allBytes is every byte value once, in order.
func allBytes() []byte {
	b := make([]byte, 256)
	for i := range b {
		b[i] = byte(i)
	}
	return b
}

// The rows: as many bytes as the width takes, the offset widening past 4 GiB, a short last
// row aligned, '.' for whatever is not printable ASCII.
func TestHexLayout(t *testing.T) {
	for _, c := range []struct {
		width int
		size  int64
		per   int
		dig   int
	}{
		{200, 100, 16, 8}, {67, 100, 16, 8}, {66, 100, 8, 8}, {39, 100, 8, 8}, {38, 100, 4, 8},
		{25, 100, 4, 8}, {24, 100, 2, 8}, {15, 100, 1, 8}, {14, 100, 2, 8}, {0, 100, 1, 8},
		{200, 1 << 32, 16, 8}, {200, 1<<32 + 1, 16, 9}, {200, 1 << 40, 16, 10}, {67, 1<<32 + 1, 8, 9},
	} {
		l := newHexLayout(c.width, c.size)
		if l.perRow != c.per || l.digits != c.dig {
			t.Errorf("width %d, size %d: %d per row, %d digits; want %d, %d", c.width, c.size, l.perRow, l.digits, c.per, c.dig)
		}
		if (l.perRow > 1 || !l.noText) && l.width() > c.width {
			t.Errorf("width %d: a row takes %d", c.width, l.width())
		}
	}

	data := []byte("Hello, \x1b]0;x\x07\x00\xff\x7fworld!")
	got := newHexLayout(80, int64(len(data))).rows(data, 0, hexPaint{})
	want := []string{
		"00000000: 4865 6c6c 6f2c 201b 5d30 3b78 0700 ff7f  Hello, .]0;x....",
		"00000010: 776f 726c 6421                           world!",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if row := (hexLayout{perRow: 16, digits: 9}).row([]byte("ab"), 1<<32, hexPaint{}); !strings.HasPrefix(row, "100000000: 6162 ") {
		t.Errorf("past 4 GiB: %q", row)
	}
	if row := (hexLayout{perRow: 1, digits: 8}).row([]byte{0}, 3, hexPaint{}); row != "00000003: 00  ." {
		t.Errorf("one per row: %q", row)
	}
	if l := newHexLayout(14, 100); !l.noText || l.row([]byte{0x41}, 0, hexPaint{}) != "00000000: 41" {
		t.Errorf("too narrow for the ASCII column: %+v, %q", l, l.row([]byte{0x41}, 0, hexPaint{}))
	}
}

// Every line of a hex document, coloured, and of its pages holds nothing but text and SGR,
// whatever the file holds; the note on a file that shrank too.
func TestHexLinesAreInert(t *testing.T) {
	dir := t.TempDir()
	hostile := []byte(strings.Repeat("\x1b]52;c;cHduZWQ=\x07\x1b[2J\x9b31m\u202e", 3000))
	hostile = append(hostile, allBytes()...)
	if err := os.WriteFile(filepath.Join(dir, "evil"), hostile, 0o644); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)
	st := m.styles
	req := previewRequest{source: localFS{}, file: listLocal(t, dir)["evil"], width: 80, styles: &st}
	msg := newPreviewRunner().start(slotViewer, 1, req)().(previewDoneMsg)
	if msg.err != nil || msg.doc.kind != hexKind || msg.doc.pager == nil {
		t.Fatalf("kind %s, pager %v, %v", msg.doc.kind, msg.doc.pager, msg.err)
	}
	lines := append([]string(nil), msg.doc.lines...)
	pager := msg.doc.pager
	if err := os.Truncate(filepath.Join(dir, "evil"), int64(len(hostile)/2)); err != nil {
		t.Fatal(err)
	}
	for from := 0; from < pager.lines(); from += pageLines {
		page, err := pager.fetch(context.Background(), from, pageLines)
		if err != nil {
			t.Fatal(err)
		}
		lines = append(lines, page...)
	}
	colored := false
	for _, l := range lines {
		if !onlySGR(l) {
			t.Fatalf("not inert: %q", l)
		}
		colored = colored || strings.Contains(l, "\x1b[")
	}
	if !colored {
		t.Error("no colour at all: the styles were not used")
	}
}

// writeSparse makes a file of size bytes, holes but for data at offset at.
func writeSparse(t *testing.T, path string, size, at int64, data string) {
	t.Helper()
	f, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := f.Truncate(size); err != nil {
		t.Skipf("no sparse file here: %v", err)
	}
	if _, err := f.WriteAt([]byte(data), at); err != nil {
		t.Fatal(err)
	}
}

// A file past 4 GiB: the offsets have nine digits, and the pager reads its last rows there.
func TestHexOffsetsPast4GiB(t *testing.T) {
	dir := t.TempDir()
	const size = 1<<32 + 40
	writeSparse(t, filepath.Join(dir, "big"), size, 1<<32+16, "far away")
	req := previewRequest{source: localFS{}, file: listLocal(t, dir)["big"], width: 80}
	msg := newPreviewRunner().start(slotViewer, 1, req)().(previewDoneMsg)
	if msg.err != nil || msg.doc.pager == nil {
		t.Fatalf("pager %v, %v", msg.doc.pager, msg.err)
	}
	if !strings.HasPrefix(msg.doc.lines[0], "000000000: 0000 ") || !msg.doc.partial {
		t.Fatalf("head: %q, partial %v", msg.doc.lines[0], msg.doc.partial)
	}
	p := msg.doc.pager
	if p.lines() != (size+15)/16 {
		t.Fatalf("%d lines", p.lines())
	}
	last, err := p.fetch(context.Background(), p.lines()-4, pageLines)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"0fffffff0: 0000 0000 0000 0000 0000 0000 0000 0000  ................",
		"100000000: 0000 0000 0000 0000 0000 0000 0000 0000  ................",
		"100000010: 6661 7220 6177 6179 0000 0000 0000 0000  far away........",
		"100000020: 0000 0000 0000 0000                      ........", // 40 bytes past 4 GiB: a short row
	}
	got := []string{}
	for _, l := range last {
		got = append(got, ansi.Strip(l))
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// The pager reopens the file for each fetch: one that shrank shows what it has and, on every
// row past it, where it ends now; one replaced since is refused; none stays open.
func TestHexPagerFileShrinks(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "data.bin")
	if err := os.WriteFile(path, []byte(strings.Repeat("\x00abcdefghijklmn\x01", 40000/16)), 0o644); err != nil {
		t.Fatal(err)
	}
	req := previewRequest{source: localFS{}, file: listLocal(t, dir)["data.bin"], width: 80}
	msg := newPreviewRunner().start(slotViewer, 1, req)().(previewDoneMsg)
	p := msg.doc.pager
	if p == nil || p.lines() != 2500 || len(msg.doc.lines) != hexHeadBytes/16 {
		t.Fatalf("pager %v, %d head lines", p, len(msg.doc.lines))
	}
	if err := os.Truncate(path, 20000); err != nil {
		t.Fatal(err)
	}
	page, err := p.fetch(context.Background(), 2*pageLines, pageLines) // Bytes 16384 to 24576
	if err != nil {
		t.Fatal(err)
	}
	rows := (20000 - 16384) / 16
	if len(page) != pageLines || !strings.HasPrefix(page[rows-1], "00004e10: ") || !strings.Contains(page[rows], "The file ends here now: 20K, was 39K") || page[pageLines-1] != page[rows] {
		t.Fatalf("%d lines: %q, then %q", len(page), page[rows-1], page[rows])
	}
	// Past the end, every row says so; the last page has only its own rows.
	if page, err := p.fetch(context.Background(), 4*pageLines, pageLines); err != nil || len(page) != 2500-4*pageLines || !strings.Contains(page[len(page)-1], "ends here now") {
		t.Fatalf("past the end: %d lines, %v", len(page), err)
	}

	// Replaced by another file of the same name.
	swapInFile(t, dir, "data.bin", strings.Repeat("y", 40000))
	if _, err := p.fetch(context.Background(), 0, pageLines); err == nil || !strings.Contains(err.Error(), "changed since it was listed") {
		t.Fatalf("a replaced file: %v", err)
	}
	fds, _ := os.ReadDir("/proc/self/fd")
	for _, fd := range fds {
		if target, _ := os.Readlink(filepath.Join("/proc/self/fd", fd.Name())); strings.HasPrefix(target, dir) {
			t.Errorf("left open: %s", target)
		}
	}
}

// The viewer pages a local file in hex: the first page as it opens, End fetches the last,
// PgDn the pages it reaches.
func TestHexViewerPages(t *testing.T) {
	dir := t.TempDir()
	data := make([]byte, 3*pageLines*16+5)
	for i := range data {
		data[i] = byte(i)
	}
	copy(data[len(data)-5:], "TAIL!")
	if err := os.WriteFile(filepath.Join(dir, "x.bin"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)
	m = send(t, m, tea.WindowSizeMsg{Width: 160, Height: 30}) // 16 bytes a row
	m = send(t, cursorTo(t, m, "x.bin"), press(tea.KeyF3))
	if s := frame(m); !strings.Contains(s, "00000000: 0001 0203") || !strings.Contains(s, "[h] Hex") {
		t.Fatalf("first page:\n%s", s)
	}
	m = send(t, m, press(tea.KeyEnd))
	p := top(m).(previewModal)
	if _, ok := p.pages[3]; !ok || p.total != 3*pageLines+1 {
		t.Fatalf("pages %d of %d lines", len(p.pages), p.total)
	}
	if s := frame(m); !strings.Contains(s, "00006000: 5441 494c 21") || !strings.Contains(s, "TAIL!") {
		t.Fatalf("last page:\n%s", s)
	}
	m = send(t, m, press(tea.KeyHome))
	for range pageLines / 20 {
		m = send(t, m, press(tea.KeyPgDown))
	}
	if _, ok := top(m).(previewModal).pages[1]; !ok {
		t.Fatal("PgDn did not fetch the second page")
	}
}

// h (and F4 in the viewer) shows any file in hex and back; in quick view, h while it has
// the keyboard.
func TestHexToggle(t *testing.T) {
	m := fixtureModel(t)
	m = send(t, cursorTo(t, m, "notes.txt"), press(tea.KeyF3))
	if !strings.Contains(frame(m), "Twin notes") {
		t.Fatalf("text:\n%s", frame(m))
	}
	for _, k := range []tea.Msg{key('h'), press(tea.KeyF4)} {
		m = send(t, m, k)
		if s := frame(m); !strings.Contains(s, "00000000: 5477 696e") || len(m.modals) != 1 {
			t.Fatalf("hex after %v:\n%s", k, s)
		}
		m = send(t, m, k)
		if s := frame(m); !strings.Contains(s, "Twin notes") {
			t.Fatalf("text again after %v:\n%s", k, s)
		}
	}
	m = send(t, m, press(tea.KeyEscape))

	m = send(t, m, ctrlQ)
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, key('h'))
	if got := panelText(m); !strings.Contains(got, "00000000: 5477 696e") {
		t.Fatalf("quick view in hex:\n%s", got)
	}
	// The keyboard back to the pane; hex stays on for "Hebrew" (Right moves nothing in Full
	// mode: the cursor was set).
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, cursorTo(t, m, "שלום עולם.txt"), press(tea.KeyRight))
	if got := panelText(m); !strings.Contains(got, "00000000: 4865 6272") {
		t.Fatalf("the next file:\n%s", got)
	}
	m = send(t, send(t, m, press(tea.KeyTab)), key('h'))
	if got := panelText(m); !strings.Contains(got, "Hebrew") || strings.Contains(got, "00000000") {
		t.Fatalf("text again:\n%s", got)
	}
}

// fixtureBinary is a project with a small binary file.
func fixtureBinary() *fixtureFS {
	b := append([]byte("\x7fELF\x02\x01\x01\x00"), allBytes()[:40]...)
	b = append(b, "\x1b]0;pwned\x07 hello"...)
	return newFixtureFS(map[string]string{
		"/home/user/bin/app":       string(b),
		"/home/user/bin/notes.txt": "x",
		"/home/user/other/x":       "",
	})
}

func TestGoldenHex(t *testing.T) {
	for _, tt := range []struct {
		name          string
		width, height int
		quick         bool
	}{
		{"viewer_80", 80, 24, false},
		{"viewer_40", 40, 16, false},
		{"quick_80", 80, 24, true},
		{"quick_40", 40, 16, true},
		{"viewer_160", 160, 20, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := goldenModel(t, tt.width, tt.height, fixtureBinary(), "/home/user/bin", "/home/user/other")
			k := press(tea.KeyF3)
			if tt.quick {
				k = ctrlQ
			}
			m = send(t, cursorTo(t, m, "app"), k)
			golden.RequireEqual(t, frame(m))
		})
	}
}

func TestGoldenHexANSI(t *testing.T) {
	m := goldenModel(t, 160, 12, fixtureBinary(), "/home/user/bin", "/home/user/other")
	m = send(t, cursorTo(t, m, "app"), press(tea.KeyF3))
	golden.RequireEqual(t, m.render()+"\n")
	for i, l := range strings.Split(m.render(), "\n") {
		if !onlySGR(l) {
			t.Errorf("line %d: %q", i, l)
		}
	}
}

// A hex document is made for its width: quick view makes it again for a new size, and the
// viewer cuts its rows rather than wrap them.
func TestHexFollowsTheSize(t *testing.T) {
	m := goldenModel(t, 160, 20, fixtureBinary(), "/home/user/bin", "/home/user/other")
	m = send(t, cursorTo(t, m, "app"), ctrlQ)
	if got := panelText(m); !strings.Contains(got, "00000000: 7f45 4c46 0201 0100 0001 0203 0405 0607  .ELF") {
		t.Fatalf("16 a row:\n%s", got)
	}
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})
	if got := panelText(m); !strings.Contains(got, "00000000: 7f45 4c46  .ELF") || strings.Contains(got, "0201 0100 0001") {
		t.Fatalf("4 a row:\n%s", got)
	}
	m = send(t, send(t, m, ctrlQ), press(tea.KeyF3))
	m = send(t, m, tea.WindowSizeMsg{Width: 40, Height: 20})
	if s := frame(m); !strings.Contains(s, "║  00000000: 7f45  ║") || !strings.Contains(s, "║  00000004: 0201  ║") {
		t.Fatalf("cut in the viewer:\n%s", s)
	}
}

// swapInFile puts a new file with content at dir/name, renamed over the old one, so that
// the two never share an inode.
func swapInFile(t *testing.T, dir, name, content string) {
	t.Helper()
	writeFiles(t, dir, content, name+".new")
	if err := os.Rename(filepath.Join(dir, name+".new"), filepath.Join(dir, name)); err != nil {
		t.Fatal(err)
	}
}

// hexFile writes n bytes of pattern to dir/name.
func hexFile(t *testing.T, dir, name string, n int, b byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(strings.Repeat(string(rune(b)), n)), 0o644); err != nil {
		t.Fatal(err)
	}
}

// A link's listing is the link's: the pager takes the file the head was read from, and
// refuses another put in its place since.
func TestHexPagerThroughALink(t *testing.T) {
	dir := t.TempDir()
	hexFile(t, dir, "target", 40000, 'a')
	if err := os.Symlink("target", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	req := previewRequest{source: localFS{}, file: listLocal(t, dir)["link"], width: 80, opts: previewOptions{hex: true}}
	msg := newPreviewRunner().start(slotViewer, 1, req)().(previewDoneMsg)
	if msg.err != nil || msg.doc.pager == nil || msg.doc.pager.lines() != 2500 {
		t.Fatalf("pager %v, %v", msg.doc.pager, msg.err)
	}
	if page, err := msg.doc.pager.fetch(context.Background(), 0, 2); err != nil || !strings.HasSuffix(page[1], "aaaaaaaaaaaaaaaa") {
		t.Fatalf("%q, %v", page, err)
	}
	swapInFile(t, dir, "target", strings.Repeat("b", 40000))
	if _, err := msg.doc.pager.fetch(context.Background(), 0, 2); err == nil {
		t.Fatal("paged another file than the one previewed")
	}
}

// A pager that cannot be made leaves the head (all of it here) in hex, told and not cached,
// rather than an empty document: here the file was replaced since it was listed.
func TestHexPagerFailureKeepsTheHead(t *testing.T) {
	dir := t.TempDir()
	hexFile(t, dir, "data.bin", 40000, 0)
	listed := listLocal(t, dir)["data.bin"]
	swapInFile(t, dir, "data.bin", strings.Repeat("\x00\x01", 20000))
	r := newPreviewRunner()
	req := previewRequest{source: localFS{}, file: listed, width: 80}
	msg := r.start(slotViewer, 1, req)().(previewDoneMsg)
	if !msg.kept || msg.err == nil || !strings.Contains(msg.err.Error(), "changed since it was listed") {
		t.Fatalf("kept %v, %v", msg.kept, msg.err)
	}
	if msg.doc.kind != hexKind || msg.doc.pager != nil || len(msg.doc.lines) != 40000/16 {
		t.Fatalf("kind %s, pager %v, %d lines", msg.doc.kind, msg.doc.pager, len(msg.doc.lines))
	}
	if _, ok := r.lookup(req); ok {
		t.Error("cached a document with an error")
	}

	// In the viewer: the head shows, and the error is told.
	m := newTestModel(t, dir, dir)
	m.leftPane.files = append(m.leftPane.files, listed)
	m.leftPane.cursor = len(m.leftPane.files) - 1
	m = send(t, m, press(tea.KeyF3))
	if s := frame(m); !strings.Contains(s, "00000000: 0001") || len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "changed since") {
		t.Fatalf("viewer:\n%s", s)
	}
}

// The local sources the pager reads through: the trash's and a search's.
func TestHexPagerOnLocalBackedSources(t *testing.T) {
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "sub")
	hexFile(t, filepath.Join(root, "sub"), "found.bin", 40000, 'z')
	f := listLocal(t, filepath.Join(root, "sub"))["found.bin"]

	spec := findSpec{root: root, name: ".bin"}
	fm, _ := spec.compile()
	s := newSearch(spec, fm, "")
	st, err := statx(filepath.Join(root, "sub"), true)
	if err != nil {
		t.Fatal(err)
	}
	s.add([]foundItem{{path: f.Path, dir: statxKey(st)}})
	files, err := s.List(s.top)
	if err != nil || len(files) != 1 {
		t.Fatalf("%d results, %v", len(files), err)
	}
	for name, req := range map[string]previewRequest{
		"search": {source: s, file: files[0], width: 80, opts: previewOptions{hex: true}},
		"trash":  {source: trashSource{}, file: f, width: 80, opts: previewOptions{hex: true}},
	} {
		msg := newPreviewRunner().start(slotViewer, 1, req)().(previewDoneMsg)
		if msg.err != nil || msg.doc.pager == nil {
			t.Fatalf("%s: pager %v, %v", name, msg.doc.pager, msg.err)
		}
		page, err := msg.doc.pager.fetch(context.Background(), 2400, pageLines)
		if err != nil || len(page) != 100 || !strings.HasSuffix(page[99], "zzzzzzzzzzzzzzzz") {
			t.Fatalf("%s: %d lines, %v", name, len(page), err)
		}
	}
}

// With hex on, quick view still shows a folder's summary and an empty file as empty.
func TestQuickViewHexOnFoldersAndEmptyFiles(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "folder")
	writeFiles(t, filepath.Join(dir, "folder"), "x", "inside")
	writeFiles(t, dir, "", "empty")
	writeFiles(t, dir, "data", "full")
	m := newTestModel(t, dir, dir)
	m = send(t, cursorTo(t, m, "full"), ctrlQ)
	m = send(t, send(t, m, press(tea.KeyTab)), key('h')) // Hex on, over a file it shows
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, cursorTo(t, m, "empty"), press(tea.KeyTab))
	m = send(t, m, key('h')) // Not for an empty file: hex stays on, nothing toggles
	if got := panelText(m); !m.panel.hex || !strings.Contains(got, "(empty file)") {
		t.Fatalf("empty file:\n%s", got)
	}
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, cursorTo(t, m, "folder"), press(tea.KeyRight))
	if got := panelText(m); !strings.Contains(got, "0 folders, 1 file") || !strings.Contains(got, "inside") {
		t.Fatalf("folder:\n%s", got)
	}
}

// The viewer asks again for a hex document at a new width, wider too, keeping the scroll;
// h keeps the scroll as well. A text document is only wrapped again.
func TestHexViewerRefits(t *testing.T) {
	dir := t.TempDir()
	data := make([]byte, 4096)
	for i := range data {
		data[i] = byte(i)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.bin"), data, 0o644); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)
	m = send(t, cursorTo(t, m, "x.bin"), press(tea.KeyF3)) // 84 wide: 4 a row
	for range 10 {
		m = send(t, m, press(tea.KeyDown))
	}
	if s := frame(m); !strings.Contains(s, "  00000028: 2829 2a2b  ") {
		t.Fatalf("4 a row, scrolled:\n%s", s)
	}
	m = send(t, m, tea.WindowSizeMsg{Width: 160, Height: 28})
	p := top(m).(previewModal)
	if p.scrollY != 10 || !strings.Contains(frame(m), "  000000a0: a0a1 a2a3 a4a5 a6a7 a8a9 aaab acad aeaf  ") {
		t.Fatalf("16 a row at line %d:\n%s", p.scrollY, frame(m))
	}
	m = send(t, m, key('h'))
	m = send(t, m, key('h'))
	if p := top(m).(previewModal); p.scrollY != 10 {
		t.Fatalf("h moved the scroll to %d", p.scrollY)
	}
}

// The hint shows the keys that apply and gives way to an error or a notice.
func TestViewerHint(t *testing.T) {
	m := fixtureModel(t)
	m = send(t, cursorTo(t, m, "notes.txt"), press(tea.KeyF3))
	if got := ansi.Strip(m.statusBarView()); !strings.Contains(got, "[h] Hex  [r] Raw  [w] Wrap  [Esc] Close") {
		t.Fatalf("hint %q", got)
	}
	m.toast = "something failed"
	if got := ansi.Strip(m.statusBarView()); !strings.Contains(got, "something failed") {
		t.Fatalf("toast %q", got)
	}
	m.toast, m.notice = "", "a notice"
	if got := ansi.Strip(m.statusBarView()); !strings.Contains(got, "a notice") {
		t.Fatalf("notice %q", got)
	}
	saved := viewerKeys
	t.Cleanup(func() { viewerKeys = saved })
	viewerKeys = append(viewerKeys[:len(viewerKeys):len(viewerKeys)], viewerKey{keys: "z", short: "Never", applies: func(*model, previewModal) bool { return false }})
	m.notice = ""
	if got := ansi.Strip(m.statusBarView()); strings.Contains(got, "Never") {
		t.Fatalf("a key that does not apply: %q", got)
	}
}

// The viewer says an empty file is empty, as quick view does, and h does nothing there: no
// hint for it, no hex view.
func TestViewerEmptyFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "", "empty")
	m := newTestModel(t, dir, dir)
	m = send(t, cursorTo(t, m, "empty"), press(tea.KeyF3))
	if got := viewed(m); got != "(empty file)" {
		t.Fatalf("viewer %q", got)
	}
	if got := ansi.Strip(m.statusBarView()); strings.Contains(got, "[h]") {
		t.Errorf("hint %q", got)
	}
	m = send(t, m, key('h'))
	if p := top(m).(previewModal); p.hex || viewed(m) != "(empty file)" {
		t.Errorf("h on an empty file: hex %v, %q", p.hex, viewed(m))
	}
}

// The viewer's top border names the file, cut in the middle to fit, safe to draw; a box too
// narrow keeps its plain line.
func TestViewerTitle(t *testing.T) {
	dir := t.TempDir()
	long := "a-rather-long-name-of-a-file-\x1b]0;x\x07-that-goes-on.txt"
	writeFiles(t, dir, "text", "notes.txt", long)
	m := newTestModel(t, dir, dir)
	m = send(t, cursorTo(t, m, "notes.txt"), press(tea.KeyF3))
	w, h := m.activePane().boxSize()
	top0 := func(m model) string {
		first, _, _ := strings.Cut(ansi.Strip(top(m).paneView(&m, w, h)), "\n")
		return first
	}
	if got := top0(m); !strings.HasPrefix(got, "╔═ notes.txt ═") || ansi.StringWidth(got) != w {
		t.Errorf("title %q, %d cells of %d", got, ansi.StringWidth(got), w)
	}
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, cursorTo(t, m, long), press(tea.KeyF3))
	got := top0(m)
	if !strings.Contains(got, "…") || strings.ContainsRune(got, 0x1b) || !strings.Contains(got, ".txt ") || ansi.StringWidth(got) != w {
		t.Errorf("long title %q", got)
	}
	m = send(t, m, tea.WindowSizeMsg{Width: 20, Height: 5})
	w, h = m.activePane().boxSize()
	if got := top(m).paneView(&m, w, h); ansi.StringWidth(strings.Split(ansi.Strip(got), "\n")[0]) != w {
		t.Errorf("tiny: %q", got)
	}
}

// While quick view has the keyboard, the status line shows the viewer keys that apply to
// its document, with Esc as Back; info shows Esc alone.
func TestQuickViewHint(t *testing.T) {
	m := fixtureModel(t)
	m = send(t, cursorTo(t, m, "notes.txt"), ctrlQ)
	if got := ansi.Strip(m.statusBarView()); strings.Contains(got, "[Esc]") {
		t.Fatalf("hint without the keyboard: %q", got)
	}
	m = send(t, m, press(tea.KeyTab))
	if got := ansi.Strip(m.statusBarView()); !strings.Contains(got, "[h] Hex  [r] Raw  [w] Wrap  [Esc] Back") {
		t.Fatalf("hint %q", got)
	}
	m = send(t, m, key('h'))
	if got := ansi.Strip(m.statusBarView()); !strings.Contains(got, "[h] Hex  [Esc] Back") || strings.Contains(got, "[r]") {
		t.Fatalf("hex hint %q", got)
	}
	m.notice = "a notice"
	if got := ansi.Strip(m.statusBarView()); !strings.Contains(got, "a notice") {
		t.Fatalf("notice %q", got)
	}
	m.notice = ""
	m = send(t, m, ctrlL)
	if got := ansi.Strip(m.statusBarView()); strings.TrimSpace(got) != "[Esc] Back" {
		t.Fatalf("info hint %q", got)
	}
	m = send(t, m, press(tea.KeyEscape))
	if got := ansi.Strip(m.statusBarView()); strings.Contains(got, "[Esc]") {
		t.Fatalf("hint after Esc: %q", got)
	}
}

// Quick view reads a document again for a new size only if it was made for its size: a
// text file is wrapped again, without a read.
func TestQuickViewResizeReadsOnlySizedDocuments(t *testing.T) {
	m := fixtureModel(t)
	m = send(t, cursorTo(t, m, "notes.txt"), ctrlQ)
	seq := m.panel.seq
	m = send(t, m, tea.WindowSizeMsg{Width: 100, Height: 24})
	if m.panel.seq != seq || m.panel.sized {
		t.Fatalf("a text file read again: seq %d → %d", seq, m.panel.seq)
	}
	m = send(t, send(t, m, press(tea.KeyTab)), key('h'))
	if !m.panel.sized {
		t.Fatal("a hex document is not sized")
	}
	seq = m.panel.seq
	m = send(t, m, tea.WindowSizeMsg{Width: 160, Height: 24})
	if m.panel.seq == seq || !strings.Contains(panelText(m), "00000000: 5477 696e 206e 6f74 6573 0a0a 436f 7079") {
		t.Fatalf("hex not read again for the new size:\n%s", panelText(m))
	}
}
