package main

// Quoting for the user's shell: names and paths that Twin types into the command line (the
// insert keys, path completion) are quoted here, so the shell hands the command exactly the
// bytes of the name, whatever the name holds. Pure: no I/O.
//
// The rules:
//
//   - The family comes from the program's base name (quoterFor, shellFamily): POSIX (sh, dash,
//     ash, busybox, yash, posh, rbash and the ksh family), bash-like (bash and zsh, whose
//     $'\xNN' gives raw bytes) and fish. Any other shell is unknown: it gets plain single
//     quotes only, and a word that needs anything more is refused (errShellUnknown). ksh93
//     and mksh have $'...', but whether \xNN gives a byte or a character in a UTF-8 locale
//     differs between them and their versions, so they are POSIX: refused rather than guessed.
//   - quote always quotes, never leaves a word bare, even when every character is harmless:
//     zsh expands a global alias (alias -g) on any unquoted word, "foo.txt" or "a/b" included,
//     and an alias or a reserved word applies to a bare word in command position. A quoted
//     word is never an alias, a glob, a tilde, a parameter, a comment, an "=cmd" (zsh's
//     EQUALS), a brace or a history expansion ("!" is quoted by single quotes in bash and zsh
//     even where history expansion is on). The insert keys use quote alone.
//   - bareWord and bareAt are the one exception, for path completion of a word the user
//     typed bare, as bash and fish complete it themselves. A word goes bare only when all of
//     these hold, else it is quoted:
//       - The shell is bash, fish or a POSIX one. Never zsh: a global alias (alias -g) expands
//         any unquoted word, its name may hold "/" ("a/b") and ".", and a common one makes
//         "..." mean "../..", so no test of the word can tell it is safe. Never an unknown
//         shell.
//       - Every byte is an ASCII letter or digit or one of _ . / - + @ : (bareSafe), which
//         each of these shells reads as itself in an unquoted word. No "=" (EQUALS, NAME=...
//         assignments, and unquote does not read one back), no "," (a fish brace open before
//         the word would split there), none of "%" (fish), "~", "#", "!", "^", globs, braces,
//         quotes, "$" or blanks. No non-ASCII text: in a multibyte locale other than UTF-8 a
//         shell can join its last byte to the next character.
//       - Not digits alone: before a redirection they name a descriptor ("2024>out", and
//         fish's "2024&>out").
//       - For bash and POSIX shells, the word holds a "/". An alias or a reserved word applies
//         to a bare word in command position, and telling command position from the line is
//         not reliable ("time -p", "sudo" with an alias ending in a blank, quotes read
//         differently); no alias name holds a "/". fish has no aliases of words (its
//         abbreviations do not expand in -c), so it has no such limit.
//       - What follows the word is the end of the line, a blank, ";", "&", "|" or ")" (for
//         fish not "&", where "N&>" and "N&|" are redirections). Before "(" the word joins it
//         (bash's extglob and ksh read "ab@(x)" as a pattern), before "<" or ">" digits make a
//         descriptor, and anything else joins the word.
//   - Printable text goes in single quotes. A "'" is written \' outside the quotes, and so is a
//     "\" for fish (\\), whose single quotes read both: nothing in a fish quote is ever an
//     escape, so a multibyte locale (GBK, Big5, where fish 3 decodes with mbrtowc and "\" can
//     be a trail byte) cannot join a character to an escape. No empty quoted string is
//     written, so the output never holds '' inside a quoted string, which zsh's RC_QUOTES
//     would read as a quote.
//   - What must not reach the line as itself is written as bytes: invalid UTF-8, the runes
//     unsafeRune names (controls, newline, tab, bidirectional controls, Kitty's
//     placeholder...) and U+FFFD, which a text field drops. bash-like shells get a $'\xNN'
//     segment, fish an unquoted \XNN per byte (fish's byte escape, in fish 3 and 4). Each
//     such segment is closed before the next printable text, so no hex digit is read as part
//     of an escape. A POSIX shell has no such quoting: the word is refused (errShellEscapes),
//     and the user can run the command from a [[menu]] entry, whose %f never goes through the
//     command text.
//   - asName: the word is a file operand, and a leading "-" gets "./" so the command does not
//     take it for an option.
//   - A NUL cannot be in an argument at all (errShellNUL); a file name never holds one.
//
// So every output is printable ASCII plus printable non-ASCII text the name had, all of it
// valid UTF-8 with no control character and no U+FFFD: bubbles' textinput (runeutil.Sanitize,
// on SetValue and on paste) keeps it unchanged, and the line Twin runs is the line shown.
// The command line (6.4) must never set the textinput's CharLimit: a cut quoted word could
// end inside a quote or an escape.
//
// Where a word goes (insertionAt): a quoted word is only a word where the shell reads it
// from the start, so an insertion is refused inside an open quote (', ", $'...', fish's), right
// after an unescaped "\" (which would escape the opening quote) or a "$" (which would make
// $'...' of it), inside backquotes, and, for a POSIX or unknown shell, after a $' anywhere,
// which dash and bash-as-sh read differently. It says whether a space goes before the word
// (not at the start of the line or after a blank) and after it (when text follows that is not
// a blank: `'x''rest'` would be one word, and a quote in zsh's RC_QUOTES). It is refused
// inside a word (a character of a word on both sides of the cursor), which it would split.
// Right after an unquoted "=" or ":" no space goes before it: `X=` then a path assigns the
// path, where `X= 'path'` would run it with X empty.
//
// Partial words (completion): quote's output (and bareWord's) is always a closed, complete
// word. A typed character after it concatenates (`'Documents and 'x` is "Documents and x" in every
// family), so the line stays valid whatever the user types next and a completion never
// leaves a quote open for Enter to fail on. To complete, the caller finds the word before the
// cursor with wordAt (the same reading of quotes as insertionAt), reads it back with unquote,
// takes the longest common prefix of the matches on rune boundaries (commonPrefix: a
// character is never split into escaped bytes) and replaces the whole word by the quoting of
// that prefix (bare where bareAt and bareWord allow it), rather than appending to it.
// unquote takes what quote writes and what a user commonly types (a backslash, single or
// double quotes, $'...' in bash-like shells, a quote left open at the end) and reports false
// for anything it cannot read for sure (an expansion, a glob, a "~", '' inside a quote, which
// zsh's RC_QUOTES reads as a quote): the caller then completes nothing.

