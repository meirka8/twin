package twin

import (
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"

	"github.com/meirka8/twin/internal/cellgrid"
)

// The names, paths and other file text a dialog draws as a value of its own, in a window
// (bidi.go): each scene is a dialog open over folders of Hebrew names, and the tests pin
// which texts of it are fields. TestBidiLeavesTwinFM and TestBidiFieldsAreOneHit run every
// scene too.

// dialogScene is a dialog that draws file text.
type dialogScene struct {
	name string
	open func(t *testing.T) model // At 120×24
	// rows are, by a text that stands on a row of the window's frame at 120×24, the fields
	// of that row within the dialog, in the frame's order: ">" and the text of one read
	// from the right, "<" and the text of one read from the left.
	rows map[string][]string
	// loose says the dialog marks nothing of its own: its file text stands in a sentence
	// of Twin's, which is left to the rule for unmarked text.
	loose bool
	step  int // Between the widths TestBidiFieldsAreOneHit tries; 0 for 12
}

// Text the scenes show.
const (
	dialogSrc, dialogDst = "מקור", "יעד 2"
	pluginTitle          = "גיבוי קבצים"
	pluginHelp           = "מגבה את הקבצים שנבחרו אל התיקייה השנייה (backup), ואז מציג הודעה ארוכה מאוד כדי שהשורה תישבר לשתיים"
	menuTitle            = "גיבוי קבצים חשובים"
	driveLabel           = "דיסק גיבוי"
	hostName             = "בית"
)

// dialogDirs makes two local folders with Hebrew names, the files of the first by every
// shape a name takes and two of them in the second too, and returns their paths.
func dialogDirs(t *testing.T) (src, dst string) {
	t.Helper()
	root := realDir(t, t.TempDir())
	src, dst = filepath.Join(root, dialogSrc), filepath.Join(root, dialogDst)
	mkdirs(t, root, dialogSrc+"/"+nameFolder, dialogDst)
	writeFiles(t, src, "new text", nameWords, nameDigits, nameMixed, nameLong)
	writeFiles(t, filepath.Join(src, nameFolder), "inner", "פנימי.txt")
	writeFiles(t, dst, "old", nameWords, nameLong)
	return src, dst
}

// dialogModel is a model at 120×24 with the left pane on dialogDirs' first folder and the
// right one on the second.
func dialogModel(t *testing.T) model {
	t.Helper()
	src, dst := dialogDirs(t)
	return send(t, newTestModel(t, src, dst), tea.WindowSizeMsg{Width: 120, Height: 24})
}

// pluginConfig is m with a plugin whose title and help are Hebrew, and Copy on a Hebrew
// letter besides F5, read from a config as Twin reads it.
func pluginConfig(t *testing.T, m model) model {
	t.Helper()
	text := fmt.Sprintf("[[plugin]]\nname = \"heb\"\ntitle = %q\nhelp = %q\nprogram = [\"/bin/true\"]\n[keys]\n\"plugin.heb\" = [\"f11\"]\ncopy = [\"ש\", \"f5\", \"alt+c\"]\n", pluginTitle, pluginHelp)
	c, actions, err := loadConfig(writeConfig(t, text))
	if err != nil {
		t.Fatal(err)
	}
	configMsg{changed: true, cfg: c, actions: actions}.apply(&m)
	return m
}

