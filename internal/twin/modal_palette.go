package twin

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/sahilm/fuzzy"
)

// paletteModal is the command palette, in place of the active pane: every action, with its
// keys, narrowed down by a fuzzy match of what is typed against the actions' titles, names
// and help lines. Enter runs the action under the cursor, as its key would; one that cannot
// run now is dimmed, and Enter on it says what it needs. Esc closes the palette, and so does
// the key that opened it.
type paletteModal struct {
	input  textinput.Model
	cursor int    // Index into the matches
	top    int    // The first match shown; moved only to keep the cursor in view
	note   string // Why the action under the cursor did not run; cleared by a move or a key
}

func newPaletteModal() paletteModal {
	input := textinput.New()
	input.Prompt = "> "
	input.Placeholder = "Type to find an action"
	input.SetStyles(inputStyles(lipgloss.NewStyle())) // No blinking; paneView gives the colours
	input.KeyMap.Paste.SetEnabled(false)              // The terminal's paste arrives as a tea.PasteMsg
	input.Focus()
	return paletteModal{input: input}
}

func (p paletteModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		if m.keyRuns(msg, "palette") { // The key that opened it closes it
			return nil, nil
		}
		matches := m.paletteMatches(p.input.Value())
		p.cursor = clampIndex(p.cursor, len(matches))
		switch msg.String() {
		case "esc":
			return nil, nil
		case "up":
			p.cursor--
		case "down":
			p.cursor++
		case "pgup":
			p.cursor -= m.paletteRows()
		case "pgdown":
			p.cursor += m.paletteRows()
		case "enter":
			if len(matches) == 0 {
				return p, nil
			}
			a := m.actions[matches[p.cursor]]
			if !a.available(m) {
				p.note = fmt.Sprintf("%s needs %s.", a.title, a.needs)
				return p, nil
			}
			return nil, a.do(m) // Whatever the action opens takes the palette's place
		default:
			return p.edit(msg)
		}
		p.cursor = clampIndex(p.cursor, len(matches))
		p.top = keepInView(p.top, p.cursor, m.paletteRows(), len(matches))
		p.note = ""
		return p, nil
	case tea.PasteMsg:
		return p.edit(oneLinePaste(msg))
	}
	return p, nil
}

// edit passes msg on to the query; a new query starts again from the best match.
func (p paletteModal) edit(msg tea.Msg) (modal, tea.Cmd) {
	query := p.input.Value()
	var cmd tea.Cmd
	p.input, cmd = p.input.Update(msg)
	if p.input.Value() != query {
		p.cursor, p.top, p.note = 0, 0, ""
	}
	return p, cmd
}

// paletteMatches returns the indexes in m.actions of the actions that match query, spaces
// around it aside, best first: those whose title matches, then their name, then their help
// line, each by the score of the match and then in the order of the actions. An empty query
// matches every action, in their order. The palette itself is not listed.
func (m *model) paletteMatches(query string) []int {
	var all []int
	for i, a := range m.actions {
		if a.name != "palette" {
			all = append(all, i)
		}
	}
	if query = strings.TrimSpace(query); query == "" {
		return all
	}
	type hit struct{ field, score int }
	hits := make(map[int]hit)
	fields := []func(action) string{
		func(a action) string { return a.title },
		func(a action) string { return a.name },
		func(a action) string { return a.help },
	}
	for field, text := range fields {
		data := make([]string, len(m.actions))
		for i, a := range m.actions {
			data[i] = text(a)
		}
		for _, match := range fuzzy.Find(query, data) {
			if _, ok := hits[match.Index]; !ok { // An earlier field matched it already
				hits[match.Index] = hit{field: field, score: match.Score}
			}
		}
	}
	matches := slices.DeleteFunc(all, func(i int) bool { _, ok := hits[i]; return !ok })
	slices.SortStableFunc(matches, func(i, j int) int {
		return cmp.Or(cmp.Compare(hits[i].field, hits[j].field), cmp.Compare(hits[j].score, hits[i].score))
	})
	return matches
}

// paletteFooter is how many lines the help line of the palette wraps to at most.
const paletteFooter = 2

// paletteChrome is how many lines of the palette's box are not the list: the query, the
// line under it and the help line.
const paletteChrome = 2 + paletteFooter

// paletteRows is how many actions the palette lists at once.
func (m *model) paletteRows() int {
	_, height := m.activePane().boxSize()
	return max(height-m.styles.panel.GetVerticalFrameSize()-paletteChrome, 1)
}

