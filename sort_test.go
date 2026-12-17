package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/exp/golden"
)

// ctrlF presses Ctrl and the function key n (3 to 6 sort).
func ctrlF(n int) tea.KeyPressMsg {
	return tea.KeyPressMsg{Code: tea.KeyF1 + rune(n-1), Mod: tea.ModCtrl}
}

// filterKey is Ctrl+F, the quick filter.
var filterKey = tea.KeyPressMsg{Code: 'f', Mod: tea.ModCtrl}

func TestSortKeysAreTheirNames(t *testing.T) {
	for n, want := range map[int]string{3: "ctrl+f3", 4: "ctrl+f4", 5: "ctrl+f5", 6: "ctrl+f6"} {
		if got := ctrlF(n).String(); got != want {
			t.Errorf("Ctrl+F%d reads %q, want %q", n, got, want)
		}
	}
	if got := filterKey.String(); got != "ctrl+f" {
		t.Errorf("Ctrl+F reads %q", got)
	}
	if got := alt('.').String(); got != "alt+." {
		t.Errorf("Alt+. reads %q", got)
	}
	// Each key belongs to one action, and the pane and typing never want it.
	m := newModel("/", "/")
	for _, k := range []string{"ctrl+f3", "ctrl+f4", "ctrl+f5", "ctrl+f6", "ctrl+f", "alt+."} {
		n := 0
		for _, a := range m.actions {
			for _, ak := range a.keys {
				if ak == k {
					n++
				}
			}
		}
		if n != 1 || typesText(k) {
			t.Errorf("%s: %d actions, types text %v", k, n, typesText(k))
		}
		if got, err := normalizeKey(k); err != nil || got != k {
			t.Errorf("normalizeKey(%q) = %q, %v", k, got, err)
		}
	}
}

func TestNaturalCompare(t *testing.T) {
	for _, tt := range []struct {
		a, b string
		want int
	}{
		{"file2", "file10", -1},
		{"file10", "file2", 1},
		{"a", "B", -1}, // Case does not count
		{"B", "a", 1},
		{"abc", "ABC", 0},      // Equal: sortFiles orders them by bytes
		{"007", "7", 0},        // Leading zeros do not count
		{"img007", "img8", -1}, // 7 < 8
		{"0", "00", 0},
		{"x1y2", "x1y10", -1},
		{"x", "x1", -1},      // A prefix comes first
		{"1", "a", -1},       // Digits before letters, as in ASCII
		{".hidden", "a", -1}, // The dot comes before letters
		{"Éclair", "éclair", 0},
		{"Яблоко", "яблоко", 0},
		{"а2", "а10", -1}, // Cyrillic, numbers
		{"שלום2", "שלום10", -1},
		{"99999999999999999999999", "100000000000000000000000", -1}, // Beyond int64
		{"\xff", "\xfe", 1}, // Not UTF-8: still an order
		{"", "", 0},
		{"", "a", -1},
	} {
		if got := naturalCompare(tt.a, tt.b); got != tt.want {
			t.Errorf("naturalCompare(%q, %q) = %d, want %d", tt.a, tt.b, got, tt.want)
		}
	}
}

