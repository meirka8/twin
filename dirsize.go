package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"golang.org/x/sys/unix"
)

// Directory sizes, as Space shows them in mc and Total Commander: Space selects the entry
// under the cursor and, on a folder, counts how much is in it; Size All Folders counts
// every folder the pane shows. The count is a read-only walk tied to the pane, not a job:
// it writes nothing, so there is nothing to undo or to leave half done, and it ends when
// the pane goes to another directory, or Twin quits.
//
// A pane walks one folder at a time; the others wait in its queue. A walk runs in slices
// of dirSizeSlice in a command, each reporting the bytes counted so far by a dirSizeMsg,
// so the size column grows about ten times a second; the next slice runs only when Update
// has applied the last one and the walk is still the pane's. So no goroutine outlives its
// slice, and a cancelled walk (its context, checked between entries) stops within one
// entry: its last message is dropped, and closes its directories.
//
// The walk counts what du --apparent-size -x does, files only: the size of every file
// that is not a folder (a symlink's own size, never its target's), a file with more than
// one hard link once, by device and inode. It goes by descriptor (see fdwalk.go): never
// through a symlink, each folder opened relative to its parent and refused unless it is
// what was looked at, so a folder swapped for a symlink while it is counted cannot take it
// outside the tree; past fdDepth it closes the folders above and reopens them, checked, so
// any depth holds a bounded number of descriptors. It never enters a folder on another
// mount (a drive, a bind mount, which could show the tree again inside itself, a btrfs
// subvolume). What it could not count (an unreadable entry, another mount) makes the size a
// lower bound, shown with "≥"; past maxHardLinks hard links it stops remembering them and
// counts each one, so the size may count one twice: "≤" (both: "~"). Each folder is counted
// on its own: the footer's total of several selected folders counts a file hard-linked
// into two of them twice.
//
// A pane that is hidden or closed (a tab put away) must stop its walk first, with
// p.sizing.stop(): the walk's slices would otherwise go on for a pane no one sees. A slice
// for a pane the model no longer has is dropped and closes its walk.

// sizeState is how far the count of a folder got.
type sizeState int8

const (
	sizeQueued   sizeState = iota // Waiting for the pane's walk to come to it
	sizeCounting                  // Being walked: bytes is the count so far
	sizeDone                      // Counted
	sizeFailed                    // The folder itself could not be read; the error was reported
)

// dirSize is the size of a folder of the pane, as far as it was counted.
type dirSize struct {
	id    fileID    // The folder as listed when its count was asked for
	mod   time.Time // Its modification time then: a listing with another drops the size
	bytes int64
	state sizeState
	// partial: something under it was not counted (unreadable, another filesystem, too
	// deep), so the size is at least bytes. over: there were more hard links than the walk
	// remembers, so one may be counted twice.
	partial, over bool
}

// mark is what a size shows in front of it: "≥" for a lower bound, "≤" for a count that
// may have counted a hard link twice, "~" for both, "" for an exact size.
func sizeMark(partial, over bool) string {
	switch {
	case partial && over:
		return "~"
	case partial:
		return "≥"
	case over:
		return "≤"
	}
	return ""
}

// dirSizing is a pane's folder sizes and its walk. The maps and the queue are replaced,
// never changed in place, since an older model may share them.
type dirSizing struct {
	sizes   map[string]dirSize // By path, for the entries of the listing shown
	queue   []string           // Paths waiting to be counted, in order
	current string             // Path being walked; "" when none is
	seq     int                // Number of the current walk; a message of another is stale
	cancel  context.CancelFunc // Ends the current walk
}

// stop cancels the walk under way, if any, and empties the queue; the sizes stay.
func (s *dirSizing) stop() {
	if s.cancel != nil {
		s.cancel()
	}
	s.cancel, s.current, s.queue = nil, "", nil
	s.seq++ // A slice still under way reports to no one
	s.sizes = maps.Clone(s.sizes)
	maps.DeleteFunc(s.sizes, func(_ string, ds dirSize) bool {
		return ds.state == sizeQueued || ds.state == sizeCounting // Never finished: as if never asked for
	})
}

