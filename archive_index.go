package main

import (
	"archive/tar"
	"compress/bzip2"
	"compress/flate"
	"context"
	"errors"
	"fmt"
	"hash"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/therootcompany/xz"
)

// The index of an archive a pane browses (archive_source.go): its whole tree, read once,
// in memory. Rules:
//
//   - Formats: zip (by its central directory), tar, and tar compressed with gzip, bzip2,
//     xz or zstd (archive_read.go); 7-Zip through its program (archive_7z.go), which lists it
//     into this same index. Single compressed files are not indexed.
//   - Names are the archive's bytes, UTF-8 or not, drawn only through safeText. A name is
//     split at "/" (and in a zip at "\" too, which Windows tools write) into parts; empty
//     and "." parts are dropped, a leading "/" makes no difference (the name is read from
//     the archive's top, and counted), and an entry with a ".." part or a NUL byte is left
//     out (counted). So no path of the index ever leads outside it, and none is
//     ambiguous: a part never holds "/" or NUL and is never "", "." or "..".
//   - Duplicates: the last entry of a name wins, as tar extracts them (counted); a folder
//     wins over a file of the same name wherever they come (counted), and a folder named
//     twice keeps its entries and takes the last one's mode and time. A folder that is only
//     implied by a path (a zip often lists "a/b" without "a/") is made, with mode 0755 and
//     no time.
//   - What is kept of an entry: its mode as stored (setuid included: the listing shows it,
//     and the import engine masks it), its size, its time, a symlink's target as stored
//     (read from the member's data in a zip, at most archiveLinkMax bytes), and where its
//     data is. A tar hard link is listed as a file with the data and size of the entry it
//     links to, as that entry was when the link came (tar's meaning); a link to a name the
//     archive does not have (or not as a regular file) is left out (counted). Devices,
//     FIFOs and sockets are listed as such (never opened); entries of a type Twin does not
//     know are left out (counted). A sparse tar member is listed and refused when opened.
//   - Bounds: at most archiveIndexMax entries (implied folders count) and about
//     archiveIndexMemMax bytes of memory; past either, the index stops there and says so.
//     A compressed tar is unpacked once, whole, to index it: this runs as a job (see
//     archiveIndexJob), which can be paused and cancelled, and checks ctx before every
//     entry. A decoder's panic is caught (guardArchive) and ends the index with a note,
//     keeping what was read; so does damage. With nothing read, it is an error.
//   - What it says: the notes (listNote) name every count above, so the top of the archive
//     tells the user what was left out.

// The bounds of an index; tests lower them.
var (
	archiveIndexMax          = 1_000_000
	archiveIndexMemMax int64 = 512 << 20
)

// archiveLinkMax is the most bytes of a zip symlink's target read: PATH_MAX.
const archiveLinkMax = 4096

// archiveNodeCost is what a node takes in memory besides its name and link, roughly: the
// struct, its place in its folder's map.
const archiveNodeCost = 200

var (
	errIndexFull       = errors.New("full")
	errNotIndexed      = errors.New("not an archive Twin browses (a zip, a tar or, with 7-Zip installed, a 7z)")
	errMemberEncrypted = errors.New("is encrypted; Twin cannot read it")
	errMemberSparse    = errors.New("is a sparse file; Twin cannot read those inside an archive")
	errMemberDamaged   = errors.New("is damaged in the archive: its checksum does not match")
	errMemberLonger    = errors.New("unpacks to more than the archive says")
	errMemberShorter   = errors.New("unpacks to less than the archive says")
)

// memberAt is where the data of an entry is in its archive.
type memberAt struct {
	off    int64 // A zip's: of its local header, in the file; a tar's: of its data, in the unpacked stream
	zip    zipMember
	sparse bool            // A sparse tar member: its data is not one run
	sz     *sevenZipMember // A 7z member: how 7-Zip is asked for it (archive_7z.go)
}

// archiveNode is an entry of the index.
type archiveNode struct {
	name     string
	parent   *archiveNode
	children map[string]*archiveNode // A folder's entries; nil for anything else
	mode     fs.FileMode
	size     int64 // Unpacked; 0 for anything but a regular file
	mtime    time.Time
	link     string // A symlink's target, as stored
	at       memberAt
}

