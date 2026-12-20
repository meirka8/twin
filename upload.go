package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/sys/unix"
)

// The upload engine: a copy from the local filesystem into a folder of an SFTP pane (an
// uploadDest; see transferRouteFor). Move is refused either way (errUploadCopyOnly).
//
// The local side is read as a copy reads it (copy.go, fdwalk.go): every item's folder is
// opened by path and the item checked to be the entry listed (unchanged), everything below
// it opened relative to its folder without following a symlink, and never into another
// mount (an entry on one is skipped and said). A symlink is uploaded as a symlink with its
// target text (SYMLINK), never followed, whatever [copy] symlinks says; where the server
// does not make symlinks it is skipped and said (errUploadNoLink). Devices, FIFOs and
// sockets are skipped and said. The local owner does not go to the server, and verify does
// not apply: what the server stores is its own.
//
// The remote side (the rules of sftp_write.go apply: by path, look then act; the destination
// is resolved by REALPATH first, and each folder is looked at again with checkFolder right
// before anything is made, renamed, changed or removed in it, which stops that folder when
// it is a symlink now, another mode or owner, or reached through a symlink):
//
//   - A file is written to a new remote name ".twin-up-*", opened with CREATE|EXCL (never
//     one that is there), in a staging folder (stageFor): the folder being filled when the
//     batch made it (owner-only, 0700, while it is filled), else a folder ".twin-up-*" the
//     batch makes in the destination folder, checked to be the user's and 0700 before any
//     file is made in it, and removed at the end (RMDIR, only while it is still that folder;
//     one that is left is said). pkg/sftp's OpenFile sends no attributes, so the server makes
//     the file with its default mode (0644, say), which a watcher in an open folder could
//     open in that instant and keep reading: in an owner-only folder no one else can. The
//     first call on the new handle still makes it 0600 (fsetstat), before any byte is
//     written. Files are put in place from the staging folder (RENAME and LINK work across
//     folders of one server). It is flushed with fsync@openssh.com where
//     the server has it, given its mode through the handle (the permission bits only: never
//     setuid, setgid or sticky; no umask applies remotely), looked at again (a regular file
//     of the size written, else it is not ours and is left alone), given its modification
//     time, and put in place. pkg/sftp has no fsetstat for times, so the time goes by path,
//     right after the folder is checked, while the file is still open; the open handle is then
//     asked (fstat) whether it got that time, and a file whose time went elsewhere is not
//     put in place (errTimesElsewhere).
//   - Into place without replacing: where the server has hardlink@openssh.com, a LINK of the
//     temporary to the name (link(2) never replaces) and a REMOVE of the temporary name;
//     else, or where the link fails for another reason than a taken name (a filesystem
//     without hard links), and always for a symlink (link(2) may follow one on some systems),
//     a plain SFTP RENAME after a look that the name is free. OpenSSH's server refuses a
//     RENAME over an existing name, so a file that appears meanwhile is kept (errAppeared);
//     a server whose RENAME replaces has only the look.
//   - Over what the user chose to overwrite (the conflict dialog), only while it is still
//     what the plan saw: type, permission bits, size and modification time (plannedStill),
//     looked at right before (errDestChanged); "overwrite if older" only while it is still
//     older, to the second (errNotOlder). Then posix-rename@openssh.com, which replaces in one
//     step; without that extension the overwrite is refused (errNoPosixRename), never done
//     as remove-then-rename. A folder is never replaced by a file, nor a file by a folder.
//   - Folders are made with MKDIR, which fails on an existing name (errAppeared); pkg/sftp's
//     Mkdir sends no attributes either, so right after it, once the new folder is checked,
//     it is made owner-only (0700) while it is filled (no SETSTAT if it is so already), and
//     gets its own mode and time once its entries are in, each after a check of the folder;
//     the time is looked at again afterwards (errTimesElsewhere). A folder the user chose to merge into
//     is entered only while it is a folder (not a symlink to one: never merged through) and
//     still what the plan saw; inside a merge, entries of the same names are replaced as
//     above, folders merged. What the batch made itself (by path) is never replaced or
//     merged into (errAlias); a case-insensitive server, where "A" and "a" are one entry,
//     cannot be told by path.
//   - Free space: the server's statvfs@openssh.com, where it has it, must have room for
//     the files; a server without it is not checked.
//   - Safe paths (see sftp_write.go): an upload goes only into a folder on a safe path
//     (requireSafe, in the plan and again in the batch: errUnsafePath, or errNoUser when the
//     user cannot be told), and merges only into folders that are guarded themselves
//     (errUploadUnguarded); folders it makes are the user's and owner-only. So every folder
//     it acts in is on a safe path, and the staging folder, its mode set by path, keeps a
//     file private. This is the conservative choice: on an unsafe path nothing is copied at
//     all, rather than new files only, since even placing them, making a staging folder or
//     setting a folder's mode goes by paths others can redirect.
//
// Names with a backslash are refused (errBackslash): a Windows server would read one as a
// folder separator.
//
// What a failed or cancelled batch leaves: as a copy (see the top of copy.go). Every
// remote file is the old one or the whole new one: the temporary file of the file being
// written is removed (only while it is still a regular file of the size written, else it
// is said to be left, by name), and a lost connection may leave one, which the error says.
// Files and folders done before stay, a folder possibly in part and, when stopped inside it,
// owner-only (0700) and with the time of now, which a line of the error says by name. Each entry not copied is a line of
// the error. There is no undo entry: an upload is a copy.

