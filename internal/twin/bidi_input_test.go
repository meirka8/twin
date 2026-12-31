package twin

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/meirka8/twin/internal/cellgrid"
)

// fieldScene is a text field with a value in it, in twin-fm's model: its name, the model
// with the field open and empty, and the text the screen's row of the field holds beside
// the value (its prompt or its label), to find the row by.
type fieldScene struct {
	name  string
	open  func(t *testing.T) model
	by    string
	shell bool // Shell text: read from the left whatever it holds
	// scrolls says the field scrolls a value wider than itself, so that the cursor stays in
	// sight. The others have no width while they are typed in, only when they are drawn:
	// a value wider than they are is cut at the field's right end, or by the screen's, or
	// wrapped by the dialog's box, the cursor with it, in twin-fm as in a window.
	scrolls bool
	flush   bool // In a dialog's box: a value read from the right is flush right in the field's width
}

// pasted is m with text put into its field, as a paste, and then the keys pressed.
func pasted(t *testing.T, m model, text string, keys ...tea.Msg) model {
	t.Helper()
	m = send(t, m, tea.PasteMsg{Content: text})
	for _, k := range keys {
		m = send(t, m, k)
	}
	return m
}

// fieldScenes are Twin's text fields, each open and empty.
func fieldScenes() []fieldScene {
	local := func(t *testing.T) model {
		m := localHebrew(t)
		m = send(t, m, tea.WindowSizeMsg{Width: 120, Height: 24})
		return m
	}
	return []fieldScene{
		{name: "a prompt: new folder", by: "Create folder: ", open: func(t *testing.T) model { return send(t, local(t), press(tea.KeyF7)) }},
		{name: "a prompt: rename", by: "Rename to: ", open: func(t *testing.T) model {
			m := send(t, cursorTo(t, local(t), nameDigits), tea.KeyPressMsg{Code: tea.KeyF6, Mod: tea.ModShift})
			m = send(t, m, press(tea.KeyEnd))
			for range len([]rune(nameDigits)) { // Emptied: the scenes put their own value in
				m = send(t, m, press(tea.KeyBackspace))
			}
			return m
		}},
		{name: "the command line", by: "❯ ", shell: true, scrolls: true, open: func(t *testing.T) model {
			t.Setenv("SHELL", "/bin/bash")
			return send(t, local(t), key(':'))
		}},
		{name: "the filter", by: "⌕ ", scrolls: true, open: func(t *testing.T) model { return send(t, bidiModel(t, 120, 24), ctrl('f')) }},
		{name: "the find dialog", by: "> Name", flush: true, open: func(t *testing.T) model {
			return send(t, local(t), tea.KeyPressMsg{Code: tea.KeyF7, Mod: tea.ModAlt})
		}},
		{name: "the connect dialog", by: "> ", flush: true, open: func(t *testing.T) model { return send(t, bidiModel(t, 120, 24), alt('s')) }},
		{name: "the pack dialog", by: packNameLabel, flush: true, scrolls: true, open: func(t *testing.T) model {
			m := send(t, cursorTo(t, local(t), nameDigits), tea.KeyPressMsg{Code: tea.KeyF5, Mod: tea.ModAlt})
			m = send(t, m, press(tea.KeyEnd))
			for range 80 {
				m = send(t, m, press(tea.KeyBackspace))
			}
			return m
		}},
		{name: "the multi-rename dialog", by: "Name  ", flush: true, open: func(t *testing.T) model {
			m := local(t)
			m = send(t, send(t, cursorTo(t, m, nameDigits), press(tea.KeyInsert)), press(tea.KeyInsert))
			m = send(t, m, ctrl('m'))
			for range 20 {
				m = send(t, m, press(tea.KeyBackspace))
			}
			return m
		}},
		{name: "the owner dialog", by: "> User:", flush: true, open: func(t *testing.T) model {
			m := runAction(t, cursorTo(t, local(t), nameDigits), "chown")
			for range 40 { // Its field has the owner's name: emptied
				m = send(t, m, press(tea.KeyBackspace))
			}
			return m
		}},
		{name: "the palette", by: "> ", flush: true, open: func(t *testing.T) model { return send(t, bidiModel(t, 120, 24), ctrl('p')) }},
		{name: "the conflict dialog's new name", by: "> ", flush: true, open: func(t *testing.T) model {
			src, dst := conflictDirs(t, map[string]string{"שלום.txt": "new"}, map[string]string{"שלום.txt": "old"})
			m := send(t, startConflicts(t, src, dst, false), tea.WindowSizeMsg{Width: 120, Height: 24})
			m = send(t, send(t, m, key('r')), press(tea.KeyEnd))
			for range 40 { // The name offered: emptied
				m = send(t, m, press(tea.KeyBackspace))
			}
			if c, ok := top(m).(conflictModal); !ok || !c.renaming || c.input.Value() != "" {
				t.Fatalf("no field for a new name: %T", top(m))
			}
			return m
		}},
	}
}

