package main

import (
	"archive/tar"
	"archive/zip"
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/klauspost/compress/flate"
	"github.com/klauspost/compress/gzip"
	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
)

// Pack (Alt+F5): a new archive of the targets of the active pane in the other pane's
// folder, as zip, tar.gz, tar.zst or tar. Twin only ever makes a new archive: it never
// changes one that exists, and never writes over a name that is taken.
//
// Plan. checkPack, pure, refuses what can never be packed before anything is touched: "..",
// an archive name that is not one entry of a folder (checkFileName), and two targets with
// the same name (search results from different folders), which would be one entry of the
// archive. The dialog also refuses a name the destination pane lists already.
//
// Execute. A job (jobPack) opens the destination folder only if it is still the one the
// pane listed (errDestReplaced otherwise) and the folder of the targets only if it is still
// the one listed (a search result's folder only if it is the one the result was found in);
// each target must still be the entry listed. The archive is written to a new temporary
// ".twin-pack-*" file in the destination folder, fsynced, given the mode of a new file
// (0666 less the umask), and put in place with RENAME_NOREPLACE: a name taken meanwhile is
// refused (errNameTaken) and what is there kept. The folder is fsynced after.
//
// The walk goes by descriptor (fdwalk.go): every folder below a target is opened relative
// to its parent without following a symlink, and only if it is what was looked at.
//
//   - A symlink is stored as a link, with its target text, never followed.
//   - Devices, FIFOs and sockets are skipped and reported: an archive of them would be
//     extracted as what they are, and reading one could block forever.
//   - A folder on another mount than the target it is in is skipped and reported, as a copy
//     skips it (a target that is itself a mount point is packed: the user chose it).
//   - The archive's own temporary file is never packed (recognised by device and inode),
//     so a folder packed into itself, or into a folder inside it, holds no copy of the
//     archive being written.
//   - Names in the archive are relative, "/"-separated, each component a name read from a
//     folder (never "..", never absolute). A tar keeps a name's bytes as they are (GNU format
//     for a name that is not UTF-8: a PAX header must be UTF-8); a zip sets its UTF-8 flag
//     only for a name that is valid UTF-8.
//   - Hard links: a tar stores each further name of a file as a hard link entry to the first
//     one packed; a zip has no such entry, so it stores the data again.
//   - Modes keep the permission bits and setuid, setgid and sticky; a tar also stores the
//     numeric owner and group. Times: the modification time (in whole seconds for a tar).
//
// A file whose content does not match its size before it is read (procfs and sysfs list
// sizes of 0 and 4096 whatever they hold: sizeHolds) is left out, as unreadable entries are.
// If every target is left out, no archive is made at all.
//
// A file that changes while it is read (its size or modification time differ after, it
// ends early, or there is more after its size) fails the whole pack: an archive is meant to hold the files as they were, and
// a tar's header is written before the file's data. An entry that cannot be read at all
// (no permission, gone, swapped for another) is left out and named, and the archive is
// still made: the job then ends with those lines, so it shows as failed, and the notice
// says how many were left out.
//
// Space. A tar takes about what its files take, and is checked against the free space
// first; a compressed archive cannot be known in advance, and a full disk fails the pack
// with the destination named.
//
// What a failed or cancelled pack leaves: nothing. The temporary file is removed (only
// while it is still the one the pack made), and no archive is put in place, so there is
// never a half archive under the chosen name. Undo has nothing to do: Pack only adds a new
// file, and pushes no undo entry (as a copy does not).

// packFormat is the kind of archive Pack makes.
type packFormat int

const (
	packZip packFormat = iota
	packTarGz
	packTarZst
	packTar
)

// packFormats are the formats in the order the dialog offers them.
var packFormats = []packFormat{packZip, packTarGz, packTarZst, packTar}

// ext is the extension of an archive of the format: ".zip".
func (f packFormat) ext() string { return [...]string{".zip", ".tar.gz", ".tar.zst", ".tar"}[f] }

// String names the format, as the dialog shows it: "tar.gz".
func (f packFormat) String() string { return strings.TrimPrefix(f.ext(), ".") }

// aliases are the extensions a name may end with for the format besides ext.
func (f packFormat) aliases() []string {
	switch f {
	case packTarGz:
		return []string{".tgz"}
	case packTarZst:
		return []string{".tzst"}
	}
	return nil
}

