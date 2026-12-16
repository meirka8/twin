package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

func TestStateRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "twin", "state.json") // The directory is created
	for _, st := range []state{
		{Favorites: []string{"/a", "/b"}, RightDir: "/c"},
		{Favorites: []string{}}, // Every favorite removed: saved as none, not as the defaults
	} {
		if err := writeState(path, st); err != nil {
			t.Fatal(err)
		}
		got, err := readState(path)
		if err != nil || !slices.Equal(got.Favorites, st.Favorites) || got.Favorites == nil || got.RightDir != st.RightDir {
			t.Fatalf("read back %+v, %v; wrote %+v", got, err, st)
		}
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("state file: %v, %v", info.Mode(), err)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".state-*")); len(leftovers) > 0 {
		t.Fatalf("temporary files left: %v", leftovers)
	}
	dirPath := filepath.Join(filepath.Dir(path), "a-directory") // The rename onto it fails
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeState(dirPath, state{}); err == nil {
		t.Fatal("wrote the state over a directory")
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".state-*")); len(leftovers) > 0 {
		t.Fatalf("temporary files left after a failed rename: %v", leftovers)
	}

	if st, err := readState(filepath.Join(t.TempDir(), "missing.json")); err != nil || st.Favorites != nil {
		t.Fatalf("missing file: %+v, %v; want an empty state", st, err)
	}
	if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readState(path); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("corrupt file: %v", err)
	}
}

func TestStatePath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "/xdg/state")
	if p, err := statePath(); err != nil || p != "/xdg/state/twin/state.json" {
		t.Errorf("with XDG_STATE_HOME: %q, %v", p, err)
	}
	for _, dir := range []string{"", "relative/state"} { // A relative one is ignored, as the spec says
		t.Setenv("XDG_STATE_HOME", dir)
		if p, err := statePath(); err != nil || p != filepath.Join(home, ".local/state/twin/state.json") {
			t.Errorf("XDG_STATE_HOME=%q: %q, %v", dir, p, err)
		}
	}
}

