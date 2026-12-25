package twin

import (
	"context"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/meirka8/twin/internal/cellgrid"
)

// The documents of docFS, by what they try.
const (
	docText   = "טקסט.txt"
	docMixed  = "mixed.txt"
	docCode   = "קוד.go"
	docJSON   = "נתונים.json"
	docMark   = "מסמך.md"
	docZip    = "ארכיון.zip"
	docFolder = "תיקייה"
)

// hebrewText is a text in Hebrew: sentences with punctuation, a number, a Latin word and
// brackets, a line that wraps, an empty line, a line of punctuation alone, and a line
// read from the left among them.
const hebrewText = "שלום עולם.\n" +
	"זוהי שורה עם מספר 2024, מילה English וסוגריים (כמו אלה) בסופה!\n" +
	"\n" +
	"שורה ארוכה מאוד שצריכה להתפרס על פני כמה שורות בתצוגה, עם word באמצע ועם 42 פריטים, כדי שנראה שכל חלק נקרא מימין.\n" +
	"---\n" +
	"A line read from the left, with עברית in it.\n" +
	"סוף.\n"

// mixedText is a text read from the left with Hebrew in it, and lines read from the right.
const mixedText = "Notes on שלום עולם (hello world).\n" +
	"The file דוח 2024.pdf is in /home/user/מסמכים/ישן, see it.\n" +
	"\n" +
	"עברית first, then English words and 3 numbers: 1, 2, 3.\n" +
	"\u05b8שורה שמתחילה בניקוד\n"

// hebrewCode is source code with Hebrew in comments and strings.
const hebrewCode = "package main\n\n" +
	"// הערה בעברית, עם פסיק ומספר 42.\n" +
	"func main() {\n" +
	"\tname := \"שלום עולם\" // סוף השורה\n" +
	"\tpath := \"/home/user/מסמכים/קובץ.txt\"\n" +
	"\tprintln(name, path) /* הערה / עם לוכסן */\n" +
	"}\n"

// hebrewMarkdown is Markdown with Hebrew headings, a paragraph that wraps, lists, a quote,
// a table and a code block.
const hebrewMarkdown = "# כותרת ראשית\n\n" +
	"זוהי פסקה בעברית עם מילה English באמצע, מספר 2024 וסוגריים (כמו אלה). היא ארוכה מספיק כדי להתפרס על כמה שורות בתצוגה צרה, כך שגם word בתחילת שורה נקראת מימין.\n\n" +
	"A paragraph read from the left, with עברית inside.\n\n" +
	"## רשימה\n\n" +
	"- פריט ראשון\n- פריט שני עם English\n  - פריט מקונן\n- third item\n\n" +
	"1. אחד\n2. שתיים\n\n" +
	"> ציטוט בעברית, עם פסיק.\n\n" +
	"| שם | ערך | Name |\n|----|-----|------|\n| אלף | 1 | one |\n| בית ארוך | 22 | two |\n\n" +
	"```go\n// הערה בעברית\nfmt.Println(\"שלום עולם\") // סוף\n```\n"

// The documents of docFS that try the edges: empty and blank lines, a word longer than any
// line, wide characters, lines that start and end with what joins the blank beside them,
// a line of more blanks than a line holds, Arabic; code and Markdown with what their
// layouts must not take for something else (a table's row in a code block, a "|" in a
// cell, a rule under a paragraph); an archive and a folder whose names try to make marks.
const (
	edgeText   = "קצוות.txt"
	edgeCode   = "קצוות.go"
	edgeMark   = "קצוות.md"
	edgeZip    = "עוין.zip"
	edgeFolder = "עוינת"
)

// docFS is bidiFS with documents for the viewer and quick view.
func docFS(t *testing.T) *fixtureFS {
	t.Helper()
	s := bidiFS()
	dir := hebrewDir + "/"
	s.files[dir+docText] = hebrewText
	s.files[dir+docMixed] = mixedText
	s.files[dir+docCode] = hebrewCode
	s.files[dir+docJSON] = `{"שם": "ערך ראשון", "name": ["אלף", 2, "three"], "עוד": {"מפתח": true}}`
	s.files[dir+docMark] = hebrewMarkdown
	s.files[dir+docZip] = string(zipBytes(t, zm{name: "תיקייה/קובץ ראשון.txt", body: "a"}, zm{name: "תיקייה/report דוח.pdf", body: "bb"},
		zm{name: "plain/readme.txt", body: "c"}, zm{name: "דוח 2024.pdf", body: "d"}))
	for _, n := range []string{"קובץ ראשון.txt", "notes.txt", "תת/עמוק.txt"} {
		s.files[dir+docFolder+"/"+n] = "x"
	}
	s.files[dir+edgeText] = "\n     \nשלום\n" + strings.Repeat("ש", 300) + "\n" + strings.Repeat("x", 90) + " שלום עולם\n" +
		"日本語日本語 שלום 日本 עולם 日本語日本語日本語 ועוד 日本\nשורה שמסתיימת בסימן\u0890\n\u093eשורה שמתחילה בסימן\n" +
		"שלום\u200d עולם\u0301 " + strings.Repeat("מילה\u0301 \u05b8עוד\u200d ", 12) + "\n\tשלום\tעולם\n---\n…\n12345 678\nשלום   \n   שלום\n" +
		"a" + strings.Repeat(" ", 200) + "ש\nمرحبا بالعالم، هذا نصّ عربيّ مع ١٢٣ و 456.\n" + strings.Repeat("שלום עולם, ", 40) + "\n" + splitText + "end\n"
	s.files[dir+edgeCode] = "package main\n\n// " + strings.Repeat("הערה ארוכה מאוד ", 12) + "\nvar x = \"שלום\" // עולם\nשלום := 1 // מתחיל בעברית\n\t\tif x { /* \u093eסימן */ }\n// \x1b[2]עוין\x1b[0]\n"
	s.files[dir+edgeMark] = "# כותרת\n\nפסקה עם `קוד` ו**מודגש** ו[קישור](http://x/שלום).\n\n- [x] משימה שבוצעה\n- [ ] משימה פתוחה ארוכה מאוד " + strings.Repeat("ועוד ", 20) + "\n\n" +
		"1. שלום\n   המשך הפריט\n2. two\n\n> ציטוט ראשון\n>\n> second paragraph with עברית\n\n" +
		"| א \\| ב | ערך | 日本 |\n|---|---|---|\n| שלום \\| עולם | 1 | x |\n| " + strings.Repeat("תא ארוך ", 8) + " | | ש |\n\n" +
		"    ---|---\n    | שלום | עולם |\n\nטקסט\n--|--\nעוד\n\n```\n- שלום | עולם\n| א | ב |\n|---|---|\n```\n\n\x1b[2]עוין\x1b[0] \u202eשלום\n\n<div dir=\"rtl\">שלום</div>\n"
	s.files[dir+edgeZip] = string(zipBytes(t, zm{name: "שלום\x1b[2]x/ק\u202eובץ.txt", body: "a"}, zm{name: "\u093eשלום/קובץ\u0890", body: "b"}, zm{name: "a -> ב/ג", body: "c"},
		zm{name: "כפול", body: "d"}, zm{name: "כפול", body: "e"}, zm{name: strings.Repeat("שם ארוך מאוד/", 12) + "סוף.txt", body: "f"}, zm{name: "קישור", body: "../יעד/שלום", mode: fs.ModeSymlink | 0o777}))
	for _, n := range []string{"שלום\x1b[2]x.txt", "\u093eסימן", "קובץ\u0890", "תת/עמוק מאוד/קובץ.txt", strings.Repeat("ארוך ", 30) + ".txt", "שלום \u093eעולם"} {
		s.files[dir+edgeFolder+"/"+n] = "x"
	}
	s.files[dir+edgeFolder+"/קישור"] = ""
	s.meta[dir+edgeFolder+"/קישור"] = file{Size: 9, Mode: fs.ModeSymlink | 0o777, ModTime: goldenNow(), IsSymlink: true, LinkTarget: "/home/משה/\u093eיעד/שלום עולם"}
	return s
}

