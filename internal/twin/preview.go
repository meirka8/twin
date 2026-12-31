package twin

import (
	"bytes"
	"container/list"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/gabriel-vasile/mimetype"
	"golang.org/x/sys/unix"
)

// The preview pipeline, under both the viewer (F3, modal_preview.go) and quick view
// (Ctrl+Q, panel.go). A request names an entry as listed; the runner reads the start of the
// file through the pane's Source (at most previewLimit bytes), detectKind says what it is,
// and the previewer registered for that kind makes a previewDoc of it: lines ready to draw.
// The consumers word their own notes around a document (viewerLines, quickLines), from its
// kind, partial and note, so one document serves both.
//
// Rules:
//
//   - A previewer is one file and one registerPreviewer call (in its init), with its kind,
//     and registerExts / registerMIMEs for the names and types that lead to it. Kinds are
//     strings, so files never share a list. A kind with no previewer, or a localOnly one on
//     another source, falls back to the text/binary decision. Registering a kind, an
//     extension or a MIME type twice panics. Who owns what:
//     .md, .markdown → markdown (5.2); .json, .yaml, .yml, .toml, .svg, .html and source
//     code → text highlighting (5.2); image/png, image/jpeg, image/gif, image/webp,
//     image/bmp, image/tiff → image (5.6); application/pdf → pdf (5.8); audio/*, video/* →
//     media (5.8); the archive types and extensions (zip, tar, gz, bz2, xz, zst, 7z) →
//     archive (5.9); the binary fallback (binaryKind) → hex (5.3, preview_hex.go), which
//     also shows any file when the user asks for hex (previewOptions.hex).
//   - Lines are safe to draw when they leave a previewer: plain text goes through
//     safePreview or safeText. A rich renderer (chroma, glamour) gets the file's text
//     through stripControls first, so that nothing in the file reaches the terminal as a
//     sequence of the renderer's, and its output goes through sgrOnly. The runner passes
//     every line through sgrOnly again and ends a line that keeps an SGR with a reset
//     (sgrLines), so a previewer's mistake still draws nothing but text and colours, and no
//     colour runs on past its line. previewDoc.image is the exception: it bypasses sgrOnly
//     and the consumer draws it (see previewImage).
//   - Reading happens in a command, never in Update or View. A previewer that reads more
//     than the head (wholeFile) opens the file with req.open, which reads through the
//     source, stops when req.ctx ends and checks on Close that the file was still the one
//     listed; it must close what it opens. An external tool is never handed a path of
//     another source; it gets an absolute path, never after a "--" (checkAbsolute), or the
//     open file as fd 3 (5.8).
//   - One request in flight per slot (the viewer, the panel): starting another cancels the
//     slot's context, and a result for another seq than the consumer's is dropped.
//   - A previewer may answer at once with a cheap stage and a next func for a rich one; the
//     runner sends both, and only the last is cached. A first stage that fails falls back
//     to text/binary and the error is told (previewDoneMsg.kept); one that fails with a
//     document (a kind set) keeps that document instead, told and not cached, as does a
//     failing previewer whose fallback would be itself.
//   - The user's toggles (previewOptions) are applied in produce, after detectKind: hex
//     sends any file but an empty one to the hex view; diff, when on, wins over hex, as it
//     shows a change rather than the bytes.
//   - A document whose lines pass previewDocMax bytes is cut there, with a line saying so
//     (capDoc, in finish), so that no previewer's document can hold the UI while it is
//     wrapped.
//   - A long document can page: previewDoc.pager gives its lines a range at a time
//     (previewRunner.fetch, the viewer only; quick view shows doc.lines). A pager holds no
//     open file: each fetch opens what it reads.
//   - The cache is keyed by what the listing says of the entry (path, identity with its
//     change time, modification time, size; the source, or the local filesystem for a
//     localBacked one, whose paths are real), the styles' generation, the options and, for a
//     bySize kind, the text area's size. A document is stored only when every read was still
//     the file listed (readMatchesListing: a symlink's listing describes the link, so a
//     link's target is never cached; a source that is not local must vouch for its listing,
//     exactSource), and never for a noCache kind (a folder's tree changes without its
//     time) nor for an error. A hit is checked against the file again (stillListed), in the
//     command, before it is taken. The viewer always reads afresh: a hit only fills it at
//     once.