// set records ds as the size of path.
func (s *dirSizing) set(path string, ds dirSize) {
	sizes := maps.Clone(s.sizes)
	if sizes == nil {
		sizes = make(map[string]dirSize)
	}
	sizes[path] = ds
	s.sizes = sizes
}

// dropSizes forgets every size of the pane and stops its walk: the pane is on another
// directory, or its own was replaced.
func (p *pane) dropSizes() {
	p.sizing.stop()
	p.sizing.sizes = nil
}

// keepSizes keeps, after a reload of the pane's own directory, the sizes of the folders that
// are still the same folder with the same modification time, and drops the others, with
// their place in the queue or their walk; sizeNext then starts the next walk. A change
// deeper in a folder does not show in its time, so its size can be out of date: Space on it
// again counts it again.
func (p *pane) keepSizes() {
	s := &p.sizing
	if len(s.sizes) == 0 {
		return
	}
	listed := make(map[string]file, len(p.all))
	for _, f := range p.all {
		listed[f.Path] = f
	}
	kept := make(map[string]dirSize, len(s.sizes))
	for path, ds := range s.sizes {
		if f, ok := listed[path]; ok && f.IsDir && !f.IsSymlink && ds.id.stillIs(f.ID) && f.ModTime.Equal(ds.mod) {
			kept[path] = ds
		}
	}
	s.sizes = kept
	s.queue = slices.DeleteFunc(slices.Clone(s.queue), func(path string) bool { _, ok := kept[path]; return !ok })
	if _, ok := kept[s.current]; s.current != "" && !ok {
		s.cancel()
		s.cancel, s.current = nil, ""
		s.seq++
	}
}

// sizeDirs queues the folders files of the pane to be counted, after those waiting, and
// starts the walk if none is under way. again counts a folder already counted again, and
// one waiting or being walked from the start, before the others; without again, those
// keep their place. Symlinks are not counted, and only local folders are.
func (p *pane) sizeDirs(files []file, again bool) (queued int, cmd tea.Cmd) {
	if !isLocal(p.source) {
		return 0, nil
	}
	s := &p.sizing
	for _, f := range files {
		if !f.IsDir || f.IsSymlink || f.IsParent {
			continue
		}
		ds, ok := s.sizes[f.Path]
		pending := ok && (ds.state == sizeQueued || ds.state == sizeCounting)
		switch {
		case pending && again:
			// Counted again from the start, first: a walk stuck on a hung NFS or FUSE call
			// is given up and started over. The old walk's slice stays in its syscall, with
			// its goroutine and its open folders, until the call returns; its message is then
			// stale and closes them.
			if s.current == f.Path {
				s.cancel()
				s.cancel, s.current = nil, ""
				s.seq++
			}
			s.set(f.Path, dirSize{id: f.ID, mod: f.ModTime, state: sizeQueued})
			s.queue = append([]string{f.Path}, slices.DeleteFunc(slices.Clone(s.queue), func(q string) bool { return q == f.Path })...)
			queued++
			continue
		case pending, ok && ds.state == sizeDone && !again:
			continue
		}
		s.set(f.Path, dirSize{id: f.ID, mod: f.ModTime, state: sizeQueued})
		s.queue = append(slices.Clip(s.queue), f.Path)
		queued++
	}
	return queued, p.sizeNext()
}

// sizeNext starts the walk of the first folder in the queue, if no walk is under way.
func (p *pane) sizeNext() tea.Cmd {
	s := &p.sizing
	if s.current != "" || len(s.queue) == 0 {
		return nil
	}
	path := s.queue[0]
	s.queue = s.queue[1:]
	ds := s.sizes[path]
	ds.state = sizeCounting
	s.set(path, ds)
	ctx, cancel := context.WithCancel(context.Background())
	s.seq++
	s.current, s.cancel = path, cancel
	msg := dirSizeMsg{paneID: p.id, seq: s.seq, path: path, ctx: ctx, slice: dirSizeSlice}
	return func() tea.Msg {
		msg.walk, msg.err = openSizeWalk(path, ds.id)
		if msg.err == nil {
			msg.done = msg.walk.step(ctx, msg.slice)
		}
		return msg
	}
}

