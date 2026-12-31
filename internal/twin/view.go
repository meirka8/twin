package twin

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
	if m.cfg.View.mouseOn() { // Off, the terminal keeps the mouse, to select text
		v.MouseMode = tea.MouseModeCellMotion
	}
	return v
}

// statusBarHeight is the height of the status bar: one line, even when it is empty.
const statusBarHeight = 1

// keyBarHeight is the height of the key bar when a key fits: one line (keyBarView).
const keyBarHeight = 1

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

// minPaneHeight is the content height a pane needs: two entries, its path and the
// rest being in its border.
const minPaneHeight = 2

// screenBars are the bars shown below the panes, top to bottom: the job strip (its lines;
// fewer than its jobs means one summary line), the status bar and the key bar (its
// height). 0 and false are a bar left out.
type screenBars struct {
	strip  int
	status bool
	keys   int
}

// bars works out the bars that fit. A terminal too short for all of them and the panes
// drops the key bar first, then the job strip, then the status bar; before the key bar
// goes, a strip of a line per job that would leave the panes less than minPaneWithStrip
// rows makes do with a summary line, as one of more than maxStripJobs jobs always does.
func (m *model) bars() screenBars {
	var b screenBars
	room := m.height - paneBorder - minPaneHeight
	if room < statusBarHeight {
		return b
	}
	b.status, room = true, room-statusBarHeight
	keys := 0
	if len(m.keyBarHints()) > 0 { // The key bar is one line (keyBarView), not drawn here
		keys = keyBarHeight
	}
	if n := len(m.stripJobs()); n > 0 && room >= 1 {
		b.strip = 1
		if n <= maxStripJobs && room >= n && m.height-paneBorder-statusBarHeight-keys-n >= minPaneWithStrip {
			b.strip = n
		}
		room -= b.strip
	}
	if keys > 0 && room >= keys {
		b.keys = keys
	}
	return b
}

// barHeights are the heights of the bars shown below the panes, top to bottom (see bars).
func (m *model) barHeights() []int {
	b := m.bars()
	var heights []int
	if b.strip > 0 {
		heights = append(heights, b.strip)
	}
	if b.status {
		heights = append(heights, statusBarHeight)
	}
	if b.keys > 0 {
		heights = append(heights, b.keys)
	}
	return heights
}

// resize lays the screen out for a terminal of width×height cells.
func (m *model) resize(width, height int) {
	m.width, m.height = width, height
	m.relayout()
}

// relayout sizes the panes for the terminal and the bars shown now. Anything that changes
// a bar's height calls it.
func (m *model) relayout() {
	m.laidBars = m.barHeights()
	l := newLayout(m.width, m.height, m.laidBars...)
	m.leftPane.width, m.rightPane.width = l.leftWidth, l.rightWidth
	m.leftPane.height, m.rightPane.height = l.paneHeight, l.paneHeight
	m.leftPane.followCursor() // A shrink must not leave the cursor out of view
	m.rightPane.followCursor()
	m.resizeModals()
}

// render lays out the panes and the bars that fit (see barHeights), cut to the terminal:
// on one too small for the panes' borders, they are cut too.
func (m model) render() string {
	if m.quitting {
		return "Exiting Twin Manager. Goodbye!\n"
	}
	parts := []string{m.panesView()}
	b := m.bars()
	if b.strip > 0 {
		parts = append(parts, m.jobStripView(b.strip))
	}
	if b.status {
		parts = append(parts, m.statusBarView())
	}
	if b.keys > 0 {
		parts = append(parts, m.keyBarView())
	}
	screen := lipgloss.JoinVertical(lipgloss.Left, parts...)
	// In a window no row leaves with a mark that is not whole (bidi.go): the boxes of the
	// panes are held to that one by one, and here the bars and the cut to the terminal.
	return m.styles.bidi.whole(lipgloss.NewStyle().MaxWidth(m.width).MaxHeight(m.height).Render(screen))
}

