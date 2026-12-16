package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/fsnotify/fsnotify"
)

// fakeWatcher is a dirWatcher that sees nothing on its own: the tests send the batches it
// would report as watchEventsMsg. It records the directories it is given.
type fakeWatcher struct {
	mu     sync.Mutex
	sets   [][]string
	fail   map[string]error // Errors set returns for these directories
	closed bool
}

func (f *fakeWatcher) set(_ int, dirs []string) []error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets = append(f.sets, slices.Clone(dirs))
	var errs []error
	for _, d := range dirs {
		if err := f.fail[d]; err != nil {
			errs = append(errs, fmt.Errorf("cannot watch %s for changes: %w", d, err))
		}
	}
	return errs
}

// next ends the subscription at once, so that send does not wait for it.
func (f *fakeWatcher) next() (watchBatch, bool) { return watchBatch{}, false }

func (f *fakeWatcher) close() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.closed = true
}

// watching returns the directories last given to the watcher.
func (f *fakeWatcher) watching() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.sets) == 0 {
		return nil
	}
	return f.sets[len(f.sets)-1]
}

// pendingTick is a timer a model started through watchTick, which the test fires.
type pendingTick struct {
	d    time.Duration
	fire func(time.Time) tea.Msg
}

// watchedModel is newTestModel with a watcher: fw, unless start is given. The timers the
// model starts are not run; they collect in ticks, for the test to fire.
func watchedModel(t *testing.T, left, right string, start func() (dirWatcher, error)) (model, *fakeWatcher, *[]pendingTick) {
	t.Helper()
	fw := &fakeWatcher{fail: map[string]error{}}
	if start == nil {
		start = func() (dirWatcher, error) { return fw, nil }
	}
	ticks := &[]pendingTick{}
	m := newModel(left, right)
	m.now = goldenNow
	m.newWatcher = start
	m.watchTick = func(d time.Duration, fire func(time.Time) tea.Msg) tea.Cmd {
		*ticks = append(*ticks, pendingTick{d: d, fire: fire})
		return nil
	}
	m = send(t, m, tea.WindowSizeMsg{Width: 84, Height: 28})
	return send(t, m, m.Init()()), fw, ticks
}

// changed sends a batch from w: dirs changed, seen at time at.
func changed(t *testing.T, m model, w dirWatcher, at time.Time, dirs ...string) model {
	t.Helper()
	return send(t, m, watchEventsMsg{watcher: w, dirs: dirs, at: at})
}

// fire fires the last timer started, at time at.
func fire(t *testing.T, m model, ticks *[]pendingTick, at time.Time) model {
	t.Helper()
	if len(*ticks) == 0 {
		t.Fatal("no timer to fire")
	}
	return send(t, m, (*ticks)[len(*ticks)-1].fire(at))
}

func listed(p pane, name string) bool {
	return slices.ContainsFunc(p.files, func(f file) bool { return f.Name == name })
}

var t0 = time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

func ms(n int) time.Duration { return time.Duration(n) * time.Millisecond }