import (
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"unicode/utf8"
)

// shellKind is a family of shells that quote alike.
type shellKind int

const (
	shellUnknown shellKind = iota // a shell Twin does not know: plain single quotes only
	shellPOSIX                    // sh, dash, ash, ksh...: single quotes and \'
	shellBash                     // bash and zsh: single quotes, \' and $'\xNN'
	shellFish                     // fish: single quotes, \', \\ and \XNN
)

func (k shellKind) String() string {
	switch k {
	case shellPOSIX:
		return "POSIX"
	case shellBash:
		return "bash-like"
	case shellFish:
		return "fish"
	}
	return "unknown"
}

// shellQuoter quotes for one shell program: its family, and its name for messages.
type shellQuoter struct {
	kind    shellKind
	program string
}

// quoterFor is the quoter of a shell program ($SHELL or [shell] program).
func quoterFor(program string) shellQuoter {
	name := filepath.Base(program)
	if program == "" {
		name = "the shell"
	}
	return shellQuoter{kind: shellFamily(program), program: name}
}

// shellFamily says how the shell program quotes, from its base name: "/usr/bin/zsh",
// "-bash" (a login shell's argv[0]), "ksh93" and "bash5.2" are recognised. A name not
// listed is shellUnknown.
func shellFamily(program string) shellKind {
	name := strings.TrimLeft(filepath.Base(program), "-")
	name = strings.TrimRight(name, "0123456789.-")
	switch name {
	case "bash", "zsh":
		return shellBash
	case "fish":
		return shellFish
	case "sh", "dash", "ash", "busybox", "yash", "posh", "rbash",
		"ksh", "mksh", "lksh", "pdksh", "oksh", "loksh":
		return shellPOSIX
	}
	return shellUnknown
}

// errShellEscapes is a word a POSIX shell cannot be given on a command line.
var errShellEscapes = errors.New("it has characters only an escape can write, and the shell has none; run the command from a [[menu]] entry with %f")

// errShellUnknown is a word that needs more than plain single quotes, for a shell Twin does
// not know.
var errShellUnknown = errors.New("the shell is not one Twin knows how to quote for, and the name has a ', a \\ or a character only an escape can write; run the command from a [[menu]] entry with %f")

