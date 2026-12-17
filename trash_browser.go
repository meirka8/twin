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

// The trash browser's operations, on the items at the top of a trash pane (trash_source.go):
//
//   - Restore (Alt+Z) puts items back where they were, as a job, each by untrash: one rename
//     that replaces nothing, so an item whose place is taken stays in the trash and is
//     reported. Items whose folder is gone are offered to go into the other pane's folder
//     instead, after a question.
//   - Delete (Shift+F8) deletes items of the trash for good, after asking, as a job.
//   - Empty Trash (palette) deletes every item listed in the trash for good, after a
//     question that names how many and how much, as the same job.
//
// Deleting from the trash goes through the trash directory's descriptors, opened with the
// checks of trashing (reopenTrash): each item is removed from files/ relative to files/'s
// descriptor by the delete's own walk (deleter.removeAt: never through a symlink, never
// into another mount), and only while it is still the file that was listed; then its
// .trashinfo is removed from info/. So nothing outside files/ and info/ of a trash
// directory is ever removed. What a batch leaves when it fails or is cancelled partway: the
// items before are gone with their records; an item cut short keeps what was not removed
// yet and its record, so it is still listed; the items after are untouched.

// inTrashPane is the condition of Restore: the active pane is on the trash, with targets.
func inTrashPane(m *model) bool {
	return isTrash(m.activePane().source) && hasTargets(m)
}

// alreadyInTrash is what Trash says in a trash pane.
func alreadyInTrash(m *model) string {
	s := "These are in the trash already"
	if k := m.keyOf("restore"); k != "" {
		s += "; " + keyLabel(k) + " restores them"
	}
	if k := m.keyOf("delete_permanently"); k != "" {
		s += ", " + keyLabel(k) + " deletes them for good"
	}
	return s
}

// trashItems are the trash records of files, the targets of action in a trash pane; an
// error unless each is an item at the top of the trash.
func trashItems(action string, files []file) ([]trashEntry, error) {
	items := make([]trashEntry, 0, len(files))
	for _, f := range files {
		if f.Trash == nil {
			return nil, fmt.Errorf("%s: %s is inside a trashed folder; only whole items of the trash can be, so copy it out instead", action, f.Name)
		}
		items = append(items, *f.Trash)
	}
	return items, nil
}

// entryLabel names an item of the trash in messages: the name it had.
func entryLabel(it trashedItem) string {
	if it.originalPath != "" {
		return filepath.Base(it.originalPath)
	}
	return it.name
}

// restoreTargets restores the targets of the trash pane to where they were, as a job. If
// some of their folders are gone, the other pane's folder (local, as it is now) is offered
// instead.
func (m *model) restoreTargets() tea.Cmd {
	p, other := m.activePane(), m.inactivePane()
	if !isTrash(p.source) {
		return m.reportError(errors.New("restore works only in the trash; open it from the favorites"))
	}
	if err := p.checkSelection("Restore"); err != nil {
		return m.reportError(err)
	}
	entries, err := trashItems("Restore", p.targets())
	if err != nil {
		return m.reportError(err)
	}
	items := make([]trashedItem, len(entries))
	for i, e := range entries {
		items[i] = e.trashedItem
	}
	alt := ""
	if isLocal(other.source) {
		alt = other.path
	}
	note := m.leftOutNote("Restore")
	p.deselect(p.targets())
	return tea.Batch(note, m.startJob(trashRestoreJob(items, "", alt)))
}

// trashRestoreJob is the trash browser's job that restores items: to where they were, or if
// into is set, into that folder under the names they had. alt is the folder to offer for
// items whose folder is gone ("" for none). Undo of a trash has its own job (restoreJob in
// undo.go) on the same restoreItems.
func trashRestoreJob(items []trashedItem, into, alt string) jobSpec {
	paths := make([]string, 0, 3*len(items))
	for _, it := range items {
		paths = append(paths, it.filesPath(), it.infoPath())
		if to := restoreTarget(it, into); filepath.IsAbs(to) {
			paths = append(paths, to)
		}
	}
	title := "Restore " + itemsLabel(items)
	if into != "" {
		title += " to " + into
	}
	return jobSpec{
		kind:  jobRestore,
		title: title,
		dest:  into,
		paths: paths,
		work: func(ctx context.Context, prog progress) (result, error) {
			msg := restoreItems(ctx, items, into, "restore", prog)
			msg.alt = alt
			return msg, msg.err
		},
		skipped: func(err error) result { return restoreDoneMsg{err: err, into: into} },
	}
}

// itemsLabel says "3 items", or names the one item.
func itemsLabel(items []trashedItem) string {
	if len(items) == 1 {
		return entryLabel(items[0])
	}
	return fmt.Sprintf("%d items", len(items))
}