// packExts are the extensions of every format, longest first, which a change of format
// replaces.
var packExts = []string{".tar.zst", ".tar.gz", ".tzst", ".tgz", ".zip", ".tar"}

// withPackExt is name with the extension of f in place of the extension of another format
// it ends with, or added.
func withPackExt(name string, f packFormat) string {
	lower := strings.ToLower(name)
	for _, e := range packExts {
		if strings.HasSuffix(lower, e) && len(name) > len(e) {
			name = name[:len(name)-len(e)]
			break
		}
	}
	return name + f.ext()
}

// packName is the archive's name as typed, with the format's extension when it has none
// of the format's: "backup" is "backup.zip"; "backup.tgz" stays as it is for tar.gz.
func packName(typed string, f packFormat) string {
	lower := strings.ToLower(typed)
	for _, e := range append([]string{f.ext()}, f.aliases()...) {
		if strings.HasSuffix(lower, e) && len(typed) > len(e) {
			return typed
		}
	}
	return withPackExt(typed, f)
}

// defaultPackName is the name the dialog offers: the target's name for one target, else
// the name of the folder they are in, with the extension of f.
func defaultPackName(files []file, dir string, f packFormat) string {
	base := filepath.Base(dir)
	if len(files) == 1 {
		base = filepath.Base(files[0].Path)
	}
	if base == "/" || base == "." || base == "" {
		base = "archive"
	}
	return base + f.ext()
}

// errPackSpecial is an entry that is not a file, folder or symlink.
var errPackSpecial = errors.New("is a device, FIFO or socket, which an archive does not hold; skipped")

// errPackChanged is a file that changed while it was read: it fails the whole pack.
var errPackChanged = errors.New("changed while it was being packed; nothing was packed: pack again once it is still")

// checkPack returns an error unless files can be packed into an archive called name, by
// what is known without looking at the disk. The error does not name the action: callers
// put packTitle in front, the dialog shows it as it is.
func checkPack(files []file, name string) error {
	if len(files) == 0 {
		return errors.New("nothing to pack")
	}
	if err := checkFileName(name); err != nil {
		return fmt.Errorf("%s: %w", name, err)
	}
	seen := make(map[string]bool, len(files))
	for _, f := range files {
		if f.IsParent {
			return fmt.Errorf("%s is the parent entry, which is never a target", f.Name)
		}
		base := filepath.Base(f.Path)
		if seen[base] {
			return fmt.Errorf("more than one item is called %s, and they would be one entry of the archive; pack them one at a time", base)
		}
		seen[base] = true
	}
	return nil
}

// packRequest is what a pack job makes: an archive name of format in dest of dst, listed as
// destID, of files, the targets of the pane on dir of src, listed as dirID.
type packRequest struct {
	src    Source
	dir    string
	dirID  fileID
	files  []file
	dst    Source
	dest   string
	destID fileID
	name   string
	format packFormat
}

// path is where the archive goes.
func (r packRequest) path() string { return filepath.Join(r.dest, r.name) }

// packedMsg is the result of a pack job.
type packedMsg struct {
	dest   string
	destID fileID
	name   string
	made   bool // The archive is in place
	left   int  // Entries left out of it, each a line of err
	err    error
}

// apply reports what went wrong, says the archive is made, and reloads the panes on its
// folder with the cursor on it.
func (msg packedMsg) apply(m *model) tea.Cmd {
	cmds := []tea.Cmd{m.reportError(msg.err)}
	focus := ""
	if msg.made {
		focus = filepath.Join(msg.dest, msg.name)
		text := "Packed " + focus
		if msg.left > 0 {
			text += fmt.Sprintf(" (%d entries left out: see the log)", msg.left)
			if msg.left == 1 {
				text = "Packed " + focus + " (1 entry left out: see the log)"
			}
		}
		cmds = append(cmds, m.notify(text))
	}
	for _, p := range m.panesShowing(localFS{}, msg.dest, msg.destID) {
		cmds = append(cmds, p.refreshCmd(focus))
	}
	return tea.Batch(cmds...)
}

