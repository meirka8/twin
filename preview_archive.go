package main

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/klauspost/compress/zstd"
	"github.com/therootcompany/xz"
)

// The listing of an archive (5.9), in quick view and F3: what it holds, read in-process,
// never unpacked to disk and never by another program.
//
// Rules:
//
//   - Formats: zip (and what is a zip inside: jar, docx, epub...), tar, tar compressed with
//     gzip, bzip2, xz or zstd, and one file compressed with one of those (its name and, when
//     cheap, its size: gzip's trailer on a local file, zstd's frame header). A 7-Zip archive
//     is named, not listed: the Go readers of 7z decompress its header in memory with no
//     bound and pull in a dozen modules. The format comes from the magic bytes of the head,
//     then from the extension (a zip with a stub in front, an old tar).
//   - Nothing an archive holds touches the filesystem: the names are only drawn, through
//     safeText, in the order stored. An entry whose name, or whose link's target, is
//     absolute or has a ".." part is counted and marked "(unsafe path)", never resolved; a
//     link's target is drawn and never followed.
//   - A zip is read by its central directory only, through ReaderAt on the open file of a
//     local or localBacked source; no entry is ever decompressed, so a zip bomb costs what
//     its directory costs. Another source's zip is read whole into memory only up to
//     archiveMemLimit. The directory is parsed here, record by record, so that a directory
//     of millions of entries keeps only the first archiveMaxEntries.
//   - A tar is a stream: it works on any source through Open. A compressed one is unpacked
//     on the way, within archiveReadBudget of unpacked bytes and archiveTimeBudget, then
//     shown as far as it got. A plain tar on a local file skips the entries' data by Seek.
//     The decoders are bounded: xz's dictionary to xzDictMax, zstd's window to
//     zstdWindowMax, one goroutine (zstd's concurrency 1), closed before the preview ends.
//   - At most archiveMaxEntries entries are kept, each name and link target cut to
//     archiveNameMax bytes; the others are counted, so the totals stay right ("… N more"
//     when the total is known). Rows are ls -l's columns; a narrow text area drops the time,
//     then the mode (archiveColumnsFor), and a row draws at most archiveDrawMax bytes of a
//     name and of a target and is cut to the width, so that the consumers never have to
//     wrap it: a document is made for its width (bySize). The rows stop at archiveDocMax
//     bytes of lines, the rest counted in "… N more": a listing of long names must not
//     take seconds to wrap in Update (the runner's capDoc is the general bound).
//   - A damaged archive shows what was read before the damage and a note; a decoder that
//     panics is recovered (guardArchive) into such a note, keeping what was read. An
//     archive over a decoder's memory bound is "not listed further", not damaged. Only a
//     file that is no archive at all is an error, which falls back to text or hex.
//   - Every read looks at req.ctx first, so a cancelled preview stops at the next read.
//     A tar is listed in a second stage, after a line saying it is being read. A stream
//     named as a tar (namedTar) is unpacked once, for its listing; another is probed first
//     (the start unpacked) to tell a tar from one file. A listing
//     cut by the time budget is cached like any other: the key changes with the file.

// archiveKind is the kind of an archive's listing.
const archiveKind previewKind = "archive"

// The bounds of a listing; tests lower them.
var (
	archiveMaxEntries       = 5000
	archiveReadBudget int64 = 256 << 20 // Unpacked bytes of a tar stream
	archiveTimeBudget       = 2 * time.Second
	archiveMemLimit   int64 = 8 << 20 // A zip of a source with no open file to read at
)

// The decoders' memory bounds: what xz -9 and zstd --ultra -22 need, no more.
const (
	xzDictMax     = 64 << 20
	zstdWindowMax = 128 << 20
)

func init() {
	registerPreviewer(archiveKind, archivePreviewer{})
	registerExts(archiveKind, ".zip", ".jar", ".tar", ".tgz", ".tbz", ".tbz2", ".txz", ".tzst",
		".gz", ".bz2", ".xz", ".zst", ".7z")
	registerMIMEs(archiveKind, "application/zip", "application/x-tar", "application/gzip",
		"application/x-bzip2", "application/x-xz", "application/zstd", "application/x-7z-compressed")
}

// archiveFormat is what sniffArchive found.
type archiveFormat int

const (
	notArchive archiveFormat = iota
	zipArchive
	tarArchive
	sevenZipArchive
	compressedStream // A tar or one file, compressed
)

// compression is how a stream is compressed.
type compression int

const (
	uncompressed compression = iota
	gzipped
	bzipped
	xzed
	zstded
)

