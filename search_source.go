package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// The results of a find (find.go) as a panel ("panelize", as mc calls it): a pane on a
// *searchSource lists the results found so far, each under its path below the folder
// searched (file.Shown, which the rows, the status bar, the order, the filter, the quick
// search, Select Group and the hidden files go by), and gets more as the search goes on.
// The results are real local files, so the source is localBacked: they can be viewed (F3),
// edited (F4), copied out to a local pane (F5) and trashed (F8: one job, which trashes each
// folder's files as a local pane on it would, with one undo entry for all; delete for good
// is offered only after that, for the results whose filesystem has no trash, each deleted
// only while it is still the file listed); a batch of two
// results with the same name is refused, since both would go to the same place. Nothing is
// written into it, and nothing else changes them through it: move, rename (one or many),
// delete for good, attributes, links, and everything that writes into the pane's folder
// refuse (errSearchReadOnly). Enter on a result goes to it: its folder, in a local pane,
// with the cursor on it; the results are left behind (and a search under way stops), as
// leaving them any other way does. Esc stops a search under way; Esc, Backspace or ".." at
// the top leave the panel, back to the folder it was entered from.
//
// Every listing describes each result afresh and drops those gone. Each result's folder is
// opened from the folder searched without following a symlink (folderResolver) and must be
// the folder the result was found in; a result whose folder is another one now, or is
// reached through a symlink (a folder on the way swapped for one), is dropped and the user
// told, so the panel never offers a file elsewhere under the name of one found. Operations
// check each file's identity again right before acting, as they do on a local pane.
//
// The search runs in a goroutine of its own (produce), which hands results to a channel;
// a command (next) collects them into a findBatchMsg about every findTick, whose apply adds
// them and reloads the panes on the results. The goroutine ends when the search is done
// or cancelled; it is cancelled by Esc, when no pane holds its results (checked at each
// batch), and when Twin quits. It never touches the model.

// errSearchReadOnly is why an operation that writes refuses a pane of search results.
var errSearchReadOnly = errors.New("search results can only be viewed, edited, copied out or trashed; Enter goes to the file's folder")

// findTick is how often the results of a search under way reach the panel.
var findTick = 200 * time.Millisecond

// findBatchMax is the most results one findBatchMsg carries.
const findBatchMax = 1024

// findState is where a search is.
type findState int8

const (
	findRunning findState = iota
	findDone
	findStopped // Cancelled
	findCapped  // Stopped at findMaxResults
	findFailed  // Could not search at all (the folder could not be read)
)

// searchSource is the results of one search. Panes compare sources with ==: each search
// is its own source, a pointer.
type searchSource struct {
	spec   findSpec
	match  findMatch
	top    string // The panel's one directory: the folder searched and what for
	folder string // The part of top that is the folder searched, "~" for home
	what   string // The rest of top: what was looked for
	ch     chan foundItem
	cancel context.CancelFunc
	counts findCounts

	mu       sync.Mutex
	found    []foundItem
	index    map[string]fileKey // The paths in found, with the identity of their folder
	state    findState
	engine   string // What it ran on, once done
	runErr   error  // Why it stopped short, set before ch is closed
	capped   bool
	progress findProgress // As of the last batch
	listed   int          // How many results the last listing started from; see findBatchMsg.apply
	batches  int          // Batches applied
	shown    bool         // A pane showed it once; see findBatchMsg.apply
}

var (
	_              = assertComparable[*searchSource]
	_ localBacked  = (*searchSource)(nil)
	_ nestedSource = (*searchSource)(nil)
)

func (*searchSource) localBacked() {}

