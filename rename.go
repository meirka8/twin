package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// Rename in place (Shift+F6, Alt+R): a new name for one entry, in its own folder.
//
// Plan. The prompt is filled in with the entry's name, the cursor before its extension (at
// the end for a folder or a name without one). checkRename, a pure function, refuses what
// can never be a rename before anything is touched: "..", a name that is not one entry of
// the folder (checkFileName: empty, ".", "..", a "/" or a NUL), and the same name. With two
// or more entries selected the action is multi-rename instead (multiRename, 4.5).
//
// Execute. A job (so that it waits for a job on the same paths, and Undo waits for it)
// runs renameLocal, which checks again right before it acts: the entry must still be the
// one listed (unchanged), and the new name must be free. The rename itself is
// RENAME_NOREPLACE, so a file that appears under the new name in between is never
// replaced. A symlink is renamed itself, never what it points to. A rename never copies:
// it is one rename(2) in one folder, and fails rather than fall back to a copy.
//
// Case-only renames ("Foo" to "foo") on a case-insensitive filesystem (FAT, exFAT, a
// casefolded ext4 or tmpfs folder): the new name finds the entry itself, and rename(2)
// between two names of one entry does nothing, so the rename goes through a temporary
// name, ".twin-rename-*", both steps with RENAME_NOREPLACE. Such a case is told from a hard
// link under the new name (which is refused as taken) by listing the folder: a hard link
// is listed under its exact name, a case alias is not; the folder is listed only when it
// can be a hard link (not a directory, more than one link: see mustList). What a failed case-only rename
// leaves: the entry under its old name (the first step failed, or the second failed and
// the step back worked), or, if the step back failed too, under the temporary name, which
// the error names; never two entries, never none.
//
// Undo. A rename pushes an undoRename entry, "rename new back to old", whose job
// (renameBackJob) is renameLocal again, in the other direction: the folder must be the one
// it was renamed in (openOrigin), the entry what the rename left (stillUnchanged, as the
// move-back path of undo.go checks a moved item), and the old name free (RENAME_NOREPLACE).
// It does not go through the move-back path, which walks the tree and would take the old
// name of a case-only rename for taken by the entry itself.

// checkRename returns an error unless f can be renamed to name in its own folder, by what
// is known without looking at the disk: renameLocal checks the rest when it runs.
func checkRename(f file, name string) error {
	switch {
	case f.IsParent:
		return fmt.Errorf("rename: %s is the parent entry, which cannot be renamed", f.Name)
	case name == f.Name:
		return errRenameUnchanged
	}
	if err := checkFileName(name); err != nil {
		return fmt.Errorf("rename %s: %w", safeText(f.Name), err)
	}
	return nil
}

// errRenameUnchanged is checkRename's answer to a name that is the old one.
var errRenameUnchanged = errors.New("not renamed: the name is unchanged")

// renameCursor is where the cursor goes in the prompt filled in with name: before the
// extension, the part from the last dot on, so that typing replaces the name and keeps
// the type; at the end for a folder, and for a name whose only dot starts it (".bashrc").
// It counts runes, as the text field does.
func renameCursor(name string, isDir bool) int {
	end := len([]rune(name))
	if isDir {
		return end
	}
	i := strings.LastIndex(name, ".")
	if i <= 0 {
		return end
	}
	return len([]rune(name[:i]))
}

// renameTargets is the rename action: it opens the prompt for the target of the active
// pane, or multi-rename for two or more of them.
func (m *model) renameTargets() tea.Cmd {
	p := m.activePane()
	if err := remoteWritable("Rename", p.source); err != nil {
		return m.reportError(err)
	}
	if err := p.checkSelection("Rename"); err != nil {
		return m.reportError(err)
	}
	files := p.targets()
	switch {
	case len(files) == 0:
		return nil
	case len(files) > 1:
		if err := localOnly("Multi-Rename", p.source); err != nil { // One entry at a time on a server
			return m.reportError(err)
		}
		return m.multiRename(p, files)
	}
	f := files[0]
	if f.IsParent { // Never a target; refused here too
		return m.reportError(checkRename(f, ""))
	}
	// The field shows the name, so it gets it made safe: a character that cannot be shown
	// is offered as "?" (see safeText), and the prompt says so. Enter on the name as
	// offered changes nothing; an edited one is taken as typed.
	shown := safeText(f.Name)
	prompt := "Rename to: "
	if shown != f.Name {
		prompt = "Rename to (? marks characters that cannot be shown): "
	}
	src, paneID, dirID, listed := p.source, p.id, p.dirID, p.realDir
	in := newInputModal(prompt, func(m *model, name string) tea.Cmd {
		if name == shown {
			name = f.Name // Not edited: the real name, whatever it holds
		}
		if err := checkRename(f, name); errors.Is(err, errRenameUnchanged) {
			return m.notify("Not renamed: the name is unchanged")
		} else if err != nil {
			return m.reportError(err)
		}
		return m.startJob(renameJobIn(paneID, src, f, dirID, listed, name))
	})
	m.openModal(in.withValue(shown, renameCursor(shown, f.IsDir)))
	return nil
}