// previewKind is what an entry is to the preview, and so which previewer shows it.
type previewKind string

// The built-in kinds. Other previewers declare theirs in their own files.
const (
	textKind       previewKind = "text"
	binaryKind     previewKind = "binary"
	emptyKind      previewKind = "empty"
	folderKind     previewKind = "folder"
	brokenLinkKind previewKind = "broken link"
)

// previewOptions are the settings a document depends on besides the file, part of the
// cache key: keep it small and comparable.
type previewOptions struct {
	sort  sortSpec    // A folder's order, the pane's; the zero value for a file
	icons bool        // A folder's entries with their icons (the pane draws icons); false for a file
	ascii bool        // A folder's tree and bars in ASCII (terminalEnv.asciiOnly); false for a file
	hex   bool        // A file in hex (preview_hex.go), whatever it is
	diff  gitDiffSpec // The git diff to show in place of the file (preview_diff.go); none for the file
	// raw shows a file as plain text: no highlighting, pretty JSON or Markdown (the viewer's
	// r key). noWrap lays a Markdown document out without wrapping (w); other kinds fit
	// their lines in the consumer, so cacheKey zeroes it for them. See preview_text.go.
	raw, noWrap bool
	// [preview] syntax = false and markdown = false.
	noSyntax, noMarkdown bool
	// noPrograms: [preview] programs is off, so no previewer runs a program (preview_tools.go)
	noPrograms bool
	// noImage draws no picture of an image, only a line on it (preview_image.go): [preview]
	// images = "none", a terminal without colour, or one with ASCII only.
	noImage bool
	// graphics sends a picture through a terminal graphics protocol (preview_kitty.go);
	// the zero value draws it in half blocks.
	graphics graphicsSpec
}

// previewRequest is what a previewer makes a document of.
type previewRequest struct {
	ctx    context.Context // Ends when the slot starts another preview or is cancelled
	slot   previewSlot     // The consumer it is for; set by the runner
	source Source
	file   file // The entry as listed: Path, ID, ModTime and Size say which file it is
	kind   previewKind
	// head is the start of the file, cut at a whole UTF-8 character: at most previewLimit
	// bytes, or mimeHead for a kind its name gives whose previewer is wholeFile; more says
	// the file goes on. Nil for a folder.
	head          []byte
	more          bool
	width, height int     // The text area, in cells and lines
	styles        *styles // The model's styles when asked; never change them
	styleGen      int     // Their generation (model.styleGen)
	opts          previewOptions
	// counted is the sizes the panes counted (dirSizing), by path, of the folders in a local
	// folder previewed: the folder preview takes them rather than walk them again. Never
	// changed once in a request; not part of the cache key (see preview_dir.go).
	counted map[string]dirSize
	check   *readCheck // What req.open found; set by the runner
}

// open opens req.file through its source for a previewer that reads it itself: reads stop
// once req.ctx ends, and Close records whether the file was still the one listed, without
// which the document is not cached.
func (req previewRequest) open() (io.ReadCloser, error) {
	rc, err := openIn(req.ctx, req.source, req.file.Path)
	if err != nil {
		return nil, err
	}
	req.check.opened()
	return &checkedFile{req: req, rc: rc}, nil
}

// checkedFile is a file previewRequest.open opened.
type checkedFile struct {
	req    previewRequest
	rc     io.ReadCloser
	closed bool
}

func (f *checkedFile) Read(p []byte) (int, error) {
	return ctxReader{ctx: f.req.ctx, r: f.rc}.Read(p)
}

func (f *checkedFile) Close() error {
	if f.closed {
		return nil
	}
	f.closed = true
	if of, ok := f.rc.(*os.File); ok {
		if st, err := fstatx(of); err == nil {
			f.req.check.saw(statxID(st))
		}
	}
	f.req.check.closed(readMatchesListing(f.req.source, f.rc, f.req.file))
	return f.rc.Close()
}

// readCheck gathers what the reads of one request found: whether every file opened was
// closed, and was still the one listed, and the identity of the local file read last.
type readCheck struct {
	mu    sync.Mutex
	open  int
	stale bool
	seen  fileID
}

// saw records the identity of a local file read, when it is closed.
func (c *readCheck) saw(id fileID) {
	c.mu.Lock()
	c.seen = id
	c.mu.Unlock()
}

