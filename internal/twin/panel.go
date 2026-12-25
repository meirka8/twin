package twin

import (
	"fmt"
	"path/filepath"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// Quick view (Ctrl+Q) and info (Ctrl+L), as in Total Commander: a display mode of the
// inactive pane, not a dialog. While one is on, the inactive side shows the start of the
// file under the active pane's cursor, or a folder's summary and names (quick view), or
// what the filesystem says about the entry (info), and follows the cursor as it moves.
//
// The pane underneath stays as it was, only out of sight: its directory, tabs, selection
// and history, its listing reloaded by the watcher and after jobs, its git status. So Copy
// and Move still go to its directory, which the panel's bottom border names, and turning the
// mode off shows it as it is now. The active pane stays the active one: Tab gives the
// keyboard to the panel, to scroll it, and Tab or Esc gives it back.
//
// The panel reads in a command, never in View: syncPanel, after every message, notices that
// the cursor is on another entry (or the same one changed: another size or time after a
// reload) and asks for a read panelDelay later, so that holding a key down reads only where
// the cursor stops. Each request is numbered (seq) and a result of another is dropped, so a
// slow read of an entry the cursor left never replaces the one it is on. Quick view is the
// preview pipeline's panel slot (preview.go): it reads through the pane's Source (any source
// can be read), at most previewLimit bytes; moving on cancels the read under way, and an
// entry the preview cache has shows at once, without the delay. Info gives
// the details of the local filesystem (local and localBacked sources, such as the trash) and
// what the listing says on any other source. What the model knows already (a folder's
// counted size, the git mark) is drawn from the model, so it follows the count as it goes.

// panelMode is what the inactive side shows.
type panelMode int8

const (
	panelOff   panelMode = iota // The inactive pane
	panelQuick                  // Quick view
	panelInfo                   // Info
)

// panelDelay is how long the cursor has to rest on an entry before the panel reads it. Tests
// set it to 0.
var panelDelay = 80 * time.Millisecond

// panelKey is what the panel is to show: the mode, and the entry under the active cursor as
// listed, its size and time included, so that a reload that finds it changed reads it again.
type panelKey struct {
	mode   panelMode
	source Source
	path   string
	id     fileID
	mod    int64 // Modification time, in nanoseconds
	size   int64
	ok     bool // There is an entry under the cursor
	hex    bool // Quick view in hex (sidePanel.hex)
	// Quick view's text options (sidePanel.raw and noWrap, and the config's [preview]) and
	// graphics (preview_kitty.go), so that a change reads it again; noWrap and graphics only
	// while the document shown was made for the size (sized), since other documents are
	// only fitted to the width again.
	text previewOptions
	// Quick view's text area, compared only while the document shown was made for its size
	// (sidePanel.sized; see sameAs): then a new size reads it again.
	width, height int
	// In quick view's diff mode, the diff of the entry (none for one with no diff), and the
	// number of the listing whose git status gave it (pane.gitSeq), so that a new status
	// reads the diff again.
	diff   gitDiffSpec
	gitSeq int
}

// sameAs reports whether k and o are the same request, their sizes compared only if sized.
func (k panelKey) sameAs(o panelKey, sized bool) bool {
	if !sized {
		k.width, k.height, o.width, o.height = 0, 0, 0, 0
		k.text.noWrap, o.text.noWrap = false, false
		k.text.graphics, o.text.graphics = graphicsSpec{}, graphicsSpec{} // Only pictures depend on them
	}
	return k == o
}

// sidePanel is the state of the panel. Like the model, a value.
type sidePanel struct {
	mode    panelMode
	focused bool        // Tab gave it the keyboard: it scrolls; see panelKeyPress
	hex     bool        // Quick view shows files in hex (h while focused; see viewerKeys)
	raw     bool        // Quick view shows files as plain text (r while focused)
	noWrap  bool        // Quick view cuts long lines at the edge (w while focused)
	sized   bool        // The document shown was made for the text area's size (previewDoc.sized)
	placed  *kittyImage // The picture shown as Kitty placeholders, nil for none; see syncImages
	want    panelKey    // What the cursor is on, as syncPanel last saw it
	seq     int         // Number of the last read asked for; see panelReadMsg
	key     panelKey    // What the content shown is of; the zero value before the first read
	file    file        // The entry shown, as listed
	quick   string      // Quick view's text, made safe to draw (see safePreview)
	kind    previewKind // Quick view's document's kind; empty for a note in its place
	info    entryInfo
	diff    bool // Quick view shows the git diff of a changed file (d; see togglePanelDiff)
	scrollY int  // First line shown
	// lines is quick wrapped to wrapWidth, kept so that a key does not wrap the whole text
	// again; see wrapped.
	lines     []string
	wrapWidth int
	// layout is how a window reads quick view's lines (bidi_doc.go), and content the
	// document's own lines, kept only where the layout points into them (its names).
	layout  docLayout
	content []string
}

// panelOn reports whether the inactive side shows the panel.
func (m *model) panelOn() bool { return m.panel.mode != panelOff }

// togglePanel turns mode on in place of the inactive pane, or off when it is on; the other
// mode gives way to it. The keyboard stays where it was, but goes back to the active pane
// when the panel goes. The requests stay numbered on, so that a read asked for before the
// toggle is never taken for one asked for after it (see panelReadMsg.apply).
func (m *model) togglePanel(mode panelMode) tea.Cmd {
	seq := m.panel.seq + 1
	m.previews.cancel(slotPanel)
	if m.panel.mode == mode {
		m.panel = sidePanel{seq: seq}
		return nil
	}
	m.panel = sidePanel{mode: mode, focused: m.panel.focused, seq: seq}
	return nil // syncPanel, after this message, asks for the read
}

// panelWant is the panelKey of what the active pane's cursor is on.
func (m *model) panelWant() panelKey {
	p := m.activePane()
	f, ok := p.cursorFile()
	if !ok {
		return panelKey{mode: m.panel.mode, source: p.source}
	}
	k := panelKey{mode: m.panel.mode, source: p.source, path: f.Path, id: f.ID, mod: f.ModTime.UnixNano(), size: f.Size, ok: true}
	if m.panel.mode == panelQuick {
		k.hex, k.width, k.height = m.panel.hex, m.panelTextWidth(), m.inactivePane().height
		if spec, why := diffSpecFor(p, f); m.panel.diff && why == "" {
			k.diff, k.gitSeq = spec, p.gitSeq
		}
		k.text = m.textOptions(m.panel.raw, m.panel.noWrap)
		k.text.graphics = m.graphics()
	}
	return k
}

// textOptions are the options of a text document, raw and noWrap with the config's.
func (m *model) textOptions(raw, noWrap bool) previewOptions {
	cfg := m.cfg.Preview.options()
	return previewOptions{raw: raw, noWrap: noWrap, noSyntax: cfg.noSyntax, noMarkdown: cfg.noMarkdown}
}

// syncPanel runs after every message (see Update): when the cursor is on something else
// than the panel shows or asked for, it numbers a new request, cancels the preview under
// way, and shows a preview the cache has at once, or else starts the delay of the read
// (panelDueMsg). It also wraps quick view's text again for a new width.
func (m *model) syncPanel() tea.Cmd {
	pn := &m.panel
	if pn.mode == panelOff {
		return nil
	}
	*pn = pn.wrapped(m.panelTextWidth(), m.styles.bidi)
	// A new size or a new text may leave the scroll past the end.
	pn.scrollY = max(min(pn.scrollY, len(m.panelLines(pn.wrapWidth))-m.inactivePane().height), 0)
	want := m.panelWant()
	if want.sameAs(pn.want, pn.sized) {
		return nil
	}
	pn.want = want
	pn.seq++ // A read under way is for an entry the cursor left
	m.previews.cancel(slotPanel)
	if want.sameAs(pn.key, pn.sized) {
		return nil // Back on the entry shown
	}
	if want.mode == panelQuick && want.ok {
		f, _ := m.activePane().cursorFile()
		req := m.quickRequest(f)
		if doc, ok := m.previews.lookup(req); ok {
			m.showQuick(f, doc)
			return m.previews.start(slotPanel, pn.seq, req) // Checks the file is still the one cached, in a command
		}
	}
	seq := pn.seq
	return tea.Tick(panelDelay, func(time.Time) tea.Msg { return panelDueMsg{seq: seq} })
}

// panelTextWidth is the width the panel's text gets: the inactive pane's content, less a
// space on each side.
func (m *model) panelTextWidth() int {
	return max(m.inactivePane().width-rowFrame, 0)
}

// wrapped returns pn with quick view's text wrapped to width, wrapping it only if it is not
// already (see previewModal.wrapped), and for a window (marks) with the bases of its lines.
func (pn sidePanel) wrapped(width int, marks bidiMarks) sidePanel {
	switch {
	case pn.lines != nil && pn.wrapWidth == width && pn.layout.laid == marks:
		return pn
	case pn.noWrap:
		pn.lines, pn.wrapWidth = strings.Split(pn.quick, "\n"), width
		for i, l := range pn.lines {
			pn.lines[i] = cutLine(l, width)
		}
	default:
		pn.lines, pn.wrapWidth = calculateWrappedLines(pn.quick, width), width
	}
	content := pn.content
	if r := pn.layout.reads; bool(marks) && (r == readText || r == readDiffText) { // The paragraphs the lines are of
		content = strings.Split(pn.quick, "\n")
	}
	pn.layout = pn.layout.laidOut(marks, content, pn.lines, width, !pn.noWrap)
	return pn
}

// marked are lines, quick view's lines from number start as the panel draws them width
// cells wide, with the marks of their right-to-left text for a window: a new slice, or
// lines itself where there are none to make.
func (pn sidePanel) marked(marks bidiMarks, lines []string, start, width int) []string {
	if !bool(marks) || pn.mode != panelQuick || !pn.key.ok || pn.layout.reads <= readNothing {
		return lines
	}
	out := make([]string, len(lines))
	for i, l := range lines {
		out[i] = pn.layout.line(marks, start+i, l, pn.content, len(pn.lines) == len(pn.content), width)
	}
	return out
}

// panelDueMsg is the end of the delay of request seq: if the cursor is still where it was,
// the read starts.
type panelDueMsg struct {
	seq int
}

func (msg panelDueMsg) apply(m *model) tea.Cmd {
	pn := m.panel
	if pn.mode == panelOff || msg.seq != pn.seq {
		return nil // The cursor moved on, or the panel is off
	}
	f, _ := m.activePane().cursorFile()
	if pn.mode == panelQuick && pn.want.ok {
		return m.previews.start(slotPanel, pn.seq, m.quickRequest(f))
	}
	return panelReadCmd(pn.seq, pn.want, f)
}

// quickRequest is the preview request of quick view for f, under the active cursor.
func (m *model) quickRequest(f file) previewRequest {
	p := m.activePane()
	st := m.styles
	req := previewRequest{source: p.source, file: f, width: m.panelTextWidth(), height: m.inactivePane().height,
		styles: &st, styleGen: m.styleGen}
	req.opts.hex = m.panel.hex
	if want := m.panelWant(); m.panel.diff && want.path == f.Path {
		req.opts.diff = want.diff
	}
	t := m.textOptions(m.panel.raw, m.panel.noWrap)
	req.opts.raw, req.opts.noWrap, req.opts.noSyntax, req.opts.noMarkdown = t.raw, t.noWrap, t.noSyntax, t.noMarkdown
	req.opts.noPrograms = m.cfg.Preview.options().noPrograms
	req.opts.noImage, req.opts.graphics = !m.imagesOn(), m.graphics()
	return m.folderOptions(p, req)
}

// folderOptions is req, a preview of an entry of p, with what a folder's preview takes from
// the model: the pane's order and icons, the terminal's glyphs, and the folder sizes the
// panes counted inside it (see preview_dir.go). A file's request is left as it is.
func (m *model) folderOptions(p *pane, req previewRequest) previewRequest {
	f := req.file
	if !f.IsDir {
		return req
	}
	req.opts.sort, req.opts.icons, req.opts.ascii = p.sort, m.showIcons(), m.env.asciiOnly
	if !isLocal(p.source) || f.IsSymlink {
		return req
	}
	for _, q := range m.panes() {
		if !isLocal(q.source) {
			continue
		}
		for path, ds := range q.sizing.sizes {
			if ds.state == sizeDone && filepath.Dir(path) == f.Path {
				if req.counted == nil {
					req.counted = make(map[string]dirSize)
				}
				req.counted[path] = ds
			}
		}
	}
	return req
}

// showQuick shows doc, quick view's document of f, the entry the panel wants (quickLines),
// with its picture drawn in the panel's text area under the lines (imageLines).
func (m *model) showQuick(f file, doc previewDoc) {
	shown := quickLines(doc, f)
	lines, placed := m.pictureLines(shown, doc.image, m.panel.placed, m.panelTextWidth(), m.inactivePane().height)
	m.showRead(panelReadMsg{key: m.panel.want, file: f, quick: strings.Join(lines, "\n"), layout: layoutOf(doc, len(shown)-len(doc.lines))})
	m.panel.sized, m.panel.placed, m.panel.kind = doc.sized, placed, doc.kind
}

// applyPanel shows quick view's document, if it is still the one the panel asked for last
// (its seq moves with every other request), and then asks for the next stage, if any. A
// file that could not be read shows why, a broken link where it points; a previewer's
// failure (kept) shows what stands in for it and is told.
func (msg previewDoneMsg) applyPanel(m *model) tea.Cmd {
	pn := &m.panel
	if pn.mode != panelQuick || msg.seq != pn.seq || !pn.want.ok || msg.file.Path != pn.want.path {
		return nil
	}
	switch {
	case msg.kept:
		m.showQuick(msg.file, msg.doc)
		return m.reportError(fmt.Errorf("could not preview: %w", msg.err))
	case msg.err != nil && msg.doc.kind == brokenLinkKind:
		m.showQuick(msg.file, msg.doc)
		return nil
	case msg.err != nil:
		m.showRead(panelReadMsg{key: pn.want, file: msg.file, quick: safeText("No preview: " + strings.ReplaceAll(msg.err.Error(), "\n", "; "))})
		return nil
	}
	m.showQuick(msg.file, msg.doc)
	return msg.next
}

// panelReadMsg is what panelReadCmd read for request seq: info, or nothing under the
// cursor. Quick view's documents come from the preview runner (previewDoneMsg).
type panelReadMsg struct {
	seq   int
	key   panelKey
	file  file
	quick string // Quick view: the text, safe to draw
	info  entryInfo
	// layout is how a window reads the text, a document's (docLayout); none for a note.
	layout docLayout
}

// apply shows what was read, if it is still what the panel asked for last, for what the
// cursor is on in the mode shown. The scroll goes to the top for another entry, and stays
// for the same one read again.
func (msg panelReadMsg) apply(m *model) tea.Cmd {
	pn := &m.panel
	if pn.mode == panelOff || msg.seq != pn.seq || msg.key != pn.want {
		return nil
	}
	m.showRead(msg)
	return nil
}

// showRead shows what msg holds, read for what the panel wants.
func (m *model) showRead(msg panelReadMsg) {
	pn := &m.panel
	if msg.key.path != pn.key.path || msg.key.source != pn.key.source || msg.key.mode != pn.key.mode || msg.key.hex != pn.key.hex {
		pn.scrollY = 0
	}
	pn.key, pn.file, pn.quick, pn.info, pn.lines, pn.sized = msg.key, msg.file, msg.quick, msg.info, nil, false
	pn.placed, pn.kind = nil, ""
	pn.layout, pn.content = msg.layout, nil
	if len(msg.layout.names) > 0 {
		pn.content = strings.Split(msg.quick, "\n")
	}
	*pn = pn.wrapped(m.panelTextWidth(), m.styles.bidi)
}

// panelReadCmd reads what the panel shows of f for request seq when quick view does not
// preview it: its details in info, nothing when there is no entry.
func panelReadCmd(seq int, k panelKey, f file) tea.Cmd {
	return func() tea.Msg {
		msg := panelReadMsg{seq: seq, key: k, file: f}
		if k.ok && k.mode == panelInfo {
			msg.info = readInfo(k.source, f)
		}
		return msg
	}
}

// panelKeyPress handles a key while the panel has the keyboard: the keys that scroll it
// (arrows, PgUp, PgDn, Home, End), Esc, which gives the keyboard back, and in quick view the
// viewer's keys (viewerKeys) but F4, which stays Edit. The viewer's letters (h, d, r, w)
// stay the panel's where they do not apply (info, a file with no hex view): they do
// nothing, never the pane action a preset gave them (vim's h, d, r). Any other key
// runs its action, if it has one, and otherwise does nothing: the other keys of the pane
// (Enter, Backspace, Left, Right, Shift+Up/Down) and typing are for a pane not in view.
func (m *model) panelKeyPress(msg tea.KeyPressMsg) tea.Cmd {
	pn := &m.panel
	height := m.inactivePane().height
	maxScroll := max(len(m.panelLines(m.panelTextWidth()))-height, 0)
	switch msg.String() {
	case "esc":
		pn.focused = false
		return nil
	case "up":
		pn.scrollY--
	case "down":
		pn.scrollY++
	case "pgup":
		pn.scrollY -= height
	case "pgdown":
		pn.scrollY += height
	case "home":
		pn.scrollY = 0
	case "end":
		pn.scrollY = maxScroll
	case "h":
		if pn.mode != panelQuick || !m.panelViewer().hexable() {
			return nil // The panel's key, whatever a preset gives it (vim's h): never a pane action
		}
		pn.hex = !pn.hex // syncPanel, after this message, reads it again
		return nil
	case "d":
		return m.togglePanelDiff()
	case "r":
		if pn.mode != panelQuick {
			return nil // The panel's key, whatever a preset gives it (vim's h): never a pane action
		}
		pn.raw = !pn.raw // syncPanel reads it again
		return nil
	case "w":
		if pn.mode != panelQuick {
			return nil // The panel's key, whatever a preset gives it (vim's h): never a pane action
		}
		pn.noWrap, pn.lines = !pn.noWrap, nil // Fitted again; a document laid out for the wrap is read again (sameAs)
		return nil
	default:
		cmd, _ := m.runKey(msg)
		return cmd
	}
	pn.scrollY = max(min(pn.scrollY, maxScroll), 0)
	return nil
}

// panelViewer is quick view's document as a viewer of it, for the viewer keys' applies:
// the file shown, its kind and the panel's toggles.
func (m *model) panelViewer() previewModal {
	pn := m.panel
	return previewModal{source: pn.key.source, path: pn.file.Path, file: pn.file, hex: pn.hex, raw: pn.raw,
		noWrap: pn.noWrap, kind: pn.kind, diff: pn.key.diff}
}

// panelHint is the status bar's line while the panel has the keyboard: in quick view the
// viewer keys that apply to its document (viewerHint), in info none, and then Esc, which
// gives the keyboard back. Empty while the panel does not have it.
func (m *model) panelHint() string {
	pn := m.panel
	if pn.mode == panelOff || !pn.focused {
		return ""
	}
	hint := "[Esc] Back"
	if pn.mode == panelQuick && pn.key.ok {
		hint = viewerHint(m, m.panelViewer(), "Back")
	}
	return m.styles.statusBar.Render(ansi.Truncate(hint, max(m.width-m.styles.statusBar.GetHorizontalFrameSize(), 0), "…"))
}