// dirSizeMsg is a slice of the walk number seq of the pane with paneID, of the folder path:
// what it counted so far, or why it could not start (err).
type dirSizeMsg struct {
	paneID, seq int
	path        string
	walk        *sizeWalk // Owned by the message until apply closes it or runs it on
	done        bool
	err         error
	ctx         context.Context // The walk's, for its next slice
	slice       time.Duration   // How long a slice runs; see dirSizeSlice
}

func (msg dirSizeMsg) apply(m *model) tea.Cmd {
	for _, p := range m.panes() {
		if p.id == msg.paneID {
			return p.applySize(m, msg)
		}
	}
	msg.walk.close()
	return nil
}

// applySize records a slice of the pane's walk, and runs the next slice, or, at its end,
// the walk of the next folder in the queue. A slice of a walk the pane no longer has
// (cancelled, or another directory) only closes the walk.
func (p *pane) applySize(m *model, msg dirSizeMsg) tea.Cmd {
	s := &p.sizing
	if msg.seq != s.seq || msg.path != s.current {
		msg.walk.close()
		return nil
	}
	ds := s.sizes[msg.path]
	if msg.err != nil {
		ds.state = sizeFailed
		s.set(msg.path, ds)
		s.cancel()
		s.cancel, s.current = nil, ""
		return tea.Batch(m.reportError(fmt.Errorf("size of %s: %w", msg.path, msg.err)), p.sizeNext())
	}
	w := msg.walk
	ds.bytes, ds.partial, ds.over = w.bytes, w.partial, w.over
	if !msg.done {
		ds.state = sizeCounting
		s.set(msg.path, ds)
		next := msg
		return func() tea.Msg {
			next.done = w.step(next.ctx, next.slice)
			return next
		}
	}
	w.close()
	ds.state = sizeDone
	s.set(msg.path, ds)
	s.cancel()
	s.cancel, s.current = nil, ""
	var report tea.Cmd
	if w.unreadable > 0 {
		what := "1 entry"
		if w.unreadable > 1 {
			what = fmt.Sprintf("%d entries", w.unreadable)
		}
		report = m.reportError(fmt.Errorf("size of %s counts only what could be read: %s not counted, the first: %w", msg.path, what, w.firstErr))
	}
	return tea.Batch(report, p.sizeNext())
}

// dirSizeSlice is how long a slice of a walk runs before it reports: the size column grows
// at most about ten times a second. Tests set it to 0, for a slice of one entry.
var dirSizeSlice = 100 * time.Millisecond

// maxHardLinks is the most files with several hard links a walk remembers, to count each
// once: about 16 MB. Past it, every link is counted (dirSize.over). Tests lower it.
var maxHardLinks = 1 << 18

// sizeWalk is the count of a folder under way: the folders open on the way down (see
// fdwalk.go), each with the names it has left to look at. Only one goroutine has it at a
// time: the command of a slice, then Update, which closes it or hands it to the next
// slice.
type sizeWalk struct {
	stack      []*sizeDir
	mount      mountKey // The mount of the folder counted: no folder on another is entered
	bytes      int64
	links      map[fileKey]struct{} // Files with several hard links counted already
	partial    bool                 // Something was not counted; see dirSize
	over       bool                 // links is full; see dirSize
	unreadable int                  // Entries that could not be read
	firstErr   error                // Why the first of them could not
}

// sizeDir is a folder of a walk: its handle, which a walk past fdDepth closes while it is
// below it (see descend), the names it has left, and back, which opens the folders above
// it again once it is done.
type sizeDir struct {
	h     *dirHandle
	names []string
	back  func() error // nil for the top
}

// openSizeWalk opens the folder path to be counted, symlinks on the way followed but not
// one at path itself, and only if it is still the folder listed as id (when known), and
// reads its names.
func openSizeWalk(path string, id fileID) (*sizeWalk, error) {
	h, st, err := openExact(path, nil)
	if errors.Is(err, errSwapped) {
		return nil, errors.New("it is not a folder any more")
	} else if err != nil {
		return nil, err
	}
	if id.known() && !id.stillIs(statxID(st)) {
		h.close()
		return nil, errors.New("it is another folder since it was listed")
	}
	mount, err := mountOf(h.fd(), "")
	if err != nil {
		h.close()
		return nil, &os.PathError{Op: "statx", Path: path, Err: err}
	}
	names, err := h.readNames()
	if err != nil {
		h.close()
		return nil, &os.PathError{Op: "readdirent", Path: path, Err: err}
	}
	w := &sizeWalk{mount: mount, links: make(map[fileKey]struct{})}
	w.stack = []*sizeDir{{h: h, names: names}}
	return w, nil
}

