package main

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
)

// Directory history, in two parts:
//
//   - Each pane has its own back and forward list (dirHistory) of the local directories it
//     showed. A listing that takes the pane to another local directory pushes it (Enter, "..",
//     the favorites, Sync Panes, the climb after a delete or from the watcher), so every way
//     of moving is recorded in one place: directoryLoadedMsg.apply calls recordVisit. Back and
//     Forward (Alt+Left and Alt+Right) move along the list without pushing, and the history
//     list (Alt+H) jumps to any entry the same way. It lives as long as the session.
//   - Frecency: how often and how lately each local directory was shown, kept in state.json
//     for the "Recent" section of the favorites. A session saves only the visits it adds
//     (pending), added to what the file holds when it is written (addVisits), so that two
//     Twins add up their visits instead of one undoing the other's.
//
// Other sources (the trash, archives later) are never recorded: their paths are not
// directories Twin could go back to on its own.

// maxHistory is how many directories a pane's back and forward list holds; the oldest go.
const maxHistory = 100

// historyEntry is a directory in a pane's history and the name of the entry the cursor was
// on when the pane left it, where going back puts the cursor again.
type historyEntry struct {
	path  string
	focus string // A name in path, "" for none
}

// dirHistory is a pane's back and forward list, oldest first. pos is the entry the pane is
// on, or was on last, when it is somewhere the history does not record (the trash): Back
// then returns to that entry itself. A dirHistory is a value: its methods return a changed
// copy and never write to the slice they got, which older models may share.
type dirHistory struct {
	entries []historyEntry
	pos     int
}

// push records a visit to path: what was forward of pos is dropped, as in a browser, and
// path becomes the newest entry. A visit to the entry the pane is on adds nothing.
func (h dirHistory) push(path string) dirHistory {
	if len(h.entries) > 0 && h.entries[h.pos].path == path {
		return h
	}
	var kept []historyEntry
	if len(h.entries) > 0 {
		kept = h.entries[:h.pos+1]
	}
	entries := append(slices.Clone(kept), historyEntry{path: path})
	if len(entries) > maxHistory {
		entries = entries[len(entries)-maxHistory:]
	}
	return dirHistory{entries: entries, pos: len(entries) - 1}
}

// remember notes that the pane left path with the cursor on focus, if path is the entry it
// is on.
func (h dirHistory) remember(path, focus string) dirHistory {
	if len(h.entries) == 0 || h.entries[h.pos].path != path || h.entries[h.pos].focus == focus {
		return h
	}
	h.entries = slices.Clone(h.entries)
	h.entries[h.pos].focus = focus
	return h
}

// moveTo makes entry i the one the pane is on, after Back, Forward or a jump took it to
// path; ok is false if entry i is not path (the history changed in between).
func (h dirHistory) moveTo(i int, path string) (_ dirHistory, ok bool) {
	if i < 0 || i >= len(h.entries) || h.entries[i].path != path {
		return h, false
	}
	h.pos = i
	return h, true
}

// back returns the entries Back tries, nearest first, for a pane at the local directory at
// ("" anywhere else): the ones before pos, or pos itself first when the pane is not on it.
func (h dirHistory) back(at string) []int {
	if len(h.entries) == 0 {
		return nil
	}
	start := h.pos - 1
	if h.entries[h.pos].path != at {
		start = h.pos
	}
	var order []int
	for i := start; i >= 0; i-- {
		order = append(order, i)
	}
	return order
}

// forward returns the entries Forward tries, nearest first.
func (h dirHistory) forward() []int {
	var order []int
	for i := h.pos + 1; i < len(h.entries); i++ {
		order = append(order, i)
	}
	return order
}

// without drops the entries of the directories in gone, everywhere in the history. The
// pane stays on the entry it was on, or if that one is dropped, on the nearest kept before it.
func (h dirHistory) without(gone []string) dirHistory {
	if len(gone) == 0 {
		return h
	}
	var entries []historyEntry
	pos := -1
	for i, e := range h.entries {
		if slices.Contains(gone, e.path) {
			continue
		}
		entries = append(entries, e)
		if i <= h.pos {
			pos++
		}
	}
	return dirHistory{entries: entries, pos: max(pos, 0)}
}