// newSearch makes the source of a search by spec, compiled as fm; startCmd starts it. Its
// header writes the folder with "~" for home, as a local pane's does.
func newSearch(spec findSpec, fm findMatch, home string) *searchSource {
	root := spec.root
	if home != "" && home != "/" {
		if root == home {
			root = "~"
		} else if rest, ok := strings.CutPrefix(root, home+"/"); ok {
			root = "~/" + rest
		}
	}
	what := ": find " + findLabel(spec)
	return &searchSource{
		spec:   spec,
		match:  fm,
		folder: root,
		what:   what,
		top:    root + what,
		ch:     make(chan foundItem, findBatchMax),
		index:  make(map[string]fileKey),
	}
}

// isSearch reports whether src is a search's results.
func isSearch(src Source) bool {
	_, ok := src.(*searchSource)
	return ok
}

// List describes the results found so far, by their real paths, each named by its path
// below the folder searched (file.Shown). Each result's folder is opened from the folder
// searched as the search went (folderResolver: never through a symlink) and must be the
// folder the result was found in; the entry is looked at relative to it, and listed only
// if its path leads to that same entry. A result gone is left out; one whose folder is
// not the one it was found in any more, or that cannot be reached without a symlink, is
// dropped for good, with an error saying so.
func (s *searchSource) List(dir string) ([]file, error) {
	if dir != s.top {
		return nil, fmt.Errorf("%s is not a folder of the search results: %w", dir, fs.ErrNotExist)
	}
	s.mu.Lock()
	items := slices.Clone(s.found)
	s.listed = len(items)
	s.mu.Unlock()
	folders, err := newFolderResolver(s.spec.root)
	if err != nil {
		return nil, listNote{fmt.Errorf("find: %w", err)} // None of them can be reached now
	}
	defer folders.close()
	var order []string
	byFolder := make(map[string][]foundItem)
	for _, it := range items {
		parent := filepath.Dir(it.path)
		if _, ok := byFolder[parent]; !ok {
			order = append(order, parent)
		}
		byFolder[parent] = append(byFolder[parent], it)
	}
	files := make([]file, 0, len(items))
	var drop []string
	var errs []error
	moved := 0
	for _, parent := range order {
		group := byFolder[parent]
		listed, gone, changed, err := s.listFolder(folders, parent, group)
		files = append(files, listed...)
		drop = append(drop, gone...)
		moved += changed
		if err != nil {
			errs = append(errs, err)
		}
	}
	s.forget(drop)
	if moved > 0 {
		errs = append(errs, fmt.Errorf("find: %s dropped: the folder it was found in is not that folder any more; search again", plural(moved, "result")))
	}
	if err := errors.Join(errs...); err != nil {
		// The results are what the search found: the listing stands, even with none left,
		// rather than leave the pane on results it dropped.
		return files, listNote{err}
	}
	return files, nil
}

// listFolder describes the results of one folder (see List): listed, and the paths to drop,
// gone or moved; moved counts those whose folder changed.
func (s *searchSource) listFolder(folders *folderResolver, parent string, group []foundItem) (listed []file, drop []string, moved int, _ error) {
	all := func() []string {
		paths := make([]string, len(group))
		for i, it := range group {
			paths[i] = it.path
		}
		return paths
	}
	d, _, err := folders.open(parent)
	switch {
	case errors.Is(err, unix.ELOOP), errors.Is(err, unix.ENOTDIR):
		return nil, all(), len(group), nil // A symlink on the way now
	case errors.Is(err, fs.ErrNotExist):
		return nil, all(), 0, nil // Gone, with its results
	case err != nil:
		// Not readable now (permissions, I/O): its results are kept, not listed, until it is.
		return nil, nil, 0, fmt.Errorf("find: %w", &fs.PathError{Op: "open", Path: parent, Err: err})
	}
	defer d.Close()
	st, err := fstatx(d)
	if err != nil {
		return nil, all(), len(group), nil
	}
	var errs []error
	for _, it := range group {
		if statxKey(st) != it.dir { // Another folder at the path where it was found
			drop = append(drop, it.path)
			moved++
			continue
		}
		name := filepath.Base(it.path)
		at, err := statxAt(int(d.Fd()), name)
		if errors.Is(err, unix.ENOENT) {
			drop = append(drop, it.path)
			continue
		} else if err != nil {
			errs = append(errs, &fs.PathError{Op: "statx", Path: it.path, Err: err})
			continue
		}
		info, err := os.Lstat(it.path)
		if err != nil {
			continue // Gone in between: the next listing drops it
		}
		entries, err := entryFiles(parent, []os.DirEntry{fs.FileInfoToDirEntry(info)})
		if err != nil {
			errs = append(errs, err)
		}
		for _, f := range entries {
			if !f.ID.same(statxID(at)) {
				continue // Its path does not lead to the entry in the folder found: not listed
			}
			f.Shown = s.shownName(it.path)
			listed = append(listed, f)
		}
	}
	return listed, drop, moved, errors.Join(errs...)
}