// A change reloads the pane watchQuiet after the last event, not after each one; a
// reload right after another waits until watchEvery has passed.
func TestWatchDebounces(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	writeFiles(t, dir, "", "a.txt")
	m, fw, ticks := watchedModel(t, dir, other, nil)
	if got := fw.watching(); !slices.Equal(got, []string{dir, other}) {
		t.Fatalf("watching %v", got)
	}
	writeFiles(t, dir, "", "b.txt")
	seq := m.leftPane.loadSeq

	m = changed(t, m, fw, t0, dir)
	if len(*ticks) != 1 || (*ticks)[0].d != watchQuiet {
		t.Fatalf("after one event, timers %v", *ticks)
	}
	m = changed(t, m, fw, t0.Add(ms(100)), dir)
	if len(*ticks) != 1 {
		t.Fatalf("a second event started another timer: %d", len(*ticks))
	}
	m = fire(t, m, ticks, t0.Add(ms(200))) // 100 ms after the last event: too soon
	if m.leftPane.loadSeq != seq || listed(m.leftPane, "b.txt") {
		t.Fatal("reloaded while events were still coming")
	}
	if len(*ticks) != 2 || (*ticks)[1].d != ms(100) {
		t.Fatalf("the timer was not started again for the rest: %v", *ticks)
	}
	m = fire(t, m, ticks, t0.Add(ms(300)))
	if m.leftPane.loadSeq != seq+1 || !listed(m.leftPane, "b.txt") {
		t.Fatalf("no reload when due: seq %d, files %v", m.leftPane.loadSeq, m.leftPane.files)
	}
	if m.rightPane.loadSeq != 0 {
		t.Error("the other pane, on another directory, was reloaded")
	}

	m = changed(t, m, fw, t0.Add(ms(400)), dir)
	if d := (*ticks)[len(*ticks)-1].d; d != ms(900) {
		t.Errorf("an event 100 ms after a reload waits %v, want until a second after the reload", d)
	}
	// A timer that is no longer the pane's does nothing.
	m = send(t, m, (*ticks)[0].fire(t0.Add(ms(2000))))
	if m.leftPane.loadSeq != seq+1 {
		t.Error("an old timer reloaded the pane")
	}
}

// During a burst that does not stop, a pane reloads about once a second, never more often,
// and once more when the burst is over.
func TestWatchBurstReloadsOnceASecond(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	m, fw, ticks := watchedModel(t, dir, other, nil)
	m, reloads := burst(t, m, fw, ticks, dir, ms(3500))
	// A second after the first event, then a second after the first event that followed
	// each reload (10 ms later), and after the burst, no sooner than a second after the
	// last reload.
	want := []time.Duration{ms(1000), ms(2010), ms(3020), ms(4020)}
	if !slices.Equal(reloads, want) {
		t.Errorf("reloads at %v, want %v", reloads, want)
	}
	if m.rightPane.loadSeq != 0 {
		t.Error("the other pane was reloaded")
	}
}

// burst sends an event for dir every 10 ms for length from t0, firing the model's timers
// on a clock of its own, and returns when the left pane reloaded, counted from t0.
func burst(t *testing.T, m model, w dirWatcher, ticks *[]pendingTick, dir string, length time.Duration) (model, []time.Duration) {
	t.Helper()
	type timer struct {
		at   time.Time
		fire func(time.Time) tea.Msg
	}
	var timers []timer
	var reloads []time.Duration
	seq := m.leftPane.loadSeq
	step := func(now time.Time, msg tea.Msg) {
		m = send(t, m, msg)
		for _, tk := range *ticks { // The timers msg started, from now
			timers = append(timers, timer{at: now.Add(tk.d), fire: tk.fire})
		}
		*ticks = nil
		if m.leftPane.loadSeq != seq {
			seq = m.leftPane.loadSeq
			reloads = append(reloads, now.Sub(t0))
		}
	}
	end := t0.Add(length)
	for now := t0; now.Before(end.Add(5 * time.Second)); now = now.Add(ms(10)) {
		if now.Before(end) {
			step(now, watchEventsMsg{watcher: w, dirs: []string{dir}, at: now})
		}
		for len(timers) > 0 && !timers[0].at.After(now) {
			tm := timers[0]
			timers = timers[1:]
			step(tm.at, tm.fire(tm.at))
		}
	}
	return m, reloads
}

// The watcher follows the panes: navigation and Sync Panes retarget it, a directory both
// panes show is watched once, under one path or two, and other sources are not watched.
func TestWatchFollowsThePanes(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	mkdirs(t, a, "sub")
	m, fw, _ := watchedModel(t, a, b, nil)
	if got := fw.watching(); !slices.Equal(got, []string{a, b}) {
		t.Fatalf("watching %v", got)
	}
	m = send(t, cursorTo(t, m, "sub"), press(tea.KeyEnter))
	if got := fw.watching(); !slices.Equal(got, []string{filepath.Join(a, "sub"), b}) {
		t.Errorf("after entering sub, watching %v", got)
	}
	send(t, m, alt('i')) // Sync Panes
	if got := fw.watching(); !slices.Equal(got, []string{filepath.Join(a, "sub")}) {
		t.Errorf("after Sync Panes, watching %v", got)
	}

}

