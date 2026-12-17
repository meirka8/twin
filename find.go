package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/unix"
)

// Find files (Alt+F7): the search under a folder, by name and by content, whose results a
// pane then shows as a panel (search_source.go). The search only reads: it creates,
// changes and removes nothing, so a search stopped halfway leaves nothing behind but the
// results found so far.
//
// It runs fd (by name) or rg (by content) when installed, and else walks the tree itself.
// Either way:
//
//   - Symlinks are never followed: a link is a result like any entry (by its own name),
//     never a folder to go into, nor a file whose content is read.
//   - With "stay on this filesystem" (the default), a folder on another mount (a drive, a
//     bind mount, a btrfs subvolume) is not entered. fd and rg tell a filesystem by its
//     st_dev only and enter a bind mount: their results are checked again by the mount of
//     their folder (findOutput.take).
//   - Hidden entries (a dot first) are left out unless asked for, and so is everything in
//     a hidden folder; ignore files (.gitignore) are not honoured: a find finds everything.
//   - A binary file (a NUL in its first 8 KiB) never matches content; content is matched a
//     line at a time.
//
// The programs are run with an argv, never through a shell, with "--" before the pattern
// and the folder, the folder absolute; their output is read NUL-separated, so a name with
// a newline is one result. What they print is checked again (findOutput): an absolute path
// below the folder, at the depth asked for, of a name that matches the pattern, and nothing
// hidden unless asked for, in a folder reached from the folder searched without a symlink
// (folderResolver), on its mount unless asked otherwise; anything else is dropped. Content
// is not checked again.
//
// The walk goes by descriptor (fdwalk.go): every folder below the top is opened relative
// to its parent with O_NOFOLLOW and must be what was looked at a moment before; files are
// opened the same way, non-blocking, only when regular; past fdDepth folders deep it
// closes the folders above and reopens them checked, so it holds a bounded number of
// descriptors; a folder already on the way down (a bind mount of the tree inside itself) is
// not entered again. It checks for cancel between entries and every few hundred lines.
//
// Results stop at findMaxResults, so a search of everything under / cannot exhaust memory.

// findMaxResults is the most results a search keeps; it stops there. Tests lower it.
var findMaxResults int64 = 50_000

// findSpec is what to look for, and where: the find dialog's fields.
type findSpec struct {
	root         string // The folder searched: absolute, as the pane showed it
	name         string // Part of the name, or a glob (see newNameMatcher); "" for any name
	nameRegex    bool   // name is a regular expression
	nameCase     bool   // name is matched with its case
	content      string // Text a file must contain; "" for no content search
	contentRegex bool   // content is a regular expression
	contentCase  bool   // content is matched with its case
	hidden       bool   // Hidden entries (a dot first) are looked at, and inside hidden folders
	otherFS      bool   // Folders on another mount are entered too
	maxDepth     int    // Levels below root looked at: 1 for root's own entries; 0 for any
}

// findMatch is a findSpec's patterns, compiled.
type findMatch struct {
	name    nameMatcher
	content *regexp.Regexp // nil without a content search
}

// compile checks spec and compiles its patterns.
func (spec findSpec) compile() (findMatch, error) {
	if !filepath.IsAbs(spec.root) {
		return findMatch{}, fmt.Errorf("find: %q is not an absolute path", spec.root)
	}
	if strings.ContainsRune(spec.name, 0) || strings.ContainsRune(spec.content, 0) {
		return findMatch{}, errors.New("find: a pattern cannot hold a NUL character")
	}
	if spec.maxDepth < 0 {
		return findMatch{}, errors.New("find: the depth cannot be negative")
	}
	name, err := newNameMatcher(spec.name, spec.nameRegex, spec.nameCase)
	if err != nil {
		return findMatch{}, err
	}
	content, err := newContentMatcher(spec.content, spec.contentRegex, spec.contentCase)
	if err != nil {
		return findMatch{}, err
	}
	return findMatch{name: name, content: content}, nil
}

