package main

import (
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func TestTruncateMiddle(t *testing.T) {
	for _, c := range []struct {
		s     string
		width int
		want  string
	}{
		{"short.go", 20, "short.go"},
		{"short.go", 8, "short.go"},
		{"very-long-file-name.go", 17, "very-long…name.go"},
		{"abcdefghij", 7, "abcd…ij"},
		{"abcdefghij", 3, "a…j"},
		{"abcdefghij", 2, "a…"},
		{"abcdefghij", 1, "…"},
		{"abcdefghij", 0, ""},
		{"abcdefghij", -1, ""},
		// The extension stays whole when it fits in the end's half, or a little more.
		{"report-for-the-year.tar.gz", 12, "report…ar.gz"},
		{"a-long-name-for-a.go", 6, "a-….go"},
		{"some-document.json", 9, "som….json"},
		{"a-name.verylongextension", 12, "a-name…nsion"}, // Too long to be an extension
		{".bashrc-with-a-long-name", 10, ".bash…name"},   // A hidden file's dot is no extension
		{"name.", 4, "na…."},
		{"x.go", 3, "x…o"},
		// Other scripts, cut by grapheme cluster and counted in cells.
		{"שלום עולם גדול.txt", 12, "שלום ע…ל.txt"},
		{"Привет-мир-большой.md", 12, "Привет…ой.md"},
		{"日本語のファイル.txt", 12, "日本語….txt"}, // A cell short rather than half a character
		{"語語語語語語", 6, "語…語"},
		{"🎉🎉🎉 party.md", 10, "🎉🎉…ty.md"},
		{"👨‍👩‍👧👨‍👩‍👧👨‍👩‍👧👨‍👩‍👧.txt", 9, "👨‍👩‍👧👨‍👩‍👧….txt"},
		{"éééééé", 4, "éé…é"}, // Never splits an accent from its letter
	} {
		got := truncateMiddle(c.s, c.width)
		if got != c.want {
			t.Errorf("truncateMiddle(%q, %d) = %q, want %q", c.s, c.width, got, c.want)
		}
		if w := ansi.StringWidth(got); w > max(c.width, 0) {
			t.Errorf("truncateMiddle(%q, %d) = %q is %d cells wide", c.s, c.width, got, w)
		}
	}
}

func TestFormatSize(t *testing.T) {
	for _, c := range []struct {
		n     int64
		want  string
		scale int
	}{
		{0, "0", 0},
		{999, "999", 0},
		{1000, "1.0K", 1},
		{1024, "1.0K", 1},
		{1536, "1.5K", 1},
		{10137, "9.9K", 1},
		{10189, "10K", 1}, // 9.95K rounds up
		{10240, "10K", 1},
		{1023 << 10, "1.0M", 2}, // 1023K would take five cells
		{88 << 20, "88M", 2},
		{3 << 30, "3.0G", 3},
		{5 << 40, "5.0T", 3},
		{1<<63 - 1, "8.0E", 3},
		{-5, "0", 0},
	} {
		got, scale := formatSize(c.n)
		if got != c.want || scale != c.scale {
			t.Errorf("formatSize(%d) = %q, %d; want %q, %d", c.n, got, scale, c.want, c.scale)
		}
		if len(got) > sizeWidth {
			t.Errorf("formatSize(%d) = %q is wider than the column", c.n, got)
		}
	}
}

func TestFormatAge(t *testing.T) {
	now := goldenNow()
	const day = 24 * time.Hour
	for _, c := range []struct {
		ago   time.Duration
		want  string
		scale int
	}{
		{-time.Hour, "now", 0}, // In the future: a clock out of step
		{0, "now", 0},
		{59 * time.Second, "now", 0},
		{5 * time.Minute, "5m", 0},
		{59 * time.Minute, "59m", 0},
		{time.Hour, "1h", 1},
		{23 * time.Hour, "23h", 1},
		{day, "1d", 2},
		{6 * day, "6d", 2},
		{7 * day, "1w", 2},
		{29 * day, "4w", 2},
		{30 * day, "1mo", 3},
		{364 * day, "12mo", 3},
		{365 * day, "1y", 3},
		{40 * 365 * day, "40y", 3},
	} {
		got, scale := formatAge(now.Add(-c.ago), now)
		if got != c.want || scale != c.scale {
			t.Errorf("formatAge(now - %v) = %q, %d; want %q, %d", c.ago, got, scale, c.want, c.scale)
		}
		if len(got) > ageWidth {
			t.Errorf("formatAge(now - %v) = %q is wider than the column", c.ago, got)
		}
	}
}

func TestPermissions(t *testing.T) {
	for _, c := range []struct {
		mode fs.FileMode
		want string
	}{
		{0o644, "-rw-r--r--"},
		{fs.ModeDir | 0o755, "drwxr-xr-x"},
		{fs.ModeSymlink | 0o777, "lrwxrwxrwx"},
		{fs.ModeNamedPipe | 0o600, "prw-------"},
		{fs.ModeSocket | 0o755, "srwxr-xr-x"},
		{fs.ModeDevice | fs.ModeCharDevice | 0o666, "crw-rw-rw-"},
		{fs.ModeDevice | 0o660, "brw-rw----"},
		{fs.ModeSetuid | 0o755, "-rwsr-xr-x"},
		{fs.ModeSetuid | 0o644, "-rwSr--r--"},
		{fs.ModeSetgid | 0o755, "-rwxr-sr-x"},
		{fs.ModeDir | fs.ModeSticky | 0o777, "drwxrwxrwt"},
		{fs.ModeDir | fs.ModeSticky | 0o770, "drwxrwx--T"},
	} {
		if got := permissions(c.mode); got != c.want {
			t.Errorf("permissions(%v) = %q, want %q", c.mode, got, c.want)
		}
	}
}

// Columns drop from the right as the pane narrows, so that the name keeps minNameWidth.
func TestFitColumns(t *testing.T) {
	names := func(cols []column) string {
		var s []string
		for _, c := range cols {
			s = append(s, c.name)
		}
		return strings.Join(s, " ")
	}
	for _, c := range []struct {
		width    int
		columns  []string
		want     string
		nameWide int
	}{
		{80, columnNames, "size age perms", 80 - 2 - 5 - 5 - 11},
		{39, columnNames, "size age perms", 16},
		{38, columnNames, "size age", 38 - 2 - 5 - 5}, // The permissions would leave the name 15
		{28, columnNames, "size age", 16},
		{27, columnNames, "size", 27 - 2 - 5},
		{22, columnNames, "", 20},
		{10, columnNames, "", 8},
		{1, columnNames, "", 0},
		{0, columnNames, "", 0},
		{80, []string{"perms", "age"}, "perms age", 80 - 2 - 11 - 5},
		{30, []string{"perms", "age"}, "perms", 30 - 2 - 11}, // The rightmost goes first
		{80, nil, "", 78},
	} {
		cols, nameWidth := fitColumns(c.columns, c.width, false)
		if got := names(cols); got != c.want || nameWidth != c.nameWide {
			t.Errorf("fitColumns(%v, %d) = %q and a name of %d; want %q and %d", c.columns, c.width, got, nameWidth, c.want, c.nameWide)
		}
	}

	// In a repository, the git column comes first, and goes last.
	for _, c := range []struct {
		width    int
		want     string
		nameWide int
	}{
		{80, "git size age perms", 80 - 2 - 2 - 5 - 5 - 11},
		{41, "git size age perms", 16},
		{40, "git size age", 40 - 2 - 2 - 5 - 5},
		{25, "git size", 16},
		{24, "git", 20},
		{20, "git", 20 - 2 - 2},
		{19, "", 17},
	} {
		cols, nameWidth := fitColumns(columnNames, c.width, true)
		if got := names(cols); got != c.want || nameWidth != c.nameWide {
			t.Errorf("fitColumns with git, %d = %q and a name of %d; want %q and %d", c.width, got, nameWidth, c.want, c.nameWide)
		}
	}
}

// listingPane is a pane of n files named f0, f1..., width×rows cells, in mode.
func listingPane(n, width, rows int, mode listingMode) pane {
	p := newPane(0, localFS{}, "/d")
	p.width, p.height, p.mode = width, rows, mode
	for i := range n {
		p.files = append(p.files, file{Name: "f" + string(rune('a'+i%26)) + strings.Repeat("x", i/26), Path: "/d/" + string(rune('a'+i))})
	}
	return p
}

func TestBriefModeMovesByColumns(t *testing.T) {
	p := listingPane(30, 40, 5, listingBrief) // Two columns of five
	if got := p.briefColumns(); got != 2 {
		t.Fatalf("%d columns in a pane of 40, want 2", got)
	}
	steps := []struct {
		key        rune
		cursor, vy int
	}{
		{tea.KeyRight, 5, 0},
		{tea.KeyRight, 10, 5}, // Past the last column: the listing moves a column over
		{tea.KeyDown, 11, 5},
		{tea.KeyLeft, 6, 5},
		{tea.KeyLeft, 1, 0},
		{tea.KeyLeft, 0, 0},
		{tea.KeyPgDown, 10, 5}, // A page is both columns
		{tea.KeyPgDown, 20, 15},
		{tea.KeyRight, 25, 20},
		{tea.KeyRight, 29, 20}, // Stops on the last entry, the last column at the right
		{tea.KeyPgUp, 19, 15},
		{tea.KeyHome, 0, 0},
		{tea.KeyEnd, 29, 20},
	}
	for _, s := range steps {
		p, _ = p.update(tea.KeyPressMsg{Code: s.key})
		if p.cursor != s.cursor || p.viewportY != s.vy {
			t.Fatalf("%s: cursor %d, top %d; want %d, %d", tea.KeyPressMsg{Code: s.key}, p.cursor, p.viewportY, s.cursor, s.vy)
		}
	}

	// Left and right do nothing in Full mode.
	p = listingPane(30, 40, 5, listingFull)
	p.cursor = 3
	for _, k := range []rune{tea.KeyLeft, tea.KeyRight} {
		if next, _ := p.update(tea.KeyPressMsg{Code: k}); next.cursor != 3 {
			t.Errorf("%s moved the cursor in Full mode to %d", tea.KeyPressMsg{Code: k}, next.cursor)
		}
	}
}

// Switching modes keeps the cursor on its entry and in view.
func TestToggleModeKeepsTheCursorInView(t *testing.T) {
	p := listingPane(30, 40, 5, listingFull)
	p.cursor = 23
	p.followCursor()
	for range 3 {
		p.toggleMode()
		if p.cursor != 23 || p.cursor < p.viewportY || p.cursor >= p.viewportY+p.pageSize() {
			t.Fatalf("mode %d: cursor %d, top %d, page %d", p.mode, p.cursor, p.viewportY, p.pageSize())
		}
	}
}

// Every row of a pane is exactly as wide as the pane, in either mode, however long or
// wide the names, with icons or without, in LS_COLORS or the theme's colours: a longer one
// would wrap in the border.
func TestRowsNeverWrap(t *testing.T) {
	names := []string{
		"a file name that is much longer than any pane it could be listed in.tar.gz",
		"שם קובץ ארוך מאוד בעברית שלא נכנס בחלונית אחת בשום אופן.txt",
		"とても長い日本語のファイル名がここにありますとても長い日本語のファイル名.txt",
		"🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉🎉 party.md",
		"x",
		"Makefile",
		"run.sh",
	}
	lsColored := newStyles(themes[defaultTheme].dark, false)
	lsColored.ls = parseLSColors(dircolorsFixture(t))
	for _, st := range []styles{newStyles(palette{}, true), newStyles(themes[defaultTheme].dark, false), lsColored} {
		for _, mode := range []listingMode{listingFull, listingBrief} {
			for step := range 140 { // Every width, without icons and with them
				width, l := step/2, listing{now: goldenNow(), columns: columnNames, icons: step%2 == 1}
				p := newPane(0, localFS{}, "/d")
				p.width, p.height, p.mode = width, 8, mode
				for i, n := range names {
					p.files = append(p.files, file{Name: n, Path: "/d/" + n, ModTime: goldenTime, Size: int64(i) << 20, Mode: 0o644})
				}
				p.files = append(p.files,
					file{Name: "a directory with a long name", Path: "/d/dir", IsDir: true, Mode: fs.ModeDir | 0o777, ModTime: goldenTime},
					file{Name: "dangling link", Path: "/d/link", IsSymlink: true, BrokenLink: true, Mode: fs.ModeSymlink | 0o777, ModTime: goldenTime})
				p.files[len(names)-1].Mode = 0o755
				p.cursor = 2
				p.selected[p.files[3].Path] = fileID{}
				// Each row is built exactly as wide as the pane, before fitRow's guard, from the
				// width where the frame of a row (a space each side) fits.
				cols, nameWidth := l.fitColumns(width, false)
				for i := range p.files {
					var row string
					if mode == listingFull {
						row = p.fullRow(i, cols, nameWidth, &st, l)
					} else if i < p.listRows() {
						row = p.briefRow(i, &st, l)
					} else {
						continue
					}
					if w := ansi.StringWidth(row); width >= 2 && w != width {
						t.Errorf("mode %d, width %d, icons %v: row %d is %d wide: %q", mode, width, l.icons, i, w, ansi.Strip(row))
					}
				}
				lines := strings.Split(p.view(&st, l), "\n")
				if len(lines) != p.height+paneBorder {
					t.Errorf("mode %d, width %d: %d lines, want %d", mode, width, len(lines), p.height+paneBorder)
				}
				for _, line := range lines {
					if w := ansi.StringWidth(line); w != width+paneBorder {
						t.Errorf("mode %d, width %d, icons %v: a line is %d wide: %q", mode, width, l.icons, w, ansi.Strip(line))
					}
				}
			}
		}
	}
}

func TestListingModeAction(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	m := newTestModel(t, dir, dir)
	m = send(t, m, alt('t'))
	if m.leftPane.mode != listingBrief || m.rightPane.mode != listingFull {
		t.Fatalf("Alt+T: modes %d and %d, want only the active pane in Brief", m.leftPane.mode, m.rightPane.mode)
	}
	m = send(t, m, alt('t'))
	if m.leftPane.mode != listingFull {
		t.Fatalf("Alt+T twice: mode %d, want Full again", m.leftPane.mode)
	}
}

func TestViewConfig(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	path := writeConfig(t, "[view]\nmode = \"brief\"\ncolumns = [\"age\"]\n")
	c, actions, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	m.setConfig(c, actions)
	if m.leftPane.mode != listingBrief || m.rightPane.mode != listingBrief {
		t.Fatalf("mode = brief: modes %d and %d", m.leftPane.mode, m.rightPane.mode)
	}
	if got := m.listing().columns; !slices.Equal(got, []string{"age"}) {
		t.Fatalf("columns = [\"age\"]: %v", got)
	}

	// A config read again with the same mode keeps the modes Alt+T gave the panes.
	m = send(t, m, alt('t'))
	m.setConfig(c, actions)
	if m.leftPane.mode != listingFull {
		t.Fatalf("rereading the config switched the pane back to %d", m.leftPane.mode)
	}
	c.View.Mode = "full"
	m.setConfig(c, actions)
	if m.leftPane.mode != listingFull || m.rightPane.mode != listingFull {
		t.Fatalf("mode = full: modes %d and %d", m.leftPane.mode, m.rightPane.mode)
	}

	for content, want := range map[string]string{
		"[view]\nmode = \"long\"\n":                     `view.mode: "long" is not a mode; the modes are full, brief`,
		"[view]\ncolumns = [\"name\", \"size\"]\n":      `view.columns: no column is called "name"`,
		"[view]\ncolumns = [\"size\", \"size\"]\n":      "view.columns: size is listed twice",
		"[view]\nicons = true\n":                        "view.icons",
		"[view]\nicons = \"ascii\"\n":                   `view.icons: "ascii" is not a choice; write one of auto, nerd, none`,
		"[view]\ncolumns = \"size\"\n":                  "columns",
		"[view]\nmode = \"brief\"\ncolumns = [\"x\"]\n": `no column is called "x"`,
	} {
		_, _, err := loadConfig(writeConfig(t, content))
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: error %v, want one about %q", content, err, want)
		}
	}
}