func dialogScenes() []dialogScene {
	selectAll := func(t *testing.T, m model) model {
		for _, f := range m.leftPane.files {
			if !f.IsParent && !f.IsDir {
				m.leftPane.selected[f.Path] = f.ID
			}
		}
		return m
	}
	conflict := func(t *testing.T) model {
		src, dst := dialogDirs(t)
		return send(t, startConflicts(t, src, dst, false), tea.WindowSizeMsg{Width: 120, Height: 24})
	}
	r, l := func(s string) string { return ">" + s }, func(s string) string { return "<" + s }
	return []dialogScene{
		{name: "the conflict dialog", open: conflict, rows: map[string][]string{
			"Copy: conflict 1 of 2": nil,
			" exists: o overwrite":  {r("קובץ עם שם ארוך …צר באמצע.tar.gz")}, // The status line: cut, then a text of its own
			"already exists":        nil,
			"In ":                   {r(dialogSrc), r(dialogDst)},
			nameLong:                {r(nameLong)},
		}},
		{name: "the conflict dialog, renaming", open: func(t *testing.T) model { return send(t, conflict(t), key('r')) }, rows: map[string][]string{
			"New name for ":    {r("קובץ עם שם ארוך מאוד מאוד שצריך לקצר באמצע…")}, // Cut as a name is: the "…" in it
			": Enter renames,": {r("קובץ עם שם ארוך …צר באמצע.tar.gz")},
		}},
		{name: "the conflict dialog, renaming a name that fits", open: func(t *testing.T) model {
			return send(t, send(t, conflict(t), key('s')), key('r')) // The second conflict
		}, rows: map[string][]string{
			"New name for ": {r(nameWords)}, // The ":" after it is Twin's
		}},
		{name: "the multi-rename table", step: 16, open: func(t *testing.T) model {
			return send(t, selectAll(t, dialogModel(t)), ctrl('m'))
		}, rows: map[string][]string{
			nameMixed + " ":  {l(nameMixed), l(nameMixed)},
			nameWords + " ":  {r(nameWords), r(nameWords)},
			"Rename 4 items": nil,
		}},
		{name: "the favorites and Recent", open: func(t *testing.T) model {
			m := bidiModel(t, 120, 24)
			m.favorites = []string{hebrewDir, hebrewDir + "/" + nameFolder, "/home/user/other"}
			m.drives = []string{"/run/media/user/" + driveLabel}
			m = runAction(t, m, "favorites")
			f := top(m).(favoritesModal)
			f.recent = []string{"/srv/מסמכים ישנים/2024", "/srv/report דוח"}
			m.modals[len(m.modals)-1] = f
			return m
		}, rows: map[string][]string{
			"> " + hebrewDir:   {r("עברית")},
			"  " + hebrewDir:   {r("עברית"), r(nameFolder)},
			"/run/media/user/": {r(driveLabel)},
			"/srv/מסמכים":      {r("מסמכים ישנים")},
			"/srv/report":      {l("report דוח")},
		}},
		{name: "the history list", open: func(t *testing.T) model {
			m := send(t, cursorTo(t, dialogModel(t), nameFolder), press(tea.KeyEnter))
			return runAction(t, m, "history")
		}, rows: map[string][]string{
			nameFolder + " •": {r(dialogSrc), r(nameFolder)},
		}},
		{name: "the jobs panel", open: func(t *testing.T) model {
			m := runAction(t, bidiModel(t, 120, 24), "jobs")
			m.jobList = []jobInfo{
				{id: 1, kind: jobCopy, title: "Copy 3 items to " + hebrewDir + "/גיבוי ישן", dest: hebrewDir + "/גיבוי ישן", state: jobRunning, bytes: 5 << 20, totalBytes: 10 << 20,
					files: 3, totalFiles: 10, startedAt: goldenNow(), current: nameFolder + "/" + nameWords},
				{id: 2, kind: jobCopy, title: "Copy " + nameDigits + " to /mnt/יעד", dest: "/mnt/יעד", state: jobRunning, startedAt: goldenNow(), current: nameMixed},
			}
			m.jobsAt = goldenNow()
			m.relayout()
			return m
		}, rows: map[string][]string{
			"3/10 files":     {r(nameFolder), r(nameWords)},
			"  " + nameMixed: {l(nameMixed)},
		}},
		{name: "the find dialog", open: func(t *testing.T) model { return send(t, dialogModel(t), findKey) }, rows: map[string][]string{
			"Below ": {r(dialogSrc)},
		}},
		{name: "the pack dialog", open: func(t *testing.T) model {
			return runAction(t, cursorTo(t, dialogModel(t), nameWords), "pack")
		}, rows: map[string][]string{
			"Pack ": {r(nameWords), r(dialogDst)},
		}},
		{name: "the owner dialog", open: func(t *testing.T) model {
			return runAction(t, cursorTo(t, dialogModel(t), nameWords), "chown")
		}, rows: map[string][]string{
			"Owner of ": {r(nameWords)},
		}},
		{name: "the permissions dialog", open: func(t *testing.T) model {
			return runAction(t, cursorTo(t, dialogModel(t), nameMixed), "chmod")
		}, rows: map[string][]string{
			"Permissions of ": {l(nameMixed)},
		}},
		{name: "the drive picker", open: func(t *testing.T) model {
			stick := strings.NewReplacer(`"label":"A"`, `"label":"`+driveLabel+`"`, `"model":"Stick"`, `"model":"כונן נייד"`,
				`"fstype":"vfat"`, `"fstype":"ג-fs"`, `"tran":"usb"`, `"tran":"יו-אס-בי"`).Replace(stickJSON("u1", "/run/media/me/"+driveLabel))
			(&fakeDrives{lsblk: []string{stick}}).install(t)
			sshHome(t, nil)
			m := send(t, bidiModel(t, 120, 24), altF1)
			m = send(t, m, sshHostsMsg{seq: m.sshSeq, hosts: []sshHost{{Name: hostName, HostName: "home.example.org", User: "אני"}, {Name: "web"}}})
			return m
		}, rows: map[string][]string{
			"500 B":     {r(driveLabel), r("ג-fs"), r(driveLabel)}, // The label, the type and the mount point: the mark and the size are Twin's
			"removable": {r("כונן נייד"), r("יו-אס-בי")},           // The disk: what lsblk names, part by part
			"@home.exa": {r(hostName), r("אני")},
		}},
		{name: "the drive picker without lsblk", open: func(t *testing.T) model {
			sshHome(t, nil)
			m := send(t, bidiModel(t, 120, 24), altF1)
			m.drives = []string{"/mnt/נפח ישן", "/run/media/me/" + driveLabel}
			m.driveDoing = map[string]string{"/run/media/me/" + driveLabel: "unmounting…"}
			return m
		}, rows: map[string][]string{
			"/mnt/":       {r("נפח ישן")},
			"unmounting…": {r(driveLabel)},
		}},
		{name: "the connect dialog", open: func(t *testing.T) model {
			sshHome(t, nil)
			m := send(t, bidiModel(t, 120, 24), alt('s'))
			m = send(t, m, sshHostsMsg{seq: m.sshSeq, hosts: []sshHost{{Name: hostName, HostName: "home.example.org", User: "אני"}, {Name: "web"}}})
			m.remotes = []savedRemote{{Host: "web", Path: "/srv/אתר/ציבורי"}, {Host: hostName, User: "אני"}}
			return send(t, m, press(tea.KeyDown))
		}, rows: map[string][]string{
			"> web":                {r("אתר"), r("ציבורי")},
			"Enter connects to":    {r("אתר"), r("ציבורי")},
			"  " + hostName + "  ": {r(hostName), r("אני")},
			"  אני@" + hostName:    {r("אני"), r(hostName)}, // A target as ssh writes it: the "@" is outside
		}},
		{name: "the connect dialog, connecting", open: func(t *testing.T) model {
			sshHome(t, nil)
			m := send(t, bidiModel(t, 120, 24), alt('s'))
			c := top(m).(connectModal)
			c.connecting, c.label = true, "אני@"+hostName+":2200"
			m.modals[len(m.modals)-1] = c
			return m
		}, rows: map[string][]string{
			"Connecting to": {r("אני"), r(hostName)},
		}},
		{name: "the user menu's keys and titles", open: func(t *testing.T) model {
			m := cursorTo(t, dialogModel(t), nameWords)
			m.cfg.Menu = []menuEntry{{Title: menuTitle, Key: "ג", Command: "true"}, {Title: "Archive ארכיון", Key: "b", Command: "true %f"}}
			return send(t, m, menuKey)
		}, rows: map[string][]string{
			"on ":      {r(nameWords)},
			"> ":       {r("ג"), r(menuTitle)},
			"Archive ": {l("Archive ארכיון")},
		}},
		{name: "the palette on a plugin", open: func(t *testing.T) model {
			m := send(t, pluginConfig(t, bidiModel(t, 120, 24)), ctrl('p'))
			return pasted(t, m, "גיבוי")
		}, rows: map[string][]string{
			"F11":   {r(pluginTitle)},
			"מגבה":  {r("מגבה את הקבצים שנבחרו אל התיקייה השנייה (backup), ואז")}, // Its help, wrapped: each line a piece of the whole
			"מציג ": {r("מציג הודעה ארוכה מאוד כדי שהשורה תישבר לשתיים")},
		}},
		{name: "the palette on Copy", open: func(t *testing.T) model {
			m := send(t, pluginConfig(t, bidiModel(t, 120, 24)), ctrl('p'))
			return pasted(t, m, "copy to")
		}, rows: map[string][]string{
			"F5 Alt+C": {l("ש F5 Alt+C")}, // Twin's list of keys: from the left, whatever letter is bound
		}},
		{name: "the help screen", open: func(t *testing.T) model {
			m := send(t, pluginConfig(t, bidiModel(t, 120, 24)), press(tea.KeyF1))
			return send(t, m, press(tea.KeyEnd))
		}, rows: map[string][]string{
			"F11":        {r("מגבה את הקבצים שנבחרו אל התיקייה")},
			"(backup), ": {r("השנייה (backup), ואז מציג הודעה")},
		}},
		{name: "the sync plan", step: 16, open: func(t *testing.T) model {
			return send(t, syncKeys(t, dialogModel(t)), key('1'))
		}, rows: map[string][]string{
			"Synchronize":     {r(dialogSrc), r(dialogDst)},
			nameFolder + "/ ": {r(nameFolder)},
			nameMixed + " ":   {l(nameMixed)},
		}},
		// Sentences of Twin's with a name in them: nothing of them is marked.
		{name: "a question about a name", loose: true, open: func(t *testing.T) model {
			return send(t, cursorTo(t, dialogModel(t), nameWords), delKey)
		}, rows: map[string][]string{"(y/n)": nil}},
		{name: "a prompt about a folder", loose: true, open: func(t *testing.T) model {
			return runAction(t, cursorTo(t, dialogModel(t), nameWords), "symlink")
		}},
		{name: "a toast and the log", loose: true, open: func(t *testing.T) model {
			m := dialogModel(t)
			m.reportError(errors.New("open " + filepath.Join(m.leftPane.path, nameWords) + ": permission denied"))
			return send(t, m, alt('l'))
		}, rows: map[string][]string{"permission denied": nil}},
		{name: "a notice", loose: true, open: func(t *testing.T) model {
			next, _ := cursorTo(t, dialogModel(t), nameWords).Update(alt('p'))
			return next.(model)
		}},
	}
}

