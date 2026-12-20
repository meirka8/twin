package main

// What an SFTP pane changes on the server itself: MkDir (F7), Rename of one entry
// (Shift+F6) and Delete for good (Shift+F8, and F8 after asking: a server has no trash).
// Copies into it are upload.go's. remoteWritable lets these through localOnly; nothing else
// that writes does (see the top of sftp_source.go).
//
// The guarantees are weaker than on the local filesystem, and these rules say how much:
//
//   - By path. SFTP has no folder descriptors, so every call names a whole path, which the
//     server resolves again each time: a folder on the way that another user of the server
//     swaps for a symlink in between is followed. Each operation looks first and then acts,
//     and between the two is a window that cannot be closed from the client; what it looks
//     at narrows it:
//       - The folder an operation works in is first resolved by the server (REALPATH), and
//         every path below it is built from that, so a pane on a folder reached through a
//         symlink works on its real folder.
//       - Right before each entry of a folder is created, renamed, removed or changed, and
//         before a folder is listed for a delete, the folder is looked at again (checkFolder):
//         still a folder, not a symlink (LSTAT), of the mode and owner it was found with, and
//         REALPATH still gives its own path back (no symlink on the way to it). Else that
//         folder is stopped with errFolderChanged, and nothing more is done in it.
//       - An entry must still be of the type, permission bits and owner, and (but for a
//         folder) the size and modification time, it was listed with (listedStill), else it
//         is refused as changed.
//     A folder's own modification time is not compared: the delete's own removals change it.
//   - Safe paths. The instant between the last look and the call cannot be closed from a
//     client, and an attacker who times it hits it reliably (a few milliseconds of delay
//     on the server is enough). Only who may rename entries on the way protects then, so
//     Twin applies OpenSSH's safe-path rule (pathSafe, safePath below): a folder is on a
//     safe path when every folder from "/" down to it (its real path, and as written) is
//     owned by the user or root and
//     writable by no one else, a sticky folder excepted. The user's uid is learned from a
//     file Twin makes itself (uid, learnUID: CREATE|EXCL, FSTAT of the open handle, removed),
//     in the remote home or else the folder acted in, once per connection; never the home's
//     owner, which can be someone else (a shared web root, a chroot's "/"). When it cannot be
//     learned (errNoUser), nothing counts as safe. Where the path is not safe (requireSafe):
//       - Delete is refused, every item, files too: an ancestor renamed and replaced by a
//         symlink in the instant before a REMOVE would remove the user's files outside the
//         selection. askRemoteDelete refuses before asking, and the job (deleteFiles) looks
//         again. On a safe path the walk still never enters a folder that is not guarded
//         itself (someone else's, or writable by others: errLeftToOthers), nor anything
//         below it.
//       - Rename is refused.
//       - Uploads are refused (see upload.go).
//     The refusals say "other users can change folders on HOST:PATH; Twin does not ... there:
//     do it in a shell on the server". Mkdir is one MKDIR and is not refused.
//   - The folder shown is the folder acted in (workFolder). A pane's listing records the
//     REALPATH of its folder (pane.realDir, the same before and after the listing), and
//     delete, rename and uploads (their question, their plan and their job) act only while
//     the folder still leads there (errElsewhere: "changed since it was listed ... Ctrl+R"):
//     a folder someone swapped for a symlink to the user's own files since is never acted in.
//     A listing lists that real folder, under the pane's path, so what is shown is what is
//     acted in; if the path no longer leads there once listed, the listing says so and
//     realDir stays unknown (errFolderUnknown). The path as written is checked too
//     (typedSafe): it is walked from "/" an entry at a time, every folder on the way guarded,
//     an entry in a folder others may write to (a sticky one) the user's or root's, and every
//     symlink on it read and its target walked under the same rules (typedSafeHops), so a
//     link, or a chain of links, through a folder someone else could re-point is never gone
//     through, and the walk must reach the real folder recorded.
//     What the rule cannot guard against: root, and another session of the same user. What
//     remains on a safe path: remote entries have no identity, so the user's own folder
//     renamed away and another of the same mode and owner renamed into its place (by the
//     user or root only, then) cannot be told from it.
//   - Never replacing. MKDIR fails on an existing name, and a rename is a plain SFTP
//     RENAME, which OpenSSH's server refuses over an existing name (it links the new name,
//     then unlinks the old one); a name found taken by the look before is refused, as
//     errNameTaken. On a server whose RENAME replaces, the look before is all there is.
//     Names with a backslash are refused (errBackslash): a Windows server reads one as a
//     folder separator.
//   - REMOVE of a file goes through pkg/sftp's Client.Remove, which sends REMOVE and, when
//     that fails, RMDIR: pkg/sftp gives no plain REMOVE. The entry is looked at (LSTAT, not
//     a folder) right before, so the RMDIR could only take an empty folder swapped in
//     within that instant.
//   - Delete is for good: there is no trash on a server, so F8 asks the asyncConfirm
//     "No trash on HOST: delete for good?" (only Shift+Delete or Shift+F8 confirm it), and
//     Shift+F8 asks as for a local permanent delete, saying so. A folder is deleted bottom
//     up, each entry from a listing made right then (never the pane's), each looked at
//     before it goes (listedStill), never following a symlink (REMOVE of a link removes the
//     link), its folder removed with RMDIR only once it is empty, which also refuses one that
//     got an entry meanwhile. It stops at sftpDeleteMax entries and at importMaxDepth
//     folders deep, says so, and leaves the rest. A cancel stops between two entries.
//     Each item not deleted, and each entry inside one that could not be, is a line of the
//     error; a folder with such an entry stays, with what is left in it.
//   - No undo: neither a rename nor a folder made pushes an undo entry (undo goes by
//     identity, which a remote entry has none of), and a delete is for good.

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/pkg/sftp"
)