// The same directory under two paths: one event reloads both panes.
func TestWatchAliasReloadsBothPanes(t *testing.T) {
	b := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(b, link); err != nil {
		t.Fatal(err)
	}
	m, fw, ticks := watchedModel(t, b, link, nil)
	if got := fw.watching(); !slices.Equal(got, []string{b}) {
		t.Fatalf("watching %v", got)
	}
	writeFiles(t, b, "", "new.txt")
	m = changed(t, m, fw, t0, b)
	if len(*ticks) != 2 {
		t.Fatalf("%d timers for two panes", len(*ticks))
	}
	for _, tk := range *ticks {
		m = send(t, m, tk.fire(t0.Add(watchQuiet)))
	}
	if !listed(m.leftPane, "new.txt") || !listed(m.rightPane, "new.txt") {
		t.Error("a change did not show in both panes")
	}
}

func TestWatchOnlyLocalSources(t *testing.T) {
	b := t.TempDir()
	m, fw, ticks := watchedModel(t, b, b, nil)
	m = load(t, m, false, fixtureHome(), "/home/user/projects")
	if got := fw.watching(); !slices.Equal(got, []string{b}) {
		t.Errorf("with the left pane on another source, watching %v", got)
	}
	// An event for a path that only another source shows does nothing.
	changed(t, m, fw, t0, "/home/user/projects")
	if len(*ticks) != 0 {
		t.Errorf("an event for a path of another source started a timer")
	}
}

// A pane that went elsewhere before its timer fires drops the events of the directory it
// left.
func TestWatchDropsEventsOfADirectoryLeft(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	m, fw, ticks := watchedModel(t, a, b, nil)
	m = changed(t, m, fw, t0, a)
	m = load(t, m, false, localFS{}, b)
	seq := m.leftPane.loadSeq
	m = fire(t, m, ticks, t0.Add(watchQuiet))
	if m.leftPane.loadSeq != seq {
		t.Error("a timer for the directory left reloaded the pane")
	}
}

// A watched directory that is deleted takes its pane up, and the watcher with it.
func TestWatchedDirectoryDeleted(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	sub := filepath.Join(a, "sub")
	mkdirs(t, a, "sub")
	m, fw, ticks := watchedModel(t, sub, b, nil)
	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	m = changed(t, m, fw, t0, sub)
	m = fire(t, m, ticks, t0.Add(watchQuiet))
	if m.leftPane.path != a {
		t.Errorf("the pane is on %s", m.leftPane.path)
	}
	if got := fw.watching(); !slices.Equal(got, []string{a, b}) {
		t.Errorf("watching %v after the pane went up", got)
	}
	if len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "is gone") {
		t.Errorf("log %v", m.errLog)
	}
}

