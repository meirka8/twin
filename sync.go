package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// Synchronize Directories (the palette's sync_dirs): the folders of the two panes, compared
// as whole trees, and a plan of what to copy which way, which the user edits and then runs.
//
// Plan, resolve, execute:
//
//   - Scan (scanTrees, a job of its own, cancellable). Both trees are walked together by
//     descriptor (see fdwalk.go): never following a symlink (a link is compared as a link,
//     by its target), never entering a folder on another mount than its tree's top, with a
//     bounded number of descriptors however deep. Entries are paired by name, byte for byte.
//     It reads, and writes nothing. With content on, the files of equal size on both sides
//     are compared byte for byte afterwards, each reopened through its folder checked from
//     the top (dirOpener), with progress.
//   - Classify (classifySync, pure): each pair is the same, one side newer (times more than
//     compareTolerance apart), different (same time, other size, content or link target),
//     only on one side, or blocked: something that is never synced (a folder against a
//     file, a FIFO or device, a mount point, a folder that could not be read, one tree's
//     folder inside the other, a pair that is one file through a hard link). A folder on
//     both sides is entered, never an item; a folder on one side only is one item, the
//     whole of it.
//   - Plan (defaultSyncAction, syncModal): the newer file is copied over the older one, an
//     entry only on one side is copied across; different and blocked pairs are skipped.
//     The user may change an item's direction; copying over a file that is not older (the
//     newer one, or one of the same time) happens only on that explicit choice. Deleting an
//     entry only on one side is opt-in per item, and is always a move to the trash.
//   - Run (syncRun.work, one job): copies first, through the copy engine
//     (transferBatchAt), into the destination folder reopened from its top and checked at
//     every level to be the folder scanned, so a folder of either tree swapped for a
//     symlink or another folder since the scan is refused, and nothing outside the two
//     trees is written. Each source, and each file to overwrite, must still be exactly
//     what the scan saw (identity, change time, size, modification time), or it is
//     refused: a file changed since the scan is never copied or overwritten. A destination
//     that was free is only created (RENAME_NOREPLACE); one to overwrite is replaced only
//     while it is still the file planned (the engine checks again), and one copied over
//     because it was older only while it still is (ifOlder). Then the trashes, each item
//     checked the same way and trashed by trashFiles; an item whose filesystem has no
//     usable trash is kept and reported: Sync never deletes for good.
//
// What a failed or cancelled sync leaves: every item is either as it was or synced whole
// (the engine writes each file to a temporary file and renames it in); what was done
// before the failure or the cancel stays done, nothing is rolled back. The copies of a
// partial run stay; Ctrl+Z puts back what it trashed. A folder copied in part keeps the
// files it got, as any copy does, and the error lists the others.
//
// Names are paired exactly, byte for byte, as each side lists them. A side that ignores
// case (vfat, exfat, a casefolded folder) would find "README" when asked for "Readme":
// the scan looks up only the names a side lists, and a name the side does not list that
// it finds all the same is a case alias. Every entry it touches, under either name, is
// blocked ("names differ only by case"), so a file is never paired with, copied over or
// trashed in place of another one that only shares its name up to case. Copying an entry
// only on one side to a side that ignores case cannot replace anything either: a free
// destination is only created (RENAME_NOREPLACE), so one whose name is taken under another
// case is refused.

// syncTitle names the action in messages.
const syncTitle = "Synchronize"

// syncKind is what an entry is on one side.
type syncKind int8

const (
	sideAbsent  syncKind = iota // Not on this side
	sideFile                    // A regular file
	sideFolder                  // A folder (never a link to one)
	sideLink                    // A symlink, compared by its target
	sideSpecial                 // A FIFO, socket or device: never synced
)

// syncSide is an entry on one side as the scan saw it.
type syncSide struct {
	kind  syncKind
	size  int64 // A file's size; for a folder only on this side, the bytes of its files
	files int64 // For a folder only on this side, the files and links in it
	// newest is, for a folder only on this side, the latest change or modification time
	// in it (treeCount.newest): an edit in place that keeps every size moves it.
	newest int64
	// partial: a folder only on this side that could not be read in full (treeCount
	// incomplete). It may hold what the scan could not see, the other top included: it is
	// never trashed.
	partial bool
	mtime   time.Time
	// id is the entry's identity with its change time, as statx gave it: the run copies or
	// overwrites it only while it is still exactly that.
	id     fileID
	target string        // A link's target
	st     *unix.Statx_t // As the scan saw it, to open it again for the content compare
}

// present reports whether the entry is on this side.
func (s syncSide) present() bool { return s.kind != sideAbsent }

// syncState is how the two sides of an entry compare.
type syncState int8

const (
	syncSame       syncState = iota // Equal by size and time (or by content), or one file
	syncLeftNewer                   // Both are files or links, and the left one is newer
	syncRightNewer                  // Both are files or links, and the right one is newer
	syncDiffers                     // Neither is newer, but they differ: size, content, target, kind
	syncLeftOnly                    // Only on the left
	syncRightOnly                   // Only on the right
	syncBlocked                     // Never synced: see why
)

// syncAction is what the run does with an entry.
type syncAction int8

const (
	syncNothing syncAction = iota // The same on both sides
	syncSkip                      // Left as it is
	syncToRight                   // Copy the left side to the right
	syncToLeft                    // Copy the right side to the left
	syncTrash                     // Move the only side to the trash
)

// syncEntry is an entry of the two trees: its path relative to both tops, both sides, how
// they compare and what the run does with it by default.
type syncEntry struct {
	rel         string // "a/b/c.txt"
	name        string
	left, right syncSide
	// ldir and rdir are the folders holding the entry on each side, as the scan walked them:
	// the run reopens them from the top and checks them (dirOpener).
	ldir, rdir *dirNode
	state      syncState
	why        string // What differs, or why it is blocked
	action     syncAction
}

