package twin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	tea "charm.land/bubbletea/v2"
	"github.com/gabriel-vasile/mimetype"
	"golang.org/x/sys/unix"
)

// A pane on an archive: Enter on a zip or a tar (compressed or not) enters it, and the pane
// browses its index (archive_index.go) as it would a folder. Rules:
//
//   - When Enter enters a local file (also one of the trash): it is named as an archive
//     (.zip, .tar, .tgz, .tar.gz and the other compressed tars: namedArchive) and its content
//     is a zip or a tar; or it is named as a compressed file (.gz, .bz2, .xz, .zst) with a tar
//     inside (unpacked a little to tell, under guardArchive); or it has no name of the
//     archive preview's and its content is a plain archive by its type (a zip, not a docx).
//     A .jar, a .docx, an .epub are zips that open as what they are, with their program, as
//     a single compressed file does. A 7-Zip archive (by its content, whatever its name; by
//     its name inside an archive) is entered with 7-Zip installed (archive_7z.go), else it
//     opens with its program and a notice says what to install. A member of an archive (any source
//     that is not local) is entered by its name alone (namedArchive): nothing of it is read
//     in the command that decides, and its content is checked by the job that indexes it.
//     Not when [archives] enter = false, nor when an [[open]] rule matches the file by its
//     name with no mime to look at (openedByName): the rule is the user's choice and opens it.
//   - Reading. The index is built in a job (the strip shows it; it can be paused and
//     cancelled), which first checks the listed file is still the one listed (unchanged),
//     and records the identity of the file it read (fileID, its change time included).
//     Every Open of a member opens the archive again and refuses it unless it is still that
//     file: "the archive changed; reread it". Ctrl+R in the pane looks at the file: the
//     same, the pane reads its folder again; changed, the index is built again and the pane
//     stays in its folder, or the nearest one above that is left. The pane is not watched.
//   - Archives inside archives. Enter on a member that is an archive copies it whole into
//     an unnamed temporary file (O_TMPFILE, in $XDG_RUNTIME_DIR, else the temporary folder;
//     never a name another program could open), at most archiveSpillMax bytes, and indexes
//     that copy: a snapshot of the outer archive as it was then. At most archiveMaxDepth
//     archives deep. The copy is freed when nothing holds its source any more (the
//     *os.File's finalizer), or when Twin ends.
//   - Leaving. "..", Esc and Backspace at the top leave to the folder the archive was
//     entered from, with the cursor on the archive; from an archive inside an archive, to
//     the outer one (nestedSource).
//   - Read-only. An archive is an importSource: its files can be viewed and copied out
//     (import.go), nothing else; localOnly refuses the rest (errImportReadOnly). A job on
//     a member is keyed by the archive's own path joined with the member's (jobKeyer), so
//     a delete or a write of the archive waits for a copy out of it, and the other way.

// archiveSpillMax is the most bytes of an archive inside an archive that Twin copies out
// to enter it; archiveMaxDepth is how many archives deep a pane goes. Variables, for tests.
var (
	archiveSpillMax int64 = 1 << 30
	archiveMaxDepth       = 4
)

var (
	errArchiveChanged = errors.New("the archive changed since it was read; reread it (Ctrl+R)")
	errArchiveDepth   = errors.New("is too many archives deep to enter")
)

// archiveFile is the file an index was built from: a local file, which every read opens
// again and checks, or the unnamed copy of a member of another source, which stays open.
type archiveFile struct {
	path  string // A local path; "" for a copy
	id    fileID // The local file's identity as read, its change time included
	size  int64
	spill *os.File // The copy; nil for a local file
}

// openLocalArchive opens the regular local file at path for reading, following a symlink
// as localFS.Open does, and describes it.
func openLocalArchive(p string) (*os.File, archiveFile, error) {
	if info, err := os.Stat(p); err != nil || !info.Mode().IsRegular() {
		return nil, archiveFile{}, notRegular(p, err)
	}
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, archiveFile{}, err
	}
	st, err := fstatx(f)
	if err != nil {
		f.Close()
		return nil, archiveFile{}, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		f.Close()
		return nil, archiveFile{}, notRegular(p, nil)
	}
	return f, archiveFile{path: p, id: statxID(st), size: int64(st.Size)}, nil
}

// open opens the file for reading members: the copy as it is, a local file only while it
// is still the one read. done closes what open opened.
func (a archiveFile) open() (ra io.ReaderAt, done func(), err error) {
	if a.spill != nil {
		return a.spill, func() {}, nil
	}
	f, now, err := openLocalArchive(a.path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil, errArchiveChanged
		}
		return nil, nil, err
	}
	if now != a {
		f.Close()
		return nil, nil, errArchiveChanged
	}
	return f, func() { f.Close() }, nil
}

