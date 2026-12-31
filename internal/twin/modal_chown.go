package twin

import (
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// chownModal is the Owner dialog, in place of the active pane: a user and a group, each by
// name or number, empty to leave it as it is, and Recursive (when a target is a folder).
// Tab and the arrows move between them, Space ticks Recursive, Enter starts the job
// (chownJob, which looks the names up), Esc closes. The user starts as the targets'
// owner when they share one.
type chownModal struct {
	src        Source
	dir        string
	dirID      fileID
	files      []file
	user       textinput.Model
	group      textinput.Model
	recursive  bool
	canRecurse bool
	focus      int // chownUser, chownGroup or chownRecursive
}

// The parts of a chownModal, in Tab order.
const (
	chownUser = iota
	chownGroup
	chownRecursive
)

// newChownModal is the dialog for files, the targets of p.
func newChownModal(p *pane, files []file) chownModal {
	field := func(placeholder string) textinput.Model {
		in := textinput.New()
		in.Prompt = ""
		in.Placeholder = placeholder
		in.CharLimit = 256
		in.SetStyles(inputStyles(lipgloss.NewStyle())) // No blinking: its timer would never stop
		in.KeyMap.Paste.SetEnabled(false)              // The terminal's paste comes as a tea.PasteMsg
		return in
	}
	c := chownModal{src: p.source, dir: p.path, dirID: p.dirID, files: files,
		user: field("as it is"), group: field("as it is"), canRecurse: canRecurse(files)}
	owner := files[0].Owner
	for _, f := range files {
		if f.Owner != owner {
			owner = ""
		}
	}
	if safeText(owner) != owner {
		owner = "" // The field is drawn as it is: never a name that cannot be shown
	}
	c.user.SetValue(owner)
	c.user.CursorEnd()
	c.user.Focus()
	return c
}

// parts is how many parts Tab goes through.
func (c chownModal) parts() int {
	if c.canRecurse {
		return 3
	}
	return 2
}

// focused gives the focus to part i.
func (c chownModal) focused(i int) chownModal {
	c.focus = (i + c.parts()) % c.parts()
	c.user.Blur()
	c.group.Blur()
	switch c.focus {
	case chownUser:
		c.user.Focus()
	case chownGroup:
		c.group.Focus()
	}
	return c
}

func (c chownModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	if paste, ok := msg.(tea.PasteMsg); ok {
		msg = oneLinePaste(paste)
	}
	if key, ok := msg.(tea.KeyPressMsg); ok {
		switch key.String() {
		case "esc":
			return nil, nil
		case "tab", "down":
			return c.focused(c.focus + 1), nil
		case "shift+tab", "up":
			return c.focused(c.focus - 1), nil
		case "enter":
			userName, groupName := strings.TrimSpace(c.user.Value()), strings.TrimSpace(c.group.Value())
			if userName == "" && groupName == "" {
				return c, m.notify("Owner: give a user, a group or both")
			}
			return nil, tea.Batch(m.leftOutNote("Owner"), m.startJob(chownJob(c.src, c.dir, c.dirID, c.files, userName, groupName, c.recursive)))
		case "space":
			if c.focus == chownRecursive {
				c.recursive = !c.recursive
				return c, nil
			}
		}
	}
	var cmd tea.Cmd
	switch c.focus {
	case chownUser:
		c.user, cmd = c.user.Update(msg)
	case chownGroup:
		c.group, cmd = c.group.Update(msg)
	}
	return c, cmd
}

func (c chownModal) paneView(m *model, width, height int) string {
	room := max(width-m.styles.popup.GetHorizontalFrameSize(), 0)
	var s strings.Builder
	// In a window the name after Twin's words is a text of its own (bidi.go).
	const label = "Owner of "
	s.WriteString(m.styles.bidi.inside(truncateMiddle(safeText(label+countItems(c.files)), room), label, "", false, m.styles.bidi.name) + "\n\n")
	row := func(i int, label string, in textinput.Model) {
		in.SetWidth(max(room-9, 1))
		in.SetStyles(m.styles.input)
		line := label + m.styles.bidi.input(in, fieldBox)
		if c.focus == i {
			line = "> " + line
		} else {
			line = "  " + line
		}
		s.WriteString(line + "\n")
	}
	row(chownUser, "User:  ", c.user)
	row(chownGroup, "Group: ", c.group)
	if c.canRecurse {
		box := bitClear
		if c.recursive {
			box = bitSet
		}
		line := box.box() + " Recursive: all inside too"
		if c.focus == chownRecursive {
			line = "> " + m.styles.cursor.Render(line)
		} else {
			line = "  " + line
		}
		s.WriteString(line + "\n")
	}
	s.WriteString(m.styles.secondary.Render("Name or number; empty: as it is") + "\n\n")
	hints := []string{"[Tab] Next"}
	if c.canRecurse {
		hints = append(hints, "[Space] Recursive")
	}
	hints = append(hints, "[Enter] Apply", "[Esc] Cancel")
	s.WriteString(strings.Join(wrapHints(room, hints...), "\n"))
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.styles.popup.Render(s.String()))
}

func (chownModal) statusView(*model) string { return "" }
