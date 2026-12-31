package twin

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/fsnotify/fsnotify"
)

// Watching the panes' directories: when a file appears, goes, or changes in a directory a
// pane shows, the pane reads it again on its own. One watcher serves both panes and
// watches each directory once, and only on the local filesystem. It does not recurse: a
// change inside a subdirectory is not the pane's business.
//
// The flow:
//
//	Init / [view] watch on   startWatchCmd    → watchStartedMsg: m.watcher, then
//	each installed listing   retargetWatch    → watchSetMsg: failures, reported once
//	the subscription         watchNextCmd     → watchEventsMsg: changed dirs, then again
//	a pane's burst           m.watchTick      → watchDueMsg: refreshCmd, or wait more
//	quit / [view] watch off  stopWatching
//
// The watcher's goroutine only gathers the directories that changed; Bubble Tea gets them
// through one blocking command at a time (watchNextCmd), so a storm of events is one
// message, never thousands. The model then reloads each pane through refreshCmd, the
// path every reload takes: the cursor stays on its file, a stale listing is dropped, the
// selection loses the files that changed identity (and says so), the git status is read
// again, and a pane whose directory is gone climbs to the nearest one left.
//
// Pacing, per pane (watchBurst.due): a reload comes watchQuiet after the last event, so a
// burst is read once it is over; while a burst goes on, at most once every watchEvery, so
// a busy build directory neither pegs the CPU nor flickers, and still shows progress.

// The pacing of reloads from the watcher; see watchBurst.due.
const (
	watchQuiet = 200 * time.Millisecond // A reload waits this long after the last event
	watchEvery = time.Second            // and comes at most once this often during a burst
	// watchGitEvery: during a burst, a reload reads the git status again at most this
	// often; the reload once the burst is over always does. See watchDueMsg.
	watchGitEvery = 5 * time.Second
	// watchGather is how long the watcher gathers events before it reports them; see
	// fsWatcher.next. A reload comes watchQuiet after the batch.
	watchGather = 50 * time.Millisecond
)

// watchOn reports whether the config lets Twin watch the panes' directories: [view] watch,
// true when unset.
func (v viewConfig) watchOn() bool { return v.Watch == nil || *v.Watch }

// A dirWatcher reports changes in a set of directories. fsWatcher is the real one; tests
// use fakes. An implementation must be comparable (a pointer), since messages name the
// watcher they come from.
type dirWatcher interface {
	// set makes dirs the directories watched, and returns why some could not be. A call
	// with a seq lower than one already made is ignored: calls run in any order.
	set(seq int, dirs []string) []error
	// next blocks until some watched directories changed and returns them, with the errors
	// the watcher met meanwhile; ok is false once the watcher is closed.
	next() (_ watchBatch, ok bool)
	// close stops the watcher and its goroutine, and makes next return.
	close()
}

// watchBatch is what a watcher saw since the last call to next.
type watchBatch struct {
	dirs []string // The watched directories that changed, sorted
	errs []error
}

// watchBurst is a pane's state of events from the watcher not yet reloaded.
type watchBurst struct {
	dir         string    // The directory the events were for; a pane elsewhere drops them
	first, last time.Time // The first and last event since the last reload; zero if none
	reloaded    time.Time // When the watcher last reloaded the pane
	gitRead     time.Time // When such a reload last read the git status again
	timer       int       // Number of the watchDueMsg on its way; 0 if none
}

// due is when the pane should reload for the events it has: watchQuiet after the last one,
// but no later than watchEvery after the first, so that a burst that never stops still
// shows; and never sooner than watchEvery after the last reload.
func (b watchBurst) due() time.Time {
	at := b.last.Add(watchQuiet)
	if ceiling := b.first.Add(watchEvery); ceiling.Before(at) {
		at = ceiling
	}
	if floor := b.reloaded.Add(watchEvery); at.Before(floor) {
		at = floor
	}
	return at
}

// watchStartedMsg is a watcher started by startWatchCmd as number gen, or why it could not
// start.
type watchStartedMsg struct {
	gen     int
	watcher dirWatcher
	err     error
}