// classifySync compares the two sides of an entry that is not a folder on both sides. It
// is pure. Times within compareTolerance are equal, as Compare takes them.
func classifySync(l, r syncSide) (syncState, string) {
	switch {
	case !l.present() && !r.present():
		return syncSame, ""
	case !r.present() || !l.present():
		only, state := l, syncLeftOnly
		if !l.present() {
			only, state = r, syncRightOnly
		}
		if only.kind == sideSpecial {
			return syncBlocked, "not a file, folder or link"
		}
		return state, ""
	case l.id.same(r.id):
		return syncSame, "the same file on both sides (a hard link)"
	case l.kind == sideSpecial || r.kind == sideSpecial:
		return syncBlocked, "not a file, folder or link"
	case l.kind == sideFolder || r.kind == sideFolder:
		return syncBlocked, "a folder on one side, not on the other"
	}
	if l.kind != r.kind { // Never newer: which way is the user's to say
		return syncDiffers, "a link on one side, a file on the other"
	}
	var differs string
	switch {
	case l.kind == sideLink && l.target != r.target:
		differs = "the links point to different places"
	case l.kind == sideFile && l.size != r.size:
		differs = "sizes differ"
	}
	switch d := l.mtime.Sub(r.mtime); {
	case differs == "" && l.kind == sideLink:
		return syncSame, "" // One target: whenever the links were made, they are the same
	case d > compareTolerance:
		return syncLeftNewer, differs
	case d < -compareTolerance:
		return syncRightNewer, differs
	case differs != "":
		return syncDiffers, differs
	}
	return syncSame, ""
}

// defaultSyncAction is what the plan does with an entry until the user says otherwise:
// the newer one is copied over the older one, one on a side only is copied across, and
// the rest is left alone.
func defaultSyncAction(s syncState) syncAction {
	switch s {
	case syncSame:
		return syncNothing
	case syncLeftNewer, syncLeftOnly:
		return syncToRight
	case syncRightNewer, syncRightOnly:
		return syncToLeft
	}
	return syncSkip
}

// Why an action cannot be chosen for an entry.
var (
	errSyncBlocked   = errors.New("this entry is never synced")
	errSyncNoSource  = errors.New("there is nothing on that side to copy")
	errSyncNotOrphan = errors.New("only an entry on one side only can go to the trash")
	errSyncPartial   = errors.New("could not be read in full; not trashed")
)

// allowSync returns why action a cannot be chosen for e, or nil.
func allowSync(e syncEntry, a syncAction) error {
	if a == syncSkip || a == defaultSyncAction(e.state) {
		return nil
	}
	if e.state == syncBlocked || e.state == syncSame && e.left.id.same(e.right.id) {
		return errSyncBlocked
	}
	switch a {
	case syncToRight:
		if !e.left.present() {
			return errSyncNoSource
		}
	case syncToLeft:
		if !e.right.present() {
			return errSyncNoSource
		}
	case syncTrash:
		if e.state != syncLeftOnly && e.state != syncRightOnly {
			return errSyncNotOrphan
		}
		if e.left.partial || e.right.partial {
			return errSyncPartial
		}
	case syncNothing:
		return errSyncBlocked // Only the same entries do nothing
	}
	return nil
}

// overwritesNewer reports whether action a copies over a file that is not older than the
// one copied, or over an entry of another kind: only ever on the user's explicit choice.
func overwritesNewer(e syncEntry, a syncAction) bool {
	if e.left.present() && e.right.present() && e.left.kind != e.right.kind && (a == syncToRight || a == syncToLeft) {
		return true // Another kind of entry is replaced: never by default
	}
	switch a {
	case syncToRight:
		return e.right.present() && e.state != syncLeftNewer
	case syncToLeft:
		return e.left.present() && e.state != syncRightNewer
	}
	return false
}

// syncScan is a scan's result: the tops and every entry that is not a folder on both
// sides, in the order of the walk (by path).
type syncScan struct {
	left, right     string
	leftID, rightID fileID // The tops as the scan opened them: a scan again must find them
	content         bool   // Files of equal size were compared byte for byte
	notCompared     int    // Of them, pairs whose contents could not be compared
	entries         []syncEntry
}

// scanner walks the two trees of a scan.
type scanner struct {
	ctx         context.Context
	prog        progress
	content     bool
	tops        [2]fileKey  // The tops: neither is ever entered from the other tree
	mounts      [2]mountKey // The tops' mounts: a folder on another one is never entered
	entries     []syncEntry
	pairs       []int   // Entries to compare by content
	errs        []error // Folders not read, entries not looked at, contents not compared
	notCompared int
}

// errSyncSwapped is a folder of a tree replaced while the scan went through it.
var errSyncSwapped = errors.New("was replaced while it was being scanned; it was skipped")

// errSyncNested refuses two folders one of which is inside the other.
var errSyncNested = fmt.Errorf("%s: one folder is inside the other; choose two separate folders", syncTitle)