// docModel is twin-fm's model on docFS, both panes on its folder.
func docModel(t *testing.T, width, height int) model {
	t.Helper()
	return goldenModel(t, width, height, docFS(t), hebrewDir, hebrewDir)
}

// hebrewDiff is the git diff of a Hebrew text file.
const hebrewDiff = "diff --git a/a.txt b/a.txt\nindex 0123..4567 100644\n--- a/a.txt\n+++ b/a.txt\n@@ -1,3 +1,3 @@ כותרת\n שורה ראשונה.\n-שורה ישנה, עם מספר 7.\n+שורה חדשה (with English) ועוד.\n last line\n"

// docScene is a document in the viewer or in quick view, in twin-fm's model.
type docScene struct {
	name  string
	quick bool // In quick view, the right box; else in the viewer, the left one
	plain bool // Nothing in it is marked: hex
	edge  bool // Of the documents that try the edges: marked or not, as it comes
	make  func(t *testing.T) model
}

// docScenes are the documents the viewer and quick view show, each in both, and their
// toggles: no wrap (w), raw (r), hex (h), the git diff (d).
func docScenes() []docScene {
	var out []docScene
	focus := func(t *testing.T, m model, keys ...rune) model { // The panel's keys go to it once it has the keyboard
		m = send(t, m, press(tea.KeyTab))
		for _, k := range keys {
			m = send(t, m, key(k))
		}
		return m
	}
	for _, name := range []string{docText, docMixed, docCode, docJSON, docMark, docZip, docFolder} {
		out = append(out,
			docScene{name: "the viewer on " + name, make: func(t *testing.T) model {
				return send(t, cursorTo(t, docModel(t, 120, 30), name), press(tea.KeyF3))
			}},
			docScene{name: "quick view of " + name, quick: true, make: func(t *testing.T) model {
				return send(t, cursorTo(t, docModel(t, 120, 30), name), ctrlQ)
			}})
	}
	for _, v := range []struct {
		name, file string
		keys       []rune
		plain      bool
	}{
		{"no wrap", docText, []rune{'w'}, false},
		{"raw Markdown", docMark, []rune{'r'}, false},
		{"Markdown, no wrap", docMark, []rune{'w'}, false},
		{"raw code", docCode, []rune{'r'}, false},
		{"raw code, no wrap", docCode, []rune{'r', 'w'}, false},
		{"hex", docText, []rune{'h'}, true},
	} {
		out = append(out,
			docScene{name: "the viewer, " + v.name, plain: v.plain, make: func(t *testing.T) model {
				m := send(t, cursorTo(t, docModel(t, 120, 30), v.file), press(tea.KeyF3))
				for _, k := range v.keys {
					m = send(t, m, key(k))
				}
				return m
			}},
			docScene{name: "quick view, " + v.name, quick: true, plain: v.plain, make: func(t *testing.T) model {
				return focus(t, send(t, cursorTo(t, docModel(t, 120, 30), v.file), ctrlQ), v.keys...)
			}})
	}
	for _, v := range []struct {
		file string
		keys []rune
	}{{edgeText, nil}, {edgeText, []rune{'w'}}, {edgeCode, nil}, {edgeCode, []rune{'w'}}, {edgeMark, nil}, {edgeMark, []rune{'r'}}, {edgeMark, []rune{'w'}}, {edgeZip, nil}, {edgeFolder, nil}} {
		if raceEnabled {
			break // Layout and nothing else: the race detector has nothing to find in them, and takes long
		}
		out = append(out,
			docScene{name: fmt.Sprintf("the viewer on %s %q", v.file, string(v.keys)), edge: true, make: func(t *testing.T) model {
				m := send(t, cursorTo(t, docModel(t, 120, 30), v.file), press(tea.KeyF3))
				for _, k := range v.keys {
					m = send(t, m, key(k))
				}
				return m
			}},
			docScene{name: fmt.Sprintf("quick view of %s %q", v.file, string(v.keys)), quick: true, edge: true, make: func(t *testing.T) model {
				m := send(t, cursorTo(t, docModel(t, 120, 30), v.file), ctrlQ)
				if len(v.keys) > 0 {
					m = focus(t, m, v.keys...)
				}
				return m
			}})
	}
	diff := func(t *testing.T) model {
		m, _ := diffRepo(t, func([]string) string { return hebrewDiff })
		return cursorTo(t, send(t, m, tea.WindowSizeMsg{Width: 120, Height: 30}), "a.txt")
	}
	return append(out,
		docScene{name: "the viewer on a diff", make: func(t *testing.T) model { return send(t, send(t, diff(t), press(tea.KeyF3)), key('d')) }},
		docScene{name: "quick view of a diff", quick: true, make: func(t *testing.T) model { return focus(t, send(t, diff(t), ctrlQ), 'd') }},
	)
}

// docArea is where the text of sc's document is in w, a window's model: the columns x0 up
// to x1 and the first row.
func (sc docScene) area(w *model) (x0, x1, y0 int) {
	if sc.quick {
		boxW, _ := w.activePane().boxSize()
		return boxW + 2, boxW + 2 + w.panelTextWidth(), 1
	}
	st := w.styles.preview
	width, _ := previewArea(w)
	x0 = st.GetBorderLeftSize() + st.GetPaddingLeft()
	return x0, x0 + width, st.GetBorderTopSize() + st.GetPaddingTop()
}

// seenArea is the text area of sc's document in w as it is seen, row by row, with the
// fields of each row as the frame has them.
func (sc docScene) seenArea(t *testing.T, w model) (rows []string, fields [][]cellgrid.Field) {
	t.Helper()
	w.syncScreen()
	x0, x1, y0 := sc.area(&w)
	g := cellgrid.Parse(w.render(), w.width, w.height)
	_, boxH := w.activePane().boxSize()
	for y := y0; y < boxH-y0; y++ {
		fields = append(fields, slices.Clone(g.Fields(y)))
	}
	g.ToVisual(new(cellgrid.Bidi))
	for y := y0; y < boxH-y0; y++ {
		rows = append(rows, cellsText(g.Row(y)[x0:min(x1, g.Width())]))
	}
	return rows, fields
}

// marked are the texts of the fields in sc's document in w, in the frame's order.
func (sc docScene) marked(t *testing.T, w model) (texts []string) {
	t.Helper()
	w.syncScreen()
	_, _, y0 := sc.area(&w)
	boxW, boxH := w.activePane().boxSize()
	g := cellgrid.Parse(w.render(), w.width, w.height)
	for y := y0; y < boxH-y0; y++ {
		for _, f := range g.Fields(y) {
			if sc.quick == (f.X0 >= boxW) {
				texts = append(texts, cellsText(g.Row(y)[f.X0:f.X1]))
			}
		}
	}
	return texts
}

// scrolledTo is m with its viewer and its quick view scrolled to line to.
func scrolledTo(m model, to int) model {
	m.panel.scrollY = to
	if p, ok := top(m).(previewModal); ok {
		p.scrollY = to
		m.setModal(len(m.modals)-1, p)
	}
	return m
}