// Errors of an upload that name the entry first, without a colon.
var (
	errUploadNoLink  = errors.New("is a symlink, and the server does not make symlinks; skipped")
	errNoPosixRename = errors.New("at the destination was not overwritten: the server cannot replace a file in one step (it lacks posix-rename@openssh.com)")
	errUploadTemp    = errors.New("the temporary file on the server is not the one this copy wrote")
	errUploadIntoDir = errors.New("at the destination is a folder, which a file never replaces; nothing was overwritten")
	errUploadNotDir  = errors.New("at the destination is not a folder (a symlink is never merged through); nothing was copied")
	// errTimesElsewhere: the modification time set by path did not reach the entry meant.
	errTimesElsewhere = errors.New("did not get its time: its folder changed meanwhile, and the time may have gone to another entry; stopped there")
	// errUploadUnguarded: a folder to merge into that others can change (see folderGuarded).
	errUploadUnguarded = errors.New("at the destination is a folder other users can change; Twin does not copy into it")
)

// uploadNameFirst are the errors a line puts right after the entry's name.
var uploadNameFirst = []error{errUploadNoLink, errNoPosixRename, errUploadIntoDir, errUploadNotDir, errImportSpecial, errBackslash, errTimesElsewhere, errUploadUnguarded}

// uploadFillMode is a folder's mode while an upload fills it: owner-only.
const uploadFillMode fs.FileMode = 0o700

// uploadTemp is a new temporary name for a remote file being written.
var uploadTemp = func() string { return ".twin-up-" + rand.Text()[:12] }

// uploadCaps is what the server can do for an upload.
type uploadCaps struct {
	posixRename bool // posix-rename@openssh.com: overwriting in one step
	fsync       bool // fsync@openssh.com
	hardlink    bool // hardlink@openssh.com: placing without replacing, whatever RENAME does
}

// remoteTarget says what an upload may do with what is at its destination: as copy.go's
// target, with what the plan saw in place of an identity.
type remoteTarget struct {
	replace  bool  // The user chose to overwrite it, or it is in a folder being merged
	planned  *file // What the plan saw there (an item of the batch); nil inside a merge
	ifOlder  bool
	srcMtime time.Time // The source's, as it is copied
}

// uploader runs one upload batch. It borrows a copier for the reading in chunks and the
// error lines.
type uploader struct {
	*copier
	s    *sftpSource
	caps uploadCaps
	mine map[string]bool // Remote paths the batch made, never replaced or merged into
	// folders are the remote folders the batch works in, as it found or made them, which
	// check compares them with.
	folders map[string]folderState
	uid     uint32 // The user's on the server
	// stages are the staging folders the batch made, by the folder each is in, where the
	// temporary files of that folder are written (see stageFor).
	stages map[string]string
}

// check returns an error unless the remote folder p is still what the batch found or made
// it (see checkFolder); the first check of a folder records it.
func (u *uploader) check(p string) error {
	was, ok := u.folders[p]
	var want *folderState
	if ok {
		want = &was
	}
	now, err := u.s.checkFolder(u.ctx, p, want)
	if err == nil && !ok {
		u.folders[p] = now
	}
	return err
}

// plannedStill reports whether now, what is at an upload's destination right before it
// is replaced, is still was, what the plan saw: the same type and permission bits and, but
// for a folder, the same size; and the same modification time, to the second, a folder's
// included, so that a folder that got or lost an entry since is not merged into unasked.
func plannedStill(was file, now fs.FileInfo) bool {
	if was.Mode.Type() != now.Mode().Type() || was.Mode.Perm() != now.Mode().Perm() || was.ModTime.Unix() != now.ModTime().Unix() {
		return false
	}
	return now.IsDir() || was.Size == now.Size()
}

