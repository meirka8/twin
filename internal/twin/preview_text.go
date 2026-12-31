package twin

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/alecthomas/chroma/v2"
	"github.com/alecthomas/chroma/v2/lexers"
	"github.com/gabriel-vasile/mimetype"
)

// Syntax highlighting in the preview: source code and config files, coloured by chroma with
// the theme's palette (styles.syntax), and JSON laid out by json.Indent.
//
// Rules:
//
//   - Two stages: the file as plain text at once, then the highlighted text as next. The
//     plain stage is also what stays when highlighting is not to be: the raw option, [preview]
//     syntax = false, no colour (styles.plain), a line over highlightLineLimit characters
//     (minified code makes the lexers slow), no lexer found, or a run over highlightBudget.
//   - The previewer reads the file itself (wholeFile): up to highlightLimit, or jsonLimit for
//     JSON, which json.Indent lays out when it is valid (the larger read only feeds it: what is
//     shown is still at most highlightLimit); invalid JSON is shown as it is. The
//     text laid out must still be within highlightLimit to be highlighted. Of a file longer
//     than that, its first highlightLimit bytes up to their last line feed (headLines) are
//     shown and highlighted, partial; a construct the cut leaves open (a comment, a string)
//     is coloured to its end.
//   - The lexer comes from the file name, then the MIME type of the start, then chroma's
//     content analysis of at most analyseHead bytes.
//   - The text goes through stripControls before chroma, and every line chroma's tokens make
//     through sgrOnly, each coloured token ended by a reset (see preview.go).
//   - chroma's regular expressions (regexp2) can backtrack for long: a run gets
//     highlightBudget, waiting for its slot's turn included, and is abandoned past it or when
//     the request is cancelled. An abandoned run stops at its next token (stop), but one
//     token can take long, so each slot has a semaphore of one: at most one run per slot is
//     under way, abandoned or not, and a request that cannot get it within the budget shows
//     plain text. A run that panics shows plain text too.
//   - A file that is not text after all (invalid UTF-8, NUL) gets the binary document.

// syntaxKind is a file shown highlighted.
const syntaxKind previewKind = "syntax"

// The limits of highlighting; see the rules above.
const (
	highlightLimit     = 512 << 10
	jsonLimit          = 1 << 20
	highlightLineLimit = 10000
	analyseHead        = 4 << 10
)

// highlightBudget is how long a highlighting run gets. Tests lower it.
var highlightBudget = time.Second

// syntaxExts are the extensions highlighting takes: config formats and source code.
var syntaxExts = []string{
	".json", ".jsonc", ".json5", ".yaml", ".yml", ".toml", ".ini", ".cfg", ".conf", ".properties", ".env",
	".svg", ".html", ".htm", ".xhtml", ".xml", ".xsd", ".xsl", ".css", ".scss", ".sass", ".less",
	".go", ".c", ".h", ".cc", ".cpp", ".cxx", ".hh", ".hpp", ".hxx", ".m", ".mm", ".rs", ".zig", ".nim", ".v", ".d",
	".py", ".pyi", ".rb", ".pl", ".pm", ".php", ".lua", ".tcl", ".r", ".jl", ".dart", ".swift",
	".js", ".mjs", ".cjs", ".jsx", ".ts", ".mts", ".cts", ".tsx", ".vue", ".svelte",
	".java", ".kt", ".kts", ".scala", ".groovy", ".gradle", ".clj", ".cljs", ".edn", ".cs", ".fs", ".vb",
	".hs", ".ml", ".mli", ".ex", ".exs", ".erl", ".hrl", ".elm", ".lisp", ".el", ".scm", ".rkt",
	".sh", ".bash", ".zsh", ".fish", ".ps1", ".bat", ".cmd", ".awk", ".vim",
	".sql", ".graphql", ".gql", ".proto", ".tf", ".hcl", ".nix", ".cmake", ".mk", ".mak", ".dockerfile",
	".diff", ".patch", ".tex", ".sty", ".bib", ".rst", ".adoc", ".f90", ".f", ".pas", ".asm", ".s",
}