func TestSortFiles(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	dir := func(name string, age int) file {
		return file{Name: name, Path: "/d/" + name, IsDir: true, Size: 4096, ModTime: t0.Add(time.Duration(age) * time.Hour)}
	}
	reg := func(name string, size int64, age int) file {
		return file{Name: name, Path: "/d/" + name, Size: size, ModTime: t0.Add(time.Duration(age) * time.Hour)}
	}
	parent := file{Name: "..", Path: "/", IsDir: true, IsParent: true}
	files := []file{
		reg("b10.txt", 30, 1),
		reg("B2.go", 10, 3),
		dir("src", 2),
		reg("a.txt", 20, 2),
		parent,
		dir("Docs", 5),
		reg(".env", 5, 4),
		reg("README", 10, 0),
		reg("b2.go", 10, 3),
	}
	for _, tt := range []struct {
		name string
		spec sortSpec
		want string
	}{
		{"default: natural, dirs first", defaultSort, ".. Docs src .env a.txt B2.go b2.go b10.txt README"},
		{"by bytes", sortSpec{dirsFirst: true}, ".. Docs src .env B2.go README a.txt b10.txt b2.go"},
		{"dirs mixed in", sortSpec{natural: true}, ".. .env a.txt B2.go b2.go b10.txt Docs README src"},
		{"name reversed: .. stays first", sortSpec{reverse: true, dirsFirst: true, natural: true}, ".. src Docs README b10.txt B2.go b2.go a.txt .env"},
		{"ext: none first", sortSpec{key: sortExt, dirsFirst: true, natural: true}, ".. Docs src .env README B2.go b2.go a.txt b10.txt"},
		{"time: newest first", sortSpec{key: sortTime, dirsFirst: true, natural: true}, ".. Docs src .env B2.go b2.go a.txt b10.txt README"},
		{"time reversed: oldest first", sortSpec{key: sortTime, reverse: true, dirsFirst: true, natural: true}, ".. src Docs README b10.txt a.txt B2.go b2.go .env"},
		{"size: biggest first, folders by name", sortSpec{key: sortSize, dirsFirst: true, natural: true}, ".. Docs src b10.txt a.txt B2.go b2.go README .env"},
		{"size, folders mixed in: smaller than any file", sortSpec{key: sortSize, natural: true}, ".. b10.txt a.txt B2.go b2.go README .env Docs src"},
		{"size reversed, folders mixed in", sortSpec{key: sortSize, reverse: true, natural: true}, ".. Docs src .env B2.go b2.go README a.txt b10.txt"},
		{"size reversed", sortSpec{key: sortSize, reverse: true, dirsFirst: true, natural: true}, ".. Docs src .env B2.go b2.go README a.txt b10.txt"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got := sortFiles(files, tt.spec)
			if names(got) != tt.want {
				t.Errorf("got  %s\nwant %s", names(got), tt.want)
			}
			// The same whatever order the files come in.
			rev := make([]file, len(files))
			for i, f := range files {
				rev[len(files)-1-i] = f
			}
			if again := sortFiles(rev, tt.spec); names(again) != names(got) {
				t.Errorf("depends on the input order: %s", names(again))
			}
		})
	}
	if files[0].Name != "b10.txt" {
		t.Error("sortFiles changed its argument")
	}
}

func TestSortLabel(t *testing.T) {
	for _, tt := range []struct {
		spec  sortSpec
		ascii bool
		want  string
	}{
		{defaultSort, false, ""},
		{sortSpec{key: sortName, reverse: true}, false, "↓name"},
		{sortSpec{key: sortExt}, false, "↑ext"},
		{sortSpec{key: sortTime}, false, "↓time"},
		{sortSpec{key: sortSize}, false, "↓size"},
		{sortSpec{key: sortSize, reverse: true}, false, "↑size"},
		{sortSpec{key: sortSize}, true, "-size"},
		{sortSpec{key: sortExt}, true, "+ext"},
	} {
		if got := tt.spec.label(tt.ascii); got != tt.want {
			t.Errorf("%+v ascii %v: %q, want %q", tt.spec, tt.ascii, got, tt.want)
		}
	}
}

func TestFilterMatch(t *testing.T) {
	for _, tt := range []struct {
		pattern, name string
		want          bool
	}{
		{"go", "main.go", true},
		{"GO", "main.go", true},
		{"*.go", "main.go", true},
		{"*.GO", "Main.Go", true},
		{"*.go", "main.go.bak", false}, // A glob matches the whole name
		{"m?in*", "main.go", true},
		{"[mn]ain.go", "nain.go", true},
		{"[", "a[b", true}, // A glob still being typed: a part of the name
		{"[a", "x[a]", true},
		{"привет", "Привет мир.md", true},
		{"мир", "Привет мир.md", true},
		{"שלום", "שלום עולם.txt", true},
		{"txt", "readme.md", false},
		{"*", "anything", true},
		{"a*a", "a", false}, // The two parts do not overlap
		{"a*a", "aa", true},
		{"*.tar.*", "x.TAR.gz", true},
		{"*.tar.*", "x.tar", false},
		{"r*d*e", "readme", true},
		{"*мир*", "Привет МИР.md", true},
	} {
		if got := filterMatch(tt.pattern, tt.name); got != tt.want {
			t.Errorf("filterMatch(%q, %q) = %v", tt.pattern, tt.name, got)
		}
	}
}

