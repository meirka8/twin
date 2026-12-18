package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
)

// allKinds are the families every property is checked for.
var allKinds = []shellKind{shellUnknown, shellPOSIX, shellBash, shellFish}

func TestShellFamily(t *testing.T) {
	for program, want := range map[string]shellKind{
		"/bin/sh":            shellPOSIX,
		"dash":               shellPOSIX,
		"/usr/bin/ash":       shellPOSIX,
		"/bin/busybox":       shellPOSIX,
		"yash":               shellPOSIX,
		"posh":               shellPOSIX,
		"rbash":              shellPOSIX,
		"ksh93":              shellPOSIX,
		"/bin/mksh":          shellPOSIX,
		"oksh":               shellPOSIX,
		"":                   shellUnknown,
		"/usr/bin/nu":        shellUnknown,
		"/usr/bin/xonsh":     shellUnknown,
		"/opt/fishy":         shellUnknown,
		"/bin/bash":          shellBash,
		"-bash":              shellBash,
		"bash5.2":            shellBash,
		"/usr/local/bin/zsh": shellBash,
		"zsh-5.9":            shellBash,
		"/usr/bin/fish":      shellFish,
		"-fish":              shellFish,
	} {
		if got := shellFamily(program); got != want {
			t.Errorf("shellFamily(%q) = %v, want %v", program, got, want)
		}
	}
}

// TestQuoteFor pins the text each family gets.
func TestQuoteFor(t *testing.T) {
	type want struct{ unknown, posix, bash, fish string } // "!" means refused
	for _, c := range []struct {
		in     string
		asName bool
		want   want
	}{
		{"", false, want{"''", "''", "''", "''"}},
		{"plain.txt", false, want{"'plain.txt'", "'plain.txt'", "'plain.txt'", "'plain.txt'"}},
		{"a b", false, want{"'a b'", "'a b'", "'a b'", "'a b'"}},
		{"it's", false, want{"!", `'it'\''s'`, `'it'\''s'`, `'it'\''s'`}},
		{"'", false, want{"!", `\'`, `\'`, `\'`}},
		{"''x", false, want{"!", `\'\''x'`, `\'\''x'`, `\'\''x'`}},
		{`say "hi"`, false, want{`'say "hi"'`, `'say "hi"'`, `'say "hi"'`, `'say "hi"'`}},
		{`back\slash`, false, want{"!", `'back\slash'`, `'back\slash'`, `'back'\\'slash'`}},
		{`\'`, false, want{"!", `'\'\'`, `'\'\'`, `\\\'`}},
		{"$(x)", false, want{"'$(x)'", "'$(x)'", "'$(x)'", "'$(x)'"}},
		{"`x`", false, want{"'`x`'", "'`x`'", "'`x`'", "'`x`'"}},
		{"$HOME", false, want{"'$HOME'", "'$HOME'", "'$HOME'", "'$HOME'"}},
		{"~u", false, want{"'~u'", "'~u'", "'~u'", "'~u'"}},
		{"=ls", false, want{"'=ls'", "'=ls'", "'=ls'", "'=ls'"}},
		{"!", false, want{"'!'", "'!'", "'!'", "'!'"}},
		{"!!", false, want{"'!!'", "'!!'", "'!!'", "'!!'"}},
		{"#c", false, want{"'#c'", "'#c'", "'#c'", "'#c'"}},
		{"{a,b}", false, want{"'{a,b}'", "'{a,b}'", "'{a,b}'", "'{a,b}'"}},
		{"*?[x]", false, want{"'*?[x]'", "'*?[x]'", "'*?[x]'", "'*?[x]'"}},
		{"a;b|c&d>e<f", false, want{"'a;b|c&d>e<f'", "'a;b|c&d>e<f'", "'a;b|c&d>e<f'", "'a;b|c&d>e<f'"}},
		{"-rf", true, want{"'./-rf'", "'./-rf'", "'./-rf'", "'./-rf'"}},
		{"-rf", false, want{"'-rf'", "'-rf'", "'-rf'", "'-rf'"}},
		{"x-", true, want{"'x-'", "'x-'", "'x-'", "'x-'"}},
		{"résumé 日本", false, want{"'résumé 日本'", "'résumé 日本'", "'résumé 日本'", "'résumé 日本'"}},
		{"a\nb", false, want{"!", "!", `'a'$'\x0a''b'`, `'a'\X0a'b'`}},
		{"\t", false, want{"!", "!", `$'\x09'`, `\X09`}},
		{"\x1b[31m", false, want{"!", "!", `$'\x1b''[31m'`, `\X1b'[31m'`}},
		{"\xff", false, want{"!", "!", `$'\xff'`, `\Xff`}},
		{"a\xff\xfe'b", false, want{"!", "!", `'a'$'\xff\xfe'\''b'`, `'a'\Xff\Xfe\''b'`}},
		{"a\xe2\x80\xaeb", false, want{"!", "!", `'a'$'\xe2\x80\xae''b'`, `'a'\Xe2\X80\Xae'b'`}},
		{"\xef\xbf\xbd", false, want{"!", "!", `$'\xef\xbf\xbd'`, `\Xef\Xbf\Xbd`}},
		{"\x7f", false, want{"!", "!", `$'\x7f'`, `\X7f`}},
		{"-\n", true, want{"!", "!", `'./-'$'\x0a'`, `'./-'\X0a`}},
		{"1\x01a", false, want{"!", "!", `'1'$'\x01''a'`, `'1'\X01'a'`}},
	} {
		for k, w := range map[shellKind]string{
			shellUnknown: c.want.unknown, shellPOSIX: c.want.posix, shellBash: c.want.bash, shellFish: c.want.fish,
		} {
			got, err := quoteFor(k, c.in, c.asName)
			if w == "!" {
				want := errShellEscapes
				if k == shellUnknown {
					want = errShellUnknown
				}
				if !errors.Is(err, want) {
					t.Errorf("quoteFor(%v, %q) = %q, %v; want %v", k, c.in, got, err, want)
				}
				continue
			}
			if err != nil || got != w {
				t.Errorf("quoteFor(%v, %q, %v) = %q, %v; want %q", k, c.in, c.asName, got, err, w)
			}
		}
	}
}

