package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
)

// The keys of the tab actions, as Bubble Tea reports them.
var (
	newTabKey   = ctrl('t')
	closeTabKey = ctrl('w')
	ctrlTab     = tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModCtrl}
	ctrlShTab   = tea.KeyPressMsg{Code: tea.KeyTab, Mod: tea.ModCtrl | tea.ModShift}
	altPgDown   = tea.KeyPressMsg{Code: tea.KeyPgDown, Mod: tea.ModAlt}
	altPgUp     = tea.KeyPressMsg{Code: tea.KeyPgUp, Mod: tea.ModAlt}
)

// tabPaths returns the directories of side s's tabs, in order, with the one shown in [].
func tabPaths(m model, s int) string {
	t := m.tabs[s]
	panes := t.saved
	if len(panes) < 2 {
		panes, t.current = []pane{{}}, 0
	}
	var out []string
	for i, p := range panes {
		if i == t.current {
			out = append(out, "["+m.sidePane(s).path+"]")
		} else {
			out = append(out, p.path)
		}
	}
	return strings.Join(out, " ")
}

func TestTabsOpenCloseAndCycle(t *testing.T) {
	const projects, docs, src = "/home/user/projects", "/home/user/projects/docs", "/home/user/projects/src"
	m := goldenModel(t, 80, 24, fixtureHome(), projects, "/home/user/backup")
	m = send(t, m, closeTabKey) // The last tab stays
	m = send(t, m, ctrlTab)     // Nothing to go to
	if got := tabPaths(m, sideLeft); got != "["+projects+"]" {
		t.Fatalf("one tab: %s", got)
	}

	m = send(t, cursorTo(t, m, "notes.txt"), press(tea.KeyInsert)) // Tab 1 has a selection
	at := cursorName(t, m.leftPane)
	m = send(t, m, newTabKey)
	if got := tabPaths(m, sideLeft); got != projects+" ["+projects+"]" {
		t.Fatalf("after Ctrl+T: %s", got)
	}
	if !m.leftPane.active || m.leftPane.id == 0 || len(m.leftPane.selected) != 0 || cursorName(t, m.leftPane) != at {
		t.Errorf("new tab: active %v, id %d, selected %v, cursor on %s; want it on %s, no selection", m.leftPane.active, m.leftPane.id, m.leftPane.selected, cursorName(t, m.leftPane), at)
	}
	if m.tabs[sideRight].count() != 1 {
		t.Error("the right side got a tab")
	}
	m = enter(t, m, "docs")
	m = send(t, cursorTo(t, m, "readme.md"), newTabKey)
	m = enter(t, m, "..")
	m = enter(t, m, "src")
	if got := tabPaths(m, sideLeft); got != projects+" "+docs+" ["+src+"]" {
		t.Fatalf("three tabs: %s", got)
	}

	for _, step := range []struct {
		key  tea.KeyPressMsg
		want string
	}{
		{ctrlTab, "[" + projects + "] " + docs + " " + src}, // Round the end
		{ctrlShTab, projects + " " + docs + " [" + src + "]"},
		{altPgUp, projects + " [" + docs + "] " + src},
		{altPgDown, projects + " " + docs + " [" + src + "]"},
		{altPgUp, projects + " [" + docs + "] " + src},
	} {
		m = send(t, m, step.key)
		if got := tabPaths(m, sideLeft); got != step.want {
			t.Fatalf("after %s: %s, want %s", step.key, got, step.want)
		}
	}
	if cursorName(t, m.leftPane) != "readme.md" {
		t.Errorf("tab 2 came back with the cursor on %s", cursorName(t, m.leftPane))
	}
	m = send(t, m, ctrlShTab)
	if _, ok := m.leftPane.selected[projects+"/notes.txt"]; !ok || m.leftPane.id != 0 {
		t.Errorf("tab 1 came back without its selection: %v, id %d", m.leftPane.selected, m.leftPane.id)
	}

	ids := map[int]bool{m.rightPane.id: true}
	for _, p := range m.everyPane() {
		if ids[p.id] && p.id != m.rightPane.id {
			t.Errorf("two panes with id %d", p.id)
		}
		ids[p.id] = true
	}

	// Closing shows the next tab, or the one before the last.
	m = send(t, m, closeTabKey)
	if got := tabPaths(m, sideLeft); got != "["+docs+"] "+src {
		t.Fatalf("closed tab 1: %s", got)
	}
	m = send(t, send(t, m, ctrlTab), closeTabKey)
	if got := tabPaths(m, sideLeft); got != "["+docs+"]" || m.tabs[sideLeft].saved != nil {
		t.Fatalf("closed the last tab: %s, %d saved", got, len(m.tabs[sideLeft].saved))
	}
	m = send(t, m, closeTabKey)
	if got := tabPaths(m, sideLeft); got != "["+docs+"]" {
		t.Fatalf("closed the only tab: %s", got)
	}
	m = send(t, m, newTabKey)
	if ids[m.leftPane.id] {
		t.Errorf("a new tab took the id %d of a closed one", m.leftPane.id)
	}

	// The right side's tabs are its own, and a tab shown keeps its side's focus.
	m = send(t, send(t, m, press(tea.KeyTab)), newTabKey)
	if m.tabs[sideRight].count() != 2 || m.tabs[sideLeft].count() != 2 || !m.rightPane.active || m.leftPane.active {
		t.Errorf("right Ctrl+T: %s | %s", tabPaths(m, sideLeft), tabPaths(m, sideRight))
	}
	m = send(t, m, ctrlTab)
	if !m.rightPane.active || m.leftPane.active || m.tabs[sideRight].current != 0 || m.tabs[sideLeft].current != 1 {
		t.Errorf("right Ctrl+Tab moved the wrong side or the focus: %d %d", m.tabs[sideLeft].current, m.tabs[sideRight].current)
	}
}

