package main

import (
	"fmt"
	"image/color"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/colorprofile"
	"github.com/charmbracelet/x/exp/golden"
	"go.yaml.in/yaml/v3"
)

// ezaFixture is a theme.yml with a colour in each form eza takes, keys Twin leaves out and
// keys eza does not know.
const ezaFixture = `colourful: true
filekinds:
  normal: {foreground: Default}
  directory: {foreground: "#ff8800", is_bold: true}
  executable: {foreground: LightGreen}
  symlink: {foreground: 208}
  pipe: {foreground: Yellow}
broken_symlink: {foreground: "196"}
perms:
  user_read: {foreground: Yellow}
size:
  number_byte: {foreground: dark_gray}
  number_kilo: {foreground: Light-Blue}
  number_mega: {foreground: "#0f0"}
  number_giga: {foreground: Purple}
  unit_byte: {foreground: Red}
git:
  new: {foreground: White}
  modified: {foreground: lightgray}
  conflicted: {foreground: RED}
  ignored: {foreground: 8}
  deleted: {foreground: Red}
punctuation: {foreground: "#123456"}
date: {foreground: Blue}
something_new: {foreground: Blue}
filenames:
  Makefile: {filename: {foreground: Red, is_bold: true}}
  README.md: {filename: {foreground: Cyan, is_italic: true, background: Red, is_underline: true}, icon: {glyph: R}}
extensions:
  go: {filename: {foreground: "#00add8"}}
  MD: {filename: {foreground: Magenta}}
  nix: {icon: {glyph: N}}
`

func mustParseEza(t testing.TB, text string) *ezaTheme {
	t.Helper()
	th, err := parseEzaTheme([]byte(text))
	if err != nil {
		t.Fatal(err)
	}
	return th
}

// Each colour form eza writes goes to the token it maps to; what Twin leaves out is listed,
// keys eza does not know are not.
func TestParseEzaTheme(t *testing.T) {
	th := mustParseEza(t, ezaFixture)
	c := lipgloss.Color
	want := map[string]color.Color{
		"dir": c("#ff8800"), "exec": c("10"), "symlink": c("208"), "symlink.broken": c("196"),
		"size.b": c("8"), "size.kb": c("12"), "size.mb": c("#0f0"), "size.gb": c("5"),
		"git.untracked": c("7"), "git.modified": c("15"), "git.conflicted": c("1"), "git.ignored": c("8"),
		"muted": c("#123456"),
	}
	if len(th.tokens) != len(want) {
		t.Errorf("tokens %v, want %v", th.tokens, want)
	}
	for tok, w := range want {
		if got := th.tokens[tok]; got != w {
			t.Errorf("%s = %v, want %v", tok, got, w)
		}
	}
	wantIgnored := []string{"date", "filekinds.normal", "filekinds.pipe", "git.deleted", "icons", "perms", "size.unit_byte"}
	if !slices.Equal(th.ignored, wantIgnored) {
		t.Errorf("ignored %v, want %v", th.ignored, wantIgnored)
	}
	if th.names == nil || len(th.names.names) != 2 || len(th.names.exts) != 2 {
		t.Fatalf("names %+v", th.names)
	}
	readme := th.names.names["README.md"]
	if readme.GetForeground() != c("6") || !readme.GetItalic() || readme.GetUnderline() {
		t.Errorf("README.md: %v italic %v underline %v", readme.GetForeground(), readme.GetItalic(), readme.GetUnderline())
	}
	if _, none := readme.GetBackground().(lipgloss.NoColor); !none {
		t.Errorf("README.md keeps a background %v", readme.GetBackground())
	}
	if mk := th.names.names["Makefile"]; !mk.GetBold() || mk.GetForeground() != c("1") {
		t.Errorf("Makefile: %v", mk)
	}
}

