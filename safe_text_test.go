package main

import (
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

func TestSafeText(t *testing.T) {
	for _, c := range []struct{ s, want string }{
		{"plain name.txt", "plain name.txt"},
		{"שלום 日本語 🎉", "שלום 日本語 🎉"},
		{"osc\x1b]52;c;aGk=\x07", "osc?]52;c;aGk=?"},
		{"clear\x1b[2J", "clear?[2J"},
		{"a\rb\nc\bd", "a?b?c?d"},
		{"tab\tname", "tab→name"},
		{"del\x7f", "del?"},
		{"c1\u009b31m", "c1?31m"},
		{"bad\xff\xfe.txt", "bad??.txt"},
		{"rlo\u202etxt.exe", "rlo?txt.exe"},
		{"iso\u2066x\u2069", "iso?x?"},
		{"lrm\u200erlm\u200falm\u061c", "lrm?rlm?alm?"},
		{"ls\u2028ps\u2029", "ls?ps?"},
		{"\u200d", "\u200d"}, // A joiner holds emoji together: it stays
	} {
		if got := safeText(c.s); got != c.want {
			t.Errorf("safeText(%q) = %q, want %q", c.s, got, c.want)
		}
	}
	if got, want := safePreview("a\tb\r\nc\x1b[2J\rd\n"), "a    b\nc?[2J?d\n"; got != want {
		t.Errorf("safePreview = %q, want %q", got, want)
	}
}

// hostileNames are file names that would drive the terminal if drawn as they are.
var hostileNames = []string{
	"osc52\x1b]52;c;cHduZWQ=\x07.txt", // Writes the clipboard
	"title\x1b]0;pwned\x07.txt",       // Sets the window title
	"clear\x1b[2J\x1b[H.txt",          // Clears the screen, moves the cursor home
	"cr\rover.txt",
	"bs\b\b\bx.txt",
	"bell\x07.txt",
	"c1\u009b2J.txt", // CSI as one C1 character
	"bad\xff\xfe.txt",
	"rlo\u202etxt.exe",
	"rlm\u200fls\u2028.txt",
	"tab\tand\nnewline.txt",
}

// sgr matches the escape sequences Twin's styles emit, the only ones a frame may hold.
var sgr = regexp.MustCompile("\x1b\\[[0-9;:]*m")

// assertInert fails if screen holds anything that drives the terminal besides the styles'
// own colour sequences: no other escape, no control character but the line breaks, no C1
// control, bidi override or invalid UTF-8.
func assertInert(t *testing.T, where, screen string) {
	t.Helper()
	for _, line := range strings.Split(sgr.ReplaceAllString(screen, ""), "\n") {
		for i := 0; i < len(line); {
			r, size := utf8.DecodeRuneInString(line[i:])
			if unsafeRune(r, size) {
				t.Errorf("%s: %q reaches the screen, in line %q", where, line[i:i+size], line)
				break
			}
			i += size
		}
	}
}

// Every place that draws a name, a path, an error or a file's text draws it inert.
func TestHostileNamesRenderInert(t *testing.T) {
	base := filepath.Join(t.TempDir(), "dir\x1b[2J\u202e")
	src, dst := filepath.Join(base, "src"), filepath.Join(base, "dst")
	mkdirs(t, base, "src", "dst")
	for _, name := range hostileNames {
		for _, dir := range []string{src, dst} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte("text\x1b]52;c;aGk=\x07 \x1b[2J\u009b\tend\r\n"), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	m := newTestModel(t, src, dst)
	if len(m.leftPane.files) != len(hostileNames)+1 {
		t.Fatalf("listed %d entries, want %d", len(m.leftPane.files), len(hostileNames)+1)
	}

	screen := func(where string, m model) {
		t.Helper()
		assertInert(t, where, m.render())
	}
	screen("panes", m)
	for _, name := range hostileNames {
		m := cursorTo(t, m, name)
		screen("status bar on "+name, m)
		screen("brief, on "+name, send(t, m, alt('t')))
		screen("preview of "+name, send(t, m, alt('v')))
		screen("delete prompt for "+name, send(t, m, alt('d')))
		screen("conflict prompt for "+name, send(t, m, alt('c')))
		mod := m
		mod.reportError(errors.New("open " + filepath.Join(src, name) + ": permission denied"))
		screen("toast about "+name, mod)
		screen("log about "+name, send(t, mod, alt('l')))
	}

	for _, name := range hostileNames { // Copy Path tells the path copied
		next, _ := cursorTo(t, m, name).Update(alt('p'))
		if next.(model).notice == "" {
			t.Fatalf("no notice for Copy Path of %q", name)
		}
		screen("Copy Path notice for "+name, next.(model))
	}

	m.favorites = []string{base, filepath.Join(src, hostileNames[0])}
	m.drives = []string{"/run/media/user/" + hostileNames[2]}
	screen("favorites", send(t, m, alt('f')))
	screen("quick search", send(t, m, tea.PasteMsg{Content: "\x1b]0;x\x07\u202e"}))
}

// Drawing a name safely never changes it: operations act on the real file.
func TestHostileNamesStayRealForOperations(t *testing.T) {
	base := t.TempDir()
	mkdirs(t, base, "src", "dst")
	src, dst := filepath.Join(base, "src"), filepath.Join(base, "dst")
	for _, name := range hostileNames {
		if err := os.WriteFile(filepath.Join(src, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestModel(t, src, dst)
	for _, name := range hostileNames {
		m = send(t, cursorTo(t, m, name), alt('c'))
		if got := readFile(t, filepath.Join(dst, name)); got != name {
			t.Errorf("copy of %q: %q", name, got)
		}
		m = send(t, cursorTo(t, m, name), alt('d'))
		m = send(t, m, key('y'))
		if _, err := os.Lstat(filepath.Join(src, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("delete of %q: %v", name, err)
		}
	}
	if len(m.errLog) > 0 {
		t.Errorf("errors: %v", m.errLog)
	}
}