// restoreTarget is where it goes back to: its original path, or into the folder into under
// its name, if into is set.
func restoreTarget(it trashedItem, into string) string {
	if into == "" || it.originalPath == "" {
		return it.originalPath
	}
	return filepath.Join(into, filepath.Base(it.originalPath))
}

// restoreItems restores items one by one (see untrash), to where they were or into the
// folder into, reporting to prog, and stops before the next one once ctx is cancelled; the
// cancel's line starts with op ("restore", "undo"). It goes on after a failure. Items whose
// folder is gone are returned apart, to be offered another one. The trash browser's
// Restore and the undo of a trash both run it. What a partial batch leaves: each item is
// restored whole, with its record removed, or still in the trash as it was.
func restoreItems(ctx context.Context, items []trashedItem, into, op string, prog progress) restoreDoneMsg {
	msg := restoreDoneMsg{into: into}
	prog.start(0, int64(len(items)))
	var errs, gone []error
	for i, it := range items {
		if err := prog.wait(ctx); err != nil {
			errs = append(errs, cancelLine("%s cancelled: %d of %d items not restored", op, len(items)-i, len(items)))
			break
		}
		prog.current(entryLabel(it))
		if _, err := os.Lstat(it.filesPath()); errors.Is(err, fs.ErrNotExist) {
			// Restored, deleted for good or emptied since: said so, rather than as a change.
			errs = append(errs, fmt.Errorf("restore %s: it is no longer in the trash", restoreTarget(it, "")))
			continue
		}
		target := it
		target.originalPath = restoreTarget(it, into)
		err := untrash(target)
		switch {
		case errors.Is(err, errOriginGone):
			msg.gone = append(msg.gone, it)
			gone = append(gone, err)
		case err != nil:
			errs = append(errs, err)
		default:
			msg.restored++
			msg.done = append(msg.done, it)
			prog.addFiles(1)
		}
	}
	msg.err, msg.goneErr = errors.Join(errs...), errors.Join(gone...)
	return msg
}

// restoreDoneMsg is the result of a restore job.
type restoreDoneMsg struct {
	restored int
	done     []trashedItem // The items restored, as they were in the trash
	// gone are the items whose folder is gone, and goneErr says so, one line each.
	gone    []trashedItem
	goneErr error
	err     error  // One line per other item not restored, or the cancel
	into    string // The folder the items were restored into, if not their own
	alt     string // The folder to offer for the gone ones, "" for none
}

// apply reloads both panes and reports the errors. Items whose folder is gone are offered
// to go into the other pane's folder instead, in a question that comes up below any dialog
// open by now; unless the job was cancelled, or this was already such a restore, or there is
// no such folder: then they are errors like the others.
func (msg restoreDoneMsg) apply(m *model) tea.Cmd {
	m.undo.forgetTrashed(msg.done) // Out of the trash: no undo of their trash restores them
	cmds := []tea.Cmd{m.leftPane.refreshCmd(""), m.rightPane.refreshCmd("")}
	if len(msg.gone) == 0 || isCancel(msg.err) || msg.into != "" || msg.alt == "" {
		return tea.Batch(append(cmds, m.reportError(errors.Join(msg.err, msg.goneErr)))...)
	}
	cmds = append(cmds, m.reportError(msg.err))
	for _, line := range errorLines(msg.goneErr) {
		m.logNotice(line)
	}
	gone, alt := msg.gone, msg.alt
	question := fmt.Sprintf("The folder of %s is gone. Restore it into %s instead?", entryLabel(gone[0]), alt)
	if len(gone) > 1 {
		question = fmt.Sprintf("The folders of %d items are gone. Restore them into %s instead?", len(gone), alt)
	}
	m.openBelow(newConfirmModal(question, func(m *model) tea.Cmd {
		return m.startJob(trashRestoreJob(gone, alt, ""))
	}))
	return tea.Batch(cmds...)
}

// deleteFromTrash deletes the targets of the trash pane for good, as a job, after asking.
func (m *model) deleteFromTrash() tea.Cmd {
	p := m.activePane()
	if err := p.checkSelection("Delete"); err != nil {
		return m.reportError(err)
	}
	files := p.targets()
	entries, err := trashItems("Delete", files)
	if err != nil {
		return m.reportError(err)
	}
	prompt := strings.TrimSuffix(deletePrompt(files), "?") + " from the trash for good?"
	m.openModal(newConfirmModal(prompt, func(m *model) tea.Cmd {
		note := m.leftOutNote("Delete")
		m.activePane().deselect(files)
		return tea.Batch(note, m.startJob(trashDeleteJob("Delete "+countItems(files)+" from the trash", entries, nil)))
	}))
	return nil
}