// syntaxMIMEs are the types of a start that make a file without one of syntaxExts
// highlighted: scripts by their #! line, and documents that say what they are.
var syntaxMIMEs = []string{
	"application/json", "text/html", "image/svg+xml", "text/xml", "text/javascript",
	"text/x-lua", "text/x-perl", "text/x-php", "text/x-python", "text/x-ruby", "text/x-shellscript", "text/x-tcl",
}

func init() {
	registerPreviewer(syntaxKind, syntaxPreviewer{})
	registerExts(syntaxKind, syntaxExts...)
	registerMIMEs(syntaxKind, syntaxMIMEs...)
}

// syntaxPreviewer shows a file highlighted; see the rules above.
type syntaxPreviewer struct{}

func (syntaxPreviewer) traits() previewTraits { return previewTraits{wholeFile: true} }

func (syntaxPreviewer) preview(req previewRequest) (previewStage, error) {
	isJSON := strings.EqualFold(filepath.Ext(req.file.Name), ".json")
	limit := highlightLimit
	if isJSON {
		limit = jsonLimit
	}
	text, more, err := readPreviewHead(req, limit)
	if err != nil {
		return previewStage{}, err
	}
	if textOrBinary(text) == binaryKind {
		return binaryStage(req)
	}
	if isJSON && !more && !req.opts.raw && indentFits(text) {
		var out bytes.Buffer
		if json.Indent(&out, text, "", "  ") == nil {
			text = out.Bytes()
		}
	}
	if more {
		text = headLines(text, highlightLimit)
	}
	doc := plainDoc(text, more)
	doc.reads = readCode // Highlighted or not: its lines read from the left
	switch {
	case !wantHighlight(req):
		return previewStage{doc: doc}, nil
	case len(text) > highlightLimit:
		return previewStage{doc: withNotice(doc, "Not highlighted: too large")}, nil
	case longLine(string(text)):
		return previewStage{doc: withNotice(doc, "Not highlighted: a line is too long")}, nil
	}
	return highlightStage(req, doc, string(text)), nil
}

// highlightStage is doc, the plain text of text, followed by text highlighted for req. Out of
// time or its slot busy, the plain text stays with a notice, transient; a panic is reported.
func highlightStage(req previewRequest, doc previewDoc, text string) previewStage {
	name, highlight := req.file.Name, highlightFunc
	return previewStage{doc: doc, next: func(ctx context.Context) (previewStage, error) {
		lines, ok, err := runBudgeted(ctx, req.slot, func(stop *atomic.Bool) ([]string, bool) {
			return highlight(name, text, req.styles, stop)
		})
		switch {
		case ctx.Err() != nil:
			return previewStage{}, ctx.Err()
		case errors.Is(err, errOutOfTime):
			return previewStage{doc: withNotice(doc, "Not highlighted: too slow"), transient: true}, nil
		case err != nil:
			return previewStage{}, err
		case ok:
			doc.kind, doc.lines = syntaxKind, lines
		}
		return previewStage{doc: doc}, nil
	}}
}

// withNotice is doc under a line of notice: why it is not highlighted or rendered.
func withNotice(doc previewDoc, notice string) previewDoc {
	doc.lines = append([]string{safeText("--- " + notice + " ---")}, doc.lines...)
	return doc
}

// wantHighlight reports whether req's file is to be highlighted at all: not raw, highlighting
// on, and colours to do it with.
func wantHighlight(req previewRequest) bool {
	return !req.opts.raw && !req.opts.noSyntax && req.styles != nil && !req.styles.plain
}

// binaryStage is the binary document of req's file (the hex view's), for a previewer whose
// file turned out not to be text. Transient: that previewer's documents are per size, these
// are not.
func binaryStage(req previewRequest) (previewStage, error) {
	req.kind = binaryKind
	stage, err := previewers[binaryKind].preview(req)
	stage.transient = true
	return stage, err
}

// plainDoc is text as a plain text document; more says the file went on past it.
func plainDoc(text []byte, more bool) previewDoc {
	doc := previewDoc{kind: textKind, partial: more, lines: docLines(safePreview(string(text)))}
	if more {
		doc.note = fmt.Sprintf("the first %d KB", max(len(text)/1024, 1))
	}
	return doc
}

