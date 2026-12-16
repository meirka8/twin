package main

import (
	"fmt"
	"image/color"
	"io/fs"
	"os"
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
)

// dircolorsFixture is the LS_COLORS of testdata/dircolors_b.txt, the output of GNU
// coreutils 9.12's `dircolors -b` with its default database for TERM=xterm-256color.
func dircolorsFixture(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("testdata/dircolors_b.txt")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "LS_COLORS='")
	value, _, ok2 := strings.Cut(rest, "';")
	if !ok || !ok2 {
		t.Fatalf("no LS_COLORS in the fixture:\n%s", b)
	}
	return value
}

// fg and bg are the colours of a style, nil when it has none.
func fg(s lipgloss.Style) color.Color { return noneIsNil(s.GetForeground()) }
func bg(s lipgloss.Style) color.Color { return noneIsNil(s.GetBackground()) }

func noneIsNil(c color.Color) color.Color {
	if _, none := c.(lipgloss.NoColor); none {
		return nil
	}
	return c
}

func TestParseDircolorsOutput(t *testing.T) {
	ls := parseLSColors(dircolorsFixture(t))
	if ls == nil {
		t.Fatal("nothing parsed")
	}
	for _, tt := range []struct {
		key      string
		fg, bg   color.Color
		bold     bool
		suffixed bool
	}{
		{key: "di", fg: lipgloss.Blue, bold: true},
		{key: "ln", fg: lipgloss.Cyan, bold: true},
		{key: "ex", fg: lipgloss.Green, bold: true},
		{key: "pi", fg: lipgloss.Yellow, bg: lipgloss.Black},
		{key: "or", fg: lipgloss.Red, bg: lipgloss.Black, bold: true},
		{key: "su", fg: lipgloss.White, bg: lipgloss.Red},
		{key: "tw", fg: lipgloss.Black, bg: lipgloss.Green},
		{key: ".tar", fg: lipgloss.Red, bold: true, suffixed: true},
		{key: ".mp3", fg: lipgloss.Cyan, suffixed: true},
		{key: "~", fg: lipgloss.BrightBlack, suffixed: true}, // 00;90
	} {
		var st lipgloss.Style
		var ok bool
		if tt.suffixed {
			st, ok = ls.suffix("x" + tt.key)
		} else {
			st, ok = ls.types[tt.key]
		}
		if !ok {
			t.Errorf("%s: missing", tt.key)
			continue
		}
		if fg(st) != tt.fg || bg(st) != tt.bg || st.GetBold() != tt.bold {
			t.Errorf("%s: fg %v bg %v bold %v, want %v %v %v", tt.key, fg(st), bg(st), st.GetBold(), tt.fg, tt.bg, tt.bold)
		}
	}
	if len(ls.suffixes) < 100 {
		t.Errorf("%d suffixes, want the database's (well over 100)", len(ls.suffixes))
	}
	for _, key := range []string{"rs", "mi", "mh", "ca", "do"} {
		if _, ok := ls.types[key]; ok {
			t.Errorf("%s, which Twin does not use, was taken as a file type", key)
		}
	}
}

func TestParseSGR(t *testing.T) {
	for _, tt := range []struct {
		sgr       string
		fg, bg    color.Color
		bold      bool
		underline bool
		italic    bool
		err       bool
	}{
		{sgr: ""},
		{sgr: "0"},
		{sgr: "00"},
		{sgr: "01;34", fg: lipgloss.Blue, bold: true},
		{sgr: "1;0;34", fg: lipgloss.Blue}, // 0 resets what came before
		{sgr: "4;3", underline: true, italic: true},
		{sgr: "93;104", fg: lipgloss.BrightYellow, bg: lipgloss.BrightBlue},
		{sgr: "38;5;208", fg: lipgloss.Color("208")},
		{sgr: "38;5;9", fg: lipgloss.BrightRed},
		{sgr: "01;38;2;255;0;10", fg: lipgloss.Color("#ff000a"), bold: true},
		{sgr: "48;5;17;37", fg: lipgloss.White, bg: lipgloss.Color("17")},
		{sgr: "48;2;0;0;0", bg: lipgloss.Color("#000000")},
		{sgr: "31;39", fg: nil}, // 39 is the default colour again
		{sgr: "1;22", bold: false},
		{sgr: "5;6;8;31", fg: lipgloss.Red}, // Blinking and hidden text are left out
		{sgr: "38;5", err: true},
		{sgr: "38;5;256", err: true},
		{sgr: "38;2;1;2", err: true},
		{sgr: "38;2;1;2;300", err: true},
		{sgr: "38;7;1", err: true},
		{sgr: "01;3x", err: true},
		{sgr: "-1", err: true},
		{sgr: "38:5:208", err: true},
	} {
		st, err := parseSGR(tt.sgr)
		if (err != nil) != tt.err {
			t.Errorf("%q: error %v", tt.sgr, err)
			continue
		}
		if tt.err {
			continue
		}
		if fg(st) != tt.fg || bg(st) != tt.bg || st.GetBold() != tt.bold || st.GetUnderline() != tt.underline || st.GetItalic() != tt.italic {
			t.Errorf("%q: fg %v bg %v bold %v underline %v italic %v", tt.sgr, fg(st), bg(st), st.GetBold(), st.GetUnderline(), st.GetItalic())
		}
	}
}