// drop closes the watcher of a result never applied (a Session that ended: session.go).
func (msg watchStartedMsg) drop() {
	if msg.watcher != nil {
		msg.watcher.close()
	}
}

// startWatchCmd starts a watcher with start.
func startWatchCmd(gen int, start func() (dirWatcher, error)) tea.Cmd {
	return func() tea.Msg {
		w, err := start()
		return watchStartedMsg{gen: gen, watcher: w, err: err}
	}
}

// apply makes the watcher the model's, subscribes to it and gives it the panes'
// directories. A watcher the model no longer wants (watching was turned off, or on again,
// in the meantime) is closed.
func (msg watchStartedMsg) apply(m *model) tea.Cmd {
	if msg.gen != m.watchGen || m.watcher != nil || !m.cfg.View.watchOn() {
		if msg.watcher != nil {
			msg.watcher.close()
		}
		return nil
	}
	if msg.err != nil {
		return m.watchFailure(fmt.Errorf("cannot watch the panes for changes: %w", msg.err))
	}
	m.watcher = msg.watcher
	return tea.Batch(m.watchNextCmd(), m.retargetWatch())
}

// startWatching starts watching, if the model can and does not already.
func (m *model) startWatching() tea.Cmd {
	if m.newWatcher == nil || m.watcher != nil {
		return nil
	}
	m.watchGen++
	return startWatchCmd(m.watchGen, m.newWatcher)
}

// stopWatching closes the watcher, if there is one; its subscription then ends, and its
// late messages are ignored. The panes forget their bursts, and the failures reported are
// forgotten, so that a watcher started again reports its own.
//
// A watcher still starting is closed when its watchStartedMsg arrives, if Update still
// runs then. After quitting it does not, so a watcher whose start was under way when Twin
// quit is never closed; the process ends right after, which closes it with everything else.
func (m *model) stopWatching() {
	m.watchGen++
	if m.watcher != nil {
		m.watcher.close()
		m.watcher = nil
	}
	m.watchErrs = nil
	for _, p := range m.panes() {
		p.watch = watchBurst{}
	}
}

// setWatch starts or stops watching after the config changed from was.
func (m *model) setWatch(was bool) tea.Cmd {
	switch now := m.cfg.View.watchOn(); {
	case now == was:
		return nil
	case now:
		return m.startWatching()
	default:
		m.stopWatching()
		return nil
	}
}

// watchDirs are the directories to watch: those of the panes on the local filesystem that
// have shown a listing, each once, also when both panes show it under different paths.
func (m *model) watchDirs() []string {
	var dirs []string
	var ids []fileID
	for _, p := range m.panes() {
		if _, local := p.source.(localFS); !local || p.shownSeq < 0 {
			continue
		}
		if slices.Contains(dirs, p.path) || slices.ContainsFunc(ids, p.dirID.same) {
			continue // Events for the other path reach this pane too: see panesWatching
		}
		dirs, ids = append(dirs, p.path), append(ids, p.dirID)
	}
	return dirs
}

// retargetWatch gives the watcher the directories the panes show now. It runs after every
// listing installed, so a directory whose watch was lost (deleted and made again, replaced
// by a symlink) is watched again once its pane reads it.
func (m *model) retargetWatch() tea.Cmd {
	if m.watcher == nil {
		return nil
	}
	m.watchSeq++
	w, seq, dirs := m.watcher, m.watchSeq, m.watchDirs()
	return func() tea.Msg { return watchSetMsg{watcher: w, errs: w.set(seq, dirs)} }
}

// watchSetMsg reports the directories watcher could not watch.
type watchSetMsg struct {
	watcher dirWatcher
	errs    []error
}

func (msg watchSetMsg) apply(m *model) tea.Cmd {
	if msg.watcher != m.watcher {
		return nil
	}
	var cmds []tea.Cmd
	for _, err := range msg.errs {
		cmds = append(cmds, m.watchFailure(err))
	}
	return tea.Batch(cmds...)
}