// multiRename is the rename action on two or more entries, files of the pane p, and the
// multi-rename action on any number: it opens the multi-rename dialog for them (see
// multirename.go). The caller checked the source and the selection.
func (m *model) multiRename(p *pane, files []file) tea.Cmd {
	files = slices.DeleteFunc(slices.Clone(files), func(f file) bool { return f.IsParent })
	if len(files) == 0 {
		return nil
	}
	m.openModal(newMultiRenameModal(m, p, files))
	return nil
}

// multiRenameTargets is the multi-rename action: the dialog for the targets of the active
// pane, however many.
func (m *model) multiRenameTargets() tea.Cmd {
	p := m.activePane()
	if err := localOnly("Rename", p.source); err != nil {
		return m.reportError(err)
	}
	if err := p.checkSelection("Rename"); err != nil {
		return m.reportError(err)
	}
	return m.multiRename(p, p.targets())
}

// renamedMsg is the result of a rename job.
type renamedMsg struct {
	paneID           int    // The pane that asked for it
	source           Source // Where the entry is
	dir              string // The folder it is in
	dirID            fileID // Its identity, to find it under another path
	oldPath, newPath string
	// placed is the entry as the rename left it, for undo; undoable is false when what is
	// at newPath could not be told to be the entry renamed.
	placed   placedItem
	undoable bool
	err      error
}

// apply pushes the undo entry and lets the panes follow the entry (see followRenames).
func (msg renamedMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		cmd := m.reportError(msg.err)
		return tea.Batch(cmd, m.leftPane.refreshCmd(""), m.rightPane.refreshCmd(""))
	}
	if msg.undoable && localOnly("Rename", msg.source) == nil {
		m.undo.push(renameUndo(msg.placed))
	}
	cmds := []tea.Cmd{m.notify(fmt.Sprintf("Renamed %s to %s", safeText(filepath.Base(msg.oldPath)), safeText(filepath.Base(msg.newPath))))}
	cmds = append(cmds, m.followRenames(msg.paneID, msg.source, msg.dir, msg.dirID, map[string]string{msg.oldPath: msg.newPath})...)
	return tea.Batch(cmds...)
}

// followRenames reloads every pane on the folder dir of src (dirID) after entries were
// renamed in it, renames old path → new path, whichever pane is active by then: a pane
// whose cursor was on a renamed entry gets the cursor on its new name (the pane paneID,
// which asked, gets it on the entry renamed when there was only one, wherever its cursor
// was), and a selected entry stays selected under its new name. A pane inside a renamed
// folder goes to the same place under the new name. A hidden tab follows the renames too
// (see pane.followRenames). paneID -1 is no pane: an undo.
func (m *model) followRenames(paneID int, src Source, dir string, dirID fileID, renames map[string]string) []tea.Cmd {
	var cmds []tea.Cmd
	showing := m.panesShowing(src, dir, dirID)
	for _, p := range m.panes() {
		if slices.Contains(showing, p) {
			focus := ""
			if f, ok := p.cursorFile(); ok && renames[f.Path] != "" {
				focus = renames[f.Path]
			} else if p.id == paneID && len(renames) == 1 {
				for _, to := range renames {
					focus = to
				}
			}
			p.followSelection(renames)
			cmds = append(cmds, p.reloadCmd(focus))
			continue
		}
		if p.source != src {
			continue
		}
		for from, to := range renames {
			if p.path == from || strings.HasPrefix(p.path, from+string(filepath.Separator)) {
				cmds = append(cmds, p.loadDirectoryCmd(p.source, to+strings.TrimPrefix(p.path, from), ""))
				break
			}
		}
	}
	for _, p := range m.hiddenTabs() { // Read when shown, already under the new names
		if p.source == src {
			p.followRenames(renames)
		}
	}
	return cmds
}

