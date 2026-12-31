package twin

import (
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
	"github.com/meirka8/twin/internal/cellgrid"
)

// Golden snapshots of the screen. Each test renders the model after a few keys and compares
// the frame with testdata/<test name>.golden; `go test ./... -update` rewrites the files,
// which is only ever done on purpose, after looking at the diff. The frames are plain text
// (ansi.Strip), except TestGoldenStartupANSI, which keeps the colours so that a change of
// style shows. Nothing in a frame may depend on the machine: the panes are on fixtureFS,
// with fixed paths and times, or on a local temporary directory taken for the home, which
// the pane headers then write as "~" (see longTempDir).

// goldenTime is the modification time of everything in the fixtures, in UTC so that the
// status bar shows the same date in every time zone.
var goldenTime = time.Date(2026, 3, 14, 15, 9, 26, 0, time.UTC)

// goldenNow is the time the snapshots are taken at, two days after goldenTime, so that
// the ages in the panes are the same at every run.
func goldenNow() time.Time { return goldenTime.Add(50 * time.Hour) }

func init() {
	// Times of local files come in the local time zone: the tests run in UTC, so that the
	// status bar shows the same time on every machine.
	time.Local = time.UTC
}

// fixtureFS is memSource with the modes and times a pane and the status bar show, and
// directories that fail to list (unreadable).
type fixtureFS struct {
	*memSource
	unreadable map[string]bool
	meta       map[string]file // Size, mode, time and link flags of a path, over the defaults
}

var (
	_            = assertComparable[*fixtureFS]
	_ statSource = (*fixtureFS)(nil)
)

// newFixtureFS is a fixtureFS of the files given, path → content.
func newFixtureFS(files map[string]string, unreadable ...string) *fixtureFS {
	s := &fixtureFS{memSource: &memSource{files: files}, unreadable: map[string]bool{}, meta: map[string]file{}}
	for _, dir := range unreadable {
		s.unreadable[dir] = true
	}
	return s
}

func (s *fixtureFS) List(dir string) ([]file, error) {
	if s.unreadable[dir] {
		return nil, &fs.PathError{Op: "open", Path: dir, Err: fs.ErrPermission}
	}
	files, err := s.memSource.List(dir)
	for i, f := range files {
		files[i].ModTime, files[i].Mode, files[i].Size = goldenTime, 0o644, int64(len(s.files[f.Path]))
		if f.IsDir {
			files[i].Mode, files[i].Size = fs.ModeDir|0o755, 4096
		}
		files[i].Owner = "user"
		if m, ok := s.meta[f.Path]; ok {
			files[i].Size, files[i].Mode, files[i].ModTime = m.Size, m.Mode, m.ModTime
			files[i].IsSymlink, files[i].BrokenLink, files[i].LinkTarget = m.IsSymlink, m.BrokenLink, m.LinkTarget
		}
	}
	return files, err
}

// fixtureColumns is a directory of entries of every size and age, of every kind, with
// names in several scripts, for the columns of Full mode and the names of Brief mode.
func fixtureColumns() *fixtureFS {
	const dir = "/home/user/mix/"
	s := newFixtureFS(map[string]string{
		dir + "src/main.go":                                        "",
		dir + "שלום עולם.txt":                                      "",
		dir + "Привет мир.md":                                      "",
		dir + "日本語のファイル名がとても長いです.txt":                              "",
		dir + "🎉 party plan.md":                                    "",
		dir + "a-very-long-file-name-that-needs-the-middle-cut.go": "",
		dir + "run.sh":                                             "",
		dir + "latest":                                             "",
		dir + "dangling":                                           "",
		"/home/user/other/x":                                       "",
	})
	now := goldenNow()
	ago := func(d time.Duration) time.Time { return now.Add(-d) }
	const day = 24 * time.Hour
	for name, m := range map[string]file{
		"src":           {Mode: fs.ModeDir | 0o755, ModTime: ago(5 * time.Minute)},
		"שלום עולם.txt": {Size: 12 << 10, Mode: 0o644, ModTime: ago(3 * time.Hour)},
		"Привет мир.md": {Size: 3 << 19, Mode: 0o600, ModTime: ago(22 * day)},
		"日本語のファイル名がとても長いです.txt": {Size: 88 << 20, Mode: 0o644, ModTime: ago(100 * day)},
		"🎉 party plan.md": {Size: 42 << 28, Mode: 0o644, ModTime: ago(800 * day)},
		"a-very-long-file-name-that-needs-the-middle-cut.go": {Size: 512, Mode: 0o644, ModTime: ago(30 * time.Second)},
		"run.sh":   {Size: 2 << 10, Mode: fs.ModeSetuid | 0o755, ModTime: ago(day + time.Hour)},
		"latest":   {Size: 9, Mode: fs.ModeSymlink | 0o777, ModTime: ago(2 * day), IsSymlink: true, LinkTarget: "src/main.go"},
		"dangling": {Size: 7, Mode: fs.ModeSymlink | 0o777, ModTime: ago(9 * day), IsSymlink: true, BrokenLink: true, LinkTarget: "../gone"},
	} {
		if name == "src" {
			m.IsDir = true
		}
		s.meta[dir+name] = m
	}
	return s
}

// Stat describes a directory, for the time of "..".
func (s *fixtureFS) Stat(p string) (fs.FileInfo, error) {
	return fixtureInfo{name: path.Base(p)}, nil
}

// fixtureInfo is a directory of fixtureFS.
type fixtureInfo struct{ name string }

func (i fixtureInfo) Name() string       { return i.name }
func (i fixtureInfo) Size() int64        { return 4096 }
func (i fixtureInfo) Mode() fs.FileMode  { return fs.ModeDir | 0o755 }
func (i fixtureInfo) ModTime() time.Time { return goldenTime }
func (i fixtureInfo) IsDir() bool        { return true }
func (i fixtureInfo) Sys() any           { return nil }