// sftpDeleteMax is the most entries one remote delete removes; a variable, for tests.
var sftpDeleteMax = 100_000

// call runs f with the client of the main link, dialled again if it is down, within
// sftpCallLimit and while ctx lasts (see sshConn.on).
func (s *sftpSource) call(ctx context.Context, f func(c *sftp.Client) error) error {
	return s.conn.do(ctx, linkMain, true, sftpCallLimit(), func(l *sshLink) error { return f(l.client) })
}

// opErr is err of the operation op on the remote path p, said with the target and path: a
// failure of the connection or a cancel as it is, since it says so already.
func (s *sftpSource) opErr(op, p string, err error) error {
	if err == nil || transportError(err) || isCancel(err) {
		return err
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		err = pe.Err
	}
	return &fs.PathError{Op: op, Path: s.where(p), Err: err}
}

// lstat describes the remote p, a symlink itself.
func (s *sftpSource) lstat(ctx context.Context, p string) (fs.FileInfo, error) {
	var info fs.FileInfo
	err := s.call(ctx, func(c *sftp.Client) (err error) {
		info, err = c.Lstat(p)
		return err
	})
	return info, s.opErr("lstat", p, err)
}

// exists says whether something is at the remote p (not following a symlink), or why it
// cannot tell.
func (s *sftpSource) exists(ctx context.Context, p string) (bool, error) {
	_, err := s.lstat(ctx, p)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	}
	return false, err
}

// listedStill reports whether now, an entry looked at right before an operation, can be
// taken for was, as a listing gave it: the same type, permission bits and owner (the listing
// keeps the uid as file.Owner) and, but for a folder (whose time changes with its entries),
// the same size and modification time (to the second, as SFTP gives it).
func listedStill(was file, now fs.FileInfo) bool {
	if was.Mode.Type() != now.Mode().Type() || was.Mode.Perm() != now.Mode().Perm() {
		return false
	}
	if was.Owner != "" {
		st, ok := now.Sys().(*sftp.FileStat)
		if !ok || strconv.FormatUint(uint64(st.UID), 10) != was.Owner {
			return false
		}
	}
	return now.IsDir() || was.Size == now.Size() && was.ModTime.Unix() == now.ModTime().Unix()
}

// unsupported says whether err is the server's answer that it does not do the operation.
func unsupported(err error) bool {
	var se *sftp.StatusError
	return errors.As(err, &se) && se.FxCode() == sftp.ErrSSHFxOpUnsupported
}

// errBackslash refuses a name with a backslash on a server: a Windows server reads one as a
// folder separator, so "..\x" would go to another folder.
var errBackslash = errors.New("has a backslash in its name, which a Windows server reads as a folder separator; refused")

// checkRemoteName returns an error unless name can be the name of an entry on a server:
// checkFileName, and no backslash.
func checkRemoteName(name string) error {
	if err := checkFileName(name); err != nil {
		return err
	}
	if strings.ContainsRune(name, '\\') {
		return fmt.Errorf("%q %w", name, errBackslash)
	}
	return nil
}

// errFolderChanged is a remote folder that is no longer the folder it was found to be: a
// symlink now, another mode or owner, or reached through a symlink (see checkFolder).
var errFolderChanged = errors.New("changed since it was listed (a symlink or another folder is there now); nothing more was done in it")

// folderChangedError is errFolderChanged for the remote folder path.
type folderChangedError struct{ path, where string }

func (e *folderChangedError) Error() string { return e.where + " " + errFolderChanged.Error() }
func (e *folderChangedError) Unwrap() error { return errFolderChanged }

// folderState is what a remote folder was found to be, as far as SFTP tells: its mode
// (type and permission bits) and owner. There is no identity to compare.
type folderState struct {
	mode     fs.FileMode
	uid, gid uint32
}

