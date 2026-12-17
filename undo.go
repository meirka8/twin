package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// Undo: Ctrl+Z puts back the last move, rename, trash, new folder or links made, after
// asking. Permissions and owner (attrs.go) are not undone.
//
// The stack. An operation that can be undone pushes an entry once it is over: a move or a
// trash when its job's result comes in, with exactly the items that went through (see
// transferBatch and trashFiles), a new folder when it is made. The stack keeps the last
// maxUndo entries. A copy pushes nothing: it only creates files, and undoing it would mean
// deleting the copies, which is not offered. A permanent delete pushes nothing, as there
// is nothing to put back. An undo pushes nothing either: there is no redo. An entry is
// data (what was moved, trashed or made, and how to say it), and its job is made from it
// when it is undone. A rename pushes an undoRename entry, saying "rename new back to old",
// with the same checks as a move back, one rename in its folder (see rename.go). Links
// push an undoLink entry, which removes each link while it is still the one made (see
// links.go).
//
// Undoing. Undo asks first ("Undo: move 3 items back to /x? (y/n)", with what it cannot
// put back), then runs the inverse as a job, which takes the entry off the stack. Every
// inverse checks each item again right before it acts on it: what is at the place the
// operation left it must still be what the operation put there (its identity: device,
// inode and birth time, and its change time where the filesystem keeps no birth time), the
// folder it goes back to must be the one it came from (not another folder, nor a link,
// put at its path since), and nothing at the place it goes back to is ever replaced
// (RENAME_NOREPLACE). A new folder is removed only while it is the folder made (device,
// inode and birth time) and empty (rmdir). An item that fails a check stays where it is
// and is a line of the error; the others are undone. A move back across filesystems is a
// move job like any other, with every guarantee of copy.go: a copy, a flush, and the
// source removed only if it is unchanged.
//
// What a partial undo leaves: each item is either back or where the operation left it,
// never half of each (one rename per item, or for a move across filesystems what copy.go
// leaves: the item whole at one place, and at most a complete copy at the other, which
// the error names). The entry is used up either way.
//
// Waiting. While a job that will push an entry (a move or a trash) or that undoes one is
// not over, Undo refuses and says so: the entry that job will push is not there yet, and
// Undo would put back the operation before it instead.

// maxUndo is how many operations the undo stack keeps, the latest.
const maxUndo = 50

// undoKind is what an undo entry puts back.
type undoKind int

const (
	undoMove   undoKind = iota // moved: each item goes back from dst to src
	undoTrash                  // trashed: each item is restored from the trash
	undoMkdir                  // folder: removed while it is folderID and empty
	undoRename                 // renamed: the item is renamed back by renameLocal, the items of a multi-rename by renameBatch
	undoLink                   // links made: each removed while it is the link made (links.go)
)

// undoEntry is an operation on the undo stack: what it did, as data its job is made from.
type undoEntry struct {
	id   int // Given by push; tells the entry from a newer one that looks alike
	kind undoKind
	// what is what undoing it does, for the question "Undo: what?" and the job's title:
	// "move 3 items back to /x". caveat follows it in the question, saying what cannot be
	// put back: "; the 2 items it overwrote cannot be brought back".
	what, caveat string

	moved    []placedItem  // undoMove; undoRename, one item or a multi-rename's
	trashed  []trashedItem // undoTrash
	folder   string        // undoMkdir; undoLink, the folder of the links
	folderID fileID        // undoMkdir; undoLink
	// folderLink: folder was a symlink to the folder of the links (undoLink; see openOrigin).
	folderLink bool
	links      []createdLink // undoLink
}

// job is the job that undoes e; a move back copies across filesystems with opts.
func (e undoEntry) job(opts copyOptions) jobSpec {
	switch e.kind {
	case undoTrash:
		return restoreJob(e.trashed, e.what)
	case undoMkdir:
		return removeFolderJob(e.folder, e.folderID, e.what)
	case undoRename:
		if len(e.moved) > 1 {
			return multiRenameBackJob(e.moved, e.what)
		}
		return renameBackJob(e.moved[0], e.what)
	case undoLink:
		return removeLinksJob(e.folder, e.folderID, e.folderLink, e.links, e.what)
	default:
		return moveBackJob(e.moved, e.what, opts)
	}
}