// scanTrees compares the trees at left and right, whose tops must be the folders leftID
// and rightID when known (the panes' folders). It stops soon after ctx is cancelled, with
// a cancel error. With content, files of equal size are then compared byte for byte.
func scanTrees(ctx context.Context, left, right string, leftID, rightID fileID, content bool, prog progress) (syncScan, error) {
	scan := syncScan{left: left, right: right, content: content}
	if real := func(p string) string {
		if r, err := filepath.EvalSymlinks(p); err == nil {
			return r
		}
		return filepath.Clean(p)
	}; within(real(left), real(right)) || within(real(right), real(left)) {
		return scan, errSyncNested
	}
	// By identity too: the same folder reached under another name (a filesystem that
	// ignores case, a hard-linked path) is inside the other all the same. A bind mount of
	// one inside the other is a mount point the walk never enters, and a folder only on one
	// side that holds the other top is blocked (see folder).
	if tops := resolveJobPaths([]string{left, right}); len(tops) == 2 && tops[0].overlaps(tops[1]) {
		return scan, errSyncNested
	}
	lh, lst, err := openTop(left)
	if err != nil {
		return scan, fmt.Errorf("%s: %w", syncTitle, err)
	}
	defer lh.close()
	rh, rst, err := openTop(right)
	if err != nil {
		return scan, fmt.Errorf("%s: %w", syncTitle, err)
	}
	defer rh.close()
	for _, side := range []struct {
		h  *dirHandle
		st *unix.Statx_t
		id fileID
	}{{lh, lst, leftID}, {rh, rst, rightID}} {
		if side.id.known() && !side.id.same(statxID(side.st)) {
			return scan, fmt.Errorf("%s: %s is not the folder the pane shows any more; reload and try again", syncTitle, side.h.path())
		}
	}
	scan.leftID, scan.rightID = statxID(lst), statxID(rst)
	if lh.node.key == rh.node.key {
		return scan, fmt.Errorf("%s: both panes show the same folder", syncTitle)
	}
	s := &scanner{ctx: ctx, prog: prog, content: content, tops: [2]fileKey{lh.node.key, rh.node.key}}
	for i, h := range []*dirHandle{lh, rh} {
		if s.mounts[i], err = mountOf(h.fd(), ""); err != nil {
			return scan, fmt.Errorf("%s: %w", syncTitle, &fs.PathError{Op: "statx", Path: h.path(), Err: err})
		}
	}
	prog.start(0, 0)
	if err := s.walk(lh, rh, "", 0); err != nil {
		if isCancel(err) {
			return scan, cancelLine("%s: scan cancelled; nothing was changed", syncTitle)
		}
		return scan, fmt.Errorf("%s: %w", syncTitle, err)
	}
	if content {
		if err := s.compareContents(); err != nil {
			return scan, cancelLine("%s: scan cancelled; nothing was changed", syncTitle)
		}
	}
	scan.entries, scan.notCompared = s.entries, s.notCompared
	return scan, errors.Join(s.errs...)
}

// block records rel, an entry of the folders lh and rh, as blocked for why.
func (s *scanner) block(lh, rh *dirHandle, rel, name string, l, r syncSide, why string) {
	s.entries = append(s.entries, syncEntry{rel: rel, name: name, left: l, right: r, ldir: lh.node, rdir: rh.node,
		state: syncBlocked, why: why, action: syncSkip})
}

// walk pairs the entries of the folders lh and rh, depth folders below the tops (which
// are 0), and goes into the folders on both sides. It returns only a cancel, or a folder
// it could not read at the top or open again on the way back up; any other trouble
// becomes a blocked entry.
func (s *scanner) walk(lh, rh *dirHandle, rel string, depth int) error {
	lnames, err := lh.readNames()
	if err != nil {
		return err
	}
	rnames, err := rh.readNames()
	if err != nil {
		return err
	}
	names := slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(lnames), rnames...))))
	// Each side is looked at under every name, but a name only counts on a side that lists
	// it: one found all the same is a case alias of another entry (see the top of the
	// file), which is blocked, as is the entry it found under its own name.
	type looked struct {
		l, r syncSide
		err  error
	}
	listed := [2]map[string]bool{setOf(lnames), setOf(rnames)}
	aliased := [2]map[fileKey]bool{{}, {}}
	sides := make([]looked, len(names))
	for i, name := range names {
		var la, ra bool
		var lerr, rerr error
		sides[i].l, la, lerr = s.side(lh, name, listed[0][name])
		sides[i].r, ra, rerr = s.side(rh, name, listed[1][name])
		sides[i].err = errors.Join(lerr, rerr)
		if la {
			aliased[0][statxKey(sides[i].l.st)] = true
		}
		if ra {
			aliased[1][statxKey(sides[i].r.st)] = true
		}
	}
	isAlias := func(side int, x syncSide) bool { return x.present() && aliased[side][statxKey(x.st)] }
	for i, name := range names {
		if err := s.prog.wait(s.ctx); err != nil {
			return err
		}
		erel := filepath.Join(rel, name)
		s.prog.current(erel)
		l, r := sides[i].l, sides[i].r
		if err := sides[i].err; err != nil {
			s.errs = append(s.errs, err)
			s.block(lh, rh, erel, name, l, r, "could not be looked at: "+err.Error())
			continue
		}
		if isAlias(0, l) || isAlias(1, r) {
			s.block(lh, rh, erel, name, l, r, "names differ only by case on a side that ignores case")
			continue
		}
		if l.kind == sideFolder || r.kind == sideFolder {
			if err := s.folder(lh, rh, erel, name, l, r, depth); err != nil {
				return err
			}
			continue
		}
		s.prog.addFiles(1)
		state, why := classifySync(l, r)
		s.entries = append(s.entries, syncEntry{rel: erel, name: name, left: l, right: r, ldir: lh.node, rdir: rh.node,
			state: state, why: why, action: defaultSyncAction(state)})
		if s.content && l.kind == sideFile && r.kind == sideFile && l.size == r.size && !l.id.same(r.id) {
			s.pairs = append(s.pairs, len(s.entries)-1)
		}
	}
	return nil
}