// folderStateOf is info's folderState.
func folderStateOf(info fs.FileInfo) folderState {
	st := folderState{mode: info.Mode() & (fs.ModeType | fs.ModePerm)}
	if fs, ok := info.Sys().(*sftp.FileStat); ok {
		st.uid, st.gid = fs.UID, fs.GID
	}
	return st
}

// realPath is the server's REALPATH of p: its symlinks resolved.
func (s *sftpSource) realPath(ctx context.Context, p string) (string, error) {
	var real string
	err := s.call(ctx, func(c *sftp.Client) (err error) {
		real, err = c.RealPath(p)
		return err
	})
	return real, s.opErr("realpath", p, err)
}

// resolveFolder resolves the remote folder dir (REALPATH) and returns its real path with what
// it is, for an operation that works in it: refused unless it is a folder.
func (s *sftpSource) resolveFolder(ctx context.Context, dir string) (string, folderState, error) {
	real, err := s.realPath(ctx, dir)
	if err != nil {
		return "", folderState{}, err
	}
	if !path.IsAbs(real) || strings.ContainsRune(real, 0) {
		return "", folderState{}, fmt.Errorf("%s: the server resolved it to %q, not an absolute path", s.where(dir), real)
	}
	real = path.Clean(real)
	info, err := s.lstat(ctx, real)
	if err != nil {
		return "", folderState{}, err
	}
	if !info.IsDir() {
		return "", folderState{}, fmt.Errorf("%s is not a folder", s.where(dir))
	}
	return real, folderStateOf(info), nil
}

// checkFolder returns a *folderChangedError unless the remote folder p, a real path (no
// symlink on the way), is still a folder of the state was (when not nil), not a symlink,
// and REALPATH still gives p back. It returns what p is now.
func (s *sftpSource) checkFolder(ctx context.Context, p string, was *folderState) (folderState, error) {
	changed := &folderChangedError{path: p, where: s.where(p)}
	info, err := s.lstat(ctx, p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return folderState{}, changed
		}
		return folderState{}, err
	}
	now := folderStateOf(info)
	if !info.IsDir() || was != nil && now != *was {
		return now, changed
	}
	real, err := s.realPath(ctx, p)
	if err != nil {
		return now, err
	}
	if path.Clean(real) != p {
		return now, changed
	}
	return now, nil
}

// changedFolder is the folder path of err when it is a *folderChangedError.
func changedFolder(err error) (string, bool) {
	var fc *folderChangedError
	if errors.As(err, &fc) {
		return fc.path, true
	}
	return "", false
}

// mkdir makes the folder name in the remote folder dir, never over anything there.
func (s *sftpSource) mkdir(ctx context.Context, dir, name string) error {
	if err := checkFolderName(name); err != nil {
		return err
	}
	if err := checkRemoteName(name); err != nil { // No NUL either: a server reads up to one
		return fmt.Errorf("create folder: %w", err)
	}
	base, st, err := s.resolveFolder(ctx, dir)
	if err != nil {
		return fmt.Errorf("create folder: %w", err)
	}
	p := path.Join(base, name)
	taken := fmt.Errorf("create folder: %s %w", s.where(p), errNameTaken)
	switch there, err := s.exists(ctx, p); {
	case err != nil:
		return fmt.Errorf("create folder: %w", err)
	case there:
		return taken
	}
	if _, err := s.checkFolder(ctx, base, &st); err != nil {
		return fmt.Errorf("create folder: %w", err)
	}
	if err := s.call(ctx, func(c *sftp.Client) error { return c.Mkdir(p) }); err != nil {
		if there, _ := s.exists(ctx, p); there {
			return taken
		}
		return fmt.Errorf("create folder: %w", s.opErr("mkdir", p, err))
	}
	return nil
}

// rename renames the listed entry f to name in its folder, which its pane listed as the real
// folder listed (see workFolder): only while it is still what was listed, and never over an
// existing name (see the top of the file).
func (s *sftpSource) rename(ctx context.Context, f file, listed, name string) error {
	if err := checkRename(f, name); err != nil {
		return err
	}
	fail := func(err error) error { return fmt.Errorf("rename %s: %w", safeText(f.Name), err) }
	if err := checkRemoteName(name); err != nil {
		return fail(err)
	}
	base, st, err := s.workFolder(ctx, path.Dir(f.Path), listed, "rename")
	if err != nil {
		return fail(err)
	}
	oldPath, newPath := path.Join(base, f.Name), path.Join(base, name)
	now, err := s.lstat(ctx, oldPath)
	if err != nil {
		return fail(err)
	}
	if !listedStill(f, now) {
		return fail(changedSinceListed(f.Name))
	}
	taken := fail(fmt.Errorf("%s %w; nothing was renamed", safeText(name), errNameTaken))
	switch there, err := s.exists(ctx, newPath); {
	case err != nil:
		return fail(err)
	case there: // On a case-insensitive server, the entry itself under another case too
		return taken
	}
	if _, err := s.checkFolder(ctx, base, &st); err != nil {
		return fail(err)
	}
	if err := s.call(ctx, func(c *sftp.Client) error { return c.Rename(oldPath, newPath) }); err != nil {
		if there, _ := s.exists(ctx, newPath); there {
			return taken
		}
		return fail(s.opErr("rename", oldPath, err))
	}
	return nil
}