// errShellNUL is a word with a NUL byte, which no argument can hold.
var errShellNUL = errors.New("it has a NUL byte, which no command line can hold")

// errNoInsertHere is an insertion where a quoted word would not be read as one word.
var errNoInsertHere = errors.New("a name cannot be typed here")

// needsBytes says whether a rune of a word must be written as escaped bytes: invalid UTF-8
// (size 1), what unsafeRune names, and a real U+FFFD, which textinput drops.
func needsBytes(r rune, size int) bool {
	return unsafeRune(r, size) || r == utf8.RuneError
}

// quote quotes s as one word (see the header comment). asName marks a file operand: a
// leading "-" gets "./". A refusal reads after the name: `"x" cannot be typed for dash: ...`.
func (q shellQuoter) quote(s string, asName bool) (string, error) {
	out, err := quoteFor(q.kind, s, asName)
	if err != nil {
		return "", fmt.Errorf("cannot be typed for %s: %w", q.program, err)
	}
	return out, nil
}

// bareSafe are the bytes besides ASCII letters and digits that a bare word may hold.
const bareSafe = "_./-+@:"

// bareWord is s as a bare word for family k, and false when it must be quoted (see the
// header comment). asName: a leading "-" gets "./", as quote does. zsh never calls it: see
// bareAt.
func bareWord(k shellKind, s string, asName bool) (string, bool) {
	if k == shellUnknown {
		return "", false
	}
	if asName && strings.HasPrefix(s, "-") {
		s = "./" + s
	}
	digits := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !isAlnum(c) && strings.IndexByte(bareSafe, c) < 0 {
			return "", false
		}
		digits = digits && c >= '0' && c <= '9'
	}
	if s == "" || digits {
		return "", false // A descriptor before a redirection
	}
	if k != shellFish && !strings.Contains(s, "/") {
		return "", false // An alias or a reserved word could take it
	}
	return s, true
}

// isZsh reports whether the quoter's program is zsh, which never gets a bare word.
func (q shellQuoter) isZsh() bool {
	return strings.TrimRight(strings.TrimLeft(q.program, "-"), "0123456789.-") == "zsh"
}

// bareAt says whether a bare word may end at rune end of line, for bareWord: the shell is
// one that gets bare words, and what follows ends the word (see the header comment).
func (q shellQuoter) bareAt(line string, end int) bool {
	rs := []rune(line)
	if q.kind == shellUnknown || q.isZsh() || end < 0 || end > len(rs) {
		return false
	}
	if end == len(rs) {
		return true
	}
	ends := " \t;&|)"
	if q.kind == shellFish {
		ends = " \t;|)"
	}
	return strings.ContainsRune(ends, rs[end])
}

// quoteWords quotes each word and joins them with spaces, for inserting a selection. The
// first word that cannot be quoted is the error, named.
func (q shellQuoter) quoteWords(words []string, asName bool) (string, error) {
	out := make([]string, 0, len(words))
	for _, w := range words {
		s, err := q.quote(w, asName)
		if err != nil {
			return "", fmt.Errorf("%q %w", w, err)
		}
		out = append(out, s)
	}
	return strings.Join(out, " "), nil
}

// quoteFor is quote by family.
func quoteFor(k shellKind, s string, asName bool) (string, error) {
	if strings.IndexByte(s, 0) >= 0 {
		return "", errShellNUL
	}
	if asName && strings.HasPrefix(s, "-") {
		s = "./" + s
	}
	if s == "" {
		return "''", nil
	}
	var b strings.Builder
	open := false // A single-quoted string is open
	inBytes := false
	closeQuote := func() {
		if open {
			b.WriteByte('\'')
			open = false
		}
	}
	closeBytes := func() {
		if inBytes {
			if k == shellBash {
				b.WriteByte('\'')
			}
			inBytes = false
		}
	}
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case k == shellUnknown && (needsBytes(r, size) || r == '\'' || r == '\\'):
			return "", errShellUnknown
		case needsBytes(r, size):
			if k == shellPOSIX {
				return "", errShellEscapes
			}
			closeQuote()
			if !inBytes && k == shellBash {
				b.WriteString("$'")
			}
			inBytes = true
			for j := range size {
				if k == shellBash {
					fmt.Fprintf(&b, `\x%02x`, s[i+j])
				} else {
					fmt.Fprintf(&b, `\X%02x`, s[i+j])
				}
			}
		case r == '\'' || r == '\\' && k == shellFish:
			closeQuote()
			closeBytes()
			b.WriteByte('\\')
			b.WriteRune(r)
		default:
			closeBytes()
			if !open {
				b.WriteByte('\'')
				open = true
			}
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	closeQuote()
	closeBytes()
	return b.String(), nil
}

