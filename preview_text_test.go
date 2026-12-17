package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// Tests of the highlighting and Markdown previewers (preview_text.go, preview_markdown.go).

// colourStyles are the default theme's styles, dark; ansiStyles the 16-colour theme's.
func colourStyles() *styles {
	st := newStyles(themes[defaultTheme].dark, false)
	return &st
}

func ansiStyles() *styles {
	st := newStyles(themes["ansi"].dark, false)
	return &st
}

func monoStyles() *styles {
	st := newStyles(palette{}, true)
	return &st
}

// stages runs the preview of path of src with st and opts in a text area width cells wide,
// in slot, and returns each stage's message.
func stages(t *testing.T, src Source, path string, st *styles, opts previewOptions, width int) []previewDoneMsg {
	t.Helper()
	req := previewRequest{source: src, file: file{Name: filepath.Base(path), Path: path}, width: width, height: 20, styles: st, opts: opts}
	msg := newPreviewRunner().start(slotViewer, 1, req)().(previewDoneMsg)
	out := []previewDoneMsg{msg}
	for msg.next != nil {
		msg = msg.next().(previewDoneMsg)
		out = append(out, msg)
	}
	for _, m := range out {
		if m.err != nil {
			t.Fatalf("%s: %v", path, m.err)
		}
	}
	return out
}

// last is the text of the last stage of path.
func last(t *testing.T, src Source, path string, st *styles, opts previewOptions) previewDoc {
	t.Helper()
	s := stages(t, src, path, st, opts, 60)
	return s[len(s)-1].doc
}

// plainText is doc's lines without their SGR sequences.
func plainText(doc previewDoc) string { return ansi.Strip(doc.text()) }

const goSource = "package main\n\nimport \"fmt\"\n\n// main greets.\nfunc main() {\n\tfmt.Println(\"hi\", 42)\n}\n"

func TestHighlightGo(t *testing.T) {
	src := &memSource{files: map[string]string{"/a.go": goSource}}
	s := stages(t, src, "/a.go", colourStyles(), previewOptions{}, 60)
	if len(s) != 2 {
		t.Fatalf("%d stages", len(s))
	}
	if strings.Contains(s[0].doc.text(), "\x1b") {
		t.Errorf("the first stage is coloured: %q", s[0].doc.text())
	}
	rich := s[1].doc
	if !strings.Contains(rich.text(), "\x1b[") || plainText(rich) != plainText(s[0].doc) {
		t.Fatalf("highlighted %q\nplain %q", rich.text(), s[0].doc.text())
	}
	// The keyword in the palette's accent, the string in success, the comment muted.
	st := colourStyles()
	for word, c := range map[string]syntaxClass{"func": syntaxKeyword, `"hi"`: syntaxString, "// main greets.": syntaxComment, "42": syntaxNumber} {
		if !strings.Contains(rich.text(), st.syntax[c].Render(word)) {
			t.Errorf("%s is not coloured as %d: %q", word, c, rich.text())
		}
	}

	// Raw, highlighting off and no colour: the plain stage alone.
	for name, c := range map[string]struct {
		st   *styles
		opts previewOptions
	}{
		"raw":        {colourStyles(), previewOptions{raw: true}},
		"syntax off": {colourStyles(), previewOptions{noSyntax: true}},
		"mono":       {monoStyles(), previewOptions{}},
	} {
		s := stages(t, src, "/a.go", c.st, c.opts, 60)
		if len(s) != 1 || strings.Contains(s[0].doc.text(), "\x1b") {
			t.Errorf("%s: %d stages, %q", name, len(s), s[0].doc.text())
		}
	}
}

// The 16-colour theme highlights in the terminal's own colours.
func TestHighlightANSI(t *testing.T) {
	src := &memSource{files: map[string]string{"/a.go": goSource, "/r.md": "# Title\n\nA [link](https://x.org) and `code`.\n"}}
	for _, path := range []string{"/a.go", "/r.md"} {
		doc := last(t, src, path, ansiStyles(), previewOptions{})
		if !strings.Contains(doc.text(), "\x1b[") {
			t.Fatalf("%s not coloured", path)
		}
		if strings.Contains(doc.text(), "38;") || strings.Contains(doc.text(), "48;") {
			t.Errorf("%s: a colour beyond the 16: %q", path, doc.text())
		}
	}
}