// shownName is the path of a result below the folder searched.
func (s *searchSource) shownName(p string) string {
	if rel, err := filepath.Rel(s.spec.root, p); err == nil {
		return rel
	}
	return p
}

// forget drops the results at paths, gone or no longer where they were found.
func (s *searchSource) forget(paths []string) {
	if len(paths) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range paths {
		delete(s.index, p)
	}
	s.found = slices.DeleteFunc(s.found, func(it foundItem) bool {
		_, ok := s.index[it.path]
		return !ok
	})
}

// add takes the results of a batch that are new, and returns how many there were.
func (s *searchSource) add(items []foundItem) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, it := range items {
		if _, ok := s.index[it.path]; !ok {
			s.index[it.path] = it.dir
			s.found = append(s.found, it)
			n++
		}
	}
	return n
}

// Parent is "" at the top, which is no directory of the results: ".." there leaves them
// (see Leave). There is nothing below the top.
func (s *searchSource) Parent(dir string) (string, bool) {
	if dir == s.top {
		return "", true
	}
	return "", false
}

// Open opens a result for reading: a regular file, through its folder as the search found
// it (see openFolder), never through a symlink, the folder's or its own.
func (s *searchSource) Open(p string) (io.ReadCloser, error) {
	d, err := s.openFolder(p)
	if err != nil {
		return nil, err
	}
	defer d.Close()
	var fd int
	err = ignoringEINTR(func() (err error) {
		fd, err = unix.Openat(int(d.Fd()), filepath.Base(p), unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
		return err
	})
	if errors.Is(err, unix.ELOOP) {
		return nil, fmt.Errorf("%s is a symlink: Enter goes to it, to open it from its folder", p)
	} else if err != nil {
		return nil, &fs.PathError{Op: "open", Path: p, Err: err}
	}
	f := os.NewFile(uintptr(fd), p)
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, notRegular(p, err)
	}
	return f, nil
}

// openFolder opens the folder of the result p from the folder searched, never through a
// symlink (folderResolver), only if it is still the folder the result was found in.
func (s *searchSource) openFolder(p string) (*os.File, error) {
	s.mu.Lock()
	want, ok := s.index[p]
	s.mu.Unlock()
	if !ok {
		return nil, fmt.Errorf("%s is not one of the search results: %w", p, fs.ErrNotExist)
	}
	folders, err := newFolderResolver(s.spec.root)
	if err != nil {
		return nil, fmt.Errorf("find: %w", err)
	}
	defer folders.close()
	d, _, err := folders.open(filepath.Dir(p))
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return nil, fmt.Errorf("%s: %w", p, errFoundElsewhere)
	} else if err != nil {
		return nil, &fs.PathError{Op: "open", Path: filepath.Dir(p), Err: err}
	}
	st, err := fstatx(d)
	if err != nil || statxKey(st) != want {
		d.Close()
		return nil, fmt.Errorf("%s: %w", p, errFoundElsewhere)
	}
	return d, nil
}

