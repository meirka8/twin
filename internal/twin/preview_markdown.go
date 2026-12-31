package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image/color"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"charm.land/glamour/v2"
	gansi "charm.land/glamour/v2/ansi"
	"github.com/charmbracelet/x/ansi"
	"golang.org/x/sys/unix"
)

// Markdown in the preview, rendered by glamour with the theme's colours
// (styles.markdown) to the width of the text area, so a document is per size (bySize).
//
// Rules:
//
//   - Two stages, as highlighting (preview_text.go): the file as plain text, then rendered as
//     next. Plain text stays with the raw option. A file over markdownLimit is not rendered:
//     its source is highlighted under "Not rendered: too large", up to highlightLimit (its
//     start, partial, as highlighting cuts it: headLines). With [preview] markdown = false
//     the file is highlighted as source.
//   - goldmark and glamour cannot be stopped, and some inputs take them minutes (nested
//     quotes, thousands of headings, whose ids are made unique one by one). So the render
//     runs in a child process (renderInChild): Twin's own executable again, with
//     markdownChildEnv set, which main (and TestMain) hand to markdownChild before anything
//     else. It reads a markdownJob on stdin and writes the lines on stdout, under its own
//     limits of memory and CPU time; the parent starts it in its own process group, kills
//     the group at the budget (richBudget) or when the request is cancelled, and reads at
//     most markdownOutLimit bytes of it. A text that looks too deep or too long
//     (markdownTooComplex) is not given to it at all. Where it is not rendered, the source is
//     shown highlighted under a notice; out of time, that is transient (not cached).
//   - The text goes through stripControls, and every numeric character reference to a
//     character stripControls draws as "?" (&#27;, &#x1b, &#000027;) becomes &#xFFFD;
//     (safeReferences), since goldmark and glamour (html.UnescapeString) would turn it back
//     into that character. The output goes through sgrOnly in the child and again in the
//     parent, which also drops glamour's OSC 8 hyperlinks: a link shows its text and URL.
//   - Code blocks get one colour, not chroma. Images are never loaded (glamour's
//     ImageProtocolNone, no remote images): their text and URL show.
//   - No colour (styles.plain) renders with glamour's ASCII layout and no colour at all.

// markdownKind is a Markdown file.
const markdownKind previewKind = "markdown"

// markdownLimit is the largest Markdown file rendered.
const markdownLimit = 64 << 10

// markdownNoWrap is the width a document is laid out to when lines are not to wrap.
const markdownNoWrap = 1 << 10

// markdownMinWidth is the narrowest a document is laid out to, whatever the text area.
const markdownMinWidth = 8

// The limits of markdownTooComplex: quotes and lists nested deeper than markdownMaxDepth,
// more than markdownMaxHeadings headings or markdownMaxBlocks blocks.
const (
	markdownMaxDepth    = 16
	markdownMaxHeadings = 1000
	markdownMaxBlocks   = 2000
)

func init() {
	registerPreviewer(markdownKind, markdownPreviewer{})
	registerExts(markdownKind, ".md", ".markdown")
}

// markdownPreviewer shows a Markdown file rendered; see the rules above.
type markdownPreviewer struct{}

func (markdownPreviewer) traits() previewTraits { return previewTraits{wholeFile: true, bySize: true} }

func (markdownPreviewer) preview(req previewRequest) (previewStage, error) {
	text, more, err := readPreviewHead(req, highlightLimit)
	if err != nil {
		return previewStage{}, err
	}
	if textOrBinary(text) == binaryKind {
		return binaryStage(req)
	}
	if more {
		text = headLines(text, highlightLimit)
	}
	doc := plainDoc(text, more)
	doc.reads = readText // Its source is prose, highlighted or not: paragraphs
	s := string(text)
	switch {
	case req.opts.raw:
		return previewStage{doc: doc}, nil
	case req.opts.noMarkdown:
		if !wantHighlight(req) {
			return previewStage{doc: doc}, nil
		}
		if longLine(s) {
			return previewStage{doc: withNotice(doc, "Not highlighted: a line is too long")}, nil
		}
		return highlightStage(req, doc, s), nil
	case more || len(text) > markdownLimit:
		return sourceStage(req, doc, s, "Not rendered: too large", false), nil
	case markdownTooComplex(s):
		return sourceStage(req, doc, s, "Not rendered: too complex", false), nil
	}
	width := max(req.width, markdownMinWidth)
	if req.opts.noWrap {
		width = markdownNoWrap
	}
	job := markdownJob{Width: width, Text: safeReferences(stripControls(s))}
	if req.styles != nil && !req.styles.plain {
		job.Paint = paintOf(req.styles.markdown)
	}
	render := renderMarkdownFunc
	return previewStage{doc: doc, next: func(ctx context.Context) (previewStage, error) {
		lines, err := render(ctx, req.slot, job)
		switch {
		case ctx.Err() != nil:
			return previewStage{}, ctx.Err()
		case err == nil:
			doc.kind, doc.lines, doc.reads = markdownKind, lines, readMarkdown
			return previewStage{doc: doc}, nil
		case errors.Is(err, errOutOfTime):
			return sourceNow(ctx, req, doc, s, "Not rendered: too slow", true)
		}
		return sourceNow(ctx, req, doc, s, "Not rendered: "+err.Error(), true)
	}}, nil
}

