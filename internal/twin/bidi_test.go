package twin

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/meirka8/twin/internal/cellgrid"
)

// sdsMark matches the marks of right-to-left text, the only sequences a window's frame
// holds besides the styles'.
var sdsMark = regexp.MustCompile(`\x1b\[[012]\]`)

// emptyField matches a start and its end with no cell between them, only styles.
var emptyField = regexp.MustCompile(`\x1b\[[12]\](\x1b\[[0-9;:]*m)*\x1b\[0\]`)

// unmarked is frame without its marks.
func unmarked(frame string) string { return sdsMark.ReplaceAllString(frame, "") }

// inWindow is m as a Session has it: its views mark right-to-left text.
func inWindow(m model) model {
	m.onScreen.on = true
	m.restyle()
	return m
}

// hebrewDir is the folder of bidiFS with the names.
const hebrewDir = "/home/user/עברית"

// The names of bidiFS, by what they try.
const (
	nameWords   = "שלום עולם.txt"
	nameDigits  = "דוח 2024.pdf"
	nameBracket = "תמונה (3).jpg"
	nameMixed   = "report דוח.pdf"
	nameLatinIn = "קובץ final גרסה.docx"
	nameLong    = "קובץ עם שם ארוך מאוד מאוד שצריך לקצר באמצע.tar.gz"
	nameArabic  = "ملف عربي.txt"
	nameNiqqud  = "שָׁלוֹם.txt"
	nameLink    = "קישור"
	nameFolder  = "תיקייה"
)

// bidiFS is a folder of names in Hebrew, Arabic and Latin, of every shape a name takes.
func bidiFS() *fixtureFS {
	dir := hebrewDir + "/"
	files := map[string]string{dir + nameFolder + "/פנימי.txt": "", dir + "plain.txt": "", dir + nameLink: "", "/home/user/other/x": ""}
	for _, name := range []string{nameWords, nameDigits, nameBracket, nameMixed, nameLatinIn, nameLong, nameArabic, nameNiqqud} {
		files[dir+name] = "text"
	}
	s := newFixtureFS(files)
	s.meta[dir+nameLink] = file{Size: 9, Mode: fs.ModeSymlink | 0o777, ModTime: goldenTime, IsSymlink: true, LinkTarget: nameDigits}
	return s
}

// bidiModel is a model of both panes on bidiFS's folder, as twin-fm has it.
func bidiModel(t *testing.T, width, height int) model {
	t.Helper()
	return goldenModel(t, width, height, bidiFS(), hebrewDir, hebrewDir)
}

// What bidi.go says of the marks, each claim: a mark takes no cell, is cut through and
// keeps its end, is stripped, and stays where it is under a style, in a box, in a join and
// under MaxWidth. Wrapping leaves one open over the line's end, which is why a text is
// marked after it is wrapped.
func TestBidiMarksSurvive(t *testing.T) {
	const name = "שלום עולם.txt" // 13 cells
	s := sdsRTL + name + sdsEnd
	if w := ansi.StringWidth(s); w != 13 || lipgloss.Width(s) != 13 {
		t.Errorf("the marked name is %d cells wide, and %d for lipgloss", w, lipgloss.Width(s))
	}
	if got := ansi.Strip(s); got != name {
		t.Errorf("stripped: %q", got)
	}
	for width, want := range map[int]string{0: "", 1: "ש", 5: "שלום ", 12: "שלום עולם.tx", 13: name, 20: name} {
		if got := ansi.Truncate(s, width, ""); got != sdsRTL+want+sdsEnd {
			t.Errorf("cut to %d cells: %q", width, got)
		}
	}
	if got := ansi.Truncate(" "+s+"  1.5K", 8, ""); got != " "+sdsRTL+"שלום עו"+sdsEnd {
		t.Errorf("a row cut inside the name: %q", got)
	}
	// Under a style: every mark still there, once, in its order around the name's text.
	marks := func(s string) string { return strings.Join(sdsMark.FindAllString(s, -1), "") }
	style := lipgloss.NewStyle().Foreground(lipgloss.Color("#ff0000")).Background(lipgloss.Color("4")).Bold(true).Underline(true)
	box := lipgloss.NewStyle().Border(lipgloss.NormalBorder()).Width(22).Height(2)
	for what, got := range map[string]string{
		"a style":    style.Render(" " + s + "  "),
		"a box":      box.Render(style.Render(" "+s+"   ") + "\nab"),
		"a join":     lipgloss.JoinHorizontal(lipgloss.Top, box.Render(s), box.Render("x\ny")),
		"a join up":  lipgloss.JoinVertical(lipgloss.Left, "x", s, "a longer line than the name"),
		"MaxWidth":   lipgloss.NewStyle().MaxWidth(40).Render(" " + s + " "),
		"a cut join": ansi.Truncate(lipgloss.JoinHorizontal(lipgloss.Top, " "+s+" ", "│"), 16, ""),
	} {
		if marks(got) != sdsRTL+sdsEnd || !strings.Contains(ansi.Strip(got), name) {
			t.Errorf("%s: the marks are %q in %q", what, marks(got), got)
		}
		if i, j := strings.Index(got, sdsRTL), strings.Index(got, sdsEnd); !strings.Contains(ansi.Strip(got[i:j]), name) || strings.Contains(got[i:j], "\n") {
			t.Errorf("%s: the marks are not around the name in %q", what, got)
		}
	}
	// Wrapping: the start is on one line and the end on another.
	for what, got := range map[string]string{"a narrow box": lipgloss.NewStyle().Width(8).Render(s), "ansi.Wrap": ansi.Wrap(s, 6, "")} {
		lines := strings.Split(got, "\n")
		if len(lines) < 2 || !strings.Contains(lines[0], sdsRTL) || strings.Contains(lines[0], sdsEnd) {
			t.Errorf("%s: wrapping now keeps a mark whole: %q; a wrapped text could then be marked before it", what, got)
		}
	}
}

// A file cannot forge a mark: what draws its name and its text leaves no ESC of it, and
// none of Unicode's directional controls.
func TestBidiMarksCannotBeForged(t *testing.T) {
	const forged = "a" + sdsRTL + "b" + sdsEnd + "c\u202e\u2067x\u2069\u200f\u200e\u061c\x9b2]"
	for what, got := range map[string]string{"safeText": safeText(forged), "safePreview": safePreview(forged + "\n" + forged), "sgrOnly": sgrOnly(forged), "stripControls": stripControls(forged)} {
		if sdsMark.MatchString(got) || strings.ContainsAny(got, "\x1b\u202e\u2067\u2069\u200f\u200e\u061c\u009b") && what != "sgrOnly" || strings.Contains(got, "\x1b") {
			t.Errorf("%s leaves a mark or a control in %q", what, got)
		}
	}
	for _, r := range []rune{0x202a, 0x202b, 0x202c, 0x202d, 0x202e, 0x2066, 0x2067, 0x2068, 0x2069, 0x200e, 0x200f, 0x061c, 0x1b, 0x9b} {
		if !unsafeRune(r, utf8.RuneLen(r)) {
			t.Errorf("%U is drawn as it is", r)
		}
	}
	// A name with marks of its own and Hebrew: Twin's marks are around all of it, and
	// the name's are text.
	f := file{Name: "א" + sdsEnd + "ב" + sdsLTR + ".txt"}
	if got, want := fitName(f, 40, bidiOn), sdsRTL+"א?[0]ב?[1].txt"+sdsEnd; got != want {
		t.Errorf("a name with marks is drawn as %q, want %q", got, want)
	}
	g := cellgrid.Parse(" "+fitName(f, 40, bidiOn)+" ", 20, 1)
	if got := g.Fields(0); len(got) != 1 || got[0] != (cellgrid.Field{X0: 1, X1: 15, RTL: true}) || g.Skipped != 0 {
		t.Errorf("the grid reads the fields %v of it, and leaves %d things out", got, g.Skipped)
	}
}

// The marks of a text: by its first letter, a path a folder at a time, none without a
// right-to-left character or outside a window; and a field, which is marked whatever it
// holds.
func TestBidiMarks(t *testing.T) {
	r, l := func(s string) string { return sdsRTL + s + sdsEnd }, func(s string) string { return sdsLTR + s + sdsEnd }
	for _, tc := range []struct {
		in, text, path string
	}{
		{"", "", ""},
		{"plain.txt", "plain.txt", "plain.txt"},
		{"файл 日本 2024.txt", "файл 日本 2024.txt", "файл 日本 2024.txt"},
		{"שלום.txt", r("שלום.txt"), r("שלום.txt")},
		{"2024 דוח.pdf", r("2024 דוח.pdf"), r("2024 דוח.pdf")},
		{"(1) …דוח", r("(1) …דוח"), r("(1) …דוח")},
		{"report דוח.pdf", l("report דוח.pdf"), l("report דוח.pdf")},
		{"ملف.txt", r("ملف.txt"), r("ملف.txt")},
		// Right-to-left characters that are no letters: Hebrew punctuation, a digit of N'Ko.
		{"\u05f3\u05f4 2024", r("\u05f3\u05f4 2024"), r("\u05f3\u05f4 2024")},
		{"a \u05be 1", l("a \u05be 1"), l("a \u05be 1")},
		{"\u07c1\u07c2.txt", r("\u07c1\u07c2.txt"), r("\u07c1\u07c2.txt")},
		{"\u061f", r("\u061f"), r("\u061f")},
		// No character of a direction: marks, Arabic-Indic digits and their separators, signs.
		{"\u05b8\u05c1 123 !", "\u05b8\u05c1 123 !", "\u05b8\u05c1 123 !"},
		{"\u0663\u0664 \u0665\u066b\u0666 \u06f1\u060c \u066a.txt", "\u0663\u0664 \u0665\u066b\u0666 \u06f1\u060c \u066a.txt", "\u0663\u0664 \u0665\u066b\u0666 \u06f1\u060c \u066a.txt"},
		{"\u0663 \u05d0", r("\u0663 \u05d0"), r("\u0663 \u05d0")}, // And a letter after them decides
		{"src/שלום/a b/עולם.txt", l("src/שלום/a b/עולם.txt"), "src/" + r("שלום") + "/a b/" + r("עולם.txt")},
		{"תיקייה/x/…ם.txt", r("תיקייה/x/…ם.txt"), r("תיקייה") + "/x/" + r("…ם.txt")},
		{"/שלום/", r("/שלום/"), "/" + r("שלום") + "/"},
	} {
		if got := bidiOn.text(tc.in); got != tc.text {
			t.Errorf("text(%q) = %q, want %q", tc.in, got, tc.text)
		}
		if got := bidiOn.path(tc.in); got != tc.path {
			t.Errorf("path(%q) = %q, want %q", tc.in, got, tc.path)
		}
		// A field: the same marks where text has them, and one read from the left where it
		// has none; nothing for nothing.
		want := tc.text
		if tc.in != "" && tc.text == tc.in {
			lead, _ := joinedEnds(tc.in) // The marks at its start stay before the field
			want = tc.in[:lead] + l(tc.in[lead:])
		}
		if got := bidiOn.field(tc.in); got != want {
			t.Errorf("field(%q) = %q, want %q", tc.in, got, want)
		}
		for what, got := range map[string]string{"text": bidiOff.text(tc.in), "path": bidiOff.path(tc.in), "field": bidiOff.field(tc.in)} {
			if got != tc.in {
				t.Errorf("with the marks off, %s(%q) = %q", what, tc.in, got)
			}
		}
	}
}

// Whatever the grid would turn round, Twin marks: direction says of a text what the grid's
// classes say of its characters. Asked of the grid itself, every code point that can be a
// cell's: two cells of a right-to-left character (the classes R and AL of UAX #9) change
// places as loose text, and of no other; so a character the grid moves is one direction
// finds, for all of them, and a character direction finds is one the grid moves, for those
// the Unicode of this Go has (a mark that a later Unicode added in those blocks is a
// letter to an older unicode package: it marks more, never less). A letter read from the
// left keeps two Hebrew letters around it in their places, which a neutral or a digit
// would not: it is an L for the grid. Arabic-Indic digits are numbers to the rules, not
// text of a direction: alone they are moved by no rule, are not marked, and decide no
// base.
// joiners are names that start or end with what is one cluster with the character
// beside it: a spacing mark, a variation selector, a joiner, an emoji modifier, a
// combining mark and a Hangul vowel at the start, a prepended mark and a joiner at the
// end. A mark set between the two would make them two, of other cells.
var joiners = []string{"\u093eשלום", "\ufe0fשלום", "\u200dשלום", "\U0001f3fbשלום", "\u05b8שלום", "\u1160שלום", "\u0d4eשלום", "שלום\u0d4e", "שלום\u200d", "\u093eשלום\u0d4e"}

// joinerModel is twin-fm's model in a folder named odd below a Hebrew one, with a file
// and a folder of that name in it, and beside it a pane in Brief mode: what is drawn
// right of the left pane's header shows a header that is a cell too long or too short.
func joinerModel(t *testing.T, odd string, width, height int) model {
	t.Helper()
	dir := hebrewDir + "/" + odd
	files := map[string]string{dir + "/" + odd + ".txt": "text", dir + "/" + odd + "/x": "x"}
	for i := range 30 {
		files[fmt.Sprintf("%s/a/קובץ %02d.txt", dir, i)] = "x"
	}
	m := goldenModel(t, width, height, newFixtureFS(files), dir, dir+"/a")
	return send(t, send(t, send(t, m, press(tea.KeyTab)), alt('t')), press(tea.KeyTab))
}

// splitScenes are the places a row with wrappedName goes into a box, of splitModel.
func splitScenes() map[string]func(t *testing.T, m model) model {
	return map[string]func(t *testing.T, m model) model{
		"full":  func(_ *testing.T, m model) model { return m },
		"brief": func(t *testing.T, m model) model { return send(t, m, alt('t')) },
		"both panes brief": func(t *testing.T, m model) model {
			return send(t, send(t, send(t, m, alt('t')), press(tea.KeyTab)), alt('t'))
		},
		"icons, tabs and a branch": func(t *testing.T, m model) model {
			m = runAction(t, withIcons(t, m), "new_tab")
			m.leftPane.git = &gitStatus{Head: wrappedName, Dirty: 3}
			return send(t, m, press(tea.KeyDown))
		},
		"info":                   func(t *testing.T, m model) model { return send(t, send(t, m, press(tea.KeyDown)), ctrlL) },
		"quick view of a file":   func(t *testing.T, m model) model { return send(t, send(t, m, press(tea.KeyDown)), ctrlQ) },
		"quick view of a folder": func(t *testing.T, m model) model { return send(t, cursorTo(t, m, wrappedName), ctrlQ) },
		"the viewer":             func(t *testing.T, m model) model { return send(t, send(t, m, press(tea.KeyDown)), press(tea.KeyF3)) },
	}
}