// setOf is the set of names.
func setOf(names []string) map[string]bool {
	set := make(map[string]bool, len(names))
	for _, n := range names {
		set[n] = true
	}
	return set
}

// syncLookAt looks at an entry of a folder for the scan; tests make it ignore case.
var syncLookAt = statxAt

// side looks at the entry name of the folder d, without following a symlink. listed says
// whether d's listing has name: if it does not but there is an entry all the same, the
// side ignores case and found another entry (alias).
func (s *scanner) side(d *dirHandle, name string, listed bool) (side syncSide, alias bool, err error) {
	st, err := syncLookAt(d.fd(), name)
	if errors.Is(err, unix.ENOENT) {
		return syncSide{}, false, nil
	} else if err != nil {
		return syncSide{}, false, &fs.PathError{Op: "statx", Path: d.join(name), Err: err}
	}
	side, err = describeSide(d, name, st)
	return side, err == nil && !listed, err
}

// describeSide is the side of the entry name of d that st describes.
func describeSide(d *dirHandle, name string, st *unix.Statx_t) (syncSide, error) {
	var err error
	side := syncSide{size: int64(st.Size), mtime: statxMtime(st), id: statxID(st), st: st}
	switch mode := statxMode(st.Mode); {
	case mode.IsRegular():
		side.kind = sideFile
	case mode.IsDir():
		side.kind, side.size = sideFolder, 0
	case mode&fs.ModeSymlink != 0:
		side.kind = sideLink
		if side.target, err = readlinkIn(d, name); err != nil {
			return syncSide{}, err
		}
	default:
		side.kind = sideSpecial
	}
	return side, nil
}

// folder handles the entry name of lh and rh when a folder is on at least one side: on
// both, it goes into them; on one only, the folder is one item, measured; against a file,
// it is blocked. A folder on another mount, or that is the other tree's top, is blocked
// and never entered.
func (s *scanner) folder(lh, rh *dirHandle, rel, name string, l, r syncSide, depth int) error {
	if l.kind != r.kind && l.present() && r.present() {
		_, why := classifySync(l, r)
		s.block(lh, rh, rel, name, l, r, why)
		return nil
	}
	for i, side := range []struct {
		d *dirHandle
		s syncSide
	}{{lh, l}, {rh, r}} {
		if !side.s.present() {
			continue
		}
		key := statxKey(side.s.st)
		if key == s.tops[0] || key == s.tops[1] {
			s.block(lh, rh, rel, name, l, r, "it is the other side's folder")
			return nil
		}
		if mount, err := mountOf(side.d.fd(), name); err != nil {
			s.errs = append(s.errs, &fs.PathError{Op: "statx", Path: side.d.join(name), Err: err})
			s.block(lh, rh, rel, name, l, r, "could not be looked at")
			return nil
		} else if otherMount(name, s.mounts[i], mount) != nil {
			s.block(lh, rh, rel, name, l, r, "a mount point; Sync never enters one")
			return nil
		}
	}
	if !l.present() || !r.present() { // Only on one side: one item, the whole folder
		d, side, state := lh, &l, syncLeftOnly
		if !l.present() {
			d, side, state = rh, &r, syncRightOnly
		}
		holds := false
		n := treeWalkAt(s.ctx, d, name, func(st *unix.Statx_t) {
			holds = holds || statxKey(st) == s.tops[0] || statxKey(st) == s.tops[1]
		})
		if err := s.ctx.Err(); err != nil {
			return err
		}
		if holds { // Copied, it would go into itself; trashed, the other tree would go with it
			s.block(lh, rh, rel, name, l, r, "it holds the other side's folder")
			return nil
		}
		side.size, side.files, side.newest, side.partial = n.bytes, n.files, n.newest, n.incomplete
		why := ""
		if n.incomplete {
			why = "could not be read in full"
		}
		s.prog.addFiles(1)
		s.entries = append(s.entries, syncEntry{rel: rel, name: name, left: l, right: r, ldir: lh.node, rdir: rh.node,
			state: state, why: why, action: defaultSyncAction(state)})
		return nil
	}
	lc, _, lerr := lh.openChild(name, l.st)
	if lerr != nil {
		s.childErr(lh, rh, rel, name, l, r, lh.join(name), lerr)
		return nil
	}
	defer lc.close()
	rc, _, rerr := rh.openChild(name, r.st)
	if rerr != nil {
		s.childErr(lh, rh, rel, name, l, r, rh.join(name), rerr)
		return nil
	}
	defer rc.close()
	back := descend(depth+1, lh, rh) // Deep in the trees, the folders above are closed meanwhile
	before := len(s.entries)
	err := s.walk(lc, rc, rel, depth+1)
	if isCancel(err) {
		_ = back()
		return err
	}
	if err != nil { // Nothing of it is in the plan: what was read of it goes too
		s.truncate(before)
		s.errs = append(s.errs, fmt.Errorf("%s: %w; what is in it is not in the plan", rel, err))
		s.block(lh, rh, rel, name, l, r, "could not be read: "+err.Error())
	}
	// A folder above that cannot be opened again ends its own walk too: the caller drops
	// what was read of it, this folder included.
	return back()
}

// truncate drops the entries from n on, and the content compares of them.
func (s *scanner) truncate(n int) {
	s.entries = s.entries[:n]
	s.pairs = slices.DeleteFunc(s.pairs, func(i int) bool { return i >= n })
}

// childErr records a folder pair that could not be entered.
func (s *scanner) childErr(lh, rh *dirHandle, rel, name string, l, r syncSide, path string, err error) {
	if errors.Is(err, errSwapped) {
		err = fmt.Errorf("%s %w", path, errSyncSwapped)
	}
	s.errs = append(s.errs, err)
	s.block(lh, rh, rel, name, l, r, "could not be read: "+err.Error())
}