// sourceStage is doc, the plain text of s, followed by s highlighted, under notice; transient
// says the outcome is not to be cached.
func sourceStage(req previewRequest, doc previewDoc, s, notice string, transient bool) previewStage {
	return previewStage{doc: doc, next: func(ctx context.Context) (previewStage, error) {
		return sourceNow(ctx, req, doc, s, notice, transient)
	}}
}

// sourceNow is the last stage of sourceStage: s highlighted (or doc's plain text, when it is
// not to be or cannot be: a line over highlightLineLimit) under notice.
func sourceNow(ctx context.Context, req previewRequest, doc previewDoc, s, notice string, transient bool) (previewStage, error) {
	if wantHighlight(req) && !longLine(s) {
		highlight := highlightFunc
		lines, ok, err := runBudgeted(ctx, req.slot, func(stop *atomic.Bool) ([]string, bool) {
			return highlight(req.file.Name, s, req.styles, stop)
		})
		if ctx.Err() != nil {
			return previewStage{}, ctx.Err()
		}
		if err == nil && ok {
			doc.kind, doc.lines = syntaxKind, lines
		}
		transient = transient || err != nil
	}
	return previewStage{doc: withNotice(doc, notice), transient: transient}, nil
}

// markdownTooComplex reports whether text holds quotes or lists nested deeper than
// markdownMaxDepth, or more headings or blocks than the render is given: what makes goldmark
// and glamour slow. A cheap look at the starts of lines, not a parse.
func markdownTooComplex(text string) bool {
	headings, blocks, blank := 0, 0, true
	for line := range strings.SplitSeq(text, "\n") {
		depth, i := 0, 0
		for i < len(line) {
			switch c := line[i]; {
			case c == ' ' || c == '\t':
				i++
				continue
			case c == '>':
				depth++
				i++
				continue
			case (c == '-' || c == '*' || c == '+') && i+1 < len(line) && (line[i+1] == ' ' || line[i+1] == '\t'):
				depth++
				i += 2
				continue
			}
			break
		}
		depth += strings.Count(line[:i], "    ") // Indented lists nest too
		if depth > markdownMaxDepth {
			return true
		}
		if i < len(line) && line[i] == '#' {
			headings++
		}
		empty := strings.TrimSpace(line) == ""
		if blank && !empty {
			blocks++
		}
		blank = empty
	}
	return headings > markdownMaxHeadings || blocks > markdownMaxBlocks
}

// markdownPaint are the colours of a rendered document, as glamour reads them (colorString);
// nil, the terminal's own. Nil as a whole, no colour at all.
type markdownPaint struct {
	Heading, Link, LinkText, Code, Quote, Rule, Image *string
}

// paintOf is c as a markdownPaint.
func paintOf(c markdownColors) *markdownPaint {
	return &markdownPaint{Heading: colorString(c.heading), Link: colorString(c.link), LinkText: colorString(c.linkText),
		Code: colorString(c.code), Quote: colorString(c.quote), Rule: colorString(c.rule), Image: colorString(c.image)}
}

// markdownJob is what the child renders: Text, ready for glamour (see the rules), Width
// cells wide, with Paint.
type markdownJob struct {
	Width int
	Paint *markdownPaint
	Text  string
}

// markdownChildEnv, set to 1, makes Twin's executable a Markdown renderer (markdownChild).
const markdownChildEnv = "TWIN_RENDER_MARKDOWN"

// The child's limits: how many bytes of output the parent reads, and the child's memory
// (its data segment, which counts what Go maps for its heap) and CPU seconds.
const (
	markdownOutLimit = 16 << 20
	markdownMemLimit = 1 << 30
	markdownCPULimit = 10
)

// renderMarkdownFunc renders a job for slot; TestMain replaces it with renderInProcess.
var renderMarkdownFunc = renderInChild