// errDeleteCap stops a remote delete at sftpDeleteMax entries.
var errDeleteCap = errors.New("stopped: one delete removes at most so many entries on a server; what is left is still there")

// remoteDeleter removes the items of one remote delete, counting what it removed.
type remoteDeleter struct {
	s       *sftpSource
	ctx     context.Context
	uid     uint32 // The user's, for folderGuarded; 0 (root's only) when it cannot be told
	removed int    // Entries removed, in all
	looked  int    // Entries looked at, against sftpDeleteMax
	errs    []error
}

// deleteFiles deletes files, entries of the remote folder dir, which its pane listed as the
// real folder listed (see workFolder), for good, as the top of the file says, and reports
// which are gone.
func (s *sftpSource) deleteFiles(ctx context.Context, dir, listed string, files []file, prog progress) fileDeletedMsg {
	msg := fileDeletedMsg{source: s, dir: dir, deleted: make(map[string]struct{})}
	prog.start(0, int64(len(files)))
	d := &remoteDeleter{s: s, ctx: ctx}
	base, st, err := s.workFolder(ctx, dir, listed, "delete") // Never on an unsafe path: see the top
	if err == nil {
		d.uid, err = s.uid(ctx, base) // Known: workFolder learned it
	}
	if err != nil {
		msg.err = fmt.Errorf("delete: %w; nothing was deleted", err)
		return msg
	}
	for i, f := range files {
		if f.IsParent {
			continue // Never the parent through its ".." entry
		}
		if err := prog.wait(ctx); err != nil {
			d.errs = append(d.errs, cancelLine("delete cancelled: %d of %d items not deleted", len(files)-i, len(files)))
			break
		}
		if !listedName(f.Name) || f.Path != path.Join(dir, f.Name) { // Never somewhere else
			d.errs = append(d.errs, fmt.Errorf("delete %q: not an entry of %s", f.Name, s.where(dir)))
			continue
		}
		prog.current(f.Name)
		before := d.removed
		real := f
		real.Path = path.Join(base, f.Name)
		err := d.remove(real, f.Name, 0, base, st)
		stopped, _ := changedFolder(err)
		switch {
		case isCancel(err):
			if d.removed > before {
				d.errs = append(d.errs, cancelLine("delete cancelled: %s was deleted in part; %d of %d items not deleted", f.Name, len(files)-i, len(files)))
			} else {
				d.errs = append(d.errs, cancelLine("delete cancelled: %d of %d items not deleted", len(files)-i, len(files)))
			}
		case errors.Is(err, errDeleteCap), transportError(err), stopped == base:
			d.errs = append(d.errs, fmt.Errorf("delete %s: %w; %d of %d items not deleted", f.Name, err, len(files)-i, len(files)))
		case err != nil:
			d.errs = append(d.errs, fmt.Errorf("delete %s: %w", f.Name, err))
			continue
		default:
			prog.addFiles(1)
			msg.deleted[f.Path] = struct{}{}
			continue
		}
		break // Cancelled, the connection gone, the folder changed or the cap reached
	}
	msg.err = errors.Join(capLines(d.errs, importMaxErrLines)...)
	return msg
}

// errLeftToOthers is a folder a delete does not enter: someone else owns it, or others may
// change its entries (see folderGuarded).
var errLeftToOthers = errors.New("left: other users can change it, so Twin does not delete inside it")

// errDeleteLeft is a folder that stays because some of its entries could not be deleted
// (each a line of the error already).
var errDeleteLeft = errors.New("not all of it could be deleted; the folder stays with what is left")