// undoWait is a job whose result Undo waits for: see the top of this file.
type undoWait struct {
	id    int
	title string
}

// undoStack is the operations Undo can put back, oldest first, and the jobs it waits for.
// Its slices are replaced, never changed in place, since copies of the model share them.
type undoStack struct {
	entries []undoEntry
	nextID  int
	waits   []undoWait
}

// push puts e on top, dropping the oldest entry beyond maxUndo.
func (s *undoStack) push(e undoEntry) {
	s.nextID++
	e.id = s.nextID
	entries := append(slices.Clip(s.entries), e)
	if len(entries) > maxUndo {
		entries = entries[len(entries)-maxUndo:]
	}
	s.entries = entries
}

// last returns the entry on top.
func (s *undoStack) last() (undoEntry, bool) {
	if len(s.entries) == 0 {
		return undoEntry{}, false
	}
	return s.entries[len(s.entries)-1], true
}

// pop takes the entry id off the top; false if it is not the one on top any more.
func (s *undoStack) pop(id int) bool {
	if e, ok := s.last(); !ok || e.id != id {
		return false
	}
	s.entries = slices.Clone(s.entries[:len(s.entries)-1])
	return true
}

// wait makes Undo wait for the job id until done(id).
func (s *undoStack) wait(id int, title string) {
	s.waits = append(slices.Clip(s.waits), undoWait{id: id, title: title})
}

// done ends the wait for the job id, if Undo waits for it.
func (s *undoStack) done(id int) {
	s.waits = slices.DeleteFunc(slices.Clone(s.waits), func(w undoWait) bool { return w.id == id })
}

// busy names a job Undo waits for, or "" if none.
func (s *undoStack) busy() string {
	if len(s.waits) == 0 {
		return ""
	}
	return s.waits[0].title
}

// undoLast asks whether to undo the operation on top of the stack, then runs its inverse
// as a job. It says "Nothing to undo" on an empty stack, and refuses while a job it waits
// for is not over; on yes, also if a job it waits for started meanwhile or a newer
// operation came on top.
func (m *model) undoLast() tea.Cmd {
	if busy := m.undo.busy(); busy != "" {
		return m.notify(undoWaitsFor(busy))
	}
	e, ok := m.undo.last()
	if !ok {
		return m.notify("Nothing to undo")
	}
	m.openModal(newConfirmModal("Undo: "+e.what+e.caveat+"?", func(m *model) tea.Cmd {
		if busy := m.undo.busy(); busy != "" {
			return m.notify(undoWaitsFor(busy))
		}
		if !m.undo.pop(e.id) {
			return m.notify("Not undone: something newer was done meanwhile; " + keyLabel(m.keyOf("undo")) + " offers it")
		}
		return m.startJob(e.job(m.cfg.Copy.options().noFollow()))
	}))
	return nil
}

// undoWaitsFor is the notice of an Undo that waits for the job titled title.
func undoWaitsFor(title string) string {
	return fmt.Sprintf("Undo waits until this is over: %s", title)
}

// undoDoneMsg is the result of an undo job.
type undoDoneMsg struct {
	done, total int    // Items undone, of the entry's
	name        string // The item's name when the entry had one item
	verb        string // What happened to an item undone: "moved back"
	err         error  // One line per item not undone, or the cancel
	notice      string // Said though nothing failed (see batchResult)
	// renamed are the entries a rename's undo renamed back, path → old path, in the local
	// folder renamedDir (renamedDirID): the panes follow them as they follow a rename (see
	// followRenames).
	renamed      map[string]string
	renamedDir   string
	renamedDirID fileID
}

// apply reports the items not undone, says how many were, and reloads both panes.
func (msg undoDoneMsg) apply(m *model) tea.Cmd {
	cmds := []tea.Cmd{m.reportError(msg.err)}
	var text string
	switch {
	case msg.done == 0:
	case msg.done == msg.total && msg.total == 1 && msg.name != "":
		text = fmt.Sprintf("Undone: %s %s", msg.name, msg.verb)
	case msg.done == msg.total:
		text = fmt.Sprintf("Undone: %d items %s", msg.done, msg.verb)
	default:
		text = fmt.Sprintf("Undone in part: %d of %d items %s", msg.done, msg.total, msg.verb)
	}
	if text != "" && msg.notice != "" {
		text += ". " + msg.notice
	} else if msg.notice != "" {
		text = msg.notice
	}
	if text != "" {
		cmds = append(cmds, m.notify(text))
	}
	if len(msg.renamed) > 0 { // Renames are on the local filesystem only
		return tea.Batch(append(cmds, m.followRenames(-1, localFS{}, msg.renamedDir, msg.renamedDirID, msg.renamed)...)...)
	}
	return tea.Batch(append(cmds, m.leftPane.refreshCmd(""), m.rightPane.refreshCmd(""))...)
}