// A file selected and then replaced on disk is deselected by the watcher's reload, which
// says so.
func TestWatchReloadPrunesTheSelection(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	writeFiles(t, dir, "", "a.txt", "b.txt")
	m, fw, ticks := watchedModel(t, dir, other, nil)
	m = send(t, cursorTo(t, m, "a.txt"), press(tea.KeyInsert))
	if err := os.Remove(filepath.Join(dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	m = changed(t, m, fw, t0, dir)
	m = fire(t, m, ticks, t0.Add(watchQuiet))
	if len(m.leftPane.selected) != 0 || len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "deselected") {
		t.Errorf("selection %v, log %v", m.leftPane.selected, m.errLog)
	}
	if cursorName(t, m.leftPane) != "b.txt" {
		t.Errorf("cursor on %s", cursorName(t, m.leftPane))
	}
}

// A change the watcher sees reads the git status again.
func TestWatchRereadsGit(t *testing.T) {
	root := fakeRepo(t)
	var runs atomic.Int32
	stubStatus(t, func(context.Context, string, []string) ([]byte, error) {
		runs.Add(1)
		return []byte(gitStatusOut), nil
	})
	m, fw, ticks := watchedModel(t, root, t.TempDir(), nil)
	if n := runs.Load(); n != 1 {
		t.Fatalf("git ran %d times at start", n)
	}
	m = changed(t, m, fw, t0, root)
	fire(t, m, ticks, t0.Add(watchQuiet))
	if n := runs.Load(); n != 2 {
		t.Errorf("a watched change ran git %d times in all", n)
	}
}

func ctrl(r rune) tea.KeyPressMsg { return tea.KeyPressMsg{Code: r, Mod: tea.ModCtrl} }

// Ctrl+R rereads the active pane and its git status, with or without a watcher; a
// directory that is gone takes the pane up.
func TestRereadKey(t *testing.T) {
	if a := defaultActions(); !slices.ContainsFunc(a, func(a action) bool { return a.name == "reread" && slices.Equal(a.keys, []string{"ctrl+r"}) }) {
		t.Fatal("no reread action on Ctrl+R")
	}
	if slices.Contains(paneKeys, "ctrl+r") || typesText("ctrl+r") {
		t.Fatal("Ctrl+R belongs to the pane")
	}
	root := fakeRepo(t)
	var runs atomic.Int32
	stubStatus(t, func(context.Context, string, []string) ([]byte, error) {
		runs.Add(1)
		return []byte(gitStatusOut), nil
	})
	m := newTestModel(t, root, t.TempDir())
	writeFiles(t, root, "", "new.txt")
	m = send(t, m, ctrl('r'))
	if !listed(m.leftPane, "new.txt") || runs.Load() != 2 {
		t.Errorf("Ctrl+R: listed %v, git ran %d times", m.leftPane.files, runs.Load())
	}
	if m.rightPane.loadSeq != 0 {
		t.Error("Ctrl+R reloaded the inactive pane")
	}

	sub := filepath.Join(root, "sub")
	mkdirs(t, root, "sub")
	m = load(t, m, false, localFS{}, sub)
	if err := os.Remove(sub); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, ctrl('r'))
	if m.leftPane.path != root {
		t.Errorf("Ctrl+R on a deleted directory left the pane on %s", m.leftPane.path)
	}
}

// The watch limit is reported once in all, another failure once per directory, and both
// name the reread key.
func TestWatchFailureReportedOnce(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	mkdirs(t, a, "sub")
	start := func() (dirWatcher, error) {
		return &fakeWatcher{fail: map[string]error{
			a: syscall.ENOSPC, filepath.Join(a, "sub"): syscall.ENOSPC, b: errors.New("no such luck"),
		}}, nil
	}
	m, _, _ := watchedModel(t, a, b, start)
	if len(m.errLog) != 2 {
		t.Fatalf("log %v", m.errLog)
	}
	if !strings.Contains(m.errLog[0].text, "max_user_watches") || !strings.HasSuffix(m.errLog[0].text, "; Ctrl+R rereads a pane") {
		t.Errorf("limit reported as %q", m.errLog[0].text)
	}
	if !strings.Contains(m.errLog[1].text, b) || !strings.Contains(m.errLog[1].text, "no such luck") {
		t.Errorf("failure reported as %q", m.errLog[1].text)
	}
	m = send(t, cursorTo(t, m, "sub"), press(tea.KeyEnter))
	m = reload(t, m, "")
	m = send(t, m, ctrl('r'))
	if len(m.errLog) != 2 {
		t.Errorf("failures reported again: %v", m.errLog)
	}

	// A runtime error of the watcher, once.
	m.watcher = &fakeWatcher{}
	for range 2 {
		m = send(t, m, watchEventsMsg{watcher: m.watcher, errs: []error{errors.New("queue broke")}, at: t0})
	}
	if len(m.errLog) != 3 || !strings.Contains(m.errLog[2].text, "queue broke") {
		t.Errorf("log %v", m.errLog)
	}
}