// Every document, in the viewer and in quick view, as it is made for a size and as it is
// shown at every other width before it is made again, at the top and scrolled to its end:
// every field of it is in the text area and ends where the area does at most (the border,
// the title, the position and the hint are outside every one), the marks of every row are
// whole, the frame without its marks is twin-fm's, a document that reads has fields, and
// the document itself holds no mark: it is the same in both programs.
func TestBidiDocFields(t *testing.T) {
	sizes := [][2]int{{120, 30}, {81, 24}, {47, 16}, {30, 9}, {20, 5}}
	step := 12
	if raceEnabled {
		sizes, step = sizes[:1], 69 // One goroutine's arithmetic: one size there, a few widths, and no click on a dialog's every cell
	}
	for _, sc := range docScenes() {
		t.Run(sc.name, func(t *testing.T) {
			m := sc.make(t)
			if (len(m.modals) > 0) == sc.quick || sc.quick != m.panelOn() {
				t.Fatalf("%d dialogs open, the panel on: %v", len(m.modals), m.panelOn())
			}
			if p, ok := top(m).(previewModal); ok {
				for _, l := range p.content {
					if sdsMark.MatchString(l) {
						t.Fatalf("the viewer's document holds a mark: %q", l)
					}
				}
			}
			if sdsMark.MatchString(m.panel.quick) {
				t.Fatalf("quick view's document holds a mark: %q", m.panel.quick)
			}
			// frame checks one frame of m and returns the window's model, the rows of the
			// document as they are seen and how many fields it has.
			frame := func(where string, m model) (model, []string, int) {
				t.Helper()
				w := inWindow(m)
				w.syncScreen()
				raw := w.render()
				wholeMarks(t, where, raw)
				if unmarked(raw) != m.render() {
					t.Fatalf("%s: the frame without its marks is not twin-fm's:\n%q\n%q", where, unmarked(raw), m.render())
				}
				x0, x1, _ := sc.area(&w)
				rows, fields := sc.seenArea(t, w)
				n := 0
				for y, fs := range fields {
					for _, f := range fs {
						if boxW, _ := w.activePane().boxSize(); sc.quick != (f.X0 >= boxW) {
							continue // The other box's: a pane's names
						}
						if n++; f.X0 < x0 || f.X1 > x1 {
							t.Fatalf("%s: the field %v of row %d is not in the text area, columns %d to %d: %q", where, f, y, x0, x1, rows[y])
						}
					}
				}
				return w, rows, n
			}
			for _, size := range sizes {
				m = send(t, m, tea.WindowSizeMsg{Width: size[0], Height: size[1]}) // A document made for its size is made again
				where := fmt.Sprintf("made for %d×%d", size[0], size[1])
				w, rows, n := frame(where, m)
				// A click on a dialog's every cell is costly, and the viewer is one target: one
				// size. (Not under the race detector: TestBidiFieldsAreOneHit has a few there.)
				if !raceEnabled && (sc.quick || !sc.edge && size == sizes[0]) {
					oneHit(t, sc.name+", "+where, w)
				}
				// Fields there are, where the document is as it was made: the viewer keeps a
				// listing made for another width, wrapped, and a wrapped name is not marked.
				if made := size == sizes[0] || sc.quick && size[0] >= 47; made && !sc.edge && (n == 0) != sc.plain {
					t.Errorf("%s: %d fields in the document:\n%s", where, n, strings.Join(rows, "\n"))
				}
				frame(where+", scrolled to the end", scrolledTo(m, 100000))
			}
			// Shown at other widths than it was made for: a line may be wider than its area.
			m = send(t, m, tea.WindowSizeMsg{Width: 120, Height: 30})
			for width := 12; width <= 150; width += step {
				m.resize(width, 24)
				for _, to := range []int{0, 100000} {
					frame(fmt.Sprintf("made for 120, %d wide, scrolled to %d", width, to), scrolledTo(m, to))
				}
			}
		})
	}
}