// dialogRows are the rows of the window's frame of m as the grid has them: the text of
// each within the dialog's box (the whole row for a dialog of the status line), and its
// fields there as dialogScene.rows writes them.
func dialogRows(t *testing.T, m model) (rows []string, fields [][]string) {
	t.Helper()
	w := inWindow(m)
	w.syncScreen()
	frame := w.render()
	wholeMarks(t, "the dialog", frame)
	g := cellgrid.Parse(frame, w.width, w.height)
	var left, top, width, height int
	boxed := false
	if len(w.modals) > 0 {
		left, top, width, height, boxed = w.modalBox()
	}
	for y := range g.Height() {
		x0, x1 := 0, w.width
		if boxed && y >= top && y < top+height {
			x0, x1 = max(left, 0), min(left+width, w.width)
		}
		rows = append(rows, cellsText(g.Row(y)[x0:x1]))
		var fs []string
		for _, f := range g.Fields(y) {
			if f.X0 < x0 || f.X1 > x1 {
				continue
			}
			side := "<"
			if f.RTL {
				side = ">"
			}
			fs = append(fs, side+cellsText(g.Row(y)[f.X0:f.X1]))
		}
		fields = append(fields, fs)
	}
	return rows, fields
}

// Each dialog's values are fields, and nothing else of it is: the rows pinned have just
// the fields given, each with the text it is to hold and read from the side of its first
// letter; a sentence has none.
func TestBidiDialogFields(t *testing.T) {
	for _, sc := range dialogScenes() {
		t.Run(sc.name, func(t *testing.T) {
			m := sc.open(t)
			if len(m.modals) == 0 && sc.name != "a notice" {
				t.Fatalf("no dialog is open (log %q)", logText(m))
			}
			rows, fields := dialogRows(t, m)
			for by, want := range sc.rows {
				y := slices.IndexFunc(rows, func(row string) bool { return strings.Contains(row, by) })
				if y < 0 {
					t.Errorf("no row with %q:\n%s", by, strings.Join(rows, "\n"))
					continue
				}
				if !slices.Equal(fields[y], want) {
					t.Errorf("the row with %q has the fields %q, want %q:\n%s", by, fields[y], want, rows[y])
				}
			}
			if testing.Verbose() {
				for y, row := range rows {
					if strings.TrimSpace(row) != "" {
						t.Logf("%2d %s   %q", y, row, fields[y])
					}
				}
				t.Logf("status: %s", ansi.Strip(strings.Split(unmarked(inWindow(m).render()), "\n")[m.height-2]))
			}
		})
	}
}

