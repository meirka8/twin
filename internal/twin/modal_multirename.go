package twin

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// multiRenameModal is the multi-rename dialog, in place of the active pane: the rule (see
// multirename.go) in fields, and a live table of the old names and the new ones, which
// marks a new name that cannot be used. Tab, Shift+Tab, ↑ and ↓ go from field to field;
// Space (and ← →) changes the regex box and the case; PgUp and PgDn scroll the table.
// Enter renames, only when every new name can be used; Esc closes it.
type multiRenameModal struct {
	paneID int
	src    Source
	dir    string
	dirID  fileID
	folder string          // The folder's name, for [P]
	files  []file          // The entries to rename, in the pane's order
	taken  map[string]bool // The names of the folder's other entries, as listed

	inputs     [mrFieldCount]textinput.Model // The text fields; the others' are unused
	regex      bool
	letterCase renameCase
	focus      int

	// checks is the plan of the last rule that compiled (see refresh), so that the table
	// holds while a placeholder is half typed; ruleErr says what is wrong with the rule as
	// it is.
	checks  []renameCheck
	ruleErr string
	note    string // Why Enter did nothing; cleared by the next key

	scroll   int // First row of the table
	pageRows int // Rows of the table shown, for PgUp and PgDn (see resized)
}

// The dialog's fields, in the order Tab goes through them.
const (
	mrName = iota
	mrExt
	mrFind
	mrReplace
	mrRegex
	mrCase
	mrStart
	mrStep
	mrWidth
	mrFieldCount
)

// mrIsText reports whether field is a text field.
func mrIsText(field int) bool { return field != mrRegex && field != mrCase }

// mrLabel is the width of the labels in front of the fields.
const mrLabel = 8

// newMultiRenameModal opens the dialog for files, entries of the pane p, with the rule
// that keeps every name.
func newMultiRenameModal(m *model, p *pane, files []file) multiRenameModal {
	mr := multiRenameModal{paneID: p.id, src: p.source, dir: p.path, dirID: p.dirID, folder: folderName(p.path), files: files}
	mr.taken = map[string]bool{}
	for _, f := range p.all {
		if !f.IsParent {
			mr.taken[f.Name] = true
		}
	}
	for _, f := range files {
		delete(mr.taken, f.Name)
	}
	r := defaultRule()
	values := [mrFieldCount]string{mrName: r.nameMask, mrExt: r.extMask, mrStart: strconv.Itoa(r.start), mrStep: strconv.Itoa(r.step), mrWidth: strconv.Itoa(r.width)}
	for i := range mr.inputs {
		in := textinput.New()
		in.Prompt = ""
		in.SetStyles(inputStyles(lipgloss.NewStyle())) // No blinking; paneView gives the colours
		in.KeyMap.Paste.SetEnabled(false)              // The terminal's paste arrives as a tea.PasteMsg
		in.SetValue(values[i])
		in.CursorEnd()
		mr.inputs[i] = in
	}
	mr = mr.focusOn(mrName).refresh()
	return mr.resized(m).(multiRenameModal)
}

// folderName is what [P] gives in the folder dir: its name, nothing at the root.
func folderName(dir string) string {
	if name := filepath.Base(dir); name != string(filepath.Separator) && name != "." {
		return name
	}
	return ""
}

// maxCounter bounds the counter's start and step, so that no entry's number overflows.
const maxCounter = 1_000_000_000

// focusOn moves the focus to field.
func (mr multiRenameModal) focusOn(field int) multiRenameModal {
	mr.inputs[mr.focus].Blur()
	mr.focus = (field + mrFieldCount) % mrFieldCount
	if mrIsText(mr.focus) {
		mr.inputs[mr.focus].Focus()
	}
	return mr
}

