package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// The import engine: a copy out of an importSource (an archive, a remote filesystem) into a
// local folder. The source is only read, through its List and Open, by the paths its own
// listings give, never by OS paths joined from them; the destination is written with the
// copy engine's helpers (copy.go, fdwalk.go), relative to open folders, so it keeps every
// rule of the top of copy.go that concerns the destination.
//
// The source is not trusted: an archive is anyone's file, a server anyone's machine.
//
//   - Names. Every name of a listing must be a name (checkImported: not empty, ".", "..",
//     with no "/" or NUL, at most NAME_MAX bytes); any other is refused and reported, never
//     turned into one. Two entries of one listing with the same name are both refused, so a
//     symlink and a folder of one name cannot be one after the other.
//   - Where it writes. Every folder below the destination is made (mkdirat) or, in a merge
//     the user chose, opened without following a symlink and only as the folder found
//     (makeDir, openChild): an entry "link" made a symlink earlier in the batch, or one at
//     the destination already, is never gone through by "link/x". Files and symlinks go to
//     a temporary ".twin-copy-*" entry and are renamed into place without replacing (placeOwn,
//     RENAME_NOREPLACE), or over what the user chose to overwrite only while it is still
//     what the plan saw (checkTarget). What the batch put in place itself is never replaced
//     or merged into (target.mine): on a case-insensitive destination "A" and "a" of one
//     listing are one entry, and the second is refused (errAlias), not written over the
//     first.
//   - What it writes. A file must be read to exactly its listed size: it is read through
//     io.LimitReader(size+1), so a member that inflates beyond its listing (a zip bomb) is
//     cut at one byte over and refused, and one that is shorter is refused too. Modes are
//     masked to 0777, never setuid, setgid or sticky, and then by the umask, as tar does
//     for a user; with no permission bits at all (some archives store none) a file gets
//     0644 and a folder 0755, also under the umask. Devices, FIFOs and
//     sockets are skipped and reported. A symlink is made with its target text as listed,
//     never followed, never checked against anything: it is a link, wherever it points. The
//     owner is always the user's (preserve_owner does not apply), and the modification time
//     the listing's, when it has one.
//   - Bounds. A listing whose folders lead back to one above (by path), or a tree deeper
//     than importMaxDepth, is refused. A batch holds at most importMaxEntries entries and
//     importMaxPathBytes bytes of the source's paths (the tree is kept in memory, each
//     entry as its name and its parent), and at most importMaxBytes of files (so that the
//     sum, doubled for verify, never overflows and the free-space check always holds).
//     Beyond them the item that crosses the bound is refused.
//   - The source's code. A panic in its List, Open, Read or Close is caught (guardSource)
//     and fails the entry it was for, its temporary file removed: a decoder's bug is an
//     error, never the end of Twin.
//
// The whole tree of each item is listed first, before anything is written: for the totals
// of the progress and the free-space check, and so that a folder whose listing fails is
// not made at all.
//
// What a failed or cancelled batch leaves: as a copy (see the top of copy.go). Every
// destination file is the old one or the whole new one; the temporary file of the file being
// written when it failed or was cancelled is removed. Files and folders done before stay,
// a folder possibly in part and, when cancelled inside it, still with the owner-only mode
// it was made with (0700) and the time of now; each entry not copied is a line of the
// error. Nothing is undone, and there is no undo entry: an import is a copy.

// importMaxDepth is how many folders deep an import goes; a deeper tree is refused.
const importMaxDepth = 256

// importMaxEntries and importMaxPathBytes bound what a batch lists and keeps in memory: its
// entries, and the bytes of their paths in the source. Variables, for tests.
var (
	importMaxEntries   = 1 << 20
	importMaxPathBytes = 256 << 20
)

// importMaxBytes is the most a batch's files may hold together: half of what an int64
// counts, so that verify's double count never overflows.
const importMaxBytes = math.MaxInt64 / 2