// followSelection keeps the selected entries that were renamed, renames old path → new
// path, selected under their new names: their identity did not change, so they are still
// selected after the reload.
func (p *pane) followSelection(renames map[string]string) {
	moved := false
	for path := range p.selected {
		if _, ok := renames[path]; ok {
			moved = true
			break
		}
	}
	if !moved {
		return
	}
	sel := make(map[string]fileID, len(p.selected)) // A new map: older models share the old one
	for path, id := range p.selected {
		if _, ok := renames[path]; !ok {
			sel[path] = id
		}
	}
	for path, id := range p.selected {
		if to, ok := renames[path]; ok {
			sel[to] = id
		}
	}
	p.selected = sel
}

// renameJobIn is the job that renames f, an entry of src listed in the pane paneID, whose
// folder was dirID, to name. For an SFTP pane listed is the real folder the pane listed f's
// folder as (pane.realDir; see sftpSource.workFolder), by which the job is keyed; else
// unused.
func renameJobIn(paneID int, src Source, f file, dirID fileID, listed, name string) jobSpec {
	dir := filepath.Dir(f.Path)
	newPath := filepath.Join(dir, name)
	msg := renamedMsg{paneID: paneID, source: src, dir: dir, oldPath: f.Path, newPath: newPath}
	keyOld, keyNew := f.Path, newPath
	if _, remote := src.(*sftpSource); remote && listed != "" {
		keyOld, keyNew = filepath.Join(listed, f.Name), filepath.Join(listed, name)
	}
	paths, keys := sourceJobPaths(src, []string{keyOld, keyNew})
	var sources []Source
	where := dir
	if s, ok := src.(*sftpSource); ok { // Held open while it runs; "host:/dir", never a local path
		sources, where = []Source{src}, s.where(dir)
	}
	return jobSpec{
		kind:     jobRename,
		title:    fmt.Sprintf("Rename %s to %s", f.Name, name),
		dest:     where,
		paths:    paths,
		keys:     keys,
		sources:  sources,
		undoWait: true,
		work: func(ctx context.Context, prog progress) (result, error) {
			msg := msg
			if msg.err = prog.wait(ctx); msg.err != nil {
				msg.err = cancelLine("rename cancelled: %s was not renamed", f.Name)
				return msg, msg.err
			}
			if s, ok := src.(*sftpSource); ok { // No undo entry: see sftp_write.go
				msg.err = s.rename(ctx, f, listed, name)
				return msg, msg.err
			}
			if msg.err = localOnly("Rename", src); msg.err != nil {
				return msg, msg.err
			}
			if msg.err = checkRename(f, name); msg.err != nil {
				return msg, msg.err
			}
			prog.current(f.Name)
			msg.dirID = dirID
			d, err := listedDir(dir, dirID)
			if err != nil {
				msg.err = fmt.Errorf("rename %s: %w", safeText(f.Name), err)
				return msg, msg.err
			}
			defer d.close()
			_, err = renameLocal(d, f.Name, name, f.ID, "it changed since it was listed; reload and try again")
			if errors.Is(err, errNameTaken) {
				err = fmt.Errorf("%w; nothing was renamed", err)
			}
			if err != nil {
				msg.err = fmt.Errorf("rename %s: %w", safeText(f.Name), err)
				return msg, msg.err
			}
			msg.placed, msg.undoable = renamedPlace(f, newPath, d, dirID)
			return msg, nil
		},
		skipped: func(err error) result { msg := msg; msg.err = err; return msg },
	}
}

