package main

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// The copy engine: transferFiles runs a planned copy or move batch (see planBatch).
//
// What a batch leaves when it fails or is cancelled partway:
//
//   - Every destination file is either what was there before or the whole new file, never
//     half of one: a file is written to a temporary ".twin-copy-*" file next to it, which is
//     removed on failure or cancel, and renamed into place only once complete.
//   - A destination that was free when the batch was planned, or a new name the user chose
//     for a file in the conflict dialog, is created without replacing anything
//     (RENAME_NOREPLACE, mkdir, symlink): if something appeared there meanwhile, that file is
//     refused and the newcomer kept. A destination the user chose to overwrite is replaced
//     only if it is still the file the plan saw, unchanged since (its change time: an edit
//     in place keeps the inode), and one to overwrite if older only while its modification
//     time is still before the source's; both are looked at right before the replacing
//     rename. In a directory merged into an
//     existing one, an entry that is the same file as its source (a hard link, or a
//     symlink on either side) is refused, as at the top.
//   - A copy keeps what it completed: the files copied before the failure or the cancel stay,
//     including those of a directory copied in part, and each file that was not copied is
//     a line of the error.
//   - A move on one filesystem is a rename per item, which happens whole or not at all; a
//     directory merged into an existing one moves entry by entry, so a failure leaves the
//     entries not moved in the source.
//   - A move across filesystems copies each item. If any part of an item fails, or the batch
//     is cancelled during it, what the move created for that item is removed again (only
//     while it is still what it created) and its source is kept whole. Once the loop is
//     over, cancelled or not, the destination filesystems are flushed to disk once, and only
//     then are the sources of the items copied removed: only files that are exactly as they
//     were copied (identity, change time, size and modification time), whose copy is still
//     the file the move left at the destination (identity and change time: not removed or
//     replaced by another program during the batch), and directories that are empty by
//     then. If the flush fails, the copies are removed and every source kept.
//
// How a file is recognised as unchanged (see sourceState.matches). On most filesystems: the
// same identity (device, inode, birth time), change time, size and modification time.
// Two exceptions:
//
//   - A hard link of a source file removed earlier in the batch: removing that name changed
//     the shared inode's link count and so its change time. Then the change time is not
//     compared; identity, size and modification time still are.
//   - FAT-family and FUSE filesystems (vfat, exfat, and the FUSE drivers that serve exfat
//     and NTFS: the usual USB stick, on either side of the move; looseFS) make up inode
//     numbers that change once the kernel forgets the file, and keep a coarse change time.
//     There only the size and the modification time are compared, the latter within FAT's
//     2 s: a file replaced by another of the same size and time is taken for the copy.
//
// Why each file of a move is fsynced, besides the flush at the end: syncfs(2) reports a
// write-back error only to a file descriptor opened before the error happened, so on a
// long batch a failed write-back of an early copy would go unseen, and its source be
// removed with a corrupt copy left. An fsync of each copy before its temporary file is
// closed reports that copy's own errors, and fails that item (rolled back, source kept).
// The flush at the end is still needed for what fsync of a file does not cover: the
// directory entries made by the renames and mkdirs. It syncs a descriptor of each
// destination filesystem opened before the first copy into it, so that it sees any
// write-back error of the batch.
//   - Nothing Twin did not create in this batch is ever removed.
//
// The [copy] settings (symlinks, preserve_owner, verify) are in copy_options.go, and the
// following of symlinks in copy_follow.go, each with what it guarantees.

// progress receives how far a batch has got, from the goroutine that runs it. The job
// engine reads it while the batch runs, so an implementation must be safe for that.
//
// Files are counted as the batch's regular files and symlinks, each once; directories are
// not counted. A rename on one filesystem counts the files and bytes of everything it
// moved, so a batch always ends at its totals when everything went through. With verify
// on, every byte counts twice, once written and once read back (see copyOptions).
type progress interface {
	// start gives the batch's totals before anything is transferred.
	start(totalBytes, totalFiles int64)
	// current names the entry being transferred, relative to the batch's directory, with
	// " (verifying)" after it while its copy is read back.
	current(name string)
	// addBytes adds bytes transferred; negative when a partial or rolled-back copy goes.
	addBytes(n int64)
	// addFiles adds files done; negative when a copy is rolled back.
	addFiles(n int64)
	// wait is called before every item of the batch and every chunk of a copy, so the job
	// engine can pause a batch by blocking in it. It returns ctx's error once ctx is
	// cancelled.
	wait(ctx context.Context) error
}

// noProgress is the progress of a batch that nobody watches.
type noProgress struct{}

func (noProgress) start(int64, int64)             {}
func (noProgress) current(string)                 {}
func (noProgress) addBytes(int64)                 {}
func (noProgress) addFiles(int64)                 {}
func (noProgress) wait(ctx context.Context) error { return ctx.Err() }

// progressCounter counts the progress of a batch; another goroutine may read it meanwhile.
type progressCounter struct {
	totalBytes, totalFiles atomic.Int64
	bytes, files           atomic.Int64
	mu                     sync.Mutex
	name                   string
}

func (p *progressCounter) start(totalBytes, totalFiles int64) {
	p.totalBytes.Store(totalBytes)
	p.totalFiles.Store(totalFiles)
}
func (p *progressCounter) current(name string) {
	p.mu.Lock()
	p.name = name
	p.mu.Unlock()
}
func (p *progressCounter) addBytes(n int64)               { p.bytes.Add(n) }
func (p *progressCounter) addFiles(n int64)               { p.files.Add(n) }
func (p *progressCounter) wait(ctx context.Context) error { return ctx.Err() }

// copyChunk is how much a copy writes between two looks at its context, so a cancel or a
// pause takes effect within one chunk.
const copyChunk = 1 << 20

// transferItem is a file of a batch with what was decided about its destination.
type transferItem struct {
	file    file
	name    string // Its name in the destination directory, if not file.Name: renamed there
	replace bool   // The user chose to overwrite what the plan found at the destination
	dstID   fileID // What the plan found there; replaced only while it is still that file
	// ifOlder replaces the destination only while it is older than the source, by their
	// modification times when the item runs: the user chose to overwrite it if older.
	ifOlder bool
}

// cleanItem is a file of the batch whose destination was free when it was planned.
func cleanItem(f file) transferItem { return transferItem{file: f} }

// renamedItem is a file of the batch put in the destination under a new name, which was
// free when the user chose it: it is only created, never replacing what appeared there.
func renamedItem(f file, name string) transferItem { return transferItem{file: f, name: name} }

// dstName is the item's name in the destination directory.
func (it transferItem) dstName() string {
	if it.name != "" {
		return it.name
	}
	return it.file.Name
}

// label names the item in an error line: its name, and the new one if it was renamed.
func (it transferItem) label() string {
	if it.name != "" && it.name != it.file.Name {
		return fmt.Sprintf("%s (as %s)", it.file.Name, it.name)
	}
	return it.file.Name
}