var (
	errImportLonger   = errors.New("is longer than its listing says; it was not copied")
	errImportShorter  = errors.New("is shorter than its listing says; it was not copied")
	errImportSpecial  = errors.New("is a device, FIFO or socket; skipped")
	errImportNoLink   = errors.New("is a symlink whose target is not known; it was not copied")
	errImportLoop     = errors.New("lists a folder above it again; not copied")
	errImportDepth    = fmt.Errorf("is more than %d folders deep; not copied", importMaxDepth)
	errImportSize     = errors.New("is listed with a negative size; it was not copied")
	errImportTooBig   = errors.New("is too big for one batch; not copied")
	errImportNoMtime  = errors.New("has no modification time to compare; not copied")
	errImportTooMany  = errors.New("takes the batch past its limit of entries; not copied")
	errImportPanicked = errors.New("the source failed")
)

// importErrors are the errors an error line puts right after the entry's name.
var importErrors = []error{errImportLonger, errImportShorter, errImportSpecial, errImportNoLink, errImportLoop,
	errImportDepth, errImportSize, errImportTooBig, errImportNoMtime, errImportTooMany}

// checkImported returns an error unless f, an entry a source that is not local listed, may
// be copied out under its name: not "..", and a name that names an entry of the folder it
// goes to, never one somewhere else (checkFileName).
func checkImported(f file) error {
	if f.IsParent {
		return fmt.Errorf("%s: cannot operate on the parent entry", f.Name)
	}
	if err := checkFileName(f.Name); err != nil {
		if len(f.Name) > maxNameBytes { // The error does not name it: its start does
			return fmt.Errorf("%q…: %w; it was not copied", f.Name[:32], err)
		}
		return fmt.Errorf("%w; it was not copied", err)
	}
	return nil
}

// importKind is what an entry of an import is, by its listing.
type importKind int

const (
	entryFile importKind = iota
	entryDir
	entryLink
	entrySpecial
)

// importKindOf tells what the listed f is: a symlink as a symlink, whatever it points at.
func importKindOf(f file) importKind {
	switch {
	case f.IsSymlink || f.Mode&fs.ModeSymlink != 0:
		return entryLink
	case f.Mode&(fs.ModeDevice|fs.ModeCharDevice|fs.ModeNamedPipe|fs.ModeSocket|fs.ModeIrregular) != 0:
		return entrySpecial
	case f.IsDir || f.Mode.IsDir():
		return entryDir
	}
	return entryFile
}

// processUmask is the process's umask, read once at start, when nothing else creates
// files yet: umask(2) can only be read by setting it. Tests set it.
var processUmask = func() fs.FileMode {
	if b, err := os.ReadFile("/proc/self/status"); err == nil { // Linux 4.7: read without setting
		for line := range strings.Lines(string(b)) {
			if v, ok := strings.CutPrefix(line, "Umask:"); ok {
				if n, err := strconv.ParseUint(strings.TrimSpace(v), 8, 32); err == nil {
					return fs.FileMode(n) & 0777
				}
			}
		}
	}
	old := unix.Umask(0o022)
	unix.Umask(old)
	return fs.FileMode(old) & 0777
}()

// importMode is the mode an imported entry of the listed mode gets: its permission bits
// only, or a default where it has none, under the umask.
func importMode(mode fs.FileMode, dir bool) fs.FileMode {
	perm := mode.Perm()
	switch {
	case perm != 0:
	case dir:
		perm = 0755
	default:
		perm = 0644
	}
	return perm &^ processUmask
}

// guardSource calls f, a call into the source, and turns a panic in it into an error
// naming what was being done: the source's code (a decoder, a client) is not Twin's.
func guardSource(what string, f func() error) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("%w (%s): %v", errImportPanicked, what, r)
		}
	}()
	return f()
}

// guardedReader is a reader of the source whose panics are errors (see guardSource).
type guardedReader struct{ r io.Reader }

// A count outside 0..len(p) is an error too, with nothing read: io.ReadFull would panic on
// it, outside the recover.
func (g guardedReader) Read(p []byte) (n int, err error) {
	err = guardSource("read", func() error {
		var rerr error
		n, rerr = g.r.Read(p)
		return rerr
	})
	if n < 0 || n > len(p) {
		return 0, fmt.Errorf("%w (read): it returned %d bytes for a buffer of %d", errImportPanicked, n, len(p))
	}
	return n, err
}