// close closes the folders the walk has open. A nil walk has none.
func (w *sizeWalk) close() {
	if w == nil {
		return
	}
	for _, d := range w.stack {
		d.h.close()
	}
	w.stack = nil
}

// step counts until the walk is done (true), ctx is cancelled or slice has passed,
// whichever is first; it takes at least one step (an entry, or leaving a folder). A slice
// of 0 takes exactly one, for the tests.
func (w *sizeWalk) step(ctx context.Context, slice time.Duration) (done bool) {
	until := time.Now().Add(slice)
	for n := 0; len(w.stack) > 0; n++ {
		if n > 0 && (slice == 0 || n%32 == 0 && (ctx.Err() != nil || time.Now().After(until))) {
			return false
		}
		top := w.stack[len(w.stack)-1]
		if len(top.names) == 0 || top.h.f == nil { // Done, or could not be opened again
			if top.h.f == nil && len(top.names) > 0 {
				w.fail(top.h.suspendedErr()) // Its other entries are not counted
			}
			top.h.close()
			w.stack = w.stack[:len(w.stack)-1]
			if top.back != nil {
				_ = top.back() // On failure the folder above keeps the reason and is left next
			}
			continue
		}
		name := top.names[len(top.names)-1]
		top.names = top.names[:len(top.names)-1]
		w.visit(top, name)
	}
	return true
}

// fail records an entry that could not be counted.
func (w *sizeWalk) fail(err error) {
	w.partial = true
	w.unreadable++
	if w.firstErr == nil {
		w.firstErr = err
	}
}

// visit counts the entry name of the folder dir, or opens it to be walked if it is a
// folder. A symlink counts as itself; one gone since its folder was read is no longer
// there to count.
func (w *sizeWalk) visit(dir *sizeDir, name string) {
	st, err := statxAt(dir.h.fd(), name)
	switch {
	case errors.Is(err, unix.ENOENT):
		return
	case err != nil:
		w.fail(&os.PathError{Op: "statx", Path: dir.h.join(name), Err: err})
		return
	}
	if statxMode(st.Mode).IsDir() {
		w.enter(dir, name, st)
		return
	}
	if st.Nlink > 1 {
		key := statxKey(st)
		if _, seen := w.links[key]; seen {
			return
		}
		if len(w.links) < maxHardLinks {
			w.links[key] = struct{}{}
		} else {
			w.over = true
		}
	}
	w.bytes = saturatingAdd(w.bytes, int64(min(st.Size, math.MaxInt64)))
}

// enter opens the folder name of dir, which was found as st, to walk it next: relative to
// dir, never through a symlink, only if it is still the folder found (openChild), only if
// it is on the walk's mount and device, and only if it is not already on the way down. A folder on another mount (a drive mounted there, a bind
// mount, which could show the tree again inside itself) is not counted; files are not
// checked, as overlayfs and bind-mounted files report another device for the same mount.
func (w *sizeWalk) enter(dir *sizeDir, name string, st *unix.Statx_t) {
	child, _, err := dir.h.openChild(name, st)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return
	case errors.Is(err, errSwapped):
		w.fail(&os.PathError{Op: "open", Path: dir.h.join(name), Err: err})
		return
	case err != nil:
		w.fail(err)
		return
	}
	mount, err := mountOf(child.fd(), "")
	if err != nil {
		child.close()
		w.fail(&os.PathError{Op: "statx", Path: child.path(), Err: err})
		return
	}
	if otherMount("", w.mount, mount) != nil || mount.dev != w.mount.dev {
		child.close()
		w.partial = true // Not ours to count: another mount, or a btrfs subvolume (another st_dev)
		return
	}
	// A folder already on the way down: a bind mount of the tree inside itself, which a
	// kernel before 5.8 (no mount ID) cannot tell from the filesystem it shows. Counted once.
	for _, d := range w.stack {
		if d.h.node.key == child.node.key {
			child.close()
			w.partial = true
			return
		}
	}
	names, err := child.readNames()
	if err != nil {
		child.close()
		w.fail(&os.PathError{Op: "readdirent", Path: child.path(), Err: err})
		return
	}
	// Deep in the tree, the folder above is closed while this one is walked.
	back := descend(len(w.stack)+1, dir.h)
	w.stack = append(w.stack, &sizeDir{h: child, names: names, back: back})
}