func TestPrettyJSON(t *testing.T) {
	src := &memSource{files: map[string]string{
		"/ok.json":  `{"a":1,"b":[true,null]}`,
		"/bad.json": `{"a":1,`,
	}}
	want := "{\n  \"a\": 1,\n  \"b\": [\n    true,\n    null\n  ]\n}"
	if got := plainText(last(t, src, "/ok.json", colourStyles(), previewOptions{})); got != want {
		t.Errorf("laid out %q", got)
	}
	doc := last(t, src, "/ok.json", monoStyles(), previewOptions{noSyntax: true})
	if doc.text() != want {
		t.Errorf("laid out without colour %q", doc.text())
	}
	if got := last(t, src, "/ok.json", colourStyles(), previewOptions{raw: true}).text(); got != `{"a":1,"b":[true,null]}` {
		t.Errorf("raw %q", got)
	}
	bad := last(t, src, "/bad.json", colourStyles(), previewOptions{})
	if plainText(bad) != `{"a":1,` || !strings.Contains(bad.text(), "\x1b[") {
		t.Errorf("invalid JSON: %q", bad.text())
	}
}

func TestHighlightLimits(t *testing.T) {
	line := strings.Repeat("x := 1\n", 10)
	src := &memSource{files: map[string]string{
		"/big.go":    strings.Repeat(line, highlightLimit/len(line)+1),
		"/long.go":   "package main\nvar s = \"" + strings.Repeat("é", highlightLineLimit) + "\"\n",
		"/big.json":  "[" + strings.Repeat("1,", jsonLimit/2) + "1]",
		"/mid.json":  "[" + strings.Repeat("1,", highlightLimit/2) + "1]", // Within jsonLimit; too long to lay out or colour
		"/big.md":    strings.Repeat("# x\n", markdownLimit/4+1),
		"/huge.md":   strings.Repeat("# x\n", highlightLimit/4+1),
		"/short.go":  "package main\nvar s = \"" + strings.Repeat("é", highlightLineLimit-20) + "\"\n",
		"/binary.go": "package main\x00\xff",
	}}
	// The start of a file over the limit is highlighted, in whole lines, and told as partial.
	s := stages(t, src, "/big.go", colourStyles(), previewOptions{}, 60)
	doc := s[len(s)-1].doc
	if len(s) != 2 || !doc.partial || doc.note != "the first 511 KB" || !strings.Contains(doc.text(), "\x1b[") {
		t.Errorf("big.go: %d stages, partial %v, note %q", len(s), doc.partial, doc.note)
	}
	if n := len(doc.lines); n != highlightLimit/len("x := 1\n") || plainText(doc) != strings.TrimSuffix(strings.Repeat("x := 1\n", n), "\n") {
		t.Errorf("big.go: %d lines, the last %q", n, doc.lines[n-1])
	}
	// One line over the limit: cut, and too long to highlight.
	s = stages(t, src, "/big.json", colourStyles(), previewOptions{}, 60)
	if len(s) != 1 || !s[0].doc.partial || s[0].doc.note == "" || s[0].doc.lines[0] != "--- Not highlighted: a line is too long ---" {
		t.Errorf("big.json: %d stages, partial %v, note %q, %.40q", len(s), s[0].doc.partial, s[0].doc.note, s[0].doc.text())
	}
	// Markdown over markdownLimit is its source, highlighted, under a notice; past
	// highlightLimit its start.
	for _, path := range []string{"/big.md", "/huge.md"} {
		doc := last(t, src, path, colourStyles(), previewOptions{})
		if doc.kind != syntaxKind || doc.lines[0] != "--- Not rendered: too large ---" || doc.partial != (path == "/huge.md") {
			t.Errorf("%s: %s, partial %v, %.60q", path, doc.kind, doc.partial, doc.text())
		}
	}
	s = stages(t, src, "/mid.json", colourStyles(), previewOptions{}, 60)
	if len(s) != 1 || s[0].doc.partial || s[0].doc.lines[0] != "--- Not highlighted: too large ---" || !strings.HasPrefix(s[0].doc.lines[1], "[1,1,") {
		t.Errorf("mid.json: %d stages, %.40q", len(s), s[0].doc.text())
	}
	if doc := last(t, src, "/long.go", colourStyles(), previewOptions{}); strings.Contains(doc.text(), "\x1b") || doc.lines[0] != "--- Not highlighted: a line is too long ---" {
		t.Errorf("a line over the limit was highlighted, or not told: %.60q", doc.text())
	}
	if doc := last(t, src, "/short.go", colourStyles(), previewOptions{}); !strings.Contains(doc.text(), "\x1b") {
		t.Errorf("a line within the limit (in characters) was not highlighted")
	}
	if doc := last(t, src, "/binary.go", colourStyles(), previewOptions{}); doc.kind != hexKind {
		t.Errorf("a binary .go file is %s", doc.kind)
	}
}