// renderInChild renders job in a child process (see the rules): its lines, made safe again,
// or errOutOfTime past the budget, or another error when the child could not render.
func renderInChild(ctx context.Context, slot previewSlot, job markdownJob) ([]string, error) {
	// /proc/self/exe is this very binary, even if the file at its path was replaced or
	// deleted since Twin started: never another program.
	const exe = "/proc/self/exe"
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false) // "<" as is, so the child's input limit holds for any text
	if err := enc.Encode(job); err != nil {
		return nil, err
	}
	in := buf.Bytes()
	run, cancel := context.WithTimeout(ctx, richBudget(slot))
	defer cancel()
	cmd := exec.CommandContext(run, exe)
	cmd.Env = []string{markdownChildEnv + "=1"}
	cmd.Stdin = bytes.NewReader(in)
	out := &cappedBuffer{limit: markdownOutLimit + 1} // One byte past the limit tells it was passed (capped_exec.go)
	cmd.Stdout = out
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true} // Off Twin's terminal, its own group
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = time.Second
	err := cmd.Run() // cmd.Cancel kills the group; the child starts no process of its own
	if run.Err() != nil {
		return nil, errOutOfTime
	}
	if err != nil {
		return nil, fmt.Errorf("the renderer failed: %w", err)
	}
	if out.Len() > markdownOutLimit {
		return nil, errors.New("too much output")
	}
	var lines []string
	if err := json.Unmarshal(out.Bytes(), &lines); err != nil {
		return nil, fmt.Errorf("the renderer failed: %w", err)
	}
	for i, l := range lines {
		lines[i] = squeezeSGR(sgrOnly(l))
	}
	return lines, nil
}

// renderInProcess renders job here: for tests, which cannot re-execute Twin.
func renderInProcess(_ context.Context, _ previewSlot, job markdownJob) ([]string, error) {
	lines, ok := renderMarkdown(job)
	if !ok {
		return nil, errors.New("glamour failed")
	}
	return lines, nil
}

// markdownChild is the child's whole run: it limits itself, reads a markdownJob from in and
// writes the lines on out as JSON. It returns the exit status.
func markdownChild(in io.Reader, out io.Writer) int {
	// RLIMIT_DATA, not RLIMIT_AS: Go reserves address space far beyond what it uses.
	_ = unix.Setrlimit(unix.RLIMIT_DATA, &unix.Rlimit{Cur: markdownMemLimit, Max: markdownMemLimit})
	_ = unix.Setrlimit(unix.RLIMIT_CPU, &unix.Rlimit{Cur: markdownCPULimit, Max: markdownCPULimit})
	var job markdownJob
	if err := json.NewDecoder(io.LimitReader(in, 4*markdownLimit+4096)).Decode(&job); err != nil {
		return 2
	}
	job.Text = safeReferences(stripControls(job.Text)) // The parent did; a child trusts nothing
	lines, ok := renderMarkdown(job)
	if !ok {
		return 1
	}
	if err := json.NewEncoder(out).Encode(lines); err != nil {
		return 1
	}
	return 0
}

// renderMarkdown is job's text rendered, in lines safe to draw, without the blank lines
// around it and the spaces at the ends of lines.
func renderMarkdown(job markdownJob) ([]string, bool) {
	r, err := glamour.NewTermRenderer(glamour.WithStyles(markdownStyle(job.Paint)), glamour.WithWordWrap(max(job.Width, 1)))
	if err != nil {
		return nil, false
	}
	out, err := r.Render(job.Text)
	if err != nil {
		return nil, false
	}
	lines := strings.Split(out, "\n")
	for i, l := range lines {
		lines[i] = squeezeSGR(trimRightSpace(sgrOnly(l)))
	}
	start, end := 0, len(lines)
	for start < end && ansi.Strip(lines[start]) == "" {
		start++
	}
	for end > start && ansi.Strip(lines[end-1]) == "" {
		end--
	}
	return lines[start:end], true
}

// trimRightSpace drops the spaces at the end of line, an SGR line, keeping its sequences.
func trimRightSpace(line string) string {
	visible := strings.TrimRight(ansi.Strip(line), "  ")
	w := ansi.StringWidth(visible)
	if w == ansi.StringWidth(line) {
		return line
	}
	cut := ansi.Truncate(line, w, "")
	if strings.IndexByte(cut, 0x1b) >= 0 {
		cut += sgrReset
	}
	return cut
}

// references are HTML's numeric character references, which Markdown resolves.
var references = regexp.MustCompile(`&#(?:[xX]([0-9a-fA-F]+)|([0-9]+));?`)