// checkOlder returns errNotOlder unless what is at dst now is older than src now, for an
// item to overwrite only if older. A dst that is gone is no reason to refuse: the item
// then creates it.
func checkOlder(src, dst string) error {
	srcSt, err := statx(src, false)
	if err != nil {
		return err
	}
	dstSt, err := statx(dst, false)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil
	case err != nil:
		return err
	case !statxMtime(dstSt).Before(statxMtime(srcSt)):
		return errNotOlder
	}
	return nil
}

// target says what a copy may do with what is at its destination.
type target struct {
	// replace lets it replace an existing entry: the user chose to overwrite it, or it is in a
	// directory the user chose to merge into. Without it, the destination is only created.
	replace bool
	// If known, what is there is replaced only while it is still this file, unchanged
	// since: the same change time too, as a file edited in place keeps its inode.
	id fileID
	// ifOlder replaces what is there only while its modification time is before srcMtime,
	// the source's as it is copied: the user chose to overwrite it if older.
	ifOlder  bool
	srcMtime time.Time
}

// Errors that name the file they are about, without a colon: "b appeared at the
// destination; nothing was overwritten".
var (
	errAppeared    = errors.New("appeared at the destination; nothing was overwritten")
	errDestChanged = errors.New("at the destination changed since the batch was planned; nothing was overwritten")
	errNotOlder    = errors.New("at the destination is no longer older than the source; nothing was overwritten")
)

var (
	errSameFile   = errors.New("destination is the same file as the source")
	errNotRegular = errors.New("not a regular file")
)

// nameFirst are the errors a line puts right after the file's name, without a colon.
var nameFirst = []error{
	errAppeared, errDestChanged, errNotOlder, errMountPoint,
	errLinkDangling, errLinkLoop, errLinkAncestor, errLinkDest, errLinkIntoCopy, errLinkMount,
}

// cancelError is a line of a batch's error saying the batch was cancelled. It is a
// context.Canceled, so that the job engine tells a cancelled job from a failed one,
// without the line saying so.
type cancelError struct{ msg string }

func (e cancelError) Error() string { return e.msg }
func (e cancelError) Unwrap() error { return context.Canceled }

// cancelLine is a cancelError of the formatted text.
func cancelLine(format string, args ...any) error {
	return cancelError{msg: fmt.Sprintf(format, args...)}
}

