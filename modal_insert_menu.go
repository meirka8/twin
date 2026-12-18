package main

import (
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// insertMenu is Ctrl+X on the command line: a line of letters in the status bar, over the
// command line, each typing something at its cursor (see cmdline_insert.go). A letter inserts
// and closes the menu, Esc (or Ctrl+X again) closes it, and the command line is back as it
// was; any other key does nothing.
type insertMenu struct{}

// insertMenuItem is a letter of the menu.
type insertMenuItem struct {
	keys  []string // What msg.String() gives for it; the first is shown
	label string
	what  insertWhat
}

// insertMenuItems are the menu's letters, in the order shown. Ctrl+P is P for a terminal or
// keyboard layout where Shift is awkward.
var insertMenuItems = []insertMenuItem{
	{keys: []string{"p"}, label: "folder", what: insertDir},
	{keys: []string{"P", "shift+p", "ctrl+p"}, label: "other folder", what: insertOtherDir},
	{keys: []string{"t"}, label: "names", what: insertNames},
	{keys: []string{"T", "shift+t"}, label: "paths", what: insertPaths},
	{keys: []string{"n"}, label: "cursor's name", what: insertCursor},
}

func (mn insertMenu) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	if _, ok := msg.(tea.PasteMsg); ok {
		return nil, m.pasteBelow(msg) // The menu closes and the line takes it
	}
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return mn, nil
	}
	k := key.String()
	if k == "esc" || m.keyRuns(key, "insert_menu") {
		return nil, nil
	}
	for _, it := range insertMenuItems {
		for _, ik := range it.keys {
			if k == ik {
				m.insertBelow(it.what)
				return nil, nil
			}
		}
	}
	return mn, nil
}

// insertBelow inserts what into the command line under the menu.
func (m *model) insertBelow(what insertWhat) {
	i := len(m.modals) - 2
	if i < 0 {
		return
	}
	c, ok := m.modals[i].(cmdlineModal)
	if !ok {
		return
	}
	c = c.insert(m, what)
	c.fit(m)
	m.setModal(i, c)
}

// pasteBelow gives msg, a paste, to the command line under the menu.
func (m *model) pasteBelow(msg tea.Msg) tea.Cmd {
	i := len(m.modals) - 2
	if i < 0 {
		return nil
	}
	c, ok := m.modals[i].(cmdlineModal)
	if !ok {
		return nil
	}
	next, cmd := c.update(m, msg)
	m.setModal(i, next)
	return cmd
}

func (insertMenu) paneView(*model, int, int) string { return "" }

// statusView is "Insert:" and the letters with what they type; on a line too narrow for
// that, the letters alone (and on a tiny one without the heading), so that every one stays
// in sight.
func (insertMenu) statusView(m *model) string {
	st := m.styles
	width := max(m.width-st.statusBar.GetHorizontalFrameSize(), 0)
	key, text := st.cmdPrompt, st.statusBar.UnsetPadding()
	full, short := key.Render(insertAction+":"), key.Render(insertAction+":")
	for _, it := range insertMenuItems {
		full += text.Render("  ") + key.Render(it.keys[0]) + text.Render(" "+it.label)
		short += text.Render(" ") + key.Render(it.keys[0])
	}
	full += text.Render("  ") + key.Render("Esc") + text.Render(" back")
	short += text.Render(" ") + key.Render("Esc")
	line := full
	if ansi.StringWidth(full) > width {
		line = short
	}
	if ansi.StringWidth(line) > width { // The letters alone, without the heading
		line = strings.TrimPrefix(short, key.Render(insertAction+":")+text.Render(" "))
	}
	return st.statusBar.Render(ansi.Truncate(line, width, "…"))
}
