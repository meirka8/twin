package twin

import (
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// inputModal asks for a line of text in the status bar: Enter passes it to onSubmit, Esc
// cancels. The field takes text in any script, the terminal's paste, and the usual editing
// keys (←/→, Home/End, Backspace/Delete, Ctrl+W, Ctrl+U).
type inputModal struct {
	input    textinput.Model
	onSubmit func(m *model, value string) tea.Cmd
}

func newInputModal(prompt string, onSubmit func(m *model, value string) tea.Cmd) inputModal {
	input := textinput.New()
	input.Prompt = prompt
	input.SetStyles(inputStyles(lipgloss.NewStyle())) // No blinking; statusView gives the colours
	// Its own Ctrl+V reads the clipboard behind oneLinePaste's back and keeps a failure to
	// itself; the terminal's paste arrives as a tea.PasteMsg anyway.
	input.KeyMap.Paste.SetEnabled(false)
	input.Focus()
	return inputModal{input: input, onSubmit: onSubmit}
}

// withValue fills the field with value, with the cursor at the rune position cursor.
func (in inputModal) withValue(value string, cursor int) inputModal {
	in.input.SetValue(value)
	in.input.SetCursor(cursor)
	return in
}

func (in inputModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "enter":
			return nil, in.onSubmit(m, in.input.Value())
		case "esc":
			return nil, nil
		}
	case tea.PasteMsg:
		return in.edit(oneLinePaste(msg))
	}
	return in.edit(msg)
}

// edit passes msg on to the text field.
func (in inputModal) edit(msg tea.Msg) (modal, tea.Cmd) {
	var cmd tea.Cmd
	in.input, cmd = in.input.Update(msg)
	return in, cmd
}

func (in inputModal) paneView(*model, int, int) string { return "" }

// statusView draws the field with the styles of the moment, so that a theme changed while
// it is open applies to it too.
// The value is drawn through safeText: a name prefilled or pasted may hold a control or
// bidi character, which the field keeps (it is what an operation acts on) but never draws.
// safeText puts one rune in place of one, so the cursor stays where it is.
func (in inputModal) statusView(m *model) string {
	in.input.SetStyles(m.styles.input)
	if v := in.input.Value(); !isSafe(v) {
		pos := in.input.Position()
		in.input.SetValue(safeText(v))
		in.input.SetCursor(pos)
	}
	return m.styles.inputPrompt.Render(m.styles.bidi.input(in.input, fieldLine))
}