// read is the identity of the local file req.open read last; unknown if none was.
func (c *readCheck) read() fileID {
	if c == nil {
		return fileID{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.seen
}

func (c *readCheck) opened() {
	c.mu.Lock()
	c.open++
	c.mu.Unlock()
}

func (c *readCheck) closed(listed bool) {
	c.mu.Lock()
	c.open--
	c.stale = c.stale || !listed
	c.mu.Unlock()
}

// fresh reports whether every read was of the file listed, and is over.
func (c *readCheck) fresh() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.open == 0 && !c.stale
}

// previewDoc is what a previewer made: lines safe to draw (see the rules above), not yet
// wrapped, and what they are.
type previewDoc struct {
	lines   []string
	kind    previewKind
	note    string // What part of the file the lines are, with partial ("the first 100 KB")
	partial bool   // The file goes on past what the lines show
	sized   bool   // Made for the text area's size (a bySize previewer's); set by the runner
	pager   previewPager
	image   previewImage
	// How a window reads the lines, where the kind does not say, and where the names in
	// them are (bidi_doc.go). Neither is text: the lines are the same in both programs.
	reads docReading
	names []docName // By line
}

// text is the document's lines joined.
func (d previewDoc) text() string { return strings.Join(d.lines, "\n") }

// A previewPager gives a long document's lines a range at a time; see previewRunner.fetch.
// It must be safe for concurrent use and hold no open file.
type previewPager interface {
	// lines is how many lines the document has.
	lines() int
	// fetch makes lines from to from+n (fewer at the end), stopping once ctx ends. The
	// runner passes them through sgrLines.
	fetch(ctx context.Context, from, n int) ([]string, error)
}

// A previewImage is a picture the consumer draws in place of the lines. Its output does not
// go through the runner's sgrOnly: the consumer passes halfBlocks' lines through sgrLines
// and sends payload only through its own graphics protocol code.
type previewImage interface {
	// halfBlocks draws the picture in a box of width×height cells, in half blocks
	// coloured with SGR sequences only.
	halfBlocks(width, height int) []string
	// payload is the picture encoded for a terminal graphics protocol, and its format
	// ("png"); nil data when there is none.
	payload() (format string, data []byte)
	// cost is about how many bytes it holds, besides its payload: what the cache counts.
	cost() int64
}

// previewStage is a document and, if a richer one is to follow, the func that makes it,
// called by the runner in another command with the slot's context.
type previewStage struct {
	doc  previewDoc
	next func(ctx context.Context) (previewStage, error)
	// transient marks a last stage that is a fallback for now (a renderer out of time, its
	// slot busy) or a note on the machine rather than the file (a program to install, a
	// setting that is off): shown, never cached, so that the next request tries again.
	transient bool
}

// previewTraits are what the runner needs to know of a previewer.
type previewTraits struct {
	bySize    bool // Its documents depend on req.width and req.height: cached per size
	noCache   bool // Its documents are never cached
	wholeFile bool // It reads the file itself (req.open): a head of mimeHead bytes is enough
	localOnly bool // Only for local paths (localFS, localBacked); elsewhere text/binary
}

// A previewer makes the document of one kind of entry.
type previewer interface {
	traits() previewTraits
	// preview makes the document of req.file, whose kind is req.kind. It must stop
	// promptly once req.ctx ends.
	preview(req previewRequest) (previewStage, error)
}

// An exactSource vouches that what Open reads is what List says, so that a document of it
// may be cached by its listing alone; a source that is not local and does not is never
// cached.
type exactSource interface {
	exactListing()
}

// The registry; filled by init functions only, read without a lock.
var (
	previewers  = map[previewKind]previewer{}
	kindsByExt  = map[string]previewKind{} // Lower-case extension with its dot: ".md"
	kindsByMIME = map[string]previewKind{} // A MIME type without parameters: "image/png"
)

// registerPreviewer makes p the previewer of kind. Call it from an init function.
func registerPreviewer(kind previewKind, p previewer) {
	if _, taken := previewers[kind]; taken {
		panic("two previewers of " + string(kind))
	}
	previewers[kind] = p
}

// registerExts sends files of the extensions (".md", any case) to kind, whatever their
// content, unless they are empty. Call it from an init function.
func registerExts(kind previewKind, exts ...string) {
	for _, ext := range exts {
		ext = strings.ToLower(ext)
		if _, taken := kindsByExt[ext]; taken {
			panic("two preview kinds of " + ext)
		}
		kindsByExt[ext] = kind
	}
}

// registerMIMEs sends files whose start mimetype detects as one of the types (or a type
// below one) to kind; "audio/*" names every type of a family, below the types named in full.
// Call it from an init function.
func registerMIMEs(kind previewKind, types ...string) {
	for _, t := range types {
		if _, taken := kindsByMIME[t]; taken {
			panic("two preview kinds of " + t)
		}
		kindsByMIME[t] = kind
	}
}

func init() {
	registerPreviewer(textKind, textPreviewer{})
	registerPreviewer(emptyKind, emptyPreviewer{})
	registerPreviewer(brokenLinkKind, brokenLinkPreviewer{})
}

// detectKind says what f is, from the entry, its name, then head, the start of its content:
// a folder, a broken link, an empty file, a kind registered for its extension or for the
// MIME type of head, and otherwise text if head is valid UTF-8 without NUL, else binary.
func detectKind(f file, head []byte) previewKind {
	switch {
	case f.IsDir:
		return folderKind
	case f.BrokenLink:
		return brokenLinkKind
	case len(head) == 0:
		return emptyKind
	}
	if k, ok := kindsByExt[strings.ToLower(filepath.Ext(f.Name))]; ok {
		return k
	}
	if len(kindsByMIME) > 0 {
		detected := mimetype.Detect(head)
		for t := detected; t != nil; t = t.Parent() {
			base, _, _ := strings.Cut(t.String(), ";")
			if k, ok := kindsByMIME[base]; ok {
				return k
			}
		}
		for t := detected; t != nil; t = t.Parent() {
			if family, _, ok := strings.Cut(t.String(), "/"); ok {
				if k, ok := kindsByMIME[family+"/*"]; ok {
					return k
				}
			}
		}
	}
	return textOrBinary(head)
}

// textOrBinary is textKind for a head of valid UTF-8 without NUL, else binaryKind. As far as
// read: a binary part further on is not seen.
func textOrBinary(head []byte) previewKind {
	if !utf8.Valid(head) || bytes.IndexByte(head, 0) >= 0 {
		return binaryKind
	}
	return textKind
}

// emptyFileLine is what the viewer and quick view show of an empty file.
const emptyFileLine = "(empty file)"

// docLines splits safe text into the lines of a document.
func docLines(s string) []string { return strings.Split(s, "\n") }

// viewerLines are the lines the viewer shows of doc, made for f: the document, under a note
// of the part shown, or a line on an empty file.
func viewerLines(doc previewDoc, f file) []string {
	switch {
	case doc.kind == emptyKind:
		return []string{emptyFileLine}
	case doc.partial && doc.note != "":
		head := docLines(safePreview(fmt.Sprintf("--- File too large for preview (%s), showing %s ---", filepath.Base(f.Path), doc.note)))
		return append(head, doc.lines...)
	}
	return doc.lines
}

// quickLines are the lines quick view shows of doc, made for f: the document, under a note
// of the part shown, or a line on an empty file.
func quickLines(doc previewDoc, f file) []string {
	switch {
	case doc.kind == emptyKind:
		return []string{emptyFileLine}
	case doc.partial && doc.note != "":
		note := []rune(doc.note)
		head := fmt.Sprintf("--- %s%s of %s ---", strings.ToUpper(string(note[0])), string(note[1:]), formatBytes(f.Size))
		return append(docLines(safePreview(head)), doc.lines...)
	}
	return doc.lines
}

// textPreviewer shows the start of a text file as it is.
type textPreviewer struct{}

func (textPreviewer) traits() previewTraits { return previewTraits{} }

func (textPreviewer) preview(req previewRequest) (previewStage, error) {
	doc := previewDoc{kind: textKind, partial: req.more, lines: docLines(safePreview(string(req.head)))}
	if req.more {
		doc.note = fmt.Sprintf("the first %d KB", previewLimit/1024)
	}
	return previewStage{doc: doc}, nil
}

// emptyPreviewer shows an empty file: no lines.
type emptyPreviewer struct{}

func (emptyPreviewer) traits() previewTraits { return previewTraits{} }

func (emptyPreviewer) preview(previewRequest) (previewStage, error) {
	return previewStage{doc: previewDoc{kind: emptyKind}}, nil
}

// brokenLinkPreviewer says where a broken link points.
type brokenLinkPreviewer struct{}

func (brokenLinkPreviewer) traits() previewTraits { return previewTraits{} }

func (brokenLinkPreviewer) preview(req previewRequest) (previewStage, error) {
	return previewStage{doc: previewDoc{kind: brokenLinkKind, lines: []string{safeText("Broken link → " + req.file.LinkTarget)}}}, nil
}

// previewSlot is a consumer of previews; each has at most one in flight, and one page.
type previewSlot int8

const (
	slotViewer previewSlot = iota // F3
	slotPanel                     // Quick view
	previewSlots
)

// previewCacheLimit is how many bytes of documents the cache keeps, about. Tests lower it.
var previewCacheLimit int64 = 32 << 20

// previewRunner runs the previews and keeps their cache. The model holds a pointer, shared
// between its copies like gitCache; newModel always makes one. Safe for concurrent use.
type previewRunner struct {
	mu    sync.Mutex
	slots [previewSlots]previewFlight
	pages [previewSlots]context.CancelFunc // The page fetch under way, if any
	cache previewCache
}

// previewFlight is the request in flight in a slot.
type previewFlight struct {
	seq    int
	cancel context.CancelFunc // nil when none is
}

func newPreviewRunner() *previewRunner {
	return &previewRunner{cache: previewCache{entries: map[previewCacheKey]*list.Element{}, lru: list.New()}}
}

// start returns the command that makes the document of req for request seq of slot, after
// cancelling the slot's previous request and page fetch. In the panel's slot a cached
// document still true to the file (stillListed) is taken without reading; the viewer's
// always reads.
func (r *previewRunner) start(slot previewSlot, seq int, req previewRequest) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	if old := r.slots[slot].cancel; old != nil {
		old()
	}
	if page := r.pages[slot]; page != nil {
		page()
		r.pages[slot] = nil
	}
	r.slots[slot] = previewFlight{seq: seq, cancel: cancel}
	r.mu.Unlock()
	req.ctx, req.check, req.slot = ctx, &readCheck{}, slot
	return func() tea.Msg {
		if slot != slotViewer {
			if doc, key, ok := r.cached(req); ok {
				if stillListed(key) {
					r.release(slot, seq)
					return previewDoneMsg{slot: slot, seq: seq, file: req.file, doc: doc}
				}
				r.evict(key)
			}
		}
		return r.finish(slot, seq, r.produce(req))
	}
}

