package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

func init() {
	frecencySaveDelay = 0 // send runs the timer synchronously
	runZoxide = func(context.Context, ...string) ([]byte, error) {
		return nil, fmt.Errorf("tests never run zoxide: %w", exec.ErrNotFound)
	}
}

var (
	backKey    = tea.KeyPressMsg{Code: tea.KeyLeft, Mod: tea.ModAlt}
	forwardKey = tea.KeyPressMsg{Code: tea.KeyRight, Mod: tea.ModAlt}
	hotlistKey = tea.KeyPressMsg{Code: '\\', Mod: tea.ModCtrl}
)

// historyPaths are the paths of the left pane's history, oldest first, the one it is on
// marked with a *.
func historyPaths(m model) []string {
	h := m.leftPane.history
	var paths []string
	for i, e := range h.entries {
		if i == h.pos {
			paths = append(paths, "*"+e.path)
		} else {
			paths = append(paths, e.path)
		}
	}
	return paths
}

// enter puts the left pane's cursor on name and presses Enter.
func enter(t *testing.T, m model, name string) model {
	t.Helper()
	return send(t, cursorTo(t, m, name), press(tea.KeyEnter))
}

func TestDirHistory(t *testing.T) {
	var h dirHistory
	for _, p := range []string{"/a", "/b", "/b", "/c"} { // A visit to where it is adds nothing
		h = h.push(p)
	}
	if len(h.entries) != 3 || h.pos != 2 {
		t.Fatalf("after /a /b /b /c: %+v", h)
	}
	if got := h.back("/c"); !slices.Equal(got, []int{1, 0}) {
		t.Errorf("back from /c tries %v", got)
	}
	if got := h.back(""); !slices.Equal(got, []int{2, 1, 0}) { // In the trash: back to /c first
		t.Errorf("back from elsewhere tries %v", got)
	}
	shared := h
	h, ok := h.moveTo(0, "/a")
	if !ok || h.pos != 0 || !slices.Equal(h.forward(), []int{1, 2}) {
		t.Fatalf("moved to /a: %+v, %v", h, ok)
	}
	if _, ok := h.moveTo(1, "/other"); ok {
		t.Error("moved to an entry of another path")
	}
	h = h.remember("/a", "notes.txt")
	h = h.push("/d") // Branching drops what was forward
	if len(h.entries) != 2 || h.entries[0].focus != "notes.txt" || h.entries[1].path != "/d" || len(h.forward()) != 0 {
		t.Fatalf("after branching: %+v", h)
	}
	if shared.entries[0].focus != "" || shared.entries[1].path != "/b" {
		t.Errorf("an older copy changed: %+v", shared)
	}

	h = dirHistory{entries: []historyEntry{{path: "/a"}, {path: "/gone"}, {path: "/b"}, {path: "/gone"}, {path: "/c"}}, pos: 2}
	if w := h.without([]string{"/gone"}); len(w.entries) != 3 || w.entries[w.pos].path != "/b" {
		t.Errorf("without /gone: %+v", w)
	}
	if w := h.without([]string{"/b", "/a"}); len(w.entries) != 3 || w.pos != 0 || w.entries[0].path != "/gone" {
		t.Errorf("without the entry it is on: %+v", w)
	}

	h = dirHistory{}
	for i := range maxHistory + 10 {
		h = h.push(fmt.Sprintf("/%d", i))
	}
	if len(h.entries) != maxHistory || h.entries[0].path != "/10" || h.pos != maxHistory-1 {
		t.Fatalf("over the bound: %d entries from %s, pos %d", len(h.entries), h.entries[0].path, h.pos)
	}
}