// watchFailure reports err, unless the same failure was reported before: a directory that
// cannot be watched would otherwise be reported at every reload. The panes still reread on
// the reread key, which the message names.
func (m *model) watchFailure(err error) tea.Cmd {
	text := err.Error()
	if errors.Is(err, syscall.ENOSPC) {
		// The same for every directory, so it is reported once in all.
		text = "cannot watch the panes for changes: the system's limit of inotify watches is reached (sysctl fs.inotify.max_user_watches)"
	}
	if m.watchErrs[text] {
		return nil
	}
	errs := maps.Clone(m.watchErrs) // An older model may share the map
	if errs == nil {
		errs = map[string]bool{}
	}
	errs[text] = true
	m.watchErrs = errs
	if key := m.keyOf("reread"); key != "" {
		text += fmt.Sprintf("; %s rereads a pane", keyLabel(key))
	}
	return m.reportError(errors.New(text))
}

// watchNextCmd waits for the next changes the watcher reports.
func (m *model) watchNextCmd() tea.Cmd {
	w := m.watcher
	if w == nil {
		return nil
	}
	return func() tea.Msg {
		b, ok := w.next()
		if !ok {
			return nil // Closed: the subscription ends
		}
		return watchEventsMsg{watcher: w, dirs: b.dirs, errs: b.errs, at: time.Now()}
	}
}

// watchEventsMsg is a batch of changes from watcher, taken at time at.
type watchEventsMsg struct {
	watcher dirWatcher
	dirs    []string
	errs    []error
	at      time.Time
}

// apply waits for the next batch and starts or extends the burst of every pane on a
// directory that changed. A batch from a watcher the model closed is dropped, and ends its
// subscription.
func (msg watchEventsMsg) apply(m *model) tea.Cmd {
	if msg.watcher == nil || msg.watcher != m.watcher {
		return nil
	}
	cmds := []tea.Cmd{m.watchNextCmd()}
	for _, err := range msg.errs {
		cmds = append(cmds, m.watchFailure(fmt.Errorf("watching the panes for changes: %w", err)))
	}
	for _, dir := range msg.dirs {
		for _, p := range m.panesWatching(dir) {
			cmds = append(cmds, m.watchEvent(p, msg.at))
		}
	}
	return tea.Batch(cmds...)
}

// panesWatching returns the local panes the watched directory dir is shown in: under that
// path, or under another one that leads to the same directory (see watchDirs).
func (m *model) panesWatching(dir string) []*pane {
	var id fileID
	for _, p := range m.panes() {
		if _, local := p.source.(localFS); local && p.path == dir {
			id = p.dirID
		}
	}
	return m.panesShowing(localFS{}, dir, id)
}

// watchEvent counts an event at time at in p's burst, and starts its timer if it has
// none: the timer, when it fires, reloads the pane or waits on (see watchDueMsg).
func (m *model) watchEvent(p *pane, at time.Time) tea.Cmd {
	if p.watch.dir != p.path {
		p.watch = watchBurst{dir: p.path}
	}
	if p.watch.first.IsZero() {
		p.watch.first = at
	}
	if at.After(p.watch.last) {
		p.watch.last = at
	}
	if p.watch.timer != 0 {
		return nil
	}
	return m.watchTimer(p, at)
}

// watchTimer starts p's timer, to fire when its burst is due, counted from now.
func (m *model) watchTimer(p *pane, now time.Time) tea.Cmd {
	return m.watchTimerIn(p, max(p.watch.due().Sub(now), 0))
}

// watchTimerIn starts p's timer, to fire in d.
func (m *model) watchTimerIn(p *pane, d time.Duration) tea.Cmd {
	m.watchTimers++
	p.watch.timer = m.watchTimers
	id, n := p.id, m.watchTimers
	return m.watchTick(d, func(at time.Time) tea.Msg {
		return watchDueMsg{paneID: id, timer: n, at: at}
	})
}

// watchDueMsg is the timer number timer of the pane paneID, fired at time at.
type watchDueMsg struct {
	paneID, timer int
	at            time.Time
}