// The values the fields are tried with: read from the right, with a number and a Latin
// extension; read from the left with Hebrew in it; and two wider than any field, whose
// end is of the other direction than their start.
const (
	fieldHebrew  = "שלום עולם 2024.txt"
	fieldMixed   = "report שלום.txt"
	fieldWideRTL = "שלום עולם ועוד מילים בעברית ואחריהן " + "a long tail of Latin words that fills more than the widest field there is in any dialog, and then some more of it, to the very end"
	fieldWideLTR = "Latin first, and then " + "הרבה מאוד מילים בעברית שממלאות יותר מהשדה הרחב ביותר שיש בכל תיבת דו־שיח, ועוד קצת, ועוד קצת, ועוד קצת, ועוד קצת, עד הסוף ממש"
)

// fieldValue is a state a field is tried in: a value and the keys pressed after it, which
// put the cursor at its start, in its middle or leave it past its end.
type fieldValue struct {
	name, text string
	keys       []tea.Msg
}

func fieldValues() []fieldValue {
	home, right := press(tea.KeyHome), press(tea.KeyRight)
	return []fieldValue{
		{"the cursor past the end", fieldHebrew, nil},
		{"the cursor at the start", fieldHebrew, []tea.Msg{home}},
		{"the cursor in the middle", fieldHebrew, []tea.Msg{home, right, right, right, right, right, right, right}},
		{"read from the left", fieldMixed, []tea.Msg{home, right, right, right, right, right, right, right, right}},
		{"wider than the field, at its end", fieldWideRTL, nil},
		{"wider than the field, at its start", fieldWideRTL, []tea.Msg{home}},
		{"wider than the field and read from the left, at its end", fieldWideLTR, nil},
		{"wider than the field and read from the left, at its start", fieldWideLTR, []tea.Msg{home}},
	}
}

// shownScenes are the places a typed value, or shell text, is drawn with no cursor: the
// quick search in the status line, a pane's filter once it is set, the command history,
// and the list of matches after the command line.
func shownScenes() map[string]func(t *testing.T) model {
	local := func(t *testing.T) model {
		t.Setenv("SHELL", "/bin/bash")
		return send(t, localHebrew(t), tea.WindowSizeMsg{Width: 120, Height: 24})
	}
	return map[string]func(t *testing.T) model{
		"the quick search": func(t *testing.T) model {
			m := bidiModel(t, 120, 24)
			for _, r := range "דוח 2" {
				m = send(t, m, key(r))
			}
			return m
		},
		"a filter that is set": func(t *testing.T) model {
			return send(t, pasted(t, send(t, bidiModel(t, 120, 24), ctrl('f')), "*ו* 2"), press(tea.KeyEnter))
		},
		"the command history": func(t *testing.T) model {
			m := local(t)
			for _, line := range []string{"ls 'שלום עולם.txt' | wc -l", "echo שלום", "cat דוח\\ 2024.pdf > /dev/null", "plain"} {
				if _, err := m.cmdHistory.record(line); err != nil {
					t.Fatal(err)
				}
			}
			return runAction(t, m, "command_history")
		},
		"the list of matches": func(t *testing.T) model {
			m := pasted(t, send(t, local(t), key(':')), "ls ''")
			return send(t, send(t, m, press(tea.KeyTab)), press(tea.KeyTab)) // Nothing in common to add, then the list
		},
	}
}