// nameMatcher matches a name: by a regular expression, a glob (a pattern with *, ? or [,
// matched against the whole name, as path.Match does) or else as a part of the name; in
// any case but its own unless matchCase.
type nameMatcher struct {
	re      *regexp.Regexp // A regular expression; nil for the others
	pattern string         // The glob or the part, in lower case unless matchCase
	glob    bool
	fold    bool // Names are lowered before they are compared
}

// isGlob reports whether a name pattern is a glob rather than part of a name.
func isGlob(pattern string) bool { return strings.ContainsAny(pattern, "*?[") }

// newNameMatcher compiles a name pattern; an empty one matches every name.
func newNameMatcher(pattern string, regex, matchCase bool) (nameMatcher, error) {
	if regex {
		expr := pattern
		if !matchCase {
			expr = "(?i)" + expr
		}
		re, err := regexp.Compile(expr)
		if err != nil {
			return nameMatcher{}, fmt.Errorf("find: the name is not a valid regular expression: %w", err)
		}
		return nameMatcher{re: re}, nil
	}
	nm := nameMatcher{pattern: pattern, fold: !matchCase}
	if nm.fold {
		nm.pattern = strings.ToLower(pattern)
	}
	if isGlob(pattern) {
		if _, err := path.Match(nm.pattern, ""); err != nil {
			return nameMatcher{}, fmt.Errorf("find: %q is not a valid pattern: %w", pattern, err)
		}
		nm.glob = true
	}
	return nm, nil
}

// match reports whether name matches.
func (nm nameMatcher) match(name string) bool {
	if nm.re != nil {
		return nm.re.MatchString(name)
	}
	if nm.fold {
		name = strings.ToLower(name)
	}
	if nm.glob {
		ok, err := path.Match(nm.pattern, name)
		return ok && err == nil
	}
	return strings.Contains(name, nm.pattern)
}

// newContentMatcher compiles the text a file must contain, nil for none: as it is, or a
// regular expression; in any case unless matchCase.
func newContentMatcher(text string, regex, matchCase bool) (*regexp.Regexp, error) {
	if text == "" {
		return nil, nil
	}
	expr := text
	if !regex {
		expr = regexp.QuoteMeta(text)
	}
	if !matchCase {
		expr = "(?i)" + expr
	}
	re, err := regexp.Compile(expr)
	if err != nil {
		return nil, fmt.Errorf("find: the content is not a valid regular expression: %w", err)
	}
	return re, nil
}

// binaryHead is how much of a file is looked at for a NUL, which makes it binary.
const binaryHead = 8 << 10

// contentMatches reports whether r, read a line at a time, has a line that re matches. A
// binary file never matches. It stops with ctx's error once ctx is cancelled.
func contentMatches(ctx context.Context, r io.Reader, re *regexp.Regexp) (bool, error) {
	br := bufio.NewReaderSize(r, 64<<10)
	head, err := br.Peek(binaryHead)
	if err != nil && !errors.Is(err, io.EOF) && !errors.Is(err, bufio.ErrBufferFull) {
		return false, err
	}
	if bytes.IndexByte(head, 0) >= 0 {
		return false, nil
	}
	for n := 1; ; n++ {
		if n%256 == 0 && ctx.Err() != nil {
			return false, ctx.Err()
		}
		// A line longer than the buffer is matched a buffer at a time: a match across the
		// cut is missed, in lines of more than 64 KiB.
		line, err := br.ReadSlice('\n')
		if len(line) > 0 && re.Match(bytes.TrimSuffix(line, []byte{'\n'})) {
			return true, nil
		}
		switch {
		case err == nil, errors.Is(err, bufio.ErrBufferFull):
		case errors.Is(err, io.EOF):
			return false, nil
		default:
			return false, err
		}
	}
}