// changed reports whether the local file is no longer the one read; a copy never is.
func (a archiveFile) changed() bool {
	if a.spill != nil {
		return false
	}
	f, now, err := openLocalArchive(a.path)
	if err != nil {
		return true
	}
	f.Close()
	return now != a
}

// archiveSource is an archive a pane browses: the index of the file at path of outer,
// entered from outerDir of it. A pointer, so == tells two readings of an archive apart.
type archiveSource struct {
	outer    Source
	outerDir string
	path     string // The archive's path in outer
	name     string // Its name, for the header
	file     archiveFile
	idx      *archiveIndex
	depth    int    // 1 for an archive on a local file, 2 for one inside it...
	key      string // The archive's own job key (see JobKey)
	keyLocal bool
}

var (
	_               = assertComparable[*archiveSource]
	_ importSource  = (*archiveSource)(nil)
	_ nestedSource  = (*archiveSource)(nil)
	_ jobKeyer      = (*archiveSource)(nil)
	_ contextOpener = (*archiveSource)(nil)
)

func (*archiveSource) importSource() {}

// memberPath is the path of the entry name in the folder dir of an index.
func memberPath(dir, name string) string {
	if dir == "/" {
		return "/" + name
	}
	return dir + "/" + name
}

// List lists the folder dir of the archive; at the top, with what the index left out
// (listNote).
func (s *archiveSource) List(dir string) ([]file, error) {
	n := s.idx.lookup(dir)
	switch {
	case n == nil:
		return nil, fmt.Errorf("%s: %w", dir, fs.ErrNotExist)
	case !n.isDir(): // Not there as a folder: a pane on it climbs (listCmd)
		return nil, fmt.Errorf("%s: %w (%w)", dir, syscall.ENOTDIR, fs.ErrNotExist)
	}
	files := make([]file, 0, len(n.children))
	for _, c := range n.children {
		files = append(files, file{Name: c.name, Path: memberPath(dir, c.name), Size: c.size, Mode: c.mode, ModTime: c.mtime,
			IsDir: c.isDir(), IsSymlink: c.mode&fs.ModeSymlink != 0, LinkTarget: c.link})
	}
	if dir == "/" {
		if err := s.idx.note(); err != nil {
			return files, err
		}
	}
	return files, nil
}

// Parent is the folder above; at the top "", which is no folder of the archive: ".." there
// leaves it (see Leave).
func (s *archiveSource) Parent(dir string) (string, bool) {
	if dir == "/" {
		return "", true
	}
	return path.Dir(dir), true
}

// Leave takes a pane at the top back to the folder the archive was entered from, with the
// cursor on it.
func (s *archiveSource) Leave(dir string) (Source, string, string, bool) {
	if dir != "/" {
		return nil, "", "", false
	}
	return s.outer, s.outerDir, s.path, true
}

// JobKey is the archive's key with the member's path below it: a local path, when the
// archive is a local file (or inside one), which then overlaps jobs on the archive.
func (s *archiveSource) JobKey(p string) (string, bool) {
	if s.keyLocal {
		return filepath.Join(s.key, p), true
	}
	return s.key + p, false
}

// outerKey is the job key of the file at p of src, the source an archive is in.
func outerKey(src Source, p string) (string, bool) {
	if readsLocal(src) {
		return p, true
	}
	if k, ok := src.(jobKeyer); ok {
		return k.JobKey(p)
	}
	return sourceJobKey(src, p), false
}

// Open opens the regular file p of the archive; see OpenContext.
func (s *archiveSource) Open(p string) (io.ReadCloser, error) {
	return s.OpenContext(context.Background(), p)
}

// OpenContext opens the regular file p of the archive, unpacking it on the way, only while
// the archive is still the file indexed. Getting to it in a compressed tar (unpacking what
// is before it) stops once ctx ends.
func (s *archiveSource) OpenContext(ctx context.Context, p string) (io.ReadCloser, error) {
	n := s.idx.lookup(p)
	switch {
	case n == nil:
		return nil, fmt.Errorf("%s: %w", p, fs.ErrNotExist)
	case !n.mode.IsRegular():
		return nil, notRegular(p, nil)
	}
	ra, done, err := s.file.open()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	var r io.ReadCloser
	err = guardSource("open", func() (err error) { // A decoder's constructor is not Twin's code either
		switch s.idx.format {
		case zipArchive:
			r, err = openZipMember(ra, s.file.size, n.at.zip, n.size)
		case sevenZipArchive:
			r, err = open7zMember(ctx, ra, n)
		default:
			r, err = openTarMember(ctx, ra, s.file.size, s.idx.comp, n.at, n.size)
		}
		return err
	})
	if err != nil {
		done()
		return nil, fmt.Errorf("%s %w", p, err)
	}
	return &memberReader{r: r, done: done}, nil
}