// sortDir is a local directory of files of different sizes and times, and a dotfile.
func sortDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for i, f := range []struct {
		name string
		size int
	}{{"a.txt", 30}, {"b.go", 10}, {"c.md", 20}, {".rc", 5}} {
		if err := os.WriteFile(filepath.Join(dir, f.name), []byte(strings.Repeat("x", f.size)), 0o644); err != nil {
			t.Fatal(err)
		}
		at := goldenTime.Add(time.Duration(i) * time.Hour)
		if err := os.Chtimes(filepath.Join(dir, f.name), at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestSortKeys(t *testing.T) {
	dir := sortDir(t)
	m := newTestModel(t, dir, dir)
	if got := names(m.leftPane.files); got != ".. sub .rc a.txt b.go c.md" {
		t.Fatalf("start: %s", got)
	}
	m = cursorTo(t, m, "b.go")
	for _, step := range []struct {
		key  tea.KeyPressMsg
		want string
	}{
		{ctrlF(6), ".. sub a.txt c.md b.go .rc"}, // Size, biggest first
		{ctrlF(6), ".. sub .rc b.go c.md a.txt"}, // Again: reversed
		{ctrlF(5), ".. sub .rc c.md b.go a.txt"}, // Time, newest first
		{ctrlF(4), ".. sub .rc b.go c.md a.txt"}, // Extension
		{ctrlF(3), ".. sub .rc a.txt b.go c.md"}, // Name
		{ctrlF(3), ".. sub c.md b.go a.txt .rc"}, // Name reversed
	} {
		m = send(t, m, step.key)
		p := m.leftPane
		if got := names(p.files); got != step.want {
			t.Errorf("%s: %s, want %s", step.key, got, step.want)
		}
		if f, _ := p.cursorFile(); f.Name != "b.go" {
			t.Errorf("%s: the cursor went to %s", step.key, f.Name)
		}
	}
	if m.rightPane.sort != defaultSort {
		t.Errorf("the other pane was sorted too: %+v", m.rightPane.sort)
	}
	// A reload keeps the order.
	m = send(t, m, tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	if got := names(m.leftPane.files); got != ".. sub c.md b.go a.txt .rc" {
		t.Errorf("after a reload: %s", got)
	}
	// So does a listing asked for before the order changed.
	cmd := m.leftPane.reloadCmd("")
	m = send(t, m, ctrlF(6))
	m = send(t, m, cmd())
	if got := names(m.leftPane.files); got != ".. sub a.txt c.md b.go .rc" {
		t.Errorf("a listing sorted the old way: %s", got)
	}
}

func TestToggleHidden(t *testing.T) {
	dir := sortDir(t)
	m := newTestModel(t, dir, dir)
	m = cursorTo(t, m, ".rc")
	m.leftPane.selected[filepath.Join(dir, ".rc")] = fileID{}
	m = send(t, m, alt('.'))
	p := m.leftPane
	if got := names(p.files); got != ".. sub a.txt b.go c.md" || !p.hideHidden {
		t.Fatalf("hidden: %s", got)
	}
	if p.itemCount != 4 || p.totalCount != 5 {
		t.Errorf("counts %d of %d", p.itemCount, p.totalCount)
	}
	if f, _ := p.cursorFile(); f.Name != "a.txt" {
		t.Errorf("the cursor went to %s, not the entry that took the place", f.Name)
	}
	if p.hiddenSelected() != 1 {
		t.Errorf("hidden selected: %d", p.hiddenSelected())
	}
	if got := names(m.rightPane.files); !strings.Contains(got, ".rc") {
		t.Errorf("the other pane hid it too: %s", got)
	}
	// Moving elsewhere keeps the setting; so does a reload.
	m = cursorTo(t, m, "sub")
	m = send(t, m, press(tea.KeyEnter))
	m = send(t, m, press(tea.KeyEnter)) // ".." back
	if got := names(m.leftPane.files); strings.Contains(got, ".rc") {
		t.Errorf("hidden files came back: %s", got)
	}
	m = send(t, m, alt('.'))
	if got := names(m.leftPane.files); !strings.Contains(got, ".rc") {
		t.Errorf("shown again: %s", got)
	}
}

func TestFilter(t *testing.T) {
	dir := sortDir(t)
	writeFiles(t, dir, "", "main.go", "go.txt")
	if err := os.Mkdir(filepath.Join(dir, "gopher"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)
	m = send(t, m, filterKey)
	if _, ok := top(m).(filterModal); !ok || !m.leftPane.filterShown() {
		t.Fatalf("Ctrl+F opened %T", top(m))
	}
	m = typeText(t, m, "*.GO")
	p := m.leftPane
	if got := names(p.files); got != ".. b.go main.go" {
		t.Errorf("*.GO shows %s", got)
	}
	if f, _ := p.cursorFile(); f.Name != "b.go" {
		t.Errorf("the cursor is on %s, not the first match", f.Name)
	}
	if p.listRows() != p.height-1 {
		t.Errorf("the filter line takes no row: %d of %d", p.listRows(), p.height)
	}
	m = send(t, m, press(tea.KeyDown)) // Moves the pane's cursor, the filter still open
	if f, _ := m.leftPane.cursorFile(); f.Name != "main.go" || top(m) == nil {
		t.Errorf("down: on %s, modal %T", f.Name, top(m))
	}
	for range 4 {
		m = send(t, m, press(tea.KeyBackspace))
	}
	m = typeText(t, m, "GO") // A part of the name, in any case; a folder too
	if got := names(m.leftPane.files); got != ".. gopher b.go go.txt main.go" {
		t.Errorf("GO shows %s", got)
	}
	if f, _ := m.leftPane.cursorFile(); f.Name != "gopher" { // Where "*" left it, the first match
		t.Errorf("the cursor left gopher, still shown, for %s", f.Name)
	}
	m = send(t, m, tea.PasteMsg{Content: "pher\n"}) // One line
	if got := names(m.leftPane.files); got != ".. gopher" {
		t.Errorf("pasted: %s", got)
	}
	m = send(t, m, press(tea.KeyBackspace))
	m = send(t, m, press(tea.KeyEnter)) // Keeps it
	p = m.leftPane
	if top(m) != nil || p.filter.Focused() || p.filter.Value() != "GOphe" || !p.filterShown() {
		t.Fatalf("Enter: modal %T, filter %q focused %v", top(m), p.filter.Value(), p.filter.Focused())
	}
	if p.itemCount != 1 || p.totalCount != 8 {
		t.Errorf("counts %d of %d", p.itemCount, p.totalCount)
	}
	// Typing is quick search again: it jumps, and hides nothing.
	m = send(t, m, key('g'))
	if m.leftPane.search.Value() != "g" || names(m.leftPane.files) != ".. gopher" {
		t.Errorf("typing after the filter: search %q, %s", m.leftPane.search.Value(), names(m.leftPane.files))
	}
	m = send(t, m, press(tea.KeyEscape)) // Clears the search first
	if m.leftPane.filter.Value() == "" {
		t.Fatal("Esc cleared the filter before the search")
	}
	m = send(t, m, press(tea.KeyEscape)) // Then the filter
	if got := names(m.leftPane.files); got != ".. gopher sub .rc a.txt b.go c.md go.txt main.go" || m.leftPane.filterShown() {
		t.Errorf("Esc in the pane: %s", got)
	}
	if f, _ := m.leftPane.cursorFile(); f.Name != "gopher" {
		t.Errorf("the cursor left gopher for %s", f.Name)
	}

	// Esc in the modal clears it; Ctrl+F again keeps it.
	m = send(t, m, filterKey)
	m = typeText(t, m, "md")
	m = send(t, m, press(tea.KeyEscape))
	if top(m) != nil || m.leftPane.filterShown() || len(m.leftPane.files) != 9 {
		t.Errorf("Esc in the modal: %q, %d entries", m.leftPane.filter.Value(), len(m.leftPane.files))
	}
	m = send(t, m, filterKey)
	m = typeText(t, m, "md")
	m = send(t, m, filterKey)
	if top(m) != nil || m.leftPane.filter.Value() != "md" {
		t.Errorf("Ctrl+F again: modal %T, filter %q", top(m), m.leftPane.filter.Value())
	}

	// Going to another directory clears it, as in mc; coming back does not bring it back.
	m = cursorTo(t, m, "..")
	m = send(t, m, press(tea.KeyEnter))
	if m.leftPane.filter.Value() != "" || m.leftPane.path != filepath.Dir(dir) {
		t.Errorf("after navigation: %q in %s", m.leftPane.filter.Value(), m.leftPane.path)
	}
}

func TestFilteredSelectionIsNotATarget(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "x", "a.go", "b.go", "c.txt", "d.txt")
	m := newTestModel(t, src, dst)
	for _, f := range m.leftPane.files[1:] {
		m.leftPane.selected[f.Path] = f.ID
	}
	m = send(t, m, filterKey)
	m = typeText(t, m, "*.go")
	m = send(t, m, press(tea.KeyEnter))
	if got := names(m.leftPane.targets()); got != "a.go b.go" {
		t.Fatalf("targets %s", got)
	}

	// Copy takes only the files shown, says so, and leaves the others selected.
	next, cmd := m.Update(press(tea.KeyF5))
	m = next.(model)
	if !strings.Contains(m.notice, "2 selected items hidden by the filter") {
		t.Errorf("notice %q", m.notice)
	}
	m = send(t, m, cmd())
	for name, want := range map[string]bool{"a.go": true, "b.go": true, "c.txt": false, "d.txt": false} {
		if _, err := os.Stat(filepath.Join(dst, name)); (err == nil) != want {
			t.Errorf("%s copied: %v", name, err == nil)
		}
	}
	if got := len(m.leftPane.selected); got != 2 || m.leftPane.hiddenSelected() != 2 {
		t.Errorf("%d selected after the copy, %d hidden", got, m.leftPane.hiddenSelected())
	}

	// With every selected file hidden, nothing is a target: not the file under the cursor
	// either, and the copy says why.
	if got := m.leftPane.targets(); len(got) != 0 {
		t.Fatalf("targets with the selection hidden: %s", names(got))
	}
	m = cursorTo(t, m, "a.go")
	logged := len(m.errLog)
	m = send(t, m, delKey)
	if top(m) != nil || len(m.errLog) != logged+1 || !strings.Contains(m.errLog[logged].text, "Delete: 2 selected items, all hidden by the filter") {
		t.Fatalf("delete with the selection hidden: modal %T, log %v", top(m), m.errLog[logged:])
	}
	if _, err := os.Stat(filepath.Join(src, "a.go")); err != nil {
		t.Fatal("the file under the cursor was deleted in place of the hidden selection")
	}
	// The footer says the selection is there.
	if got := borderPlain(m.leftPane.footer(&m.styles, 40)); got != "0 selected +2 hidden | 2 of 4 items" {
		t.Errorf("footer %q", got)
	}
	// Cleared, the filter shows them selected again.
	m = send(t, m, press(tea.KeyEscape))
	if got := names(m.leftPane.targets()); got != "c.txt d.txt" {
		t.Errorf("targets without the filter: %s", got)
	}
}

// borderPlain is a border text as plain text, its spans joined with " | " between title and note.
func borderPlain(t borderText) string {
	var title, note []string
	for _, s := range t.title {
		title = append(title, s.text)
	}
	for _, s := range t.note {
		note = append(note, s.text)
	}
	return strings.Join(title, " ") + " | " + strings.Join(note, " ")
}

func TestPanesConfig(t *testing.T) {
	path := writeConfig(t, "[panes]\nsort = \"size\"\nreverse = true\ndirs_first = false\nnatural = false\nshow_hidden = false\n")
	c, _, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if want := (sortSpec{key: sortSize, reverse: true}); c.Panes.spec() != want || c.Panes.showHidden() {
		t.Errorf("spec %+v, show hidden %v", c.Panes.spec(), c.Panes.showHidden())
	}
	if c := (panesConfig{}); c.spec() != defaultSort || !c.showHidden() {
		t.Errorf("empty: %+v %v", c.spec(), c.showHidden())
	}
	for _, bad := range []string{"[panes]\nsort = \"date\"\n", "[panes]\nhidden = true\n", "[panes]\nreverse = \"yes\"\n"} {
		if _, _, err := loadConfig(writeConfig(t, bad)); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}

	// Live: a changed config sorts both panes, and a pane keeps its own order until the
	// config changes that setting.
	dir := sortDir(t)
	m := newTestModel(t, dir, dir)
	m = cursorTo(t, m, "b.go")
	m.setConfig(c, defaultActions())
	for _, p := range m.panes() {
		if got := names(p.files); got != ".. sub b.go c.md a.txt" { // A folder is smaller than any file
			t.Errorf("pane %d: %s", p.id, got)
		}
	}
	if f, _ := m.leftPane.cursorFile(); f.Name != "b.go" {
		t.Errorf("the cursor went to %s", f.Name)
	}
	m = send(t, m, ctrlF(3))
	m.setConfig(c, defaultActions()) // The same again
	if m.leftPane.sort.key != sortName {
		t.Errorf("an unchanged config undid Ctrl+F3: %+v", m.leftPane.sort)
	}
	m.setConfig(config{}, defaultActions())
	if got := names(m.rightPane.files); got != ".. sub .rc a.txt b.go c.md" {
		t.Errorf("back to the default: %s", got)
	}
}

func TestStartsWithTheConfiguredOrder(t *testing.T) {
	cwd, _ := startIn(t, "[panes]\nsort = \"time\"\nshow_hidden = false\n", "")
	dir := sortDir(t)
	for _, name := range []string{"a.txt", "b.go", "c.md", ".rc", "sub"} {
		if err := os.Rename(filepath.Join(dir, name), filepath.Join(cwd, name)); err != nil {
			t.Fatal(err)
		}
	}
	m := initialModel()
	m = send(t, m, m.leftPane.initialLoadCmd()())
	if got := names(m.leftPane.files); got != ".. sub c.md b.go a.txt" {
		t.Errorf("start: %s", got)
	}
}

// Snapshots of the header's order, the filter line and the footer's counts.
func TestGoldenSortFilter(t *testing.T) {
	const mix = "/home/user/mix"
	for _, tt := range []struct {
		name          string
		width, height int
		keys          []tea.Msg
		ascii         bool
	}{
		{name: "by_size", width: 80, height: 16, keys: []tea.Msg{ctrlF(6)}},
		{name: "by_time_reversed_ascii", width: 80, height: 16, keys: []tea.Msg{ctrlF(5), ctrlF(5)}, ascii: true},
		{name: "by_size_narrow", width: 40, height: 10, keys: []tea.Msg{ctrlF(6)}},
		{name: "filter_typing", width: 80, height: 16, keys: []tea.Msg{filterKey, key('.'), key('m'), key('d')}},
		{name: "filter_kept", width: 80, height: 16, keys: []tea.Msg{filterKey, key('*'), key('.'), key('t'), key('x'), key('t'), press(tea.KeyEnter)}},
		{name: "filter_ascii", width: 80, height: 16, keys: []tea.Msg{filterKey, key('s'), press(tea.KeyEnter)}, ascii: true},
		{name: "filter_tiny_20x5", width: 20, height: 5, keys: []tea.Msg{filterKey, key('s')}},
		{name: "filter_tiny_20x6", width: 20, height: 6, keys: []tea.Msg{filterKey, key('s')}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := goldenModel(t, tt.width, tt.height, fixtureColumns(), mix, mix)
			m.env.asciiOnly = tt.ascii
			for _, msg := range tt.keys {
				m = send(t, m, msg)
			}
			golden.RequireEqual(t, frame(m))
		})
	}
}

// sendKeepNotice is send, except that the notice does not expire, so that a test can read it.
func sendKeepNotice(t *testing.T, m model, msg tea.Msg) model {
	t.Helper()
	queue := []tea.Msg{msg}
	for len(queue) > 0 {
		msg, queue = queue[0], queue[1:]
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, c := range batch {
				if c != nil {
					queue = append(queue, c())
				}
			}
			continue
		}
		if _, ok := msg.(noticeExpiredMsg); ok {
			continue
		}
		next, cmd := m.Update(msg)
		m = next.(model)
		if cmd != nil {
			queue = append(queue, cmd())
		}
	}
	return m
}

// A watcher's reload that comes while a sort is on its way is sorted in the new order, and
// the sort of the listing it replaced is dropped.
func TestReloadDuringASortChange(t *testing.T) {
	dir := sortDir(t)
	m := newTestModel(t, dir, dir)
	next, sortCmd := m.Update(ctrlF(5)) // By time: the sorting not run yet
	m = next.(model)
	if m.leftPane.sort.key != sortTime || names(m.leftPane.files) != ".. sub .rc a.txt b.go c.md" {
		t.Fatalf("before the sort lands: %+v %s", m.leftPane.sort, names(m.leftPane.files))
	}
	writeFiles(t, dir, "", "d.txt")
	at := goldenTime.Add(-time.Hour) // The oldest
	if err := os.Chtimes(filepath.Join(dir, "d.txt"), at, at); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, m.leftPane.refreshCmd("")()) // As the watcher reloads
	want := ".. sub .rc c.md b.go a.txt d.txt"
	if got := names(m.leftPane.files); got != want {
		t.Errorf("the reload: %s, want %s", got, want)
	}
	m = send(t, m, sortCmd()) // The sort of the old listing, without d.txt
	if got := names(m.leftPane.files); got != want {
		t.Errorf("a stale sort was installed: %s", got)
	}
}