// errFoundElsewhere is a result whose folder is no longer the one the search found it in.
var errFoundElsewhere = errors.New("its folder is not the one it was found in any more; search again")

// checkResult refuses the result f unless its folder is still the one it was found in and
// it is still the file listed (see unchanged): for a program handed its path (edit).
func (s *searchSource) checkResult(f file) error {
	d, err := s.openFolder(f.Path)
	if err != nil {
		return err
	}
	defer d.Close()
	if f.ID.known() && !stillUnchanged(f.ID, idAt(int(d.Fd()), filepath.Base(f.Path))) {
		return changedSinceListed(f.shownName())
	}
	return unchanged(f)
}

// Leave takes a pane at the top back to the local filesystem.
func (s *searchSource) Leave(dir string) (Source, string, string, bool) {
	if dir != s.top {
		return nil, "", "", false
	}
	return localFS{}, "", "", true // To pane.back
}

// stop cancels the search, if it runs. Safe from any goroutine, any number of times.
func (s *searchSource) stop() {
	if s.cancel != nil {
		s.cancel()
	}
}

// running reports whether the search is still under way.
func (s *searchSource) running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state == findRunning
}

// startCmd is the command that starts the search, in a goroutine of its own that ends
// with ctx, and returns its first batch.
func (s *searchSource) startCmd(ctx context.Context) tea.Cmd {
	return func() tea.Msg {
		go s.produce(ctx)
		return s.next()
	}
}

// produce runs the search, handing results to ch, which it closes when done.
func (s *searchSource) produce(ctx context.Context) {
	defer close(s.ch)
	emit := func(it foundItem) bool {
		if s.counts.found.Load() >= findMaxResults {
			s.mu.Lock()
			s.capped = true
			s.mu.Unlock()
			return false
		}
		select {
		case s.ch <- it:
			s.counts.found.Add(1)
			return true
		case <-ctx.Done():
			return false
		}
	}
	engine, err := runFind(ctx, s.spec, s.match, emit, &s.counts)
	s.mu.Lock()
	s.engine, s.runErr = engine, err
	s.mu.Unlock()
}

// nextCmd is the command that waits for the next batch.
func (s *searchSource) nextCmd() tea.Cmd {
	return func() tea.Msg { return s.next() }
}

// next collects the results that come within findTick, up to findBatchMax, or until the
// search ends.
func (s *searchSource) next() tea.Msg {
	msg := findBatchMsg{src: s}
	timer := time.NewTimer(findTick)
	defer timer.Stop()
collect:
	for len(msg.found) < findBatchMax {
		select {
		case it, ok := <-s.ch:
			if !ok {
				msg.done = true
				break collect
			}
			msg.found = append(msg.found, it)
		case <-timer.C:
			break collect
		}
	}
	msg.progress = s.counts.snapshot()
	return msg
}

// findBatchMsg is a batch of results of the search src, and how far it got; done when it
// has ended.
type findBatchMsg struct {
	src      *searchSource
	found    []foundItem
	progress findProgress
	done     bool
}

// apply adds the batch to its search and reloads the panes shown on its results when the
// last listing is behind (one with a listing on its way waits for the next batch; the last
// batch always reloads). At the end it reports why the search stopped short and what it
// could not read. A search whose results no pane holds, after one did or after its first
// batch, is cancelled; batches are taken until it has ended either way, so its goroutine
// never blocks.
func (msg findBatchMsg) apply(m *model) tea.Cmd {
	s := msg.src
	added := s.add(msg.found)
	s.mu.Lock()
	s.progress = msg.progress
	s.mu.Unlock()
	var cmds []tea.Cmd
	if msg.done {
		cmds = append(cmds, m.reportError(s.finish()))
		m.searches = slices.DeleteFunc(slices.Clone(m.searches), func(x *searchSource) bool { return x == s })
	}
	s.mu.Lock()
	behind := s.listed < len(s.found) // Results the last listing did not have
	s.batches++
	s.mu.Unlock()
	shown, asked := false, false
	for _, p := range m.everyPane() {
		asked = asked || p.pending != 0 && p.pendingSrc == s
		if p.source != s {
			continue
		}
		shown = true
		if m.isShown(p) && (msg.done || (added > 0 || behind) && p.pending == 0) {
			cmds = append(cmds, p.reloadCmd(""))
		}
	}
	if msg.done {
		return tea.Batch(cmds...)
	}
	s.mu.Lock()
	// A search no pane holds, nor asks a listing of, is one no one will see: after the first
	// batch, by which its pane has asked.
	abandoned := !shown && !asked && (s.shown || s.batches > 1)
	s.shown = s.shown || shown
	s.mu.Unlock()
	if abandoned {
		s.stop()
	}
	return tea.Batch(append(cmds, s.nextCmd())...)
}

