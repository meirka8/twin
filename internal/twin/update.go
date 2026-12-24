package twin

import (
	"fmt"
	"strings"
	"time"
	"unicode"

	tea "charm.land/bubbletea/v2"
)

// toastDuration is how long an error stays in the status bar; the log keeps it for good.
var toastDuration = 5 * time.Second

// maxLogEntries caps the error log, dropping the oldest entries.
const maxLogEntries = 500

// reportError adds err to the error log and shows it in the status bar until the returned
// command expires it. Joined errors (one per failed file) become one log entry each.
func (m *model) reportError(err error) tea.Cmd {
	if err == nil {
		return nil
	}
	lines := strings.Split(err.Error(), "\n")
	now := time.Now()
	for _, line := range lines {
		m.errLog = append(m.errLog, logEntry{time: now, text: line})
	}
	if len(m.errLog) > maxLogEntries {
		m.errLog = m.errLog[len(m.errLog)-maxLogEntries:]
	}
	m.toast = lines[0]
	if key := m.keyOf("error_log"); len(lines) > 1 && key != "" {
		m.toast += fmt.Sprintf(" (+%d more, %s for the log)", len(lines)-1, key)
	} else if len(lines) > 1 {
		m.toast += fmt.Sprintf(" (+%d more in the log)", len(lines)-1)
	}
	m.toastID++
	id := m.toastID
	return tea.Tick(toastDuration, func(time.Time) tea.Msg { return toastExpiredMsg{id: id} })
}

// logNotice adds text to the log without a toast: something to know, not a failure.
func (m *model) logNotice(text string) {
	m.errLog = append(m.errLog, logEntry{time: time.Now(), text: text})
	if len(m.errLog) > maxLogEntries {
		m.errLog = m.errLog[len(m.errLog)-maxLogEntries:]
	}
}

// toastExpiredMsg ends the toast with id, unless a newer error restarted the timer.
type toastExpiredMsg struct {
	id int
}

func (msg toastExpiredMsg) apply(m *model) tea.Cmd {
	if msg.id == m.toastID {
		if m.cmdlineOnTop() { // Hidden by the command line: its time starts when it closes
			m.toastHeld = true
			return nil
		}
		m.toast = ""
	}
	return nil
}

// Update routes a message. A result of a command applies itself (see result), whatever
// dialog is open; a new terminal size lays the screen out again, and what the terminal
// says about its colours restyles it; the mouse goes where it points (see mouse.go);
// everything else (keys,
// pastes) goes to the modal on top of the stack if there is one, and otherwise to the
// actions (see actions.go) and then to the active pane.
//
// After every message, the jobs' snapshot is taken again (see syncJobs), so that the job
// strip shows the jobs as they are and the layout has room for it, and the quick view or
// info panel, if on, reads the entry the cursor is on now (see syncPanel); and in a
// Session, what the rows show now is noted (see syncScreen).
//
// Where a command comes from a method of m, it is assigned before returning because Go does
// not order the evaluation of m against the method call in `return m, m.f()`.
func (m model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	graphics := m.graphics()
	m, cmd := m.route(msg)
	var refit tea.Cmd
	if m.graphics() != graphics { // Quick view's follow through its panelKey (syncPanel)
		refit = m.refitPictures()
	}
	flash := m.syncJobs()
	read := m.syncPanel()
	m.syncScreen()
	return m, tea.Batch(cmd, refit, flash, read, m.syncImages(), m.syncConns())
}

// userInput reports whether msg is the user acting on Twin: a key pressed, a click, a turn of
// the wheel, a paste. A key held down is not counted again where the terminal marks its
// repeats: the press before them was. (No host marks them yet: Twin asks a terminal for no
// event types and twin-gui's window sends none, so today every repeat counts.) Releases, the pointer's moves, the focus and the
// window's size do nothing by themselves. A new kind of input goes here
// (TestUserInputCounts fails for one it does not know).
func userInput(msg tea.Msg) bool {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		return !msg.IsRepeat
	case tea.MouseClickMsg, tea.MouseWheelMsg, tea.PasteMsg:
		return true
	}
	return false
}

// route is Update without the jobs' snapshot.
func (m model) route(msg tea.Msg) (model, tea.Cmd) {
	var cmd tea.Cmd
	if userInput(msg) { // Before what it does, which may be to start a plugin
		m.inputs++
	}
	switch msg := msg.(type) {
	case result:
		cmd = msg.apply(&m)
		return m, cmd
	case tea.WindowSizeMsg:
		m.resize(msg.Width, msg.Height)
		return m, tea.Batch(m.refitViewers(), m.cellSizeCmd())
	case tea.RawMsg:
		if _, ok := msg.Msg.(kittyWrite); ok { // Written: the next may go (preview_kitty.go)
			m.written()
			return m, nil
		}
	case tea.ColorProfileMsg, tea.BackgroundColorMsg:
		m.setTerminalColors(msg)
		return m, nil
	case tea.KeyPressMsg:
		m.lastClick = clickMemo{} // A click before a key and one after it are two clicks
		return m.updateKey(layoutKey(msg))
	case tea.MouseMsg: // Never to a dialog's update: see mouse.go
		return m.updateMouse(msg)
	}
	return m.updateInput(msg)
}

// updateKey hands a key press to the modal on top, or else runs the action bound to it, or
// else hands it to the active pane. While the quick view or info panel has the keyboard
// (see panel.go), its keys scroll it first, and a key of no action goes nowhere.
func (m model) updateKey(msg tea.KeyPressMsg) (model, tea.Cmd) {
	// A key of an action runs it; the panes never see it, even while the action is disabled.
	if len(m.modals) == 0 {
		if m.panel.focused {
			cmd := m.panelKeyPress(msg)
			return m, cmd
		}
		if cmd, ok := m.runKey(msg); ok {
			return m, cmd
		}
	}
	return m.updateInput(msg)
}

// updateInput hands msg to the modal on top, which owns the keyboard: nothing reaches the
// panes while one is open. Without a modal, msg is navigation or quick search in the
// active pane.
func (m model) updateInput(msg tea.Msg) (model, tea.Cmd) {
	var cmd tea.Cmd
	if len(m.modals) > 0 {
		cmd = m.updateTopModal(msg)
		return m, cmd
	}
	if m.panel.focused {
		return m, nil // A paste, while the panel has the keyboard: there is nothing to type in
	}
	if m.typedOff(msg) {
		return m, nil // [keymap] type_to_search is off: only quick_search starts a search
	}
	p := m.activePane()
	*p, cmd = p.update(msg)
	return m, cmd
}

// layoutKey makes a key read the same in any keyboard layout. A terminal with the Kitty
// keyboard protocol, asked for alternate keys (see View), also reports the key at the same
// place on a US layout, and Key.String prefers that one. It is kept only for a key that types
// something outside ASCII, so that Alt+F and Ctrl+C work in a Hebrew or Russian layout; a key
// that types ASCII reads as typed, so AZERTY and Dvorak keep the letters printed on the keys.
func layoutKey(key tea.KeyPressMsg) tea.KeyPressMsg {
	if key.Code <= unicode.MaxASCII {
		key.BaseCode = 0
	}
	return keypadKey(key) // A keypad key without its text types its character all the same
}
