package host

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/go-gui-org/go-gui/gui"

	"github.com/meirka8/twin/internal/twin"
)

// translated is what the events of a keyboard send Twin, through the translation alone:
// the key presses, and how many times the clipboard is pasted.
func translated(evs []gui.Event) (msgs []tea.KeyPressMsg, pastes int) {
	var k keyboard
	for i := range evs {
		switch e := &evs[i]; e.Type {
		case gui.EventKeyDown:
			switch msg, act := k.keyDown(e); act {
			case keySend:
				msgs = append(msgs, msg)
			case keyPaste:
				pastes++
			}
		case gui.EventChar:
			for _, msg := range k.char(nil, e) {
				msgs = append(msgs, msg.(tea.KeyPressMsg))
			}
		case gui.EventKeyUp:
			k.reset()
		}
	}
	return msgs, pastes
}

// spelled is how Twin reads the key presses.
func spelled(msgs []tea.KeyPressMsg) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		out[i] = m.String()
	}
	return out
}

// through sends the events through a window over a fake session, as a backend does, and
// returns what Twin was sent for them.
func through(a *app, s *fakeSession, evs []gui.Event) []tea.Msg {
	s.mu.Lock()
	before := len(s.sent)
	s.mu.Unlock()
	for i := range evs {
		e := evs[i]
		a.win.EventFn(&e)
	}
	a.win.FrameFn()
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sent[before:])
}

// keysOf are the key presses among msgs as Twin reads them; anything else is named by
// its type.
func keysOf(msgs []tea.Msg) []string {
	out := make([]string, len(msgs))
	for i, m := range msgs {
		if k, ok := m.(tea.KeyPressMsg); ok {
			out[i] = k.String()
		} else {
			out[i] = fmt.Sprintf("%T", m)
		}
	}
	return out
}

// Every key Twin binds, in every preset, and every key that moves around a pane: the
// press a keyboard makes for it is one message that Twin reads as that key, through the
// translation and through the window. So are the keys the task names beyond them, and
// every key name of Twin's that a keyboard has.
func TestKeyTranslation(t *testing.T) {
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	a.win.TestRender(nil)

	keys := twin.BoundKeys()
	if len(keys) < 80 {
		t.Fatalf("Twin binds %d keys: %q", len(keys), keys)
	}
	keys = append(keys,
		"shift+f1", "ctrl+f11", "alt+f11", "ctrl+alt+f7", "ctrl+shift+f9", "alt+shift+f3", "ctrl+alt+shift+f5", "f11", "f25",
		"ctrl+a", "ctrl+z", "alt+b", "alt+w", "ctrl+alt+x", "ctrl+alt+shift+k", "ctrl+shift+c", "alt+shift+d", "super+e", "shift+super+s",
		"ctrl+1", "alt+9", "ctrl+,", "alt+;", "ctrl+[", "ctrl+]", "alt+-", "ctrl+=", "alt+shift+7", "ctrl+shift+/",
		"shift+left", "shift+right", "ctrl+left", "alt+up", "ctrl+shift+down", "ctrl+alt+right",
		"shift+tab", "ctrl+tab", "ctrl+shift+tab", "alt+tab",
		"insert", "ctrl+insert", "alt+insert", "delete", "shift+delete", "ctrl+delete", "alt+delete",
		"home", "end", "shift+home", "ctrl+end", "alt+home", "pgup", "pgdown", "shift+pgup", "ctrl+pgdown", "alt+pgup", "ctrl+shift+pgdown",
		"space", "shift+space", "ctrl+space", "alt+space", "ctrl+shift+space",
		"esc", "shift+esc", "backspace", "ctrl+backspace", "alt+backspace", "shift+backspace", "ctrl+shift+backspace",
		"enter", "ctrl+enter", "alt+enter", "shift+enter", "ctrl+shift+enter",
		"ctrl+m", "ctrl+i", "ctrl+[", "ctrl+h", "ctrl+j", // Not Enter, Tab, Esc, Backspace or a line feed
		"menu", "shift+menu", "printscreen", "pause",
		"a", "z", "A", "Z", "0", "9", "!", "@", "#", "~", "_", "?", "\"", "'", "\\", "|", "`", "<", ">", "{", "}",
	)
	for _, name := range twin.KeyNames() { // And every named key a keyboard has, alone
		if _, ok := namedKeyCode(name); ok {
			keys = append(keys, name)
		}
	}
	for _, key := range keys {
		evs, err := usKeyboard.press(key)
		if err != nil {
			t.Errorf("no press for %q: %v", key, err)
			continue
		}
		msgs, pastes := translated(evs)
		if got := spelled(msgs); !slices.Equal(got, []string{key}) || pastes != 0 {
			t.Errorf("%q: the press is %q to Twin (%d pastes), want that key, once", key, got, pastes)
			continue
		}
		if chord := strings.Contains(key, "ctrl+") || strings.Contains(key, "alt+") || strings.Contains(key, "super+"); chord && msgs[0].Text != "" {
			t.Errorf("%q types %q", key, msgs[0].Text)
		}
		if key == "f12" && inspectorTakesF12 {
			continue // Not through the window: go-gui opens its inspector (TestF12ReachesTwin is the tagged build's)
		}
		if got := keysOf(through(a, s, evs)); !slices.Equal(got, []string{key}) {
			t.Errorf("%q through the window: Twin was sent %q", key, got)
		}
	}

	// The keys that are distinct in a terminal with the Kitty protocol are distinct here.
	distinct := map[string]bool{}
	for _, key := range []string{"enter", "ctrl+m", "ctrl+j", "tab", "ctrl+i", "esc", "ctrl+[", "backspace", "ctrl+h", "space", "ctrl+space"} {
		evs, _ := usKeyboard.press(key)
		msgs, _ := translated(evs)
		if len(msgs) != 1 {
			t.Fatalf("%q: %d messages", key, len(msgs))
		}
		id := fmt.Sprint(msgs[0].Code, msgs[0].Mod)
		if distinct[id] {
			t.Errorf("%q is the same message as another key", key)
		}
		distinct[id] = true
	}

	// The names of Twin's that no keyboard of go-gui's sends: listed, so that one that
	// becomes sendable, or a new one, is noticed.
	var missing []string
	for _, name := range twin.KeyNames() {
		if _, ok := namedKeyCode(name); !ok && !slices.Contains(keypadNames, name) {
			missing = append(missing, name)
		}
	}
	for n := 26; n <= 63; n++ {
		if i := slices.Index(missing, fmt.Sprintf("f%d", n)); i >= 0 {
			missing = slices.Delete(missing, i, i+1)
		} else {
			t.Errorf("f%d is not a key name of Twin's any more", n)
		}
	}
	want := []string{
		"begin", "comma", "find", "lowervol", "mediafastforward", "medianext", "mediapause", "mediaplay", "mediaplaypause",
		"mediaprev", "mediarecord", "mediareverse", "mediarewind", "mediastop", "mute", "raisevol", "select", "sep",
	}
	if !slices.Equal(missing, want) {
		t.Errorf("the key names with no key here are %q, want (besides f26 to f63) %q", missing, want)
	}
	if found := a.win.TestFindings(gui.DebugAll); len(found) > 0 {
		t.Errorf("go-gui's checks of the window: %v", found)
	}
}

