package twin

import (
	"fmt"
	"strings"

	"github.com/charmbracelet/x/ansi"
)

// The panel's drawing (see panel.go): a box the size of the inactive pane, in its place,
// with the mode and the entry's name in the top border, and in the bottom one the directory
// of the pane underneath, where Copy and Move go, and how far it is scrolled:
//
//	┌─ Quick view: notes.txt ───────────── 1-20/45 ─┐
//	│ Twin notes                                    │
//	└─ → ~/backup ──────────────────────────────────┘
//
// Pure drawing: what it shows was read in a command (previewDoneMsg, panelReadMsg) or is in
// the model.

// minInfoValue is the fewest cells an info value gets beside its label; a narrower panel
// puts the value on the lines under its label.
const minInfoValue = 10

// panelLines are the lines of the panel's content, width cells wide at most: quick view's
// wrapped text, or the info fields, each value wrapped beside its label.
func (m *model) panelLines(width int) []string {
	pn := m.panel
	if !pn.key.ok {
		if pn.key.mode == panelOff {
			return []string{"Reading…"}
		}
		return []string{"Nothing under the cursor"}
	}
	if pn.mode == panelQuick {
		return pn.wrapped(width, m.styles.bidi).lines // Wrapped already, unless the width changed since
	}
	fields := infoFields(pn.file, pn.info, m.activePane(), m.keyOf("folder_size"), m.env.asciiOnly)
	labelWidth := 0
	for _, f := range fields {
		labelWidth = max(labelWidth, ansi.StringWidth(f.label))
	}
	var lines []string
	marks := m.styles.bidi
	for _, f := range fields {
		label := m.styles.secondary.Render(padRight(f.label, labelWidth))
		avail := width - labelWidth - 1
		// In a window a value that is a file's text is marked, before it is wrapped; then
		// every line of it gets its marks whole (bidiMarks.lines).
		value := f.marked(marks)
		if avail < minInfoValue { // The value under the label, the panel's whole width
			lines = append(lines, label)
			lines = append(lines, marks.lines(strings.Split(ansi.Wrap(value, max(width, 1), " /-"), "\n"))...)
			continue
		}
		for i, part := range marks.lines(strings.Split(ansi.Wrap(value, avail, " /-"), "\n")) {
			if i == 0 {
				lines = append(lines, label+" "+part)
			} else {
				lines = append(lines, strings.Repeat(" ", labelWidth+1)+part)
			}
		}
	}
	return lines
}

// panelView draws the panel in a box of width×height cells, border included: the inactive
// pane's box.
func (m model) panelView(width, height int) string {
	pn := m.panel
	style := m.styles.paneInactive
	if pn.focused {
		style = m.styles.paneActive
	}
	inner, textWidth, rows := max(width-2, 0), max(width-2-rowFrame, 0), max(height-paneBorder, 0)
	lines := m.panelLines(textWidth)
	start := max(min(pn.scrollY, len(lines)-rows), 0) // The panel may have grown since
	end := min(start+rows, len(lines))

	var position []span
	if len(lines) > rows && rows > 0 {
		position = []span{{text: fmt.Sprintf("%d-%d/%d", start+1, end, len(lines)), style: m.styles.borderNote}}
	}
	b, line := style.GetBorderStyle(), borderStyle(style)
	top := borderLine(width, b.TopLeft, b.Top, b.TopRight, line, m.panelHeader(inner, position))
	bottom := borderLine(width, b.BottomLeft, b.Bottom, b.BottomRight, line, m.panelFooter(inner))
	if rows == 0 {
		return top + "\n" + bottom
	}
	// In a window quick view's lines get the marks of their right-to-left text here, where
	// they are drawn: the document is the same in both programs (bidi_doc.go).
	shown := lines[start:end]
	if marks := m.styles.bidi; marks {
		shown = pn.wrapped(textWidth, marks).marked(marks, shown, start, textWidth)
	}
	var body strings.Builder
	for _, l := range shown {
		body.WriteString(fitRow(padRight(" "+l, inner), inner) + "\n")
	}
	content := style.BorderTop(false).BorderBottom(false).Width(width).Height(rows).Render(strings.TrimSuffix(body.String(), "\n"))
	return top + "\n" + content + "\n" + bottom
}

// panelHeader is the text of the panel's top border, fitted to inner cells: the mode and the
// name of the entry shown, cut in the middle, with position, how far it is scrolled, at the
// end. As the panel narrows, the name is cut, then position goes, then the mode, then the
// name, and last the line before the mode.
func (m model) panelHeader(inner int, position []span) borderText {
	pn := m.panel
	titleStyle := m.styles.headerPath[activeIndex(pn.focused)]
	label := "Quick view"
	if pn.mode == panelInfo {
		label = "Info"
	}
	name := ""
	if pn.key.ok {
		name = pn.file.shownName() // A search result: its path below the search's folder
		if pn.file.IsParent {
			name = ".."
		}
		name = safeText(name)
	}
	// The mode and the name, with the position and without; the name alone, which says more
	// in a narrow panel; the mode alone.
	room := func(prefix string, note []span) int {
		r := inner - borderDecor - 1 - ansi.StringWidth(prefix)
		if len(note) > 0 {
			r -= spansWidth(note, 1) + borderDecor
		}
		return r
	}
	type try struct {
		prefix string
		named  bool
		note   []span
	}
	tries := []try{{label + ": ", true, position}, {label + ": ", true, nil}, {"", true, position}, {"", true, nil}, {label, false, position}, {label, false, nil}}
	for _, c := range tries {
		title, drawn := c.prefix, c.prefix
		if c.named {
			r := room(c.prefix, c.note)
			if name == "" || r < minBorderTitle && r < ansi.StringWidth(name) {
				continue
			}
			cut := truncateMiddle(name, r)
			title, drawn = title+cut, drawn+m.styles.bidi.entry(pn.file, cut) // The name alone is the text
		}
		if t := (borderText{title: []span{span{text: title, style: titleStyle}.as(drawn)}, note: c.note, sep: " "}); t.fits(inner) {
			return t
		}
	}
	return borderText{title: []span{{text: ansi.Truncate(label, inner, ""), style: titleStyle}}, bare: true}
}

// panelFooter is the text of the panel's bottom border: the directory of the pane underneath,
// where Copy and Move go, as its header writes it ("→ ~/backup"); nothing in a panel too
// narrow for it.
func (m model) panelFooter(inner int) borderText {
	p := m.inactivePane()
	arrow := "→ "
	if m.env.asciiOnly {
		arrow = "-> "
	}
	home := m.home
	if !isLocal(p.source) {
		home = ""
	}
	budget := inner - borderDecor - 1 - ansi.StringWidth(arrow)
	if budget < minBorderTitle {
		return borderText{}
	}
	path, _ := p.breadcrumb(home, budget) // A search's pattern stays whole
	return borderText{title: []span{span{text: arrow + path, style: m.styles.borderNote}.as(arrow + p.crumbMarks(m.styles.bidi, path))}}
}