// cancel ends the request and the page fetch in flight in slot, if any.
func (r *previewRunner) cancel(slot previewSlot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.slots[slot].cancel; c != nil {
		c()
	}
	if c := r.pages[slot]; c != nil {
		c()
	}
	r.slots[slot], r.pages[slot] = previewFlight{}, nil
}

// release ends the context of request seq of slot, done, unless another took its place.
func (r *previewRunner) release(slot previewSlot, seq int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f := r.slots[slot]; f.seq == seq && f.cancel != nil {
		f.cancel()
		r.slots[slot] = previewFlight{}
	}
}

// produced is what produce made of a request.
type produced struct {
	req   previewRequest
	p     previewer
	stage previewStage
	err   error
	kept  bool // err is the previewer's; stage is the text/binary fallback, or its own document
}

// produce reads the head of req.file (not of a folder), detects its kind and runs its
// previewer. A broken link that cannot be read gives the line on where it points with the
// read's error, which the viewer reports and quick view shows the line for.
func (r *previewRunner) produce(req previewRequest) produced {
	if req.opts.diff.mode != diffNone {
		return r.produceDiff(req)
	}
	f := req.file
	if !f.IsDir {
		limit := previewLimit
		if k, ok := kindsByExt[strings.ToLower(filepath.Ext(f.Name))]; ok && !f.BrokenLink {
			if p, ok := previewers[k]; ok && p.traits().wholeFile {
				limit = mimeHead
			}
		}
		var err error
		req.head, req.more, err = readPreviewHead(req, limit)
		if err != nil {
			if f.BrokenLink {
				req.kind = brokenLinkKind
				p := previewers[brokenLinkKind]
				stage, _ := p.preview(req)
				return produced{req: req, p: p, stage: stage, err: err}
			}
			return produced{req: req, err: err}
		}
		f.BrokenLink = false // Read: it leads to a file now
		req.kind = detectKind(f, req.head)
		if p, ok := previewers[req.kind]; !ok || p.traits().localOnly && !readsLocally(req.source) {
			req.kind = textOrBinary(req.head)
		}
		if req.opts.hex && req.kind != emptyKind {
			req.kind = binaryKind // Its previewer is the hex view's
		}
		if limit != previewLimit && !previewers[req.kind].traits().wholeFile && req.more {
			if req.head, req.more, err = readPreviewHead(req, previewLimit); err != nil { // A fallback shows text
				return produced{req: req, err: err}
			}
		}
	} else {
		req.kind = folderKind
	}
	p := previewers[req.kind]
	stage, err := p.preview(req)
	if err != nil && !errors.Is(err, context.Canceled) {
		failed := fmt.Errorf("%s preview of %s: %w", req.kind, f.Path, err)
		if stage.doc.kind != "" || textOrBinary(req.head) == req.kind { // Its own document, or none better
			return produced{req: req, p: p, stage: previewStage{doc: stage.doc}, err: failed, kept: true}
		}
		req.kind = textOrBinary(req.head)
		p = previewers[req.kind]
		stage, _ = p.preview(req)
		return produced{req: req, p: p, stage: stage, err: failed, kept: true}
	}
	return produced{req: req, p: p, stage: stage, err: err}
}