func TestParseEzaColor(t *testing.T) {
	for _, tt := range []struct {
		yaml string
		want color.Color
		def  bool
		bad  bool
	}{
		{yaml: "Blue", want: lipgloss.Color("4")},
		{yaml: "blue", want: lipgloss.Color("4")},
		{yaml: "LightRed", want: lipgloss.Color("9")},
		{yaml: "light_red", want: lipgloss.Color("9")},
		{yaml: "White", want: lipgloss.Color("7")},
		{yaml: "LightGray", want: lipgloss.Color("15")},
		{yaml: "DarkGrey", want: lipgloss.Color("8")},
		{yaml: "Magenta", want: lipgloss.Color("5")},
		{yaml: "0", want: lipgloss.Color("0")},
		{yaml: "255", want: lipgloss.Color("255")},
		{yaml: `"42"`, want: lipgloss.Color("42")},
		{yaml: `"#a0b1c2"`, want: lipgloss.Color("#a0b1c2")},
		{yaml: `"#abc"`, want: lipgloss.Color("#abc")},
		{yaml: "Default", def: true},
		{yaml: "~", def: true},
		{yaml: "256", bad: true},
		{yaml: "-1", bad: true},
		{yaml: "1.5", bad: true},
		{yaml: `"#12"`, bad: true},
		{yaml: `"#ggg"`, bad: true},
		{yaml: "purplish", bad: true},
		{yaml: "[1, 2]", bad: true},
		{yaml: "{Fixed: 1}", bad: true},
		{yaml: "true", bad: true},
	} {
		var n yaml.Node
		if err := yaml.Unmarshal([]byte(tt.yaml), &n); err != nil {
			t.Fatal(err)
		}
		got, def, err := parseEzaColor(n.Content[0])
		if (err != nil) != tt.bad || got != tt.want || def != tt.def {
			t.Errorf("%s: %v default %v, %v; want %v default %v, bad %v", tt.yaml, got, def, err, tt.want, tt.def, tt.bad)
		}
	}
}

// A value Twin cannot read is left out with an error naming it; the rest of the theme stays.
func TestEzaThemeBadValues(t *testing.T) {
	th, err := parseEzaTheme([]byte("filekinds:\n  directory: {foreground: Bluish}\n  executable: {foreground: Green, is_bold: maybe}\n  symlink: Cyan\n" +
		"git: [1]\nfilenames: 3\nextensions:\n  rs: red\n  go: {filename: {foreground: Blue}}\n"))
	if th == nil {
		t.Fatal(err)
	}
	for _, want := range []string{"filekinds.directory: foreground: \"Bluish\"", "filekinds.executable: is_bold", "filekinds.symlink: not a style",
		"git: not a mapping", "filenames: not a mapping", "extensions.rs: not an entry"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("error %v, want %q in it", err, want)
		}
	}
	if th.tokens["exec"] != lipgloss.Color("2") || th.tokens["dir"] != nil || th.names == nil || len(th.names.exts) != 1 {
		t.Errorf("tokens %v names %+v: want the good values kept", th.tokens, th.names)
	}
}

// Files that are not a theme: refused with an error, quickly, never a hang or a panic.
func TestEzaThemeHostile(t *testing.T) {
	bomb := "a: &a [x, x, x, x, x, x, x, x, x]\nb: &b [*a, *a, *a, *a, *a, *a, *a, *a, *a]\nc: &c [*b, *b, *b, *b, *b, *b, *b, *b, *b]\n" +
		"d: &d [*c, *c, *c, *c, *c, *c, *c, *c, *c]\ne: &e [*d, *d, *d, *d, *d, *d, *d, *d, *d]\nf: &f [*e, *e, *e, *e, *e, *e, *e, *e, *e]\n" +
		"g: &g [*f, *f, *f, *f, *f, *f, *f, *f, *f]\nh: &h [*g, *g, *g, *g, *g, *g, *g, *g, *g]\ni: &i [*h, *h, *h, *h, *h, *h, *h, *h, *h]\n"
	for _, tt := range []struct {
		name, text, want string
	}{
		{"deep flow", strings.Repeat("[", 20000), "depth"},
		{"deep block", strings.Repeat("- ", 20000) + "x", "depth"},
		{"many nodes", "x: [" + strings.Repeat("1,", 25000) + "1]", "nodes"},
		{"too big", "x: [" + strings.Repeat("1,", ezaThemeMax/2) + "1]", "bytes"},
		{"not UTF-8", "filekinds:\n  directory: {foreground: \xff}\n", "UTF-8"},
		{"a list", "- 1\n- 2\n", "not an eza theme"},
		{"a scalar", "hello", "not an eza theme"},
		{"bad YAML", "filekinds: {directory: [", "yaml"},
		{"bomb as a style", bomb + "filekinds: {directory: *i}\n", "not a style"},
		{"bomb as names", bomb + "filenames: *i\n", "not a mapping"},
		{"bomb as a colour", bomb + "filekinds: {directory: {foreground: *i}}\n", "not a colour"},
	} {
		start := time.Now()
		th, err := parseEzaTheme([]byte(tt.text))
		if err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("%s: %v, %v; want an error with %q", tt.name, th, err, tt.want)
		}
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%s: took %v", tt.name, d)
		}
	}
	// An alias loop and the bomb alone, never expanded, are themes of nothing.
	for _, text := range []string{"filekinds: &k {directory: *k, symlink: {foreground: *k}}\n", "a: &a [*a]\nfilenames: &f {x: *f}\n"} {
		if th, err := parseEzaTheme([]byte(text)); th == nil || len(th.tokens) != 0 {
			t.Errorf("loop %q: %+v, %v", text, th, err)
		}
	}
	if th, err := parseEzaTheme([]byte(bomb)); err != nil || len(th.tokens) != 0 || th.names != nil {
		t.Errorf("bomb: %+v, %v", th, err)
	}
	for _, empty := range []string{"", "~\n", "# nothing\n"} {
		if th, err := parseEzaTheme([]byte(empty)); err != nil || len(th.tokens) != 0 {
			t.Errorf("%q: %+v, %v", empty, th, err)
		}
	}
}