// finish records how the search ended and returns what to report: why it stopped short,
// unless cancelled, and the entries it could not read.
func (s *searchSource) finish() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := s.runErr
	switch {
	case errors.Is(err, context.Canceled):
		s.state, err = findStopped, nil
	case s.capped:
		s.state = findCapped
		err = errors.Join(err, fmt.Errorf("find: stopped at %d results; search a smaller folder or with a closer pattern", findMaxResults))
	case err != nil:
		s.state = findFailed
	default:
		s.state = findDone
	}
	return errors.Join(err, s.counts.problem())
}

// status is what the footer of a pane on the results says, with n results listed of
// total (before the filter).
func (s *searchSource) status(n, total int) string {
	s.mu.Lock()
	state, pr := s.state, s.progress
	s.mu.Unlock()
	found := plural(n, "result")
	if total > n {
		found = fmt.Sprintf("%d of %s", n, plural(total, "result"))
	}
	switch state {
	case findRunning:
		if pr.dirs > 0 {
			return fmt.Sprintf("searching %s… %s", plural(int(pr.dirs), "folder"), found)
		}
		return "searching… " + found
	case findStopped:
		return found + ", stopped"
	case findCapped:
		return found + ", stopped at the limit"
	case findFailed:
		return found + ", failed"
	}
	return found
}

// openFind opens the find dialog on the active pane's folder.
func (m *model) openFind() tea.Cmd {
	p := m.activePane()
	if err := localOnly("Find", p.source); err != nil {
		return m.reportError(err)
	}
	spec := m.findSpec
	spec.root = p.path
	m.openModal(newFindModal(spec))
	return nil
}

// startFind starts the search by spec and shows its results in the active pane, which
// must still be on the local filesystem.
func (m *model) startFind(spec findSpec) tea.Cmd {
	p := m.activePane()
	if err := localOnly("Find", p.source); err != nil {
		return m.reportError(err)
	}
	fm, err := spec.compile()
	if err != nil {
		return m.reportError(err)
	}
	m.findSpec = spec
	s := newSearch(spec, fm, m.home)
	ctx, cancel := context.WithCancel(context.Background())
	s.cancel = cancel
	m.searches = append(slices.Clip(m.searches), s)
	return tea.Batch(p.loadDirectoryCmd(s, s.top, ""), s.startCmd(ctx))
}

// stopSearches cancels every search under way, when Twin quits.
func (m *model) stopSearches() {
	for _, s := range m.searches {
		s.stop()
	}
}

// refreshSearches reads again the panes shown on search results, after a job that may have
// changed the files they list.
func (m *model) refreshSearches() tea.Cmd {
	var cmds []tea.Cmd
	for _, p := range m.panes() {
		if isSearch(p.source) {
			cmds = append(cmds, p.refreshCmd(""))
		}
	}
	return tea.Batch(cmds...)
}

