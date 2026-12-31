package host

import (
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/go-gui-org/go-gui/gui"
)

// The keyboard: go-gui's key and character events as the key presses Twin gets from a
// terminal with the Kitty keyboard protocol (tea.KeyPressMsg; Twin matches them by
// String, see twin.BoundKeys).
//
// What go-gui sends for one press, on X11 and on Wayland alike (backend/gl):
//
//   - a key down with KeyCode, the key by its unshifted symbol, which on a layout that
//     types no Latin letters (Hebrew, Russian) is the letter or digit of the first Latin
//     layout configured, else the one at that place on a US keyboard; Modifiers (Shift,
//     Ctrl, Alt, Super, and AltGr for ISO level 3: never Ctrl+Alt; no Caps Lock, no Num
//     Lock); and TypedKey with TypedModifiers, the key the press produced with Shift,
//     AltGr and Num Lock applied (Shift+7 on a German layout: KeySlash, no modifier);
//   - then, at once and with the same Modifiers, a character event if the key types
//     something: for a plain or shifted key, for AltGr, for a keypad key, for the key that
//     ends a dead-key or Compose sequence (the composed character), and also for a chord
//     with Alt (Alt+C types "c") or Ctrl+Alt, but not for Ctrl alone or anything with
//     Super. A repeat is the same pair again;
//   - a character event alone, with no modifiers and maybe several characters, for what
//     an input method commits.
//
// Rules:
//
//   - One message a press. A key down is the message for a named key (Enter, F5, an
//     arrow), with or without modifiers, and for a chord: any key with Ctrl, Alt or
//     Super. Every other key down says nothing by itself: it may type, and then its
//     character event is the message, with Text. A dead key, which types nothing yet,
//     sends nothing.
//   - A chord never types. Whether a press is one is decided from the modifiers of each
//     event, never from what the backend happened to leave out: a character event with
//     Ctrl, Alt or Super is dropped.
//   - AltGr is no modifier of Twin's: alone it types what the layout says ("@", "€", "ł").
//     In a chord the key is the one typed (TypedKey), so Ctrl+AltGr+ß on a German layout
//     is ctrl+\.
//   - A chord's key is KeyCode: Ctrl+Shift+C is ctrl+shift+c and Alt+Shift+7 is
//     alt+shift+7 whatever Shift+7 types, as in a terminal. On a Hebrew or Russian layout
//     it is therefore the Latin letter, which is what Twin's bindings name. A character
//     typed there carries that letter as BaseCode, as a terminal reports the key's place.
//   - The keypad's digits and operators are the keypad's keys (tea.KeyKpPlus) with the
//     character they type, so + - * on it do what they do on the main block. Without Num
//     Lock go-gui reports the keypad as the navigation keys, and its Enter always as Enter.
//   - Ctrl+Shift+V and Shift+Insert paste the clipboard (keyPaste); no action of Twin's
//     has either.
//   - The modifier keys and Caps, Num and Scroll Lock are not keys for Twin.
//   - What an input method commits is typed: a key press for each grapheme cluster of
//     it, in order, as a terminal sends text (Bubble Tea reads it a cluster at a time).
//     Never one key press with the whole text: Twin reads a key press that has Text by
//     that text (Key.String), so a commit of "delete" would be the Delete key, and one of
//     "enter" would answer a prompt. One cluster cannot be a key's name, which is several
//     ASCII letters; a space is the Space key, as it is when typed. Nor a paste, which
//     means something else in places: it closes the insert menu, and the command line
//     answers it with notes about pastes.
//
// Not sent: IsRepeat (a terminal does not say it either, as Twin asks for no event types).

// keyboardMods are the modifier bits a keyboard sets; the others are mouse buttons.
const keyboardMods = gui.ModShift | gui.ModCtrl | gui.ModAlt | gui.ModAltGr | gui.ModSuper

// commandMods are the modifiers that make a press a chord: with one of them held a key
// is a command, and types nothing.
const commandMods = gui.ModCtrl | gui.ModAlt | gui.ModSuper