// What a reader sees: a Hebrew sentence flush right with its full stop at the left, the
// pieces of a wrapped paragraph all from the right, a line read from the left where it
// was, code and a diff from the left, and Markdown by its blocks.
func TestBidiDocsRead(t *testing.T) {
	scenes := map[string]docScene{}
	for _, sc := range docScenes() {
		scenes[sc.name] = sc
	}
	seen := func(t *testing.T, name string) (docScene, []string, int) {
		t.Helper()
		sc, ok := scenes[name]
		if !ok {
			t.Fatalf("no scene %q", name)
		}
		w := inWindow(send(t, sc.make(t), tea.WindowSizeMsg{Width: 120, Height: 60})) // Tall enough for a whole document
		rows, _ := sc.seenArea(t, w)
		x0, x1, _ := sc.area(&w)
		return sc, rows, x1 - x0
	}
	right := func(s string, width int) string { return padLeft(s, width) }
	left := func(s string, width int) string { return padRight(s, width) }
	has := func(t *testing.T, where string, rows []string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !slices.Contains(rows, want) {
				t.Errorf("%s: no row %q in\n%s", where, want, strings.Join(rows, "\n"))
			}
		}
	}
	for _, name := range []string{"the viewer on " + docText, "quick view of " + docText} {
		_, rows, width := seen(t, name)
		has(t, name, rows,
			right(reversed("שלום עולם."), width), // The full stop at the sentence's left end
			left("---", width),                   // No letter: as it was
			left("A line read from the left, with "+reversed("עברית")+" in it.", width),
			right(reversed("סוף."), width))
		// The long paragraph: every line it was wrapped into is flush right, and the Latin
		// word and the number are in their places among the Hebrew.
		pieces, text := 0, ""
		first := slices.IndexFunc(rows, func(r string) bool { return strings.Contains(r, reversed("שורה ארוכה מאוד")) })
		for _, r := range rows[max(first, 0):] {
			if strings.TrimSpace(r) == "" || strings.HasPrefix(r, "---") {
				break
			}
			if pieces++; strings.HasSuffix(r, " ") {
				t.Errorf("%s: a line of the wrapped paragraph is not flush right: %q", name, r)
			}
			text = strings.TrimSpace(r) + " " + text
		}
		// Read from the right, line after line: the words in the order they are written.
		if want := reversed(" פריטים, כדי שנראה שכל חלק נקרא מימין.") + "42" + reversed(" באמצע ועם ") + "word" + reversed("שורה ארוכה מאוד שצריכה להתפרס על פני כמה שורות בתצוגה, עם "); pieces < 2 || !sameWords(text, want) {
			t.Errorf("%s: the paragraph is seen in %d lines as %q, want %q", name, pieces, text, want)
		}
	}
	_, rows, _ := seen(t, "the viewer, no wrap")
	if !slices.ContainsFunc(rows, func(r string) bool {
		return strings.HasSuffix(r, reversed("שורה ארוכה מאוד שצריכה")) && !strings.Contains(r, reversed("מימין"))
	}) {
		t.Errorf("a line cut at the edge does not keep its start at the right:\n%s", strings.Join(rows, "\n"))
	}
	_, rows, width := seen(t, "the viewer on "+docMixed)
	has(t, "mixed", rows,
		left("Notes on "+reversed("שלום עולם")+" (hello world).", width),
		right(".3", width)) // The end of a paragraph read from the right, though it holds no Hebrew
	for _, name := range []string{"the viewer on " + docCode, "the viewer, raw code", "quick view of " + docCode} {
		_, rows, width := seen(t, name)
		has(t, name, rows,
			left("// 42 "+reversed("הערה בעברית, עם פסיק ומספר")+".", width),
			left("    println(name, path) /* "+reversed("הערה / עם לוכסן")+" */", width))
	}
	// The diff of a text: its lines are the file's paragraphs, flush right after the
	// diff's column, which stays at the left; its headers read from the left.
	for _, name := range []string{"the viewer on a diff", "quick view of a diff"} {
		_, rows, width := seen(t, name)
		has(t, name, rows,
			left("@@ -1,3 +1,3 @@ "+reversed("כותרת"), width),
			" "+right(reversed("שורה ראשונה."), width-1),
			"-"+right(".7 "+reversed("שורה ישנה, עם מספר"), width-1),
			"+"+right("."+reversed("ועוד")+" (with English) "+reversed("שורה חדשה"), width-1),
			left(" last line", width))
	}
	for _, name := range []string{"the viewer on " + docMark, "quick view of " + docMark} {
		_, rows, width := seen(t, name)
		has(t, name, rows,
			right(reversed("כותרת ראשית")+" #", width), // A heading: its sign at the right
			left("A paragraph read from the left, with "+reversed("עברית")+" inside.", width),
			right(reversed("פריט ראשון")+" -", width),   // A list: its marks at the right
			right(reversed("פריט מקונן")+" -  ", width), // Indented from the right
			right("English "+reversed("פריט שני עם")+" -", width),
			left("- third item", width),
			right(reversed("אחד")+" .1", width),
			right(reversed("ציטוט בעברית, עם פסיק.")+" |", width), // A quote: its bar at the right
			left("  // "+reversed("הערה בעברית"), width),          // A code block: from the left
			// Its brackets are a pair around the string, so the comment stays after them (N0).
			left("  fmt.Println(\""+reversed("שלום עולם")+"\") // "+reversed("סוף"), width))
		// The paragraph's lines are all flush right, the one that starts with a Latin word too.
		for i, r := range rows {
			if strings.Contains(r, reversed("זוהי פסקה")) {
				for _, piece := range rows[i : i+3] {
					if strings.HasSuffix(piece, " ") || strings.TrimSpace(piece) == "" {
						t.Errorf("%s: a line of the paragraph is not flush right: %q", name, piece)
					}
				}
			}
		}
		// The table: the bars of every row in the same columns, and a Hebrew cell at the
		// right of its column.
		var bars [][]int
		for _, r := range rows {
			if strings.Count(r, "|") == 2 {
				var at []int
				for x, c := range []rune(r) {
					if c == '|' {
						at = append(at, x)
					}
				}
				bars = append(bars, at)
				if strings.Contains(r, reversed("שם")) && !strings.Contains(r, reversed("שם")+" |") {
					t.Errorf("%s: the table's first cell is not at the right of its column: %q", name, r)
				}
			}
		}
		if len(bars) != 4 || !slices.EqualFunc(bars[1:], bars[:3], slices.Equal[[]int]) {
			t.Errorf("%s: the table's bars are at %v", name, bars)
		}
	}
	// A folder's tree and an archive's listing: the names alone, each as a pane shows it.
	for _, name := range []string{"the viewer on " + docZip, "quick view of " + docZip} {
		sc, rows, _ := seen(t, name)
		if want, got := []string{"תיקייה", "קובץ ראשון.txt", "תיקייה", "report דוח.pdf", "דוח 2024.pdf"}, sc.marked(t, inWindow(sc.make(t))); !slices.Equal(got, want) {
			t.Errorf("%s: the names are marked as %q, want %q\n%s", name, got, want, strings.Join(rows, "\n"))
		}
		if want := "  " + reversed("תיקייה") + "/" + "txt." + reversed("קובץ ראשון"); !slices.ContainsFunc(rows, func(r string) bool { return strings.HasSuffix(strings.TrimRight(r, " "), want) }) {
			t.Errorf("%s: no row that ends with %q in\n%s", name, want, strings.Join(rows, "\n"))
		}
	}
	for _, name := range []string{"the viewer on " + docFolder, "quick view of " + docFolder} {
		sc, rows, width := seen(t, name)
		if want, got := []string{"תת", "עמוק.txt", "פנימי.txt", "קובץ ראשון.txt"}, sc.marked(t, inWindow(sc.make(t))); !slices.Equal(got, want) {
			t.Errorf("%s: the names are marked as %q, want %q\n%s", name, got, want, strings.Join(rows, "\n"))
		}
		has(t, name, rows, left("├── "+reversed("תת")+"/", width), left("│   └── txt."+reversed("עמוק"), width), left("├── notes.txt", width), left("└── txt."+reversed("קובץ ראשון"), width))
	}
}

// sameWords reports whether a and b are the same words in the same order.
func sameWords(a, b string) bool { return slices.Equal(strings.Fields(a), strings.Fields(b)) }

// The paragraph rule: every line a paragraph is wrapped into has the paragraph's base,
// whatever the piece starts with, and the counting of a paragraph's lines is right: a
// paragraph wrapped by itself is its lines in the whole text's wrapping.
func TestBidiParagraphs(t *testing.T) {
	content := strings.Split(strings.TrimSuffix(hebrewText, "\n")+"\n"+mixedText+
		"עברית ואז word ועוד word ועוד word ועוד word עד שהשורה נשברת לפני מילה לטינית long-latin-word אחת\n"+
		"\x1b[1mמודגש\x1b[m ואחריו טקסט ארוך מספיק כדי להישבר לכמה שורות בתצוגה צרה מאוד\n"+
		"日本語のテキストと עברית ביחד, ארוך מספיק כדי להישבר\n"+
		"trailing spaces after Hebrew שלום      \n   \nlast", "\n")
	rtl := make([]bool, len(content))
	some := false
	for i, c := range content {
		rtl[i] = fromRight(c)
		some = some || rtl[i]
	}
	if !some || !rtl[0] || rtl[4] || rtl[5] {
		t.Fatalf("the paragraphs read from the right: %v", rtl)
	}
	for width := 1; width <= 90; width++ {
		lines := calculateWrappedLines(strings.Join(content, "\n"), width)
		var want []lineBase
		var apart []string
		for i, c := range content {
			for j, piece := range calculateWrappedLines(c, width) {
				apart = append(apart, piece)
				base := baseLTR
				if rtl[i] {
					base = baseRTL
				}
				if j > 0 {
					base |= basePiece // Not its paragraph's first line
				}
				want = append(want, base)
			}
		}
		if len(apart) != len(lines) {
			t.Fatalf("%d wide: %d lines, and %d of the paragraphs wrapped one by one", width, len(lines), len(apart))
		}
		for i := range lines {
			if strings.TrimRight(lines[i], " ") != strings.TrimRight(apart[i], " ") {
				t.Fatalf("%d wide: line %d is %q, and %q of its paragraph wrapped by itself", width, i, lines[i], apart[i])
			}
		}
		if got := textBases(content, lines, width, true); !slices.Equal(got, want) {
			t.Fatalf("%d wide: the bases are %v, want %v", width, got, want)
		}
		// Not wrapped: a line a paragraph, cut.
		cut := make([]string, len(content))
		for i, c := range content {
			cut[i] = cutLine(c, width)
		}
		for i, b := range textBases(content, cut, width, false) {
			if (b == baseRTL) != rtl[i] {
				t.Fatalf("%d wide, cut: line %d has base %d", width, i, b)
			}
		}
	}
	// A piece that starts with a Latin word is read from the right all the same.
	lines := calculateWrappedLines(strings.Join(content, "\n"), 40)
	bases := textBases(content, lines, 40, true)
	latin := 0
	for i, l := range lines {
		if rtl, first := lineDirection(l); bases[i]&baseMask == baseRTL && (!rtl || !first) {
			latin++
		}
	}
	if latin == 0 {
		t.Errorf("no line of a paragraph read from the right starts with a Latin word: the test tries nothing\n%q", lines)
	}
	// Lines that are not the paragraphs' (the counts do not add up): each by itself.
	if got := textBases(content, lines[1:], 40, true); len(got) != len(lines)-1 || got[0] != baseRTL || slices.Contains(got, baseCells) {
		t.Errorf("the bases of other lines are %v", got)
	}
	if got := textBases([]string{"plain", "text"}, []string{"plain", "text"}, 40, true); got != nil {
		t.Errorf("a text read from the left has the bases %v", got)
	}
}

