package main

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
	return mm, nil
}

func (mm menuModal) paneView(m *model, width, height int) string {
	cursor := clampIndex(mm.cursor, len(mm.entries))
	room := max(width-m.styles.popup.GetHorizontalFrameSize(), 0)
	hints := wrapHints(room, "[Esc] Close")
	if len(mm.entries) > 0 {
		hints = wrapHints(room, "[Enter] Run", "[Esc] Close")
	}
	var s strings.Builder
	s.WriteString(ansi.Truncate("User menu", room, "…") + "\n")
	if mm.on != "" {
		s.WriteString(m.styles.secondary.Render(truncateMiddle("on "+safeText(mm.on), room)) + "\n")
	}
	s.WriteString("\n")
	// The rows left for entries: the box, the lines above them, a blank line and the hints.
	above := strings.Count(s.String(), "\n")
	rows := max(height-m.styles.popup.GetVerticalFrameSize()-above-1-len(hints), 1)
	top := max(cursor-rows+1, 0)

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
	keyWidth := 0
	for _, e := range mm.entries {
		keyWidth = max(keyWidth, ansi.StringWidth(safeText(e.Key)))
	}
	for i := top; i < min(top+rows, len(mm.entries)); i++ {
		e := mm.entries[i]
		k := safeText(e.Key)
		k += strings.Repeat(" ", keyWidth-ansi.StringWidth(k))
		title := safeText(e.Title)
		if keyWidth > 0 {
			title = ansi.Truncate(title, max(room-keyWidth-4, 0), "…")
		} else {
			title = ansi.Truncate(title, max(room-2, 0), "…")
		}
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
	}
	s.WriteString("\n" + strings.Join(hints, "\n"))
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.styles.popup.Render(s.String()))
}

func (menuModal) statusView(*model) string { return "" }