// rule is the rule the fields say, or what is wrong with them.
func (mr multiRenameModal) rule() (renameRule, error) {
	r := renameRule{
		nameMask: mr.inputs[mrName].Value(), extMask: mr.inputs[mrExt].Value(),
		find: mr.inputs[mrFind].Value(), replace: mr.inputs[mrReplace].Value(),
		regex: mr.regex, letterCase: mr.letterCase,
	}
	for _, f := range []struct {
		field int
		name  string
		to    *int
	}{{mrStart, "counter start", &r.start}, {mrStep, "counter step", &r.step}, {mrWidth, "counter width", &r.width}} {
		n, err := strconv.Atoi(strings.TrimSpace(mr.inputs[f.field].Value()))
		if err != nil {
			return r, fmt.Errorf("%s: a whole number, please", f.name)
		}
		if n > maxCounter || n < -maxCounter {
			return r, fmt.Errorf("%s: from %d to %d", f.name, -maxCounter, maxCounter)
		}
		*f.to = n
	}
	return r, nil
}

// refresh makes the new names again from the fields, after a change.
func (mr multiRenameModal) refresh() multiRenameModal {
	mr.ruleErr, mr.note = "", ""
	r, err := mr.rule()
	var c compiledRule
	if err == nil {
		c, err = r.compile()
	}
	if err != nil {
		mr.ruleErr = err.Error()
		if mr.checks == nil { // Nothing compiled yet: the names as they are
			mr.checks = planRenames(mr.files, fileNames(mr.files), mr.taken)
		}
		return mr
	}
	news := make([]string, len(mr.files))
	for i, f := range mr.files {
		news[i] = c.newName(f, i, mr.folder)
	}
	mr.checks = planRenames(mr.files, news, mr.taken)
	return mr
}

// fileNames are the names of files.
func fileNames(files []file) []string {
	out := make([]string, len(files))
	for i, f := range files {
		out[i] = f.Name
	}
	return out
}

// counts says how many entries get a new name and how many cannot, with the first
// reason.
func (mr multiRenameModal) counts() (changes, problems int, why string) {
	for _, c := range mr.checks {
		switch c.problem {
		case renameOK:
			changes++
		case renameSame:
		default:
			if problems == 0 {
				why = c.why
			}
			problems++
		}
	}
	return changes, problems, why
}

// resized keeps how many rows of the table the active pane shows, for PgUp and PgDn.
func (mr multiRenameModal) resized(m *model) modal {
	width, height := m.activePane().boxSize()
	mr.pageRows = max(mr.layout(m, width, height).rows, 1)
	return mr
}

func (mr multiRenameModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		mr.note = ""
		switch msg.String() {
		case "esc":
			return nil, nil
		case "enter":
			return mr.submit(m)
		case "tab", "down":
			return mr.focusOn(mr.focus + 1), nil
		case "shift+tab", "up":
			return mr.focusOn(mr.focus - 1), nil
		case "pgup":
			mr.scroll = max(min(mr.scroll, len(mr.checks)-mr.pageRows)-mr.pageRows, 0)
			return mr, nil
		case "pgdown":
			mr.scroll = max(min(mr.scroll+mr.pageRows, len(mr.checks)-mr.pageRows), 0)
			return mr, nil
		}
		switch mr.focus {
		case mrRegex:
			if msg.String() == "space" || msg.String() == "left" || msg.String() == "right" {
				mr.regex = !mr.regex
				return mr.refresh(), nil
			}
			return mr, nil
		case mrCase:
			switch msg.String() {
			case "space", "right":
				mr.letterCase = (mr.letterCase + 1) % caseCount
			case "left":
				mr.letterCase = (mr.letterCase + caseCount - 1) % caseCount
			default:
				return mr, nil
			}
			return mr.refresh(), nil
		}
		return mr.edit(msg)
	case tea.PasteMsg:
		if !mrIsText(mr.focus) {
			return mr, nil
		}
		return mr.edit(oneLinePaste(msg))
	}
	return mr, nil
}

// edit passes msg on to the text field in focus, and makes the names again if it changed.
func (mr multiRenameModal) edit(msg tea.Msg) (modal, tea.Cmd) {
	before := mr.inputs[mr.focus].Value()
	var cmd tea.Cmd
	mr.inputs[mr.focus], cmd = mr.inputs[mr.focus].Update(msg)
	if mr.inputs[mr.focus].Value() != before {
		mr = mr.refresh()
	}
	return mr, cmd
}