// safeReferences replaces the numeric character references in text to a character
// stripControls draws as "?" (standsIn) with one to U+FFFD, in every spelling a decoder
// takes: without the ";", with leading zeros, too large to be a character.
func safeReferences(text string) string {
	if !strings.Contains(text, "&#") {
		return text
	}
	return references.ReplaceAllStringFunc(text, func(ref string) string {
		m := references.FindStringSubmatch(ref)
		var n uint64
		var err error
		if m[1] != "" {
			n, err = strconv.ParseUint(m[1], 16, 32)
		} else {
			n, err = strconv.ParseUint(m[2], 10, 32)
		}
		if err != nil || n > 0x10ffff || standsIn(rune(n)) {
			return "&#xFFFD;"
		}
		return ref
	})
}

// markdownStyle is glamour's style: the ASCII layout without margins, with paint's colours
// unless it is nil.
func markdownStyle(paint *markdownPaint) gansi.StyleConfig {
	str := func(s string) *string { return &s }
	yes := func() *bool { b := true; return &b }
	zero := func() *uint { var u uint; return &u }
	two := func() *uint { u := uint(2); return &u }
	s := gansi.StyleConfig{
		Document:              gansi.StyleBlock{Margin: zero()},
		BlockQuote:            gansi.StyleBlock{Indent: func() *uint { u := uint(1); return &u }(), IndentToken: str("| ")},
		List:                  gansi.StyleList{LevelIndent: 2},
		Heading:               gansi.StyleBlock{StylePrimitive: gansi.StylePrimitive{BlockSuffix: "\n", Bold: yes()}},
		H1:                    gansi.StyleBlock{StylePrimitive: gansi.StylePrimitive{Prefix: "# "}},
		H2:                    gansi.StyleBlock{StylePrimitive: gansi.StylePrimitive{Prefix: "## "}},
		H3:                    gansi.StyleBlock{StylePrimitive: gansi.StylePrimitive{Prefix: "### "}},
		H4:                    gansi.StyleBlock{StylePrimitive: gansi.StylePrimitive{Prefix: "#### "}},
		H5:                    gansi.StyleBlock{StylePrimitive: gansi.StylePrimitive{Prefix: "##### "}},
		H6:                    gansi.StyleBlock{StylePrimitive: gansi.StylePrimitive{Prefix: "###### "}},
		Strikethrough:         gansi.StylePrimitive{CrossedOut: yes()},
		Emph:                  gansi.StylePrimitive{Italic: yes()},
		Strong:                gansi.StylePrimitive{Bold: yes()},
		HorizontalRule:        gansi.StylePrimitive{Format: "\n--------\n"},
		Item:                  gansi.StylePrimitive{BlockPrefix: "- "},
		Enumeration:           gansi.StylePrimitive{BlockPrefix: ". "},
		Task:                  gansi.StyleTask{Ticked: "[x] ", Unticked: "[ ] "},
		Link:                  gansi.StylePrimitive{Underline: yes()},
		ImageText:             gansi.StylePrimitive{Format: "Image: {{.text}} →"},
		Code:                  gansi.StyleBlock{StylePrimitive: gansi.StylePrimitive{BlockPrefix: "`", BlockSuffix: "`"}},
		CodeBlock:             gansi.StyleCodeBlock{StyleBlock: gansi.StyleBlock{Margin: two()}},
		Table:                 gansi.StyleTable{CenterSeparator: str("|"), ColumnSeparator: str("|"), RowSeparator: str("-")},
		DefinitionDescription: gansi.StylePrimitive{BlockPrefix: "\n  "},
	}
	if paint == nil {
		return s
	}
	c := paint
	s.Heading.Color = c.Heading
	s.Link.Color = c.Link
	s.LinkText.Color = c.LinkText
	s.Code.Color = c.Code
	s.Code.BlockPrefix, s.Code.BlockSuffix = "", ""
	s.CodeBlock.Color = c.Code
	s.BlockQuote.Color = c.Quote
	s.HorizontalRule.Color = c.Rule
	s.ImageText.Color = c.Image
	s.Image.Color = c.Link
	return s
}

// colorString is c as glamour reads a colour: one of the terminal's 16 or 256 by number, so
// that the 16-colour theme stays in the terminal's colours, or "#rrggbb"; nil for nil.
func colorString(c color.Color) *string {
	var s string
	switch c := c.(type) {
	case nil:
		return nil
	case ansi.BasicColor:
		s = strconv.Itoa(int(c))
	case ansi.IndexedColor:
		s = strconv.Itoa(int(c))
	default:
		r, g, b, _ := c.RGBA()
		s = fmt.Sprintf("#%02x%02x%02x", r>>8, g>>8, b>>8)
	}
	return &s
}
