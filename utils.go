package main

import (
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/clipperhouse/uax29/v2/graphemes"
)

// truncateStart cuts s to at most width cells by dropping its start, marked with "…", so
// that the end of a path stays visible: "/home/me/projects/twin" becomes "…projects/twin".
func truncateStart(s string, width int) string {
	w := ansi.StringWidth(s)
	if w <= width {
		return s
	}
	if width <= 0 {
		return ""
	}
	// TruncateLeft keeps a wide character the cut falls inside, so cut one cell more then.
	for cut := w - width + 1; ; cut++ {
		if rest := ansi.TruncateLeft(s, cut, ""); ansi.StringWidth(rest) < width {
			return "…" + rest
		}
	}
}

// Text from the filesystem and from files (names, paths, error messages that quote them,
// file contents) can hold anything but "/" and NUL, including the escape sequences that
// drive a terminal: set its title, write the clipboard (OSC 52), move the cursor or clear
// the screen. Twin draws such text only through safeText or safePreview, which make every
// control character visible and inert. They are for drawing only: an operation always
// uses the real name.

// unsafeStandIn replaces a character safeText will not draw, as ls does on a terminal.
const unsafeStandIn = '?'

// safeText makes s safe to draw on one line: C0 controls (ESC, CR, LF, BS, BEL...), DEL,
// C1 controls (U+0080 to U+009F, which some terminals take for ESC sequences), invalid
// UTF-8, the bidirectional overrides, isolates and marks, which could make a name show
// reversed text after it, and the Unicode line and paragraph separators each become "?". A tab becomes "→", visible like the rest, as a
// tab in a name is almost never meant.
func safeText(s string) string {
	if isSafe(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\t':
			b.WriteRune('→')
		case unsafeRune(r, size):
			b.WriteRune(unsafeStandIn)
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// safePreview makes the text of a file safe to draw as several lines, as safeText does,
// except that line breaks stay (a CR before one is dropped) and a tab becomes spaces.
func safePreview(s string) string {
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		line = strings.TrimSuffix(line, "\r")
		lines[i] = strings.ReplaceAll(line, "\t", "    ")
		lines[i] = safeText(lines[i])
	}
	return strings.Join(lines, "\n")
}

// maxSGR is the longest parameter string sgrOnly keeps in one SGR sequence; a longer one is
// no colour a renderer writes.
const maxSGR = 128

// sgrOnly makes a line of a renderer's output (chroma, glamour) safe to draw: it keeps the
// SGR sequences (ESC [ parameters m, the parameters digits, ";" and ":"), which only set
// colours and attributes, and the characters safeText keeps; a tab becomes four spaces, as
// in safePreview. Everything else goes, without a stand-in: every other escape sequence
// (other CSI, such as cursor moves and private modes; OSC, hyperlinks and the clipboard
// among them; DCS, APC, PM, SOS; two-byte escapes), the rest of a sequence cut short, C0 and
// C1 controls, DEL, invalid UTF-8 and the bidirectional and line-breaking characters
// unsafeRune names. A string sequence with no end runs to the end of s and goes whole.
func sgrOnly(s string) string {
	if isSafe(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			end, keep := escapeAt(s, i)
			if keep {
				b.WriteString(s[i:end])
			}
			i = end
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\t':
			b.WriteString("    ")
		case unsafeRune(r, size):
		default:
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}

// escapeAt scans the escape sequence at s[i], an ESC: end is where it ends, as a terminal
// would take it, and keep says it is an SGR sgrOnly keeps. A sequence cut short by a byte
// that cannot be in it ends before that byte.
func escapeAt(s string, i int) (end int, keep bool) {
	j := i + 1
	if j == len(s) {
		return j, false
	}
	switch c := s[j]; {
	case c == '[': // CSI: parameters, intermediates, a final byte
		k := j + 1
		for k < len(s) && s[k] >= 0x30 && s[k] <= 0x3f {
			k++
		}
		params := s[j+1 : k]
		inter := k
		for k < len(s) && s[k] >= 0x20 && s[k] <= 0x2f {
			k++
		}
		if k == len(s) || s[k] < 0x40 || s[k] > 0x7e {
			return k, false
		}
		sgr := s[k] == 'm' && k == inter && len(params) <= maxSGR &&
			strings.Trim(params, "0123456789;:") == ""
		return k + 1, sgr
	case c == ']' || c == 'P' || c == '_' || c == '^' || c == 'X': // A string, up to BEL or ST
		for k := j + 1; k < len(s); k++ {
			switch {
			case s[k] == 0x07:
				return k + 1, false
			case s[k] == 0x1b: // ESC \ is ST; any other ESC starts the next sequence
				if k+1 < len(s) && s[k+1] == '\\' {
					return k + 2, false
				}
				return k, false
			case s[k] == 0xc2 && k+1 < len(s) && s[k+1] == 0x9c: // ST as U+009C
				return k + 2, false
			}
		}
		return len(s), false
	case c >= 0x20 && c <= 0x2f: // Intermediates, then a final byte: ESC ( B
		k := j
		for k < len(s) && s[k] >= 0x20 && s[k] <= 0x2f {
			k++
		}
		if k < len(s) && s[k] >= 0x30 && s[k] <= 0x7e {
			k++
		}
		return k, false
	case c >= 0x30 && c <= 0x7e: // Two bytes: ESC 7, ESC c
		return j + 1, false
	}
	return j, false // ESC before a control or a byte of another character: the ESC alone
}

// stripControls readies a file's text for a renderer (chroma, glamour) that writes escape
// sequences of its own: every character safeText would not draw (ESC, the C0 controls but
// tab and line feed, DEL, the C1 controls, invalid UTF-8, the bidirectional and other marks
// unsafeRune names) becomes "?", as in plain text, and a CR before a line feed goes, as in
// safePreview. So nothing in the file reaches the renderer's output as a sequence: "?" starts
// none. The output still goes through sgrOnly (see preview.go).
func stripControls(s string) string {
	clean := func(r rune, size int) bool { return r == '\t' || r == '\n' || !unsafeRune(r, size) }
	i := 0
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		if !clean(r, size) {
			break
		}
		i += size
	}
	if i == len(s) {
		return s
	}
	var b strings.Builder
	b.WriteString(s[:i])
	for i < len(s) {
		r, size := utf8.DecodeRuneInString(s[i:])
		switch {
		case r == '\r' && i+1 < len(s) && s[i+1] == '\n':
		case clean(r, size):
			b.WriteString(s[i : i+size])
		default:
			b.WriteRune(unsafeStandIn)
		}
		i += size
	}
	return b.String()
}

// standsIn reports whether stripControls draws r, a code point, as "?".
func standsIn(r rune) bool {
	return r != '\t' && r != '\n' && unsafeRune(r, utf8.RuneLen(r))
}

// isSafe reports whether s has nothing safeText would change.
func isSafe(s string) bool {
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == '\t' || unsafeRune(r, size) {
			return false
		}
		i += size
	}
	return true
}