// planUpload is planBatch for an upload: files, local entries of from, into the remote
// folder destDir of dst, which the destination pane listed as the real folder listed (see
// workFolder: refused if it leads elsewhere now, or is on an unsafe path). It refuses what planBatch refuses ("..", a file changed since it
// was listed, two of one name) and looks at each name on the server (LSTAT): a free one is
// clean, a taken one a conflict, carrying what is there for the dialog and for the check
// before it is replaced (transferItem.existing).
func planUpload(from Source, files []file, dst *sftpSource, destDir, listed string) batchPlan {
	var plan batchPlan
	if !isLocal(from) {
		plan.rejected = []string{fmt.Errorf("%s works on the local filesystem only", transferAction(false)).Error()}
		return plan
	}
	ctx := context.Background()
	base, _, err := dst.workFolder(ctx, destDir, listed, "copy") // Refused before asking; the batch looks again
	if err != nil {
		return batchPlan{rejected: []string{fmt.Sprintf("%s: %v; nothing was copied", transferAction(false), err)}}
	}
	names := make(map[string]int, len(files))
	for _, f := range files {
		names[f.Name]++
	}
	for _, f := range files {
		if f.IsParent {
			plan.rejected = append(plan.rejected, fmt.Sprintf("%s: cannot operate on the parent entry", f.Name))
			continue
		}
		if err := checkRemoteName(f.Name); err != nil {
			plan.rejected = append(plan.rejected, err.Error())
			continue
		}
		if names[f.Name] > 1 {
			plan.rejected = append(plan.rejected, errSameName(f.Name, names[f.Name]).Error())
			continue
		}
		if err := unchanged(f); err != nil {
			plan.rejected = append(plan.rejected, err.Error())
			continue
		}
		p := path.Join(destDir, f.Name)                      // As the pane shows it
		info, err := dst.lstat(ctx, path.Join(base, f.Name)) // In the folder it goes to
		switch {
		case err == nil:
			mode := info.Mode()
			plan.conflicts = append(plan.conflicts, fileConflict{Source: f, Destination: p, Existing: file{
				Name: f.Name, Path: p, Size: info.Size(), Mode: mode, ModTime: info.ModTime(),
				IsDir: mode.IsDir(), IsSymlink: mode&fs.ModeSymlink != 0,
			}})
		case errors.Is(err, fs.ErrNotExist):
			plan.clean = append(plan.clean, f)
		case transportError(err) || isCancel(err): // Not once more for every name
			return batchPlan{rejected: []string{fmt.Sprintf("%s: %v; nothing was copied", transferAction(false), err)}}
		default:
			plan.rejected = append(plan.rejected, fmt.Sprintf("%s: %v", f.Name, err))
		}
	}
	if len(plan.conflicts) > 0 {
		plan.taken = make(map[string]bool)
		entries, _ := dst.List(base) // What was read: a name missed is refused when it runs
		for _, f := range entries {
			plan.taken[f.Name] = true
		}
		for _, c := range plan.conflicts {
			plan.taken[c.Source.Name] = true
		}
	}
	return plan
}