// memberReader is a member's data, read through its decoder, whose panics are errors
// (guardedReader, guardSource); Close closes the archive too.
type memberReader struct {
	r    io.ReadCloser
	done func()
}

func (r *memberReader) Read(p []byte) (int, error) { return guardedReader{r: r.r}.Read(p) }

func (r *memberReader) Close() error {
	err := guardSource("close", r.r.Close)
	r.done()
	return err
}

// archiveMIMEs are the types of a plain archive, by content: a file not named as an archive
// is entered only with one of them (a docx is a zip, of another type).
var archiveMIMEs = []string{"application/zip", "application/x-tar", "application/gzip", "application/x-bzip2",
	"application/x-xz", "application/zstd"}

// namedArchive reports whether name is that of a zip or a tar, compressed or not.
func namedArchive(name string) bool {
	switch strings.ToLower(filepath.Ext(name)) {
	case ".zip", ".tar":
		return true
	}
	return namedTar(name)
}

// browsable reports whether Enter on f of src enters it (see the rules at the top). On a
// local file it reads the start of it; on any other, it decides by the name.
func browsable(src Source, f file) bool {
	if !readsLocal(src) {
		return namedArchive(f.Name) || named7z(f.Name) && sevenZipTool() != ""
	}
	head, _, err := readHead(src, f.Path, mimeHead)
	if err != nil {
		return false
	}
	format, comp := sniffArchive(f.Name, head)
	ext := strings.ToLower(filepath.Ext(f.Name))
	unnamed := kindsByExt[ext] != archiveKind // No name of the archive preview's
	switch format {
	case zipArchive, tarArchive:
		if namedArchive(f.Name) {
			return true
		}
	case sevenZipArchive: // Whatever its name, with 7-Zip to read it
		return has7zMagic(head) && sevenZipTool() != ""
	case compressedStream:
		if namedTar(f.Name) {
			return true
		}
		if compressedExt(ext) || unnamed {
			return tarInside(src, f.Path, comp)
		}
		return false
	default:
		return false
	}
	if !unnamed {
		return false // A .jar, say: it opens
	}
	t, _, _ := strings.Cut(mimetype.Detect(head).String(), ";")
	return slices.Contains(archiveMIMEs, t)
}

// compressedExt reports whether ext names a compressed file: ".gz", ".bz2", ".xz", ".zst".
func compressedExt(ext string) bool {
	switch ext {
	case ".gz", ".bz2", ".xz", ".zst":
		return true
	}
	return false
}

// tarProbeInput is the most of a compressed file read to tell whether a tar is inside.
const tarProbeInput = 1 << 20

// tarInside reports whether the comp-compressed file p of src unpacks to a tar.
func tarInside(src Source, p string, comp compression) bool {
	rc, err := src.Open(p)
	if err != nil {
		return false
	}
	defer rc.Close()
	var tar bool
	_ = guardArchive(func() error { // A decoder's panic: not a tar
		d, err := decompressor(comp, io.LimitReader(rc, tarProbeInput))
		if err != nil {
			return err
		}
		defer d.Close()
		block := make([]byte, 512)
		_, err = io.ReadFull(d, block)
		tar = err == nil && isTarHeader(block)
		return nil
	}, func(error) {})
	return tar
}

// openedByName reports whether an [[open]] rule matches a file called name by its name
// alone, with no mime to look at, which then opens it rather than enter it: a rule that
// pickOpener would pick from the name.
func openedByName(rules []openRule, name string) bool {
	return slices.ContainsFunc(rules, func(r openRule) bool { return r.Match != "" && r.MIME == "" && r.matchesName(name) })
}

// spillDirs are where a member is copied to enter it: $XDG_RUNTIME_DIR, else the temporary
// folder.
func spillDirs() []string {
	var dirs []string
	if d := os.Getenv("XDG_RUNTIME_DIR"); filepath.IsAbs(d) {
		dirs = append(dirs, d)
	}
	return append(dirs, os.TempDir())
}