// A run over the budget shows plain text; a run abandoned holds its slot's turn, so the next
// request of the slot waits for it, within the budget, and then shows plain text too, while
// the other slot highlights.
func TestHighlightBudgetFallsBack(t *testing.T) {
	budget := highlightBudget
	t.Cleanup(func() { highlightBudget, highlightFunc = budget, highlightLines })
	highlightBudget = 50 * time.Millisecond
	release, started := make(chan struct{}), make(chan struct{}, 4)
	free := sync.OnceFunc(func() { close(release) })
	t.Cleanup(free)
	var calls, stopped atomic.Int32
	highlightFunc = func(name, text string, st *styles, stop *atomic.Bool) ([]string, bool) {
		if name != "a.go" {
			return highlightLines(name, text, st, stop)
		}
		calls.Add(1)
		started <- struct{}{}
		<-release
		if stop.Load() {
			stopped.Add(1)
		}
		return highlightLines(name, text, st, stop)
	}
	src := &memSource{files: map[string]string{"/a.go": goSource, "/b.go": goSource}}
	run := func(slot previewSlot, name string) previewDoneMsg {
		req := previewRequest{source: src, file: file{Name: name, Path: "/" + name}, styles: colourStyles()}
		first := newPreviewRunner().start(slot, 1, req)().(previewDoneMsg)
		return first.next().(previewDoneMsg)
	}
	begin := time.Now()
	r := newPreviewRunner()
	req := previewRequest{source: src, file: file{Name: "a.go", Path: "/a.go"}, styles: colourStyles()}
	first := r.start(slotViewer, 1, req)().(previewDoneMsg)
	msg := first.next().(previewDoneMsg)
	want := "--- Not highlighted: too slow ---\n" + safePreview(goSource)
	if msg.err != nil || msg.doc.text() != want {
		t.Fatalf("over the budget: %v, %q", msg.err, msg.doc.text())
	}
	if _, ok := r.lookup(req); ok {
		t.Fatal("a fallback for want of time was cached")
	}
	<-started
	if msg := run(slotViewer, "b.go"); strings.Contains(msg.doc.text(), "\x1b") || calls.Load() != 1 {
		t.Fatalf("the slot's next run did not wait: %d calls, %q", calls.Load(), msg.doc.text())
	}
	if time.Since(begin) > 10*time.Second {
		t.Fatal("the budget was not kept")
	}

	// The other slot has a turn of its own.
	if msg := run(slotPanel, "b.go"); !strings.Contains(msg.doc.text(), "\x1b") {
		t.Fatalf("the panel's run waited for the viewer's: %q", msg.doc.text())
	}
	free() // The abandoned run ends, told to stop, and gives its turn back
	highlightBudget = time.Minute
	if msg := run(slotViewer, "b.go"); !strings.Contains(msg.doc.text(), "\x1b") {
		t.Fatalf("the slot's turn was not given back: %q", msg.doc.text())
	}
	if stopped.Load() != 1 {
		t.Errorf("%d runs told to stop", stopped.Load())
	}
}

// A request cancelled while it highlights ends at once, and nothing is cached.
func TestHighlightCancelled(t *testing.T) {
	t.Cleanup(func() { highlightFunc = highlightLines })
	release, started := make(chan struct{}), make(chan struct{})
	highlightFunc = func(name, text string, st *styles, stop *atomic.Bool) ([]string, bool) {
		close(started)
		<-release
		return nil, false
	}
	t.Cleanup(func() { close(release) })
	src := &memSource{files: map[string]string{"/a.go": goSource}}
	r := newPreviewRunner()
	req := previewRequest{source: src, file: file{Name: "a.go", Path: "/a.go"}, styles: colourStyles()}
	first := r.start(slotPanel, 1, req)().(previewDoneMsg)
	go func() { <-started; r.cancel(slotPanel) }()
	if msg := first.next().(previewDoneMsg); msg.err == nil {
		t.Fatalf("not cancelled: %q", msg.doc.text())
	}
	if _, ok := r.lookup(req); ok {
		t.Fatal("a cancelled document was cached")
	}
}