// The marks of a dialog's values (bidi.go): a value in a line of Twin's, a host, the
// lines of a wrapped text and a list of keys, each with the marks off, with nothing to
// mark, and with what is Twin's left outside.
func TestBidiDialogMarks(t *testing.T) {
	r, l := func(s string) string { return sdsRTL + s + sdsEnd }, func(s string) string { return sdsLTR + s + sdsEnd }
	on := bidiOn
	for _, c := range []struct {
		line, before, after string
		uncut               bool
		want                string
	}{
		{"Owner of א.txt", "Owner of ", "", false, "Owner of " + r("א.txt")},
		{"Owner of 3 items", "Owner of ", "", false, "Owner of 3 items"},
		{"Owner of report א.txt", "Owner of ", "", false, "Owner of " + l("report א.txt")},
		{"Owner of אב…ד.txt", "Owner of ", "", false, "Owner of " + r("אב…ד.txt")}, // Cut in its middle: the "…" is the name's
		{"Own…ד.txt", "Owner of ", "", false, "Own…ד.txt"},                         // The words were cut: no value to tell
		{"New name for א.txt:", "New name for ", ":", true, "New name for " + r("א.txt") + ":"},
		{"New name for אב…", "New name for ", ":", false, "New name for " + r("אב…")},
		{"New name for א:", "New name for ", ":", false, "New name for " + r("א:")}, // Cut after a ":" of the name's own
		{"New name for :", "New name for ", ":", true, "New name for :"},
		{"on א", "on ", "", false, "on " + r("א")},
		{"", "on ", "", false, ""},
	} {
		if got := on.inside(c.line, c.before, c.after, c.uncut, on.name); got != c.want {
			t.Errorf("inside(%q, %q, %q, %v) = %q, want %q", c.line, c.before, c.after, c.uncut, got, c.want)
		}
		if got := bidiOff.inside(c.line, c.before, c.after, c.uncut, bidiOff.name); got != c.line {
			t.Errorf("with the marks off, inside(%q) = %q", c.line, got)
		}
	}
	// A path in a line is marked a folder at a time.
	if got, want := on.inside("  3/10 files  א/ב.txt", "  3/10 files  ", "", false, on.path), "  3/10 files  "+r("א")+"/"+r("ב.txt"); got != want {
		t.Errorf("a path in a line: %q, want %q", got, want)
	}
	for text, want := range map[string]string{
		"":                 "",
		"web":              "web",
		"me@web:22":        "me@web:22",
		"בית":              r("בית"),
		"אני@בית:2200":     r("אני") + "@" + r("בית") + ":2200",
		"אני@home.example": r("אני") + "@home.example",
		"me@בית":           "me@" + r("בית"),
		"אנ…ית:22":         r("אנ…ית") + ":22", // Cut in its middle: what is left is read part by part
		"@:א":              "@:" + r("א"),
		"home בית@x":       l("home בית") + "@x",
	} {
		if got := on.target(text); got != want {
			t.Errorf("target(%q) = %q, want %q", text, got, want)
		}
		if got := bidiOff.target(text); got != text {
			t.Errorf("with the marks off, target(%q) = %q", text, got)
		}
	}
	for text, want := range map[string]string{
		"":         "",
		"Alt+C F5": "Alt+C F5",
		"ש F5":     l("ש F5"), // Twin's list, read from the left whatever the letter
		"F5 ש":     l("F5 ש"),
		"ש":        l("ש"),
	} {
		if got := on.keys(text); got != want {
			t.Errorf("keys(%q) = %q, want %q", text, got, want)
		}
		if got := bidiOff.keys(text); got != text {
			t.Errorf("with the marks off, keys(%q) = %q", text, got)
		}
	}
	for _, c := range []struct {
		whole string
		lines []string
		want  []string
	}{
		{"plain text", []string{"plain  ", "text   "}, []string{"plain  ", "text   "}},
		{"א ב backup ג", []string{"א ב   ", "backup", "ג     "}, []string{r("א ב") + "   ", "backup", r("ג") + "     "}}, // A line of Latin alone needs no mark
		{"Copy את א", []string{"Copy את", "א      "}, []string{l("Copy את"), l("א") + "      "}},                         // Every piece from the side the whole is read
		{"א", []string{"", "   ", "א"}, []string{"", "   ", r("א")}},
		{"", nil, nil},
	} {
		if got := on.paragraph(slices.Clone(c.lines), c.whole); !slices.Equal(got, c.want) {
			t.Errorf("paragraph(%q) of %q = %q, want %q", c.lines, c.whole, got, c.want)
		}
		if got := bidiOff.paragraph(slices.Clone(c.lines), c.whole); !slices.Equal(got, c.lines) {
			t.Errorf("with the marks off, paragraph(%q) = %q", c.lines, got)
		}
	}
}