// isCancel reports whether err comes from a cancelled batch.
func isCancel(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// errIncomplete is returned for a directory some of whose entries failed; each failure is
// already a line of the batch's errors.
var errIncomplete = errors.New("not all of it was transferred")

// transferFiles copies or moves items into destDir: the clean ones without replacing
// anything, the ones chosen for overwriting only if they are still what the plan saw. It
// first checks that the batch fits in destDir, then keeps going after a failure, and
// returns one error line per file that was not transferred. Cancelling ctx stops it within
// a chunk of a file; see the top of this file for what a partial batch leaves.
// opts are the [copy] settings (see copy_options.go).
func transferFiles(ctx context.Context, items []transferItem, destDir string, move bool, opts copyOptions, prog progress) error {
	_, err := transferBatch(ctx, items, destDir, move, opts, prog)
	return err
}

// placedItem is an item of a batch that went through whole, as the batch left it: where
// it was, where it is now, and the identity of what the batch put there. Undo moves a
// moved item back only while what is at dst is still id.
type placedItem struct {
	src, dst string
	// id is what is at dst as the batch left it (its change time included): for a move on
	// one filesystem the source itself, renamed; across filesystems, and for a copy, the copy.
	id fileID
	// replaced: the user chose to overwrite what was at dst. Undoing the item does not bring
	// that back.
	replaced bool
	// srcDir is the identity of the folder src was in, as the move found it (its symlink
	// followed, if it is one, which srcDirLink says): undo moves the item back only into
	// that same folder, never into one put at its path since, nor through a link put there.
	srcDir     fileID
	srcDirLink bool
	// pending is the index in copier.pending of the journal of an item moved across
	// filesystems, which is done only once its sources are removed; -1 for the others.
	pending int
}

// batchResult is what a batch did, besides its errors (see transferBatch).
type batchResult struct {
	// placed are the items that went through whole, in the order of the batch: for a move,
	// only the items that are now entirely at their destination and gone from the source
	// (an item moved across filesystems whose source, or part of it, was kept is not one).
	placed []placedItem
	// merged counts the directories of a move merged into existing ones, in whole or in
	// part: not one item any more but their entries mixed with what was there, so never
	// in placed.
	merged int
	// notice is what the user should know though nothing failed: the copies whose owner
	// preserve_owner could not keep (see copier.ownerNotice).
	notice string
}

// transferBatch is transferFiles, and also returns what went through (see batchResult).
func transferBatch(ctx context.Context, items []transferItem, destDir string, move bool, opts copyOptions, prog progress) (batchResult, error) {
	c := &copier{ctx: ctx, prog: prog, opts: opts}
	counts, err := checkSpace(ctx, items, destDir, move, opts.follow)
	if isCancel(err) {
		c.cancelled(move, 0, len(items))
		return batchResult{}, errors.Join(c.errs...)
	} else if err != nil {
		return batchResult{}, err
	}
	var total treeCount
	for _, n := range counts {
		total.bytes += n.bytes
		total.files += n.files
	}
	prog.start(total.bytes*opts.byteFactor(), total.files)
	if opts.follow {
		c.holdsDest = dirsAbove(destDir)
	}

	for i, it := range items {
		if prog.wait(ctx) != nil { // Blocks while the job is paused
			c.cancelled(move, i, len(items))
			break
		}
		src := it.file
		if err := checkFileName(it.dstName()); err != nil { // Never a path to somewhere else
			c.fail(it.label(), err)
			continue
		}
		dst := filepath.Join(destDir, it.dstName())
		if err := checkTransfer(src, dst); err != nil {
			c.errs = append(c.errs, err)
			continue
		}
		if it.ifOlder {
			if err := checkOlder(src.Path, dst); err != nil {
				c.fail(it.label(), err)
				continue
			}
		}
		t := target{replace: it.replace, id: it.dstID, ifOlder: it.ifOlder, srcMtime: src.ModTime}
		var err error
		c.merged, c.followed = false, false
		pendingBefore := len(c.pending)
		if move {
			err = c.moveFile(src.Path, dst, src.Name, t, &counts[i])
		} else {
			err = c.copyEntry(src.Path, dst, src.Name, t)
		}
		if c.merged {
			c.mergedCount++
		}
		if isCancel(err) {
			if err != ctx.Err() {
				c.fail(src.Name, err) // Something went wrong besides
			}
			c.cancelled(move, i, len(items))
			break
		}
		switch {
		case err == nil:
			c.place(src, dst, it.replace, move, pendingBefore)
		case errors.Is(err, errIncomplete):
			if move {
				c.errs = append(c.errs, fmt.Errorf("%s: not all of it could be moved; what was not is still in the source", src.Name))
			}
		default:
			c.fail(it.label(), err)
		}
	}
	c.finishMoves()
	return batchResult{placed: c.placedItems(), merged: c.mergedCount, notice: c.ownerNotice()}, errors.Join(c.errs...)
}

// place records that src went through whole to dst; pendingBefore is how many journals
// were pending before it. It records nothing for a directory merged into an existing one,
// nor when what is at dst now is not what the item put there (another program was
// quicker), which undo would then take for it.
func (c *copier) place(src file, dst string, replaced, move bool, pendingBefore int) {
	if c.merged || move && c.followed { // A followed link's copy is not the link: see the top
		return
	}
	now := localID(dst, false)
	if !now.known() {
		return
	}
	p := placedItem{src: src.Path, dst: dst, id: now, replaced: replaced, pending: -1}
	if move {
		dir := filepath.Dir(src.Path)
		info, err := os.Lstat(dir)
		p.srcDirLink = err == nil && info.Mode()&fs.ModeSymlink != 0
		if p.srcDir = localID(dir, true); !p.srcDir.known() {
			return // Undo could not tell the folder is the same: it would refuse
		}
	}
	switch {
	case move && len(c.pending) > pendingBefore: // Copied across filesystems: one journal
		if j := c.pending[pendingBefore]; len(j) == 0 || !j[0].placed.id.same(now) {
			return
		}
		p.pending = pendingBefore
	case move: // Renamed: the source's own inode
		if src.ID.known() && !src.ID.same(now) {
			return
		}
	}
	c.placed = append(c.placed, p)
}

// placedItems returns the items recorded by place that are done: those moved across
// filesystems only if finishMoves removed all of their sources.
func (c *copier) placedItems() []placedItem {
	var done []placedItem
	for _, p := range c.placed {
		if p.pending >= 0 && (p.pending >= len(c.sourcesGone) || !c.sourcesGone[p.pending]) {
			continue
		}
		p.pending = -1
		done = append(done, p)
	}
	return done
}

// copier runs one batch through the tree: its context and progress, the failures so far,
// and what moves across filesystems copied, whose sources go once the batch is on disk.
type copier struct {
	ctx  context.Context
	prog progress
	errs []error // One line per file not transferred, each naming it

	// journal records what the item being moved across filesystems copies, while logging.
	// moveAcrossDevices sets both for one item at a time: it never nests, since copyEntry
	// never moves.
	logging bool
	journal []copied
	// pending holds the journals of the items copied across filesystems, and the source
	// directories of merges, whose sources finishMoves removes.
	pending [][]copied
	// flushers are open directories of the destination filesystems of moves across
	// filesystems, by device, opened before the first copy into each; finishMoves syncs and
	// closes them.
	flushers map[uint64]*os.File

	// placed are the items that went through, as place records them; merged says the item
	// being moved was merged into an existing directory, and sourcesGone, set by
	// finishMoves, whether each pending journal's sources were all removed.
	placed      []placedItem
	merged      bool
	mergedCount int
	sourcesGone []bool

	opts copyOptions
	// While following symlinks: copying are the directories being copied, outermost first
	// (by device and inode); writing the directories the batch creates or merges into;
	// holdsDest the destination directory and those above it. A link to any of them is not
	// followed. inTree counts the directories the entry being copied is in, followDepth the
	// followed links it is under (whose sources are never removed: keepSrc), and followed
	// says the item being transferred followed one.
	copying     map[fileKey]bool
	writing     map[fileKey]bool
	holdsDest   map[fileKey]bool
	inTree      int
	followDepth int
	followed    bool

	// ownersMissed are the copies, by destination, whose owner preserve_owner could not
	// keep, and are still there; ownerErr is the first reason that is not a lack of
	// permission.
	ownersMissed map[string]bool
	ownerErr     error
	buf          []byte // See buffer
}

// copied is an entry copied while moving an item across filesystems, or (with dst empty)
// the source directory of a merge, to remove once empty.
type copied struct {
	src, dst string
	name     string // src relative to the batch's directory, for messages
	dir      bool
	source   sourceState // A file's or symlink's source as it was copied
	bytes    int64       // Bytes copied, for a file
	// dstID is what the copy created at dst, so that a rollback removes only that; zero
	// when the copy replaced an existing entry (which is never rolled back) or for a merge.
	dstID fileID
	// placed is what the copy left at dst, created or replacing: a file's or symlink's
	// source is removed only while its copy is still that (see sourceState.matches).
	placed sourceState
	// mount is the mount of the source's directory as it was copied: a source is removed
	// only while its directory is still on it, never through a mount that appeared since.
	mount mountKey
	// keepSrc: src is what a followed symlink leads to, only read and never removed; the
	// entry is there so that a rollback removes its copy. The link itself is an entry of
	// its own, without keepSrc.
	keepSrc bool
}

// sourceState is a file as a move copied it or left it: a source is removed only while it
// and its copy are still so.
type sourceState struct {
	id     fileID // Including the change time
	size   int64
	mtime  time.Time
	stable bool // The file did not change while it was read (always so for a copy)
}

// stateOf describes the file at path as it is now; the zero sourceState if it cannot.
func stateOf(path string) sourceState {
	st, err := statx(path, false)
	if err != nil {
		return sourceState{}
	}
	return sourceState{id: statxID(st), size: int64(st.Size), mtime: statxMtime(st), stable: true}
}

// looseMtime is how far apart two modification times on a looseFS filesystem may be and
// still be taken for the same: FAT keeps them to 2 s.
const looseMtime = 2 * time.Second

// matches reports whether the file at path is still s (see the top of the file). loose is
// for a looseFS filesystem: only size and modification time count. linkGone says another
// name of the same inode was removed since, which changed its change time.
func (s sourceState) matches(path string, loose, linkGone bool) bool {
	now := stateOf(path)
	if !s.stable || !s.id.known() || !now.id.known() || now.size != s.size {
		return false
	}
	if loose {
		return now.mtime.Sub(s.mtime).Abs() < looseMtime
	}
	if !now.mtime.Equal(s.mtime) {
		return false
	}
	if linkGone {
		return now.id.same(s.id)
	}
	return now.id == s.id
}

// unchangedAt reports whether the file at path is still exactly s.
func (s sourceState) unchangedAt(path string) bool { return s.matches(path, false, false) }

// Filesystem types (statfs f_type) whose inode numbers and change times cannot be trusted
// to tell a file over time: see the top of the file.
var looseFS = map[int64]bool{
	0x4d44:     true, // MSDOS_SUPER_MAGIC: vfat, msdos
	0x2011bab0: true, // EXFAT_SUPER_MAGIC
	0x65735546: true, // FUSE_SUPER_MAGIC: exfat-fuse, ntfs-3g and others
}

// fsType returns the type (f_type) of the filesystem holding path. Tests swap it.
var fsType = func(path string) (int64, error) {
	var sf unix.Statfs_t
	if err := ignoringEINTR(func() error { return unix.Statfs(path, &sf) }); err != nil {
		return 0, err
	}
	return int64(sf.Type), nil
}

// fsKinds remembers, by directory, whether it is on a looseFS filesystem.
type fsKinds map[string]bool

// loose reports whether dir is on a looseFS filesystem. One it cannot tell is not.
func (k fsKinds) loose(dir string) bool {
	if v, ok := k[dir]; ok {
		return v
	}
	t, err := fsType(dir)
	k[dir] = err == nil && looseFS[t]
	return k[dir]
}

// fail records that the file name (relative to the batch's directory) was not transferred.
func (c *copier) fail(name string, err error) {
	if slices.ContainsFunc(nameFirst, func(e error) bool { return errors.Is(err, e) }) {
		c.errs = append(c.errs, fmt.Errorf("%s %w", name, err))
		return
	}
	c.errs = append(c.errs, fmt.Errorf("%s: %w", name, err))
}

// cancelled records that the batch was cancelled at its item i of n.
func (c *copier) cancelled(move bool, i, n int) {
	what := "copied files are kept"
	if move {
		what = "what was moved stays moved, the rest is still in the source"
	}
	c.errs = append(c.errs, cancelLine("%s cancelled: %s; %d of %d items not done", transferAction(move), what, n-i, n))
}

// record adds e to the journal while one is kept; created says the copy made e.dst rather
// than replacing what was there.
func (c *copier) record(e copied, created bool) {
	if !c.logging {
		return
	}
	e.placed = stateOf(e.dst)
	e.mount, _ = mountOfPath(filepath.Dir(e.src)) // Unknown, the source is kept (removeSources)
	e.keepSrc = c.followDepth > 0
	if created {
		e.dstID = e.placed.id
	}
	c.journal = append(c.journal, e)
}

// onMount returns an error if the directory at path is not on mount: it is a mount point,
// whose files a batch leaves alone.
func onMount(path string, mount mountKey) error {
	now, err := mountOfPath(path)
	if err != nil {
		return err
	}
	if otherMount(path, mount, now) != nil {
		return fmt.Errorf("%w; skipped", errMountPoint)
	}
	return nil
}

// copyEntry copies the file, symlink or directory src to dst. name is src relative to
// the batch's directory, for error lines and progress.
// What it found at src is what it copies: copyFile and copyDir refuse what is there by
// the time they open it if it is not the same file (errSourceChanged).
func (c *copier) copyEntry(src, dst, name string, t target) error {
	st, err := statx(src, false)
	if err != nil {
		return &fs.PathError{Op: "statx", Path: src, Err: err}
	}
	mode := statxMode(st.Mode)
	switch {
	case mode&fs.ModeSymlink != 0 && c.opts.follow:
		return c.followLink(src, dst, name, t, st)
	case mode&fs.ModeSymlink != 0:
		return c.copySymlink(src, dst, name, t, st)
	case mode.IsDir():
		return c.copyDir(src, dst, name, t, st)
	case mode.IsRegular():
		return c.copyFile(src, dst, name, t, st)
	default:
		return errNotRegular // Never opened: a FIFO would block, a device never end
	}
}

// errSourceChanged is a source that is no longer the file it was found to be when the
// copy opens it: replaced, or swapped for a symlink.
var errSourceChanged = errors.New("the source was replaced while it was being copied; it was not copied")

// openSource opens the file or directory src, found as chosen, for reading, without
// following a symlink in its last component, and returns it with what it is (fstat): its
// mode, owner and times are taken from it, never from the path again. It refuses with
// errSourceChanged what is not chosen's device and inode any more.
func openSource(src string, chosen *unix.Statx_t, flags int) (*os.File, *unix.Statx_t, error) {
	f, err := os.OpenFile(src, os.O_RDONLY|syscall.O_NOFOLLOW|flags, 0)
	if errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR) {
		return nil, nil, errSourceChanged // A symlink now (ENOTDIR with O_DIRECTORY), or a path changed on the way
	} else if err != nil {
		return nil, nil, err
	}
	st, err := fstatx(f)
	if err != nil {
		f.Close()
		return nil, nil, err
	}
	if statxKey(st) != statxKey(chosen) {
		f.Close()
		return nil, nil, errSourceChanged
	}
	return f, st, nil
}