// The names of the compressions, and of a tar compressed with each.
var (
	compressionNames = [...]string{"", "gzip", "bzip2", "xz", "zstd"}
	tarNames         = [...]string{"tar", "tar.gz", "tar.bz2", "tar.xz", "tar.zst"}
)

// errNotArchive is the error of a file of the archive kind that is no archive Twin reads.
var errNotArchive = errors.New("not an archive Twin can list")

// archivePreviewer makes archive listings.
type archivePreviewer struct{}

func (archivePreviewer) traits() previewTraits { return previewTraits{wholeFile: true, bySize: true} }

func (archivePreviewer) preview(req previewRequest) (previewStage, error) {
	format, comp := sniffArchive(req.file.Name, req.head)
	g := treeGlyphsFor(req.opts.ascii)
	switch format {
	case zipArchive:
		l := archiveListing{format: "zip", size: req.file.Size, declared: -1}
		if err := guardArchive(func() error { return readZip(req, &l) }, func(p error) { l.stop = p }); err != nil {
			return previewStage{}, err
		}
		return previewStage{doc: previewDoc{kind: archiveKind, lines: l.lines(req.styles, g, req.width)}}, nil
	case sevenZipArchive:
		lines := []string{"7z archive, " + formatBytes(req.file.Size), "Twin does not list the contents of 7-Zip archives"}
		return previewStage{doc: previewDoc{kind: archiveKind, lines: lines}}, nil
	case tarArchive:
		return tarStages(req, uncompressed, g), nil
	case compressedStream:
		if namedTar(req.file.Name) { // Unpacked once, not probed first
			return tarStages(req, comp, g), nil
		}
		in := innerFile{size: -1}
		if err := guardArchive(func() error { return probeStream(req, comp, &in) }, func(p error) { in.damage = p }); err != nil {
			return previewStage{}, err
		}
		if in.tar {
			return tarStages(req, comp, g), nil
		}
		return previewStage{doc: previewDoc{kind: archiveKind, lines: in.lines(req.file, comp)}}, nil
	}
	return previewStage{}, errNotArchive
}

// tarStages is a line saying the tar is being read, then its listing.
func tarStages(req previewRequest, comp compression, g treeGlyphs) previewStage {
	format := tarNames[comp]
	first := previewDoc{kind: archiveKind, lines: []string{format + " archive, " + formatBytes(req.file.Size), "Reading the listing" + g.ellipsis}}
	next := func(ctx context.Context) (previewStage, error) {
		req := req
		req.ctx = ctx
		l := archiveListing{format: format, size: req.file.Size, declared: -1}
		if err := guardArchive(func() error { return readTar(req, comp, &l) }, func(p error) { l.stop = p }); err != nil {
			return previewStage{}, err
		}
		return previewStage{doc: previewDoc{kind: archiveKind, lines: l.lines(req.styles, g, req.width)}}, nil
	}
	return previewStage{doc: first, next: next}
}

// guardArchive runs read, a reading of an archive, and hands a panic of a decoder to
// failed as an error, so that what was read before it stays, with a note. A cancelled read
// returns its error.
func guardArchive(read func() error, failed func(error)) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = nil
			failed(fmt.Errorf("its decoder failed: %v", r))
		}
	}()
	return read()
}

// namedTar reports whether name says a compressed tar: "x.tar.gz", "x.tgz".
func namedTar(name string) bool {
	n := strings.ToLower(name)
	for _, suffix := range []string{".tgz", ".tbz", ".tbz2", ".txz", ".tzst", ".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst"} {
		if strings.HasSuffix(n, suffix) {
			return true
		}
	}
	return false
}

// sniffArchive says what an archive named name, whose content starts with head, is: by its
// magic bytes, else by its extension.
func sniffArchive(name string, head []byte) (archiveFormat, compression) {
	has := func(magic string) bool { return bytes.HasPrefix(head, []byte(magic)) }
	switch {
	case has("PK\x03\x04"), has("PK\x05\x06"), has("PK\x07\x08"):
		return zipArchive, uncompressed
	case has("7z\xbc\xaf\x27\x1c"):
		return sevenZipArchive, uncompressed
	case has("\x1f\x8b"):
		return compressedStream, gzipped
	case has("BZh") && len(head) > 3 && head[3] >= '1' && head[3] <= '9':
		return compressedStream, bzipped
	case has("\xfd7zXZ\x00"):
		return compressedStream, xzed
	case has("\x28\xb5\x2f\xfd"):
		return compressedStream, zstded
	case isTarHeader(head):
		return tarArchive, uncompressed
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".zip", ".jar":
		return zipArchive, uncompressed // A zip may have something in front: a stub
	case ".tar":
		return tarArchive, uncompressed
	case ".7z":
		return sevenZipArchive, uncompressed
	}
	return notArchive, uncompressed
}