func TestBackAndForward(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a/sub", "b")
	writeFiles(t, filepath.Join(root, "a"), "x", "f1", "f2")
	a, sub := filepath.Join(root, "a"), filepath.Join(root, "a", "sub")
	m := newTestModel(t, root, root)
	if !slices.Equal(historyPaths(m), []string{"*" + root}) {
		t.Fatalf("history at start %q", historyPaths(m))
	}
	if m.keymap["alt+left"].available(&m) {
		t.Error("Back is enabled with nowhere to go back to")
	}

	m = enter(t, m, "a")
	m = enter(t, m, "sub")
	m = send(t, m, press(tea.KeyEnter)) // ".." from sub: a navigation like any other
	if !slices.Equal(historyPaths(m), []string{root, a, sub, "*" + a}) {
		t.Fatalf("history %q", historyPaths(m))
	}
	m = cursorTo(t, m, "f2")

	m = send(t, m, backKey)
	if m.leftPane.path != sub || !slices.Equal(historyPaths(m), []string{root, a, "*" + sub, a}) {
		t.Fatalf("Back: at %s, history %q", m.leftPane.path, historyPaths(m))
	}
	m = send(t, m, alt('y')) // Alt+Y is Back too
	m = send(t, m, backKey)
	if m.leftPane.path != root || cursorName(t, m.leftPane) != "a" {
		t.Fatalf("Back twice more: at %s on %s", m.leftPane.path, cursorName(t, m.leftPane))
	}
	m = send(t, m, backKey) // Nothing before the first: the key does nothing
	if m.leftPane.path != root {
		t.Fatalf("Back from the first entry went to %s", m.leftPane.path)
	}

	m = send(t, m, forwardKey)
	m = send(t, m, alt('u')) // Alt+U is Forward too
	m = send(t, m, forwardKey)
	if m.leftPane.path != a || cursorName(t, m.leftPane) != "f2" {
		t.Fatalf("Forward to the end: at %s on %s; want the cursor back on f2", m.leftPane.path, cursorName(t, m.leftPane))
	}
	if m.keymap["alt+right"].available(&m) {
		t.Error("Forward is enabled at the newest entry")
	}

	// Going somewhere new from the middle drops the entries forward of it.
	m = send(t, m, backKey) // sub
	m = send(t, m, backKey) // a
	m = enter(t, m, "..")
	if !slices.Equal(historyPaths(m), []string{root, a, "*" + root}) {
		t.Fatalf("after Back and a new directory: %q", historyPaths(m))
	}
	m = send(t, m, forwardKey)
	if m.leftPane.path != root {
		t.Fatalf("Forward after branching went to %s", m.leftPane.path)
	}
	if len(m.errLog) != 0 {
		t.Fatalf("log %v", m.errLog)
	}
}

func TestBackSkipsDirectoriesThatAreGone(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a", "b", "c")
	a, b, c := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "c")
	m := newTestModel(t, a, root)
	m = load(t, m, false, localFS{}, b)
	m = load(t, m, false, localFS{}, c)
	if err := os.Remove(b); err != nil {
		t.Fatal(err)
	}

	m, cmd := hold(t, m, backKey)
	next, _ := m.Update(cmd()) // Not send: the notice would expire at once
	m = next.(model)
	if m.leftPane.path != a || !slices.Equal(historyPaths(m), []string{"*" + a, c}) { // b leaves the history
		t.Fatalf("Back over a gone directory: at %s, history %q", m.leftPane.path, historyPaths(m))
	}
	if !strings.Contains(m.notice, b) || len(m.errLog) != 0 {
		t.Fatalf("notice %q, log %v; want a notice that %s was skipped", m.notice, m.errLog, b)
	}

	// Every directory forward is gone: the pane stays, and says why.
	if err := os.Remove(c); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, forwardKey)
	if m.leftPane.path != a || m.leftPane.pending != 0 || !slices.Equal(historyPaths(m), []string{"*" + a}) {
		t.Fatalf("Forward with nothing left: at %s, pending %d, history %q", m.leftPane.path, m.leftPane.pending, historyPaths(m))
	}
	if len(m.errLog) == 0 || !strings.Contains(m.errLog[len(m.errLog)-1].text, "no directory left") {
		t.Fatalf("log %v", m.errLog)
	}
}

func TestUnreadableHistoryEntryIsSkippedAndReported(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads any directory")
	}
	root := t.TempDir()
	mkdirs(t, root, "a", "locked", "c")
	a, locked := filepath.Join(root, "a"), filepath.Join(root, "locked")
	m := newTestModel(t, a, root)
	m = load(t, m, false, localFS{}, locked)
	m = load(t, m, false, localFS{}, filepath.Join(root, "c"))
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })

	m = send(t, m, backKey)
	if m.leftPane.path != a {
		t.Fatalf("Back over an unreadable directory: at %s", m.leftPane.path)
	}
	if len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "permission denied") {
		t.Fatalf("log %v; want the unreadable directory reported", m.errLog)
	}
}