// fieldOf finds the field of the text input of w, a window's model: the one field of the
// frame that holds the cursor's cell, which is drawn in reverse; ok is false when the
// cursor is in no field. It returns the row's cells as they are seen, the field and the
// column the cursor is seen at.
func fieldOf(t *testing.T, w model) (seen []cellgrid.Cell, f cellgrid.Field, cursor int, ok bool) {
	t.Helper()
	w.syncScreen()
	raw := w.render()
	wholeMarks(t, "the frame", raw)
	g := cellgrid.Parse(raw, w.width, w.height)
	at, row := -1, -1
	for y := range g.Height() {
		for x, c := range g.Row(y) {
			if c.Attrs.Has(cellgrid.Reverse) {
				if at >= 0 {
					t.Fatalf("two cells are drawn in reverse: column %d of row %d and column %d of row %d", at, row, x, y)
				}
				at, row = x, y
			}
		}
	}
	if at < 0 {
		t.Fatalf("no cell is drawn in reverse: no cursor\n%s", ansi.Strip(raw))
	}
	for _, field := range g.Fields(row) {
		if at >= field.X0 && at < field.X1 {
			f, ok = field, true
		}
	}
	cursor = at
	g.ToVisual(&cellgrid.Bidi{Moved: func(y, from, to int) {
		if y == row && from == at {
			cursor = to
		}
	}})
	if !g.Row(row)[cursor].Attrs.Has(cellgrid.Reverse) {
		t.Fatalf("the cursor is not seen where its cell went, column %d: %q", cursor, cellsText(g.Row(row)))
	}
	return slices.Clone(g.Row(row)), f, cursor, ok
}

// Every text field, with every value: the value in view is one field, read from the side
// of the whole value's first letter (shell text from the left), flush right in a dialog's
// box and after its prompt on a line; the cursor is seen on the character it stands on,
// and past the end of a value read from the right at the value's left end; and the frame
// without its marks is twin-fm's.
func TestBidiFieldsRead(t *testing.T) {
	for _, sc := range fieldScenes() {
		t.Run(sc.name, func(t *testing.T) {
			open := sc.open(t)
			// Empty, and with no right-to-left character: no field, the cursor where it was.
			for _, text := range []string{"", "plain.txt"} {
				m := pasted(t, open, text)
				if _, f, _, ok := fieldOf(t, inWindow(m)); ok {
					t.Errorf("with %q typed the field %v holds the cursor", text, f)
				}
				if w := inWindow(m); unmarked(w.render()) != m.render() {
					t.Errorf("with %q typed the window's frame without its marks is not twin-fm's", text)
				}
			}
			for _, v := range fieldValues() {
				m := pasted(t, open, v.text, v.keys...)
				w := inWindow(m)
				if unmarked(w.render()) != m.render() {
					t.Fatalf("%s: the frame without its marks is not twin-fm's", v.name)
				}
				if wide := v.text == fieldWideRTL || v.text == fieldWideLTR; wide && !sc.scrolls {
					// Cut, or wrapped by its box, as twin-fm has it: the marks are whole.
					wholeMarks(t, v.name, w.render())
					continue
				}
				seen, f, cursor, ok := fieldOf(t, w)
				row := cellsText(seen)
				if !ok {
					t.Fatalf("%s: the cursor is in no field: %q", v.name, row)
				}
				wantRTL := !sc.shell && v.text != fieldMixed && v.text != fieldWideLTR
				if f.RTL != wantRTL {
					t.Errorf("%s: the field %v is read from the right: %v, want %v: %q", v.name, f, f.RTL, wantRTL, row)
				}
				if before := cellsText(seen[:f.X0]); !strings.Contains(before, strings.TrimRight(sc.by, " ")) {
					t.Errorf("%s: the field %v does not come after %q: %q", v.name, f, sc.by, row)
				}
				// The cursor: on the character it stands on, or a blank past the end.
				value := []rune(v.text)
				pos := len(value)
				if len(v.keys) > 0 {
					pos = len(v.keys) - 1 // Home, then as many to the right
				}
				want := " "
				if pos < len(value) {
					want = string(value[pos])
				}
				if got := seen[cursor].Text; got != want {
					t.Errorf("%s: the cursor is seen on %q, want %q, the character %d of the value: %q", v.name, got, want, pos, row)
				}
				if v.text != fieldHebrew {
					continue
				}
				// A short value, read from the right unless it is shell text: where it sits
				// and where the cursor is seen in it.
				inField := cellsText(seen[f.X0:f.X1])
				text := strings.TrimSpace(inField)
				first := f.X0 + len([]rune(inField)) - len([]rune(strings.TrimLeft(inField, " "))) // The column of its leftmost character
				last := first + len([]rune(text)) - 1
				switch {
				case sc.shell:
					if text != "2024 "+reversed("שלום עולם")+".txt" {
						t.Errorf("%s: shell text is seen as %q", v.name, text)
					}
					if pos == len(value) && cursor != last+1 {
						t.Errorf("%s: the cursor past the end is at column %d, not after the text's column %d: %q", v.name, cursor, last, row)
					}
				default:
					if text != "txt.2024 "+reversed("שלום עולם") {
						t.Errorf("%s: the value is seen as %q", v.name, text)
					}
					if pos == len(value) && cursor != first-1 {
						t.Errorf("%s: the cursor past the end is at column %d, not left of the value's column %d: %q", v.name, cursor, first, row)
					}
					if pos == 0 && cursor != last {
						t.Errorf("%s: the cursor on the first letter is at column %d, not at the value's right end, column %d: %q", v.name, cursor, last, row)
					}
					// In a box the field is the input's whole width and the value is flush right
					// in it; on a line it is the value's cells, right after the prompt.
					if last != f.X1-1 {
						t.Errorf("%s: the value ends at column %d of the field %v, not at its right end: %q", v.name, last, f, row)
					}
					if wider := f.X1-f.X0 > len(value)+1; wider != sc.flush {
						t.Errorf("%s: the field %v is wider than the value's %d cells: %v, want %v: %q", v.name, f, len(value), wider, sc.flush, row)
					}
				}
			}
		})
	}
}