// listedDir opens the folder at dir, only if it is still the one the pane listed, dirID,
// and returns it open: the rename then works relative to that descriptor (see fdwalk.go),
// so a folder, or a link to one, put at dir since is never renamed in (it could hold a hard
// link of the entry, which would pass the entry's own identity check), not even one put
// there between the check and the rename. A pane on a linked folder follows the link, as
// its listing did. The caller closes it.
func listedDir(dir string, dirID fileID) (*dirHandle, error) {
	if !dirID.known() {
		return nil, fmt.Errorf("cannot tell that %s is the folder listed; reload and try again", dir)
	}
	d, st, err := openTop(dir)
	if err != nil {
		return nil, fmt.Errorf("its folder: %w", err)
	}
	if !dirID.same(statxID(st)) {
		d.close()
		return nil, fmt.Errorf("%s is no longer the folder listed; reload and try again", dir)
	}
	return d, nil
}

// renamedPlace is the entry f renamed to newPath, as undo needs it: where it was, where it
// is (in the pane's terms), what is there now (read in d, the folder opened by
// listedDir), and the folder, dirID. ok is false when undo could not tell that what is
// there is f (another program was quicker).
func renamedPlace(f file, newPath string, d *dirHandle, dirID fileID) (_ placedItem, ok bool) {
	now := idAt(d.fd(), filepath.Base(newPath))
	if !now.known() || (f.ID.known() && !f.ID.same(now)) {
		return placedItem{}, false
	}
	info, err := os.Lstat(filepath.Dir(f.Path))
	if err != nil {
		return placedItem{}, false // Undo could not tell whether to follow a link there
	}
	p := placedItem{src: f.Path, dst: newPath, id: now, srcDir: dirID, pending: -1}
	p.srcDirLink = info.Mode()&fs.ModeSymlink != 0 // A pane on a linked folder
	return p, true
}

// errNameTaken is the cause of a rename refused because the new name is taken.
var errNameTaken = errors.New("already exists")

// renameLocal renames the entry oldName of the open local folder d to newName, only while it
// is still the file was (see stillUnchanged; not checked if was is unknown), and never
// replacing anything: see the top of this file. changed is the error's text when it is
// not was any more. The errors say why, without naming the entry: the caller does.
// caseOnly reports that newName was the entry's own other spelling on a case-insensitive
// filesystem.
func renameLocal(d *dirHandle, oldName, newName string, was fileID, changed string) (caseOnly bool, err error) {
	if err := checkFileName(newName); err != nil {
		return false, err
	}
	if oldName == newName {
		return false, errRenameUnchanged
	}
	st, err := statxAt(d.fd(), oldName)
	if errors.Is(err, fs.ErrNotExist) {
		return false, errors.New("it is gone")
	} else if err != nil {
		return false, err
	}
	srcID := statxID(st)
	if was.known() && !stillUnchanged(was, srcID) {
		return false, errors.New(changed)
	}
	taken := fmt.Errorf("%s %w", safeText(newName), errNameTaken)
	dst, err := statxAt(d.fd(), newName)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, renameNoReplaceAs(d, oldName, newName, taken)
	case err != nil:
		return false, fmt.Errorf("%s: %w", safeText(newName), err)
	case !srcID.same(statxID(dst)):
		return false, taken
	}
	// newName finds the entry itself: a hard link of it under that name, or the same name
	// spelled otherwise on a case-insensitive filesystem.
	if mustList(statxMode(st.Mode).IsDir(), st.Nlink) {
		listed, err := hasEntry(d, newName)
		if err != nil {
			return false, err
		}
		if listed {
			return false, taken
		}
	}
	return true, renameThroughTemp(d, oldName, newName, taken)
}

// mustList reports whether an entry that newName finds as the entry itself can be a hard
// link of it under that name, which only listing the folder tells from a case alias: not
// for a directory, which has no hard links, nor for an entry with a single link.
func mustList(isDir bool, nlink uint32) bool {
	return !isDir && nlink > 1
}

// renameNoReplaceAs renames oldName of the open folder d to newName without replacing
// anything (renameNoReplaceAt), with taken as the error when newName exists.
func renameNoReplaceAs(d *dirHandle, oldName, newName string, taken error) error {
	err := renameNoReplaceAt(d.fd(), oldName, d.fd(), newName)
	switch {
	case errors.Is(err, errAppeared) || errors.Is(err, unix.EEXIST):
		return taken
	case err != nil:
		return &os.LinkError{Op: "rename", Old: d.join(oldName), New: d.join(newName), Err: err}
	}
	return nil
}