func TestQuoteForRefusesNUL(t *testing.T) {
	for _, k := range allKinds {
		if _, err := quoteFor(k, "a\x00b", false); !errors.Is(err, errShellNUL) {
			t.Errorf("%v: err = %v, want errShellNUL", k, err)
		}
	}
}

func TestQuoteWords(t *testing.T) {
	got, err := quoterFor("/bin/bash").quoteWords([]string{"-a", "b c", "it's"}, true)
	if want := `'./-a' 'b c' 'it'\''s'`; err != nil || got != want {
		t.Errorf("quoteWords = %q, %v; want %q", got, err, want)
	}
	_, err = quoterFor("/usr/bin/dash").quoteWords([]string{"ok", "bad\n"}, true)
	if !errors.Is(err, errShellEscapes) || !strings.Contains(err.Error(), `"bad\n" cannot be typed for dash: `) {
		t.Errorf("quoteWords err = %v, want the word and the program named, and errShellEscapes", err)
	}
	_, err = quoterFor("/usr/bin/nu").quoteWords([]string{"it's"}, false)
	if !errors.Is(err, errShellUnknown) || !strings.Contains(err.Error(), "cannot be typed for nu: ") {
		t.Errorf("quoteWords err = %v, want the program named and errShellUnknown", err)
	}
}

