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
// Every tree is walked by file descriptor (see fdwalk.go): the folder of the items and the
// destination are opened by path, everything under them relative to them, never following
// a symlink, so a folder of either tree swapped for a symlink or another folder while the
// batch runs is never read, written, merged or removed through. The sources of a move
// across filesystems are removed, and its copies rolled back, through their folders opened
// again from the top and checked at every level to be the ones walked: a source whose
// folder was swapped since is kept, and said so.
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
	// existing is what the plan found at the destination, for a destination with no
	// identity to check by (an upload: upload.go compares its type, mode, size and time).
	existing file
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

// checkOlder returns errNotOlder unless what is at dstName in dst now is older than name
// in src now, for an item to overwrite only if older. A destination that is gone is no
// reason to refuse: the item then creates it.
func checkOlder(src *dirHandle, name string, dst *dirHandle, dstName string) error {
	srcSt, err := statIn(src, name)
	if err != nil {
		return err
	}
	dstSt, err := statxAt(dst.fd(), dstName)
	switch {
	case errors.Is(err, unix.ENOENT):
		return nil
	case err != nil:
		return &fs.PathError{Op: "statx", Path: dst.join(dstName), Err: err}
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
	// mine are the entries the batch created so far (device and inode: copies, links,
	// folders made), which it never replaces or merges into: on a case-insensitive
	// filesystem "A" and "a" of one source folder are one entry at the destination, and the
	// second would replace the first (errAlias). Nil checks nothing.
	mine map[fileKey]bool
	// moved are the entries a move renamed into place, with the folder and name each went
	// to. Such an inode may have had other names at the destination before (a hard link of
	// the source there), which a merge replaces as before; only a name that is the same as
	// the one it was renamed to but for case, in the same folder, is that entry again.
	moved map[fileKey][]placedName
}

// placedName is a name an entry was renamed to, in the folder dir.
type placedName struct {
	dir  fileKey
	name string
}

// alias reports whether what is at name in the folder dir, now (key), is an entry the batch
// put in place under another name: errAlias.
func (t target) alias(key, dir fileKey, name string) bool {
	if t.mine[key] {
		return true
	}
	for _, p := range t.moved[key] {
		if p.dir == dir && strings.EqualFold(p.name, name) {
			return true
		}
	}
	return false
}

// Errors that name the file they are about, without a colon: "b appeared at the
// destination; nothing was overwritten".
var (
	errAppeared    = errors.New("appeared at the destination; nothing was overwritten")
	errDestChanged = errors.New("at the destination changed since the batch was planned; nothing was overwritten")
	errNotOlder    = errors.New("at the destination is no longer older than the source; nothing was overwritten")
	errAlias       = errors.New("at the destination is what this batch wrote under another name (a case-insensitive filesystem?); nothing was overwritten")
)

var (
	errSameFile   = errors.New("destination is the same file as the source")
	errNotRegular = errors.New("not a regular file")
)

// nameFirst are the errors a line puts right after the file's name, without a colon.
var nameFirst = []error{
	errAppeared, errDestChanged, errNotOlder, errAlias, errMountPoint, errCopyReplaced,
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
	return transferBatchInto(ctx, items, destDir, fileID{}, move, opts, prog)
}

// transferBatchInto is transferBatch into the folder at destDir only if it is destID, when
// that is known: undo moves items back only into the folder they left. Each tree is walked
// by descriptor (see fdwalk.go): the destination folder and the folder of each item are
// opened once, by path, and everything below them relative to them.
func transferBatchInto(ctx context.Context, items []transferItem, destDir string, destID fileID, move bool, opts copyOptions, prog progress) (batchResult, error) {
	dst, dstSt, err := openTop(destDir)
	if err != nil {
		return batchResult{}, fmt.Errorf("%s: %w", transferAction(move), err)
	}
	defer dst.close()
	if destID.known() && !destID.same(statxID(dstSt)) {
		return batchResult{}, fmt.Errorf("%s: %s %w; nothing was %s", transferAction(move), destDir, errDestReplaced, transferred(move))
	}
	return transferBatchAt(ctx, items, dst, move, opts, prog)
}

// transferBatchAt is transferBatch into the open folder dst, a top (see fdwalk.go), which
// the caller checked and closes.
func transferBatchAt(ctx context.Context, items []transferItem, dst *dirHandle, move bool, opts copyOptions, prog progress) (batchResult, error) {
	destDir := dst.path()
	c := &copier{ctx: ctx, prog: prog, opts: opts, writing: map[fileKey]bool{dst.node.key: true}, mine: map[fileKey]bool{}, moved: map[fileKey][]placedName{}}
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
			c.cancelled(move, i, len(items))
			break
		}
		src := it.file
		if err := checkFileName(it.dstName()); err != nil { // Never a path to somewhere else
			c.fail(it.label(), err)
			continue
		}
		if n := names[it.dstName()]; n > 1 { // planBatch refuses them; never one over the other
			c.errs = append(c.errs, errSameName(it.dstName(), n))
			continue
		}
		dstPath := filepath.Join(destDir, it.dstName())
		if err := checkTransfer(src, dstPath); err != nil {
			c.errs = append(c.errs, err)
			continue
		}
		dir, name := filepath.Dir(src.Path), filepath.Base(src.Path)
		top, ok := tops[dir]
		if !ok {
			if top, _, err = openTop(dir); err != nil {
				c.fail(it.label(), err)
				continue
			}
			tops[dir] = top
		}
		// The folder opened holds the file listed, which the batch then reaches through it.
		if src.ID.known() && !stillUnchanged(src.ID, idAt(top.fd(), name)) {
			c.errs = append(c.errs, changedSinceListed(src.Name))
			continue
		}
		if it.ifOlder {
			if err := checkOlder(top, name, dst, it.dstName()); err != nil {
				c.fail(it.label(), err)
				continue
			}
		}
		t := target{replace: it.replace, id: it.dstID, ifOlder: it.ifOlder, srcMtime: src.ModTime, mine: c.mine, moved: c.moved}
		var err error
		c.merged, c.followed = false, false
		pendingBefore := len(c.pending)
		if move {
			err = c.moveFile(top, name, dst, it.dstName(), src.Name, t, &counts[i])
		} else {
			err = c.copyEntry(top, name, dst, it.dstName(), src.Name, t, nil)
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
			c.place(src, dstPath, it.replace, move, pendingBefore)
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
	// writing are the directories the batch creates or merges into, and its destination,
	// by device and inode: a source directory that is one of them (a destination inside the
	// source, reached through a bind mount, say) is never copied, which would copy the copy
	// forever (errFolderAgain). While following symlinks: copying are the directories being
	// copied, outermost first; holdsDest the destination directory and those above it. A link
	// to any of them is not followed. inTree counts the directories the entry being copied is
	// in (its depth, see descend), followDepth the followed links it is under (whose sources
	// are never removed: keepSrc), and followed says the item being transferred followed one.
	copying     map[fileKey]bool
	writing     map[fileKey]bool
	holdsDest   map[fileKey]bool
	inTree      int
	followDepth int
	followed    bool

	// ownersMissed are the copies, by destination, whose owner preserve_owner could not
	// keep, and are still there; ownerErr is the first reason that is not a lack of
	// permission.
	// mine and moved are the entries the batch put in place, which it never replaces under
	// another name (see target).
	mine  map[fileKey]bool
	moved map[fileKey][]placedName

	ownersMissed map[string]bool
	ownerErr     error
	buf          []byte // See buffer
}

// copied is an entry copied while moving an item across filesystems, or (with dstDir nil)
// the source directory of a merge, to remove once empty. Where it is, on either side, is
// its folder as the walk opened it and its name there: removing the source or rolling
// back the copy reopens that folder from the top, checked at every level (dirOpener), so
// that nothing is ever removed through a folder swapped since (see fdwalk.go).
type copied struct {
	src, dst string // Their paths, for messages
	name     string // src relative to the batch's directory, for messages
	dir      bool
	srcDir   *dirNode // The source's folder; nil for what a followed link led to (keepSrc)
	srcName  string
	dstDir   *dirNode // The copy's folder; nil for the source directory of a merge
	dstName  string
	// srcNode and dstNode are, for a directory, the directories themselves, as the
	// folders of what was copied in them.
	srcNode, dstNode *dirNode
	source           sourceState // A file's or symlink's source as it was copied
	bytes            int64       // Bytes copied, for a file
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
func stateOf(path string) sourceState { return stateAt(unix.AT_FDCWD, path) }

// stateAt describes the entry name of the folder dirfd as it is now, a symlink itself; the
// zero sourceState if it cannot.
func stateAt(dirfd int, name string) sourceState {
	st, err := statxAt(dirfd, name)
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
	return s.matchesAt(unix.AT_FDCWD, path, loose, linkGone)
}

// matchesAt is matches for the entry name of the folder dirfd.
func (s sourceState) matchesAt(dirfd int, name string, loose, linkGone bool) bool {
	now := stateAt(dirfd, name)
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

// fsType returns the type (f_type) of the filesystem holding the open file f. Tests swap
// it.
var fsType = func(f *os.File) (int64, error) {
	var sf unix.Statfs_t
	if err := ignoringEINTR(func() error { return unix.Fstatfs(int(f.Fd()), &sf) }); err != nil {
		return 0, err
	}
	return int64(sf.Type), nil
}

// fsKinds remembers, by folder, whether it is on a looseFS filesystem.
type fsKinds map[*dirNode]bool

// loose reports whether the open folder d is on a looseFS filesystem. One it cannot tell
// is not.
func (k fsKinds) loose(d *dirHandle) bool {
	if v, ok := k[d.node]; ok {
		return v
	}
	t, err := fsType(d.f)
	k[d.node] = err == nil && looseFS[t]
	return k[d.node]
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

// record adds e, copied from srcName in the folder src (nil for what a followed link led
// to) to dstName in the folder dst, to the journal while one is kept; created says the copy
// made it rather than replacing what was there. e.placed is what the copy put there, if the
// caller checked it (placeOwn).
func (c *copier) record(e copied, src *dirHandle, srcName string, dst *dirHandle, dstName string, created bool) {
	if !c.logging {
		return
	}
	e.dstDir, e.dstName = dst.node, dstName
	if !e.placed.id.known() { // A directory, or a followed link: as it is now
		e.placed = stateAt(dst.fd(), dstName)
	}
	if src != nil {
		e.srcDir, e.srcName = src.node, srcName
		e.mount, _ = mountOf(src.fd(), "") // Unknown, the source is kept (removeSources)
	}
	e.keepSrc = c.followDepth > 0 || src == nil
	if created {
		e.dstID = e.placed.id
	}
	c.journal = append(c.journal, e)
}

// onMountAt returns an error if the folder name of the folder dirfd is not on mount: it is
// a mount point, whose files a batch leaves alone.
func onMountAt(dirfd int, name string, mount mountKey) error {
	now, err := mountOf(dirfd, name)
	if err != nil {
		return err
	}
	if otherMount(name, mount, now) != nil {
		return fmt.Errorf("%w; skipped", errMountPoint)
	}
	return nil
}

// copyEntry copies the entry name of the folder src (a file, symlink or directory) to
// dstName in the folder dst. rel is the entry relative to the batch's directory, for error
// lines and progress. Inside a directory being copied, mount is that directory's mount: an
// entry on another mount is skipped (as cp -x), and an entry that is the same file as what
// it would replace is refused; nil for an item of the batch, which checkTransfer checked.
// What it found at src is what it copies: a file or directory is opened relative to src,
// without following a symlink, and refused (errSourceChanged) if it is not the same file
// any more.
func (c *copier) copyEntry(src *dirHandle, name string, dst *dirHandle, dstName, rel string, t target, mount *mountKey) error {
	st, err := statIn(src, name)
	if err != nil {
		return err
	}
	mode := statxMode(st.Mode)
	if mount != nil {
		if mode.IsDir() { // Never into another mount, as cp -x
			if err := onMountAt(src.fd(), name, *mount); err != nil {
				return err
			}
		}
		if t.replace { // Something may be there already
			if err := refuseSameFile(src, name, dst, dstName, mode&fs.ModeSymlink != 0); err != nil {
				return err
			}
		}
	}
	switch {
	case mode&fs.ModeSymlink != 0 && c.opts.follow:
		return c.followLink(src, name, dst, dstName, rel, t, st)
	case mode&fs.ModeSymlink != 0:
		return c.copySymlink(src, name, dst, dstName, rel, t, st)
	case mode.IsDir():
		dir, dirSt, err := src.openChild(name, st)
		if err != nil {
			return sourceErr(err)
		}
		defer dir.close()
		return c.copyDir(src, name, dir, dirSt, dst, dstName, rel, t)
	case mode.IsRegular():
		c.prog.current(rel)
		in, inSt, err := src.openFile(name, st)
		if err != nil {
			return sourceErr(err)
		}
		defer in.Close()
		return c.copyFile(src, name, in, inSt, dst, dstName, rel, t)
	default:
		return errNotRegular // Never opened: a FIFO would block, a device never end
	}
}

// errSourceChanged is a source that is no longer the file it was found to be when the
// copy opens it: replaced, or swapped for a symlink.
var errSourceChanged = errors.New("the source was replaced while it was being copied; it was not copied")

// sourceErr is err of opening a source, errSwapped said as errSourceChanged.
func sourceErr(err error) error {
	if errors.Is(err, errSwapped) {
		return errSourceChanged
	}
	return err
}

// destErr is err of opening a destination folder, errSwapped said as errDestChanged.
func destErr(err error) error {
	if errors.Is(err, errSwapped) {
		return errDestChanged
	}
	return err
}

// openSource opens the file src, found as chosen, for reading, without following a
// symlink in its last component, and returns it with what it is (fstat): its mode, owner
// and times are taken from it, never from the path again. It refuses with
// errSourceChanged what is not chosen's device and inode any more. It is for what a
// followed symlink leads to (see copy_follow.go); a walk opens entries relative to their
// folder (dirHandle.openFile).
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

// copyFile copies the regular file in, open as st (the entry srcName of the folder src, or
// what a followed link led to, with src nil and srcName its path), to dstName in the
// folder dst, keeping its mode and modification time, in chunks, stopping at the first
// chunk after ctx is cancelled. Its mode, owner and times are those of the file opened. It
// writes a temporary file in dst and puts it in place whole (see placeAt), so the
// destination is either what it was or the whole new file, and the temporary file is
// removed on any failure. A replaced destination is a new file: owned by the user, without
// the old one's ACLs and xattrs; a symlink there is replaced rather than written through,
// and other hard links of it keep the old content.
func (c *copier) copyFile(src *dirHandle, srcName string, in *os.File, st *unix.Statx_t, dst *dirHandle, dstName, rel string, t target) (err error) {
	mode := statxMode(st.Mode)
	if !mode.IsRegular() { // Opening a FIFO would block, a device would never end
		return errNotRegular
	}

	tmp, tmpName, tmpKey, err := createTempIn(dst)
	if err != nil {
		return err
	}
	var written, verified int64
	closed := false
	defer func() {
		if err != nil {
			if !closed {
				tmp.Close()
			}
			c.prog.addBytes(-written - verified)
			if rmErr := removeOwnTemp(dst, tmpName, tmpKey); rmErr != nil {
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
		verified, err = c.verifyCopy(tmp, rel, written, sum.Sum(nil))
		if err != nil {
			return err
		}
	}
	// Through the descriptor, never the name: the temporary file is the copy's own.
	if err = setMtime(tmp, statxMtime(st)); err != nil {
		return err
	}
	closed = true
	if err = tmp.Close(); err != nil { // Delayed write errors surface here
		return err
	}
	if err = c.ctx.Err(); err != nil {
		return err
	}
	t.srcMtime = statxMtime(st) // The time of what was copied, which the copy gets
	created, placed, err := placeOwn(dst, tmpName, tmpKey, dstName, t)
	if err != nil {
		return err
	}
	c.own(tmpKey)
	c.prog.addFiles(1)
	c.ownerMissed(dst.join(dstName), ownerMissed)
	source := sourceState{
		id: statxID(st), size: written, mtime: statxMtime(st),
		stable: int64(after.Size) == written && statxMtime(after).Equal(statxMtime(st)),
	}
	srcPath := srcName
	if src != nil {
		srcPath = src.join(srcName)
	}
	c.record(copied{src: srcPath, dst: dst.join(dstName), name: rel, source: source, bytes: written + verified, placed: placed}, src, srcName, dst, dstName, created)
	return nil
}

// errCopyReplaced is a temporary file of a copy that another program replaced in the
// destination folder before it was put in place: what is there now is not the copy.
var errCopyReplaced = errors.New("was replaced at the destination by another program while it was being copied; it was not copied")

// placeOwn puts the temporary file or link tmp of the folder dst, which the copy made as
// tmpKey (device and inode), in place as name (see placeAt), only while tmp is still that,
// and checks that what is at name afterwards is that too: errCopyReplaced if not, as when
// another user who may write to dst swapped it. A copy that is not the copy is then neither
// counted nor recorded, so a move keeps its source. It returns what is at name, as placed.
func placeOwn(dst *dirHandle, tmp string, tmpKey fileKey, name string, t target) (created bool, placed sourceState, err error) {
	if st, err := statxAt(dst.fd(), tmp); err != nil || statxKey(st) != tmpKey {
		return false, sourceState{}, errCopyReplaced
	}
	created, err = placeAt(dst, tmp, name, t)
	if err != nil {
		return false, sourceState{}, err
	}
	st, err := statxAt(dst.fd(), name)
	if err != nil || statxKey(st) != tmpKey {
		return false, sourceState{}, errCopyReplaced
	}
	return created, sourceState{id: statxID(st), size: int64(st.Size), mtime: statxMtime(st), stable: true}, nil
}

// removeOwnTemp removes the temporary file tmp of the folder dst, only while it is the one
// the copy made (tmpKey): another program's file put in its place is left.
func removeOwnTemp(dst *dirHandle, tmp string, tmpKey fileKey) error {
	st, err := statxAt(dst.fd(), tmp)
	if errors.Is(err, unix.ENOENT) || err == nil && statxKey(st) != tmpKey {
		return nil
	}
	return removeIn(dst, tmp, false)
}

// statIn describes the entry name of the folder d, a symlink itself.
func statIn(d *dirHandle, name string) (*unix.Statx_t, error) {
	st, err := statxAt(d.fd(), name)
	if err != nil {
		return nil, &fs.PathError{Op: "statx", Path: d.join(name), Err: err}
	}
	return st, nil
}

// removeIn removes the entry name of the folder d: a folder (empty) if dir, else anything
// but a folder.
func removeIn(d *dirHandle, name string, dir bool) error {
	flags, op := 0, "remove"
	if dir {
		flags, op = unix.AT_REMOVEDIR, "rmdir"
	}
	if err := ignoringEINTR(func() error { return unix.Unlinkat(d.fd(), name, flags) }); err != nil {
		return &fs.PathError{Op: op, Path: d.join(name), Err: err}
	}
	return nil
}

// readlinkIn is the target of the symlink name of the folder d.
func readlinkIn(d *dirHandle, name string) (string, error) {
	for size := 256; ; size *= 2 {
		buf := make([]byte, size)
		var n int
		err := ignoringEINTR(func() (err error) {
			n, err = unix.Readlinkat(d.fd(), name, buf)
			return err
		})
		if err != nil {
			return "", &fs.PathError{Op: "readlink", Path: d.join(name), Err: err}
		}
		if n < size {
			return string(buf[:n]), nil
		}
	}
}

// createTempIn creates a new temporary file ".twin-copy-*" in the folder d, for reading and
// writing, and returns it with its name in d and its device and inode. Not named after what
// it will become: a long name plus a suffix could exceed NAME_MAX.
func createTempIn(d *dirHandle) (*os.File, string, fileKey, error) {
	return createTempNamed(d, ".twin-copy-")
}

// createTempNamed is createTempIn with names that start with prefix.
func createTempNamed(d *dirHandle, prefix string) (*os.File, string, fileKey, error) {
	for range 100 {
		name := prefix + rand.Text()[:12]
		var fd int
		err := ignoringEINTR(func() (err error) {
			fd, err = unix.Openat(d.fd(), name, unix.O_RDWR|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
			return err
		})
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return nil, "", fileKey{}, &fs.PathError{Op: "open", Path: d.join(name), Err: err}
		}
		f := os.NewFile(uintptr(fd), d.join(name))
		st, err := fstatx(f)
		if err != nil {
			f.Close()
			_ = removeIn(d, name, false) // Best effort: fstat of a file just opened does not fail in practice
			return nil, "", fileKey{}, err
		}
		return f, name, statxKey(st), nil
	}
	return nil, "", fileKey{}, fmt.Errorf("%s: no free temporary name", d.path())
}

// tempSymlinkIn creates a symlink to linkTarget under a new temporary name in the folder
// d, and returns that name and its device and inode.
func tempSymlinkIn(d *dirHandle, linkTarget string) (string, fileKey, error) {
	for range 100 {
		name := ".twin-copy-" + rand.Text()[:12]
		err := ignoringEINTR(func() error { return unix.Symlinkat(linkTarget, d.fd(), name) })
		if errors.Is(err, unix.EEXIST) {
			continue
		}
		if err != nil {
			return "", fileKey{}, &fs.PathError{Op: "symlink", Path: d.join(name), Err: err}
		}
		st, err := statxAt(d.fd(), name)
		if err != nil {
			return "", fileKey{}, &fs.PathError{Op: "statx", Path: d.join(name), Err: err}
		}
		return name, statxKey(st), nil
	}
	return "", fileKey{}, fmt.Errorf("%s: no free temporary name", d.path())
}

// checkTarget looks at what is at name in the folder dst right before it is replaced as t
// allows: whether there is anything, and what. What the batch put in place itself (t.mine)
// is never replaced: errAlias. If t.ifOlder and what is there is not older
// than t.srcMtime, the error is errNotOlder; if t.id is known and what is there is no longer
// that file, or was changed since (its change time, even where the birth time tells the
// file apart: an edit in place keeps the inode), the error is errDestChanged.
func checkTarget(dst *dirHandle, name string, t target) (now *unix.Statx_t, err error) {
	now, err = statxAt(dst.fd(), name)
	switch {
	case errors.Is(err, unix.ENOENT):
		return nil, nil
	case err != nil:
		return nil, &fs.PathError{Op: "statx", Path: dst.join(name), Err: err}
	case t.alias(statxKey(now), dst.node.key, name):
		return now, errAlias
	case t.ifOlder && !statxMtime(now).Before(t.srcMtime):
		return now, errNotOlder
	}
	if id := statxID(now); t.id.known() && (!stillUnchanged(t.id, id) || t.id.ctime != 0 && id.ctime != t.id.ctime) {
		return now, errDestChanged
	}
	return now, nil
}

// placeAt renames tmp, which this batch created in the folder dst, to name there, and
// reports whether it created name rather than replacing something. Unless t allows
// replacing, name is only created: if something is there, it is kept and the error is
// errAppeared. When replacing, what is there must still be t.id (see checkTarget), and not
// a directory; between that check and the rename is the one instant left in which another
// program's file could be replaced. A destination that is gone by then is created.
func placeAt(dst *dirHandle, tmp, name string, t target) (created bool, err error) {
	if t.replace {
		now, err := checkTarget(dst, name, t)
		if err != nil {
			return false, err
		}
		if now != nil {
			return false, renameReplacing(dst, tmp, dst, name, now)
		}
	}
	return true, renameNoReplaceAt(dst.fd(), tmp, dst.fd(), name)
}

// renameReplacing renames oldName of the folder from over newName of the folder to, which
// is now (checkTarget): never over a directory (EEXIST, as os.Rename), which a merge goes
// into instead.
func renameReplacing(from *dirHandle, oldName string, to *dirHandle, newName string, now *unix.Statx_t) error {
	if statxMode(now.Mode).IsDir() {
		return &os.LinkError{Op: "rename", Old: from.join(oldName), New: to.join(newName), Err: unix.EEXIST}
	}
	if err := ignoringEINTR(func() error { return unix.Renameat(from.fd(), oldName, to.fd(), newName) }); err != nil {
		return &os.LinkError{Op: "rename", Old: from.join(oldName), New: to.join(newName), Err: err}
	}
	return nil
}

// renameNoReplace renames oldpath to newpath only if nothing is at newpath; if something
// is, it stays and the error is errAppeared (see renameNoReplaceAt).
func renameNoReplace(oldpath, newpath string) error {
	err := renameNoReplaceAt(unix.AT_FDCWD, oldpath, unix.AT_FDCWD, newpath)
	if err != nil && !errors.Is(err, errAppeared) {
		var le *os.LinkError
		if !errors.As(err, &le) {
			err = &os.LinkError{Op: "rename", Old: oldpath, New: newpath, Err: err}
		}
	}
	return err
}

// refuseSameFile returns errSameFile if writing the entry name of the folder src (a symlink
// if link) over dstName of the folder dst, in a directory being merged, would write it over
// itself: a hard link, a symlink in the source pointing at the destination, or one at the
// destination pointing at the source. The top of a batch has the same check in
// checkTransfer.
func refuseSameFile(src *dirHandle, name string, dst *dirHandle, dstName string, link bool) error {
	look := func(dirfd int, name string, follow bool) (*unix.Statx_t, error) {
		flags := 0
		if !follow {
			flags = unix.AT_SYMLINK_NOFOLLOW
		}
		var st unix.Statx_t
		err := ignoringEINTR(func() error { return unix.Statx(dirfd, name, flags, unix.STATX_INO, &st) })
		return &st, err
	}
	s, err := look(src.fd(), name, true)
	if err != nil {
		return nil
	}
	d, err := look(dst.fd(), dstName, !link)
	if err == nil && statxKey(s) == statxKey(d) {
		return errSameFile
	}
	return nil
}

// copyDir copies the directory dir, open as st (the entry srcName of the folder src, or
// what a followed link led to, with src nil and srcName its path), to dstName in the
// folder dst: into a new directory, which gets the mode and modification time of the
// source, or, when t allows replacing and a directory is there, merged into it, replacing
// its entries of the same names. It goes on after an entry fails, records each failure,
// and returns errIncomplete; the entries copied stay. The source is read before anything
// is created, so an unreadable directory leaves nothing behind. Its entries are reached
// through dir, and written through the directory made or merged into, opened (see
// fdwalk.go).
func (c *copier) copyDir(src *dirHandle, srcName string, dir *dirHandle, st *unix.Statx_t, dst *dirHandle, dstName, rel string, t target) (err error) {
	names, err := dir.readNames()
	if err != nil {
		return err
	}
	mount, err := mountOf(dir.fd(), "")
	if err != nil {
		return err
	}
	// A directory the batch writes into, in every mode (a destination inside the source,
	// through a bind mount: the copy would copy itself forever), or while following links
	// one reached again some other way than refuseFollow saw.
	if key := dir.node.key; c.writing[key] || c.opts.follow && (c.copying[key] || c.holdsDest[key]) {
		return errFolderAgain
	}
	created, into, err := makeDir(dst, dstName, t)
	if err != nil {
		return err
	}
	defer into.close()
	if created {
		c.own(into.node.key)
	}
	c.wrote(into)
	c.record(copied{src: dir.path(), dst: into.path(), name: rel, dir: true, srcNode: dir.node, dstNode: into.node}, src, srcName, dst, dstName, created)
	if c.opts.follow {
		defer c.enter(dir.node.key, into.node.key)()
	}

	// Entries of a new directory are created; those of a merge replace what is there.
	inner := target{replace: !created, mine: c.mine, moved: c.moved}
	incomplete := false
	c.inTree++
	defer func() { c.inTree-- }()
	back := descend(c.inTree, src, dst) // Deep in the tree, the folders above are closed meanwhile
	defer func() {
		if berr := back(); berr != nil && err == nil {
			err = berr
		}
	}()
	for _, name := range names {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		if err := errors.Join(dir.err, into.err); err != nil { // Not reopened after an entry
			return err
		}
		entryName := filepath.Join(rel, name)
		err := c.copyEntry(dir, name, into, name, entryName, inner, &mount)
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
		uidKept, gidKept, missed := c.keepFileOwner(into.f, st) // Before the mode: a chown clears setgid
		if err := into.f.Chmod(keptMode(statxMode(st.Mode), uidKept, gidKept)); err != nil {
			return err
		}
		c.ownerMissed(into.path(), missed)
		// Last, since adding the entries above updated the modification time.
		if err := setMtime(into.f, statxMtime(st)); err != nil {
			return err
		}
	}
	if incomplete {
		return errIncomplete
	}
	return nil
}

// makeDir makes the directory name in the folder dst, owner-writable while it is filled so
// that a read-only source can be copied, and returns it open, and whether it made it. When
// t allows replacing, an existing directory (not a symlink to one, which would merge into
// wherever it points) that is still t.id is used instead.
func makeDir(dst *dirHandle, name string, t target) (created bool, dir *dirHandle, err error) {
	if t.replace {
		now, err := checkTarget(dst, name, t)
		if err != nil {
			return false, nil, err
		}
		if now != nil {
			if mode := statxMode(now.Mode); !mode.IsDir() {
				return false, nil, fmt.Errorf("destination is a %s, not a directory", modeKind(mode))
			}
			dir, _, err := dst.openChild(name, now)
			return false, dir, destErr(err)
		}
	}
	if err := ignoringEINTR(func() error { return unix.Mkdirat(dst.fd(), name, 0700) }); err != nil {
		if errors.Is(err, unix.EEXIST) {
			return false, nil, errAppeared
		}
		return false, nil, &fs.PathError{Op: "mkdir", Path: dst.join(name), Err: err}
	}
	made, err := statIn(dst, name)
	if err != nil {
		return false, nil, err
	}
	// Opened without following a symlink, and only if it is the directory just made: the
	// copy goes into it, never through a link put there to somewhere else.
	dir, _, err = openMade(dst, name, made)
	if err != nil {
		// Not left behind: no record of it, so no rollback would ever take it away. Only
		// while it is still the directory made (and empty, as rmdir wants).
		if now, serr := statxAt(dst.fd(), name); serr == nil && statxKey(now) == statxKey(made) {
			if rmErr := removeIn(dst, name, true); rmErr != nil {
				err = fmt.Errorf("%w; removing the directory made: %w", err, rmErr)
			}
		}
		return false, nil, destErr(err)
	}
	return true, dir, nil
}

// openMade opens the directory name of dst that makeDir just made, as made. Tests swap it
// to make the open fail (too many open files, a swap).
var openMade = func(dst *dirHandle, name string, made *unix.Statx_t) (*dirHandle, *unix.Statx_t, error) {
	return dst.openChild(name, made)
}

// own records that the batch put the entry key in place (see target.mine).
func (c *copier) own(key fileKey) {
	if c.mine != nil {
		c.mine[key] = true
	}
}

// wrote records that the batch writes into the directory d (see copier.writing).
func (c *copier) wrote(d *dirHandle) {
	if c.writing == nil {
		c.writing = make(map[fileKey]bool)
	}
	c.writing[d.node.key] = true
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

// copySymlink recreates the symlink name of the folder src at dstName in the folder dst
// with the same target: created next to it and put in place by placeAt, so like a file, it
// replaces what is there only when t allows it, and never writes through a link there. st
// is the link as copyEntry found it.
func (c *copier) copySymlink(src *dirHandle, name string, dst *dirHandle, dstName, rel string, t target, st *unix.Statx_t) (err error) {
	linkTarget, err := readlinkIn(src, name)
	if err != nil {
		return err
	}
	c.prog.current(rel)
	tmp, tmpKey, err := tempSymlinkIn(dst, linkTarget)
	if err != nil {
		return err
	}
	_, _, missed := c.keepLinkOwner(dst, tmp, st)
	t.srcMtime = statxMtime(st)
	created, placed, err := placeOwn(dst, tmp, tmpKey, dstName, t)
	if err != nil {
		if rmErr := removeOwnTemp(dst, tmp, tmpKey); rmErr != nil {
			err = fmt.Errorf("%w; removing the temporary link: %w", err, rmErr)
		}
		return err
	}
	c.own(tmpKey)
	c.prog.addFiles(1)
	c.ownerMissed(dst.join(dstName), missed)
	source := sourceState{id: statxID(st), size: int64(st.Size), mtime: statxMtime(st), stable: true}
	c.record(copied{src: src.join(name), dst: dst.join(dstName), name: rel, source: source, placed: placed}, src, name, dst, dstName, created)
	return nil
}

// moveRename is the rename of a move, of oldName in the folder olddirfd to newName in the
// folder newdirfd, replacing what is there or not (errAppeared). Tests swap it to simulate
// a move across filesystems.
var moveRename = func(olddirfd int, oldName string, newdirfd int, newName string, replace bool) error {
	if replace {
		return ignoringEINTR(func() error { return unix.Renameat(olddirfd, oldName, newdirfd, newName) })
	}
	return renameNoReplaceAt(olddirfd, oldName, newdirfd, newName)
}

// moveFile moves the entry name of the folder src to dstName in the folder dst, by a
// rename where it can; count is what it holds, if known (it is measured after the rename
// otherwise). A directory moved onto an existing directory the user chose to overwrite is
// merged into it entry by entry. Across filesystems, where rename fails with EXDEV, it
// copies (see moveAcrossDevices).
func (c *copier) moveFile(src *dirHandle, name string, dst *dirHandle, dstName, rel string, t target, count *treeCount) error {
	c.prog.current(rel)
	if t.ifOlder { // The source as it is renamed
		st, err := statIn(src, name)
		if err != nil {
			return err
		}
		t.srcMtime = statxMtime(st)
	}
	var err error
	if t.replace {
		now, cerr := checkTarget(dst, dstName, t)
		if cerr != nil {
			return cerr
		}
		t.replace = now != nil // Gone since the plan: create it, replacing nothing
		if now != nil && statxMode(now.Mode).IsDir() {
			err = unix.EEXIST // A directory is merged into, never replaced (as os.Rename)
		}
	}
	if err == nil {
		err = moveRename(src.fd(), name, dst.fd(), dstName, t.replace)
	}
	if err == nil {
		if st, serr := statxAt(dst.fd(), dstName); serr == nil && c.moved != nil {
			// What it renamed there: never replaced by another case of its name
			key := statxKey(st)
			c.moved[key] = append(c.moved[key], placedName{dir: dst.node.key, name: dstName})
		}
		if count == nil {
			n := treeSizeAt(c.ctx, dst, dstName)
			count = &n
		}
		c.prog.addBytes(count.bytes * c.opts.byteFactor()) // As the totals count them
		c.prog.addFiles(count.files)
		return nil
	}
	if errors.Is(err, errAppeared) {
		return err
	}
	var le *os.LinkError
	if !errors.As(err, &le) {
		err = &os.LinkError{Op: "rename", Old: src.join(name), New: dst.join(dstName), Err: err}
	}
	srcSt, statErr := statxAt(src.fd(), name)
	if statErr != nil {
		return err
	}
	dstSt, statErr := statxAt(dst.fd(), dstName)
	dstIsDir := statErr == nil && statxMode(dstSt.Mode).IsDir()
	// Rename refuses to replace a non-empty directory, and cannot cross filesystems.
	mergeable := errors.Is(err, syscall.ENOTEMPTY) || errors.Is(err, syscall.EEXIST) || errors.Is(err, syscall.EXDEV)
	if t.replace && mergeable && statxMode(srcSt.Mode).IsDir() && dstIsDir {
		return c.mergeDir(src, name, srcSt, dst, dstName, dstSt, rel)
	}
	if !errors.Is(err, syscall.EXDEV) {
		return err
	}
	return c.moveAcrossDevices(src, name, dst, dstName, rel, t)
}

// mergeDir moves every entry of the directory name of the folder src (found as srcSt) into
// the existing directory dstName of the folder dst (found as dstSt), replacing entries of
// the same names (but never one that is the same file as its source). Both are opened
// without following a symlink and only if they are still what was found, and the entries
// are renamed relative to them (see fdwalk.go). It goes on after an entry fails; what failed
// stays in the source. Once every entry is moved, the source directory is removed with the
// sources of the batch (see finishMoves), if it is empty by then.
func (c *copier) mergeDir(src *dirHandle, name string, srcSt *unix.Statx_t, dst *dirHandle, dstName string, dstSt *unix.Statx_t, rel string) (err error) {
	c.merged = true // Not one item any more, even in part: see transferBatch
	from, _, err := src.openChild(name, srcSt)
	if err != nil {
		return sourceErr(err)
	}
	defer from.close()
	into, _, err := dst.openChild(dstName, dstSt)
	if err != nil {
		return destErr(err)
	}
	defer into.close()
	mount, err := mountOf(from.fd(), "")
	if err != nil {
		return err
	}
	if c.writing[from.node.key] { // A folder the batch writes into: never into itself
		return errFolderAgain
	}
	c.wrote(into)
	if c.opts.follow {
		defer c.enter(from.node.key, into.node.key)()
	}
	c.inTree++ // Its entries are not items the user picked
	defer func() { c.inTree-- }()
	names, err := from.readNames()
	if err != nil {
		return err
	}
	back := descend(c.inTree, src, dst) // Deep in the tree, the folders above are closed meanwhile
	defer func() {
		if berr := back(); berr != nil && err == nil {
			err = berr
		}
	}()
	incomplete := false
	for _, entry := range names {
		if err := c.ctx.Err(); err != nil {
			return err
		}
		if err := errors.Join(from.err, into.err); err != nil { // Not reopened after an entry
			return err
		}
		entryName := filepath.Join(rel, entry)
		st, err := statIn(from, entry)
		if err == nil && statxMode(st.Mode).IsDir() { // Never another mount's files
			err = onMountAt(from.fd(), entry, mount)
		}
		if err == nil {
			err = refuseSameFile(from, entry, into, entry, statxMode(st.Mode)&fs.ModeSymlink != 0)
		}
		if err == nil {
			err = c.moveFile(from, entry, into, entry, entryName, target{replace: true, mine: c.mine, moved: c.moved}, nil)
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
	c.pending = append(c.pending, []copied{{src: from.path(), dir: true, srcDir: src.node, srcName: name, srcNode: from.node}})
	return nil
}

// moveAcrossDevices copies the entry name of the folder src to dstName in the folder dst,
// on another filesystem. If any part of the copy fails, or the batch is cancelled, it
// removes what it created again and keeps the source whole; otherwise the source is
// removed at the end of the batch (see finishMoves).
func (c *copier) moveAcrossDevices(src *dirHandle, name string, dst *dirHandle, dstName, rel string, t target) error {
	// A mounted drive is never moved by copying it and emptying it: its mount point would
	// be left, emptied, and what was on the drive be removed.
	parent, err := mountOf(src.fd(), "")
	if err != nil {
		return err
	}
	if err := onMountAt(src.fd(), name, parent); err != nil {
		return err
	}
	if err := c.openFlusher(dst); err != nil {
		return err
	}
	c.logging, c.journal = true, nil
	defer func() { c.logging, c.journal = false, nil }()

	if err := c.copyEntry(src, name, dst, dstName, rel, t, nil); err != nil {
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

// openFlusher opens the folder dst again, unless a directory of its filesystem is open
// already, for finishMoves to flush: before anything is copied into it, so that the flush
// reports every write-back error of the batch there.
func (c *copier) openFlusher(dst *dirHandle) error {
	st, err := statxAt(dst.fd(), "")
	if err != nil {
		return &fs.PathError{Op: "statx", Path: dst.path(), Err: err}
	}
	dev := unix.Mkdev(st.Dev_major, st.Dev_minor)
	if _, ok := c.flushers[dev]; ok {
		return nil
	}
	f, err := openDirNamed(dst.fd(), ".", false, dst.path())
	if err != nil {
		return &fs.PathError{Op: "open", Path: dst.path(), Err: err}
	}
	if c.flushers == nil {
		c.flushers = make(map[uint64]*os.File)
	}
	c.flushers[dev] = f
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

// rollback removes, newest first, what the journals say a move created at its
// destination, only while it is still what it created: a file with the same identity and
// change time (not one another program wrote to since), a directory only if empty. Each is
// removed relative to its folder, reopened from the top and checked at every level (see
// fdwalk.go): a copy whose folder was swapped since is left, and said so. The bytes and
// files of the copies removed are taken back from the progress. Each failure is a line of
// the batch's errors.
func (c *copier) rollback(journals [][]copied) {
	var o dirOpener
	defer o.close()
	// ours reports whether e is still what the copy created, in its folder d.
	ours := func(d *dirHandle, e copied) bool {
		now := idAt(d.fd(), e.dstName)
		if e.dir {
			return e.dstID.same(now) // Its change time moved as entries were added
		}
		return e.dstID == now
	}
	created := make(map[*dirNode]bool)
	for _, j := range journals {
		for _, e := range j {
			if e.dir && e.dstDir != nil && e.dstNode != nil && e.dstID.known() {
				if d, err := o.reopen(e.dstDir); err == nil && ours(d, e) {
					created[e.dstNode] = true
				}
			}
		}
	}
	dirs := make(unlocked)
	defer dirs.restore(&o)
	for _, j := range slices.Backward(journals) {
		for _, e := range slices.Backward(j) {
			if e.dstDir == nil || !e.dstID.known() {
				continue // A merge's source, or an entry replaced, which is never rolled back
			}
			d, err := o.reopen(e.dstDir)
			if err != nil {
				c.errs = append(c.errs, fmt.Errorf("the partial copy %s is left: %w", e.dst, err))
				continue
			}
			if !ours(d, e) {
				continue
			}
			if created[e.dstDir] {
				dirs.open(d) // A read-only directory copied: it must be emptied
			}
			if err := removeIn(d, e.dstName, e.dir); err != nil {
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
// the one copied and empty by then. Each is looked at and removed relative to its folder,
// reopened from the top and checked at every level (see fdwalk.go), so that a folder
// swapped since for a link or another folder is never gone into: its sources are kept. A
// read-only source directory is made writable right before its entries go, and gets its
// mode back if it is kept. Each source kept is a line of the batch's errors; a directory
// kept only because something in it was is not another line. It reports, for each
// journal, whether every source in it was removed.
func (c *copier) removeSources(journals [][]copied) (gone []bool) {
	journaled := make(map[*dirNode]bool)
	for _, j := range journals {
		for _, e := range j {
			if e.dir && !e.keepSrc && e.srcNode != nil {
				journaled[e.srcNode] = true
			}
		}
	}
	var srcs, dsts dirOpener // One per side, each keeping its own folders open
	defer srcs.close()
	defer dsts.close()
	dirs := make(unlocked)
	defer dirs.restore(&srcs)
	holdsKept := make(map[*dirNode]bool) // Directories with an entry that is kept
	report := func(e copied, err error) {
		holdsKept[e.srcDir] = true
		if e.dir && e.srcNode != nil && holdsKept[e.srcNode] && errors.Is(err, unix.ENOTEMPTY) {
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
			if e.srcDir == nil {
				keep(e, fmt.Errorf("%s: where it is cannot be told; the source was kept", e.src))
				continue
			}
			parent, err := srcs.reopen(e.srcDir)
			if err != nil {
				keep(e, fmt.Errorf("%s: its folder changed since it was copied (%w); the source was kept", e.src, err))
				continue
			}
			if journaled[e.srcDir] {
				dirs.open(parent)
			}
			if e.dir {
				if e.srcNode != nil {
					if st, err := statxAt(parent.fd(), e.srcName); err == nil && statxKey(st) != e.srcNode.key {
						keep(e, fmt.Errorf("could not remove the source directory %s: it was replaced since it was copied", e.src))
						continue
					}
				}
				if err := removeIn(parent, e.srcName, true); err != nil {
					keep(e, fmt.Errorf("could not remove the source directory: %w", err))
				}
				continue
			}
			dst, err := dsts.reopen(e.dstDir)
			if err != nil || !e.placed.matchesAt(dst.fd(), e.dstName, kinds.loose(dst), false) {
				keep(e, fmt.Errorf("%s: the copy at the destination changed or is gone; the source was kept", e.name))
				continue
			}
			if now, err := mountOf(parent.fd(), ""); err != nil || now != e.mount {
				keep(e, fmt.Errorf("%s: its directory is on another mount than when it was copied; the source was kept", e.src))
				continue
			}
			inode := [2]uint64{e.source.id.dev, e.source.id.ino}
			if !e.source.matchesAt(parent.fd(), e.srcName, kinds.loose(parent), removed[inode]) {
				keep(e, fmt.Errorf("%s changed while it was moved; it is kept, and %s may be the older version", e.src, e.dst))
				continue
			}
			if err := removeIn(parent, e.srcName, false); err != nil {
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
// regular files and symlinks. newest is the latest change or modification time of an
// entry of it, the top included, in nanoseconds: an edit in place that keeps every size
// still moves it.
//
// incomplete: some of it could not be looked at, opened or listed (an exec-only folder),
// so what it holds is not all known. A folder on another mount is left out on purpose and
// does not make it incomplete.
type treeCount struct {
	bytes, files int64
	newest       int64
	incomplete   bool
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
// without following symlinks and by descriptor (see treeSizeAt). What cannot be read
// counts as nothing; the copy reports it.
func treeSize(ctx context.Context, path string) treeCount {
	parent, _, err := openTop(filepath.Dir(path))
	if err != nil {
		return treeCount{}
	}
	defer parent.close()
	return treeSizeAt(ctx, parent, filepath.Base(path))
}

// treeSizeAt is treeSize of the entry name of the folder d: every directory in it is
// opened relative to its parent without following a symlink, and only if it is what was
// looked at, so a folder swapped meanwhile is not counted. A directory on another mount
// than the entry is not counted either (not copied: see copyEntry).
func treeSizeAt(ctx context.Context, d *dirHandle, name string) treeCount {
	return treeWalkAt(ctx, d, name, nil)
}

// treeWalkAt is treeSizeAt, and calls visit, if not nil, with every entry it looks at,
// mount points included (it does not go into them).
func treeWalkAt(ctx context.Context, d *dirHandle, name string, visit func(*unix.Statx_t)) treeCount {
	var n treeCount
	var walk func(d *dirHandle, name string, root *mountKey, depth int)
	walk = func(d *dirHandle, name string, root *mountKey, depth int) {
		if ctx.Err() != nil {
			return
		}
		st, err := statxAt(d.fd(), name)
		if err != nil {
			n.incomplete = true
			return // Best effort: an unreadable entry fails the copy, which reports it
		}
		if visit != nil {
			visit(st)
		}
		n.newest = max(n.newest, st.Ctime.Sec*1e9+int64(st.Ctime.Nsec), st.Mtime.Sec*1e9+int64(st.Mtime.Nsec))
		mode := statxMode(st.Mode)
		switch {
		case mode.IsRegular():
			n.bytes += int64(st.Size)
			n.files++
			return
		case mode&fs.ModeSymlink != 0:
			n.files++
			return
		case !mode.IsDir():
			return
		}
		dir, _, err := d.openChild(name, st)
		if err != nil {
			n.incomplete = true
			return
		}
		defer dir.close()
		if mount, err := mountOf(dir.fd(), ""); err == nil {
			if root == nil {
				root = &mount
			} else if otherMount("", *root, mount) != nil {
				return
			}
		}
		names, err := dir.readNames()
		if err != nil {
			n.incomplete = true
			return
		}
		back := descend(depth, d) // Deep in the tree, the folder above is closed meanwhile
		defer func() {
			if back() != nil { // Best effort: the walk above then counts no more
				n.incomplete = true
			}
		}()
		for _, e := range names {
			if dir.err != nil {
				n.incomplete = true
				return
			}
			walk(dir, e, root, depth+1)
		}
	}
	walk(d, name, nil, 1)
	if ctx.Err() != nil {
		n.incomplete = true
	}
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
