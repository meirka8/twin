package twin

import (
	"fmt"
	"maps"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// previewModal, the viewer (F3), shows a file in place of the active pane, wrapped to its
// width: the document of the preview pipeline's viewer slot (preview.go). A document made
// for a width (fixedWidth: hex) is cut rather than wrapped, and asked for again when the
// width changes (refitViewers); a picture (previewDoc.image) is drawn for the text area
// under the document's lines, cut too, and asked for again when its width or height changes. A paged document (previewDoc.pager) is not wrapped either:
// its lines are fetched a page at a time as the view reaches them, and a line not fetched
// yet is drawn empty. The viewer's own keys are in viewerKeys.
type previewModal struct {
	source Source
	path   string      // File shown, of source
	file   file        // It, as listed
	hex    bool        // Shown in hex (h, F4; see viewerKeys)
	raw    bool        // r: the file as plain text (previewOptions.raw)
	noWrap bool        // w: long lines cut at the edge (previewOptions.noWrap)
	kind   previewKind // The document's kind
	// filled says the content came from the cache when the request started: the request's
	// first stage, plainer, is not shown over it, only its last (see applyViewer).
	filled  bool
	seq     int      // Its request (model.viewSeq); a previewDoneMsg of another is stale
	content []string // The document's lines as the viewer shows them (viewerLines); nil until it comes
	scrollY int      // First line shown
	// lines is content wrapped to wrapWidth, kept so that a key does not wrap the whole
	// file again (up to previewLimit); see wrapped.
	lines      []string
	wrapWidth  int
	fixedWidth bool // The document's lines are made for a width (hex): cut, never wrapped
	picture    bool // The document is a picture, drawn for the text area (imageLines)
	// placed is the picture drawn as Kitty placeholders, which syncImages keeps sent; nil
	// for none.
	placed    *kittyImage
	docWidth  int // The text width the document was asked for
	docHeight int // And the text height
	// A paged document: its pager, its length, the pages fetched by number (a new map at
	// every change, as the modal is a value) and the page asked for last, -1 for none.
	pager  previewPager
	total  int
	pages  map[int][]string
	asking int
	diff   gitDiffSpec // The git diff shown in place of the file (d; preview_diff.go); none for the file
	// layout is how a window reads the lines (bidi_doc.go): the document's reading and
	// names, and the bases of lines, made with them by wrapped.
	layout docLayout
}

// viewerKey is a key of the viewer (F3) and of quick view while it has the keyboard: local
// to them, not an action, handled by one case each in previewModal.update and
// panelKeyPress. viewerKeys is the one list of them: the help screen's section "In the
// viewer and quick view" and the viewer's hint line (viewerHint) are made from it.
type viewerKey struct {
	keys  string // As the help screen shows them, the hint's key first: "h F4"
	short string // In the hint line, after the first key: "Hex"
	help  string // On the help screen
	// applies says whether the hint shows the key for the viewer p of m; nil means always.
	applies func(m *model, p previewModal) bool
}

var viewerKeys = []viewerKey{
	{keys: "h F4", short: "Hex", help: "Hex view of the file, text too, and back (F4 in the viewer only)",
		applies: func(_ *model, p previewModal) bool { return p.hexable() }},
	{keys: "d", short: "Git diff", help: "The git diff of a changed file in place of its content, and back",
		applies: func(m *model, p previewModal) bool { return p.diff.mode != diffNone || p.canDiff(m) }},
	{keys: "r", short: "Raw", help: "Raw text, or rendered again: highlighting, laid-out JSON, Markdown",
		applies: func(_ *model, p previewModal) bool { return p.textLike() }},
	{keys: "w", short: "Wrap", help: "Cut long lines at the edge, or wrap them again",
		applies: func(_ *model, p previewModal) bool { return p.textLike() }},
}

// hexable reports whether p shows a file that h shows in hex: not a folder, not an empty
// file.
func (p previewModal) hexable() bool {
	return !p.file.IsDir && p.kind != emptyKind
}

// textLike reports whether p shows a document of text, which r and w change.
func (p previewModal) textLike() bool {
	if p.hex || p.file.IsDir {
		return false
	}
	switch p.kind {
	case textKind, syntaxKind, markdownKind:
		return true
	}
	return false
}

// viewerHint is the hint line of the viewer p of m: the keys that apply to it, then Esc,
// with what it does there ("Close" in the viewer, "Back" in quick view).
func viewerHint(m *model, p previewModal, esc string) string {
	var b strings.Builder
	for _, k := range viewerKeys {
		if k.applies != nil && !k.applies(m, p) {
			continue
		}
		first, _, _ := strings.Cut(k.keys, " ")
		fmt.Fprintf(&b, "[%s] %s  ", first, k.short)
	}
	return b.String() + "[Esc] " + esc
}

// pageLines is how many lines of a paged document the viewer fetches at a time.
const pageLines = 512

// wrapped returns p with its content wrapped to width (cut, when fixedWidth or noWrap), only
// if it is not already. Wrapping happens where the modal's state changes (a key, the content
// arriving, a resize), never in paneView, which cannot keep the result. marks are the
// model's (styles.bidi): in a window the lines also get their bases (docLayout.laidOut).
func (p previewModal) wrapped(width int, marks bidiMarks) previewModal {
	cut := p.fixedWidth || p.noWrap
	switch {
	case p.pager != nil || p.lines != nil && p.wrapWidth == width && p.layout.laid == marks:
		return p
	case cut:
		p.lines, p.wrapWidth = make([]string, len(p.content)), width
		for i, l := range p.content {
			p.lines[i] = cutLine(l, width)
		}
	default:
		p.lines, p.wrapWidth = calculateWrappedLines(strings.Join(p.content, "\n"), width), width
	}
	p.layout = p.layout.laidOut(marks, p.content, p.lines, width, !cut)
	return p
}

// cutLine is line, an SGR line, cut to width cells; an SGR it keeps is ended.
func cutLine(line string, width int) string {
	if ansi.StringWidth(line) <= width {
		return line
	}
	cut := ansi.Truncate(line, max(width, 0), "")
	if strings.IndexByte(cut, 0x1b) >= 0 && !strings.HasSuffix(cut, sgrReset) {
		cut += sgrReset
	}
	return cut
}

// lineCount is how many lines the viewer can scroll through.
func (p previewModal) lineCount() int {
	if p.pager != nil {
		return p.total
	}
	return len(p.lines)
}

// marked are shown, the lines from number start that the viewer draws width cells wide,
// with the marks of their right-to-left text for a window: a new slice. Outside one, and
// for a document that has none, they are shown itself.
func (p previewModal) marked(marks bidiMarks, shown []string, start, width int) []string {
	if !bool(marks) || p.pager != nil || p.picture || p.layout.reads <= readNothing {
		return shown
	}
	out := make([]string, len(shown))
	for i, l := range shown {
		out[i] = p.layout.line(marks, start+i, l, p.content, len(p.lines) == len(p.content), width)
	}
	return out
}

// shown are lines start to end of the document, wrapped.
func (p previewModal) shown(start, end int) []string {
	if p.pager == nil {
		return p.lines[start:end]
	}
	out := make([]string, 0, end-start)
	for i := start; i < end; i++ {
		page := p.pages[i/pageLines]
		if j := i % pageLines; j < len(page) {
			out = append(out, page[j])
		} else {
			out = append(out, "")
		}
	}
	return out
}

// fetchShown asks for the first page of the lines in view that is neither fetched nor
// asked for, for a text area height lines high.
func (p previewModal) fetchShown(m *model, height int) (previewModal, tea.Cmd) {
	if p.pager == nil || p.total == 0 {
		return p, nil
	}
	last := min(p.scrollY+max(height, 1), p.total) - 1
	for page := p.scrollY / pageLines; page <= last/pageLines; page++ {
		if _, ok := p.pages[page]; ok {
			continue
		}
		if page == p.asking {
			return p, nil // On its way
		}
		p.asking = page
		return p, m.previews.fetch(slotViewer, p.seq, p.pager, page*pageLines, pageLines)
	}
	return p, nil
}

// previewTextWidth is the width the preview's text wraps to in the active pane of m.
func previewTextWidth(m *model) int {
	w, _ := previewArea(m)
	return w
}

// previewArea is the size of the preview's text area in the active pane of m.
func previewArea(m *model) (int, int) {
	width, height := m.activePane().boxSize()
	return previewTextSize(&m.styles, width, height)
}

// resized wraps the content again for the active pane's new width.
func (p previewModal) resized(m *model) modal {
	return p.wrapped(previewTextWidth(m), m.styles.bidi)
}

// previewTextSize is the size of the text area of a preview drawn with st in a
// width×height box.
func previewTextSize(st *styles, width, height int) (int, int) {
	return max(width-st.preview.GetHorizontalFrameSize(), 0), max(height-st.preview.GetVerticalFrameSize(), 0)
}

func (p previewModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return p, nil
	}
	boxWidth, boxHeight := m.activePane().boxSize()
	width, height := previewTextSize(&m.styles, boxWidth, boxHeight)
	p = p.wrapped(width, m.styles.bidi)
	maxScroll := max(p.lineCount()-height, 0)
	switch key.String() {
	case "esc", "q":
		m.previews.cancel(slotViewer)
		return nil, nil
	case "up", "k":
		p.scrollY--
	case "down", "j":
		p.scrollY++
	case "pgup":
		p.scrollY -= height
	case "pgdown":
		p.scrollY += height
	case "home", "g":
		p.scrollY = 0
	case "end", "G":
		p.scrollY = maxScroll
	case "h", "f4":
		if p.hexable() {
			p.hex = !p.hex
			return p.reread(m)
		}
	case "d":
		return p.toggleDiff(m)
	case "r":
		if p.textLike() {
			p.raw = !p.raw
			return p.reread(m)
		}
	case "w":
		if p.textLike() {
			p.noWrap = !p.noWrap
			if p.kind == markdownKind { // Laid out for the wrap
				return p.reread(m)
			}
			p.lines = nil
			p = p.wrapped(width, m.styles.bidi) // Fitted again: the document stays
			maxScroll = max(p.lineCount()-height, 0)
		}
	}
	p.scrollY = max(min(p.scrollY, maxScroll), 0)
	return p.fetchShown(m, height)
}