// An entry Twin cannot read is skipped, and the others are still taken.
func TestParseLSColorsSkipsWhatItCannotRead(t *testing.T) {
	ls := parseLSColors("di=01;34:garbage:ex=xx:*.go=38;5;999:zz=01:=1:*=31:*.md=4:ln=target:fi=")
	if ls == nil {
		t.Fatal("nothing parsed")
	}
	if st, ok := ls.types["di"]; !ok || fg(st) != lipgloss.Blue {
		t.Errorf("di: %v %v", ok, fg(st))
	}
	for _, key := range []string{"ex", "zz", ""} {
		if _, ok := ls.types[key]; ok {
			t.Errorf("%q was taken", key)
		}
	}
	if _, ok := ls.suffix("main.go"); ok {
		t.Error("*.go with an impossible colour was taken")
	}
	if st, ok := ls.suffix("x.md"); !ok || !st.GetUnderline() {
		t.Error("*.md was not taken")
	}
	if len(ls.suffixes) != 1 {
		t.Errorf("suffixes %v, want *.md alone (a bare * matches nothing)", ls.suffixes)
	}
	if !ls.linkTarget {
		t.Error("ln=target was not read")
	}
	if st, ok := ls.types["fi"]; !ok || fg(st) != nil {
		t.Error("fi= is no colour, said on purpose")
	}

	for _, s := range []string{"", ":::", "garbage", "rs=0:lc=\\e[:rc=m"} {
		if ls := parseLSColors(s); ls != nil {
			t.Errorf("%q gave %+v, want nothing", s, ls)
		}
	}
}

