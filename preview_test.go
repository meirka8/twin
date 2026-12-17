package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// The previewer registry is global and tests here register fakes in it (fakeKind,
// fakeMIME): never mark a test of this package t.Parallel.

// exactListing: what a memSource lists is what it opens, so its documents may be cached.
func (*memSource) exactListing() {}

// viewNow is the viewer's preview of path of src, made at once by a runner of its own.
func viewNow(src Source, path string) previewDoneMsg {
	req := previewRequest{source: src, file: file{Name: filepath.Base(path), Path: path}}
	return newPreviewRunner().start(slotViewer, 1, req)().(previewDoneMsg)
}

// onlySGR reports whether s holds nothing but SGR sequences and characters safeText keeps
// as they are: what a document's line may hold.
func onlySGR(s string) bool {
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			end, keep := escapeAt(s, i)
			if !keep {
				return false
			}
			i = end
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == '\t' || unsafeRune(r, size) {
			return false
		}
		i += size
	}
	return true
}

func TestSGROnly(t *testing.T) {
	for _, c := range []struct{ s, want string }{
		{"plain", "plain"},
		{"שלום 日本語 🎉", "שלום 日本語 🎉"},
		{"\x1b[1;38;5;208mbold\x1b[0m", "\x1b[1;38;5;208mbold\x1b[0m"},
		{"\x1b[38:2::255:0:0mrgb\x1b[m", "\x1b[38:2::255:0:0mrgb\x1b[m"},
		{"tab\tx", "tab    x"},
		// Other CSI: cursor, screen, private modes, a private marker, intermediates.
		{"a\x1b[2Jb\x1b[Hc", "abc"},
		{"\x1b[?25lhidden\x1b[?1049h", "hidden"},
		{"\x1b[<31mx", "x"},
		{"\x1b[31 mx", "x"},
		{"\x1b[" + strings.Repeat("1;", 100) + "mlong", "long"},
		// OSC: the title, the clipboard, hyperlinks; ended by BEL, ST, U+009C, or not at all.
		{"\x1b]0;pwned\x07after", "after"},
		{"\x1b]52;c;cHduZWQ=\x1b\\after", "after"},
		{"\x1b]8;;http://evil\x1b\\link\x1b]8;;\x1b\\", "link"},
		{"\x1b]52;c;aGk=\u009cafter", "after"},
		{"x\x1b]52;c;aGk=", "x"},
		{"\x1b]0;t\x1b[31mred", "\x1b[31mred"}, // Another ESC ends the string and starts its own
		// DCS, APC, PM, SOS.
		{"\x1bP1$tx\x1b\\a", "a"},
		{"\x1b_apc\x1b\\b", "b"},
		{"\x1b^pm\x07c", "c"},
		{"\x1bXsos\x1b\\d", "d"},
		// Two-byte escapes and charsets.
		{"\x1bcreset\x1b7\x1b8", "reset"},
		{"\x1b(0q\x1b(B", "q"},
		{"\x1b#8x", "x"},
		// Cut short: at the end, or by a byte that cannot be in the sequence.
		{"end\x1b", "end"},
		{"end\x1b[", "end"},
		{"end\x1b[31", "end"},
		{"\x1b[31\nm", "m"},
		{"\x1b[3é1m", "é1m"},
		{"\x1b\x1b[31mx", "\x1b[31mx"},
		{"\x1bé", "é"},
		// C1 controls, 8-bit and as characters; C0; DEL; invalid UTF-8.
		{"\x9b31mraw", "31mraw"},
		{"\u009b31mc1\u009d0;t\u0007", "31mc10;t"},
		{"\u0090dcs\u009c", "dcs"},
		{"a\rb\bc\x00d\x7fe", "abcde"},
		{"bad\xff\xfe", "bad"},
		// Bidi and line breaking.
		{"rlo\u202etxt", "rlotxt"},
		{"iso\u2066x\u2069", "isox"},
		{"m\u200e\u200f\u061c", "m"},
		{"ls\u2028ps\u2029", "lsps"},
		{"\u200d", "\u200d"},
		// Kitty's image placeholder and the prepended concatenation marks.
		{"img\U0010eeee", "img"},
		{"\u0600\u0601\u0602\u0603\u0604\u0605\u06dd\u070f\u08e2\U000110bd\U000110cdx", "x"},
	} {
		got := sgrOnly(c.s)
		if got != c.want {
			t.Errorf("sgrOnly(%q) = %q, want %q", c.s, got, c.want)
		}
		if !onlySGR(got) {
			t.Errorf("sgrOnly(%q) = %q holds more than SGR", c.s, got)
		}
	}
	for _, s := range []string{"\x1b]0;x\x07", "\x1b[2J", "\u009b", "a\tb", "\x1b"} {
		if onlySGR(s) {
			t.Errorf("onlySGR(%q) is true", s)
		}
	}
}

