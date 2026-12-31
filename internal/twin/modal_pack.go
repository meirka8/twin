package twin

import (
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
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

// The labels of the fields, after the two cells of the focus mark.
const packNameLabel, packFormatLabel = "Name:   ", "Format: "

// packNameWidth is the width of the name field in a box room cells wide inside: what the
// mark and the label leave, less the cell the field draws its cursor in after the text.
func packNameWidth(room int) int {
	return max(room-len("> ")-len(packNameLabel)-1, 1)
}

// resized gives the name field the width of the active pane's box, so that the field
// scrolls its text as it is drawn (the dialog is opened through it too).
func (c packModal) resized(m *model) modal {
	width, _ := m.activePane().boxSize()
	c.name.SetWidth(packNameWidth(max(width-m.pickerBox().GetHorizontalFrameSize(), 0)))
	c.name.SetCursor(c.name.Position())
	return c
}

// paneView draws the dialog in a box the size of the pane's, as the drives and Connect
// dialogs are drawn (pickerBox), every line cut to the box. The name is drawn through
// safeText, as inputModal draws its field: a name offered from a hostile file name keeps
// its bytes for the job but never draws them.
func (c packModal) paneView(m *model, width, height int) string {
	box := m.pickerBox()
	room := max(width-box.GetHorizontalFrameSize(), 0)
	rows := max(height-box.GetVerticalFrameSize(), 0)
	mark := func(i int) string {
		if c.focus == i {
			return "> "
		}
		return "  "
	}
	in := c.name
	in.SetWidth(packNameWidth(room)) // As resized set it, for the box drawn
	in.SetStyles(m.styles.input)
	if v := in.Value(); !isSafe(v) {
		pos := in.Position()
		in.SetValue(safeText(v))
		in.SetCursor(pos)
	}
	formats := make([]string, len(packFormats))
	for i, f := range packFormats {
		formats[i] = " " + f.String() + " "
		if f == c.req.format {
			formats[i] = m.styles.cursor.Render(formats[i])
		}
	}
	// The items get half the line at most, the folder the rest
	what := truncateMiddle(safeText(countItems(c.req.files)), max(room/2-len("Pack "), 1))
	title := "Pack " + what + " into "
	// The destination is local (packTargets refuses another), so "~" is the home
	crumb, _ := breadcrumb(c.req.dest, m.home, max(room-ansi.StringWidth(title), 1))
	// In a window the name and the folder are each a text of its own between Twin's words.
	lines := []string{
		"Pack " + m.styles.bidi.name(what) + " into " + m.styles.bidi.path(crumb),
		"",
		mark(packFieldName) + packNameLabel + m.styles.bidi.input(in, fieldBox),
	}
	// The formats go on as many lines as the box needs, under one another after the label
	indent := strings.Repeat(" ", len("> ")+len(packFormatLabel))
	line := mark(packFieldFormat) + packFormatLabel
	for i, f := range formats {
		if i > 0 && ansi.StringWidth(line)+1+ansi.StringWidth(f) > room {
			lines = append(lines, line)
			line = indent + f
			continue
		}
		if i > 0 {
			line += " "
		}
		line += f
	}
	lines = append(lines, line)
	var notice []string // A refusal is always kept; the reminder goes when rows run short
	if c.note != "" {
		lines = append(lines, strings.Split(m.styles.note.Width(room).Render(safeText(c.note)), "\n")...)
	} else {
		notice = strings.Split(m.styles.secondary.Width(room).Render("A new archive; nothing is overwritten"), "\n")
	}
	hints := wrapHints(room, "[Tab] Next", "[←→] Format", "[Enter] Pack", "[Esc] Cancel")
	switch {
	case len(lines)+len(notice)+1+len(hints) <= rows:
		lines = append(append(append(lines, notice...), ""), hints...)
	case len(lines)+len(notice)+len(hints) <= rows: // Short of rows: the blank line goes first,
		lines = append(append(lines, notice...), hints...)
	default: // then the reminder, then the last lines
		lines = append(lines, hints...)
	}
	if len(lines) > rows {
		lines = slices.DeleteFunc(lines, func(l string) bool { return l == "" })
		lines = lines[:min(len(lines), rows)]
	}
	for i, l := range lines {
		lines[i] = ansi.Truncate(l, room, "")
	}
	return box.Width(max(width, 0)).Height(max(height, 0)).Render(strings.Join(lines, "\n"))
}

func (packModal) statusView(*model) string { return "" }