// packJob is the job that makes the archive of req.
func packJob(req packRequest) jobSpec {
	paths := []string{req.path()}
	for _, f := range req.files {
		paths = append(paths, f.Path)
	}
	base := packedMsg{dest: req.dest, destID: req.destID, name: req.name}
	return jobSpec{
		kind:  jobPack,
		title: fmt.Sprintf("Pack %s into %s", countItems(req.files), req.path()),
		dest:  req.dest,
		paths: paths,
		work: func(ctx context.Context, prog progress) (result, error) {
			msg := base
			msg.made, msg.left, msg.err = packFiles(ctx, req, prog)
			return msg, msg.err
		},
		skipped: func(err error) result { msg := base; msg.err = err; return msg },
	}
}

// packFiles makes the archive of req: see the top of the file. It returns whether the
// archive is in place, how many entries were left out of it, and one error line for each,
// or the error that stopped it.
func packFiles(ctx context.Context, req packRequest, prog progress) (made bool, left int, err error) {
	if err := localFiles(packTitle, req.src); err != nil {
		return false, 0, err
	}
	if err := localOnly(packInto, req.dst); err != nil {
		return false, 0, err
	}
	if err := checkPack(req.files, req.name); err != nil {
		return false, 0, fmt.Errorf("%s: %w", packTitle, err)
	}
	dst, dstSt, err := openTop(req.dest)
	if err != nil {
		return false, 0, fmt.Errorf("%s: %w", packTitle, err)
	}
	defer dst.close()
	if !req.destID.known() || !req.destID.same(statxID(dstSt)) {
		return false, 0, fmt.Errorf("%s: %s %w; nothing was packed", packTitle, req.dest, errDestReplaced)
	}
	if err := packNameFree(dst, req.name); err != nil {
		return false, 0, err
	}
	items, closeItems, err := openPackItems(req)
	defer closeItems()
	if err != nil {
		return false, 0, err
	}

	var total treeCount
	for _, it := range items {
		n := treeSizeAt(ctx, it.dir, it.name)
		total.bytes += n.bytes
		total.files += n.files
	}
	if ctx.Err() != nil {
		return false, 0, packCancelled()
	}
	if req.format == packTar {
		if err := checkPackSpace(dst, total.bytes+packTarOverhead*(total.files+1)); err != nil {
			return false, 0, err
		}
	}
	prog.start(total.bytes, total.files)

	tmp, tmpName, tmpKey, err := createTempNamed(dst, ".twin-pack-")
	if err != nil {
		return false, 0, fmt.Errorf("%s: %w", packTitle, err)
	}
	p := &packer{ctx: ctx, prog: prog, tmp: tmpKey, links: map[fileKey]string{}}
	placed := false
	defer func() {
		if !placed {
			tmp.Close() // Closed already on the way to placing it: an error then is harmless
			if rmErr := removeOwnTemp(dst, tmpName, tmpKey); rmErr != nil {
				err = errors.Join(err, fmt.Errorf("%s: removing the temporary file: %w", packTitle, rmErr))
			}
		}
	}()
	out := bufio.NewWriterSize(tmp, copyChunk)
	if p.w, err = newArchiveWriter(req.format, out); err != nil {
		return false, 0, fmt.Errorf("%s: %w", packTitle, err)
	}
	for _, it := range items {
		if err := p.entry(it.dir, it.name, it.name, 1, nil); err != nil {
			p.w.abort()
			return false, 0, packFailed(err, req.dest)
		}
	}
	if p.wrote == 0 { // Every target left out: an empty archive would only mislead
		p.w.abort()
		errs := append(capLines(p.errs, importMaxErrLines), fmt.Errorf("%s: nothing could be packed; no archive was made", packTitle))
		return false, len(p.errs), errors.Join(errs...)
	}
	if err := p.w.close(); err != nil {
		return false, 0, packFailed(err, req.dest)
	}
	if err := out.Flush(); err != nil {
		return false, 0, packFailed(err, req.dest)
	}
	if err := syncFile(tmp); err != nil {
		return false, 0, packFailed(err, req.dest)
	}
	if err := tmp.Chmod(0o666 &^ processUmask); err != nil {
		return false, 0, packFailed(err, req.dest)
	}
	if err := tmp.Close(); err != nil { // Delayed write errors surface here
		return false, 0, packFailed(err, req.dest)
	}
	if ctx.Err() != nil {
		return false, 0, packCancelled()
	}
	if _, _, err := placeOwn(dst, tmpName, tmpKey, req.name, target{}); err != nil {
		if errors.Is(err, errAppeared) {
			err = fmt.Errorf("%s: %s %w in %s; nothing was replaced", packTitle, req.name, errNameTaken, req.dest)
		} else {
			err = fmt.Errorf("%s: %s: %w", packTitle, req.path(), err)
		}
		return false, 0, err
	}
	placed = true
	errs := capLines(p.errs, importMaxErrLines)
	if err := dst.f.Sync(); err != nil {
		errs = append(errs, fmt.Errorf("%s: %s is in place, but its folder could not be flushed to disk: %w", packTitle, req.path(), err))
	}
	return true, len(p.errs), errors.Join(errs...)
}