// joinerScenes are the places a name is drawn, each with odd in it.
func joinerScenes(odd string) map[string]func(t *testing.T, m model) model {
	return map[string]func(t *testing.T, m model) model{
		"the path": func(_ *testing.T, m model) model { return m },
		"the name and the status line": func(t *testing.T, m model) model {
			return cursorTo(t, m, odd+".txt")
		},
		"tabs and a branch": func(t *testing.T, m model) model {
			m = runAction(t, m, "new_tab")
			m.leftPane.git = &gitStatus{Head: odd, Dirty: 3}
			return m
		},
		"a tab that is not shown": func(t *testing.T, m model) model {
			m = send(t, cursorTo(t, runAction(t, m, "new_tab"), "a"), press(tea.KeyEnter))
			m.leftPane.git = &gitStatus{Head: odd, Dirty: 3}
			return m
		},
		"a folder in the folder": func(t *testing.T, m model) model { // Two of them in the path
			return send(t, cursorTo(t, m, odd), press(tea.KeyEnter))
		},
		"info":       func(t *testing.T, m model) model { return send(t, cursorTo(t, m, odd+".txt"), ctrlL) },
		"the viewer": func(t *testing.T, m model) model { return send(t, cursorTo(t, m, odd+".txt"), press(tea.KeyF3)) },
	}
}

// A mark never stands inside a grapheme cluster (bidi.go, marked): for every character
// that reaches a frame as itself, at the start and at the end of a Hebrew text, in every
// place Twin puts a marked text, the marked line is the very cells of the unmarked one,
// each with its text. So a frame's layout, which is worked out without the marks, holds
// with them, and the guard of a border's span (span.as) has nothing to refuse.
func TestBidiMarksAtClusterEdges(t *testing.T) {
	const he = "ש"
	contexts := []struct {
		name string
		draw func(marks bidiMarks, c string) string
	}{
		{"alone", func(marks bidiMarks, c string) string { return marks.name(c) }},
		{"a name's start and end", func(marks bidiMarks, c string) string { return marks.name(c + he + c) }},
		{"a field's start and end", func(marks bidiMarks, c string) string {
			return "F5" + marks.field(c+he) + "F6" + marks.field(he+c) + "F7" + marks.field(c)
		}},
		{"after a slash and before one", func(marks bidiMarks, c string) string { return marks.path("/x/" + c + he + c + "/" + c + he + "/x") }},
		{"a path's start and end", func(marks bidiMarks, c string) string { return marks.path(c + he + "/" + he + c) }},
		{"after a blank and before one", func(marks bidiMarks, c string) string {
			return "1 " + marks.name(c+he+c) + " 2 " + marks.name(he+c) + " | " + marks.text(c+he) + " | x"
		}},
		{"before a colon", func(marks bidiMarks, c string) string { return marks.crumb(he+c+":/"+c+he, len(he+c), 0) }},
		{"after the cut", func(marks bidiMarks, c string) string {
			return marks.path("…"+c+he+"/x") + " " + marks.crumb("…"+c+he+c+":/x ", len(c+he+c), 0)
		}},
		{"before what a search looked for", func(marks bidiMarks, c string) string {
			return marks.crumb("/x/"+c+he+c+": find x", 0, len(": find x"))
		}},
		{"in brackets", func(marks bidiMarks, c string) string {
			return " [" + marks.text(c+he+c) + "] @" + marks.name(he+c) + "@"
		}},
		{"after an arrow", func(marks bidiMarks, c string) string { return "→ " + marks.path(c+he) + " from " + marks.path(he+c) }},
		{"an entry of a search", func(marks bidiMarks, c string) string {
			return marks.entry(file{Shown: "x"}, c+he+"/"+he+c) + " " + marks.entry(file{}, c+he)
		}},
		{"wrapped", func(marks bidiMarks, c string) string {
			// As the panel draws a value: each line after an indent and before the padding.
			value := infoField{value: strings.Repeat(c+he+c+he+" ", 3) + "x" + c + "/" + c + he + he + he + he + he + he + c + "/" + he + c, kind: infoPath}.marked(marks)
			lines := marks.lines(strings.Split(ansi.Wrap(value, 5, " /-"), "\n"))
			return "  " + strings.Join(lines, "  │  ") + "  │ " + marks.name(he+c)
		}},
	}
	// The lines of a document in the viewer's box and in quick view's (bidi_doc.go): a
	// line read from the right with the blanks that fill its area, one as wide as its
	// area, one read from the left, a diff's, a table's row, and the names of a tree.
	fromRight, table := docLayout{reads: readText, bases: []lineBase{baseRTL}}, docLayout{reads: readMarkdown, bases: []lineBase{baseCells | 16<<baseShift}}
	contexts = append(contexts, []struct {
		name string
		draw func(marks bidiMarks, c string) string
	}{
		{"a document's line from the right, in the viewer", func(marks bidiMarks, c string) string {
			return "║  " + padRight(fromRight.line(marks, 0, c+he+c, nil, true, 9), 9) + "  ║"
		}},
		{"a document's line from the right, as wide as quick view", func(marks bidiMarks, c string) string {
			line := c + he + " " + he + c
			return "│ " + fromRight.line(marks, 0, line, nil, true, ansi.StringWidth(line)) + " │"
		}},
		{"a document's line from the left", func(marks bidiMarks, c string) string {
			return "│ " + padRight(docLayout{reads: readText}.line(marks, 0, c+"x "+he+c, nil, true, 9), 9) + " │ " + docLayout{reads: readCode}.line(marks, 0, c+he, nil, true, 9)
		}},
		{"a diff's line", func(marks bidiMarks, c string) string {
			d := docLayout{reads: readDiff}
			return "║  " + d.line(marks, 0, "+"+c+he+c, nil, true, 9) + "  ║  " + d.line(marks, 0, "\x1b[31m-"+c+he+"\x1b[m", nil, true, 9) + "  ║"
		}},
		{"a table's row", func(marks bidiMarks, c string) string {
			return "║  " + padRight(table.line(marks, 0, " "+c+he+c+" | "+he+c+" |"+c+he, nil, true, 30), 30) + "  ║"
		}},
		{"a name in a tree", func(marks bidiMarks, c string) string {
			line := "├── " + c + he + c + "/"
			link := "└── " + he + c + " → " + c + he + "/" + he + c
			return marks.namesIn(line, line, []docName{nameAt(0, len("├── "), c+he+c, false)}) + " │ " +
				marks.namesIn(link+"  ", link, []docName{nameAt(0, len("└── "), he+c, false), nameAt(0, len("└── "+he+c+" → "), c+he+"/"+he+c, true)})
		}},
	}...)
	// A text field's value (bidi_input.go): on a line and in a box, with the cursor past
	// its end, on its first character and in it; shell text; a line of the command history
	// and the matches of a completion.
	field := func(prompt, value string, width, pos int) textinput.Model {
		in := textinput.New()
		in.Prompt = prompt
		in.SetStyles(inputStyles(lipgloss.NewStyle().Foreground(lipgloss.Color("#cdd6f4"))))
		in.SetWidth(width)
		in.SetValue(value)
		in.SetCursor(pos)
		in.Focus()
		return in
	}
	contexts = append(contexts, []struct {
		name string
		draw func(marks bidiMarks, c string) string
	}{
		{"a field's value on a line", func(marks bidiMarks, c string) string {
			return marks.input(field("Name: ", c+he+c, 0, 9), fieldLine) + " | " + marks.input(field("Name: ", c+he+c, 0, 0), fieldLine) + " |"
		}},
		{"a field's value in a box", func(marks bidiMarks, c string) string {
			return "│ " + marks.input(field("> ", c+he+c, 9, 9), fieldBox) + " │ " + marks.input(field("", c+he+he+c, 9, 1), fieldBox) + " │"
		}},
		{"a field's value read from the left, and shell text", func(marks bidiMarks, c string) string {
			return marks.input(field("> ", "a"+c+he+c, 9, 2), fieldBox) + " │ ❯ " + marks.input(field("", c+he+" "+he+c, 12, 9), fieldShell) + " |"
		}},
		{"a line of the command history and the matches of a completion", func(marks bidiMarks, c string) string {
			return "> " + marks.shell(c+he+" | "+he+c) + "  " + matchNames(marks, c+he+"/  "+he+c+"  +1 more")
		}},
	}...)
	// The values a dialog draws (bidi.go): a value in a line of Twin's, two names and an
	// arrow, a path before what Twin writes after it, a host, a title and its keys, and the
	// lines of a text and of a line that wrap.
	contexts = append(contexts, []struct {
		name string
		draw func(marks bidiMarks, c string) string
	}{
		{"a value in a line of Twin's", func(marks bidiMarks, c string) string {
			p := c + he + c
			return marks.inside("Owner of "+p, "Owner of ", "", false, marks.name) + " | " + marks.inside("New name for "+p+":", "New name for ", ":", true, marks.name) +
				" | " + marks.inside("on "+c+he+"…", "on ", "", false, marks.name) + " | " + marks.inside("  1/2 files  "+p+"/"+p, "  1/2 files  ", "", false, marks.path)
		}},
		{"two names and an arrow, a title between Twin's words", func(marks bidiMarks, c string) string {
			p := c + he + c
			return "! " + marks.name(p) + "   → " + marks.name(p) + " | Pack " + marks.name(p) + " into " + marks.path("/x/"+p) + " | Below " + marks.path(p+"/"+p)
		}},
		{"a path before Twin's dot, count and word", func(marks bidiMarks, c string) string {
			p := c + he + c
			return "> " + marks.path("…"+p+"/"+p) + " • | " + marks.path("/"+p) + " +2 | " + marks.path(p) + "  unmounting… | " + marks.path(p) + " ⇄ " + marks.path(p)
		}},
		{"a host, and a label in its column", func(marks bidiMarks, c string) string {
			p := c + he + c
			return "  " + marks.target(p) + "  " + marks.target(p+"@"+p+":22") + " | ⏏ " + padRight(marks.name(p), 6) + "  " + padRight(marks.text(c+he), 4) + "  " + marks.path("/"+p)
		}},
		{"a title, its keys and the user menu's key", func(marks bidiMarks, c string) string {
			p := c + he + c
			return marks.text(p) + " " + marks.keys(c+he+" F5") + " | > " + marks.text(c+he) + "  " + marks.text(p) + " | " + marks.keys(he+c) + "  x"
		}},
		{"the lines of a wrapped text", func(marks bidiMarks, c string) string {
			whole := strings.Repeat(c+he+c+he+" ", 4) + "x" + c + " " + he + c
			return strings.Join(marks.paragraph(calculateWrappedLines(whole, 7), whole), "│")
		}},
		{"a line of Twin's that wraps around a host and a path", func(marks bidiMarks, c string) string {
			p := c + he + c
			lines := calculateWrappedLines(fmt.Sprintf(connectsTo, marks.target(p+"@"+p), marks.path("/"+p+"/"+c+he+he+he+he+he+he+he+he+he+c)), 9)
			for i, l := range lines {
				lines[i] = strings.TrimRight(l, " ")
			}
			return strings.Join(marks.lines(lines), "│")
		}},
	}...)
	strip := strings.NewReplacer(sdsRTL, "", sdsLTR, "", sdsEnd, "")
	// same says how marked is not plain with marks that change no cell: "" when it is.
	same := func(with, without *cellgrid.Grid, plain, marked string, width int) string {
		switch cells := ansi.StringWidth(plain); {
		case cells > width:
			return "is too long for the test, as is"
		case strip.Replace(marked) != plain:
			return "is another text than"
		case ansi.StringWidth(marked) != cells: // What a border's span asks before it draws marks (span.as)
			return "is of another width than"
		}
		cellgrid.ParseInto(with, marked, width, 1)
		cellgrid.ParseInto(without, plain, width, 1)
		if with.Skipped != without.Skipped || !with.Equal(without) { // A mark of no cell at a row's start is left out of both
			return "takes other cells than"
		}
		return ""
	}
	// Every character goes through one short row of texts with each neighbour a text has
	// in a frame: the row's start, a blank, the cut, a bracket, a digit and a slash before
	// it; a blank, a colon, a bracket, "@", a letter, a slash and the row's end after it.
	short := func(marks bidiMarks, c string) string {
		p := c + he + c
		return marks.name(p) + " " + marks.name(p) + ":" + pathCut + marks.name(p) + "]@[" + marks.name(p) + "@5" +
			marks.field(p) + "F6" + marks.path("/"+p+"/"+p) + " " + marks.name(c) + " ║ " +
			padRight(fromRight.line(marks, 0, p, nil, true, 7), 7) + " ║ " + marks.name(p)
	}
	// And every place above, wrapping included, takes each character that is of one
	// cluster with a letter beside it or takes no cell, as the width library has it: the
	// ones a mark can come between. The others are a cell of their own wherever they are.
	joins := func(c string) bool {
		first, _ := ansi.FirstGraphemeCluster("a"+c, ansi.GraphemeWidth)
		last, _ := ansi.FirstGraphemeCluster(c+"a", ansi.GraphemeWidth)
		return len(first) > 1 || len(last) > len(c) || ansi.StringWidth(c) == 0
	}
	// The places that wrap a text through a Lip Gloss box cost the most: under the race
	// detector, which has nothing to find in them, every eighth character goes through them.
	wraps := []string{"the lines of a wrapped text", "a line of Twin's that wraps around a host and a path"}
	places := func(with, without *cellgrid.Grid, c string) (tried bool) {
		for _, ctx := range contexts {
			if r, _ := utf8.DecodeRuneInString(c); raceEnabled && r%8 != 0 && slices.Contains(wraps, ctx.name) {
				continue
			}
			plain, marked := ctx.draw(bidiOff, c), ctx.draw(bidiOn, c)
			why := same(with, without, plain, marked, 200)
			switch {
			case why != "":
			case !balanced(marked):
				why = "has a mark left open, and without its marks is"
			case marked != plain && (span{text: plain}).as(marked).drawn != marked:
				why = "is refused by a border's span for"
			}
			if why != "" {
				t.Errorf("%+q, %s: %q %s %q", c, ctx.name, marked, why, plain)
			}
		}
		return true
	}
	// A million characters: on workers, each with its own grids, which share nothing but
	// the counts.
	var wrong, joining atomic.Int32
	var wg sync.WaitGroup
	workers := runtime.GOMAXPROCS(0)
	for worker := range workers {
		wg.Go(func() {
			var with, without cellgrid.Grid
			for r := rune(0x20 + worker); r <= unicode.MaxRune && wrong.Load() < 8; r += rune(workers) {
				if !utf8.ValidRune(r) || unsafeRune(r, utf8.RuneLen(r)) {
					continue // safeText draws "?" for it
				}
				if raceEnabled && r >= 0x3100 && r%97 != 0 && (r < 0xe0000 || r > 0xe0fff) {
					// Arithmetic, with nothing shared: under the race detector the scripts
					// with marks, the tags and variation selectors, and a sample of the rest.
					continue
				}
				c := string(r)
				before := t.Failed()
				if why := same(&with, &without, short(bidiOff, c), short(bidiOn, c), 96); why != "" {
					t.Errorf("%U: %q %s %q", r, short(bidiOn, c), why, short(bidiOff, c))
				}
				if joins(c) {
					joining.Add(1)
					places(&with, &without, c)
				}
				if !before && t.Failed() {
					wrong.Add(1)
				}
			}
		})
	}
	wg.Wait()
	if n := joining.Load(); n < 2000 && !raceEnabled || n < 1000 {
		t.Errorf("%d characters join a letter or take no cell: the test tries too few", n)
	}
	var with, without cellgrid.Grid
	for _, c := range append([]string{"a", "ש", "م", "日", "😀", " ", "/", ":", "-", "…", "5", "\U0001f1ee\U0001f1f1", "e\u0301"}, joiners...) {
		places(&with, &without, c) // Ordinary text too, and whole names
	}
	// What is left out of the marks is the neighbour's: a text of nothing else has none,
	// and what is inside is as it was.
	r, l := sdsRTL, sdsLTR
	for _, tc := range []struct{ in, want string }{
		{"\u093eשלום", "\u093e" + r + "שלום" + sdsEnd},                     // A spacing mark joins what is before it
		{"\U0001f3fb\u200dשלום", "\U0001f3fb\u200d" + r + "שלום" + sdsEnd}, // An emoji modifier and a joiner
		{"שלום\u0d4e", r + "שלום" + sdsEnd + "\u0d4e"},                     // A prepended mark joins what is after it
		{"\u05b8ש\u05b8ל\u0d4e", "\u05b8" + r + "ש\u05b8ל" + sdsEnd + "\u0d4e"},
		{"\u093e\u0301", "\u093e\u0301"},
		{"\u0d4e", "\u0d4e"},
		{"\u093eabc ש", "\u093e" + l + "abc ש" + sdsEnd},
		{"ש\u05b8\u200dל", r + "ש\u05b8\u200dל" + sdsEnd}, // Inside, nothing changes
	} {
		if got := bidiOn.name(tc.in); got != tc.want {
			t.Errorf("name(%+q) = %+q, want %+q", tc.in, got, tc.want)
		}
	}
	// The guard itself: marks that would split a cluster, or change the text, are not drawn.
	for _, tc := range []struct{ text, drawn string }{
		{"/\u093eש", "/" + r + "\u093eש" + sdsEnd},
		{"\ufe0fש", r + "\ufe0fש" + sdsEnd + " "},
	} {
		if s := (span{text: tc.text}).as(tc.drawn); s.drawn != "" {
			t.Errorf("a span of %+q draws %+q, of another width", tc.text, s.drawn)
		}
	}
}