// foundItem is a result as the search found it: its path, and the identity of the folder
// it is in, which the results panel checks before it lists it (see searchSource.List).
type foundItem struct {
	path string
	dir  fileKey
}

// findCounts is how far a search got, shared between it and the results panel: every
// field may be read while the search runs.
type findCounts struct {
	dirs, files atomic.Int64 // Entries looked at (the walk only; the programs do not say)
	found       atomic.Int64 // Results handed over
	unreadable  atomic.Int64 // Entries that could not be read
	mu          sync.Mutex
	firstErr    error // Why the first of them could not
}

// fail records an entry that could not be read.
func (c *findCounts) fail(err error) {
	c.unreadable.Add(1)
	c.mu.Lock()
	if c.firstErr == nil {
		c.firstErr = err
	}
	c.mu.Unlock()
}

// problem is the error that says what could not be read, nil if everything could.
func (c *findCounts) problem() error {
	n := c.unreadable.Load()
	if n == 0 {
		return nil
	}
	c.mu.Lock()
	first := c.firstErr
	c.mu.Unlock()
	if n == 1 {
		return fmt.Errorf("find: 1 entry could not be searched: %w", first)
	}
	return fmt.Errorf("find: %d entries could not be searched; the first: %w", n, first)
}

// findProgress is a snapshot of findCounts, for the panel.
type findProgress struct {
	dirs, files, found int64
}

func (c *findCounts) snapshot() findProgress {
	return findProgress{dirs: c.dirs.Load(), files: c.files.Load(), found: c.found.Load()}
}

// emitFunc hands a result over; false means stop: the search was cancelled, or has all the
// results it may keep.
type emitFunc func(foundItem) bool

// The engines a search runs on.
const (
	engineWalk = "walk"
	engineFd   = "fd"
	engineRg   = "rg"
)

// runFind searches by spec (compiled as fm) and hands each result to emit, on fd or rg
// when installed (by name, by content), else on the walk. A program that cannot be started
// gives way to the walk. It returns the engine it ran on and why it stopped short: ctx's
// error when cancelled, or a failure of the search as a whole; what could not be read is
// in counts. A result emit refused ends the search with no error.
func runFind(ctx context.Context, spec findSpec, fm findMatch, emit emitFunc, counts *findCounts) (string, error) {
	var engine string
	var argv []string
	if fm.content == nil {
		if fd := findProgram("fd", "fdfind"); fd != "" { // fdfind: Debian's name for it
			engine, argv = engineFd, fdArgs(fd, spec)
		}
	} else if rg := findProgram("rg"); rg != "" {
		engine, argv = engineRg, rgArgs(rg, spec)
	}
	if argv != nil {
		err := runTool(ctx, engine, argv, spec, fm, emit, counts)
		if !errors.Is(err, errToolStart) {
			return engine, err
		}
	}
	return engineWalk, walkFind(ctx, spec, fm, emit, counts)
}

// lookTool finds a program in $PATH. Tests replace it, so that they never depend on what
// is installed (TestMain makes every program missing).
var lookTool = exec.LookPath

// findProgram returns the path of the first of names that is installed, "" if none is.
func findProgram(names ...string) string {
	for _, name := range names {
		if p, err := lookTool(name); err == nil {
			return p
		}
	}
	return ""
}

// fdArgs is the argv of fd for spec: every entry whose name matches, NUL-separated, links
// not followed, ignore files not honoured.
func fdArgs(fd string, spec findSpec) []string {
	// No --absolute-path, which resolves symlinks: the paths start with the root as given.
	args := []string{fd, "--print0", "--no-ignore", "--color=never"}
	if spec.hidden {
		args = append(args, "--hidden")
	}
	if !spec.otherFS {
		args = append(args, "--one-file-system")
	}
	if spec.maxDepth > 0 {
		args = append(args, "--max-depth="+strconv.Itoa(spec.maxDepth))
	}
	if spec.nameCase {
		args = append(args, "--case-sensitive")
	} else {
		args = append(args, "--ignore-case")
	}
	switch {
	case spec.nameRegex:
		args = append(args, "--regex")
	case isGlob(spec.name):
		args = append(args, "--glob")
	default:
		args = append(args, "--fixed-strings")
	}
	return append(args, "--", spec.name, spec.root)
}