// fstatx is statx of the open file f.
func fstatx(f *os.File) (*unix.Statx_t, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return nil, err
	}
	var st unix.Statx_t
	var serr error
	if err := rc.Control(func(fd uintptr) {
		serr = ignoringEINTR(func() error {
			return unix.Statx(int(fd), "", unix.AT_EMPTY_PATH, unix.STATX_BASIC_STATS|unix.STATX_BTIME, &st)
		})
	}); err != nil {
		return nil, err
	}
	if serr != nil {
		return nil, &fs.PathError{Op: "statx", Path: f.Name(), Err: serr}
	}
	return &st, nil
}

// mountOfFile is the mount of the open file f.
func mountOfFile(f *os.File) (mountKey, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return mountKey{}, err
	}
	var key mountKey
	var merr error
	if err := rc.Control(func(fd uintptr) { key, merr = mountOf(int(fd), "") }); err != nil {
		return mountKey{}, err
	}
	return key, merr
}

// copyFile copies the regular file src, found as chosen, to dst, keeping its mode and
// modification time, in chunks, stopping at the first chunk after ctx is cancelled. It
// copies src only while it is still chosen (openSource), and takes its mode, owner and
// times from the file it opened. It writes a temporary file next to dst and puts it in
// place whole (see place), so dst is either what it was or the whole new file, and the
// temporary file is removed on any failure. A replaced dst is a new file: owned by the
// user, without the old one's ACLs and xattrs; a symlink there is replaced rather than
// written through, and other hard links of it keep the old content.
func (c *copier) copyFile(src, dst, name string, t target, chosen *unix.Statx_t) (err error) {
	if !statxMode(chosen.Mode).IsRegular() { // Opening a FIFO would block, a device would never end
		return errNotRegular
	}
	// O_NONBLOCK: what is opened is checked only after the open, which on a FIFO swapped in
	// meanwhile would otherwise block.
	in, st, err := openSource(src, chosen, syscall.O_NONBLOCK)
	if err != nil {
		return err
	}
	defer in.Close()
	mode := statxMode(st.Mode)
	if !mode.IsRegular() {
		return errNotRegular
	}
	c.prog.current(name)

	// Not named after dst: a long name plus a suffix could exceed NAME_MAX.
	tmp, err := os.CreateTemp(filepath.Dir(dst), ".twin-copy-*")
	if err != nil {
		return err
	}
	var written, verified int64
	defer func() {
		if err != nil {
			tmp.Close()
			c.prog.addBytes(-written - verified)
			if rmErr := os.Remove(tmp.Name()); rmErr != nil {
				err = fmt.Errorf("%w; removing the temporary file: %w", err, rmErr)
			}
		}
	}()

	var sum hash.Hash
	if c.opts.verify {
		// Read here rather than by the kernel (copy_file_range), so that it can be hashed.
		sum = sha256.New()
		written, err = c.readChunks(in, func(b []byte) error {
			sum.Write(b) // A hash.Hash never fails
			_, err := tmp.Write(b)
			return err
		})
		if err != nil {
			return err
		}
	} else {
		for {
			if err = c.prog.wait(c.ctx); err != nil {
				return err
			}
			// CopyN of an *os.File lets the kernel copy (copy_file_range, a reflink where the
			// filesystem has them), a chunk at a time.
			n, cerr := io.CopyN(tmp, in, copyChunk)
			written += n
			c.prog.addBytes(n)
			if cerr == io.EOF {
				break
			}
			if cerr != nil {
				err = cerr
				return err
			}
		}
	}
	after, err := fstatx(in)
	if err != nil {
		return err
	}
	uidKept, gidKept, ownerMissed := c.keepFileOwner(tmp, st) // Before the mode: a chown clears setuid
	if err = tmp.Chmod(keptMode(mode, uidKept, gidKept)); err != nil {
		return err
	}
	if t.replace || c.logging || c.opts.verify {
		// On disk before the old file is let go, so that a crash leaves one of the two; for a
		// move, before its source goes, and with its own write errors (see the top of the
		// file); for verify, so that it reads back what is on disk. A directory sync after
		// the rename would only make the choice durable, not safer.
		if err = syncFile(tmp); err != nil {
			return err
		}
	}
	if c.opts.verify {
		verified, err = c.verifyCopy(tmp, name, written, sum.Sum(nil))
		if err != nil {
			return err
		}
	}
	if err = tmp.Close(); err != nil { // Delayed write errors surface here
		return err
	}
	if err = os.Chtimes(tmp.Name(), time.Time{}, statxMtime(st)); err != nil {
		return err
	}
	if err = c.ctx.Err(); err != nil {
		return err
	}
	t.srcMtime = statxMtime(st) // The time of what was copied, which the copy gets
	created, err := place(tmp.Name(), dst, t)
	if err != nil {
		return err
	}
	c.prog.addFiles(1)
	c.ownerMissed(dst, ownerMissed)
	source := sourceState{
		id: statxID(st), size: written, mtime: statxMtime(st),
		stable: int64(after.Size) == written && statxMtime(after).Equal(statxMtime(st)),
	}
	c.record(copied{src: src, dst: dst, name: name, source: source, bytes: written + verified}, created)
	return nil
}