// apply reloads the pane if its burst is due, or starts its timer again for when it will
// be: more events came since it started. A timer the pane no longer waits for (watching
// stopped, or a newer timer) does nothing, and a pane that went elsewhere drops the events
// of the directory it left.
//
// While a listing the pane asked for is not answered yet, the timer waits at least
// watchQuiet more: that listing may be a navigation, and a reload asked after it would
// supersede it and keep the pane where it was. Once the navigation is shown, the pane is
// elsewhere and the burst is dropped.
//
// The git status is read again by the reload that ends a burst (watchQuiet without
// events), and by one during a burst at most every watchGitEvery; the others list the
// directory with the status already read, so a busy directory does not run git every
// second.
func (msg watchDueMsg) apply(m *model) tea.Cmd {
	for _, p := range m.panes() {
		if p.id != msg.paneID || p.watch.timer != msg.timer {
			continue
		}
		p.watch.timer = 0
		if _, local := p.source.(localFS); !local || p.watch.dir != p.path || p.watch.first.IsZero() || m.watcher == nil {
			p.watch = watchBurst{}
			return nil
		}
		if due := p.watch.due(); msg.at.Before(due) {
			return m.watchTimer(p, msg.at)
		} else if p.pending != 0 {
			return m.watchTimerIn(p, watchQuiet)
		}
		settled := !msg.at.Before(p.watch.last.Add(watchQuiet))
		readGit := settled || p.watch.gitRead.IsZero() || msg.at.Sub(p.watch.gitRead) >= watchGitEvery
		if readGit {
			p.watch.gitRead = msg.at
		}
		p.watch.first, p.watch.last, p.watch.reloaded = time.Time{}, time.Time{}, msg.at
		refresh := p.refreshCmd("")
		if readGit {
			return refresh
		}
		return func() tea.Msg {
			msg := refresh()
			if loaded, ok := msg.(directoryLoadedMsg); ok {
				loaded.keepGit = true
				return loaded
			}
			return msg
		}
	}
	return nil
}

// fsWatcher is the dirWatcher on inotify, through fsnotify. Its goroutine (pump) gathers
// the watched directories that changed until next takes them.
type fsWatcher struct {
	w *fsnotify.Watcher

	setMu sync.Mutex // Held through set, which calls fsnotify without holding mu
	seq   int        // Of the last call to set

	mu sync.Mutex // Guards the fields below, which pump and next share with set
	// watched are the directories watched, each with whether its watch is lost: the
	// directory was deleted or moved away, and inotify watches it no more.
	watched map[string]bool
	dirty   map[string]bool // Watched directories that changed since next last took them
	errs    []error         // Errors since next last took them, each once, at most maxWatchErrs

	wake   chan struct{} // Holds a token while dirty or errs may have news for next
	done   chan struct{} // Closed by close
	pumped chan struct{} // Closed when pump returns
	once   sync.Once
}

// maxWatchErrs caps the errors a watcher keeps until next takes them.
const maxWatchErrs = 8

var _ = assertComparable[*fsWatcher]

// newFSWatcher starts an inotify watcher, watching nothing yet. It fails when the system
// has no inotify, or the user's limit of inotify instances is reached.
func newFSWatcher() (dirWatcher, error) {
	fw, err := fsnotify.NewWatcher()
	if err != nil {
		return nil, err
	}
	w := &fsWatcher{
		w:       fw,
		watched: map[string]bool{},
		dirty:   map[string]bool{},
		wake:    make(chan struct{}, 1),
		done:    make(chan struct{}),
		pumped:  make(chan struct{}),
	}
	go w.pump()
	return w, nil
}

// pump gathers fsnotify's events and errors until the watcher is closed.
func (w *fsWatcher) pump() {
	defer close(w.pumped)
	for {
		select {
		case <-w.done:
			return
		case ev, ok := <-w.w.Events:
			if !ok {
				return
			}
			w.record(ev)
		case err, ok := <-w.w.Errors:
			if !ok {
				return
			}
			w.fail(err)
		}
	}
}