// importNode is an entry of an import's tree as its listing gave it. It keeps its name
// and its parent, not its path in the batch, which rel builds for messages: a deep tree
// would otherwise hold its paths over and over.
type importNode struct {
	f        file
	parent   *importNode
	children []*importNode // A folder's entries that may be copied
	// incomplete: some of the folder's entries are refused or could not be listed, each a
	// line of the batch's errors already.
	incomplete bool
}

// rel is n relative to the batch's folder, for messages and progress.
func (n *importNode) rel() string {
	if n.parent == nil {
		return n.f.Name
	}
	return filepath.Join(n.parent.rel(), n.f.Name)
}

// importer runs one import batch. It borrows a copier for what is the same as a copy: the
// reading in chunks, verify, the error lines and what the batch put in place (mine).
type importer struct {
	*copier
	src       Source
	entries   int      // Entries listed in the batch so far
	pathBytes int      // Bytes of their paths
	notes     []string // What listings said besides (listNote), for the notice
}

// importBatch copies items of src, an importSource, into the local folder destDir, only if
// it is still destID when that is known; see importBatchAt.
func importBatch(ctx context.Context, items []transferItem, src Source, destDir string, destID fileID, opts copyOptions, prog progress) (batchResult, error) {
	dst, dstSt, err := openTop(destDir)
	if err != nil {
		return batchResult{}, fmt.Errorf("%s: %w", transferAction(false), err)
	}
	defer dst.close()
	if destID.known() && !destID.same(statxID(dstSt)) {
		return batchResult{}, fmt.Errorf("%s: %s %w; nothing was copied", transferAction(false), destDir, errDestReplaced)
	}
	return importBatchAt(ctx, items, src, dst, opts, prog)
}

// importBatchAt copies items of src, an importSource, into the open local folder dst, which
// the caller closes: the clean ones without replacing anything, the ones chosen for
// overwriting only while they are still what the plan saw, merging folders the user chose
// to merge. It lists every item's tree first, checks the batch fits, then copies, keeps
// going after a failure and returns one error line per entry not copied, and in the
// result's notice what listings said besides. Cancelling ctx stops it within a chunk of a
// file. See the top of the file for the rules, and what a partial batch leaves.
func importBatchAt(ctx context.Context, items []transferItem, src Source, dst *dirHandle, opts copyOptions, prog progress) (batchResult, error) {
	opts.follow, opts.preserveOwner = false, false // A source's links are links; the owner is the user's
	im := &importer{copier: &copier{ctx: ctx, prog: prog, opts: opts, mine: map[fileKey]bool{}}, src: src}
	done := func() (batchResult, error) {
		return batchResult{notice: strings.Join(im.notes, "; ")}, errors.Join(capLines(im.errs, importMaxErrLines)...)
	}

	names := make(map[string]int, len(items))
	for _, it := range items {
		names[it.dstName()]++
	}
	trees := make([]*importNode, len(items))
	var total treeCount
	for i, it := range items {
		if ctx.Err() != nil {
			im.cancelled(false, 0, len(items))
			return done()
		}
		if err := checkImported(it.file); err != nil {
			im.errs = append(im.errs, err)
			continue
		}
		if err := checkFileName(it.dstName()); err != nil { // Never a path to somewhere else
			im.fail(it.label(), err)
			continue
		}
		if n := names[it.dstName()]; n > 1 { // planBatch refuses them; never one over the other
			im.errs = append(im.errs, errSameName(it.dstName(), n))
			continue
		}
		if it.ifOlder && it.file.ModTime.IsZero() { // Nothing to tell it older by
			im.fail(it.label(), errImportNoMtime)
			continue
		}
		node := &importNode{f: it.file}
		before, entries, pathBytes := total, im.entries, im.pathBytes
		err := im.count(node)
		if err == nil {
			err = im.scan(node, 0, map[string]bool{}, &total)
		}
		if err != nil {
			if isCancel(err) {
				im.cancelled(false, 0, len(items))
				return done()
			}
			total, im.entries, im.pathBytes = before, entries, pathBytes // Not copied: not counted
			im.fail(it.label(), err)
			continue
		}
		trees[i] = node
	}
	if err := checkImportSpace(dst, total.bytes); err != nil {
		im.errs = append(im.errs, err)
		return done()
	}
	prog.start(total.bytes*opts.byteFactor(), total.files)

	for i, it := range items {
		if prog.wait(ctx) != nil { // Blocks while the job is paused
			im.cancelled(false, i, len(items))
			break
		}
		if trees[i] == nil {
			continue // Refused above
		}
		t := target{replace: it.replace, id: it.dstID, ifOlder: it.ifOlder, srcMtime: it.file.ModTime, mine: im.mine}
		err := im.importEntry(trees[i], dst, it.dstName(), t, 1)
		switch {
		case err == nil, errors.Is(err, errIncomplete):
		case isCancel(err):
			if err != ctx.Err() {
				im.fail(it.label(), err) // Something went wrong besides
			}
			im.cancelled(false, i, len(items))
			return done()
		default:
			im.fail(it.label(), err)
		}
	}
	return done()
}