// finish makes the message of a stage: its lines made safe (sgrLines), cached if it is the
// last and every read was of the file listed, and, if another stage follows, the command
// that makes it.
func (r *previewRunner) finish(slot previewSlot, seq int, pr produced) previewDoneMsg {
	req := pr.req
	msg := previewDoneMsg{slot: slot, seq: seq, file: req.file, err: pr.err, kept: pr.kept}
	msg.doc = capDoc(pr.stage.doc)
	made := msg.doc.lines
	msg.doc.lines = sgrLines(made)
	msg.doc.names = keptNames(msg.doc.names, made, msg.doc.lines)
	msg.doc.sized = pr.p != nil && pr.p.traits().bySize
	if pr.err != nil || pr.stage.next == nil {
		if t := pr.p; pr.err == nil && t != nil && !t.traits().noCache && !pr.stage.transient && req.check.fresh() && req.ctx.Err() == nil {
			r.store(req, msg.doc, t.traits().bySize)
		}
		r.release(slot, seq)
		return msg
	}
	next, shown := pr.stage.next, msg.doc
	msg.next = func() tea.Msg {
		stage, err := next(req.ctx)
		if err == nil {
			err = req.ctx.Err() // Cancelled: whatever it made is not to be cached
		}
		if err != nil { // The stage shown stays; the error is told
			err = fmt.Errorf("%s preview of %s: %w", req.kind, req.file.Path, err)
			r.release(slot, seq)
			return previewDoneMsg{slot: slot, seq: seq, file: req.file, doc: shown, err: err, kept: true}
		}
		return r.finish(slot, seq, produced{req: req, p: pr.p, stage: stage})
	}
	return msg
}

