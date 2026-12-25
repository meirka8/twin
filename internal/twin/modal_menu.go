package twin

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// menuModal is the user menu (F2), in place of the active pane: the [[menu]] entries that
// apply to the entry under the cursor or the selection (see menuApplies), as they were when
// it opened. Up and Down choose, Enter runs; an entry's key runs it at once. Esc or F2
// closes it.
type menuModal struct {
	entries []menuEntry // The entries that apply, in the config's order
	total   int         // How many entries the config has
	on      string      // What the commands act on: a name, "3 selected", or ""
	cursor  int
	top     int // The first entry shown; moved only to keep the cursor in view
}

// newMenuModal makes the menu for the active pane of m, as it is now.
func newMenuModal(m *model) menuModal {
	p := m.activePane()
	mm := menuModal{total: len(m.cfg.Menu)}
	for _, e := range m.cfg.Menu {
		if menuApplies(e, p) {
			mm.entries = append(mm.entries, e)
		}
	}
	if n := len(p.selectedFiles()); n > 0 {
		mm.on = fmt.Sprintf("%d selected", n)
	} else if f, ok := p.cursorFile(); ok && !f.IsParent {
		mm.on = f.Name
	}
	return mm
}

func (mm menuModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return mm, nil
	}
	n := len(mm.entries)
	if m.keyRuns(key, "user_menu") { // The key that opened it closes it
		return nil, nil
	}
	switch key.String() {
	case "esc":
		return nil, nil
	case "up":
		mm.cursor--
	case "down":
		mm.cursor++
	case "home":
		mm.cursor = 0
	case "end":
		mm.cursor = n - 1
	case "pgup":
		mm.cursor -= 10
	case "pgdown":
		mm.cursor += 10
	case "enter":
		if n == 0 {
			return nil, nil
		}
		return nil, m.runMenuEntry(mm.entries[clampIndex(mm.cursor, n)])
	default:
		if key.Text == "" {
			break
		}
		for _, e := range mm.entries {
			if e.Key != "" && e.Key == key.Text {
				return nil, m.runMenuEntry(e)
			}
		}
	}
	mm.cursor = clampIndex(mm.cursor, n)
	mm.top = keepInView(mm.top, mm.cursor, mm.listRows(m), len(mm.entries))
	return mm, nil
}

// hints are the hints under the list, wrapped to room cells.
func (mm menuModal) hints(room int) []string {
	if len(mm.entries) > 0 {
		return wrapHints(room, "[Enter] Run", "[Esc] Close")
	}
	return wrapHints(room, "[Esc] Close")
}

// listRows is how many entries the popup shows in the active pane's box.
func (mm menuModal) listRows(m *model) int {
	width, height := m.activePane().boxSize()
	return mm.rowsIn(m, width, height)
}

// rowsIn is how many entries the popup shows in a box of width×height cells: the rows the
// box leaves, less the lines above them (the title, what the menu is on, a blank line), a
// blank line and the hints.
func (mm menuModal) rowsIn(m *model, width, height int) int {
	above := 2
	if mm.on != "" {
		above++
	}
	hints := mm.hints(max(width-m.styles.popup.GetHorizontalFrameSize(), 0))
	return max(height-m.styles.popup.GetVerticalFrameSize()-above-1-len(hints), 1)
}

func (mm menuModal) paneView(m *model, width, height int) string {
	body, _ := mm.body(m, width, height)
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.styles.popup.Render(body))
}