// unnamedFile makes a file for writing and reading that no other program can open: with
// O_TMPFILE, else (a filesystem without it) a new file removed at once.
func unnamedFile() (*os.File, error) {
	var errs []error
	for _, dir := range spillDirs() {
		fd, err := unix.Open(dir, unix.O_TMPFILE|unix.O_RDWR|unix.O_CLOEXEC, 0o600)
		if err == nil {
			return os.NewFile(uintptr(fd), filepath.Join(dir, "(unnamed)")), nil
		}
		errs = append(errs, fmt.Errorf("%s: %w", dir, err))
		f, err := os.CreateTemp(dir, ".twin-spill-*")
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if err := os.Remove(f.Name()); err != nil {
			f.Close()
			errs = append(errs, err)
			continue
		}
		return f, nil
	}
	return nil, fmt.Errorf("no place for a temporary copy: %w", errors.Join(errs...))
}

// progressWriter counts what is written to w as the job's bytes.
type progressWriter struct {
	w    io.Writer
	prog progress
}

func (p progressWriter) Write(b []byte) (int, error) {
	n, err := p.w.Write(b)
	p.prog.addBytes(int64(n))
	return n, err
}

// spillMember copies the file f of src into an unnamed file (see the rules at the top),
// stopping when ctx is cancelled.
func spillMember(ctx context.Context, src Source, f file, prog progress) (_ *os.File, size int64, err error) {
	tooBig := fmt.Errorf("it is over %s, the most Twin copies out to enter an archive inside an archive", formatBytes(archiveSpillMax))
	if f.Size > archiveSpillMax {
		return nil, 0, tooBig
	}
	in, err := openIn(ctx, src, f.Path)
	if err != nil {
		return nil, 0, err
	}
	defer in.Close()
	tmp, err := unnamedFile()
	if err != nil {
		return nil, 0, err
	}
	defer func() {
		if err != nil {
			tmp.Close()
		}
	}()
	prog.start(f.Size, 0)
	n, err := io.Copy(progressWriter{w: tmp, prog: prog}, io.LimitReader(ctxReader{ctx: ctx, r: guardedReader{r: in}}, archiveSpillMax+1))
	switch {
	case err != nil:
		return nil, 0, err
	case n > archiveSpillMax:
		return nil, 0, tooBig
	}
	prog.addBytes(-n) // The index counts the copy again
	return tmp, n, nil
}

// archiveRequest is what an index job reads: the archive f of outer, which a pane (paneID)
// on outerDir enters, or, with old, the archive old was built from, which the pane on it
// rereads.
type archiveRequest struct {
	paneID   int
	outer    Source
	outerDir string
	f        file
	old      *archiveSource
}

// archiveIndexJob is the job that reads the archive of req into a source (see the rules at
// the top). It is keyed by the archive's path, so it waits for a write to it.
func archiveIndexJob(req archiveRequest) jobSpec {
	key, local := outerKey(req.outer, req.f.Path)
	spec := jobSpec{
		kind:  jobIndex,
		title: "Read the archive " + req.f.Name,
		dest:  req.f.Path,
		work: func(ctx context.Context, prog progress) (result, error) {
			src, err := readArchive(ctx, req, prog)
			return archiveIndexedMsg{req: req, src: src, err: err}, err
		},
		// A cancel, which apply words as one
		skipped: func(err error) result {
			return archiveIndexedMsg{req: req, err: fmt.Errorf("%w: %w", context.Canceled, err)}
		},
	}
	if local {
		spec.paths = []string{key}
	} else {
		spec.keys = []string{key}
	}
	return spec
}

// readArchive reads the archive of req into a source.
func readArchive(ctx context.Context, req archiveRequest, prog progress) (*archiveSource, error) {
	depth := 1
	if a, ok := req.outer.(*archiveSource); ok {
		depth = a.depth + 1
	}
	if depth > archiveMaxDepth {
		return nil, fmt.Errorf("%s %w (at most %d)", req.f.Name, errArchiveDepth, archiveMaxDepth)
	}
	var data archiveFile
	var ra io.ReaderAt
	if readsLocal(req.outer) {
		if err := unchanged(req.f); err != nil {
			return nil, err
		}
		f, a, err := openLocalArchive(req.f.Path)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		data, ra = a, f
	} else {
		tmp, n, err := spillMember(ctx, req.outer, req.f, prog)
		if err != nil {
			return nil, fmt.Errorf("%s: copying it out to enter it: %w", req.f.Name, err)
		}
		data, ra = archiveFile{size: n, spill: tmp}, tmp
	}
	fail := func(err error) (*archiveSource, error) {
		if data.spill != nil {
			data.spill.Close()
		}
		return nil, err
	}
	if req.old != nil && req.old.file == data && data.spill == nil {
		return req.old, nil // The same file: the same index
	}
	idx, err := buildArchiveIndex(ctx, ra, data.size, req.f.Name, prog)
	if err != nil {
		if errors.Is(err, errNotIndexed) {
			err = fmt.Errorf("%s: %w", req.f.Name, err)
		}
		return fail(err)
	}
	if data.changed() {
		return fail(fmt.Errorf("%s changed while it was read; try again", req.f.Name))
	}
	key, local := outerKey(req.outer, req.f.Path)
	return &archiveSource{outer: req.outer, outerDir: req.outerDir, path: req.f.Path, name: req.f.Name,
		file: data, idx: idx, depth: depth, key: key, keyLocal: local}, nil
}