// submit starts the job that renames the entries whose names change, if every new name
// can be used; otherwise it says why not and stays open.
func (mr multiRenameModal) submit(m *model) (modal, tea.Cmd) {
	changes, problems, _ := mr.counts()
	switch {
	case mr.ruleErr != "":
		mr.note = "Not renamed: " + mr.ruleErr
		return mr, nil
	case problems > 0:
		mr.note = fmt.Sprintf("Not renamed: %s marked ! cannot be used", countOf(problems, "name"))
		return mr, nil
	case changes == 0:
		mr.note = "Nothing to rename: every name stays as it is"
		return mr, nil
	}
	if err := localOnly("Rename", mr.src); err != nil {
		return nil, m.reportError(err)
	}
	items := make([]renameItem, 0, changes)
	for i, c := range mr.checks {
		if c.problem == renameOK {
			items = append(items, renameItem{file: mr.files[i], to: c.to})
		}
	}
	return nil, m.startJob(multiRenameJob(mr.paneID, mr.src, mr.dir, mr.dirID, items))
}

// The dialog's layout.

// mrLayout is what the dialog shows in a box: which of its optional parts, and how many
// rows of the table.
type mrLayout struct {
	inner, innerHeight     int
	title, sep, hints, key bool
	hintLines, keyLines    []string
	rows                   int
}

// layout fits the dialog into a width×height box: the fields and the status line always
// (the status line first, and the fields cut at the bottom, if even they do not fit),
// then the hints, the title, the line over the table and the placeholders' key, each only
// while the table keeps rows for at least three entries (or all of them).
func (mr multiRenameModal) layout(m *model, width, height int) mrLayout {
	st := &m.styles
	l := mrLayout{inner: max(width-st.panel.GetHorizontalFrameSize(), 0), innerHeight: max(height-st.panel.GetVerticalFrameSize(), 0)}
	l.hintLines = wrapHints(l.inner, "Tab next field", "Space change", "Enter rename", "Esc cancel")
	l.keyLines = wrapHints(l.inner, "[N] name", "[E] extension", "[C] counter", "[P] folder", "[N2-5] characters 2 to 5", "[[] a [", "regex: ${1} is group 1")
	used := len(mr.fieldLines(m, l.inner)) + 1
	want := min(3, len(mr.files))
	take := func(n int) bool {
		if l.innerHeight-used-n < want {
			return false
		}
		used += n
		return true
	}
	l.hints = take(len(l.hintLines))
	l.title = take(1)
	l.sep = take(1)
	l.key = take(len(l.keyLines))
	l.rows = max(l.innerHeight-used, 0)
	return l
}

func (mr multiRenameModal) paneView(m *model, width, height int) string {
	st := &m.styles
	l := mr.layout(m, width, height)
	inner := l.inner
	var lines []string
	if l.title {
		lines = append(lines, st.heading.Render(ansi.Truncate("Rename "+countOf(len(mr.files), "item"), inner, "…")))
	}
	fields := mr.fieldLines(m, inner)
	cramped := l.innerHeight < len(fields)+1 // Not even the fields and the status line fit
	if cramped {
		lines = append(lines, mr.statusLine(m, inner)) // First, so that a refusal shows
	}
	lines = append(lines, fields...)
	if l.key {
		for _, k := range l.keyLines {
			lines = append(lines, st.secondary.Render(k))
		}
	}
	if l.sep {
		lines = append(lines, st.separator.Render(strings.Repeat("─", inner)))
	}
	scroll := max(min(mr.scroll, len(mr.checks)-l.rows), 0)
	for i := scroll; i < min(scroll+l.rows, len(mr.checks)); i++ {
		lines = append(lines, mr.row(m, i, inner))
	}
	for range l.rows - (min(scroll+l.rows, len(mr.checks)) - scroll) {
		lines = append(lines, "")
	}
	if !cramped {
		lines = append(lines, mr.statusLine(m, inner))
	}
	if l.hints {
		for _, h := range l.hintLines {
			lines = append(lines, st.secondary.Render(h))
		}
	}
	lines = lines[:min(len(lines), l.innerHeight)]
	return st.panel.Width(width).Height(height).MaxWidth(width).MaxHeight(height).Render(strings.Join(lines, "\n"))
}

