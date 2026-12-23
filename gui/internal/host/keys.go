package host

import (
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/go-gui-org/go-gui/gui"
)

// keyboardMods are the modifier bits a keyboard sets; the others are mouse buttons.
const keyboardMods = gui.ModShift | gui.ModCtrl | gui.ModAlt | gui.ModAltGr | gui.ModSuper

// namedKeys are the keys forwarded from a key press, by go-gui's code.
var namedKeys = map[gui.KeyCode]rune{
	gui.KeyEnter: tea.KeyEnter, gui.KeyEscape: tea.KeyEscape, gui.KeyTab: tea.KeyTab,
	gui.KeyBackspace: tea.KeyBackspace,
	gui.KeyUp:        tea.KeyUp, gui.KeyDown: tea.KeyDown, gui.KeyLeft: tea.KeyLeft, gui.KeyRight: tea.KeyRight,
	gui.KeyPageUp: tea.KeyPgUp, gui.KeyPageDown: tea.KeyPgDown, gui.KeyHome: tea.KeyHome, gui.KeyEnd: tea.KeyEnd,
	gui.KeyF1: tea.KeyF1, gui.KeyF2: tea.KeyF2, gui.KeyF3: tea.KeyF3, gui.KeyF4: tea.KeyF4,
	gui.KeyF5: tea.KeyF5, gui.KeyF6: tea.KeyF6, gui.KeyF7: tea.KeyF7, gui.KeyF8: tea.KeyF8,
	gui.KeyF9: tea.KeyF9, gui.KeyF10: tea.KeyF10, gui.KeyF11: tea.KeyF11, gui.KeyF12: tea.KeyF12,
}

// keyMsg is the key press Twin gets for a go-gui key or character event, and whether it
// gets one.
//
// This is only enough to prove the pipe and to close the window from the keyboard: Enter,
// Esc, Tab, Backspace, the arrows, PgUp, PgDn, Home, End and F1 to F12 with no modifier
// held, and plain printable characters as go-gui types them. F12 comes here only in a
// build with -tags prod: without the tag go-gui takes it for its inspector before any
// handler sees it (Window.inspectorKeyHook), so Twin gets F1 to F11. The full translation
// (modifiers, the keypad, layouts and BaseCode, IME text, pastes, an Alt+character that
// must not also type) is the next step, and replaces this function.
func keyMsg(e *gui.Event) (tea.KeyPressMsg, bool) {
	switch e.Type {
	case gui.EventKeyDown:
		code, ok := namedKeys[e.KeyCode]
		if !ok || e.Modifiers&keyboardMods != 0 {
			return tea.KeyPressMsg{}, false
		}
		return tea.KeyPressMsg{Code: code}, true
	case gui.EventChar:
		if e.Modifiers&(gui.ModCtrl|gui.ModAlt|gui.ModSuper) != 0 {
			return tea.KeyPressMsg{}, false
		}
		text := e.IMEText
		if text == "" && utf8.ValidRune(rune(e.CharCode)) {
			text = string(rune(e.CharCode))
		}
		r, size := utf8.DecodeRuneInString(text)
		if size == 0 || size != len(text) || r == utf8.RuneError || r < 0x20 || r == 0x7f {
			return tea.KeyPressMsg{}, false // Nothing, several characters (an IME), or a control
		}
		return tea.KeyPressMsg{Code: r, Text: text}, true
	}
	return tea.KeyPressMsg{}, false
}
