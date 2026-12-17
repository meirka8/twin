package main

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// historyModal lists the active pane's history (see dirHistory), newest first, in place of
// the pane. Enter goes to the entry under the cursor as Back and Forward do: the history
// stays as it is, and the pane is on that entry of it.
type historyModal struct {
	cursor int // Row in the list, 0 for the newest entry
}

// historyRow is the index into the history of row i of the list, newest first.
func historyRow(h dirHistory, i int) int { return len(h.entries) - 1 - i }

func (hm historyModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return hm, nil
	}
	p := m.activePane()
	n := len(p.history.entries)
	if m.keyRuns(key, "history") { // The key that opened it closes it
		return nil, nil
	}
	switch key.String() {
	case "esc", "q":
		return nil, nil
	case "up", "k":
		hm.cursor--
	case "down", "j":
		hm.cursor++
	case "home":
		hm.cursor = 0
	case "end":
		hm.cursor = n - 1
	case "pgup":
		hm.cursor -= 10
	case "pgdown":
		hm.cursor += 10
	case "enter":
		if n == 0 {
			return nil, nil
		}
		return nil, p.historyCmd([]int{historyRow(p.history, clampIndex(hm.cursor, n))})
	}
	hm.cursor = clampIndex(hm.cursor, n)
	return hm, nil
}

func (hm historyModal) paneView(m *model, width, height int) string {
	h := m.activePane().history
	cursor := clampIndex(hm.cursor, len(h.entries))
	room := max(width-m.styles.popup.GetHorizontalFrameSize(), 0)
	hints := wrapHints(room, "[Enter] Go", "[Esc] Close")
	// The rows left for entries: the box, the title and a blank line above them, a blank
	// line and the hints below.
	rows := max(height-m.styles.popup.GetVerticalFrameSize()-3-len(hints), 1)
	top := max(cursor-rows+1, 0)

	var s strings.Builder
	s.WriteString("History\n\n")
	if len(h.entries) == 0 {
		s.WriteString("  (none yet)\n")
	}
	for i := top; i < min(top+rows, len(h.entries)); i++ {
		path := safeText(h.entries[historyRow(h, i)].path)
		if historyRow(h, i) == h.pos {
			path += " •" // Where the pane is, or was last on the local filesystem
		}
		path = truncateStart(path, room-2)
		if i == cursor {
			s.WriteString(m.styles.cursor.Render("> " + path))
		} else {
			s.WriteString("  " + path)
		}
		s.WriteString("\n")
	}
	s.WriteString("\n" + strings.Join(hints, "\n"))
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.styles.popup.Render(s.String()))
}

func (historyModal) statusView(*model) string { return "" }