// remove deletes the listed entry f, rel below the folder of the delete, depth folders
// below its item, an entry of the remote folder parent found as ps: a file or symlink at
// once, a folder bottom up. Before each removal the folder it is removed from is looked at
// again (checkFolder). It returns errDeleteLeft for a folder of which something stays, and
// the *folderChangedError of a folder that changed; a cancel, the cap or a lost connection
// stop it at once.
func (d *remoteDeleter) remove(f file, rel string, depth int, parent string, ps folderState) error {
	if err := d.ctx.Err(); err != nil {
		return err
	}
	if d.looked >= sftpDeleteMax {
		return errDeleteCap
	}
	d.looked++
	now, err := d.s.lstat(d.ctx, f.Path)
	if err != nil {
		return err
	}
	if !listedStill(f, now) {
		return changedSinceListed(rel)
	}
	if !now.IsDir() { // A file, or a symlink itself: never what it points to
		if _, err := d.s.checkFolder(d.ctx, parent, &ps); err != nil {
			return err
		}
		err := d.s.call(d.ctx, func(c *sftp.Client) error { return c.Remove(f.Path) })
		if err != nil {
			return d.s.opErr("remove", f.Path, err)
		}
		d.removed++
		return nil
	}
	if depth >= importMaxDepth {
		return fmt.Errorf("is more than %d folders deep; not deleted", importMaxDepth)
	}
	if !folderGuarded(pathFolderOf(now), d.uid) { // Others could swap what is in it: not entered
		return errLeftToOthers
	}
	st := folderStateOf(now)
	if _, err := d.s.checkFolder(d.ctx, f.Path, &st); err != nil { // Before it is listed
		return err
	}
	entries, err := d.s.List(f.Path) // Listed now, never as the pane listed it
	if err != nil && len(entries) == 0 {
		return err
	}
	left := err != nil // Some entries were left out of the listing: the folder stays
	if left {
		d.errs = append(d.errs, fmt.Errorf("delete %s: %w", rel, err))
	}
	for _, e := range entries {
		inner := path.Join(rel, e.Name)
		err := d.remove(e, inner, depth+1, f.Path, st)
		stopped, _ := changedFolder(err)
		switch {
		case err == nil:
		case isCancel(err), errors.Is(err, errDeleteCap), transportError(err):
			return err
		case stopped == f.Path: // This folder changed: nothing more in it
			return err
		case errors.Is(err, errDeleteLeft):
			left = true
		default:
			d.errs = append(d.errs, fmt.Errorf("delete %s: %w", inner, err))
			left = true
		}
	}
	if left {
		return errDeleteLeft
	}
	if err := d.ctx.Err(); err != nil {
		return err
	}
	// Still the folder, not a link put in its place, and still in its parent: RMDIR then
	// removes it only if empty.
	if _, err := d.s.checkFolder(d.ctx, f.Path, &st); err != nil {
		return err
	}
	if _, err := d.s.checkFolder(d.ctx, parent, &ps); err != nil {
		return err
	}
	if err := d.s.call(d.ctx, func(c *sftp.Client) error { return c.RemoveDirectory(f.Path) }); err != nil {
		return d.s.opErr("rmdir", f.Path, err)
	}
	d.removed++
	return nil
}

// askRemoteDelete asks whether to delete the targets of the SFTP pane p for good: for
// Shift+F8 (trashKey false) a y/n question that says there is no trash, for Trash (F8,
// Delete) the asyncConfirm "No trash on HOST: delete for good?", which only Shift+Delete or
// Shift+F8 answer yes to, never the y of a habit. Whether the folder is on a safe path
// (pathSafe) takes the server, so the question comes from a command's result
// (remoteDeleteAskMsg), below any dialog opened meanwhile; on an unsafe path, or when the
// user cannot be told, it is refused without asking.
func (m *model) askRemoteDelete(p *pane, s *sftpSource, trashKey bool) tea.Cmd {
	if err := p.checkSelection("Delete"); err != nil {
		return m.reportError(err)
	}
	dir, files := p.path, p.targets()
	if len(files) == 0 {
		return nil
	}
	msg := remoteDeleteAskMsg{paneID: p.id, src: s, dir: dir, listed: p.realDir, files: files, trashKey: trashKey, leftOut: p.leftOut("Delete")}
	m.planning = append(slices.Clip(m.planning), Source(s)) // Held until it asks (holdsSource)
	return func() tea.Msg {
		ctx := context.Background()
		_, _, err := s.workFolder(ctx, dir, msg.listed, "delete") // Refused before asking; the job looks again
		msg.err = err
		return msg
	}
}

// remoteDeleteAskMsg is what askRemoteDelete found: the folder is on a safe path (err nil),
// or why Twin does not delete there.
type remoteDeleteAskMsg struct {
	paneID   int
	src      *sftpSource
	dir      string
	listed   string // The real folder the pane listed (pane.realDir)
	files    []file
	trashKey bool
	leftOut  string // The pane's note of the selected entries it does not show
	err      error
}