// historyAt is where the pane is, as its history knows it: its path on the local
// filesystem, and "" on any other source.
func (p pane) historyAt() string {
	if isLocal(p.source) {
		return p.path
	}
	return ""
}

// historyCmd takes the pane to the first entry of order (indices into its history) that
// can be listed, without pushing it (see recordVisit). An entry that is gone is skipped, and
// the notice says so; one that cannot be read is skipped too, and its error reported. The
// cursor goes back on the entry it was on when the pane left. nil if order is empty.
func (p *pane) historyCmd(order []int) tea.Cmd {
	if len(order) == 0 {
		return nil
	}
	p.loadSeq++
	p.pending, p.pendingSrc = p.loadSeq, localFS{}
	type try struct {
		index int
		path  string
		list  tea.Cmd
	}
	tries := make([]try, len(order))
	for n, i := range order {
		e := p.history.entries[i]
		focus := ""
		if e.focus != "" {
			focus = filepath.Join(e.path, e.focus)
		}
		tries[n] = try{index: i, path: e.path, list: p.listCmd(p.loadSeq, localFS{}, e.path, focus, false)}
	}
	return func() tea.Msg {
		var gone []string
		var errs []error
		var msg directoryLoadedMsg
		for _, t := range tries {
			msg = t.list().(directoryLoadedMsg)
			if msg.listed {
				msg.histMove, msg.histIndex, msg.histGone = true, t.index, gone
				msg.err = errors.Join(append(errs, msg.err)...)
				return msg
			}
			if errors.Is(msg.err, fs.ErrNotExist) || errors.Is(msg.err, syscall.ENOTDIR) {
				gone = append(gone, t.path)
			} else {
				errs = append(errs, msg.err)
			}
		}
		// Nothing could be listed: the pane stays where it is (see applyListing), and the
		// entries that are gone leave its history all the same.
		msg.histGone = gone
		if len(gone) > 0 {
			errs = append(errs, fmt.Errorf("no directory left to go to: %s %s gone", strings.Join(gone, ", "), isAre(len(gone))))
		}
		msg.err = errors.Join(errs...)
		return msg
	}
}

func isAre(n int) string {
	if n == 1 {
		return "is"
	}
	return "are"
}

// recordVisit updates the pane's history and the frecency after a listing installed in it:
// the pane was at fromPath of from with the cursor on focus (a name), and shows msg's
// directory now. A reload records nothing. The pane's first listing goes in its history,
// but is not counted as a visit: Twin starting there is not the user going there.
func (m *model) recordVisit(p *pane, msg directoryLoadedMsg, from Source, fromPath, focus string, first bool) tea.Cmd {
	moved := p.source != from || p.path != fromPath
	if !msg.listed || (!moved && !first) {
		return nil
	}
	if isLocal(from) && moved {
		p.history = p.history.remember(fromPath, focus)
	}
	if !isLocal(p.source) {
		return nil
	}
	var note tea.Cmd
	movedInHistory := false
	if msg.histMove && msg.seq == p.loadSeq {
		p.history, movedInHistory = p.history.moveTo(msg.histIndex, p.path)
	}
	if !movedInHistory {
		p.history = p.history.push(p.path)
	}
	p.history = p.history.without(msg.histGone)
	if !moved {
		return nil // The first listing
	}
	if len(msg.histGone) > 0 {
		note = m.notify(fmt.Sprintf("Skipped %s %s gone", strings.Join(msg.histGone, ", "), isAre(len(msg.histGone))))
	}
	return tea.Batch(note, m.visit(p.path))
}

// The actions.

func (m *model) goBack() tea.Cmd {
	p := m.activePane()
	return p.historyCmd(p.history.back(p.historyAt()))
}

func (m *model) goForward() tea.Cmd {
	p := m.activePane()
	return p.historyCmd(p.history.forward())
}

func canGoBack(m *model) bool {
	p := m.activePane()
	return len(p.history.back(p.historyAt())) > 0
}

func canGoForward(m *model) bool {
	return len(m.activePane().history.forward()) > 0
}

func hasHistory(m *model) bool {
	return len(m.activePane().history.entries) > 0
}

// openHistory opens the active pane's history list, with the cursor on where the pane is.
func (m *model) openHistory() tea.Cmd {
	h := m.activePane().history
	m.openModal(historyModal{cursor: len(h.entries) - 1 - h.pos})
	return nil
}

// Frecency.