// Files take their style as GNU ls gives it.
func TestLSColorsStyleOf(t *testing.T) {
	ls := parseLSColors(dircolorsFixture(t))
	style := func(f file) string {
		st, ok := ls.style(f)
		if !ok {
			return "none"
		}
		return strings.TrimSuffix(st.Render("x"), "\x1b[m")
	}
	sgr := func(s string) string {
		st, err := parseSGR(s)
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(st.Render("x"), "\x1b[m")
	}
	for _, tt := range []struct {
		f    file
		want string
	}{
		{file{Name: "..", IsParent: true, IsDir: true, Mode: fs.ModeDir | 0o755}, sgr("01;34")},
		{file{Name: "..", IsParent: true, IsDir: true}, sgr("01;34")}, // A source that gives it no mode
		{file{Name: "src", IsDir: true, Mode: fs.ModeDir | 0o755}, sgr("01;34")},
		{file{Name: "tmp", IsDir: true, Mode: fs.ModeDir | fs.ModeSticky | 0o777}, sgr("30;42")},
		{file{Name: "pub", IsDir: true, Mode: fs.ModeDir | 0o777}, sgr("34;42")},
		{file{Name: "st", IsDir: true, Mode: fs.ModeDir | fs.ModeSticky | 0o755}, sgr("37;44")},
		{file{Name: "x.tar", IsDir: true, Mode: fs.ModeDir | 0o755}, sgr("01;34")}, // No suffix for a directory
		{file{Name: "l", IsSymlink: true, Mode: fs.ModeSymlink | 0o777}, sgr("01;36")},
		{file{Name: "l.tar", IsSymlink: true, IsDir: true, Mode: fs.ModeSymlink | 0o777}, sgr("01;36")},
		{file{Name: "gone", IsSymlink: true, BrokenLink: true, Mode: fs.ModeSymlink | 0o777}, sgr("40;31;01")},
		{file{Name: "sudo", Mode: fs.ModeSetuid | 0o755}, sgr("37;41")},
		{file{Name: "wall", Mode: fs.ModeSetgid | 0o755}, sgr("30;43")},
		{file{Name: "run", Mode: 0o755}, sgr("01;32")},
		{file{Name: "run.tar", Mode: 0o700}, sgr("01;32")}, // ex before the suffix, as in ls
		{file{Name: "fifo", Mode: fs.ModeNamedPipe | 0o644}, sgr("40;33")},
		{file{Name: "sock", Mode: fs.ModeSocket | 0o755}, sgr("01;35")},
		{file{Name: "tty", Mode: fs.ModeDevice | fs.ModeCharDevice | 0o620}, sgr("40;33;01")},
		{file{Name: "sda", Mode: fs.ModeDevice | 0o660}, sgr("40;33;01")},
		{file{Name: "a.tar", Mode: 0o644}, sgr("01;31")},
		{file{Name: "A.TAR", Mode: 0o644}, sgr("01;31")}, // Case only counts when entries differ by it
		{file{Name: "song.flac", Mode: 0o644}, sgr("00;36")},
		{file{Name: "notes.txt", Mode: 0o644}, "none"}, // The database has no fi
	} {
		if got := style(tt.f); got != tt.want {
			t.Errorf("%s (%v): %q, want %q", tt.f.Name, tt.f.Mode, got, tt.want)
		}
	}

	// A broken link without or takes ln; with ln=target, a link takes its target's style.
	ls = parseLSColors("ln=target:di=34:*.tar=31:ex=32")
	for _, tt := range []struct {
		f    file
		want string
	}{
		{file{Name: "d", IsSymlink: true, IsDir: true, Mode: fs.ModeSymlink | 0o777}, sgr("34")},
		{file{Name: "a.tar", IsSymlink: true, Mode: fs.ModeSymlink | 0o777}, sgr("31")}, // Not ex: a link's own mode is 777
		{file{Name: "gone", IsSymlink: true, BrokenLink: true, Mode: fs.ModeSymlink | 0o777}, "none"},
	} {
		if got := style(tt.f); got != tt.want {
			t.Errorf("ln=target, %s: %q, want %q", tt.f.Name, got, tt.want)
		}
	}
	ls = parseLSColors("ln=36")
	if got := style(file{Name: "gone", IsSymlink: true, BrokenLink: true}); got != sgr("36") {
		t.Errorf("a broken link without or: %q, want ln", got)
	}
	ls = nil
	if got := style(file{Name: "x", IsDir: true}); got != "none" {
		t.Errorf("no LS_COLORS: %q", got)
	}
}

// The newest entry that matches wins, as in ls; case counts only between entries that
// differ by it alone and have different styles.
func TestLSColorsSuffixPrecedence(t *testing.T) {
	for _, tt := range []struct {
		ls, name, want string // want "" is no match
	}{
		{"*.gz=31:*.tar.gz=32", "x.tar.gz", "32"},
		{"*.tar.gz=32:*.gz=31", "x.tar.gz", "31"}, // The newest, not the longest
		{"*.tar.gz=32:*.gz=31", "x.gz", "31"},
		{"*.c=31:*.c=32", "x.c", "32"},
		{"*.JPG=31:*.jpg=32", "a.JPG", "31"}, // Different styles: each in its own case
		{"*.JPG=31:*.jpg=32", "a.jpg", "32"},
		{"*.JPG=31:*.jpg=32", "a.Jpg", ""},
		{"*.JPG=31:*.jpg=31", "a.Jpg", "31"}, // The same style: the newer in any case
		{"*.jpg=32", "A.JPG", "32"},
		{"*.jpg=32:*.JPG=31:*.jpg=33", "a.jpg", "33"},
		{"*.jpg=32:*.JPG=31:*.jpg=33", "a.JPG", "31"},
		{"*README=33:*.md=34", "README", "33"},
		{"*Makefile=35", "GNUmakefile", "35"}, // A suffix, as in ls
		{"*.ДОК=36", "x.док", ""},             // Only ASCII letters fold, as in ls
	} {
		ls := parseLSColors(tt.ls)
		st, ok := ls.suffix(tt.name)
		if tt.want == "" {
			if ok {
				t.Errorf("%s, %s: %v, want no match", tt.ls, tt.name, fg(st))
			}
			continue
		}
		want, _ := parseSGR(tt.want)
		if !ok || fg(st) != fg(want) {
			t.Errorf("%s, %s: %v, want %v", tt.ls, tt.name, fg(st), fg(want))
		}
	}
}