// hasEntry reports whether the open folder d lists an entry called exactly name. Tests
// replace it.
var hasEntry = func(d *dirHandle, name string) (bool, error) {
	list, err := openDirNamed(d.fd(), ".", false, d.path()) // Its own offset: d is not read
	if err != nil {
		return false, &fs.PathError{Op: "open", Path: d.path(), Err: err}
	}
	defer list.Close()
	for {
		names, err := list.Readdirnames(1024)
		if slices.Contains(names, name) {
			return true, nil
		}
		if errors.Is(err, io.EOF) {
			return false, nil
		} else if err != nil {
			return false, err
		}
	}
}

// renameThroughTemp renames oldName of the open folder d to newName, another spelling of
// the same name on a case-insensitive filesystem, in two steps through a temporary name;
// see the top of this file for what a failure leaves.
func renameThroughTemp(d *dirHandle, oldName, newName string, taken error) error {
	tmp := ".twin-rename-" + rand.Text()[:12]
	if err := renameNoReplaceAs(d, oldName, tmp, errAppeared); err != nil {
		return err
	}
	err := renameNoReplaceAs(d, tmp, newName, taken)
	if err == nil {
		return nil
	}
	if backErr := renameNoReplaceAs(d, tmp, oldName, errAppeared); backErr != nil {
		return fmt.Errorf("it is now called %s; rename it back by hand (%w; putting it back: %w)",
			safeText(tmp), err, backErr)
	}
	return err
}

// renameUndo is the undo entry of a rename, or a multi-rename, that left items.
func renameUndo(items ...placedItem) undoEntry {
	if len(items) == 1 {
		it := items[0]
		what := fmt.Sprintf("rename %s back to %s", filepath.Base(it.dst), filepath.Base(it.src))
		return undoEntry{kind: undoRename, moved: items, what: what}
	}
	what := fmt.Sprintf("rename %s back%s", countOf(len(items), "item"), backIn(items))
	return undoEntry{kind: undoRename, moved: slices.Clone(items), what: what}
}

// backIn says where renamed items are: " in /x".
func backIn(items []placedItem) string {
	srcs := make([]string, len(items))
	for i, it := range items {
		srcs[i] = it.src
	}
	if dir := commonDir(srcs); dir != "" {
		return " in " + dir
	}
	return ""
}

// renameBackJob is the job that undoes a rename (an undoRename entry): the entry goes back to its old name only while it is what the rename left (it.id), in the
// folder it was renamed in (openOrigin), through renameLocal.
func renameBackJob(it placedItem, what string) jobSpec {
	name := filepath.Base(it.src)
	return jobSpec{
		kind:     jobRename,
		title:    "Undo: " + what,
		dest:     filepath.Dir(it.src),
		paths:    []string{it.src, it.dst},
		undoWait: true,
		work: func(ctx context.Context, prog progress) (result, error) {
			msg := undoDoneMsg{total: 1, name: name, verb: "renamed back"}
			if err := prog.wait(ctx); err != nil {
				msg.err = cancelLine("undo cancelled: %s was not renamed back", filepath.Base(it.dst))
				return msg, msg.err
			}
			msg.err = renameBack(it)
			if msg.err == nil {
				msg.done, msg.renamed = 1, map[string]string{it.dst: it.src}
				msg.renamedDir, msg.renamedDirID = filepath.Dir(it.src), it.srcDir
			}
			return msg, msg.err
		},
		skipped: func(err error) result { return undoDoneMsg{total: 1, name: name, verb: "renamed back", err: err} },
	}
}

// renameBack renames the entry at it.dst back to the name of it.src, in the same folder.
func renameBack(it placedItem) error {
	dir := filepath.Dir(it.src)
	d, err := openOrigin(dir, it.srcDir, it.srcDirLink) // Held open for the rename
	if err != nil {
		return fmt.Errorf("%s: not renamed back: %w", safeText(filepath.Base(it.dst)), err)
	}
	defer d.close()
	_, err = renameLocal(d, filepath.Base(it.dst), filepath.Base(it.src), it.id, "it changed since it was renamed; it is kept as it is")
	if err != nil {
		return fmt.Errorf("%s: not renamed back: %w", safeText(filepath.Base(it.dst)), err)
	}
	return nil
}