// A tab's own size follows the terminal while it is hidden.
func TestTabShownTakesThePanesSize(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, newTabKey)
	m = send(t, m, tea.WindowSizeMsg{Width: 50, Height: 10})
	w, h := m.leftPane.width, m.leftPane.height
	m = send(t, m, ctrlTab)
	if m.leftPane.width != w || m.leftPane.height != h || w == 0 {
		t.Errorf("tab shown at %dx%d, want %dx%d", m.leftPane.width, m.leftPane.height, w, h)
	}
}

// A listing a tab asked for before it was hidden still takes it there; a git status for a
// hidden tab is dropped; a result for a closed tab reaches no pane.
func TestResultsForHiddenTabs(t *testing.T) {
	const projects, docs = "/home/user/projects", "/home/user/projects/docs"
	m := goldenModel(t, 80, 24, fixtureHome(), projects, "/home/user/backup")
	m, nav := hold(t, cursorTo(t, m, "docs"), press(tea.KeyEnter))
	m = send(t, m, newTabKey) // Before the listing came
	if got := tabPaths(m, sideLeft); got != projects+" ["+projects+"]" {
		t.Fatalf("%s", got)
	}
	m = send(t, m, nav())
	if got := tabPaths(m, sideLeft); got != docs+" ["+projects+"]" {
		t.Fatalf("the hidden tab did not take its listing: %s", got)
	}
	if hidden := m.tabs[sideLeft].saved[0]; hidden.pending != 0 || hidden.shownSeq != hidden.loadSeq || cursorName(t, hidden) != ".." {
		t.Errorf("hidden tab: pending %d, shown %d of %d", hidden.pending, hidden.shownSeq, hidden.loadSeq)
	}

	hiddenID := m.tabs[sideLeft].saved[0].id
	m = send(t, m, gitLoadedMsg{paneID: hiddenID, seq: 99, source: m.leftPane.source, dir: docs, root: "/home/user/projects", status: headerStatus(docs)})
	if m.tabs[sideLeft].saved[0].git != nil {
		t.Error("a hidden tab took a git status")
	}

	m = send(t, m, ctrlTab)
	if m.leftPane.path != docs || m.leftPane.id != hiddenID || cursorName(t, m.leftPane) != ".." {
		t.Errorf("tab 1 shown on %s, id %d", m.leftPane.path, m.leftPane.id)
	}

	// A tab closed while its listing is on its way: the listing reaches no pane.
	m, reload := hold(t, m, ctrl('r'))
	m = send(t, m, closeTabKey)
	before := tabPaths(m, sideLeft)
	m = send(t, m, reload())
	if got := tabPaths(m, sideLeft); got != before || m.leftPane.path != projects {
		t.Errorf("a closed tab's listing changed %s into %s", before, got)
	}
}

// The watcher watches only the directories shown: a hidden tab's directory is not watched,
// its events are none of its business, and a burst under way is dropped when its tab is
// hidden; the tab is read again when it is shown.
func TestTabsWatchOnlyTheDirectoriesShown(t *testing.T) {
	base, other := t.TempDir(), t.TempDir()
	a, b := filepath.Join(base, "a"), filepath.Join(base, "b")
	mkdirs(t, base, "a", "b")
	m, fw, ticks := watchedModel(t, a, other, nil)
	m = send(t, m, newTabKey)
	m = send(t, m, m.leftPane.loadDirectoryCmd(localFS{}, b, "")())
	if got := fw.watching(); !slices.Equal(got, []string{b, other}) {
		t.Fatalf("watching %v, want tab 2's %s and the right pane's", got, b)
	}

	writeFiles(t, a, "", "new.txt")
	m = changed(t, m, fw, t0, a) // Not watched: an event from before the switch
	if len(*ticks) != 0 {
		t.Fatalf("an event in a hidden tab's directory started %d timers", len(*ticks))
	}

	m = changed(t, m, fw, t0, b) // A burst in tab 2, then tab 1 is shown
	if len(*ticks) != 1 {
		t.Fatalf("timers %v", *ticks)
	}
	m = send(t, m, ctrlTab)
	if got := fw.watching(); !slices.Equal(got, []string{a, other}) {
		t.Fatalf("after the switch, watching %v", got)
	}
	if !listed(m.leftPane, "new.txt") {
		t.Error("tab 1 was not read again when shown")
	}
	seq := m.tabs[sideLeft].saved[1].loadSeq
	m = fire(t, m, ticks, t0.Add(ms(300)))
	if hidden := m.tabs[sideLeft].saved[1]; hidden.loadSeq != seq || hidden.watch != (watchBurst{}) {
		t.Errorf("the hidden tab's timer reloaded it: seq %d → %d, burst %+v", seq, hidden.loadSeq, hidden.watch)
	}
}