func (p previewModal) paneView(m *model, width, height int) string {
	textWidth, textHeight := previewTextSize(&m.styles, width, height)
	// Wrapped already (see resized), so this only wraps again if the frame changed.
	p = p.wrapped(textWidth, m.styles.bidi)
	start := max(min(p.scrollY, p.lineCount()-textHeight), 0) // The pane may have grown since
	end := min(start+textHeight, p.lineCount())
	shown := p.marked(m.styles.bidi, p.shown(start, end), start, textWidth)
	if p.pager != nil { // Fetched for a width the pane may no longer have (shown makes a new slice)
		for i, l := range shown {
			shown[i] = ansi.Truncate(l, textWidth, "")
		}
	}
	box := m.styles.preview.Width(width).Height(height).Render(strings.Join(shown, "\n"))
	return p.titled(m, box, width)
}

// titled is box, the viewer drawn width cells wide, with the file's name in its top border,
// cut in the middle to fit; a box too narrow for minBorderTitle cells of it keeps its line.
func (p previewModal) titled(m *model, box string, width int) string {
	st := m.styles.preview
	_, rest, ok := strings.Cut(box, "\n")
	if !ok || st.GetBorderTopSize() == 0 {
		return box
	}
	name := p.file.shownName()
	if p.file.IsParent {
		name = ".."
	}
	name = safeText(name)
	room := max(width-2, 0) - borderDecor - 1
	if name == "" || room < minBorderTitle && room < ansi.StringWidth(name) || room <= 0 {
		return box
	}
	cut := truncateMiddle(name, room)
	title := borderText{title: []span{span{text: cut, style: m.styles.headerPath[activeIndex(true)]}.as(m.styles.bidi.entry(p.file, cut))}}
	b := st.GetBorderStyle()
	return borderLine(width, b.TopLeft, b.Top, b.TopRight, borderStyle(st), title) + "\n" + rest
}