// fixtureHome is the tree most snapshots show: a project with names in several scripts.
func fixtureHome() *fixtureFS {
	return newFixtureFS(
		map[string]string{
			"/home/user/projects/docs/readme.md":  "# Docs\n",
			"/home/user/projects/src/main.go":     "package main\n",
			"/home/user/projects/locked/secret":   "",
			"/home/user/projects/notes.txt":       "Twin notes\n\nCopy goes from the active pane to the other one.\nA long line that the preview has to wrap, because it is wider than the pane it is shown in.\n",
			"/home/user/projects/go.mod":          "module example\n",
			"/home/user/projects/שלום עולם.txt":   "Hebrew",
			"/home/user/projects/Привет мир.md":   "Russian",
			"/home/user/projects/日本語のファイル.txt":    "Japanese",
			"/home/user/projects/🎉 party plan.md": "Emoji",
			"/home/user/backup/notes.txt":         "old notes\n",
			"/home/user/backup/2025/report.pdf":   "%PDF",
		},
		"/home/user/projects/locked",
	)
}

// fixtureCode is a folder of files the preview highlights or renders: Go, Markdown and
// JSON, for the snapshots of the viewer and quick view.
func fixtureCode() *fixtureFS {
	return newFixtureFS(map[string]string{
		"/home/user/code/main.go": "package main\n\nimport \"fmt\"\n\n// greet says hello, in Hebrew too: שלום\nfunc greet(name string) string {\n\treturn fmt.Sprintf(\"hello, %s (%d)\", name, 42)\n}\n",
		"/home/user/code/README.md": "# Twin\n\nA *two-pane* file manager, with **previews**. See [the docs](https://example.com/docs) or run `twin --help`.\n\n" +
			"## Keys\n\n- F3 views a file\n- Ctrl+Q shows quick view\n\n```sh\ngo build .\n```\n\n> Colours come from the theme.\n",
		"/home/user/code/data.json": `{"name":"twin","version":2,"tags":["tui","go"],"stable":true,"parent":null}`,
		"/home/user/other/x":        "",
	})
}

// codeViews are the viewer and quick view on each file of fixtureCode.
var codeViews = []struct {
	name, file string
	keys       []tea.Msg
}{
	{"view_go", "main.go", []tea.Msg{press(tea.KeyF3)}},
	{"view_markdown", "README.md", []tea.Msg{press(tea.KeyF3)}},
	{"view_json", "data.json", []tea.Msg{press(tea.KeyF3)}},
	{"quick_view_go", "main.go", []tea.Msg{ctrlQ}},
	{"quick_view_markdown", "README.md", []tea.Msg{ctrlQ}},
	{"quick_view_json", "data.json", []tea.Msg{ctrlQ}},
}

// codeView is m, on fixtureCode, with the cursor on name and keys pressed.
func codeView(t *testing.T, width, height int, name string, keys []tea.Msg) model {
	t.Helper()
	m := cursorTo(t, goldenModel(t, width, height, fixtureCode(), "/home/user/code", "/home/user/other"), name)
	for _, k := range keys {
		m = send(t, m, k)
	}
	return m
}

// The viewer and quick view on code, Markdown and JSON, plain and in colour, and the
// viewer with its keys: raw, and lines cut.
func TestGoldenPreviews(t *testing.T) {
	for _, v := range codeViews {
		t.Run(v.name, func(t *testing.T) {
			golden.RequireEqual(t, frame(codeView(t, 80, 24, v.file, v.keys)))
		})
		t.Run(v.name+"_ansi", func(t *testing.T) {
			golden.RequireEqual(t, codeView(t, 80, 24, v.file, v.keys).render()+"\n")
		})
	}
	for _, v := range []struct {
		name, file    string
		width, height int
		keys          []tea.Msg
	}{
		{"view_markdown_raw", "README.md", 80, 24, []tea.Msg{press(tea.KeyF3), key('r')}},
		{"view_go_cut", "main.go", 80, 24, []tea.Msg{press(tea.KeyF3), key('w')}},
		{"view_markdown_narrow", "README.md", 50, 20, []tea.Msg{press(tea.KeyF3)}},
		{"quick_view_go_focused", "main.go", 80, 16, []tea.Msg{ctrlQ, press(tea.KeyTab), key('w')}},
		{"view_go_tiny", "main.go", 20, 5, []tea.Msg{press(tea.KeyF3)}},
		{"quick_view_markdown_tiny", "README.md", 20, 5, []tea.Msg{ctrlQ}},
	} {
		t.Run(v.name, func(t *testing.T) {
			golden.RequireEqual(t, frame(codeView(t, v.width, v.height, v.file, v.keys)))
		})
	}
}

// goldenModel is a model on a width×height terminal with the left pane, active, on left
// and the right pane on right, both of src and loaded.
func goldenModel(t *testing.T, width, height int, src Source, left, right string) model {
	t.Helper()
	m := newModel(left, right)
	m.now = goldenNow
	m.leftPane = newPane(0, src, left)
	m.leftPane.active = true
	m.rightPane = newPane(1, src, right)
	m = send(t, m, tea.WindowSizeMsg{Width: width, Height: height})
	return send(t, m, m.Init()())
}

// frame is the screen of m as plain text, as a terminal of its size shows it: lines past
// its height and cells past its width are cut, and spaces at the end of a line dropped.
//
// Every frame taken here is also read as a grid of cells, as the GUI draws it
// (internal/cellgrid): the grid must hold this very text, leave nothing of the frame out
// and give every cluster the columns ansi.StringWidth gives it, so every snapshot proves
// the window shows what the terminal does, in the same columns. It panics otherwise,
// there being no test to fail here.
func frame(m model) string {
	raw := m.render()
	lines := strings.Split(ansi.Strip(raw), "\n")
	if m.height > 0 && len(lines) > m.height {
		lines = lines[:m.height]
	}
	var s strings.Builder
	for _, line := range lines {
		if m.width > 0 {
			line = ansi.Truncate(line, m.width, "")
		}
		s.WriteString(strings.TrimRight(line, " ") + "\n")
	}
	w, h := m.width, m.height
	if w <= 0 || h <= 0 { // Not cut above: the size the frame fills
		w, h = lipgloss.Width(raw), lipgloss.Height(raw)
	}
	grid := cellgrid.Parse(raw, w, h)
	if got, want := strings.TrimRight(grid.Plain(), "\n"), strings.TrimRight(s.String(), "\n"); got != want || grid.Skipped != 0 {
		panic(fmt.Sprintf("the cell grid of a %d×%d frame left %d things out and reads\n%s\nwant\n%s", w, h, grid.Skipped, got, want))
	}
	for y := range grid.Height() {
		for x, c := range grid.Row(y) {
			if !c.Continuation() && int(c.Width) != ansi.StringWidth(c.Text) {
				panic(fmt.Sprintf("the cell grid of a %d×%d frame gives %q %d columns at row %d, column %d, and ansi.StringWidth %d", w, h, c.Text, c.Width, y, x, ansi.StringWidth(c.Text)))
			}
		}
	}
	return s.String()
}