func TestEveryNavigationIsRecorded(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a/deep", "fav")
	a, deep, fav := filepath.Join(root, "a"), filepath.Join(root, "a", "deep"), filepath.Join(root, "fav")
	m := newTestModel(t, root, root)
	m.favorites = []string{fav}

	m = send(t, m, alt('f')) // A favorite
	m = send(t, m, press(tea.KeyEnter))
	m = send(t, m, alt('i')) // Sync panes: the right one goes there too
	m = load(t, m, false, localFS{}, deep)
	if err := os.Remove(deep); err != nil { // Another program removes it: the pane climbs
		t.Fatal(err)
	}
	m = send(t, m, fileOperationMsg{})
	if !slices.Equal(historyPaths(m), []string{root, fav, deep, "*" + a}) {
		t.Fatalf("left history %q", historyPaths(m))
	}
	if r := m.rightPane.history; len(r.entries) != 2 || r.entries[1].path != fav {
		t.Fatalf("right history %+v; want the sync recorded", r)
	}

	// Another source is not recorded, and Back from it returns to where the pane was.
	mem := newFixtureFS(map[string]string{"/mem/f": "x"})
	m = load(t, m, false, mem, "/mem")
	if !slices.Equal(historyPaths(m), []string{root, fav, deep, "*" + a}) {
		t.Fatalf("history after another source %q", historyPaths(m))
	}
	if _, ok := m.frecency.known["/mem"]; ok {
		t.Error("a directory of another source is in the frecency")
	}
	m = send(t, m, backKey)
	if m.leftPane.source != (localFS{}) || m.leftPane.path != a {
		t.Fatalf("Back from another source: at %v %s", m.leftPane.source, m.leftPane.path)
	}
}

func TestHistoryModal(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a", "b")
	a, b := filepath.Join(root, "a"), filepath.Join(root, "b")
	m := newTestModel(t, root, root)
	m = load(t, m, false, localFS{}, a)
	m = load(t, m, false, localFS{}, b)
	m = send(t, m, tea.WindowSizeMsg{Width: 400, Height: 40}) // Room for whole temporary paths

	m = send(t, m, alt('h'))
	if _, ok := top(m).(historyModal); !ok {
		t.Fatalf("Alt+H opened %T", top(m))
	}
	screen := ansi.Strip(m.render())
	if !strings.Contains(screen, "History") || strings.Index(screen, b) > strings.Index(screen, a) {
		t.Fatalf("history modal, newest first:\n%s", screen)
	}
	m = send(t, m, press(tea.KeyDown))
	m = send(t, m, press(tea.KeyDown))
	m = send(t, m, press(tea.KeyEnter)) // The oldest: root
	if top(m) != nil || m.leftPane.path != root {
		t.Fatalf("Enter on the oldest: modal %T, at %s", top(m), m.leftPane.path)
	}
	if !slices.Equal(historyPaths(m), []string{"*" + root, a, b}) {
		t.Fatalf("a jump changed the history: %q", historyPaths(m))
	}

	m = send(t, m, alt('h'))
	m = send(t, m, alt('h')) // The key that opened it closes it
	if top(m) != nil {
		t.Fatalf("Alt+H again left %T open", top(m))
	}
}

func TestFrecencyScoring(t *testing.T) {
	now := time.Unix(1_000_000_000, 0)
	at := func(ago time.Duration) int64 { return now.Add(-ago).Unix() }
	for _, c := range []struct {
		last int64
		want float64
	}{
		{at(time.Minute), 8}, {at(2 * time.Hour), 4}, {at(48 * time.Hour), 1}, {at(30 * 24 * time.Hour), 0.5}, {0, 0.5},
	} {
		if got := frecencyScore(frecencyEntry{Count: 2, Last: c.last}, now); got != c.want {
			t.Errorf("2 visits, last at %d: score %v, want %v", c.last, got, c.want)
		}
	}

	stored := map[string]frecencyEntry{"/a": {Count: 3, Last: at(time.Hour)}}
	got := addVisits(stored, map[string]frecencyEntry{"/a": {Count: 1, Last: at(time.Minute)}, "/b": {Count: 1, Last: at(2 * time.Hour)}}, now)
	if got["/a"] != (frecencyEntry{Count: 4, Last: at(time.Minute)}) || got["/b"].Count != 1 || stored["/a"].Count != 3 {
		t.Fatalf("added: %+v; stored now %+v", got, stored)
	}
	// A frequent old directory and a rare recent one: recency weighs.
	ranked := rankFrecency(map[string]frecencyEntry{"/old": {Count: 10, Last: at(30 * 24 * time.Hour)}, "/new": {Count: 2, Last: at(time.Minute)}},
		map[string]float64{"/z": 100, "/new": 1}, now)
	if !slices.Equal(ranked, []string{"/z", "/new", "/old"}) {
		t.Errorf("ranked %q", ranked)
	}

	// Aging: past the limit every count shrinks, and what falls under one visit goes.
	aged := addVisits(map[string]frecencyEntry{"/big": {Count: frecencyAgeLimit, Last: at(time.Minute)}, "/small": {Count: 1, Last: at(time.Minute)}},
		map[string]frecencyEntry{"/big": {Count: 1000, Last: at(time.Minute)}}, now)
	if _, ok := aged["/small"]; ok || aged["/big"].Count > 0.9*frecencyAgeLimit+0.001 {
		t.Errorf("aged: %+v", aged)
	}
	// Bounded: the lowest scores go.
	many := make(map[string]frecencyEntry)
	for i := range maxFrecencyEntries + 20 {
		many[fmt.Sprintf("/%04d", i)] = frecencyEntry{Count: float64(1 + i), Last: at(time.Minute)}
	}
	pruneFrecency(many, now)
	if _, ok := many["/0000"]; len(many) != maxFrecencyEntries || ok {
		t.Errorf("bounded to %d, /0000 kept %v", len(many), ok)
	}
}

