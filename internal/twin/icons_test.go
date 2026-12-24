package twin

import (
	"io/fs"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/charmbracelet/x/ansi"
)

func TestIconOf(t *testing.T) {
	for _, tt := range []struct {
		f    file
		want string
	}{
		{file{Name: "..", IsParent: true, IsDir: true}, iconFolder},
		{file{Name: "src", IsDir: true, Mode: fs.ModeDir | 0o755}, iconFolder},
		{file{Name: "src.go", IsDir: true}, iconFolder}, // A directory, whatever its name
		{file{Name: ".git", IsDir: true}, iconFolderGit},
		{file{Name: "Node_Modules", IsDir: true}, iconFolderNPM},
		{file{Name: "latest", IsSymlink: true}, iconLink},
		{file{Name: "main.go", IsSymlink: true}, iconLink}, // A link first, then a Go file
		{file{Name: "docs", IsSymlink: true, IsDir: true}, iconFolderLink},
		{file{Name: "gone", IsSymlink: true, BrokenLink: true}, iconLinkBroken},
		{file{Name: "twin", Mode: 0o755}, iconBinary},
		{file{Name: "run.sh", Mode: 0o755}, iconShell}, // Its extension says more than its mode
		{file{Name: "notes", Mode: 0o644}, iconFile},
		{file{Name: "main.go"}, iconGo},
		{file{Name: "MAIN.GO"}, iconGo},
		{file{Name: "lib.rs"}, iconRust},
		{file{Name: "app.py"}, iconPython},
		{file{Name: "index.js"}, iconJS},
		{file{Name: "index.tsx"}, iconTS},
		{file{Name: "notes.md"}, iconMarkdown},
		{file{Name: "data.json"}, iconJSON},
		{file{Name: "ci.yml"}, iconConfig},
		{file{Name: "config.toml"}, iconConfig},
		{file{Name: "x.c"}, iconC},
		{file{Name: "x.h"}, iconHeader},
		{file{Name: "x.cpp"}, iconCPP},
		{file{Name: "Main.java"}, iconJava},
		{file{Name: "index.html"}, iconHTML},
		{file{Name: "site.css"}, iconCSS},
		{file{Name: "photo.JPG"}, iconImage},
		{file{Name: "song.flac"}, iconAudio},
		{file{Name: "film.mkv"}, iconVideo},
		{file{Name: "backup.tar.gz"}, iconArchive},
		{file{Name: "paper.pdf"}, iconPDF},
		{file{Name: "letter.docx"}, iconWord},
		{file{Name: "notes.txt"}, iconText},
		{file{Name: ".gitignore"}, iconGit},
		{file{Name: "Makefile"}, iconMake},
		{file{Name: "GNUmakefile"}, iconMake},
		{file{Name: "Dockerfile"}, iconDocker},
		{file{Name: "Dockerfile.dev"}, iconDocker},
		{file{Name: "LICENSE"}, iconLicense},
		{file{Name: "LICENSE.md"}, iconLicense},
		{file{Name: "README"}, iconReadme},
		{file{Name: "readme.md"}, iconReadme},
		{file{Name: "go.mod"}, iconGo},
		{file{Name: "go.sum"}, iconLock},
		{file{Name: "Cargo.lock"}, iconLock},
		{file{Name: "package-lock.json"}, iconLock}, // Its name before its extension
		{file{Name: "unknown.xyz"}, iconFile},
		{file{Name: ".hidden"}, iconFile},
		{file{Name: "trailing."}, iconFile},
	} {
		if got := iconOf(tt.f); got != tt.want {
			t.Errorf("iconOf(%q) = %U, want %U", tt.f.Name, []rune(got), []rune(tt.want))
		}
	}
}

// Every icon is one character of the Private Use Area, one cell wide, so that a name with
// its icon takes the cells the columns leave it.
func TestIconsAreOneCell(t *testing.T) {
	icons := []string{iconFolder, iconFolderLink, iconLink, iconLinkBroken, iconFile, iconBinary}
	for _, m := range []map[string]string{dirIcons, nameIcons, stemIcons, extIcons} {
		for _, icon := range m {
			icons = append(icons, icon)
		}
	}
	for _, icon := range icons {
		r, size := utf8.DecodeRuneInString(icon)
		if size != len(icon) || r < 0xe000 || r > 0xf8ff && r < 0xf0000 {
			t.Errorf("icon %q is not one character of the Private Use Area", icon)
		}
		if r >= 0xf500 && r <= 0xfd46 { // nf-mdi, dropped in Nerd Fonts 3
			t.Errorf("icon %U is in the range Nerd Fonts 3 dropped", r)
		}
		if w := ansi.StringWidth(icon); w != 1 {
			t.Errorf("icon %U is %d cells wide", r, w)
		}
	}
}