// longTempDir returns a new empty local directory whose path ends in a name longer than
// any pane: a header shortens it to its first letter, and a snapshot that takes its parent
// for the home shows the same path on every machine ("~/x/src").
func longTempDir(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), strings.Repeat("x", 120))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

// fixLocal gives the files under dir, and dir itself, the modes and times of the fixtures,
// so that the status bar does not depend on the umask or the clock.
func fixLocal(t *testing.T, dir string) {
	t.Helper()
	var paths []string
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if d.IsDir() {
			mode = 0o755
		}
		paths = append(paths, p)
		return os.Chmod(p, mode)
	})
	if err != nil {
		t.Fatal(err)
	}
	for i := len(paths) - 1; i >= 0; i-- { // Children first: changing them touches the parent
		if err := os.Chtimes(paths[i], goldenTime, goldenTime); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGoldenStartupANSI(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	golden.RequireEqual(t, m.render()+"\n")
}

// The command line's prompt and text in colour.
func TestGoldenCmdlineANSI(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, key(':'))
	m = send(t, m, tea.PasteMsg{Content: "ls -la | less"})
	golden.RequireEqual(t, m.render()+"\n")
}

// The insert menu's letters in colour.
func TestGoldenInsertMenuANSI(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, ctrl('x'))
	golden.RequireEqual(t, m.render()+"\n")
}

// columnKeys select a file and leave the cursor on another one; briefKeys do the same in
// Brief mode, with the cursor in the second column.
var (
	columnKeys = []tea.Msg{press(tea.KeyDown), press(tea.KeyDown), press(tea.KeyInsert)}
	briefKeys  = []tea.Msg{alt('t'), press(tea.KeyDown), press(tea.KeyDown), press(tea.KeyInsert), press(tea.KeyDown), press(tea.KeyDown), press(tea.KeyDown)}
)

// The colours of the columns: the size heat scale, the age gradient, a broken link.
func TestGoldenColumnsANSI(t *testing.T) {
	m := goldenModel(t, 120, 20, fixtureColumns(), "/home/user/mix", "/home/user/other")
	golden.RequireEqual(t, m.render()+"\n")
}

// withIcons turns the icons on, as [view] icons = "nerd" does.
func withIcons(_ *testing.T, m model) model {
	m.cfg.View.Icons = "nerd"
	return m
}

// Icons and the colours of LS_COLORS (dircolors' defaults), with a selection and the
// cursor on a directory, which keeps LS_COLORS' blue on the bar where it reads.
func TestGoldenIconsLSColorsANSI(t *testing.T) {
	m := goldenModel(t, 120, 20, fixtureColumns(), "/home/user/mix", "/home/user/other")
	m.env.lsColors = dircolorsFixture(t)
	m.cfg.View.Icons = "nerd"
	m.cfg.Theme.LSColors = true
	m.restyle()
	for _, msg := range columnKeys {
		m = send(t, m, msg)
	}
	golden.RequireEqual(t, m.render()+"\n")
}