// A document's line as it is marked: by its base and its reading.
func TestBidiDocLine(t *testing.T) {
	r := func(s string) string { return sdsRTL + s + sdsEnd }
	l := func(s string) string { return sdsLTR + s + sdsEnd }
	text := func(bases ...lineBase) docLayout { return docLayout{reads: readText, bases: bases} }
	table := baseCells | 24<<baseShift
	for _, tc := range []struct {
		name  string
		d     docLayout
		line  string
		width int
		want  string
	}{
		{"from the right, padded to the area", text(baseRTL), "שלום עולם.", 14, r("שלום עולם.    ")},
		{"from the right, a full line", text(baseRTL), "שלום עולם.", 10, r("שלום עולם.")},
		{"from the right, padded already", text(baseRTL), "שלום      ", 10, r("שלום      ")},
		{"from the right, no Hebrew in the piece", text(baseRTL), "word 42", 10, r("word 42   ")},
		{"from the right, a mark at its start", text(baseRTL), "\u05b8שלום", 8, "\u05b8" + r("שלום    ")},
		{"from the right, styled", text(baseRTL), "\x1b[1mשלום\x1b[m", 6, r("\x1b[1mשלום\x1b[m  ")},
		{"from the left, with Hebrew", text(baseLTR), "see שלום, ok", 20, l("see שלום, ok")},
		{"from the left, no base at all", text(), "see שלום, ok", 20, l("see שלום, ok")},
		{"from the left, none", text(baseLTR), "plain text", 20, "plain text"},
		{"empty", text(baseRTL), "", 20, ""},
		{"code", docLayout{reads: readCode}, "x := \"שלום\" // סוף", 30, l("x := \"שלום\" // סוף")},
		{"code, styled", docLayout{reads: readCode}, "\x1b[31m// שלום\x1b[m", 30, l("\x1b[31m// שלום\x1b[m")},
		{"a diff's added line", docLayout{reads: readDiff}, "+שלום abc", 30, "+" + l("שלום abc")},
		{"a diff's removed line, styled", docLayout{reads: readDiff}, "\x1b[31m-שלום\x1b[m", 30, "\x1b[31m-" + l("שלום\x1b[m")},
		{"a diff's context", docLayout{reads: readDiff}, " שלום", 30, " " + l("שלום")},
		{"a diff's header", docLayout{reads: readDiff}, "diff --git a/שלום b/שלום", 30, l("diff --git a/שלום b/שלום")},
		{"a diff's column alone", docLayout{reads: readDiff}, "+", 30, "+"},
		{"a text's diff: an added line", docLayout{reads: readDiffText, bases: []lineBase{baseRTL}}, "+שלום.", 10, "+" + r("שלום.    ")},
		{"a text's diff: a removed line, styled", docLayout{reads: readDiffText, bases: []lineBase{baseRTL}}, "\x1b[31m-שלום\x1b[m", 10, "\x1b[31m-" + r("שלום\x1b[m     ")},
		{"a text's diff: a line read from the left", docLayout{reads: readDiffText, bases: []lineBase{baseLTR}}, " see שלום", 20, " " + l("see שלום")},
		{"a text's diff: the rest of a wrapped line", docLayout{reads: readDiffText, bases: []lineBase{baseRTL | basePiece}}, "- המשך", 10, r("- המשך    ")},
		{"a text's diff: a header that names Hebrew", docLayout{reads: readDiffText, bases: []lineBase{baseRTL}}, "@@ -1 +1 @@ כותרת", 30, l("@@ -1 +1 @@ כותרת")},
		{"a text's diff: no Hebrew", docLayout{reads: readDiffText}, "+plain", 30, "+plain"},
		{"a table's row", docLayout{reads: readMarkdown, bases: []lineBase{table}}, " שם     | ערך   | Name", 40,
			r(" שם     ") + "|" + r(" ערך   ") + "| Name"},
		{"a table's row, the last cell Hebrew, padded", docLayout{reads: readMarkdown, bases: []lineBase{table}}, " a      | b     | שם" + strings.Repeat(" ", 21), 40,
			" a      | b     |" + r(" שם    ") + strings.Repeat(" ", 17)},
		{"a table's row, not padded", docLayout{reads: readMarkdown, bases: []lineBase{table}}, " a      | b     | שם", 40,
			" a      | b     |" + r(" שם    ")},
		{"a table's row in a narrow area", docLayout{reads: readMarkdown, bases: []lineBase{table}}, " a      | b     | שם", 20,
			" a      | b     |" + r(" שם")},
		{"a table's row, a cell read from the left", docLayout{reads: readMarkdown, bases: []lineBase{table}}, " see שם | x", 40, l(" see שם ") + "| x"},
		{"a table's rule", docLayout{reads: readMarkdown, bases: []lineBase{baseAsIs}}, "---|---", 40, "---|---"},
		{"hex", docLayout{reads: readNothing}, "0000: d7a9  ש", 40, "0000: d7a9  ש"},
		{"a note in a document's place", docLayout{}, "No preview: שלום", 40, "No preview: שלום"},
	} {
		if got := tc.d.line(bidiOn, 0, tc.line, nil, true, tc.width); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
		if got := tc.d.line(bidiOff, 0, tc.line, nil, true, tc.width); got != tc.line {
			t.Errorf("%s: with the marks off, %q", tc.name, got)
		}
	}
	// Flush right: the first letter of a line read from the right is in the area's last
	// column, in the viewer's box and in the panel's, and its full stop at the text's left.
	for _, box := range []struct{ before, after string }{{"║  ", "  ║"}, {"│ ", " │"}} {
		const width = 20
		for _, line := range []string{"שלום עולם.", cutLine(strings.Repeat("שלום עולם ", 9), width), "אב English 12."} {
			marked := text(baseRTL).line(bidiOn, 0, line, nil, true, width)
			row := box.before + padRight(marked, width) + box.after
			if unmarked(row) != box.before+padRight(line, width)+box.after {
				t.Errorf("%q is not the row with its marks: %q", row, line)
			}
			g := cellgrid.Parse(row, 40, 1)
			first := g.Row(0)[ansi.StringWidth(box.before)].Text // In the frame: the line's first letter
			g.ToVisual(new(cellgrid.Bidi))
			last := ansi.StringWidth(box.before) + width - 1
			if got := g.Row(0)[last].Text; got != first || cellsText(g.Row(0)[:ansi.StringWidth(box.before)]) != box.before || !strings.HasSuffix(strings.TrimRight(cellsText(g.Row(0)), " "), box.after) {
				t.Errorf("%q is seen as %q: %q in the area's last column, want %q", row, cellsText(g.Row(0)), got, first)
			}
		}
	}
	// SGR sequences are no text: the "m" that ends one is no letter.
	for _, tc := range []struct {
		in         string
		rtl, first bool
	}{
		{"\x1b[1mשלום\x1b[m", true, true},
		{"\x1b[38;2;1;2;3m\x1b[1m \x1b[mשלום", true, true},
		{"\x1b[1mabc\x1b[m שלום", true, false},
		{"\x1b[1mabc\x1b[m", false, false},
		{"שלום", true, true},
		{"", false, false},
		{"\x1b", false, false},
		{"\x1b[", false, false},
	} {
		if rtl, first := lineDirection(tc.in); rtl != tc.rtl || first != tc.first {
			t.Errorf("lineDirection(%q) = %v, %v", tc.in, rtl, first)
		}
	}
}