// previewDocMax is the most bytes of lines a document may hold when it reaches its
// consumer; tests lower it.
var previewDocMax = 4 << 20

// capDoc is d cut to its first lines within previewDocMax bytes, then a line saying so, and
// marked partial: the consumers wrap a document in Update, and one of tens of megabytes
// would hold the UI for seconds. A document within the bound is returned as it is.
func capDoc(d previewDoc) previewDoc {
	total := 0
	for i, l := range d.lines {
		if total += len(l) + 1; total > previewDocMax {
			d.lines = append(d.lines[:i:i], "--- Preview cut at "+formatBytes(int64(previewDocMax))+" ---")
			d.partial = true
			for j, n := range d.names {
				if int(n.line) >= i { // The lines they were of are gone
					d.names = d.names[:j:j]
					break
				}
			}
			return d
		}
	}
	return d
}

// sgrReset ends every colour and attribute.
const sgrReset = "\x1b[m"

// sgrLines is lines through sgrOnly, each line that keeps an SGR ended by sgrReset, so that
// no colour runs on into what is drawn after it; copied only if one changes.
func sgrLines(lines []string) []string {
	var out []string
	for i, l := range lines {
		s := sgrOnly(l)
		if strings.IndexByte(s, 0x1b) >= 0 {
			s += sgrReset
		}
		if s != l {
			if out == nil {
				out = append([]string(nil), lines...)
			}
			out[i] = s
		}
	}
	if out == nil {
		return lines
	}
	return out
}