// headLines is the start of text, the head of a longer file, that a highlighter is given:
// at most limit bytes, ending at the last line feed within them, so that no line is cut.
// When what follows that line feed is longer than a line highlighting takes anyway (a
// minified bundle after a licence line), or there is no line feed, the head is cut at limit,
// on a whole character, and longLine shows it plain.
func headLines(text []byte, limit int) []byte {
	text = text[:cutUTF8(string(text), limit)]
	if i := bytes.LastIndexByte(text, '\n'); i > 0 && len(text)-i <= 4*highlightLineLimit {
		return text[:i]
	}
	return text
}

// maxIndentDepth is the deepest JSON json.Indent lays out.
const maxIndentDepth = 64

// indentFits reports whether json.Indent of text stays within highlightLimit bytes and
// maxIndentDepth levels: each line it starts is indented by its depth, so deep nesting grows
// the text quadratically. One pass, outside strings, adding up an upper bound of its output.
func indentFits(text []byte) bool {
	depth, size, inString, escaped := 0, 0, false, false
	line := func() { size += 1 + 2*depth }
	for _, c := range text {
		size++
		switch {
		case inString:
			switch {
			case escaped:
				escaped = false
			case c == '\\':
				escaped = true
			case c == '"':
				inString = false
			}
		case c == '"':
			inString = true
		case c == '{' || c == '[':
			depth++
			line()
		case c == '}' || c == ']':
			depth = max(depth-1, 0)
			line()
		case c == ',':
			line()
		case c == ':':
			size++
		}
		if depth > maxIndentDepth || size > highlightLimit {
			return false
		}
	}
	return true
}

// highlightFunc highlights text; tests replace it to make a run slow.
var highlightFunc = highlightLines

// highlightLines is text, a file called name, highlighted with st.syntax, in lines safe to
// draw. ok is false when there is nothing to highlight it with (no lexer, a line too long),
// or stop was set, or chroma failed.
func highlightLines(name, text string, st *styles, stop *atomic.Bool) (lines []string, ok bool) {
	text = stripControls(text)
	lexer := lexers.Match(filepath.Base(name))
	if lexer == nil {
		head := text[:cutUTF8(text, analyseHead)]
		lexer = lexers.MatchMimeType(mimetype.Detect([]byte(head)).String())
		if lexer == nil {
			lexer = lexers.Analyse(head)
		}
	}
	if lexer == nil || stop.Load() {
		return nil, false
	}
	it, err := chroma.Coalesce(lexer).Tokenise(nil, text)
	if err != nil {
		return nil, false
	}
	var prefixes [syntaxClasses]string
	for c, s := range st.syntax {
		r := s.Render("x")
		prefixes[c] = r[:strings.IndexByte(r, 'x')]
	}
	var b strings.Builder
	for tok := it(); tok != chroma.EOF; tok = it() {
		if stop.Load() {
			return nil, false
		}
		prefix := prefixes[syntaxClassOf(tok.Type)]
		for i, part := range strings.Split(tok.Value, "\n") {
			if i > 0 {
				lines = append(lines, squeezeSGR(sgrOnly(b.String())))
				b.Reset()
			}
			if part == "" {
				continue
			}
			if prefix == "" {
				b.WriteString(part)
			} else {
				b.WriteString(prefix + part + sgrReset)
			}
		}
	}
	lines = append(lines, squeezeSGR(sgrOnly(b.String())))
	// A lexer may add a line feed to text without one at its end: as many lines as the text.
	if want := strings.Count(text, "\n") + 1; len(lines) > want {
		lines = lines[:want]
	}
	return lines, true
}

// Sequences squeezeSGR takes out: SGRs that a reset follows (they colour nothing), and
// resets that end nothing.
var (
	emptySGR   = regexp.MustCompile(`(?:\x1b\[[0-9;:]*m)+(\x1b\[0?m)`)
	idleResets = regexp.MustCompile(`^(?:\x1b\[0?m)+|(?:\x1b\[0?m)+$`)
)

