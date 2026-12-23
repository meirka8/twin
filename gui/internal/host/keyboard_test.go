package host

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/go-gui-org/go-gui/gui"
)

// A model of a keyboard as go-gui's Linux backends report one (X11 and Wayland report a
// press the same way; see keys.go), for the tests: from a key as Twin spells it
// ("alt+c", "shift+f4", "G", "*") to the events of the press that gives it.
//
// The names are a table of this file's own, not the translation's read backwards, so a
// code swapped there fails here; and a name this file cannot make a press for is an
// error, so a key Twin binds later is never passed over.

// keyboardLayout is what the keys of a layout type: for each key of the main block, by
// the character a US keyboard prints on it, the characters at its levels.
type keyboardLayout struct {
	name string
	// keys are the keys that differ from a US keyboard's: plain, with Shift, with AltGr
	// and with both; 0 for none. The others type what the US keyboard does, and have no
	// third level.
	keys map[rune][4]rune
	// latin says the layout types Latin letters; without it go-gui reports a key by its
	// place on a US keyboard (letters and digits), or by the ASCII character it types.
	latin bool
}

// The US keyboard's main block: each key's character, and what Shift makes of it.
const (
	usPlain   = "`1234567890-=qwertyuiop[]\\asdfghjkl;'zxcvbnm,./"
	usShifted = "~!@#$%^&*()_+QWERTYUIOP{}|ASDFGHJKL:\"ZXCVBNM<>?"
)

var (
	usKeyboard = keyboardLayout{name: "us", latin: true}
	// deKeyboard is the German layout's keys these tests press.
	deKeyboard = keyboardLayout{name: "de", latin: true, keys: map[rune][4]rune{
		'q': {'q', 'Q', '@'}, 'e': {'e', 'E', '€'}, '7': {'7', '/', '{'}, '8': {'8', '(', '['},
		'-': {'ß', '?', '\\'}, 'y': {'z', 'Z'}, 'z': {'y', 'Y'}, '\'': {'ä', 'Ä'},
	}}
	// plKeyboard is the Polish one's.
	plKeyboard = keyboardLayout{name: "pl", latin: true, keys: map[rune][4]rune{
		'l': {'l', 'L', 'ł', 'Ł'}, 'a': {'a', 'A', 'ą', 'Ą'},
	}}
	// ilKeyboard is the Hebrew layout's letters and the punctuation that moves.
	ilKeyboard = keyboardLayout{name: "il", keys: hebrewKeys()}
	// ruKeyboard is the Russian one's.
	ruKeyboard = keyboardLayout{name: "ru", keys: russianKeys()}
)

func hebrewKeys() map[rune][4]rune {
	keys := map[rune][4]rune{'q': {'/', 'Q'}, 'w': {'\'', 'W'}, ',': {'ת', '>'}, '.': {'ץ', '<'}, ';': {'ף', ':'}, '/': {'.', '?'}}
	for us, il := range map[rune]rune{
		'e': 'ק', 'r': 'ר', 't': 'א', 'y': 'ט', 'u': 'ו', 'i': 'ן', 'o': 'ם', 'p': 'פ',
		'a': 'ש', 's': 'ד', 'd': 'ג', 'f': 'כ', 'g': 'ע', 'h': 'י', 'j': 'ח', 'k': 'ל', 'l': 'ך',
		'z': 'ז', 'x': 'ס', 'c': 'ב', 'v': 'ה', 'b': 'נ', 'n': 'מ', 'm': 'צ',
	} {
		keys[us] = [4]rune{il, unicode.ToUpper(us)} // Shift types the Latin capital
	}
	return keys
}

func russianKeys() map[rune][4]rune {
	keys := map[rune][4]rune{'/': {'.', ','}, '\\': {'\\', '/'}}
	const us, ru = "qwertyuiop[]asdfghjkl;'zxcvbnm,.", "йцукенгшщзхъфывапролджэячсмитьбю"
	cyr := []rune(ru)
	for i, k := range us {
		keys[k] = [4]rune{cyr[i], unicode.ToUpper(cyr[i])}
	}
	return keys
}

// The named keys, as Twin spells them, by go-gui's code. F1 to F25 are made from their
// numbers.
var testKeyCodes = map[string]gui.KeyCode{
	"enter": gui.KeyEnter, "esc": gui.KeyEscape, "tab": gui.KeyTab, "backspace": gui.KeyBackspace,
	"insert": gui.KeyInsert, "delete": gui.KeyDelete, "space": gui.KeySpace,
	"up": gui.KeyUp, "down": gui.KeyDown, "left": gui.KeyLeft, "right": gui.KeyRight,
	"pgup": gui.KeyPageUp, "pgdown": gui.KeyPageDown, "home": gui.KeyHome, "end": gui.KeyEnd,
	"menu": gui.KeyMenu, "printscreen": gui.KeyPrintScreen, "pause": gui.KeyPause,
}

// The modifiers, as Twin spells them.
var testMods = map[string]gui.Modifier{
	"ctrl": gui.ModCtrl, "alt": gui.ModAlt, "shift": gui.ModShift, "super": gui.ModSuper,
}