// checkTarget looks at what is at dst right before it is replaced as t allows: whether
// there is anything, and its type. If t.ifOlder and what is there is not older than
// t.srcMtime, the error is errNotOlder; if t.id is known and what is there is no longer
// that file, or was changed since (its change time, even where the birth time tells the
// file apart: an edit in place keeps the inode), the error is errDestChanged.
func checkTarget(dst string, t target) (exists bool, mode fs.FileMode, err error) {
	now, err := statx(dst, false)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return false, 0, nil
	case err != nil:
		return false, 0, err
	case t.ifOlder && !statxMtime(now).Before(t.srcMtime):
		return true, 0, errNotOlder
	}
	if id := statxID(now); t.id.known() && (!stillUnchanged(t.id, id) || t.id.ctime != 0 && id.ctime != t.id.ctime) {
		return true, 0, errDestChanged
	}
	return true, statxMode(now.Mode), nil
}

// place renames tmp, which this batch created next to dst, to dst, and reports whether it
// created dst rather than replacing something. Unless t allows replacing, dst is only
// created: if something is there, it is kept and the error is errAppeared. When replacing,
// what is there must still be t.id (see checkTarget); between that check and the rename is
// the one instant left in which another program's file could be replaced. A dst that is
// gone by then is created.
func place(tmp, dst string, t target) (created bool, err error) {
	if t.replace {
		exists, _, err := checkTarget(dst, t)
		if err != nil {
			return false, err
		}
		if exists {
			return false, os.Rename(tmp, dst)
		}
	}
	return true, renameNoReplace(tmp, dst)
}

// renameat2 is renameat2(2) on paths. Tests swap it to simulate a filesystem that does not
// support RENAME_NOREPLACE.
var renameat2 = func(oldpath, newpath string, flags uint) error {
	return ignoringEINTR(func() error {
		return unix.Renameat2(unix.AT_FDCWD, oldpath, unix.AT_FDCWD, newpath, flags)
	})
}

// renameNoReplace renames oldpath to newpath only if nothing is at newpath; if something is,
// it stays and the error is errAppeared. On a filesystem without RENAME_NOREPLACE it
// reserves newpath first (see renameIntoReservation), never replacing silently.
func renameNoReplace(oldpath, newpath string) error {
	err := renameat2(oldpath, newpath, unix.RENAME_NOREPLACE)
	if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) || errors.Is(err, unix.EOPNOTSUPP) {
		err = renameIntoReservation(oldpath, newpath)
	} else if err != nil {
		err = &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	if errors.Is(err, unix.EEXIST) {
		return errAppeared
	}
	return err
}

// renameIntoReservation renames oldpath to newpath without replacing anything, where
// renameat2 cannot: it creates newpath exclusively (an empty file, or an empty directory
// for a directory), which fails if anything is there, then renames oldpath over this
// placeholder of its own. If the rename fails, the placeholder is removed, if it is still
// the one it made. While it runs, another program may see the empty placeholder.
func renameIntoReservation(oldpath, newpath string) error {
	info, err := os.Lstat(oldpath)
	if err != nil {
		return err
	}
	if info.IsDir() {
		err = os.Mkdir(newpath, 0700)
	} else {
		var f *os.File
		if f, err = os.OpenFile(newpath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); err == nil {
			err = f.Close()
		}
	}
	if err != nil {
		return err
	}
	reserved := localID(newpath, false)
	// Not os.Rename, which refuses any existing directory at newpath.
	if err = ignoringEINTR(func() error { return unix.Rename(oldpath, newpath) }); err != nil {
		err = &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
	}
	if err != nil && reserved.known() && localID(newpath, false) == reserved {
		if rmErr := os.Remove(newpath); rmErr != nil {
			err = fmt.Errorf("%w; removing the placeholder: %w", err, rmErr)
		}
	}
	return err
}

// refuseSameFile returns errSameFile if writing the entry src (a symlink if link) over
// dst, in a directory being merged, would write it over itself: a hard link, a symlink in
// the source pointing at dst, or one at dst pointing at the source. The top of a batch
// has the same check in checkTransfer.
func refuseSameFile(src, dst string, link bool) error {
	if sameFile(file{Path: src, IsSymlink: link}, dst) {
		return errSameFile
	}
	return nil
}