func TestVisitsAreSavedAndAddUpAcrossTwins(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a", "b")
	a := filepath.Join(root, "a")
	path := filepath.Join(t.TempDir(), "state.json")
	one, two := newTestModel(t, root, root), newTestModel(t, root, root)
	one.statePath, two.statePath = path, path

	one = send(t, one, alt('a')) // A favorite, which the visits must keep
	one = enter(t, one, "a")
	two = load(t, two, false, localFS{}, a) // Another Twin, which read the file before
	st, err := readState(path)
	if err != nil || st.Frecency[a].Count != 2 || !slices.Equal(st.Favorites, []string{root}) {
		t.Fatalf("after a visit in each Twin: %+v, %v", st, err)
	}
	if two.frecency.known[a].Count != 2 || len(one.frecency.pending)+len(two.frecency.pending) != 0 {
		t.Fatalf("Twin two knows %+v, pending %v %v", two.frecency.known, one.frecency.pending, two.frecency.pending)
	}
	if err := saveOnExit(two); err != nil {
		t.Fatal(err)
	}
	if st, _ := readState(path); st.Frecency[a].Count != 2 { // Nothing pending: nothing added twice
		t.Fatalf("after quitting: %+v", st.Frecency)
	}

	// A favorites save keeps the visits another Twin saved.
	one = send(t, one, alt('a'))
	if st, _ := readState(path); st.Frecency[a].Count != 2 || len(st.Favorites) != 2 {
		t.Fatalf("after a favorites save: %+v", st)
	}
}

func TestFailedVisitSaveWaitsForExit(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a", "b")
	m := newTestModel(t, root, root)
	blocker := filepath.Join(t.TempDir(), "file")
	writeFiles(t, filepath.Dir(blocker), "x", "file")
	m.statePath = filepath.Join(blocker, "state.json") // Under a file: never written

	m = enter(t, m, "a")
	m = enter(t, m, "..")
	m = enter(t, m, "b")
	if len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "history not saved") {
		t.Fatalf("log %v; want one error for the failed save", m.errLog)
	}
	if m.frecency.pending[filepath.Join(root, "a")].Count != 1 || m.frecency.pending[filepath.Join(root, "b")].Count != 1 {
		t.Fatalf("pending %+v; the visits are kept for the exit", m.frecency.pending)
	}

	m.statePath = filepath.Join(t.TempDir(), "state.json") // Writable again by the time Twin quits
	if err := saveOnExit(m); err != nil {
		t.Fatal(err)
	}
	if st, _ := readState(m.statePath); st.Frecency[filepath.Join(root, "b")].Count != 1 || st.Frecency[root].Count != 1 {
		t.Fatalf("saved on exit: %+v", st.Frecency)
	}
}

func TestUnreadableStateGetsNoVisits(t *testing.T) {
	_, stateDir := startIn(t, "", "{")
	m := initialModel()
	m.configPath, m.newWatcher = "", nil
	m = send(t, send(t, m, tea.WindowSizeMsg{Width: 84, Height: 28}), m.Init()())
	m = send(t, m, alt('h'))
	m = send(t, m, press(tea.KeyEscape))
	if len(m.frecency.pending) != 0 || m.frecency.saving {
		t.Fatalf("pending %v; nothing is saved over an unreadable file", m.frecency.pending)
	}
	if data, _ := os.ReadFile(filepath.Join(stateDir, "state.json")); string(data) != "{" {
		t.Fatalf("state file now %q", data)
	}
}