// body is the text of the popup in a box of width×height cells, and for each of its lines
// the entry on it, -1 for a line of no entry. paneView draws it, and a click finds its
// entry by it (see click).
func (mm menuModal) body(m *model, width, height int) (string, []int) {
	cursor := clampIndex(mm.cursor, len(mm.entries))
	room := max(width-m.styles.popup.GetHorizontalFrameSize(), 0)
	hints := mm.hints(room)
	var s strings.Builder
	s.WriteString(ansi.Truncate("User menu", room, "…") + "\n")
	if mm.on != "" {
		// In a window the name after Twin's word is a text of its own (bidi.go).
		on := m.styles.bidi.inside(truncateMiddle("on "+safeText(mm.on), room), "on ", "", false, m.styles.bidi.name)
		s.WriteString(m.styles.secondary.Render(on) + "\n")
	}
	s.WriteString("\n")
	rows := mm.rowsIn(m, width, height)
	top := keepInView(mm.top, cursor, rows, len(mm.entries))

	switch {
	case mm.total == 0:
		s.WriteString(ansi.Truncate("No [[menu]] entries in the config", room, "…") + "\n")
	case len(mm.entries) == 0:
		none := fmt.Sprintf("None of the %d entries applies here", mm.total)
		if mm.total == 1 {
			none = "The one entry does not apply here"
		}
		s.WriteString(ansi.Truncate(none, room, "…") + "\n")
	}
	lines := make([]int, strings.Count(s.String(), "\n")+len(mm.entries)+1)
	for i := range lines {
		lines[i] = -1
	}
	keyWidth := 0
	for _, e := range mm.entries {
		keyWidth = max(keyWidth, ansi.StringWidth(safeText(e.Key)))
	}
	for i := top; i < min(top+rows, len(mm.entries)); i++ {
		e := mm.entries[i]
		k := safeText(e.Key)
		pad := strings.Repeat(" ", keyWidth-ansi.StringWidth(k))
		title := safeText(e.Title)
		if keyWidth > 0 {
			title = ansi.Truncate(title, max(room-keyWidth-4, 0), "…")
		} else {
			title = ansi.Truncate(title, max(room-2, 0), "…")
		}
		// The key and the title are the config's: in a window each is a text of its own, the
		// column's blanks outside (bidi.go).
		k, title = m.styles.bidi.text(k)+pad, m.styles.bidi.text(title)
		switch {
		case i == cursor && keyWidth > 0:
			s.WriteString(m.styles.cursor.Render("> " + k + "  " + title))
		case i == cursor:
			s.WriteString(m.styles.cursor.Render("> " + title))
		case keyWidth > 0:
			s.WriteString("  " + m.styles.hintKey.Render(k) + "  " + title)
		default:
			s.WriteString("  " + title)
		}
		s.WriteString("\n")
		lines[strings.Count(s.String(), "\n")-1] = i
	}
	s.WriteString("\n" + strings.Join(hints, "\n"))
	return s.String(), lines
}

// entryAt is the entry at cell (x, y) of the box, -1 for none.
func (mm menuModal) entryAt(m *model, x, y int) int {
	width, height := m.activePane().boxSize()
	body, rows := mm.body(m, width, height)
	if line := popupLine(m.styles.popup, body, width, height, x, y); line >= 0 && line < len(rows) {
		return rows[line]
	}
	return -1
}

// pick puts the cursor on entry i; a double click runs it, as Enter does. An entry that
// asks first opens its question over the menu's place: the question takes no click (see
// TestMenuDoubleClickNeverAnswers).
func (mm menuModal) pick(m *model, i int, double bool) (modal, tea.Cmd) {
	mm.cursor = i
	mm.top = keepInView(mm.top, mm.cursor, mm.listRows(m), len(mm.entries))
	if double {
		return mm.update(m, enterKey)
	}
	return mm, nil
}

// scroll moves the cursor by step entries.
func (mm menuModal) scroll(m *model, step int) modal {
	mm.cursor = clampIndex(mm.cursor+step, len(mm.entries))
	mm.top = keepInView(mm.top, mm.cursor, mm.listRows(m), len(mm.entries))
	return mm
}

func (menuModal) statusView(*model) string { return "" }

// entryKey is entry i's title and command.
func (mm menuModal) entryKey(_ *model, i int) string {
	if i >= 0 && i < len(mm.entries) {
		return mm.entries[i].Title + "\x00" + mm.entries[i].Command
	}
	return ""
}