// uploadBatch copies items, local entries, into the remote folder destDir of s, listed as
// the real folder listed (checked as planUpload does): the clean
// ones without replacing anything, the ones chosen for overwriting only while they are
// still what the plan saw, merging folders the user chose to merge. It goes on after an
// entry fails, and returns one error line per entry not copied; a lost connection stops
// it. Cancelling ctx stops it within a chunk of a file. See the top of the file.
func uploadBatch(ctx context.Context, items []transferItem, s *sftpSource, destDir, listed string, prog progress) (batchResult, error) {
	u := &uploader{copier: &copier{ctx: ctx, prog: prog}, s: s, mine: map[string]bool{}, folders: map[string]folderState{},
		stages: map[string]string{}}
	fail := func(err error) (batchResult, error) {
		return batchResult{}, fmt.Errorf("%s: %w; nothing was copied", transferAction(false), err)
	}
	done := func() (batchResult, error) {
		u.removeStages()
		return batchResult{}, errors.Join(capLines(u.errs, importMaxErrLines)...)
	}
	err := s.conn.do(ctx, linkMain, true, sftpCallLimit(), func(l *sshLink) error {
		_, u.caps.posixRename = l.client.HasExtension("posix-rename@openssh.com")
		v, ok := l.client.HasExtension("fsync@openssh.com")
		u.caps.fsync = ok && v == "1"
		_, u.caps.hardlink = l.client.HasExtension("hardlink@openssh.com")
		return nil
	})
	var base string
	if err == nil {
		var st folderState
		// Its real path, still the one listed, on a safe path: see the top of the file
		base, st, err = s.workFolder(ctx, destDir, listed, "copy")
		u.folders[base] = st
	}
	if err == nil {
		u.uid, err = s.uid(ctx, base) // Known: workFolder learned it
	}
	if isCancel(err) {
		u.cancelled(false, 0, len(items))
		return batchResult{}, errors.Join(u.errs...)
	} else if err != nil {
		return fail(err)
	}

	// The totals, for the progress and the free space; what cannot be read counts as
	// nothing, and the copy says why.
	var total treeCount
	for _, it := range items {
		n := treeSize(ctx, it.file.Path)
		total.bytes += n.bytes
		total.files += n.files
	}
	if ctx.Err() != nil {
		u.cancelled(false, 0, len(items))
		return batchResult{}, errors.Join(u.errs...)
	}
	if total.bytes > 0 {
		free, err := s.FreeSpace(base)
		if err == nil && total.bytes > free {
			return fail(fmt.Errorf("%s does not have room for this: it needs %s, and %s is free",
				s.where(destDir), byteCount(total.bytes), byteCount(free)))
		}
	}
	prog.start(total.bytes, total.files)

	tops := make(map[string]*dirHandle) // The items' folders, each opened once
	defer func() {
		for _, h := range tops {
			h.close()
		}
	}()
	names := make(map[string]int, len(items))
	for _, it := range items {
		names[it.dstName()]++
	}
	for i, it := range items {
		if prog.wait(ctx) != nil { // Blocks while the job is paused
			u.cancelled(false, i, len(items))
			break
		}
		src := it.file
		if src.IsParent {
			u.errs = append(u.errs, fmt.Errorf("%s: cannot operate on the parent entry", src.Name))
			continue
		}
		if strings.ContainsRune(it.dstName(), '\\') { // Named once, by the line
			u.fail(it.label(), errBackslash)
			continue
		}
		if err := checkFileName(it.dstName()); err != nil { // Never a path to somewhere else
			u.fail(it.label(), err)
			continue
		}
		if n := names[it.dstName()]; n > 1 { // planUpload refuses them; never one over the other
			u.errs = append(u.errs, errSameName(it.dstName(), n))
			continue
		}
		dir, name := filepath.Dir(src.Path), filepath.Base(src.Path)
		top, ok := tops[dir]
		if !ok {
			if top, _, err = openTop(dir); err != nil {
				u.fail(it.label(), err)
				continue
			}
			tops[dir] = top
		}
		if src.ID.known() && !stillUnchanged(src.ID, idAt(top.fd(), name)) {
			u.errs = append(u.errs, changedSinceListed(src.Name))
			continue
		}
		t := remoteTarget{replace: it.replace, ifOlder: it.ifOlder}
		if it.replace {
			planned := it.existing
			t.planned = &planned
		}
		err := u.entry(top, name, base, it.dstName(), src.Name, t, nil, 1)
		switch {
		case err == nil, errors.Is(err, errIncomplete):
		case isCancel(err):
			if err != ctx.Err() && !errors.Is(err, ctx.Err()) {
				u.fail(it.label(), err) // Something went wrong besides
			}
			u.cancelled(false, i, len(items))
			return done()
		case transportError(err), changedOf(err) == base:
			u.fail(it.label(), err)
			if left := len(items) - i - 1; left > 0 {
				u.errs = append(u.errs, fmt.Errorf("%s stopped: %d of %d items not copied", transferAction(false), left, len(items)))
			}
			return done()
		default:
			u.fail(it.label(), err)
		}
	}
	return done()
}

// stageFor is the folder where the temporary files of the remote folder rdir are written:
// rdir itself when the batch made it (owner-only while it is filled), else a staging
// folder ".twin-up-*" the batch makes in rdir, owner-only (0700) and checked so before any
// file is made in it, so that no one else can open a file being written, whatever mode the
// server first gives it. Files are put in place from it (RENAME, LINK: one server).
func (u *uploader) stageFor(rdir string) (string, error) {
	if u.mine[rdir] {
		return rdir, nil
	}
	if p, ok := u.stages[rdir]; ok {
		return p, nil
	}
	if err := u.check(rdir); err != nil {
		return "", err
	}
	p := path.Join(rdir, uploadTemp())
	if err := u.s.call(u.ctx, func(c *sftp.Client) error { return c.Mkdir(p) }); err != nil {
		return "", u.s.opErr("mkdir", p, err)
	}
	u.stages[rdir] = p // Removed at the end, while it is still ours and empty
	made, err := u.s.checkFolder(u.ctx, p, nil)
	if err != nil {
		return "", err
	}
	want := folderState{mode: fs.ModeDir | uploadFillMode, uid: made.uid, gid: made.gid}
	if made.mode != want.mode {
		if err := u.s.call(u.ctx, func(c *sftp.Client) error { return c.Chmod(p, uploadFillMode) }); err != nil {
			return "", u.s.opErr("chmod", p, err)
		}
	}
	// Owner-only and the user's, looked at again, before a file is made in it.
	if _, err := u.s.checkFolder(u.ctx, p, &want); err != nil {
		return "", err
	}
	if made.uid != u.uid && u.uid != 0 {
		return "", fmt.Errorf("%s: the staging folder made is not the user's", u.s.where(p))
	}
	u.folders[p] = want
	return p, nil
}