// readPreviewHead reads at most limit bytes from the start of req.file through req.open.
func readPreviewHead(req previewRequest, limit int) (head []byte, more bool, err error) {
	rc, err := req.open()
	if err != nil {
		return nil, false, err
	}
	defer rc.Close()
	return readLimited(req.ctx, rc, limit)
}

// readMatchesListing reports whether the open file r of src is still f as listed: the same
// identity, change time (when both have one), size and modification time, looked at after
// the read so that a write during it shows. A reader that is not an *os.File has nothing to
// check with: only an exactSource's listing is taken for it.
func readMatchesListing(src Source, r io.Reader, f file) bool {
	of, ok := r.(*os.File)
	if !ok {
		_, exact := src.(exactSource)
		return exact
	}
	st, err := fstatx(of)
	if err != nil {
		return false
	}
	return matchesListing(st, f.ID, f.Size, f.ModTime.UnixNano())
}

// matchesListing reports whether st is the file listed with id, size and modification time
// mod, its change time included when both have one.
func matchesListing(st *unix.Statx_t, id fileID, size, mod int64) bool {
	now := statxID(st)
	if !id.known() || !now.same(id) || now.ctime != 0 && id.ctime != 0 && now.ctime != id.ctime {
		return false
	}
	return int64(st.Size) == size && statxMtime(st).UnixNano() == mod
}

// stillListed reports whether the file a cached document of key was made of is still at its
// path, unchanged: looked at without following a symlink, as the listing is. A key of a
// source that is not local (an exactSource) has nothing to look at.
func stillListed(key previewCacheKey) bool {
	if key.source != (localFS{}) {
		return true
	}
	st, err := statx(key.path, false)
	return err == nil && matchesListing(st, key.id, key.size, key.mod)
}

// ctxReader is r that fails with ctx's error once ctx ends, checked before each read.
type ctxReader struct {
	ctx context.Context
	r   io.Reader
}

func (c ctxReader) Read(p []byte) (int, error) {
	if err := c.ctx.Err(); err != nil {
		return 0, err
	}
	return c.r.Read(p)
}

// previewDoneMsg is a document made for request seq of slot, or the error that stopped it.
// With kept, err is a previewer's failure and doc what is shown instead: the stage shown
// already, or the text/binary fallback; the consumer shows doc and tells err. Without kept,
// err is a read's, and doc is empty, but for a broken link (see produce). next, if set,
// makes the next stage; apply runs it only for a request still current.
type previewDoneMsg struct {
	slot previewSlot
	seq  int
	file file // The entry as listed in the request
	doc  previewDoc
	err  error
	kept bool
	next tea.Cmd
}

// apply hands the document to its slot's consumer, which drops it if it asked for another.
func (msg previewDoneMsg) apply(m *model) tea.Cmd {
	if errors.Is(msg.err, context.Canceled) {
		return nil // Cancelled because another took its place: nothing to show or tell
	}
	switch msg.slot {
	case slotViewer:
		return msg.applyViewer(m)
	case slotPanel:
		return msg.applyPanel(m)
	}
	return nil
}

// fetch returns the command that fetches lines from to from+n of pager, the document of
// request seq of slot, cancelling the slot's fetch under way. It reports a previewPageMsg.
func (r *previewRunner) fetch(slot previewSlot, seq int, pager previewPager, from, n int) tea.Cmd {
	ctx, cancel := context.WithCancel(context.Background())
	r.mu.Lock()
	if old := r.pages[slot]; old != nil {
		old()
	}
	r.pages[slot] = cancel
	r.mu.Unlock()
	return func() tea.Msg {
		lines, err := pager.fetch(ctx, from, n)
		if err == nil {
			err = ctx.Err()
		}
		cancel()
		if err != nil {
			lines = nil
		}
		return previewPageMsg{slot: slot, seq: seq, from: from, lines: sgrLines(lines), err: err}
	}
}

// previewPageMsg is lines from on of the paged document of request seq of slot.
type previewPageMsg struct {
	slot  previewSlot
	seq   int
	from  int
	lines []string
	err   error
}