func TestStartReadsTheFrecency(t *testing.T) {
	startIn(t, "", `{"frecency": {"/some/where": {"count": 3, "last": 100}}}`)
	m := initialModel()
	if m.startErr != nil || m.frecency.known["/some/where"] != (frecencyEntry{Count: 3, Last: 100}) {
		t.Fatalf("frecency %+v, %v", m.frecency.known, m.startErr)
	}
}

func TestRecentInTheFavorites(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "fav", "often", "once")
	fav, often, once := filepath.Join(root, "fav"), filepath.Join(root, "often"), filepath.Join(root, "once")
	m := newTestModel(t, root, root)
	m = send(t, m, tea.WindowSizeMsg{Width: 400, Height: 40}) // Room for whole temporary paths
	m.favorites = []string{fav}
	now := m.now().Unix()
	m.frecency.known = map[string]frecencyEntry{fav: {Count: 50, Last: now}, often: {Count: 9, Last: now}, once: {Count: 1, Last: now}, root: {Count: 2, Last: now}}
	m.statePath = filepath.Join(t.TempDir(), "state.json")

	m = send(t, m, hotlistKey) // Ctrl+\ opens the favorites too
	if _, ok := top(m).(favoritesModal); !ok {
		t.Fatalf("Ctrl+\\ opened %T", top(m))
	}
	screen := ansi.Strip(m.render())
	if !strings.Contains(screen, "Recent") || strings.Count(screen, fav) != 1 || strings.Index(screen, often) > strings.Index(screen, once) {
		t.Fatalf("favorites with Recent, the favorite left out of it:\n%s", screen)
	}
	if got := recentDirs(&m); !slices.Equal(got, []string{often, root, once}) { // root: each pane's first listing
		t.Fatalf("recent %q", got)
	}

	m = send(t, m, press(tea.KeyEnd)) // The last recent one: once
	m = send(t, m, key('d'))
	if _, ok := m.frecency.known[once]; ok || top(m) == nil || strings.Contains(ansi.Strip(m.render()), once) {
		t.Fatalf("d on a recent directory: known %v, modal %T", m.frecency.known, top(m))
	}
	m = send(t, m, press(tea.KeyUp)) // From root, the last one left, to often
	m = send(t, m, press(tea.KeyEnter))
	if top(m) != nil || m.leftPane.path != often {
		t.Fatalf("Enter on a recent directory: modal %T, at %s", top(m), m.leftPane.path)
	}
	if st, _ := readState(m.statePath); st.Frecency[often].Count != 1 {
		t.Fatalf("the visit is saved: %+v", st.Frecency)
	}

	m = send(t, m, hotlistKey)
	m = send(t, m, hotlistKey) // The key that opened it closes it
	if top(m) != nil {
		t.Fatalf("Ctrl+\\ again left %T open", top(m))
	}
}

func TestForgetTakesTheDirectoryOutOfTheFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := writeState(path, state{Favorites: []string{"/f"}, Frecency: map[string]frecencyEntry{"/a": {Count: 2}, "/b": {Count: 1}}}); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.statePath = path
	if msg := m.forget("/a")().(stateSavedMsg); msg.err != nil {
		t.Fatal(msg.err)
	}
	if st, _ := readState(path); len(st.Frecency) != 1 || st.Frecency["/b"].Count != 1 || !slices.Equal(st.Favorites, []string{"/f"}) {
		t.Fatalf("after forgetting /a: %+v", st)
	}
}