// frecencyEntry is what state.json keeps of a directory: how many times it was visited
// (aged, see pruneFrecency, so not a whole number) and when last, in Unix seconds.
type frecencyEntry struct {
	Count float64 `json:"count"`
	Last  int64   `json:"last"`
}

const (
	// maxFrecencyEntries is how many directories the state keeps; the lowest scores go.
	maxFrecencyEntries = 500
	// frecencyAgeLimit is the most visits the state counts in all; past it every count is
	// cut to 90% of it, and the directories left under one visit go (zoxide's aging).
	frecencyAgeLimit = 10000
	// recentShown is how many directories the favorites show under Recent.
	recentShown = 8
)

// frecencySaveDelay is how long the visits gather before they are saved, so that walking
// through ten directories writes the state once. Tests make it 0.
var frecencySaveDelay = 3 * time.Second

// frecencyScore ranks an entry at now: its count, weighted by how lately it was visited, as
// zoxide does.
func frecencyScore(e frecencyEntry, now time.Time) float64 {
	age := now.Sub(time.Unix(e.Last, 0))
	switch {
	case e.Last == 0:
		return e.Count / 4
	case age < time.Hour:
		return e.Count * 4
	case age < 24*time.Hour:
		return e.Count * 2
	case age < 7*24*time.Hour:
		return e.Count / 2
	}
	return e.Count / 4
}

// addVisits returns stored with visits added: the counts add up, and the later of the two
// last visits stands. The result is pruned (see pruneFrecency); stored is not changed.
func addVisits(stored, visits map[string]frecencyEntry, now time.Time) map[string]frecencyEntry {
	out := maps.Clone(stored)
	if out == nil {
		out = make(map[string]frecencyEntry)
	}
	for dir, v := range visits {
		e := out[dir]
		e.Count += v.Count
		e.Last = max(e.Last, v.Last)
		out[dir] = e
	}
	pruneFrecency(out, now)
	return out
}

// pruneFrecency ages fr in place once its counts add up past frecencyAgeLimit, and keeps the
// maxFrecencyEntries best scores at now.
func pruneFrecency(fr map[string]frecencyEntry, now time.Time) {
	total := 0.0
	for _, e := range fr {
		total += e.Count
	}
	if total > frecencyAgeLimit {
		factor := 0.9 * frecencyAgeLimit / total
		for dir, e := range fr {
			e.Count *= factor
			if e.Count < 1 {
				delete(fr, dir)
			} else {
				fr[dir] = e
			}
		}
	}
	if len(fr) <= maxFrecencyEntries {
		return
	}
	for _, dir := range rankFrecency(fr, nil, now)[maxFrecencyEntries:] {
		delete(fr, dir)
	}
}

// rankFrecency returns the directories of fr and of seeds (zoxide's, with its scores), best
// first: by score at now, the better of the two for a directory in both, then by path.
func rankFrecency(fr map[string]frecencyEntry, seeds map[string]float64, now time.Time) []string {
	scores := make(map[string]float64, len(fr)+len(seeds))
	maps.Copy(scores, seeds)
	for dir, e := range fr {
		scores[dir] = max(scores[dir], frecencyScore(e, now))
	}
	dirs := slices.Collect(maps.Keys(scores))
	slices.SortFunc(dirs, func(a, b string) int {
		if c := cmp.Compare(scores[b], scores[a]); c != 0 {
			return c
		}
		return strings.Compare(a, b)
	})
	return dirs
}

// frecencyState is the model's side of the frecency: what it ranks Recent by, and the visits not
// saved yet.
type frecencyState struct {
	known   map[string]frecencyEntry // The state's, as last read or written, with this session's visits
	seeds   map[string]float64       // zoxide's scores, never saved; see zoxideCmd
	pending map[string]frecencyEntry // Visits not written yet
	saving  bool                     // A save is waiting for frecencySaveDelay or running
	failed  bool                     // A save failed: the rest wait for saveOnExit
	zoxided bool                     // zoxide was asked already
	// forgotten are the directories taken out of Recent (see forget) and not visited since.
	// A save that was already on its way when one was forgotten, or another Twin's visits,
	// would bring it back; every save and every frecency read from the file leaves them out.
	forgotten map[string]bool
}