// The modifier keys and the locks are no keys for Twin, alone or held with others, and a
// key with no name and no character is none either.
func TestModifierAndLockKeysAreIgnored(t *testing.T) {
	for _, code := range []gui.KeyCode{
		gui.KeyLeftShift, gui.KeyRightShift, gui.KeyLeftControl, gui.KeyRightControl, gui.KeyLeftAlt, gui.KeyRightAlt,
		gui.KeyLeftSuper, gui.KeyRightSuper, gui.KeyCapsLock, gui.KeyNumLock, gui.KeyScrollLock, gui.KeyInvalid,
	} {
		for _, mods := range []gui.Modifier{0, gui.ModShift, gui.ModCtrl, gui.ModAlt, gui.ModSuper, gui.ModAltGr, gui.ModCtrl | gui.ModAlt | gui.ModShift} {
			evs := []gui.Event{
				{Type: gui.EventKeyDown, KeyCode: code, Modifiers: mods, TypedKey: code, TypedModifiers: mods},
				{Type: gui.EventKeyUp, KeyCode: code, Modifiers: mods, TypedKey: code, TypedModifiers: mods},
			}
			if msgs, pastes := translated(evs); len(msgs) != 0 || pastes != 0 {
				t.Errorf("key %d with modifiers %v: Twin is sent %q", code, mods, spelled(msgs))
			}
		}
	}
}

// oneTyped is the one message the events type; it fails the test for none or several.
func oneTyped(t *testing.T, what string, evs []gui.Event, err error) tea.KeyPressMsg {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	msgs, pastes := translated(evs)
	if len(msgs) != 1 || pastes != 0 {
		t.Fatalf("%s: %d messages (%q) and %d pastes, want one message", what, len(msgs), spelled(msgs), pastes)
	}
	return msgs[0]
}

