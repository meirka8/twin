package twin

import (
	"errors"
	"strings"

	keybind "charm.land/bubbles/v2/key"
	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// cmdlineModal is the command line (see cmdline.go): a line in the status bar, after a
// prompt with the active pane's folder. It takes text in any script and the terminal's
// paste, and these keys:
//
//   - Enter runs the line (nothing typed: closes); Esc closes and keeps the line as the draft.
//     The line runs in the folder it was typed for (target): if the active pane shows another
//     one by then, Enter closes the line, keeps it as the draft and says so.
//   - Ctrl+Up and Ctrl+Down go through the history, from a snapshot taken at the first press;
//     past the newest entry is the line that was being typed.
//   - Alt+Enter types the names of the active pane's targets at the cursor, quoted for the
//     shell, and Ctrl+X opens the insert menu (cmdline_insert.go, modal_insert_menu.go).
//   - Tab right after a word completes it as a path (cmdline_complete.go); once it lists the
//     matches, Tab and Shift+Tab go through them. Elsewhere Tab switches the active pane (the
//     prompt follows), and does nothing while the quick view or the info panel is on, since
//     the hidden pane could not be seen. Shift+Tab out of a cycle does nothing.
//   - The editing keys of cmdlineKeyMap (Ctrl+U deletes before the cursor, as in bash). Any
//     other key does nothing: no action runs while the line is open, so F8 or Delete never act
//     on the panes behind it.
//   - Text typed or pasted goes in only as it is: a paste the field would change (a tab, a
//     control character, invalid UTF-8, U+FFFD, which textinput drops or turns into a space)
//     or one of more than one line is refused with a note, since the line run would not be the
//     text given.
//
// The field never has a CharLimit: a cut quoted word would end inside a quote.
type cmdlineModal struct {
	input textinput.Model
	// hist is the history as it was at the first Ctrl+Up, oldest first; at is the entry
	// shown, len(hist) for the line being typed, kept in typed meanwhile.
	hist     []string
	at       int
	browsing bool
	typed    string
	note     string // Why the last key did nothing, shown after the line until the next key
	// target is the folder the line is typed for: the active pane's when the line opened,
	// or when Tab changed it.
	target cmdTarget
	comp   completionState // Path completion's request, second Tab and cycle (cmdline_complete.go)
}

// cmdlineKeyMap is textinput's keys without those that mean something else in a shell's
// line or that Twin gives other work: Ctrl+F and Ctrl+B, Alt+F, Alt+B and Alt+D (some
// terminals send them for Alt+arrows anyway), Ctrl+N and Ctrl+P, Up and Down (suggestions)
// and Ctrl+V (a clipboard read of its own; the terminal's paste arrives as a tea.PasteMsg).
func cmdlineKeyMap() textinput.KeyMap {
	k := textinput.DefaultKeyMap()
	k.CharacterForward = keybind.NewBinding(keybind.WithKeys("right"))
	k.CharacterBackward = keybind.NewBinding(keybind.WithKeys("left"))
	k.WordForward = keybind.NewBinding(keybind.WithKeys("alt+right", "ctrl+right"))
	k.WordBackward = keybind.NewBinding(keybind.WithKeys("alt+left", "ctrl+left"))
	k.DeleteWordForward = keybind.NewBinding(keybind.WithKeys("alt+delete", "ctrl+delete"))
	k.Paste.SetEnabled(false)
	k.AcceptSuggestion.SetEnabled(false)
	k.NextSuggestion.SetEnabled(false)
	k.PrevSuggestion.SetEnabled(false)
	return k
}

// cmdlineEditKeys are the bindings of cmdlineKeyMap that edit the line.
func cmdlineEditKeys(k textinput.KeyMap) []keybind.Binding {
	return []keybind.Binding{k.CharacterForward, k.CharacterBackward, k.WordForward, k.WordBackward,
		k.DeleteWordBackward, k.DeleteWordForward, k.DeleteAfterCursor, k.DeleteBeforeCursor,
		k.DeleteCharacterBackward, k.DeleteCharacterForward, k.LineStart, k.LineEnd}
}

// newCmdlineModal opens the command line on m's draft.
func newCmdlineModal(m *model) cmdlineModal {
	input := textinput.New()
	input.Prompt = ""
	input.KeyMap = cmdlineKeyMap()
	input.SetStyles(m.styles.input)
	input.Focus()
	input.SetValue(m.cmdDraft.text)
	input.SetCursor(m.cmdDraft.cursor)
	c := cmdlineModal{input: input, target: m.cmdTargetOf()}
	c.fit(m)
	return c
}

// cmdlineFromHistory opens the command line on line, entry at of the history snapshot
// hist, with the draft kept as the line being typed: Ctrl+Down past the newest entry
// gives it back.
func cmdlineFromHistory(m *model, hist []string, at int) cmdlineModal {
	c := newCmdlineModal(m)
	c.hist, c.at, c.typed, c.browsing = hist, at, m.cmdDraft.text, true
	c.input.SetValue(hist[at])
	c.input.CursorEnd()
	return c
}

// sanitized is s as the text field would keep it.
func sanitized(s string) string {
	scratch := textinput.New()
	scratch.SetValue(s)
	return scratch.Value()
}

// cmdGlyph ends the prompt: "❯", or ">" where the font has little beyond ASCII.
func (m *model) cmdGlyph() string {
	if m.env.asciiOnly {
		return ">"
	}
	return "❯"
}

// cmdPrompt is the prompt: the active pane's folder ("~" for home), cut to a third of the
// width at most, and the glyph. Made safe to draw.
func (m *model) cmdPrompt() string {
	p := m.activePane()
	home := ""
	if isLocal(p.source) {
		home = m.home
	}
	dir, _ := breadcrumb(p.path, home, max(m.width/3, 8))
	return dir + " " + m.cmdGlyph() + " "
}

// fieldWidth is the cells the text of the field gets: the status line less its padding, the
// prompt, the note and the cursor.
func (c cmdlineModal) fieldWidth(m *model) int {
	w := m.width - m.styles.inputPrompt.GetHorizontalFrameSize() - ansi.StringWidth(m.cmdPrompt()) - 1
	if note, _ := c.shownNote(m); note != "" {
		w -= ansi.StringWidth(note) + 2
	}
	return max(w, 1)
}

// shownNote is the note as drawn, plain and styled: made safe, and cut to the cells the
// prompt and the text typed leave, but never to less than half the line, so that the text
// typed stays in sight beside it however long the note. With no note, it is the list of a
// completion cycle, with the match in the line highlighted, fitted to that room and to what
// the field's least width leaves.
func (c cmdlineModal) shownNote(m *model) (string, string) {
	if c.note != "" {
		note := ansi.Truncate(safeText(c.note), c.noteRoom(m), "…")
		return note, m.styles.cmdNote.Render(note)
	}
	if c.cycling() != nil {
		list, _ := c.cycleList(m)
		return list.String(), list.render(&m.styles)
	}
	return "", ""
}

// noteRoom is the cells a note gets: what the prompt and the text typed leave, but never
// less than half the line.
func (c cmdlineModal) noteRoom(m *model) int {
	free := m.width - m.styles.inputPrompt.GetHorizontalFrameSize() - ansi.StringWidth(m.cmdPrompt()) -
		ansi.StringWidth(safeText(c.input.Value())) - 3 // The cursor and the 2 cells before the note
	return max(free, m.width/2, 1)
}

// fit sizes the field for the screen and the prompt, so that it scrolls rather than runs
// off the line.
func (c *cmdlineModal) fit(m *model) {
	c.input.SetWidth(c.fieldWidth(m))
	c.input.SetCursor(c.input.Position()) // Scrolls the text to the new width: SetWidth alone does not
}

func (c cmdlineModal) resized(m *model) modal {
	c.fit(m)
	return c
}

// draft saves the line in m, for the next time the command line opens.
func (c cmdlineModal) draft(m *model) {
	m.cmdDraft = cmdDraft{text: c.input.Value(), cursor: c.input.Position()}
}

// closing closes the line: what was held behind it shows.
func (c cmdlineModal) closing(m *model, cmd tea.Cmd) (modal, tea.Cmd) {
	return nil, tea.Batch(cmd, m.releaseToasts())
}

func (c cmdlineModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		c.note = ""
		if k := msg.String(); k != "tab" && k != "shift+tab" {
			c.comp.cycle = nil // Any other key ends the cycle, and the match stays
		}
		next, cmd := c.key(m, msg)
		if next, ok := next.(cmdlineModal); ok {
			next.fit(m)
			return next, cmd
		}
		return next, cmd
	case tea.PasteMsg:
		c.note = ""
		c.comp.cycle = nil
		paste := oneLinePaste(msg)
		switch {
		case containsLineBreak(paste.Content):
			c.note = "A paste of more than one line is not taken"
		case sanitized(paste.Content) != paste.Content:
			c.note = "A paste with a tab, a control character or a byte that is not text is not taken"
		}
		if c.note != "" {
			c.fit(m)
			return c, nil
		}
		c.fit(m)
		return c.edit(paste)
	}
	return c, nil
}