func TestNerdFontTerminal(t *testing.T) {
	for _, tt := range []struct {
		env  string
		want bool
	}{
		{"TERM=xterm-kitty", true},
		{"TERM=xterm-256color KITTY_WINDOW_ID=1", true}, // kitty's own variable survives su and ssh -t
		{"TERM=tmux-256color TERM_PROGRAM=tmux KITTY_WINDOW_ID=3", true},
		{"TERM=xterm-256color TERM_PROGRAM=WezTerm", true},
		{"TERM=screen WEZTERM_PANE=0", true},
		{"TERM=xterm-ghostty", true},
		{"TERM=xterm-256color TERM_PROGRAM=ghostty", true},
		{"TERM=xterm-256color GHOSTTY_RESOURCES_DIR=/usr/share/ghostty", true},
		{"TERM=xterm-256color", false},
		{"TERM=xterm-256color TERM_PROGRAM=Apple_Terminal", false},
		{"TERM=linux", false},
		{"TERM=xterm-256color COLORTERM=truecolor VTE_VERSION=7600", false},
		{"", false},
	} {
		env := make(map[string]string)
		for kv := range strings.FieldsSeq(tt.env) {
			k, v, _ := strings.Cut(kv, "=")
			env[k] = v
		}
		getenv := func(k string) string { return env[k] }
		if got := nerdFontTerminal(getenv); got != tt.want {
			t.Errorf("%q: Nerd Font terminal %v, want %v", tt.env, got, tt.want)
		}
		if got := readTerminalEnv(getenv).nerdFont; got != tt.want {
			t.Errorf("%q: readTerminalEnv says Nerd Font %v, want %v", tt.env, got, tt.want)
		}
	}
}

// [view] icons: auto follows the terminal, nerd and none do not. A model from newModel
// knows nothing of the terminal, so its icons are off.
func TestIconsSetting(t *testing.T) {
	for _, tt := range []struct {
		setting  string
		nerdFont bool
		want     bool
	}{
		{"", false, false}, {"", true, true},
		{"auto", false, false}, {"auto", true, true},
		{"nerd", false, true}, {"nerd", true, true},
		{"none", false, false}, {"none", true, false},
	} {
		m := newModel("/a", "/b")
		m.env.nerdFont = tt.nerdFont
		m.cfg.View.Icons = tt.setting
		if got := m.listing().icons; got != tt.want {
			t.Errorf("icons = %q on a terminal with Nerd Font %v: icons %v, want %v", tt.setting, tt.nerdFont, got, tt.want)
		}
	}
	if m := newModel("/a", "/b"); m.showIcons() {
		t.Error("a test model shows icons")
	}
}

// With icons, a row draws each name after its icon, and the columns drop for the name's
// room, not the icon's.
func TestIconsInRows(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureColumns(), "/home/user/mix", "/home/user/other")
	m.cfg.View.Icons = "nerd"
	screen := frame(m)
	for _, want := range []string{iconFolder + " ..", iconFolder + " src", iconShell + " run.sh", iconLink + " latest@", iconLinkBroken + " dangling@", iconMarkdown + " Привет мир.md"} {
		if !strings.Contains(screen, want) {
			t.Errorf("no %q on the screen:\n%s", want, screen)
		}
	}

	l := listing{columns: columnNames, icons: true}
	for width := range 80 {
		cols, nameWidth := l.fitColumns(width, false)
		plainCols, plainName := fitColumns(columnNames, width, false)
		if len(cols) > len(plainCols) {
			t.Errorf("width %d: %d columns with icons, %d without", width, len(cols), len(plainCols))
		}
		if len(cols) > 0 && nameWidth < minNameWidth+iconWidth {
			t.Errorf("width %d: the name has %d cells with its icon, under %d", width, nameWidth, minNameWidth+iconWidth)
		}
		if len(cols) == len(plainCols) && nameWidth != plainName {
			t.Errorf("width %d: the same columns leave the name %d cells, not %d", width, nameWidth, plainName)
		}
	}

	// Too narrow for an icon and a cell of the name: the name alone.
	if got := nameCell(file{Name: "main.go"}, 2, true, bidiOff); got != "m…" {
		t.Errorf("nameCell in 2 cells = %q, want the name alone", got)
	}
	if got := nameCell(file{Name: "main.go"}, 4, true, bidiOff); got != iconGo+" m…" {
		t.Errorf("nameCell in 4 cells = %q", got)
	}
}