// A value drawn with no cursor, and shell text: the quick search and a filter that is set
// are a text read from the side of their first letter, each line of the command history
// one read from the left, each match after the command line a name.
func TestBidiValuesShown(t *testing.T) {
	scenes := shownScenes()
	// fields are the texts of the fields of a scene's frame, with the side each is read
	// from; status says only those of the status line, where a prompt and its list are.
	fields := func(t *testing.T, name string, status bool) ([]string, model) {
		t.Helper()
		m := scenes[name](t)
		w := inWindow(m)
		w.syncScreen()
		raw := w.render()
		wholeMarks(t, name, raw)
		if unmarked(raw) != m.render() {
			t.Fatalf("%s: the frame without its marks is not twin-fm's", name)
		}
		var out []string
		rows := strings.Split(raw, "\n")
		if status {
			rows = rows[len(rows)-2 : len(rows)-1] // Above the key bar
		}
		for _, row := range rows {
			row = ansi.Strip(strings.NewReplacer(sdsRTL, "⟦R:", sdsLTR, "⟦L:", sdsEnd, "⟧").Replace(row))
			for rest := row; ; {
				i := strings.Index(rest, "⟦")
				j := strings.Index(rest, "⟧")
				if i < 0 || j < i {
					break
				}
				out = append(out, rest[i+len("⟦"):j])
				rest = rest[j+len("⟧"):]
			}
		}
		return out, w
	}
	has := func(t *testing.T, name string, got []string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !slices.Contains(got, want) {
				t.Errorf("%s: no field %q among %q", name, want, got)
			}
		}
	}
	got, _ := fields(t, "the quick search", true)
	has(t, "the quick search", got, "R:דוח 2")
	got, _ = fields(t, "a filter that is set", false)
	has(t, "a filter that is set", got, "R:*ו* 2") // "*" is no letter: the Hebrew one is its first
	got, _ = fields(t, "the command history", false)
	has(t, "the command history", got, "L:ls 'שלום עולם.txt' | wc -l", "L:echo שלום", "L:cat דוח\\ 2024.pdf > /dev/null")
	// The status line of the command line: the prompt's folder a text of its own, the
	// line with the match in it one field read from the left, then every match a name: the
	// one in the line, a folder without its "/", and those after it.
	got, w := fields(t, "the list of matches", true)
	if c := cmdline(t, w); c.cycling() == nil {
		t.Fatalf("no list of matches is shown: %q", c.input.Value())
	}
	if want := []string{"R:עברית", "L:ls 'דוח 2024.pdf' ", "R:" + nameDigits, "R:" + nameWords, "R:" + nameFolder}; !slices.Equal(got, want) {
		t.Errorf("the command line's fields are %q, want %q", got, want)
	}
}