// compareContents compares, byte for byte, the files of equal size the walk found on both
// sides, and makes those of the same content the same, and those of another content
// different. A pair that cannot be compared is reported, and is different unless the walk
// found one newer: never the same.
// It returns only a cancel.
func (s *scanner) compareContents() error {
	var total int64
	for _, i := range s.pairs {
		total += 2 * s.entries[i].left.size
	}
	s.prog.start(total, int64(len(s.pairs)))
	var lo, ro dirOpener
	defer lo.close()
	defer ro.close()
	for _, i := range s.pairs {
		if err := s.prog.wait(s.ctx); err != nil {
			return err
		}
		e := &s.entries[i]
		s.prog.current(e.rel)
		same, read, err := s.sameContent(&lo, &ro, e)
		if !isCancel(err) { // What it did not read of the pair counts as done: the bar ends full
			s.prog.addBytes(max(2*e.left.size-read, 0))
		}
		switch {
		case isCancel(err):
			return err
		case err != nil: // Not known to be the same: never left as such
			s.errs = append(s.errs, fmt.Errorf("%s: contents not compared: %w", e.rel, err))
			s.notCompared++
			if e.state == syncSame {
				e.state, e.why = syncDiffers, ""
			}
			e.why = joinWhy(e.why, "contents not compared")
		case same:
			e.state, e.why = syncSame, "same content"
			if !e.left.mtime.Equal(e.right.mtime) {
				e.why = "same content, other times"
			}
		case e.state == syncSame:
			e.state, e.why = syncDiffers, "contents differ"
		default:
			e.why = joinWhy(e.why, "contents differ")
		}
		e.action = defaultSyncAction(e.state)
		s.prog.addFiles(1)
	}
	return nil
}

// joinWhy adds b to the reason a.
func joinWhy(a, b string) string {
	if a == "" {
		return b
	}
	return a + "; " + b
}

// errSyncChanged is a file that is no longer what the scan saw.
var errSyncChanged = errors.New("changed since the scan; it was left as it is (scan again)")

// sameContent compares the two files of e, each opened through its folder reopened from
// the top, and refused unless it is still the file scanned.
func (s *scanner) sameContent(lo, ro *dirOpener, e *syncEntry) (same bool, read int64, err error) {
	open := func(o *dirOpener, dir *dirNode, side syncSide) (*os.File, error) {
		d, err := o.reopen(dir)
		if err != nil {
			return nil, err
		}
		f, st, err := d.openFile(e.name, side.st)
		if err != nil {
			return nil, err
		}
		if statxID(st) != side.id || int64(st.Size) != side.size || !statxMtime(st).Equal(side.mtime) {
			f.Close()
			return nil, fmt.Errorf("%s %w", f.Name(), errSyncChanged)
		}
		return f, nil
	}
	lf, err := open(lo, e.ldir, e.left)
	if err != nil {
		return false, 0, err
	}
	defer lf.Close()
	rf, err := open(ro, e.rdir, e.right)
	if err != nil {
		return false, 0, err
	}
	defer rf.Close()
	lb, rb := make([]byte, copyChunk), make([]byte, copyChunk)
	for {
		if err := s.prog.wait(s.ctx); err != nil {
			return false, read, err
		}
		ln, lerr := io.ReadFull(lf, lb)
		rn, rerr := io.ReadFull(rf, rb)
		s.prog.addBytes(int64(ln + rn))
		read += int64(ln + rn)
		if !bytes.Equal(lb[:ln], rb[:rn]) {
			return false, read, nil
		}
		lend := errors.Is(lerr, io.EOF) || errors.Is(lerr, io.ErrUnexpectedEOF)
		rend := errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF)
		switch {
		case lerr != nil && !lend:
			return false, read, lerr
		case rerr != nil && !rend:
			return false, read, rerr
		case lend || rend:
			return lend && rend, read, nil
		}
	}
}

// syncOp is one thing a run does: an entry and its action (copy across or trash).
type syncOp struct {
	entry  syncEntry
	action syncAction
}

// syncOps is the plan of a run: the entries of scan that pick takes, with their actions,
// in the scan's order; those that do nothing or are skipped are left out. It is pure.
func syncOps(entries []syncEntry, action func(i int) syncAction, pick func(i int) bool) []syncOp {
	var ops []syncOp
	for i, e := range entries {
		a := action(i)
		if !pick(i) || a == syncNothing || a == syncSkip || allowSync(e, a) != nil {
			continue
		}
		ops = append(ops, syncOp{entry: e, action: a})
	}
	return ops
}

// from and to are the sides an op copies from and to; for a trash, from is the side
// trashed.
func (op syncOp) from() (syncSide, *dirNode) {
	e := op.entry
	if op.action == syncToLeft || op.action == syncTrash && !e.left.present() {
		return e.right, e.rdir
	}
	return e.left, e.ldir
}

func (op syncOp) to() (syncSide, *dirNode) {
	e := op.entry
	if op.action == syncToLeft {
		return e.left, e.ldir
	}
	return e.right, e.rdir
}

// leftSide reports whether the op works from (or trashes on) the left side.
func (op syncOp) leftSide() bool {
	return op.action == syncToRight || op.action == syncTrash && op.entry.left.present()
}

// count is what op moves, for the progress: bytes and files.
func (op syncOp) count() (int64, int64) {
	s, _ := op.from()
	switch {
	case op.action == syncTrash:
		return 0, 1
	case s.kind == sideFolder:
		return s.size, s.files
	case s.kind == sideFile:
		return s.size, 1
	}
	return 0, 1
}