// lineState is what the shell has read at a point of a command line: the quote open there,
// whether the last byte is an unescaped "\" or a "$" that would expand, whether a backquote
// is open, and where the last word starts (a byte offset).
type lineState struct {
	quote     byte // 0, '\'', '"' or 'a' for $'...'
	escaped   bool
	dollar    bool
	backquote bool
	unsure    bool // A $' that dash and bash-as-sh read differently
	wordStart int
}

// wordBreaks end a word when unquoted, in every family.
const wordBreaks = " \t\n;&|<>()"

// scanLine reads s from its start as the shell of family k would split it. zsh's RC_QUOTES
// cannot change the result: two quotes in a row inside a quote leave it open, read either
// way.
func scanLine(k shellKind, s string) lineState {
	var st lineState
	for i := 0; i < len(s); i++ {
		c := s[i]
		st.dollar = false
		if st.escaped {
			st.escaped = false
			continue
		}
		switch st.quote {
		case 0:
			switch {
			case c == '\\':
				st.escaped = true
			case c == '\'':
				st.quote = '\''
			case c == '"':
				st.quote = '"'
			case c == '`' && k != shellFish:
				st.backquote = !st.backquote
			case c == '$' && k != shellFish && i+1 < len(s) && s[i+1] == '\'':
				st.unsure = st.unsure || k != shellBash
				st.quote = 'a'
				i++
			case c == '$':
				st.dollar = true
			case strings.IndexByte(wordBreaks, c) >= 0:
				st.wordStart = i + 1
			}
		case '\'':
			switch {
			case k == shellFish && c == '\\' && i+1 < len(s) && (s[i+1] == '\\' || s[i+1] == '\''):
				i++
			case c == '\'':
				st.quote = 0
			}
		case '"':
			switch {
			case c == '\\':
				st.escaped = true
			case c == '"':
				st.quote = 0
			case c == '$':
				st.dollar = true
			case c == '`' && k != shellFish:
				st.backquote = !st.backquote
			}
		case 'a':
			switch c {
			case '\\':
				st.escaped = true
			case '\'':
				st.quote = 0
			}
		}
	}
	return st
}

// runeHead is the text before the cursor, a rune index as textinput counts it.
func runeHead(line string, cursor int) ([]rune, string, bool) {
	rs := []rune(line)
	if cursor < 0 || cursor > len(rs) {
		return nil, "", false
	}
	return rs, string(rs[:cursor]), true
}

// insertionAt says whether a quoted word can be typed at the cursor of line (a rune index)
// and what goes around it: before is " " unless the cursor is at the start or after an
// unquoted blank, after is " " when the cursor is before a character that is not a blank.
// The error, wrapping errNoInsertHere, says why not (see the header comment).
func (q shellQuoter) insertionAt(line string, cursor int) (before, after string, err error) {
	rs, head, ok := runeHead(line, cursor)
	if !ok {
		return "", "", fmt.Errorf("%w: the cursor is outside the line", errNoInsertHere)
	}
	st := scanLine(q.kind, head)
	switch {
	case st.unsure:
		return "", "", fmt.Errorf("%w: the line has a $' that %s may read either way", errNoInsertHere, q.program)
	case st.quote != 0:
		return "", "", fmt.Errorf("%w: the cursor is inside a quote", errNoInsertHere)
	case st.escaped:
		return "", "", fmt.Errorf("%w: the cursor is right after a \\", errNoInsertHere)
	case st.dollar:
		return "", "", fmt.Errorf("%w: the cursor is right after a $", errNoInsertHere)
	case st.backquote:
		return "", "", fmt.Errorf("%w: the cursor is inside backquotes", errNoInsertHere)
	}
	inWord := st.wordStart < len(head) // The last character belongs to a word
	wordNext := cursor < len(rs) && (rs[cursor] > 0x7f || strings.IndexByte(wordBreaks, byte(rs[cursor])) < 0)
	if inWord && wordNext {
		return "", "", fmt.Errorf("%w: the cursor is inside a word", errNoInsertHere)
	}
	switch {
	case head == "", isBlank(head[len(head)-1]) && !inWord:
	case inWord && (head[len(head)-1] == '=' || head[len(head)-1] == ':'):
		// X=, --opt=, PATH=a: : the quoted word joins on, as a value, never a word of its own
	default:
		before = " "
	}
	if cursor < len(rs) && (rs[cursor] > 0x7f || !isBlank(byte(rs[cursor]))) {
		after = " "
	}
	return before, after, nil
}