// packTitle names Pack in its errors.
const packTitle = "Pack"

// packInto names Pack in the refusal of a destination that is not local.
const packInto = "Pack into the other pane's folder"

// packTarOverhead is about what a tar adds per entry: a header and the padding of its data.
const packTarOverhead = 1024

// packNameFree returns an error if name is taken in the folder d.
func packNameFree(d *dirHandle, name string) error {
	_, err := statxAt(d.fd(), name)
	switch {
	case err == nil:
		return fmt.Errorf("%s: %s %w in %s; choose another name", packTitle, name, errNameTaken, d.path())
	case errors.Is(err, unix.ENOENT):
		return nil
	}
	return fmt.Errorf("%s: %s: %w", packTitle, d.join(name), err)
}

// packItem is a target opened for packing: the entry name of the open folder dir.
type packItem struct {
	dir  *dirHandle
	name string
}

// openPackItems opens the folder of each target of req, only if it is the one listed (a
// search result's: the one it was found in), and checks that the target is still the entry
// listed. The function returned closes the folders.
func openPackItems(req packRequest) ([]packItem, func(), error) {
	folders := map[string]*dirHandle{}
	closeAll := func() {
		for _, d := range folders {
			d.close()
		}
	}
	items := make([]packItem, 0, len(req.files))
	for _, f := range req.files {
		dir, name := filepath.Dir(f.Path), filepath.Base(f.Path)
		d, ok := folders[dir]
		if !ok {
			var err error
			if d, err = openPackFolder(req, f); err != nil {
				return nil, closeAll, err
			}
			folders[dir] = d
		}
		if f.ID.known() && !stillUnchanged(f.ID, idAt(d.fd(), name)) {
			return nil, closeAll, fmt.Errorf("%s: %w; nothing was packed", packTitle, changedSinceListed(f.shownName()))
		}
		items = append(items, packItem{dir: d, name: name})
	}
	return items, closeAll, nil
}

// openPackFolder opens the folder of f, a target of req: the pane's folder only if it is
// still req.dirID, a search result's only if it is the folder it was found in.
func openPackFolder(req packRequest, f file) (*dirHandle, error) {
	if s, ok := req.src.(*searchSource); ok {
		file, err := s.openFolder(f.Path)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", packTitle, err)
		}
		d, _, err := handleOf(file, nil, filepath.Dir(f.Path), nil)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", packTitle, err)
		}
		return d, nil
	}
	if filepath.Dir(f.Path) != req.dir {
		return nil, fmt.Errorf("%s: %s is not in %s", packTitle, f.Path, req.dir)
	}
	d, err := listedDir(req.dir, req.dirID)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", packTitle, err)
	}
	return d, nil
}

// checkPackSpace returns an error if need bytes do not fit in the free space of the
// filesystem of the open folder dst. A filesystem that reports no size is not checked.
func checkPackSpace(dst *dirHandle, need int64) error {
	var sf unix.Statfs_t
	if err := fstatfs(dst.fd(), &sf); err != nil {
		return fmt.Errorf("%s: checking the free space in %s: %w", packTitle, dst.path(), err)
	}
	if free := freeBytes(&sf); free >= 0 && need > free {
		return fmt.Errorf("%s: %s does not have room for the archive: it needs about %s, and %s is free; nothing was packed", packTitle,
			dst.path(), byteCount(need), byteCount(free))
	}
	return nil
}

// packCancelled is the error of a cancelled pack.
func packCancelled() error {
	return cancelLine("Pack cancelled: nothing was packed")
}