// syncTotals adds up the ops: files and bytes copied each way, and items trashed.
type syncTotals struct {
	toRight, toLeft           int
	toRightBytes, toLeftBytes int64
	trash, overwriteNewer     int
}

func totalsOf(ops []syncOp) syncTotals {
	var t syncTotals
	for _, op := range ops {
		b, _ := op.count()
		switch op.action {
		case syncToRight:
			t.toRight++
			t.toRightBytes += b
		case syncToLeft:
			t.toLeft++
			t.toLeftBytes += b
		case syncTrash:
			t.trash++
		}
		if overwritesNewer(op.entry, op.action) {
			t.overwriteNewer++
		}
	}
	return t
}

// syncRun is a run of the plan: what syncJob does.
type syncRun struct {
	left, right     string
	leftID, rightID fileID // The tops, to find the panes showing them
	ops             []syncOp
	opts            copyOptions
}

// syncGroup is the ops of one kind between one pair of folders: one batch of the engine.
type syncGroup struct {
	action   syncAction
	left     bool     // For a trash: the side trashed
	from, to *dirNode // For a trash, from only
	ops      []syncOp
}

// groups puts the ops into batches, copies first and trashes last, each in the order of
// the plan.
func (r syncRun) groups() []syncGroup {
	type key struct {
		action   syncAction
		left     bool
		from, to *dirNode
	}
	var groups []syncGroup
	index := map[key]int{}
	for _, trash := range []bool{false, true} {
		for _, op := range r.ops {
			if (op.action == syncTrash) != trash {
				continue
			}
			_, from := op.from()
			k := key{action: op.action, left: op.leftSide(), from: from}
			if !trash {
				_, k.to = op.to()
			}
			i, ok := index[k]
			if !ok {
				i = len(groups)
				index[k] = i
				groups = append(groups, syncGroup{action: k.action, left: k.left, from: k.from, to: k.to})
			}
			groups[i].ops = append(groups[i].ops, op)
		}
	}
	return groups
}

// syncProgress is the job's progress for a batch of the run: the run sets the totals
// once, so the batches' own are ignored, and names are given relative to the tops.
type syncProgress struct {
	progress
	dir string
}

func (p syncProgress) start(int64, int64)  {}
func (p syncProgress) current(name string) { p.progress.current(filepath.Join(p.dir, name)) }

// checkScanned returns an error unless the entry name of the folder d is still exactly s,
// as the scan saw it: identity with change time, size and modification time.
func checkScanned(d *dirHandle, name string, s syncSide) error {
	st, err := statxAt(d.fd(), name)
	if err != nil {
		return &fs.PathError{Op: "statx", Path: d.join(name), Err: err}
	}
	if statxID(st) != s.id || !statxMtime(st).Equal(s.mtime) || s.kind == sideFile && int64(st.Size) != s.size {
		return fmt.Errorf("%s %w", d.join(name), errSyncChanged)
	}
	return nil
}

// relOf is the folder dir relative to the top of its tree, "" for the top.
func relOf(dir *dirNode) string {
	var parts []string
	for n := dir; n != nil && n.parent != nil; n = n.parent {
		parts = append(parts, n.name)
	}
	slices.Reverse(parts)
	return filepath.Join(parts...)
}

// work runs the plan: see the top of the file.
func (r syncRun) work(ctx context.Context, prog progress) (result, error) {
	var bytes, files int64
	for _, op := range r.ops {
		b, f := op.count()
		if op.action != syncTrash {
			b *= r.opts.byteFactor()
		}
		bytes, files = bytes+b, files+f
	}
	prog.start(bytes, files)
	msg := syncDoneMsg{left: r.left, right: r.right, leftID: r.leftID, rightID: r.rightID}
	var errs []error
	var lo, ro dirOpener // One per side, so a batch holds its two folders at once
	defer lo.close()
	defer ro.close()
	opener := func(left bool) *dirOpener {
		if left {
			return &lo
		}
		return &ro
	}
	done := 0
	for _, g := range r.groups() {
		if prog.wait(ctx) != nil {
			errs = append(errs, cancelLine("%s cancelled: %d of %d items not done", syncTitle, len(r.ops)-done, len(r.ops)))
			break
		}
		var err error
		if g.action == syncTrash {
			err = r.trashGroup(ctx, g, prog, &msg)
		} else {
			err = r.copyGroup(ctx, g, opener(g.action == syncToRight), opener(g.action == syncToLeft), prog, &msg)
		}
		done += len(g.ops)
		if err != nil {
			errs = append(errs, err)
		}
		if isCancel(err) {
			if done < len(r.ops) {
				errs = append(errs, cancelLine("%s cancelled: %d more items not done", syncTitle, len(r.ops)-done))
			}
			break
		}
	}
	msg.err = errors.Join(errs...)
	return msg, msg.err
}