// removeStages removes the staging folders of the batch, each only while it is still the
// owner-only folder made and empty (RMDIR); one that cannot be is a line of the error.
func (u *uploader) removeStages() {
	ctx := context.Background()
	for _, p := range u.stages {
		var was *folderState
		if f, ok := u.folders[p]; ok {
			was = &f
		}
		_, err := u.s.checkFolder(ctx, p, was)
		if err == nil {
			err = u.s.call(ctx, func(c *sftp.Client) error { return c.RemoveDirectory(p) })
			if errors.Is(err, fs.ErrNotExist) {
				err = nil
			}
		}
		if err != nil {
			u.errs = append(u.errs, fmt.Errorf("the staging folder %s was left on the server: %w", u.s.where(p), u.s.opErr("rmdir", p, err)))
		}
	}
}

// fail records that the entry rel was not copied.
func (u *uploader) fail(rel string, err error) {
	for _, e := range uploadNameFirst {
		if errors.Is(err, e) {
			u.errs = append(u.errs, fmt.Errorf("%s %w", rel, err))
			return
		}
	}
	u.copier.fail(rel, err)
}

// entry uploads the entry name of the local folder src to rname in the remote folder rdir.
// rel is the entry relative to the batch's folder, for error lines and progress; depth is
// how many folders below the batch's item it is (the item is at 1). Inside a folder, mount
// is that folder's mount: an entry on another is skipped; nil for an item of the batch.
func (u *uploader) entry(src *dirHandle, name, rdir, rname, rel string, t remoteTarget, mount *mountKey, depth int) error {
	st, err := statIn(src, name)
	if err != nil {
		return err
	}
	mode := statxMode(st.Mode)
	if mount != nil && mode.IsDir() { // Never into another mount, as cp -x
		if err := onMountAt(src.fd(), name, *mount); err != nil {
			return err
		}
	}
	t.srcMtime = statxMtime(st)
	if strings.ContainsRune(rname, '\\') {
		return errBackslash
	}
	switch {
	case mode&fs.ModeSymlink != 0:
		return u.link(src, name, rdir, rname, rel, t)
	case mode.IsDir():
		dir, dirSt, err := src.openChild(name, st)
		if err != nil {
			return sourceErr(err)
		}
		defer dir.close()
		return u.dir(src, dir, dirSt, rdir, rname, rel, t, depth)
	case mode.IsRegular():
		u.prog.current(rel)
		in, inSt, err := src.openFile(name, st)
		if err != nil {
			return sourceErr(err)
		}
		defer in.Close()
		return u.file(in, inSt, rdir, rname, t)
	}
	return errImportSpecial // Never opened: a FIFO would block, a device never end
}

// checkOlder returns errNotOlder unless what is at the remote p now is older than mtime, to
// the second; nothing there is no reason to refuse.
func (u *uploader) checkOlder(p string, mtime time.Time) error {
	now, err := u.s.lstat(u.ctx, p)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case now.ModTime().Unix() >= mtime.Unix():
		return errNotOlder
	}
	return nil
}