func TestMarkdownRendered(t *testing.T) {
	md := "# Title\n\nSome *emph* and a [link text](https://example.com/page) here.\n\n- one\n- two\n\n```go\nx := 1\n```\n"
	src := &memSource{files: map[string]string{"/r.md": md, "/r.markdown": md}}
	for _, path := range []string{"/r.md", "/r.markdown"} {
		s := stages(t, src, path, colourStyles(), previewOptions{}, 60)
		if len(s) != 2 || s[0].doc.text() != safePreview(md) {
			t.Fatalf("%s: %d stages, first %q", path, len(s), s[0].doc.text())
		}
		doc := s[1].doc
		text := plainText(doc)
		if doc.kind != markdownKind || !strings.Contains(text, "link text https://example.com/page") || strings.Contains(text, "](") || !strings.Contains(text, "- one") {
			t.Errorf("%s rendered %q", path, text)
		}
	}
	// Width: laid out to the text area, or not wrapped.
	long := "# T\n\n" + strings.Repeat("word ", 40) + "\n"
	src.files["/long.md"] = long
	for _, l := range stages(t, src, "/long.md", colourStyles(), previewOptions{}, 30)[1].doc.lines {
		if w := ansi.StringWidth(l); w > 30 {
			t.Errorf("a line %d cells wide in 30: %q", w, l)
		}
	}
	if doc := stages(t, src, "/long.md", colourStyles(), previewOptions{noWrap: true}, 30)[1].doc; len(doc.lines) != 3 {
		t.Errorf("not wrapped: %d lines %q", len(doc.lines), doc.lines)
	}
	// Raw: the source; Markdown off: the source, highlighted.
	if s := stages(t, src, "/r.md", colourStyles(), previewOptions{raw: true}, 60); len(s) != 1 || s[0].doc.text() != safePreview(md) {
		t.Errorf("raw %q", s[0].doc.text())
	}
	off := last(t, src, "/r.md", colourStyles(), previewOptions{noMarkdown: true})
	if off.kind == markdownKind || plainText(off) != safePreview(md) || !strings.Contains(off.text(), "\x1b[") {
		t.Errorf("markdown off %q", off.text())
	}
	// No colour: rendered, without a colour.
	mono := last(t, src, "/r.md", monoStyles(), previewOptions{})
	if mono.kind != markdownKind || regexp.MustCompile(`\x1b\[[0-9;]*(3[0-9]|4[0-9]|9[0-7])m`).MatchString(mono.text()) {
		t.Errorf("mono %q", mono.text())
	}
}

func TestSafeReferences(t *testing.T) {
	for in, want := range map[string]string{
		"a &#27;[8m b":       "a &#xFFFD;[8m b",
		"&#x1B;&#x9b;&#127;": "&#xFFFD;&#xFFFD;&#xFFFD;",
		"&#65; &#x41; &#10;": "&#65; &#x41; &#10;",
		"&#99999999999;":     "&#xFFFD;",
		"&#x110000;":         "&#xFFFD;",
		"&#27[31m":           "&#xFFFD;[31m", // No ";": html.UnescapeString takes it
		"&#000000000027;":    "&#xFFFD;",
		"&#x00000000001b;":   "&#xFFFD;",
		"&#65":               "&#65",
		"&amp; &#8203;":      "&amp; &#8203;",
	} {
		if got := safeReferences(in); got != want {
			t.Errorf("safeReferences(%q) = %q, want %q", in, got, want)
		}
	}
}

// hidesText reports whether an SGR of line sets blink (5) or conceal (8), which no renderer
// writes: only a file's own sequence would.
func hidesText(line string) bool {
	for _, m := range regexp.MustCompile(`\x1b\[([0-9;:]*)m`).FindAllStringSubmatch(line, -1) {
		params := strings.Split(m[1], ";")
		for i := 0; i < len(params); i++ {
			switch params[i] {
			case "38", "48", "58": // A colour: its own parameters follow
				if i+1 < len(params) && params[i+1] == "5" {
					i += 2
				} else if i+1 < len(params) && params[i+1] == "2" {
					i += 4
				}
			case "5", "8":
				return true
			}
		}
	}
	return false
}

// endsReset reports whether every SGR of line is ended by a reset before the line ends.
func endsReset(line string) bool {
	if !strings.Contains(line, "\x1b") {
		return true
	}
	return strings.HasSuffix(line, sgrReset) || strings.HasSuffix(line, "\x1b[0m")
}