// copyGroup copies a batch of the run with the engine, into its destination folder
// reopened and checked from the top; each source, and each file it overwrites, must still
// be what the scan saw.
func (r syncRun) copyGroup(ctx context.Context, g syncGroup, src, dst *dirOpener, prog progress, msg *syncDoneMsg) error {
	notDone := func(err error) error {
		return fmt.Errorf("%s: %w; %d items not synced", syncTitle, err, len(g.ops))
	}
	from, err := src.reopen(g.from)
	if err != nil {
		return notDone(err)
	}
	var items []transferItem
	var targets []syncSide // What each item overwrites, if anything
	var errs []error
	for _, op := range g.ops {
		s, _ := op.from()
		d, _ := op.to()
		if err := checkScanned(from, op.entry.name, s); err != nil {
			errs = append(errs, err)
			continue
		}
		f := file{Name: op.entry.name, Path: from.join(op.entry.name), Size: s.size, ModTime: s.mtime,
			IsDir: s.kind == sideFolder, IsSymlink: s.kind == sideLink, ID: s.id}
		it := cleanItem(f) // A free destination is only created, never replacing what appeared
		if d.present() {   // Overwritten only while it is still the file planned, and older if it was
			it.replace, it.dstID = true, d.id
			it.ifOlder = !overwritesNewer(op.entry, op.action)
		}
		items, targets = append(items, it), append(targets, d)
	}
	if len(items) == 0 {
		return errors.Join(errs...)
	}
	to, err := dst.reopen(g.to)
	if err != nil {
		return errors.Join(append(errs, notDone(err))...)
	}
	kept := items[:0]
	for i, it := range items {
		if it.replace { // The engine checks the target again; this is the scan's own view of it
			if err := checkScanned(to, it.file.Name, targets[i]); err != nil {
				errs = append(errs, err)
				continue
			}
		}
		kept = append(kept, it)
	}
	items = kept
	if len(items) == 0 {
		return errors.Join(errs...)
	}
	res, err := transferBatchAt(ctx, items, to, false, r.opts, syncProgress{progress: prog, dir: relOf(g.to)})
	msg.copied += len(res.placed)
	if res.notice != "" {
		msg.notice = res.notice
	}
	if err != nil {
		errs = append(errs, fmt.Errorf("%s into %s: %w", syncTitle, to.path(), err))
	}
	return errors.Join(errs...)
}

// trashGroup moves a batch of the run to the trash, each item checked to be what the
// scan saw in its folder reopened from the top. An item whose filesystem has no usable
// trash is kept, and said so: Sync never deletes for good.
func (r syncRun) trashGroup(ctx context.Context, g syncGroup, prog progress, msg *syncDoneMsg) error {
	var o dirOpener // Fresh: every folder on the way checked again now
	defer o.close()
	dir, err := o.reopen(g.from)
	if err != nil {
		return fmt.Errorf("%s: %w; %d items not trashed", syncTitle, err, len(g.ops))
	}
	var files []file
	var errs []error
	for _, op := range g.ops {
		s, _ := op.from()
		if err := checkScanned(dir, op.entry.name, s); err != nil {
			errs = append(errs, err)
			continue
		}
		if s.kind == sideFolder { // What is in it too: the user decided on what the scan measured
			n := treeSizeAt(ctx, dir, op.entry.name)
			if err := ctx.Err(); err != nil {
				return errors.Join(append(errs, cancelLine("%s cancelled: %d items not trashed", syncTitle, len(g.ops)))...)
			}
			if n.incomplete { // It may hold what cannot be seen: never moved away whole
				errs = append(errs, fmt.Errorf("%s %w", dir.join(op.entry.name), errSyncPartial))
				continue
			}
			if n.bytes != s.size || n.files != s.files || n.newest != s.newest {
				errs = append(errs, fmt.Errorf("%s %w; it holds %d files, %s now", dir.join(op.entry.name), errSyncChanged, n.files, byteCount(n.bytes)))
				continue
			}
		}
		files = append(files, file{Name: op.entry.name, Path: dir.join(op.entry.name), Size: s.size, ModTime: s.mtime,
			IsDir: s.kind == sideFolder, IsSymlink: s.kind == sideLink, ID: s.id})
	}
	if len(files) == 0 {
		return errors.Join(errs...)
	}
	res := trashFilesIn(ctx, dir, files, syncProgress{progress: prog, dir: relOf(g.from)})
	msg.trashed = append(msg.trashed, res.trashed...)
	errs = append(errs, res.err)
	for _, line := range errorLines(res.noTrashErr) {
		errs = append(errs, fmt.Errorf("%s; it was kept (Sync never deletes for good)", line))
	}
	return errors.Join(errs...)
}

// syncJob is the job that runs a plan. It touches both trees, and the trashes of their
// filesystems when it trashes, so that jobs on them wait for it and it for them.
func syncJob(run syncRun) jobSpec {
	t := totalsOf(run.ops)
	return jobSpec{
		kind:     jobSync,
		title:    fmt.Sprintf("%s %s and %s", syncTitle, run.left, run.right),
		dest:     run.right,
		from:     run.left,
		paths:    []string{run.left, run.right},
		undoWait: t.trash > 0,
		morePaths: func() []string {
			// Nothing a sync trashes is on another mount than its tree's top (the scan never
			// enters one), so the tops' trashes are all it may touch.
			tops := map[string]bool{}
			for _, op := range run.ops {
				if op.action == syncTrash {
					if op.leftSide() {
						tops[run.left] = true
					} else {
						tops[run.right] = true
					}
				}
			}
			var dirs []string
			for top := range tops {
				more, _ := trashPlaces(top)
				dirs = append(dirs, more...)
			}
			slices.Sort(dirs)
			return slices.Compact(dirs)
		},
		work: run.work,
		skipped: func(err error) result {
			return syncDoneMsg{left: run.left, right: run.right, leftID: run.leftID, rightID: run.rightID, err: err}
		},
	}
}

// syncDoneMsg is the result of a sync job.
type syncDoneMsg struct {
	left, right     string
	leftID, rightID fileID
	copied          int           // Items that went through whole
	trashed         []trashedItem // On the undo stack as one entry
	notice          string        // See batchResult.notice
	err             error
}