// file uploads the open local file in, found as st, to rname in the remote folder rdir,
// through a temporary file put in place whole (see place).
func (u *uploader) file(in *os.File, st *unix.Statx_t, rdir, rname string, t remoteTarget) (err error) {
	rpath := path.Join(rdir, rname)
	if t.ifOlder { // Not even read when it would not replace what is there
		if err := u.checkOlder(rpath, t.srcMtime); err != nil {
			return err
		}
	}
	stage, err := u.stageFor(rdir)
	if err != nil {
		return err
	}
	if err := u.check(stage); err != nil {
		return err
	}
	tmp := path.Join(stage, uploadTemp())
	var rf *sftp.File
	var link *sshLink
	err = u.s.conn.do(u.ctx, linkMain, true, sftpCallLimit(), func(l *sshLink) error {
		f, err := l.client.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
		if err != nil {
			return err
		}
		rf, link = f, l
		return nil
	})
	if err != nil {
		return u.s.opErr("create", tmp, err)
	}
	// Calls on the open file go on the link it was opened on.
	on := func(ctx context.Context, limit time.Duration, f func() error) error {
		return u.s.conn.on(ctx, link, limit, func(*sshLink) error { return f() })
	}
	var written int64
	open := true
	defer func() {
		if err == nil {
			return
		}
		if open { // Not under ctx: a cancelled upload's file is still closed
			_ = on(context.Background(), sftpCallLimit(), rf.Close)
		}
		u.prog.addBytes(-written)
		if rmErr := u.removeTemp(tmp, func(info fs.FileInfo) bool {
			// What was written, and at most the chunk being written when it failed
			return info.Mode().IsRegular() && info.Size() <= written+copyChunk
		}); rmErr != nil {
			err = fmt.Errorf("%w; %w", err, rmErr)
		}
	}()
	if err = on(u.ctx, sftpCallLimit(), func() error { return rf.Chmod(0o600) }); err != nil {
		return u.s.opErr("chmod", tmp, err)
	}
	written, err = u.readChunks(in, func(b []byte) error {
		werr := on(u.ctx, sftpReadLimit(len(b)), func() error { _, err := rf.Write(b); return err })
		return u.s.opErr("write", tmp, werr)
	})
	if err != nil {
		return err
	}
	if u.caps.fsync { // On the server's disk before it is put in place
		if err = on(u.ctx, sftpCallLimit(), rf.Sync); err != nil {
			return u.s.opErr("fsync", tmp, err)
		}
	}
	if err = on(u.ctx, sftpCallLimit(), func() error { return rf.Chmod(statxMode(st.Mode).Perm()) }); err != nil {
		return u.s.opErr("chmod", tmp, err)
	}
	// The time goes by path (pkg/sftp has no fsetstat of times): after a look at the folder
	// and at the file, and the open handle tells afterwards whether it got it.
	if err = u.check(stage); err != nil {
		return err
	}
	now, err := u.s.lstat(u.ctx, tmp)
	if err != nil {
		return err
	}
	if !now.Mode().IsRegular() || now.Size() != written {
		return fmt.Errorf("%s: %w", u.s.where(tmp), errUploadTemp)
	}
	if err = u.s.call(u.ctx, func(c *sftp.Client) error { return c.Chtimes(tmp, statxAtime(st), t.srcMtime) }); err != nil {
		return u.s.opErr("chtimes", tmp, err)
	}
	var got fs.FileInfo
	if err = on(u.ctx, sftpCallLimit(), func() (err error) { got, err = rf.Stat(); return err }); err != nil {
		return u.s.opErr("fstat", tmp, err)
	}
	if got.ModTime().Unix() != t.srcMtime.Unix() {
		return errTimesElsewhere
	}
	open = false
	if err = on(context.Background(), sftpCallLimit(), rf.Close); err != nil { // Delayed write errors surface here
		return u.s.opErr("close", tmp, err)
	}
	if err = u.ctx.Err(); err != nil {
		return err
	}
	if err = u.place(tmp, rpath, t, false); err != nil {
		return err
	}
	u.mine[rpath] = true
	u.prog.addFiles(1)
	return nil
}

// statxAtime is the access time of st.
func statxAtime(st *unix.Statx_t) time.Time { return time.Unix(st.Atime.Sec, int64(st.Atime.Nsec)) }

// removeTemp removes the remote temporary entry tmp of the batch, only while ours says it
// is what the batch made; one gone already is no error, and one that is not ours is left
// and named. It runs whatever ctx says: a cancelled upload cleans up too.
func (u *uploader) removeTemp(tmp string, ours func(fs.FileInfo) bool) error {
	ctx := context.Background()
	now, err := u.s.lstat(ctx, tmp)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return fmt.Errorf("the temporary %s may be left on the server: %w", u.s.where(tmp), err)
	case !ours(now):
		return fmt.Errorf("the temporary %s was left on the server: it is not what this copy wrote", u.s.where(tmp))
	}
	var was *folderState // As the batch found its folder; under no ctx, as the rest here
	if f, ok := u.folders[path.Dir(tmp)]; ok {
		was = &f
	}
	if _, err := u.s.checkFolder(ctx, path.Dir(tmp), was); err != nil {
		return fmt.Errorf("the temporary %s was left on the server: %w", u.s.where(tmp), err)
	}
	if err := u.s.call(ctx, func(c *sftp.Client) error { return c.Remove(tmp) }); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("removing the temporary %s: %w", u.s.where(tmp), u.s.opErr("remove", tmp, err))
	}
	return nil
}