// panesView renders the two panes side by side. The topmost modal with a pane view takes
// the active pane's place, cut to the pane's box so that it never pushes the other pane
// aside; the quick view or the info panel takes the inactive pane's place, and a wideModal
// both panes'.
func (m model) panesView() string {
	width, height := m.activePane().boxSize()
	var over string // The topmost modal's pane view, cut to the active pane's box
	for _, md := range slices.Backward(m.modals) {
		if _, ok := md.(wideModal); ok { // Both panes' place: they are not drawn at all
			lw, _ := m.leftPane.boxSize()
			rw, _ := m.rightPane.boxSize()
			if s := md.paneView(&m, lw+rw, height); s != "" {
				return m.styles.bidi.whole(lipgloss.NewStyle().MaxWidth(lw + rw).MaxHeight(height).Render(s))
			}
			continue
		}
		if s := md.paneView(&m, width, height); s != "" {
			over = lipgloss.NewStyle().MaxWidth(width).MaxHeight(height).Render(s)
			break
		}
	}
	l, r := m.listing(), m.listing()
	l.tabs, r.tabs = m.tabStrip(sideLeft), m.tabStrip(sideRight)
	lp, rp := m.leftPane, m.rightPane
	if m.panel.focused { // The keyboard is the panel's: the pane looks inactive
		lp.active, rp.active = false, false
	}
	left, right := lp.view(&m.styles, l), rp.view(&m.styles, r)
	if m.panelOn() { // In place of the inactive pane; see panel.go
		w, h := m.inactivePane().boxSize()
		s := lipgloss.NewStyle().MaxWidth(w).MaxHeight(h).Render(m.panelView(w, h))
		if m.leftPane.active {
			right = s
		} else {
			left = s
		}
	}
	if over != "" {
		if m.leftPane.active {
			left = over
		} else {
			right = over
		}
	}
	// Each box by itself: a row a box wrapped loses its marks there, and the rows of the
	// box beside it keep theirs (bidiMarks.whole).
	return lipgloss.JoinHorizontal(lipgloss.Top, m.styles.bidi.whole(left), m.styles.bidi.whole(right))
}

// A hinter is a modal whose status-bar line is only a hint of its keys: unlike a
// statusView, an error toast or a notice shows over it.
type hinter interface {
	hintLine(m *model) string
}

// statusBarView shows the line of the modal on top, if it has one: a question from a modal
// lower down is not shown, since its keys would not reach it. Then a toast or a notice, then
// the top modal's hint (hinter) or, with no modal, the panel's while it has the keyboard
// (panelHint), and last the entry under the cursor.
func (m model) statusBarView() string {
	if n := len(m.modals); n > 0 {
		if s := m.modals[n-1].statusView(&m); s != "" {
			return s
		}
	}

	if m.toast != "" {
		width := max(m.width-m.styles.errorToast.GetHorizontalFrameSize(), 0)
		return m.styles.errorToast.Render(ansi.Truncate("! "+safeText(m.toast), width, "…"))
	}
	if m.notice != "" {
		width := max(m.width-m.styles.infoToast.GetHorizontalFrameSize(), 0)
		return m.styles.infoToast.Render(ansi.Truncate(safeText(m.notice), width, "…"))
	}
	if n := len(m.modals); n > 0 {
		if h, ok := m.modals[n-1].(hinter); ok {
			if s := h.hintLine(&m); s != "" {
				return s
			}
		}
	}
	if len(m.modals) == 0 {
		if s := m.panelHint(); s != "" {
			return s // The panel has the keyboard
		}
	}

	activePane := m.activePane()
	var search string
	if q := activePane.search.Value(); activePane.typing() {
		search = m.styles.searchChip.Render("Search: " + m.styles.bidi.text(safeText(q)))
	}

	f, ok := activePane.cursorFile()
	if !ok {
		return search
	}
	width := max(m.width-lipgloss.Width(search)-m.styles.statusBar.GetHorizontalFrameSize(), 0)
	return search + m.styles.statusBar.Render(ansi.Truncate(entryStatus(f, width, m.styles.bidi), width, "…"))
}

// statusSep is what separates the fields of the status line.
const statusSep = " | "

// minStatusName is the fewest cells the status line cuts a name to, to make room for the
// fields after it; a narrower line is cut at its end instead.
const minStatusName = 12