// record marks the watched directory ev happened in as changed, and the directory ev
// happened to, if it is watched itself: a watched directory removed or renamed, from its
// own watch or its parent's. Its watch is then lost, and set adds it again if a pane still
// shows that path.
func (w *fsWatcher) record(ev fsnotify.Event) {
	w.mu.Lock()
	changed := false
	for _, dir := range []string{filepath.Dir(ev.Name), ev.Name} {
		if _, ok := w.watched[dir]; ok {
			w.dirty[dir] = true
			changed = true
		}
	}
	if _, ok := w.watched[ev.Name]; ok && ev.Op&(fsnotify.Remove|fsnotify.Rename) != 0 {
		w.watched[ev.Name] = true
	}
	w.mu.Unlock()
	if changed {
		w.signal()
	}
}

// fail keeps err for next. An overflow of the kernel's queue is no failure: events were
// lost, so every watched directory counts as changed.
func (w *fsWatcher) fail(err error) {
	w.mu.Lock()
	if errors.Is(err, fsnotify.ErrEventOverflow) {
		for dir := range w.watched {
			w.dirty[dir] = true
		}
	} else if len(w.errs) < maxWatchErrs && !slices.ContainsFunc(w.errs, func(e error) bool { return e.Error() == err.Error() }) {
		w.errs = append(w.errs, err)
	}
	w.mu.Unlock()
	w.signal()
}

// signal wakes next, if it is not woken already.
func (w *fsWatcher) signal() {
	select {
	case w.wake <- struct{}{}:
	default:
	}
}

// next waits for news, then gathers for watchGather more, so that a storm of events is a
// few messages a second rather than one per event: each message costs Bubble Tea an update
// and a redraw.
func (w *fsWatcher) next() (watchBatch, bool) {
	for {
		select {
		case <-w.wake:
		case <-w.done:
			return watchBatch{}, false
		}
		gather := time.NewTimer(watchGather)
		select {
		case <-gather.C:
		case <-w.done:
			gather.Stop()
			return watchBatch{}, false
		}
		w.mu.Lock()
		b := watchBatch{dirs: slices.Sorted(maps.Keys(w.dirty)), errs: w.errs}
		w.dirty, w.errs = map[string]bool{}, nil
		w.mu.Unlock()
		if len(b.dirs) > 0 || len(b.errs) > 0 {
			return b, true
		}
	}
}

// set watches dirs and stops watching the others. A directory that is gone, is no longer
// a directory or cannot be read is skipped without an error: its pane's listing says so,
// and a reload takes the pane elsewhere. A directory whose watch was lost is watched
// again, and so is every directory after a watch was removed: when two paths lead to the
// same directory, inotify gives them one watch, which removing either path ends.
func (w *fsWatcher) set(seq int, dirs []string) []error {
	w.setMu.Lock()
	defer w.setMu.Unlock()
	if seq <= w.seq {
		return nil
	}
	w.seq = seq

	w.mu.Lock()
	was := maps.Clone(w.watched)
	w.mu.Unlock()
	removed := false
	for dir := range was {
		if !slices.Contains(dirs, dir) {
			_ = w.w.Remove(dir) // Fails only for a watch inotify already dropped
			removed = true
		}
	}
	now := map[string]bool{}
	var errs []error
	for _, dir := range dirs {
		lost, ok := was[dir]
		if ok && !lost && !removed {
			now[dir] = false
			continue
		}
		if lost {
			_ = w.w.Remove(dir) // fsnotify may still hold the old watch, of a directory moved away
		}
		err := w.w.Add(dir)
		switch {
		case err == nil:
			now[dir] = false
		case errors.Is(err, fs.ErrNotExist), errors.Is(err, syscall.ENOTDIR), errors.Is(err, fs.ErrPermission):
		default:
			errs = append(errs, fmt.Errorf("cannot watch %s for changes: %w", dir, err))
		}
	}

	w.mu.Lock()
	w.watched = now
	for dir := range w.dirty {
		if _, ok := now[dir]; !ok {
			delete(w.dirty, dir)
		}
	}
	w.mu.Unlock()
	return errs
}

// close stops the goroutine and inotify. It is safe to call more than once.
func (w *fsWatcher) close() {
	w.once.Do(func() {
		close(w.done)
		<-w.pumped
		_ = w.w.Close() // Only fails for a watcher that is closed already
	})
}