// withoutForgotten returns fr less the forgotten directories; fr itself is not changed.
func (f frecencyState) withoutForgotten(fr map[string]frecencyEntry) map[string]frecencyEntry {
	if len(f.forgotten) == 0 {
		return fr
	}
	fr = maps.Clone(fr)
	for dir := range f.forgotten {
		delete(fr, dir)
	}
	return fr
}

// recentDirs are the directories the favorites show under Recent: the best scores, less
// the favorites.
func recentDirs(m *model) []string {
	var dirs []string
	for _, dir := range rankFrecency(m.frecency.known, m.frecency.seeds, m.now()) {
		if len(dirs) == recentShown {
			break
		}
		if !slices.Contains(m.favorites, dir) {
			dirs = append(dirs, dir)
		}
	}
	return dirs
}

// visit counts a visit to the local directory dir, and returns the command that saves it
// after frecencySaveDelay, unless one is on its way already. Without a state file, or with
// one that could not be read at start, the visits are only kept for this session.
func (m *model) visit(dir string) tea.Cmd {
	v := map[string]frecencyEntry{dir: {Count: 1, Last: m.now().Unix()}}
	if m.frecency.forgotten[dir] {
		m.frecency.forgotten = maps.Clone(m.frecency.forgotten)
		delete(m.frecency.forgotten, dir) // Visited again: it may come back
	}
	m.frecency.known = addVisits(m.frecency.known, v, m.now())
	if m.statePath == "" || m.stateUnread {
		return nil
	}
	m.frecency.pending = addVisits(m.frecency.pending, v, m.now())
	return m.scheduleFrecencySave()
}

func (m *model) scheduleFrecencySave() tea.Cmd {
	if m.frecency.saving || m.frecency.failed || len(m.frecency.pending) == 0 {
		return nil
	}
	m.frecency.saving = true
	return tea.Tick(frecencySaveDelay, func(time.Time) tea.Msg { return frecencySaveDueMsg{} })
}

// frecencySaveDueMsg: the visits gathered are saved now.
type frecencySaveDueMsg struct{}

func (frecencySaveDueMsg) apply(m *model) tea.Cmd {
	path, visits, now, forgotten := m.statePath, m.frecency.pending, m.now(), maps.Clone(m.frecency.forgotten)
	// The command owns visits now. Should Twin quit while it runs, saveOnExit does not have
	// them: the save either finishes first or they are lost, and the file is whole either way.
	m.frecency.pending = nil
	if len(visits) == 0 || path == "" {
		m.frecency.saving = false
		return nil
	}
	return func() tea.Msg {
		var saved map[string]frecencyEntry
		err := mergeState(path, func(st *state) {
			st.Frecency = addVisits(st.Frecency, visits, now)
			for dir := range forgotten {
				delete(st.Frecency, dir) // Brought back by another Twin, or a save before the forget
			}
			saved = maps.Clone(st.Frecency)
		})
		return frecencySavedMsg{visits: visits, saved: saved, err: err}
	}
}

// frecencySavedMsg reports a save of visits; saved is the frecency the file holds now, other
// Twins' visits included.
type frecencySavedMsg struct {
	visits, saved map[string]frecencyEntry
	err           error
}

// apply takes the file's frecency, with the visits that came while it was written. After a
// failure the visits wait for saveOnExit, which tries once more, rather than every few
// seconds writing the same error.
func (msg frecencySavedMsg) apply(m *model) tea.Cmd {
	m.frecency.saving = false
	if msg.err != nil {
		m.frecency.failed = true
		m.frecency.pending = addVisits(m.frecency.withoutForgotten(msg.visits), m.frecency.pending, m.now())
		return m.reportError(fmt.Errorf("history not saved; Twin tries again when it quits: %w", msg.err))
	}
	m.frecency.known = addVisits(m.frecency.withoutForgotten(msg.saved), m.frecency.pending, m.now())
	return m.scheduleFrecencySave()
}