// copyDir copies the directory src to dst: into a new directory, which gets the mode and
// modification time of src, or, when t allows replacing and dst is a directory, merged
// into it, replacing its entries of the same names. It goes on after an entry fails,
// records each failure, and returns errIncomplete; the entries copied stay. src is read
// before anything is created, so an unreadable directory leaves nothing behind. As for a
// file, src is read only while it is still chosen (openSource), and its mode, times and
// mount are those of the directory opened.
func (c *copier) copyDir(src, dst, name string, t target, chosen *unix.Statx_t) error {
	dir, st, err := openSource(src, chosen, syscall.O_DIRECTORY)
	if err != nil {
		return err
	}
	entries, err := dir.ReadDir(-1)
	if err == nil {
		slices.SortFunc(entries, func(a, b fs.DirEntry) int { return strings.Compare(a.Name(), b.Name()) })
	}
	mount, mountErr := mountOfFile(dir)
	dir.Close()
	if err != nil {
		return err
	}
	if mountErr != nil {
		return mountErr
	}
	if c.opts.follow {
		// Reached again through links some other way than refuseFollow saw: never forever.
		if key := statxKey(st); c.copying[key] || c.writing[key] || c.holdsDest[key] {
			return errFolderAgain
		}
	}
	created, err := makeDir(dst, t)
	if err != nil {
		return err
	}
	c.record(copied{src: src, dst: dst, name: name, dir: true}, created)
	if c.opts.follow {
		defer c.enter(statxKey(st), dst)()
	}

	// Entries of a new directory are created; those of a merge replace what is there.
	inner := target{replace: !created}
	incomplete := false
	c.inTree++
	defer func() { c.inTree-- }()
	for _, entry := range entries {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		entryName := filepath.Join(name, entry.Name())
		entrySrc, entryDst := filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())
		var err error
		if entry.IsDir() { // Never into another mount, as cp -x
			err = onMount(entrySrc, mount)
		}
		if err == nil && inner.replace { // Something may be there already
			err = refuseSameFile(entrySrc, entryDst, entry.Type()&fs.ModeSymlink != 0)
		}
		if err == nil {
			err = c.copyEntry(entrySrc, entryDst, entryName, inner)
		}
		switch {
		case err == nil:
		case isCancel(err):
			return err
		case errors.Is(err, errIncomplete):
			incomplete = true
		default:
			c.fail(entryName, err)
			incomplete = true
		}
	}
	if created {
		uidKept, gidKept, missed := c.keepPathOwner(dst, st) // Before the mode: a chown clears setgid
		if err := os.Chmod(dst, keptMode(statxMode(st.Mode), uidKept, gidKept)); err != nil {
			return err
		}
		c.ownerMissed(dst, missed)
		// Last, since adding the entries above updated the modification time.
		if err := os.Chtimes(dst, time.Time{}, statxMtime(st)); err != nil {
			return err
		}
	}
	if incomplete {
		return errIncomplete
	}
	return nil
}

// makeDir makes the directory dst, owner-writable while it is filled so that a read-only
// source can be copied, and reports whether it did. When t allows replacing, an existing
// directory (not a symlink to one, which would merge into wherever it points) that is
// still t.id is used instead.
func makeDir(dst string, t target) (created bool, err error) {
	if t.replace {
		exists, mode, err := checkTarget(dst, t)
		if err != nil {
			return false, err
		}
		if exists {
			if !mode.IsDir() {
				return false, fmt.Errorf("destination is a %s, not a directory", modeKind(mode))
			}
			return false, nil
		}
	}
	if err := os.Mkdir(dst, 0700); err != nil {
		if errors.Is(err, fs.ErrExist) {
			return false, errAppeared
		}
		return false, err
	}
	return true, nil
}

// modeKind names the type of a file in a message.
func modeKind(mode fs.FileMode) string {
	switch {
	case mode&fs.ModeSymlink != 0:
		return "symlink"
	case mode.IsDir():
		return "directory"
	case mode.IsRegular():
		return "file"
	default:
		return "special file"
	}
}

// copySymlink recreates the symlink src at dst with the same target: created next to dst
// and put in place by place, so like a file, it replaces dst only when t allows it, and
// never writes through a link at dst. st is the link as copyEntry found it.
func (c *copier) copySymlink(src, dst, name string, t target, st *unix.Statx_t) (err error) {
	linkTarget, err := os.Readlink(src)
	if err != nil {
		return err
	}
	c.prog.current(name)
	tmp, err := tempSymlink(linkTarget, filepath.Dir(dst))
	if err != nil {
		return err
	}
	_, _, missed := c.keepPathOwner(tmp, st)
	t.srcMtime = statxMtime(st)
	created, err := place(tmp, dst, t)
	if err != nil {
		if rmErr := os.Remove(tmp); rmErr != nil {
			err = fmt.Errorf("%w; removing the temporary link: %w", err, rmErr)
		}
		return err
	}
	c.prog.addFiles(1)
	c.ownerMissed(dst, missed)
	source := sourceState{id: statxID(st), size: int64(st.Size), mtime: statxMtime(st), stable: true}
	c.record(copied{src: src, dst: dst, name: name, source: source}, created)
	return nil
}

// tempSymlink creates a symlink to linkTarget under a new temporary name in dir.
func tempSymlink(linkTarget, dir string) (string, error) {
	for range 100 {
		path := filepath.Join(dir, ".twin-copy-"+rand.Text()[:12])
		err := os.Symlink(linkTarget, path)
		if !errors.Is(err, fs.ErrExist) {
			return path, err
		}
	}
	return "", fmt.Errorf("%s: no free temporary name", dir)
}

// moveRename is the rename of a move, replacing what is at newpath or not. Tests swap it
// to simulate a move across filesystems.
var moveRename = func(oldpath, newpath string, replace bool) error {
	if replace {
		return os.Rename(oldpath, newpath)
	}
	return renameNoReplace(oldpath, newpath)
}

// moveFile moves src to dst, by a rename where it can; count is what src holds, if known
// (it is measured after the rename otherwise). A directory moved onto an existing
// directory the user chose to overwrite is merged into it entry by entry. Across
// filesystems, where rename fails with EXDEV, it copies (see moveAcrossDevices).
func (c *copier) moveFile(src, dst, name string, t target, count *treeCount) error {
	c.prog.current(name)
	if t.ifOlder { // The source as it is renamed
		st, err := statx(src, false)
		if err != nil {
			return err
		}
		t.srcMtime = statxMtime(st)
	}
	if t.replace {
		exists, _, err := checkTarget(dst, t)
		if err != nil {
			return err
		}
		t.replace = exists // Gone since the plan: create it, replacing nothing
	}
	err := moveRename(src, dst, t.replace)
	if err == nil {
		if count == nil {
			n := treeSize(c.ctx, dst)
			count = &n
		}
		c.prog.addBytes(count.bytes * c.opts.byteFactor()) // As the totals count them
		c.prog.addFiles(count.files)
		return nil
	}
	if errors.Is(err, errAppeared) {
		return err
	}
	srcInfo, statErr := os.Lstat(src)
	if statErr != nil {
		return err
	}
	dstInfo, statErr := os.Lstat(dst)
	dstIsDir := statErr == nil && dstInfo.IsDir()
	// Rename refuses to replace a non-empty directory, and cannot cross filesystems.
	mergeable := errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.EXDEV)
	if t.replace && mergeable && srcInfo.IsDir() && dstIsDir {
		return c.mergeDir(src, dst, name)
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	return c.moveAcrossDevices(src, dst, name, t)
}

