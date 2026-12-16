package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// previewModal shows a text file in place of the active pane, wrapped to its width.
type previewModal struct {
	source  Source
	path    string // File shown, of source; previewReadyMsg for any other file is stale
	content string // Empty until previewFileCmd reports back
	scrollY int    // First line shown
	// lines is content wrapped to wrapWidth, kept so that a key does not wrap the whole
	// file again (up to previewLimit); see wrapped.
	lines     []string
	wrapWidth int
}

// wrapped returns p with its content wrapped to width, wrapping it only if it is not
// already. Wrapping happens where the modal's state changes (a key, the content arriving,
// a resize), never in paneView, which cannot keep the result.
func (p previewModal) wrapped(width int) previewModal {
	if p.lines == nil || p.wrapWidth != width {
		p.lines, p.wrapWidth = calculateWrappedLines(p.content, width), width
	}
	return p
}

// previewTextWidth is the width the preview's text wraps to in the active pane of m.
func previewTextWidth(m *model) int {
	width, height := m.activePane().boxSize()
	w, _ := previewTextSize(&m.styles, width, height)
	return w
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
	maxScroll := max(len(p.lines)-height, 0)
	switch key.String() {
	case "esc", "q":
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
	return p, nil
}

func (p previewModal) paneView(m *model, width, height int) string {
	textWidth, textHeight := previewTextSize(&m.styles, width, height)
	// Wrapped already (see resized), so this only wraps again if the frame changed.
	lines := p.wrapped(textWidth).lines
	start := max(min(p.scrollY, len(lines)-textHeight), 0) // The pane may have grown since
	end := min(start+textHeight, len(lines))
	return m.styles.preview.Width(width).Height(height).Render(strings.Join(lines[start:end], "\n"))
}

func (p previewModal) statusView(*model) string { return "" }

type previewReadyMsg struct {
	source  Source
	path    string // File read, so that a preview closed in the meantime ignores it
	content string
	err     error
}

// apply fills the preview of the file read, if it is still open, or closes it when the
// file could not be read.
func (msg previewReadyMsg) apply(m *model) tea.Cmd {
	for i, md := range m.modals {
		if p, ok := md.(previewModal); ok && p.source == msg.source && p.path == msg.path {
			if msg.err != nil {
				m.setModal(i, nil) // Nothing to show
			} else {
				p.content, p.lines = safePreview(msg.content), nil
				m.setModal(i, p.wrapped(previewTextWidth(m)))
			}
			break
		}
	}
	return m.reportError(msg.err)
}

// previewFileCmd reads the start of the file at path of src for the preview.
func previewFileCmd(src Source, path string) tea.Cmd {
	return func() tea.Msg {
		msg := previewReadyMsg{source: src, path: path}
		content, more, err := readHead(src, path, previewLimit)
		switch {
		case err != nil:
			msg.err = fmt.Errorf("could not read file: %w", err)
		case !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0: // Binary, as far as read
			msg.content = fmt.Sprintf("--- Binary file: %s ---", filepath.Base(path))
		case more:
			msg.content = fmt.Sprintf("--- File too large for preview (%s), showing the first %d KB ---\n%s", filepath.Base(path), previewLimit/1024, content)
		default:
			msg.content = string(content)
		}
		return msg
	}
}