// itemsOf says "3 items", or names the one item.
func itemsOf(paths []string) string {
	if len(paths) == 1 {
		return filepath.Base(paths[0])
	}
	return countOf(len(paths), "item")
}

// countOf says "1 item", "3 items".
func countOf(n int, what string) string {
	if n == 1 {
		return "1 " + what
	}
	return fmt.Sprintf("%d %ss", n, what)
}

// commonDir is the directory every path is in, or "" if they are not all in one.
func commonDir(paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	dir := filepath.Dir(paths[0])
	for _, p := range paths[1:] {
		if filepath.Dir(p) != dir {
			return ""
		}
	}
	return dir
}

// backTo says where items go back to: " to /x", or nothing when they go to several places.
func backTo(paths []string) string {
	if dir := commonDir(paths); dir != "" {
		return " to " + dir
	}
	return ""
}

// Moves.

// moveUndo is the entry of a move whose items placed went through, and which merged
// merged directories into existing ones.
func moveUndo(placed []placedItem, merged int) undoEntry {
	srcs := make([]string, len(placed))
	replaced := 0
	for i, it := range placed {
		srcs[i] = it.src
		if it.replaced {
			replaced++
		}
	}
	e := undoEntry{kind: undoMove, moved: slices.Clone(placed), what: fmt.Sprintf("move %s back%s", itemsOf(srcs), backTo(srcs))}
	if replaced > 0 {
		e.caveat = fmt.Sprintf("; the %s it overwrote cannot be brought back", countOf(replaced, "item"))
	}
	if merged > 0 {
		e.caveat += fmt.Sprintf(" (%s cannot be undone)", countOf(merged, "merged folder"))
	}
	return e
}

// moveBackJob is the job that moves the items of a move back where they were, with the
// [copy] settings opts (never following symlinks: see copyOptions.noFollow).
func moveBackJob(items []placedItem, what string, opts copyOptions) jobSpec {
	srcs := make([]string, len(items))
	paths := make([]string, 0, 2*len(items))
	for i, it := range items {
		srcs[i] = it.src
		paths = append(paths, it.src, it.dst)
	}
	name := ""
	if len(items) == 1 {
		name = filepath.Base(items[0].src)
	}
	return jobSpec{
		kind:     jobMove,
		title:    "Undo: " + what,
		dest:     commonDir(srcs),
		paths:    paths,
		undoWait: true,
		work: func(ctx context.Context, prog progress) (result, error) {
			done, notice, err := moveBack(ctx, items, opts, prog)
			return undoDoneMsg{done: done, total: len(items), name: name, verb: "moved back", notice: notice, err: err}, err
		},
		skipped: func(err error) result {
			return undoDoneMsg{total: len(items), name: name, verb: "moved back", err: err}
		},
	}
}

// groupProgress is the progress of one of several batches of a job, which gave the totals
// of all of them already: a batch's own start is not passed on.
type groupProgress struct{ progress }

func (groupProgress) start(int64, int64) {}

