package main

import (
	"fmt"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// packModal is the Pack dialog, in place of the active pane: the archive's name and its
// format. Tab and the up and down arrows move between them; on the format, left and right
// choose it, and the name's extension follows. Enter starts the job (packJob) unless the
// name is refused, which the dialog says in its note line: a name that is not one entry of
// a folder, or one the other pane lists already (nothing is ever overwritten; the job
// checks again). Esc closes it.
type packModal struct {
	req   packRequest // Without name and format, which the fields give
	name  textinput.Model
	focus int // packFieldName or packFieldFormat
	taken map[string]bool
	note  string // Why the last Enter did nothing
}

// The parts of a packModal, in Tab order.
const (
	packFieldName = iota
	packFieldFormat
)

// newPackModal is the dialog that packs files, the targets of p, into the folder of dst.
func newPackModal(p, dst *pane, files []file) packModal {
	in := textinput.New()
	in.Prompt = ""
	in.SetStyles(inputStyles(lipgloss.NewStyle())) // No blinking: its timer would never stop
	in.KeyMap.Paste.SetEnabled(false)              // The terminal's paste comes as a tea.PasteMsg
	in.SetValue(defaultPackName(files, packFolderOf(p), packZip))
	in.CursorEnd()
	in.Focus()
	taken := make(map[string]bool, len(dst.all))
	for _, f := range dst.all {
		if !f.IsParent {
			taken[f.Name] = true
		}
	}
	req := packRequest{src: p.source, dir: p.path, dirID: p.dirID, files: files,
		dst: dst.source, dest: dst.path, destID: dst.dirID, format: packZip}
	return packModal{req: req, name: in, taken: taken}
}

// packFolderOf is the folder whose name a pack of several targets of p is named after: the
// pane's, or for search results the folder they were found in.
func packFolderOf(p *pane) string {
	if s, ok := p.source.(*searchSource); ok {
		return s.spec.root
	}
	return p.path
}

// focused gives the focus to part i.
func (c packModal) focused(i int) packModal {
	c.focus = (i + 2) % 2
	if c.focus == packFieldName {
		c.name.Focus()
	} else {
		c.name.Blur()
	}
	return c
}

// withFormat chooses the format at offset step from the one chosen, and puts its extension
// on the name.
func (c packModal) withFormat(step int) packModal {
	n := len(packFormats)
	c.req.format = packFormats[((int(c.req.format)+step)%n+n)%n]
	if v := c.name.Value(); v != "" {
		c.name.SetValue(withPackExt(v, c.req.format))
		c.name.CursorEnd()
	}
	return c
}

// submit starts the job, or says in the note why not.
func (c packModal) submit(m *model) (modal, tea.Cmd) {
	typed := c.name.Value()
	if typed == "" {
		c.note = "Give the archive a name"
		return c, nil
	}
	name := packName(typed, c.req.format)
	if err := checkPack(c.req.files, name); err != nil {
		c.note = err.Error()
		return c, nil
	}
	if c.taken[name] {
		c.note = fmt.Sprintf("%s %s in the other pane's folder; choose another name", name, errNameTaken)
		return c, nil
	}
	req := c.req
	req.name = name
	note := m.leftOutNote("Pack")
	m.activePane().deselect(req.files)
	return nil, tea.Batch(note, m.startJob(packJob(req)))
}

func (c packModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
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
			return c.submit(m)
		case "left", "right":
			if c.focus == packFieldFormat {
				step := 1
				if key.String() == "left" {
					step = -1
				}
				return c.withFormat(step), nil
			}
		}
	}
	if c.focus != packFieldName {
		return c, nil
	}
	before := c.name.Value()
	var cmd tea.Cmd
	c.name, cmd = c.name.Update(msg)
	if c.name.Value() != before {
		c.note = ""
	}
	return c, cmd
}

// paneView draws the dialog. The name is drawn through safeText, as inputModal draws its
// field: a name offered from a hostile file name keeps its bytes for the job but never
// draws them.
func (c packModal) paneView(m *model, width, height int) string {
	room := max(width-m.styles.popup.GetHorizontalFrameSize(), 0)
	var s strings.Builder
	s.WriteString(truncateMiddle(safeText(fmt.Sprintf("Pack %s into %s", countItems(c.req.files), c.req.dest)), room) + "\n\n")
	in := c.name
	in.SetWidth(max(room-10, 1))
	in.SetStyles(m.styles.input)
	if v := in.Value(); !isSafe(v) {
		pos := in.Position()
		in.SetValue(safeText(v))
		in.SetCursor(pos)
	}
	mark := func(i int) string {
		if c.focus == i {
			return "> "
		}
		return "  "
	}
	s.WriteString(mark(packFieldName) + "Name:   " + in.View() + "\n")
	formats := make([]string, len(packFormats))
	for i, f := range packFormats {
		formats[i] = " " + f.String() + " "
		if f == c.req.format {
			formats[i] = m.styles.cursor.Render(formats[i])
		}
	}
	s.WriteString(truncateMiddle(mark(packFieldFormat)+"Format: ", room) + strings.Join(formats, " ") + "\n")
	if c.note != "" {
		s.WriteString(m.styles.note.Width(room).Render(safeText(c.note)) + "\n")
	} else {
		s.WriteString(m.styles.secondary.Render("A new archive; nothing is overwritten") + "\n")
	}
	s.WriteString("\n" + strings.Join(wrapHints(room, "[Tab] Next", "[←→] Format", "[Enter] Pack", "[Esc] Cancel"), "\n"))
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.styles.popup.Render(s.String()))
}

func (packModal) statusView(*model) string { return "" }