func (msg remoteDeleteAskMsg) apply(m *model) tea.Cmd {
	if i := slices.Index(m.planning, Source(msg.src)); i >= 0 {
		m.planning = slices.Delete(slices.Clone(m.planning), i, i+1)
	}
	if msg.err != nil {
		return m.reportError(fmt.Errorf("delete: %w; nothing was deleted", msg.err))
	}
	s, files := msg.src, msg.files
	run := func(m *model) tea.Cmd {
		if p := m.paneOrTab(msg.paneID); p != nil {
			p.deselect(files)
		}
		var note tea.Cmd
		if msg.leftOut != "" {
			note = m.notify(msg.leftOut)
		}
		return tea.Batch(note, m.startJob(deleteJobIn(s, msg.dir, msg.listed, files)))
	}
	if msg.trashKey {
		body := []string{
			strings.TrimSuffix(deletePrompt(files), "?") + " for good?",
			fmt.Sprintf("A server has no trash: nothing deleted on %s can be put back.", s.label),
		}
		m.openBelow(newAsyncConfirm(fmt.Sprintf("No trash on %s: delete for good?", s.label), body, "Delete for good", run, nil))
		return nil
	}
	prompt := fmt.Sprintf("%s There is no trash on %s: it is gone for good.", deletePrompt(files), s.label)
	m.openBelow(newConfirmModal(prompt, run))
	return nil
}

// The safe-path rule, OpenSSH's (its safe_path for StrictModes): a folder can be worked in
// by path only as safely as the folders on the way to it, since whoever can rename entries
// of one of them can swap what the path leads to in the instant between Twin's look and its
// request, which a client cannot close (an attacker who times it hits it reliably). A path
// is safe when every folder from "/" down to it is owned by the user or root and writable by
// no one else, except a sticky folder (/tmp), where others may create entries but cannot
// rename or remove the user's: there the next folder on the path must be the user's or
// root's, as every folder must be anyway. What the rule cannot guard against: root, and
// another session of the same user.

// pathFolder is a folder on a path, as LSTAT gives it.
type pathFolder struct {
	mode fs.FileMode
	uid  uint32
}

// folderGuarded reports whether f is a folder that only the user uid (or root) can change
// the entries of, but for the sticky exception: owned by uid or root, and not writable by
// group or others unless sticky.
func folderGuarded(f pathFolder, uid uint32) bool {
	if !f.mode.IsDir() || f.mode&fs.ModeSymlink != 0 {
		return false
	}
	if f.uid != uid && f.uid != 0 {
		return false
	}
	return f.mode.Perm()&0o022 == 0 || f.mode&fs.ModeSticky != 0
}

// safePath reports whether folders, from "/" down to a folder in order, make a safe path
// for the user uid: each is guarded (folderGuarded). A sticky folder writable by others is
// let through only because the folder after it must be guarded as well, so owned by the
// user or root, which the others cannot rename.
func safePath(folders []pathFolder, uid uint32) bool {
	if len(folders) == 0 {
		return false
	}
	for _, f := range folders {
		if !folderGuarded(f, uid) {
			return false
		}
	}
	return true
}

// pathFolderOf is info as a pathFolder.
func pathFolderOf(info fs.FileInfo) pathFolder {
	f := pathFolder{mode: info.Mode()}
	if st, ok := info.Sys().(*sftp.FileStat); ok {
		f.uid = st.UID
	}
	return f
}

// errNoUser: the user's uid on the server could not be told, so no path counts as safe.
var errNoUser = errors.New("could not tell which user you are on the server, so not whether other users can change folders there")

// uidProbe is the name of a new file the uid is learned by; a variable, for tests.
var uidProbe = func() string { return ".twin-uid-" + rand.Text()[:12] }

// uid is the user's uid on the server, learned once per connection from a file Twin makes
// itself (see learnUID), in the remote home or else in dir, the folder being acted in. The
// home's owner is not taken: a home can be someone else's folder (a shared web root, a
// chroot's "/"). A failure is not kept, so a later call tries again; it is errNoUser unless
// the connection failed.
func (s *sftpSource) uid(ctx context.Context, dir string) (uint32, error) {
	s.userMu.Lock()
	defer s.userMu.Unlock()
	if s.userKnown {
		return s.userUID, nil
	}
	var why error
	for _, at := range []string{s.home, dir} {
		if at == "" {
			continue
		}
		uid, err := s.learnUID(ctx, at)
		if err == nil {
			s.userUID, s.userKnown = uid, true
			return uid, nil
		}
		if transportError(err) || isCancel(err) {
			return 0, err
		}
		if why == nil {
			why = err
		}
	}
	return 0, fmt.Errorf("%w (%w)", errNoUser, why)
}