func TestBidiDirectionIsTheGrids(t *testing.T) {
	var b cellgrid.Bidi
	g := new(cellgrid.Grid)
	bold := func(row []cellgrid.Cell) (at []int) {
		for x, c := range row {
			if c.Attrs.Has(cellgrid.Bold) && !c.Continuation() {
				at = append(at, x)
			}
		}
		return at
	}
	rtl, ltr, unmoved := 0, 0, 0
	for r := rune(0); r <= unicode.MaxRune; r++ {
		if !utf8.ValidRune(r) || r < 0x20 || r >= 0x7f && r < 0xa0 {
			continue
		}
		s := string(r)
		found, first := direction(s)
		if found != rtlStrong(r) || found != first {
			t.Fatalf("%U alone: direction says %v and %v, rtlStrong %v", r, found, first, rtlStrong(r))
		}
		if found && ltrLetter(r) {
			t.Fatalf("%U is of both directions", r)
		}
		w := ansi.StringWidth(s)
		if w == 0 {
			continue // No cell of its own here: unsafeRune keeps the few that could head one (U+070F) out of a frame
		}
		cellgrid.ParseInto(g, s+"\x1b[1m"+s, 2*w, 1)
		g.ToVisual(&b)
		at := bold(g.Row(0))
		moved := len(at) == 1 && at[0] == 0
		switch {
		case moved && !found:
			t.Errorf("the grid turns %U round, and Twin would not mark it", r)
		case found && !moved && !unicode.Is(unicode.Cn, r):
			t.Errorf("%U is a right-to-left character here, and the grid leaves two of it in their places", r)
		case found && !moved:
			unmoved++
		}
		if found {
			rtl++
		}
		if !ltrLetter(r) {
			continue
		}
		ltr++
		cellgrid.ParseInto(g, "א\x1b[3m"+s+"\x1b[23;1mא", w+2, 1)
		g.ToVisual(&b)
		if at := bold(g.Row(0)); len(at) != 1 || at[0] != w+1 {
			t.Errorf("%U is a left-to-right letter here, and no L for the grid: it lets the Hebrew around it change places", r)
		}
	}
	if rtl < 3000 || ltr < 100000 || unmoved > 200 {
		t.Errorf("%d right-to-left characters, %d of them not moved by the grid, and %d left-to-right letters", rtl, unmoved, ltr)
	}
	for _, r := range "אתاي\ufb1d\ufe8dܐހ\u05be\u05c0\u05f3\u05f4\u061f\u061b\u07c1\u200f" {
		if !rtlStrong(r) || ltrLetter(r) {
			t.Errorf("%U is no right-to-left character", r)
		}
	}
	for _, r := range "azAZéяΩ日あ한" {
		if rtlStrong(r) || !ltrLetter(r) {
			t.Errorf("%U is no left-to-right letter", r)
		}
	}
	for _, r := range "0٣۳ !.(-_\u05b8\u0301\u060c\u066a\u066b\ufd3e\ufeff€→│" {
		if rtlStrong(r) || ltrLetter(r) {
			t.Errorf("%U has a direction", r)
		}
	}
	for i, w := range rtlWeak {
		if w[0] > w[1] || !rtlBlock(w[0]) || !rtlBlock(w[1]) || i > 0 && w[0] <= rtlWeak[i-1][1] {
			t.Errorf("rtlWeak[%d] is %U to %U: rtlStrong reads the list in order", i, w[0], w[1])
		}
	}
}

// rowFields are the fields of the row of name in m's left pane, and the row as the grid
// has it, in the frame's order.
func rowFields(t *testing.T, m model, name string) ([]cellgrid.Field, []cellgrid.Cell, int) {
	t.Helper()
	i := slices.IndexFunc(m.leftPane.files, func(f file) bool { return f.Name == name })
	if i < 0 {
		t.Fatalf("%q is not listed: %s", name, names(m.leftPane.files))
	}
	_, y := rowCell(m, sideLeft, i)
	g := cellgrid.Parse(m.render(), m.width, m.height)
	if g.Skipped != 0 {
		t.Fatalf("the grid leaves %d things of the frame out", g.Skipped)
	}
	return slices.Clone(g.Fields(y)), g.Row(y), y
}

// cellsText is the text of cells.
func cellsText(cells []cellgrid.Cell) string {
	var b strings.Builder
	for _, c := range cells {
		b.WriteString(c.Text)
	}
	return b.String()
}

// In a window every name with a right-to-left letter is a field of its row: the name
// alone, as it is cut, with the icon, the space before it, the "@" of a link and the
// columns after it outside; on the cursor row and off it, in Full and in Brief mode.
func TestBidiNamesAreFields(t *testing.T) {
	type side struct {
		rtl  bool
		text string // The field's text, in the frame's order
	}
	names := map[string]side{
		nameWords: {true, nameWords}, nameDigits: {true, nameDigits}, nameBracket: {true, nameBracket}, nameMixed: {false, nameMixed},
		nameLatinIn: {true, nameLatinIn}, nameArabic: {true, nameArabic}, nameNiqqud: {true, nameNiqqud}, nameLink: {true, nameLink}, nameFolder: {true, nameFolder},
		nameLong: {true, "קובץ"}, // Cut in its middle: its start, "…" and its end
	}
	for _, v := range []struct {
		name string
		make func(m model) model
	}{
		{"full", func(m model) model { return m }},
		{"icons", func(m model) model { return withIcons(t, m) }},
		{"brief", func(m model) model { return send(t, m, alt('t')) }},
		{"selected", func(m model) model { return send(t, send(t, m, press(tea.KeyInsert)), press(tea.KeyInsert)) }},
	} {
		t.Run(v.name, func(t *testing.T) {
			m := inWindow(v.make(bidiModel(t, 120, 20)))
			for name, want := range names {
				for _, cursor := range []bool{false, true} {
					if cursor {
						m = cursorTo(t, m, name)
					}
					fields, row, _ := rowFields(t, m, name)
					var mine []cellgrid.Field // Those of the left pane
					for _, f := range fields {
						if f.X0 < m.paneLeft(sideRight) && (m.leftPane.mode != listingBrief || strings.Contains(cellsText(row[f.X0:f.X1]), firstWord(want.text))) {
							mine = append(mine, f)
						}
					}
					if len(mine) != 1 || mine[0].RTL != want.rtl {
						t.Fatalf("%s, on the cursor %v: the fields %v of the row %q", name, cursor, fields, cellsText(row))
					}
					f := mine[0]
					got := cellsText(row[f.X0:f.X1])
					switch {
					case name == nameLong || v.name == "brief":
						if !strings.HasPrefix(got, firstWord(want.text)) || name == nameLong && (!strings.Contains(got, "…") || !strings.HasSuffix(got, ".tar.gz")) {
							t.Errorf("%s, on the cursor %v: the field is %q", name, cursor, got)
						}
					case got != want.text:
						t.Errorf("%s, on the cursor %v: the field is %q, want %q", name, cursor, got, want.text)
					}
					if before := row[f.X0-1].Text; before != " " {
						t.Errorf("%s: %q is before the field", name, before)
					}
					if name == nameLink && row[f.X1].Text != "@" {
						t.Errorf("the link's field is followed by %q, want its @ outside", row[f.X1].Text)
					}
				}
			}
			// A name of Latin letters only has no field.
			if fields, row, _ := rowFields(t, m, "plain.txt"); slices.ContainsFunc(fields, func(f cellgrid.Field) bool { return strings.Contains(cellsText(row[f.X0:f.X1]), "plain") }) {
				t.Errorf("plain.txt is in a field: %v", fields)
			}
		})
	}
	// The marks one by one: the "!" of a wrong record and the "@" stay outside, a search
	// result's path is marked a folder at a time, a name cut to nothing has none.
	r := func(s string) string { return sdsRTL + s + sdsEnd }
	wrong := &trashEntry{err: errors.New("no record")}
	for _, tc := range []struct {
		f     file
		width int
		want  string
	}{
		{file{Name: "שלום.txt"}, 20, r("שלום.txt")},
		{file{Name: "שלום.txt", IsSymlink: true}, 20, r("שלום.txt") + "@"},
		{file{Name: "שלום.txt", Trash: wrong}, 20, "!" + r("שלום.txt")},
		{file{Name: "שלום.txt", Trash: wrong, IsSymlink: true}, 20, "!" + r("שלום.txt") + "@"},
		{file{Name: "שלום עולם.txt", Trash: wrong}, 8, "!" + r("של….txt")},
		{file{Name: "!שלום.txt"}, 20, r("!שלום.txt")}, // A name's own "!" is its text
		{file{Name: "שלום.txt", Trash: wrong}, 1, "…"},
		{file{Name: "שלום.txt", IsSymlink: true}, 1, "…"},
		{file{Name: "שלום.txt"}, 0, ""},
		{file{Name: "b.txt", Shown: "src/שלום/עולם/b.txt"}, 30, "src/" + r("שלום") + "/" + r("עולם") + "/b.txt"},
		{file{Name: "ב.txt", Shown: "שלום/ארוך מאוד מאוד/ב.txt"}, 16, r("שלום") + "/" + r("ארו…ד") + "/" + r("ב.txt")},
	} {
		if got := fitName(tc.f, tc.width, bidiOn); got != tc.want {
			t.Errorf("fitName(%+v, %d) = %q, want %q", tc.f.shownName(), tc.width, got, tc.want)
		}
		if got, off := unmarked(fitName(tc.f, tc.width, bidiOn)), fitName(tc.f, tc.width, bidiOff); got != off {
			t.Errorf("fitName(%+v, %d) without its marks is %q, and %q with the marks off", tc.f.shownName(), tc.width, got, off)
		}
	}
}

// seenRows are the rows of m's screen as a window draws them, right-to-left text turned
// round, and the fields of each.
func seenRows(t *testing.T, m model) (rows []string, fields [][]cellgrid.Field) {
	t.Helper()
	g := cellgrid.Parse(m.render(), m.width, m.height)
	if g.Skipped != 0 {
		t.Fatalf("the grid leaves %d things of the frame out", g.Skipped)
	}
	for y := range g.Height() {
		fields = append(fields, slices.Clone(g.Fields(y)))
	}
	g.ToVisual(new(cellgrid.Bidi))
	for y := range g.Height() {
		rows = append(rows, cellsText(g.Row(y)))
	}
	return rows, fields
}