// rgArgs is the argv of rg for spec: the files whose content matches, NUL-separated,
// links not followed, ignore files and the user's rg config not honoured. A name pattern
// goes to rg as a glob when rg reads it as Twin does; the names are checked again anyway.
func rgArgs(rg string, spec findSpec) []string {
	args := []string{rg, "--files-with-matches", "--null", "--no-config", "--no-ignore", "--no-follow", "--color=never"}
	if spec.hidden {
		args = append(args, "--hidden")
	}
	if !spec.otherFS {
		args = append(args, "--one-file-system")
	}
	if spec.maxDepth > 0 {
		args = append(args, "--max-depth="+strconv.Itoa(spec.maxDepth))
	}
	if spec.contentCase {
		args = append(args, "--case-sensitive")
	} else {
		args = append(args, "--ignore-case")
	}
	if !spec.contentRegex {
		args = append(args, "--fixed-strings")
	}
	if glob, ok := rgGlob(spec); ok {
		flag := "--iglob="
		if spec.nameCase {
			flag = "--glob="
		}
		args = append(args, flag+glob)
	}
	return append(args, "--regexp="+spec.content, "--", spec.root)
}

// rgGlob is the glob that gives rg the names of spec, when there is one rg reads as Twin
// does: not for a regular expression, nor for a pattern with characters rg's globs give a
// meaning path.Match does not ({, }, \, a leading !).
func rgGlob(spec findSpec) (string, bool) {
	if spec.nameRegex || spec.name == "" || strings.ContainsAny(spec.name, "{}\\!") {
		return "", false
	}
	if isGlob(spec.name) {
		return spec.name, true
	}
	return "*" + spec.name + "*", true
}

// toolProc is a program a search started: its standard output, and wait, which waits for
// it to end, after the output is read or given up on.
type toolProc struct {
	out  io.Reader
	wait func() error
}

// errToolStart is a program that could not be started: the walk searches instead.
var errToolStart = errors.New("could not start")

// startTool starts the program argv, without a shell, its standard input the null device;
// ctx kills it. wait's error carries the first line of its standard error. Tests replace it.
var startTool = func(ctx context.Context, argv []string) (toolProc, error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = time.Second
	stderr := &headBuffer{room: 4096}
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		return toolProc{}, err
	}
	if err := cmd.Start(); err != nil {
		return toolProc{}, err
	}
	return toolProc{out: out, wait: func() error {
		err := cmd.Wait()
		if line := stderr.firstLine(); err != nil && line != "" {
			err = fmt.Errorf("%w: %s", err, line)
		}
		return err
	}}, nil
}

// headBuffer keeps the first room bytes written to it.
type headBuffer struct {
	mu   sync.Mutex
	buf  []byte
	room int
}

func (b *headBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if n := min(len(p), b.room-len(b.buf)); n > 0 {
		b.buf = append(b.buf, p[:n]...)
	}
	return len(p), nil
}

// firstLine is the first line written, safe to show.
func (b *headBuffer) firstLine() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	line, _, _ := strings.Cut(strings.TrimSpace(string(b.buf)), "\n")
	return safeText(line)
}