// forget takes dir out of the frecency, here and in the state file, so that Recent no
// longer shows it. Unlike the favorites, it is not asked first: nothing but a ranking is lost.
func (m *model) forget(dir string) tea.Cmd {
	m.frecency.known = maps.Clone(m.frecency.known)
	delete(m.frecency.known, dir)
	m.frecency.seeds = maps.Clone(m.frecency.seeds)
	delete(m.frecency.seeds, dir)
	m.frecency.pending = maps.Clone(m.frecency.pending)
	delete(m.frecency.pending, dir)
	m.frecency.forgotten = maps.Clone(m.frecency.forgotten)
	if m.frecency.forgotten == nil {
		m.frecency.forgotten = make(map[string]bool)
	}
	m.frecency.forgotten[dir] = true
	if m.statePath == "" || m.stateUnread {
		return nil
	}
	path := m.statePath
	return func() tea.Msg {
		return stateSavedMsg{err: mergeState(path, func(st *state) { delete(st.Frecency, dir) })}
	}
}

// zoxide.

// historyConfig is the [history] section.
type historyConfig struct {
	// Zoxide seeds Recent with zoxide's directories, if zoxide is installed. Twin only reads
	// them (zoxide query -ls) and never saves them in its state.
	Zoxide bool `toml:"zoxide"`
}

// zoxideTimeout is how long zoxide gets to list its directories.
var zoxideTimeout = 2 * time.Second

// runZoxide runs zoxide with args and returns its standard output; a failure that exits
// is an *exec.ExitError with its standard error. Tests replace it.
var runZoxide = func(ctx context.Context, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "zoxide", args...)
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd.Output()
}

// zoxideCmd reads zoxide's directories and scores, if zoxide is installed, and keeps the
// ones that are local directories now. Twin never writes to zoxide.
func zoxideCmd() tea.Cmd {
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), zoxideTimeout)
		defer cancel()
		out, err := runZoxide(ctx, "query", "--list", "--score")
		var exitErr *exec.ExitError
		switch {
		case errors.Is(err, exec.ErrNotFound):
			return zoxideMsg{} // Not installed: nothing to import
		case ctx.Err() != nil:
			return zoxideMsg{err: fmt.Errorf("zoxide import: no answer in %v", zoxideTimeout)}
		case errors.As(err, &exitErr) && len(bytes.TrimSpace(exitErr.Stderr)) > 0:
			first, _, _ := strings.Cut(string(bytes.TrimSpace(exitErr.Stderr)), "\n")
			return zoxideMsg{err: fmt.Errorf("zoxide import: %w: %s", err, safeText(first))}
		case err != nil:
			return zoxideMsg{err: fmt.Errorf("zoxide import: %w", err)}
		}
		seeds, err := parseZoxide(out)
		for dir := range seeds {
			if info, statErr := (localFS{}).Stat(dir); statErr != nil || !info.IsDir() {
				delete(seeds, dir) // Gone since, or never a directory: Recent would fail on it
			}
		}
		if err != nil {
			err = fmt.Errorf("zoxide import: %w", err)
		}
		return zoxideMsg{seeds: seeds, err: err}
	}
}

// parseZoxide reads the lines of `zoxide query --list --score`: a score, spaces, then an
// absolute path, which may itself have spaces. Any other line is skipped. err is a failure
// to read the output (a line too long), with the lines read before it.
func parseZoxide(out []byte) (map[string]float64, error) {
	seeds := make(map[string]float64)
	sc := bufio.NewScanner(bytes.NewReader(out))
	for sc.Scan() {
		score, dir, ok := strings.Cut(strings.TrimLeft(sc.Text(), " \t"), " ")
		dir = strings.TrimLeft(dir, " \t")
		n, err := strconv.ParseFloat(score, 64)
		if !ok || err != nil || n <= 0 || !filepath.IsAbs(dir) {
			continue
		}
		seeds[filepath.Clean(dir)] = n
	}
	return seeds, sc.Err()
}

type zoxideMsg struct {
	seeds map[string]float64
	err   error
}

// apply takes zoxide's directories, unless [history] zoxide was turned off meanwhile.
func (msg zoxideMsg) apply(m *model) tea.Cmd {
	if msg.seeds != nil && m.cfg.History.Zoxide {
		m.frecency.seeds = msg.seeds
	}
	return m.reportError(msg.err)
}

// importZoxide asks zoxide for its directories once a session, when [history] zoxide is on.
// Turned off, it drops them, and turned on again asks again.
func (m *model) importZoxide() tea.Cmd {
	if !m.cfg.History.Zoxide {
		m.frecency.seeds, m.frecency.zoxided = nil, false
		return nil
	}
	if m.frecency.zoxided {
		return nil
	}
	m.frecency.zoxided = true
	return zoxideCmd()
}