// The field's marks, on the textinput itself (bidiMarks.input): what is inside the field,
// where it starts and ends, and which way it reads.
func TestBidiInput(t *testing.T) {
	colours := inputStyles(lipgloss.NewStyle().Foreground(lipgloss.Color("#cdd6f4")).Background(lipgloss.Color("#313244")))
	plain := inputStyles(lipgloss.NewStyle())
	field := func(prompt, value string, width, pos int, focused bool, st textinput.Styles) textinput.Model {
		in := textinput.New()
		in.Prompt = prompt
		in.SetStyles(st)
		in.SetWidth(width)
		in.SetValue(value)
		in.SetCursor(pos)
		if focused {
			in.Focus()
		} else {
			in.Blur()
		}
		return in
	}
	long := strings.Repeat("שלום ", 4) + strings.Repeat("abcd ", 12)  // Hebrew first, a Latin end
	other := strings.Repeat("abcd ", 4) + strings.Repeat("שלום ", 12) // Latin first, a Hebrew end
	for _, tc := range []struct {
		name   string
		in     textinput.Model
		place  fieldPlace
		rtl    bool // The field reads from the right
		cells  int  // The cells of the field; 0 for no field at all
		inside string
	}{
		{"a value read from the right, on a line", field("Name: ", "שלום 12", 0, 7, true, colours), fieldLine, true, 8, "שלום 12 "},
		{"the cursor in it", field("Name: ", "שלום 12", 0, 2, true, colours), fieldLine, true, 7, "שלום 12"},
		{"in a field with a width, on a line: the value's cells", field("> ", "שלום 12", 20, 7, true, colours), fieldLine, true, 8, "שלום 12 "},
		{"the same with the cursor in it", field("> ", "שלום 12", 20, 0, true, colours), fieldLine, true, 7, "שלום 12"},
		{"in a box: the field's whole width", field("> ", "שלום 12", 20, 7, true, colours), fieldBox, true, 21, "שלום 12" + strings.Repeat(" ", 14)},
		{"in a box, the cursor in it", field("> ", "שלום 12", 20, 3, true, colours), fieldBox, true, 21, "שלום 12" + strings.Repeat(" ", 14)},
		{"in a box, without the keyboard", field("", "שלום 12", 20, 7, false, colours), fieldBox, true, 21, "שלום 12" + strings.Repeat(" ", 14)},
		{"read from the left, in a box: the value's cells", field("> ", "ab שלום", 20, 7, true, colours), fieldBox, false, 8, "ab שלום "},
		{"shell text that starts with Hebrew", field("", "שלום | wc", 30, 9, true, colours), fieldShell, false, 10, "שלום | wc "},
		{"shell text with a width, the cursor in it", field("", "echo שלום", 30, 4, true, colours), fieldShell, false, 9, "echo שלום"},
		{"no colours: the cursor's blank is the value's", field("> ", "שלום", 20, 4, true, plain), fieldLine, true, 5, "שלום "},
		{"no colours, in a box", field("> ", "שלום", 20, 4, true, plain), fieldBox, true, 21, "שלום" + strings.Repeat(" ", 17)},
		{"no colours and without the keyboard: no cursor", field("> ", "שלום", 20, 4, false, plain), fieldLine, true, 4, "שלום"},
		{"blanks typed at its end are the value's", field("> ", "שלום   ", 20, 2, true, colours), fieldLine, true, 7, "שלום   "},
		{"the cursor on a blank typed at its end", field("> ", "שלום   ", 20, 5, true, colours), fieldLine, true, 7, "שלום   "},
		{"the cursor after blanks typed at its end", field("> ", "שלום   ", 20, 7, true, colours), fieldLine, true, 8, "שלום    "},
		{"a mark before its first letter", field("> ", "\u05b8שלום", 0, 5, true, colours), fieldLine, true, 5, "שלום "},
		// textinput counts a blank with a spacing mark on it as two cells and so fills one
		// short of what ansi.StringWidth takes for the width: the blanks are still the fill.
		{"a spacing mark on a blank, on a line: the value's cells", field("> ", "שלום \u093eעולם", 14, 0, true, colours), fieldLine, true, 9, ""},
		{"the same without colours", field("> ", "שלום \u093eעולם", 14, 0, true, plain), fieldLine, true, 9, ""},
		// Wider than the field: the base is the whole value's, whatever part is in view.
		{"a long value at its end, where only Latin is in view", field("> ", long, 12, utf8.RuneCountInString(long), true, colours), fieldBox, true, 13, ""},
		{"the same on a line", field("> ", long, 12, utf8.RuneCountInString(long), true, colours), fieldLine, true, 13, ""},
		{"a long value at its start", field("> ", long, 12, 0, true, colours), fieldBox, true, 13, ""},
		{"a long value read from the left at its end, where only Hebrew is in view", field("> ", other, 12, utf8.RuneCountInString(other), true, colours), fieldBox, false, 13, ""},
		{"no right-to-left character", field("> ", "plain 12", 20, 3, true, colours), fieldBox, false, 0, ""},
		{"empty", field("> ", "", 20, 0, true, colours), fieldBox, false, 0, ""},
		{"empty, with a placeholder", func() textinput.Model {
			in := field("> ", "", 20, 0, true, colours)
			in.Placeholder = "שם הקובץ"
			return in
		}(), fieldBox, false, 0, ""},
	} {
		view := tc.in.View()
		got := bidiOn.input(tc.in, tc.place)
		if unmarked(got) != view || !balanced(got) {
			t.Errorf("%s: %q is not the view %q with whole marks", tc.name, got, view)
			continue
		}
		if off := bidiOff.input(tc.in, tc.place); off != view {
			t.Errorf("%s: with the marks off, %q", tc.name, off)
		}
		g := cellgrid.Parse(got, 80, 1)
		fs := slices.Clone(g.Fields(0))
		if tc.cells == 0 {
			if len(fs) != 0 || got != view {
				t.Errorf("%s: the fields %v in %q", tc.name, fs, got)
			}
			continue
		}
		prompt := ansi.StringWidth(tc.in.Prompt)
		if len(fs) != 1 || fs[0].RTL != tc.rtl || fs[0].X0 != prompt || fs[0].X1-fs[0].X0 != tc.cells {
			t.Errorf("%s: the fields are %v, want one of %d cells from column %d, read from the right: %v\n%q", tc.name, fs, tc.cells, prompt, tc.rtl, got)
			continue
		}
		if inside := cellsText(g.Row(0)[fs[0].X0:fs[0].X1]); tc.inside != "" && inside != tc.inside {
			t.Errorf("%s: the field holds %q, want %q", tc.name, inside, tc.inside)
		}
		// The cursor's cell is in the field, wherever the cursor is.
		for x, c := range g.Row(0) {
			if c.Attrs.Has(cellgrid.Reverse) && (x < fs[0].X0 || x >= fs[0].X1) {
				t.Errorf("%s: the cursor, at column %d, is outside the field %v: %q", tc.name, x, fs[0], got)
			}
		}
	}
	// Shell text, and the matches of a completion.
	r, l := func(s string) string { return sdsRTL + s + sdsEnd }, func(s string) string { return sdsLTR + s + sdsEnd }
	for in, want := range map[string]string{"": "", "ls -l": "ls -l", "שלום | wc": l("שלום | wc"), "echo שלום": l("echo שלום")} {
		if got := bidiOn.shell(in); got != want || bidiOff.shell(in) != in {
			t.Errorf("shell(%q) = %q, want %q", in, got, want)
		}
	}
	for in, want := range map[string]string{
		"":             "",
		"apple  pear/": "apple  pear/",
		"שלום.txt":     r("שלום.txt"),
		"…  תיקייה/  report דוח.pdf  ":                        "…  " + r("תיקייה") + "/  " + l("report דוח.pdf") + "  ",
		"  דוח 2024.pdf  +2 more, 1 cannot be typed for bash": "  " + r("דוח 2024.pdf") + "  +2 more, 1 cannot be typed for bash",
	} {
		if got := matchNames(bidiOn, in); got != want || matchNames(bidiOff, in) != in {
			t.Errorf("matchNames(%q) = %q, want %q", in, got, want)
		}
	}
	if !fieldBox.flushRight() || fieldLine.flushRight() || fieldShell.flushRight() {
		t.Error("a value read from the right is flush right in a box, and nowhere else")
	}
}

