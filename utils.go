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
// bidirectional override, isolate or mark, a line or paragraph separator, or an invalid
// byte.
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