// Every prefix of a hostile line is made safe too: a sequence cut anywhere leaves nothing
// but text and colours.
func TestSGROnlyCutAnywhere(t *testing.T) {
	s := "\x1b[1mA\x1b]8;;http://x\x1b\\B\x1bP+q\x1b\\C\u009b2JD\x1b[38;5;1mE\x1b]52;c;aGk=\x07F\u202eG"
	for i := range len(s) + 1 {
		if got := sgrOnly(s[:i]); !onlySGR(got) {
			t.Errorf("sgrOnly(%q) = %q", s[:i], got)
		}
	}
}

func TestDetectKind(t *testing.T) {
	for _, c := range []struct {
		f    file
		head string
		want previewKind
	}{
		{file{Name: "d", IsDir: true}, "", folderKind},
		{file{Name: "l", BrokenLink: true}, "", brokenLinkKind},
		{file{Name: "e"}, "", emptyKind},
		{file{Name: "t.txt"}, "hello\n", textKind},
		{file{Name: "u"}, "日本語", textKind},
		{file{Name: "nul"}, "a\x00b", binaryKind},
		{file{Name: "bad"}, "a\xffb", binaryKind},
		{file{Name: "elf"}, "\x7fELF\x00\x01", binaryKind},
	} {
		if got := detectKind(c.f, []byte(c.head)); got != c.want {
			t.Errorf("detectKind(%s, %q) = %s, want %s", c.f.Name, c.head, got, c.want)
		}
	}

	fakeKind(t, "fake", &fakePreviewer{}, ".FaKe")
	fakeMIME(t, "fake image", &fakePreviewer{}, "image/png")
	if got := detectKind(file{Name: "x.fake"}, []byte("text")); got != "fake" {
		t.Errorf("by extension: %s", got)
	}
	if got := detectKind(file{Name: "x.FAKE"}, nil); got != emptyKind {
		t.Errorf("an empty file of a registered extension: %s", got)
	}
	png := "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR"
	if got := detectKind(file{Name: "pic"}, []byte(png)); got != "fake image" {
		t.Errorf("by MIME type: %s", got)
	}
}

// safeText marks Kitty's placeholder and the concatenation marks like other unsafe runes.
func TestSafeTextRefusesPlaceholdersAndMarks(t *testing.T) {
	if got := safeText("a\U0010eeeeb؀c\U000110bd"); got != "a?b?c?" {
		t.Errorf("safeText = %q", got)
	}
}

func TestStripControls(t *testing.T) {
	for _, c := range []struct{ s, want string }{
		{"plain\ttext\nnext", "plain\ttext\nnext"},
		{"\x1b[31mred\x1b]0;t\x07", "?[31mred?]0;t?"},
		{"cr\r\nlf\rlone\r", "cr\nlf?lone?"},
		{"c1\u009b2J\u009d", "c1?2J?"},
		{"raw\x9b\xff", "raw??"},
		{"del\x7f", "del?"},
		{"bidi\u202eend", "bidi?end"},
		{"日本\u200d🎉", "日本\u200d🎉"},
	} {
		if got := stripControls(c.s); got != c.want {
			t.Errorf("stripControls(%q) = %q, want %q", c.s, got, c.want)
		}
	}
}

// The runner's lines are sgrOnly's, and a line that keeps a colour is reset at its end.
func TestSGRLinesReset(t *testing.T) {
	in := []string{"plain", "\x1b[31mred", "\x1b]0;t\x07x"}
	got := sgrLines(in)
	want := []string{"plain", "\x1b[31mred\x1b[m", "x"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("sgrLines = %q", got)
	}
	if in[1] != "\x1b[31mred" {
		t.Error("sgrLines changed its input")
	}
	safe := []string{"a", "b"}
	if out := sgrLines(safe); &out[0] != &safe[0] {
		t.Error("safe lines were copied")
	}
}