// importMaxErrLines is the most error lines an import reports one by one; a source can
// list any number of entries it refuses.
const importMaxErrLines = 200

// capLines keeps the first max lines of errs, then says how many more there were. A
// cancel's line is always kept, as the job engine tells a cancelled job by it.
func capLines(errs []error, max int) []error {
	if len(errs) <= max {
		return errs
	}
	kept := slices.Clone(errs[:max])
	more := 0
	for _, err := range errs[max:] {
		if isCancel(err) {
			kept = append(kept, err)
		} else {
			more++
		}
	}
	if more > 0 {
		kept = append(kept, fmt.Errorf("… and %d more entries not copied", more))
	}
	return kept
}

// fail records that the entry rel was not copied.
func (im *importer) fail(rel string, err error) {
	for _, e := range importErrors {
		if errors.Is(err, e) {
			im.errs = append(im.errs, fmt.Errorf("%s %w", rel, err))
			return
		}
	}
	im.copier.fail(rel, err)
}

// fstatfs describes the filesystem of the open folder fd; tests replace it.
var fstatfs = func(fd int, buf *unix.Statfs_t) error {
	return ignoringEINTR(func() error { return unix.Fstatfs(fd, buf) })
}

// checkImportSpace returns an error if need bytes do not fit in the free space of the
// filesystem of dst, the folder open. A filesystem that reports no size is not checked. A
// file being overwritten counts in full, since its new copy is written before the old one
// goes.
func checkImportSpace(dst *dirHandle, need int64) error {
	if need == 0 {
		return nil
	}
	var sf unix.Statfs_t
	if err := fstatfs(dst.fd(), &sf); err != nil {
		return fmt.Errorf("%s: checking the free space in %s: %w", transferAction(false), dst.path(), err)
	}
	if free := freeBytes(&sf); free >= 0 && need > free {
		return fmt.Errorf("%s: %s does not have room for this: it needs %s, and %s is free; nothing was copied",
			transferAction(false), dst.path(), byteCount(need), byteCount(free))
	}
	return nil
}

// count adds the entry n to what the batch holds, or says it would go past a bound.
func (im *importer) count(n *importNode) error {
	im.entries++
	im.pathBytes += len(n.f.Path) + len(n.f.Name) + len(n.f.LinkTarget)
	if im.entries > importMaxEntries || im.pathBytes > importMaxPathBytes {
		return errImportTooMany
	}
	return nil
}