// Rendered Markdown, read off Twin's layout of it: a paragraph, a list's item and a quote
// by their first letter, a code block from the left, a table cell by cell.
func TestBidiMarkdownBases(t *testing.T) {
	lines, err := renderMarkdownFunc(context.Background(), slotViewer, markdownJob{Width: 50, Text: hebrewMarkdown +
		"\n- [x] משימה שבוצעה\n- [ ] task\n\n> ציטוט ראשון\n>\n> second paragraph of the quote\n\n1. פריט ארוך מאוד מאוד שנשבר לשורה שנייה, שמתחילה word במילה לטינית\n"})
	if err != nil {
		t.Fatal(err)
	}
	bases := markdownBases(lines)
	kind := func(want string) lineBase {
		t.Helper()
		for i, l := range lines {
			if strings.Contains(ansi.Strip(l), want) {
				return bases[i] & baseMask
			}
		}
		t.Fatalf("no line with %q in\n%s", want, strings.Join(lines, "\n"))
		return 0
	}
	for want, base := range map[string]lineBase{
		"# כותרת ראשית":      baseRTL,
		"זוהי פסקה":          baseRTL,
		"וסוגריים":           baseRTL, // The paragraph's second line
		"A paragraph read":   baseLTR,
		"- פריט ראשון":       baseRTL,
		"  - פריט מקונן":     baseRTL,
		"- third item":       baseLTR,
		"1. אחד":             baseRTL,
		"| ציטוט בעברית":     baseRTL,
		" שם ":               baseCells,
		"---|---":            baseAsIs,
		" אלף ":              baseCells,
		"  // הערה בעברית":   baseLTR, // A code block
		"fmt.Println":        baseLTR,
		"[x] משימה":          baseRTL, // The box of a task is no letter of its text
		"| ציטוט ראשון":      baseRTL,
		"| second paragraph": baseLTR, // After the quote's empty line
		"1. פריט ארוך":       baseRTL,
		"word במילה":         baseRTL, // The line its item was wrapped into
		"[ ] task":           baseLTR,
	} {
		if got := kind(want); got != base {
			t.Errorf("the line with %q has base %d, want %d", want, got, base)
		}
	}
	if got := markdownBases([]string{"plain", "", "- item", "  more"}); got != nil {
		t.Errorf("Markdown read from the left has the bases %v", got)
	}
	// A table's width is its rule's: the last cell ends there.
	for i, l := range lines {
		if strings.Contains(l, " אלף ") && int(bases[i]>>baseShift) != ansi.StringWidth(lines[i+1-1]) && int(bases[i]>>baseShift) < 20 {
			t.Errorf("the table is %d cells wide", bases[i]>>baseShift)
		}
	}
}

// Where the names are: what the previewers say, and what is left of it when a line is
// not the document's any more.
func TestBidiDocNames(t *testing.T) {
	r := func(s string) string { return sdsRTL + s + sdsEnd }
	st := newStyles(themes["twin"].dark, false)
	// The tree: the name alone, without the folder's slash or the link's sign, and a
	// link's target as a path; in a style and without one; cut to fit.
	for _, tc := range []struct {
		f     file
		width int
		want  string
	}{
		{file{Name: "שלום.txt"}, 0, r("שלום.txt")},
		{file{Name: "תיקייה", IsDir: true}, 0, r("תיקייה") + "/"},
		{file{Name: "קישור", IsSymlink: true, LinkTarget: "../יעד/קובץ.txt"}, 0, r("קישור") + " → ../" + r("יעד") + "/" + r("קובץ.txt")},
		{file{Name: "קישור", IsSymlink: true}, 0, r("קישור") + "@"},
		{file{Name: "ב.txt", Shown: "תיקייה/ב.txt"}, 0, r("תיקייה") + "/" + r("ב.txt")},
		{file{Name: "קובץ עם שם ארוך מאוד.txt"}, 16, ""}, // Cut to fit
		{file{Name: "plain.txt"}, 0, "plain.txt"},
	} {
		for _, styles := range []*styles{nil, &st} {
			for _, icons := range []bool{false, true} {
				req := previewRequest{width: tc.width, styles: styles}
				req.opts.icons = icons
				text, at := treeName(tc.f, req, 4)
				line := "├── " + text
				names := at.names(0, len("├── "))
				got := ansi.Strip(strings.NewReplacer(sdsRTL, "<", sdsEnd, ">").Replace(bidiOn.namesIn(line, line, names)))
				want := strings.NewReplacer(sdsRTL, "<", sdsEnd, ">").Replace(tc.want)
				if icons {
					want = iconOf(tc.f) + " " + want
				}
				switch {
				case tc.want == "": // What is left of the name is the text, whole
					if !strings.Contains(got, "…") || !strings.HasSuffix(got, ".txt>") || strings.Count(got, "<") != 1 || strings.Contains(got[:strings.Index(got, "<")], "ק") {
						t.Errorf("the tree's cut %q is marked as %q", tc.f.shownName(), got)
					}
				case got != "├── "+want:
					t.Errorf("the tree's %q (styled: %v) is marked as %q, want %q", tc.f.shownName(), styles != nil, got, "├── "+want)
				}
				if bidiOn.namesIn(line+"   ", line, names) != bidiOn.namesIn(line, line, names)+"   " {
					t.Errorf("the tree's %q is not marked the same with padding after it", tc.f.shownName())
				}
			}
		}
	}
	// An archive's row: the member's name as a path, a link's target, and one text when cut.
	for _, tc := range []struct {
		e     archiveEntry
		width int
		want  string
	}{
		{archiveEntry{name: "תיקייה/קובץ.txt", mode: 0o644}, 0, r("תיקייה") + "/" + r("קובץ.txt")},
		{archiveEntry{name: "קישור", link: "יעד/קובץ", mode: 0o777 | 1<<27}, 0, r("קישור") + " -> " + r("יעד") + "/" + r("קובץ")},
		{archiveEntry{name: "שם", link: "מקור", hard: true, mode: 0o644}, 0, r("שם") + " link to " + r("מקור")},
		{archiveEntry{name: "תיקייה ארוכה מאוד/קובץ עם שם ארוך.txt", mode: 0o644}, 50, ""},
	} {
		for _, styles := range []*styles{nil, &st} {
			row, names := tc.e.row(styles, archiveColumnsFor(tc.width), tc.width)
			got := ansi.Strip(strings.NewReplacer(sdsRTL, "<", sdsEnd, ">").Replace(bidiOn.namesIn(row, row, names)))
			want := strings.NewReplacer(sdsRTL, "<", sdsEnd, ">").Replace(tc.want)
			switch {
			case tc.want == "": // Cut: every mark around Hebrew, none around the "…" alone
				if !strings.Contains(got, "…") || !strings.Contains(got, "  <") || !strings.HasSuffix(got, ".txt>") || ansi.Strip(row) != strings.NewReplacer("<", "", ">", "").Replace(got) {
					t.Errorf("the cut row %q is marked as %q", ansi.Strip(row), got)
				}
			case !strings.HasSuffix(got, "  "+want):
				t.Errorf("the archive's %q (styled: %v) is marked as %q, want %q at its end", tc.e.name, styles != nil, got, want)
			}
		}
	}
	// A place counts only while the line is the document's up to it.
	line := "├── שלום.txt"
	names := []docName{nameAt(0, len("├── "), "שלום.txt", false)}
	for _, other := range []string{"├── שלו", "└── שלום.txt", "", "├── שלום.tx", "x├── שלום.txt"} {
		if got := bidiOn.namesIn(other, line, names); got != other {
			t.Errorf("a line that is not the document's, %q, is marked: %q", other, got)
		}
	}
	if got := bidiOn.namesIn(line+" ", line, []docName{{from: 3, to: 2}, {from: -1, to: 4}, {from: 0, to: 99}}); got != line+" " {
		t.Errorf("places that are none mark %q", got)
	}
	// What the runner keeps of them: not a line sgrLines changed, nor one a cut took.
	doc := previewDoc{lines: []string{"a", "├── שלום", "├── \x1b[2Jשלום"}, names: []docName{nameAt(1, 10, "שלום", false), nameAt(2, 10, "\x1b[2Jש", false)}}
	made := doc.lines
	doc.lines = sgrLines(made)
	if got := keptNames(doc.names, made, doc.lines); !slices.Equal(got, doc.names[:1]) {
		t.Errorf("after sgrLines the names are %v", got)
	}
	old := previewDocMax
	previewDocMax = 12
	t.Cleanup(func() { previewDocMax = old })
	if got := capDoc(previewDoc{lines: []string{"0123456789", "שלום", "x"}, names: []docName{nameAt(0, 0, "0", false), nameAt(1, 0, "שלום", false), nameAt(2, 0, "x", false)}}); len(got.names) != 1 || len(got.lines) != 2 {
		t.Errorf("a document cut after its first line has %d lines and the names %v", len(got.lines), got.names)
	}
	if got := shiftNames(names, 2); got[0].line != 2 || names[0].line != 0 {
		t.Errorf("shifted names %v, and the ones they were made of %v", got, names)
	}
}