// trashFoundJob is the one trash job for files, results of a search below root, from any
// number of folders: each folder's files are trashed as from a local pane on that folder
// (trashFiles, on the local filesystem), and the job reports them as one batch, so one
// undo entry puts them all back and one question offers to delete for good the files the
// trash could not take. Besides the files, the overlap rule counts the trash directories of
// every folder (see trashJob).
func trashFoundJob(root string, files []file) jobSpec {
	files = outermost(files)
	var dirs []string
	byDir := make(map[string][]file)
	paths := make([]string, 0, len(files))
	for _, f := range files {
		dir := filepath.Dir(f.Path)
		if _, ok := byDir[dir]; !ok {
			dirs = append(dirs, dir)
		}
		byDir[dir] = append(byDir[dir], f)
		paths = append(paths, f.Path)
	}
	return jobSpec{
		kind:     jobTrash,
		title:    fmt.Sprintf("Trash %s found below %s", countItems(files), root),
		dest:     root,
		paths:    paths,
		undoWait: true,
		morePaths: func() []string {
			var places []string
			for _, dir := range dirs {
				more, _ := trashPlaces(dir)
				for _, p := range more {
					if !slices.Contains(places, p) {
						places = append(places, p)
					}
				}
			}
			return places
		},
		work: func(ctx context.Context, prog progress) (result, error) {
			prog.start(0, int64(len(files)))
			msg := trashDoneMsg{source: localFS{}, dir: root, dirID: localID(root, true)}
			var errs, noTrash []error
			done := 0
			for _, dir := range dirs {
				group := byDir[dir]
				res := trashFiles(ctx, localFS{}, group, startedProgress{prog})
				res.err, res.noTrashErr = byPath(res.err, group), byPath(res.noTrashErr, group)
				msg.parts = append(msg.parts, trashPart{dir: dir, dirID: localID(dir, true), trashed: res.trashed})
				msg.trashed = append(msg.trashed, res.trashed...)
				msg.noTrash = append(msg.noTrash, res.noTrash...)
				msg.noTrashWhy = append(msg.noTrashWhy, res.noTrashWhy...)
				errs, noTrash = append(errs, res.err), append(noTrash, res.noTrashErr)
				done += len(group)
				if isCancel(res.err) {
					if rest := len(files) - done; rest > 0 {
						errs = append(errs, cancelLine("trash cancelled: %d more items in other folders not trashed", rest))
					}
					break
				}
			}
			msg.err, msg.noTrashErr = errors.Join(errs...), errors.Join(noTrash...)
			return msg, msg.err // As trashJob: the files with no trash do not fail it
		},
		skipped: func(err error) result { return trashDoneMsg{source: localFS{}, dir: root, err: err} },
	}
}

// startedProgress is a job's progress whose totals are given already: a part of the batch
// does not set them again.
type startedProgress struct{ progress }

func (startedProgress) start(int64, int64) {}

// outermost is files without those inside a folder of files: trashing the folder takes
// them along, and trashing them first would take them out of it.
func outermost(files []file) []file {
	return slices.DeleteFunc(slices.Clone(files), func(f file) bool {
		return slices.ContainsFunc(files, func(d file) bool {
			return d.IsDir && !d.IsSymlink && d.Path != f.Path && strings.HasPrefix(f.Path, d.Path+"/")
		})
	})
}

// byPath is err, the lines of a trash of files of one folder, with each file named by the
// path it is shown by rather than its name alone: "trash sub/x.go: ...". A cancel stays
// one.
func byPath(err error, files []file) error {
	if err == nil {
		return nil
	}
	var lines []error
	for _, line := range errorLines(err) {
		for _, f := range files {
			if rest, ok := strings.CutPrefix(line, "trash "+f.Name+": "); ok && f.Shown != "" {
				line = "trash " + f.Shown + ": " + rest
				break
			}
		}
		if strings.HasPrefix(line, "trash cancelled") {
			lines = append(lines, cancelLine("%s", line))
		} else {
			lines = append(lines, errors.New(line))
		}
	}
	return errors.Join(lines...)
}