// Selected dotfiles that Alt+. hides are left out of the trash and of a delete, and say so.
func TestHiddenSelectedDotfilesAreLeftOut(t *testing.T) {
	trash, dir, m := trashFixture(t, "a", ".rc")
	m = selectAll(m)
	m = send(t, m, alt('.'))
	m = sendKeepNotice(t, m, trashKey)
	inTrash(t, trash, "a")
	if _, err := os.Lstat(filepath.Join(dir, ".rc")); err != nil {
		t.Fatal(".rc was trashed while hidden")
	}
	if !strings.Contains(m.notice, "Trash: 1 selected item hidden as hidden files left out") {
		t.Errorf("notice %q", m.notice)
	}
	// Now every selected entry is hidden: delete refuses, rather than take the cursor's.
	m = reload(t, m, "")
	if m.leftPane.hiddenSelected() != 1 {
		t.Fatalf("hidden selected %d", m.leftPane.hiddenSelected())
	}
	logged := len(m.errLog)
	m = send(t, m, delKey)
	if top(m) != nil || len(m.errLog) != logged+1 || !strings.Contains(m.errLog[logged].text, "all hidden as hidden files") {
		t.Errorf("delete: modal %T, log %v", top(m), m.errLog[logged:])
	}
	// Copy Path too.
	m = send(t, m, alt('p'))
	if len(m.errLog) != logged+2 || !strings.Contains(m.errLog[logged+1].text, "Copy Path: 1 selected item, all hidden") {
		t.Errorf("copy path: %v", m.errLog[logged:])
	}
	// Hidden by both: the message names both.
	m = send(t, m, alt('.'))
	m = send(t, m, filterKey)
	m = typeText(t, m, "zz")
	m = send(t, m, press(tea.KeyEnter))
	m = send(t, m, alt('.')) // .rc hidden as a dotfile again, b by the filter
	writeFiles(t, dir, "", "b")
	m = reload(t, m, "")
	m.leftPane.selected[filepath.Join(dir, "b")] = fileID{}
	if _, causes := m.leftPane.hiddenSelection(); hiddenWhy(causes) != "by the filter and as hidden files" {
		t.Errorf("both: %v", causes)
	}
}