// packFailed is the error of a pack that stopped on err, writing into dest.
func packFailed(err error, dest string) error {
	switch {
	case isCancel(err):
		return packCancelled()
	case errors.Is(err, unix.ENOSPC), errors.Is(err, unix.EDQUOT):
		return fmt.Errorf("%s: %s is full (%w); nothing was packed", packTitle, dest, err)
	case errors.Is(err, errPackChanged):
		return fmt.Errorf("%s: %w", packTitle, err)
	}
	return fmt.Errorf("%s: %w; nothing was packed", packTitle, err)
}

// packer walks the targets into an archive.
type packer struct {
	ctx   context.Context
	prog  progress
	w     archiveWriter
	tmp   fileKey            // The archive being written, which is never packed
	links map[fileKey]string // A file with other names: the name it was packed under
	errs  []error            // The entries left out
	wrote int                // The entries written into the archive
}

// skip records that the entry rel was left out because of err.
func (p *packer) skip(rel string, err error) {
	if errors.Is(err, errMountPoint) || errors.Is(err, errPackSpecial) || errors.Is(err, errPackLonger) || errors.Is(err, errPackShorter) {
		p.errs = append(p.errs, fmt.Errorf("%s %w", rel, err))
		return
	}
	p.errs = append(p.errs, fmt.Errorf("%s: not packed: %w", rel, sourceErr(err)))
}

// entry packs the entry name of the folder d as rel; mount is the mount of the target it is
// in, nil for a target. It returns the error that stops the pack (a write error, a file
// that changed, a cancel); an entry it cannot read is skipped and recorded.
func (p *packer) entry(d *dirHandle, name, rel string, depth int, mount *mountKey) error {
	if err := p.prog.wait(p.ctx); err != nil { // Blocks while the job is paused
		return err
	}
	st, err := statIn(d, name)
	if err != nil {
		p.skip(rel, err)
		return nil
	}
	if statxKey(st) == p.tmp {
		return nil // The archive itself
	}
	mode := statxMode(st.Mode)
	switch {
	case mode&fs.ModeSymlink != 0:
		target, err := readlinkIn(d, name)
		if err != nil {
			p.skip(rel, err)
			return nil
		}
		p.prog.current(rel)
		if err := p.w.symlink(rel, target, st); err != nil {
			return err
		}
		p.wrote++
		p.prog.addFiles(1)
		return nil
	case mode.IsDir():
		return p.dir(d, name, rel, st, depth, mount)
	case mode.IsRegular():
		return p.file(d, name, rel, st)
	}
	p.skip(rel, errPackSpecial)
	return nil
}

// dir packs the folder name of d, which is st, and everything in it.
func (p *packer) dir(d *dirHandle, name, rel string, st *unix.Statx_t, depth int, mount *mountKey) error {
	if mount != nil {
		if err := onMountAt(d.fd(), name, *mount); err != nil {
			p.skip(rel, err)
			return nil
		}
	}
	dir, dirSt, err := d.openChild(name, st)
	if err != nil {
		p.skip(rel, err)
		return nil
	}
	defer dir.close()
	if mount == nil {
		m, err := mountOf(dir.fd(), "")
		if err != nil {
			p.skip(rel, err)
			return nil
		}
		mount = &m
	}
	names, err := dir.readNames()
	if err != nil {
		p.skip(rel, err)
		return nil
	}
	if err := p.w.dir(rel, dirSt); err != nil {
		return err
	}
	p.wrote++
	back := descend(depth, d) // Deep in the tree, the folder above is closed meanwhile
	for _, n := range names {
		if dir.err != nil { // Not reopened after an entry
			p.skip(rel, fmt.Errorf("the rest of it: %w", dir.err))
			break
		}
		if err := p.entry(dir, n, path.Join(rel, n), depth+1, mount); err != nil {
			_ = back() // Stopping: the folders above are not read again
			return err
		}
	}
	_ = back() // A folder above not opened again: its own loop reports the rest of it (dir.err)
	return nil
}