// namedKeyCode is go-gui's code for a key Twin names, such as "f5" or "pgdown".
func namedKeyCode(name string) (gui.KeyCode, bool) {
	if code, ok := testKeyCodes[name]; ok {
		return code, true
	}
	var n int
	if _, err := fmt.Sscanf(name, "f%d", &n); err == nil && n >= 1 && n <= 25 && name == fmt.Sprintf("f%d", n) {
		return gui.KeyF1 + gui.KeyCode(n-1), true
	}
	return 0, false
}

// typesAfter reports whether the backends send a character event after a key down with
// these modifiers: not for Ctrl without Alt, nor for anything with Super (go-gui's
// shortcutChord).
func typesAfter(mods gui.Modifier) bool {
	return mods&gui.ModSuper == 0 && (mods&gui.ModCtrl == 0 || mods&gui.ModAlt != 0)
}

// levels are what the key a US keyboard prints us on types in the layout: plain, with
// Shift, with AltGr and with both.
func (kb keyboardLayout) levels(us rune) ([4]rune, bool) {
	if l, ok := kb.keys[us]; ok {
		return l, true
	}
	i := strings.IndexRune(usPlain, us)
	if i < 0 {
		return [4]rune{}, false
	}
	return [4]rune{us, rune(usShifted[i])}, true
}

// asciiKey is go-gui's code for a printable ASCII character: a letter's is its capital.
func asciiKey(r rune) gui.KeyCode {
	if r <= ' ' || r >= 0x7f {
		return gui.KeyInvalid
	}
	return gui.KeyCode(unicode.ToUpper(r))
}

// keyCode is the KeyCode go-gui reports for the key a US keyboard prints us on.
func (kb keyboardLayout) keyCode(us rune, levels [4]rune) gui.KeyCode {
	letterOrDigit := func(r rune) bool { return r < utf8.RuneSelf && (unicode.IsLetter(r) || unicode.IsDigit(r)) }
	switch {
	case letterOrDigit(levels[0]): // Its own letter or digit
		return asciiKey(levels[0])
	case unicode.IsDigit(levels[1]): // The digits of an AZERTY row
		return asciiKey(levels[1])
	case !kb.latin && letterOrDigit(us): // By its place
		return asciiKey(us)
	}
	return asciiKey(levels[0]) // The ASCII character it types, or none
}

// key is the press of the key a US keyboard prints us on, with mods held: the key down
// and, when the key types under them, its character. The key's own Shift and AltGr are
// in mods.
func (kb keyboardLayout) key(us rune, mods gui.Modifier) ([]gui.Event, error) {
	levels, ok := kb.levels(us)
	if !ok {
		return nil, fmt.Errorf("the %s keyboard has no key %q", kb.name, us)
	}
	level := 0
	if mods&gui.ModShift != 0 {
		level |= 1
	}
	if mods&gui.ModAltGr != 0 {
		level |= 2
	}
	typed := levels[level]
	down := gui.Event{Type: gui.EventKeyDown, KeyCode: kb.keyCode(us, levels), Modifiers: mods}
	down.TypedKey, down.TypedModifiers = down.KeyCode, mods
	// The key typed is another when the level made another key of it; the modifiers
	// that did are used up.
	if k := asciiKey(typed); level != 0 && k != gui.KeyInvalid && k != down.KeyCode {
		down.TypedKey = k
		down.TypedModifiers = mods &^ (gui.ModShift | gui.ModAltGr)
	}
	evs := []gui.Event{down}
	if typed != 0 && typesAfter(mods) {
		evs = append(evs, gui.Event{Type: gui.EventChar, CharCode: uint32(typed), IMEText: string(typed), Modifiers: mods})
	}
	up := down
	up.Type = gui.EventKeyUp
	return append(evs, up), nil
}

// named is the press of a named key with mods held.
func named(code gui.KeyCode, mods gui.Modifier) []gui.Event {
	down := gui.Event{Type: gui.EventKeyDown, KeyCode: code, Modifiers: mods, TypedKey: code, TypedModifiers: mods}
	evs := []gui.Event{down}
	if code == gui.KeySpace && typesAfter(mods) {
		evs = append(evs, gui.Event{Type: gui.EventChar, CharCode: ' ', IMEText: " ", Modifiers: mods})
	}
	up := down
	up.Type = gui.EventKeyUp
	return append(evs, up)
}

// press is the events of the press that Twin spells as key: its modifiers, then a key's
// name or the character the key types (for which Shift is held when the layout needs it).
func (kb keyboardLayout) press(key string) ([]gui.Event, error) {
	name, mods := key, gui.ModNone
	for {
		mod, rest, found := strings.Cut(name, "+")
		m, ok := testMods[mod]
		if !found || !ok || rest == "" {
			break
		}
		mods, name = mods|m, rest
	}
	if code, ok := namedKeyCode(name); ok {
		return named(code, mods), nil
	}
	r, size := utf8.DecodeRuneInString(name)
	if size == 0 || size != len(name) {
		return nil, fmt.Errorf("%q: this file knows no key called %q; add it to testKeyCodes", key, name)
	}
	// The key that types the character, and the level it is at.
	for _, us := range usPlain {
		levels, _ := kb.levels(us)
		for level, typed := range levels {
			if typed != r {
				continue
			}
			held := mods
			if level&1 != 0 {
				held |= gui.ModShift
			}
			if level&2 != 0 {
				held |= gui.ModAltGr
			}
			return kb.key(us, held)
		}
	}
	return nil, fmt.Errorf("%q: the %s keyboard has no key that types %q", key, kb.name, name)
}