// The same values where a dialog has less room and lays itself out another way: the
// conflict dialog's sides under one another, the multi-rename table with the new names
// alone, the help's keys on a line of their own, a job's entry cut by its line, and a
// drive's line with no room for its mount point.
func TestBidiDialogNarrow(t *testing.T) {
	r, l := func(s string) string { return sdsRTL + s + sdsEnd }, func(s string) string { return sdsLTR + s + sdsEnd }
	scenes := map[string]func(t *testing.T) model{}
	for _, sc := range dialogScenes() {
		scenes[sc.name] = sc.open
	}
	has := func(what, got string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(got, want) {
				t.Errorf("%s: no %q in %q", what, want, got)
			}
		}
		if !balanced(got) {
			t.Errorf("%s: a mark is left open in %q", what, got)
		}
	}
	w := inWindow(scenes["the conflict dialog"](t))
	c := top(w).(conflictModal)
	sides := strings.Join(c.table(&w, c.conflicts[0], conflictSideBySide-1, true), "\n")
	has("the conflict dialog's sides under one another", sides, "/"+r(dialogSrc)+"\n", "/"+r(dialogDst)+"\n")
	off := scenes["the conflict dialog"](t)
	if got := strings.Join(c.table(&off, c.conflicts[0], conflictSideBySide-1, true), "\n"); got != unmarked(sides) || sdsMark.MatchString(got) {
		t.Errorf("twin-fm's sides are not the window's without their marks:\n%q\n%q", got, sides)
	}

	w = inWindow(scenes["the multi-rename table"](t))
	mr := top(w).(multiRenameModal)
	for i, f := range mr.files {
		row := mr.row(&w, i, 20) // No room for the old names
		switch f.Name {
		case nameWords:
			has("a narrow multi-rename row", row, "  "+r(nameWords))
		case nameMixed:
			has("a narrow multi-rename row", row, "  "+l(nameMixed))
		case nameLong:
			has("a narrow multi-rename row", row, "  "+r("קובץ עם ש…ע.tar.gz"))
		}
		if n := len(sdsMark.FindAllString(row, -1)); n != 2 {
			t.Errorf("the narrow row of %q has %d marks: %q", f.Name, n, row)
		}
	}

	w = inWindow(scenes["the help screen"](t))
	help := strings.Join(w.helpLines(24), "\n") // The keys' column is too narrow for Copy's
	has("the help's keys on a line of their own", help, l("ש F5 Alt+C")+"\x1b[m\n", r("מגבה את"))

	w = inWindow(scenes["the jobs panel"](t))
	entry := w.jobEntry(w.jobList[0], 40, false)
	has("a job's entry, cut by its line", entry[2], "  "+r(nameFolder)+"/"+r("שלום ע…"))
	if got := w.jobEntry(w.jobList[0], 26, false)[2]; sdsMark.MatchString(got) || !strings.HasSuffix(ansi.Strip(got), "…") {
		t.Errorf("a line with no room for the entry: %q", got)
	}
	off = scenes["the jobs panel"](t)
	for width := range 70 {
		if on, was := w.jobEntry(w.jobList[0], width, false), off.jobEntry(off.jobList[0], width, false); unmarked(strings.Join(on, "\n")) != strings.Join(was, "\n") {
			t.Errorf("%d wide, twin-fm's lines of a job are not the window's without their marks:\n%q\n%q", width, was, on)
		}
	}

	w = inWindow(scenes["the drive picker"](t))
	plain, styled := volumeCells(&w, w.driveList.volumes[0], w.driveGlyphs(), 14, 12, 4)
	has("a drive's line with no room for its mount point", plain, " "+r(driveLabel)+" ")
	if plain != styled || strings.Contains(plain, "/") {
		t.Errorf("a drive's line with no room for its mount point: %q, %q", plain, styled)
	}
	disk := diskLine(&w, diskInfo{name: "דיסק", tran: "usb", id: driveIdentity{model: "x"}}, w.driveGlyphs())
	has("a disk's line", disk, r("דיסק")+"  x  usb")
}