// file packs the regular file name of d, which is st: all of it, as it was when it was
// opened, or errPackChanged.
func (p *packer) file(d *dirHandle, name, rel string, st *unix.Statx_t) error {
	p.prog.current(rel)
	in, inSt, err := d.openFile(name, st)
	if err != nil {
		p.skip(rel, err)
		return nil
	}
	defer in.Close()
	if !statxMode(inSt.Mode).IsRegular() {
		p.skip(rel, errPackSpecial)
		return nil
	}
	size := int64(inSt.Size)
	if err := sizeHolds(in, size); err != nil {
		p.skip(rel, err)
		return nil
	}
	key := statxKey(inSt)
	if first, ok := p.links[key]; ok {
		if done, err := p.w.hardlink(rel, first, inSt); err != nil || done {
			if done {
				p.wrote++
				p.prog.addBytes(int64(inSt.Size)) // Counted in the totals
				p.prog.addFiles(1)
			}
			return err
		}
	}
	w, err := p.w.file(rel, inSt)
	if err != nil {
		return err
	}
	for done := int64(0); done < size; {
		if err := p.prog.wait(p.ctx); err != nil {
			return err
		}
		n, err := io.CopyN(w, in, min(copyChunk, size-done))
		done += n
		p.prog.addBytes(n)
		if errors.Is(err, io.EOF) {
			return fmt.Errorf("%s %w", rel, errPackChanged) // Shorter than when it was opened
		} else if err != nil {
			return fmt.Errorf("%s: %w", rel, err)
		}
	}
	var extra [1]byte
	if n, _ := in.Read(extra[:]); n > 0 { // Longer than its size, though it was not before
		return fmt.Errorf("%s %w", rel, errPackChanged)
	}
	after, err := fstatx(in)
	if err != nil {
		return fmt.Errorf("%s: %w", rel, err)
	}
	if int64(after.Size) != size || !statxMtime(after).Equal(statxMtime(inSt)) {
		return fmt.Errorf("%s %w", rel, errPackChanged)
	}
	if inSt.Nlink > 1 {
		p.links[key] = rel
	}
	p.wrote++
	p.prog.addFiles(1)
	return nil
}

// Files whose size does not say what they hold: the archive's header gives the size
// before the data, so they are left out rather than cut.
var (
	errPackLonger  = errors.New("is longer than its size says (a /proc or /sys file?); left out")
	errPackShorter = errors.New("is shorter than its size says (a /proc or /sys file?); left out")
)