// namedKeys are the keys that are a message by themselves, by go-gui's code.
var namedKeys = func() map[gui.KeyCode]rune {
	m := map[gui.KeyCode]rune{
		gui.KeyEnter: tea.KeyEnter, gui.KeyKPEnter: tea.KeyKpEnter, gui.KeyEscape: tea.KeyEscape,
		gui.KeyTab: tea.KeyTab, gui.KeyBackspace: tea.KeyBackspace,
		gui.KeyInsert: tea.KeyInsert, gui.KeyDelete: tea.KeyDelete,
		gui.KeyUp: tea.KeyUp, gui.KeyDown: tea.KeyDown, gui.KeyLeft: tea.KeyLeft, gui.KeyRight: tea.KeyRight,
		gui.KeyPageUp: tea.KeyPgUp, gui.KeyPageDown: tea.KeyPgDown, gui.KeyHome: tea.KeyHome, gui.KeyEnd: tea.KeyEnd,
		gui.KeyPrintScreen: tea.KeyPrintScreen, gui.KeyPause: tea.KeyPause, gui.KeyMenu: tea.KeyMenu,
	}
	for i := range gui.KeyF25 - gui.KeyF1 + 1 { // F1 to F25, in a row in both
		m[gui.KeyF1+i] = tea.KeyF1 + rune(i)
	}
	return m
}()

// keypadKeys are the keypad's keys that type, by go-gui's code (with Num Lock, for the
// digits and the decimal key).
var keypadKeys = func() map[gui.KeyCode]rune {
	m := map[gui.KeyCode]rune{
		gui.KeyKPDecimal: tea.KeyKpDecimal, gui.KeyKPDivide: tea.KeyKpDivide, gui.KeyKPMultiply: tea.KeyKpMultiply,
		gui.KeyKPSubtract: tea.KeyKpMinus, gui.KeyKPAdd: tea.KeyKpPlus, gui.KeyKPEqual: tea.KeyKpEqual,
	}
	for i := range gui.KeyKP9 - gui.KeyKP0 + 1 {
		m[gui.KeyKP0+i] = tea.KeyKp0 + rune(i)
	}
	return m
}()

// notKeys are the keys Twin is never told of: the modifiers and the locks.
var notKeys = map[gui.KeyCode]bool{
	gui.KeyLeftShift: true, gui.KeyRightShift: true, gui.KeyLeftControl: true, gui.KeyRightControl: true,
	gui.KeyLeftAlt: true, gui.KeyRightAlt: true, gui.KeyLeftSuper: true, gui.KeyRightSuper: true,
	gui.KeyCapsLock: true, gui.KeyNumLock: true, gui.KeyScrollLock: true,
}

// keyAction is what a key down asks for.
type keyAction uint8

const (
	keyNothing keyAction = iota // Nothing: a modifier, or a key whose character event is the message
	keySend                     // The message is to be sent
	keyPaste                    // The clipboard is to be pasted
)

// keyboard is the little the translation remembers between events: the key down that may
// type, for the character event that follows it at once.
type keyboard struct {
	typing bool         // A key down that sent nothing is waiting for its character
	key    gui.KeyCode  // Its KeyCode
	mods   gui.Modifier // Its keyboard modifiers
}

// reset forgets the key down waiting for its character: after its key up, and when the
// window loses the keyboard.
func (k *keyboard) reset() { *k = keyboard{} }

// keyDown is what a key down sends Twin, if anything.
func (k *keyboard) keyDown(e *gui.Event) (tea.KeyPressMsg, keyAction) {
	k.reset()
	mods := e.Modifiers & keyboardMods
	switch {
	case notKeys[e.KeyCode]:
		return tea.KeyPressMsg{}, keyNothing
	case pasteKey(e.KeyCode, mods):
		return tea.KeyPressMsg{}, keyPaste
	}
	if code, ok := namedKeys[e.KeyCode]; ok {
		return tea.KeyPressMsg{Code: code, Mod: teaMods(mods)}, keySend
	}
	if mods&commandMods == 0 {
		k.typing, k.key, k.mods = true, e.KeyCode, mods
		return tea.KeyPressMsg{}, keyNothing
	}
	// A chord. With AltGr the key is the one it made of the press, and so is one go-gui
	// has no code for by itself (ß) when what it typed has one.
	key, held := e.KeyCode, mods
	if _, known := chordCode(key); mods&gui.ModAltGr != 0 || !known {
		if _, typed := chordCode(e.TypedKey); typed {
			key, held = e.TypedKey, e.TypedModifiers&keyboardMods
		}
	}
	code, ok := chordCode(key)
	if !ok {
		return tea.KeyPressMsg{}, keyNothing // A key with no name and no Latin character: nothing Twin could bind
	}
	return tea.KeyPressMsg{Code: code, Mod: teaMods(held)}, keySend
}

