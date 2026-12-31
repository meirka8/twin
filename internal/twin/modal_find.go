package twin

import (
	"errors"
	"strconv"
	"strings"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// findModal is the find dialog (Alt+F7), in place of the active pane: what to look for
// below the pane's folder (see findSpec). Tab and Shift+Tab (or Down and Up) go from row to
// row, Space ticks a box, Enter starts the search in the pane and Esc closes. It offers
// what the last search looked for.
type findModal struct {
	root   string
	inputs [findTexts]textinput.Model
	checks [findRows]bool // Only the rows of boxes have one
	focus  int            // The row with the focus
}

// The rows of the dialog: three fields, then the boxes.
const (
	findRowName = iota
	findRowContent
	findRowDepth
	findRowNameRegex
	findRowNameCase
	findRowContentRegex
	findRowContentCase
	findRowHidden
	findRowOneFS
	findRows
)

// findTexts is how many rows are fields: the first ones.
const findTexts = findRowNameRegex

// findLabels are the labels of the rows.
var findLabels = [findRows]string{
	findRowName:         "Name",
	findRowContent:      "Content",
	findRowDepth:        "Depth",
	findRowNameRegex:    "Name is a regular expression",
	findRowNameCase:     "Name: match case",
	findRowContentRegex: "Content is a regular expression",
	findRowContentCase:  "Content: match case",
	findRowHidden:       "Hidden files and folders",
	findRowOneFS:        "Stay on this filesystem",
}

// findPlaceholders are what an empty field says.
var findPlaceholders = [findTexts]string{
	findRowName:    "any; part of a name, or like *.go",
	findRowContent: "any",
	findRowDepth:   "any",
}

// findLabelWidth is the width of the fields' labels, a space included.
const findLabelWidth = 9

// newFindModal is the dialog filled with spec, on spec.root.
func newFindModal(spec findSpec) findModal {
	f := findModal{root: spec.root}
	values := [findTexts]string{spec.name, spec.content, ""}
	if spec.maxDepth > 0 {
		values[findRowDepth] = strconv.Itoa(spec.maxDepth)
	}
	for i := range f.inputs {
		in := textinput.New()
		in.Prompt = ""
		in.Placeholder = findPlaceholders[i]
		in.SetStyles(inputStyles(lipgloss.NewStyle())) // No blinking; paneView gives the colours
		in.KeyMap.Paste.SetEnabled(false)              // The terminal's paste arrives as a tea.PasteMsg
		in.SetValue(values[i])
		in.CursorEnd()
		f.inputs[i] = in
	}
	f.checks[findRowNameRegex] = spec.nameRegex
	f.checks[findRowNameCase] = spec.nameCase
	f.checks[findRowContentRegex] = spec.contentRegex
	f.checks[findRowContentCase] = spec.contentCase
	f.checks[findRowHidden] = spec.hidden
	f.checks[findRowOneFS] = !spec.otherFS
	f.inputs[findRowName].Focus()
	return f
}

// spec is what the dialog asks for.
func (f findModal) spec() (findSpec, error) {
	spec := findSpec{
		root:         f.root,
		name:         f.inputs[findRowName].Value(),
		content:      f.inputs[findRowContent].Value(),
		nameRegex:    f.checks[findRowNameRegex],
		nameCase:     f.checks[findRowNameCase],
		contentRegex: f.checks[findRowContentRegex],
		contentCase:  f.checks[findRowContentCase],
		hidden:       f.checks[findRowHidden],
		otherFS:      !f.checks[findRowOneFS],
	}
	if depth := strings.TrimSpace(f.inputs[findRowDepth].Value()); depth != "" {
		n, err := strconv.Atoi(depth)
		if err != nil || n < 1 {
			return findSpec{}, errors.New("find: the depth is a number of levels from 1, or empty for any")
		}
		spec.maxDepth = n
	}
	_, err := spec.compile()
	return spec, err
}

// moveFocus gives the focus to the row step rows on, round the end.
func (f findModal) moveFocus(step int) findModal {
	if f.focus < findTexts {
		f.inputs[f.focus].Blur()
	}
	f.focus = (f.focus + step + findRows) % findRows
	if f.focus < findTexts {
		f.inputs[f.focus].Focus()
	}
	return f
}

func (f findModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if m.keyRuns(msg, "find") { // The key that opened it closes it
			return nil, nil
		}
		switch msg.String() {
		case "esc":
			return nil, nil
		case "enter":
			spec, err := f.spec()
			if err != nil {
				return f, m.reportError(err)
			}
			return nil, m.startFind(spec)
		case "tab", "down":
			return f.moveFocus(1), nil
		case "shift+tab", "up":
			return f.moveFocus(-1), nil
		case "space":
			if f.focus >= findTexts {
				f.checks[f.focus] = !f.checks[f.focus]
				return f, nil
			}
		}
		if f.focus >= findTexts || f.focus == findRowDepth && strings.Trim(msg.Text, "0123456789") != "" {
			return f, nil // A box takes only Space; the depth only digits
		}
		if !isSafe(msg.Text) {
			return f, nil // The fields are drawn as typed: nothing that could act on the terminal
		}
		return f.edit(msg)
	case tea.PasteMsg:
		msg = oneLinePaste(msg)
		msg.Content = drawable(msg.Content)
		if f.focus >= findTexts || f.focus == findRowDepth && strings.Trim(msg.Content, "0123456789") != "" {
			return f, nil
		}
		return f.edit(msg)
	}
	return f, nil
}