// place puts tmp, which the batch made in the remote folder of rpath, in place as rpath:
// only creating it unless t allows replacing, and then only over what t allows (see the top
// of the file); isLink says tmp is a symlink. A destination gone by then is created.
func (u *uploader) place(tmp, rpath string, t remoteTarget, isLink bool) error {
	rdir := path.Dir(rpath)
	now, err := u.s.lstat(u.ctx, rpath)
	replace := false
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return err
	case !t.replace:
		return errAppeared
	case u.mine[rpath]:
		return errAlias
	case t.planned != nil && !plannedStill(*t.planned, now):
		return errDestChanged
	case t.ifOlder && now.ModTime().Unix() >= t.srcMtime.Unix():
		return errNotOlder
	case now.IsDir():
		return errUploadIntoDir
	case !u.caps.posixRename:
		return errNoPosixRename
	default:
		replace = true
	}
	if err := u.check(rdir); err != nil { // Right before: still the folder it was
		return err
	}
	if stage := path.Dir(tmp); stage != rdir {
		if err := u.check(stage); err != nil {
			return err
		}
	}
	if replace {
		err := u.s.call(u.ctx, func(c *sftp.Client) error { return c.PosixRename(tmp, rpath) })
		return u.s.opErr("rename", tmp, err)
	}
	if u.caps.hardlink && !isLink {
		err := u.s.call(u.ctx, func(c *sftp.Client) error { return c.Link(tmp, rpath) })
		if err == nil {
			u.dropSecondName(tmp, rpath)
			return nil
		}
		if transportError(err) || isCancel(err) {
			return err
		}
		if there, _ := u.s.exists(u.ctx, rpath); there {
			return errAppeared
		}
		// Not linked (a filesystem without hard links, say): renamed, after the look above.
	}
	// A plain RENAME: OpenSSH refuses an existing name, so what appeared meanwhile stays.
	if err := u.s.call(u.ctx, func(c *sftp.Client) error { return c.Rename(tmp, rpath) }); err != nil {
		if there, _ := u.s.exists(u.ctx, rpath); there {
			return errAppeared
		}
		return u.s.opErr("rename", tmp, err)
	}
	return nil
}

// dropSecondName removes tmp, linked as rpath a moment ago, once the folder is checked: the
// file is in place either way, so a failure is a line of the batch's errors, not the file's.
func (u *uploader) dropSecondName(tmp, rpath string) {
	err := u.check(path.Dir(tmp))
	if err == nil {
		err = u.s.opErr("remove", tmp, u.s.call(context.Background(), func(c *sftp.Client) error { return c.Remove(tmp) }))
	}
	if err != nil {
		u.errs = append(u.errs, fmt.Errorf("%s was copied, but its temporary name %s is left on the server as a second name of it: %w",
			path.Base(rpath), u.s.where(tmp), err))
	}
}

// link uploads the local symlink name of src as a symlink with the same target text, to
// rname in the remote folder rdir: made under a temporary name and put in place as a file.
func (u *uploader) link(src *dirHandle, name, rdir, rname, rel string, t remoteTarget) (err error) {
	u.prog.current(rel)
	target, err := readlinkIn(src, name)
	if err != nil {
		return err
	}
	stage, err := u.stageFor(rdir)
	if err != nil {
		return err
	}
	if err := u.check(stage); err != nil {
		return err
	}
	tmp := path.Join(stage, uploadTemp())
	// pkg/sftp sends the two paths in the order OpenSSH's server reads them (see its PROTOCOL).
	if err := u.s.call(u.ctx, func(c *sftp.Client) error { return c.Symlink(target, tmp) }); err != nil {
		if unsupported(err) {
			return errUploadNoLink
		}
		return u.s.opErr("symlink", tmp, err)
	}
	defer func() {
		if err == nil {
			return
		}
		if rmErr := u.removeTemp(tmp, func(info fs.FileInfo) bool {
			if info.Mode()&fs.ModeSymlink == 0 {
				return false
			}
			var got string
			rerr := u.s.call(context.Background(), func(c *sftp.Client) (err error) { got, err = c.ReadLink(tmp); return err })
			return rerr == nil && got == target
		}); rmErr != nil {
			err = fmt.Errorf("%w; %w", err, rmErr)
		}
	}()
	if err = u.ctx.Err(); err != nil {
		return err
	}
	if err = u.place(tmp, path.Join(rdir, rname), t, true); err != nil {
		return err
	}
	u.mine[path.Join(rdir, rname)] = true
	u.prog.addFiles(1)
	return nil
}