// unsafeRune reports whether r, decoded from size bytes, is a control character, a
// bidirectional override, isolate or mark, a line or paragraph separator, Kitty's image
// placeholder, a prepended concatenation mark, or an invalid byte.
func unsafeRune(r rune, size int) bool {
	switch {
	case r == utf8.RuneError && size <= 1:
		return true
	case r < 0x20, r >= 0x7f && r <= 0x9f:
		return true
	case r >= 0x202a && r <= 0x202e, r >= 0x2066 && r <= 0x2069:
		return true
	case r == 0x200e, r == 0x200f, r == 0x061c: // Direction marks: invisible, and they move neutral text
		return true
	case r == 0x2028, r == 0x2029: // Line and paragraph separators, which some terminals break on
		return true
	case r == 0x10eeee: // Kitty's image placeholder: draws an image placed earlier
		return true
	case r >= 0x0600 && r <= 0x0605, r == 0x06dd, r == 0x070f, r == 0x08e2, r == 0x110bd, r == 0x110cd:
		return true // Prepended concatenation marks, which join onto the next character
	}
	return false
}

// maxExtensionWidth is the widest extension truncateMiddle keeps whole: a longer one is
// more likely a part of the name after a dot than a type.
const maxExtensionWidth = 8

// truncateMiddle cuts s to at most width cells by dropping its middle, marked with "…",
// so that both its start and its extension stay visible: "very-long-file-name.go" becomes
// "very-long…name.go". It cuts between grapheme clusters, never inside one, and counts
// cells, so names in any script, wide CJK characters and emoji line up. A cut next to a
// wide character can leave the result a cell short of width.
func truncateMiddle(s string, width int) string {
	if ansi.StringWidth(s) <= width {
		return s
	}
	if width <= 1 {
		return strings.Repeat("…", max(width, 0))
	}
	cs := clusters(s)
	room := width - 1 // Cells for the two ends
	// The end gets the smaller half, but its extension whole, and at least a cell.
	tail := max((room-1)/2, min(room-1, 1))
	if ext := extension(s); ext > tail && ext <= maxExtensionWidth && ext <= room-2 {
		tail = ext
	}
	headEnd, used := 0, 0
	for headEnd < len(cs) && used+cs[headEnd].width <= room-tail {
		used += cs[headEnd].width
		headEnd++
	}
	tailStart := len(cs)
	for tailStart > headEnd && used+cs[tailStart-1].width <= room {
		tailStart--
		used += cs[tailStart].width
	}
	var b strings.Builder
	for _, c := range cs[:headEnd] {
		b.WriteString(c.text)
	}
	b.WriteString("…")
	for _, c := range cs[tailStart:] {
		b.WriteString(c.text)
	}
	return b.String()
}