// apply hands the lines to the viewer, the only consumer that pages.
func (msg previewPageMsg) apply(m *model) tea.Cmd {
	if errors.Is(msg.err, context.Canceled) || msg.slot != slotViewer {
		return nil
	}
	return msg.applyViewer(m)
}

// previewCacheKey is what a cached document is of; see the rules at the top.
type previewCacheKey struct {
	source        Source // localFS{} for a localBacked source
	path          string
	id            fileID
	mod           int64 // Modification time, in nanoseconds
	size          int64
	styleGen      int
	opts          previewOptions
	width, height int // 0 unless the kind is bySize
}

// previewCache is a least-recently-used cache of documents, bounded by bytes. Its lock is
// the runner's.
type previewCache struct {
	entries map[previewCacheKey]*list.Element
	lru     *list.List // Of *previewEntry, the most recent first
	bytes   int64
}

type previewEntry struct {
	key    previewCacheKey
	doc    previewDoc
	bySize bool
	cost   int64
}

// cacheSource is the source a cache key names for src: the local filesystem for a
// localBacked one, whose paths are real (so a search's results are not kept alive by the
// cache, and its documents are the local files').
func cacheSource(src Source) Source {
	if _, ok := src.(localBacked); ok {
		return localFS{}
	}
	return src
}

// cacheKey is the key of req's document in a text area of width×height; 0×0 for a document
// that does not depend on the size, whose lines the consumer fits to the width, so noWrap
// does not count for it either.
func cacheKey(req previewRequest, width, height int) previewCacheKey {
	f := req.file
	opts := req.opts
	if width == 0 && height == 0 {
		opts.noWrap = false
		opts.noImage = false // Only pictures depend on them, and they are made for a size
		opts.graphics = graphicsSpec{}
	}
	return previewCacheKey{source: cacheSource(req.source), path: f.Path, id: f.ID, mod: f.ModTime.UnixNano(), size: f.Size,
		styleGen: req.styleGen, opts: opts, width: width, height: height}
}

// docCost is about how many bytes d holds.
func docCost(d previewDoc) int64 {
	cost := int64(64 + len(d.note) + 16*len(d.names))
	for _, l := range d.lines {
		cost += int64(len(l)) + 16
	}
	if d.image != nil {
		_, data := d.image.payload()
		cost += 64 + int64(len(data)) + d.image.cost()
	}
	return cost
}

// lookup returns the cached document of req, if there is one, without looking at the file:
// to show at once what a command checks next (see start).
func (r *previewRunner) lookup(req previewRequest) (previewDoc, bool) {
	doc, _, ok := r.cached(req)
	return doc, ok
}

// cached returns the cached document of req and its key: one that does not depend on the
// size, or one of req's size.
func (r *previewRunner) cached(req previewRequest) (previewDoc, previewCacheKey, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := &r.cache
	for _, key := range []previewCacheKey{cacheKey(req, 0, 0), cacheKey(req, req.width, req.height)} {
		if el, ok := c.entries[key]; ok {
			e := el.Value.(*previewEntry)
			if !e.bySize || key.width == req.width && key.height == req.height {
				c.lru.MoveToFront(el)
				return e.doc, key, true
			}
		}
	}
	return previewDoc{}, previewCacheKey{}, false
}

// store caches doc as req's document, dropping the least recently used ones beyond
// previewCacheLimit. A document bigger than the whole cache is not kept.
func (r *previewRunner) store(req previewRequest, doc previewDoc, bySize bool) {
	width, height := 0, 0
	if bySize {
		width, height = req.width, req.height
	}
	key, cost := cacheKey(req, width, height), docCost(doc)
	r.mu.Lock()
	defer r.mu.Unlock()
	c := &r.cache
	if el, ok := c.entries[key]; ok {
		c.remove(el)
	}
	if cost > previewCacheLimit {
		return
	}
	c.entries[key] = c.lru.PushFront(&previewEntry{key: key, doc: doc, bySize: bySize, cost: cost})
	c.bytes += cost
	for c.bytes > previewCacheLimit {
		c.remove(c.lru.Back())
	}
}

// evict drops the document of key, found changed.
func (r *previewRunner) evict(key previewCacheKey) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if el, ok := r.cache.entries[key]; ok {
		r.cache.remove(el)
	}
}

func (c *previewCache) remove(el *list.Element) {
	e := c.lru.Remove(el).(*previewEntry)
	delete(c.entries, e.key)
	c.bytes -= e.cost
}