// Hostile files: nothing but text and SGR comes out of a rich previewer, at any stage, and
// every colour ends with its line.
func TestPreviewOutputInert(t *testing.T) {
	hostile := strings.Join([]string{
		"clear\x1b[2J\x1b[Hhome",
		"clip\x1b]52;c;ZXZpbA==\x07board",
		"link\x1b]8;;https://evil.example\x1b\\text\x1b]8;;\x1b\\",
		"dcs\x1bP1$qm\x1b\\ apc\x1b_Gf=100;AAAA\x1b\\",
		"c1 \u009b2J and \u009d0;title\u009c",
		"bidi \u202eevil\u202c \u2066iso\u2069",
		"conceal \x1b[8mhidden\x1b[m",
	}, "\n")
	files := map[string]string{
		"/h.go": "package main\n// " + strings.ReplaceAll(hostile, "\n", "\n// ") +
			"\nvar s = \"\x1b[8m\" // a string literal\nvar t = `\x1b[2J\x1b]52;c;AA\x07`\n",
		"/h.json": `{"k\u001b[2J": "v` + "\x1b[8m\x1b]8;;x\x07" + `", "c": "` + "\u009b" + `"}`,
		"/h.html": "<a href=\"\x1b]8;;evil\x07\">" + hostile + "</a>\n<script>var x = '\x1b[8m';</script>\n",
		"/h.md": "# Head \x1b[2J\n\n" + hostile + "\n\n" +
			"[text \x1b[8mhidden \x1b]8;;evil\x07](https://x.org/\x1b[2J\x1b]52;c;AA\x07 \"title\x1b[8m\")\n\n" +
			"[ref &#27;[8m](https://x.org/&#x1b;[8m) &#x9b;2J &#27;]52;c;AA&#7;\n\n" +
			"```go\nvar s = \"\x1b[8m\" \x1b]52;c;AA\x07\n" + hostile + "\n```\n\n" +
			"`code \x1b[8m` <span>\x1b[2J</span>\n\n| a\x1b[8m | b |\n|---|---|\n| \x1b]8;;x\x07 | \u202e |\n\n" +
			// Loose references html.UnescapeString decodes: no ";", leading zeros; in text, a
			// <div>, a code span, a strikethrough, a table cell, a link.
			"loose &#27[8m &#000000000027;[5m &#x00000000001b;[8m &#x9b;8m\n\n" +
			"<div>&#27[8m div &#x1b;[5m</div>\n\n`&#27[8m` ~~&#27[8m struck~~ [&#27[8m](https://x/&#27[8m)\n\n" +
			"| &#27[8m | &#000027;[5m |\n|---|---|\n| &#x1b[8m | b |\n",
	}
	src := &memSource{files: files}
	for name, st := range map[string]*styles{"colour": colourStyles(), "ansi": ansiStyles(), "mono": monoStyles()} {
		for path := range files {
			for _, opts := range []previewOptions{{}, {noMarkdown: true}, {noWrap: true}} {
				for i, msg := range stages(t, src, path, st, opts, 40) {
					for _, l := range msg.doc.lines {
						if !onlySGR(l) || !endsReset(l) {
							t.Errorf("%s %s %+v stage %d: %q", name, path, opts, i, l)
						}
						if hidesText(l) {
							t.Errorf("%s %s stage %d: the file's conceal came through: %q", name, path, i, l)
						}
					}
				}
			}
		}
	}

	// The link's text and URL show as plain text.
	doc := last(t, src, "/h.md", colourStyles(), previewOptions{})
	if text := plainText(doc); !strings.Contains(text, "https://x.org/") || !strings.Contains(text, "text") {
		t.Errorf("link: %q", text)
	}
}

// A previewer's file read through the runner on the local filesystem is cached as listed,
// with its options: another option reads it again.
func TestHighlightCachedByOptions(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, goSource, "a.go")
	f := listLocal(t, dir)["a.go"]
	r := newPreviewRunner()
	req := previewRequest{source: localFS{}, file: f, styles: colourStyles()}
	msg := r.start(slotPanel, 1, req)().(previewDoneMsg)
	msg.next()
	if doc, ok := r.lookup(req); !ok || !strings.Contains(doc.text(), "\x1b[") {
		t.Fatal("the highlighted document was not cached")
	}
	req.opts.noWrap = true
	if _, ok := r.lookup(req); !ok {
		t.Fatal("no wrap missed a document the consumer only fits to the width")
	}
	req.opts.raw = true
	if _, ok := r.lookup(req); ok {
		t.Fatal("raw took the highlighted document")
	}
}