// A job reloads the panes shown on its directories; a hidden tab there is read again when
// it is shown.
func TestJobReloadsAHiddenTabWhenShown(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "x", "c")
	m := newTestModel(t, src, dst)
	m = send(t, send(t, m, press(tea.KeyTab)), newTabKey) // Two tabs on dst
	m = send(t, send(t, m, ctrlTab), press(tea.KeyTab))   // Tab 1 shown, tab 2 hidden; left active
	m = send(t, cursorTo(t, m, "c"), alt('c'))
	if !listed(m.rightPane, "c") {
		t.Fatal("the destination pane was not reloaded")
	}
	if listed(m.tabs[sideRight].saved[1], "c") {
		t.Fatal("the hidden tab was reloaded")
	}
	m = send(t, send(t, m, press(tea.KeyTab)), altPgDown)
	if m.tabs[sideRight].current != 1 || !listed(m.rightPane, "c") {
		t.Errorf("tab 2 shown without the copy: %s", names(m.rightPane.files))
	}
}

// The strip with the tabs' names only ever takes the room the rest of the header does not
// need: with them, a header shows the same path, branch and notes as without. The numbers
// alone, or "2/5", may take the free space's room and shrink the path's directories to
// their first letter, but keep the last one whole, the branch and the order.
func TestTabStripGivesWayFirst(t *testing.T) {
	src := spaceFS{fixtureFS: fixtureColumns(), free: 41 << 30}
	m := goldenModel(t, 120, 12, src, "/home/user/mix", "/home/user/other")
	m = withGit(m)
	m.leftPane.sort.key = sortTime
	st := &m.styles
	l := m.listing()
	for _, labels := range [][]string{
		{"mix", "other", "~", "a very long folder name"},
		{"1", "2", "3", "4", "5", "6", "7", "8", "9", "10", "11", "12"},
	} {
		hasTime := func(note []span) bool {
			return slices.ContainsFunc(note, func(s span) bool { return s.text == "↓time" })
		}
		levels := map[string]int{}
		for inner := 0; inner <= 120; inner++ {
			tl := l
			tl.tabs = tabStrip{labels: labels, current: 1}
			with, without := m.leftPane.header(st, tl, inner), m.leftPane.header(st, l, inner)
			if !with.fits(inner) {
				t.Errorf("inner %d: the header with tabs does not fit", inner)
			}
			rest := with
			n := len(with.title) - len(without.title)
			if n <= 0 {
				levels["none"]++
				if !sameText(with, without) {
					t.Errorf("inner %d: no strip, yet %+v differs from %+v", inner, with, without)
				}
				continue
			}
			strip := with.title[:n]
			rest.title = with.title[n:]
			named := strings.Contains(strip[0].text, " ")
			switch {
			case named:
				levels["names"]++
				if !sameText(rest, without) {
					t.Errorf("inner %d: with names %+v, without %+v", inner, rest, without)
				}
			default:
				levels[strip[0].text]++
				path := strings.TrimSpace(rest.title[0].text)
				if !strings.HasSuffix(path, "/mix") || strings.HasPrefix(path, "…") || hasTime(without.note) && !hasTime(rest.note) ||
					len(rest.title) != len(without.title) || rest.title[1].text != without.title[1].text {
					t.Errorf("inner %d: the numbers took more than their room: %+v, without %+v", inner, rest, without)
				}
			}
		}
		if levels["names"] == 0 && len(labels) == 4 || levels["2/12"] == 0 && len(labels) == 12 || levels["none"] == 0 {
			t.Errorf("%d tabs: levels seen %v", len(labels), levels)
		}
	}
}

// The tab strip in the header at several widths: names, names cut short, numbers, none;
// the right pane's in ASCII.
func TestGoldenTabs(t *testing.T) {
	for _, width := range []int{120, 80, 60, 44, 30, 20} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			golden.RequireEqual(t, frame(tabbedModel(t, width)))
		})
	}
	t.Run("ascii", func(t *testing.T) {
		m := tabbedModel(t, 80)
		m.env.asciiOnly = true
		golden.RequireEqual(t, frame(m))
	})
}

// The colours of the strip: the tab shown, the others and the separators. Without colour
// and in ASCII, the numbers with the tab shown in reverse video.
func TestGoldenTabsANSI(t *testing.T) {
	golden.RequireEqual(t, tabbedModel(t, 100).render()+"\n")
	t.Run("mono_ascii", func(t *testing.T) {
		m := tabbedModel(t, 80)
		m.env.asciiOnly = true
		m.styles = newStyles(palette{}, true)
		top, _, _ := strings.Cut(m.render(), "\n")
		if !strings.Contains(ansi.Strip(top), "1 2 3 - ") {
			t.Fatalf("not at the numbers: %s", ansi.Strip(top))
		}
		golden.RequireEqual(t, top+"\n")
	})
}

