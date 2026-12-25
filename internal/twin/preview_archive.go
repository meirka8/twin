package twin

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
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
)

// The listing of an archive (5.9), in quick view and F3: what it holds, read in-process,
// never unpacked to disk and never by another program but 7-Zip, for a 7z archive.
//
// Rules:
//
//   - Formats: zip (and what is a zip inside: jar, docx, epub...), tar, tar compressed with
//     gzip, bzip2, xz or zstd, and one file compressed with one of those (its name and, when
//     cheap, its size: gzip's trailer on a local file, zstd's frame header). A 7-Zip archive
//     is listed by the 7-Zip program, never in-process: the Go readers of 7z decompress its
//     header in memory with no bound and pull in a dozen modules. Without the program it is
//     named only. The format comes from the magic bytes of the head,
//     then from the extension (a zip with a stub in front, an old tar). With 7-Zip installed
//     (and [preview] programs on), a 7z archive on a local file is listed by it, in a second
//     stage, within archiveTimeBudget (archive_7z.go has the rules of running it).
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

func init() {
	registerPreviewer(archiveKind, archivePreviewer{})
	registerExts(archiveKind, ".zip", ".jar", ".tar", ".tgz", ".tbz", ".tbz2", ".txz", ".tzst",
		".gz", ".bz2", ".xz", ".zst", ".7z")
	registerMIMEs(archiveKind, "application/zip", "application/x-tar", "application/gzip",
		"application/x-bzip2", "application/x-xz", "application/zstd", "application/x-7z-compressed")
}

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
		return previewStage{doc: l.doc(req.styles, g, req.width)}, nil
	case sevenZipArchive:
		return sevenZipStages(req, g), nil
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
		return previewStage{doc: in.doc(req.file, comp)}, nil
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
		return previewStage{doc: l.doc(req.styles, g, req.width)}, nil
	}
	return previewStage{doc: first, next: next}
}

// sevenZipStages is a 7z archive's listing through 7-Zip (archive_7z.go): a line saying it
// is being read, then the listing; without the program (or with programs off), a note that
// says so, transient.
func sevenZipStages(req previewRequest, g treeGlyphs) previewStage {
	title := "7z archive, " + formatBytes(req.file.Size)
	tool := ""
	if !req.opts.noPrograms {
		tool = sevenZipTool()
	}
	if tool == "" {
		line := "Install 7-Zip (7zz or 7z) to list the contents of 7z archives."
		if req.opts.noPrograms {
			line = "Listing a 7z archive needs 7-Zip, and [preview] programs is off."
		}
		st := noteStage(archiveKind, line)
		st.doc.lines = append([]string{title}, st.doc.lines...)
		return st
	}
	first := previewDoc{kind: archiveKind, lines: []string{title, "Reading the listing" + g.ellipsis}}
	next := func(ctx context.Context) (previewStage, error) {
		req := req
		req.ctx = ctx
		l := archiveListing{format: "7z", size: req.file.Size, declared: -1}
		passing, err := list7zPreview(req, tool, &l)
		if err != nil {
			return previewStage{}, err
		}
		return previewStage{doc: l.doc(req.styles, g, req.width), transient: passing}, nil
	}
	return previewStage{doc: first, next: next}
}

// list7zPreview lists the 7z archive req.file into l, within the time budget. Only a local
// file is listed: 7-Zip gets it as fd 3. transient is a listing that is not cached: cut by
// the time budget, or the program failed (another try may do better).
func list7zPreview(req previewRequest, tool string, l *archiveListing) (transient bool, _ error) {
	rc, err := req.open()
	if err != nil {
		return false, err
	}
	defer rc.Close()
	of := osFileOf(rc)
	if of == nil {
		l.unlisted = "A 7z archive is listed on local files only; enter it (Enter) to browse it"
		return false, nil
	}
	if st, err := of.Stat(); err == nil {
		l.size = st.Size()
	}
	run, stop := context.WithTimeout(req.ctx, archiveTimeBudget)
	defer stop()
	head, err := list7z(run, tool, of, 0, func(it sevenZipItem) error {
		if it.garbled != nil {
			return nil
		}
		e := archiveEntry{name: it.path, mode: oneType(it.mode), size: it.size, mod: it.mtime, encrypted: it.encrypted}
		if e.mode.IsDir() {
			e.size = -1
		}
		l.add(e)
		return nil
	})
	if head.solid {
		l.notes = append(l.notes, "Solid: each file read unpacks the archive up to it")
	}
	switch {
	case req.ctx.Err() != nil:
		return false, req.ctx.Err()
	case err == nil:
		return false, nil
	case errors.Is(err, context.DeadlineExceeded):
		l.stop = errTimeBudget
	case errors.Is(err, errSevenZipLocked):
		l.unlisted = "Its names are encrypted: Twin cannot list it"
		return false, nil
	case l.seen == 0:
		l.unlisted = "7-Zip could not list it: " + oneLine(err)
	default:
		l.stop = err
	}
	return true, nil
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
	stop      error    // Why it ended before the archive did: a budget, or damage
	unlisted  string   // Why it was not read at all
	notes     []string // Said under the totals (a solid 7z)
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
	lines, _ := l.listed(st, g, width)
	return lines
}