func (p previewModal) statusView(*model) string { return "" }

// hintLine is the viewer's hint (viewerHint), which the status bar shows unless an error or
// a notice is up (see statusBarView).
func (p previewModal) hintLine(m *model) string {
	if !p.hasKeys(m) {
		return "" // The entry under the cursor, as with no viewer
	}
	return m.styles.statusBar.Render(ansi.Truncate(viewerHint(m, p, "Close"), max(m.width-m.styles.statusBar.GetHorizontalFrameSize(), 0), "…"))
}

// hasKeys reports whether any viewer key applies to p, of m.
func (p previewModal) hasKeys(m *model) bool {
	for _, k := range viewerKeys {
		if k.applies == nil || k.applies(m, p) {
			return true
		}
	}
	return false
}

// viewFile opens the viewer on f, listed in the active pane, and reads it. A document the
// preview cache has fills it at once, as a first stage: the read, always made, replaces it.
func (m *model) viewFile(f file) tea.Cmd {
	pv, cmd := previewModal{source: m.activePane().source, path: f.Path, file: f, asking: -1}.reread(m)
	m.openModal(pv)
	return cmd
}

// reread is p asking for its file again, with the options its toggles say (p.hex) and for
// the pane's size now: a new request, its content empty until it comes, or filled at once
// from the cache. The scroll stays, within the new length (withDoc).
func (p previewModal) reread(m *model) (previewModal, tea.Cmd) {
	m.viewSeq++
	width, height := previewArea(m)
	st := m.styles
	req := previewRequest{source: p.source, file: p.file, width: width, height: height, styles: &st, styleGen: m.styleGen}
	req.opts.hex, req.opts.diff = p.hex, p.diff
	req.opts.raw, req.opts.noWrap = p.raw, p.noWrap
	cfg := m.cfg.Preview.options()
	req.opts.noSyntax, req.opts.noMarkdown = cfg.noSyntax, cfg.noMarkdown
	req.opts.noPrograms = cfg.noPrograms
	req.opts.noImage, req.opts.graphics = !m.imagesOn(), m.graphics()
	req = m.folderOptions(m.activePane(), req)
	p = p.reset()
	p.seq, p.docWidth, p.docHeight = m.viewSeq, width, height
	cmd := m.previews.start(slotViewer, m.viewSeq, req) // Cancels the one before
	if doc, ok := m.previews.lookup(req); ok {
		var fetch tea.Cmd
		p, fetch = p.withDoc(m, doc, p.file)
		p.filled = true
		return p, tea.Batch(fetch, cmd)
	}
	return p, cmd
}