func TestReadEzaFileRefuses(t *testing.T) {
	dir := t.TempDir()
	big := filepath.Join(dir, "big.yml")
	if err := os.WriteFile(big, []byte("# "+strings.Repeat("x", ezaThemeMax)), 0o644); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo.yml")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{big: "over", fifo: "not a regular file", dir: "not a regular file", filepath.Join(dir, "gone"): "no such file"} {
		done := make(chan error, 1)
		go func() { _, err := readEzaFile(path); done <- err }()
		select {
		case err := <-done:
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s: %v, want %q", path, err, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: blocked", path)
		}
	}
}

// writeEza writes a theme file at dir/name and returns its path.
func writeEza(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// eza = true finds the theme as eza does: $EZA_CONFIG_DIR, else the XDG config folder's
// eza/, theme.yml before theme.yaml. No file there is a notice, not an error.
func TestEzaThemeLookup(t *testing.T) {
	conf, own := t.TempDir(), t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", conf)
	t.Setenv("EZA_CONFIG_DIR", "")
	load := func() ezaLoad { return themeConfig{Eza: true}.loadEza(os.Getenv) }

	if l := load(); l.theme != nil || l.err != nil || !strings.Contains(l.none, filepath.Join(conf, "eza", "theme.yml")) {
		t.Errorf("no file: %+v", l)
	}
	yaml2 := writeEza(t, filepath.Join(conf, "eza"), "theme.yaml", "filekinds: {directory: {foreground: Red}}\n")
	if l := load(); l.path != yaml2 || l.theme.tokens["dir"] != lipgloss.Color("1") {
		t.Errorf("theme.yaml: %+v", l)
	}
	yml := writeEza(t, filepath.Join(conf, "eza"), "theme.yml", "filekinds: {directory: {foreground: Green}}\n")
	if l := load(); l.path != yml || l.theme.tokens["dir"] != lipgloss.Color("2") {
		t.Errorf("theme.yml first: %+v", l)
	}
	t.Setenv("EZA_CONFIG_DIR", "relative/dir") // Ignored, as XDG ignores a relative path, and logged
	if l := load(); l.path != yml || len(l.notes) != 1 || !strings.Contains(l.notes[0], `"relative/dir" is not an absolute path`) {
		t.Errorf("relative EZA_CONFIG_DIR: %+v", l)
	}
	t.Setenv("EZA_CONFIG_DIR", own)
	if l := load(); l.none == "" || !strings.Contains(l.none, own) {
		t.Errorf("EZA_CONFIG_DIR without a theme: %+v", l)
	}
	// A theme.yml that is a symlink to nothing is reported, not taken for no file.
	if err := os.Symlink(filepath.Join(own, "gone.yml"), filepath.Join(own, "theme.yml")); err != nil {
		t.Fatal(err)
	}
	writeEza(t, own, "theme.yaml", "filekinds: {directory: {foreground: Red}}\n")
	if l := load(); l.theme != nil || l.err == nil || !strings.Contains(l.err.Error(), "symlink to nothing") || l.none != "" {
		t.Errorf("dangling theme.yml: %+v", l)
	}
	if err := os.Remove(filepath.Join(own, "theme.yml")); err != nil {
		t.Fatal(err)
	}
	mine := writeEza(t, own, "theme.yml", "filekinds: {directory: {foreground: Blue}}\n")
	if l := load(); l.path != mine || l.theme.tokens["dir"] != lipgloss.Color("4") {
		t.Errorf("EZA_CONFIG_DIR: %+v", l)
	}

	// A path: read as given; a missing one is an error.
	if l := (themeConfig{Eza: yml}).loadEza(os.Getenv); l.path != yml || l.theme == nil {
		t.Errorf("a path: %+v", l)
	}
	if l := (themeConfig{Eza: filepath.Join(own, "nope.yml")}).loadEza(os.Getenv); l.err == nil || l.theme != nil {
		t.Errorf("a missing path: %+v", l)
	}
	if l := (themeConfig{Eza: false}).loadEza(os.Getenv); l.theme != nil || l.err != nil || l.stamp != (ezaStamp{}) || l.none != "" {
		t.Errorf("off: %+v", l)
	}
}

func TestEzaConfigSetting(t *testing.T) {
	for _, good := range []string{"eza = true", "eza = false", `eza = "/etc/eza/theme.yml"`, `eza = "~/themes/eza.yml"`} {
		if _, _, err := loadConfig(writeConfig(t, "[theme]\n"+good+"\n")); err != nil {
			t.Errorf("%s: %v", good, err)
		}
	}
	for _, bad := range []string{"eza = 1", `eza = "theme.yml"`, `eza = ""`, "eza = [true]", "[theme.eza]\npath = 1"} {
		if _, _, err := loadConfig(writeConfig(t, "[theme]\n"+bad+"\n")); err == nil || !strings.Contains(err.Error(), "theme.eza") {
			t.Errorf("%s: %v, want a theme.eza error", bad, err)
		}
	}
	// A mistake in the theme file does not refuse the config: it is reported on its own.
	path := writeEza(t, t.TempDir(), "theme.yml", "filekinds: [")
	c, _, err := loadConfig(writeConfig(t, fmt.Sprintf("[theme]\nname = \"nord\"\neza = %q\n", path)))
	if err != nil || c.Theme.Name != "nord" || c.Theme.eza.err == nil || !strings.Contains(c.Theme.eza.err.Error(), path) {
		t.Errorf("config %v, eza %+v", err, c.Theme.eza)
	}
}

// ezaModel is a model whose config takes the eza theme text (and the config's extra lines).
func ezaModel(t *testing.T, text, extra string) model {
	t.Helper()
	path := writeEza(t, t.TempDir(), "theme.yml", text)
	c, actions, err := loadConfig(writeConfig(t, fmt.Sprintf("[theme]\neza = %q\n%s", path, extra)))
	if err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.setConfig(c, actions)
	return m
}

// A token: [theme.colors], then theme.yml, then the theme. With ls_colors, LS_COLORS comes
// over that, as eza lays it over its theme.yml: its types beat theme.yml's kinds, and its
// suffixes, su and sg its names; its fi does not.
func TestEzaThemePrecedence(t *testing.T) {
	type entryWant struct {
		f    file
		want color.Color // nil: the theme's plain file
	}
	check := func(t *testing.T, m model, cases []entryWant) {
		t.Helper()
		for _, tt := range cases {
			got := m.styles.entry(tt.f, false, false, true).GetForeground()
			want := tt.want
			if want == nil {
				want = m.styles.names[kindFile].GetForeground()
			}
			if got != want {
				t.Errorf("%s: %v, want %v", tt.f.Name, got, want)
			}
		}
	}
	src := file{Name: "src", IsDir: true, Mode: fs.ModeDir | 0o755}
	run := file{Name: "run", Mode: 0o755}
	link := file{Name: "latest", IsSymlink: true, Mode: fs.ModeSymlink | 0o777}
	goFile := file{Name: "main.go", Mode: 0o644}
	makefile := file{Name: "Makefile", Mode: 0o644}
	readme := file{Name: "README.md", Mode: 0o644}
	notes := file{Name: "notes.MD", Mode: 0o644}
	setuid := file{Name: "su.go", Mode: fs.ModeSetuid | 0o644}
	plain := file{Name: "plain", Mode: 0o644}
	c := lipgloss.Color

	t.Run("without LS_COLORS", func(t *testing.T) {
		m := ezaModel(t, ezaFixture, "[theme.colors]\ndir = \"#abcdef\"\n")
		p, _, _ := m.cfg.Theme.pick(colorprofile.TrueColor, false)
		if p.Dir != c("#abcdef") || p.Exec != c("10") || p.Accent != themes[defaultTheme].dark.Accent {
			t.Errorf("palette: dir %v exec %v accent %v", p.Dir, p.Exec, p.Accent)
		}
		check(t, m, []entryWant{
			{src, c("#abcdef")},    // [theme.colors] over theme.yml
			{run, c("10")},         // theme.yml's executable
			{link, c("208")},       // theme.yml's symlink
			{goFile, c("#00add8")}, // An extension
			{makefile, c("1")},     // A whole name
			{readme, c("6")},       // A whole name before its extension
			{notes, c("5")},        // Extensions in any case (eza: lower case only)
			{file{Name: "tool.go", Mode: 0o755}, c("10")}, // Executable beats the extension, as in eza
			{plain, nil},
		})
		if st := m.styles.entry(makefile, false, true, true); !st.GetBold() {
			t.Error("Makefile on the cursor lost its bold")
		}
	})
	t.Run("with LS_COLORS", func(t *testing.T) {
		m := ezaModel(t, ezaFixture, "ls_colors = true\n[theme.colors]\ndir = \"#abcdef\"\n")
		m.env.lsColors = "di=01;31:ex=01;33:fi=00;37:su=01;91:*.go=01;32:*.txt=01;96:*Makefile=01;34"
		m.restyle()
		check(t, m, []entryWant{
			{src, c("1")},      // LS_COLORS' di over the palette
			{run, c("3")},      // LS_COLORS' ex over theme.yml's executable
			{link, c("208")},   // No ln: theme.yml's symlink
			{goFile, c("2")},   // LS_COLORS' suffix over theme.yml's extension
			{makefile, c("4")}, // LS_COLORS' suffix over theme.yml's whole name
			{readme, c("6")},   // theme.yml's name over LS_COLORS' fi
			{notes, c("5")},    // theme.yml's extension over fi
			{setuid, c("9")},   // LS_COLORS' su over theme.yml's extension
			{file{Name: "a.txt", Mode: 0o644}, c("14")}, // Only LS_COLORS knows it
			{plain, c("7")}, // LS_COLORS' fi
		})
	})
}

// Like [theme.colors], the eza theme is left out on 16 colours and without colour, with one
// notice per reading of the config; the ansi theme keeps it.
func TestEzaThemeDropped(t *testing.T) {
	m := ezaModel(t, ezaFixture, "")
	m.errLog = nil
	m = send(t, m, tea.ColorProfileMsg{Profile: colorprofile.ANSI})
	if m.styles.eza != nil || dirColour(m) != themes["ansi"].dark.Dir {
		t.Errorf("16 colours: eza %v, dir %v", m.styles.eza, dirColour(m))
	}
	m = send(t, m, tea.ColorProfileMsg{Profile: colorprofile.ASCII})
	if len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "the eza theme not used") || strings.Contains(m.errLog[0].text, "[theme.colors]") {
		t.Errorf("log %v", m.errLog)
	}

	m = ezaModel(t, ezaFixture, "name = \"ansi\"\n")
	m = send(t, m, tea.ColorProfileMsg{Profile: colorprofile.ANSI})
	if m.styles.eza == nil || dirColour(m) != lipgloss.Color("#ff8800") {
		t.Errorf("ansi theme: eza %v, dir %v", m.styles.eza, dirColour(m))
	}
}