func TestGolden(t *testing.T) {
	const projects, backup = "/home/user/projects", "/home/user/backup"
	tests := []struct {
		name          string
		width, height int
		src           func() *fixtureFS
		left, right   string
		keys          []tea.Msg
		setup         func(t *testing.T, m model) model
	}{
		{name: "startup", width: 80, height: 24},
		{name: "tiny_20x5", width: 20, height: 5},
		{name: "tiny_1x1", width: 1, height: 1},
		{name: "odd_width_85", width: 85, height: 24},
		{name: "keybar_120", width: 120, height: 30, keys: []tea.Msg{press(tea.KeyEnd)}},
		{name: "keybar_40", width: 40, height: 12},
		{name: "palette", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyF9)}},
		{name: "palette_query", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyF9), key('c'), key('o'), key('p')}},
		{name: "palette_disabled", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyF9), key('d'), key('e'), key('l'), press(tea.KeyEnter)}},
		{name: "palette_narrow", width: 40, height: 12, keys: []tea.Msg{press(tea.KeyF9)}},
		{name: "help", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyF1)}},
		{name: "help_scrolled", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyF1), press(tea.KeyEnd)}},
		{name: "help_narrow", width: 40, height: 16, keys: []tea.Msg{press(tea.KeyF1)}},
		{name: "cursor_on_file", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyEnd)}},
		{name: "right_pane_active", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyTab), press(tea.KeyDown)}},
		{name: "quick_search", width: 80, height: 24, keys: []tea.Msg{key('g'), key('o')}},
		// The command line: a line in the status bar after the active pane's folder; a line
		// wider than the bar scrolls; a paste of two lines is refused with a note.
		{name: "cmdline", width: 80, height: 24, keys: []tea.Msg{key(':'), tea.PasteMsg{Content: "make -j8 && ./twin 'Привет мир.md' 日本語"}}},
		{name: "cmdline_long", width: 80, height: 24, keys: []tea.Msg{key(':'), tea.PasteMsg{Content: "for f in *.txt; do printf '%s\\n' \"$f\"; wc -l -- \"$f\"; done | sort -n | tail -3 # end"}}},
		{name: "cmdline_narrow", width: 30, height: 8, keys: []tea.Msg{key(':'), tea.PasteMsg{Content: "git status --short"}}},
		{name: "cmdline_tiny_20x5", width: 20, height: 5, keys: []tea.Msg{key(':'), tea.PasteMsg{Content: "ls -la"}}},
		{name: "cmdline_paste_refused", width: 80, height: 24, keys: []tea.Msg{key(':'), tea.PasteMsg{Content: "echo a\necho b"}}},
		{name: "cmdline_right_pane", width: 80, height: 24, keys: []tea.Msg{alt('x'), press(tea.KeyTab), key('l'), key('s')}},
		// The insert menu (Ctrl+X) in the command line's place; cut to a narrow bar.
		{name: "insert_menu", width: 80, height: 24, keys: []tea.Msg{key(':'), tea.PasteMsg{Content: "cp -t "}, ctrl('x')}},
		// An insertion refused inside a quote: the line makes room for the note.
		{name: "cmdline_insert_refused", width: 80, height: 24, keys: []tea.Msg{key(':'), tea.PasteMsg{Content: "for f in *.txt; do printf '%s\\n' \"$f\"; done; echo 'abc"}, tea.KeyPressMsg{Code: tea.KeyEnter, Mod: tea.ModAlt}}},
		{name: "insert_menu_tiny_20x5", width: 20, height: 5, keys: []tea.Msg{ctrl('x')}},
		{name: "insert_menu_narrow", width: 30, height: 8, keys: []tea.Msg{ctrl('x')}},
		{name: "cmdline_history", width: 80, height: 24, setup: func(t *testing.T, m model) model {
			for _, line := range []string{"go test ./...", "make -j8", "echo 'שלום עולם'"} {
				if _, err := m.cmdHistory.record(line); err != nil {
					t.Fatal(err)
				}
			}
			return runAction(t, m, "command_history")
		}},
		{name: "favorites", width: 80, height: 24, keys: []tea.Msg{alt('f')}, setup: func(t *testing.T, m model) model {
			fakeMounts(t, `/run/media/user/USB\040STICK`) // As /proc/mounts escapes a space
			m.favorites = []string{"/home/user", projects, "/home/user/Downloads"}
			return m
		}},
		{name: "favorites_narrow", width: 40, height: 24, keys: []tea.Msg{alt('f')}, setup: func(t *testing.T, m model) model {
			fakeMounts(t, `/run/media/user/USB\040STICK`)
			m.favorites = []string{"/home/user", projects, "/home/user/Downloads"}
			return m
		}},
		// The drive picker (Alt+F1, Alt+F2) in place of the pane it is for: the drives by disk,
		// the ssh hosts; the narrow one drops the columns, the tiny one keeps from panicking.
		{name: "drives", width: 100, height: 26, keys: []tea.Msg{altF1, press(tea.KeyDown)}, setup: drivePickerFixture},
		{name: "drives_right", width: 80, height: 24, keys: []tea.Msg{altF2, press(tea.KeyEnd)}, setup: drivePickerFixture},
		{name: "drives_narrow", width: 50, height: 20, keys: []tea.Msg{altF1}, setup: drivePickerFixture},
		{name: "drives_tiny_20x5", width: 20, height: 5, keys: []tea.Msg{altF1}, setup: drivePickerFixture},
		{name: "drives_ascii", width: 80, height: 24, keys: []tea.Msg{altF1, key('p')}, setup: func(t *testing.T, m model) model {
			m.env.asciiOnly = true
			return drivePickerFixture(t, m)
		}},
		{name: "drives_no_lsblk", width: 80, height: 16, keys: []tea.Msg{altF1}, setup: func(t *testing.T, m model) model {
			fakeMounts(t, "/run/media/user/USB", "/mnt/backup")
			(&fakeDrives{missing: map[string]bool{"lsblk": true}}).install(t)
			pickerHome(t, "")
			return m
		}},
		// The Connect dialog (Alt+S): the field and what it connects to, the recent targets,
		// the config's hosts narrowed down by what is typed, a pick; narrow and tiny.
		{name: "connect", width: 80, height: 24, keys: []tea.Msg{alt('s')}, setup: connectFixture},
		{name: "connect_typed", width: 80, height: 24, keys: []tea.Msg{alt('s'), key('w'), key('e')}, setup: connectFixture},
		{name: "connect_picked", width: 100, height: 20, keys: []tea.Msg{alt('s'), press(tea.KeyDown)}, setup: connectFixture},
		{name: "connect_note", width: 80, height: 16, keys: []tea.Msg{alt('s'), key('@'), press(tea.KeyEnter)}, setup: connectFixture},
		{name: "connect_narrow", width: 40, height: 12, keys: []tea.Msg{alt('s')}, setup: connectFixture},
		{name: "connect_tiny_20x5", width: 20, height: 5, keys: []tea.Msg{alt('s')}, setup: connectFixture},
		{name: "error_log", width: 80, height: 24, setup: func(t *testing.T, m model) model {
			m = cursorTo(t, m, "locked")
			m = send(t, m, press(tea.KeyEnter)) // Cannot be listed: an error
			m = send(t, m, alt('l'))
			for i := range m.errLog {
				m.errLog[i].time = goldenTime
			}
			return m
		}},
		{name: "error_log_empty", width: 80, height: 24, keys: []tea.Msg{alt('l')}},
		{name: "preview", width: 80, height: 24, setup: func(t *testing.T, m model) model {
			return send(t, cursorTo(t, m, "notes.txt"), alt('v'))
		}},
		// Quick view and info in place of the inactive pane (see panel.go).
		{name: "quick_view", width: 80, height: 24, setup: func(t *testing.T, m model) model {
			return send(t, cursorTo(t, m, "notes.txt"), ctrlQ)
		}},
		{name: "quick_view_folder", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyDown), ctrlQ}},
		{name: "quick_view_focused", width: 80, height: 10, setup: func(t *testing.T, m model) model {
			m = send(t, cursorTo(t, m, "notes.txt"), ctrlQ)
			return send(t, send(t, m, press(tea.KeyTab)), press(tea.KeyDown))
		}},
		{name: "quick_view_right_active", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyTab), press(tea.KeyEnd), ctrlQ}},
		{name: "quick_view_narrow", width: 40, height: 12, setup: func(t *testing.T, m model) model {
			return send(t, cursorTo(t, m, "notes.txt"), ctrlQ)
		}},
		{name: "quick_view_tiny_20x5", width: 20, height: 5, setup: func(t *testing.T, m model) model {
			return send(t, cursorTo(t, m, "notes.txt"), ctrlQ)
		}},
		{name: "info", width: 80, height: 24, setup: func(t *testing.T, m model) model {
			return send(t, cursorTo(t, m, "שלום עולם.txt"), ctrlL)
		}},
		{name: "info_narrow", width: 40, height: 16, setup: func(t *testing.T, m model) model {
			return send(t, cursorTo(t, m, "日本語のファイル.txt"), ctrlL)
		}},
		{name: "info_parent", width: 80, height: 24, keys: []tea.Msg{ctrlL}},
		{name: "unicode_names", width: 80, height: 24, setup: func(t *testing.T, m model) model {
			return cursorTo(t, m, "שלום עולם.txt")
		}},
		{name: "unicode_names_narrow", width: 40, height: 16, setup: func(t *testing.T, m model) model {
			return cursorTo(t, m, "日本語のファイル.txt")
		}},
		{
			name: "long_names", width: 80, height: 24,
			src: func() *fixtureFS {
				return newFixtureFS(map[string]string{
					"/data/a file name that is much longer than the pane it is listed in.tar.gz": "",
					"/data/another-directory-with-a-name-that-goes-on-and-on-and-on/x":           "",
					"/data/שם קובץ ארוך מאוד בעברית שלא נכנס בחלונית אחת בשום אופן.txt":          "",
					"/data/とても長い日本語のファイル名がここにありますとても長い日本語のファイル名.txt":                             "",
					"/data/short.txt": "",
				})
			},
			left: "/data", right: "/data",
			setup: func(t *testing.T, m model) model {
				return send(t, m, press(tea.KeyEnd))
			},
		},
		// Full mode drops the columns from the right as the panes narrow: all of them, then
		// no permissions, then the size only.
		{name: "full_120", width: 120, height: 20, src: fixtureColumns, left: "/home/user/mix", right: "/home/user/other", keys: columnKeys},
		{name: "full_80", width: 80, height: 20, src: fixtureColumns, left: "/home/user/mix", right: "/home/user/other", keys: columnKeys},
		{name: "full_50", width: 50, height: 20, src: fixtureColumns, left: "/home/user/mix", right: "/home/user/other", keys: columnKeys},
		// Brief mode in the left pane, in three, two and one columns.
		{name: "brief_120", width: 120, height: 12, src: fixtureColumns, left: "/home/user/mix", right: "/home/user/mix", keys: briefKeys},
		{name: "brief_80", width: 80, height: 12, src: fixtureColumns, left: "/home/user/mix", right: "/home/user/mix", keys: briefKeys},
		{name: "brief_50", width: 50, height: 12, src: fixtureColumns, left: "/home/user/mix", right: "/home/user/mix", keys: briefKeys},
		// Icons in front of the names, in both modes, and on a tiny terminal.
		{name: "icons_full_80", width: 80, height: 20, src: fixtureColumns, left: "/home/user/mix", right: "/home/user/other", keys: columnKeys, setup: withIcons},
		{name: "icons_full_50", width: 50, height: 20, src: fixtureColumns, left: "/home/user/mix", right: "/home/user/other", keys: columnKeys, setup: withIcons},
		{name: "icons_brief_80", width: 80, height: 12, src: fixtureColumns, left: "/home/user/mix", right: "/home/user/mix", keys: briefKeys, setup: withIcons},
		{name: "icons_startup", width: 80, height: 24, setup: withIcons},
		// The tc preset: the key bar keeps its F-keys, the palette lists the preset's keys.
		{name: "keybar_tc_120", width: 120, height: 30, setup: withPreset("tc")},
		{name: "palette_tc", width: 120, height: 80, keys: []tea.Msg{press(tea.KeyF9)}, setup: withPreset("tc")},
		// The vim preset: the palette lists the letters, j moves without searching, "/"
		// opens the search and the letters type into it.
		{name: "palette_vim", width: 120, height: 90, keys: []tea.Msg{press(tea.KeyF9)}, setup: withPreset("vim")},
		{name: "vim_moves", width: 80, height: 24, keys: []tea.Msg{key('j'), key('j'), key('x')}, setup: withPreset("vim")},
		{name: "vim_search", width: 80, height: 24, keys: []tea.Msg{key('/'), key('l'), key('o')}, setup: withPreset("vim")},
		{name: "help_vim", width: 120, height: 30, keys: []tea.Msg{press(tea.KeyF1), press(tea.KeyDown), press(tea.KeyDown), press(tea.KeyDown), press(tea.KeyDown), press(tea.KeyDown), press(tea.KeyDown)}, setup: withPreset("vim")},
		{name: "vim_tiny_20x5", width: 20, height: 5, keys: []tea.Msg{key('G'), ctrl('u')}, setup: withPreset("vim")},
		// swap_panes at an odd width: the panes trade sides, the right one a cell wider.
		{name: "swap_panes_85", width: 85, height: 24, keys: []tea.Msg{press(tea.KeyEnd), ctrl('u')}, setup: withPreset("mc")},
		// quick_search open with nothing typed yet.
		{name: "quick_search_open", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyF9), key('q'), key('u'), key('i'), key('c'), key('k'), key(' '), key('s'), key('e'), press(tea.KeyEnter)}},
		{name: "icons_tiny_20x5", width: 20, height: 5, setup: withIcons},
		{
			name: "long_path", width: 80, height: 24,
			src: func() *fixtureFS {
				return newFixtureFS(map[string]string{
					"/home/user/projects/a/very/deeply/nested/directory/structure/that/does/not/fit/in/the/pane/file.txt": "",
					"/home/user/מסמכים/日本語/emoji 🎉/and a long name to push it past the pane/file.txt":                     "",
				})
			},
			left:  "/home/user/projects/a/very/deeply/nested/directory/structure/that/does/not/fit/in/the/pane",
			right: "/home/user/מסמכים/日本語/emoji 🎉/and a long name to push it past the pane",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src, left, right := fixtureHome(), projects, backup
			if tt.src != nil {
				src, left, right = tt.src(), tt.left, tt.right
			}
			m := goldenModel(t, tt.width, tt.height, src, left, right)
			if tt.setup != nil {
				m = tt.setup(t, m)
			}
			for _, msg := range tt.keys {
				m = send(t, m, msg)
			}
			golden.RequireEqual(t, frame(m))
		})
	}
}