// reset is p without its document: what a new request (a toggle, a new size) clears. The
// file, the toggles and the scroll stay.
func (p previewModal) reset() previewModal {
	p.content, p.lines, p.wrapWidth, p.fixedWidth, p.kind, p.filled, p.picture = nil, nil, 0, false, "", false, false
	p.placed, p.layout = nil, docLayout{}
	p.pager, p.total, p.pages, p.asking = nil, 0, nil, -1
	return p
}

// refitViewers asks again for the document of every viewer whose document was made for
// another text width (fixedWidth), or a picture for another text area, after the
// terminal's size changed.
func (m *model) refitViewers() tea.Cmd {
	var cmds []tea.Cmd
	width, height := previewArea(m)
	for i, md := range m.modals {
		p, ok := md.(previewModal)
		if ok && (p.fixedWidth && p.docWidth != width || p.picture && p.docHeight != height) {
			p, cmd := p.reread(m)
			m.setModal(i, p)
			cmds = append(cmds, cmd)
		}
	}
	return tea.Batch(cmds...)
}

// refitPictures asks again for the picture of every viewer showing one, after the graphics
// changed (a cell size, a colour profile, the setting).
func (m *model) refitPictures() tea.Cmd {
	var cmds []tea.Cmd
	for i, md := range m.modals {
		if p, ok := md.(previewModal); ok && p.picture {
			p, cmd := p.reread(m)
			m.setModal(i, p)
			cmds = append(cmds, cmd)
		}
	}
	return tea.Batch(cmds...)
}