// What stands after a name in its row is read by itself: a folder's branch is a text of
// its own, the glyph or the brackets around it outside, and the folder an item was trashed
// from is a path, a folder at a time; so a size or an age after either stays where it is.
// A name of right-to-left characters that are no letters is a name read from the right,
// and one of Arabic-Indic digits alone, which are numbers, is drawn as it is stored.
func TestBidiRowsBesideTheName(t *testing.T) {
	r := func(s string) string { return sdsRTL + s + sdsEnd }
	const ref = "ענף-ראשי"
	for _, tc := range []struct {
		ref   string
		room  int
		icons bool
		want  string
	}{
		{ref, 20, false, " [" + r(ref) + "]"},
		{ref, 20, true, " " + branchGlyph + " " + r(ref)},
		{ref, 9, false, " [" + r("ענף…שי") + "]"},
		{"main", 20, false, " [main]"},
		{"feature/" + ref, 30, false, " [" + sdsLTR + "feature/" + ref + sdsEnd + "]"},
		{ref, 3, false, ""},
	} {
		got := branchLabel(folderHead{ref: tc.ref}, tc.room, tc.icons, bidiOn)
		if off := branchLabel(folderHead{ref: tc.ref}, tc.room, tc.icons, bidiOff); got != tc.want || unmarked(got) != off || ansi.StringWidth(got) > tc.room {
			t.Errorf("branchLabel(%q, %d, %v) = %q, want %q; with the marks off %q", tc.ref, tc.room, tc.icons, got, tc.want, off)
		}
	}
	// On the screen: the branch after its folder, then the folder's size.
	m := bidiModel(t, 80, 20)
	folder := hebrewDir + "/" + nameFolder
	m.leftPane.heads = map[string]folderHead{folder: {ref: "ענף-ארוך-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד"}}
	m.leftPane.sizing.sizes = map[string]dirSize{folder: {bytes: 512 << 20, state: sizeDone}}
	for _, v := range []model{m, withIcons(t, m)} {
		_, row, y := rowFields(t, inWindow(v), nameFolder)
		seen, fields := seenRows(t, inWindow(v))
		line := seen[y][:strings.Index(seen[y], "││")]
		// The name and the branch are fields (the third is the other pane's name), and the
		// size is after both.
		if len(fields[y]) != 3 || !strings.Contains(line, reversed(nameFolder)) || !strings.Contains(line, "…") ||
			strings.Index(line, "512M") < strings.Index(line, "…") || strings.Index(line, "512M") < strings.Index(line, reversed(nameFolder)) || strings.Count(line, "512M") != 1 {
			t.Errorf("the folder's row has the fields %v and is seen as %q (the frame: %q)", fields[y], line, cellsText(row))
		}
	}
	// The trash: the folder each item came from, and a size after it.
	m = bidiModel(t, 100, 12)
	m.leftPane.source, m.leftPane.path = trashSource{}, trashRoot
	when := goldenNow().Add(-400 * 24 * time.Hour)
	m.leftPane.files = []file{{Name: "x.txt", Path: "/t/x.txt", Size: 1023, ModTime: when, Trash: &trashEntry{trashedItem: trashedItem{originalPath: "/srv/מסמכים/ישנים/x.txt"}, deleted: when}}}
	m.leftPane.all = m.leftPane.files
	m.cfg.View.Columns = []string{"perms", "size"}
	seen, fields := seenRows(t, inWindow(m))
	if want := "/" + reversed("מסמכים") + "/" + reversed("ישנים") + " 1.0K "; len(fields[1]) != 2 || !strings.Contains(seen[1], want) {
		t.Errorf("the trashed item's row has the fields %v and is seen as %q, want %q in it", fields[1], seen[1], want)
	}
	if off := m.render(); unmarked(inWindow(m).render()) != off {
		t.Error("the trash's frame without its marks is not twin-fm's")
	}
	// Names with no letter.
	files := map[string]string{}
	for _, name := range []string{"\u05f3\u05f4 2024", "abc \u061f", "\u0663\u0664 \u0665\u0666", "\u07c1\u07c2 x"} {
		files["/home/user/odd/"+name] = "text"
	}
	m = inWindow(goldenModel(t, 80, 12, newFixtureFS(files), "/home/user/odd", "/home/user/odd"))
	seen, _ = seenRows(t, m)
	for name, want := range map[string]struct {
		fields int
		seen   string
	}{
		"\u05f3\u05f4 2024":         {1, " 2024 \u05f4\u05f3  "}, // Hebrew punctuation: read from the right
		"abc \u061f":                {1, " abc \u061f  "},        // A Latin letter first: from the left
		"\u0663\u0664 \u0665\u0666": {0, " \u0663\u0664 \u0665\u0666  "},
		"\u07c1\u07c2 x":            {1, " x \u07c2\u07c1  "}, // N'Ko digits are read from the right
	} {
		fields, _, y := rowFields(t, m, name)
		fields = slices.DeleteFunc(fields, func(f cellgrid.Field) bool { return f.X0 >= m.paneLeft(sideRight) })
		if len(fields) != want.fields || !strings.HasPrefix(seen[y], "│"+want.seen) {
			t.Errorf("%+q has the fields %v and is seen as %+q, want %d and %+q", name, fields, seen[y][:40], want.fields, want.seen)
		}
	}
}

// reversed is s with its characters in the other order: how a word of Hebrew is seen from
// the left.
func reversed(s string) string {
	r := []rune(s)
	slices.Reverse(r)
	return string(r)
}

// balanced reports whether the marks of line are a start and its end, one after the
// other, with none left open.
func balanced(line string) bool {
	open := false
	for _, mark := range sdsMark.FindAllString(line, -1) {
		if start := mark != sdsEnd; start == open {
			return false
		} else {
			open = start
		}
	}
	return !open
}

// The pieces of the borders and the status line: a breadcrumb's folders each a text, an
// archive's name and a host's label by themselves before their ":", what a search looked
// for left as it is, the spaces at a breadcrumb's end outside every mark; the lines of a
// wrapped text each with its marks whole; and none of it with the marks off.
func TestBidiCrumbsAndLines(t *testing.T) {
	r, l := func(s string) string { return sdsRTL + s + sdsEnd }, func(s string) string { return sdsLTR + s + sdsEnd }
	for _, tc := range []struct {
		in          string
		label, tail int
		want        string
	}{
		{"", 0, 0, ""},
		{"~/src/twin ", 0, 0, "~/src/twin "},
		{"/home/user/עברית", 0, 0, "/home/user/" + r("עברית")},
		{"~/מסמכים/עבודה ", 0, 0, "~/" + r("מסמכים") + "/" + r("עבודה") + " "},
		{"…ים/עבודה", 0, 0, "…" + r("ים") + "/" + r("עבודה")}, // The cut is the path's: at its left
		{"…/עבודה ", 0, 0, "…/" + r("עבודה") + " "},
		{"…יון.zip:/תיקייה", len("יון.zip"), 0, "…" + r("יון.zip") + ":/" + r("תיקייה")},
		{"/a/report דוח/ב", 0, 0, "/a/" + l("report דוח") + "/" + r("ב")},
		{"ארכיון.zip:/תיקייה/a ", len("ארכיון.zip"), 0, r("ארכיון.zip") + ":/" + r("תיקייה") + "/a "},
		{"x.zip:/תיקייה", len("x.zip"), 0, "x.zip:/" + r("תיקייה")},
		{"מארח:~/שלום", len("מארח"), 0, r("מארח") + ":~/" + r("שלום")},
		{"/x/שלום: find א*", 0, len(": find א*"), "/x/" + r("שלום") + ": find א*"},
		{"שלום", 99, 0, r("שלום")}, // A label or a tail longer than the text is none
		{"שלום", 0, 99, r("שלום")},
	} {
		if got := bidiOn.crumb(tc.in, tc.label, tc.tail); got != tc.want || unmarked(got) != tc.in || !balanced(got) {
			t.Errorf("crumb(%q, %d, %d) = %q, want %q", tc.in, tc.label, tc.tail, got, tc.want)
		}
		if got := bidiOff.crumb(tc.in, tc.label, tc.tail); got != tc.in {
			t.Errorf("with the marks off, crumb(%q) = %q", tc.in, got)
		}
	}
	// A pane's breadcrumb by its source: the name of an archive, the label of a host and
	// what a search looked for are found only while the breadcrumb still has them whole.
	found := &searchSource{folder: "/x/שלום", what: ": find א*", top: "/x/שלום: find א*"}
	for _, tc := range []struct {
		p     pane
		crumb string
		want  string
	}{
		{pane{source: localFS{}}, "~/שלום ", "~/" + r("שלום") + " "},
		{pane{source: &archiveSource{name: "ארכיון.zip"}, path: "/תיקייה"}, "ארכיון.zip:/תיקייה ", r("ארכיון.zip") + ":/" + r("תיקייה") + " "},
		{pane{source: &archiveSource{name: "ארכיון.zip"}, path: "/תיקייה"}, "…יון.zip:/תיקייה", "…" + r("יון.zip") + ":/" + r("תיקייה")},
		{pane{source: &archiveSource{name: "ארכיון.zip"}, path: "/תיקייה/פנים"}, "…:/תיקייה/פנים", "…:/" + r("תיקייה") + "/" + r("פנים")},
		{pane{source: &archiveSource{name: "ארכיון.zip"}, path: "/תיקייה/פנים"}, "…קייה/פנים", "…" + r("קייה") + "/" + r("פנים")},
		{pane{source: &archiveSource{name: "א:ב.zip"}, path: "/ג"}, "…ב.zip:/ג", "…" + r("ב.zip") + ":/" + r("ג")},
		{pane{source: &archiveSource{name: "a:b.zip"}, path: "/תיקייה"}, "a:b.zip:/תיקייה", "a:b.zip:/" + r("תיקייה")},
		// A folder's own name with a ":" in it is a folder: what is the archive's name is
		// worked out from the pane, not read off the text.
		{pane{source: &archiveSource{name: "x.zip"}, path: "/שלום: ב/ג"}, "x.zip:/שלום: ב/ג", "x.zip:/" + r("שלום: ב") + "/" + r("ג")},
		{pane{source: &archiveSource{name: "x.zip"}, path: "/אp:ב/ג"}, "…p:ב/ג", "…" + sdsLTR + "p:ב" + sdsEnd + "/" + r("ג")},
		{pane{source: &archiveSource{name: "…ש.zip"}, path: "/ג"}, "…ש.zip:/ג", "…" + r("ש.zip") + ":/" + r("ג")},
		{pane{source: &sftpSource{label: "אני@מארח:22", home: "/home/אני"}, path: "/home/אני/שלום"}, "אני@מארח:22:~/שלום", r("אני@מארח:22") + ":~/" + r("שלום")},
		{pane{source: &sftpSource{label: "אני@מארח:22", home: "/home/אני"}, path: "/home/אני/שלום"}, "…ארח:22:~/שלום", "…" + r("ארח:22") + ":~/" + r("שלום")},
		{pane{source: &sftpSource{label: "host"}, path: "/שלום: find ב"}, "host:/שלום: find ב", "host:/" + r("שלום: find ב")},
		{pane{source: localFS{}, path: "/x/שלום: find ב"}, "/x/שלום: find ב", "/x/" + r("שלום: find ב")}, // A folder of that name is a folder
		{pane{source: found, path: found.top}, "/x/שלום: find א*", "/x/" + r("שלום") + ": find א*"},
		{pane{source: found, path: found.top}, "…לום: find א*", "…" + r("לום") + ": find א*"},
		{pane{source: found, path: "/x/שלום/תת"}, "/x/שלום/תת", "/x/" + r("שלום") + "/" + r("תת")}, // Below the top: a folder
	} {
		if got := tc.p.crumbMarks(bidiOn, tc.crumb); got != tc.want || tc.p.crumbMarks(bidiOff, tc.crumb) != tc.crumb {
			t.Errorf("crumbMarks(%q) on %T = %q, want %q", tc.crumb, tc.p.source, got, tc.want)
		}
	}
	// Wrapped lines.
	for _, tc := range []struct{ in, want []string }{
		{nil, nil},
		{[]string{"plain", "lines"}, []string{"plain", "lines"}},
		{[]string{r("שלום") + " x", "y"}, []string{r("שלום") + " x", "y"}},
		{[]string{sdsRTL + "שלום", "עולם", "סוף" + sdsEnd + " x"}, []string{r("שלום"), r("עולם"), r("סוף") + " x"}},
		{[]string{"a " + sdsLTR + "report", "דוח" + sdsEnd + " b " + sdsRTL + "ג", "ד" + sdsEnd}, []string{"a " + l("report"), l("דוח") + " b " + r("ג"), r("ד")}},
		{[]string{"\x1b[1m" + sdsRTL + "א\x1b[m", "\x1b[31mב\x1b[m" + sdsEnd}, []string{"\x1b[1m" + r("א\x1b[m"), r("\x1b[31mב\x1b[m")}},
		// A line stands after an indent and before padding: what its start joins to the
		// blank before it stays before the mark, and what its end joins to the one after.
		{[]string{sdsRTL + "שלום", "\u093eעולם" + sdsEnd}, []string{r("שלום"), "\u093e" + r("עולם")}},
		{[]string{sdsRTL + "שלום\u0d4e", "עולם" + sdsEnd}, []string{r("שלום") + "\u0d4e", r("עולם")}},
		// No field of nothing: a text that ended with a line, and one that starts the next.
		{[]string{sdsRTL + "שלום", sdsEnd + " x"}, []string{r("שלום"), " x"}},
		{[]string{"a/" + sdsRTL, "שלום" + sdsEnd}, []string{"a/", r("שלום")}},
		{[]string{sdsRTL + "\u0d4e", "\u093e" + sdsEnd}, []string{"\u0d4e", "\u093e"}},
	} {
		was := slices.Clone(tc.in)
		if got := bidiOn.lines(slices.Clone(tc.in)); !slices.Equal(got, tc.want) || slices.ContainsFunc(got, func(line string) bool { return !balanced(line) }) {
			t.Errorf("lines(%q) = %q, want %q", was, got, tc.want)
		}
		if got := bidiOff.lines(slices.Clone(tc.in)); !slices.Equal(got, was) {
			t.Errorf("with the marks off, lines(%q) = %q", was, got)
		}
	}
	// What ansi.Wrap leaves of a marked path is what lines mends: every line balanced, and
	// the text without its marks the wrapped text.
	long := "/home/user/" + strings.Repeat("מסמכים ישנים מאוד/", 6) + "קובץ.txt"
	for width := 4; width < 60; width += 3 {
		plain := strings.Split(ansi.Wrap(long, width, " /-"), "\n")
		got := bidiOn.lines(strings.Split(ansi.Wrap(bidiOn.path(long), width, " /-"), "\n"))
		for i, line := range got {
			if !balanced(line) || i >= len(plain) || unmarked(line) != plain[i] {
				t.Fatalf("wrapped to %d cells, line %d is %q, and %q without marks", width, i, line, plain)
			}
		}
	}
}