// sizeHolds reads the open file in at its last byte and just past it, before anything of it
// is written: errPackLonger if there is more than size bytes, errPackShorter if there are
// fewer. procfs files list a size of 0, sysfs files 4096, whatever they hold.
func sizeHolds(in *os.File, size int64) error {
	var b [1]byte
	if size > 0 {
		if n, err := in.ReadAt(b[:], size-1); n == 0 {
			if err == nil || errors.Is(err, io.EOF) {
				return errPackShorter
			}
			return err
		}
	}
	if n, err := in.ReadAt(b[:], size); n > 0 {
		return errPackLonger
	} else if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// archiveWriter writes the entries of an archive. Names are relative and "/"-separated; a
// folder's name has no trailing "/" (the writer adds what its format needs). Every error it
// returns stops the pack.
type archiveWriter interface {
	dir(name string, st *unix.Statx_t) error
	symlink(name, target string, st *unix.Statx_t) error
	// file starts the regular file name, of st.Size bytes, which the caller then writes.
	file(name string, st *unix.Statx_t) (io.Writer, error)
	// hardlink stores name as a further name of the file packed as first, if the format
	// can; done is false if it cannot, and then the caller packs the file again.
	hardlink(name, first string, st *unix.Statx_t) (done bool, err error)
	// close ends the archive; abort lets go of what it holds after a failure.
	close() error
	abort()
}

// newArchiveWriter makes the writer of an archive of format f into out.
func newArchiveWriter(f packFormat, out io.Writer) (archiveWriter, error) {
	switch f {
	case packZip:
		zw := zip.NewWriter(out)
		zw.RegisterCompressor(zip.Deflate, func(w io.Writer) (io.WriteCloser, error) {
			return flate.NewWriter(w, flate.DefaultCompression)
		})
		return &packZipWriter{zw: zw}, nil
	case packTarGz:
		gz := gzip.NewWriter(out)
		return &packTarWriter{tw: tar.NewWriter(gz), comp: gz}, nil
	case packTarZst:
		zw, err := zstd.NewWriter(out)
		if err != nil {
			return nil, err
		}
		return &packTarWriter{tw: tar.NewWriter(zw), comp: zw}, nil
	}
	return &packTarWriter{tw: tar.NewWriter(out)}, nil
}

// packTarWriter is a tar, compressed through comp when it is not nil.
type packTarWriter struct {
	tw   *tar.Writer
	comp io.WriteCloser
}

// header is the tar header of name, which is st, of type flag.
func (a *packTarWriter) header(name string, st *unix.Statx_t, flag byte) *tar.Header {
	h := &tar.Header{
		Typeflag: flag,
		Name:     name,
		Mode:     int64(st.Mode & 0o7777),
		Uid:      int(st.Uid),
		Gid:      int(st.Gid),
		ModTime:  statxMtime(st).Truncate(time.Second),
	}
	if flag == tar.TypeDir {
		h.Name += "/"
	}
	return h
}

// write writes h, in GNU format when a name is not UTF-8: a PAX header, which a long or
// non-ASCII name needs otherwise, holds UTF-8 only, and GNU tar keeps the bytes as they are.
func (a *packTarWriter) write(h *tar.Header) error {
	if !utf8.ValidString(h.Name) || !utf8.ValidString(h.Linkname) {
		h.Format = tar.FormatGNU
	}
	return a.tw.WriteHeader(h)
}

func (a *packTarWriter) dir(name string, st *unix.Statx_t) error {
	return a.write(a.header(name, st, tar.TypeDir))
}

func (a *packTarWriter) symlink(name, target string, st *unix.Statx_t) error {
	h := a.header(name, st, tar.TypeSymlink)
	h.Mode, h.Linkname = 0o777, target
	return a.write(h)
}

func (a *packTarWriter) file(name string, st *unix.Statx_t) (io.Writer, error) {
	h := a.header(name, st, tar.TypeReg)
	h.Size = int64(st.Size)
	return a.tw, a.write(h)
}

func (a *packTarWriter) hardlink(name, first string, st *unix.Statx_t) (bool, error) {
	h := a.header(name, st, tar.TypeLink)
	h.Linkname = first
	return true, a.write(h)
}

func (a *packTarWriter) close() error {
	err := a.tw.Close()
	if a.comp != nil {
		err = errors.Join(err, a.comp.Close())
	}
	return err
}

func (a *packTarWriter) abort() {
	if a.comp != nil {
		_ = a.comp.Close() // Ends the encoder's goroutines; the archive is thrown away
	}
}

// packZipWriter is a zip.
type packZipWriter struct{ zw *zip.Writer }

// header is the zip header of name, which is st, with mode.
func (a *packZipWriter) header(name string, st *unix.Statx_t, mode fs.FileMode, method uint16) *zip.FileHeader {
	h := &zip.FileHeader{Name: name, Method: method, Modified: statxMtime(st), NonUTF8: !utf8.ValidString(name)}
	h.SetMode(mode)
	return h
}

func (a *packZipWriter) dir(name string, st *unix.Statx_t) error {
	_, err := a.zw.CreateHeader(a.header(name+"/", st, statxMode(st.Mode), zip.Store))
	return err
}

func (a *packZipWriter) symlink(name, target string, st *unix.Statx_t) error {
	w, err := a.zw.CreateHeader(a.header(name, st, fs.ModeSymlink|0o777, zip.Store))
	if err != nil {
		return err
	}
	_, err = io.WriteString(w, target)
	return err
}

func (a *packZipWriter) file(name string, st *unix.Statx_t) (io.Writer, error) {
	return a.zw.CreateHeader(a.header(name, st, statxMode(st.Mode), zip.Deflate))
}

func (a *packZipWriter) hardlink(string, string, *unix.Statx_t) (bool, error) { return false, nil }

func (a *packZipWriter) close() error { return a.zw.Close() }

func (a *packZipWriter) abort() {}

// packTargets is the Pack action: it opens the dialog for the targets of the active pane,
// to pack into the other pane's folder.
func (m *model) packTargets() tea.Cmd {
	p, dst := m.activePane(), m.inactivePane()
	if err := localFiles(packTitle, p.source); err != nil {
		return m.reportError(err)
	}
	if err := localOnly(packInto, dst.source); err != nil {
		return m.reportError(err)
	}
	if err := p.checkSelection("Pack"); err != nil {
		return m.reportError(err)
	}
	files := p.targets()
	if err := checkPack(files, "archive"); err != nil { // The name is the dialog's to check
		return m.reportError(fmt.Errorf("%s: %w", packTitle, err))
	}
	m.openModal(newPackModal(p, dst, files).resized(m))
	return nil
}