// entryStatus describes f in a line of about width cells, as ls -l does: its name (cut in
// the middle to leave room for the rest), permissions, owner, size (not for a directory or
// a link), modification time and, for a link, its target. What the source did not say is
// left out: the time and size of an entry that could not be read, the owner on a source
// without one. ".." is the parent directory. Everything from the filesystem is made safe
// to draw (see safeText), and in a window each such text is marked by itself (bidi.go):
// the name as its pane marks it, the owner, and the paths of a link's target and of the
// folder a trashed item came from; the separators and Twin's own words are outside.
func entryStatus(f file, width int, marks bidiMarks) string {
	name := safeText(f.shownName())
	if f.IsParent {
		name = ".." + statusSep + "parent directory"
	}
	var fields []string
	if f.Trash != nil { // In the trash: what is wrong with it, where it was and when it left
		if f.Trash.err != nil {
			fields = append(fields, "! "+safeText(strings.ReplaceAll(f.Trash.err.Error(), "\n", "; ")))
		}
		if f.Trash.originalPath != "" {
			fields = append(fields, "from "+marks.path(safeText(f.Trash.originalPath)))
		}
		if !f.Trash.deleted.IsZero() {
			fields = append(fields, "trashed "+f.Trash.deleted.Format("2006-01-02 15:04:05"))
		}
	}
	if !f.IsParent || !f.ModTime.IsZero() { // Its source could not describe the parent
		fields = append(fields, permissions(f.Mode))
	}
	if f.Owner != "" {
		fields = append(fields, marks.text(safeText(f.Owner)))
	}
	if !f.ModTime.IsZero() { // Unknown for an entry that could not be read
		if !f.IsDir && !f.IsSymlink {
			fields = append(fields, formatBytes(f.Size))
		}
		fields = append(fields, f.ModTime.Format("2006-01-02 15:04:05"))
	}
	if f.IsSymlink && f.LinkTarget != "" {
		fields = append(fields, "→ "+marks.path(safeText(f.LinkTarget)))
	}
	rest := ""
	if len(fields) > 0 {
		rest = statusSep + strings.Join(fields, statusSep)
	}
	if !f.IsParent {
		room := max(width-ansi.StringWidth(rest), minStatusName)
		name = marks.entry(f, truncateMiddle(name, room))
	}
	return name + rest
}

// fKeyCount is how many function keys the key bar can show: F1 to F12.
const fKeyCount = 12

// minKeyLabel is the fewest cells of its label a key keeps in the key bar.
const minKeyLabel = 3

// fKeyHint is a function key of the key bar and the action it runs, at cell x of the bar,
// width cells wide.
type fKeyHint struct {
	number string // "5" for F5
	action action
	x      int
	width  int
}

// keyBarHints are the keys the key bar shows, in the style of Midnight Commander: each
// function key bound to an action, with the cells it takes, the width shared out between
// them. On a terminal too narrow for every key, it keeps those of the actions listed first
// (Quit, Help, the palette); none when not even one fits. keyBarView draws them, and a click
// finds its key by them (see mouse.go).
func (m *model) keyBarHints() []fKeyHint {
	var hints []fKeyHint
	for n := 1; n <= fKeyCount; n++ {
		if a, ok := m.keymap[fmt.Sprintf("f%d", n)]; ok {
			hints = append(hints, fKeyHint{number: fmt.Sprint(n), action: a})
		}
	}
	minWidth := func(h fKeyHint) int { return len(h.number) + minKeyLabel }
	// The hints that fit, the first actions first.
	rank := func(h fKeyHint) int {
		return slices.IndexFunc(m.actions, func(a action) bool { return a.name == h.action.name })
	}
	byRank := slices.Clone(hints)
	slices.SortStableFunc(byRank, func(a, b fKeyHint) int { return rank(a) - rank(b) })
	room, keep := m.width, map[string]bool{}
	for _, h := range byRank {
		if w := minWidth(h); w <= room {
			room -= w
			keep[h.number] = true
		}
	}
	hints = slices.DeleteFunc(hints, func(h fKeyHint) bool { return !keep[h.number] })
	x := 0
	for i := range hints {
		hints[i].width = minWidth(hints[i]) + room/len(hints)
		if i < room%len(hints) {
			hints[i].width++ // The cells left over go to the first keys
		}
		hints[i].x = x
		x += hints[i].width
	}
	return hints
}

// keyBarView is the key bar (see keyBarHints): each key by its number and its action's
// title, dimmed while the action is disabled; "" when no key fits. The keys stand side by
// side with nothing between them, so in a window every title is a field of its own
// (bidi.go), whatever its letters: the number of the next key is then between two fields,
// and no right-to-left title can draw it, or its neighbour's letters, into its own cells.
func (m model) keyBarView() string {
	var bar strings.Builder
	for _, h := range m.keyBarHints() {
		labelWidth := h.width - len(h.number)
		label := m.styles.bidi.field(ansi.Truncate(safeText(h.action.title), labelWidth, "")) // A plugin's comes from the config
		label += strings.Repeat(" ", max(labelWidth-ansi.StringWidth(label), 0))
		key, labelStyle := m.styles.hintKey, m.styles.hintLabel
		if !h.action.available(&m) {
			key, labelStyle = m.styles.disabled, m.styles.disabled
		}
		bar.WriteString(key.Render(h.number) + labelStyle.Render(label))
	}
	return bar.String()
}