// saturatingAdd is a+b for sizes, stopping at the largest int64.
func saturatingAdd(a, b int64) int64 {
	if b > 0 && a > math.MaxInt64-b {
		return math.MaxInt64
	}
	return a + max(b, 0)
}

// The run functions of the actions.

// selectSize is Space: it selects or deselects the entry under the cursor and moves down,
// as Insert does, and counts the size of a folder it selects, again if it was counted
// before. A folder it deselects keeps its size, and its walk under way goes on. Only local
// folders are counted; a symlink to one is only selected.
func (m *model) selectSize() tea.Cmd {
	p := m.activePane()
	f, _ := p.cursorFile()
	p.toggleSelection()
	if _, on := p.selected[f.Path]; !on || f.IsParent {
		return nil
	}
	_, cmd := p.sizeDirs([]file{f}, true)
	return cmd
}

// sizeAll counts the size of every folder the active pane shows that has none yet.
func (m *model) sizeAll() tea.Cmd {
	p := m.activePane()
	if !isLocal(p.source) {
		return m.reportError(fmt.Errorf("%s works on the local filesystem only", "Size All Folders"))
	}
	n, cmd := p.sizeDirs(p.files, false)
	if n == 0 {
		return tea.Batch(cmd, m.notify("No folders to count"))
	}
	return tea.Batch(cmd, m.notify("Counting "+plural(n, "folder")))
}

// stopSizing stops the walks of both panes, when Twin quits.
func (m *model) stopSizing() {
	for _, p := range m.panes() {
		p.sizing.stop()
	}
}

// dirSizeCell is the size column of a folder: its size when counted, in the colours of a
// file's; the count so far, dimmed, while it is walked; "…" while it waits, "?" when it
// could not be counted, "-" when it was not asked for. A size with a mark (see sizeMark)
// is written in three cells, after the mark. ascii writes "..", ">" and "<" for "…", "≥"
// and "≤".
func dirSizeCell(ds dirSize, ok, ascii bool, st *styles) (string, lipgloss.Style) {
	switch {
	case !ok:
		return "-", st.dim
	case ds.state == sizeQueued && ascii:
		return "..", st.dim
	case ds.state == sizeQueued:
		return "…", st.dim
	case ds.state == sizeFailed:
		return "?", st.dim
	}
	mark := sizeMark(ds.partial, ds.over)
	if ascii {
		mark = strings.NewReplacer("≥", ">", "≤", "<").Replace(mark)
	}
	text, scale := formatSize(ds.bytes)
	if mark != "" {
		text, scale = formatSize3(ds.bytes)
	}
	if ds.state == sizeCounting {
		return mark + text, st.dim
	}
	return mark + text, st.sizes[scale]
}

// formatSize3 writes a size in at most three cells, for a size with a mark in front: "512",
// "12K", ".5G" (half a gigabyte). It returns the step of the size heat scale too.
func formatSize3(n int64) (string, int) {
	if n < 1000 {
		return fmt.Sprint(max(n, 0)), 0
	}
	const units = "KMGTPE"
	v := float64(n)
	for i := range len(units) {
		v /= 1024
		switch {
		case v < 99.5:
			return fmt.Sprintf("%.0f%c", v, units[i]), min(i+1, sizeScales-1)
		case i+1 < len(units):
			tenths := math.Round(v / 1024 * 10)
			if tenths < 10 {
				return fmt.Sprintf(".%.0f%c", tenths, units[i+1]), min(i+2, sizeScales-1)
			}
		}
	}
	return "big", sizeScales - 1
}