// fakePreviewer makes a document of its lines, and with next a second stage of nextLines.
type fakePreviewer struct {
	traits_   previewTraits
	lines     []string
	err       error // Of the first stage
	nextLines []string
	nextErr   error
	pager     previewPager
	calls     int
	// whole reads the file through req.open, and keeps what it read in got.
	whole bool
	got   string
	head  int // len(req.head) at the last call
}

func (p *fakePreviewer) traits() previewTraits { return p.traits_ }

func (p *fakePreviewer) preview(req previewRequest) (previewStage, error) {
	p.calls++
	p.head = len(req.head)
	if p.err != nil {
		return previewStage{}, p.err
	}
	if p.whole {
		rc, err := req.open()
		if err != nil {
			return previewStage{}, err
		}
		b, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return previewStage{}, err
		}
		p.got = string(b)
	}
	st := previewStage{doc: previewDoc{kind: req.kind, lines: p.lines, pager: p.pager}}
	if p.nextLines != nil || p.nextErr != nil {
		st.next = func(context.Context) (previewStage, error) {
			return previewStage{doc: previewDoc{kind: req.kind, lines: p.nextLines}}, p.nextErr
		}
	}
	return st, nil
}

// fakeKind registers p as the previewer of kind for exts, until the test ends.
func fakeKind(t *testing.T, kind previewKind, p previewer, exts ...string) {
	t.Helper()
	registerPreviewer(kind, p)
	registerExts(kind, exts...)
	t.Cleanup(func() {
		delete(previewers, kind)
		for _, e := range exts {
			delete(kindsByExt, strings.ToLower(e))
		}
	})
}

// fakeMIME registers p as the previewer of kind for the MIME types, in place of the kinds
// they have, until the test ends.
func fakeMIME(t *testing.T, kind previewKind, p previewer, types ...string) {
	t.Helper()
	had := map[string]previewKind{}
	for _, ty := range types {
		if k, ok := kindsByMIME[ty]; ok {
			had[ty] = k
			delete(kindsByMIME, ty)
		}
	}
	registerPreviewer(kind, p)
	registerMIMEs(kind, types...)
	t.Cleanup(func() {
		delete(previewers, kind)
		for _, ty := range types {
			delete(kindsByMIME, ty)
		}
		maps.Copy(kindsByMIME, had)
	})
}

// A runner's document is cached by what the listing says: another time or size is another
// file, as is another styles' generation or other options.
func TestPreviewCacheKeys(t *testing.T) {
	src := &memSource{files: map[string]string{"/a.txt": "hello"}}
	when := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	f := file{Name: "a.txt", Path: "/a.txt", Size: 5, ModTime: when}
	r := newPreviewRunner()
	req := previewRequest{source: src, file: f, width: 40, height: 10, styleGen: 1}
	if _, ok := r.lookup(req); ok {
		t.Fatal("a hit in an empty cache")
	}
	msg := r.start(slotViewer, 1, req)().(previewDoneMsg)
	if msg.err != nil || msg.doc.text() != "hello" || msg.doc.kind != textKind {
		t.Fatalf("doc %+v, %v", msg.doc, msg.err)
	}
	if doc, ok := r.lookup(req); !ok || doc.text() != "hello" {
		t.Fatalf("not cached: %+v", doc)
	}
	smaller := req
	smaller.width, smaller.height = 20, 5
	if _, ok := r.lookup(smaller); !ok {
		t.Error("text depends on no size, but another size missed")
	}
	for name, change := range map[string]func(*previewRequest){
		"time":     func(r *previewRequest) { r.file.ModTime = when.Add(time.Nanosecond) },
		"size":     func(r *previewRequest) { r.file.Size = 6 },
		"identity": func(r *previewRequest) { r.file.ID = fileID{dev: 1, ino: 2} },
		"path":     func(r *previewRequest) { r.file.Path = "/b.txt" },
		"source":   func(r *previewRequest) { r.source = &memSource{} },
		"styles":   func(r *previewRequest) { r.styleGen = 2 },
		"options":  func(r *previewRequest) { r.opts.sort = defaultSort },
	} {
		other := req
		change(&other)
		if _, ok := r.lookup(other); ok {
			t.Errorf("another %s hit the cache", name)
		}
	}

	// A kind whose document depends on the size is cached per size.
	fake := &fakePreviewer{traits_: previewTraits{bySize: true}, lines: []string{"wide"}}
	fakeKind(t, "wide", fake, ".wide")
	src.files["/w.wide"] = "x"
	wreq := previewRequest{source: src, file: file{Name: "w.wide", Path: "/w.wide", Size: 1}, width: 40, height: 10}
	r.start(slotViewer, 2, wreq)()
	if _, ok := r.lookup(wreq); !ok {
		t.Fatal("not cached at its size")
	}
	for _, size := range [][2]int{{30, 10}, {40, 9}, {0, 0}} {
		other := wreq
		other.width, other.height = size[0], size[1]
		if _, ok := r.lookup(other); ok {
			t.Errorf("hit at %dx%d", size[0], size[1])
		}
	}

	// A localBacked source's documents are the local files'.
	s := &searchSource{}
	if k := cacheKey(previewRequest{source: s}, 0, 0); k.source != (localFS{}) {
		t.Errorf("a search's key names %T", k.source)
	}
	if k := cacheKey(previewRequest{source: trashSource{}}, 0, 0); k.source != (localFS{}) {
		t.Errorf("the trash's key names %T", k.source)
	}
}

