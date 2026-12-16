package main

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// View renders the application UI.
func (m model) View() tea.View {
	v := tea.NewView(m.render())
	v.AltScreen = true
	// With the Kitty keyboard protocol, Ctrl and Alt shortcuts also report the key's letter
	// on a US layout, so they work while typing in another script (Hebrew, Russian, ...).
	v.KeyboardEnhancements.ReportAlternateKeys = true
	return v
}

// statusBarHeight is the height of the status bar: one line, even when it is empty.
const statusBarHeight = 1

// paneBorder is the height and the width the border adds to a pane's content.
const paneBorder = 2

// layout shares the terminal out: the bars below the panes take the lines they need, and
// the two panes split what is left, the left one taking the smaller half of an odd width.
// Every size is clamped at 0, so a tiny terminal gives empty panes rather than a panic.
type layout struct {
	leftWidth, rightWidth int // Content width of each pane, inside its border
	paneHeight            int // Content height of both panes, inside their borders
}

// newLayout lays out a width×height terminal with bars of the given heights below the
// panes.
func newLayout(width, height int, bars ...int) layout {
	for _, b := range bars {
		height -= b
	}
	left := width / 2
	return layout{
		leftWidth:  max(left-paneBorder, 0),
		rightWidth: max(width-left-paneBorder, 0),
		paneHeight: max(height-paneBorder, 0),
	}
}

// minPaneHeight is the content height a pane needs for its path and the line under it.
const minPaneHeight = 2

// barHeights are the heights of the bars shown below the panes, top to bottom: the status
// bar, then the hint bar. A terminal too short for both and the panes drops the hint bar
// first, then the status bar.
func (m *model) barHeights() []int {
	room := m.height - paneBorder - minPaneHeight
	if hints := m.hintsView(); hints != "" && room >= statusBarHeight+lipgloss.Height(hints) {
		return []int{statusBarHeight, lipgloss.Height(hints)}
	}
	if room >= statusBarHeight {
		return []int{statusBarHeight}
	}
	return nil
}

// resize lays the screen out for a terminal of width×height cells.
func (m *model) resize(width, height int) {
	m.width, m.height = width, height
	m.relayout()
}

// relayout sizes the panes for the terminal and the bars shown now. Anything that changes
// a bar's height calls it.
func (m *model) relayout() {
	l := newLayout(m.width, m.height, m.barHeights()...)
	m.leftPane.width, m.rightPane.width = l.leftWidth, l.rightWidth
	m.leftPane.height, m.rightPane.height = l.paneHeight, l.paneHeight
	m.leftPane.followCursor() // A shrink must not leave the cursor out of view
	m.rightPane.followCursor()
}

// render lays out the panes and the bars that fit (see barHeights), cut to the terminal:
// on one too small for the panes' borders, they are cut too.
func (m model) render() string {
	if m.quitting {
		return "Exiting Twin Manager. Goodbye!\n"
	}
	parts := []string{m.panesView()}
	if bars := len(m.barHeights()); bars > 0 {
		parts = append(parts, m.statusBarView())
		if bars > 1 {
			parts = append(parts, m.hintsView())
		}
	}
	screen := lipgloss.JoinVertical(lipgloss.Left, parts...)
	return lipgloss.NewStyle().MaxWidth(m.width).MaxHeight(m.height).Render(screen)
}

// panesView renders the two panes side by side. The topmost modal with a pane view takes
// the active pane's place, cut to the pane's box so that it never pushes the other pane
// aside.
func (m model) panesView() string {
	left, right := m.leftPane.view(&m.styles), m.rightPane.view(&m.styles)
	width, height := m.activePane().boxSize()
	for _, md := range slices.Backward(m.modals) {
		if s := md.paneView(&m, width, height); s != "" {
			s = lipgloss.NewStyle().MaxWidth(width).MaxHeight(height).Render(s)
			if m.leftPane.active {
				left = s
			} else {
				right = s
			}
			break
		}
	}
	return lipgloss.JoinHorizontal(lipgloss.Top, left, right)
}

// statusBarView shows the line of the modal on top, if it has one: a question from a modal
// lower down is not shown, since its keys would not reach it.
func (m model) statusBarView() string {
	if n := len(m.modals); n > 0 {
		if s := m.modals[n-1].statusView(&m); s != "" {
			return s
		}
	}

	if m.toast != "" {
		width := max(m.width-m.styles.errorToast.GetHorizontalFrameSize(), 0)
		return m.styles.errorToast.Render(ansi.Truncate("! "+m.toast, width, "…"))
	}

	activePane := m.activePane()
	var search string
	if q := activePane.search.Value(); q != "" {
		search = m.styles.searchChip.Render("Search: " + q)
	}

	f, ok := activePane.cursorFile()
	if !ok {
		return search
	}
	status := fmt.Sprintf("%s | %s", f.Name, f.Mode.String())
	if !f.ModTime.IsZero() { // Unknown for an entry that could not be read, or a ".." without a time
		status += " | " + f.ModTime.Format("2006-01-02 15:04:05")
	}
	width := max(m.width-lipgloss.Width(search)-m.styles.statusBar.GetHorizontalFrameSize(), 0)
	return search + m.styles.statusBar.Render(ansi.Truncate(status, width, "…"))
}

// hintsView is the hint bar: the actions run with Alt, each with its letter, as many as fit
// in the terminal's width; "" when not even the Alt label does.
func (m model) hintsView() string {
	chip := m.styles.altChip.Render("Alt")
	room := m.width - lipgloss.Width(chip)
	if room < 0 {
		return ""
	}
	var hints []string
	for _, a := range m.actions {
		if len(a.keys) == 0 {
			continue
		}
		if letter, ok := strings.CutPrefix(a.keys[0], "alt+"); ok {
			hint := m.styles.hintCard.Render(
				lipgloss.JoinHorizontal(lipgloss.Left, m.styles.hintKey.Render(letter), m.styles.hintDesc.Render(a.title)),
			)
			if room -= lipgloss.Width(hint); room < 0 {
				break // Whole hints only, in their order: Quit first
			}
			hints = append(hints, hint)
		}
	}
	return lipgloss.JoinHorizontal(lipgloss.Center, chip, lipgloss.JoinHorizontal(lipgloss.Left, hints...))
}