// edit passes msg on to the field with the focus.
func (f findModal) edit(msg tea.Msg) (modal, tea.Cmd) {
	var cmd tea.Cmd
	f.inputs[f.focus], cmd = f.inputs[f.focus].Update(msg)
	return f, cmd
}

func (f findModal) paneView(m *model, width, height int) string {
	st := &m.styles
	room := max(width-st.popup.GetHorizontalFrameSize(), 1)
	mark := func(row int) string {
		if row == f.focus {
			return "> "
		}
		return "  "
	}
	crumb, _ := breadcrumb(f.root, m.home, max(room-len("Below "), 1))
	// In a window the folder is a path of its own after Twin's word (bidi.go).
	lines := []string{"Find files", ansi.Truncate("Below "+st.bidi.path(crumb), room, "…"), ""}
	field := max(room-len(mark(0))-findLabelWidth, 1)
	for i := range f.inputs {
		in := f.inputs[i]
		in.SetStyles(st.input)
		in.SetWidth(max(field-1, 1))
		label := padRight(findLabels[i], findLabelWidth)
		row := ansi.Truncate(mark(i)+label, room, "")
		if w := ansi.StringWidth(row); w < room {
			row += st.inputPrompt.Render(padRight(ansi.Truncate(st.bidi.input(in, fieldBox), room-w, ""), room-w))
		}
		lines = append(lines, row)
	}
	lines = append(lines, "")
	for row := findTexts; row < findRows; row++ {
		box := "[ ] "
		if f.checks[row] {
			box = "[x] "
		}
		line := ansi.Truncate(mark(row)+box+findLabels[row], room, "…")
		if row == f.focus {
			line = st.cursor.Render(padRight(line, room))
		}
		lines = append(lines, line)
	}
	lines = append(lines, st.secondary.Render(ansi.Truncate("  Symlinks are never followed.", room, "…")), "")
	lines = append(lines, wrapHints(room, "[Enter] Find", "[Tab] Next", "[Space] Tick", "[Esc] Close")...)
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, st.popup.Render(strings.Join(lines, "\n")))
}

func (findModal) statusView(*model) string { return "" }

// drawable is s without the characters safeText would not draw (see unsafeRune): a
// pattern is drawn in its field as typed.
func drawable(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !unsafeRune(r, size) {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}