// enterAction names entering an archive in its errors.
const enterAction = "Enter"

// archiveIndexedMsg is the result of an index job: the source to show, or why there is none.
type archiveIndexedMsg struct {
	req archiveRequest
	src *archiveSource
	err error
}

// apply takes the pane into the archive, if it is still where it was when Enter was
// pressed (or still on the archive it rereads); else the user went on, and it stays.
func (msg archiveIndexedMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		if isCancel(msg.err) {
			return m.notify(fmt.Sprintf("Reading %s was cancelled", msg.req.f.Name))
		}
		return m.reportError(fmt.Errorf("%s: %w", enterAction, msg.err))
	}
	for _, p := range m.panes() {
		if p.id != msg.req.paneID {
			continue
		}
		if msg.req.old == nil {
			if p.source != msg.req.outer || p.path != msg.req.outerDir {
				// Said, since the user asked for the archive and gets another folder
				return m.notify(fmt.Sprintf("%s was read, but the pane had moved on", msg.req.f.Name))
			}
			return p.loadDirectoryCmd(msg.src, "/", "")
		}
		if p.source != Source(msg.req.old) {
			return nil
		}
		if msg.src == msg.req.old {
			return p.refreshCmd("")
		}
		// The folder, or the nearest one above it that the archive still has
		p.ask(msg.src, p.path)
		return p.listCmd(p.loadSeq, msg.src, p.path, "", true)
	}
	return nil
}

// archiveEnterMsg asks to enter the archive f of src, for the pane paneID on dir.
type archiveEnterMsg struct{ req archiveRequest }

func (msg archiveEnterMsg) apply(m *model) tea.Cmd {
	return m.startJob(archiveIndexJob(msg.req))
}

// enterOrOpenCmd enters the file of msg if it is an archive to enter, else opens it.
func enterOrOpenCmd(msg openFileMsg, rules []openRule) tea.Cmd {
	return func() tea.Msg {
		if browsable(msg.src, msg.f) {
			return archiveEnterMsg{req: archiveRequest{paneID: msg.paneID, outer: msg.src, outerDir: msg.dir, f: msg.f}}
		}
		if err := localOnly("Open", msg.src); err != nil {
			return fileOpenedMsg{err: err}
		}
		opened := openWithCmd(msg.src, msg.f.Path, rules)()
		if o, ok := opened.(fileOpenedMsg); ok && sevenZipUnbrowsed(msg.src, msg.f) {
			o.hint = "Install 7-Zip (7zz or 7z) to browse 7z archives in Twin"
			return o
		}
		return opened
	}
}

// sevenZipUnbrowsed reports whether f of src is a 7z archive that Enter would enter with
// 7-Zip installed.
func sevenZipUnbrowsed(src Source, f file) bool {
	if sevenZipTool() != "" {
		return false
	}
	if !readsLocal(src) {
		return named7z(f.Name)
	}
	head, _, err := readHead(src, f.Path, mimeHead)
	return err == nil && has7zMagic(head)
}

// rereadArchiveCmd looks at the archive s of the pane paneID: the same file, the pane
// reads its folder again; changed, the archive is read again.
func rereadArchiveCmd(paneID int, s *archiveSource) tea.Cmd {
	return func() tea.Msg { return archiveCheckedMsg{paneID: paneID, src: s, changed: s.file.changed()} }
}

// archiveCheckedMsg says whether the archive of src changed since it was read.
type archiveCheckedMsg struct {
	paneID  int
	src     *archiveSource
	changed bool
}

func (msg archiveCheckedMsg) apply(m *model) tea.Cmd {
	for _, p := range m.panes() {
		if p.id != msg.paneID || p.source != Source(msg.src) {
			continue
		}
		if !msg.changed {
			return p.refreshCmd("")
		}
		s := msg.src
		return m.startJob(archiveIndexJob(archiveRequest{paneID: p.id, outer: s.outer, outerDir: s.outerDir,
			f: file{Name: s.name, Path: s.path}, old: s}))
	}
	return nil
}