// moveBack moves each item from where the move left it back to where it was, under its
// old name, as a move batch per folder: only while what is there is still what the move
// left (placedFile), only into the folder it came from (openOrigin), and never replacing
// anything at the old place. Across filesystems it copies with opts. It returns how many
// went back, the batches' notices, and one error line per item that did not.
func moveBack(ctx context.Context, items []placedItem, opts copyOptions, prog progress) (int, string, error) {
	type group struct {
		dir   string
		dirID fileID
		link  bool
		items []transferItem
	}
	var groups []*group
	var errs []error
	var total treeCount
	for _, it := range items {
		name := filepath.Base(it.src)
		f, err := placedFile(it)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		ti := cleanItem(f) // Only created at the old place, never replacing anything
		if f.Name != name {
			ti = renamedItem(f, name)
		}
		dir := filepath.Dir(it.src)
		i := slices.IndexFunc(groups, func(g *group) bool { return g.dir == dir })
		if i < 0 {
			groups = append(groups, &group{dir: dir, dirID: it.srcDir, link: it.srcDirLink})
			i = len(groups) - 1
		}
		groups[i].items = append(groups[i].items, ti)
		n := treeSize(ctx, f.Path)
		total.bytes += n.bytes
		total.files += n.files
	}
	prog.start(total.bytes*opts.byteFactor(), total.files) // Once, for every batch, counted as they count
	left := func(from int) int {
		n := 0
		for _, g := range groups[from:] {
			n += len(g.items)
		}
		return n
	}
	done := 0
	var notices []string
	for i, g := range groups {
		if ctx.Err() != nil {
			errs = append(errs, cancelLine("undo cancelled: %s not moved back", countOf(left(i), "item")))
			break
		}
		origin, err := openOrigin(g.dir, g.dirID, g.link)
		if err != nil {
			for _, ti := range g.items {
				errs = append(errs, fmt.Errorf("%s: not moved back: %w", ti.dstName(), err))
			}
			continue
		}
		res, err := transferBatchAt(ctx, g.items, origin, true, opts, groupProgress{prog})
		origin.close()
		done += len(res.placed)
		if res.notice != "" {
			notices = append(notices, res.notice)
		}
		errs = append(errs, err)
		if isCancel(err) { // The batch's own line says so: not again
			if n := left(i + 1); n > 0 {
				errs = append(errs, fmt.Errorf("%s in other folders not moved back", countOf(n, "item")))
			}
			break
		}
	}
	return done, strings.Join(notices, "; "), errors.Join(errs...)
}

// openOrigin opens the folder at dir, only if it is still the one a move took items from,
// whose identity was id, and returns it open, as the top of the walk that puts them back
// (see fdwalk.go): so a folder or a link put at dir between this check and the move back
// is never gone into. A symlink at dir is refused unless dir was one when the items left
// (a pane on a linked folder), and then it must still lead to the same folder. The caller
// closes it.
func openOrigin(dir string, id fileID, wasLink bool) (*dirHandle, error) {
	info, err := os.Lstat(dir)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, fmt.Errorf("its folder %s is gone", dir)
	case err != nil:
		return nil, err
	case info.Mode()&fs.ModeSymlink != 0 && !wasLink:
		target, _ := os.Readlink(dir)
		return nil, fmt.Errorf("its folder %s is now a link to %s", dir, target)
	}
	f, err := openDirNamed(unix.AT_FDCWD, dir, wasLink, dir)
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return nil, fmt.Errorf("its folder %s is not a folder any more", dir)
	} else if err != nil {
		return nil, fmt.Errorf("its folder %s: %w", dir, err)
	}
	d, st, err := handleOf(f, nil, dir, nil)
	if err != nil {
		return nil, fmt.Errorf("its folder %s: %w", dir, err)
	}
	if !id.same(statxID(st)) {
		d.close()
		return nil, fmt.Errorf("%s is a different folder than the one it was moved from", dir)
	}
	return d, nil
}

// placedFile is the entry at it.dst, if it is still what the move left there, as a file of
// a batch: with the identity the move left, so that the batch checks it again right
// before it moves it (see checkTransfer).
func placedFile(it placedItem) (file, error) {
	name := filepath.Base(it.src)
	st, err := statx(it.dst, false)
	if errors.Is(err, fs.ErrNotExist) {
		return file{}, fmt.Errorf("%s: not moved back: it is no longer at %s", name, it.dst)
	} else if err != nil {
		return file{}, fmt.Errorf("%s: not moved back: %w", name, err)
	}
	if !stillUnchanged(it.id, statxID(st)) {
		return file{}, fmt.Errorf("%s: not moved back: %s is no longer what the move left there", name, it.dst)
	}
	mode := statxMode(st.Mode)
	return file{
		Name: filepath.Base(it.dst), Path: it.dst, Size: int64(st.Size), Mode: mode, ModTime: statxMtime(st),
		IsDir: mode.IsDir(), IsSymlink: mode&fs.ModeSymlink != 0, ID: it.id,
	}, nil
}

// Trash.

