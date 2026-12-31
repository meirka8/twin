package host

import (
	"archive/zip"
	"bytes"
	"fmt"
	"image"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/go-gui-org/go-gui/gui"

	"github.com/meirka8/twin/internal/cellgrid"
	"github.com/meirka8/twin/internal/twin"
)

// The marks of a text read as one, as Twin writes them in a window's frame (twin's
// bidi.go): from the right, from the left, and its end.
const (
	rtlMark = "\x1b[2]"
	ltrMark = "\x1b[1]"
	endMark = "\x1b[0]"
)

// columns are the columns the clusters recorded were drawn at, by row: the text of each
// row as it is seen, a space for a cell with nothing drawn.
func (c *recorder) columns(m metrics, cols, rows int) []string {
	cells := make([][]string, rows)
	for y := range cells {
		cells[y] = slices.Repeat([]string{" "}, cols)
	}
	for _, t := range c.texts {
		x, y := int(t.x*m.scale+0.5)/m.cellW, int(t.y*m.scale+0.5)/m.cellH
		if y >= 0 && y < rows && x >= 0 && x < cols {
			cells[y][x] = t.text
		}
	}
	out := make([]string, rows)
	for y := range cells {
		out[y] = strings.TrimRight(strings.Join(cells[y], ""), " ")
	}
	return out
}

// A frame whose look asks for it is drawn with its right-to-left text in the order it is
// seen in: a marked name turned round as one text, digits and extension included, the
// words of unmarked text each in its place, everything else where it was, and every cell
// with its own style, so a cursor's block stays on its letter. A frame with no look, or
// with a look that does not ask, is drawn as it is written.
func TestRightToLeftIsDrawnInVisualOrder(t *testing.T) {
	const (
		line1 = " " + rtlMark + "דוח 2024.pdf" + endMark + "   1.5K │ " + ltrMark + "report דוח.pdf" + endMark + " 12K"
		line2 = " אב גד/הו  זח │ plain.txt"
		line3 = " " + rtlMark + "א\x1b[7mב\x1b[27mג" + endMark + " \x1b[41m" + rtlMark + "日本 אב" + endMark + "\x1b[m"
	)
	text := line1 + "\n" + line2 + "\n" + line3
	logical := []string{" דוח 2024.pdf   1.5K   report דוח.pdf 12K", " אב גד/הו  זח   plain.txt", " אבג 日 本  אב"}
	visual := []string{" pdf.2024 חוד   1.5K   report חוד.pdf 12K", " דג בא/וה  חז   plain.txt", " גבא בא 日 本"}
	fg, bg := twin.LookColor{R: 200, G: 200, B: 200}, twin.LookColor{R: 20, G: 20, B: 30}
	for _, scale := range []float32{1, 1.5} {
		m := newMetrics(nil, scale)
		for _, tc := range []struct {
			name string
			look *twin.Look
			want []string
		}{
			{"a look that asks", &twin.Look{FG: fg, BG: bg, Bidi: true}, visual},
			{"a look that does not", &twin.Look{FG: fg, BG: bg}, logical},
			{"no look", nil, logical},
		} {
			rec, r := drawFrame(m, nil, twin.Frame{Seq: 1, Text: text, W: 44, H: 3, Look: tc.look})
			if got := rec.columns(m, 44, 3); !slices.Equal(got, tc.want) {
				t.Errorf("scale %v, %s: drawn as\n%q, want\n%q", scale, tc.name, got, tc.want)
			}
			if r.skipped != 0 || len(r.grid.Fields(0)) != 2 || len(r.grid.Fields(1)) != 0 || r.grid.Visual() != (tc.look != nil && tc.look.Bidi) {
				t.Errorf("scale %v, %s: %d things left out, the fields %v, in visual order: %v", scale, tc.name, r.skipped, r.grid.Fields(0), r.grid.Visual())
			}
			// The cursor's block: one cell of the window's text colour, under ב, which is the
			// middle letter either way; and the red run, which is on the same cells.
			row := 2 * m.cellH
			var blocks []devRect
			for _, d := range rec.deviceRects(t, scale) {
				if d.y0 == row && d.y1 == row+m.cellH {
					blocks = append(blocks, d)
				}
			}
			want := []devRect{{2 * m.cellW, row, 3 * m.cellW, row + m.cellH}, {5 * m.cellW, row, 12 * m.cellW, row + m.cellH}}
			slices.SortFunc(blocks, func(a, b devRect) int { return a.x0 - b.x0 })
			if !slices.Equal(blocks, want) {
				t.Errorf("scale %v, %s: the backgrounds of the third row are %v, want %v", scale, tc.name, blocks, want)
			}
		}
	}
	// Parsed once, reordered once: the same frame again is not looked at.
	r := &renderer{}
	r.setMetrics(newMetrics(nil, 1))
	f := twin.Frame{Seq: 7, Text: text, W: 44, H: 3, Look: &twin.Look{FG: fg, BG: bg, Bidi: true}}
	r.setFrame(f)
	r.setFrame(f)
	rec := &recorder{}
	r.draw(rec)
	if got := rec.columns(r.m, 44, 3); r.parses != 1 || !slices.Equal(got, visual) {
		t.Errorf("set twice: parsed %d times, drawn as %q", r.parses, got)
	}
}

// hebrewFrame is a frame of w by h cells of two panes of Hebrew names, each marked as
// Twin marks a name, with a size and an age after it, and a look that asks for visual
// order: a folder of Hebrew files.
func hebrewFrame(w, h int) twin.Frame {
	names := []string{"דוח שנתי 2024.pdf", "תמונה (3).jpg", "מסמך חשוב.docx", "שלום עולם.txt", "קובץ ארוך מאוד עם שם.tar.gz", "IMG_2024 חופשה.jpg", "רשימה.md"}
	half := w / 2
	var b strings.Builder
	for y := range h {
		for side := range 2 {
			name := names[(y+3*side)%len(names)]
			mark := rtlMark
			if strings.HasPrefix(name, "IMG") {
				mark = ltrMark
			}
			pad := half - 2 - 12 - len([]rune(name))
			fmt.Fprintf(&b, "│ \x1b[38;2;%d;200;90m%s%s%s\x1b[m%s \x1b[2m%4d\x1b[m \x1b[38;5;244m%s\x1b[m │", 100+y%100, mark, name, endMark, strings.Repeat(" ", pad), 100+y, "-rw-r")
		}
		b.WriteByte('\n')
	}
	return twin.Frame{Seq: 1, Text: b.String(), W: w, H: h, Look: &twin.Look{Bidi: true}}
}