// apply puts what was trashed on the undo stack, reports the errors and reloads both
// panes, even after a failure: part of the plan may have gone through.
func (msg syncDoneMsg) apply(m *model) tea.Cmd {
	if len(msg.trashed) > 0 {
		m.undo.push(trashUndo(msg.trashed))
	}
	cmd := m.reportError(msg.err)
	if msg.err == nil {
		note := fmt.Sprintf("%s: %d copied", syncTitle, msg.copied)
		if n := len(msg.trashed); n > 0 {
			note += fmt.Sprintf(", %d trashed", n)
		}
		if msg.notice != "" {
			note += " · " + msg.notice
		}
		cmd = tea.Batch(cmd, m.notify(note))
	} else if msg.notice != "" {
		cmd = tea.Batch(cmd, m.notify(msg.notice))
	}
	var cmds []tea.Cmd
	for _, p := range m.panes() { // Those on either tree: the tops (panesShowing) or below
		showing := slices.Contains(m.panesShowing(localFS{}, msg.left, msg.leftID), p) ||
			slices.Contains(m.panesShowing(localFS{}, msg.right, msg.rightID), p)
		if showing || isLocal(p.source) && (within(p.path, msg.left) || within(p.path, msg.right)) {
			cmds = append(cmds, p.refreshCmd(""))
		}
	}
	return tea.Batch(append(cmds, cmd)...)
}

// scanJob is the job that scans the trees at left and right (see scanTrees). It only
// reads: no paths, so it waits for no job.
func scanJob(left, right string, leftID, rightID fileID, content bool) jobSpec {
	what := "Scan"
	if content {
		what = "Scan and compare the contents of"
	}
	return jobSpec{
		kind:  jobScan,
		title: fmt.Sprintf("%s %s and %s, to synchronize them", what, left, right),
		dest:  right,
		from:  left,
		work: func(ctx context.Context, prog progress) (result, error) {
			scan, err := scanTrees(ctx, left, right, leftID, rightID, content, prog)
			if isCancel(err) || scan.entries == nil && err != nil {
				return syncScannedMsg{scan: scan, err: err, failed: true}, err
			}
			// Folders not read are in the plan as blocked entries, and in the log: the
			// job did its work.
			return syncScannedMsg{scan: scan, err: err}, nil
		},
		skipped: func(err error) result { return syncScannedMsg{err: err, failed: true} },
	}
}

// syncScannedMsg is the result of a scan: the plan to show, or why there is none.
type syncScannedMsg struct {
	scan   syncScan
	err    error // A scan that failed; or, with a plan, what it could not look at
	failed bool  // No plan: cancelled, or the tops could not be read
}

// apply opens the plan below any dialog open now (it comes from a result), or says why
// there is none. What the scan could not look at goes to the log, and stays in the plan
// as blocked entries.
func (msg syncScannedMsg) apply(m *model) tea.Cmd {
	if msg.failed {
		if isCancel(msg.err) {
			return m.notify(errorLines(msg.err)[0])
		}
		return m.reportError(msg.err)
	}
	cmd := m.reportError(msg.err)
	if !slices.ContainsFunc(msg.scan.entries, func(e syncEntry) bool { return e.state != syncSame }) {
		note := fmt.Sprintf("%s: no differences (%d entries the same)", syncTitle, len(msg.scan.entries))
		return tea.Batch(cmd, m.notify(note))
	}
	m.notice = "" // "Scanning…" is over
	m.openBelow(newSyncModal(msg.scan))
	if n := msg.scan.notCompared; n > 0 {
		cmd = tea.Batch(cmd, m.notify(fmt.Sprintf("%s: contents of %d files not compared (see the log); they are not taken as the same", syncTitle, n)))
	}
	return cmd
}

// errSyncSource is the refusal of a pane on a source whose paths are not local.
var errSyncSource = fmt.Errorf("%s works on the local filesystem only", syncTitle)

// syncDirs is the run function of Synchronize Directories: it scans the two panes'
// folders as a job, whose result opens the plan. It refuses, as Compare does, a pane on
// another source, a pane still reading its listing or whose listing is incomplete, one
// folder in both panes, and one inside the other by path (the scan also refuses it by
// identity).
func (m *model) syncDirs() tea.Cmd {
	l, r := &m.leftPane, &m.rightPane
	if !isLocal(l.source) || !isLocal(r.source) {
		return m.reportError(errSyncSource)
	}
	if l.pending != 0 || r.pending != 0 || l.shownSeq < 0 || r.shownSeq < 0 {
		return m.notify("A pane is still being read; synchronize again in a moment")
	}
	for _, p := range m.panes() {
		if !p.complete {
			return m.reportError(fmt.Errorf("%s: %s could not be read in full (see the log); fix it, reload and try again", syncTitle, safeText(p.path)))
		}
	}
	if l.path == r.path || l.dirID.same(r.dirID) {
		return m.notify("Both panes show the same directory")
	}
	if within(l.path, r.path) || within(r.path, l.path) {
		return m.notify("One pane's folder is inside the other's; choose two separate folders")
	}
	return m.startScan(l.path, r.path, l.dirID, r.dirID, false)
}

// scanning reports whether the scan of a sync is running or waiting.
func (m *model) scanning() bool {
	return slices.ContainsFunc(m.jobs.list(), func(in jobInfo) bool { return in.kind == jobScan && in.state.active() })
}

// startScan starts the scan of a sync, unless one is running.
func (m *model) startScan(left, right string, leftID, rightID fileID, content bool) tea.Cmd {
	if m.scanning() {
		return m.notify("Already scanning folders to synchronize")
	}
	return tea.Batch(m.startJob(scanJob(left, right, leftID, rightID, content)),
		m.notify("Scanning the folders; the plan opens when it is done"))
}