// The keys Twin leaves out are logged once for each reading of the config, never as a toast.
func TestEzaThemeIgnoredNotice(t *testing.T) {
	m := ezaModel(t, ezaFixture, "")
	if len(m.errLog) != 1 || m.toast != "" || !strings.Contains(m.errLog[0].text, "not used by Twin: date, filekinds.normal, filekinds.pipe, git.deleted, icons, perms, size.unit_byte") {
		t.Errorf("log %v, toast %q", m.errLog, m.toast)
	}
	m.setConfig(m.cfg, m.actions)
	if len(m.errLog) != 2 {
		t.Errorf("after another reading: %v", m.errLog)
	}
}

// An edit of the theme file alone restyles; a broken one is reported and leaves the theme out.
func TestEzaThemeWatched(t *testing.T) {
	defer func(d time.Duration) { configPollInterval = d }(configPollInterval)
	configPollInterval = 0
	dir := t.TempDir()
	theme := writeEza(t, dir, "theme.yml", "filekinds: {directory: {foreground: Red}}\n")
	path := writeConfig(t, fmt.Sprintf("[theme]\neza = %q\n", theme))
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.configPath = path
	tick := func() {
		t.Helper()
		next, _ := m.Update(watchConfigCmd(m.configPath, m.configStamp, m.ezaStamp)())
		m = next.(model)
	}
	tick()
	if dirColour(m) != lipgloss.Color("1") {
		t.Fatalf("first read: dir %v", dirColour(m))
	}
	// A new size, so the stamp differs whatever the clock's grain.
	writeEza(t, dir, "theme.yml", "filekinds: {directory: {foreground: LightGreen}}\n")
	tick()
	if dirColour(m) != lipgloss.Color("10") {
		t.Errorf("after an edit of the theme: dir %v", dirColour(m))
	}
	tick() // Unchanged: nothing read, nothing logged
	before := len(m.errLog)
	writeEza(t, dir, "theme.yml", "filekinds: {directory: [\n")
	tick()
	if dirColour(m) != themes[defaultTheme].dark.Dir || len(m.errLog) != before+1 || m.toast == "" {
		t.Errorf("a broken theme: dir %v, log %v", dirColour(m), m.errLog)
	}

	// A mistake in config.toml is reported once; a change of the theme file alone then
	// reads it again but does not report the same mistake again.
	if err := os.WriteFile(path, []byte(fmt.Sprintf("[theme]\neza = %q\nname = \"solarized\"\n", theme)), 0o644); err != nil {
		t.Fatal(err)
	}
	tick()
	before = len(m.errLog)
	if !strings.Contains(m.errLog[before-1].text, "solarized") {
		t.Fatalf("the config's mistake not logged: %v", m.errLog)
	}
	writeEza(t, dir, "theme.yml", "filekinds: {directory: {foreground: LightBlue}}\n")
	tick()
	if len(m.errLog) != before {
		t.Errorf("the config's mistake reported again after a theme edit: %v", m.errLog[before:])
	}
}