// isTarHeader reports whether b starts with a tar header: the ustar magic, or an old
// header whose checksum is right.
func isTarHeader(b []byte) bool {
	if len(b) < 512 {
		return false
	}
	b = b[:512]
	if string(b[257:262]) == "ustar" {
		return true
	}
	want, ok := parseOctal(b[148:156])
	if !ok {
		return false
	}
	var sum int64
	for i, c := range b {
		if i >= 148 && i < 156 {
			c = ' '
		}
		sum += int64(c)
	}
	return sum == want && sum != 8*' ' // A block of zeros is the end, not a header
}

// parseOctal reads an octal number padded with spaces and NULs.
func parseOctal(b []byte) (int64, bool) {
	s := strings.Trim(string(b), " \x00")
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 8, 64)
	return n, err == nil
}

// The budgets a listing stops at; see the rules at the top.
var (
	errReadBudget = errors.New("read budget spent")
	errTimeBudget = errors.New("time budget spent")
)

// archiveBudget is what a listing may still spend: unpacked bytes and time. hit is the
// budget that ran out, if one did.
type archiveBudget struct {
	ctx      context.Context
	deadline time.Time
	left     int64
	hit      error
}

func newArchiveBudget(ctx context.Context) *archiveBudget {
	return &archiveBudget{ctx: ctx, deadline: time.Now().Add(archiveTimeBudget), left: archiveReadBudget}
}

// check fails once the preview is cancelled or the time is up.
func (b *archiveBudget) check() error {
	if err := b.ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(b.deadline) {
		b.hit = errTimeBudget
		return b.hit
	}
	return nil
}

// end is how a read that failed with err ends the listing l: a cancel is returned, a spent
// budget or damage stops the listing there.
func (b *archiveBudget) end(l *archiveListing, err error) error {
	if cerr := b.ctx.Err(); cerr != nil {
		return cerr
	}
	if b.hit != nil {
		err = b.hit
	}
	l.stop = err
	return nil
}

// budgeted reads r within b; with count, what it reads is taken off b.left.
type budgeted struct {
	r     io.Reader
	b     *archiveBudget
	count bool
}

func (r budgeted) Read(p []byte) (int, error) {
	if err := r.b.check(); err != nil {
		return 0, err
	}
	if r.count {
		if r.b.left <= 0 {
			r.b.hit = errReadBudget
			return 0, r.b.hit
		}
		p = p[:min(int64(len(p)), r.b.left)]
	}
	n, err := r.r.Read(p)
	if r.count {
		r.b.left -= int64(n)
	}
	return n, err
}

// budgetedSeeker is budgeted with Seek, so that a tar reader skips data rather than read it.
type budgetedSeeker struct {
	budgeted
	s io.Seeker
}

func (r budgetedSeeker) Seek(off int64, whence int) (int64, error) {
	if err := r.b.check(); err != nil {
		return 0, err
	}
	return r.s.Seek(off, whence)
}

// budgetedAt is ra read within b's time.
type budgetedAt struct {
	ra io.ReaderAt
	b  *archiveBudget
}

func (r budgetedAt) ReadAt(p []byte, off int64) (int, error) {
	if err := r.b.check(); err != nil {
		return 0, err
	}
	return r.ra.ReadAt(p, off)
}

// osFileOf is the local file under rc, a file req.open opened, or nil.
func osFileOf(rc io.Reader) *os.File {
	if cf, ok := rc.(*checkedFile); ok {
		if of, ok := cf.rc.(*os.File); ok {
			return of
		}
	}
	return nil
}

// archiveEntry is one entry of an archive, as stored.
type archiveEntry struct {
	name      string
	mode      fs.FileMode
	size      int64     // Unpacked, as declared; -1 for a folder or unknown
	mod       time.Time // Zero when not stored
	wall      bool      // mod is a wall time with no zone (a zip's DOS time): drawn as it is
	link      string    // A link's target
	hard      bool      // link is a hard link's
	encrypted bool
	unsafe    bool // Its path or its link's target leads outside the archive; set by add
}

// archiveListing is what was read of an archive.
type archiveListing struct {
	format    string
	size      int64          // The archive file's
	entries   []archiveEntry // The first archiveMaxEntries
	seen      int            // Entries read, kept or not
	folders   int
	unpacked  int64
	declared  int // How many entries the archive says it has; -1 when it does not say
	encrypted int
	unsafe    int
	stop      error  // Why it ended before the archive did: a budget, or damage
	unlisted  string // Why it was not read at all
}

// archiveDocMax is the most bytes of lines a listing draws: rows past it are counted in
// "… N more". Tests lower it.
var archiveDocMax = 2 << 20

