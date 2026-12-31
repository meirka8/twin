package twin

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// cmdHistoryModal lists the command line's history, newest first, in place of the active
// pane: the way through the history on a terminal that sends no Ctrl+Up. Enter opens the
// command line with the line under the cursor, to edit or run; nothing runs from the list.
// The lines are a snapshot taken when it opens, so a save meanwhile never moves them.
type cmdHistoryModal struct {
	lines  []string // Newest first
	cursor int
	top    int
}

// openCmdHistory opens the history list.
func (m *model) openCmdHistory() tea.Cmd {
	entries := m.cmdHistory.entries()
	lines := make([]string, len(entries))
	for i, line := range entries {
		lines[len(entries)-1-i] = line
	}
	m.openModal(cmdHistoryModal{lines: lines})
	return nil
}

// cmdHistoryHints are the list's key hints.
var cmdHistoryHints = []string{"[Enter] Edit", "[Esc] Close"}

func (hm cmdHistoryModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return hm, nil
	}
	n := len(hm.lines)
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
		// In the list's place, with the draft kept as the line being typed (Ctrl+Down).
		hist := slices.Clone(hm.lines)
		slices.Reverse(hist) // Oldest first, as Ctrl+Up goes through it
		return cmdlineFromHistory(m, hist, len(hist)-1-clampIndex(hm.cursor, n)), nil
	}
	hm.cursor = clampIndex(hm.cursor, n)
	hm.top = keepInView(hm.top, hm.cursor, hm.listRows(m), n)
	return hm, nil
}

// listRows is how many rows of the list the popup shows in the active pane's box.
func (hm cmdHistoryModal) listRows(m *model) int {
	width, height := m.activePane().boxSize()
	_, rows := hm.room(m, width, height)
	return rows
}

// room is the width of the popup's text and the rows it has for lines, in a box of
// width×height: the box, the title and a blank line above them, a blank line and the hints
// below.
func (hm cmdHistoryModal) room(m *model, width, height int) (int, int) {
	room := max(width-m.styles.popup.GetHorizontalFrameSize(), 0)
	hints := wrapHints(room, cmdHistoryHints...)
	return room, max(height-m.styles.popup.GetVerticalFrameSize()-3-len(hints), 1)
}

func (hm cmdHistoryModal) paneView(m *model, width, height int) string {
	body, _ := hm.body(m, width, height)
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.styles.popup.Render(body))
}

// body is the popup's text and, for each of its lines, the row of the list on it (-1 for
// none).
func (hm cmdHistoryModal) body(m *model, width, height int) (string, []int) {
	room, rows := hm.room(m, width, height)
	cursor := clampIndex(hm.cursor, len(hm.lines))
	top := keepInView(hm.top, cursor, rows, len(hm.lines))

	var s strings.Builder
	s.WriteString("Command History\n\n")
	lines := []int{-1, -1}
	if len(hm.lines) == 0 {
		s.WriteString("  (none yet)\n")
		lines = append(lines, -1)
	}
	for i := top; i < min(top+rows, len(hm.lines)); i++ {
		text := m.styles.bidi.shell(ansi.Truncate(safeText(hm.lines[i]), max(room-2, 0), "…"))
		if i == cursor {
			s.WriteString(m.styles.cursor.Render("> " + text))
		} else {
			s.WriteString("  " + text)
		}
		s.WriteString("\n")
		lines = append(lines, i)
	}
	s.WriteString("\n" + strings.Join(wrapHints(room, cmdHistoryHints...), "\n"))
	return s.String(), lines
}

// entryAt is the row at cell (x, y) of the box, -1 for none.
func (hm cmdHistoryModal) entryAt(m *model, x, y int) int {
	width, height := m.activePane().boxSize()
	body, rows := hm.body(m, width, height)
	if line := popupLine(m.styles.popup, body, width, height, x, y); line >= 0 && line < len(rows) {
		return rows[line]
	}
	return -1
}

// entryKey is row i and its line.
func (hm cmdHistoryModal) entryKey(_ *model, i int) string {
	if i >= 0 && i < len(hm.lines) {
		return fmt.Sprintf("%d %s", i, hm.lines[i])
	}
	return ""
}

// pick puts the cursor on row i; a double click takes it, as Enter does.
func (hm cmdHistoryModal) pick(m *model, i int, double bool) (modal, tea.Cmd) {
	hm.cursor = i
	hm.top = keepInView(hm.top, hm.cursor, hm.listRows(m), len(hm.lines))
	if double {
		return hm.update(m, enterKey)
	}
	return hm, nil
}

// scroll moves the cursor by step rows.
func (hm cmdHistoryModal) scroll(m *model, step int) modal {
	hm.cursor = clampIndex(hm.cursor+step, len(hm.lines))
	hm.top = keepInView(hm.top, hm.cursor, hm.listRows(m), len(hm.lines))
	return hm
}

func (cmdHistoryModal) statusView(*model) string { return "" }