// A key that types is one message with the text the layout says: plain, with Shift, with
// AltGr (which is not Ctrl+Alt), after a dead key, in Hebrew and in Russian; and a letter
// typed outside ASCII says where its key is, so that Alt with that key is the Latin
// binding. Then Twin itself: on a Hebrew layout Alt+C is Copy, and what is typed into the
// quick search is there once.
func TestTypedText(t *testing.T) {
	for _, tc := range []struct {
		kb   keyboardLayout
		us   rune // The key, by what a US keyboard prints on it
		mods gui.Modifier
		text string
		code rune
		mod  tea.KeyMod
		base rune // BaseCode, 0 for none
	}{
		{usKeyboard, 'a', 0, "a", 'a', 0, 0},
		{usKeyboard, 'a', gui.ModShift, "A", 'a', tea.ModShift, 0},
		{usKeyboard, '1', gui.ModShift, "!", '!', tea.ModShift, 0},
		{usKeyboard, '/', 0, "/", '/', 0, 0},
		{deKeyboard, 'q', gui.ModAltGr, "@", '@', 0, 0},
		{deKeyboard, 'e', gui.ModAltGr, "€", '€', 0, 'e'},
		{deKeyboard, '7', gui.ModShift, "/", '/', tea.ModShift, 0},
		{deKeyboard, '-', 0, "ß", 'ß', 0, 0},
		{deKeyboard, '-', gui.ModAltGr, "\\", '\\', 0, 0},
		{deKeyboard, 'y', 0, "z", 'z', 0, 0},
		{plKeyboard, 'l', gui.ModAltGr, "ł", 'ł', 0, 'l'},
		{plKeyboard, 'l', gui.ModAltGr | gui.ModShift, "Ł", 'ł', tea.ModShift, 'l'},
		{ilKeyboard, 'a', 0, "ש", 'ש', 0, 'a'},
		{ilKeyboard, 'c', 0, "ב", 'ב', 0, 'c'},
		{ilKeyboard, 'q', 0, "/", '/', 0, 0},
		{ilKeyboard, ',', 0, "ת", 'ת', 0, 0}, // go-gui knows no Latin key for it
		{ruKeyboard, 'c', 0, "с", 'с', 0, 'c'},
		{ruKeyboard, 'c', gui.ModShift, "С", 'с', tea.ModShift, 'c'},
		{ruKeyboard, 'q', 0, "й", 'й', 0, 'q'},
		{ruKeyboard, '/', 0, ".", '.', 0, 0},
	} {
		what := fmt.Sprintf("%s keyboard, key %q with modifiers %v", tc.kb.name, tc.us, tc.mods)
		evs, err := tc.kb.key(tc.us, tc.mods)
		m := oneTyped(t, what, evs, err)
		if m.Text != tc.text || m.String() != tc.text || m.Code != tc.code || m.Mod != tc.mod || m.BaseCode != tc.base {
			t.Errorf("%s: Text %q, read as %q, Code %q, Mod %v, BaseCode %q; want %q, Code %q, Mod %v, BaseCode %q",
				what, m.Text, m.String(), m.Code, m.Mod, m.BaseCode, tc.text, tc.code, tc.mod, tc.base)
		}
		if m.Mod&^tea.ModShift != 0 {
			t.Errorf("%s: typed with modifiers %v", what, m.Mod)
		}
	}

	// Caps Lock: the capital comes with no Shift held, and reads as the capital, which
	// Bubble Tea writes as the small letter with Shift.
	caps, err := usKeyboard.key('a', 0)
	if err != nil {
		t.Fatal(err)
	}
	caps[1].CharCode, caps[1].IMEText = 'A', "A"
	want := tea.KeyPressMsg{Code: 'a', ShiftedCode: 'A', Mod: tea.ModShift, Text: "A"}
	if m := oneTyped(t, "A with Caps Lock", caps, nil); m != want || m.String() != "A" {
		t.Errorf("A with Caps Lock: %+v, read as %q; want %+v", m, m.String(), want)
	}

	// Hebrew and Russian: every letter key types its letter, once, and says its place;
	// with Alt or Ctrl, the same key is the Latin binding, and types nothing.
	for _, kb := range []keyboardLayout{ilKeyboard, ruKeyboard} {
		for us := 'a'; us <= 'z'; us++ {
			evs, err := kb.key(us, 0)
			m := oneTyped(t, kb.name+" "+string(us), evs, err)
			levels, _ := kb.levels(us)
			if m.Text != string(levels[0]) {
				t.Errorf("%s keyboard, key %q: typed %q, want %q", kb.name, us, m.Text, string(levels[0]))
			}
			if levels[0] < 0x80 {
				continue // "/" and "'" on the Hebrew keyboard's Q and W
			}
			// What Twin makes of the same key held with Alt, in a terminal: the base code.
			if got := (tea.KeyPressMsg{Code: m.Code, BaseCode: m.BaseCode, Mod: tea.ModAlt}).String(); got != "alt+"+string(us) {
				t.Errorf("%s keyboard, key %q: its BaseCode %q makes Alt with it %q", kb.name, us, m.BaseCode, got)
			}
		}
		for _, mods := range []struct {
			held gui.Modifier
			name string
		}{{gui.ModAlt, "alt+"}, {gui.ModCtrl, "ctrl+"}, {gui.ModCtrl | gui.ModAlt, "ctrl+alt+"}, {gui.ModAlt | gui.ModShift, "alt+shift+"}} {
			for us := 'a'; us <= 'z'; us++ {
				evs, err := kb.key(us, mods.held)
				m := oneTyped(t, kb.name+" "+mods.name+string(us), evs, err)
				if m.String() != mods.name+string(us) || m.Text != "" {
					t.Errorf("%s keyboard, %s%c: Twin reads %q, text %q", kb.name, mods.name, us, m.String(), m.Text)
				}
			}
		}
	}
	// Punctuation there follows what the key types, not its place (go-gui gives a Latin
	// key for letters and digits only): Ctrl+\ on the Russian keyboard is where it is on a
	// US one, and Alt+. is on the key that types the full stop.
	for _, tc := range []struct {
		kb   keyboardLayout
		us   rune
		mods gui.Modifier
		want string // "" for no message
	}{
		{ruKeyboard, '\\', gui.ModCtrl, "ctrl+\\"},
		{ruKeyboard, '/', gui.ModAlt, "alt+."},
		{ruKeyboard, '\\', gui.ModAlt | gui.ModShift, "alt+shift+\\"},
		{ilKeyboard, '/', gui.ModAlt, "alt+."},
		{ilKeyboard, 'q', gui.ModAlt, "alt+q"},
		{ilKeyboard, '.', gui.ModAlt, ""},
		{deKeyboard, '-', gui.ModCtrl | gui.ModAltGr, "ctrl+\\"}, // AltGr+ß is the backslash
		{deKeyboard, 'q', gui.ModCtrl | gui.ModAltGr, "ctrl+@"},
		{deKeyboard, '7', gui.ModAlt | gui.ModShift, "alt+shift+7"}, // As a terminal says it
		{deKeyboard, '-', gui.ModAlt | gui.ModShift, "alt+?"},       // ß has no code: the key typed
		{deKeyboard, '\'', gui.ModAlt, ""},                          // ä: nothing Twin could bind
		{plKeyboard, 'a', gui.ModCtrl | gui.ModAltGr, "ctrl+a"},
	} {
		evs, err := tc.kb.key(tc.us, tc.mods)
		if err != nil {
			t.Fatal(err)
		}
		msgs, _ := translated(evs)
		var want []string
		if tc.want != "" {
			want = []string{tc.want}
		}
		if got := spelled(msgs); !slices.Equal(got, want) {
			t.Errorf("%s keyboard, key %q with modifiers %v: Twin reads %q, want %q", tc.kb.name, tc.us, tc.mods, got, want)
		}
	}

	// A dead key types nothing by itself; the key after it types the composed character,
	// once. The same for a Compose sequence.
	dead := func(code gui.KeyCode) []gui.Event {
		return []gui.Event{{Type: gui.EventKeyDown, KeyCode: code, TypedKey: code}, {Type: gui.EventKeyUp, KeyCode: code, TypedKey: code}}
	}
	for _, tc := range []struct {
		first gui.KeyCode // The dead key as go-gui reports it
		us    rune
		text  string
	}{{gui.KeyInvalid, 'e', "é"}, {gui.KeyGraveAccent, 'a', "à"}, {gui.KeyCircumflex, 'o', "ô"}, {gui.KeyTilde, 'n', "ñ"}} {
		evs := dead(tc.first)
		next, _ := usKeyboard.key(tc.us, 0)
		for i := range next {
			if next[i].Type == gui.EventChar { // What the compose machine makes of it
				next[i].CharCode, next[i].IMEText = uint32([]rune(tc.text)[0]), tc.text
			}
		}
		m := oneTyped(t, "a dead key and "+string(tc.us), append(evs, next...), nil)
		if m.Text != tc.text || m.String() != tc.text {
			t.Errorf("a dead key and %q: typed %q, want %q", tc.us, m.Text, tc.text)
		}
	}
	// Rolled over: the next key goes down before the dead key is up.
	rolled := []gui.Event{{Type: gui.EventKeyDown, KeyCode: gui.KeyInvalid}}
	next, _ := usKeyboard.key('e', 0)
	next[1].CharCode, next[1].IMEText = 'é', "é"
	rolled = append(append(rolled, next[:2]...), gui.Event{Type: gui.EventKeyUp}, next[2])
	if m := oneTyped(t, "a dead key held", rolled, nil); m.Text != "é" {
		t.Errorf("a dead key held: typed %q", m.Text)
	}

	// Twin itself.
	isolate(t)
	for name, body := range map[string]string{"alpha.txt": "left", "שלום.txt": "", "other/alpha.txt": "right"} {
		if err := os.MkdirAll("other", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	hebrew := func(l *live, us rune, mods gui.Modifier) {
		evs, err := ilKeyboard.key(us, mods)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range evs {
			l.send(e)
		}
	}
	status := func(l *live) string { return l.rowText(l.a.rows-2, 0, l.a.cols) }
	runLive(t, 1000, 400, []step{
		{name: "the listing", when: func(l *live) bool { return l.inBoth("alpha.txt") }, do: func(l *live) {
			// The other pane goes into the folder: Tab, Down to it, Enter.
			l.press(t, "tab")
			l.press(t, "down")
			l.press(t, "enter")
		}},
		{name: "the other pane in its folder", when: func(l *live) bool { return l.shows("/other ") }, do: func(l *live) {
			l.press(t, "tab")
			hebrew(l, 'a', 0) // ש
			hebrew(l, 'k', 0) // ל
		}},
		{name: "a quick search in Hebrew", when: func(l *live) bool { return l.shows("Search: של ") }, do: func(l *live) {
			if got := status(l); !strings.HasPrefix(got, " Search: של  שלום.txt |") {
				t.Errorf("after typing ש and ל the status line is %q", got)
			}
			l.press(t, "esc")
			for _, key := range []string{"a", "l", "p", "H", "backspace"} {
				l.press(t, key)
			}
		}},
		{name: "a quick search in Latin letters", when: func(l *live) bool { return l.shows("Search: alp ") }, do: func(l *live) {
			if got := status(l); !strings.HasPrefix(got, " Search: alp  alpha.txt |") {
				t.Errorf("after typing a, l, p, H and Backspace the status line is %q", got)
			}
			l.press(t, "esc")
			hebrew(l, 'c', gui.ModAlt) // Alt+C where the Hebrew keyboard has ב: Copy
		}},
		{name: "Copy's question", when: func(l *live) bool { return l.shows("Overwrite") }, do: func(l *live) {
			if screen := l.screen(); !strings.Contains(screen, "alpha.txt") || strings.Contains(screen, "Search:") || strings.Contains(status(l), "ב") {
				t.Errorf("Alt+C on the Hebrew keyboard did not only run Copy:\n%s", screen)
			}
			l.press(t, "esc")
		}},
		{name: "the question closed", when: func(l *live) bool { return !l.shows("Overwrite") }},
	})
	if body, err := os.ReadFile("other/alpha.txt"); err != nil || string(body) != "right" {
		t.Errorf("the file in the other folder is %q (%v): the copy was only asked about", body, err)
	}
}

// A chord types nothing, whatever character events follow its key down: both backends
// send one after Alt and Ctrl+Alt chords, and neither after Ctrl or Super ones, and here
// each is fed one all the same.
func TestChordsTypeNothing(t *testing.T) {
	chords := []gui.Modifier{
		gui.ModAlt, gui.ModCtrl, gui.ModSuper, gui.ModCtrl | gui.ModAlt, gui.ModAlt | gui.ModShift, gui.ModCtrl | gui.ModShift,
		gui.ModSuper | gui.ModShift, gui.ModSuper | gui.ModAlt, gui.ModCtrl | gui.ModSuper, gui.ModCtrl | gui.ModAlt | gui.ModShift,
		gui.ModCtrl | gui.ModAltGr, gui.ModAlt | gui.ModAltGr, gui.ModCtrl | gui.ModAlt | gui.ModSuper | gui.ModShift,
	}
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	a.win.TestRender(nil)
	for _, kb := range []keyboardLayout{usKeyboard, deKeyboard, ilKeyboard, ruKeyboard} {
		for _, us := range usPlain {
			for _, mods := range chords {
				evs, err := kb.key(us, mods)
				if err != nil {
					t.Fatal(err)
				}
				// The character the key types without the chord's modifiers, fed whether
				// or not a backend would send it.
				levels, _ := kb.levels(us)
				typed := levels[0]
				if mods&gui.ModShift != 0 && levels[1] != 0 {
					typed = levels[1]
				}
				char := gui.Event{Type: gui.EventChar, CharCode: uint32(typed), IMEText: string(typed), Modifiers: mods}
				fed := []gui.Event{evs[0], char, char, evs[len(evs)-1]}
				msgs, pastes := translated(fed)
				if len(msgs) > 1 || pastes > 1 || len(msgs)+pastes > 1 {
					t.Errorf("%s keyboard, key %q with modifiers %v: %d messages %q", kb.name, us, mods, len(msgs), spelled(msgs))
				}
				for _, m := range msgs {
					if m.Text != "" || m.Mod&(tea.ModCtrl|tea.ModAlt|tea.ModSuper) == 0 {
						t.Errorf("%s keyboard, key %q with modifiers %v: Twin is sent %q with text %q and modifiers %v", kb.name, us, mods, m.String(), m.Text, m.Mod)
					}
				}
				for _, got := range through(a, s, fed) {
					if k, ok := got.(tea.KeyPressMsg); ok && k.Text != "" {
						t.Errorf("%s keyboard, key %q with modifiers %v, through the window: text %q", kb.name, us, mods, k.Text)
					}
				}
			}
		}
	}
	// Space, and a character event that comes alone.
	for _, mods := range chords {
		evs := named(gui.KeySpace, mods)
		evs = append(evs, gui.Event{Type: gui.EventChar, CharCode: ' ', IMEText: " ", Modifiers: mods},
			gui.Event{Type: gui.EventChar, CharCode: 'x', IMEText: "x", Modifiers: mods})
		msgs, _ := translated(evs)
		if len(msgs) != 1 || msgs[0].Text != "" || !strings.HasSuffix(msgs[0].String(), "+space") {
			t.Errorf("Space with modifiers %v: %q", mods, spelled(msgs))
		}
	}
	// Alt+C on the US keyboard, as the backends send it: the key down and the "c".
	evs, err := usKeyboard.press("alt+c")
	if err != nil || len(evs) != 3 || evs[1].Type != gui.EventChar {
		t.Fatalf("the press of alt+c is %+v (%v): the backends send its character", evs, err)
	}
	if got := keysOf(through(a, s, evs)); !slices.Equal(got, []string{"alt+c"}) {
		t.Errorf("Alt+C through the window: %q", got)
	}
}

// keypadNames are the names Twin has for the keypad's keys that type.
var keypadNames = []string{"0", "1", "2", "3", "4", "5", "6", "7", "8", "9", "div", "equal", "minus", "mul", "period", "plus"}

// The keypad. With Num Lock its digits and its decimal key type, and the operators type
// in both states: each is one message with the keypad's own code and the character, so
// + - * / there are the keys Twin binds. In a chord they are the keypad's keys by name.
// Without Num Lock go-gui reports the navigation keys, and the keypad's Enter is Enter.
func TestKeypad(t *testing.T) {
	type padKey struct {
		code gui.KeyCode
		char rune
		tea  rune
		name string
	}
	keys := []padKey{
		{gui.KeyKPAdd, '+', tea.KeyKpPlus, "plus"}, {gui.KeyKPSubtract, '-', tea.KeyKpMinus, "minus"},
		{gui.KeyKPMultiply, '*', tea.KeyKpMultiply, "mul"}, {gui.KeyKPDivide, '/', tea.KeyKpDivide, "div"},
		{gui.KeyKPDecimal, '.', tea.KeyKpDecimal, "period"}, {gui.KeyKPDecimal, ',', tea.KeyKpDecimal, "period"},
		{gui.KeyKPEqual, '=', tea.KeyKpEqual, "equal"},
	}
	for i := range 10 {
		keys = append(keys, padKey{gui.KeyKP0 + gui.KeyCode(i), rune('0' + i), tea.KeyKp0 + rune(i), string(rune('0' + i))})
	}
	names := twin.KeyNames()
	for _, k := range keys {
		press := func(mods gui.Modifier) []gui.Event {
			down := gui.Event{Type: gui.EventKeyDown, KeyCode: k.code, Modifiers: mods, TypedKey: k.code, TypedModifiers: mods}
			evs := []gui.Event{down}
			if typesAfter(mods) {
				evs = append(evs, gui.Event{Type: gui.EventChar, CharCode: uint32(k.char), IMEText: string(k.char), Modifiers: mods})
			}
			up := down
			up.Type = gui.EventKeyUp
			return append(evs, up)
		}
		for _, mods := range []gui.Modifier{0, gui.ModShift} {
			m := oneTyped(t, "keypad "+k.name, press(mods), nil)
			if m.Code != k.tea || m.Text != string(k.char) || m.String() != string(k.char) {
				t.Errorf("keypad %s with modifiers %v: Code %q, Text %q, read as %q; want the keypad's code and %q", k.name, mods, m.Code, m.Text, m.String(), k.char)
			}
		}
		if !slices.Contains(names, k.name) {
			t.Errorf("%q is not a key name of Twin's", k.name)
		}
		for held, prefix := range map[gui.Modifier]string{gui.ModCtrl: "ctrl+", gui.ModAlt: "alt+", gui.ModCtrl | gui.ModShift: "ctrl+shift+", gui.ModSuper: "super+"} {
			m := oneTyped(t, prefix+k.name, press(held), nil)
			if m.String() != prefix+k.name || m.Text != "" {
				t.Errorf("keypad %s with %s: Twin reads %q, text %q", k.name, prefix, m.String(), m.Text)
			}
		}
	}
	// What Twin gives a meaning on the keypad is bound as the character.
	bound := twin.BoundKeys()
	for _, key := range []string{"+", "-", "*", "/"} {
		if !slices.Contains(bound, key) {
			t.Errorf("%q is not bound in Twin: the keypad's operators are sent as it", key)
		}
	}
	// Without Num Lock, and the keypad's Enter in both states: go-gui's navigation codes.
	for code, want := range map[gui.KeyCode]string{
		gui.KeyHome: "home", gui.KeyEnd: "end", gui.KeyPageUp: "pgup", gui.KeyPageDown: "pgdown", gui.KeyInsert: "insert",
		gui.KeyDelete: "delete", gui.KeyUp: "up", gui.KeyDown: "down", gui.KeyLeft: "left", gui.KeyRight: "right",
		gui.KeyEnter: "enter", gui.KeyKPEnter: "enter",
	} {
		if m := oneTyped(t, want, named(code, 0), nil); m.String() != want || m.Text != "" {
			t.Errorf("keypad key %d: Twin reads %q, want %q", code, m.String(), want)
		}
	}
	// The 5 without Num Lock has no code in go-gui: nothing.
	if msgs, _ := translated(named(gui.KeyInvalid, 0)); len(msgs) != 0 {
		t.Errorf("the keypad's 5 without Num Lock: %q", spelled(msgs))
	}
}

// Ctrl+Shift+V and Shift+Insert paste the clipboard as one tea.PasteMsg, lines and all;
// no action of Twin's has either key; an empty clipboard pastes nothing; the keys beside
// them are keys; the middle button pastes nothing. And Twin's own copy reaches the
// window's clipboard.
func TestPasteKeys(t *testing.T) {
	bound := twin.BoundKeys()
	for _, key := range []string{"ctrl+shift+v", "shift+insert"} {
		if slices.Contains(bound, key) {
			t.Errorf("Twin binds %s, which the window takes to paste", key)
		}
	}
	t.Setenv("GOGUI_EMULATE_CLIPBOARD", "") // The functions below are the clipboard
	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	a.win.TestRender(nil)
	clip, reads := "one\ntwo\tand a tab\n", 0
	a.win.SetClipboardGetFn(func() string { reads++; return clip })

	paste := [][]gui.Event{
		named(gui.KeyInsert, gui.ModShift),
		{{Type: gui.EventKeyDown, KeyCode: gui.KeyV, Modifiers: gui.ModCtrl | gui.ModShift, TypedKey: gui.KeyV, TypedModifiers: gui.ModCtrl | gui.ModShift}},
	}
	ru, err := ruKeyboard.key('v', gui.ModCtrl|gui.ModShift) // м on the Russian keyboard
	if err != nil {
		t.Fatal(err)
	}
	paste = append(paste, ru)
	for i, evs := range paste {
		got := through(a, s, evs)
		if len(got) != 1 || got[0] != (tea.PasteMsg{Content: clip}) {
			t.Errorf("paste key %d: Twin was sent %v, want one paste of the clipboard", i, got)
		}
		if _, pastes := translated(evs); pastes != 1 {
			t.Errorf("paste key %d: %d pastes", i, pastes)
		}
	}
	if reads != len(paste) {
		t.Errorf("the clipboard was read %d times for %d pastes", reads, len(paste))
	}
	for _, e := range paste[1] {
		if a.win.EventFn(&e); e.Type == gui.EventKeyDown && !e.IsHandled {
			t.Error("the paste key is not consumed")
		}
	}
	clip = ""
	if got := through(a, s, paste[0]); len(got) != 0 {
		t.Errorf("an empty clipboard: Twin was sent %v", got)
	}
	// Too much is not pasted, and not cut: Twin is told to say so.
	clip = strings.Repeat("é", pasteMax/2)
	if got := through(a, s, paste[0]); len(got) != 1 || got[0] != (tea.PasteMsg{Content: clip}) || len(s.noticed()) != 0 {
		t.Errorf("a clipboard of %d bytes: Twin was sent %d messages and told %q, want it pasted", len(clip), len(got), s.noticed())
	}
	clip += "x"
	if got := through(a, s, paste[0]); len(got) != 0 || !slices.Equal(s.noticed(), []string{"Paste: the clipboard holds more than 256 KiB"}) {
		t.Errorf("a clipboard of %d bytes: Twin was sent %d messages and told %q, want a notice and no paste", len(clip), len(got), s.noticed())
	}
	if pasteMax != 256<<10 {
		t.Errorf("a paste may be %d bytes", pasteMax)
	}
	clip = "x"
	for _, key := range []string{"ctrl+v", "insert", "ctrl+insert", "ctrl+shift+insert", "alt+shift+v", "ctrl+alt+shift+v", "V"} {
		evs, err := usKeyboard.press(key)
		if err != nil {
			t.Fatal(err)
		}
		if got := keysOf(through(a, s, evs)); !slices.Equal(got, []string{key}) {
			t.Errorf("%s: Twin was sent %q, want the key", key, got)
		}
	}
	// The middle button is a click, not a paste of the selection.
	got := through(a, s, []gui.Event{
		{Type: gui.EventMouseDown, MouseX: 20, MouseY: 20, MouseButton: gui.MouseMiddle},
		{Type: gui.EventMouseUp, MouseX: 20, MouseY: 20, MouseButton: gui.MouseMiddle},
	})
	if len(got) != 2 {
		t.Fatalf("a middle click: Twin was sent %v", got)
	}
	if click, ok := got[0].(tea.MouseClickMsg); !ok || click.Button != tea.MouseMiddle {
		t.Errorf("a middle click: Twin was sent %v", got)
	}

	// Copy: the session's Clipboard is the window's, set on the window's thread.
	var copied []string
	a.win.SetClipboardFn(func(text string) { copied = append(copied, text) })
	if err := a.copy("/some/path"); err != nil || len(copied) != 0 {
		t.Fatalf("copy: %v, and the clipboard is %q before the window's loop came round", err, copied)
	}
	a.win.FrameFn()
	if !slices.Equal(copied, []string{"/some/path"}) {
		t.Errorf("the clipboard was set to %q", copied)
	}
	a.loopEnded()
	if err := a.copy("late"); err == nil {
		t.Error("copy after the window's loop ended reports nothing")
	}
}

// imePlatform is a backend's side of the input method: what go-gui tells it. Of the rest
// of a backend it has only what go-gui calls for a window like this one; any other call
// is a fault of the test (a nil pointer).
type imePlatform struct {
	gui.NativePlatform
	starts, stops int
	rect          [4]int32
}

func (p *imePlatform) IMEStart()                                        { p.starts++ }
func (p *imePlatform) IMEStop()                                         { p.stops++ }
func (p *imePlatform) IMESetRect(x, y, w, h int32)                      { p.rect = [4]int32{x, y, w, h} }
func (p *imePlatform) ShowSoftKeyboard(gui.KeyboardKind, bool)          {}
func (p *imePlatform) HideSoftKeyboard()                                {}
func (p *imePlatform) SetSystemAppearanceCallback(func(gui.Appearance)) {}
func (p *imePlatform) A11yInit(func(action, index int))                 {}
func (p *imePlatform) A11ySync([]gui.A11yNode, int, int)                {}
func (p *imePlatform) A11yDestroy()                                     {}

// An input method: it is on while the grid has the keyboard, with its place at the first
// cell of the last row; what it commits is typed, a key press for each grapheme cluster,
// never a key press Twin would read as a key's name, and not a paste; what it shows while
// composing is not Twin's. Then Twin itself: a commit of "delete" on a file goes into the
// quick search and the file stays, one of "enter" in a prompt is typed into it, and a
// commit of several characters goes into the quick search and into a field, whole and once.
func TestIMECommit(t *testing.T) {
	commit := func(text string) gui.Event {
		return gui.Event{Type: gui.EventChar, CharCode: uint32([]rune(text)[0]), IMEText: text}
	}
	// What is committed is typed a grapheme cluster at a time, as a terminal sends it:
	// never one key press with the whole text, which Twin would read as a key of that name.
	family, accented, flag, niqqud := "👨\u200d👩\u200d👧", "e\u0301", "🇮🇱", "שָׁ"
	for _, tc := range []struct {
		text string
		want []string // The text of each key press
	}{
		{"日本語", []string{"日", "本", "語"}},
		{"あ", []string{"あ"}},
		{"한국어 입력", []string{"한", "국", "어", " ", "입", "력"}},
		{"a\x1b[31m\r\nb\x00\u0085c\ufffd", []string{"a", "[", "3", "1", "m", "b", "c"}}, // No control character is typed
		{"x", []string{"x"}},
		{"delete", []string{"d", "e", "l", "e", "t", "e"}},
		{"Enter", []string{"E", "n", "t", "e", "r"}},
		{"ctrl+q", []string{"c", "t", "r", "l", "+", "q"}},
		{family, []string{family}}, // An emoji sequence joined by ZWJ is one cluster
		{"a" + family + accented + flag + niqqud + "!", []string{"a", family, accented, flag, niqqud, "!"}},
	} {
		msgs, pastes := translated([]gui.Event{commit(tc.text)})
		var texts []string
		for _, m := range msgs {
			texts = append(texts, m.Text)
			r := []rune(m.Text)
			switch {
			case len(r) > 1 && m.Code != tea.KeyExtended, len(r) == 1 && m.Code != unicode.ToLower(r[0]):
				t.Errorf("a commit of %q: the key press of %q has Code %q", tc.text, m.Text, m.Code)
			case m.Text == " " && m.String() != "space", m.Text != " " && m.String() != m.Text:
				t.Errorf("a commit of %q: Twin reads the key press of %q as %q", tc.text, m.Text, m.String())
			case m.BaseCode != 0 || m.Mod&^tea.ModShift != 0:
				t.Errorf("a commit of %q: the key press of %q is %+v", tc.text, m.Text, m)
			}
		}
		if !slices.Equal(texts, tc.want) || pastes != 0 {
			t.Errorf("a commit of %q: Twin is sent key presses of %q, want %q", tc.text, texts, tc.want)
		}
	}
	// No commit is a key of Twin's by its name: of every name Twin knows and every key it
	// binds, committed as text, each key press is one character read as that character (a
	// space as the Space key, which typing one is). Only a name that is one character
	// reads as itself, and that is the character typed.
	for _, name := range slices.Concat(twin.KeyNames(), twin.BoundKeys(), []string{"ctrl+q", "alt+c", "shift+f8", "Delete", "ENTER", "esc", " ", "space"}) {
		msgs, _ := translated([]gui.Event{commit(name)})
		if len(msgs) != utf8.RuneCountInString(name) {
			t.Errorf("a commit of %q is %d key presses: %q", name, len(msgs), spelled(msgs))
		}
		for _, m := range msgs {
			if got := m.String(); utf8.RuneCountInString(m.Text) != 1 || got != m.Text && (m.Text != " " || got != "space") {
				t.Errorf("a commit of %q: a key press with text %q that Twin reads as %q", name, m.Text, got)
			}
		}
	}
	// A space typed is the Space key with its text, as Twin gets it from a terminal.
	space, _ := usKeyboard.press("space")
	if m := oneTyped(t, "space", space, nil); m != (tea.KeyPressMsg{Code: tea.KeySpace, Text: " "}) || m.String() != "space" {
		t.Errorf("a space typed is %+v, read as %q", m, m.String())
	}
	for _, text := range []string{"\r", "\t", "\x1b", "\x7f", "\ufffd", "\n\n"} {
		if msgs, _ := translated([]gui.Event{commit(text)}); len(msgs) != 0 {
			t.Errorf("a commit of %q: Twin is sent %q", text, spelled(msgs))
		}
	}
	// A commit is not the character of a key that went down before and typed nothing.
	evs := []gui.Event{{Type: gui.EventKeyDown, KeyCode: gui.KeyA}, {Type: gui.EventKeyUp, KeyCode: gui.KeyA}, commit("ש")}
	if msgs, _ := translated(evs); len(msgs) != 1 || msgs[0].BaseCode != 0 {
		t.Errorf("a commit after a key that typed nothing: %+v", msgs)
	}

	s := newFakeSession(twin.Frame{})
	a := fakeApp(t, s, 800, 600)
	plat := &imePlatform{}
	a.win.SetNativePlatform(plat)
	a.win.TestRender(nil)
	if plat.starts != 1 || plat.stops != 0 {
		t.Errorf("with the grid focused the input method was started %d times and stopped %d", plat.starts, plat.stops)
	}
	m := a.r.m
	if want := [4]int32{0, int32((a.rows - 1) * m.cellH), int32(m.cellW), int32(m.cellH)}; plat.rect != want || a.rows < 10 {
		t.Errorf("the input method's place is %v, want the first cell of the last of %d rows, %v", plat.rect, a.rows, want)
	}
	for range 3 {
		a.win.TestRender(nil)
	}
	if plat.starts != 1 || plat.stops != 0 {
		t.Errorf("after more frames the input method was started %d times and stopped %d", plat.starts, plat.stops)
	}
	resizeWindow(a, 800, 300)
	if want := int32((a.rows - 1) * m.cellH); plat.rect[1] != want || plat.rect[1] > 300 {
		t.Errorf("after a resize the input method's place is %v, want row %d", plat.rect, a.rows-1)
	}
	got := through(a, s, []gui.Event{
		{Type: gui.EventIMEComposition, IMEText: "にほ", IMEStart: 2},
		commit("日本"),
		{Type: gui.EventIMEComposition},
	})
	if !slices.Equal(got, []tea.Msg{tea.KeyPressMsg{Code: '日', Text: "日"}, tea.KeyPressMsg{Code: '本', Text: "本"}}) {
		t.Errorf("a composition and its commit: Twin was sent %v", got)
	}
	if found := a.win.TestFindings(gui.DebugAll); len(found) > 0 {
		t.Errorf("go-gui's checks of the window: %v", found)
	}

	isolate(t)
	for _, name := range []string{"delete-me.txt", "zzz.txt", "日本語.txt"} {
		if err := os.WriteFile(name, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	status := func(l *live) string { return l.rowText(l.a.rows-2, 0, l.a.cols) }
	runLive(t, 1000, 400, []step{
		{name: "the listing", when: func(l *live) bool { return l.inBoth("zzz.txt") }, do: func(l *live) {
			l.press(t, "down") // Onto the first file
		}},
		{name: "the cursor on a file", when: func(l *live) bool { return strings.HasPrefix(status(l), " delete-me.txt |") }, do: func(l *live) {
			l.send(commit("delete")) // The word, not the key: the file stays
		}},
		{name: "the word in the quick search", when: func(l *live) bool { return l.shows("Search: delete ") }, do: func(l *live) {
			if got := status(l); !strings.HasPrefix(got, " Search: delete  delete-me.txt |") {
				t.Errorf("after a commit of \"delete\" the status line is %q", got)
			}
			if _, err := os.Stat("delete-me.txt"); err != nil {
				t.Errorf("a commit of \"delete\" with the cursor on a file: %v", err)
			}
			l.press(t, "esc")
			l.send(commit("日本")) // Several characters, whole
		}},
		{name: "the commit in the quick search", when: func(l *live) bool { return l.shows("Search: 日本 ") }, do: func(l *live) {
			if got := status(l); !strings.HasPrefix(got, " Search: 日本  日本語.txt |") {
				t.Errorf("after the commit the status line is %q", got)
			}
			l.press(t, "esc")
			l.press(t, "f7")
		}},
		{name: "the prompt", when: func(l *live) bool { return l.shows("Create folder:") }, do: func(l *live) {
			l.send(commit("half"))
			l.send(commit("enter")) // Typed, not the answer
		}},
		{name: "the word in the field", when: func(l *live) bool { return l.shows("Create folder: halfenter") }, do: func(l *live) {
			l.press(t, "esc")
			l.press(t, "f7")
		}},
		{name: "the prompt again, empty", when: func(l *live) bool { return l.shows("Create folder:") && !l.shows("halfenter") }, do: func(l *live) {
			l.send(commit("新しい"))
			l.send(commit("フォルダ"))
		}},
		{name: "the commits in the field", when: func(l *live) bool { return l.shows("Create folder: 新しいフォルダ") }, do: func(l *live) {
			l.press(t, "enter")
		}},
		{name: "the folder", when: func(l *live) bool { return !l.shows("Create folder:") && l.shows("新しいフォルダ") }},
	})
	if info, err := os.Stat("新しいフォルダ"); err != nil || !info.IsDir() {
		t.Errorf("the folder named by the commits was not made: %v", err)
	}
	for _, name := range []string{"half", "halfenter"} {
		if _, err := os.Stat(name); err == nil {
			t.Errorf("a commit of \"enter\" in the prompt made the folder %q", name)
		}
	}
	if _, err := os.Stat("delete-me.txt"); err != nil {
		t.Errorf("the file the cursor was on is gone: %v", err)
	}
}