// A watcher that cannot start is reported once, and the panes still reread on Ctrl+R.
func TestWatcherThatCannotStart(t *testing.T) {
	dir := t.TempDir()
	starts := 0
	start := func() (dirWatcher, error) {
		starts++
		return nil, fmt.Errorf("couldn't initialize inotify: %w", syscall.EMFILE)
	}
	m, _, _ := watchedModel(t, dir, dir, start)
	if starts != 1 || m.watcher != nil || len(m.errLog) != 1 {
		t.Fatalf("%d starts, watcher %v, log %v", starts, m.watcher, m.errLog)
	}
	if text := m.errLog[0].text; !strings.Contains(text, "cannot watch") || !strings.Contains(text, "Ctrl+R") {
		t.Errorf("reported as %q", text)
	}
	writeFiles(t, dir, "", "new.txt")
	if m = send(t, m, ctrl('r')); !listed(m.leftPane, "new.txt") {
		t.Error("Ctrl+R did not reread")
	}
	if len(m.errLog) != 1 {
		t.Errorf("log %v", m.errLog)
	}
}

// Quitting closes the watcher; a late batch from it is dropped.
func TestQuitStopsTheWatcher(t *testing.T) {
	dir := t.TempDir()
	m, fw, ticks := watchedModel(t, dir, dir, nil)
	m = send(t, m, alt('q'))
	if !fw.closed || m.watcher != nil {
		t.Fatalf("closed %v, watcher %v", fw.closed, m.watcher)
	}
	m = changed(t, m, fw, t0, dir)
	if len(*ticks) != 0 {
		t.Error("a batch from the closed watcher started a timer")
	}
}

// [view] watch = false closes the watcher, and true starts a new one; a watcher that
// arrives after watching was turned off is closed.
func TestWatchConfig(t *testing.T) {
	dir := t.TempDir()
	var started []*fakeWatcher
	start := func() (dirWatcher, error) {
		w := &fakeWatcher{}
		started = append(started, w)
		return w, nil
	}
	m, _, _ := watchedModel(t, dir, dir, start)
	off, on := false, true
	m = applyConfig(t, m, config{View: viewConfig{Watch: &off}})
	if len(started) != 1 || !started[0].closed || m.watcher != nil {
		t.Fatalf("watch = false: %d started, watcher %v", len(started), m.watcher)
	}
	m = changed(t, m, started[0], t0, dir)
	m = applyConfig(t, m, config{View: viewConfig{Watch: &on}})
	if len(started) != 2 || m.watcher != started[1] || !slices.Equal(started[1].watching(), []string{dir}) {
		t.Fatalf("watch = true: %d started, watcher %v", len(started), m.watcher)
	}

	// Started, then turned off before the watcher arrived.
	cmd := m.setWatch(true) // Nothing to do: it is on
	if cmd != nil {
		t.Error("setWatch started a second watcher")
	}
	m.stopWatching()
	m.cfg.View.Watch = &on
	late := &fakeWatcher{}
	m = send(t, m, watchStartedMsg{gen: m.watchGen - 1, watcher: late})
	if !late.closed || m.watcher != nil {
		t.Error("a watcher started for an older generation was kept")
	}
	if _, _, err := loadConfig(writeConfig(t, "[view]\nwatch = false\n")); err != nil {
		t.Errorf("watch = false: %v", err)
	}
}

// nextWithin waits for w's next batch, failing the test after a generous deadline.
func nextWithin(t *testing.T, w *fsWatcher) watchBatch {
	t.Helper()
	got := make(chan watchBatch, 1)
	go func() {
		b, _ := w.next()
		got <- b
	}()
	select {
	case b := <-got:
		return b
	case <-time.After(10 * time.Second):
		t.Fatal("no event from inotify")
		return watchBatch{}
	}
}

// realWatcher starts an inotify watcher, or skips the test where there is none.
func realWatcher(t *testing.T) *fsWatcher {
	t.Helper()
	w, err := newFSWatcher()
	if err != nil {
		t.Skipf("no inotify: %v", err)
	}
	t.Cleanup(w.close)
	return w.(*fsWatcher)
}