func TestFavoritesAreSavedWhenTheyChange(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	m := cursorTo(t, newTestModel(t, dir, dir), "sub")
	m.statePath = filepath.Join(t.TempDir(), "state.json")
	saved := func() []string {
		t.Helper()
		st, err := readState(m.statePath)
		if err != nil {
			t.Fatal(err)
		}
		return st.Favorites
	}

	sub := filepath.Join(dir, "sub")
	if m = send(t, m, alt('a')); !slices.Equal(saved(), []string{sub}) {
		t.Fatalf("after Alt+A: saved %q", saved())
	}
	m = send(t, m, alt('f'))
	m = send(t, m, key('d'))
	if m = send(t, m, key('y')); saved() == nil || len(saved()) != 0 {
		t.Fatalf("after removing it: saved %#v, want an empty list, not the defaults", saved())
	}
	m = send(t, m, press(tea.KeyEscape)) // Back from the favorites list

	m.statePath = filepath.Join(sub, "not-a-dir", "x", "state.json")
	if err := os.WriteFile(filepath.Join(sub, "not-a-dir"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	m = send(t, cursorTo(t, m, "sub"), alt('a'))
	if len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "not-a-dir") {
		t.Fatalf("failed save not reported: %v", m.errLog)
	}
}

func TestSaveOnExit(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	m := newTestModel(t, left, right)
	m.favorites = []string{left}
	if err := saveOnExit(m); err != nil { // No state file: nothing to do
		t.Fatal(err)
	}

	m.statePath = filepath.Join(t.TempDir(), "state.json")
	if err := saveOnExit(m); err != nil { // The first quit, with the favorites never changed
		t.Fatal(err)
	}
	if st, err := readState(m.statePath); err != nil || st.Favorites != nil || st.RightDir != right {
		t.Fatalf("first quit: saved %+v, %v; want no favorites, so the defaults stay", st, err)
	}
	if err := writeState(m.statePath, state{Favorites: []string{"/other"}}); err != nil {
		t.Fatal(err)
	}
	if err := saveOnExit(m); err != nil {
		t.Fatal(err)
	}
	if st, err := readState(m.statePath); err != nil || st.RightDir != right || !slices.Equal(st.Favorites, []string{"/other"}) {
		t.Fatalf("favorites unchanged since the start: saved %+v, %v; want the file's own kept", st, err)
	}
	m.favoritesSave = nextSave() // A save of the favorites that never got written
	if err := saveOnExit(m); err != nil {
		t.Fatal(err)
	}
	if st, err := readState(m.statePath); err != nil || !slices.Equal(st.Favorites, []string{left}) {
		t.Fatalf("favorites changed: saved %+v, %v", st, err)
	}

	// A directory of another source is not remembered: the last local one stays.
	m = load(t, m, true, &memSource{files: map[string]string{"/docs/a": ""}}, "/docs")
	if err := saveOnExit(m); err != nil {
		t.Fatal(err)
	}
	if st, err := readState(m.statePath); err != nil || st.RightDir != right {
		t.Fatalf("right pane on a memory source: saved %+v, %v", st, err)
	}
	if err := saveOnExit(nil); err != nil { // Run returned no model
		t.Fatal(err)
	}
}

// startIn sets up a home, config and state directory and a working directory for
// initialModel, writes config and state files there unless they are "", and returns the
// working directory and the state directory.
func startIn(t *testing.T, config, state string) (cwd, stateDir string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(home, "state"))
	for path, content := range map[string]string{"config/twin/config.toml": config, "state/twin/state.json": state} {
		if content == "" {
			continue
		}
		path = filepath.Join(home, path)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cwd = t.TempDir()
	t.Chdir(cwd)
	return cwd, filepath.Join(home, "state", "twin")
}

func TestStartRestoresTheState(t *testing.T) {
	right := t.TempDir()
	cwd, stateDir := startIn(t, "[keys]\ncopy = [\"ctrl+k\"]", `{"favorites": ["/fav"], "right_dir": "`+right+`"}`)
	m := initialModel()
	if m.startErr != nil {
		t.Fatal(m.startErr)
	}
	if m.leftPane.path != cwd || m.rightPane.path != right || !m.leftPane.active {
		t.Errorf("panes on %s (active %v) and %s, want %s and %s", m.leftPane.path, m.leftPane.active, m.rightPane.path, cwd, right)
	}
	if !slices.Equal(m.favorites, []string{"/fav"}) {
		t.Errorf("favorites %q", m.favorites)
	}
	if m.keymap["ctrl+k"].name != "copy" {
		t.Error("the config's keys are not applied")
	}
	if m.statePath != filepath.Join(stateDir, "state.json") || m.configPath == "" || !m.configStamp.exists {
		t.Errorf("state %q, config %q %+v", m.statePath, m.configPath, m.configStamp)
	}
}

func TestStartWithoutState(t *testing.T) {
	cwd, _ := startIn(t, "", `{"favorites": [], "right_dir": "/gone/away"}`)
	m := initialModel()
	if m.startErr != nil {
		t.Fatal(m.startErr)
	}
	if m.rightPane.path != cwd {
		t.Errorf("right pane on %s, want %s: its directory is gone", m.rightPane.path, cwd)
	}
	if m.favorites == nil || len(m.favorites) != 0 {
		t.Errorf("favorites %q, want none: they were all removed", m.favorites)
	}

	startIn(t, "", "")
	if m := initialModel(); m.favorites == nil || m.startErr != nil {
		t.Errorf("no state file: favorites %q, error %v; want the defaults", m.favorites, m.startErr)
	}
}

func TestStartReportsMistakes(t *testing.T) {
	startIn(t, "[keys]\ncopy = [\"cmd+k\"]", "{")
	m := initialModel()
	if m.startErr == nil || !strings.Contains(m.startErr.Error(), "cmd") || !strings.Contains(m.startErr.Error(), "state.json") ||
		!strings.Contains(m.startErr.Error(), "fixed or removed") {
		t.Fatalf("start error %v; want the config's and the state's", m.startErr)
	}
	if m.keymap["alt+c"].name != "copy" {
		t.Error("a config with a mistake changed the keys")
	}
	m.configPath = ""  // Init would also start watching it, which send would wait on forever
	m.newWatcher = nil // And the panes' directories, the same
	if m = send(t, m, m.Init()()); len(m.errLog) != 2 {
		t.Errorf("Init logged %v, want one entry per mistake", m.errLog)
	}
}

func TestTwoTwinsKeepEachOthersChanges(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	dirA, dirB := t.TempDir(), t.TempDir()
	a, b := newTestModel(t, dirA, dirA), newTestModel(t, dirB, dirB)
	a.statePath, b.statePath = path, path

	a = send(t, a, alt('a')) // A adds its own directory; B started before and knows nothing of it
	if err := saveOnExit(b); err != nil {
		t.Fatal(err)
	}
	if st, err := readState(path); err != nil || !slices.Equal(st.Favorites, []string{dirA}) || st.RightDir != dirB {
		t.Fatalf("after A added a favorite and B quit: %+v, %v", st, err)
	}
	if err := saveOnExit(a); err != nil {
		t.Fatal(err)
	}
	if st, err := readState(path); err != nil || !slices.Equal(st.Favorites, []string{dirA}) || st.RightDir != dirA {
		t.Fatalf("after A quit too: %+v, %v", st, err)
	}

	// Both change the favorites: the later change wins, even when the other Twin quits last.
	a, b = newTestModel(t, dirA, dirA), newTestModel(t, dirB, dirB)
	a.statePath, b.statePath = path, path
	a = send(t, a, alt('a'))
	b = send(t, b, alt('a'))
	if err := saveOnExit(a); err != nil {
		t.Fatal(err)
	}
	if st, err := readState(path); err != nil || !slices.Equal(st.Favorites, []string{dirB}) {
		t.Fatalf("A added, then B, then A quit: %+v, %v; want B's favorites", st, err)
	}
}

func TestStateFixedWhileTwinRunsKeepsItsFavorites(t *testing.T) {
	_, stateDir := startIn(t, "", "{")
	m := initialModel()
	if !m.stateUnread {
		t.Fatal("an unreadable state file is not noted")
	}
	m.configPath = ""  // Init would also start watching it, which send would wait on forever
	m.newWatcher = nil // And the panes' directories, the same
	m = send(t, send(t, m, tea.WindowSizeMsg{Width: 84, Height: 28}), m.Init()())

	path := filepath.Join(stateDir, "state.json")
	if err := writeState(path, state{Favorites: []string{"/my/fav"}}); err != nil { // The user fixes it
		t.Fatal(err)
	}
	m = send(t, m, alt('a'))
	if last := m.errLog[len(m.errLog)-1].text; !strings.Contains(last, "favorites not saved") {
		t.Fatalf("Alt+A after an unreadable start: last log entry %q", last)
	}
	if err := saveOnExit(m); err != nil {
		t.Fatal(err)
	}
	if st, err := readState(path); err != nil || !slices.Equal(st.Favorites, []string{"/my/fav"}) || st.RightDir == "" {
		t.Fatalf("after Alt+A and quitting: %+v, %v; want the fixed file's favorites and the right pane's directory", st, err)
	}
}

func TestSavesStayInOrder(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.statePath = filepath.Join(t.TempDir(), "state.json")
	first := m.setFavorites([]string{"/a"})
	second := m.setFavorites([]string{"/a", "/b"})
	for _, cmd := range []tea.Cmd{second, first} { // Finishing in the other order
		if msg := cmd().(stateSavedMsg); msg.err != nil {
			t.Fatal(msg.err)
		}
	}
	if st, err := readState(m.statePath); err != nil || !slices.Equal(st.Favorites, []string{"/a", "/b"}) {
		t.Fatalf("saved %+v, %v; want the later favorites", st, err)
	}
}

func TestUnreadableStateIsNeverOverwritten(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	m.statePath = filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(m.statePath, []byte(`{"favorites": ["/mine"],}`), 0o600); err != nil {
		t.Fatal(err)
	}

	m = send(t, m, alt('a'))
	if len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "not saved over it") {
		t.Fatalf("saving over an unreadable file: log %v", m.errLog)
	}
	if err := saveOnExit(m); err == nil {
		t.Fatal("saved on exit over an unreadable file")
	}
	if data, _ := os.ReadFile(m.statePath); string(data) != `{"favorites": ["/mine"],}` {
		t.Fatalf("the file was overwritten: %s", data)
	}
}