// The borders and the status line of a window: each text of a file in them is a text of
// its own, and the same name is seen the same in its pane's row, in the status line and in
// the panel's border. What a click is told of the header does not change: the spans' own
// text has no mark, and every cell of the header is to the mouse what it is in twin-fm.
func TestBidiBordersAndStatus(t *testing.T) {
	r := func(s string) string { return sdsRTL + s + sdsEnd }
	// The header: tabs with Hebrew labels, a Hebrew path, a Hebrew branch with its counts.
	m := runAction(t, bidiModel(t, 140, 20), "new_tab")
	m = send(t, cursorTo(t, m, nameFolder), press(tea.KeyEnter))
	m.leftPane.git = &gitStatus{Head: "ענף ראשי", HasAB: true, Ahead: 1, Behind: 2, Dirty: 3}
	w := inWindow(m)
	header := strings.SplitN(w.render(), "\n", 2)[0]
	for _, want := range []string{
		"1 " + r("עברית"), "2 " + r(nameFolder), // The tabs: the label alone
		"/home/user/" + r("עברית") + "/" + r(nameFolder) + " ", // The path, its space outside
		r("ענף ראשי"), "↑1 ↓2", "●3", // The branch alone
	} {
		if !strings.Contains(ansi.Strip(strings.ReplaceAll(strings.ReplaceAll(strings.ReplaceAll(header, sdsRTL, "<R>"), sdsLTR, "<L>"), sdsEnd, "<E>")),
			strings.NewReplacer(sdsRTL, "<R>", sdsLTR, "<L>", sdsEnd, "<E>").Replace(want)) {
			t.Errorf("the header has no %q:\n%q", want, header)
		}
	}
	l := w.listing()
	l.tabs = w.tabStrip(sideLeft)
	width, _ := w.leftPane.boxSize()
	text := w.leftPane.header(&w.styles, l, width-2)
	for _, sp := range append(slices.Clone(text.title), text.note...) {
		if strings.Contains(sp.text, "\x1b") || sp.drawn != "" && unmarked(sp.drawn) != sp.text {
			t.Errorf("the span %q is drawn as %q", sp.text, sp.drawn)
		}
	}
	for x := range w.width {
		if in, fm := w.hitTest(x, 0), m.hitTest(x, 0); in != fm {
			t.Errorf("column %d of the header is %+v in a window and %+v in twin-fm", x, in, fm)
		}
	}
	seen, _ := seenRows(t, w)
	if want := "1 " + reversed("עברית") + " │ 2 " + reversed(nameFolder) + " ─ /home/user/" + reversed("עברית") + "/" + reversed(nameFolder) + "  " + reversed("ראשי") + " " + reversed("ענף") + " ↑1 ↓2 ●3 "; !strings.Contains(seen[0], want) {
		t.Errorf("the header is seen as %q, want %q in it", seen[0], want)
	}

	// A tab's label is a folder's name whole, whatever it holds: only a search's tab has
	// what was looked for after its folder, and the tab says which it is, not its text.
	found := &searchSource{top: "/top", folder: "/x/שלום", what: ": find ב"}
	strip := tabStrip{labels: []string{
		tabLabel(pane{source: localFS{}, path: "/x/שלום: עולם"}, ""),
		tabLabel(pane{source: found, path: found.top}, ""),
		tabLabel(pane{source: found, path: "/x/שלום: ב"}, ""), // A result's folder, entered
		tabLabel(pane{source: localFS{}, path: "/x/שלום: find ב"}, ""),
	}, searches: []bool{false, true, false, false}}
	var tabs []string
	for _, sp := range strip.spans(&w.styles, false, stripFull) {
		if sp.part == headerTab {
			tabs = append(tabs, sp.drawn)
		}
	}
	if want := []string{"1 " + r("שלום: עולם"), "2 " + r("שלום") + ": find ב", "3 " + r("שלום: ב"), "4 " + r("שלום: find ב")}; !slices.Equal(tabs, want) {
		t.Errorf("the tabs are drawn as %q, want %q", tabs, want)
	}
	local := runAction(t, localHebrew(t), "new_tab")
	if got := local.tabStrip(sideLeft); !slices.Equal(got.searches, []bool{false, false}) || len(got.labels) != 2 {
		t.Errorf("the strip of two local tabs is %+v", got)
	}

	// The status line: the name as its row has it, the owner, a link's target as a path.
	f := file{Name: "קישור 2.txt", IsSymlink: true, LinkTarget: "../יעד/קובץ ישן.txt", Owner: "משתמש", Mode: fs.ModeSymlink | 0o777, ModTime: goldenTime}
	status := entryStatus(f, 100, bidiOn)
	if want := r("קישור 2.txt") + " | lrwxrwxrwx | " + r("משתמש") + " | " + goldenTime.Format("2006-01-02 15:04:05") + " | → ../" + r("יעד") + "/" + r("קובץ ישן.txt"); status != want || unmarked(status) != entryStatus(f, 100, bidiOff) {
		t.Errorf("the status of a link is %q, want %q", status, want)
	}
	result := file{Name: "ב.txt", Shown: "שלום/עולם/ב.txt", Mode: 0o644, ModTime: goldenTime, Size: 5}
	if got := entryStatus(result, 100, bidiOn); !strings.HasPrefix(got, r("שלום")+"/"+r("עולם")+"/"+r("ב.txt")+" | ") {
		t.Errorf("the status of a search result is %q", got)
	}
	trashed := file{Name: "x", Mode: 0o644, ModTime: goldenTime, Trash: &trashEntry{trashedItem: trashedItem{originalPath: "/srv/מסמכים/x"}, err: errors.New("רשומה")}}
	if got := entryStatus(trashed, 100, bidiOn); !strings.Contains(got, " | from /srv/"+r("מסמכים")+"/x | ") || !strings.Contains(got, "! רשומה | ") {
		t.Errorf("the status of a trashed item is %q", got)
	}
	if got := entryStatus(file{Name: "..", IsParent: true}, 100, bidiOn); sdsMark.MatchString(got) {
		t.Errorf("the status of the parent is %q", got)
	}
	// On the screen, for every name: the status line and the panel's border show the name
	// as the pane's row does.
	for _, name := range []string{nameDigits, nameBracket, nameMixed, nameLatinIn, nameArabic, nameWords} {
		for _, key := range []tea.Msg{nil, ctrlL, ctrlQ} {
			on := cursorTo(t, bidiModel(t, 140, 20), name)
			if key != nil {
				on = send(t, on, key)
			}
			_, _, y := rowFields(t, inWindow(on), name)
			seen, fields := seenRows(t, inWindow(on))
			row := string([]rune(seen[y])[2 : 2+len([]rune(name))]) // After the border and a space
			if !strings.HasPrefix(seen[18], " "+row+" | ") {
				t.Errorf("%s is seen as %q in its row and the status line is %q", name, row, seen[18])
			}
			switch {
			case key == nil:
			case !strings.Contains(seen[0], ": "+row+" ─"):
				t.Errorf("%s is seen as %q in its row and the panel's border is %q", name, row, seen[0])
			case key == ctrlL && !strings.Contains(seen[1], "Name ") || key == ctrlL && !strings.Contains(seen[1], " "+row+" "):
				t.Errorf("%s is seen as %q in its row and info's first line is %q", name, row, seen[1])
			}
			if key != nil && !strings.Contains(seen[17], "→ /home/user/"+reversed("עברית")+" ─") {
				t.Errorf("the panel's bottom border is %q", seen[17])
			}
			for y, row := range fields {
				for _, f := range row {
					if f.X0 >= f.X1 {
						t.Errorf("row %d has the field %v", y, f)
					}
				}
			}
		}
	}
}

// Info's values that are a file's text are marked, each by itself and whole on every line
// it is wrapped into, its label outside; and the lines without their marks are twin-fm's.
func TestBidiInfoValues(t *testing.T) {
	r := func(s string) string { return sdsRTL + s + sdsEnd }
	p := &pane{git: &gitStatus{Head: "ענף ראשי"}, gitMarks: map[string]gitMark{}}
	f := file{Name: "קישור.txt", Path: "/home/משתמש/מסמכים/קישור.txt", IsSymlink: true, LinkTarget: "../יעד/קובץ.txt", Owner: "בעלים", Mode: fs.ModeSymlink | 0o777, ModTime: goldenTime}
	info := entryInfo{local: true, mode: f.Mode, linkTarget: f.LinkTarget, owner: "בעלים", uid: 1000, group: "קבוצה", gid: 100, mount: "/mnt/כונן", fsType: "ext4", mtime: goldenTime}
	want := map[string]string{
		"Name": r("קישור.txt"), "Path": "/home/" + r("משתמש") + "/" + r("מסמכים") + "/" + r("קישור.txt"), "Owner": r("בעלים") + " (1000)", "Group": r("קבוצה") + " (100)", // The ids outside
		"Target": "../" + r("יעד") + "/" + r("קובץ.txt"), "Mount": "/mnt/" + r("כונן") + " (ext4)", "Git": "unchanged, on " + r("ענף ראשי"),
		"Type": "symbolic link", "Mode": "lrwxrwxrwx 0777",
	}
	seen := 0
	for _, field := range infoFields(f, info, p, "space", false) {
		if w, ok := want[field.label]; ok {
			seen++
			if got := field.marked(bidiOn); got != w || unmarked(got) != field.value || field.marked(bidiOff) != field.value {
				t.Errorf("%s is %q, want %q (its value: %q)", field.label, got, w, field.value)
			}
		} else if got := field.marked(bidiOn); got != field.value {
			t.Errorf("%s is marked: %q", field.label, got)
		}
	}
	if seen != len(want) {
		t.Errorf("%d of the %d fields looked for are there", seen, len(want))
	}
	if got := infoFields(file{Name: "..", Path: "/home/עברית", IsParent: true}, entryInfo{}, &pane{}, "", false)[0].marked(bidiOn); got != r("עברית")+" (..)" {
		t.Errorf("the parent's name is %q", got)
	}
	if got := infoFields(file{Name: "ב", Path: "/x/א/ב", Shown: "א/ב"}, entryInfo{}, &pane{}, "", false)[0].marked(bidiOn); got != r("א")+"/"+r("ב") {
		t.Errorf("a search result's name is %q", got)
	}
	// On the screen, at every width of the panel: the lines are those of twin-fm with marks,
	// each line's marks whole.
	m := send(t, cursorTo(t, bidiModel(t, 120, 30), nameLong), ctrlL)
	for width := 20; width <= 160; width += 3 {
		m.resize(width, 30)
		w := inWindow(m)
		panelWidth := max(w.rightPane.width-rowFrame, 0)
		lines, plain := w.panelLines(panelWidth), m.panelLines(panelWidth)
		if len(lines) != len(plain) {
			t.Fatalf("at %d cells info has %d lines in a window and %d in twin-fm", width, len(lines), len(plain))
		}
		marked := 0
		for i, line := range lines {
			if !balanced(line) || unmarked(line) != plain[i] {
				t.Errorf("at %d cells, line %d is %q in a window and %q in twin-fm", width, i, line, plain[i])
			}
			marked += strings.Count(line, sdsEnd)
		}
		if marked < 3 && panelWidth > 4 { // The name, and the path's two folders: more where they wrap
			t.Errorf("at %d cells info marks %d texts: %q", width, marked, lines)
		}
		if unmarked(w.render()) != m.render() {
			t.Errorf("at %d cells the frame without its marks is not twin-fm's", width)
		}
	}
}

// The job strip: the folders of a job's line are paths, a folder at a time, and the two
// folders of a synchronisation each by itself.
func TestBidiJobStrip(t *testing.T) {
	r := func(s string) string { return sdsRTL + s + sdsEnd }
	m := bidiModel(t, 120, 24)
	m.jobList = []jobInfo{
		{id: 1, kind: jobCopy, dest: "/home/user/עברית/גיבוי ישן", state: jobRunning, bytes: 5 << 20, totalBytes: 10 << 20, files: 3, totalFiles: 10, throughput: 1 << 20, startedAt: goldenNow().Add(-time.Minute)},
		{id: 2, kind: jobSync, from: "/home/user/מקור", dest: "/mnt/יעד 2", state: jobRunning, startedAt: goldenNow()},
		{id: 3, kind: jobDelete, dest: "/home/user/עברית", state: jobQueued},
	}
	m.home, m.jobsAt = "/home/user", goldenNow()
	m.relayout()
	w := inWindow(m)
	strip := w.jobStripView(w.bars().strip)
	for _, want := range []string{"~/" + r("עברית") + "/" + r("גיבוי ישן"), "~/" + r("מקור") + " ", " /mnt/" + r("יעד 2"), " in ~/" + r("עברית")} {
		if !strings.Contains(strip, want) {
			t.Errorf("the strip has no %q:\n%q", want, strip)
		}
	}
	for _, line := range strings.Split(strip, "\n") {
		if !balanced(line) {
			t.Errorf("the strip's line %q", line)
		}
	}
	if unmarked(strip) != m.jobStripView(m.bars().strip) {
		t.Errorf("the strip without its marks is not twin-fm's:\n%q\n%q", unmarked(strip), m.jobStripView(m.bars().strip))
	}
	for width := 10; width <= 120; width += 3 { // Cut at its start, and at its end
		m.resize(width, 24)
		w := inWindow(m)
		if got := w.jobStripView(w.bars().strip); unmarked(got) != m.jobStripView(m.bars().strip) || slices.ContainsFunc(strings.Split(got, "\n"), func(line string) bool { return !balanced(line) }) {
			t.Errorf("at %d cells the strip is %q, and twin-fm's %q", width, got, m.jobStripView(m.bars().strip))
		}
	}
}

