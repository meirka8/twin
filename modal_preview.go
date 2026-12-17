package main

import (
	"fmt"
	"maps"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// previewModal, the viewer (F3), shows a file in place of the active pane, wrapped to its
// width: the document of the preview pipeline's viewer slot (preview.go). A paged document
// (previewDoc.pager) is not wrapped: its lines are fetched a page at a time as the view
// reaches them, and a line not fetched yet is drawn empty.
type previewModal struct {
	source  Source
	path    string   // File shown, of source
	seq     int      // Its request (model.viewSeq); a previewDoneMsg of another is stale
	content []string // The document's lines as the viewer shows them (viewerLines); nil until it comes
	scrollY int      // First line shown
	// lines is content wrapped to wrapWidth, kept so that a key does not wrap the whole
	// file again (up to previewLimit); see wrapped.
	lines     []string
	wrapWidth int
	// A paged document: its pager, its length, the pages fetched by number (a new map at
	// every change, as the modal is a value) and the page asked for last, -1 for none.
	pager  previewPager
	total  int
	pages  map[int][]string
	asking int
}

// pageLines is how many lines of a paged document the viewer fetches at a time.
const pageLines = 512

// wrapped returns p with its content wrapped to width, wrapping it only if it is not
// already. Wrapping happens where the modal's state changes (a key, the content arriving,
// a resize), never in paneView, which cannot keep the result.
func (p previewModal) wrapped(width int) previewModal {
	if p.pager == nil && (p.lines == nil || p.wrapWidth != width) {
		p.lines, p.wrapWidth = calculateWrappedLines(strings.Join(p.content, "\n"), width), width
	}
	return p
}

// lineCount is how many lines the viewer can scroll through.
func (p previewModal) lineCount() int {
	if p.pager != nil {
		return p.total
	}
	return len(p.lines)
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
	return p.wrapped(previewTextWidth(m))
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
	p = p.wrapped(width)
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
	}
	p.scrollY = max(min(p.scrollY, maxScroll), 0)
	return p.fetchShown(m, height)
}

func (p previewModal) paneView(m *model, width, height int) string {
	textWidth, textHeight := previewTextSize(&m.styles, width, height)
	// Wrapped already (see resized), so this only wraps again if the frame changed.
	p = p.wrapped(textWidth)
	start := max(min(p.scrollY, p.lineCount()-textHeight), 0) // The pane may have grown since
	end := min(start+textHeight, p.lineCount())
	return m.styles.preview.Width(width).Height(height).Render(strings.Join(p.shown(start, end), "\n"))
}

func (p previewModal) statusView(*model) string { return "" }

// viewFile opens the viewer on f, listed in the active pane, and reads it. A document the
// preview cache has fills it at once, as a first stage: the read, always made, replaces it.
func (m *model) viewFile(f file) tea.Cmd {
	p := m.activePane()
	m.viewSeq++
	width, height := previewArea(m)
	st := m.styles
	req := m.folderOptions(p, previewRequest{source: p.source, file: f, width: width, height: height, styles: &st, styleGen: m.styleGen})
	pv := previewModal{source: p.source, path: f.Path, seq: m.viewSeq, asking: -1}
	cmd := m.previews.start(slotViewer, m.viewSeq, req) // Cancels the one before
	if doc, ok := m.previews.lookup(req); ok {
		var fetch tea.Cmd
		pv, fetch = pv.withDoc(m, doc, f)
		m.openModal(pv)
		return tea.Batch(fetch, cmd)
	}
	m.openModal(pv)
	return cmd
}

// withDoc is p showing doc, made for f: wrapped, or for a paged document, its first page
// asked for. The scroll stays, within the new length.
func (p previewModal) withDoc(m *model, doc previewDoc, f file) (previewModal, tea.Cmd) {
	width, height := previewArea(m)
	p.content, p.lines, p.pager, p.total, p.pages, p.asking = viewerLines(doc, f), nil, nil, 0, nil, -1
	if doc.pager != nil {
		p.pager, p.total, p.pages = doc.pager, doc.pager.lines(), map[int][]string{}
	}
	p = p.wrapped(width)
	p.scrollY = max(min(p.scrollY, p.lineCount()-height), 0)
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
