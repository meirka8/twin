package twin

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// helpModal is the help screen, in place of the active pane: the keys that move around a
// pane, then every action with all its keys, under the headings of helpGroups. It is
// generated from paneKeys and the actions, so it shows the keys the config gave them.
type helpModal struct {
	scrollY int // First line shown
}

// paneKeyHelp says what each of paneKeys does; a test checks that none is missing.
var paneKeyHelp = map[string]string{
	"up":         "Cursor up",
	"down":       "Cursor down",
	"left":       "Column left (Brief mode)",
	"right":      "Column right (Brief mode)",
	"pgup":       "Page up",
	"pgdown":     "Page down",
	"home":       "First entry",
	"end":        "Last entry",
	"enter":      "Enter the directory, or open the file with its default application",
	"esc":        "Clear the quick search, else the filter",
	"backspace":  "Delete the last character of the quick search",
	"shift+up":   "Select upwards; deselect, if the first entry was selected",
	"shift+down": "Select downwards; deselect, if the first entry was selected",
}

// typingHelp is the help line for typing in a pane, which has no key of its own.
const typingHelp = "Quick search: typing jumps to the first name that matches, in any script; + - * select until the search has text"

// typingOffHelp is typingHelp with [keymap] type_to_search off, after what opens the search.
const typingOffHelp = " opens the quick search, where every key that types goes; typing alone starts none ([keymap] type_to_search = false)"

func (h helpModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return h, nil
	}
	if m.keyRuns(key, "help") { // The key that opened it closes it
		return nil, nil
	}
	switch key.String() {
	case "esc", "q":
		return nil, nil
	case "up", "k":
		h.scrollY--
	case "down", "j":
		h.scrollY++
	case "pgup":
		h.scrollY -= m.helpRows()
	case "pgdown", "space":
		h.scrollY += m.helpRows()
	case "home", "g":
		h.scrollY = 0
	case "end", "G":
		h.scrollY = m.maxHelpScroll()
	}
	h.scrollY = max(min(h.scrollY, m.maxHelpScroll()), 0)
	return h, nil
}

// helpChrome is how many lines of the help screen's box are not help: the title and the
// hint line.
const helpChrome = 2

// helpRows is how many lines of help fit on the help screen in place of the active pane,
// for scrolling; paneView lays out in the box it is given.
func (m *model) helpRows() int {
	_, height := m.activePane().boxSize()
	return max(height-m.styles.panel.GetVerticalFrameSize()-helpChrome, 1)
}

// helpWidth is the width of the help screen's text.
func (m *model) helpWidth() int {
	width, _ := m.activePane().boxSize()
	return max(width-m.styles.panel.GetHorizontalFrameSize(), 0)
}

// maxHelpScroll is the furthest the help screen scrolls down.
func (m *model) maxHelpScroll() int {
	return max(len(m.helpLines(m.helpWidth()))-m.helpRows(), 0)
}

// helpEntry is a line of the help screen before it is laid out: keys and what they do.
type helpEntry struct {
	keys, text string
}

// helpSection is a heading of the help screen and its entries.
type helpSection struct {
	title   string
	entries []helpEntry
}

// helpSections is the content of the help screen: the pane's keys, the viewer's keys
// (viewerKeys), then the actions by group. An action with no key is listed too, since the
// palette runs it; one whose group is not in helpGroups comes under "Other", after the
// other groups.
func (m *model) helpSections() []helpSection {
	nav := helpSection{title: "In a pane"}
	for _, k := range paneKeys {
		nav.entries = append(nav.entries, helpEntry{keys: keyLabel(k), text: paneKeyHelp[k]})
	}
	typing := typingHelp
	if !m.cfg.Keymap.typeToSearch() {
		opens := "Quick Search (palette)"
		if k := m.keyOf("quick_search"); k != "" {
			opens = keyLabel(k)
		}
		typing = opens + typingOffHelp
	}
	nav.entries = append(nav.entries, helpEntry{keys: "Type", text: typing})
	viewer := helpSection{title: "In the viewer and quick view"}
	for _, k := range viewerKeys {
		viewer.entries = append(viewer.entries, helpEntry{keys: k.keys, text: k.help})
	}
	sections := []helpSection{nav, viewer}

	groups := append(helpGroups[:len(helpGroups):len(helpGroups)], "Other")
	for _, g := range groups {
		s := helpSection{title: g}
		for _, a := range m.actions {
			if a.group == g || (g == "Other" && !slices.Contains(helpGroups, a.group)) {
				s.entries = append(s.entries, helpEntry{keys: keysLabel(a), text: safeText(a.help)})
			}
		}
		if len(s.entries) > 0 {
			sections = append(sections, s)
		}
	}
	return sections
}

// helpGap is the space between the keys and the text on the help screen.
const helpGap = 2

// helpLines lays the help screen out width cells wide, styled. The keys take a column of
// their own, as wide as the widest keys up to two fifths of the width; keys wider than that
// get a line of their own, and the text wraps under its column.
func (m *model) helpLines(width int) []string {
	sections := m.helpSections()
	keysWidth := 0
	for _, s := range sections {
		for _, e := range s.entries {
			keysWidth = max(keysWidth, ansi.StringWidth(e.keys))
		}
	}
	keysWidth = min(keysWidth, width*2/5)
	textWidth := max(width-keysWidth-helpGap, 1)
	indent := strings.Repeat(" ", keysWidth+helpGap)

	var lines []string
	for i, s := range sections {
		if i > 0 {
			lines = append(lines, "")
		}
		lines = append(lines, m.styles.heading.Render(ansi.Truncate(s.title, width, "…")))
		for _, e := range s.entries {
			// In a window a help line that is not Twin's (a plugin's) is one paragraph, and
			// the keys are Twin's list whatever letter is bound (bidi.go).
			text := m.styles.bidi.paragraph(calculateWrappedLines(e.text, textWidth), e.text)
			keys := e.keys
			if ansi.StringWidth(keys) > keysWidth {
				lines = append(lines, m.styles.hintKey.Render(m.styles.bidi.keys(ansi.Truncate(keys, width, "…"))))
				keys = ""
			}
			keys = m.styles.bidi.keys(keys) + strings.Repeat(" ", max(keysWidth-ansi.StringWidth(keys), 0))
			for j, t := range text {
				t = strings.TrimRight(t, " ")
				if j == 0 {
					lines = append(lines, ansi.Truncate(m.styles.hintKey.Render(keys)+strings.Repeat(" ", helpGap)+t, width, ""))
				} else {
					lines = append(lines, ansi.Truncate(indent+t, width, ""))
				}
			}
		}
	}
	return lines
}

func (h helpModal) paneView(m *model, width, height int) string {
	st := &m.styles
	inner := max(width-st.panel.GetHorizontalFrameSize(), 0)
	lines := m.helpLines(inner)
	rows := max(height-st.panel.GetVerticalFrameSize()-helpChrome, 0)
	first := max(min(h.scrollY, len(lines)-rows), 0)
	shown := append([]string{}, lines[first:min(first+rows, len(lines))]...)
	for len(shown) < rows {
		shown = append(shown, "")
	}
	title := st.heading.Render(ansi.Truncate("Help", inner, "…"))
	hint := st.secondary.Render(ansi.Truncate("[↑/↓/PgUp/PgDn] Scroll  [Esc] Close", inner, "…"))
	content := strings.Join(append(append([]string{title}, shown...), hint), "\n")
	return st.panel.Width(width).Height(height).Render(content)
}

func (h helpModal) statusView(*model) string { return "" }