// tabbedModel has three tabs on the left, the second shown, one on a long name, and two on
// the right, the second on a name in Hebrew, the first shown. The paths are short, so that
// the strip has room at some widths and not at others.
func tabbedModel(t *testing.T, width int) model {
	t.Helper()
	src := spaceFS{fixtureFS: newFixtureFS(map[string]string{
		"/proj/src/main.go":                      "",
		"/proj/a folder with a very long name/x": "",
		"/proj/notes.txt":                        "",
		"/back/old.txt":                          "",
		"/מסמכים/x":                              "",
	}), free: 41 << 30}
	m := goldenModel(t, width, 8, src, "/proj", "/back")
	m = send(t, m, newTabKey)
	m = enter(t, m, "src")
	m = send(t, m, newTabKey)
	m = enter(t, m, "..")
	m = enter(t, m, "a folder with a very long name")
	m = send(t, m, altPgUp)
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, newTabKey)
	m = send(t, m, m.rightPane.loadDirectoryCmd(src, "/מסמכים", "")())
	m = send(t, m, altPgUp)
	return send(t, m, press(tea.KeyTab))
}

func TestTabKeys(t *testing.T) {
	for _, name := range []string{"new_tab", "close_tab", "next_tab", "previous_tab"} {
		for _, k := range keysOf(defaultActions(), name) {
			if slices.Contains(paneKeys, k) || typesText(k) {
				t.Errorf("%s: %s is a key of the pane, or types", name, k)
			}
			if got, err := normalizeKey(strings.ToUpper(k)); err != nil || got != k {
				t.Errorf("%s: the config cannot write %s (%q, %v)", name, k, got, err)
			}
		}
	}
	path := writeConfig(t, "[keys]\nnext_tab = [\"Ctrl+PgDown\"]\nprevious_tab = [\"ctrl+pgup\", \"Ctrl+Shift+Tab\"]\nnew_tab = [\"alt+Insert\"]")
	c, actions, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := keysOf(actions, "next_tab"); !slices.Equal(got, []string{"ctrl+pgdown"}) {
		t.Errorf("next_tab keys %q", got)
	}
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m.setConfig(c, actions)
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyInsert, Mod: tea.ModAlt})
	m = send(t, m, ctrl('t')) // No longer a key
	if m.tabs[sideLeft].count() != 2 {
		t.Fatalf("%d tabs", m.tabs[sideLeft].count())
	}
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyPgDown, Mod: tea.ModCtrl})
	if m.tabs[sideLeft].current != 0 {
		t.Error("the rebound key did not go to the next tab")
	}
	m = send(t, m, altPgDown) // Taken from next_tab
	if m.tabs[sideLeft].current != 0 {
		t.Error("the old key still goes to the next tab")
	}
}

// Quitting saves both sides' tabs: their directories, orders and filters, and the tab shown;
// a tab on another source than the local filesystem is left out.
func TestQuitSavesTheTabs(t *testing.T) {
	base := t.TempDir()
	a, b, c := filepath.Join(base, "a"), filepath.Join(base, "b"), filepath.Join(base, "c")
	mkdirs(t, base, "a", "b", "c")
	writeFiles(t, c, "", "one.go", "two.txt")
	m := newTestModel(t, a, b)
	m.statePath = filepath.Join(t.TempDir(), "state.json")
	m = send(t, m, newTabKey)
	m = send(t, m, m.leftPane.loadDirectoryCmd(localFS{}, c, "")())
	m = send(t, m, ctrl('f')) // Filter, typed and kept
	m = send(t, typeText(t, m, ".go"), press(tea.KeyEnter))
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyF5, Mod: tea.ModCtrl}) // By time
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, newTabKey)
	m = send(t, m, newTabKey)
	m.tabs[sideRight].saved[0].source = trashSource{} // Never reopened
	m = send(t, m, altPgUp)
	if err := saveOnExit(m); err != nil {
		t.Fatal(err)
	}
	st, err := readState(m.statePath)
	if err != nil {
		t.Fatal(err)
	}
	byTime := defaultSort
	byTime.key = sortTime
	if st.Tabs == nil || st.RightDir != b ||
		sideSummary(st.Tabs.Left) != fmt.Sprintf("1: %s %+v  ; %s %+v .go", a, defaultSort, c, byTime) ||
		sideSummary(st.Tabs.Right) != fmt.Sprintf("0: %s %+v  ; %s %+v ", b, defaultSort, b, defaultSort) {
		got, _ := json.Marshal(st.Tabs)
		t.Errorf("saved %s, right_dir %s", got, st.RightDir)
	}
}

// sideSummary writes a side's saved tabs as "current: dir spec filter ; ...".
func sideSummary(side savedSide) string {
	var tabs []string
	for _, t := range side.Tabs {
		tabs = append(tabs, fmt.Sprintf("%s %+v %s", t.Dir, t.spec(defaultSort), t.Filter))
	}
	return fmt.Sprintf("%d: %s", side.Current, strings.Join(tabs, " ; "))
}