// doc is the document of the listing: its lines, and where the members' names are in them.
func (l archiveListing) doc(st *styles, g treeGlyphs, width int) previewDoc {
	lines, names := l.listed(st, g, width)
	return previewDoc{kind: archiveKind, lines: lines, names: names}
}

// listed are the lines of the listing and where the names stand in them (bidi_doc.go).
func (l archiveListing) listed(st *styles, g treeGlyphs, width int) (out []string, names []docName) {
	note := func(s string) string {
		s = safeText(s)
		if st != nil {
			s = st.secondary.Render(s)
		}
		return s
	}
	out = []string{l.format + " archive, " + formatBytes(l.size)}
	if l.unlisted != "" {
		return append(out, note(l.unlisted)), nil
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
	for _, n := range l.notes {
		out = append(out, note(n))
	}
	if l.encrypted > 0 {
		out = append(out, note(nEntries(l.encrypted)+" encrypted: names and sizes only"))
	}
	if l.unsafe > 0 {
		out = append(out, note(nEntries(l.unsafe)+" with an unsafe path (absolute or ..)"))
	}
	if len(l.entries) == 0 {
		return out, nil
	}
	out = append(out, "")
	cols := archiveColumnsFor(width)
	shown, drawn := 0, 0
	for _, line := range out {
		drawn += len(line) + 1
	}
	for _, e := range l.entries {
		row, at := e.row(st, cols, width)
		if drawn += len(row) + 1; drawn > archiveDocMax {
			break
		}
		names = append(names, shiftNames(at, len(out))...)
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
	return out, names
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
// names are where the member's name and its link's target stand in the row, as paths, or
// the two as one when they were cut to fit.
func (e archiveEntry) row(st *styles, cols archiveColumns, width int) (_ string, names []docName) {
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
	own, target := len(name), 0 // The bytes of the name itself, and where the link's target starts
	switch {
	case e.hard:
		name += " link to "
		target = len(name)
		name += safeText(clipDraw(e.link))
	case e.link != "":
		name += " -> "
		target = len(name)
		name += safeText(clipDraw(e.link))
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
			own, target = len(name), 0 // Cut: what is left is one text
		}
	}
	f := file{IsDir: e.mode.IsDir(), IsSymlink: e.mode&fs.ModeSymlink != 0, Mode: e.mode}
	at := -1 // Where the name starts in the line
	var line strings.Builder
	if st == nil {
		if cols.perms {
			line.WriteString(perms + "  ")
		}
		line.WriteString(fmt.Sprintf("%4s", size) + "  ")
		if cols.time {
			line.WriteString(when + "  ")
		}
		at = line.Len()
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
		painted := paint(st.names[kindOf(f)], name)
		if start := styledAt(painted, name); start >= 0 {
			at = line.Len() + start
		}
		line.WriteString(painted)
	}
	if len(marks) > 0 {
		line.WriteString(" ")
		if st == nil {
			line.WriteString(strings.Join(marks, " "))
		} else {
			line.WriteString(paint(st.secondary, strings.Join(marks, " ")))
		}
	}
	whole := line.String()
	out := strings.TrimRight(whole, " ")
	if width > 0 && ansi.StringWidth(out) > width {
		out = ansi.Truncate(out, width, "")
	}
	if at >= 0 {
		names = append(names, nameAt(0, at, name[:own], true))
		if target > 0 {
			names = append(names, nameAt(0, at+target, name[target:], true))
		}
		names = keptNames(names, []string{whole}, []string{out}) // Not one the row's cut took
	}
	return out, names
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

// listZip reads the zip directory of ra into l, one record at a time; a damaged or cut
// directory, or a spent budget, stops it there.
func listZip(ra io.ReaderAt, l *archiveListing, b *archiveBudget) error {
	err := walkZip(ra, l.size, func(n int) { l.declared = n }, func(e archiveEntry) error {
		l.add(e)
		return nil
	})
	if err != nil {
		return b.end(l, err)
	}
	return nil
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

// doc is the document of the file inside f, compressed as comp says: what is known of it,
// in lines, and where its name is in them.
func (in innerFile) doc(f file, comp compression) previewDoc {
	var names []docName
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
		const inside = "Inside: "
		names = append(names, nameAt(len(out), len(inside), safeText(name), false))
		out = append(out, inside+safeText(name))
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
	return previewDoc{kind: archiveKind, lines: out, names: names}
}
