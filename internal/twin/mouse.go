package twin

import (
	"fmt"
	"math"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// The mouse ([view] mouse, on by default). View asks the terminal for clicks, the wheel and
// drags (cell motion) while it is on; off, the terminal keeps the mouse to select text.
//
// hitTest says what is under a cell, from the same numbers View draws by: the panes' boxes
// (pane.boxSize), the bars below them (bars), the header's spans (borderText.placement) and
// the key bar's keys (keyBarHints). It is pure; updateMouse acts on what it finds:
//
//   - A click on an entry makes its pane the active one and puts the cursor on it, ending
//     the quick search and a Shift range as a key would. Ctrl+click or a right click selects
//     or deselects the entry (Insert, without moving on); Shift+click selects the entries
//     from the cursor to it. A double click is Enter on it.
//   - A click on a tab's number shows the tab, on a folder of the path goes there (not in
//     the trash or search results, a nestedSource: their path is no chain of folders), on the
//     order mark sorts by the same key again (the other way round), on a key of the key bar
//     runs its action if it is enabled, on the job strip opens the jobs panel, on the quick
//     view or info panel gives it the keyboard (as Tab). Anywhere else in a pane, the pane
//     becomes the active one.
//   - The wheel scrolls the pane under the pointer by wheelStep rows (a column in Brief
//     mode), the cursor kept in view, or the panel.
//
// While a dialog is open, the mouse only reaches the one on top, and only inside its box
// and if it opts in: a clicker for clicks, a scroller for the wheel. A click outside it
// does nothing. Questions never opt in, so no click ever answers one: a keyGuard is about
// keys, and no mouse event gets past a dialog to the panes below it.

// mouseOn reports whether Twin takes the mouse: [view] mouse, true when not set.
func (v viewConfig) mouseOn() bool { return v.Mouse == nil || *v.Mouse }

// wheelStep is how many rows a notch of the wheel scrolls.
const wheelStep = 3

// doubleClick is the longest time between two clicks of a double click.
const doubleClick = 400 * time.Millisecond

// A clicker is a dialog with a list that takes clicks inside its box: entryAt is the entry
// at cell (x, y) of the box (-1 for none), and pick takes a click on entry i, double for
// the second click of a double click on the same entry; it returns the dialog's new state,
// or nil to close it. A list that scrolls keeps its first row in its state (keepInView), so
// that a click never moves the entries under the pointer before the second one.
type clicker interface {
	entryAt(m *model, x, y int) int
	// entryKey names entry i, so that a double click finds the same entry after the list
	// changed under it (a directory pushed on the history, a config read again); "" for none.
	entryKey(m *model, i int) string
	pick(m *model, i int, double bool) (modal, tea.Cmd)
}

// keepInView is the first row shown of a list of n entries in rows rows, that was top:
// moved only as far as it takes to show the row cursor, and back as far as the rows can
// show more of the list (a taller box).
func keepInView(top, cursor, rows, n int) int {
	return max(min(max(top, cursor-rows+1), cursor, n-rows), 0)
}

// A scroller is a dialog whose list the wheel scrolls: step rows, up when negative.
type scroller interface {
	scroll(m *model, step int) modal
}

// enterKey is the Enter key, which a double click presses.
var enterKey = tea.KeyPressMsg{Code: tea.KeyEnter}

// headerPart is what a span of a pane's header is to a click.
type headerPart int8

const (
	headerNone headerPart = iota
	headerPath            // The breadcrumb: a click goes to the folder clicked
	headerTab             // A tab of the strip: a click shows it
	headerSort            // The order mark: a click sorts by its key again
)

// hitKind is what a cell of the screen is part of.
type hitKind int8

const (
	hitNone   hitKind = iota
	hitRow            // An entry of a pane: side, index
	hitPane           // Anywhere else inside a pane's box: side
	hitHeader         // A part of a pane's header: side, part, tab or levels
	hitPanel          // The quick view or info panel
	hitStrip          // A line of the job strip: index
	hitStatus         // The status bar
	hitKey            // A key of the key bar: index into keyBarHints
)

// hit is what hitTest finds under a cell.
type hit struct {
	kind   hitKind
	side   int        // Of a pane: sideLeft or sideRight
	index  int        // The entry of a row, the line of the strip, the key of the key bar
	part   headerPart // Of a header
	tab    int        // Of headerTab
	levels int        // Of headerPath: how many folders up from the pane's
}

// paneLeft is the column of the pane's box on side s.
func (m *model) paneLeft(s int) int {
	if s == sideRight {
		w, _ := m.leftPane.boxSize()
		return w
	}
	return 0
}

// hitTest is what cell (x, y) of the screen shows, as View draws it (see the top of the
// file). Dialogs are not its business: updateMouse looks at them first.
func (m *model) hitTest(x, y int) hit {
	if x < 0 || y < 0 || x >= m.width || y >= m.height {
		return hit{}
	}
	leftW, boxH := m.leftPane.boxSize()
	rightW, _ := m.rightPane.boxSize()
	if y < boxH {
		side := sideLeft
		if x >= leftW {
			side = sideRight
		}
		bx := x - m.paneLeft(side)
		if side == sideRight && bx >= rightW {
			return hit{}
		}
		if m.panelOn() && m.sidePane(side) == m.inactivePane() {
			return hit{kind: hitPanel, side: side}
		}
		return m.paneHit(side, bx, y)
	}
	y -= boxH
	b := m.bars()
	if y < b.strip {
		return hit{kind: hitStrip, index: y}
	}
	y -= b.strip
	if b.status {
		if y == 0 {
			return hit{kind: hitStatus}
		}
		y--
	}
	if y < b.keys {
		for i, h := range m.keyBarHints() {
			if x >= h.x && x < h.x+h.width {
				return hit{kind: hitKey, index: i}
			}
		}
	}
	return hit{}
}

// paneHit is what cell (x, y) of the box of the pane on side s shows.
func (m *model) paneHit(s, x, y int) hit {
	p := m.sidePane(s)
	width, height := p.boxSize()
	in := hit{kind: hitPane, side: s}
	switch y {
	case 0:
		return m.headerHit(s, x)
	case height - 1:
		return in // The footer
	}
	x, y = x-1, y-1 // Inside the border
	if x < 0 || x >= width-paneBorder {
		return in
	}
	if p.filterShown() {
		y-- // Below the filter line
	}
	if i := p.entryAt(x, y); i >= 0 {
		return hit{kind: hitRow, side: s, index: i}
	}
	return in
}

// entryAt is the index of the entry the pane shows at cell (x, y) of its rows, -1 for
// none: by rows in Full mode, and by columns of rows in Brief mode (see briefRow).
func (p pane) entryAt(x, y int) int {
	rows := p.listRows()
	if x < 0 || y < 0 || y >= rows {
		return -1
	}
	i := p.viewportY + y
	if p.mode == listingBrief {
		col := min(x/(p.briefCellWidth()+1), p.briefColumns()-1) // The line between goes with the column on its left
		i += col * rows
	}
	if i >= len(p.files) {
		return -1
	}
	return i
}

// headerHit is what cell x of the header of the pane on side s shows.
func (m *model) headerHit(s, x int) hit {
	p := m.sidePane(s)
	width, _ := p.boxSize()
	l := m.listing()
	l.tabs = m.tabStrip(s)
	in := hit{kind: hitPane, side: s}
	sp, offset, ok := p.header(&m.styles, l, max(width-2, 0)).spanAt(width, x)
	if !ok {
		return in
	}
	switch sp.part {
	case headerTab:
		return hit{kind: hitHeader, side: s, part: headerTab, tab: sp.tab}
	case headerSort:
		return hit{kind: hitHeader, side: s, part: headerSort}
	case headerPath:
		// The folder clicked is as many folders up as there are "/" from the cell on: a
		// "/" goes with the folder before it, and the first one of an absolute path is
		// the root. The path's shortened start counts all the same.
		rest := sp.text[len(ansi.Cut(sp.text, 0, offset)):]
		if strings.TrimSpace(rest) == "" {
			return in // The space between the path and the branch
		}
		return hit{kind: hitHeader, side: s, part: headerPath, levels: strings.Count(rest, "/")}
	}
	return in
}

// clickMemo is the last click, to tell a double click: the second click must come soon, on
// the same cell, with the same button, with the same dialogs open, and find there what the
// first one did (target), so that a list that moved or a pane read again in between never
// turns it into Enter on another entry. A key press forgets it. A press that the window's
// host says became a drag attempt (tried; Session.DragTried, drag.go) is no first click of a
// double click that acts: the click after it is a click of its own, the first of the next
// double click. Where a second click is ignored, it is ignored after such a press too.
type clickMemo struct {
	at     time.Time
	x, y   int
	button tea.MouseButton
	mod    tea.KeyMod // Ctrl, Shift: a Ctrl+click then a click are two clicks
	modals int        // How many dialogs were open
	target string     // What was under the pointer; see clickTarget
	press  pressMemo  // The entry pressed, for a drag from it (drag.go)
	tried  bool       // A drag was tried from this press: a click after it is not its double click
}

// clickTarget names what a click at ev would act on, for clickMemo: the entry of the
// dialog on top's list, or the file of a pane's row, or the part of the screen.
func (m *model) clickTarget(ev tea.Mouse) string {
	if len(m.modals) > 0 {
		c, ok := m.modals[len(m.modals)-1].(clicker)
		bx, by, inside := m.inModal(ev.X, ev.Y)
		if !ok || !inside {
			return ""
		}
		i := c.entryAt(m, bx, by)
		return fmt.Sprintf("entry %d %q", i, c.entryKey(m, i))
	}
	h := m.hitTest(ev.X, ev.Y)
	if h.kind == hitRow {
		f := m.sidePane(h.side).files[h.index]
		return fmt.Sprintf("row %d %d %q %v", h.side, m.sidePane(h.side).id, f.Path, f.ID)
	}
	return fmt.Sprintf("%+v", h)
}

// updateMouse handles a mouse message (see the top of the file).
func (m model) updateMouse(msg tea.MouseMsg) (model, tea.Cmd) {
	if !m.cfg.View.mouseOn() {
		return m, nil
	}
	ev := msg.Mouse()
	switch msg.(type) {
	case tea.MouseClickMsg:
		now := m.keyClock()
		last := m.lastClick
		memo := clickMemo{at: now, x: ev.X, y: ev.Y, button: ev.Button, mod: ev.Mod, modals: len(m.modals), target: m.clickTarget(ev), press: m.pressAt(ev.X, ev.Y)}
		double := !last.at.IsZero() && ev.Button == last.button && ev.Mod == last.mod && ev.X == last.x && ev.Y == last.y &&
			memo.modals == last.modals && memo.target == last.target && now.Sub(last.at) <= doubleClick
		tried := double && last.tried // The second click on a press that was dragged from
		m.lastClick = memo
		if double && !tried {
			m.lastClick = clickMemo{} // A third click starts again
		}
		if len(m.modals) > 0 {
			cmd := m.modalClick(ev, double && !tried)
			return m, cmd
		}
		return m.click(ev, double, tried)
	case tea.MouseWheelMsg:
		step := 0
		switch ev.Button {
		case tea.MouseWheelUp:
			step = -wheelStep
		case tea.MouseWheelDown:
			step = wheelStep
		default:
			return m, nil
		}
		if len(m.modals) > 0 {
			m.modalWheel(ev, step)
			return m, nil
		}
		m.wheel(ev, step)
	}
	return m, nil // A release or a drag: nothing to do
}

// modalBox is the box the dialog on top draws in, as panesView places it: both panes' for
// a wideModal, the active pane's otherwise; ok is false for a dialog with only a line in the
// status bar.
func (m *model) modalBox() (x, y, width, height int, ok bool) {
	top := m.modals[len(m.modals)-1]
	width, height = m.activePane().boxSize()
	x = m.paneLeft(m.activeSide())
	if _, wide := top.(wideModal); wide {
		lw, _ := m.leftPane.boxSize()
		rw, _ := m.rightPane.boxSize()
		x, width = 0, lw+rw
	}
	return x, 0, width, height, top.paneView(m, width, height) != ""
}

// inModal is where cell (x, y) of the screen is in the box of the dialog on top; ok is
// false outside it.
func (m *model) inModal(x, y int) (bx, by int, ok bool) {
	left, top, width, height, ok := m.modalBox()
	bx, by = x-left, y-top
	return bx, by, ok && bx >= 0 && by >= 0 && bx < width && by < height && x < m.width && y < m.height
}

// modalClick hands a click inside the dialog on top to it, if it takes clicks.
func (m *model) modalClick(ev tea.Mouse, double bool) tea.Cmd {
	i := len(m.modals) - 1
	c, ok := m.modals[i].(clicker)
	if !ok || ev.Button != tea.MouseLeft {
		return nil
	}
	bx, by, inside := m.inModal(ev.X, ev.Y)
	if !inside {
		return nil
	}
	e := c.entryAt(m, bx, by)
	if e < 0 {
		return nil
	}
	next, cmd := c.pick(m, e, double)
	m.setModal(i, next)
	return cmd
}

// modalWheel scrolls the dialog on top, if it scrolls and the pointer is inside it.
func (m *model) modalWheel(ev tea.Mouse, step int) {
	i := len(m.modals) - 1
	s, ok := m.modals[i].(scroller)
	if _, _, inside := m.inModal(ev.X, ev.Y); !ok || !inside {
		return
	}
	m.setModal(i, s.scroll(m, step))
}

// activate makes the pane on side s the active one, with the keyboard; the quick search and
// a range of the pane it leaves end, as the action that switches panes ends them.
func (m *model) activate(s int) {
	if m.activeSide() != s {
		m.activePane().endTyping()
		m.leftPane.active, m.rightPane.active = s == sideLeft, s == sideRight
	}
	m.panel.focused = false
}

// click handles a click with no dialog open. A double click is Enter on an entry; on
// anything else, it is ignored rather than taken for a second click, so a key of the key
// bar clicked twice in a row does not run twice. tried is a double click whose first press
// was a drag attempt (clickMemo): ignored like any other off an entry, and on an entry a
// click of its own, never Enter.
func (m model) click(ev tea.Mouse, double, tried bool) (model, tea.Cmd) {
	h := m.hitTest(ev.X, ev.Y)
	if double && h.kind != hitRow {
		m.lastClick = clickMemo{} // After a drag attempt too: a third click starts again
		return m, nil
	}
	double = double && !tried
	left, right := ev.Button == tea.MouseLeft, ev.Button == tea.MouseRight
	if !left && (!right || h.kind != hitRow) { // The right button only selects
		return m, nil
	}
	switch h.kind {
	case hitRow:
		m.activate(h.side)
		p := m.activePane()
		if double && left && ev.Mod == 0 {
			p.cursor = h.index
			p.followCursor()
			return m.updateKey(enterKey) // Through the actions and the pane, as the key goes
		}
		m.clickRow(p, h.index, ev.Mod, right)
	case hitPane:
		m.activate(h.side)
	case hitHeader:
		m.activate(h.side)
		cmd := m.headerClick(h)
		return m, cmd
	case hitPanel:
		m.panel.focused = true // As Tab gives it the keyboard
	case hitStrip:
		if a, ok := m.actionNamed("jobs"); ok {
			cmd := a.do(&m)
			return m, cmd
		}
	case hitKey:
		hints := m.keyBarHints()
		cmd := hints[h.index].action.do(&m) // Nothing while it is disabled
		return m, cmd
	}
	return m, nil
}

// clickRow is a click on entry i of p, the active pane: the cursor goes there, and Ctrl or
// a right click selects or deselects it, Shift selects the entries from the cursor to it.
func (m *model) clickRow(p *pane, i int, mod tea.KeyMod, right bool) {
	p.endTyping()
	before, _ := p.cursorFile()
	switch {
	case right || mod.Contains(tea.ModCtrl):
		p.cursor = i
		p.toggleSelection()
		p.cursor = i // The click chose the entry: the cursor stays on it
	case mod.Contains(tea.ModShift):
		from, to := min(p.cursor, i), max(p.cursor, i)
		paths := make(map[string]bool, to-from+1)
		for _, f := range p.files[from : to+1] {
			paths[f.Path] = true
		}
		p.mark(true, func(f file) bool { return paths[f.Path] })
		p.selectionLost = false
		p.cursor = i
	default:
		p.cursor = i
	}
	if after, _ := p.cursorFile(); after.Path != before.Path {
		p.selectionLost = false // The user chose the entry under the cursor, as a key does
	}
	p.followCursor()
}

// headerClick is a click on a part of the active pane's header.
func (m *model) headerClick(h hit) tea.Cmd {
	p := m.activePane()
	switch h.part {
	case headerTab:
		return m.showTab(h.side, h.tab, true)
	case headerSort:
		if a, ok := m.actionNamed("sort_" + sortKeyNames[p.sort.key]); ok {
			return a.do(m) // Again by the same key: the other way round
		}
	case headerPath:
		if _, nested := p.source.(nestedSource); nested {
			// The trash or search results: their path is not a chain of folders to go
			// up (the results' one directory reads "folder: find …"), and their top is
			// left by Esc or "..", never by a click that could miss it.
			return nil
		}
		dir, child := p.path, ""
		for range h.levels {
			parent, ok := p.source.Parent(dir)
			if !ok {
				return nil
			}
			dir, child = parent, dir
		}
		if h.levels == 0 {
			return nil // The folder shown
		}
		p.endTyping()
		return p.loadDirectoryCmd(p.source, dir, child) // The cursor on the folder it came up from
	}
	return nil
}

// actionNamed is m's action called name.
func (m *model) actionNamed(name string) (action, bool) {
	for _, a := range m.actions {
		if a.name == name {
			return a, true
		}
	}
	return action{}, false
}

// wheel scrolls what is under the pointer, with no dialog open: a pane or the panel.
func (m *model) wheel(ev tea.Mouse, step int) {
	h := m.hitTest(ev.X, ev.Y)
	switch h.kind {
	case hitRow, hitPane, hitHeader:
		m.sidePane(h.side).scroll(step)
	case hitPanel:
		m.scrollPanel(step)
	}
}

// scroll moves the pane's listing by step rows, or by a column in Brief mode, as far as it
// goes, and takes the cursor along to keep it in view. That ends the quick search and a
// range, as a move of the cursor does.
func (p *pane) scroll(step int) {
	rows := max(p.listRows(), 1)
	n := len(p.files)
	if n == 0 {
		return
	}
	before, _ := p.cursorFile()
	shown := rows
	if p.mode == listingBrief {
		cols := p.briefColumns()
		shown = rows * cols
		top := p.viewportY/rows + sign(step)
		lastTop := max((n+rows-1)/rows-cols, 0) // In columns
		p.viewportY = min(max(top, 0), lastTop) * rows
	} else {
		p.viewportY = min(max(p.viewportY+step, 0), max(n-rows, 0))
	}
	p.cursor = min(max(p.cursor, p.viewportY), min(p.viewportY+shown, n)-1)
	if after, _ := p.cursorFile(); after.Path != before.Path {
		p.endTyping()
		p.selectionLost = false
	}
}

// sign is -1, 0 or 1, as n is negative, zero or positive.
func sign(n int) int {
	switch {
	case n < 0:
		return -1
	case n > 0:
		return 1
	}
	return 0
}

// scrollPanel scrolls the quick view or info panel by step lines, as far as it goes.
func (m *model) scrollPanel(step int) {
	pn := &m.panel
	maxScroll := max(len(m.panelLines(m.panelTextWidth()))-m.inactivePane().height, 0)
	pn.scrollY = max(min(pn.scrollY+step, maxScroll), 0)
}

// popupLine is the line of body that cell (x, y) of a box of width×height cells is on, body
// drawn in a popup of style st that lipgloss.Place centres in the box (see favoritesModal);
// -1 outside the popup's frame.
func popupLine(st lipgloss.Style, body string, width, height, x, y int) int {
	popup := st.Render(body)
	pw, ph := lipgloss.Size(popup)
	left, top := centred(width, pw), centred(height, ph)
	x, y = x-left, y-top
	line := y - st.GetBorderTopSize() - st.GetPaddingTop()
	inner := ph - st.GetVerticalFrameSize()
	if x < st.GetBorderLeftSize() || x >= pw-st.GetBorderRightSize() || line < 0 || line >= inner {
		return -1
	}
	return line
}

// centred is where lipgloss.Place puts something size cells long in the middle of space
// cells: the odd cell of the gap after it, and at the start when it does not fit.
func centred(space, size int) int {
	gap := space - size
	if gap <= 0 {
		return 0
	}
	return gap - int(math.Round(float64(gap)*0.5))
}

// The dialogs the mouse reaches. A question (confirmModal, asyncConfirm, the conflict
// dialog) is never one: see TestMouseNeverAnswersAQuestion.
var (
	_ clicker  = favoritesModal{}
	_ clicker  = historyModal{}
	_ clicker  = paletteModal{}
	_ scroller = favoritesModal{}
	_ scroller = historyModal{}
	_ scroller = paletteModal{}
	_ scroller = jobsModal{}
	_ scroller = syncModal{}
	_ clicker  = menuModal{}
	_ scroller = menuModal{}
	_ clicker  = cmdHistoryModal{}
	_ scroller = cmdHistoryModal{}
)