// A diff is read as what it is of: source code from the left, any other file as a text.
// And every kind of document has its reading, or none.
func TestBidiDiffReading(t *testing.T) {
	for kind, want := range map[previewKind]docReading{
		textKind: readText, pdfKind: readText, mediaKind: readText, brokenLinkKind: readText, syntaxKind: readCode, diffKind: readDiff,
		markdownKind: readMarkdown, folderKind: readNames, archiveKind: readNames, hexKind: readNothing, binaryKind: readNothing,
		emptyKind: readNothing, imageKind: readNothing, "": readNothing,
	} {
		if got := (previewDoc{kind: kind}).reading(); got != want {
			t.Errorf("a document of kind %q reads as %d, want %d", kind, got, want)
		}
	}
	if got := (previewDoc{kind: textKind, reads: readCode}).reading(); got != readCode {
		t.Errorf("a document its previewer said is code reads as %d", got)
	}
	for kind := range previewers {
		if got := (previewDoc{kind: kind}).reading(); got == readByKind {
			t.Errorf("a document of kind %q has no reading", kind)
		}
	}
	// A source file reads as code at every stage, highlighted or not; a Markdown file's
	// source as text, and rendered as Markdown.
	for name, want := range map[string]docReading{docCode: readCode, docJSON: readCode, docText: readText, docMixed: readText, docMark: readMarkdown, docZip: readNames, docFolder: readNames} {
		p := top(send(t, cursorTo(t, docModel(t, 120, 30), name), press(tea.KeyF3))).(previewModal)
		if p.layout.reads != want {
			t.Errorf("the viewer on %s reads it as %d, want %d", name, p.layout.reads, want)
		}
	}
	for name, want := range map[string]docReading{docCode: readCode, docMark: readText} {
		m := send(t, cursorTo(t, docModel(t, 120, 30), name), press(tea.KeyF3))
		if p := top(send(t, m, key('r'))).(previewModal); p.layout.reads != want || p.kind != textKind {
			t.Errorf("the viewer on %s, raw, reads a document of kind %q as %d, want %d", name, p.kind, p.layout.reads, want)
		}
	}

	m, _ := diffRepo(t, func([]string) string { return hebrewDiff })
	f, _ := cursorTo(t, m, "a.txt").leftPane.cursorFile()
	spec, why := diffSpecFor(&m.leftPane, f)
	if why != "" {
		t.Fatal(why)
	}
	for name, want := range map[string]docReading{"a.txt": readDiffText, "notes": readDiffText, "README.md": readDiffText, "main.go": readDiff, "DATA.JSON": readDiff} {
		req := previewRequest{ctx: context.Background(), source: localFS{}, file: file{Name: name}}
		req.opts.diff = spec
		stage, err := diffPreviewer{}.preview(req)
		if err != nil {
			t.Fatal(err)
		}
		if got := stage.doc.reading(); got != want || stage.doc.kind != diffKind {
			t.Errorf("the diff of %s reads as %d, want %d", name, got, want)
		}
	}
}

// splitText is a text with spacing marks after blanks: a Lip Gloss box takes each for a
// cell more than the widths do, and wraps a line of it that fills its area.
const splitText = "שלום \u093eעולם ועוד \u093eמילים \u093eבשורה \u093eאחת \u093eארוכה מספיק כדי להיחתך\nabc \u093edef שלום \u093exyz and more words here\nשורה רגילה\n"