// The columns follow [view] columns: the size alone here.
func TestColumnsFromTheConfig(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureColumns(), "/home/user/mix", "/home/user/other")
	row := func() string {
		for _, line := range strings.Split(frame(m), "\n") {
			if strings.Contains(line, "Привет мир.md") {
				return line
			}
		}
		t.Fatalf("no row for Привет мир.md:\n%s", frame(m))
		return ""
	}
	m.cfg.View.Columns = []string{"size"}
	if row := row(); !strings.Contains(row, "1.5M") || strings.Contains(row, "3w") {
		t.Fatalf("row with the size only: %q", row)
	}
	m.cfg.View.Columns = []string{}
	if row := row(); strings.Contains(row, "1.5M") || strings.Contains(row, "3w") {
		t.Fatalf("row without columns: %q", row)
	}
}

func TestBrokenSymlinks(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "target")
	for link, target := range map[string]string{
		"good":     "target",
		"dangling": "gone",
		"loop":     "loop",
		"through":  "target/x", // Through a file, which has no entries
	} {
		if err := os.Symlink(target, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	files, err := readDirectory(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		want := f.Name != "good" && f.Name != "target"
		if f.BrokenLink != want {
			t.Errorf("%s: BrokenLink %v, want %v", f.Name, f.BrokenLink, want)
		}
		if want && kindOf(f) != kindBrokenSymlink {
			t.Errorf("%s: drawn as kind %d", f.Name, kindOf(f))
		}
	}

	// A broken link takes the symlink.broken colour.
	p := themes[defaultTheme].dark
	st := newStyles(p, false)
	if got := st.entry(file{IsSymlink: true, BrokenLink: true}, false, false, true).GetForeground(); got != p.BrokenSymlink {
		t.Errorf("broken link drawn in %v, want %v", got, p.BrokenSymlink)
	}
	if got := st.entry(file{IsSymlink: true}, false, false, true).GetForeground(); got != p.Symlink {
		t.Errorf("link drawn in %v, want %v", got, p.Symlink)
	}
}

// ".." in the status bar names the parent directory and its real permissions, not the
// "d---------" of an entry without a mode.
func TestParentInTheStatusBar(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "d")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Dir(dir), 0o750); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)
	status := ansi.Strip(m.statusBarView())
	if !strings.Contains(status, ".. | parent directory | drwxr-x--- | ") {
		t.Fatalf("status bar on ..: %q", status)
	}

	// A source that cannot describe the parent leaves out what it does not know.
	m = load(t, m, false, &memSource{files: map[string]string{"/docs/a": ""}}, "/docs")
	if status := ansi.Strip(m.statusBarView()); strings.TrimSpace(status) != ".. | parent directory" {
		t.Fatalf("status bar on .. of a memory source: %q", status)
	}
}

// The preview wraps its text once for a width, not again at every key.
func TestPreviewWrapsOncePerWidth(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, cursorTo(t, m, "notes.txt"), alt('v'))
	p := top(m).(previewModal)
	if p.lines == nil || p.wrapWidth == 0 {
		t.Fatalf("preview not wrapped when its content came: width %d", p.wrapWidth)
	}
	first := &p.lines[0]
	m = send(t, m, press(tea.KeyDown))
	m = send(t, m, press(tea.KeyEnd))
	if p := top(m).(previewModal); &p.lines[0] != first {
		t.Fatal("a key wrapped the preview again")
	}

	m = send(t, m, tea.WindowSizeMsg{Width: 60, Height: 24})
	p = top(m).(previewModal)
	if width, _ := previewTextSize(&m.styles, m.activePane().width+paneBorder, 0); p.wrapWidth != width || &p.lines[0] == first {
		t.Fatalf("after a resize the preview is wrapped to %d, want %d", p.wrapWidth, width)
	}
}