// cluster is a grapheme cluster of a string, with its width in cells.
type cluster struct {
	text  string
	width int
}

// clusters splits s into its grapheme clusters, what a user sees as one character, as
// ansi does when it measures and cuts.
func clusters(s string) []cluster {
	var cs []cluster
	g := graphemes.FromString(s)
	for g.Next() {
		cs = append(cs, cluster{text: g.Value(), width: ansi.StringWidth(g.Value())})
	}
	return cs
}

// extension is the width of the extension of name, its dot included, or 0 if it has none.
// The dot of a hidden file (".bashrc") does not start one, and neither does a last dot.
func extension(name string) int {
	i := strings.LastIndexByte(name, '.')
	if i <= 0 || i == len(name)-1 {
		return 0
	}
	return ansi.StringWidth(name[i:])
}

// calculateWrappedLines wraps the content to fit the given width and returns the lines.
func calculateWrappedLines(content string, width int) []string {
	if width <= 0 {
		return []string{}
	}
	wrappedContent := lipgloss.NewStyle().Width(width).Render(content)
	return strings.Split(wrappedContent, "\n")
}

// fuzzyMatch checks if the query characters appear in the target string in order.
func fuzzyMatch(query, target string) bool {
	if query == "" {
		return true
	}

	queryRunes := []rune(strings.ToLower(query))

	qIdx := 0
	for _, t := range strings.ToLower(target) {
		if qIdx < len(queryRunes) && t == queryRunes[qIdx] {
			qIdx++
		}
	}
	return qIdx == len(queryRunes)
}

// clampIndex limits i to the indexes of a list of n items, or 0 when the list is empty.
func clampIndex(i, n int) int {
	return max(min(i, n-1), 0)
}

// oneLinePaste readies a paste for a one-line text field. The line break that comes along
// when a whole line is copied is dropped; textinput turns any other into a space.
func oneLinePaste(msg tea.PasteMsg) tea.PasteMsg {
	msg.Content = strings.TrimRight(msg.Content, "\r\n")
	return msg
}