// runTool runs the program argv of engine and hands over each result it prints that
// findOutput takes. It returns errToolStart (wrapped) if the program could not start. A
// program that fails after printing results keeps them: its failure is one of the entries
// that could not be read (counts).
func runTool(ctx context.Context, engine string, argv []string, spec findSpec, fm findMatch, emit emitFunc, counts *findCounts) error {
	folders, err := newFolderResolver(spec.root)
	if err != nil {
		return fmt.Errorf("find: %w", err)
	}
	defer folders.close()
	run, kill := context.WithCancel(ctx)
	defer kill() // Ends the program if the results stop being taken
	proc, err := startTool(run, argv)
	if err != nil {
		return fmt.Errorf("%s %w: %w", engine, errToolStart, err)
	}
	out := findOutput{spec: spec, fm: fm, folders: folders, dirs: make(map[string]fileKey)}
	r := bufio.NewReaderSize(proc.out, 64<<10)
	stopped := false
	for !stopped {
		rec, err := r.ReadString(0)
		// An unterminated last record may be cut short: it is dropped.
		if strings.HasSuffix(rec, "\x00") {
			if it, ok := out.take(strings.TrimSuffix(rec, "\x00")); ok && !emit(it) {
				stopped = true
			}
		}
		if err != nil {
			break
		}
	}
	if stopped {
		kill()
	}
	werr := proc.wait()
	if err := ctx.Err(); err != nil {
		return err // Cancelled
	}
	var exit *exec.ExitError
	switch {
	case stopped, werr == nil:
		// Killed because emit had all the results it may keep, or done
	case engine == engineRg && errors.As(werr, &exit) && exit.ExitCode() == 1:
		// rg's "nothing found"
	default:
		counts.fail(fmt.Errorf("%s: %w", engine, werr))
	}
	return nil
}

// findOutput checks what fd or rg printed, one path at a time (take).
type findOutput struct {
	spec    findSpec
	fm      findMatch
	folders *folderResolver
	dirs    map[string]fileKey // The identity of each folder seen, the zero key if refused
}

// take returns the result for the path a program printed, if it is one: an absolute path
// strictly below the folder searched, no deeper than asked, whose name matches, nothing on
// the way hidden unless asked for, in a folder reached from the folder searched without a
// symlink (see folderResolver), on its mount unless asked otherwise. Its folder is
// resolved once per folder; its identity is what the panel checks later.
func (o *findOutput) take(p string) (foundItem, bool) {
	clean := filepath.Clean(p) // fd ends a folder with "/"
	root := filepath.Clean(o.spec.root)
	rel, err := filepath.Rel(root, clean)
	if !filepath.IsAbs(p) || err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, "../") {
		return foundItem{}, false
	}
	parts := strings.Split(rel, "/")
	if o.spec.maxDepth > 0 && len(parts) > o.spec.maxDepth {
		return foundItem{}, false
	}
	if !o.spec.hidden {
		for _, part := range parts {
			if strings.HasPrefix(part, ".") {
				return foundItem{}, false
			}
		}
	}
	if !o.fm.name.match(parts[len(parts)-1]) {
		return foundItem{}, false
	}
	dir := filepath.Dir(clean)
	key, seen := o.dirs[dir]
	if !seen {
		// fd and rg tell another filesystem by st_dev only: a bind mount is entered, and
		// refused here, by the mount the folder is on.
		if f, mount, err := o.folders.open(dir); err == nil {
			if o.spec.otherFS || otherMount("", o.folders.mount, mount) == nil && mount.dev == o.folders.mount.dev {
				if st, err := fstatx(f); err == nil {
					key = statxKey(st)
				}
			}
			f.Close()
		}
		o.dirs[dir] = key
	}
	if key == (fileKey{}) {
		return foundItem{}, false // Gone, not reached without a symlink, or on another mount
	}
	return foundItem{path: clean, dir: key}, true
}

// folderResolver opens folders below the folder searched as the walk would: the folder
// searched by its path, as the user chose it, and every folder below it relative to the
// one above, never through a symlink (O_NOFOLLOW). So a folder on the way swapped for a
// symlink is refused (ELOOP), never followed out of the tree.
type folderResolver struct {
	top   *dirHandle
	mount mountKey // The mount of the folder searched
}