// wordAt finds the word that ends at the cursor of line (a rune index), for completion: the
// rune index where it starts, and false when there is none (the cursor is at the start or
// after a blank or an operator) or the line cannot be read for sure there (inside
// backquotes, a $' in a POSIX shell). The word may hold an open quote; unquote reads it.
func (q shellQuoter) wordAt(line string, cursor int) (int, bool) {
	_, head, ok := runeHead(line, cursor)
	if !ok {
		return 0, false
	}
	st := scanLine(q.kind, head)
	if st.unsure || st.backquote || st.wordStart == len(head) {
		return 0, false
	}
	return utf8.RuneCountInString(head[:st.wordStart]), true
}

func isBlank(c byte) bool { return c == ' ' || c == '\t' }

// commonPrefix is the longest common prefix of names, cut on a boundary of a character in
// every name (an invalid byte counts as one), for completion.
func commonPrefix(names []string) string {
	if len(names) == 0 {
		return ""
	}
	p := names[0]
	for _, n := range names[1:] {
		i := 0
		for i < len(p) && i < len(n) {
			_, size := utf8.DecodeRuneInString(p[i:])
			_, nsize := utf8.DecodeRuneInString(n[i:])
			if size != nsize || p[i:i+size] != n[i:i+nsize] {
				break
			}
			i += size
		}
		p = p[:i]
	}
	return p
}

// unquote reads back one word of a command line as the shell would, for completion: the
// value, and false when the word holds anything unquoted that the shell would expand or treat
// specially, or an escape it does not know. A quote left open at the end is read as if
// closed, since the user is still typing the word.
func (q shellQuoter) unquote(word string) (string, bool) {
	return unquoteWord(q.kind, word)
}

func unquoteWord(k shellKind, word string) (string, bool) {
	if k == shellFish {
		return unquoteFish(word)
	}
	return unquoteBourne(k, word)
}

// bourneSpecial are characters that, unquoted, make a Bourne-style word other than its text,
// in some shell or with some option (zsh's EXTENDED_GLOB takes "^" and "#", EQUALS "=").
const bourneSpecial = "$`()<>|&;*?[]{}!#~=^\"'\\ \t\n"

// fishSpecial is the same for fish.
const fishSpecial = "$()<>|&;*?[]{}~#%^\"'\\ \t\n"