// firstWord is s up to its first space.
func firstWord(s string) string {
	word, _, _ := strings.Cut(s, " ")
	return word
}

// twin-fm is the same, byte for byte: outside a window nothing is marked, whatever the
// config says, and a window's frame without its marks is twin-fm's frame of the same
// model. With [gui] bidi = false a window's frame has no mark either.
func TestBidiLeavesTwinFM(t *testing.T) {
	lsColors := "di=01;34:ln=04;36:*.txt=04;32:*.pdf=01;04;33:*.jpg=03;35"
	type scene struct {
		name string
		make func(t *testing.T) model
	}
	scenes := []scene{
		{"full", func(t *testing.T) model { return bidiModel(t, 120, 20) }},
		{"narrow", func(t *testing.T) model { return bidiModel(t, 50, 12) }},
		{"tiny", func(t *testing.T) model { return bidiModel(t, 20, 5) }},
		{"brief", func(t *testing.T) model { return send(t, bidiModel(t, 100, 12), alt('t')) }},
		{"icons", func(t *testing.T) model { return withIcons(t, bidiModel(t, 120, 20)) }},
		{"cursor on a name", func(t *testing.T) model { return cursorTo(t, bidiModel(t, 120, 20), nameDigits) }},
		{"a selection", func(t *testing.T) model {
			return send(t, send(t, cursorTo(t, bidiModel(t, 90, 20), nameBracket), press(tea.KeyInsert)), press(tea.KeyInsert))
		}},
		{"LS_COLORS with underlines", func(t *testing.T) model {
			m := bidiModel(t, 120, 20)
			m.env.lsColors, m.cfg.Theme.LSColors = lsColors, true
			m.restyle()
			return m
		}},
		{"quick view", func(t *testing.T) model { return send(t, cursorTo(t, bidiModel(t, 120, 20), nameWords), ctrlQ) }},
		{"the viewer", func(t *testing.T) model {
			return send(t, cursorTo(t, bidiModel(t, 120, 20), nameWords), press(tea.KeyF3))
		}},
		{"a quick search", func(t *testing.T) model { return send(t, send(t, bidiModel(t, 120, 20), key('ש')), key('ל')) }},
		{"tabs, a deep path and a branch", func(t *testing.T) model {
			m := runAction(t, bidiModel(t, 140, 20), "new_tab")
			m = send(t, cursorTo(t, m, nameFolder), press(tea.KeyEnter))
			m.leftPane.git = &gitStatus{Head: "ענף ראשי", HasAB: true, Ahead: 1, Behind: 2, Dirty: 3}
			return m
		}},
		{"a header that drops its parts", func(t *testing.T) model {
			m := runAction(t, bidiModel(t, 46, 12), "new_tab")
			m = send(t, cursorTo(t, m, nameFolder), press(tea.KeyEnter))
			m.leftPane.git = &gitStatus{Head: "ענף ראשי", Dirty: 3}
			return m
		}},
		{"a link under the cursor", func(t *testing.T) model { return cursorTo(t, bidiModel(t, 120, 20), nameLink) }},
		{"info", func(t *testing.T) model { return send(t, cursorTo(t, bidiModel(t, 120, 20), nameLink), ctrlL) }},
		{"info in a narrow panel", func(t *testing.T) model { return send(t, cursorTo(t, bidiModel(t, 44, 30), nameLong), ctrlL) }},
		{"jobs", func(t *testing.T) model {
			m := bidiModel(t, 120, 20)
			m.jobList = []jobInfo{
				{id: 1, kind: jobCopy, dest: hebrewDir + "/גיבוי ישן", state: jobRunning, bytes: 5 << 20, totalBytes: 10 << 20, files: 3, totalFiles: 10, startedAt: goldenNow()},
				{id: 2, kind: jobSync, from: "/home/user/מקור", dest: "/mnt/יעד 2", state: jobRunning, startedAt: goldenNow()},
			}
			m.jobsAt = goldenNow()
			m.relayout()
			return m
		}},
	}
	// Names that start or end with what joins the character beside them, in every place
	// a name is drawn: no exception, the frame without its marks is twin-fm's.
	widths := []int{80, 101, 47}
	if raceEnabled {
		widths = widths[:1] // The same arithmetic at every width: one is enough there
	}
	for _, odd := range joiners {
		for _, name := range slices.Sorted(maps.Keys(joinerScenes(odd))) {
			for _, width := range widths {
				scenes = append(scenes, scene{fmt.Sprintf("%+q in %s, %d wide", odd, name, width), func(t *testing.T) model {
					return joinerScenes(odd)[name](t, joinerModel(t, odd, width, 12))
				}})
			}
		}
	}
	// The documents of the viewer and of quick view, with their toggles (bidi_doc_test.go).
	for _, sc := range docScenes() {
		scenes = append(scenes, scene{sc.name, sc.make})
	}
	// Twin's text fields with a value in them, and the values and shell text drawn with no
	// cursor (bidi_input_test.go).
	values := fieldValues()[:5] // The cursor past the end, at the start and in the middle, a value read from the left, a wide one
	if raceEnabled {
		values = values[2:]
	}
	for _, sc := range fieldScenes() {
		for _, v := range values {
			scenes = append(scenes, scene{sc.name + ", " + v.name, func(t *testing.T) model { return pasted(t, sc.open(t), v.text, v.keys...) }})
		}
	}
	for name, make := range shownScenes() {
		scenes = append(scenes, scene{name, make})
	}
	// The dialogs that draw file text as values of their own, and the sentences that hold a
	// name (bidi_dialog_test.go): as they open, and in a terminal too small for them.
	for _, sc := range dialogScenes() {
		scenes = append(scenes, scene{sc.name, sc.open})
		if !raceEnabled {
			scenes = append(scenes, scene{sc.name + ", narrow", func(t *testing.T) model {
				m := sc.open(t)
				m.resize(64, 14)
				return m
			}}, scene{sc.name + ", narrow and low", func(t *testing.T) model {
				m := sc.open(t)
				m.resize(31, 9)
				return m
			}})
		}
	}
	// Names a box wraps its rows for (wrappedName), where a pane's rows, a panel's and the
	// viewer's are drawn: no mark is left open on a row.
	for _, width := range widths {
		for name, make := range splitScenes() {
			scenes = append(scenes, scene{fmt.Sprintf("names a box wraps a row for, %s, %d wide", name, width), func(t *testing.T) model {
				return make(t, splitModel(t, width, 16))
			}})
		}
	}
	for _, v := range scenes {
		t.Run(v.name, func(t *testing.T) {
			m := v.make(t)
			fm := m.render()
			if sdsMark.MatchString(fm) || strings.Contains(sgr.ReplaceAllString(fm, ""), "\x1b") {
				t.Fatalf("twin-fm's frame has a mark or another sequence")
			}
			on := true
			m.cfg.GUI.Bidi = &on
			m.restyle()
			if m.render() != fm {
				t.Error("[gui] bidi = true changed twin-fm's frame")
			}
			w := inWindow(m)
			marked := w.render()
			wholeMarks(t, v.name, marked)
			if n := len(sdsMark.FindAllString(marked, -1)); n < 8 && v.name != "tiny" && !strings.HasPrefix(v.name, "names a box wraps") && !strings.Contains(v.name, ", narrow") || n%2 != 0 {
				t.Errorf("the window's frame has %d marks", n)
			}
			if unmarked(marked) != fm {
				t.Errorf("the window's frame without its marks is not twin-fm's:\n%q\n%q", unmarked(marked), fm)
			}
			if got := w.look(); !got.Bidi {
				t.Error("the look does not ask for visual order")
			}
			// The grid reads every mark as a field, leaves nothing out and has twin-fm's text.
			g, plain := cellgrid.Parse(marked, w.width, w.height), cellgrid.Parse(fm, w.width, w.height)
			if g.Skipped != 0 || !g.Equal(plain) {
				t.Errorf("the grid of the window's frame leaves %d things out, and has twin-fm's cells: %v", g.Skipped, g.Equal(plain))
			}
			fields := 0
			for y := range g.Height() {
				fields += len(g.Fields(y))
			}
			// But for a text the row's own cut left nothing of: a start and its end with no
			// cell between them, which is no field (a prompt longer than the terminal).
			if empty := len(emptyField.FindAllString(marked, -1)); fields != len(sdsMark.FindAllString(marked, -1))/2-empty {
				t.Errorf("%d fields of %d marks, %d of them around nothing", fields, len(sdsMark.FindAllString(marked, -1)), 2*empty)
			} else if empty > 0 && !strings.Contains(v.name, ", narrow") {
				t.Errorf("%d texts are marked with no cell in them", empty)
			}
			off := false
			w.cfg.GUI.Bidi = &off
			w.restyle()
			if w.render() != fm || w.look().Bidi {
				t.Error("with [gui] bidi = false the window's frame is not twin-fm's, or its look asks for visual order")
			}
		})
	}
}

// [gui] bidi: true, false, and what is neither.
func TestBidiConfig(t *testing.T) {
	for text, want := range map[string]bool{"": true, "[gui]\n": true, "[gui]\nbidi = true\n": true, "[gui]\nbidi = false\n": false} {
		c, _, err := loadConfig(writeConfig(t, text))
		if err != nil || c.GUI.bidiOn() != want {
			t.Errorf("%q: bidi %v, error %v", text, c.GUI.bidiOn(), err)
		}
	}
	for _, text := range []string{"[gui]\nbidi = \"rtl\"\n", "[gui]\nbidi = 1\n", "[gui]\nbidy = true\n"} {
		if _, _, err := loadConfig(writeConfig(t, text)); err == nil {
			t.Errorf("%q was read", text)
		}
	}
}

// A session's frames carry the marks and a look that asks for visual order; without its
// marks the frame is the one twin-fm renders of the same model; and the config turns
// both off and on again while Twin runs, each time with a new frame.
func TestSessionBidi(t *testing.T) {
	start := func(t *testing.T, opts SessionOptions) (*Session, string) {
		m := newModel(hebrewDir, "/home/user/other")
		m.now = goldenNow
		src := bidiFS()
		m.leftPane = newPane(0, src, hebrewDir)
		m.leftPane.active = true
		m.rightPane = newPane(1, src, "/home/user/other")
		fm := send(t, send(t, m, tea.WindowSizeMsg{Width: 100, Height: 20}), m.Init()())
		s := mustStart(t, m, opts)
		sendOK(t, s, tea.WindowSizeMsg{Width: 100, Height: 20})
		waitIdle(t, s)
		return s, fm.render()
	}
	s, fm := start(t, SessionOptions{})
	f := s.Frame()
	if f.Look == nil || !f.Look.Bidi {
		t.Fatalf("the look of the session's frame: %+v", f.Look)
	}
	// The names: nine read from the right and one from the left. And the titles of the
	// key bar, each a field read from the left whatever it holds.
	last := strings.LastIndex(f.Text, "\n")
	rows, keys := f.Text[:last], f.Text[last:]
	header, rows, _ := strings.Cut(rows, "\n")
	if !strings.Contains(header, "/home/user/"+sdsRTL+"עברית"+sdsEnd) || strings.Count(header, sdsEnd) != 1 {
		t.Errorf("the header's folder is not a text of its own: %q", header)
	}
	if strings.Count(rows, sdsRTL) != 9 || strings.Count(rows, sdsLTR) != 1 || strings.Count(rows, sdsEnd) != 10 {
		t.Errorf("the panes have %d fields read from the right and %d from the left:\n%q", strings.Count(rows, sdsRTL), strings.Count(rows, sdsLTR), rows)
	}
	if strings.Count(keys, sdsLTR) != 10 || strings.Count(keys, sdsEnd) != 10 || strings.Contains(keys, sdsRTL) || !strings.Contains(keys, sdsLTR+"Help"+sdsEnd) {
		t.Errorf("the key bar's titles are not ten fields read from the left: %q", keys)
	}
	if unmarked(f.Text) != fm {
		t.Errorf("the session's frame without its marks is not twin-fm's:\n%q\n%q", unmarked(f.Text), fm)
	}
	reread := func(text string) {
		t.Helper()
		c, actions, err := loadConfig(writeConfig(t, text))
		if err != nil {
			t.Fatal(err)
		}
		act(t, s, func(m *model) tea.Cmd {
			configMsg{changed: true, cfg: c, actions: actions}.apply(m)
			return nil
		})
		waitIdle(t, s)
	}
	reread("[gui]\nbidi = false\n")
	off := s.Frame()
	if off.Seq <= f.Seq || off.Look.Bidi || off.Text != fm {
		t.Errorf("with [gui] bidi = false: frame %d (was %d), the look asks for visual order: %v, twin-fm's text: %v", off.Seq, f.Seq, off.Look.Bidi, off.Text == fm)
	}
	reread("[gui]\nbidi = true\n")
	if on := s.Frame(); on.Seq <= off.Seq || !on.Look.Bidi || on.Text != f.Text {
		t.Errorf("with [gui] bidi = true again: frame %d (was %d), look %+v, the first frame's text: %v", on.Seq, off.Seq, on.Look, on.Text == f.Text)
	}
}

// cellHit is what the mouse takes a cell for: what hitTest finds there, by which alone a
// click, a press for a drag and the wheel act on the panes and the bars (clickTarget,
// pressAt, wheel), or, under a dialog, the entry of the dialog a click is for.
type cellHit struct {
	hit   hit
	entry string
	// With a dialog open: whether the cell is in the dialog's box, and whether the wheel
	// there scrolls the dialog. A click outside the box, and a wheel there, do nothing.
	inside, wheel bool
}