// archiveNameMax is the most bytes of a name or a link's target an entry keeps: a tar's
// PAX header can hold a name of a megabyte, and 5 000 of them would stay in memory.
const archiveNameMax = 4096

// clipName is s cut to archiveNameMax bytes, marked where it was cut.
func clipName(s string) string {
	if len(s) <= archiveNameMax {
		return s
	}
	return s[:archiveNameMax] + "…"
}

// add counts e and keeps it while there is room, its name and target cut to
// archiveNameMax.
func (l *archiveListing) add(e archiveEntry) {
	l.seen++
	if e.mode.IsDir() {
		l.folders++
	} else if e.size > 0 {
		l.unpacked = saturatingAdd(l.unpacked, e.size)
	}
	if e.encrypted {
		l.encrypted++
	}
	e.unsafe = unsafeArchivePath(e.name) || e.link != "" && unsafeArchivePath(e.link)
	if e.unsafe {
		l.unsafe++
	}
	if len(l.entries) < archiveMaxEntries {
		e.name, e.link = clipName(e.name), clipName(e.link)
		l.entries = append(l.entries, e)
	}
}

// unsafeArchivePath reports whether name would land outside a folder it was unpacked into:
// absolute, a drive letter, or a ".." part (with either slash).
func unsafeArchivePath(name string) bool {
	n := strings.ReplaceAll(name, `\`, "/")
	if strings.HasPrefix(n, "/") || len(n) >= 2 && n[1] == ':' && (n[0]|0x20 >= 'a' && n[0]|0x20 <= 'z') {
		return true
	}
	for part := range strings.SplitSeq(n, "/") {
		if part == ".." {
			return true
		}
	}
	return false
}

// lines draws the listing: what it is, the totals, the notes, then the entries.
func (l archiveListing) lines(st *styles, g treeGlyphs, width int) []string {
	note := func(s string) string {
		s = safeText(s)
		if st != nil {
			s = st.secondary.Render(s)
		}
		return s
	}
	out := []string{l.format + " archive, " + formatBytes(l.size)}
	if l.unlisted != "" {
		return append(out, note(l.unlisted))
	}
	complete := l.stop == nil && (l.declared < 0 || l.seen >= l.declared)
	if l.seen > 0 || l.stop == nil {
		contents := fmt.Sprintf("%s, %s, %s unpacked", plural(l.seen-l.folders, "file"), plural(l.folders, "folder"), formatBytes(l.unpacked))
		switch {
		case !complete:
			contents = "Read so far: " + contents
		case l.unpacked > 0 && l.size <= l.unpacked: // A tiny archive is mostly its headers
			contents += fmt.Sprintf(", packed to %d%%", int(float64(l.size)/float64(l.unpacked)*100+0.5))
		}
		out = append(out, contents)
	}
	switch {
	case errors.Is(l.stop, errReadBudget):
		out = append(out, note(fmt.Sprintf("Listing stopped after unpacking %s: the archive goes on", formatBytes(archiveReadBudget))))
	case errors.Is(l.stop, errTimeBudget):
		out = append(out, note(fmt.Sprintf("Listing stopped after %s: the archive goes on", archiveTimeBudget)))
	case l.stop != nil:
		if why, ok := overBound(l.stop); ok {
			out = append(out, note("Not listed further: "+why))
		} else {
			out = append(out, note("The archive is damaged: "+oneLine(l.stop)))
		}
	}
	if l.encrypted > 0 {
		out = append(out, note(nEntries(l.encrypted)+" encrypted: names and sizes only"))
	}
	if l.unsafe > 0 {
		out = append(out, note(nEntries(l.unsafe)+" with an unsafe path (absolute or ..)"))
	}
	if len(l.entries) == 0 {
		return out
	}
	out = append(out, "")
	cols := archiveColumnsFor(width)
	shown, drawn := 0, 0
	for _, line := range out {
		drawn += len(line) + 1
	}
	for _, e := range l.entries {
		row := e.row(st, cols, width)
		if drawn += len(row) + 1; drawn > archiveDocMax {
			break
		}
		out = append(out, row)
		shown++
	}
	total := -1
	switch {
	case l.declared >= 0:
		total = max(l.declared, l.seen)
	case complete || !errors.Is(l.stop, errReadBudget) && !errors.Is(l.stop, errTimeBudget):
		total = l.seen // Read to the end, or to the damage
	}
	switch more := total - shown; {
	case total >= 0 && more > 0:
		out = append(out, g.ellipsis+" "+strconv.Itoa(more)+" more")
	case total < 0 && l.seen > shown:
		out = append(out, g.ellipsis+" at least "+strconv.Itoa(l.seen-shown)+" more")
	case total < 0:
		out = append(out, g.ellipsis+" more")
	}
	return out
}

// archiveColumns are the columns a row has besides the size and the name.
type archiveColumns struct{ perms, time bool }

// archiveColumnsFor is the columns that leave a name room in width cells: the time goes
// first, then the mode. All of them when the width is not known.
func archiveColumnsFor(width int) archiveColumns {
	const name = 24 // Cells a name should have at least
	return archiveColumns{perms: width <= 0 || width >= 10+2+4+2+name, time: width <= 0 || width >= 10+2+4+2+16+2+name}
}

// archiveDrawMax is the most bytes of a name, and of a link's target, a row draws.
const archiveDrawMax = 256

// clipDraw is s cut to archiveDrawMax bytes at a character's start, marked where it was cut.
func clipDraw(s string) string {
	if len(s) <= archiveDrawMax {
		return s
	}
	i := archiveDrawMax
	for i > 0 && !utf8.RuneStart(s[i]) {
		i--
	}
	return s[:i] + "…"
}

// row draws an entry, as ls -l does: its mode, size, time and name; the columns cols has.
// With a width, the name gives way (in its middle) to the marks, and the row is cut to it.
func (e archiveEntry) row(st *styles, cols archiveColumns, width int) string {
	paint := func(s lipgloss.Style, text string) string {
		if st == nil || text == "" {
			return text
		}
		return s.Render(text)
	}
	perms := permissions(e.mode)
	size, scale := "-", 0
	if !e.mode.IsDir() && e.size >= 0 {
		size, scale = formatSize(e.size)
	}
	when := strings.Repeat(" ", 16)
	if !e.mod.IsZero() {
		t := e.mod
		if !e.wall {
			t = t.Local()
		}
		when = t.Format("2006-01-02 15:04")
	}
	name := safeText(clipDraw(e.name))
	switch {
	case e.hard:
		name += " link to " + safeText(clipDraw(e.link))
	case e.link != "":
		name += " -> " + safeText(clipDraw(e.link))
	}
	var marks []string
	if e.encrypted {
		marks = append(marks, "(encrypted)")
	}
	if e.unsafe {
		marks = append(marks, "(unsafe path)")
	}
	if width > 0 {
		room := width - 4 - 2
		if cols.perms {
			room -= 10 + 2
		}
		if cols.time {
			room -= 16 + 2
		}
		if m := 1 + ansi.StringWidth(strings.Join(marks, " ")); len(marks) > 0 && room-m >= 8 {
			room -= m
		} else {
			marks = nil // Too narrow for them: the notes above count them
		}
		if ansi.StringWidth(name) > room {
			name = truncateMiddle(name, max(room, 1))
		}
	}
	f := file{IsDir: e.mode.IsDir(), IsSymlink: e.mode&fs.ModeSymlink != 0, Mode: e.mode}
	var line strings.Builder
	if st == nil {
		if cols.perms {
			line.WriteString(perms + "  ")
		}
		line.WriteString(fmt.Sprintf("%4s", size) + "  ")
		if cols.time {
			line.WriteString(when + "  ")
		}
		line.WriteString(name)
	} else {
		if cols.perms {
			line.WriteString(paint(st.perms, perms) + "  ")
		}
		line.WriteString(strings.Repeat(" ", max(4-len(size), 0)))
		if size == "-" {
			line.WriteString(paint(st.dim, size))
		} else {
			line.WriteString(paint(st.sizes[scale], size))
		}
		line.WriteString("  ")
		if cols.time {
			line.WriteString(paint(st.dim, when) + "  ")
		}
		line.WriteString(paint(st.names[kindOf(f)], name))
	}
	if len(marks) > 0 {
		line.WriteString(" ")
		if st == nil {
			line.WriteString(strings.Join(marks, " "))
		} else {
			line.WriteString(paint(st.secondary, strings.Join(marks, " ")))
		}
	}
	out := strings.TrimRight(line.String(), " ")
	if width > 0 && ansi.StringWidth(out) > width {
		out = ansi.Truncate(out, width, "")
	}
	return out
}

// overBound words an error of a decoder's memory bounds: an archive that may well be
// sound, but needs more memory than a preview may take.
func overBound(err error) (string, bool) {
	switch {
	case errors.Is(err, xz.ErrMemlimit):
		return fmt.Sprintf("it needs a dictionary over %s to unpack", formatBytes(xzDictMax)), true
	case errors.Is(err, zstd.ErrWindowSizeExceeded), errors.Is(err, zstd.ErrDecoderSizeExceeded):
		return fmt.Sprintf("it needs a window over %s to unpack", formatBytes(zstdWindowMax)), true
	}
	return "", false
}

// readZip lists the zip req.file by its central directory (see the rules at the top).
func readZip(req previewRequest, l *archiveListing) error {
	rc, err := req.open()
	if err != nil {
		return err
	}
	defer rc.Close()
	b := newArchiveBudget(req.ctx)
	var ra io.ReaderAt
	if of := osFileOf(rc); of != nil {
		st, err := of.Stat()
		if err != nil {
			return err
		}
		ra, l.size = of, st.Size()
	} else {
		unlisted := fmt.Sprintf("A zip over %s is listed on local files only", formatBytes(archiveMemLimit))
		if req.file.Size > archiveMemLimit {
			l.unlisted = unlisted
			return nil
		}
		data, err := io.ReadAll(io.LimitReader(budgeted{r: rc, b: b}, archiveMemLimit+1))
		if err != nil {
			return b.end(l, err)
		}
		if int64(len(data)) > archiveMemLimit {
			l.unlisted = unlisted
			return nil
		}
		ra, l.size = bytes.NewReader(data), int64(len(data))
	}
	return listZip(budgetedAt{ra: ra, b: b}, l, b)
}

// The zip records read.
const (
	zipEOCDSig      = "PK\x05\x06"
	zip64LocatorSig = "PK\x06\x07"
	zip64EOCDSig    = "PK\x06\x06"
	zipEntrySig     = "PK\x01\x02"
	zipEOCDLen      = 22
	zip64EOCDLen    = 56
	zipEntryLen     = 46
)

// zipDirectory finds the central directory of the zip ra of size bytes: where it starts,
// how long it is and how many entries it says it has.
func zipDirectory(ra io.ReaderAt, size int64) (off, n int64, count uint64, err error) {
	tail := min(size, 0xffff+zipEOCDLen)
	buf := make([]byte, tail)
	if _, err := ra.ReadAt(buf, size-tail); err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, 0, err
	}
	at := -1
	for i := len(buf) - zipEOCDLen; i >= 0; i-- {
		if string(buf[i:i+4]) == zipEOCDSig && i+zipEOCDLen+int(le16(buf[i+20:])) <= len(buf) {
			at = i
			break
		}
	}
	if at < 0 {
		return 0, 0, 0, errors.New("no zip directory at its end")
	}
	e := buf[at:]
	count, n, off = uint64(le16(e[10:])), int64(le32(e[12:])), int64(le32(e[16:]))
	end := size - tail + int64(at) // Where the directory ends: at its end record
	if end >= 20 {
		loc := make([]byte, 20)
		if _, err := ra.ReadAt(loc, end-20); err == nil && string(loc[:4]) == zip64LocatorSig {
			// The record is where the locator says, counted from the start of the zip, or,
			// with a stub in front of the zip, right before the locator.
			r := make([]byte, zip64EOCDLen)
			at64 := int64(-1)
			for _, try := range []int64{int64(binary.LittleEndian.Uint64(loc[8:])), end - 20 - zip64EOCDLen} {
				if try < 0 || try > end-20-zip64EOCDLen {
					continue
				}
				if _, err := ra.ReadAt(r, try); err != nil {
					return 0, 0, 0, err
				}
				if string(r[:4]) == zip64EOCDSig {
					at64 = try
					break
				}
			}
			if at64 < 0 {
				return 0, 0, 0, errors.New("its zip64 directory record is missing")
			}
			count = binary.LittleEndian.Uint64(r[32:])
			n64, off64 := binary.LittleEndian.Uint64(r[40:]), binary.LittleEndian.Uint64(r[48:])
			if n64 > uint64(size) || off64 > uint64(size) {
				return 0, 0, 0, errors.New("its directory is out of the file")
			}
			n, off, end = int64(n64), int64(off64), at64
		}
	}
	if n > end {
		return 0, 0, 0, errors.New("its directory is out of the file")
	}
	if base := end - n - off; base > 0 { // Something in front of the zip (a stub): offsets count from its start
		off += base
	}
	if off < 0 || off+n > end {
		return 0, 0, 0, errors.New("its directory is out of the file")
	}
	return off, n, count, nil
}

func le16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

// listZip reads the zip directory of ra into l, one record at a time; a damaged or cut
// directory, or a spent budget, stops it there.
func listZip(ra io.ReaderAt, l *archiveListing, b *archiveBudget) error {
	off, n, count, err := zipDirectory(ra, l.size)
	if err != nil {
		return b.end(l, err)
	}
	if count <= uint64(n/zipEntryLen) { // Else it cannot hold them: listed to its end
		l.declared = int(count)
	}
	r := bufio.NewReaderSize(io.NewSectionReader(ra, off, n), 64<<10)
	var fixed [zipEntryLen]byte
	for i := uint64(0); i < count; i++ {
		if _, err := r.Peek(1); errors.Is(err, io.EOF) {
			return b.end(l, fmt.Errorf("it says it has %d entries, its directory holds %d", count, i))
		}
		if _, err := io.ReadFull(r, fixed[:]); err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				err = fmt.Errorf("its directory ends in entry %d", i+1)
			}
			return b.end(l, err)
		}
		if string(fixed[:4]) != zipEntrySig {
			return b.end(l, fmt.Errorf("entry %d of its directory is not one", i+1))
		}
		f := fixed[:]
		name := make([]byte, le16(f[28:]))
		extra := make([]byte, le16(f[30:]))
		_, err := io.ReadFull(r, name)
		if err == nil {
			_, err = io.ReadFull(r, extra)
		}
		if err == nil {
			_, err = r.Discard(int(le16(f[32:])))
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				err = fmt.Errorf("its directory ends in entry %d", i+1)
			}
			return b.end(l, err)
		}
		l.add(zipEntry(f, string(name), extra))
	}
	return nil
}

// zipEntry is the entry of a directory record: f, its fixed part, its name and its extra
// fields.
func zipEntry(f []byte, name string, extra []byte) archiveEntry {
	flags, method := le16(f[8:]), le16(f[10:])
	usize := int64(le32(f[24:]))
	e := archiveEntry{name: name, size: usize, encrypted: flags&1 != 0 || method == 99}
	e.mod, e.wall = dosTime(le16(f[14:]), le16(f[12:])), true
	for len(extra) >= 4 {
		id, sz := le16(extra), int(le16(extra[2:]))
		if sz > len(extra)-4 {
			break
		}
		data := extra[4 : 4+sz]
		switch id {
		case 0x0001: // Zip64: the sizes that did not fit, in this order
			if le32(f[24:]) == 0xffffffff && len(data) >= 8 {
				e.size = int64(min(binary.LittleEndian.Uint64(data), 1<<62))
			}
		case 0x5455: // Extended timestamp: the modification time, UTC
			if len(data) >= 5 && data[0]&1 != 0 {
				e.mod, e.wall = time.Unix(int64(le32(data[1:])), 0), false
			}
		}
		extra = extra[4+sz:]
	}
	attr := le32(f[38:])
	switch le16(f[4:]) >> 8 { // The system that made it
	case 3, 19: // Unix, macOS
		e.mode = modeOfUnix(attr >> 16)
	case 0, 11, 14: // MS-DOS, NTFS, VFAT
		e.mode = 0o644
		if attr&0x10 != 0 {
			e.mode = fs.ModeDir | 0o755
		}
		if attr&1 != 0 {
			e.mode &^= 0o222
		}
	}
	if strings.HasSuffix(name, "/") || strings.HasSuffix(name, `\`) {
		e.mode |= fs.ModeDir
	}
	if e.mode.Perm() == 0 { // Not recorded
		e.mode |= 0o644
		if e.mode.IsDir() {
			e.mode |= 0o111
		}
	}
	if e.mode.IsDir() {
		e.size = -1
	}
	return e
}

// dosTime is an MS-DOS date and time, as a wall time; zero when there is no date.
func dosTime(d, t uint16) time.Time {
	if d == 0 {
		return time.Time{}
	}
	return time.Date(int(d>>9)+1980, time.Month(d>>5&0xf), int(d&0x1f), int(t>>11), int(t>>5&0x3f), int(t&0x1f)*2, 0, time.UTC)
}

// modeOfUnix is the fs.FileMode of a Unix st_mode.
func modeOfUnix(m uint32) fs.FileMode {
	mode := fs.FileMode(m & 0o777)
	switch m & 0xf000 {
	case 0x4000:
		mode |= fs.ModeDir
	case 0xa000:
		mode |= fs.ModeSymlink
	case 0x1000:
		mode |= fs.ModeNamedPipe
	case 0x2000:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case 0x6000:
		mode |= fs.ModeDevice
	case 0xc000:
		mode |= fs.ModeSocket
	}
	if m&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if m&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if m&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}

// decompressor unpacks r as c says; its Close releases the decoder.
func decompressor(c compression, r io.Reader) (io.ReadCloser, error) {
	switch c {
	case gzipped:
		return gzip.NewReader(r)
	case bzipped:
		return io.NopCloser(bzip2.NewReader(r)), nil
	case xzed:
		x, err := xz.NewReader(r, xzDictMax)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(x), nil
	case zstded:
		d, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true),
			zstd.WithDecoderMaxWindow(zstdWindowMax))
		if err != nil {
			return nil, err
		}
		return d.IOReadCloser(), nil
	}
	return io.NopCloser(r), nil
}

// readTar lists the tar req.file, compressed as comp says, within the budgets.
func readTar(req previewRequest, comp compression, l *archiveListing) error {
	rc, err := req.open()
	if err != nil {
		return err
	}
	defer rc.Close()
	b := newArchiveBudget(req.ctx)
	var src io.Reader
	if of := osFileOf(rc); of != nil && comp == uncompressed {
		src = budgetedSeeker{budgeted{r: of, b: b, count: true}, of} // Data is skipped, not read
	} else {
		stream, err := decompressor(comp, budgeted{r: rc, b: b})
		if err != nil {
			return b.end(l, err)
		}
		defer stream.Close()
		src = budgeted{r: stream, b: b, count: true}
	}
	tr := tar.NewReader(src)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return b.end(l, err)
		}
		if h.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		e := archiveEntry{name: h.Name, mode: h.FileInfo().Mode(), size: h.Size, mod: h.ModTime}
		switch h.Typeflag {
		case tar.TypeSymlink:
			e.link = h.Linkname
		case tar.TypeLink:
			e.link, e.hard, e.size = h.Linkname, true, 0
		}
		if e.mode.IsDir() {
			e.size = -1
		}
		l.add(e)
	}
}

// innerFile is what probeStream found in a compressed stream.
type innerFile struct {
	tar    bool
	name   string // The name its header records (gzip), if any
	size   int64  // The unpacked size its header or trailer records; -1 unknown
	how    string // Who records size
	damage error  // Unpacking its start failed
}

// probeStream unpacks the start of the compressed req.file: whether it is a tar, and what
// the compression's header and trailer say of the file inside.
func probeStream(req previewRequest, comp compression, in *innerFile) error {
	if comp == zstded {
		var h zstd.Header
		if h.Decode(req.head) == nil && h.HasFCS {
			in.size, in.how = int64(min(h.FrameContentSize, 1<<62)), "as its first zstd frame records it"
		}
	}
	rc, err := req.open()
	if err != nil {
		return err
	}
	defer rc.Close()
	if of := osFileOf(rc); of != nil && comp == gzipped {
		if st, err := of.Stat(); err == nil && st.Size() >= 18 {
			var t [4]byte
			if _, err := of.ReadAt(t[:], st.Size()-4); err == nil {
				in.size, in.how = int64(le32(t[:])), "as gzip records it, modulo 4 GiB"
			}
		}
	}
	b := newArchiveBudget(req.ctx)
	d, err := decompressor(comp, budgeted{r: rc, b: b})
	if err != nil {
		if cerr := req.ctx.Err(); cerr != nil {
			return cerr
		}
		in.damage = err
		if b.hit != nil {
			in.damage = b.hit
		}
		return nil
	}
	defer d.Close()
	if gz, ok := d.(*gzip.Reader); ok {
		in.name = gz.Name
	}
	block := make([]byte, 512)
	got, err := io.ReadFull(budgeted{r: d, b: b, count: true}, block)
	if cerr := req.ctx.Err(); cerr != nil {
		return cerr
	}
	if b.hit != nil {
		in.damage = b.hit
		return nil
	}
	in.tar = got == len(block) && isTarHeader(block)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, io.ErrUnexpectedEOF) && !in.tar {
		in.damage = err
	}
	return nil
}

// lines draws what is known of the file inside f, compressed as comp says.
func (in innerFile) lines(f file, comp compression) []string {
	out := []string{compressionNames[comp] + "-compressed file, " + formatBytes(f.Size)}
	name := in.name
	if name == "" {
		ext := filepath.Ext(f.Name)
		switch strings.ToLower(ext) {
		case ".gz", ".bz2", ".xz", ".zst":
			name = strings.TrimSuffix(f.Name, ext)
		}
	}
	if name != "" {
		out = append(out, safeText("Inside: "+name))
	} else {
		out = append(out, "Inside: one file")
	}
	if in.size >= 0 {
		line := "Unpacked: " + formatBytes(in.size) + ", " + in.how
		if in.size > 0 && in.size >= f.Size { // gzip's size wraps at 4 GiB: a smaller one says nothing
			line += fmt.Sprintf("; packed to %d%%", int(float64(f.Size)/float64(in.size)*100+0.5))
		}
		out = append(out, line)
	}
	switch {
	case errors.Is(in.damage, errTimeBudget):
		out = append(out, fmt.Sprintf("Unpacking stopped after %s", archiveTimeBudget))
	case in.damage != nil:
		if why, ok := overBound(in.damage); ok {
			out = append(out, "Not unpacked: "+why)
		} else {
			out = append(out, safeText("It is damaged: "+oneLine(in.damage)))
		}
	}
	return out
}