// char is what a character event sends Twin, added to out: the text of the key down
// before it, of a dead-key sequence or of an input method, a key press for each grapheme
// cluster, in order.
func (k *keyboard) char(out []tea.Msg, e *gui.Event) []tea.Msg {
	typing, key, held := k.typing, k.key, k.mods
	k.reset()
	mods := e.Modifiers & keyboardMods
	if mods&commandMods != 0 {
		return out // What a chord would type: its key down was the message
	}
	text := e.IMEText
	if text == "" && utf8.ValidRune(rune(e.CharCode)) {
		text = string(rune(e.CharCode))
	}
	text = typedText(text)
	for first := true; text != ""; first = false {
		cluster, _ := ansi.FirstGraphemeCluster(text, ansi.GraphemeWidth)
		if cluster == "" {
			break // Never: text is not empty
		}
		text = text[len(cluster):]
		msg := typedKey(cluster)
		if first && text == "" { // One character: a key's, or as good as one
			if mods&gui.ModShift != 0 {
				msg.Mod |= tea.ModShift
			}
			if typing && held == mods && msg.Code != tea.KeyExtended {
				// The character of the key down just before: the key it is on, as a terminal
				// with the Kitty protocol says it. Nothing of Twin's reads either yet, as a
				// key press with Text is read by its text (Key.String); they are kept so
				// that what Twin gets here is what it gets there.
				if code, ok := keypadKeys[key]; ok {
					msg.Code, msg.ShiftedCode = code, 0
				} else if base, ok := chordCode(key); ok && msg.Code > unicode.MaxASCII {
					msg.BaseCode = base
				}
			}
		}
		out = append(out, msg)
	}
	return out
}

// typedKey is the key press that types one grapheme cluster, as Bubble Tea makes it from
// what a terminal sends: the character as Code and as Text; a capital as the small letter
// with Shift (Caps Lock too); tea.KeyExtended for a cluster of several characters (a
// letter with a combining mark, an emoji sequence).
func typedKey(cluster string) tea.KeyPressMsg {
	r, size := utf8.DecodeRuneInString(cluster)
	if size < len(cluster) {
		return tea.KeyPressMsg{Code: tea.KeyExtended, Text: cluster}
	}
	msg := tea.KeyPressMsg{Code: r, Text: cluster}
	if lower := unicode.ToLower(r); unicode.IsUpper(r) && lower != r {
		msg.Code, msg.ShiftedCode, msg.Mod = lower, r, tea.ModShift
	}
	return msg
}

// pasteKey reports whether a key with these keyboard modifiers pastes the clipboard:
// Ctrl+Shift+V and Shift+Insert, as in a terminal.
func pasteKey(key gui.KeyCode, mods gui.Modifier) bool {
	return key == gui.KeyV && mods == gui.ModCtrl|gui.ModShift || key == gui.KeyInsert && mods == gui.ModShift
}

// chordCode is the code Twin gets for a key that types, pressed in a chord: the keypad's
// own, Space, a small Latin letter, or the ASCII character on the key.
func chordCode(key gui.KeyCode) (rune, bool) {
	if code, ok := keypadKeys[key]; ok {
		return code, true
	}
	switch {
	case key == gui.KeySpace:
		return tea.KeySpace, true
	case key >= gui.KeyA && key <= gui.KeyZ:
		return unicode.ToLower(rune(key)), true
	case key > gui.KeySpace && key < 0x7f:
		return rune(key), true
	}
	return 0, false
}

// teaMods are go-gui's keyboard modifiers as Bubble Tea's. AltGr is none of them.
func teaMods(mods gui.Modifier) tea.KeyMod {
	var m tea.KeyMod
	if mods&gui.ModShift != 0 {
		m |= tea.ModShift
	}
	if mods&gui.ModCtrl != 0 {
		m |= tea.ModCtrl
	}
	if mods&gui.ModAlt != 0 {
		m |= tea.ModAlt
	}
	if mods&gui.ModSuper != 0 {
		m |= tea.ModSuper
	}
	return m
}

// typedText is text as it is typed: without control characters (a backend may send one
// for Enter or Tab, which are keys) and without what is not text.
func typedText(text string) string {
	clean := func(r rune) bool { return r != utf8.RuneError && !unicode.IsControl(r) }
	if strings.IndexFunc(text, func(r rune) bool { return !clean(r) }) < 0 {
		return text
	}
	return strings.Map(func(r rune) rune {
		if clean(r) {
			return r
		}
		return -1
	}, text)
}