// A box wraps a row it measures wider than itself, whatever Twin laid out: the start of a
// marked text then stays on one row and its end goes to the next, and a field open at a
// row's end runs over the box's border into what is drawn beside it. No frame has such a
// row (bidiMarks.whole): the rows a box wrapped are drawn without marks, and the frame is
// twin-fm's. In quick view with the active pane beside it, in the viewer, in the panes'
// own rows, and for a document made for one width and shown at a narrower one.
func TestBidiBoxWrapsARow(t *testing.T) {
	// check is one frame of m, twin-fm's model: its marks whole on every row, no field
	// over the line between the two boxes, and without its marks twin-fm's frame.
	check := func(t *testing.T, where string, m model, keepsRight bool) (fields int) {
		t.Helper()
		fm := m.render()
		w := inWindow(m)
		w.syncScreen()
		raw := w.render()
		wholeMarks(t, where, raw)
		g, plain := cellgrid.Parse(raw, w.width, w.height), cellgrid.Parse(fm, w.width, w.height)
		if unmarked(raw) != fm || !g.Equal(plain) || g.Skipped != 0 {
			t.Fatalf("%s: the frame without its marks is not twin-fm's (%d things left out):\n%q\n%q", where, g.Skipped, unmarked(raw), fm)
		}
		leftW, boxH := w.leftPane.boxSize()
		for y := range min(boxH, g.Height()) { // The boxes' rows: the bars under them are the screen's width
			inRight := false
			for _, f := range g.Fields(y) {
				if fields++; f.X0 < leftW && f.X1 > leftW {
					t.Fatalf("%s: the field %v of row %d runs over the line between the boxes, at column %d: %q", where, f, y, leftW, cellsText(g.Row(y)))
				}
				inRight = inRight || f.X0 >= leftW
			}
			// A row a box wrapped loses its marks in that box alone: beside quick view the
			// active pane, in Brief mode, keeps the fields of its names on every row.
			if rtl, _ := direction(cellsText(g.Row(y)[min(leftW, g.Width()):])); keepsRight && rtl && !inRight && y > 0 && y < boxH-1 {
				t.Fatalf("%s: row %d of the pane beside the panel has lost its fields: %q", where, y, cellsText(g.Row(y)))
			}
		}
		// As it is seen: nothing of one box is drawn in the other.
		seen := cellgrid.Parse(raw, w.width, w.height)
		seen.ToVisual(&cellgrid.Bidi{Moved: func(y, from, to int) {
			if y < boxH && (from < leftW) != (to < leftW) {
				t.Fatalf("%s: the cell of column %d of row %d is drawn at column %d, in the other box: %q", where, from, y, to, cellsText(g.Row(y)))
			}
		}})
		return fields
	}
	step := 1
	if raceEnabled {
		step = 27 // One goroutine's arithmetic
	}
	// The document: quick view in the left box with the active pane, in Brief mode, beside
	// it (where a click is live), and the viewer; wrapped and cut at the edge.
	split := func(t *testing.T, quick bool, keys ...rune) model {
		s := docFS(t)
		s.files[hebrewDir+"/פיצול.txt"] = splitText
		m := goldenModel(t, 120, 16, s, hebrewDir, hebrewDir)
		if !quick {
			m = send(t, cursorTo(t, m, "פיצול.txt"), press(tea.KeyF3))
			for _, k := range keys {
				m = send(t, m, key(k))
			}
			return m
		}
		m = send(t, send(t, m, press(tea.KeyTab)), alt('t')) // The right pane, active, in Brief mode
		for i, f := range m.rightPane.files {
			if f.Name == "פיצול.txt" {
				m.rightPane.cursor = i
			}
		}
		m = send(t, m, ctrlQ)
		if len(keys) > 0 {
			m = send(t, m, press(tea.KeyTab))
			for _, k := range keys {
				m = send(t, m, key(k))
			}
		}
		if m.leftPane.active || !m.panelOn() || m.panel.file.Name != "פיצול.txt" {
			t.Fatalf("quick view is not of the file, in the left box: %+v", m.panel.key)
		}
		return m
	}
	for name, m := range map[string]model{
		"quick view": split(t, true), "quick view, lines cut": split(t, true, 'w'),
		"the viewer": split(t, false), "the viewer, lines cut": split(t, false, 'w'),
	} {
		fields := 0
		for width := 30; width <= 140; width += step {
			m.resize(width, 16)
			fields += check(t, fmt.Sprintf("%s, %d wide", name, width), m, m.panelOn() && width >= 60)
		}
		if fields == 0 {
			t.Errorf("%s: no field at any width", name)
		}
	}
	// A document made for one width and shown at a narrower one, not asked for again:
	// Markdown with a table, made for a window 120 wide.
	for name, m := range map[string]model{
		"the viewer on Markdown made for 120": send(t, cursorTo(t, docModel(t, 120, 30), docMark), press(tea.KeyF3)),
		"quick view of Markdown made for 120": send(t, cursorTo(t, docModel(t, 120, 30), docMark), ctrlQ),
	} {
		for width := 119; width >= 20; width -= step {
			m.resize(width, 30)
			for _, to := range []int{0, 12, 100000} {
				check(t, fmt.Sprintf("%s, %d wide, scrolled to %d", name, width, to), scrolledTo(m, to), false)
			}
		}
	}
	// The panes' own rows, the panel's and the viewer's with names a box wraps a row for.
	for name, make := range splitScenes() {
		m := make(t, splitModel(t, 120, 16))
		for width := 8; width <= 200; width += 3 * step {
			m.resize(width, 16)
			check(t, fmt.Sprintf("names a box wraps a row for, %s, %d wide", name, width), m, false)
		}
	}
}

// The lines of a paragraph are counted off the one wrapping (wrapCounts): for documents of
// every shape, at every width, the count of each paragraph is right, and there is always
// one. (That the lines hold the paragraph's own characters is what the count is read
// from; here it is held to the lines as the wrapping made them.)
func TestBidiWrapCounts(t *testing.T) {
	words := []string{"שלום", "עולם", "a", "word", "日本語", "😀", "x\u0301", "\u05b8ש", "12345", "-", "/", "…", strings.Repeat("ש", 25), strings.Repeat("y", 31), "ש\u200d", "\u0890",
		"\x1b[31mשלום\x1b[m", "\x1b[1mbold\x1b[m", "a-b", "\u00a0", " \u093e"}
	rnd := rand.New(rand.NewPCG(5, 7))
	squeeze := func(s string) string {
		return strings.Join(strings.Fields(strings.ReplaceAll(ansi.Strip(s), "\u00a0", "~")), "")
	}
	docs := 4000
	if raceEnabled {
		docs = 400
	}
	for range docs {
		var content []string
		for range 1 + rnd.IntN(8) {
			var b strings.Builder
			for range rnd.IntN(14) {
				b.WriteString(words[rnd.IntN(len(words))])
				b.WriteString(strings.Repeat(" ", rnd.IntN(4)))
			}
			if rnd.IntN(6) == 0 {
				b.Reset()
				b.WriteString(strings.Repeat(" ", rnd.IntN(60)))
			}
			content = append(content, b.String())
		}
		width := 1 + rnd.IntN(40)
		lines := calculateWrappedLines(strings.Join(content, "\n"), width)
		counts := wrapCounts(content, lines, width)
		if counts == nil {
			t.Fatalf("no counts for %+q at %d, in %d lines: %+q", content, width, len(lines), lines)
		}
		at := 0
		for i, n := range counts {
			if n < 1 || at+n > len(lines) {
				t.Fatalf("at %d the paragraph %d of %+q is given %d lines of %d", width, i, content, n, len(lines))
			}
			if got, want := squeeze(strings.Join(lines[at:at+n], "")), squeeze(content[i]); got != want {
				t.Fatalf("at %d the paragraph %d of %+q is given the lines %+q", width, i, content, lines[at:at+n])
			}
			// The paragraph wrapped by itself is as many lines.
			if own := len(calculateWrappedLines(content[i], width)); own != n {
				t.Fatalf("at %d the paragraph %d of %+q is given %d lines, and is %d by itself", width, i, content, n, own)
			}
			at += n
		}
		if at != len(lines) {
			t.Fatalf("at %d the counts of %+q come to %d of %d lines", width, content, at, len(lines))
		}
	}
	// Lines that are not the paragraphs': no counts, and so each line by itself.
	for _, tc := range []struct{ content, lines []string }{
		{[]string{"שלום עולם"}, []string{"שלום", "עולם", "ועוד"}},
		{[]string{"שלום עולם", "x"}, []string{"שלום עולם"}},
		{[]string{"שלום"}, []string{"שלוםx"}},
		{[]string{"", "שלום"}, []string{"שלום", ""}},
		{[]string{"a"}, nil},
	} {
		if got := wrapCounts(tc.content, tc.lines, 20); got != nil {
			t.Errorf("wrapCounts(%q, %q) = %v", tc.content, tc.lines, got)
		}
	}
	if got := wrapCounts(nil, nil, 20); got == nil || len(got) != 0 {
		t.Errorf("no paragraphs in no lines: %v", got)
	}
}
