package twin

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// historyModal lists the active pane's history (see dirHistory), newest first, in place of
// the pane. Enter goes to the entry under the cursor as Back and Forward do: the history
// stays as it is, and the pane is on that entry of it.
type historyModal struct {
	cursor int // Row in the list, 0 for the newest entry
	top    int // The first row shown; moved only to keep the cursor in view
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
	hm.top = keepInView(hm.top, hm.cursor, hm.listRows(m), len(m.activePane().history.entries))
	return hm, nil
}

// listRows is how many rows of the list the popup shows, in the active pane's box: the
// box, the title and a blank line above them, a blank line and the hints below.
func (hm historyModal) listRows(m *model) int {
	width, height := m.activePane().boxSize()
	hints := wrapHints(max(width-m.styles.popup.GetHorizontalFrameSize(), 0), "[Enter] Go", "[Esc] Close")
	return max(height-m.styles.popup.GetVerticalFrameSize()-3-len(hints), 1)
}

func (hm historyModal) paneView(m *model, width, height int) string {
	body, _ := hm.body(m, width, height)
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.styles.popup.Render(body))
}

// body is the text of the popup in a box of width×height cells, and for each of its lines
// the row of the list on it, -1 for a line of no row. paneView draws it, and a click finds
// its row by it (see click).
func (hm historyModal) body(m *model, width, height int) (string, []int) {
	h := m.activePane().history
	cursor := clampIndex(hm.cursor, len(h.entries))
	room := max(width-m.styles.popup.GetHorizontalFrameSize(), 0)
	hints := wrapHints(room, "[Enter] Go", "[Esc] Close")
	// The rows left for entries: the box, the title and a blank line above them, a blank
	// line and the hints below.
	rows := max(height-m.styles.popup.GetVerticalFrameSize()-3-len(hints), 1)
	top := keepInView(hm.top, cursor, rows, len(h.entries))

	var s strings.Builder
	s.WriteString("History\n\n")
	lines := []int{-1, -1}
	if len(h.entries) == 0 {
		s.WriteString("  (none yet)\n")
	}
	for i := top; i < min(top+rows, len(h.entries)); i++ {
		path, here := safeText(h.entries[historyRow(h, i)].path), ""
		if historyRow(h, i) == h.pos {
			here = " •" // Where the pane is, or was last on the local filesystem
		}
		// In a window the path is marked a folder at a time (bidi.go), Twin's dot outside.
		path = truncateStart(path+here, room-2)
		if rest, whole := strings.CutSuffix(path, here); whole {
			path = m.styles.bidi.path(rest) + here
		}
		if i == cursor {
			s.WriteString(m.styles.cursor.Render("> " + path))
		} else {
			s.WriteString("  " + path)
		}
		s.WriteString("\n")
		lines = append(lines, i)
	}
	s.WriteString("\n" + strings.Join(hints, "\n"))
	return s.String(), lines
}

// entryAt is the row at cell (x, y) of the box, -1 for none.
func (hm historyModal) entryAt(m *model, x, y int) int {
	width, height := m.activePane().boxSize()
	body, rows := hm.body(m, width, height)
	if line := popupLine(m.styles.popup, body, width, height, x, y); line >= 0 && line < len(rows) {
		return rows[line]
	}
	return -1
}

// pick puts the cursor on row i; a double click goes there, as Enter does.
func (hm historyModal) pick(m *model, i int, double bool) (modal, tea.Cmd) {
	hm.cursor = i
	hm.top = keepInView(hm.top, hm.cursor, hm.listRows(m), len(m.activePane().history.entries))
	if double {
		return hm.update(m, enterKey)
	}
	return hm, nil
}

// scroll moves the cursor by step rows.
func (hm historyModal) scroll(m *model, step int) modal {
	hm.cursor = clampIndex(hm.cursor+step, len(m.activePane().history.entries))
	hm.top = keepInView(hm.top, hm.cursor, hm.listRows(m), len(m.activePane().history.entries))
	return hm
}

func (historyModal) statusView(*model) string { return "" }

// entryKey is row i's place in the history, from the oldest, and its path.
func (hm historyModal) entryKey(m *model, i int) string {
	h := m.activePane().history
	if j := historyRow(h, i); i >= 0 && j >= 0 && j < len(h.entries) {
		return fmt.Sprintf("%d %s", j, h.entries[j].path)
	}
	return ""
}