// The prompts that work on the local filesystem only, which then has to look the same on
// every machine.
func TestGoldenLocal(t *testing.T) {
	// The conflict dialog: a file newer and larger than the one it would replace, with a
	// long name in two scripts, and another conflict after it, at three widths; a folder
	// onto a folder; a file onto a folder; a new name refused.
	conflictKeys := []tea.Msg{press(tea.KeyDown), press(tea.KeyInsert), press(tea.KeyInsert), press(tea.KeyInsert), alt('c')}
	for _, tt := range []struct {
		name          string
		width, height int
		src, dst      []string // Files, and folders ending in "/"
		keys          []tea.Msg
		ansi          bool
	}{
		{name: "conflict_dialog_120", width: 120, height: 30},
		{name: "conflict_dialog_80", width: 80, height: 24},
		{name: "conflict_dialog_50", width: 50, height: 24},
		{name: "conflict_dialog_ansi", width: 80, height: 24, ansi: true},
		{name: "conflict_dialog_all", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyTab)}},
		{name: "conflict_dialog_rename", width: 80, height: 24, keys: []tea.Msg{key('r'), tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl}, tea.PasteMsg{Content: "zeta.txt"}, press(tea.KeyEnter)}},
		{name: "conflict_dialog_merge", width: 80, height: 24, src: []string{"photos/"}, dst: []string{"photos/"}},
		{name: "conflict_dialog_clash", width: 80, height: 24, src: []string{"notes"}, dst: []string{"notes/"}},
		{name: "conflict_dialog_tiny", width: 20, height: 5},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := longTempDir(t)
			mkdirs(t, base, "src", "dst")
			srcDir, dstDir := filepath.Join(base, "src"), filepath.Join(base, "dst")
			report := "Annual report — Отчёт за 2026 год.pdf"
			keys := conflictKeys
			if tt.src == nil {
				writeFiles(t, srcDir, strings.Repeat("new ", 600), report, "b.txt", "zeta.txt")
				writeFiles(t, dstDir, strings.Repeat("old ", 25), report, "zeta.txt")
			} else {
				for _, name := range tt.src {
					if dir, ok := strings.CutSuffix(name, "/"); ok {
						mkdirs(t, srcDir, dir)
					} else {
						writeFiles(t, srcDir, "new", name)
					}
				}
				for _, name := range tt.dst {
					if dir, ok := strings.CutSuffix(name, "/"); ok {
						mkdirs(t, dstDir, dir)
					} else {
						writeFiles(t, dstDir, "old", name)
					}
				}
				keys = []tea.Msg{press(tea.KeyDown), alt('c')}
			}
			fixLocal(t, base)
			if tt.src == nil { // The report at the destination is older
				older := goldenTime.Add(-72 * time.Hour)
				if err := os.Chtimes(filepath.Join(dstDir, report), older, older); err != nil {
					t.Fatal(err)
				}
			}
			m := newTestModel(t, srcDir, dstDir)
			m.home = filepath.Dir(base)
			m = send(t, m, tea.WindowSizeMsg{Width: tt.width, Height: tt.height})
			for _, msg := range append(slices.Clone(keys), tt.keys...) {
				m = send(t, m, msg)
			}
			if _, ok := top(m).(conflictModal); !ok {
				t.Fatalf("no conflict dialog, got %T", top(m))
			}
			if tt.ansi {
				golden.RequireEqual(t, m.render()+"\n")
				return
			}
			golden.RequireEqual(t, frame(m))
		})
	}

	t.Run("conflict_prompt", func(t *testing.T) {
		base := longTempDir(t)
		mkdirs(t, base, "src", "dst")
		writeFiles(t, filepath.Join(base, "src"), "new", "a", "b")
		writeFiles(t, filepath.Join(base, "dst"), "old", "b")
		fixLocal(t, base)
		m := newTestModel(t, filepath.Join(base, "src"), filepath.Join(base, "dst"))
		m.home = filepath.Dir(base) // The headers start at "~", wherever the temporary directory is
		m = send(t, m, press(tea.KeyDown))
		m = send(t, m, press(tea.KeyInsert))
		m = send(t, m, press(tea.KeyInsert))
		m = send(t, m, alt('c'))
		if _, ok := top(m).(conflictModal); !ok {
			t.Fatalf("no conflict prompt, got %T", top(m))
		}
		golden.RequireEqual(t, frame(m))
	})

	// The multi-rename dialog: names in several scripts, a counter, one name taken by an
	// entry outside the batch; at three widths.
	for _, size := range [][2]int{{80, 24}, {50, 24}, {120, 30}, {20, 5}} {
		t.Run(fmt.Sprintf("multi_rename_%dx%d", size[0], size[1]), func(t *testing.T) {
			base := longTempDir(t)
			mkdirs(t, base, "work/photos")
			work := filepath.Join(base, "work")
			writeFiles(t, work, "x", "Annual report — Отчёт за 2026 год.pdf", "שלום עולם.txt", "日本語のファイル.txt", "🎉 party plan.md", "notes.txt", "photos_01")
			fixLocal(t, base)
			m := newTestModel(t, work, work)
			m.home = filepath.Dir(base)
			m = send(t, m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
			m = selectAll(m)
			m = cursorTo(t, m, "photos_01")
			m.leftPane.toggleSelection() // Not in the batch: its name is taken
			m = cursorTo(t, m, "notes.txt")
			m = send(t, m, ctrl('m'))
			m = send(t, m, tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl})
			m = typeText(t, m, "[N1-8]_[C]")
			m = send(t, m, press(tea.KeyTab))
			m = send(t, m, press(tea.KeyTab))
			m = typeText(t, m, "notes")
			m = send(t, m, press(tea.KeyTab))
			m = typeText(t, m, "Notes")
			for range mrWidth - mrReplace {
				m = send(t, m, press(tea.KeyTab))
			}
			m = send(t, m, press(tea.KeyBackspace))
			m = typeText(t, m, "2")
			if _, ok := top(m).(multiRenameModal); !ok {
				t.Fatalf("no dialog, got %T", top(m))
			}
			golden.RequireEqual(t, frame(m))
		})
	}

	// Permissions and Owner (palette only): on a file, on two files of different modes,
	// recursive on a folder with the files' grid shown, and in a tiny terminal.
	for _, tt := range []struct {
		name, action  string
		width, height int
		select_       []string // Selected, else the cursor on the first
		keys          []tea.Msg
	}{
		{name: "chmod_dialog", action: "chmod", width: 80, height: 24, select_: []string{"a.txt"}},
		{name: "chmod_dialog_mixed", action: "chmod", width: 80, height: 24, select_: []string{"a.txt", "run.sh"}},
		{name: "chmod_dialog_recursive", action: "chmod", width: 80, height: 24, select_: []string{"photos"}, keys: []tea.Msg{key('r'), press(tea.KeyTab)}},
		{name: "chmod_dialog_tiny", action: "chmod", width: 20, height: 5, select_: []string{"a.txt"}},
		{name: "chown_dialog", action: "chown", width: 80, height: 24, select_: []string{"photos"}},
		{name: "chown_dialog_tiny", action: "chown", width: 20, height: 5, select_: []string{"photos"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := longTempDir(t)
			mkdirs(t, base, "src/photos", "dst")
			srcDir := filepath.Join(base, "src")
			writeFiles(t, srcDir, "text", "a.txt", "run.sh")
			fixLocal(t, base)
			if err := os.Chmod(filepath.Join(srcDir, "run.sh"), 0o755); err != nil {
				t.Fatal(err)
			}
			m := newTestModel(t, srcDir, filepath.Join(base, "dst"))
			m.home = filepath.Dir(base)
			m = send(t, m, tea.WindowSizeMsg{Width: tt.width, Height: tt.height})
			if len(tt.select_) == 1 {
				m = cursorTo(t, m, tt.select_[0])
			} else {
				for _, name := range tt.select_ {
					m = send(t, cursorTo(t, m, name), press(tea.KeyInsert))
				}
			}
			m = runAction(t, m, tt.action)
			for _, msg := range tt.keys {
				m = send(t, m, msg)
			}
			switch top(m).(type) {
			case chmodModal, chownModal:
			default:
				t.Fatalf("no dialog, got %T; log %q", top(m), logText(m))
			}
			golden.RequireEqual(t, frame(m))
		})
	}

	// The user menu: entries with keys and without, a title too long for the box, a name
	// in two scripts; at three sizes, with nothing that applies, and with no entries.
	menu := []menuEntry{
		{Title: "Compress to .tar.gz", Key: "c", Command: "tar czf %f.tar.gz %s"},
		{Title: "Extract here", Key: "x", Command: "tar xf %f", When: "*.tar.gz"},
		{Title: "Show in the other pane's directory listing with every detail it has", Key: "日", Command: "ls -la %D"},
		{Title: "Disk usage", Command: "du -sh %s", Confirm: true},
		{Title: "Only for folders", Command: "ls %f", When: whenDir},
	}
	for _, tt := range []struct {
		name          string
		width, height int
		menu          []menuEntry
		keys          []tea.Msg
	}{
		{name: "user_menu_80", width: 80, height: 24, menu: menu, keys: []tea.Msg{press(tea.KeyDown)}},
		{name: "user_menu_40", width: 40, height: 16, menu: menu},
		{name: "user_menu_tiny", width: 20, height: 5, menu: menu},
		{name: "user_menu_none_applies", width: 80, height: 24, menu: menu[4:]},
		{name: "user_menu_empty", width: 80, height: 24},
		{name: "user_menu_confirm", width: 80, height: 24, menu: menu, keys: []tea.Msg{press(tea.KeyEnd), press(tea.KeyEnter)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := longTempDir(t)
			mkdirs(t, base, "work")
			writeFiles(t, filepath.Join(base, "work"), "x", "Annual report — Отчёт за 2026 год.pdf", "notes.txt")
			fixLocal(t, base)
			m := newTestModel(t, filepath.Join(base, "work"), filepath.Join(base, "work"))
			m.home = filepath.Dir(base)
			m.cfg.Menu = tt.menu
			m = send(t, m, tea.WindowSizeMsg{Width: tt.width, Height: tt.height})
			m = send(t, m, press(tea.KeyDown))
			for _, msg := range append([]tea.Msg{menuKey}, tt.keys...) {
				m = send(t, m, msg)
			}
			if top(m) == nil {
				t.Fatalf("no menu; log %v", m.errLog)
			}
			golden.RequireEqual(t, frame(m))
		})
	}

	t.Run("mkdir_prompt", func(t *testing.T) {
		base := longTempDir(t)
		mkdirs(t, base, "work/sub")
		writeFiles(t, filepath.Join(base, "work"), "x", "file.txt")
		fixLocal(t, base)
		m := newTestModel(t, filepath.Join(base, "work"), filepath.Join(base, "work"))
		m.home = filepath.Dir(base)
		m = send(t, m, alt('n'))
		m = typeText(t, m, "new folder ✓")
		if _, ok := top(m).(inputModal); !ok {
			t.Fatalf("no prompt, got %T", top(m))
		}
		golden.RequireEqual(t, frame(m))
	})

	// The find dialog, filled in, and the panel of its results, the cursor on one.
	findTree := func(t *testing.T) (model, string) {
		base := longTempDir(t)
		mkdirs(t, base, "work/src/deep", "work/docs", "work/.cache")
		writeFiles(t, filepath.Join(base, "work"), "x", "main.go", "notes.txt")
		writeFiles(t, filepath.Join(base, "work", "src"), "x", "util.go", "util_test.go")
		writeFiles(t, filepath.Join(base, "work", "src", "deep"), "x", "Привет.go")
		writeFiles(t, filepath.Join(base, "work", ".cache"), "x", "hidden.go")
		fixLocal(t, base)
		m := newTestModel(t, filepath.Join(base, "work"), filepath.Join(base, "work"))
		m.home = filepath.Dir(base)
		return send(t, m, tea.WindowSizeMsg{Width: 80, Height: 24}), base
	}
	t.Run("find_dialog", func(t *testing.T) {
		m, _ := findTree(t)
		m = send(t, m, tea.KeyPressMsg{Code: tea.KeyF7, Mod: tea.ModAlt})
		m = typeText(t, m, "*.go")
		for range findRowHidden {
			m = send(t, m, press(tea.KeyTab))
		}
		if _, ok := top(m).(findModal); !ok {
			t.Fatalf("no find dialog, got %T", top(m))
		}
		golden.RequireEqual(t, frame(m))
	})
	t.Run("find_dialog_tiny", func(t *testing.T) {
		m, _ := findTree(t)
		m = send(t, m, tea.WindowSizeMsg{Width: 20, Height: 5})
		m = send(t, m, tea.KeyPressMsg{Code: tea.KeyF7, Mod: tea.ModAlt})
		if _, ok := top(m).(findModal); !ok {
			t.Fatalf("no find dialog, got %T", top(m))
		}
		golden.RequireEqual(t, frame(m))
	})
	t.Run("find_results_tiny", func(t *testing.T) {
		m, _ := findTree(t)
		m = send(t, m, tea.KeyPressMsg{Code: tea.KeyF7, Mod: tea.ModAlt})
		m = typeText(t, m, "*.go")
		m = send(t, m, press(tea.KeyEnter))
		m = send(t, m, tea.WindowSizeMsg{Width: 20, Height: 5})
		if !isSearch(m.leftPane.source) {
			t.Fatalf("no results: log %+v", m.errLog)
		}
		golden.RequireEqual(t, frame(m))
	})
	t.Run("find_results", func(t *testing.T) {
		m, _ := findTree(t)
		m = send(t, m, tea.KeyPressMsg{Code: tea.KeyF7, Mod: tea.ModAlt})
		m = typeText(t, m, "*.go")
		m = send(t, m, press(tea.KeyEnter))
		if !isSearch(m.leftPane.source) {
			t.Fatalf("no results: log %+v", m.errLog)
		}
		m = send(t, m, press(tea.KeyDown))
		m = send(t, m, press(tea.KeyDown))
		golden.RequireEqual(t, frame(m))
	})
}