func boolp(b bool) *bool { return &b }

// A shown tab on another source is left out, and the side's tab shown is the one before it.
func TestSavedTabsWithTheShownTabElsewhere(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	for i := range 2 {
		m.leftPane.source = localFS{}
		m.leftPane.path = fmt.Sprint("/t", i)
		m = send(t, m, newTabKey)
	}
	m.leftPane.source = trashSource{} // Tab 3 of 3, shown
	got := m.savedTabs()
	if s := sideSummary(got.Left); s != fmt.Sprintf("1: /t0 %+v  ; /t1 %+v ", defaultSort, defaultSort) {
		t.Errorf("left %s", s)
	}
	if len(got.Right.Tabs) != 0 {
		t.Errorf("right %+v: its pane is on fixtureFS", got.Right)
	}
}

// Twin starts with the tabs saved: the left side's first on the working directory, and
// shown; the right side on the tab it showed; tabs whose directory is gone left out.
func TestStartRestoresTheTabs(t *testing.T) {
	base := t.TempDir()
	l2, r1, r3 := filepath.Join(base, "l2"), filepath.Join(base, "r1"), filepath.Join(base, "r3")
	mkdirs(t, base, "l2", "r1", "r3")
	gone := filepath.Join(base, "gone")
	tabs := savedTabs{
		Left: savedSide{Current: 2, Tabs: []savedTab{
			{Dir: base, Filter: "x"}, // Not the working directory: a tab of its own after it
			{Dir: gone},
			{Dir: l2, Sort: "size", Reverse: boolp(true), DirsFirst: boolp(false), Filter: "*.go"}, // Natural left out: defaultSort's
			{Dir: "relative"},
		}},
		Right: savedSide{Current: 1, Tabs: []savedTab{{Dir: r1, Sort: "ext"}, {Dir: gone}, {Dir: r3}}},
	}
	data, err := json.Marshal(state{Favorites: []string{}, RightDir: r3, Tabs: &tabs})
	if err != nil {
		t.Fatal(err)
	}
	cwd, _ := startIn(t, "[panes]\nshow_hidden = false\n[view]\nmode = \"brief\"", string(data))
	m := initialModel()
	if m.startErr != nil {
		t.Fatal(m.startErr)
	}
	if got := tabPaths(m, sideLeft); got != "["+cwd+"] "+base+" "+l2 {
		t.Errorf("left tabs %s", got)
	}
	if got := tabPaths(m, sideRight); got != "["+r1+"] "+r3 {
		t.Errorf("right tabs %s, want r1 shown: the tab shown is gone", got)
	}
	if m.leftPane.filter.Value() != "" || !m.leftPane.active || m.rightPane.active {
		t.Errorf("left tab 1: filter %q, active %v", m.leftPane.filter.Value(), m.leftPane.active)
	}
	hidden := m.tabs[sideLeft].saved[2]
	if f := m.tabs[sideLeft].saved[1].filter.Value(); f != "x" {
		t.Errorf("the saved first tab lost its filter: %q", f)
	}
	if hidden.sort != (sortSpec{key: sortSize, reverse: true, dirsFirst: false, natural: true}) || hidden.filter.Value() != "*.go" ||
		hidden.mode != listingBrief || !hidden.hideHidden {
		t.Errorf("left tab 2: sort %+v, filter %q, mode %v, hide %v", hidden.sort, hidden.filter.Value(), hidden.mode, hidden.hideHidden)
	}
	if m.rightPane.sort != (sortSpec{key: sortExt, dirsFirst: true, natural: true}) || m.rightPane.mode != listingBrief {
		t.Errorf("right tab 1: %+v, mode %v", m.rightPane.sort, m.rightPane.mode)
	}
	if ids := []int{m.leftPane.id, m.rightPane.id, hidden.id, m.tabs[sideRight].saved[1].id}; len(slices.Compact(slices.Sorted(slices.Values(ids)))) != 4 {
		t.Errorf("ids %v", ids)
	}

	// The tabs come up: a hidden one is read when it is shown.
	m.configPath, m.newWatcher = "", nil // Init would watch them, which send would wait on
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 24})
	m = send(t, m, m.Init()())
	writeFiles(t, l2, "", "main.go", "notes.txt")
	m = send(t, m, ctrlShTab)
	if got := names(m.leftPane.files); got != ".. main.go" {
		t.Errorf("left tab 2 shows %q, want its filter applied", got)
	}
}