// containsLineBreak reports whether s has a newline or a carriage return.
func containsLineBreak(s string) bool {
	for _, r := range s {
		if r == '\n' || r == '\r' {
			return true
		}
	}
	return false
}

// key handles a key press.
func (c cmdlineModal) key(m *model, msg tea.KeyPressMsg) (modal, tea.Cmd) {
	switch msg.String() {
	case "enter":
		line := c.input.Value()
		if line == "" {
			m.cmdDraft = cmdDraft{}
			return c.closing(m, nil)
		}
		cmd, ran, err := m.runCmdline(line, c.target)
		switch {
		case errors.Is(err, errTargetMoved):
			// Closed, so that the line can only run again from a ":" that shows the folder
			// it would run in: a second Enter typed on never runs it there.
			c.draft(m)
			return c.closing(m, m.notify("The folder changed while you typed; the line is kept: press : to see where it would run"))
		case ran:
			m.cmdDraft = cmdDraft{} // A refusal in the command makes it the draft again
		default:
			c.draft(m) // Refused: the line stays for another try
		}
		return c.closing(m, cmd)
	case "esc":
		c.draft(m)
		return c.closing(m, nil)
	case "ctrl+up":
		return c.step(m, -1), nil
	case "ctrl+down":
		return c.step(m, 1), nil
	case "tab":
		return c.tab(m)
	case "shift+tab":
		if cy := c.cycling(); cy != nil {
			return cy.step(m, c, -1), nil
		}
		c.comp.cycle = nil
		return c, nil // Out of a cycle: nothing, as any key the line does not take
	}
	if keybind.Matches(msg, cmdlineEditKeys(c.input.KeyMap)...) || (typed(msg) && sanitized(msg.Text) == msg.Text) {
		return c.edit(msg)
	}
	// Alt+Enter, Ctrl+X (cmdline_insert.go): after the line's own keys, which a key the
	// config gives an insert action never takes from it.
	if next, cmd, ok := c.insertKey(m, msg); ok {
		return next, cmd
	}
	return c, nil // Any other key: nothing, and never an action
}