// The screen never takes more than the terminal: not wider, not higher, whatever is open.
// A short terminal drops the key bar first, then the status bar.
func TestRenderFitsTheTerminal(t *testing.T) {
	states := map[string][]tea.Msg{
		"panes":     nil,
		"favorites": {alt('f')},
		"log":       {alt('l')},
		"preview":   {press(tea.KeyEnd), alt('v')},
		"search":    {key('n'), key('o')},
		"palette":   {press(tea.KeyF9), key('c')},
		"help":      {press(tea.KeyF1), press(tea.KeyEnd)},
		"brief":     {alt('t'), press(tea.KeyEnd)},
		"jobs":      {alt('j')},
		"quick":     {press(tea.KeyEnd), ctrlQ},
		"info":      {press(tea.KeyEnd), ctrlL, press(tea.KeyTab), press(tea.KeyEnd)},
	}
	for _, size := range [][2]int{{80, 24}, {85, 24}, {40, 12}, {20, 5}, {20, 4}, {20, 3}, {1, 1}} {
		for name, keys := range states {
			m := goldenModel(t, size[0], size[1], fixtureHome(), "/home/user/projects", "/home/user/backup")
			m.favorites = []string{"/home/user", "/home/user/projects"}
			for _, msg := range keys {
				m = send(t, m, msg)
			}
			screen := m.render()
			if w, h := lipgloss.Width(screen), lipgloss.Height(screen); w > size[0] || h > size[1] {
				t.Errorf("%s on %dx%d: the screen is %dx%d", name, size[0], size[1], w, h)
			}
			// With the job strip, of a line per job or a summary line.
			for set, jobs := range jobSets {
				screen := withJobs(m, jobs...).render()
				if w, h := lipgloss.Width(screen), lipgloss.Height(screen); w > size[0] || h > size[1] {
					t.Errorf("%s with %s jobs on %dx%d: the screen is %dx%d", name, set, size[0], size[1], w, h)
				}
			}
		}
	}

	bars := func(width, height int) int {
		m := goldenModel(t, width, height, fixtureHome(), "/home/user/projects", "/home/user/backup")
		return len(m.barHeights())
	}
	if n := bars(80, 24); n != 2 {
		t.Errorf("80x24 shows %d bars, want both", n)
	}
	if n := bars(20, 5); n != 1 {
		t.Errorf("20x5 shows %d bars, want the status bar only", n)
	}
	if n := bars(20, 4); n != 0 {
		t.Errorf("20x4 shows %d bars, want none", n)
	}
}