// isDir reports whether n is a folder.
func (n *archiveNode) isDir() bool { return n.children != nil }

// archiveIndex is the tree of an archive.
type archiveIndex struct {
	format archiveFormat
	comp   compression
	size   int64 // The archive file's
	root   *archiveNode
	nodes  int
	mem    int64

	// What was left out or changed, for the notes.
	dotdot, absolute, nul, dups, clashes, hardMissing, unknown int
	garbled, noLink                                            int   // A 7z's: entries its listing garbled, links whose target was not read
	solid                                                      bool  // A solid 7z: a member read unpacks its block up to it
	stop                                                       error // Why it ended before the archive did
}

// newArchiveIndex is an empty index of an archive of size bytes.
func newArchiveIndex(format archiveFormat, comp compression, size int64) *archiveIndex {
	return &archiveIndex{format: format, comp: comp, size: size,
		root: &archiveNode{children: map[string]*archiveNode{}, mode: fs.ModeDir | 0o755}}
}

// lookup returns the node at p, a path of the index, or nil.
func (ix *archiveIndex) lookup(p string) *archiveNode {
	if !strings.HasPrefix(p, "/") {
		return nil
	}
	n := ix.root
	for part := range strings.SplitSeq(p[1:], "/") {
		if part == "" {
			continue // The top, "/"
		}
		if n.children == nil {
			return nil
		}
		if n = n.children[part]; n == nil {
			return nil
		}
	}
	return n
}