// An uncoloured su, sg, ex, tw, ow, st or or is not set: the next rule decides, as in ls.
// An uncoloured di, fi or suffix is the terminal's own text.
func TestLSColorsUncolouredTypesFallThrough(t *testing.T) {
	for _, tt := range []struct {
		ls   string
		f    file
		want string // "" is no style from LS_COLORS
	}{
		{"ex=00:*.sh=35", file{Name: "run.sh", Mode: 0o755}, "35"},
		{"ex=0:fi=33", file{Name: "run", Mode: 0o755}, "33"},
		{"ex=01;32:ex=:fi=33", file{Name: "run", Mode: 0o755}, "33"}, // The newest counts
		{"su=00:ex=32", file{Name: "sudo", Mode: fs.ModeSetuid | 0o755}, "32"},
		{"sg=0:ex=32", file{Name: "wall", Mode: fs.ModeSetgid | 0o755}, "32"},
		{"ow=00:di=34", file{Name: "pub", IsDir: true, Mode: fs.ModeDir | 0o777}, "34"},
		{"tw=00:ow=36:di=34", file{Name: "tmp", IsDir: true, Mode: fs.ModeDir | fs.ModeSticky | 0o777}, "36"},
		{"st=:di=34", file{Name: "s", IsDir: true, Mode: fs.ModeDir | fs.ModeSticky | 0o755}, "34"},
		{"or=00:ln=36", file{Name: "gone", IsSymlink: true, BrokenLink: true, Mode: fs.ModeSymlink | 0o777}, "36"},
		{"di=00", file{Name: "d", IsDir: true, Mode: fs.ModeDir | 0o755}, "0"},
		{"*.sh=00:fi=33", file{Name: "a.sh", Mode: 0o644}, "0"},
	} {
		st, ok := parseLSColors(tt.ls).style(tt.f)
		want, _ := parseSGR(tt.want)
		if !ok || st.Render("x") != want.Render("x") {
			t.Errorf("%s, %s: %q (%v), want %q", tt.ls, tt.f.Name, st.Render("x"), ok, want.Render("x"))
		}
	}
}

// A huge LS_COLORS costs little: a screen of names with 50 000 suffixes, none of which
// they end with, is drawn quickly.
func TestLargeLSColors(t *testing.T) {
	var b strings.Builder
	for i := range 50000 {
		fmt.Fprintf(&b, "*.x%dY=38;5;%d:", i, i%256)
	}
	start := time.Now()
	m := goldenModel(t, 200, 60, fixtureColumns(), "/home/user/mix", "/home/user/other")
	m.env.lsColors = b.String() + "di=34"
	m.cfg.Theme.LSColors = true
	m.restyle()
	if len(m.styles.ls.suffixes) != 50000 {
		t.Fatalf("%d suffixes, want 50000", len(m.styles.ls.suffixes))
	}
	for range 10 {
		_ = m.render()
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Errorf("parsing and 10 frames took %v", d)
	}
	if st, ok := m.styles.ls.suffix("a.X49999y"); !ok || fg(st) != lipgloss.Color("79") {
		t.Errorf("the last suffix: %v %v", ok, fg(st))
	}
}