// Without a tab left to restore, a side has one, as before tabs: the right one on the
// working directory.
func TestRestoreSide(t *testing.T) {
	isDir := func(dir string) bool { return dir != "/gone" }
	tabs, cur := restoreSide(savedSide{Tabs: []savedTab{{Dir: "/gone"}}, Current: 0}, "", "/cwd", isDir)
	if len(tabs) != 1 || tabs[0].Dir != "/cwd" || tabs[0].spec(defaultSort) != defaultSort || cur != 0 {
		t.Errorf("%+v %d", tabs, cur)
	}
	tabs, cur = restoreSide(savedSide{}, "/cwd", "/x", isDir)
	if len(tabs) != 1 || tabs[0].Dir != "/cwd" || cur != 0 {
		t.Errorf("%+v %d", tabs, cur)
	}
	tabs, cur = restoreSide(savedSide{Tabs: []savedTab{{Dir: "/gone"}, {Dir: "/b"}, {Dir: "/gone"}}, Current: 2}, "", "/cwd", isDir)
	if len(tabs) != 1 || tabs[0].Dir != "/b" || cur != 0 {
		t.Errorf("%+v %d", tabs, cur)
	}
	tabs, cur = restoreSide(savedSide{Tabs: []savedTab{{Dir: "/a"}, {Dir: "/b"}}, Current: 7}, "", "/cwd", isDir)
	if len(tabs) != 2 || cur != 1 {
		t.Errorf("an index past the end: %+v %d", tabs, cur)
	}
}

// The strip uses the names of the tabs' directories, the home as "~", the root as "/".
func TestTabLabel(t *testing.T) {
	for _, tt := range []struct{ path, want string }{
		{"/home/user", "~"},
		{"/", "/"},
		{"/home/user/src", "src"},
		{"/data/" + strings.Repeat("x", 30), "xxxxxxxx…xxxxxxx"},
	} {
		if got := tabLabel(pane{source: localFS{}, path: tt.path}, "/home/user"); got != tt.want || ansi.StringWidth(got) > maxTabLabel {
			t.Errorf("tabLabel(%s) = %q, want %q", tt.path, got, tt.want)
		}
	}
}

// Right side with no saved tab left: where right_dir says, as before tabs.
func TestStartRightFallsBackToRightDir(t *testing.T) {
	right := t.TempDir()
	tabs := savedTabs{Right: savedSide{Tabs: []savedTab{{Dir: "/gone/away"}}}}
	data, err := json.Marshal(state{Favorites: []string{}, RightDir: right, Tabs: &tabs})
	if err != nil {
		t.Fatal(err)
	}
	startIn(t, "", string(data))
	if m := initialModel(); m.rightPane.path != right || m.tabs[sideRight].count() != 1 {
		t.Errorf("right pane on %s, want %s", m.rightPane.path, right)
	}
}

// A hidden tab follows a rename of its directory, or of an entry it lists: shown, it is in
// the same place under the new name, with the cursor and the selection where they were.
func TestHiddenTabsFollowARename(t *testing.T) {
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "old/sub")
	writeFiles(t, dir, "data", "keep.txt")
	writeFiles(t, filepath.Join(dir, "old", "sub"), "data", "f")
	m := newTestModel(t, dir, dir)
	m = send(t, m, press(tea.KeyTab))
	m = send(t, m, press(tea.KeyDown)) // On old
	m = send(t, m, newTabKey)          // Tab 2
	m = send(t, m, press(tea.KeyEnter))
	m = send(t, send(t, m, press(tea.KeyDown)), press(tea.KeyEnter))  // old/sub
	m = send(t, send(t, m, press(tea.KeyDown)), press(tea.KeyInsert)) // f selected
	m = send(t, m, newTabKey)                                         // Tab 3
	m = send(t, send(t, m, press(tea.KeyHome)), press(tea.KeyEnter))  // old
	m = send(t, send(t, m, press(tea.KeyHome)), press(tea.KeyEnter))  // dir
	if got := tabPaths(m, sideRight); got != dir+" "+filepath.Join(dir, "old", "sub")+" ["+dir+"]" {
		t.Fatalf("right tabs %s", got)
	}
	m = renameTo(t, cursorTo(t, send(t, m, press(tea.KeyTab)), "old"), "new")
	if got := tabPaths(m, sideRight); got != dir+" "+filepath.Join(dir, "new", "sub")+" ["+dir+"]" {
		t.Fatalf("after the rename, right tabs %s", got)
	}
	m = send(t, send(t, m, press(tea.KeyTab)), altPgUp)
	f := filepath.Join(dir, "new", "sub", "f")
	if _, ok := m.rightPane.selected[f]; !ok || m.rightPane.path != filepath.Dir(f) || len(m.errLog) != 0 || cursorName(t, m.rightPane) != "f" {
		t.Errorf("tab 2 on %s, selected %v, log %v", m.rightPane.path, m.rightPane.selected, m.errLog)
	}
	if names(m.rightPane.selectedFiles()) != "f" {
		t.Errorf("selection %v", m.rightPane.selected)
	}
	m = send(t, m, altPgUp)
	if cursorName(t, m.rightPane) != "new" {
		t.Errorf("tab 1's cursor on %s, want new", cursorName(t, m.rightPane))
	}
}