// makeDir makes the remote folder rpath for an upload, owner-only while it is filled
// (uploadFillMode), or, where t allows replacing and a folder is there (not a symlink to
// one), takes that one to merge into; it reports whether it made it. Either way the folder
// is checked and recorded for the checks inside it.
func (u *uploader) makeDir(rpath string, t remoteTarget) (created bool, err error) {
	if err := u.check(path.Dir(rpath)); err != nil {
		return false, err
	}
	if t.replace {
		now, err := u.s.lstat(u.ctx, rpath)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return false, err
		case u.mine[rpath]:
			return false, errAlias
		case t.planned != nil && !plannedStill(*t.planned, now):
			return false, errDestChanged
		case !now.IsDir():
			return false, errUploadNotDir
		default:
			if err := u.check(rpath); err != nil { // Merged into: as it is now, and reached without a link
				return false, err
			}
			if !folderGuarded(pathFolderOf(now), u.uid) { // Others could swap what is in it
				return false, errUploadUnguarded
			}
			return false, nil
		}
	}
	if err := u.s.call(u.ctx, func(c *sftp.Client) error { return c.Mkdir(rpath) }); err != nil {
		if there, _ := u.s.exists(u.ctx, rpath); there {
			return false, errAppeared
		}
		return false, u.s.opErr("mkdir", rpath, err)
	}
	u.mine[rpath] = true
	made, err := u.s.checkFolder(u.ctx, rpath, nil) // The folder made, right after
	if err != nil {
		return false, err
	}
	if made.mode.Perm() != uploadFillMode {
		if err := u.s.call(u.ctx, func(c *sftp.Client) error { return c.Chmod(rpath, uploadFillMode) }); err != nil {
			return false, u.s.opErr("chmod", rpath, err)
		}
		made.mode = fs.ModeDir | uploadFillMode
	}
	u.folders[rpath] = made
	return true, nil
}

// dir uploads the local folder dir (the entry of src, found as st) to rname in the remote
// folder rdir: into a new folder, which gets dir's mode and time once its entries are in,
// or merged into one there when t allows. It goes on after an entry fails and returns
// errIncomplete; the entries copied stay.
func (u *uploader) dir(src, dir *dirHandle, st *unix.Statx_t, rdir, rname, rel string, t remoteTarget, depth int) (err error) {
	names, err := dir.readNames() // Before anything is made: never what the batch writes
	if err != nil {
		return err
	}
	mount, err := mountOf(dir.fd(), "")
	if err != nil {
		return err
	}
	rpath := path.Join(rdir, rname)
	created, err := u.makeDir(rpath, t)
	if err != nil {
		return err
	}
	finished := false
	defer func() {
		if created && !finished { // Say what it is left as
			u.errs = append(u.errs, fmt.Errorf("%s was left owner-only (0700) with the time of now: its copy did not finish", u.s.where(rpath)))
		}
	}()
	inner := remoteTarget{replace: !created} // Entries of a new folder are created; a merge's replace
	back := descend(depth, src)              // Deep in the tree, the folders above are closed meanwhile
	defer func() {
		if berr := back(); berr != nil && err == nil {
			err = berr
		}
	}()
	incomplete := false
	for _, name := range names {
		if err := u.ctx.Err(); err != nil {
			return err
		}
		if dir.err != nil {
			return dir.err
		}
		entryName := filepath.Join(rel, name)
		err := u.entry(dir, name, rpath, name, entryName, inner, &mount, depth+1)
		switch {
		case err == nil:
		case isCancel(err), transportError(err), changedOf(err) == rpath: // This folder changed: nothing more in it
			return err
		case errors.Is(err, errIncomplete):
			incomplete = true
		default:
			u.fail(entryName, err)
			incomplete = true
		}
	}
	if created {
		finished = true
		if err := u.finishDir(rpath, st); err != nil {
			return fmt.Errorf("%w (%s may be left owner-only, 0700)", err, u.s.where(rpath))
		}
	}
	if incomplete {
		return errIncomplete
	}
	return nil
}

// finishDir gives the remote folder rpath, which the batch made, the mode and time of the
// local folder st: by path (SETSTAT), each right after a check that it is still the folder
// made (no SETSTAT when its mode is right already), and the time looked at afterwards.
func (u *uploader) finishDir(rpath string, st *unix.Statx_t) error {
	want := statxMode(st.Mode).Perm()
	if want != uploadFillMode {
		if err := u.check(rpath); err != nil {
			return err
		}
		if err := u.s.call(u.ctx, func(c *sftp.Client) error { return c.Chmod(rpath, want) }); err != nil {
			return u.s.opErr("chmod", rpath, err)
		}
		f := u.folders[rpath]
		f.mode = fs.ModeDir | want
		u.folders[rpath] = f
	}
	if err := u.check(rpath); err != nil {
		return err
	}
	mtime := statxMtime(st)
	if err := u.s.call(u.ctx, func(c *sftp.Client) error { return c.Chtimes(rpath, statxAtime(st), mtime) }); err != nil {
		return u.s.opErr("chtimes", rpath, err)
	}
	now, err := u.s.lstat(u.ctx, rpath)
	if err != nil {
		return err
	}
	if !now.IsDir() || now.ModTime().Unix() != mtime.Unix() {
		return errTimesElsewhere
	}
	return nil
}

// changedOf is the folder of err when it is a *folderChangedError, else "".
func changedOf(err error) string {
	p, _ := changedFolder(err)
	return p
}