// Drawing a frame of Hebrew names again, and parsing and reordering one again, allocates
// nothing: the memory of the reordering is the renderer's, kept from frame to frame.
func TestDrawingHebrewAllocatesNothing(t *testing.T) {
	r := &renderer{}
	r.setMetrics(newMetrics(nil, 1.5))
	f := hebrewFrame(200, 60)
	r.setFrame(f)
	r.draw(nullCanvas{})
	if r.skipped != 0 || !r.grid.Visual() || !strings.Contains(r.grid.Plain(), "pdf.2024 יתנש חוד") {
		t.Fatalf("%d things left out, in visual order: %v\n%s", r.skipped, r.grid.Visual(), r.grid.Plain())
	}
	if n := allocsPerRun(func() { r.draw(nullCanvas{}) }); n != 0 {
		t.Errorf("drawing a 200×60 frame of Hebrew names allocates %v times", n)
	}
	if n := allocsPerRun(func() {
		f.Seq++
		r.setFrame(f)
		r.draw(nullCanvas{})
	}); n != 0 {
		t.Errorf("parsing, reordering and drawing a 200×60 frame of Hebrew names allocates %v times", n)
	}
}

// BenchmarkFrameHebrew200x60 is BenchmarkFrame200x60 for a folder of Hebrew names.
func BenchmarkFrameHebrew200x60(b *testing.B) {
	r := &renderer{}
	r.setMetrics(newMetrics(nil, 1.5))
	f := hebrewFrame(200, 60)
	b.ReportAllocs()
	for b.Loop() {
		f.Seq++
		r.setFrame(f)
		r.draw(gui.NewDrawContext(2000, 1200, nil))
	}
}

// rowOf is the row of the window whose text, as it is read, has text in the left half.
func rowOf(l *live, text string) int {
	l.t.Helper()
	for y := range l.a.rows {
		if strings.Contains(l.rowText(y, 0, l.a.cols/2), text) {
			return y
		}
	}
	l.t.Fatalf("the left pane does not show %q:\n%s", text, l.screen())
	return 0
}

// seen is row y of the window's grid from column from to column to, as it is drawn.
func seen(l *live, y, from, to int) string {
	var b strings.Builder
	for x, c := range l.a.r.grid.Row(y) {
		if x >= from && x < to && !c.Continuation() {
			b.WriteString(c.Text)
		}
	}
	return b.String()
}

// fieldCount is how many texts the frame drawn marks above the key bar, its last row, where
// every key's title is a field.
func fieldCount(l *live) int {
	n := 0
	for y := range l.a.r.grid.Height() - 1 {
		n += len(l.a.r.grid.Fields(y))
	}
	return n
}