// withDoc is p showing doc, made for f: wrapped, or for a paged document, its first page
// asked for. The scroll stays, within the new length.
func (p previewModal) withDoc(m *model, doc previewDoc, f file) (previewModal, tea.Cmd) {
	width, height := previewArea(m)
	own := p.placed // Its id is free for the new picture
	p = p.reset()
	p.content, p.fixedWidth, p.kind = viewerLines(doc, f), doc.kind == hexKind, doc.kind
	p.layout = layoutOf(doc, len(p.content)-len(doc.lines))
	if doc.image != nil {
		p.content, p.placed = m.pictureLines(p.content, doc.image, own, width, height)
		p.fixedWidth, p.picture = true, true
	}
	if doc.pager != nil {
		p.pager, p.total, p.pages = doc.pager, doc.pager.lines(), map[int][]string{}
	}
	p = p.wrapped(width, m.styles.bidi)
	p.scrollY = max(min(p.scrollY, p.lineCount()-height), 0)
	if p.picture && (p.docWidth != width || p.docHeight != height) {
		return p.reread(m) // The terminal was resized while it was read: one for this box
	}
	return p.fetchShown(m, height)
}

// applyViewer fills the viewer it was read for, if it is still open, or closes it when the
// file could not be read; a previewer's failure (kept) shows what stands in for it and is
// told. The next stage, if any, is asked for only for a viewer still open.
func (msg previewDoneMsg) applyViewer(m *model) tea.Cmd {
	for i, md := range m.modals {
		p, ok := md.(previewModal)
		if !ok || p.seq != msg.seq || p.path != msg.file.Path {
			continue
		}
		if msg.err != nil && !msg.kept {
			m.setModal(i, nil) // Nothing to show
			return m.reportError(fmt.Errorf("could not read file: %w", msg.err))
		}
		if p.filled && msg.err == nil && msg.next != nil {
			return msg.next // The cache's document stays until the last stage
		}
		p, fetch := p.withDoc(m, msg.doc, msg.file)
		m.setModal(i, p)
		if msg.kept {
			return tea.Batch(fetch, m.reportError(fmt.Errorf("could not preview: %w", msg.err)))
		}
		return tea.Batch(fetch, msg.next)
	}
	if msg.err != nil && !msg.kept {
		return m.reportError(fmt.Errorf("could not read file: %w", msg.err)) // Closed, but told
	}
	return nil
}

// applyViewer adds the lines to the paged viewer they were fetched for, if it is still open,
// and asks for the next page the view needs.
func (msg previewPageMsg) applyViewer(m *model) tea.Cmd {
	for i, md := range m.modals {
		p, ok := md.(previewModal)
		if !ok || p.seq != msg.seq || p.pager == nil {
			continue
		}
		p.asking = -1
		if msg.err != nil {
			m.setModal(i, p) // Asked again when a key moves the view
			return m.reportError(fmt.Errorf("could not preview %s: %w", p.path, msg.err))
		}
		pages := make(map[int][]string, len(p.pages)+1)
		maps.Copy(pages, p.pages)
		pages[msg.from/pageLines] = msg.lines
		p.pages = pages
		_, height := previewArea(m)
		p, cmd := p.fetchShown(m, height)
		m.setModal(i, p)
		return cmd
	}
	return nil
}