// trashDeleteJob is the job titled title that deletes entries of the trash for good (see
// removeTrashEntries). For the overlap rule it counts dirs, if given, else each entry's
// file and record.
func trashDeleteJob(title string, entries []trashEntry, dirs []string) jobSpec {
	paths := dirs
	if paths == nil {
		for _, e := range entries {
			paths = append(paths, e.filesPath(), e.infoPath())
		}
	}
	return jobSpec{
		kind:  jobDelete,
		title: title,
		dest:  trashRoot,
		paths: paths,
		work: func(ctx context.Context, prog progress) (result, error) {
			deleted, err := removeTrashEntries(ctx, entries, prog)
			return trashDeletedMsg{deleted: deleted, err: err}, err
		},
		skipped: func(err error) result { return trashDeletedMsg{err: err} },
	}
}

// trashDeletedMsg is the result of a job that deleted entries of the trash.
type trashDeletedMsg struct {
	deleted []trashedItem // The entries gone for good
	err     error         // One line per entry not deleted, or the cancel
}

// apply drops the deleted items from the undo entries of the trashes that put them there
// (an undo could only say they are gone), reports the errors and reloads both panes: some
// entries may be gone.
func (msg trashDeletedMsg) apply(m *model) tea.Cmd {
	m.undo.forgetTrashed(msg.deleted)
	return tea.Batch(m.reportError(msg.err), m.leftPane.refreshCmd(""), m.rightPane.refreshCmd(""))
}