// mergeDir moves every entry of the directory src into the existing directory dst,
// replacing entries of the same names (but never one that is the same file as its source).
// It goes on after an entry fails; what failed stays in src. Once every entry is moved,
// src is removed with the sources of the batch (see finishMoves), if it is empty by then.
func (c *copier) mergeDir(src, dst, name string) error {
	c.merged = true // Not one item any more, even in part: see transferBatch
	mount, err := mountOfPath(src)
	if err != nil {
		return err
	}
	if c.opts.follow {
		if st, err := statx(src, false); err == nil {
			defer c.enter(statxKey(st), dst)()
		}
	}
	c.inTree++ // Its entries are not items the user picked
	defer func() { c.inTree-- }()
	entries, err := os.ReadDir(src)
	if err != nil {
		return err
	}
	incomplete := false
	for _, entry := range entries {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		entryName := filepath.Join(name, entry.Name())
		entrySrc, entryDst := filepath.Join(src, entry.Name()), filepath.Join(dst, entry.Name())
		var err error
		if entry.IsDir() { // Never another mount's files
			err = onMount(entrySrc, mount)
		}
		if err == nil {
			err = refuseSameFile(entrySrc, entryDst, entry.Type()&fs.ModeSymlink != 0)
		}
		if err == nil {
			err = c.moveFile(entrySrc, entryDst, entryName, target{replace: true}, nil)
		}
		switch {
		case err == nil:
		case isCancel(err):
			return err
		case errors.Is(err, errIncomplete):
			incomplete = true
		default:
			c.fail(entryName, err)
			incomplete = true
		}
	}
	if incomplete {
		return errIncomplete
	}
	c.pending = append(c.pending, []copied{{src: src, dir: true}})
	return nil
}

// moveAcrossDevices copies src to dst on another filesystem. If any part of the copy
// fails, or the batch is cancelled, it removes what it created at dst again and keeps the
// source whole; otherwise the source is removed at the end of the batch (see finishMoves).
func (c *copier) moveAcrossDevices(src, dst, name string, t target) error {
	// A mounted drive is never moved by copying it and emptying it: its mount point would
	// be left, emptied, and what was on the drive be removed.
	parent, err := mountOfPath(filepath.Dir(src))
	if err != nil {
		return err
	}
	if err := onMount(src, parent); err != nil {
		return err
	}
	if err := c.openFlusher(filepath.Dir(dst)); err != nil {
		return err
	}
	c.logging, c.journal = true, nil
	defer func() { c.logging, c.journal = false, nil }()

	if err := c.copyEntry(src, dst, name, t); err != nil {
		c.rollback([][]copied{c.journal})
		return err
	}
	c.pending = append(c.pending, c.journal)
	return nil
}

// syncFile flushes a file to disk, and syncFS the filesystem of an open directory. Tests
// swap them to simulate a failure.
var (
	syncFile = (*os.File).Sync
	syncFS   = func(dir *os.File) error {
		return ignoringEINTR(func() error { return unix.Syncfs(int(dir.Fd())) })
	}
)

// openFlusher opens dir, unless a directory of its filesystem is open already, for
// finishMoves to flush: before anything is copied into it, so that the flush reports every
// write-back error of the batch there.
func (c *copier) openFlusher(dir string) error {
	var st unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Stat(dir, &st) }); err != nil {
		return &fs.PathError{Op: "stat", Path: dir, Err: err}
	}
	if _, ok := c.flushers[st.Dev]; ok {
		return nil
	}
	f, err := os.Open(dir)
	if err != nil {
		return err
	}
	if c.flushers == nil {
		c.flushers = make(map[uint64]*os.File)
	}
	c.flushers[st.Dev] = f
	return nil
}

// finishMoves ends the moves of the batch across filesystems: it flushes each destination
// filesystem once, then removes the sources that were copied. If a flush fails, the
// copies are rolled back instead, and every source kept.
func (c *copier) finishMoves() {
	defer func() {
		for _, f := range c.flushers {
			f.Close()
		}
		c.flushers = nil
	}()
	if len(c.pending) == 0 {
		return
	}
	for _, f := range c.flushers {
		if err := syncFS(f); err != nil {
			c.errs = append(c.errs, fmt.Errorf("flushing the copies in %s to disk failed (%w); they are removed again and every source is kept", f.Name(), err))
			c.rollback(c.pending)
			return
		}
	}
	c.sourcesGone = c.removeSources(c.pending)
}

// unlocked makes directories owner-writable so that their entries can be removed, and
// puts back the mode of those that are still there afterwards (restore).
type unlocked map[string]fs.FileMode // The mode to put back; 0 if there is none to