// A listing a hidden tab asked for, still on its way when the tab is shown again, takes the
// place of the read showTab skips; if it fails, the tab is read then.
func TestShownTabRereadsWhenItsPendingListingFails(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, newTabKey)
	m, nav := hold(t, cursorTo(t, m, "locked"), press(tea.KeyEnter)) // Cannot be read
	m = send(t, send(t, m, ctrlTab), ctrlTab)
	if !m.leftPane.stale || m.leftPane.pending == 0 {
		t.Fatalf("tab 2 shown: stale %v, pending %d", m.leftPane.stale, m.leftPane.pending)
	}
	seq := m.leftPane.loadSeq
	m = send(t, m, nav())
	if m.leftPane.loadSeq != seq+1 || m.leftPane.stale || m.leftPane.path != "/home/user/projects" {
		t.Errorf("after the failed listing: seq %d → %d, stale %v, on %s", seq, m.leftPane.loadSeq, m.leftPane.stale, m.leftPane.path)
	}
}

// Changes of the config and of git reach the hidden tabs too.
func TestConfigAndGitReachHiddenTabs(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, send(t, m, newTabKey), ctrlTab)
	m.tabs[sideLeft].saved[1].git = headerStatus("/home/user/projects")
	m.cfg.View.Git = boolp(false)
	m.setGit(true)
	if m.tabs[sideLeft].saved[1].git != nil {
		t.Error("git off left a hidden tab's status")
	}
	c := m.cfg
	c.View.Mode, c.Panes.Sort, c.Panes.ShowHidden = "brief", "size", boolp(false)
	m.setConfig(c, m.actions)
	hidden := m.tabs[sideLeft].saved[1]
	if hidden.mode != listingBrief || hidden.sort.key != sortSize || !hidden.hideHidden {
		t.Errorf("hidden tab: mode %v, sort %+v, hide %v", hidden.mode, hidden.sort, hidden.hideHidden)
	}
}

// Ctrl+W on the right side closes the right side's tab.
func TestCloseTabOnTheRight(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, newTabKey)
	m = send(t, m, press(tea.KeyTab))
	m = send(t, send(t, m, newTabKey), newTabKey)
	m = send(t, send(t, m, altPgUp), closeTabKey)
	if m.tabs[sideRight].count() != 2 || m.tabs[sideRight].current != 1 || m.tabs[sideLeft].count() != 2 || !m.rightPane.active {
		t.Errorf("right %d tabs on %d, left %d", m.tabs[sideRight].count(), m.tabs[sideRight].current, m.tabs[sideLeft].count())
	}
}

// The left side's first tab is the working directory: saved elsewhere, a tab on it comes
// first, and the saved ones follow.
func TestRestoreSideInsertsTheWorkingDirectory(t *testing.T) {
	isDir := func(dir string) bool { return dir != "/gone" }
	side := savedSide{Tabs: []savedTab{{Dir: "/a", Filter: "x"}, {Dir: "/b"}}, Current: 1}
	tabs, cur := restoreSide(side, "/cwd", "/x", isDir)
	if len(tabs) != 3 || tabs[0] != (savedTab{Dir: "/cwd"}) || tabs[1].Dir != "/a" || tabs[1].Filter != "x" || tabs[2].Dir != "/b" || cur != 2 {
		t.Errorf("%+v %d", tabs, cur)
	}
	side.Tabs[0].Dir = "/cwd" // Saved there: the same tab, its filter kept
	tabs, _ = restoreSide(side, "/cwd", "/x", isDir)
	if len(tabs) != 2 || tabs[0].Dir != "/cwd" || tabs[0].Filter != "x" {
		t.Errorf("%+v", tabs)
	}
}

// Only the parts of a tab's order the user changed are saved: a tab that sorted as the
// config said follows the config's next order; one the user sorted otherwise keeps its own.
func TestSavedSortFollowsTheConfig(t *testing.T) {
	bySize := panesConfig{Sort: "size"}
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m.leftPane.source, m.rightPane.source = localFS{}, localFS{}
	m.cfg.Panes = bySize
	m.leftPane.sort, m.rightPane.sort = bySize.spec(), bySize.spec()
	m.rightPane.sort.key = sortExt // The user's choice
	saved := m.savedTabs()
	if tab := saved.Left.Tabs[0]; tab.Sort != "" || tab.Reverse != nil || tab.DirsFirst != nil || tab.Natural != nil {
		t.Errorf("a tab sorted as the config says saved %+v", tab)
	}
	if tab := saved.Right.Tabs[0]; tab.Sort != "ext" {
		t.Errorf("the user's order saved as %+v", tab)
	}

	byTime := panesConfig{Sort: "time"}
	n := newModel("/home/user/projects", "/home/user/backup")
	n.cfg.Panes = byTime
	n.restoreTabs(saved, "/home/user/projects", "/home/user/backup", func(string) bool { return true })
	if n.leftPane.sort != byTime.spec() {
		t.Errorf("left sorts by %+v, want the config's %+v", n.leftPane.sort, byTime.spec())
	}
	if want := (sortSpec{key: sortExt, dirsFirst: true, natural: true}); n.rightPane.sort != want {
		t.Errorf("right sorts by %+v, want the user's %+v", n.rightPane.sort, want)
	}
}