func TestZoxideImport(t *testing.T) {
	stub := func(t *testing.T, f func(ctx context.Context, args ...string) ([]byte, error)) {
		old := runZoxide
		runZoxide = f
		t.Cleanup(func() { runZoxide = old })
	}
	root := t.TempDir()
	mkdirs(t, root, "my projects", "tmp")
	writeFiles(t, root, "x", "a file")
	spaced, tmp := filepath.Join(root, "my projects"), filepath.Join(root, "tmp")
	stub(t, func(_ context.Context, args ...string) ([]byte, error) {
		if !slices.Equal(args, []string{"query", "--list", "--score"}) {
			return nil, fmt.Errorf("asked %q", args)
		}
		return []byte("  12.5 " + spaced + "\n   4.0 " + tmp + "\nnot a line\n  -1 /neg\n 3 relative/path\n  2 " +
			filepath.Join(root, "a file") + "\n  2 " + filepath.Join(root, "gone") + "\n"), nil
	})
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	if cmd := m.importZoxide(); cmd != nil {
		t.Fatal("asked zoxide with [history] zoxide off")
	}
	m.cfg.History.Zoxide = true
	cmd := m.importZoxide()
	if cmd == nil || m.importZoxide() != nil {
		t.Fatal("zoxide is to be asked once a session")
	}
	m = send(t, m, cmd())
	if len(m.frecency.seeds) != 2 || m.frecency.seeds[spaced] != 12.5 || m.frecency.seeds[tmp] != 4 || len(m.errLog) != 0 {
		t.Fatalf("seeds %v (only the directories there are), log %v", m.frecency.seeds, m.errLog)
	}
	if got := recentDirs(&m); got[0] != spaced {
		t.Errorf("recent %q", got)
	}
	if len(m.frecency.pending) != 0 {
		t.Error("zoxide's directories are to be saved")
	}

	// Turned off: its directories go, and turned on again it is asked again.
	m.cfg.History.Zoxide = false
	if m.importZoxide() != nil || m.frecency.seeds != nil {
		t.Fatalf("zoxide off: seeds %v", m.frecency.seeds)
	}
	m = send(t, m, cmd()) // An answer that comes after it was turned off
	if m.frecency.seeds != nil {
		t.Fatalf("a late answer brought back %v", m.frecency.seeds)
	}
	m.cfg.History.Zoxide = true
	if m.importZoxide() == nil {
		t.Fatal("zoxide not asked again once turned back on")
	}

	// Not installed: nothing, quietly.
	stub(t, func(context.Context, ...string) ([]byte, error) { return nil, exec.ErrNotFound })
	if msg := zoxideCmd()().(zoxideMsg); msg.err != nil || msg.seeds != nil {
		t.Errorf("zoxide missing: %+v", msg)
	}
	// Slow: given up after the timeout, and said so.
	old := zoxideTimeout
	zoxideTimeout = time.Millisecond
	t.Cleanup(func() { zoxideTimeout = old })
	stub(t, func(ctx context.Context, _ ...string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	if msg := zoxideCmd()().(zoxideMsg); msg.err == nil || !strings.Contains(msg.err.Error(), "no answer") {
		t.Errorf("zoxide hanging: %+v", msg)
	}
	zoxideTimeout = old
	stub(t, func(context.Context, ...string) ([]byte, error) { return nil, errors.New("database corrupt") })
	if msg := zoxideCmd()().(zoxideMsg); msg.err == nil || !strings.Contains(msg.err.Error(), "database corrupt") {
		t.Errorf("zoxide failing: %+v", msg)
	}
	// Failing with a message: the message is in the error.
	stub(t, func(ctx context.Context, _ ...string) ([]byte, error) {
		return exec.CommandContext(ctx, "sh", "-c", "echo 'zoxide: could not open database' >&2; exit 1").Output()
	})
	if msg := zoxideCmd()().(zoxideMsg); msg.err == nil || !strings.Contains(msg.err.Error(), "could not open database") {
		t.Errorf("zoxide failing with a message: %+v", msg)
	}
	// A line too long to read: the lines before it count, and the failure is reported.
	stub(t, func(context.Context, ...string) ([]byte, error) {
		return []byte("1 " + tmp + "\n1 /" + strings.Repeat("x", 70_000) + "\n"), nil
	})
	if msg := zoxideCmd()().(zoxideMsg); msg.err == nil || msg.seeds[tmp] != 1 {
		t.Errorf("zoxide with an overlong line: %+v", msg.err)
	}
}

func TestZoxideFromTheConfig(t *testing.T) {
	cwd, _ := startIn(t, "[history]\nzoxide = true\n", "")
	asked := 0
	old := runZoxide
	runZoxide = func(context.Context, ...string) ([]byte, error) { asked++; return []byte("5 " + cwd + "\n"), nil }
	t.Cleanup(func() { runZoxide = old })
	m := initialModel()
	if m.startErr != nil {
		t.Fatal(m.startErr)
	}
	m.configPath, m.newWatcher = "", nil
	m = send(t, m, m.Init()())
	if asked != 1 || m.frecency.seeds[cwd] != 5 || m.importZoxide() != nil {
		t.Fatalf("asked %d times, seeds %v", asked, m.frecency.seeds)
	}
	if _, _, err := loadConfig(writeTemp(t, "[history]\nzoxide = \"yes\"\n")); err == nil {
		t.Error("a zoxide setting that is not true or false was taken")
	}
}

// writeTemp writes content to a new file and returns its path.
func writeTemp(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestHistoryKeysInTheConfig(t *testing.T) {
	if k, err := normalizeKey(`Ctrl+\`); err != nil || k != hotlistKey.String() {
		t.Fatalf("Ctrl+\\ reads %q, %v; a press reads %q", k, err, hotlistKey.String())
	}
	c, actions, err := loadConfig(writeTemp(t, "[keys]\nback = [\"alt+b\"]\nhistory = ['ctrl+\\']\n"))
	if err != nil {
		t.Fatal(err)
	}
	m := newModel("/", "/")
	m.setConfig(c, actions)
	if m.keymap["alt+b"].name != "back" || m.keymap[`ctrl+\`].name != "history" || m.keymap[`ctrl+\`].name == "favorites" {
		t.Fatalf("keymap: alt+b %q, ctrl+\\ %q", m.keymap["alt+b"].name, m.keymap[`ctrl+\`].name)
	}
	if _, ok := m.keymap["alt+left"]; ok {
		t.Error("Back kept its default key")
	}
	if m.keymap["alt+f"].name != "favorites" {
		t.Error("favorites lost Alt+F")
	}
}

func TestStaleBackIsDropped(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a", "b", "c")
	a, b, c := filepath.Join(root, "a"), filepath.Join(root, "b"), filepath.Join(root, "c")
	m := newTestModel(t, a, root)
	m = load(t, m, false, localFS{}, b)

	m, back := hold(t, m, backKey)
	m = load(t, m, false, localFS{}, c) // The user goes elsewhere before Back's listing comes
	m = send(t, m, back())
	if m.leftPane.path != c || !slices.Equal(historyPaths(m), []string{a, b, "*" + c}) {
		t.Fatalf("a late Back: at %s, history %q", m.leftPane.path, historyPaths(m))
	}
}

func TestFirstListingIsNoVisit(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	if len(m.frecency.known) != 0 || len(m.leftPane.history.entries) != 1 || len(m.rightPane.history.entries) != 1 {
		t.Fatalf("at start: frecency %v, histories %+v %+v", m.frecency.known, m.leftPane.history, m.rightPane.history)
	}
}

func TestForgottenDirectoryStaysForgotten(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "x", "y")
	x, y := filepath.Join(root, "x"), filepath.Join(root, "y")
	m := newTestModel(t, root, root)
	m.statePath = filepath.Join(t.TempDir(), "state.json")

	// Forgotten while the save of its visit runs: the save's answer does not bring it back.
	m.visit(x) // The timer it returns is not run: the save comes below
	save := frecencySaveDueMsg{}.apply(&m)
	forget := m.forget(x)
	saved := save().(frecencySavedMsg) // Written before the forget: the file has x
	m = send(t, m, saved)
	if _, ok := m.frecency.known[x]; ok {
		t.Fatalf("x came back from the save's answer: %v", m.frecency.known)
	}
	if msg := forget().(stateSavedMsg); msg.err != nil {
		t.Fatal(msg.err)
	}
	if st, _ := readState(m.statePath); len(st.Frecency) != 0 {
		t.Fatalf("after the forget: %v", st.Frecency)
	}

	// The forget written before a save that had x: the next save takes it out again.
	m.visit(x)
	save = frecencySaveDueMsg{}.apply(&m)
	forget = m.forget(x)
	if msg := forget().(stateSavedMsg); msg.err != nil {
		t.Fatal(msg.err)
	}
	m = send(t, m, save())
	if st, _ := readState(m.statePath); st.Frecency[x].Count != 1 {
		t.Fatalf("the earlier save: %v", st.Frecency) // As written: it had x
	}
	if _, ok := m.frecency.known[x]; ok {
		t.Fatal("x came back")
	}
	m = load(t, m, false, localFS{}, y)
	if st, _ := readState(m.statePath); st.Frecency[y].Count != 1 || len(st.Frecency) != 1 {
		t.Fatalf("the next save: %v; want x gone again", st.Frecency)
	}

	// A failed save puts back its visits, less the forgotten ones.
	m.visit(x)
	visits := m.frecency.pending
	frecencySaveDueMsg{}.apply(&m) // Its command is not run: the save fails below
	m.forget(x)
	m = send(t, m, frecencySavedMsg{visits: visits, err: errors.New("disk full")})
	if _, ok := m.frecency.pending[x]; ok {
		t.Fatalf("pending after a failed save %v", m.frecency.pending)
	}

	// Visited again, it comes back.
	m.frecency.failed = false
	m = load(t, m, false, localFS{}, x)
	if st, _ := readState(m.statePath); st.Frecency[x].Count != 1 {
		t.Fatalf("visited again: %v", st.Frecency)
	}
}

func TestStateLockKeepsAnotherTwinsSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	if err := writeState(path, state{Frecency: map[string]frecencyEntry{"/v": {Count: 1}}}); err != nil {
		t.Fatal(err)
	}
	// Another Twin holds the lock while it saves its favorites.
	unlock, err := lockState(path)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() {
		done <- mergeState(path, func(st *state) {
			st.Frecency = addVisits(st.Frecency, map[string]frecencyEntry{"/v": {Count: 1}}, time.Now())
		})
	}()
	if err := writeState(path, state{Favorites: []string{"/fav"}, Frecency: map[string]frecencyEntry{"/v": {Count: 1}}}); err != nil {
		t.Fatal(err)
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if st, _ := readState(path); !slices.Equal(st.Favorites, []string{"/fav"}) || st.Frecency["/v"].Count != 2 {
		t.Fatalf("after both saves: %+v", st)
	}

	// Many saves of both kinds at once, from two Twins: every one is in the file.
	root := t.TempDir()
	a, b := newTestModel(t, root, root), newTestModel(t, root, root)
	a.statePath, b.statePath = path, path
	var cmds []tea.Cmd
	for i := range 20 {
		cmds = append(cmds, a.setFavorites([]string{"/fav", fmt.Sprint(i)}))
		b.visit(fmt.Sprintf("/d%d", i))
		cmds = append(cmds, frecencySaveDueMsg{}.apply(&b))
	}
	errs := make(chan error, len(cmds))
	for _, cmd := range cmds {
		go func() {
			switch msg := cmd().(type) {
			case stateSavedMsg:
				errs <- msg.err
			case frecencySavedMsg:
				errs <- msg.err
			}
		}()
	}
	for range cmds {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	st, err := readState(path)
	if err != nil || !slices.Equal(st.Favorites, []string{"/fav", "19"}) {
		t.Fatalf("favorites %q, %v; want the last", st.Favorites, err)
	}
	for i := range 20 {
		if st.Frecency[fmt.Sprintf("/d%d", i)].Count != 1 {
			t.Fatalf("visit %d lost: %v", i, st.Frecency)
		}
	}
	if _, err := os.Stat(path + ".lock"); err != nil {
		t.Errorf("lock file: %v", err)
	}
}

func TestSaveOnExitWithSavesUnfinished(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a")
	a := filepath.Join(root, "a")
	m := newTestModel(t, root, root)
	m.statePath = filepath.Join(t.TempDir(), "state.json")
	favs := m.setFavorites([]string{"/fav"}) // Not run when Twin quits
	m.visit(a)                               // Nor the save of this visit
	m.visit(a)
	if err := saveOnExit(m); err != nil {
		t.Fatal(err)
	}
	if msg := favs().(stateSavedMsg); msg.err != nil { // Finishing late: older than the exit, dropped
		t.Fatal(msg.err)
	}
	st, err := readState(m.statePath)
	if err != nil || !slices.Equal(st.Favorites, []string{"/fav"}) || st.RightDir != root || st.Frecency[a].Count != 2 {
		t.Fatalf("saved on exit: %+v, %v", st, err)
	}
}

func TestRecentKeepsItsOrderWhileOpen(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "first", "second")
	first, second := filepath.Join(root, "first"), filepath.Join(root, "second")
	m := newTestModel(t, root, root)
	m = send(t, m, tea.WindowSizeMsg{Width: 400, Height: 40})
	now := m.now().Unix()
	m.frecency.known = map[string]frecencyEntry{first: {Count: 5, Last: now}, second: {Count: 1, Last: now}}

	m = send(t, m, alt('f'))
	m = send(t, m, press(tea.KeyDown)) // From the trash to first, at the top of Recent
	// Another Twin's visits arrive with a save: second now ranks first.
	m = send(t, m, frecencySavedMsg{saved: map[string]frecencyEntry{first: {Count: 5, Last: now}, second: {Count: 50, Last: now}}})
	if screen := ansi.Strip(m.render()); strings.Index(screen, first) > strings.Index(screen, second) {
		t.Fatalf("the open list reordered:\n%s", screen)
	}
	m = send(t, m, press(tea.KeyEnter))
	if m.leftPane.path != first {
		t.Fatalf("Enter went to %s, want %s, the entry drawn under the cursor", m.leftPane.path, first)
	}
}
