package main

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// favoritesModal lists the favorites, the trash, then the mounted drives, in place of the
// active pane. Enter opens the entry under the cursor in the active pane; d asks to remove a
// favorite or to unmount a drive.
type favoritesModal struct {
	cursor int // Index into the favorites followed by the drives
}

func (f favoritesModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return f, nil
	}
	entries := favoriteEntries(m)
	f.cursor = clampIndex(f.cursor, len(entries)) // An unmount or a removal shortens the list
	if m.keyRuns(key, "favorites") {              // The key that opened it closes it
		return nil, nil
	}
	switch key.String() {
	case "esc", "q":
		return nil, nil
	case "up", "k":
		f.cursor--
	case "down", "j":
		f.cursor++
	case "home":
		f.cursor = 0
	case "end":
		f.cursor = len(entries) - 1
	case "enter":
		switch {
		case f.cursor == len(m.favorites):
			return nil, m.openTrash()
		case len(entries) > 0:
			return nil, m.activePane().loadDirectoryCmd(localFS{}, entries[f.cursor], "")
		}
	case "delete", "d":
		if len(entries) == 0 || f.cursor == len(m.favorites) {
			break // The trash is always there
		}
		path := entries[f.cursor]
		if f.cursor < len(m.favorites) {
			m.openModal(newConfirmModal(fmt.Sprintf("Remove '%s' from favorites?", path), func(m *model) tea.Cmd {
				return m.setFavorites(slices.DeleteFunc(slices.Clone(m.favorites), func(p string) bool { return p == path }))
			}))
		} else {
			m.openModal(newConfirmModal(fmt.Sprintf("Unmount '%s'?", path), func(*model) tea.Cmd {
				return unmountDriveCmd(path)
			}))
		}
	}
	f.cursor = clampIndex(f.cursor, len(entries))
	return f, nil
}

func (f favoritesModal) paneView(m *model, width, height int) string {
	cursor := clampIndex(f.cursor, len(favoriteEntries(m)))
	// The popup's content is as wide as the box leaves it: a longer path loses its start,
	// and the hint wraps.
	room := max(width-m.styles.popup.GetHorizontalFrameSize(), 0)
	var s strings.Builder
	s.WriteString("Favorites\n\n")
	item := func(i int, path string) {
		path = truncateStart(safeText(path), room-2) // A mount point can be named anything
		if i == cursor {
			s.WriteString(m.styles.cursor.Render("> " + path))
		} else {
			s.WriteString("  " + path)
		}
		s.WriteString("\n")
	}
	for i, fav := range m.favorites {
		item(i, fav)
	}
	item(len(m.favorites), trashRoot)
	if len(m.drives) > 0 {
		s.WriteString(m.styles.separator.Render(strings.Repeat("─", min(22, room))) + "\n")
		for i, drive := range m.drives {
			item(len(m.favorites)+1+i, drive)
		}
	}

	hints := []string{"[Enter] Go", "[Esc] Close"}
	switch {
	case cursor < len(m.favorites):
		hints = append(hints, "[Delete/d] Remove")
	case cursor > len(m.favorites):
		hints = append(hints, "[d] Unmount")
	}
	s.WriteString("\n" + strings.Join(wrapHints(room, hints...), "\n"))

	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.styles.popup.Render(s.String()))
}

// favoriteEntries are the entries of the favorites popup, in its order: the favorites, the
// trash (at index len(m.favorites), named trashRoot) and the drives.
func favoriteEntries(m *model) []string {
	return slices.Concat(m.favorites, []string{trashRoot}, m.drives)
}

// wrapHints puts hints on as few lines of width cells as they fit on, two spaces apart.
// A hint wider than a line wraps at its spaces, and only a word wider than a line by
// itself is broken; nothing is cut. A width under 1 counts as 1.
func wrapHints(width int, hints ...string) []string {
	width = max(width, 1)
	var lines []string
	line := ""
	for _, h := range hints {
		switch {
		case line == "" && ansi.StringWidth(h) <= width:
			line = h
		case line != "" && ansi.StringWidth(line)+2+ansi.StringWidth(h) <= width:
			line += "  " + h
		default:
			if line != "" {
				lines = append(lines, line)
			}
			parts := strings.Split(ansi.Wrap(h, width, ""), "\n")
			lines = append(lines, parts[:len(parts)-1]...)
			line = parts[len(parts)-1]
		}
	}
	return append(lines, line)
}

func (f favoritesModal) statusView(*model) string { return "" }