func TestFSWatcherSeesChanges(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	mkdirs(t, dir, "sub")
	w := realWatcher(t)
	if errs := w.set(1, []string{dir}); errs != nil {
		t.Fatal(errs)
	}
	writeFiles(t, dir, "", "a.txt")
	if b := nextWithin(t, w); !slices.Equal(b.dirs, []string{dir}) || b.errs != nil {
		t.Fatalf("create: %+v", b)
	}
	if err := os.Remove(filepath.Join(dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if b := nextWithin(t, w); !slices.Equal(b.dirs, []string{dir}) {
		t.Fatalf("remove: %+v", b)
	}

	// Retargeted: the old directory is not watched; an older set is ignored.
	if errs := w.set(3, []string{other}); errs != nil {
		t.Fatal(errs)
	}
	w.set(2, []string{dir})
	writeFiles(t, dir, "", "ignored.txt")
	writeFiles(t, filepath.Join(dir, "sub"), "", "ignored.txt") // Not recursive either
	writeFiles(t, other, "", "b.txt")
	if b := nextWithin(t, w); !slices.Equal(b.dirs, []string{other}) {
		t.Fatalf("after retargeting: %+v", b)
	}

	// A directory that is gone is no error: its pane goes up.
	if errs := w.set(4, []string{filepath.Join(dir, "gone")}); errs != nil {
		t.Errorf("a missing directory: %v", errs)
	}
}

// A watched directory replaced by a symlink is reported, and watched again (through the
// link) once set is called for it again, as after its pane's reload.
func TestFSWatcherDirectoryReplacedBySymlink(t *testing.T) {
	parent, target := t.TempDir(), t.TempDir()
	dir := filepath.Join(parent, "d")
	mkdirs(t, parent, "d")
	w := realWatcher(t)
	w.set(1, []string{dir})
	if err := os.Remove(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, dir); err != nil {
		t.Fatal(err)
	}
	if b := nextWithin(t, w); !slices.Equal(b.dirs, []string{dir}) {
		t.Fatalf("replaced: %+v", b)
	}
	if errs := w.set(2, []string{dir}); errs != nil {
		t.Fatal(errs)
	}
	writeFiles(t, target, "", "x")
	if b := nextWithin(t, w); !slices.Equal(b.dirs, []string{dir}) {
		t.Fatalf("through the link: %+v", b)
	}
}

// A storm of renames comes as few batches, each naming the directory once.
func TestFSWatcherRenameStorm(t *testing.T) {
	dir := t.TempDir()
	w := realWatcher(t)
	w.set(1, []string{dir})
	for i := range 1000 {
		p := filepath.Join(dir, fmt.Sprint(i))
		writeFiles(t, dir, "", fmt.Sprint(i))
		if err := os.Rename(p, p+".new"); err != nil {
			t.Fatal(err)
		}
	}
	if b := nextWithin(t, w); !slices.Equal(b.dirs, []string{dir}) || b.errs != nil {
		t.Fatalf("storm: %+v", b)
	}
}

// An overflow of the kernel's queue counts as a change of every watched directory, not as
// a failure; other errors are kept once each.
func TestFSWatcherOverflowAndErrors(t *testing.T) {
	a, b := t.TempDir(), t.TempDir()
	w := realWatcher(t)
	w.set(1, []string{a, b})
	w.fail(fsnotify.ErrEventOverflow)
	w.fail(errors.New("boom"))
	w.fail(errors.New("boom"))
	got := nextWithin(t, w)
	if !slices.Equal(got.dirs, []string{a, b}) || len(got.errs) != 1 {
		t.Errorf("%+v", got)
	}
	// Events outside the watched directories are not counted.
	w.record(fsnotify.Event{Name: filepath.Join(a, "sub", "x"), Op: fsnotify.Create})
	w.mu.Lock()
	n := len(w.dirty)
	w.mu.Unlock()
	if n != 0 {
		t.Errorf("an event below a watched directory marked %d dirty", n)
	}
}

// Closing the watcher ends its goroutine and a next waiting on it: nothing outlives it.
func TestFSWatcherCloseLeavesNoGoroutine(t *testing.T) {
	before := runtime.NumGoroutine()
	wi, err := newFSWatcher()
	if err != nil {
		t.Skipf("no inotify: %v", err)
	}
	w := wi.(*fsWatcher)
	w.set(1, []string{t.TempDir()})
	ended := make(chan bool)
	go func() {
		_, ok := w.next()
		ended <- ok
	}()
	w.close()
	w.close() // Twice is harmless
	if ok := <-ended; ok {
		t.Error("next returned a batch from a closed watcher")
	}
	deadline := time.Now().Add(10 * time.Second)
	for runtime.NumGoroutine() > before {
		if time.Now().After(deadline) {
			buf := make([]byte, 1<<16)
			t.Fatalf("%d goroutines, %d before:\n%s", runtime.NumGoroutine(), before, buf[:runtime.Stack(buf, true)])
		}
		runtime.Gosched()
	}
}

// quietWatcher is a real watcher whose subscription the test runs itself: send would wait
// on next forever.
type quietWatcher struct{ *fsWatcher }

func (q *quietWatcher) next() (watchBatch, bool) { return watchBatch{}, false }

// A file created or removed in a pane's directory shows in the pane, through inotify.
func TestWatchRealDirectory(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	w := realWatcher(t)
	q := &quietWatcher{w}
	m, _, _ := watchedModel(t, dir, other, func() (dirWatcher, error) { return q, nil })
	m.watchTick = func(d time.Duration, fire func(time.Time) tea.Msg) tea.Cmd {
		return func() tea.Msg { return fire(time.Now().Add(d)) } // As if the time had passed
	}
	writeFiles(t, dir, "", "new.txt")
	b := nextWithin(t, w)
	m = send(t, m, watchEventsMsg{watcher: q, dirs: b.dirs, errs: b.errs, at: time.Now()})
	if !listed(m.leftPane, "new.txt") {
		t.Fatalf("created file not shown: %v", m.leftPane.files)
	}
	if err := os.Remove(filepath.Join(dir, "new.txt")); err != nil {
		t.Fatal(err)
	}
	b = nextWithin(t, w)
	m = send(t, m, watchEventsMsg{watcher: q, dirs: b.dirs, errs: b.errs, at: time.Now()})
	if listed(m.leftPane, "new.txt") {
		t.Fatal("removed file still shown")
	}
	if len(m.errLog) != 0 {
		t.Errorf("log %v", m.errLog)
	}
}

// Twin watches unless the config says not to.
func TestStartWatching(t *testing.T) {
	startIn(t, "", "")
	if m := initialModel(); m.newWatcher == nil || !m.cfg.View.watchOn() {
		t.Error("Twin does not watch by default")
	}
	startIn(t, "[view]\nwatch = false\n", "")
	if m := initialModel(); m.cfg.View.watchOn() {
		t.Error("watch = false is not read")
	}
}

// During a burst the git status is read again at most every watchGitEvery, and always
// once the burst is over.
func TestWatchBurstRereadsGitSparingly(t *testing.T) {
	root := fakeRepo(t)
	var runs atomic.Int32
	stubStatus(t, func(context.Context, string, []string) ([]byte, error) {
		runs.Add(1)
		return []byte(gitStatusOut), nil
	})
	m, fw, ticks := watchedModel(t, root, t.TempDir(), nil)
	_, reloads := burst(t, m, fw, ticks, root, ms(7500))
	if len(reloads) != 8 {
		t.Fatalf("reloads at %v", reloads)
	}
	// At start; the first reload of the burst (1 s); 5 s later (6.05 s); the end (8.06 s).
	if n := runs.Load(); n != 4 {
		t.Errorf("git ran %d times for %d reloads", n, len(reloads))
	}
}

// A watcher reload never undoes a navigation still being listed, whichever arrives
// first: the timer, or the listing.
func TestWatchReloadDoesNotUndoNavigation(t *testing.T) {
	for _, timerFirst := range []bool{true, false} {
		t.Run(fmt.Sprint("timer first ", timerFirst), func(t *testing.T) {
			a := t.TempDir()
			sub := filepath.Join(a, "sub")
			mkdirs(t, a, "sub")
			m, fw, ticks := watchedModel(t, a, t.TempDir(), nil)
			m = changed(t, m, fw, t0, a)
			next, nav := cursorTo(t, m, "sub").Update(press(tea.KeyEnter)) // Listed, not answered yet
			m = next.(model)
			if timerFirst {
				seq := m.leftPane.loadSeq
				m = fire(t, m, ticks, t0.Add(watchQuiet))
				if m.leftPane.loadSeq != seq {
					t.Fatal("the watcher reloaded over a navigation in flight")
				}
				if d := (*ticks)[len(*ticks)-1].d; d != watchQuiet {
					t.Errorf("timer started again for %v", d)
				}
				m = send(t, m, nav())
				m = fire(t, m, ticks, t0.Add(2*watchQuiet))
			} else {
				m = send(t, m, nav())
				m = fire(t, m, ticks, t0.Add(watchQuiet))
			}
			if m.leftPane.path != sub || m.leftPane.pending != 0 {
				t.Errorf("the pane is on %s, pending %d", m.leftPane.path, m.leftPane.pending)
			}
		})
	}
}

// A timer that fires after watching stopped (the watcher is gone) does nothing.
func TestWatchTimerWithoutWatcher(t *testing.T) {
	dir := t.TempDir()
	m, fw, ticks := watchedModel(t, dir, t.TempDir(), nil)
	m = changed(t, m, fw, t0, dir)
	m.watcher = nil
	seq := m.leftPane.loadSeq
	m = fire(t, m, ticks, t0.Add(watchQuiet))
	if m.leftPane.loadSeq != seq || m.leftPane.watch != (watchBurst{}) {
		t.Errorf("reloaded: seq %d → %d, burst %+v", seq, m.leftPane.loadSeq, m.leftPane.watch)
	}
}

// stopWatching forgets the failures reported, so that a new watcher reports its own.
func TestStopWatchingForgetsFailures(t *testing.T) {
	dir := t.TempDir()
	m, _, _ := watchedModel(t, dir, dir, func() (dirWatcher, error) { return nil, errors.New("no inotify") })
	if len(m.watchErrs) != 1 {
		t.Fatalf("errs %v", m.watchErrs)
	}
	m.stopWatching()
	if m.watchErrs != nil {
		t.Errorf("errs %v after stopWatching", m.watchErrs)
	}
}

// When Run ends without Quit (a window closed: the context is cancelled), main closes the
// watcher through the final model.
func TestWatcherClosedAfterRun(t *testing.T) {
	dir := t.TempDir()
	fw := &fakeWatcher{}
	m := newModel(dir, dir)
	m.newWatcher = func() (dirWatcher, error) { return fw, nil }
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	m.watchTick = tea.Tick
	p := tea.NewProgram(startedSignal{model: m, started: started}, tea.WithContext(ctx), tea.WithInput(nil), tea.WithOutput(io.Discard))
	go func() {
		<-started
		cancel()
	}()
	final, err := p.Run()
	if !errors.Is(err, tea.ErrProgramKilled) {
		t.Logf("Run: %v", err)
	}
	fm, ok := final.(startedSignal)
	if !ok {
		t.Fatalf("final model %T", final)
	}
	if fm.watcher == nil {
		t.Fatal("the watcher never started")
	}
	fm.stopWatching()
	if !fw.closed {
		t.Error("the watcher is still open")
	}
}

// startedSignal is a model that closes started once its watcher is in place.
type startedSignal struct {
	model
	started chan struct{}
}

func (s startedSignal) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := s.model.Update(msg)
	s.model = next.(model)
	if _, ok := msg.(watchStartedMsg); ok {
		close(s.started)
	}
	return s, cmd
}