// typed reports whether msg types text: it has text and no modifier but Shift.
func typed(msg tea.KeyPressMsg) bool {
	mods := msg.Mod &^ (tea.ModShift | tea.ModCapsLock | tea.ModNumLock | tea.ModScrollLock)
	return msg.Text != "" && mods == 0
}

// tab completes the word before the cursor; with none, it switches the active pane, unless
// the quick view or the info panel is on.
func (c cmdlineModal) tab(m *model) (modal, tea.Cmd) {
	if cy := c.cycling(); cy != nil {
		return cy.step(m, c, 1), nil
	}
	c.comp.cycle = nil
	if c, cmd, ok := c.complete(m); ok {
		return c, cmd
	}
	if m.panelOn() {
		return c, nil
	}
	m.leftPane.active = !m.leftPane.active
	m.rightPane.active = !m.rightPane.active
	c.target = m.cmdTargetOf()
	return c, nil
}

// step moves through the history by delta, -1 to an older line.
func (c cmdlineModal) step(m *model, delta int) cmdlineModal {
	if !c.browsing {
		c.hist = m.cmdHistory.entries()
		c.at, c.typed, c.browsing = len(c.hist), c.input.Value(), true
	}
	at := c.at + delta
	if at < 0 || at > len(c.hist) {
		return c
	}
	c.at = at
	if at == len(c.hist) {
		c.input.SetValue(c.typed)
	} else {
		c.input.SetValue(c.hist[at])
	}
	c.input.CursorEnd()
	return c
}

// edit passes msg on to the text field.
func (c cmdlineModal) edit(msg tea.Msg) (modal, tea.Cmd) {
	var cmd tea.Cmd
	c.input, cmd = c.input.Update(msg)
	return c, cmd
}

func (cmdlineModal) paneView(*model, int, int) string { return "" }

// statusView draws the prompt and the field with the styles of the moment. The text is
// drawn through safeText, as inputModal does: a pasted line may hold a bidi control, which
// the line keeps (it is what runs) but never draws.
func (c cmdlineModal) statusView(m *model) string {
	c.input.SetStyles(m.styles.input)
	if v := c.input.Value(); !isSafe(v) {
		pos := c.input.Position()
		c.input.SetValue(safeText(v))
		c.input.SetCursor(pos)
	}
	// In a window the prompt's folder is a path, each folder of it a text, and the line is
	// shell text, read from the left (bidi_input.go).
	prompt := m.cmdPrompt()
	glyph := " " + m.cmdGlyph() + " "
	prompt = m.styles.bidi.path(strings.TrimSuffix(prompt, glyph)) + glyph
	line := m.styles.cmdPrompt.Render(prompt) + m.styles.bidi.input(c.input, fieldShell)
	if note, styled := c.shownNote(m); note != "" {
		line += m.styles.input.Focused.Text.Render("  ") + styled
	}
	width := max(m.width-m.styles.inputPrompt.GetHorizontalFrameSize(), 0)
	return m.styles.inputPrompt.Render(ansi.Truncate(line, width, ""))
}