// [theme] ls_colors: off, names keep the theme's colours; on, they take LS_COLORS', except
// a selected one; never without colour.
func TestLSColorsSetting(t *testing.T) {
	archive := file{Name: "a.tar", Mode: 0o644}
	dir := file{Name: "src", IsDir: true, Mode: fs.ModeDir | 0o755}
	plain := file{Name: "notes.txt", Mode: 0o644}
	mocha := themes[defaultTheme].dark

	m := newModel("/a", "/b")
	m.env.lsColors = dircolorsFixture(t)
	if got := fg(m.styles.entry(dir, false, false, true)); got != mocha.Dir {
		t.Errorf("ls_colors off: a directory in %v, want the theme's", got)
	}
	if got := fg(m.styles.entry(archive, false, false, true)); got != nil {
		t.Errorf("ls_colors off: an archive in %v, want no colour", got)
	}

	m.cfg.Theme.LSColors = true
	m.restyle()
	if got := fg(m.styles.entry(dir, false, false, true)); got != lipgloss.Blue {
		t.Errorf("ls_colors on: a directory in %v, want LS_COLORS' blue", got)
	}
	if st := m.styles.entry(archive, false, false, true); fg(st) != lipgloss.Red || !st.GetBold() {
		t.Errorf("ls_colors on: an archive in %v, bold %v", fg(st), st.GetBold())
	}
	if got := fg(m.styles.entry(plain, false, false, true)); got != nil {
		t.Errorf("ls_colors on: a file LS_COLORS has nothing for in %v, want the theme's (none)", got)
	}
	if got := fg(m.styles.entry(archive, true, false, true)); got != mocha.Selected {
		t.Errorf("ls_colors on: a selected archive in %v, want the selection's colour", got)
	}

	m.cfg.Theme.Name = monoTheme
	m.restyle()
	if m.styles.ls != nil || fg(m.styles.entry(archive, false, false, true)) != nil {
		t.Error("the mono theme took LS_COLORS")
	}

	m.cfg.Theme = themeConfig{LSColors: true}
	m.env.lsColors = ""
	m.restyle()
	if got := fg(m.styles.entry(dir, false, false, true)); got != mocha.Dir {
		t.Errorf("ls_colors on without LS_COLORS: a directory in %v, want the theme's", got)
	}

	c, _, err := loadConfig(writeConfig(t, "[theme]\nls_colors = true\n"))
	if err != nil || !c.Theme.LSColors {
		t.Fatalf("ls_colors = true: %v, %v", c.Theme.LSColors, err)
	}
	if _, _, err := loadConfig(writeConfig(t, "[theme]\nls_colors = \"yes\"\n")); err == nil {
		t.Error("ls_colors = \"yes\" was taken")
	}
}

// On the cursor row an LS_COLORS colour stays only where it reads on the bar, as a
// theme's does; its background never replaces the bar's, and its underline, which marks a
// selection there, is dropped.
func TestLSColorsOnTheCursorRow(t *testing.T) {
	mocha := themes[defaultTheme].dark
	s := newStyles(mocha, false)
	s.ls = parseLSColors("*.light=01;4;38;2;255;255;255:*.dark=38;2;69;71;90:*.bg=30;42:*.basic=93")
	for _, tt := range []struct {
		name string
		fg   color.Color
		bold bool
	}{
		{"x.light", lipgloss.Color("#ffffff"), true},
		{"x.dark", mocha.CursorFg, false},         // The bar's own colour: 1:1
		{"x.bg", mocha.CursorFg, false},           // Black on the bar does not read
		{"x.basic", lipgloss.BrightYellow, false}, // Judged by its standard shade
	} {
		st := s.entry(file{Name: tt.name, Mode: 0o644}, false, true, true)
		if fg(st) != tt.fg || bg(st) != mocha.Cursor || st.GetBold() != tt.bold || st.GetUnderline() {
			t.Errorf("%s on the cursor: fg %v bg %v bold %v underline %v, want %v on the bar, bold %v", tt.name, fg(st), bg(st), st.GetBold(), st.GetUnderline(), tt.fg, tt.bold)
		}
		if r := contrast(st.GetForeground(), st.GetBackground()); r < minCursorContrast {
			t.Errorf("%s on the cursor: %.2f:1", tt.name, r)
		}
		if bg(s.entry(file{Name: tt.name}, false, true, false)) != mocha.CursorInactive {
			t.Errorf("%s on the inactive pane's cursor: not on its bar", tt.name)
		}
	}
	if got := bg(s.entry(file{Name: "x.bg"}, false, false, true)); got != lipgloss.Green {
		t.Errorf("off the cursor, LS_COLORS' background is %v, want green", got)
	}
	if st := s.entry(file{Name: "x.light"}, true, true, true); fg(st) != mocha.CursorFg || !st.GetUnderline() {
		t.Error("a selected entry on the cursor is not drawn as selected")
	}

	// On a bar of the terminal's 16 colours, whose shades are not known: cursor.fg.
	ansiDark := themes["ansi"].dark
	s = newStyles(ansiDark, false)
	s.ls = parseLSColors("*.light=38;2;255;255;255")
	if got := fg(s.entry(file{Name: "x.light"}, false, true, true)); got != ansiDark.CursorFg {
		t.Errorf("16 colours: %v on the cursor, want cursor.fg", got)
	}
}