// scan lists the tree of the folder n, depth folders below the batch's folder, into
// n.children, adding its files to total, and returns why n cannot be copied at all: its
// listing failed, it is too deep, too big, or lists a folder above it again (by path,
// above). An entry it refuses is a line of the batch's errors, and makes n incomplete.
func (im *importer) scan(n *importNode, depth int, above map[string]bool, total *treeCount) error {
	switch importKindOf(n.f) {
	case entryDir:
	case entryFile:
		switch {
		case n.f.Size < 0:
			return errImportSize
		case n.f.Size > importMaxBytes-total.bytes:
			return errImportTooBig
		}
		total.bytes += n.f.Size
		total.files++
		return nil
	case entryLink:
		total.files++
		return nil
	default:
		return nil // Refused when copied, with the reason
	}
	if err := im.ctx.Err(); err != nil {
		return err
	}
	if depth >= importMaxDepth {
		return errImportDepth
	}
	if above[n.f.Path] {
		return errImportLoop
	}
	above[n.f.Path] = true
	defer delete(above, n.f.Path)

	var files []file
	err := guardSource("list", func() (err error) {
		files, err = im.src.List(n.f.Path)
		return err
	})
	var note listNote
	switch {
	case err == nil:
	case errors.As(err, &note): // The listing stands as it is, even empty
		im.notes = append(im.notes, fmt.Sprintf("%s: %v", n.rel(), err))
	case len(files) == 0:
		return err // Not read: nothing of it is made
	default:
		im.fail(n.rel(), err) // Read in part: what was read is copied
		n.incomplete = true
	}
	names := make(map[string]int, len(files))
	for _, f := range files {
		names[f.Name]++
	}
	for _, f := range files {
		if f.IsParent {
			continue
		}
		child := &importNode{f: f, parent: n}
		if err := im.count(child); err != nil { // Refused ones too: each is a line to keep
			return err // The whole item: a bound of the batch
		}
		if err := checkImported(f); err != nil {
			im.errs = append(im.errs, fmt.Errorf("%s: %w", n.rel(), err))
			n.incomplete = true
			continue
		}
		if c := names[f.Name]; c > 1 {
			im.errs = append(im.errs, fmt.Errorf("%s: %d entries of its folder are called that; none was copied", child.rel(), c))
			n.incomplete = true
			continue
		}
		if err := im.scan(child, depth+1, above, total); err != nil {
			if isCancel(err) || errors.Is(err, errImportTooMany) || errors.Is(err, errImportTooBig) {
				return err
			}
			im.fail(child.rel(), err)
			n.incomplete = true
			continue
		}
		n.children = append(n.children, child)
	}
	return nil
}

// importEntry copies n to dstName in the folder dst, depth folders below the batch's
// folder (an item is at 1), as t allows replacing what is there.
func (im *importer) importEntry(n *importNode, dst *dirHandle, dstName string, t target, depth int) error {
	switch importKindOf(n.f) {
	case entryDir:
		return im.importDir(n, dst, dstName, t, depth)
	case entryLink:
		return im.importLink(n, dst, dstName, t)
	case entryFile:
		return im.importFile(n, dst, dstName, t)
	}
	return errImportSpecial
}