// learnUID makes a new empty file in the remote folder dir (CREATE|EXCL) and asks the open
// handle (FSTAT) who owns it: the file the server made for this user, whatever is swapped
// at its path meanwhile. The file is then removed, only while its path still shows an empty
// regular file of that owner; one that cannot be is said, by name, in the error.
func (s *sftpSource) learnUID(ctx context.Context, dir string) (uint32, error) {
	p := path.Join(dir, uidProbe())
	var f *sftp.File
	var link *sshLink
	err := s.conn.do(ctx, linkMain, true, sftpCallLimit(), func(l *sshLink) (err error) {
		f, err = l.client.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		link = l
		return err
	})
	if err != nil {
		return 0, s.opErr("create", p, err)
	}
	var info fs.FileInfo
	err = s.conn.on(ctx, link, sftpCallLimit(), func(*sshLink) (err error) {
		info, err = f.Stat()
		return err
	})
	_ = s.conn.on(context.Background(), link, sftpCallLimit(), func(*sshLink) error { return f.Close() })
	var uid uint32
	known := false
	if err == nil {
		if st, ok := info.Sys().(*sftp.FileStat); ok {
			uid, known = st.UID, true
		}
	}
	// Removed only while it is still what was made: an empty file of that owner.
	left := fmt.Errorf("the file %s Twin made to learn who you are is left there", s.where(p))
	if now, lerr := s.lstat(context.Background(), p); lerr == nil {
		st, ok := now.Sys().(*sftp.FileStat)
		if !now.Mode().IsRegular() || now.Size() != 0 || !ok || !known || st.UID != uid {
			return 0, left
		}
		if rerr := s.call(context.Background(), func(c *sftp.Client) error { return c.Remove(p) }); rerr != nil {
			return 0, fmt.Errorf("%w: %w", left, s.opErr("remove", p, rerr))
		}
	} else if !errors.Is(lerr, fs.ErrNotExist) {
		return 0, fmt.Errorf("%w: %w", left, lerr)
	}
	if err != nil {
		return 0, s.opErr("fstat", p, err)
	}
	if !known {
		return 0, fmt.Errorf("%s: the server does not say who owns a file", s.where(dir))
	}
	return uid, nil
}

// pathSafe reports whether the remote folder dir, a real path, is on a safe path for the
// user (safePath): every folder from "/" down to it looked at. A folder on the way that
// cannot be looked at makes it unsafe; the user's uid not known is errNoUser.
func (s *sftpSource) pathSafe(ctx context.Context, dir string) (bool, error) {
	uid, err := s.uid(ctx, dir)
	if err != nil {
		return false, err
	}
	dir = path.Clean(dir)
	if !path.IsAbs(dir) {
		return false, nil
	}
	var folders []pathFolder
	for p := dir; ; p = path.Dir(p) {
		info, err := s.lstat(ctx, p)
		if err != nil {
			if transportError(err) || isCancel(err) {
				return false, err
			}
			return false, nil
		}
		folders = append(folders, pathFolderOf(info))
		if p == "/" {
			break
		}
	}
	return safePath(folders, uid), nil
}

// errUnsafePath refuses an act in a folder on an unsafe path (see safePath).
var errUnsafePath = errors.New("other users can change folders on")

// requireSafe returns an error unless the remote folder dir, a real path, is on a safe
// path: errUnsafePath, or errNoUser, said with the place and what Twin does not do there
// (what: "delete", "copy", "rename") and how to go on.
func (s *sftpSource) requireSafe(ctx context.Context, dir, what string) error {
	safe, err := s.pathSafe(ctx, dir)
	switch {
	case errors.Is(err, errNoUser):
		return fmt.Errorf("%s: %w; Twin does not %s there", s.where(dir), err, what)
	case err != nil:
		return err
	case !safe:
		return fmt.Errorf("%w %s; Twin does not %s there: do it in a shell on the server", errUnsafePath, s.where(dir), what)
	}
	return nil
}

// errElsewhere is a remote folder whose real path is not the one its listing had: a folder
// on the way to it was swapped (for a symlink, say) since the pane listed it.
var errElsewhere = errors.New("changed since it was listed: it leads to another folder now; Ctrl+R lists it again")

// errFolderUnknown is a remote folder whose listing could not record which real folder it
// was (pane.realDir ""): it changed while it was listed, or its real path could not be read.
var errFolderUnknown = errors.New("could not tell which folder this is (it changed while it was listed, or its real path could not be read); Ctrl+R lists it again")

// workFolder is where an operation on the remote folder dir, which a pane listed as the
// real folder listed (its REALPATH then, "" if not known), works: the real path, with what
// it is. It refuses unless the server still resolves dir to listed (errElsewhere: the pane
// would show one folder and Twin act in another), every folder of dir as written is guarded
// (typedSafe), and the real path is on a safe path (requireSafe). what names the operation.
func (s *sftpSource) workFolder(ctx context.Context, dir, listed, what string) (string, folderState, error) {
	base, st, err := s.resolveFolder(ctx, dir)
	if err != nil {
		return "", folderState{}, err
	}
	if listed == "" {
		return "", folderState{}, fmt.Errorf("%s: %w", s.where(dir), errFolderUnknown)
	}
	if base != path.Clean(listed) {
		return "", folderState{}, fmt.Errorf("%s %w", s.where(dir), errElsewhere)
	}
	if err := s.typedSafe(ctx, dir, base, what); err != nil {
		return "", folderState{}, err
	}
	if err := s.requireSafe(ctx, base, what); err != nil {
		return "", folderState{}, err
	}
	return base, st, nil
}