// A folder's summary is never cached, nor an error, nor what a source that does not vouch
// for its listing gave.
func TestPreviewCacheSkips(t *testing.T) {
	src := &memSource{files: map[string]string{"/d/a": "x"}}
	r := newPreviewRunner()
	dir := previewRequest{source: src, file: file{Name: "d", Path: "/d", IsDir: true}}
	if msg := r.start(slotPanel, 1, dir)().(previewDoneMsg); !strings.Contains(msg.doc.text(), "0 folders, 1 file") {
		t.Fatalf("summary %q", msg.doc.text())
	}
	if _, ok := r.lookup(dir); ok {
		t.Error("a folder was cached")
	}
	gone := previewRequest{source: src, file: file{Name: "gone", Path: "/gone"}}
	if msg := r.start(slotPanel, 2, gone)().(previewDoneMsg); msg.err == nil {
		t.Fatal("no error for a missing file")
	}
	if _, ok := r.lookup(gone); ok {
		t.Error("an error was cached")
	}
	vague := previewRequest{source: endlessSource{}, file: file{Name: "e", Path: "/e"}}
	if msg := r.start(slotPanel, 3, vague)().(previewDoneMsg); msg.err != nil || len(msg.doc.lines) == 0 {
		t.Fatalf("endless: %v", msg.err)
	}
	if _, ok := r.lookup(vague); ok {
		t.Error("a source that does not vouch for its listing was cached")
	}
}

// The cache keeps the documents used last within its bytes.
func TestPreviewCacheEvictsBySize(t *testing.T) {
	old := previewCacheLimit
	t.Cleanup(func() { previewCacheLimit = old })
	src := &memSource{files: map[string]string{}}
	reqs := make([]previewRequest, 4)
	var cost int64
	for i := range reqs {
		p := "/" + string(rune('a'+i))
		src.files[p] = strings.Repeat("x", 1000)
		reqs[i] = previewRequest{source: src, file: file{Name: p[1:], Path: p, Size: 1000}}
		cost = docCost(previewDoc{lines: []string{src.files[p]}})
	}
	previewCacheLimit = 3 * cost // Room for three
	r := newPreviewRunner()
	for i := range 3 {
		r.start(slotViewer, i, reqs[i])()
	}
	r.lookup(reqs[0]) // a is used again: b is the oldest
	r.start(slotViewer, 3, reqs[3])()
	for i, want := range []bool{true, false, true, true} {
		if _, ok := r.lookup(reqs[i]); ok != want {
			t.Errorf("%s cached %v, want %v", reqs[i].file.Name, ok, want)
		}
	}
	if r.cache.bytes > previewCacheLimit || r.cache.lru.Len() != len(r.cache.entries) {
		t.Errorf("%d bytes for a limit of %d; %d in the list, %d in the map", r.cache.bytes, previewCacheLimit, r.cache.lru.Len(), len(r.cache.entries))
	}

	previewCacheLimit = cost / 2 // A document bigger than the cache is not kept, nor the others
	src.files["/big"] = strings.Repeat("y", 1000)
	big := previewRequest{source: src, file: file{Name: "big", Path: "/big", Size: 1000}}
	r.start(slotViewer, 9, big)()
	if _, ok := r.lookup(big); ok {
		t.Error("a document bigger than the cache was kept")
	}
}