// open makes dir writable, if it is not.
func (u unlocked) open(dir string) {
	if _, ok := u[dir]; ok {
		return
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0300 == 0300 {
		u[dir] = 0
		return
	}
	u[dir] = info.Mode()                // Never 0: it has ModeDir
	_ = os.Chmod(dir, info.Mode()|0300) // Removing its entries reports a failure
}

// restore puts back the modes of the directories open changed that are still there.
func (u unlocked) restore() {
	for dir, mode := range u {
		if info, err := os.Lstat(dir); mode != 0 && err == nil && info.IsDir() {
			_ = os.Chmod(dir, mode) // Best effort: the directory is kept either way
		}
	}
}

// rmdir removes the empty directory path, and never anything else that took its place.
func rmdir(path string) error {
	if err := ignoringEINTR(func() error { return unix.Rmdir(path) }); err != nil {
		return &fs.PathError{Op: "rmdir", Path: path, Err: err}
	}
	return nil
}

// rollback removes, newest first, what the journals say a move created at its
// destination, only while it is still what it created: a file with the same identity and
// change time (not one another program wrote to since), a directory only if empty. The
// bytes and files of the copies removed are taken back from the progress. Each failure is
// a line of the batch's errors.
func (c *copier) rollback(journals [][]copied) {
	ours := func(e copied) bool {
		if !e.dstID.known() {
			return false // Replaced an existing entry, which is never rolled back
		}
		now := localID(e.dst, false)
		if e.dir {
			return e.dstID.same(now) // Its change time moved as entries were added
		}
		return e.dstID == now
	}
	created := make(map[string]bool)
	for _, j := range journals {
		for _, e := range j {
			if e.dir && ours(e) {
				created[e.dst] = true
			}
		}
	}
	dirs := make(unlocked)
	defer dirs.restore()
	for _, j := range slices.Backward(journals) {
		for _, e := range slices.Backward(j) {
			if e.dst == "" || !ours(e) {
				continue
			}
			if parent := filepath.Dir(e.dst); created[parent] {
				dirs.open(parent) // A read-only directory copied: it must be emptied
			}
			var err error
			if e.dir {
				err = rmdir(e.dst)
			} else {
				err = os.Remove(e.dst)
			}
			if err != nil {
				c.errs = append(c.errs, fmt.Errorf("removing the partial copy: %w", err))
				continue
			}
			delete(c.ownersMissed, e.dst) // Not a copy any more
			if !e.dir {
				c.prog.addBytes(-e.bytes)
				c.prog.addFiles(-1)
			}
		}
	}
}

// removeSources removes the sources the journals say were copied, newest first of each: a
// file or link only if it is still exactly as it was copied, a directory only if it is
// empty by then. A read-only source directory is made writable right before its entries
// go, and gets its mode back if it is kept. Each source kept is a line of the batch's
// errors; a directory kept only because something in it was is not another line. It
// reports, for each journal, whether every source in it was removed.
func (c *copier) removeSources(journals [][]copied) (gone []bool) {
	journaled := make(map[string]bool)
	for _, j := range journals {
		for _, e := range j {
			if e.dir && !e.keepSrc {
				journaled[e.src] = true
			}
		}
	}
	dirs := make(unlocked)
	defer dirs.restore()
	holdsKept := make(map[string]bool) // Directories with an entry that is kept
	report := func(e copied, err error) {
		holdsKept[filepath.Dir(e.src)] = true
		if e.dir && holdsKept[e.src] && errors.Is(err, unix.ENOTEMPTY) {
			return // What is in it was reported
		}
		c.errs = append(c.errs, err)
	}
	kinds := make(fsKinds)
	removed := make(map[[2]uint64]bool) // Device and inode of the sources removed
	gone = make([]bool, len(journals))
	for i, j := range journals {
		allGone := true
		keep := func(e copied, err error) {
			allGone = false
			report(e, err)
		}
		for _, e := range slices.Backward(j) {
			if e.keepSrc { // What a followed link leads to: only read
				continue
			}
			if parent := filepath.Dir(e.src); journaled[parent] {
				dirs.open(parent)
			}
			if e.dir {
				if err := rmdir(e.src); err != nil {
					keep(e, fmt.Errorf("could not remove the source directory: %w", err))
				}
				continue
			}
			if !e.placed.matches(e.dst, kinds.loose(filepath.Dir(e.dst)), false) {
				keep(e, fmt.Errorf("%s: the copy at the destination changed or is gone; the source was kept", e.name))
				continue
			}
			if now, err := mountOfPath(filepath.Dir(e.src)); err != nil || now != e.mount {
				keep(e, fmt.Errorf("%s: its directory is on another mount than when it was copied; the source was kept", e.src))
				continue
			}
			inode := [2]uint64{e.source.id.dev, e.source.id.ino}
			if !e.source.matches(e.src, kinds.loose(filepath.Dir(e.src)), removed[inode]) {
				keep(e, fmt.Errorf("%s changed while it was moved; it is kept, and %s may be the older version", e.src, e.dst))
				continue
			}
			if err := os.Remove(e.src); err != nil {
				keep(e, fmt.Errorf("copied to %s, but could not remove the source: %w", e.dst, err))
				continue
			}
			removed[inode] = true
		}
		gone[i] = allGone
	}
	return gone
}

// statfs is statfs(2); tests swap it to simulate a full destination.
var statfs = func(path string, buf *unix.Statfs_t) error {
	return ignoringEINTR(func() error { return unix.Statfs(path, buf) })
}

// treeCount is what a tree holds: the bytes of its regular files, and the number of its
// regular files and symlinks.
type treeCount struct {
	bytes, files int64
}

// checkSpace measures each item and returns an error if the batch does not fit in the
// free space of destDir; with follow, what the symlinks in it lead to as well
// (followedSize), except in items a move renames. Items a move renames on their own
// filesystem take no space and are not counted for it. A file being overwritten is counted in full, since its new copy
// is written before the old one goes. A filesystem that reports no size is not checked.
func checkSpace(ctx context.Context, items []transferItem, destDir string, move, follow bool) ([]treeCount, error) {
	var dirStat unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Stat(destDir, &dirStat) }); err != nil {
		return nil, fmt.Errorf("%s: %w", transferAction(move), &fs.PathError{Op: "stat", Path: destDir, Err: err})
	}
	counts := make([]treeCount, len(items))
	var need int64
	for i, it := range items {
		if move {
			var st unix.Stat_t
			err := ignoringEINTR(func() error { return unix.Lstat(it.file.Path, &st) })
			if err == nil && st.Dev == dirStat.Dev {
				counts[i] = treeSize(ctx, it.file.Path) // Renamed: links and all
				continue
			}
		}
		if follow {
			counts[i] = followedSize(ctx, it.file.Path)
		} else {
			counts[i] = treeSize(ctx, it.file.Path)
		}
		need += counts[i].bytes
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if need == 0 {
		return counts, nil
	}
	var sf unix.Statfs_t
	if err := statfs(destDir, &sf); err != nil {
		return nil, fmt.Errorf("%s: checking the free space in %s: %w", transferAction(move), destDir, err)
	}
	if free := freeBytes(&sf); free >= 0 && need > free {
		return nil, fmt.Errorf("%s: %s does not have room for this: it needs %s, and %s is free; nothing was %s",
			transferAction(move), destDir, byteCount(need), byteCount(free), transferred(move))
	}
	return counts, nil
}

// freeBytes is the space an unprivileged user may still fill on the filesystem sf
// describes, or -1 if it does not tell. Free blocks are counted in fragments (f_frsize),
// which older kernels leave at 0, and then in blocks (f_bsize).
func freeBytes(sf *unix.Statfs_t) int64 {
	unit := int64(sf.Frsize)
	if unit <= 0 {
		unit = int64(sf.Bsize)
	}
	if sf.Blocks == 0 || unit <= 0 {
		return -1
	}
	if sf.Bavail > uint64(math.MaxInt64/unit) {
		return math.MaxInt64
	}
	return int64(sf.Bavail) * unit
}

// treeSize measures what is at path: the file itself, or what is under the directory,
// without following symlinks. What cannot be read counts as nothing; the copy reports it.
func treeSize(ctx context.Context, path string) treeCount {
	var n treeCount
	root, rootErr := mountOfPath(path)
	_ = filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return nil // Best effort: an unreadable entry fails the copy, which reports it
		}
		if d.IsDir() && p != path && rootErr == nil && onMount(p, root) != nil {
			return fs.SkipDir // Not copied (see copyDir)
		}
		switch {
		case d.Type().IsRegular():
			if info, err := d.Info(); err == nil {
				n.bytes += info.Size()
			}
			n.files++
		case d.Type()&fs.ModeSymlink != 0:
			n.files++
		}
		return nil
	})
	return n
}

// transferred says what happened to a file of a copy or a move: "copied", "moved".
func transferred(move bool) string {
	if move {
		return "moved"
	}
	return "copied"
}

// byteCount spells n bytes for a message: "512 B", "1.5 MiB".
func byteCount(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit && exp < 5; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}