// reselect finds a file the filter hides: it is still the one to select again.
func TestReselectUnderAFilter(t *testing.T) {
	dir := sortDir(t)
	m := newTestModel(t, dir, dir)
	m = send(t, m, filterKey)
	m = typeText(t, m, "*.go")
	m = send(t, m, press(tea.KeyEnter))
	var files []file
	for _, f := range m.leftPane.all {
		if f.Name == "a.txt" || f.Name == "b.go" {
			files = append(files, f)
		}
	}
	m.reselect(m.leftPane.source, dir, m.leftPane.dirID, files)
	if len(m.leftPane.selected) != 2 || m.leftPane.hiddenSelected() != 1 {
		t.Errorf("selected %v, hidden %d", m.leftPane.selected, m.leftPane.hiddenSelected())
	}
}

// A new folder the filter hides is announced, not lost; a filter being typed closes when
// the pane goes elsewhere.
func TestFocusedEntryHiddenAndFilterClosedOnNavigation(t *testing.T) {
	dir := sortDir(t)
	m := newTestModel(t, dir, dir)
	m = send(t, m, filterKey)
	m = typeText(t, m, "*.go")
	m = send(t, m, press(tea.KeyEnter))
	m = send(t, m, alt('n'))
	m = typeText(t, m, "newdir")
	m = sendKeepNotice(t, m, press(tea.KeyEnter))
	if _, err := os.Stat(filepath.Join(dir, "newdir")); err != nil {
		t.Fatal(err)
	}
	if m.notice != "newdir is there, hidden by the filter (Esc clears it)" {
		t.Errorf("notice %q", m.notice)
	}

	m = send(t, m, filterKey) // Typing the filter, when the pane is taken elsewhere
	m = send(t, m, m.leftPane.loadDirectoryCmd(localFS{}, filepath.Join(dir, "sub"), "")())
	if top(m) != nil || m.leftPane.filter.Focused() || m.leftPane.filterShown() {
		t.Errorf("after navigation: modal %T, focused %v", top(m), m.leftPane.filter.Focused())
	}
	m = send(t, m, key('x')) // Goes to the quick search again
	if m.leftPane.search.Value() != "x" {
		t.Errorf("search %q", m.leftPane.search.Value())
	}
}
