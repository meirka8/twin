package main

import (
	"slices"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// filterModal is the quick filter being typed (Ctrl+F): the pane shows its filter line
// (see pane.filterLine) with the text cursor, and only the entries that match, as each key
// changes the pattern. ↑, ↓, PgUp and PgDn move the pane's cursor meanwhile. Enter, or
// Ctrl+F again, keeps the filter and gives the keys back to the pane; Esc clears it. The
// filter itself is the pane's: it stays after the modal closes, until Esc in the pane
// clears it or the pane goes to another directory.
type filterModal struct {
	paneID int
}

// pane is the pane the filter is for.
func (f filterModal) pane(m *model) *pane {
	for _, p := range m.panes() {
		if p.id == f.paneID {
			return p
		}
	}
	return m.activePane()
}

func (f filterModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	p := f.pane(m)
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch {
		case msg.String() == "enter" || m.keyRuns(msg, "filter"):
			p.filter.Blur()
			return nil, nil
		case msg.String() == "esc":
			p.filter.Blur()
			p.clearFilter()
			return nil, nil
		case msg.String() == "up" || msg.String() == "down" || msg.String() == "pgup" || msg.String() == "pgdown":
			*p, _ = p.update(msg) // These never open anything
			return f, nil
		}
	case tea.PasteMsg:
		p.editFilter(oneLinePaste(msg))
		return f, nil
	}
	p.editFilter(msg)
	return f, nil
}

// editFilter passes msg to the filter's text field and shows what the new pattern lets
// through. The field's cursor does not blink, so the command that would make it is dropped.
func (p *pane) editFilter(msg tea.Msg) {
	before := p.filter.Value()
	p.filter.SetWidth(max(p.width-filterPromptWidth-1, 1)) // The cursor's cell after the text
	p.filter, _ = p.filter.Update(msg)
	if p.filter.Value() != before {
		p.arrange()
		if f, _ := p.cursorFile(); f.IsParent && p.filter.Value() != "" { // To the first match
			p.cursor = max(slices.IndexFunc(p.files, func(f file) bool { return !f.IsParent }), 0)
			p.followCursor()
		}
	}
}

// closeStaleFilters closes the filter modals whose pane's filter is no longer being typed:
// the pane went to another directory, which cleared it.
func (m *model) closeStaleFilters() {
	for i := len(m.modals) - 1; i >= 0; i-- {
		if f, ok := m.modals[i].(filterModal); ok && !f.pane(m).filter.Focused() {
			m.setModal(i, nil)
		}
	}
}

func (filterModal) paneView(*model, int, int) string { return "" }

func (filterModal) statusView(m *model) string {
	width := max(m.width-m.styles.inputPrompt.GetHorizontalFrameSize(), 0)
	return m.styles.inputPrompt.Render(ansi.Truncate("Filter: a part of the name, or a pattern like *.go · Enter keeps it · Esc clears it", width, "…"))
}