// hitsOf is the cellHit of each cell of m's screen, asked once a cell: the invariant of
// TestBidiFieldsAreOneHit is about these.
func hitsOf(m *model) func(x, y int) cellHit {
	known := map[[2]int]cellHit{}
	// The dialog on top is asked what a cell is, as modalClick and modalWheel ask it: its
	// box (inModal's, taken once: the dialog draws itself to say whether it has one), then
	// its entry there if it takes clicks (clicker), and whether it scrolls (scroller).
	var left, top, width, height int
	var boxed, clicks, scrolls bool
	if n := len(m.modals); n > 0 {
		left, top, width, height, boxed = m.modalBox()
		_, clicks = m.modals[n-1].(clicker)
		_, scrolls = m.modals[n-1].(scroller)
	}
	return func(x, y int) cellHit {
		c, ok := known[[2]int{x, y}]
		if !ok {
			if len(m.modals) > 0 { // A dialog takes the mouse before the panes
				c.inside = boxed && x >= left && y >= top && x < left+width && y < top+height && x < m.width && y < m.height
				c.wheel = c.inside && scrolls
				if c.inside && clicks {
					c.entry = m.clickTarget(tea.Mouse{X: x, Y: y})
				}
			} else {
				c.hit = m.hitTest(x, y)
			}
			known[[2]int{x, y}] = c
		}
		return c
	}
}

// wholeMarks fails the test for a row of frame whose marks are not a start and its end, in
// turn, with none open at the row's end: a field left open runs to the end of the screen's
// row, over a box's border and the box beside it.
func wholeMarks(t *testing.T, where, frame string) {
	t.Helper()
	for y, row := range strings.Split(frame, "\n") {
		if !balanced(row) {
			t.Fatalf("%s: the marks of row %d are not whole: %q", where, y, row)
		}
	}
}

// wrappedName is a name with spacing marks after blanks: a blank and its mark are one cell
// to the widths Twin lays out by and two to a Lip Gloss box, which so takes a row with
// the name in it for too wide, and wraps it.
const wrappedName = "שלום \u093eעולם \u093eועוד \u093eשם"

// splitModel is twin-fm's model on a folder of such names, the folder's own among them.
func splitModel(t *testing.T, width, height int) model {
	t.Helper()
	dir := hebrewDir + "/" + wrappedName
	files := map[string]string{dir + "/" + wrappedName + "/x \u093ey": "x", dir + "/a \u093eb/c": "x"}
	for i := range 14 {
		files[fmt.Sprintf("%s/%s %02d \u093eסוף.txt", dir, wrappedName, i)] = "text " + wrappedName
	}
	return goldenModel(t, width, height, newFixtureFS(files), dir, dir)
}

