package twin

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/meirka8/twin/internal/cellgrid"
)

// sdsMark matches the marks of right-to-left text, the only sequences a window's frame
// holds besides the styles'.
var sdsMark = regexp.MustCompile(`\x1b\[[012]\]`)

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
			want = l(tc.in)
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
	for _, v := range []struct {
		name string
		make func(t *testing.T) model
	}{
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
	} {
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
			if n := len(sdsMark.FindAllString(marked, -1)); n < 8 && v.name != "tiny" || n%2 != 0 {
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
			if fields != len(sdsMark.FindAllString(marked, -1))/2 {
				t.Errorf("%d fields of %d marks", fields, len(sdsMark.FindAllString(marked, -1)))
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
}

// hitsOf is the cellHit of each cell of m's screen, asked once a cell: the invariant of
// TestBidiFieldsAreOneHit is about these.
func hitsOf(m *model) func(x, y int) cellHit {
	known := map[[2]int]cellHit{}
	return func(x, y int) cellHit {
		c, ok := known[[2]int{x, y}]
		if !ok {
			if len(m.modals) > 0 { // A dialog takes the mouse before the panes
				c.entry = m.clickTarget(tea.Mouse{X: x, Y: y})
			} else {
				c.hit = m.hitTest(x, y)
			}
			known[[2]int{x, y}] = c
		}
		return c
	}
}

// oneHit checks m, a window's model, at its size: every cell of every field, and every
// cell that ToVisual moves, is to the mouse what the cell it came from is. It returns how
// many fields the frame has and how many cells moved.
func oneHit(t *testing.T, name string, m model) (fields, moved int) {
	t.Helper()
	m.syncScreen()
	raw := m.render()
	g := cellgrid.Parse(raw, m.width, m.height)
	if g.Skipped != 0 {
		t.Fatalf("%s: the grid leaves %d things of the frame out", name, g.Skipped)
	}
	hit := hitsOf(&m)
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
	scenes := []struct {
		name   string
		height int
		make   func(t *testing.T, m model) model
	}{
		{"full", 24, func(t *testing.T, m model) model { return m }},
		{"icons", 24, func(t *testing.T, m model) model { return withIcons(t, m) }},
		{"brief", 9, func(t *testing.T, m model) model {
			m = send(t, m, alt('t'))
			return send(t, send(t, send(t, m, press(tea.KeyTab)), alt('t')), press(tea.KeyTab))
		}},
		{"brief, one pane", 8, func(t *testing.T, m model) model { return send(t, m, alt('t')) }},
		{"tabs", 20, withTabs},
		{"tabs and branches", 20, func(t *testing.T, m model) model {
			m = withTabs(t, m)
			m.leftPane.git = &gitStatus{Head: "ענף ראשי", Dirty: 3}
			m.rightPane.git = &gitStatus{Head: "פיתוח 2", HasAB: true, Ahead: 2}
			return m
		}},
		{"a branch", 20, func(t *testing.T, m model) model {
			m.leftPane.git = &gitStatus{Head: "ענף ראשי", HasAB: true, Ahead: 1, Behind: 2, Dirty: 3}
			m.rightPane.git = &gitStatus{Head: "פיתוח"}
			return m
		}},
		{"folder branches", 20, func(t *testing.T, m model) model {
			m.leftPane.heads = map[string]folderHead{hebrewDir + "/" + nameFolder: {ref: "ענף-ארוך-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד-מאוד"}}
			m.rightPane.heads = map[string]folderHead{hebrewDir + "/" + nameFolder: {ref: "פיתוח 2"}}
			m.leftPane.sizing.sizes = map[string]dirSize{hebrewDir + "/" + nameFolder: {bytes: 512 << 20, state: sizeDone}}
			return send(t, withIcons(t, m), alt('t'))
		}},
		{"a filter and a search", 20, func(t *testing.T, m model) model {
			m = send(t, send(t, runAction(t, m, "filter"), key('ו')), press(tea.KeyEnter))
			return send(t, send(t, m, key('ש')), key('ל'))
		}},
		{"a selection", 20, func(t *testing.T, m model) model {
			return send(t, send(t, cursorTo(t, m, nameBracket), press(tea.KeyInsert)), press(tea.KeyInsert))
		}},
		{"the key bar: two Hebrew titles side by side", 12, func(t *testing.T, m model) model {
			return pluginTitles(t, m, map[string]string{"f11": long, "f12": other})
		}},
		{"the key bar: a Hebrew title among Latin ones", 12, func(t *testing.T, m model) model {
			return pluginTitles(t, m, map[string]string{"f5": long})
		}},
		{"the key bar: a short Hebrew title", 12, func(t *testing.T, m model) model {
			return pluginTitles(t, m, map[string]string{"f5": "גיבוי", "f6": "ملف"})
		}},
		{"the key bar: right-to-left characters that are no letters", 12, func(t *testing.T, m model) model {
			return pluginTitles(t, m, map[string]string{"f3": marks, "f4": "\u07c1\u07c2\u07c3\u07c4\u07c5\u07c6\u07c7\u07c8\u07c9\u07c1\u07c2\u07c3", "f11": "٣٤٥٦٧٨٩٠١٢٣٤٥٦٧٨٩", "f12": long})
		}},
		{"the key bar: every title Hebrew", 12, func(t *testing.T, m model) model {
			titles := map[string]string{}
			for i := 1; i <= 12; i++ {
				titles[fmt.Sprintf("f%d", i)] = long
			}
			return pluginTitles(t, m, titles)
		}},
		{"quick view", 20, func(t *testing.T, m model) model { return send(t, cursorTo(t, m, nameWords), ctrlQ) }},
		{"info", 20, func(t *testing.T, m model) model { return send(t, cursorTo(t, m, nameLink), ctrlL) }},
		{"the favorites", 20, func(t *testing.T, m model) model {
			m.favorites = []string{hebrewDir, hebrewDir + "/" + nameFolder, "/home/user/other"}
			return runAction(t, m, "favorites")
		}},
		{"the history", 20, func(t *testing.T, _ model) model { // Of local folders only
			m := send(t, cursorTo(t, localHebrew(t), nameFolder), press(tea.KeyEnter))
			return runAction(t, send(t, cursorTo(t, m, "פנימית"), press(tea.KeyEnter)), "history")
		}},
		{"the palette", 20, func(t *testing.T, m model) model {
			return send(t, pluginTitles(t, m, map[string]string{"f11": long, "f12": other}), press(tea.KeyF9))
		}},
		{"the user menu", 20, func(t *testing.T, _ model) model { // On local files only
			m := cursorTo(t, localHebrew(t), nameWords)
			m.cfg.Menu = []menuEntry{{Title: long, Key: "a", Command: "true"}, {Title: other + " 2", Key: "b", Command: "true %f"}}
			return send(t, m, menuKey)
		}},
		{"the viewer", 20, func(t *testing.T, m model) model { return send(t, cursorTo(t, m, nameWords), press(tea.KeyF3)) }},
		{"names with no letter", 12, func(t *testing.T, _ model) model {
			files := map[string]string{}
			for _, n := range []string{strings.Repeat("\u05be", 60), strings.Repeat("\u061f", 60), strings.Repeat("\u07c1", 60), "\u05f3\u05f4 2024", "abc ؟", "٣٤ ٥٦"} {
				files["/home/user/odd/"+n] = "text text text"
			}
			m := goldenModel(t, 80, 12, newFixtureFS(files), "/home/user/odd", "/home/user/odd")
			return send(t, send(t, m, press(tea.KeyTab)), alt('t'))
		}},
		{"the trash", 12, func(t *testing.T, m model) model {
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
	for _, sc := range scenes {
		t.Run(sc.name, func(t *testing.T) {
			m := inWindow(sc.make(t, bidiModel(t, 120, sc.height)))
			fields, moved := 0, 0
			step := 2
			switch {
			case strings.HasPrefix(sc.name, "the key bar"):
				step = 1
			case slices.Contains(dialogs, sc.name):
				step = 4
			}
			if (len(m.modals) > 0) != (step == 4) {
				t.Fatalf("the scene has %d dialogs open", len(m.modals))
			}
			if raceEnabled {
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