// A hidden tab with a listing on its way when its folder is renamed never installs that
// listing of the old path; shown, it is read under the new name.
func TestFollowRenameDropsAPendingListing(t *testing.T) {
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "old/sub")
	writeFiles(t, filepath.Join(dir, "old", "sub"), "data", "f")
	m := newTestModel(t, filepath.Join(dir, "old"), dir)
	m, nav := hold(t, cursorTo(t, m, "sub"), press(tea.KeyEnter))
	m = send(t, m, newTabKey) // Tab 1 hidden, its listing of old/sub on its way
	listing := nav()          // Read before the rename
	if err := os.Rename(filepath.Join(dir, "old"), filepath.Join(dir, "new")); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, renamedMsg{paneID: m.rightPane.id, source: localFS{}, dir: dir, oldPath: filepath.Join(dir, "old"), newPath: filepath.Join(dir, "new")})
	hidden := m.tabs[sideLeft].saved[0]
	if hidden.path != filepath.Join(dir, "new") || hidden.pending != 0 || !hidden.stale {
		t.Fatalf("hidden tab on %s, pending %d, stale %v", hidden.path, hidden.pending, hidden.stale)
	}
	m = send(t, m, listing)
	if got := m.tabs[sideLeft].saved[0].path; got != filepath.Join(dir, "new") {
		t.Fatalf("the old path's listing took the hidden tab to %s", got)
	}
	m = send(t, m, ctrlShTab)
	if m.leftPane.path != filepath.Join(dir, "new") || !listed(m.leftPane, "sub") || m.leftPane.stale {
		t.Errorf("tab 1 shown on %s: %s, stale %v", m.leftPane.path, names(m.leftPane.files), m.leftPane.stale)
	}
}

// The history's cursor entry follows a rename too.
func TestFollowRenameKeepsTheHistoryFocus(t *testing.T) {
	p := newPane(5, localFS{}, "/a/b")
	p.history = dirHistory{entries: []historyEntry{{path: "/a", focus: "b"}, {path: "/a/b"}}, pos: 1}
	p.followRename("/a/b", "/a/c")
	if got := p.history.entries; got[0] != (historyEntry{path: "/a", focus: "c"}) || got[1].path != "/a/c" || p.path != "/a/c" {
		t.Errorf("history %+v, path %s", got, p.path)
	}
}

// TestHidingATabStopsItsSizing: a pane hidden as a tab cancels its folder-size walk and
// empties its queue, keeping the sizes it has; a slice still under way reports to no one.
func TestHidingATabStopsItsSizing(t *testing.T) {
	var p pane
	cancelled := false
	p.sizing = dirSizing{
		sizes:   map[string]dirSize{"/a/done": {state: sizeDone}},
		queue:   []string{"/a/next"},
		current: "/a/now",
		seq:     3,
		cancel:  func() { cancelled = true },
	}
	p.hide()
	if !cancelled || p.sizing.current != "" || p.sizing.queue != nil || p.sizing.cancel != nil {
		t.Fatalf("walk not stopped: cancelled=%v sizing=%+v", cancelled, p.sizing)
	}
	if p.sizing.seq == 3 {
		t.Error("seq not bumped: a late slice would still count")
	}
	if _, ok := p.sizing.sizes["/a/done"]; !ok {
		t.Error("a counted size was dropped")
	}
}

// TestCompareInANewTab: a tab opened with Ctrl+T shows its listing whole, so Compare runs
// on it at once rather than refusing it as read in part.
func TestCompareInANewTab(t *testing.T) {
	_, _, m := compareFixture(t)
	m = send(t, m, ctrl('t'))
	m = sendKeepingNotice(t, m, compareKey)
	if len(m.errLog) != 0 {
		t.Errorf("compare in a new tab refused: %v", m.errLog)
	}
}

// TestNewTabKeepsCountedSizes: a new tab starts with the folder sizes already counted, not
// with a count that was under way.
func TestNewTabKeepsCountedSizes(t *testing.T) {
	p := newPane(1, localFS{}, "/a")
	p.sizing.sizes = map[string]dirSize{"/a/done": {state: sizeDone}, "/a/busy": {state: sizeCounting}}
	d := p.duplicate(2)
	if _, ok := d.sizing.sizes["/a/done"]; !ok {
		t.Error("counted size not copied")
	}
	if _, ok := d.sizing.sizes["/a/busy"]; ok {
		t.Error("a count under way was copied")
	}
}

// TestFollowRenameKeepsFolderSizes: a hidden tab's counted sizes move with a rename.
func TestFollowRenameKeepsFolderSizes(t *testing.T) {
	p := newPane(1, localFS{}, "/a")
	p.sizing.sizes = map[string]dirSize{"/a/old": {state: sizeDone}, "/a/old/in": {state: sizeDone}, "/a/other": {state: sizeDone}}
	p.followRename("/a/old", "/a/new")
	for _, path := range []string{"/a/new", "/a/new/in", "/a/other"} {
		if _, ok := p.sizing.sizes[path]; !ok {
			t.Errorf("no size for %s: %v", path, p.sizing.sizes)
		}
	}
}