// newFolderResolver opens root, the folder searched. Close it after.
func newFolderResolver(root string) (*folderResolver, error) {
	h, _, err := openTop(root)
	if err != nil {
		return nil, err
	}
	mount, err := mountOf(h.fd(), "")
	if err != nil {
		h.close()
		return nil, &fs.PathError{Op: "statx", Path: root, Err: err}
	}
	return &folderResolver{top: h, mount: mount}, nil
}

func (r *folderResolver) close() { r.top.close() }

// open opens the folder dir, the folder searched or one below it, and returns it with its
// mount.
func (r *folderResolver) open(dir string) (*os.File, mountKey, error) {
	rel, err := filepath.Rel(r.top.path(), dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, "../") {
		return nil, mountKey{}, fmt.Errorf("%s is not below %s: %w", dir, r.top.path(), fs.ErrNotExist)
	}
	f, err := openDirNamed(r.top.fd(), ".", false, r.top.path())
	if err != nil {
		return nil, mountKey{}, err
	}
	if rel != "." {
		for _, part := range strings.Split(rel, "/") {
			next, err := openDirNamed(int(f.Fd()), part, false, filepath.Join(f.Name(), part))
			f.Close()
			if err != nil {
				return nil, mountKey{}, err
			}
			f = next
		}
	}
	mount, err := mountOf(int(f.Fd()), "")
	if err != nil {
		f.Close()
		return nil, mountKey{}, err
	}
	return f, mount, nil
}

// walkFind is the search without fd or rg: a walk by descriptor (see the top of the file).
func walkFind(ctx context.Context, spec findSpec, fm findMatch, emit emitFunc, counts *findCounts) error {
	h, _, err := openTop(spec.root)
	if err != nil {
		return fmt.Errorf("find: %w", err)
	}
	mount, err := mountOf(h.fd(), "")
	if err != nil {
		h.close()
		return fmt.Errorf("find: %w", &fs.PathError{Op: "statx", Path: spec.root, Err: err})
	}
	names, err := h.readNames()
	if err != nil {
		h.close()
		return fmt.Errorf("find: %w", &fs.PathError{Op: "readdirent", Path: spec.root, Err: err})
	}
	counts.dirs.Add(1)
	w := &findWalk{ctx: ctx, spec: spec, fm: fm, emit: emit, counts: counts, mount: mount}
	w.stack = []*findDir{{h: h, names: names}}
	defer w.close()
	for len(w.stack) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		top := w.stack[len(w.stack)-1]
		if len(top.names) == 0 || top.h.f == nil { // Done, or could not be opened again
			if top.h.f == nil && len(top.names) > 0 {
				counts.fail(top.h.suspendedErr()) // Its other entries are not searched
			}
			top.h.close()
			w.stack = w.stack[:len(w.stack)-1]
			if top.back != nil {
				_ = top.back() // On failure the folder above keeps the reason and is left next
			}
			continue
		}
		name := top.names[0]
		top.names = top.names[1:]
		if !w.visit(top, name) {
			return ctx.Err() // nil when emit has all the results it may keep
		}
	}
	return nil
}

// findWalk is a search's walk: the folders on the way down, the deepest last.
type findWalk struct {
	ctx    context.Context
	spec   findSpec
	fm     findMatch
	emit   emitFunc
	counts *findCounts
	mount  mountKey // The mount of the folder searched
	stack  []*findDir
}

// findDir is a folder of the walk: its handle, which the walk closes past fdDepth while it
// is below it (see descend), the names it has left, how deep it is (0 for the top) and
// back, which opens the folders above it again once it is done.
type findDir struct {
	h     *dirHandle
	names []string
	depth int
	back  func() error // nil for the top
}

// close closes the folders the walk has open.
func (w *findWalk) close() {
	for _, d := range w.stack {
		d.h.close()
	}
	w.stack = nil
}