// squeezeSGR is line, an SGR line, without the sequences that change nothing on screen,
// the resets at its ends included: the runner ends a line that keeps an SGR with one
// (sgrLines).
func squeezeSGR(line string) string {
	if strings.IndexByte(line, 0x1b) < 0 {
		return line
	}
	return idleResets.ReplaceAllString(emptySGR.ReplaceAllString(line, "$1"), "")
}

// longLine reports whether a line of text is over highlightLineLimit characters.
func longLine(text string) bool {
	for line := range strings.SplitSeq(text, "\n") {
		if len(line) > highlightLineLimit && utf8.RuneCountInString(line) > highlightLineLimit {
			return true
		}
	}
	return false
}

// cutUTF8 is the length of the longest start of s of at most n bytes that ends at a whole
// character.
func cutUTF8(s string, n int) int {
	if n >= len(s) {
		return len(s)
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return n
}

// syntaxClassOf is the class of chroma's token type t.
func syntaxClassOf(t chroma.TokenType) syntaxClass {
	switch {
	case t == chroma.Error || t == chroma.GenericError:
		return syntaxError
	case t.InCategory(chroma.Comment):
		if t.InSubCategory(chroma.CommentPreproc) {
			return syntaxMeta
		}
		return syntaxComment
	case t == chroma.KeywordType:
		return syntaxType
	case t.InCategory(chroma.Keyword), t == chroma.NameTag:
		return syntaxKeyword
	case t.InSubCategory(chroma.LiteralString):
		return syntaxString
	case t.InCategory(chroma.Literal):
		return syntaxNumber
	case t == chroma.NameDecorator:
		return syntaxMeta
	case t == chroma.NameFunction, t == chroma.NameFunctionMagic, t == chroma.NameClass, t == chroma.NameBuiltin,
		t == chroma.NameBuiltinPseudo, t == chroma.NameAttribute:
		return syntaxName
	case t == chroma.GenericInserted:
		return syntaxInserted
	case t == chroma.GenericDeleted:
		return syntaxDeleted
	case t == chroma.GenericHeading, t == chroma.GenericSubheading:
		return syntaxHeading
	}
	return syntaxText
}

// richSlots are the semaphores of the rich renderers' runs, one per preview slot; see the
// rules above.
var richSlots = func() (s [previewSlots]chan struct{}) {
	for i := range s {
		s[i] = make(chan struct{}, 1)
	}
	return s
}()

// The errors of runBudgeted: a renderer that panicked, and one out of time (or its slot's
// turn not come within it).
var (
	errRenderPanic = errors.New("the renderer failed")
	errOutOfTime   = errors.New("out of time")
)

// richBudget is how long a run gets in slot: the viewer, opened on purpose, waits longer
// than quick view, which follows the cursor.
func richBudget(slot previewSlot) time.Duration {
	if slot == slotViewer {
		return 3 * highlightBudget
	}
	return highlightBudget
}

// runBudgeted runs work for slot within its budget (richBudget), waiting for the slot's turn
// included, and returns what it made and whether work said it did. err is errOutOfTime when
// the budget ran out or ctx ended, errRenderPanic when work panicked. Past the budget or ctx,
// work is told to stop and left to finish on its own, holding the slot's turn until it
// does.
func runBudgeted[T any](ctx context.Context, slot previewSlot, work func(stop *atomic.Bool) (T, bool)) (v T, ok bool, err error) {
	timer := time.NewTimer(richBudget(slot))
	defer timer.Stop()
	sem := richSlots[slot]
	select {
	case sem <- struct{}{}:
	case <-timer.C:
		return v, false, errOutOfTime
	case <-ctx.Done():
		return v, false, errOutOfTime
	}
	type result struct {
		v   T
		ok  bool
		err error
	}
	stop := new(atomic.Bool)
	done := make(chan result, 1)
	go func() {
		defer func() { <-sem }()
		defer func() {
			if recover() != nil {
				done <- result{err: errRenderPanic}
			}
		}()
		v, ok := work(stop)
		done <- result{v: v, ok: ok}
	}()
	select {
	case r := <-done:
		return r.v, r.ok, r.err
	case <-timer.C:
	case <-ctx.Done():
	}
	stop.Store(true)
	return v, false, errOutOfTime
}