// typedSafeHops is the most symlinks typedSafe follows on one path.
const typedSafeHops = 32

// typedSafe returns an error unless the remote dir, as written (a pane's path, which may go
// through symlinks), goes only through guarded folders, and leads to real: it is walked a
// component at a time from "/", each entry looked at (LSTAT), never followed by the server.
// Every folder the walk is in must be guarded (folderGuarded); an entry in a folder others
// may write to (a sticky one) must be the user's or root's; a symlink is read (READLINK)
// and its target walked under the same rules, from the folder it is in (at most
// typedSafeHops links), so a chain of links through someone else's folder, which they could
// re-point at any time, is refused. ".." goes up from the real folder reached, as the server
// does.
func (s *sftpSource) typedSafe(ctx context.Context, dir, real, what string) error {
	uid, err := s.uid(ctx, dir)
	if errors.Is(err, errNoUser) {
		return fmt.Errorf("%s: %w; Twin does not %s there", s.where(dir), err, what)
	} else if err != nil {
		return err
	}
	unsafe := fmt.Errorf("%w %s; Twin does not %s there: do it in a shell on the server", errUnsafePath, s.where(dir), what)
	call := func(f func(c *sftp.Client) error) error { return s.call(ctx, f) }
	lstat := func(p string) (fs.FileInfo, error) {
		var info fs.FileInfo
		err := call(func(c *sftp.Client) (err error) { info, err = c.Lstat(p); return err })
		return info, err
	}
	root, err := lstat("/")
	if transportError(err) || isCancel(err) {
		return err
	}
	if err != nil || !folderGuarded(pathFolderOf(root), uid) {
		return unsafe
	}
	hops, steps := 0, 0
	// walk goes from the real folder cur, found as holder, along p (absolute: from "/"), and
	// returns the real folder reached with what it is.
	var walk func(cur string, holder pathFolder, p string) (string, pathFolder, error)
	walk = func(cur string, holder pathFolder, p string) (string, pathFolder, error) {
		if path.IsAbs(p) {
			cur, holder = "/", pathFolderOf(root)
		}
		for _, name := range strings.Split(p, "/") {
			if steps++; steps > 4096 {
				return "", pathFolder{}, unsafe
			}
			switch name {
			case "", ".":
				continue
			case "..":
				cur = path.Dir(cur)
				info, err := lstat(cur)
				if err != nil {
					return "", pathFolder{}, err
				}
				if holder = pathFolderOf(info); !folderGuarded(holder, uid) {
					return "", pathFolder{}, unsafe
				}
				continue
			}
			next := path.Join(cur, name)
			info, err := lstat(next)
			if err != nil {
				return "", pathFolder{}, err
			}
			entry := pathFolderOf(info)
			if holder.mode.Perm()&0o022 != 0 && entry.uid != uid && entry.uid != 0 { // Sticky, open to others
				return "", pathFolder{}, unsafe
			}
			if entry.mode&fs.ModeSymlink != 0 {
				if hops++; hops > typedSafeHops {
					return "", pathFolder{}, unsafe
				}
				var target string
				if err := call(func(c *sftp.Client) (err error) { target, err = c.ReadLink(next); return err }); err != nil {
					return "", pathFolder{}, err
				}
				if target == "" || strings.ContainsRune(target, 0) {
					return "", pathFolder{}, unsafe
				}
				if cur, holder, err = walk(cur, holder, target); err != nil {
					return "", pathFolder{}, err
				}
				continue
			}
			if !folderGuarded(entry, uid) {
				return "", pathFolder{}, unsafe
			}
			cur, holder = next, entry
		}
		return cur, holder, nil
	}
	reached, _, err := walk("/", pathFolderOf(root), path.Clean(dir))
	switch {
	case transportError(err) || isCancel(err):
		return err
	case err != nil:
		return unsafe
	case reached != path.Clean(real): // Not where REALPATH said: something moved meanwhile
		return fmt.Errorf("%s %w", s.where(dir), errElsewhere)
	}
	return nil
}

// RealDir is the server's REALPATH of the folder dir, for a listing to record (see
// directoryLoadedMsg.realDir): what operations check that dir still leads to.
func (s *sftpSource) RealDir(dir string) (string, error) {
	real, err := s.realPath(context.Background(), dir)
	if err != nil {
		return "", err
	}
	if !path.IsAbs(real) || strings.ContainsRune(real, 0) {
		return "", fmt.Errorf("%s: the server resolved it to %q, not an absolute path", s.where(dir), real)
	}
	return path.Clean(real), nil
}