// The key bar in colour: the keys of the actions that cannot run on ".." are dimmed.
func TestGoldenKeyBarANSI(t *testing.T) {
	for _, width := range []int{40, 80, 120} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			m := goldenModel(t, width, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
			golden.RequireEqual(t, m.keyBarView()+"\n")
		})
	}
}

// withBranches turns [view] folder_branches on, as the config does, and reads the heads.
func withBranches(t *testing.T, m model) model {
	t.Helper()
	on := true
	m.cfg.View.FolderBranches = &on
	cmd := m.setFolderBranches(false)
	if cmd == nil {
		t.Fatal("no probe of the folders' heads")
	}
	return send(t, m, cmd())
}

// The branches of the folders that are tops of repositories, after their names: in Full
// mode with and without icons, in Brief mode, cut where the name leaves little room, and
// left out where it leaves less (website's is cut, repository's left out at 30).
func TestGoldenFolderBranches(t *testing.T) {
	icons := func(t *testing.T, m model) model { return withBranches(t, withIcons(t, m)) }
	for _, tt := range []struct {
		name          string
		width, height int
		keys          []tea.Msg
		setup         func(t *testing.T, m model) model
	}{
		{name: "branches_full_80", width: 80, height: 12, setup: withBranches},
		{name: "branches_icons_80", width: 80, height: 12, setup: icons},
		{name: "branches_brief_80", width: 80, height: 12, keys: []tea.Msg{alt('t')}, setup: withBranches},
		{name: "branches_icons_brief_80", width: 80, height: 12, keys: []tea.Msg{alt('t')}, setup: icons},
		{name: "branches_cut_50", width: 50, height: 12, setup: withBranches},
		{name: "branches_drop_30", width: 30, height: 12, setup: withBranches},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := tt.setup(t, goldenModel(t, tt.width, tt.height, branchesFS(), "/code", "/elsewhere"))
			for _, msg := range tt.keys {
				m = send(t, m, msg)
			}
			golden.RequireEqual(t, frame(m))
		})
	}
}

// The cursor on a folder with a branch: the name keeps its kind's colour on the bar, the
// label takes the bar's colour of a column; off the cursor, the label is dimmed.
func TestGoldenFolderBranchesANSI(t *testing.T) {
	m := withBranches(t, goldenModel(t, 80, 12, branchesFS(), "/code", "/elsewhere"))
	m = cursorTo(t, m, "twin")
	golden.RequireEqual(t, m.render()+"\n")
}

// connectFixture has two recent targets and three ssh hosts, one with every setting.
func connectFixture(t *testing.T, m model) model {
	pickerHome(t, "Host web\n  HostName web.example.org\n  User deploy\n  Port 2222\nHost nas\nHost westbox\n  HostName 10.0.0.7\n")
	m.remotes = []savedRemote{{Host: "web", Path: "/srv/www"}, {Host: "build.example.org", User: "ci", Port: 2200}}
	return m
}

// drivePickerFixture lists lsblkNew's drives and two ssh hosts, one with every setting.
func drivePickerFixture(t *testing.T, m model) model {
	(&fakeDrives{lsblk: []string{lsblkNew}}).install(t)
	pickerHome(t, "Host web\n  HostName web.example.org\n  User deploy\n  Port 2222\nHost nas\n")
	return m
}