// removeTrashEntries deletes entries of the trash for good, one by one (see
// removeTrashEntry), reporting to prog and stopping at the next entry inside once ctx is
// cancelled. It goes on after a failure; see the top of this file for what a partial batch
// leaves.
func removeTrashEntries(ctx context.Context, entries []trashEntry, prog progress) (deleted []trashedItem, _ error) {
	prog.start(0, int64(len(entries)))
	var errs []error
	for i, e := range entries {
		if err := prog.wait(ctx); err != nil {
			errs = append(errs, cancelLine("delete cancelled: %d of %d items not deleted", len(entries)-i, len(entries)))
			break
		}
		prog.current(entryLabel(e.trashedItem))
		removed, err := removeTrashEntry(ctx, e, prog)
		if isCancel(err) {
			if removed > 0 {
				errs = append(errs, cancelLine("delete cancelled: %s was deleted in part and is still in the trash; %d of %d items not deleted", entryLabel(e.trashedItem), len(entries)-i, len(entries)))
			} else {
				errs = append(errs, cancelLine("delete cancelled: %d of %d items not deleted", len(entries)-i, len(entries)))
			}
			break
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		prog.addFiles(1)
		deleted = append(deleted, e.trashedItem)
	}
	return deleted, errors.Join(errs...)
}

// forgetTrashed takes the items gone from the trash (restored, deleted for good) out of the
// undo entries of the trashes that put them there, by trash directory, name and identity,
// so that an item trashed since under the same name stays; an entry left with nothing is
// dropped. The entries are replaced, never changed in place.
func (s *undoStack) forgetTrashed(gone []trashedItem) {
	if len(gone) == 0 {
		return
	}
	isGone := func(it trashedItem) bool {
		return slices.ContainsFunc(gone, func(g trashedItem) bool {
			return g.trashDir == it.trashDir && g.name == it.name && g.id.same(it.id)
		})
	}
	var entries []undoEntry
	for _, e := range s.entries {
		if e.kind == undoTrash && slices.ContainsFunc(e.trashed, isGone) {
			kept := slices.DeleteFunc(slices.Clone(e.trashed), isGone)
			if len(kept) == 0 {
				continue
			}
			id := e.id
			e = trashUndo(kept)
			e.id = id
		}
		entries = append(entries, e)
	}
	s.entries = entries
}

// removeTrashEntry deletes the entry e of the trash for good: its file in files/, only
// while it is the one listed (e.id), then its .trashinfo, only while that is the record
// listed (e.infoID: a record of the same name made since is another item's, written before
// its file is moved in). An entry listed without a file (its identity unknown) loses only
// its record, and only while files/ still has nothing of its name. A file listed and gone
// since (restored, deleted elsewhere) leaves its record alone: it may be a new item's. It
// returns how many entries it removed from files/, for a cancel cut short.
func removeTrashEntry(ctx context.Context, e trashEntry, prog progress) (int, error) {
	it := e.trashedItem
	fail := func(err error) error { return fmt.Errorf("delete %s from the trash: %w", entryLabel(it), err) }
	t, err := reopenTrash(it)
	if err != nil {
		return 0, fail(err)
	}
	defer t.close()
	filesFD := int(t.files.Fd())
	st, err := statxAt(filesFD, it.name)
	d := deleter{ctx: ctx, prog: prog}
	switch {
	case errors.Is(err, unix.ENOENT) && it.id.known():
		return 0, fail(errors.New("it is no longer in the trash; its record, if any, is left alone"))
	case errors.Is(err, unix.ENOENT): // Listed without its file: only the record goes
	case err != nil:
		return 0, fail(err)
	case !it.id.known():
		return 0, fail(errors.New("it was listed without a file it can be told by; reread the trash and try again"))
	case !stillUnchanged(it.id, statxID(st)):
		return 0, fail(errors.New("it changed in the trash since it was listed; reread the trash and try again"))
	default:
		mount, err := mountOf(filesFD, "")
		if err != nil {
			return 0, fail(err)
		}
		if err := d.removeAt(filesFD, mount, it.name, ""); err != nil {
			if isCancel(err) {
				return d.removed, err
			}
			return d.removed, fail(err) // Its record stays: what is left is still listed
		}
	}
	// Only the record listed: removeTrashInfo leaves one that is not (or one never listed).
	if err := removeTrashInfo(int(t.info.Fd()), it.name+".trashinfo", e.infoID); err != nil {
		return d.removed, fail(fmt.Errorf("deleted, but its record %s is left: %w", it.infoPath(), err))
	}
	return d.removed, nil
}

// emptyTrash counts what is in the trash, as a job (cancellable from the jobs panel), then
// asks whether to delete all of it for good. While a count runs, another one does not start.
func (m *model) emptyTrash() tea.Cmd {
	for _, in := range m.jobs.list() {
		if in.kind == jobCount && in.state.active() {
			return m.notify("Already counting what is in the trash")
		}
	}
	return m.startJob(jobSpec{
		kind:  jobCount,
		title: "Count the trash, to empty it",
		dest:  trashRoot,
		// It only reads: no paths, so it waits for no job.
		work: func(ctx context.Context, prog progress) (result, error) {
			msg := planEmptyTrash(ctx, prog)
			return msg, msg.err
		},
		skipped: func(err error) result { return emptyTrashPlannedMsg{err: err} },
	})
}

// planEmptyTrash lists every trash directory, and adds up the size of what is in it, for
// the question; it stops soon after ctx is cancelled, and then nothing is asked.
func planEmptyTrash(ctx context.Context, prog progress) emptyTrashPlannedMsg {
	var msg emptyTrashPlannedMsg
	cancelled := func() emptyTrashPlannedMsg {
		return emptyTrashPlannedMsg{err: cancelLine("counting the trash cancelled; nothing was deleted")}
	}
	dirs, err := trashDirs()
	errs := []error{err}
	prog.start(0, 0)
	for _, dir := range dirs {
		if prog.wait(ctx) != nil {
			return cancelled()
		}
		prog.current(dir)
		entries, err := listTrash(dir)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if len(entries) > 0 {
			msg.dirs = append(msg.dirs, dir)
		}
		for _, e := range entries {
			if prog.wait(ctx) != nil {
				return cancelled()
			}
			msg.entries = append(msg.entries, e)
			msg.size += treeSize(ctx, e.filesPath()).bytes // Never across a mount
		}
	}
	if ctx.Err() != nil { // Cut short within a tree: the size is not known
		return cancelled()
	}
	msg.err = errors.Join(errs...)
	return msg
}

// emptyTrashPlannedMsg is what is in the trash, for the question before emptying it.
type emptyTrashPlannedMsg struct {
	entries []trashEntry
	dirs    []string // The trash directories that have entries
	size    int64    // Bytes in all of them
	err     error    // Trash directories that could not be read
}

// apply asks, below any dialog open by now, whether to delete every entry listed for good;
// only the permanent-delete keys confirm (see asyncConfirm). An entry trashed after the
// listing stays.
func (msg emptyTrashPlannedMsg) apply(m *model) tea.Cmd {
	cmd := m.reportError(msg.err)
	if len(msg.entries) == 0 || isCancel(msg.err) {
		if msg.err != nil {
			return cmd
		}
		return m.notify("The trash is empty")
	}
	what := fmt.Sprintf("%d items", len(msg.entries))
	if len(msg.entries) == 1 {
		what = "1 item"
	}
	body := []string{
		fmt.Sprintf("%s, %s in all, in %s.", what, formatBytes(msg.size), strings.Join(msg.dirs, ", ")),
		"They are deleted for good: this cannot be undone.",
	}
	entries, dirs := msg.entries, msg.dirs
	m.openBelow(newAsyncConfirm("Empty the trash?", body, "Empty the trash",
		func(m *model) tea.Cmd {
			return m.startJob(trashDeleteJob(fmt.Sprintf("Empty the trash (%s)", what), entries, dirs))
		}, nil))
	return cmd
}

// openTrash opens the trash in the active pane; Esc at its top comes back here (see
// pane.back).
func (m *model) openTrash() tea.Cmd {
	return m.activePane().loadDirectoryCmd(trashSource{}, trashRoot, "")
}