// Through the model: the viewer's r switches to raw and back, w cuts the lines without
// reading again (but a Markdown document, laid out for the wrap), quick view's r and w do
// the same while it has the keyboard, and the config turns highlighting off.
func TestViewerKeys(t *testing.T) {
	long := "package main\n\nvar s = \"" + strings.Repeat("abc ", 40) + "\"\n"
	md := "# T\n\n" + strings.Repeat("word ", 40) + "\n"
	files := map[string]string{"/d/a.go": long, "/d/b.md": md, "/e/x": ""}
	m := goldenModel(t, 80, 24, newFixtureFS(files), "/d", "/e")
	m = send(t, cursorTo(t, m, "a.go"), press(tea.KeyF3))
	if !strings.Contains(joined(m), "\x1b[") {
		t.Fatalf("not highlighted: %q", joined(m))
	}
	if s := ansi.Strip(m.statusBarView()); !strings.Contains(s, "[r] Raw") || !strings.Contains(s, "[w] Wrap") {
		t.Errorf("status %q", s)
	}
	m = send(t, m, key('r'))
	if strings.Contains(joined(m), "\x1b") || !top(m).(previewModal).raw {
		t.Fatalf("r: %q", joined(m))
	}
	m = send(t, m, key('r'))
	if !strings.Contains(joined(m), "\x1b[") {
		t.Fatalf("r again: %q", joined(m))
	}
	p := top(m).(previewModal)
	wrapped, seq := len(p.lines), p.seq
	m = send(t, m, key('w'))
	p = top(m).(previewModal)
	if !p.noWrap || len(p.lines) != 4 || wrapped <= 4 || p.seq != seq {
		t.Fatalf("w: %d lines, wrapped %d, read again %v", len(p.lines), wrapped, p.seq != seq)
	}
	for _, l := range p.lines {
		if w := ansi.StringWidth(l); w > previewTextWidth(&m) || !endsReset(l) {
			t.Errorf("cut line %d wide: %q", w, l)
		}
	}
	m = send(t, m, key('w'))
	if p := top(m).(previewModal); p.noWrap || len(p.lines) != wrapped {
		t.Fatalf("w again: %d lines", len(p.lines))
	}
	for _, k := range []rune{'r', 'w'} { // Not in hex
		m = send(t, m, key('h'))
		before := top(m).(previewModal)
		m = send(t, m, key(k))
		if after := top(m).(previewModal); after.raw != before.raw || after.noWrap != before.noWrap {
			t.Errorf("%c changed a hex view", k)
		}
		m = send(t, m, key('h'))
	}
	m = send(t, m, press(tea.KeyEscape))

	// Markdown is laid out for the wrap: w reads it again.
	m = send(t, cursorTo(t, m, "b.md"), press(tea.KeyF3))
	seq = top(m).(previewModal).seq
	m = send(t, m, key('w'))
	if p := top(m).(previewModal); p.seq == seq || p.kind != markdownKind || len(p.content) != 3 {
		t.Fatalf("w on Markdown: read again %v, %s, %q", p.seq != seq, p.kind, p.content)
	}
	m = send(t, m, press(tea.KeyEscape))

	m = send(t, cursorTo(t, m, "a.go"), ctrlQ)
	if !strings.Contains(m.panel.quick, "\x1b[") {
		t.Fatalf("quick view not highlighted: %q", m.panel.quick)
	}
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, key('r'))
	if strings.Contains(m.panel.quick, "\x1b") || !m.panel.raw {
		t.Fatalf("quick view r: %q", m.panel.quick)
	}
	seq = m.panel.seq
	m = send(t, m, key('w'))
	if !m.panel.noWrap || len(m.panelLines(m.panelTextWidth())) != 4 || m.panel.seq != seq {
		t.Fatalf("quick view w: %q, read again %v", m.panelLines(m.panelTextWidth()), m.panel.seq != seq)
	}
	m = send(t, m, key('r'))
	if !strings.Contains(m.panel.quick, "\x1b[") {
		t.Fatalf("quick view r again: %q", m.panel.quick)
	}

	// [preview] syntax = false: plain text.
	off := false
	m.cfg.Preview.Syntax = &off
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, press(tea.KeyUp))
	m = send(t, m, press(tea.KeyDown))
	if strings.Contains(m.panel.quick, "\x1b") || !strings.Contains(m.panel.quick, "package main") {
		t.Fatalf("syntax off: %q", m.panel.quick)
	}
}

// A viewer filled from the cache keeps that document until the read's last stage: its first,
// plainer stage is not shown over it.
func TestViewerCacheHitNoFlicker(t *testing.T) {
	files := map[string]string{"/d/a.go": goSource, "/e/x": ""}
	m := goldenModel(t, 80, 24, newFixtureFS(files), "/d", "/e")
	m = send(t, send(t, cursorTo(t, m, "a.go"), press(tea.KeyF3)), press(tea.KeyEscape))
	var shown []bool // Highlighted, after each stage applied
	next, cmd := m.Update(press(tea.KeyF3))
	m = next.(model)
	if !top(m).(previewModal).filled || !strings.Contains(joined(m), "\x1b[") {
		t.Fatalf("not filled from the cache: %q", joined(m))
	}
	queue := []tea.Msg{cmd()}
	for len(queue) > 0 {
		msg := queue[0]
		queue = queue[1:]
		if b, ok := msg.(tea.BatchMsg); ok {
			for _, c := range b {
				if c != nil {
					queue = append(queue, c())
				}
			}
			continue
		}
		next, cmd := m.Update(msg)
		m = next.(model)
		if _, ok := msg.(previewDoneMsg); ok {
			shown = append(shown, strings.Contains(joined(m), "\x1b["))
		}
		if cmd != nil {
			queue = append(queue, cmd())
		}
	}
	if len(shown) != 2 || !shown[0] || !shown[1] || top(m).(previewModal).filled {
		t.Fatalf("highlighted after each stage: %v", shown)
	}
}

func TestPreviewConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.toml")
	if err := os.WriteFile(path, []byte("[preview]\nsyntax = false\nmarkdown = false\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c, _, err := loadConfig(path)
	if err != nil || c.Preview.options() != (previewOptions{noSyntax: true, noMarkdown: true}) {
		t.Fatalf("%+v, %v", c.Preview.options(), err)
	}
	if (previewConfig{}).options() != (previewOptions{}) {
		t.Error("the defaults are not on")
	}
	if err := os.WriteFile(path, []byte("[preview]\nsyntaxx = true\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "preview.syntaxx") {
		t.Fatalf("an unknown setting: %v", err)
	}
}

func TestHelpListsViewerKeys(t *testing.T) {
	m := newModel("/", "/")
	text := ansi.Strip(strings.Join(m.helpLines(100), "\n"))
	for _, e := range viewerKeys {
		if !strings.Contains(text, e.keys) || !strings.Contains(text, e.help) {
			t.Errorf("help lacks %s", e.keys)
		}
	}
}

// The registry: who owns what of 5.2's share.
func TestSyntaxRegistry(t *testing.T) {
	for name, want := range map[string]previewKind{
		"README.md": markdownKind, "x.MARKDOWN": markdownKind, "a.json": syntaxKind, "b.yaml": syntaxKind,
		"c.yml": syntaxKind, "d.toml": syntaxKind, "e.svg": syntaxKind, "f.html": syntaxKind, "main.go": syntaxKind,
		"notes.txt": textKind,
	} {
		if got := detectKind(file{Name: name}, []byte("x\n")); got != want {
			t.Errorf("%s: %s, want %s", name, got, want)
		}
	}
	if got := detectKind(file{Name: "script"}, []byte("#!/bin/sh\necho hi\n")); got != syntaxKind {
		t.Errorf("a shell script: %s", got)
	}
	// A script without an extension is highlighted by its #! line.
	src := &memSource{files: map[string]string{"/script": "#!/usr/bin/env python3\nprint('hi')\n"}}
	if doc := last(t, src, "/script", colourStyles(), previewOptions{}); !strings.Contains(doc.text(), "\x1b[") {
		t.Errorf("script not highlighted: %q", doc.text())
	}
}

// Deep JSON is not laid out: json.Indent's output grows with the depth on every line.
func TestPrettyJSONNested(t *testing.T) {
	deep := strings.Repeat("[", 100) + "1" + strings.Repeat("]", 100) // Past maxIndentDepth
	nest := strings.Repeat("[", 60) + "1" + strings.Repeat("]", 60)
	wide := "[" + strings.Repeat(nest+",", 2000) + "1]" // 240 KB, laid out it would be ~15 MB
	if indentFits([]byte(deep)) || indentFits([]byte(wide)) || !indentFits([]byte(nest)) {
		t.Fatalf("indentFits: deep %v, wide %v, nest %v", indentFits([]byte(deep)), indentFits([]byte(wide)), indentFits([]byte(nest)))
	}
	if !indentFits([]byte(`{"a":"[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[[\"[["}`)) {
		t.Error("brackets in a string counted")
	}
	src := &memSource{files: map[string]string{"/deep.json": deep, "/wide.json": wide}}
	for _, path := range []string{"/deep.json", "/wide.json"} {
		doc := stages(t, src, path, colourStyles(), previewOptions{}, 60)[0].doc
		if n := len(doc.text()); n > len(src.files[path])+200 {
			t.Errorf("%s laid out to %d bytes", path, n)
		}
	}
	// The bound holds for what json.Indent makes.
	var out bytes.Buffer
	if err := json.Indent(&out, []byte(nest), "", "  "); err != nil || out.Len() > 2*highlightLimit {
		t.Fatal(err)
	}
}

func TestMarkdownTooComplex(t *testing.T) {
	for name, c := range map[string]struct {
		text string
		want bool
	}{
		"plain":           {"# a\n\ntext\n\n- x\n  - y\n", false},
		"quotes":          {strings.Repeat(">", 17) + " deep\n", true},
		"spaced quotes":   {strings.Repeat("> ", 17) + "deep\n", true},
		"16 quotes":       {strings.Repeat(">", 16) + " ok\n", false},
		"lists on a line": {strings.Repeat("- ", 17) + "x\n", true},
		"indented lists":  {strings.Repeat("    ", 17) + "- x\n", true},
		"headings":        {strings.Repeat("# h\n", markdownMaxHeadings+1), true},
		"blocks":          {strings.Repeat("p\n\n", markdownMaxBlocks+1), true},
	} {
		if got := markdownTooComplex(c.text); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
	// Not rendered: highlighted as source under a notice, and cached (it always will be).
	src := &memSource{files: map[string]string{"/q.md": strings.Repeat(">", 40) + " deep\n"}}
	r := newPreviewRunner()
	req := previewRequest{source: src, file: file{Name: "q.md", Path: "/q.md"}, styles: colourStyles(), width: 40, height: 10}
	msg := r.start(slotViewer, 1, req)().(previewDoneMsg)
	msg = msg.next().(previewDoneMsg)
	if msg.doc.lines[0] != "--- Not rendered: too complex ---" || msg.doc.kind == markdownKind {
		t.Fatalf("%s %q", msg.doc.kind, msg.doc.text())
	}
	if _, ok := r.lookup(req); !ok {
		t.Error("not cached")
	}
}

// A render out of time shows the source highlighted under a notice, not cached.
func TestMarkdownOutOfTime(t *testing.T) {
	t.Cleanup(func() { renderMarkdownFunc = renderInProcess })
	renderMarkdownFunc = func(context.Context, previewSlot, markdownJob) ([]string, error) { return nil, errOutOfTime }
	src := &memSource{files: map[string]string{"/r.md": "# T\n"}}
	r := newPreviewRunner()
	req := previewRequest{source: src, file: file{Name: "r.md", Path: "/r.md"}, styles: colourStyles(), width: 40, height: 10}
	msg := r.start(slotViewer, 1, req)().(previewDoneMsg).next().(previewDoneMsg)
	if msg.err != nil || msg.doc.lines[0] != "--- Not rendered: too slow ---" || !strings.Contains(msg.doc.text(), "\x1b[") {
		t.Fatalf("%v %q", msg.err, msg.doc.text())
	}
	if _, ok := r.lookup(req); ok {
		t.Error("a render out of time was cached")
	}
}

// The real child: Twin's executable (here the test binary, whose TestMain hands it to
// markdownChild) renders a document as this process does, and one that takes too long is
// killed at the budget.
func TestMarkdownChild(t *testing.T) {
	if _, err := os.Executable(); err != nil {
		t.Skip(err)
	}
	job := markdownJob{Width: 40, Paint: paintOf(colourStyles().markdown), Text: "# Title\n\nA [link](https://x.org) and `code`.\n"}
	want, _ := renderInProcess(context.Background(), slotViewer, job)
	got, err := renderInChild(context.Background(), slotViewer, job)
	if err != nil || strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%v\n%q\nwant %q", err, got, want)
	}

	budget := highlightBudget
	t.Cleanup(func() { highlightBudget = budget })
	highlightBudget = 300 * time.Millisecond
	slow := markdownJob{Width: 40, Text: strings.Repeat(">", 2000) + " deep\n"} // Minutes for goldmark
	begin := time.Now()
	if _, err := renderInChild(context.Background(), slotPanel, slow); !errors.Is(err, errOutOfTime) {
		t.Fatalf("err %v", err)
	}
	if d := time.Since(begin); d > 5*time.Second {
		t.Fatalf("killed after %v", d)
	}
	// A cancelled request ends the child too.
	ctx, cancel := context.WithCancel(context.Background())
	highlightBudget = time.Minute
	time.AfterFunc(100*time.Millisecond, cancel)
	begin = time.Now()
	if _, err := renderInChild(ctx, slotPanel, slow); err == nil || time.Since(begin) > 5*time.Second {
		t.Fatalf("cancel: %v after %v", err, time.Since(begin))
	}
}

// A highlighter that panics is reported, with the plain text kept, and nothing cached.
func TestHighlightPanicReported(t *testing.T) {
	t.Cleanup(func() { highlightFunc = highlightLines })
	highlightFunc = func(string, string, *styles, *atomic.Bool) ([]string, bool) { panic("lexer") }
	src := &memSource{files: map[string]string{"/a.go": goSource}}
	r := newPreviewRunner()
	req := previewRequest{source: src, file: file{Name: "a.go", Path: "/a.go"}, styles: colourStyles()}
	msg := r.start(slotViewer, 1, req)().(previewDoneMsg).next().(previewDoneMsg)
	if !errors.Is(msg.err, errRenderPanic) || !msg.kept || msg.doc.text() != safePreview(goSource) {
		t.Fatalf("%v kept %v %q", msg.err, msg.kept, msg.doc.text())
	}
	if _, ok := r.lookup(req); ok {
		t.Error("cached")
	}
}

// A head is cut back to its last whole line only when that drops no more than a long line:
// a licence line before a minified bundle keeps the bundle, shown plain.
func TestHeadLines(t *testing.T) {
	short := "a\nb\nc"
	if got := string(headLines([]byte(short), 4)); got != "a\nb" {
		t.Errorf("short: %q", got)
	}
	bundle := []byte("/*! licence */\n" + strings.Repeat("y", highlightLimit))
	if got := headLines(bundle, highlightLimit); len(got) != highlightLimit {
		t.Errorf("bundle: %d bytes kept, want %d", len(got), highlightLimit)
	}
	if got := headLines([]byte(strings.Repeat("z", 100)), 10); len(got) != 10 {
		t.Errorf("no line feed: %d bytes", len(got))
	}
}