// The columns' screen in colour with an eza theme: its kinds, sizes, a whole name and
// extensions in the names' colours (a whole name before its extension; an executable keeps
// its kind's colour).
func TestGoldenEzaThemeANSI(t *testing.T) {
	m := goldenModel(t, 120, 20, fixtureColumns(), "/home/user/mix", "/home/user/other")
	m.cfg.Theme.eza = ezaLoad{theme: mustParseEza(t, `filekinds:
  directory: {foreground: "#e5c07b", is_bold: true}
  executable: {foreground: "#98c379"}
  symlink: {foreground: "#56b6c2"}
broken_symlink: {foreground: "#e06c75"}
size:
  number_byte: {foreground: "#5c6370"}
  number_kilo: {foreground: "#61afef"}
  number_mega: {foreground: "#c678dd"}
  number_giga: {foreground: "#e06c75"}
punctuation: {foreground: "#5c6370"}
filenames:
  "שלום עולם.txt": {filename: {foreground: "#d19a66", is_italic: true}}
extensions:
  md: {filename: {foreground: "#c678dd", is_bold: true}}
  txt: {filename: {foreground: "#abb2bf", background: Red}}
`)}
	m.restyle()
	for _, msg := range columnKeys {
		m = send(t, m, msg)
	}
	golden.RequireEqual(t, m.render()+"\n")
}

// FuzzEzaTheme: no input panics the parser or makes it run long.
func FuzzEzaTheme(f *testing.F) {
	for _, seed := range []string{ezaFixture, "", "~", "- 1", "a: &a [*a]", "filekinds: {directory: {foreground: *x}}",
		"filenames: {a: {filename: {foreground: 300}}}", "extensions: {'': {filename: {}}}", "\xff\xfe", strings.Repeat("[", 50)} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		th, err := parseEzaTheme(data)
		if th == nil && err == nil {
			t.Fatal("no theme and no error")
		}
		if th != nil && th.names != nil {
			_, _ = th.names.style(file{Name: "x.go", Mode: 0o644})
		}
	})
}