// importFile copies the file n, through a temporary file of dst put in place whole as
// dstName (see placeOwn), so the destination is what it was or the whole new file. It
// fails, and leaves nothing, unless what it reads is exactly the listed size.
func (im *importer) importFile(n *importNode, dst *dirHandle, dstName string, t target) (err error) {
	rel := n.rel()
	im.prog.current(rel)
	if t.ifOlder { // Not even read when it would not replace what is there
		if _, err := checkTarget(dst, dstName, t); err != nil {
			return err
		}
	}
	var in io.ReadCloser
	if err := guardSource("open", func() (err error) {
		in, err = openIn(im.ctx, im.src, n.f.Path)
		return err
	}); err != nil {
		return err
	}
	inOpen := true
	closeIn := func() error {
		inOpen = false
		// A close that fails otherwise is of a file read whole, or given up: no matter.
		if cerr := guardSource("close", in.Close); errors.Is(cerr, errImportPanicked) {
			return cerr
		}
		return nil
	}
	defer func() {
		if inOpen {
			_ = closeIn() // An error is reported already
		}
	}()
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
			im.prog.addBytes(-written - verified)
			if rmErr := removeOwnTemp(dst, tmpName, tmpKey); rmErr != nil {
				err = fmt.Errorf("%w; removing the temporary file: %w", err, rmErr)
			}
		}
	}()

	sum := sha256.New()
	// One byte over the listed size tells a member that is longer: never more than that.
	r := io.LimitReader(ctxReader{ctx: im.ctx, r: guardedReader{in}}, n.f.Size+1)
	written, err = im.readChunks(r, func(b []byte) error {
		if im.opts.verify {
			sum.Write(b) // A hash.Hash never fails
		}
		_, err := tmp.Write(b)
		return err
	})
	switch {
	case err != nil:
		return err
	case written > n.f.Size:
		return errImportLonger
	case written < n.f.Size:
		return errImportShorter
	}
	if err = closeIn(); err != nil { // Before the copy is put in place, which it fails
		return err
	}
	if err = tmp.Chmod(importMode(n.f.Mode, false)); err != nil {
		return err
	}
	if t.replace || im.opts.verify {
		// On disk before the old file is let go, so that a crash leaves one of the two; for
		// verify, so that it reads back what is on disk.
		if err = syncFile(tmp); err != nil {
			return err
		}
	}
	if im.opts.verify {
		verified, err = im.verifyCopy(tmp, rel, written, sum.Sum(nil))
		if err != nil {
			return err
		}
	}
	if !n.f.ModTime.IsZero() { // Else the time of now, as written
		if err = setMtime(tmp, n.f.ModTime); err != nil {
			return err
		}
	}
	closed = true
	if err = tmp.Close(); err != nil { // Delayed write errors surface here
		return err
	}
	if err = im.ctx.Err(); err != nil {
		return err
	}
	if _, _, err = placeOwn(dst, tmpName, tmpKey, dstName, t); err != nil {
		return err
	}
	im.own(tmpKey)
	im.prog.addFiles(1)
	return nil
}

// importLink makes the symlink n at dstName in the folder dst, with its target as listed:
// made under a temporary name and put in place like a file.
func (im *importer) importLink(n *importNode, dst *dirHandle, dstName string, t target) error {
	if n.f.LinkTarget == "" {
		return errImportNoLink
	}
	im.prog.current(n.rel())
	tmp, tmpKey, err := tempSymlinkIn(dst, n.f.LinkTarget)
	if err != nil {
		return err
	}
	if _, _, err := placeOwn(dst, tmp, tmpKey, dstName, t); err != nil {
		if rmErr := removeOwnTemp(dst, tmp, tmpKey); rmErr != nil {
			err = fmt.Errorf("%w; removing the temporary link: %w", err, rmErr)
		}
		return err
	}
	im.own(tmpKey)
	im.prog.addFiles(1)
	return nil
}

// importDir copies the folder n to dstName in the folder dst: into a new folder, which gets
// n's mode and time once its entries are in, or, when t allows replacing and a folder is
// there, merged into it, replacing its entries of the same names. It goes on after an entry
// fails and returns errIncomplete; the entries copied stay.
func (im *importer) importDir(n *importNode, dst *dirHandle, dstName string, t target, depth int) (err error) {
	created, into, err := makeDir(dst, dstName, t)
	if err != nil {
		return err
	}
	defer into.close()
	if created {
		im.own(into.node.key)
	}
	inner := target{replace: !created, mine: im.mine} // Entries of a new folder are created; a merge's replace
	back := descend(depth, dst)                       // Deep in the tree, the folders above are closed meanwhile
	defer func() {
		if berr := back(); berr != nil && err == nil {
			err = berr
		}
	}()
	incomplete := n.incomplete
	for _, child := range n.children {
		if err := im.ctx.Err(); err != nil {
			return err
		}
		if into.err != nil {
			return into.err
		}
		err := im.importEntry(child, into, child.f.Name, inner, depth+1)
		switch {
		case err == nil:
		case isCancel(err):
			return err
		case errors.Is(err, errIncomplete):
			incomplete = true
		default:
			im.fail(child.rel(), err)
			incomplete = true
		}
	}
	if created {
		if err := into.f.Chmod(importMode(n.f.Mode, true)); err != nil {
			return err
		}
		if !n.f.ModTime.IsZero() { // Last: adding the entries changed it
			if err := setMtime(into.f, n.f.ModTime); err != nil {
				return err
			}
		}
	}
	if incomplete {
		return errIncomplete
	}
	return nil
}