// visit looks at the entry name of dir: hands it over if it matches, and goes into it next
// if it is a folder to search. It returns false when the search is to stop.
func (w *findWalk) visit(dir *findDir, name string) bool {
	if !w.spec.hidden && strings.HasPrefix(name, ".") {
		return true
	}
	st, err := statxAt(dir.h.fd(), name)
	switch {
	case errors.Is(err, unix.ENOENT):
		return true // Gone since its folder was read
	case err != nil:
		w.counts.fail(&fs.PathError{Op: "statx", Path: dir.h.join(name), Err: err})
		return true
	}
	mode := statxMode(st.Mode)
	if mode.IsDir() {
		w.counts.dirs.Add(1)
	} else {
		w.counts.files.Add(1)
	}
	if w.matches(dir, name, st, mode) && !w.emit(foundItem{path: dir.h.join(name), dir: dir.h.node.key}) {
		return false
	}
	if w.ctx.Err() != nil {
		return false
	}
	if depth := dir.depth + 1; mode.IsDir() && (w.spec.maxDepth == 0 || depth < w.spec.maxDepth) {
		w.enter(dir, name, st, depth)
	}
	return true
}

// matches reports whether the entry name of dir, found as st, is a result: its name
// matches, and with a content search it is a regular file whose content matches.
func (w *findWalk) matches(dir *findDir, name string, st *unix.Statx_t, mode fs.FileMode) bool {
	if !w.fm.name.match(name) {
		return false
	}
	if w.fm.content == nil {
		return true
	}
	if !mode.IsRegular() {
		return false // A folder, a link (never followed), a FIFO, a device
	}
	f, _, err := dir.h.openFile(name, st)
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, errSwapped):
		return false // Gone or replaced since it was looked at: not what was found
	case err != nil:
		w.counts.fail(err)
		return false
	}
	defer f.Close()
	ok, err := contentMatches(w.ctx, f, w.fm.content)
	if err != nil && w.ctx.Err() == nil {
		w.counts.fail(&fs.PathError{Op: "read", Path: dir.h.join(name), Err: err})
	}
	return ok
}

// enter opens the folder name of dir, found as st, to walk it next: relative to dir, never
// through a symlink, only if it is still the folder found (openChild), not on another mount
// unless asked for, and not a folder already on the way down.
func (w *findWalk) enter(dir *findDir, name string, st *unix.Statx_t, depth int) {
	child, _, err := dir.h.openChild(name, st)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return
	case errors.Is(err, errSwapped):
		w.counts.fail(&fs.PathError{Op: "open", Path: dir.h.join(name), Err: err})
		return
	case err != nil:
		w.counts.fail(err)
		return
	}
	if !w.spec.otherFS {
		mount, err := mountOf(child.fd(), "")
		if err != nil {
			child.close()
			w.counts.fail(&fs.PathError{Op: "statx", Path: child.path(), Err: err})
			return
		}
		if otherMount("", w.mount, mount) != nil || mount.dev != w.mount.dev {
			child.close() // Another filesystem, a bind mount or a btrfs subvolume: not entered
			return
		}
	}
	// A folder already on the way down: a bind mount of the tree inside itself. Never twice.
	for _, d := range w.stack {
		if d.h.node.key == child.node.key {
			child.close()
			return
		}
	}
	names, err := child.readNames()
	if err != nil {
		child.close()
		w.counts.fail(&fs.PathError{Op: "readdirent", Path: child.path(), Err: err})
		return
	}
	back := descend(len(w.stack)+1, dir.h) // Deep in the tree, the folder above is closed meanwhile
	w.stack = append(w.stack, &findDir{h: child, names: names, depth: depth, back: back})
}

// findLabel says what spec looks for, for the results panel's header: "*.go", "*.go
// containing TODO", "anything containing TODO".
func findLabel(spec findSpec) string {
	what := spec.name
	if what == "" {
		what = "anything"
	}
	if spec.content != "" {
		what += " containing " + spec.content
	}
	return what
}