func unquoteBourne(k shellKind, w string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(w); {
		c := w[i]
		switch {
		case c == '\\' && k != shellUnknown:
			if i+1 >= len(w) {
				return b.String(), true // A trailing backslash: the next character is still to come
			}
			b.WriteByte(w[i+1])
			i += 2
		case c == '$' && k == shellBash && i+1 < len(w) && w[i+1] == '\'':
			n, ok := ansiC(&b, w[i+2:])
			if !ok {
				return "", false
			}
			i += 2 + n
		case c == '\'':
			end := strings.IndexByte(w[i+1:], '\'')
			if end < 0 {
				b.WriteString(w[i+1:])
				return b.String(), true
			}
			b.WriteString(w[i+1 : i+1+end])
			i += end + 2
			if i < len(w) && w[i] == '\'' {
				return "", false // '' in a quote: a quote in zsh with RC_QUOTES, nothing elsewhere
			}
		case c == '"' && k != shellUnknown:
			n, ok := bourneDouble(&b, w[i+1:])
			if !ok {
				return "", false
			}
			i += 1 + n
		case strings.IndexByte(bourneSpecial, c) >= 0:
			return "", false
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), true
}

// ansiC reads the inside of a $'...' up to and with its closing quote into b, and says how
// many bytes it took. It knows \\, \', \" and \xH or \xHH; any other escape is refused.
func ansiC(b *strings.Builder, w string) (int, bool) {
	i := 0
	for i < len(w) {
		switch w[i] {
		case '\'':
			return i + 1, true
		case '\\':
			if i+1 >= len(w) {
				return len(w), true
			}
			switch e := w[i+1]; e {
			case '\\', '\'', '"':
				b.WriteByte(e)
				i += 2
			case 'x':
				v, n := hexByte(w[i+2:])
				if n == 0 {
					return 0, false
				}
				b.WriteByte(v)
				i += 2 + n
			default:
				return 0, false
			}
		default:
			b.WriteByte(w[i])
			i++
		}
	}
	return len(w), true // Left open
}

// bourneDouble reads the inside of a "..." up to and with its closing quote. A "$", a "`"
// or a "!" (history expansion, in an interactive bash or zsh) makes it unreadable.
func bourneDouble(b *strings.Builder, w string) (int, bool) {
	i := 0
	for i < len(w) {
		switch c := w[i]; c {
		case '"':
			return i + 1, true
		case '$', '`', '!':
			return 0, false
		case '\\':
			if i+1 >= len(w) {
				return len(w), true
			}
			if e := w[i+1]; strings.IndexByte("$`\"\\", e) >= 0 {
				b.WriteByte(e)
			} else {
				b.WriteByte('\\')
				b.WriteByte(e)
			}
			i += 2
		default:
			b.WriteByte(c)
			i++
		}
	}
	return len(w), true
}

func unquoteFish(w string) (string, bool) {
	var b strings.Builder
	for i := 0; i < len(w); {
		c := w[i]
		switch {
		case c == '\\':
			if i+1 >= len(w) {
				return b.String(), true
			}
			e := w[i+1]
			switch {
			case e == 'x' || e == 'X':
				v, n := hexByte(w[i+2:])
				if n == 0 || e == 'x' && v >= 0x80 {
					return "", false // fish 3 refuses \x past ASCII; \X is the byte
				}
				b.WriteByte(v)
				i += 2 + n
			case isAlnum(e) || e >= 0x80:
				return "", false // \n, \u... and the like: not read here
			default:
				b.WriteByte(e)
				i += 2
			}
		case c == '\'':
			n := fishSingle(&b, w[i+1:])
			i += 1 + n
		case c == '"':
			n, ok := fishDouble(&b, w[i+1:])
			if !ok {
				return "", false
			}
			i += 1 + n
		case strings.IndexByte(fishSpecial, c) >= 0:
			return "", false
		default:
			b.WriteByte(c)
			i++
		}
	}
	return b.String(), true
}

// fishSingle reads the inside of a fish '...': \\ and \' are escapes, any other backslash is
// itself.
func fishSingle(b *strings.Builder, w string) int {
	i := 0
	for i < len(w) {
		switch c := w[i]; {
		case c == '\'':
			return i + 1
		case c == '\\' && i+1 < len(w) && (w[i+1] == '\\' || w[i+1] == '\''):
			b.WriteByte(w[i+1])
			i += 2
		default:
			b.WriteByte(c)
			i++
		}
	}
	return len(w)
}

// fishDouble reads the inside of a fish "...": \", \\ and \$ are escapes, and an unescaped
// "$" (a variable, or $(...), fish 3.4's command substitution in quotes) makes it
// unreadable. A "(" alone is itself there.
func fishDouble(b *strings.Builder, w string) (int, bool) {
	i := 0
	for i < len(w) {
		switch c := w[i]; c {
		case '"':
			return i + 1, true
		case '$':
			return 0, false
		case '\\':
			if i+1 >= len(w) {
				return len(w), true
			}
			if e := w[i+1]; e == '"' || e == '\\' || e == '$' {
				b.WriteByte(e)
			} else {
				b.WriteByte('\\')
				b.WriteByte(e)
			}
			i += 2
		default:
			b.WriteByte(c)
			i++
		}
	}
	return len(w), true
}

// hexByte reads one or two hex digits from the start of w: the byte and how many digits.
func hexByte(w string) (byte, int) {
	var v byte
	n := 0
	for n < 2 && n < len(w) {
		d, ok := hexDigit(w[n])
		if !ok {
			break
		}
		v = v<<4 | d
		n++
	}
	return v, n
}

func hexDigit(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

func isAlnum(c byte) bool {
	return c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}