// listLocal lists dir, by name.
func listLocal(t *testing.T, dir string) map[string]file {
	t.Helper()
	files, err := readDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]file{}
	for _, f := range files {
		byName[f.Name] = f
	}
	return byName
}

// A local file read is cached only if it is still the one listed; a symlink's listing is the
// link's, so its target is never cached. A hit is checked against the file again, its change
// time included, before the panel takes it.
func TestPreviewCachesOnlyTheFileListed(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "listed", "a.txt")
	if err := os.Symlink("a.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	byName := listLocal(t, dir)
	r := newPreviewRunner()
	a := previewRequest{source: localFS{}, file: byName["a.txt"]}
	r.start(slotViewer, 1, a)()
	if _, ok := r.lookup(a); !ok {
		t.Fatal("the file as listed was not cached")
	}
	link := previewRequest{source: localFS{}, file: byName["link"]}
	if msg := r.start(slotViewer, 2, link)().(previewDoneMsg); msg.doc.text() != "listed" {
		t.Fatalf("through the link: %q", msg.doc.text())
	}
	if _, ok := r.lookup(link); ok {
		t.Error("a link's target was cached")
	}

	// Changed in place since: only its change time moves. The hit is dropped and the file
	// read again (and not cached: it is no longer the one listed).
	if err := os.Chmod(filepath.Join(dir, "a.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, key, _ := r.cached(a)
	if stillListed(key) {
		t.Skip("the change time did not move")
	}
	if msg := r.start(slotPanel, 3, a)().(previewDoneMsg); msg.doc.text() != "listed" || msg.err != nil {
		t.Fatalf("got %q, %v", msg.doc.text(), msg.err)
	}
	if _, ok := r.lookup(a); ok {
		t.Error("a hit of a changed file was kept")
	}

	// Written since it was listed: shown as it is now, not cached for the listing.
	writeFiles(t, dir, "rewritten, longer", "a.txt")
	if msg := r.start(slotViewer, 4, a)().(previewDoneMsg); msg.doc.text() != "rewritten, longer" {
		t.Fatalf("got %q", msg.doc.text())
	}
	if _, ok := r.lookup(a); ok {
		t.Error("a file changed since listed was cached under its old listing")
	}
}

// gateSource is a file that never ends, read a byte at a time: each read says it started on
// reads and waits for gate.
type gateSource struct {
	memSource
	reads, gate chan struct{}
}

func (s *gateSource) Open(string) (io.ReadCloser, error) { return io.NopCloser(gateReader{s}), nil }

type gateReader struct{ s *gateSource }

func (g gateReader) Read(p []byte) (int, error) {
	g.s.reads <- struct{}{}
	<-g.s.gate
	p[0] = 'a'
	return 1, nil
}

// Starting another preview in a slot cancels the one under way: its reader stops at the
// next read, and its result shows nothing.
func TestPreviewCancelEndsTheRead(t *testing.T) {
	src := &gateSource{reads: make(chan struct{}), gate: make(chan struct{})}
	r := newPreviewRunner()
	req := previewRequest{source: src, file: file{Name: "f", Path: "/f"}}
	cmd := r.start(slotPanel, 1, req)
	done := make(chan tea.Msg, 1)
	go func() { done <- cmd() }()
	<-src.reads // In its first read
	r.start(slotPanel, 2, req)
	close(src.gate)
	msg := (<-done).(previewDoneMsg)
	if !errors.Is(msg.err, context.Canceled) {
		t.Fatalf("err %v, doc %d lines", msg.err, len(msg.doc.lines))
	}
	m := newModel("/", "/")
	if cmd := msg.apply(&m); cmd != nil || len(m.errLog) != 0 {
		t.Errorf("a cancelled preview was reported: %+v", m.errLog)
	}

	// A context ended before the read reads nothing.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	counted := &countingReader{}
	if _, _, err := readLimited(ctx, counted, previewLimit); !errors.Is(err, context.Canceled) || counted.n != 0 {
		t.Errorf("err %v after %d reads", err, counted.n)
	}
}

type countingReader struct{ n int }

func (c *countingReader) Read(p []byte) (int, error) {
	c.n++
	return len(p), nil
}

// A previewer's two stages both come, the second after the first is applied, and only the
// last is cached.
func TestPreviewStreamsTwoStages(t *testing.T) {
	fake := &fakePreviewer{lines: []string{"cheap"}, nextLines: []string{"\x1b[1mrich\x1b]0;t\x07"}}
	fakeKind(t, "rich", fake, ".rich")
	src := &memSource{files: map[string]string{"/x.rich": "x"}}
	r := newPreviewRunner()
	req := previewRequest{source: src, file: file{Name: "x.rich", Path: "/x.rich", Size: 1}}
	first := r.start(slotViewer, 1, req)().(previewDoneMsg)
	if first.doc.text() != "cheap" || first.next == nil {
		t.Fatalf("first stage %q, next %v", first.doc.text(), first.next != nil)
	}
	if _, ok := r.lookup(req); ok {
		t.Fatal("the first stage was cached")
	}
	second := first.next().(previewDoneMsg)
	if second.doc.text() != "\x1b[1mrich"+sgrReset || second.next != nil || second.seq != 1 {
		t.Fatalf("second stage %q (seq %d), next %v", second.doc.text(), second.seq, second.next != nil)
	}
	if doc, ok := r.lookup(req); !ok || doc.text() != "\x1b[1mrich"+sgrReset {
		t.Fatalf("the last stage was not cached: %q", doc.text())
	}

	// A second stage cancelled before it ran is not cached either.
	r = newPreviewRunner()
	first = r.start(slotViewer, 1, req)().(previewDoneMsg)
	r.cancel(slotViewer)
	if msg := first.next().(previewDoneMsg); !errors.Is(msg.err, context.Canceled) {
		t.Fatalf("err %v", msg.err)
	}
	if _, ok := r.lookup(req); ok {
		t.Fatal("a cancelled stage was cached")
	}
}

// joined is a viewer's lines as one string.
func joined(m model) string {
	p, ok := top(m).(previewModal)
	if !ok {
		return fmt.Sprintf("no viewer but %T", top(m))
	}
	return strings.Join(p.content, "\n")
}

// Through the model: quick view and the viewer show the first stage, then the second; a
// second stage that fails leaves the first and is reported. The viewer always reads: a
// cached document only fills it first.
func TestPreviewStagesInTheModel(t *testing.T) {
	fake := &fakePreviewer{lines: []string{"cheap"}, nextLines: []string{"rich"}}
	fakeKind(t, "rich", fake, ".rich")
	files := map[string]string{"/d/x.rich": "x", "/d/y.rich": "y", "/e/z": ""}
	m := goldenModel(t, 80, 24, newFixtureFS(files), "/d", "/e")
	var seen []string
	record := func(msg tea.Msg) bool {
		if d, ok := msg.(previewDoneMsg); ok {
			seen = append(seen, d.doc.text())
		}
		return false
	}
	m = sendDropping(t, cursorTo(t, m, "x.rich"), ctrlQ, record)
	if strings.Join(seen, ",") != "cheap,rich" || m.panel.quick != "rich" {
		t.Fatalf("stages %q, shown %q", seen, m.panel.quick)
	}
	seen = nil
	m = sendDropping(t, send(t, m, ctrlQ), press(tea.KeyF3), record)
	if joined(m) != "rich" || strings.Join(seen, ",") != "cheap,rich" || fake.calls != 2 {
		t.Fatalf("viewer %q, stages %q, %d calls", joined(m), seen, fake.calls)
	}
	m = send(t, m, press(tea.KeyEscape))

	// The cache fills the viewer at once; the read still runs.
	var first string
	m = sendDropping(t, m, press(tea.KeyF3), func(msg tea.Msg) bool {
		if _, ok := msg.(previewDoneMsg); ok && first == "" {
			first = "read"
		}
		return false
	})
	if first != "read" || fake.calls != 3 || joined(m) != "rich" {
		t.Fatalf("viewer again: read %q, %d calls, %q", first, fake.calls, joined(m))
	}
	held := sendDropping(t, send(t, m, press(tea.KeyEscape)), press(tea.KeyF3), func(msg tea.Msg) bool {
		_, ok := msg.(previewDoneMsg)
		return ok
	})
	if joined(held) != "rich" {
		t.Fatalf("not filled from the cache: %q", joined(held))
	}
	m = send(t, held, press(tea.KeyEscape))

	fake.nextErr = errors.New("renderer broke")
	m = send(t, cursorTo(t, m, "y.rich"), press(tea.KeyF3))
	if joined(m) != "cheap" {
		t.Fatalf("viewer %q", joined(m))
	}
	assertLog(t, m, "renderer broke")
}

// A previewer's first stage that fails falls back to text: the viewer stays open on it and
// the failure is told, as in quick view.
func TestPreviewerFailureFallsBack(t *testing.T) {
	fake := &fakePreviewer{err: errors.New("parser broke")}
	fakeKind(t, "brittle", fake, ".brittle")
	files := map[string]string{"/d/x.brittle": "plain words", "/e/z": ""}
	m := goldenModel(t, 80, 24, newFixtureFS(files), "/d", "/e")
	m = send(t, cursorTo(t, m, "x.brittle"), press(tea.KeyF3))
	if joined(m) != "plain words" {
		t.Fatalf("viewer %q", joined(m))
	}
	assertLog(t, m, "parser broke")
	m = send(t, send(t, m, press(tea.KeyEscape)), ctrlQ)
	if m.panel.quick != "plain words" || len(m.errLog) != 2 {
		t.Fatalf("quick view %q, log %+v", m.panel.quick, m.errLog)
	}
}

// A read that fails for a viewer closed in the meantime is still told.
func TestClosedViewerReadErrorIsTold(t *testing.T) {
	m := goldenModel(t, 80, 24, newFixtureFS(map[string]string{"/d/a": "x", "/e/z": ""}), "/d", "/e")
	m = send(t, m, previewDoneMsg{slot: slotViewer, seq: 7, file: file{Path: "/d/a"}, err: errors.New("disk on fire")})
	assertLog(t, m, "could not read file: disk on fire")
}

// A stale document, of a request the slot has moved on from, is never shown.
func TestPreviewDropsAStaleSeq(t *testing.T) {
	m := send(t, cursorTo(t, fixtureModel(t), "go.mod"), ctrlQ)
	stale := previewDoneMsg{slot: slotPanel, seq: m.panel.seq - 1, file: m.panel.file, doc: previewDoc{lines: []string{"STALE"}}}
	m = send(t, m, stale)
	if strings.Contains(m.panel.quick, "STALE") {
		t.Fatal("a stale panel document was shown")
	}
	m = send(t, send(t, m, ctrlQ), press(tea.KeyF3))
	p := top(m).(previewModal)
	m = send(t, m, previewDoneMsg{slot: slotViewer, seq: p.seq - 1, file: file{Path: p.path}, doc: previewDoc{lines: []string{"STALE"}}})
	if joined(m) != strings.Join(p.content, "\n") {
		t.Fatal("a stale viewer document was shown")
	}
}

// Back on an entry quick view read before, the panel shows it at once, with no delay; the
// command that follows only checks the file.
func TestQuickViewCacheHitSkipsTheDelay(t *testing.T) {
	m := send(t, cursorTo(t, fixtureModel(t), "notes.txt"), ctrlQ)
	m = send(t, cursorTo(t, m, "go.mod"), press(tea.KeyRight))
	if !strings.Contains(m.panel.quick, "module example") {
		t.Fatalf("go.mod not shown: %q", m.panel.quick)
	}
	var held []tea.Msg
	m = sendDropping(t, cursorTo(t, m, "notes.txt"), press(tea.KeyRight), func(msg tea.Msg) bool {
		switch msg.(type) {
		case panelDueMsg, previewDoneMsg:
			held = append(held, msg)
			return true
		}
		return false
	})
	if !strings.Contains(m.panel.quick, "Twin notes") || m.panel.key.path != "/home/user/projects/notes.txt" {
		t.Fatalf("not shown at once: %q", m.panel.quick)
	}
	if len(held) != 1 {
		t.Fatalf("held %d messages, want the check's only", len(held))
	}
	if _, ok := held[0].(previewDoneMsg); !ok {
		t.Fatalf("held %T: the delay ran", held[0])
	}
}

// Moving the cursor cancels quick view's read under way.
func TestQuickViewMoveCancelsTheRead(t *testing.T) {
	m := send(t, cursorTo(t, fixtureModel(t), "go.mod"), ctrlQ)
	ctx, cancel := context.WithCancel(context.Background())
	m.previews.slots[slotPanel] = previewFlight{seq: m.panel.seq, cancel: cancel}
	m = send(t, cursorTo(t, m, "notes.txt"), press(tea.KeyRight))
	if ctx.Err() == nil {
		t.Fatal("the read of the entry left goes on")
	}
}

// fakePager has n lines, "line i", and counts its fetches.
type fakePager struct {
	n       int
	fetches *[]int
}

func (p fakePager) lines() int { return p.n }

func (p fakePager) fetch(_ context.Context, from, n int) ([]string, error) {
	*p.fetches = append(*p.fetches, from)
	var out []string
	for i := from; i < min(from+n, p.n); i++ {
		out = append(out, fmt.Sprintf("line %d\x1b[2J", i))
	}
	return out, nil
}

// The viewer pages a paged document: the page in view is fetched, End fetches the last one,
// and the lines come through sgrOnly.
func TestViewerPages(t *testing.T) {
	var fetches []int
	fake := &fakePreviewer{pager: fakePager{n: 3 * pageLines, fetches: &fetches}}
	fakeKind(t, "paged", fake, ".paged")
	files := map[string]string{"/d/x.paged": "x", "/e/z": ""}
	m := goldenModel(t, 80, 24, newFixtureFS(files), "/d", "/e")
	m = send(t, cursorTo(t, m, "x.paged"), press(tea.KeyF3))
	if len(fetches) != 1 || fetches[0] != 0 {
		t.Fatalf("fetched %v", fetches)
	}
	screen := frame(m)
	if !strings.Contains(screen, "line 0") || strings.Contains(screen, "[2J") {
		t.Fatalf("first page:\n%s", screen)
	}
	m = send(t, m, press(tea.KeyEnd))
	if len(fetches) != 2 || fetches[1] != 2*pageLines {
		t.Fatalf("fetched %v", fetches)
	}
	if screen := frame(m); !strings.Contains(screen, fmt.Sprintf("line %d", 3*pageLines-1)) {
		t.Fatalf("last page:\n%s", screen)
	}
	m = send(t, m, press(tea.KeyDown)) // At the end: nothing more to fetch
	m = send(t, m, press(tea.KeyHome)) // Fetched already
	if len(fetches) != 2 {
		t.Fatalf("fetched %v", fetches)
	}

	// A page for another document is dropped.
	p := top(m).(previewModal)
	m = send(t, m, previewPageMsg{slot: slotViewer, seq: p.seq + 1, from: 0, lines: []string{"STALE"}})
	if strings.Contains(frame(m), "STALE") {
		t.Fatal("a stale page was shown")
	}
}

// A wholeFile previewer gets a short head and reads the file itself; what it read is cached
// only if the file was still the one listed. A localOnly one is not used on another source.
func TestWholeFileAndLocalOnly(t *testing.T) {
	dir := t.TempDir()
	content := strings.Repeat("z", 2*mimeHead)
	writeFiles(t, dir, content, "x.whole")
	fake := &fakePreviewer{whole: true, lines: []string{"whole"}, traits_: previewTraits{wholeFile: true, localOnly: true}}
	fakeKind(t, "whole", fake, ".whole")
	r := newPreviewRunner()
	req := previewRequest{source: localFS{}, file: listLocal(t, dir)["x.whole"]}
	msg := r.start(slotViewer, 1, req)().(previewDoneMsg)
	if msg.err != nil || msg.doc.text() != "whole" || fake.head != mimeHead || fake.got != content {
		t.Fatalf("doc %q, %v; head %d, read %d bytes", msg.doc.text(), msg.err, fake.head, len(fake.got))
	}
	if _, ok := r.lookup(req); !ok {
		t.Fatal("not cached")
	}
	writeFiles(t, dir, content+"more", "x.whole") // Not the file listed any more
	r = newPreviewRunner()
	r.start(slotViewer, 2, req)()
	if _, ok := r.lookup(req); ok {
		t.Fatal("cached a whole read of a file changed since listed")
	}

	mem := &memSource{files: map[string]string{"/x.whole": content}}
	calls := fake.calls
	msg = r.start(slotViewer, 3, previewRequest{source: mem, file: file{Name: "x.whole", Path: "/x.whole"}})().(previewDoneMsg)
	if fake.calls != calls || msg.doc.kind != textKind || !msg.doc.partial && len(content) > previewLimit || msg.doc.text() != content {
		t.Fatalf("on a memory source: %d calls, kind %s, %d bytes", fake.calls-calls, msg.doc.kind, len(msg.doc.text()))
	}
}
