package twin

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// favoritesModal lists the favorites, the trash, the mounted drives, then the directories
// visited most that are not favorites (Recent, see recentDirs), in place of the active pane.
// Enter opens the entry under the cursor in the active pane; d asks to remove a favorite or
// to unmount a drive, and takes a recent directory out of Recent.
type favoritesModal struct {
	cursor int // Index into favoriteEntries
	// recent is the Recent section, ranked once when the popup opens, so that a save that
	// comes meanwhile never moves an entry between the moment it is drawn and Enter or d.
	recent []string
}

func (f favoritesModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return f, nil
	}
	entries := f.entries(m)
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
		if f.cursor >= recentStart(m) {
			f.recent = slices.DeleteFunc(slices.Clone(f.recent), func(dir string) bool { return dir == path })
			return f, m.forget(path)
		}
		if f.cursor < len(m.favorites) {
			m.openModal(newConfirmModal(fmt.Sprintf("Remove '%s' from favorites?", path), func(m *model) tea.Cmd {
				return m.setFavorites(slices.DeleteFunc(slices.Clone(m.favorites), func(p string) bool { return p == path }))
			}))
		} else {
			m.openModal(newConfirmModal(fmt.Sprintf("Unmount '%s'?", path), func(m *model) tea.Cmd {
				return unmountDriveCmd(path, m.jobs)
			}))
		}
	}
	f.cursor = clampIndex(f.cursor, len(entries))
	return f, nil
}

func (f favoritesModal) paneView(m *model, width, height int) string {
	body, _ := f.body(m, width)
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.styles.popup.Render(body))
}

// body is the text of the popup in a box width cells wide, and for each of its lines the
// index of the entry on it (see entries), -1 for a line of no entry. paneView draws it, and
// a click finds its entry by it (see click).
func (f favoritesModal) body(m *model, width int) (string, []int) {
	cursor := clampIndex(f.cursor, len(f.entries(m)))
	// The popup's content is as wide as the box leaves it: a longer path loses its start,
	// and the hint wraps.
	room := max(width-m.styles.popup.GetHorizontalFrameSize(), 0)
	var s strings.Builder
	s.WriteString("Favorites\n\n")
	rows := []int{-1, -1}
	item := func(i int, path string) {
		// A mount point can be named anything. In a window a path is marked a folder at a
		// time (bidi.go), the "…" of its cut outside.
		path = m.styles.bidi.path(truncateStart(safeText(path), room-2))
		if i == cursor {
			s.WriteString(m.styles.cursor.Render("> " + path))
		} else {
			s.WriteString("  " + path)
		}
		s.WriteString("\n")
		rows = append(rows, i)
	}
	for i, fav := range m.favorites {
		item(i, fav)
	}
	item(len(m.favorites), trashRoot)
	if len(m.drives) > 0 {
		s.WriteString(m.styles.separator.Render(strings.Repeat("─", min(22, room))) + "\n")
		rows = append(rows, -1)
		for i, drive := range m.drives {
			item(len(m.favorites)+1+i, drive)
		}
	}
	if len(f.recent) > 0 {
		s.WriteString(m.styles.separator.Render(ansi.Truncate("── Recent "+strings.Repeat("─", 12), room, "")) + "\n")
		rows = append(rows, -1)
		for i, dir := range f.recent {
			item(recentStart(m)+i, dir)
		}
	}

	hints := []string{"[Enter] Go", "[Esc] Close"}
	switch {
	case cursor < len(m.favorites):
		hints = append(hints, "[Delete/d] Remove")
	case cursor >= recentStart(m):
		hints = append(hints, "[Delete/d] Forget")
	case cursor > len(m.favorites):
		hints = append(hints, "[d] Unmount")
	}
	s.WriteString("\n" + strings.Join(wrapHints(room, hints...), "\n"))
	return s.String(), rows
}

// entryAt is the entry at cell (x, y) of the box, -1 for none. The popup lists every
// entry, so a row never moves under the pointer.
func (f favoritesModal) entryAt(m *model, x, y int) int {
	width, height := m.activePane().boxSize()
	body, rows := f.body(m, width)
	if line := popupLine(m.styles.popup, body, width, height, x, y); line >= 0 && line < len(rows) {
		return rows[line]
	}
	return -1
}

// pick puts the cursor on entry i; a double click goes there, as Enter does.
func (f favoritesModal) pick(m *model, i int, double bool) (modal, tea.Cmd) {
	f.cursor = i
	if double {
		return f.update(m, enterKey)
	}
	return f, nil
}

// scroll moves the cursor by step entries.
func (f favoritesModal) scroll(m *model, step int) modal {
	f.cursor = clampIndex(f.cursor+step, len(f.entries(m)))
	return f
}

// entries are the entries of the favorites popup, in its order: the favorites, the trash
// (at index len(m.favorites), named trashRoot), the drives and, from recentStart, the
// recent directories.
func (f favoritesModal) entries(m *model) []string {
	return slices.Concat(m.favorites, []string{trashRoot}, m.drives, f.recent)
}

// recentStart is the index of the first recent directory in favoriteEntries.
func recentStart(m *model) int {
	return len(m.favorites) + 1 + len(m.drives)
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

// entryKey is entry i's path.
func (f favoritesModal) entryKey(m *model, i int) string {
	if entries := f.entries(m); i >= 0 && i < len(entries) {
		return entries[i]
	}
	return ""
}