// trashUndo is the entry of a trash job that put items in the trash.
func trashUndo(trashed []trashedItem) undoEntry {
	origins := make([]string, len(trashed))
	for i, it := range trashed {
		origins[i] = it.originalPath
	}
	what := fmt.Sprintf("restore %s from the trash%s", itemsOf(origins), backTo(origins))
	return undoEntry{kind: undoTrash, trashed: slices.Clone(trashed), what: what}
}

// restoreJob is the job that puts trashed items back where they were, each by untrash: one
// rename that replaces nothing, only while the item in the trash is still the one trashed,
// never across filesystems. Besides the items, the overlap rule counts their trash
// directories, so that it waits for a trash into them or a delete of them.
func restoreJob(items []trashedItem, what string) jobSpec {
	origins := make([]string, len(items))
	paths := make([]string, 0, 2*len(items))
	for i, it := range items {
		origins[i] = it.originalPath
		paths = append(paths, it.originalPath, it.trashDir)
	}
	name := ""
	if len(items) == 1 {
		name = filepath.Base(items[0].originalPath)
	}
	return jobSpec{
		kind:     jobMove,
		title:    "Undo: " + what,
		dest:     commonDir(origins),
		paths:    paths,
		undoWait: true,
		work: func(ctx context.Context, prog progress) (result, error) {
			out := restoreItems(ctx, items, "", "undo", prog) // The trash browser's own
			err := errors.Join(out.err, out.goneErr)
			return undoDoneMsg{done: out.restored, total: len(items), name: name, verb: "restored from the trash", err: err}, err
		},
		skipped: func(err error) result {
			return undoDoneMsg{total: len(items), name: name, verb: "restored from the trash", err: err}
		},
	}
}

// New folders.

// mkdirUndo is the entry of the folder made at path, which was id.
func mkdirUndo(path string, id fileID) undoEntry {
	return undoEntry{kind: undoMkdir, folder: path, folderID: id, what: "remove the new folder " + path}
}

// removeFolderJob is the job that removes the folder made at path, which was id.
func removeFolderJob(path string, id fileID, what string) jobSpec {
	name := filepath.Base(path)
	return jobSpec{
		kind:     jobDelete,
		title:    "Undo: " + what,
		dest:     filepath.Dir(path),
		paths:    []string{path},
		undoWait: true,
		work: func(ctx context.Context, prog progress) (result, error) {
			msg := undoDoneMsg{total: 1, name: name, verb: "removed"}
			if err := prog.wait(ctx); err != nil {
				msg.err = cancelLine("undo cancelled: %s was not removed", path)
				return msg, msg.err
			}
			if msg.err = removeNewFolder(path, id); msg.err == nil {
				msg.done = 1
			}
			return msg, msg.err
		},
		skipped: func(err error) result { return undoDoneMsg{total: 1, name: name, verb: "removed", err: err} },
	}
}

// removeNewFolder removes the folder at path, which Twin made as id, only while it is
// still that folder (device, inode and birth time: its change time moves as entries come
// and go) and empty: rmdir, through its parent opened once, never removes a folder with
// anything in it, and the identity is checked through the same descriptor right before.
// A folder put in its place in the instant between the two would be removed only if
// empty, so nothing in it can be lost.
func removeNewFolder(path string, id fileID) error {
	parent, err := openDir(unix.AT_FDCWD, filepath.Dir(path), true)
	if err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	defer parent.Close()
	fd, name := int(parent.Fd()), filepath.Base(path)
	st, err := statxAt(fd, name)
	if errors.Is(err, unix.ENOENT) {
		return fmt.Errorf("remove %s: it is gone already", path)
	} else if err != nil {
		return fmt.Errorf("remove %s: %w", path, err)
	}
	if !id.same(statxID(st)) {
		return fmt.Errorf("remove %s: it is no longer the folder Twin made; it is kept", path)
	}
	err = ignoringEINTR(func() error { return unix.Unlinkat(fd, name, unix.AT_REMOVEDIR) })
	switch {
	case errors.Is(err, unix.ENOTEMPTY) || errors.Is(err, unix.EEXIST):
		return fmt.Errorf("remove %s: it is not empty any more; it is kept", path)
	case err != nil:
		return fmt.Errorf("remove %s: %w", path, err)
	}
	return nil
}