// The marks of a row are whole or gone (bidiMarks.whole): what a box made of a row it
// wrapped is drawn without marks, and the other rows are left as they are.
func TestBidiWholeRows(t *testing.T) {
	r := func(s string) string { return sdsRTL + s + sdsEnd }
	for _, tc := range []struct{ in, want string }{
		{"", ""},
		{"plain\nrows", "plain\nrows"},
		{"│ " + r("שלום") + " │ " + sdsLTR + "a ב" + sdsEnd + " │", "│ " + r("שלום") + " │ " + sdsLTR + "a ב" + sdsEnd + " │"},
		{"│ " + sdsRTL + "שלום │\n│ עולם" + sdsEnd + " │\n│ " + r("סוף") + " │", "│ שלום │\n│ עולם │\n│ " + r("סוף") + " │"}, // Wrapped by its box
		{r("א") + " " + sdsRTL + "ב", "א ב"},  // Open at the row's end: the whole row, its good field too
		{sdsEnd + " " + r("א"), " א"},         // An end with no start
		{sdsRTL + sdsLTR + "א" + sdsEnd, "א"}, // A start inside a text
		{r("א") + "\n", r("א") + "\n"},
		{"\n" + sdsRTL + "א\n", "\nא\n"},
		{"\x1b[1mא\x1b[m \x1b[38;2;1;2;3m" + r("ב") + "\x1b[m\x1b[", "\x1b[1mא\x1b[m \x1b[38;2;1;2;3m" + r("ב") + "\x1b[m\x1b["}, // SGR is no mark
		{sdsRTL + "א\x1b[", "א\x1b["},
		// Taking a mark out must not make one of the bytes around it.
		{"2]2]\x1b\x1b[1]\x1b[1][2]│", "2]2]│"},
		{"\x1b[2\x1b[0]]…", "…"},
	} {
		if got := bidiOn.whole(tc.in); got != tc.want {
			t.Errorf("whole(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if got := bidiOff.whole(tc.in); got != tc.in {
			t.Errorf("with the marks off, whole(%q) = %q", tc.in, got)
		}
		for _, row := range strings.Split(bidiOn.whole(tc.in), "\n") {
			if !balanced(row) || marksWhole(row) != balanced(row) {
				t.Errorf("whole(%q) leaves the row %q", tc.in, row)
			}
		}
		for _, row := range strings.Split(tc.in, "\n") {
			if marksWhole(row) != balanced(row) {
				t.Errorf("marksWhole(%q) = %v", row, marksWhole(row))
			}
		}
	}
}

// openMarkModal is a dialog whose line in the status bar leaves a mark open, as no dialog
// of Twin's does: it stands for a draw site that is not a pane's box and gets a mark wrong.
type openMarkModal struct{}

func (openMarkModal) update(*model, tea.Msg) (modal, tea.Cmd) { return openMarkModal{}, nil }
func (openMarkModal) paneView(*model, int, int) string        { return "" }
func (openMarkModal) statusView(*model) string                { return sdsRTL + "שלום" }

// render holds the whole frame to whole marks, the bars too, which panesView's calls for
// the boxes do not reach: a bar's row with a mark left open is drawn without its marks,
// and the rows of the panes keep theirs.
func TestBidiWholeFrame(t *testing.T) {
	m := inWindow(bidiModel(t, 100, 20))
	if strings.Count(m.render(), sdsRTL) == 0 {
		t.Fatal("the window's frame has no field to keep")
	}
	fields := strings.Count(m.render(), sdsRTL)
	m.openModal(openMarkModal{})
	raw := m.render()
	if !strings.Contains(ansi.Strip(raw), "שלום") {
		t.Fatalf("the dialog's line is not in the frame:\n%s", ansi.Strip(raw))
	}
	wholeMarks(t, "a status line with a mark left open", raw)
	if got := strings.Count(raw, sdsRTL); got != fields {
		t.Errorf("the frame has %d fields read from the right, and had %d before the dialog", got, fields)
	}
}

// oneHit checks m, a window's model, at its size: every cell of every field, and every
// cell that ToVisual moves, is to the mouse what the cell it came from is. It returns how
// many fields the frame has and how many cells moved.
func oneHit(t *testing.T, name string, m model) (fields, moved int) {
	t.Helper()
	m.syncScreen()
	raw := m.render()
	wholeMarks(t, fmt.Sprintf("%s, %d×%d", name, m.width, m.height), raw)
	g := cellgrid.Parse(raw, m.width, m.height)
	if g.Skipped != 0 {
		t.Fatalf("%s: the grid leaves %d things of the frame out", name, g.Skipped)
	}
	if plain := cellgrid.Parse(unmarked(raw), m.width, m.height); !g.Equal(plain) {
		for y := range g.Height() {
			if a, b := cellsText(g.Row(y)), cellsText(plain.Row(y)); a != b {
				t.Fatalf("%s, %d×%d, row %d: the marks change the cells:\n%q\n%q", name, m.width, m.height, y, a, b)
			}
		}
		t.Fatalf("%s, %d×%d: the marks change the look of cells", name, m.width, m.height)
	}
	hit := hitsOf(&m)
	if len(m.modals) > 0 { // The box asked once is the one a click is told of
		for _, at := range [][2]int{{0, 0}, {m.width / 4, m.height / 2}, {m.width / 2, 1}, {3 * m.width / 4, m.height / 2}, {m.width - 1, m.height - 1}} {
			if _, _, inside := m.inModal(at[0], at[1]); inside != hit(at[0], at[1]).inside {
				t.Fatalf("%s, %d×%d: cell %v is in the dialog's box: %v, and the test has %v", name, m.width, m.height, at, inside, !inside)
			}
		}
	}
	said := map[int]bool{}
	wrong := func(y int, format string, args ...any) {
		if !said[y] {
			said[y] = true
			was := cellgrid.Parse(raw, m.width, m.height) // In the frame's order
			t.Errorf("%s, %d×%d, row %d: %s\nthe frame: %q", name, m.width, m.height, y, fmt.Sprintf(format, args...), cellsText(was.Row(y)))
		}
	}
	for y := range g.Height() {
		for _, f := range g.Fields(y) {
			fields++
			for x := f.X0; x < f.X1; x++ {
				if hit(x, y) != hit(f.X0, y) {
					wrong(y, "the field %v is %+v at column %d and %+v at column %d", f, hit(f.X0, y), f.X0, hit(x, y), x)
				}
			}
		}
	}
	g.ToVisual(&cellgrid.Bidi{Moved: func(y, from, to int) {
		moved++
		if hit(from, y) != hit(to, y) {
			wrong(y, "the cell of column %d, %+v, is drawn at column %d, %+v", from, hit(from, y), to, hit(to, y))
		}
	}})
	for y := range said {
		t.Logf("%s, row %d is seen as %q", name, y, cellsText(g.Row(y)))
	}
	return fields, moved
}

// localHebrew is a model of both panes on a local folder of Hebrew names, for what works
// on the local filesystem only: a folder in a folder, and a file.
func localHebrew(t *testing.T) model {
	t.Helper()
	dir := filepath.Join(realDir(t, t.TempDir()), "עברית")
	mkdirs(t, dir, nameFolder+"/פנימית")
	writeFiles(t, dir, "text", nameWords, nameDigits)
	return newTestModel(t, dir, dir)
}

// pluginTitles is m with a plugin of each title, read from a config as Twin reads it,
// bound to the keys given: the F-keys of the key bar.
func pluginTitles(t *testing.T, m model, titles map[string]string) model {
	t.Helper()
	var plugins, keys strings.Builder
	for _, key := range slices.Sorted(maps.Keys(titles)) {
		fmt.Fprintf(&plugins, "[[plugin]]\nname = %q\ntitle = %q\nprogram = [\"/bin/true\"]\n", "on"+key, titles[key])
		fmt.Fprintf(&keys, "%q = [%q]\n", "plugin.on"+key, key)
	}
	c, actions, err := loadConfig(writeConfig(t, plugins.String()+"[keys]\n"+keys.String()))
	if err != nil {
		t.Fatal(err)
	}
	configMsg{changed: true, cfg: c, actions: actions}.apply(&m)
	return m
}

// A field never spans two things a click tells apart, and loose text never moves from
// one to another: every cell of a field, and every cell that ToVisual moves, is to the
// mouse what the cell it started from is. So the window needs no map from the cell under
// the pointer back to the frame's order: a click, a wheel turn and a drag's press act on
// what they would have acted on. At the widths from 4 to 200 cells, since which cells
// stand side by side is the width's doing: the keys of the key bar have nothing between
// them, and a title that fills its key's cells stands right before the next key's number.
// The key bar is tried at every width, the panes and their headers at every other one,
// and the dialogs, whose every cell costs a layout of the dialog, at every fourth.
func TestBidiFieldsAreOneHit(t *testing.T) {
	const long, other, marks = "גיבוי קבצים חשובים מאוד מאוד", "מחיקה לצמיתות של הכול", "\u05f3\u05f4\u05be\u05c3\u05f3\u05f4\u05be\u05c3\u05f3\u05f4\u05be\u05c3\u05f3\u05f4"
	withTabs := func(t *testing.T, m model) model {
		m = runAction(t, m, "new_tab")
		m = send(t, cursorTo(t, m, nameFolder), press(tea.KeyEnter))
		return runAction(t, m, "new_tab")
	}
	dialogs := []string{"the favorites", "the history", "the palette", "the user menu", "the viewer"}
	type scene struct {
		name   string
		height int
		make   func(t *testing.T, m model) model
		step   int // Between the widths tried; 0 for the scene's kind's
	}
	scenes := []scene{
		{name: "full", height: 24, make: func(t *testing.T, m model) model { return m }},
		{name: "icons", height: 24, make: func(t *testing.T, m model) model { return withIcons(t, m) }},
		{name: "brief", height: 9, make: func(t *testing.T, m model) model {
			m = send(t, m, alt('t'))
			return send(t, send(t, send(t, m, press(tea.KeyTab)), alt('t')), press(tea.KeyTab))
		}},
		{name: "brief, one pane", height: 8, make: func(t *testing.T, m model) model { return send(t, m, alt('t')) }},
		{name: "tabs", height: 20, make: withTabs},
		{name: "tabs and branches", height: 20, make: func(t *testing.T, m model) model {
			m = withTabs(t, m)
			m.leftPane.git = &gitStatus{Head: "ענף ראשי", Dirty: 3}
			m.rightPane.git = &gitStatus{Head: "פיתוח 2", HasAB: true, Ahead: 2}
			return m
		}},
		{name: "a branch", height: 20, make: func(t *testing.T, m model) model {
			m.leftPane.git = &gitStatus{Head: "ענף ראשי", HasAB: true, Ahead: 1, Behind: 2, Dirty: 3}
			m.rightPane.git = &gitStatus{Head: "פיתוח"}
			return m
		}},
		{name: "folder branches", height: 20, make: func(t *testing.T, m model) model {
			m.leftPane.heads = map[string]folderHead{hebrewDir + "/" + nameFolder: {ref: "ענף-ארוך-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד"}}
			m.rightPane.heads = map[string]folderHead{hebrewDir + "/" + nameFolder: {ref: "פיתוח 2"}}
			m.leftPane.sizing.sizes = map[string]dirSize{hebrewDir + "/" + nameFolder: {bytes: 512 << 20, state: sizeDone}}
			return send(t, withIcons(t, m), alt('t'))
		}},
		{name: "a filter and a search", height: 20, make: func(t *testing.T, m model) model {
			m = send(t, send(t, runAction(t, m, "filter"), key('ו')), press(tea.KeyEnter))
			return send(t, send(t, m, key('ש')), key('ל'))
		}},
		{name: "a selection", height: 20, make: func(t *testing.T, m model) model {
			return send(t, send(t, cursorTo(t, m, nameBracket), press(tea.KeyInsert)), press(tea.KeyInsert))
		}},
		{name: "the key bar: two Hebrew titles side by side", height: 12, make: func(t *testing.T, m model) model {
			return pluginTitles(t, m, map[string]string{"f11": long, "f12": other})
		}},
		{name: "the key bar: a Hebrew title among Latin ones", height: 12, make: func(t *testing.T, m model) model {
			return pluginTitles(t, m, map[string]string{"f5": long})
		}},
		{name: "the key bar: a short Hebrew title", height: 12, make: func(t *testing.T, m model) model {
			return pluginTitles(t, m, map[string]string{"f5": "גיבוי", "f6": "ملف"})
		}},
		{name: "the key bar: right-to-left characters that are no letters", height: 12, make: func(t *testing.T, m model) model {
			return pluginTitles(t, m, map[string]string{"f3": marks, "f4": "\u07c1\u07c2\u07c3\u07c4\u07c5\u07c6\u07c7\u07c8\u07c9\u07c1\u07c2\u07c3", "f11": "٣٤٥٦٧٨٩٠١٢٣٤٥٦٧٨٩", "f12": long})
		}},
		{name: "the key bar: every title Hebrew", height: 12, make: func(t *testing.T, m model) model {
			titles := map[string]string{}
			for i := 1; i <= 12; i++ {
				titles[fmt.Sprintf("f%d", i)] = long
			}
			return pluginTitles(t, m, titles)
		}},
		{name: "quick view", height: 20, make: func(t *testing.T, m model) model { return send(t, cursorTo(t, m, nameWords), ctrlQ) }},
		{name: "info", height: 20, make: func(t *testing.T, m model) model { return send(t, cursorTo(t, m, nameLink), ctrlL) }},
		{name: "the favorites", height: 20, make: func(t *testing.T, m model) model {
			m.favorites = []string{hebrewDir, hebrewDir + "/" + nameFolder, "/home/user/other"}
			return runAction(t, m, "favorites")
		}},
		{name: "the history", height: 20, make: func(t *testing.T, _ model) model { // Of local folders only
			m := send(t, cursorTo(t, localHebrew(t), nameFolder), press(tea.KeyEnter))
			return runAction(t, send(t, cursorTo(t, m, "פנימית"), press(tea.KeyEnter)), "history")
		}},
		{name: "the palette", height: 20, make: func(t *testing.T, m model) model {
			return send(t, pluginTitles(t, m, map[string]string{"f11": long, "f12": other}), press(tea.KeyF9))
		}},
		{name: "the user menu", height: 20, make: func(t *testing.T, _ model) model { // On local files only
			m := cursorTo(t, localHebrew(t), nameWords)
			m.cfg.Menu = []menuEntry{{Title: long, Key: "a", Command: "true"}, {Title: other + " 2", Key: "b", Command: "true %f"}}
			return send(t, m, menuKey)
		}},
		{name: "the viewer", height: 20, make: func(t *testing.T, m model) model { return send(t, cursorTo(t, m, nameWords), press(tea.KeyF3)) }},
		{name: "names with no letter", height: 12, make: func(t *testing.T, _ model) model {
			files := map[string]string{}
			for _, n := range []string{strings.Repeat("\u05be", 60), strings.Repeat("\u061f", 60), strings.Repeat("\u07c1", 60), "\u05f3\u05f4 2024", "abc ؟", "٣٤ ٥٦"} {
				files["/home/user/odd/"+n] = "text text text"
			}
			m := goldenModel(t, 80, 12, newFixtureFS(files), "/home/user/odd", "/home/user/odd")
			return send(t, send(t, m, press(tea.KeyTab)), alt('t'))
		}},
		// The borders and the status line: a deep Hebrew path, an archive's name before its
		// path, what a search looked for after its folder, a link's target, and jobs.
		{name: "a deep path", height: 12, make: func(t *testing.T, m model) model {
			m = send(t, cursorTo(t, m, nameFolder), press(tea.KeyEnter))
			m.leftPane.git = &gitStatus{Head: "ענף ראשי", HasAB: true, Ahead: 1, Behind: 2, Dirty: 3}
			return send(t, m, press(tea.KeyDown))
		}},
		{name: "an archive", height: 12, make: func(t *testing.T, _ model) model {
			top := realDir(t, t.TempDir())
			mkdirs(t, top, "עברית")
			dir := filepath.Join(top, "עברית")
			writeArchive(t, dir, "ארכיון ישן.zip", zipBytes(t, zm{name: "תיקייה/פנים/קובץ 1.txt", body: "a"}, zm{name: "תיקייה/b.txt", body: "b"}))
			m := enterArchive(t, newTestModel(t, dir, dir), "ארכיון ישן.zip")
			m = send(t, cursorTo(t, m, "תיקייה"), press(tea.KeyEnter))
			if _, ok := m.leftPane.source.(*archiveSource); !ok || m.leftPane.path != "/תיקייה" {
				t.Fatalf("the pane is on %T at %q", m.leftPane.source, m.leftPane.path)
			}
			return send(t, m, press(tea.KeyDown))
		}},
		// With ASCII glyphs the tab strip ends in "-", which ends no run of unmarked text: a
		// Hebrew tab label and an archive's Hebrew name after it are each a text all the same.
		{name: "ASCII tabs before an archive's name", height: 12, make: func(t *testing.T, _ model) model {
			top := realDir(t, t.TempDir())
			mkdirs(t, top, "עברית")
			dir := filepath.Join(top, "עברית")
			writeArchive(t, dir, "ארכיון.zip", zipBytes(t, zm{name: "תיקייה/a.txt", body: "a"}))
			m := runAction(t, newTestModel(t, dir, dir), "new_tab")
			m = enterArchive(t, m, "ארכיון.zip")
			m = send(t, cursorTo(t, m, "תיקייה"), press(tea.KeyEnter)) // The tab's label is the folder's name
			m.env.asciiOnly = true
			if _, ok := m.leftPane.source.(*archiveSource); !ok || m.tabs[sideLeft].count() != 2 || m.leftPane.path != "/תיקייה" {
				t.Fatalf("the pane is on %T at %q, with %d tabs", m.leftPane.source, m.leftPane.path, m.tabs[sideLeft].count())
			}
			return m
		}},
		{name: "search results", height: 12, make: func(t *testing.T, _ model) model {
			m := findFor(t, localHebrew(t), "*")
			return send(t, m, press(tea.KeyDown))
		}},
		{name: "a link under the cursor", height: 12, make: func(t *testing.T, m model) model { return cursorTo(t, m, nameLink) }},
		{name: "jobs", height: 14, make: func(t *testing.T, m model) model {
			m.jobList = []jobInfo{
				{id: 1, kind: jobCopy, dest: hebrewDir + "/גיבוי ישן", state: jobRunning, bytes: 5 << 20, totalBytes: 10 << 20, files: 3, totalFiles: 10, throughput: 1 << 20, startedAt: goldenNow().Add(-time.Minute)},
				{id: 2, kind: jobSync, from: "/home/user/מקור", dest: "/mnt/יעד 2", state: jobRunning, startedAt: goldenNow()},
				{id: 3, kind: jobDelete, dest: hebrewDir, state: jobQueued},
			}
			m.jobsAt = goldenNow()
			m.relayout()
			return m
		}},
		// Names that start or end with what joins the character beside them: a folder named
		// with a spacing mark after the slash, the pane beside it in Brief mode (a header
		// a cell too long moves every row of it away from where a click finds it).
		{name: "a folder that starts with a spacing mark", height: 10, make: func(t *testing.T, _ model) model {
			return joinerModel(t, joiners[0], 80, 10)
		}},
		// (Two things here are twin-fm's own and no mark's, so the scenes keep off them:
		// headerHit cuts the path with ansi.Cut, which counts a slash and a mark on it as two
		// cells, so with two such folders in a path a click is a cell off; and the label of
		// the tab shown is underlined, which Lip Gloss draws a blank apart from the rest, so
		// a blank and a mark on it are two cells there and one in the header's layout.)
		{name: "joining names in a tab, the branch and the status line", height: 10, make: func(t *testing.T, _ model) model {
			m := joinerScenes(joiners[0])["a tab that is not shown"](t, joinerModel(t, joiners[0], 80, 10))
			return send(t, m, press(tea.KeyDown))
		}},
		{name: "a name that ends with a prepended mark, in info", height: 12, make: func(t *testing.T, _ model) model {
			return joinerScenes("שלום\u0d4e")["info"](t, joinerModel(t, "שלום\u0d4e", 80, 12))
		}},
		{name: "the trash", height: 12, make: func(t *testing.T, m model) model {
			m.leftPane.source, m.leftPane.path = trashSource{}, trashRoot
			when := goldenNow().Add(-400 * 24 * time.Hour)
			m.leftPane.files = []file{
				{Name: "plain.txt", Path: "/t/plain.txt", Size: 1023, ModTime: when, Trash: &trashEntry{trashedItem: trashedItem{originalPath: hebrewDir + "/plain.txt"}, deleted: when}},
				{Name: "x.txt", Path: "/t/x.txt", Size: 1023, ModTime: when, Trash: &trashEntry{trashedItem: trashedItem{originalPath: "/srv/מסמכים ישנים/x.txt"}, deleted: when}},
			}
			m.leftPane.all = m.leftPane.files
			m.cfg.View.Columns = []string{"perms", "size", "age"} // The folder it came from, then a number
			return m
		}},
	}
	// The documents of the viewer and of quick view (bidi_doc_test.go) are one target
	// each, and a click on a dialog is costly to try: a few of them go through the widths
	// here, coarsely, and TestBidiDocFields runs this same check on every one of them at
	// five sizes, and holds their fields to the text area.
	for _, sc := range docScenes() {
		step := 9
		switch sc.name {
		case "the viewer on " + docText:
			step = 28
		case "quick view of " + docText, "quick view of " + docMark, "quick view of " + docZip, "quick view of a diff":
		default:
			continue
		}
		scenes = append(scenes, scene{name: sc.name, height: 20, step: step, make: func(t *testing.T, _ model) model { return sc.make(t) }})
	}
	// Twin's text fields (bidi_input_test.go), each with a value read from the right and the
	// cursor in it, and with one wider than the field at its end; and the values and shell
	// text drawn with no cursor. A few widths each: TestBidiFieldsRead has every state.
	for _, sc := range fieldScenes() {
		for _, v := range []fieldValue{fieldValues()[2], fieldValues()[4]} {
			scenes = append(scenes, scene{name: sc.name + ", " + v.name, height: 24, step: 21, make: func(t *testing.T, _ model) model {
				return pasted(t, sc.open(t), v.text, v.keys...)
			}})
		}
	}
	for name, make := range shownScenes() {
		scenes = append(scenes, scene{name: name, height: 24, step: 21, make: func(t *testing.T, _ model) model { return make(t) }})
	}
	// The dialogs that draw file text as values of their own, and the sentences that hold a
	// name (bidi_dialog_test.go; TestBidiDialogFields pins their fields at one size).
	for _, sc := range dialogScenes() {
		step := max(sc.step, 12)
		if raceEnabled {
			step *= 2 // Three widths of each there: a click on a dialog is costly to try
		}
		scenes = append(scenes, scene{name: sc.name, height: 24, step: step, make: func(t *testing.T, _ model) model { return sc.open(t) }})
	}
	for _, sc := range scenes {
		t.Run(sc.name, func(t *testing.T) {
			m := inWindow(sc.make(t, bidiModel(t, 120, sc.height)))
			fields, moved := 0, 0
			step := 2
			switch {
			case sc.step > 0:
				step = sc.step
			case strings.HasPrefix(sc.name, "the key bar"):
				step = 1
			case slices.Contains(dialogs, sc.name):
				step = 4
			}
			if sc.step == 0 && (len(m.modals) > 0) != (step == 4) {
				t.Fatalf("the scene has %d dialogs open", len(m.modals))
			}
			switch {
			case raceEnabled && sc.step > 0:
				step *= 3 // Few widths already: enough of them left for a field to be seen
			case raceEnabled:
				// The sweep is one goroutine's arithmetic and takes minutes under the race
				// detector, which has nothing to find in it: there it tries every eighth of
				// its widths. CI's gui job runs these tests without the detector, at all.
				step *= 8
			}
			for width := 4; width <= 200; width += step {
				m.resize(width, sc.height)
				f, n := oneHit(t, sc.name, m)
				fields, moved = fields+f, moved+n
				if t.Failed() {
					return // One width's rows are enough to read
				}
			}
			if moved == 0 || fields == 0 {
				t.Errorf("%d fields, %d cells moved at all the widths: the scene tries nothing", fields, moved)
			}
		})
	}
}

// A press on a Hebrew name drags that file, wherever on its row the press is: the cells
// of the name as the window draws them, turned round, are the row's all the same. Through
// a session, as the host asks.
func TestSessionDragHebrewNames(t *testing.T) {
	s, clock, dir, _, _ := dragSession(t, SessionOptions{}, "דוח 2024.pdf", "שלום עולם.txt", "plain.txt")
	paint(s)
	clock.add(time.Minute)
	f := s.Frame()
	g := cellgrid.Parse(f.Text, f.W, f.H)
	row := -1 // That of דוח 2024.pdf
	for y := range g.Height() {
		if strings.Contains(cellsText(g.Row(y)), "דוח 2024.pdf") {
			row = y
		}
	}
	var cells [][2]int // Where each cell that moves is drawn
	g.ToVisual(&cellgrid.Bidi{Moved: func(y, _, to int) { cells = append(cells, [2]int{to, y}) }})
	cells = slices.DeleteFunc(cells, func(c [2]int) bool { return c[1] != row || c[0] > f.W/2 })
	if len(cells) < 8 || !strings.Contains(cellsText(g.Row(row)), "pdf.2024 חוד") {
		t.Fatalf("the row of the name is drawn as %q, %d of its cells moved", cellsText(g.Row(row)), len(cells))
	}
	// The name's first and last cell as drawn, its space before it, and its age.
	for _, c := range [][2]int{cells[0], cells[len(cells)-1], {1, row}, {30, row}} {
		sendOK(t, s, clickAt(c[0], c[1], 0))
		waitIdle(t, s)
		wantDrag(t, asked(s, c[0], c[1]), filepath.Join(dir, "דוח 2024.pdf"))
		clock.add(time.Minute) // The next press is no double click
	}
}