// Twin itself in the window, on a folder of Hebrew names. The names are drawn turned
// round, each as one text with its digits and its extension, and the columns after them
// stay where they are; a click on a name's cells, wherever they are drawn, puts the cursor
// on that file, and a drag from them hands that file over, exactly as for any name. A
// file cannot make a text of its own: one whose name carries the marks of a text, and one
// whose content does, are drawn with them as plain characters, and no field of the frame
// is theirs.
func TestLiveHebrewNames(t *testing.T) {
	isolate(t)
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	const (
		digits = "דוח 2024.pdf"
		words  = "שלום עולם.txt"
		mixed  = "report דוח.pdf"
		forged = "forged" + rtlMark + "x" + endMark + ".txt"
		marks  = "marks.txt"
	)
	for name, body := range map[string]string{
		digits: "a", words: "b", mixed: "c", "plain.txt": "d", forged: "e",
		marks: rtlMark + "שלום עולם" + endMark + " abc " + ltrMark + "x\n\x1b[2]\n",
	} {
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var d liveDrag
	status := func(l *live) string { return l.rowText(l.a.rows-2, 0, l.a.cols) }
	listed := func(l *live) bool { return l.inBoth(digits) && l.inBoth("plain.txt") }
	half := func(l *live) int { return l.a.cols / 2 }
	var first, left [2]int // Where the name's first character is drawn, and its leftmost cell
	l := runLiveWith(t, 1000, 500, d.hooks(), []step{
		{name: "the listing, on the screen for a while", when: func(l *live) bool { return d.settled(l, listed(l)) }, do: func(l *live) {
			look := l.cs.Frame().Look
			if look == nil || !look.Bidi || l.a.r.skipped != 0 || !l.a.r.grid.Visual() {
				t.Fatalf("the look is %+v, %d things of the frame are left out, in visual order: %v", look, l.a.r.skipped, l.a.r.grid.Visual())
			}
			// As it is read, and as it is drawn: the name turned round, its size after it.
			y := rowOf(l, digits)
			if got := seen(l, y, 0, half(l)); !strings.Contains(got, " pdf.2024 חוד  ") || !strings.Contains(got, " 1 ") {
				t.Errorf("the row of %s is drawn as %q", digits, got)
			}
			if got := seen(l, rowOf(l, words), 0, half(l)); !strings.Contains(got, " txt.םלוע םולש  ") {
				t.Errorf("the row of %s is drawn as %q", words, got)
			}
			if got := seen(l, rowOf(l, mixed), 0, half(l)); !strings.Contains(got, " report חוד.pdf  ") {
				t.Errorf("the row of %s is drawn as %q", mixed, got)
			}
			// A name with marks of its own: text, and no field. Six fields in all: the three
			// names, in two panes.
			fy := rowOf(l, "forged?[2]x?[0].txt")
			if got := seen(l, fy, 0, half(l)); !strings.Contains(got, " forged?[2]x?[0].txt  ") || len(l.a.r.grid.Fields(fy)) != 0 {
				t.Errorf("the row of the name with marks is drawn as %q, with the fields %v", got, l.a.r.grid.Fields(fy))
			}
			if n := fieldCount(l); n != 6 {
				t.Errorf("the frame marks %d texts, want the three names in two panes", n)
			}
			// The key bar: each title a field read from the left, its key's number before it.
			keys := slices.Clone(l.a.r.grid.Fields(l.a.rows - 1))
			if len(keys) != 10 || slices.ContainsFunc(keys, func(f cellgrid.Field) bool { return f.RTL }) || seen(l, l.a.rows-1, keys[0].X0, keys[0].X1) != "Help" {
				t.Errorf("the key bar's fields are %v", keys)
			}
			// The name's first letter is the rightmost of its cells; the leftmost is the
			// first letter of its extension, which is read from the left.
			col, row := l.cell(digits)
			first = [2]int{col, row}
			left = [2]int{col - len([]rune(digits)) + 1, row}
			if seen(l, row, left[0], left[0]+1) != "p" || seen(l, row, col, col+1) != "ד" || seen(l, row, left[0]-1, left[0]) != " " {
				t.Fatalf("%s starts at column %d, where %q is drawn, and its cells go from column %d, where %q is", digits, col, seen(l, row, col, col+1), left[0], seen(l, row, left[0], left[0]+1))
			}
			l.click(first[0], first[1], gui.MouseLeft, 0)
		}},
		{name: "the cursor on the name clicked, for a while", when: func(l *live) bool { return d.settled(l, strings.HasPrefix(status(l), " "+digits+" ")) }, do: func(l *live) {
			// The status line shows the name as its row does: a text of its own, read from
			// the right, the fields after it in their places.
			if got := seen(l, l.a.rows-2, 0, l.a.cols); !strings.HasPrefix(got, " pdf.2024 חוד | -rw-r--r-- | ") || len(l.a.r.grid.Fields(l.a.rows-2)) != 1 {
				t.Errorf("the status line is drawn as %q", got)
			}
			l.gesture(left[0], left[1]) // From the other end of the name
		}},
		{name: "the name dragged", when: func(l *live) bool { return len(d.starts) == 1 && l.a.drag.asks == 0 }, do: func(l *live) {
			if got := d.starts[0].Paths; !slices.Equal(got, []string{filepath.Join(dir, digits)}) {
				t.Errorf("a press on the leftmost cell of %s handed over %q", digits, got)
			}
			l.send(gui.Event{Type: gui.EventMouseLeave})
			col, row := l.cell(marks)
			l.click(col, row, gui.MouseLeft, 0)
		}},
		{name: "the cursor on the file with marks in its text", when: func(l *live) bool { return strings.HasPrefix(status(l), " "+marks+" ") }, do: func(l *live) {
			l.press(t, "f3")
		}},
		{name: "the viewer", when: func(l *live) bool { return l.shows("?[2]שלום עולם?[0] abc ?[1]x") }, do: func(l *live) {
			// The file's marks are text there too, inside the one field Twin makes of the
			// line: a paragraph read from the right, flush right in the viewer's text. The
			// three other fields are the other pane's names.
			y := rowOf(l, "?[2]שלום עולם?[0] abc")
			fields := slices.Clone(l.a.r.grid.Fields(y)) // The next call reuses what Fields returns
			if len(fields) != 1 || !fields[0].RTL || fieldCount(l) != 4 || l.a.r.skipped != 0 {
				t.Errorf("the viewer's row has the fields %v, the frame %d, and %d things are left out", fields, fieldCount(l), l.a.r.skipped)
			}
			if got := strings.TrimRight(seen(l, y, 0, half(l)), " ║"); !strings.HasSuffix(got, " abc ?[1]x [0]?םלוע םולש[2]?") {
				t.Errorf("the viewer's row is drawn as %q", got)
			}
			if len(fields) == 1 && (seen(l, y, fields[0].X1-1, fields[0].X1) != "?" || seen(l, y, fields[0].X1, fields[0].X1+3) != "  ║" || seen(l, y, 0, fields[0].X0) != "║  ") {
				t.Errorf("the line is not flush right in the field %v: %q", fields[0], seen(l, y, 0, half(l)))
			}
			l.press(t, "esc")
		}},
		{name: "the viewer closed", when: func(l *live) bool { return listed(l) }},
	})
	if l.a.ptr.anyHeld() {
		t.Errorf("a button is down at the end: %v", l.a.ptr.held)
	}
}

// With [gui] bidi = false the window draws every character where the frame has it, and
// the frame marks nothing.
func TestLiveBidiOff(t *testing.T) {
	isolate(t)
	config := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "twin", "config.toml")
	if err := os.MkdirAll(filepath.Dir(config), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config, []byte("[gui]\nbidi = false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const name = "דוח 2024.pdf"
	if err := os.WriteFile(name, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	runLive(t, 900, 400, []step{
		{name: "the listing", when: func(l *live) bool { return l.inBoth(name) }, do: func(l *live) {
			y := rowOf(l, name)
			if got := seen(l, y, 0, l.a.cols/2); !strings.Contains(got, " "+name+"  ") {
				t.Errorf("the row of %s is drawn as %q", name, got)
			}
			if look := l.cs.Frame().Look; look.Bidi || l.a.r.grid.Visual() || fieldCount(l) != 0 || strings.Contains(l.cs.Frame().Text, rtlMark) {
				t.Errorf("the look asks for visual order: %v; the grid is in it: %v; %d fields", look.Bidi, l.a.r.grid.Visual(), fieldCount(l))
			}
		}},
	})
}

// bidiScene is a folder and what is done in it, for TestBidiScenes: files to make (a name
// ending in "/" is a folder, what follows "=" a file's text, and what follows "=>" the
// target of a symbolic link), the folder Twin starts
// in below the working directory, the window's size in logical pixels, the keys pressed
// once the listing is there, the entry the cursor is then put on by a click on its name
// where the window draws it ("" leaves it on ".."), the keys pressed after that, the
// text the screen must show, as it is read, before its picture is taken; the keys
// pressed once it shows that (a document's keys are taken only when the document is
// there) and the text it must no longer show after them; and the config file's text if the
// scene has one.
type bidiScene struct {
	name   string
	files  []string
	start  string
	w, h   int
	keys   []string
	cursor string
	then   []string
	shows  string
	more   []string
	hides  string
	config string                   // The config file's text
	frame  func(text string) string // See liveHooks.frame
	branch string                   // When set, the folder Twin starts in is a git repository on this branch
	// change are files written once those of files are committed to that repository, so
	// that git has a diff of them to show.
	change []string
	home   []string // Files of the home folder, as files writes them
	bin    []string // Programs, name=script, put first in PATH: what stands in for a system's
	state  string   // The state file's text
	after  string   // What the screen shows once keys are taken, when the scene must wait for it
	// pause is waited once the screen shows shows, before the keys of more: a dialog that
	// came from a result takes no key for half a second (twin's keyGuard).
	pause time.Duration
}

// write makes the files of a scene (see bidiScene): a folder for a name ending in "/", a
// link for "name=>target", a zip of the members listed after "name=zip:", else a file
// with the text after "=".
func writeSceneFiles(t *testing.T, files []string) {
	t.Helper()
	for _, f := range files {
		if link, target, ok := strings.Cut(f, "=>"); ok {
			if err := os.Symlink(target, link); err != nil {
				t.Fatal(err)
			}
			continue
		}
		name, body, _ := strings.Cut(f, "=")
		if dir, ok := strings.CutSuffix(name, "/"); ok {
			if err := os.MkdirAll(dir, 0o755); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if members, ok := strings.CutPrefix(body, "zip:"); ok {
			var buf bytes.Buffer
			zw := zip.NewWriter(&buf)
			for _, m := range strings.Split(members, ",") {
				w, err := zw.Create(m)
				if err == nil {
					_, err = w.Write([]byte(strings.Repeat("x", 40+31*len(m))))
				}
				if err != nil {
					t.Fatal(err)
				}
			}
			if err := zw.Close(); err != nil {
				t.Fatal(err)
			}
			body = buf.String()
		}
		if body == "" {
			body = strings.Repeat("x", 100+97*len(name))
		}
		if err := os.WriteFile(name, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// The documents the scenes of the viewer and quick view show.
const (
	sceneText = "שלום עולם! זהו קובץ טקסט בעברית.\n" +
		"שורה שנייה עם מספר 2024, מילה באנגלית (English) וסוגריים [מרובעים].\n" +
		"\n" +
		"פסקה ארוכה שנשברת לכמה שורות: כל חלק שלה נקרא מימין לשמאל, גם זה שמתחיל במילה word או במספר 42, והנקודה בסופה בצד שמאל.\n" +
		"---\n" +
		"A plain English line, with עברית in it.\n" +
		"סוף הקובץ.\n"
	sceneMixed = "Meeting notes: פגישת צוות, 24.12.2024\n" +
		"The file דוח שנתי 2024.pdf is in /home/user/מסמכים/עבודה (see it).\n" +
		"\n" +
		"סיכום: decided to ship v2.1 on Monday; 3 items left.\n" +
		"TODO: לבדוק את הקובץ report.docx ולשלוח.\n"
	sceneCode = "package main\n\n" +
		"// הערה בעברית, עם פסיק ומספר 42.\n" +
		"func main() {\n" +
		"\tname := \"שלום עולם\" // סוף השורה\n" +
		"\tpath := \"/home/user/מסמכים/קובץ.txt\"\n" +
		"\tprintln(name, path) /* הערה / עם לוכסן */\n" +
		"\tm := map[string]int{\"אחת\": 1, \"שתיים\": 2}\n" +
		"}\n"
	sceneMarkdown = "# כותרת ראשית\n\n" +
		"זוהי פסקה בעברית עם מילה English באמצע, מספר 2024 וסוגריים (כמו אלה). היא ארוכה מספיק כדי להתפרס על כמה שורות, כך שגם word בתחילת שורה נקראת מימין.\n\n" +
		"A paragraph read from the left, with עברית inside.\n\n" +
		"## רשימה\n\n" +
		"- פריט ראשון\n- פריט שני עם English\n  - פריט מקונן\n- third item\n\n" +
		"1. אחד\n2. שתיים\n\n" +
		"> ציטוט בעברית, עם פסיק.\n\n" +
		"| שם | ערך | Name |\n|----|-----|------|\n| אלף | 1 | one |\n| בית ארוך | 22 | two |\n\n" +
		"```go\n// הערה בעברית\nfmt.Println(\"שלום עולם\") // סוף\n```\n"
)

// The names the scenes show.
var (
	hebrewNames = []string{"דוח שנתי 2024.pdf", "תמונה (3).jpg", "מסמך חשוב.docx", "שלום עולם.txt", "רשימת קניות.md", "חשבונית 1042.pdf", "מכתב לסבתא.odt", "תיקייה/", "צילומים/"}
	mixedNames  = []string{
		"דוח 2024.pdf", "תמונה (3).jpg", "קובץ final גרסה.docx", "report דוח שנתי.pdf", "IMG_2024 חופשה.jpg", "א.exe",
		"שָׁלוֹם עוֹלָם.txt", "מסמך [טיוטה] 2.txt", "סיכום Q3 (סופי).xlsx", "2024-12-24 פגישה.md", "notes.txt", "מחיר 12.50$.txt",
	}
	longNames   = []string{"קובץ עם שם ארוך מאוד מאוד שצריך לקצר באמצע.tar.gz", "דוח שנתי מפורט של מחלקת הכספים לשנת 2024.pdf", "קצר.txt", "a-very-long-latin-name-that-is-cut-in-the-middle.go"}
	arabicNames = []string{"ملف عربي.txt", "تقرير 2024.pdf", "صورة (3).jpg", "مرحبا بالعالم.md", "notes.txt"}
)

// Pictures of the window on folders of right-to-left names, for the eye: no test of what
// they show. Skipped unless TWIN_GUI_SHOTS names a folder, where they are saved, drawn by
// the soft backend with this machine's fonts at scales 1 and 1.5. Each scene is a real
// session on real files.
func TestBidiScenes(t *testing.T) {
	out := os.Getenv("TWIN_GUI_SHOTS")
	if out == "" {
		t.Skip("set TWIN_GUI_SHOTS to a folder for the pictures")
	}
	work := "מסמכים/עבודה"
	project := []string{work + "/פרויקט חדש/מקורות/ראשי.go", work + "/פרויקט חדש/מקורות/עזר.go", work + "/פרויקט חדש/קרא אותי.md"}
	docs := []string{work + "/טקסט.txt=" + sceneText, work + "/mixed.txt=" + sceneMixed, work + "/קוד.go=" + sceneCode, work + "/מסמך.md=" + sceneMarkdown,
		work + "/ארכיון.zip=zip:תיקייה/קובץ ראשון.txt,תיקייה/report דוח.pdf,plain/readme.txt,דוח 2024.pdf",
		work + "/תיקייה/קובץ ראשון.txt", work + "/תיקייה/notes.txt", work + "/תיקייה/תת/עמוק.txt", work + "/תיקייה/דוח 2024.pdf"}
	// The viewer's rows as the grid's rule for unmarked text orders them, for the eye to
	// compare: the marks of every row of its box (a double line) taken out.
	loose := func(text string) string {
		rows := strings.Split(text, "\n")
		for i, r := range rows {
			if at := strings.LastIndex(r, "║"); at >= 0 { // Up to the box's right side: the other pane's names stay
				rows[i] = strings.NewReplacer(rtlMark, "", ltrMark, "", endMark, "").Replace(r[:at]) + r[at:]
			}
		}
		return strings.Join(rows, "\n")
	}
	// The other place a value read from the right could have in its field, for the eye to
	// compare (twin's fieldPlace.flushRight chooses): flushRight draws a prompt's value,
	// which is laid out after its prompt, flush right in the rest of its line instead, by
	// moving the end of its field to the line's end; afterLabel draws a boxed field's
	// value, which is flush right in the field's width, after its label instead, by ending
	// its field before the blanks that fill it.
	rowWith := func(text, by string, change func(row string, start int) string) string {
		rows := strings.Split(text, "\n")
		for i, r := range rows {
			if at := strings.Index(r, by); at >= 0 {
				if start := strings.Index(r[at:], rtlMark); start >= 0 {
					rows[i] = change(r, at+start)
				}
			}
		}
		return strings.Join(rows, "\n")
	}
	flushRight := func(by string) func(string) string {
		return func(text string) string {
			return rowWith(text, by, func(row string, start int) string {
				end := strings.Index(row[start:], endMark)
				if end < 0 {
					return row
				}
				end += start
				return row[:end] + row[end+len(endMark):] + endMark
			})
		}
	}
	fill := regexp.MustCompile(`(\x1b\[[0-9;]*m)* +(\x1b\[[0-9;]*m)*$`)
	afterLabel := func(by string) func(string) string {
		return func(text string) string {
			return rowWith(text, by, func(row string, start int) string {
				end := strings.Index(row[start:], endMark)
				if end < 0 {
					return row
				}
				end += start
				field := row[start:end]
				blanks := fill.FindString(field)
				return row[:end-len(blanks)] + endMark + blanks + row[end+len(endMark):]
			})
		}
	}
	// Two folders with a name in both, the second listed below four folders so that the
	// first pane shows the name first; a plugin and a user menu with Hebrew text and Copy
	// on a Hebrew letter; ssh hosts; and an lsblk that lists a stick with a Hebrew label.
	clash := append(slices.Clone(hebrewNames), "גיבוי/אא/", "גיבוי/אב/", "גיבוי/אג/", "גיבוי/אד/", "גיבוי/דוח שנתי 2024.pdf=old", "גיבוי/שלום עולם.txt=old")
	trees := []string{"מקור/דוח שנתי 2024.pdf", "מקור/שלום עולם.txt", "מקור/חשבונית 1042.pdf", "מקור/תמונות/חופשה 2024.jpg", "מקור/report דוח.pdf",
		"יעד/דוח שנתי 2024.pdf=old", "יעד/שלום עולם.txt=an older text", "יעד/notes ישן.txt"}
	plugin := "[[plugin]]\nname = \"heb\"\ntitle = \"גיבוי קבצים\"\nhelp = \"מגבה את הקבצים שנבחרו אל התיקייה השנייה (backup), ואז מציג הודעה ארוכה מאוד כדי שהשורה תישבר לשתיים\"\n" +
		"program = [\"/bin/true\"]\n[keys]\n\"plugin.heb\" = [\"f11\"]\ncopy = [\"ש\", \"f5\", \"alt+c\"]\n"
	menu := "[[menu]]\ntitle = \"גיבוי קבצים חשובים\"\nkey = \"ג\"\ncommand = \"true\"\n[[menu]]\ntitle = \"Archive ארכיון (zip)\"\nkey = \"b\"\ncommand = \"true %f\"\n" +
		"[[menu]]\ntitle = \"מחיקה לצמיתות\"\nkey = \"מ\"\ncommand = \"true %f\"\n"
	hosts := []string{".ssh/config=Host בית\n  HostName home.example.org\n  User אני\nHost web\nHost גיבוי-ענן\n  HostName backup.example.org\n  Port 2200\n"}
	lsblk := "#!/bin/sh\ncat <<'JSON'\n" + `{"blockdevices":[{"name":"sdd","path":"/dev/sdd","type":"disk","size":32000000000,"fstype":null,"label":null,"uuid":null,"partuuid":null,"serial":"SER","mountpoints":[null],"rm":true,"hotplug":true,"ro":false,"model":"כונן נייד","tran":"usb",
 "children":[{"name":"sdd1","path":"/dev/sdd1","type":"part","size":31000000000,"fstype":"vfat","label":"דיסק גיבוי","uuid":"u1","partuuid":"p-d1","serial":null,"mountpoints":["/run/media/me/דיסק גיבוי"],"rm":true,"hotplug":true,"ro":false,"model":null,"tran":null},
 {"name":"sdd2","path":"/dev/sdd2","type":"part","size":900000000,"fstype":"ext4","label":"photos תמונות","uuid":"u2","partuuid":"p-d2","serial":null,"mountpoints":[null],"rm":true,"hotplug":true,"ro":false,"model":null,"tran":null}]}]}` + "\nJSON\n"
	for _, sc := range []bidiScene{
		{name: "1-full-cursor-on", files: hebrewNames, w: 1000, h: 330, cursor: "דוח שנתי 2024.pdf", shows: " דוח שנתי 2024.pdf | "},
		{name: "1-full-cursor-off", files: hebrewNames, w: 1000, h: 330, shows: " .. | "},
		// A name the narrow column of Brief mode shows whole, so that the click finds it in that pane.
		{name: "2-brief-cursor-on", files: hebrewNames, w: 1000, h: 250, keys: []string{"alt+t"}, cursor: "שלום עולם.txt", shows: " שלום עולם.txt | "},
		{name: "2-brief-cursor-off", files: hebrewNames, w: 1000, h: 250, keys: []string{"alt+t"}, shows: "│ מכתב"},
		{name: "3-mixed", files: mixedNames, w: 1000, h: 380, cursor: "דוח 2024.pdf", shows: " דוח 2024.pdf | "},
		{name: "4-long-cursor-on", files: longNames, w: 560, h: 220, cursor: "קובץ עם", shows: ".gz | "}, // As far as the narrowest pane and status line show it
		{name: "4-long-cursor-off", files: longNames, w: 560, h: 220, shows: " .. | "},
		{name: "5-arabic", files: arabicNames, w: 1000, h: 260, cursor: "ملف عربي.txt", shows: " ملف عربي.txt | "},
		{name: "6-mixed-names-from-left", files: mixedNames, w: 1000, h: 380, cursor: "דוח 2024.pdf", shows: " דוח 2024.pdf | ",
			// The other way to show names, every one read from the left: the frames of the
			// same session, their fields read from the right marked as read from the left.
			frame: func(text string) string { return strings.ReplaceAll(text, rtlMark, ltrMark) }},
		// The key bar with two Hebrew titles side by side, at 140 columns, where the second
		// title was drawn in the first key's cells before each title was a field; and a
		// folder with a Hebrew branch after its name, then its columns.
		{name: "8-key-bar-and-branch", files: []string{"פרויקט/.git/HEAD=ref: refs/heads/ענף-ראשי\n", "repo/.git/HEAD=ref: refs/heads/פיתוח\n", "notes.txt"},
			w: 1120, h: 230, cursor: "פרויקט", shows: "ענף-ראשי",
			config: "[view]\nfolder_branches = true\n[[plugin]]\nname = \"backup\"\ntitle = \"גיבוי קבצים\"\nprogram = [\"/bin/true\"]\n" +
				"[[plugin]]\nname = \"wipe\"\ntitle = \"מחיקה לצמיתות\"\nprogram = [\"/bin/true\"]\n[keys]\n\"plugin.backup\" = [\"f11\"]\n\"plugin.wipe\" = [\"f12\"]\n"},
		// Step 2: the borders and the status line. A deep Hebrew path with two tabs and a
		// Hebrew branch, the same in a window too narrow for all of it, the status line on
		// a link with a Hebrew target, and info on a Hebrew file.
		{name: "9-deep-path-branch-tabs", files: project, start: work + "/פרויקט חדש", branch: "ענף-פיתוח", w: 1200, h: 230,
			keys: []string{"ctrl+t"}, cursor: "מקורות", then: []string{"enter"}, shows: "ראשי.go"},
		{name: "10-narrow-header", files: project, start: work + "/פרויקט חדש", branch: "ענף-פיתוח", w: 540, h: 230,
			keys: []string{"ctrl+t"}, cursor: "מקורות", then: []string{"enter"}, shows: "ראשי.go"},
		{name: "11-status-link", files: append(slices.Clone(hebrewNames), "קישור לדוח=>דוח שנתי 2024.pdf"), w: 1000, h: 290, cursor: "קישור לדוח", shows: "→ דוח שנתי 2024.pdf"},
		{name: "12-info", files: mixedNames, w: 1000, h: 400, cursor: "דוח 2024.pdf", then: []string{"ctrl+l"}, shows: "Name "},
		{name: "7-header-status", files: []string{work + "/דוח שנתי 2024.pdf", work + "/שלום עולם.txt", work + "/notes.txt"}, start: work,
			w: 1000, h: 250, cursor: "דוח שנתי 2024.pdf", shows: " דוח שנתי 2024.pdf | "},
		// Step 3: the documents of the viewer and of quick view. A Hebrew text, wrapped and
		// cut at the edge; a text read from the left with Hebrew in it; source code, as it
		// is marked and as the rule for unmarked text would order it; Markdown; a folder's
		// tree; an archive's listing; a git diff.
		{name: "13-viewer-text", files: docs, start: work, w: 1000, h: 330, cursor: "טקסט.txt", then: []string{"f3"}, shows: "A plain English line"},
		{name: "13-viewer-text-no-wrap", files: docs, start: work, w: 1000, h: 330, cursor: "טקסט.txt", then: []string{"f3"}, shows: "סוף הקובץ.", more: []string{"w"}, hides: "בסופה בצד שמאל"}, // The end of a line that is cut
		{name: "13-quick-view-text", files: docs, start: work, w: 1000, h: 330, cursor: "טקסט.txt", then: []string{"ctrl+q"}, shows: "A plain English line"},
		{name: "13-quick-view-text-no-wrap", files: docs, start: work, w: 1000, h: 330, cursor: "טקסט.txt", then: []string{"ctrl+q"}, shows: "סוף הקובץ.", more: []string{"tab", "w"}, hides: "בסופה בצד שמאל"},
		{name: "14-viewer-mixed", files: docs, start: work, w: 1000, h: 330, cursor: "mixed.txt", then: []string{"f3"}, shows: "TODO: "},
		{name: "14-quick-view-mixed", files: docs, start: work, w: 1000, h: 330, cursor: "mixed.txt", then: []string{"ctrl+q"}, shows: "TODO: "},
		{name: "15-viewer-code", files: docs, start: work, w: 1000, h: 330, cursor: "קוד.go", then: []string{"f3"}, shows: "println(name, path)"},
		{name: "15-viewer-code-by-the-loose-rule", files: docs, start: work, w: 1000, h: 330, cursor: "קוד.go", then: []string{"f3"}, shows: "println(name, path)", frame: loose},
		{name: "16-viewer-markdown", files: docs, start: work, w: 1000, h: 620, cursor: "מסמך.md", then: []string{"f3"}, shows: "| ציטוט בעברית"}, // As rendered: its source has ">"
		{name: "16-quick-view-markdown", files: docs, start: work, w: 1000, h: 620, cursor: "מסמך.md", then: []string{"ctrl+q"}, shows: "| ציטוט בעברית"},
		{name: "16-viewer-markdown-source", files: docs, start: work, w: 1000, h: 620, cursor: "מסמך.md", then: []string{"f3"}, shows: "ציטוט בעברית", more: []string{"r"}, hides: "| ציטוט בעברית"},
		{name: "17-quick-view-folder", files: docs, start: work, w: 1000, h: 330, cursor: "תיקייה", then: []string{"ctrl+q"}, shows: "by entry:"},
		{name: "17-viewer-archive", files: docs, start: work, w: 1000, h: 330, cursor: "ארכיון.zip", then: []string{"f3"}, shows: "readme.txt"},
		{name: "18-viewer-diff", files: []string{"שיר.txt=שורה ראשונה.\nשורה ישנה, עם מספר 7.\nlast line\n", "notes.txt"}, branch: "main",
			change: []string{"שיר.txt=שורה ראשונה.\nשורה חדשה (with English) ועוד.\nlast line\nועוד שורה בסוף\n"},
			w:      1000, h: 330, cursor: "שיר.txt", then: []string{"f3"}, shows: "last line", more: []string{"d"}, hides: "║  שורה ישנה"},
		// Step 4a: text fields. A key of a scene that starts with "type:" types the text
		// after it, as a Hebrew layout or an input method does. The rename prompt with the
		// cursor where it opens (before the extension) and at the end, as it is laid out
		// (the value after its prompt) and the other way (flush right in the line); a new
		// folder's name typed; the command line; the quick search and the filter; the
		// multi-rename dialog's mask; the find dialog; the pack dialog's name as it is laid
		// out (flush right in its field) and the other way (after its label).
		{name: "19-rename-cursor-in-the-name", files: hebrewNames, w: 1000, h: 250, cursor: "דוח שנתי 2024.pdf", then: []string{"shift+f6"}, shows: "Rename to: דוח שנתי 2024.pdf"},
		{name: "19-rename-cursor-at-the-end", files: hebrewNames, w: 1000, h: 250, cursor: "דוח שנתי 2024.pdf", then: []string{"shift+f6", "end"}, shows: "Rename to: דוח שנתי 2024.pdf"},
		{name: "19-rename-the-other-way-flush-right", files: hebrewNames, w: 1000, h: 250, cursor: "דוח שנתי 2024.pdf", then: []string{"shift+f6"}, shows: "Rename to: דוח שנתי 2024.pdf", frame: flushRight("Rename to: ")},
		{name: "19-rename-at-the-end-the-other-way-flush-right", files: hebrewNames, w: 1000, h: 250, cursor: "דוח שנתי 2024.pdf", then: []string{"shift+f6", "end"}, shows: "Rename to: דוח שנתי 2024.pdf", frame: flushRight("Rename to: ")},
		{name: "20-new-folder-typed", files: hebrewNames, w: 1000, h: 250, then: []string{"f7", "type:תיקייה חדשה 2"}, shows: "Create folder: תיקייה חדשה 2"},
		{name: "20-new-folder-mixed", files: hebrewNames, w: 1000, h: 250, then: []string{"f7", "type:backup גיבוי 2024", "left", "left", "left"}, shows: "Create folder: backup גיבוי 2024"},
		{name: "21-command-line", files: hebrewNames, w: 1000, h: 250, then: []string{":", "type:ls -l 'דוח שנתי 2024.pdf' | wc -l"}, shows: "| wc -l"},
		{name: "22-quick-search", files: hebrewNames, w: 1000, h: 250, then: []string{"type:דוח"}, shows: "Search: דוח"},
		{name: "22-filter", files: hebrewNames, w: 1000, h: 250, then: []string{"ctrl+f", "type:*מ* 2", "left"}, shows: "⌕ *מ* 2"},
		{name: "23-multi-rename", files: hebrewNames, w: 1000, h: 420, cursor: "דוח שנתי 2024.pdf", then: []string{"insert", "insert", "ctrl+m", "type: (חדש)", "left", "left"}, shows: "[N] (חדש)"},
		{name: "24-find", files: hebrewNames, w: 1000, h: 330, then: []string{"alt+f7", "type:*דוח* 2024"}, shows: "*דוח* 2024"},
		{name: "25-pack-name", files: hebrewNames, w: 1000, h: 250, cursor: "דוח שנתי 2024.pdf", then: []string{"alt+f5", "home"}, shows: "Name: "},
		{name: "25-pack-name-the-other-way-after-its-label", files: hebrewNames, w: 1000, h: 250, cursor: "דוח שנתי 2024.pdf", then: []string{"alt+f5", "home"}, shows: "Name: ", frame: afterLabel("Name: ")},
		// The values dialogs draw (step 4b): each a text of its own, and a sentence with a
		// name in it, which is left to the rule for unmarked text.
		{name: "26-conflict", files: clash, w: 1000, h: 420, keys: []string{"tab", "down", "enter", "tab"}, cursor: "דוח שנתי 2024.pdf", then: []string{"f5"}, shows: "already exists"},
		{name: "26-conflict-new-name", files: clash, w: 1000, h: 420, keys: []string{"tab", "down", "enter", "tab"}, cursor: "דוח שנתי 2024.pdf", then: []string{"f5"}, shows: "already exists",
			pause: 700 * time.Millisecond, more: []string{"r"}, hides: "Overwrite if older"},
		{name: "27-multi-rename-table", files: mixedNames, w: 1000, h: 560, cursor: "דוח 2024.pdf", then: []string{"insert", "insert", "insert", "insert", "insert", "ctrl+m"}, shows: "Rename 5 items"},
		{name: "28-favorites", files: project, start: work + "/פרויקט חדש", w: 1000, h: 420, then: []string{"alt+a", "alt+f"}, shows: "Favorites"},
		{name: "29-history", files: docs, start: work, w: 1000, h: 330, cursor: "תיקייה", then: []string{"enter"}, shows: " .. | ", more: []string{"alt+h"}, hides: "קובץ ראשון.txt"},
		{name: "30-jobs-panel", files: clash, w: 1000, h: 330, keys: []string{"tab", "down", "enter", "tab"}, cursor: "מסמך חשוב.docx", then: []string{"f5"}, shows: " מסמך חשוב.docx | ",
			more: []string{"alt+j"}, hides: "רשימת קניות.md"},
		{name: "31-sync-plan", files: trees, w: 1300, h: 420, keys: []string{"down", "down", "enter", "tab", "down", "enter", "tab"}, after: "notes ישן.txt",
			then: []string{"ctrl+p", "type:synchronize directories", "enter"}, shows: "choose the way"},
		{name: "32-palette-plugin", files: hebrewNames, w: 1000, h: 330, config: plugin, then: []string{"ctrl+p", "type:גיבוי"}, shows: "מגבה את"},
		{name: "32-palette-keys", files: hebrewNames, w: 1000, h: 330, config: plugin, then: []string{"ctrl+p", "type:copy to"}, shows: "F5 Alt+C"},
		{name: "32-help-plugin", files: hebrewNames, w: 1000, h: 420, config: plugin, then: []string{"f1", "end"}, shows: "מגבה את"},
		{name: "33-user-menu", files: hebrewNames, w: 1000, h: 330, config: menu, cursor: "דוח שנתי 2024.pdf", then: []string{"f2"}, shows: "User menu"},
		{name: "34-drive-picker", files: hebrewNames, w: 1000, h: 330, home: hosts, bin: []string{"lsblk=" + lsblk}, then: []string{"alt+f1"}, shows: "SSH hosts"},
		{name: "35-connect", files: hebrewNames, w: 1000, h: 380, home: hosts, state: `{"remotes":[{"host":"web","path":"/srv/אתר/ציבורי"},{"host":"בית","user":"אני"}]}`,
			then: []string{"alt+s", "down"}, shows: "Enter connects to"},
		{name: "36-question", files: mixedNames, w: 1000, h: 380, cursor: "דוח 2024.pdf", then: []string{"shift+f8"}, shows: "(y/n)"},
		{name: "36-question-on-a-latin-start", files: mixedNames, w: 1000, h: 380, cursor: "report דוח שנתי.pdf", then: []string{"shift+f8"}, shows: "(y/n)"},
		{name: "37-prompt-label", files: project, start: work + "/פרויקט חדש", w: 1300, h: 230, cursor: "קרא אותי.md", then: []string{"ctrl+p", "type:symlink", "enter"}, shows: "named:"},
		{name: "38-owner", files: hebrewNames, w: 1000, h: 330, cursor: "דוח שנתי 2024.pdf", then: []string{"ctrl+p", "type:owner", "enter"}, shows: "Owner of"},
	} {
		for _, scale := range []float32{1, 1.5} {
			t.Run(fmt.Sprintf("%s-%gx", sc.name, scale), func(t *testing.T) {
				isolate(t)
				writeSceneFiles(t, sc.files)
				if sc.start != "" {
					t.Chdir(sc.start)
				}
				if sc.branch != "" {
					if out, err := exec.Command("git", "init", "-q", "-b", sc.branch).CombinedOutput(); err != nil {
						t.Skipf("needs git for a repository on a branch: %v: %s", err, out)
					}
				}
				if len(sc.change) > 0 {
					for _, args := range [][]string{{"add", "-A"}, {"-c", "user.name=Scene", "-c", "user.email=scene@example.invalid", "-c", "commit.gpgsign=false", "commit", "-q", "-m", "scene"}} {
						if out, err := exec.Command("git", args...).CombinedOutput(); err != nil {
							t.Skipf("needs git for a diff: %v: %s", err, out)
						}
					}
					writeSceneFiles(t, sc.change)
				}
				for _, f := range sc.home {
					writeSceneFiles(t, []string{os.Getenv("HOME") + "/" + f}) // Not joined: the file's text comes after its name
				}
				if len(sc.bin) > 0 {
					bin := filepath.Join(os.Getenv("HOME"), "bin")
					for _, f := range sc.bin {
						name, _, _ := strings.Cut(f, "=")
						writeSceneFiles(t, []string{bin + "/" + f})
						if err := os.Chmod(filepath.Join(bin, name), 0o755); err != nil {
							t.Fatal(err)
						}
					}
					t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
				}
				if sc.state != "" {
					path := filepath.Join(os.Getenv("XDG_STATE_HOME"), "twin", "state.json")
					if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(sc.state), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				if sc.config != "" {
					path := filepath.Join(os.Getenv("XDG_CONFIG_HOME"), "twin", "config.toml")
					if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(path, []byte(sc.config), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				// press presses a key of the scene, or types the text after "type:".
				press := func(l *live, key string) {
					text, ok := strings.CutPrefix(key, "type:")
					if !ok {
						l.press(t, key)
						return
					}
					for _, r := range text {
						l.send(gui.Event{Type: gui.EventChar, CharCode: uint32(r), IMEText: string(r)})
					}
				}
				var picture *image.RGBA // The window as it was last drawn
				var shownAt time.Time   // When the screen first showed what the scene shows
				// The listing is there when both panes show the shortest name: one no pane cuts.
				listed := ""
				for _, f := range sc.files {
					name, _, _ := strings.Cut(f, "=")
					name, _, _ = strings.Cut(strings.TrimPrefix(strings.TrimPrefix(name, sc.start), "/"), "/") // The entry of the folder shown
					if listed == "" || len(name) < len(listed) {
						listed = name
					}
				}
				// Alt+T is taken when the active pane, the left one, has no column of sizes left.
				brief := func(l *live) bool {
					for y := 1; y < l.a.rows-4; y++ {
						if strings.Contains(l.rowText(y, 0, l.a.cols/2), " now ") {
							return false
						}
					}
					return true
				}
				hooks := liveHooks{scale: scale, frame: sc.frame, shown: func(_ *live, img *image.RGBA) { picture = img }}
				onCursor := func(l *live) bool { // The status line names the entry the cursor is on, cut as it may be
					word, _, _ := strings.Cut(sc.cursor, " ")
					return sc.cursor == "" || strings.HasPrefix(l.rowText(l.a.rows-2, 0, l.a.cols), " "+word)
				}
				runLiveWith(t, sc.w, sc.h, hooks, []step{
					{name: "the listing", when: func(l *live) bool { return l.inBoth(listed) }, do: func(l *live) {
						for _, key := range sc.keys {
							press(l, key)
						}
					}},
					{name: "the keys taken", when: func(l *live) bool {
						return (!slices.Contains(sc.keys, "alt+t") || brief(l)) && (sc.after == "" || l.shows(sc.after))
					}, do: func(l *live) {
						if sc.cursor != "" {
							col, row := l.cell(sc.cursor)
							if col >= l.a.cols/2 { // The scene is of the left pane: the name must be whole there
								t.Fatalf("%q is first shown whole in the other pane:\n%s", sc.cursor, l.screen())
							}
							l.click(col, row, gui.MouseLeft, 0)
						}
					}},
					{name: "the cursor on its entry", when: onCursor, do: func(l *live) {
						for _, key := range sc.then {
							press(l, key)
						}
					}},
					{name: "what the scene shows", when: func(l *live) bool {
						if !l.shows(sc.shows) {
							return false
						}
						if shownAt.IsZero() {
							shownAt = time.Now()
						}
						return time.Since(shownAt) >= sc.pause
					}, do: func(l *live) {
						for _, key := range sc.more {
							press(l, key)
						}
					}},
					{name: "the scene", when: func(l *live) bool { return l.shows(sc.shows) && (sc.hides == "" || !l.shows(sc.hides)) }, do: func(l *live) {
						if picture == nil {
							t.Fatal("no picture of the window was made")
						}
						var buf bytes.Buffer
						if err := png.Encode(&buf, picture); err != nil {
							t.Fatal(err)
						}
						path := filepath.Join(out, fmt.Sprintf("twin-gui-rtl-%s-%gx.png", sc.name, scale))
						if err := os.WriteFile(path, buf.Bytes(), 0o644); err != nil {
							t.Fatal(err)
						}
						t.Logf("saved %s (%d×%d), a grid of %d×%d:\n%s", path, picture.Bounds().Dx(), picture.Bounds().Dy(), l.a.cols, l.a.rows, l.a.r.grid.Plain())
					}},
				})
			})
		}
	}
}