// fieldLines are the lines of the fields, inner cells wide.
func (mr multiRenameModal) fieldLines(m *model, inner int) []string {
	st := &m.styles
	label := func(field int, text string) string {
		if field == mr.focus {
			return st.cursor.Render(text)
		}
		return text
	}
	input := func(field, width int) string {
		in := mr.inputs[field]
		if v := in.Value(); safeText(v) != v { // Drawn made safe, a character for a character
			pos := in.Position()
			in.SetValue(safeText(v))
			in.SetCursor(pos)
		}
		in.SetStyles(st.input)
		in.SetWidth(max(width-1, 1)) // A cell for the cursor at the end
		return st.bidi.input(in, fieldBox)
	}
	text := func(field int, name string) string {
		return label(field, fmt.Sprintf("%-*s", mrLabel, name)) + input(field, inner-mrLabel)
	}
	box := "[ ]"
	if mr.regex {
		box = "[x]"
	}
	lines := []string{text(mrName, "Name"), text(mrExt, "Ext"), text(mrFind, "Find"), text(mrReplace, "Replace")}
	// The others share a line where it is wide enough, and take a line each where not.
	toggles := []string{label(mrRegex, "Regex "+box), label(mrCase, "Case "+mr.letterCase.String())}
	counter := []string{
		label(mrStart, fmt.Sprintf("%-*s", mrLabel, "Counter")) + input(mrStart, 6),
		label(mrStep, "Step") + " " + input(mrStep, 4),
		label(mrWidth, "Width") + " " + input(mrWidth, 3),
	}
	if inner < ansi.StringWidth(strings.Join(toggles, "  ")) {
		lines = append(lines, toggles...)
	} else {
		lines = append(lines, strings.Join(toggles, "  "))
	}
	if inner < ansi.StringWidth(strings.Join(counter, " ")) {
		lines = append(lines, counter[0],
			label(mrStep, fmt.Sprintf("%-*s", mrLabel, "Step"))+input(mrStep, 6),
			label(mrWidth, fmt.Sprintf("%-*s", mrLabel, "Width"))+input(mrWidth, 6))
	} else {
		lines = append(lines, strings.Join(counter, " "))
	}
	for i, l := range lines {
		lines[i] = ansi.Truncate(l, inner, "")
	}
	return lines
}

// row is the line of the table for entry i: a mark ("!" for a name that cannot be used),
// the old name and the new one; only the new one when the box is narrow.
func (mr multiRenameModal) row(m *model, i, inner int) string {
	st := &m.styles
	c := mr.checks[i]
	mark, style := "  ", lipgloss.NewStyle()
	switch c.problem {
	case renameSame:
		style = st.secondary
	case renameOK:
	default:
		mark, style = "! ", st.conflictError
	}
	arrow := m.jobGlyphs().arrow
	room := max(inner-ansi.StringWidth(mark), 0)
	newName := safeText(c.to)
	// In a window each name is a text of its own (bidi.go): the mark, the column's blanks
	// and the arrow are Twin's and stay outside both.
	if room < 24 {
		return style.Render(mark + st.bidi.name(truncateMiddle(newName, room)))
	}
	w := (room - ansi.StringWidth(arrow)) / 2
	old := truncateMiddle(safeText(mr.files[i].Name), w)
	pad := strings.Repeat(" ", max(w-ansi.StringWidth(old), 0))
	return style.Render(mark + st.bidi.name(old) + pad + arrow + st.bidi.name(truncateMiddle(newName, room-w-ansi.StringWidth(arrow))))
}

// statusLine says what Enter would do, or why it would not.
func (mr multiRenameModal) statusLine(m *model, inner int) string {
	st := &m.styles
	changes, problems, why := mr.counts()
	text, style := fmt.Sprintf("%d of %d names change", changes, len(mr.files)), st.secondary
	switch {
	case mr.note != "":
		text, style = mr.note, st.note
	case mr.ruleErr != "":
		text, style = mr.ruleErr, st.conflictError
	case problems == 1:
		text, style = "! "+why, st.conflictError
	case problems > 1:
		text, style = fmt.Sprintf("! %d names cannot be used: %s", problems, why), st.conflictError
	}
	return style.Render(ansi.Truncate(safeText(text), inner, "…"))
}

func (mr multiRenameModal) statusView(*model) string { return "" }