// fieldValueOf is the value of the text field m has open, as the model holds it: what an
// operation is given. ok is false when the dialog on top has none.
func fieldValueOf(m model) (string, bool) {
	switch d := top(m).(type) {
	case inputModal:
		return d.input.Value(), true
	case cmdlineModal:
		return d.input.Value(), true
	case filterModal:
		return d.pane(&m).filter.Value(), true
	case findModal:
		return d.inputs[findRowName].Value(), true
	case connectModal:
		return d.input.Value(), true
	case packModal:
		return d.name.Value(), true
	case multiRenameModal:
		return d.inputs[mrName].Value(), true
	case chownModal:
		return d.user.Value(), true
	case paletteModal:
		return d.input.Value(), true
	case conflictModal:
		return d.input.Value(), true
	}
	return "", false
}

// No mark is ever in a value: a field drawn in a window holds what was typed, and what an
// operation is given is that. A folder made from the window's prompt has the name typed,
// and a line run from its command line goes to the history as it was typed.
func TestBidiFieldsKeepTheirValue(t *testing.T) {
	for _, sc := range fieldScenes() {
		for _, text := range []string{fieldHebrew, fieldMixed} {
			w := inWindow(sc.open(t))
			w = pasted(t, w, text, press(tea.KeyLeft))
			if raw := w.render(); !sdsMark.MatchString(raw) {
				t.Fatalf("%s: the window's frame has no mark", sc.name)
			}
			switch v, ok := fieldValueOf(w); {
			case !ok:
				t.Fatalf("%s: no field in %T", sc.name, top(w))
			case sc.name == "the connect dialog" && v == "": // It takes no blank: the paste is refused whole
			case v != text:
				t.Errorf("%s: the field holds %+q, want %+q", sc.name, v, text)
			}
		}
	}
	// The prompt for a new folder, in a window: Enter makes the folder typed.
	w := inWindow(send(t, localHebrew(t), tea.WindowSizeMsg{Width: 120, Height: 24}))
	dir := w.leftPane.path
	w = pasted(t, send(t, w, press(tea.KeyF7)), "תיקייה חדשה 2")
	if !strings.Contains(w.render(), sdsRTL+"\x1b[") && !strings.Contains(w.render(), sdsRTL) {
		t.Fatal("the prompt's value is not marked")
	}
	w = send(t, w, press(tea.KeyEnter))
	if _, err := os.Lstat(filepath.Join(dir, "תיקייה חדשה 2")); err != nil || len(w.errLog) > 0 {
		t.Errorf("the folder typed was not made: %v; errors %v", err, w.errLog)
	}
	if entries, err := os.ReadDir(dir); err != nil || slices.ContainsFunc(entries, func(e os.DirEntry) bool { return strings.Contains(e.Name(), "\x1b") }) {
		t.Errorf("a name in the folder holds a mark: %v, %v", entries, err)
	}
	// The command line, in a window: the line recorded is the line typed.
	t.Setenv("SHELL", "/bin/bash")
	ran := stubExec(t, nil)
	c := inWindow(send(t, localHebrew(t), tea.WindowSizeMsg{Width: 120, Height: 24}))
	const line = "echo 'שלום עולם' דוח"
	c = pasted(t, send(t, c, key(':')), line)
	if raw := c.render(); !strings.Contains(raw, sdsLTR) {
		t.Fatal("the command line is not marked")
	}
	c = sendDropping(t, c, enterKy, keepToasts)
	if len(*ran) != 1 || sdsMark.MatchString(strings.Join((*ran)[0].args, " ")) || !slices.Contains((*ran)[0].env, "TWIN_LINE="+line) {
		t.Errorf("the program run from the command line is not given the line typed: %d runs", len(*ran))
	}
	if got := c.cmdHistory.entries(); len(got) == 0 || got[len(got)-1] != line && got[0] != line {
		t.Errorf("the history holds %+q, want %+q in it", got, line)
	}
}