func (p paletteModal) paneView(m *model, width, height int) string {
	st := &m.styles
	inner := max(width-st.panel.GetHorizontalFrameSize(), 0)
	innerHeight := max(height-st.panel.GetVerticalFrameSize(), 0)
	matches := m.paletteMatches(p.input.Value())
	cursor := clampIndex(p.cursor, len(matches))
	rows := max(innerHeight-paletteChrome, 0)

	p.input.SetStyles(st.input)
	p.input.SetWidth(max(inner-st.inputPrompt.GetHorizontalFrameSize()-ansi.StringWidth(p.input.Prompt)-1, 1))
	lines := []string{st.inputPrompt.Width(inner).MaxWidth(inner).Render(st.bidi.input(p.input, fieldBox)), ""}

	first := keepInView(p.top, cursor, rows, len(matches))
	for i := first; i < min(first+rows, len(matches)); i++ {
		lines = append(lines, paletteRow(m, m.actions[matches[i]], i == cursor, inner))
	}
	if len(matches) == 0 && rows > 0 {
		lines = append(lines, st.secondary.Render(ansi.Truncate("No action matches.", inner, "…")))
	}
	footer, footerStyle := "", st.secondary
	switch {
	case p.note != "":
		footer, footerStyle = safeText(p.note), st.note
	case len(matches) > 0:
		footer = safeText(m.actions[matches[cursor]].help) // A plugin's comes from the config
	}
	footerLines := calculateWrappedLines(footer, inner)
	if p.note == "" { // The help is a text of its own, read as one paragraph in a window
		footerLines = st.bidi.paragraph(footerLines, footer)
	}
	if len(footerLines) > paletteFooter {
		footerLines = footerLines[:paletteFooter]
		footerLines[paletteFooter-1] = ansi.Truncate(footerLines[paletteFooter-1], max(inner-1, 0), "") + "…"
	}
	for len(lines) < innerHeight-len(footerLines) {
		lines = append(lines, "")
	}
	for _, l := range footerLines {
		lines = append(lines, footerStyle.Render(strings.TrimRight(l, " ")))
	}
	lines = lines[:min(len(lines), innerHeight)]
	return st.panel.Width(width).Height(height).Render(strings.Join(lines, "\n"))
}

// paletteRow is the line of action a in the palette, width cells wide: its title, and its
// keys at the right. Where they do not all fit, only the main key shows, then none; only
// then is the title cut.
func paletteRow(m *model, a action, onCursor bool, width int) string {
	st := &m.styles
	keys := keysLabel(a)
	name := safeText(a.title) // A plugin's comes from the config
	fits := func() bool { return ansi.StringWidth(name)+1+ansi.StringWidth(keys) <= width }
	if !fits() && len(a.keys) > 0 {
		keys = keyLabel(a.keys[0])
	}
	if !fits() {
		keys = ""
	}
	title := ansi.Truncate(name, width, "…")
	gap := strings.Repeat(" ", max(width-ansi.StringWidth(title)-ansi.StringWidth(keys), 0))
	// In a window the title is a text of its own, and the keys are Twin's list (bidi.go).
	title, keys = st.bidi.text(title), st.bidi.keys(keys)
	available := a.available(m)
	switch {
	case onCursor && available:
		return st.cursor.Render(title + gap + keys)
	case onCursor:
		return st.inactiveCursor().Render(title + gap + keys)
	case !available:
		return st.disabled.Render(title + gap + keys)
	}
	return title + gap + st.secondary.Render(keys)
}

func (p paletteModal) statusView(*model) string { return "" }

// paletteListLine is the line of the palette's box, inside its frame, of its first match:
// after the query and the line under it.
const paletteListLine = 2

// entryAt is the match at cell (x, y) of the box, -1 for none.
func (p paletteModal) entryAt(m *model, x, y int) int {
	st := &m.styles
	width, height := m.activePane().boxSize()
	rows := max(height-st.panel.GetVerticalFrameSize()-paletteChrome, 0)
	matches := m.paletteMatches(p.input.Value())
	line := y - st.panel.GetBorderTopSize() - st.panel.GetPaddingTop() - paletteListLine
	if x < st.panel.GetBorderLeftSize() || x >= width-st.panel.GetBorderRightSize() || line < 0 || line >= rows {
		return -1
	}
	if i := keepInView(p.top, clampIndex(p.cursor, len(matches)), rows, len(matches)) + line; i < len(matches) {
		return i
	}
	return -1
}

// pick puts the cursor on match i; a double click runs it, as Enter does.
func (p paletteModal) pick(m *model, i int, double bool) (modal, tea.Cmd) {
	p.cursor, p.note = i, ""
	p.top = keepInView(p.top, p.cursor, m.paletteRows(), len(m.paletteMatches(p.input.Value())))
	if double {
		return p.update(m, enterKey)
	}
	return p, nil
}

// scroll moves the cursor by step actions.
func (p paletteModal) scroll(m *model, step int) modal {
	n := len(m.paletteMatches(p.input.Value()))
	p.cursor = clampIndex(p.cursor+step, n)
	p.top = keepInView(p.top, p.cursor, m.paletteRows(), n)
	p.note = ""
	return p
}

// entryKey is the name of match i's action.
func (p paletteModal) entryKey(m *model, i int) string {
	if matches := m.paletteMatches(p.input.Value()); i >= 0 && i < len(matches) {
		return m.actions[matches[i]].name
	}
	return ""
}