// TestUnquoteWord reads back what a user types, and refuses what it cannot be sure of.
func TestUnquoteWord(t *testing.T) {
	for _, c := range []struct {
		k    shellKind
		in   string
		want string
		ok   bool
	}{
		{shellBash, `Doc`, "Doc", true},
		{shellBash, `My\ Do`, "My Do", true},
		{shellBash, `'My Do`, "My Do", true},
		{shellBash, `"My Do`, "My Do", true},
		{shellBash, `"a\"b\c"`, `a"b\c`, true},
		{shellBash, `'Documents and 'x`, "Documents and x", true},
		{shellBash, `'it'\''s'`, "it's", true},
		{shellBash, `$'\x41\x4'z`, "A\x04z", true},
		{shellBash, `'a'$'\x01''b'`, "a\x01b", true},
		{shellBash, `'a''b'`, "", false}, // a'b in zsh with RC_QUOTES, ab elsewhere
		{shellPOSIX, `'a''b'`, "", false},
		{shellBash, `$'\n'`, "", false},
		{shellBash, `$HOME/x`, "", false},
		{shellBash, `"$HOME"`, "", false},
		{shellBash, `"a!b"`, "", false},
		{shellBash, `~/x`, "", false},
		{shellBash, `*.go`, "", false},
		{shellBash, `a\`, "a", true},
		{shellPOSIX, `$'\x41'`, "", false},
		{shellUnknown, `'a b'c`, "a bc", true},
		{shellUnknown, `a\ b`, "", false},
		{shellUnknown, `"a"`, "", false},
		{shellFish, `'it'\''s'`, "it's", true},
		{shellFish, `'it\'s'`, "it's", true},
		{shellFish, `'a\b'`, `a\b`, true},
		{shellFish, `a\ b\Xff\x41`, "a b\xffA", true},
		{shellFish, `\xff`, "", false}, // fish 3 refuses \x past ASCII
		{shellFish, `\x80`, "", false},
		{shellFish, `\n`, "", false},
		{shellFish, `"a\$b"`, "a$b", true},
		{shellFish, `"a$b"`, "", false},
		{shellFish, `"$(x)"`, "", false},
		{shellFish, `"(x)"`, "(x)", true},
		{shellFish, `%self`, "", false},
	} {
		got, ok := unquoteWord(c.k, c.in)
		if ok != c.ok || ok && got != c.want {
			t.Errorf("unquoteWord(%v, %q) = %q, %v; want %q, %v", c.k, c.in, got, ok, c.want, c.ok)
		}
	}
}

// TestInsertionAt holds where a quoted word may go: the audit's three lines are refused.
func TestInsertionAt(t *testing.T) {
	for _, c := range []struct {
		k             shellKind
		line          string
		cursor        int // -1: the end
		before, after string
		refused       string // what the error says, "" when allowed
	}{
		{shellBash, `ls \`, -1, "", "", "after a \\"},
		{shellBash, `echo "`, -1, "", "", "inside a quote"},
		{shellBash, `printf %s $`, -1, "", "", "after a $"},
		{shellFish, `ls \`, -1, "", "", "after a \\"},
		{shellFish, `echo "`, -1, "", "", "inside a quote"},
		{shellFish, `printf %s $`, -1, "", "", "after a $"},
		{shellPOSIX, `printf %s $`, -1, "", "", "after a $"},
		{shellBash, `echo 'a`, -1, "", "", "inside a quote"},
		{shellBash, `echo $'a\'`, -1, "", "", "inside a quote"},
		{shellBash, `echo $'a\''`, -1, " ", "", ""},
		{shellPOSIX, `echo $'a\''`, -1, "", "", "may read either way"},
		{shellUnknown, `echo $'a'`, -1, "", "", "may read either way"},
		{shellFish, `echo 'a\'`, -1, "", "", "inside a quote"},
		{shellFish, `echo 'a\\'`, -1, " ", "", ""},
		{shellBash, `echo 'a\'`, -1, " ", "", ""},
		{shellBash, "echo `ls ", -1, "", "", "inside backquotes"},
		{shellFish, "echo `ls ", -1, "", "", ""},
		{shellBash, `echo "$`, -1, "", "", "inside a quote"},
		{shellBash, `echo \$`, -1, " ", "", ""},
		{shellBash, `echo \\`, -1, " ", "", ""},
		{shellBash, `echo 'it''s`, -1, "", "", "inside a quote"}, // RC_QUOTES or not
		{shellBash, `echo 'it'''`, -1, " ", "", ""},
		{shellBash, ``, 0, "", "", ""},
		{shellBash, `ls `, -1, "", "", ""},
		{shellBash, `ls`, -1, " ", "", ""},
		{shellBash, `ls;`, -1, " ", "", ""},
		{shellBash, `ls xy`, 4, "", "", "inside a word"},
		{shellBash, `rm abcdef`, 6, "", "", "inside a word"},
		{shellFish, `rm 'a'b`, 6, "", "", "inside a word"},
		{shellBash, `rm ab|cd`, 5, " ", " ", ""}, // Before an operator: a word of its own
		{shellBash, `rm ab;`, 5, " ", " ", ""},
		{shellBash, `X=`, -1, "", "", ""},
		{shellBash, `cmd --file=`, -1, "", "", ""},
		{shellBash, `PATH=/bin:`, -1, "", "", ""},
		{shellFish, `cmd --file=`, -1, "", "", ""},
		{shellBash, `X= `, -1, "", "", ""},
		{shellBash, `X=y`, 2, "", "", "inside a word"},
		{shellBash, `echo '='`, -1, " ", "", ""}, // A quoted "=" is no assignment
		{shellBash, `ls 'x'`, 3, "", " ", ""},
		{shellBash, `ls  y`, 3, "", "", ""},
		{shellBash, `日本 x`, 2, " ", "", ""},
		{shellBash, `ls`, 3, "", "", "outside the line"},
		{shellBash, `ls`, -2, "", "", "outside the line"},
	} {
		cursor := c.cursor
		if cursor == -1 {
			cursor = utf8.RuneCountInString(c.line)
		}
		q := shellQuoter{kind: c.k, program: "sh"}
		before, after, err := q.insertionAt(c.line, cursor)
		if c.refused != "" {
			if !errors.Is(err, errNoInsertHere) || !strings.Contains(err.Error(), c.refused) {
				t.Errorf("%v insertionAt(%q, %d) = %v; want refused: %s", c.k, c.line, cursor, err, c.refused)
			}
			continue
		}
		if err != nil || before != c.before || after != c.after {
			t.Errorf("%v insertionAt(%q, %d) = %q, %q, %v; want %q, %q", c.k, c.line, cursor, before, after, err, c.before, c.after)
		}
	}
}

func TestWordAt(t *testing.T) {
	for _, c := range []struct {
		k     shellKind
		line  string
		start int // -1: no word
	}{
		{shellBash, `cat Doc`, 4},
		{shellBash, `cat 'My Do`, 4},
		{shellBash, `cat "a b" 'c d`, 10},
		{shellBash, `cat a\ b`, 4},
		{shellBash, `cat >out`, 5},
		{shellBash, `ls;cd sub/日本`, 6},
		{shellBash, `日本 x`, 3},
		{shellBash, `cat `, -1},
		{shellBash, ``, -1},
		{shellBash, "echo `ls x", -1},
		{shellPOSIX, `echo $'a' b`, -1},
		{shellBash, `echo $'a b`, 5},
		{shellFish, `cat 'a\' b`, 4},
		{shellFish, "echo `ls x", 9},
	} {
		q := shellQuoter{kind: c.k, program: "sh"}
		start, ok := q.wordAt(c.line, utf8.RuneCountInString(c.line))
		if c.start == -1 && ok || c.start != -1 && (!ok || start != c.start) {
			t.Errorf("%v wordAt(%q) = %d, %v; want %d", c.k, c.line, start, ok, c.start)
		}
	}
	// A word found reads back through unquote.
	q := quoterFor("zsh")
	line := `ls 'My Doc'u`
	start, ok := q.wordAt(line, len(line))
	if got, uok := q.unquote(line[start:]); !ok || !uok || got != "My Docu" {
		t.Errorf("wordAt then unquote = %q, %v, %v", got, ok, uok)
	}
}

func TestCommonPrefix(t *testing.T) {
	for _, c := range []struct {
		names []string
		want  string
	}{
		{nil, ""},
		{[]string{"abc"}, "abc"},
		{[]string{"abc", "abd", "ab"}, "ab"},
		{[]string{"é1", "è2"}, ""}, // same first byte, different characters
		{[]string{"日本a", "日本b"}, "日本"},
		{[]string{"a\xe2x", "a\xe2\x80\xae"}, "a"}, // an invalid byte is not the start of a rune
		{[]string{"a\xffx", "a\xffy"}, "a\xff"},
	} {
		if got := commonPrefix(c.names); got != c.want {
			t.Errorf("commonPrefix(%q) = %q, want %q", c.names, got, c.want)
		}
	}
}

// checkQuoted holds the properties of every quoting: a text field keeps it unchanged (set or
// pasted), it is valid UTF-8 with nothing unsafeRune names, it reads back as the word, and a
// word holding it is the whole of it, with nothing left open for an insertion after it.
func checkQuoted(t *testing.T, k shellKind, s string, asName bool) {
	t.Helper()
	q, err := quoteFor(k, s, asName)
	escapes := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		escapes = escapes || needsBytes(r, size)
		i += size
	}
	switch {
	case strings.IndexByte(s, 0) >= 0:
		if !errors.Is(err, errShellNUL) {
			t.Fatalf("%v %q: err = %v, want errShellNUL", k, s, err)
		}
		return
	case k == shellUnknown && (escapes || strings.ContainsAny(s, `'\`)):
		if !errors.Is(err, errShellUnknown) {
			t.Fatalf("%v %q: err = %v, want errShellUnknown", k, s, err)
		}
		return
	case k == shellPOSIX && escapes:
		if !errors.Is(err, errShellEscapes) {
			t.Fatalf("%v %q: err = %v, want errShellEscapes", k, s, err)
		}
		return
	case err != nil:
		t.Fatalf("%v %q: %v", k, s, err)
	}
	if !utf8.ValidString(q) {
		t.Fatalf("%v %q: quoted %q is not valid UTF-8", k, s, q)
	}
	for i := 0; i < len(q); {
		r, size := utf8.DecodeRuneInString(q[i:])
		if needsBytes(r, size) {
			t.Fatalf("%v %q: quoted %q holds %U", k, s, q, r)
		}
		i += size
	}
	in := textinput.New()
	in.SetValue(q)
	if in.Value() != q {
		t.Fatalf("%v %q: SetValue(%q) keeps %q", k, s, q, in.Value())
	}
	in.SetValue("")
	in.Focus()
	in, _ = in.Update(tea.PasteMsg{Content: q})
	if in.Value() != q {
		t.Fatalf("%v %q: paste of %q keeps %q", k, s, q, in.Value())
	}
	want := s
	if asName && strings.HasPrefix(s, "-") {
		want = "./" + s
	}
	if got, ok := unquoteWord(k, q); !ok || got != want {
		t.Fatalf("%v %q: unquoteWord(%q) = %q, %v", k, s, q, got, ok)
	}
	sh := shellQuoter{kind: k, program: "sh"}
	line := "cmd " + q
	if start, ok := sh.wordAt(line, utf8.RuneCountInString(line)); !ok || start != 4 {
		t.Fatalf("%v %q: wordAt(%q) = %d, %v; want the whole quoting", k, s, line, start, ok)
	}
	if _, _, err := sh.insertionAt(line, utf8.RuneCountInString(line)); err != nil {
		t.Fatalf("%v %q: insertionAt after %q: %v", k, s, line, err)
	}
}

// hostileWords are the names the round trips start from.
var hostileWords = []string{
	"", "plain", "a b", "it's", "'", "''", "'''x'''", `"`, `\`, `\\'`, `$(touch pwned)`,
	"`touch pwned`", "$HOME", "${HOME}", "~", "~root", "=ls", "!", "!!", "!$", "!-1", "^a^b",
	"#", "a #b", "{a,b}", "{1..3}", "*", "?", "[a]", "a;b", "a|b", "a&b", "a>b", "<a", "(a)",
	"-rf", "--", "-", "x=1", "%1", "%self", "foo.txt", "...", "a/b", "\n", "a\nb\n", "\r", "\t",
	"\x1b[31mred", "\x7f", "\x01", "\xff", "\xc3", "\xe2\x80", "a\xe2\x80\xaeb", "\xe2\x81\xa6x\xe2\x81\xa9",
	"\xef\xbf\xbd", "\xf4\x8e\xbb\xae", "\xd8\x80", "\xc2\x85", "résumé", "日本語", "😀👍🏽", "a\xe2\x80\x8db",
	"\\x41", `\X41`, "$'\\x41'", "\"$x\"", "' ; touch pwned ; '", "a'$'\\x0a'",
	"\x1bP+q\x1b\\", "\xc2\xa0", "a\\", "x\\'", "*.go\nrm -rf ~", "a''b", "é\\", "表\\'",
}

func TestBareWord(t *testing.T) {
	tests := []struct {
		s      string
		asName bool
		fish   string // "" for quoted
		bash   string // bash and POSIX shells: a "/" too
	}{
		{s: "./compress", fish: "./compress", bash: "./compress"},
		{s: "compress_videos.py", fish: "compress_videos.py"},
		{s: "compressed/", fish: "compressed/", bash: "compressed/"},
		{s: "a+b@d:e-f", fish: "a+b@d:e-f"},
		{s: "a/b+c@d:e-f", fish: "a/b+c@d:e-f", bash: "a/b+c@d:e-f"},
		{s: "-rf", fish: "-rf"},
		{s: "-rf", asName: true, fish: "./-rf", bash: "./-rf"},
		{s: "../", fish: "../", bash: "../"},
		{s: "2024.txt", fish: "2024.txt"},
		{s: "./2024", fish: "./2024", bash: "./2024"},
		{s: "2024"},   // A descriptor before a redirection
		{s: "1"},      // A descriptor
		{s: "ab,cd"},  // A fish brace before the word would split it
		{s: "a/b,cd"}, // The same
		{s: ""},
		{s: "x=1"},      // An assignment
		{s: "-a=b"},     // unquote reads no "="
		{s: "=ls"},      // zsh's EQUALS
		{s: "%1"},       // fish's job
		{s: "~/x"},      // A tilde
		{s: "a/~b"},     // A tilde, all the same
		{s: "#x"},       // A comment
		{s: "a/#b"},     // zsh's EXTENDED_GLOB
		{s: "a/!b"},     // History
		{s: "a/^b"},     // zsh's EXTENDED_GLOB
		{s: "a/ b"},     // A blank
		{s: "a/*"},      // A glob
		{s: "a/?"},      // A glob
		{s: "a/[a]"},    // A glob
		{s: "a/{a,b}"},  // A brace
		{s: "a/$x"},     // A parameter
		{s: "a/it's"},   // A quote
		{s: `a/a\b`},    // An escape
		{s: "a/a;b"},    // An operator
		{s: "a/a(b)"},   // ksh's @(...)
		{s: "a/résumé"}, // Not ASCII
		{s: "a/a\nb"},   // A control
		{s: "a/a\x00b"}, // A NUL
		{s: "a/\xffab"}, // Not UTF-8
	}
	for _, tt := range tests {
		for k, want := range map[shellKind]string{shellFish: tt.fish, shellBash: tt.bash, shellPOSIX: tt.bash, shellUnknown: ""} {
			got, ok := bareWord(k, tt.s, tt.asName)
			if ok != (want != "") || got != want {
				t.Errorf("%v %q (as name %v): %q, %v; want %q", k, tt.s, tt.asName, got, ok, want)
			}
		}
	}
	// What is bare reads back as itself, as the completion that wrote it reads it next.
	for _, k := range allKinds {
		for _, s := range append(append(hostileWords, randomWords(500)...), randomBareWords(500)...) {
			if got, ok := bareWord(k, s, false); ok {
				if back, unq := unquoteWord(k, got); !unq || back != s {
					t.Errorf("%v %q: bare %q reads back as %q, %v", k, s, got, back, unq)
				}
				if sanitized(got) != got {
					t.Errorf("%v %q: the field would change %q", k, s, got)
				}
			}
		}
	}
}

// bareAt: never zsh or an unknown shell, and only before what ends the word (for fish not
// before "&").
func TestBareAt(t *testing.T) {
	tests := []struct {
		line       string // The word ends before "|" ... or at the end: at is its end
		at         int
		bash, fish bool
	}{
		{line: "ls ab", at: 5, bash: true, fish: true},
		{line: "ls ab x", at: 5, bash: true, fish: true},
		{line: "ls ab\tx", at: 5, bash: true, fish: true},
		{line: "ls ab;x", at: 5, bash: true, fish: true},
		{line: "ls ab|x", at: 5, bash: true, fish: true},
		{line: "(ls ab)", at: 6, bash: true, fish: true},
		{line: "ls ab&x", at: 5, bash: true},     // fish: N&> and N&| redirect
		{line: "cat 20&>out", at: 6, bash: true}, // bash: "&" ends the word
		{line: "echo ab(x)", at: 7},              // extglob, ksh: ab@(x)
		{line: "cat 1>out", at: 5},               // 12>out
		{line: "cat ab<in", at: 6},               // A descriptor too
		{line: "cat abx", at: 6},                 // Joins the word
		{line: "cat ab'x'", at: 6},               // Joins the word
		{line: "ab", at: 3},                      // Past the line
	}
	for _, tt := range tests {
		for _, program := range []string{"bash", "dash", "mksh", "/bin/sh", "fish"} {
			want := tt.bash
			if program == "fish" {
				want = tt.fish
			}
			if got := quoterFor(program).bareAt(tt.line, tt.at); got != want {
				t.Errorf("%s %q at %d: %v", program, tt.line, tt.at, got)
			}
		}
		for _, program := range []string{"zsh", "/usr/bin/zsh5.9", "-zsh", "nu", ""} {
			if quoterFor(program).bareAt(tt.line, tt.at) {
				t.Errorf("%s %q: bare allowed", program, tt.line)
			}
		}
	}
}

func TestQuoteProperties(t *testing.T) {
	for _, k := range allKinds {
		for _, s := range append(hostileWords, randomWords(500)...) {
			checkQuoted(t, k, s, false)
			checkQuoted(t, k, s, true)
		}
	}
}

func FuzzQuoteFor(f *testing.F) {
	for _, s := range hostileWords {
		f.Add(s, false)
	}
	f.Fuzz(func(t *testing.T, s string, asName bool) {
		for _, k := range allKinds {
			checkQuoted(t, k, s, asName)
		}
	})
}

// randomWords makes words of the characters quoting cares about, the same on every run.
func randomWords(n int) []string {
	parts := []string{"a", "Z", "0", " ", "'", `"`, `\`, "$", "`", "!", "#", "~", "=", "-",
		"{", "}", "*", "?", "[", "(", ")", ";", "|", "&", "<", ">", "^", "%", "\n", "\t", "\x01",
		"\x1b", "\x7f", "\xff", "\x80", "\xc3", "é", "日", "\xe2\x80\xae", "\xef\xbf\xbd", "x", "\\x4",
		"41", "/", "."}
	r := rand.New(rand.NewPCG(6, 3))
	words := make([]string, n)
	for i := range words {
		var b strings.Builder
		for range r.IntN(12) {
			b.WriteString(parts[r.IntN(len(parts))])
		}
		words[i] = b.String()
	}
	return words
}

// realShell is a shell the round trip runs, and the family Twin quotes for it.
type realShell struct {
	name   string
	family shellKind
}

var realShells = []realShell{
	{"sh", shellPOSIX}, {"dash", shellPOSIX}, {"ash", shellPOSIX},
	{"ksh", shellPOSIX}, {"mksh", shellPOSIX},
	{"bash", shellBash}, {"zsh", shellBash},
	{"fish", shellFish},
}

// bareWords are words bareWord takes, or is near taking, for the round trips.
var bareWords = []string{
	"./compress", "./compress_videos.py", "compressed/", "compression.log", "a+b,c@d:e", "x=1",
	"-a=b", "./-rf", "v1.2.3", "a:b=c", "@x", "+x", ",x", ":x", "..", "../", "a==b", "a:=b",
	"1a=b", "-", "--", "_", "a/b/c-d_e.f",
}

// randomBareWords makes words of the characters bareWord takes, the same on every run.
func randomBareWords(n int) []string {
	parts := []string{"a", "Z", "0", "_", ".", "/", "-", "+", ",", "@", ":", "="}
	r := rand.New(rand.NewPCG(7, 4))
	words := make([]string, n)
	for i := range words {
		var b strings.Builder
		for range 1 + r.IntN(10) {
			b.WriteString(parts[r.IntN(len(parts))])
		}
		words[i] = b.String()
	}
	return words
}

// requiredShells must be found when TWIN_SHELLS_REQUIRED is set (CI installs them).
var requiredShells = []string{"sh", "dash", "bash", "zsh", "fish", "ksh", "mksh"}

// hostileRC is a startup file per shell. Each writes rc-ran, so a run shows it was read; zsh
// turns on RC_QUOTES and history expansion and makes global aliases of words the round trip
// prints, bash turns on history expansion. The round trip checks each one took effect.
var hostileRC = map[string]string{
	".zshrc": "echo ran >rc-ran\nsetopt rc_quotes bang_hist\n" +
		"alias -g foo.txt=EXPANDED\nalias -g ...=EXPANDED\nalias -g a/b=EXPANDED\n",
	".bashrc":                 "echo ran >rc-ran\nset -H\n",
	"shrc":                    "echo ran >rc-ran\n",
	"config/fish/config.fish": "echo ran >rc-ran\n",
}

// TestQuoteRoundTripRealShells runs printf of every quoted word through each shell found on
// PATH, as Twin runs a command line ($SHELL -ic), non-interactively (-c), and interactively
// reading the lines (-i, stdin), where bash and zsh do history expansion; each with no rc and
// with hostileRC, in a UTF-8 and the C locale. What printf wrote must be x and the word's bytes,
// for the shell's own family and for the plain quoting of shellUnknown.
func TestQuoteRoundTripRealShells(t *testing.T) {
	if os.Getenv("TWIN_SHELLS_REQUIRED") != "" {
		for _, name := range requiredShells {
			if _, err := exec.LookPath(name); err != nil {
				t.Errorf("TWIN_SHELLS_REQUIRED is set and %s is not on PATH", name)
			}
		}
	}
	words := append(append(append([]string{}, hostileWords...), randomWords(300)...), bareWords...)
	words = append(words, randomBareWords(200)...)
	found := 0
	for _, sh := range realShells {
		path, err := exec.LookPath(sh.name)
		if err != nil {
			t.Logf("%s: not found, not tested", sh.name)
			continue
		}
		found++
		for _, rc := range []bool{false, true} {
			for _, mode := range []string{"-ic", "-c", "-i"} {
				for _, locale := range []string{"C.UTF-8", "C"} {
					name := fmt.Sprintf("%s/%s/rc=%v/%s", sh.name, mode, rc, locale)
					t.Run(name, func(t *testing.T) {
						shellRoundTrip(t, sh.name, path, sh.family, mode, rc, locale, words)
					})
				}
			}
		}
	}
	if found == 0 {
		t.Skip("no shell found")
	}
}

func shellRoundTrip(t *testing.T, name, path string, k shellKind, mode string, rc bool, locale string, words []string) {
	dir := t.TempDir()
	for _, sub := range []string{"config/fish", "data", "state", "cache", "out"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for file, text := range hostileRC {
		if !rc {
			text = ""
		}
		if err := os.WriteFile(filepath.Join(dir, file), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	type sent struct {
		word, quoted, file string
	}
	var script strings.Builder
	// Controls, so the round trip is not vacuous: history expansion of the line before, a ''
	// in a quote (RC_QUOTES) and a bare word (a global alias).
	script.WriteString("true\nprintf '%s' \"!!\" >out/hist\n")
	script.WriteString("printf '%s' 'a''b' >out/rcq\n")
	script.WriteString("printf '%s' foo.txt >out/alias\n")
	var cases []sent
	for i, w := range words {
		for _, asName := range []bool{false, true} {
			for _, kind := range []shellKind{k, shellUnknown} {
				q, err := quoteFor(kind, w, asName)
				if err != nil {
					continue // Refusals are TestQuoteProperties's
				}
				want := w
				if asName && strings.HasPrefix(w, "-") {
					want = "./" + w
				}
				file := fmt.Sprintf("out/%d-%v-%v", i, asName, kind)
				// x in front, so no printf takes the word for an option (mksh's took "--"),
				// which also checks that the quoting joins onto text before it.
				fmt.Fprintf(&script, "printf '%%s' x%s >%s\n", q, file)
				cases = append(cases, sent{want, q, file})
			}
			// The bare word, at the start of a word of its own: "#", "~" and the like only
			// mean something there. Its x is an argument before it, and a POSIX shell gets
			// it through set --, so that no printf can take a "-" word for an option.
			bare, ok := bareWord(k, w, asName)
			if !ok || name == "zsh" { // zsh never gets one (bareAt)
				continue
			}
			want := w
			if asName && strings.HasPrefix(w, "-") {
				want = "./" + w
			}
			file := fmt.Sprintf("out/%d-%v-bare", i, asName)
			if k == shellFish {
				fmt.Fprintf(&script, "printf '%%s%%s' x %s >%s\n", bare, file)
			} else {
				fmt.Fprintf(&script, "set -- x %s; printf '%%s%%s' \"$1\" \"$2\" >%s\n", bare, file)
			}
			cases = append(cases, sent{want, bare, file})
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	var cmd *exec.Cmd
	switch mode {
	case "-ic":
		cmd = exec.CommandContext(ctx, path, "-i", "-c", script.String())
	case "-c":
		cmd = exec.CommandContext(ctx, path, "-c", script.String())
	default:
		cmd = exec.CommandContext(ctx, path, "-i")
		cmd.Stdin = strings.NewReader(script.String())
	}
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"), "HOME=" + dir, "ZDOTDIR=" + dir, "ENV=" + filepath.Join(dir, "shrc"),
		"XDG_CONFIG_HOME=" + filepath.Join(dir, "config"), "XDG_DATA_HOME=" + filepath.Join(dir, "data"),
		"XDG_STATE_HOME=" + filepath.Join(dir, "state"), "XDG_CACHE_HOME=" + filepath.Join(dir, "cache"),
		"LC_ALL=" + locale, "TERM=dumb",
	}
	// Its own session (and so its own process group): an interactive shell would otherwise
	// take the terminal of the test. On the timeout the whole group is killed, and Wait gives
	// up on the output after WaitDelay, so a child left holding it cannot hang the test.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	if err := cmd.Run(); err != nil && ctx.Err() != nil {
		t.Fatalf("%v: %v\n%s", cmd.Args[:2], err, output.Bytes())
	}
	read := func(file string) string {
		b, _ := os.ReadFile(filepath.Join(dir, file))
		return string(b)
	}
	interactive := mode != "-c"
	if _, err := os.Stat(filepath.Join(dir, "rc-ran")); rc && interactive && err != nil {
		t.Errorf("the rc file did not run: %v", err)
	}
	if rc && interactive && name == "zsh" {
		if got := read("out/alias"); got != "EXPANDED" {
			t.Errorf("zsh's global alias did not expand a bare word: %q", got)
		}
		if got := read("out/rcq"); got != "a'b" {
			t.Errorf("zsh's RC_QUOTES is not on: %q", got)
		}
	}
	if mode == "-i" && (name == "bash" || name == "zsh") {
		if got := read("out/hist"); got != "true" {
			t.Errorf("history expansion is not on: !! gave %q", got)
		}
	}
	for _, c := range cases {
		got, err := os.ReadFile(filepath.Join(dir, c.file))
		if err != nil || string(got) != "x"+c.word {
			t.Errorf("%q (quoted %s): printed %q, %v\n%s", c.word, c.quoted, got, err, lastLines(output.String(), 5))
		}
	}
}

func lastLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	return strings.Join(lines[max(len(lines)-n, 0):], "\n")
}