// split cleans the stored name raw into the parts of its path (see the rules), counting
// what it drops; ok is false for an entry left out, and for the top itself ("./").
func (ix *archiveIndex) split(raw string) (parts []string, ok bool) {
	if strings.IndexByte(raw, 0) >= 0 {
		ix.nul++
		return nil, false
	}
	if ix.format == zipArchive {
		raw = strings.ReplaceAll(raw, `\`, "/")
	}
	if strings.HasPrefix(raw, "/") {
		ix.absolute++
	}
	for part := range strings.SplitSeq(raw, "/") {
		switch part {
		case "", ".":
			continue
		case "..":
			ix.dotdot++
			return nil, false
		}
		// A copy: a part of a long name (a PAX header holds up to 1 MiB) would keep the whole
		// name in memory, which the charge does not count.
		parts = append(parts, strings.Clone(part))
	}
	return parts, len(parts) > 0
}

// cost is what n is counted for in memory.
func (n *archiveNode) cost() int64 {
	c := int64(archiveNodeCost + len(n.name) + len(n.link))
	if n.at.sz != nil {
		c += int64(sevenZipMemberCost + len(n.at.sz.path))
	}
	return c
}

// sevenZipMemberCost is what a sevenZipMember takes besides its name.
const sevenZipMemberCost = 48

// refund takes the node n, replaced, off what the index holds. A replaced folder holds no
// entries: only a file is ever replaced.
func (ix *archiveIndex) refund(n *archiveNode) {
	ix.nodes--
	ix.mem -= n.cost()
}

// charge counts a new node of n's name and link, and fails once the index is full.
func (ix *archiveIndex) charge(n *archiveNode) error {
	if ix.nodes >= archiveIndexMax {
		return fmt.Errorf("%w: it holds more than %d entries", errIndexFull, archiveIndexMax)
	}
	cost := n.cost()
	if ix.mem+cost > archiveIndexMemMax {
		return fmt.Errorf("%w: its names take more than %s of memory", errIndexFull, formatBytes(archiveIndexMemMax))
	}
	ix.nodes++
	ix.mem += cost
	return nil
}

// folder returns the folder name in dir, making it (implied) if there is none, or if a
// file has the name: a folder wins.
func (ix *archiveIndex) folder(dir *archiveNode, name string) (*archiveNode, error) {
	c := dir.children[name]
	if c != nil && c.isDir() {
		return c, nil
	}
	old := c
	if old != nil {
		ix.clashes++
		ix.refund(old)
	}
	c = &archiveNode{name: name, parent: dir, children: map[string]*archiveNode{}, mode: fs.ModeDir | 0o755}
	if err := ix.charge(c); err != nil {
		if old != nil {
			_ = ix.charge(old) // It stays: counted again, as it was
		}
		return nil, err
	}
	dir.children[name] = c
	return c, nil
}

// add puts the entry n, stored as raw, in the tree, as the rules say. Its name, parent and
// children are set here. It fails only when the index is full.
func (ix *archiveIndex) add(raw string, n *archiveNode) error {
	parts, ok := ix.split(raw)
	if !ok {
		return nil
	}
	dir := ix.root
	for _, part := range parts[:len(parts)-1] {
		var err error
		if dir, err = ix.folder(dir, part); err != nil {
			return err
		}
	}
	name := parts[len(parts)-1]
	old := dir.children[name]
	switch {
	case old == nil:
	case old.isDir() && n.mode.IsDir(): // Named again: its entries stay, its mode and time are the last
		old.mode, old.mtime = n.mode, n.mtime
		return nil
	case old.isDir(): // A folder wins
		ix.clashes++
		return nil
	case n.mode.IsDir():
		ix.clashes++
	default:
		ix.dups++
	}
	n.name, n.parent = name, dir
	if n.mode.IsDir() {
		n.children, n.size, n.link = map[string]*archiveNode{}, 0, ""
	}
	if old != nil {
		ix.refund(old)
	}
	if err := ix.charge(n); err != nil {
		if old != nil {
			_ = ix.charge(old) // It stays: counted again, as it was
		}
		return err
	}
	dir.children[name] = n
	return nil
}

// notes are what the index says besides its entries, one phrase each.
func (ix *archiveIndex) notes() []string {
	var out []string
	count := func(n int, what string) {
		if n > 0 {
			out = append(out, fmt.Sprintf("%s %s", nEntries(n), what))
		}
	}
	count(ix.dotdot, `with ".." in their path left out`)
	count(ix.nul, "with a NUL byte in their name left out")
	count(ix.absolute, "with an absolute path read from the archive's top")
	count(ix.dups, "named more than once: the last one is listed")
	count(ix.clashes, "of the same name as a folder: the folder is listed")
	count(ix.hardMissing, "left out as hard links to entries not in the archive")
	count(ix.unknown, "of a type Twin does not know left out")
	count(ix.garbled, "whose listing by 7-Zip Twin could not read left out")
	count(ix.noLink, "listed as symlinks whose target Twin did not read")
	switch {
	case errors.Is(ix.stop, errIndexFull):
		out = append(out, fmt.Sprintf("only the first %d entries are listed: %v", ix.nodes, ix.stop))
	case ix.stop != nil:
		if why, ok := overBound(ix.stop); ok {
			out = append(out, "not read further: "+why)
		} else {
			out = append(out, "listed up to where it is damaged: "+oneLine(ix.stop))
		}
	}
	return out
}

// note is the notes as one error, nil without any.
func (ix *archiveIndex) note() error {
	notes := ix.notes()
	if len(notes) == 0 {
		return nil
	}
	return listNote{errors.New("this archive: " + strings.Join(notes, "; "))}
}

// indexer builds an index, reporting to prog.
type indexer struct {
	ctx  context.Context
	prog progress
	ix   *archiveIndex
	ra   io.ReaderAt
}

// step is called before every entry: it stops once ctx is cancelled and waits while the
// job is paused.
func (in *indexer) step(name string) error {
	if err := in.prog.wait(in.ctx); err != nil {
		return err
	}
	in.prog.current(name)
	return nil
}

// progressAt is ra counting how far into the file it has read, for the progress: data a
// tar reader skips by seeking counts as read.
type progressAt struct {
	ctx      context.Context
	ra       io.ReaderAt
	prog     progress
	furthest int64
}

// ReadAt waits while the job is paused and fails once it is cancelled, so that a long
// member a tar reader unpacks to skip it pauses and stops too.
func (p *progressAt) ReadAt(b []byte, off int64) (int, error) {
	if err := p.prog.wait(p.ctx); err != nil {
		return 0, err
	}
	n, err := p.ra.ReadAt(b, off)
	if end := off + int64(n); end > p.furthest {
		p.prog.addBytes(end - p.furthest)
		p.furthest = end
	}
	return n, err
}

// buildArchiveIndex indexes the archive called name, the size bytes of ra (see the rules
// at the top). It returns an error for a file it does not index, for a cancel, and for an
// archive it could read nothing of.
func buildArchiveIndex(ctx context.Context, ra io.ReaderAt, size int64, name string, prog progress) (*archiveIndex, error) {
	head := make([]byte, min(size, 512))
	if _, err := ra.ReadAt(head, 0); err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	format, comp := sniffArchive(name, head)
	switch format {
	case zipArchive, tarArchive:
	case sevenZipArchive:
		f, ok := ra.(*os.File)
		if !ok || !has7zMagic(head) {
			return nil, errNotIndexed
		}
		return build7zIndex(ctx, f, size, prog)
	case compressedStream:
		format = tarArchive
	default:
		return nil, errNotIndexed
	}
	prog.start(size, 0)
	in := &indexer{ctx: ctx, prog: prog, ix: newArchiveIndex(format, comp, size), ra: &progressAt{ctx: ctx, ra: ra, prog: prog}}
	read := in.readTar
	if format == zipArchive {
		read = in.readZip
	}
	err := guardArchive(read, func(p error) { in.ix.stop = p })
	if cerr := ctx.Err(); cerr != nil {
		return nil, cerr
	}
	if isCancel(err) {
		return nil, err
	}
	if err != nil {
		in.ix.stop = err
	}
	if in.ix.stop != nil && in.ix.nodes == 0 && !errors.Is(in.ix.stop, errIndexFull) {
		return nil, fmt.Errorf("not an archive Twin can read: %v", oneLine(in.ix.stop))
	}
	return in.ix, nil
}

// readZip indexes a zip by its central directory.
func (in *indexer) readZip() error {
	return walkZip(in.ra, in.ix.size, func(int) {}, func(e archiveEntry) error {
		if err := in.step(e.name); err != nil {
			return err
		}
		n := &archiveNode{mode: oneType(e.mode), size: max(e.size, 0), mtime: e.mod, at: memberAt{zip: e.zip}}
		if !n.mode.IsRegular() {
			n.size = 0
		}
		if n.mode&fs.ModeSymlink != 0 {
			n.link = in.zipLink(e)
		}
		return in.ix.add(e.name, n)
	})
}

// zipLink reads the target of the zip symlink e, its data; "" when it cannot be read,
// which the import engine refuses (errImportNoLink).
func (in *indexer) zipLink(e archiveEntry) string {
	if e.size < 0 || e.size > archiveLinkMax {
		return ""
	}
	r, err := openZipMember(in.ra, in.ix.size, e.zip, e.size)
	if err != nil {
		return ""
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, archiveLinkMax+1))
	if err != nil || len(b) > archiveLinkMax || strings.IndexByte(string(b), 0) >= 0 {
		return ""
	}
	return string(b)
}

// streamPos counts how far a tar reader is into its stream: the offset of an entry's data
// once Next has read its header.
type streamPos struct {
	r   io.Reader
	pos int64
}

func (s *streamPos) Read(p []byte) (int, error) {
	n, err := s.r.Read(p)
	s.pos += int64(n)
	return n, err
}

// seekPos is streamPos with Seek, for a plain tar: the reader skips data by seeking.
type seekPos struct {
	streamPos
	s io.Seeker
}

func (s *seekPos) Seek(off int64, whence int) (int64, error) {
	at, err := s.s.Seek(off, whence)
	if err == nil {
		s.pos = at
	}
	return at, err
}

// readTar indexes a tar, compressed or not, reading its headers in order.
func (in *indexer) readTar() error {
	sec := io.NewSectionReader(in.ra, 0, in.ix.size)
	var src io.Reader
	var pos *streamPos
	if in.ix.comp == uncompressed {
		sp := &seekPos{streamPos: streamPos{r: sec}, s: sec}
		src, pos = sp, &sp.streamPos
	} else {
		stream, err := decompressor(in.ix.comp, sec)
		if err != nil {
			return err
		}
		defer stream.Close()
		pos = &streamPos{r: stream}
		src = pos
	}
	tr := tar.NewReader(src)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if err := in.step(h.Name); err != nil {
			return err
		}
		if err := in.tarEntry(h, pos.pos); err != nil {
			return err
		}
	}
}

// tarEntry adds the tar entry h, whose data starts at off in the stream.
func (in *indexer) tarEntry(h *tar.Header, off int64) error {
	n := &archiveNode{mode: tarPerm(h), mtime: h.ModTime, at: memberAt{off: off}}
	switch h.Typeflag { // The type is the header's type, whatever its mode's type bits say
	case tar.TypeXGlobalHeader:
		return nil
	case tar.TypeReg, tar.TypeRegA, tar.TypeCont, tar.TypeGNUSparse: //nolint:staticcheck // TypeRegA: old tars have it
		n.size = h.Size
		n.at.sparse = h.Typeflag == tar.TypeGNUSparse || sparsePAX(h)
	case tar.TypeDir:
		n.mode |= fs.ModeDir
	case tar.TypeChar:
		n.mode |= fs.ModeDevice | fs.ModeCharDevice
	case tar.TypeBlock:
		n.mode |= fs.ModeDevice
	case tar.TypeFifo:
		n.mode |= fs.ModeNamedPipe
	case tar.TypeSymlink:
		n.mode |= fs.ModeSymlink
		n.link = strings.Clone(h.Linkname) // Not the PAX header it may come from
	case tar.TypeLink:
		return in.hardLink(h, n)
	default:
		in.ix.unknown++
		return nil
	}
	return in.ix.add(h.Name, n)
}

// tarPerm is the permission bits of h's mode, with setuid, setgid and sticky: no type.
func tarPerm(h *tar.Header) fs.FileMode {
	m := fs.FileMode(h.Mode & 0o777)
	if h.Mode&0o4000 != 0 {
		m |= fs.ModeSetuid
	}
	if h.Mode&0o2000 != 0 {
		m |= fs.ModeSetgid
	}
	if h.Mode&0o1000 != 0 {
		m |= fs.ModeSticky
	}
	return m
}

// oneType is m with one type at most: a folder before a symlink, before a device, a FIFO
// or a socket. A zip's mode is anyone's bits.
func oneType(m fs.FileMode) fs.FileMode {
	bits := m & (fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky)
	for _, t := range []fs.FileMode{fs.ModeDir, fs.ModeSymlink, fs.ModeDevice | fs.ModeCharDevice, fs.ModeDevice, fs.ModeNamedPipe, fs.ModeSocket} {
		if m&t == t {
			return bits | t
		}
	}
	return bits
}

// sparsePAX reports whether the PAX records of h make it a sparse file.
func sparsePAX(h *tar.Header) bool {
	for k := range h.PAXRecords {
		if strings.HasPrefix(k, "GNU.sparse.") {
			return true
		}
	}
	return false
}

// hardLink adds the hard link h as a file with the data of the entry it links to, as that
// entry is now.
func (in *indexer) hardLink(h *tar.Header, n *archiveNode) error {
	parts, ok := (&archiveIndex{format: tarArchive}).split(h.Linkname) // Counts nothing in ix
	var target *archiveNode
	if ok {
		target = in.ix.lookup("/" + strings.Join(parts, "/"))
	}
	if target == nil || !target.mode.IsRegular() {
		in.ix.hardMissing++
		return nil
	}
	n.size, n.at = target.size, target.at
	return in.ix.add(h.Name, n)
}

// openZipMember opens the data of the zip member z, size bytes unpacked, in ra (the size
// bytes of the file are fileSize): stored, deflated, bzip2, zstd or xz, checked to unpack to
// exactly size bytes with the CRC-32 its directory gives. An encrypted member and an
// unknown method are refused.
func openZipMember(ra io.ReaderAt, fileSize int64, z zipMember, size int64) (io.ReadCloser, error) {
	if z.flags&1 != 0 || z.method == 99 {
		return nil, errMemberEncrypted
	}
	var h [30]byte
	if _, err := ra.ReadAt(h[:], z.offset); err != nil {
		return nil, fmt.Errorf("reading its header: %w", err)
	}
	if string(h[:4]) != "PK\x03\x04" {
		return nil, errors.New("its header is not where the zip directory says")
	}
	data := z.offset + 30 + int64(le16(h[26:])) + int64(le16(h[28:]))
	if z.csize < 0 || data+z.csize > fileSize {
		return nil, errors.New("its data runs past the end of the archive")
	}
	sec := io.NewSectionReader(ra, data, z.csize)
	var r io.Reader
	closer := func() error { return nil }
	switch z.method {
	case 0:
		r = sec
	case 8:
		fr := flate.NewReader(sec)
		r, closer = fr, fr.Close
	case 12:
		r = bzip2.NewReader(sec)
	case 93:
		d, err := zstd.NewReader(sec, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true), zstd.WithDecoderMaxWindow(zstdWindowMax))
		if err != nil {
			return nil, err
		}
		r, closer = d, func() error { d.Close(); return nil }
	case 95:
		x, err := xz.NewReader(sec, xzDictMax)
		if err != nil {
			return nil, err
		}
		r = x
	default:
		return nil, fmt.Errorf("is compressed with method %d, which Twin cannot unpack", z.method)
	}
	return &checkedMember{r: r, close: closer, size: size, crc: crc32.NewIEEE(), want: z.crc, check: true}, nil
}

// checkedMember reads a member's data and checks it unpacks to its size (and, with check,
// to its CRC-32): more is an error at once, less or another checksum at the end.
type checkedMember struct {
	r     io.Reader
	close func() error
	size  int64
	read  int64
	crc   hash.Hash32
	want  uint32
	check bool
}

func (c *checkedMember) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	if c.read > c.size {
		return 0, errMemberLonger
	}
	if c.check {
		c.crc.Write(p[:n]) // A hash.Hash never fails
	}
	if errors.Is(err, io.EOF) {
		switch {
		case c.read < c.size:
			return n, errMemberShorter
		case c.check && c.crc.Sum32() != c.want:
			return n, errMemberDamaged
		}
	} else if err != nil && c.read < c.size && errors.Is(err, io.ErrUnexpectedEOF) {
		return n, errMemberShorter
	}
	return n, err
}

func (c *checkedMember) Close() error { return c.close() }

// skipReader reads r after skipping the first skip bytes of it, at its first Read, a slice
// of skipChunk bytes at a time, stopping with ctx's error once ctx ends.
type skipReader struct {
	ctx  context.Context
	r    io.Reader
	skip int64
}

// skipChunk is how much skipReader skips between two looks at its context.
const skipChunk = 1 << 20

func (s *skipReader) Read(p []byte) (int, error) {
	for s.skip > 0 {
		if err := s.ctx.Err(); err != nil {
			return 0, err
		}
		n, err := io.CopyN(io.Discard, s.r, min(s.skip, skipChunk))
		s.skip -= n
		if errors.Is(err, io.EOF) {
			return 0, errMemberShorter
		}
		if err != nil {
			return 0, err
		}
	}
	return s.r.Read(p)
}

// openTarMember opens the data of the tar member at, size bytes, in the comp-compressed
// tar of fileSize bytes ra: by its place in a plain tar, else by unpacking the stream from
// its start to it, at the first read, which stops once ctx ends. The data is checked to be
// size bytes long.
func openTarMember(ctx context.Context, ra io.ReaderAt, fileSize int64, comp compression, at memberAt, size int64) (io.ReadCloser, error) {
	if at.sparse {
		return nil, errMemberSparse
	}
	if comp == uncompressed {
		if at.off < 0 || size < 0 || at.off > fileSize || size > fileSize-at.off {
			return nil, errMemberShorter
		}
		r := io.NewSectionReader(ra, at.off, size)
		return &checkedMember{r: r, close: func() error { return nil }, size: size}, nil
	}
	stream, err := decompressor(comp, io.NewSectionReader(ra, 0, fileSize))
	if err != nil {
		return nil, err
	}
	r := io.LimitReader(&skipReader{ctx: ctx, r: stream, skip: at.off}, size)
	return &checkedMember{r: r, close: stream.Close, size: size}, nil
}
