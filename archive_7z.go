package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// 7-Zip archives (7.5), read through the 7-Zip program the user installed (7zz, 7z or 7za):
// Twin has no 7z decoder of its own. The archive and the program are both untrusted, so the
// program is run as preview_tools.go runs one, and its output is checked as if it lied.
// Rules:
//
//   - Found by sevenZipTool: 7zz (7-Zip), then 7z and 7za (p7zip, or 7-Zip's own wrappers).
//     Without one, a 7z archive is named only, as before: Enter opens it with its program
//     (and says what to install), the preview says the same, transient (never cached).
//   - The program never gets a path it could open itself: Twin opens the archive (a local
//     file, still the one listed or indexed, or the unnamed copy of an archive inside an
//     archive) and hands it over as fd 3; the program reads /proc/self/fd/3, which it opens
//     anew, so two runs on one file never share an offset.
//   - Two argvs only, pinned by a test: sevenZipListArgs (l -slt: the technical listing) and
//     sevenZipReadArgs (x -so: one member to standard output). Both have -t7z (no other of
//     7-Zip's parsers looks at the file), -p (an empty password: an encrypted archive fails
//     rather than asks on the terminal) and "--" before the archive, so nothing after it is a
//     switch. A member's name comes after "--" as one argument: a name starting with "@" is
//     then a name, not a list file, and -spd makes "*", "?" and "[" plain characters; -ssc
//     makes the match case-sensitive and -r- keeps it from the top (a bare name never matches
//     in a folder below). Never "x" without -so, never -o: 7-Zip writes no file, and
//     RLIMIT_FSIZE 0 stops one that tried.
//   - Run as runPreviewTool runs a program: argv, no shell, standard input the null device,
//     working directory "/", an environment of LC_ALL=C.UTF-8 (names in UTF-8), TZ=UTC0 (the
//     times it prints are UTC; parse7zTime shows them in local time) and PATH, its own process
//     group killed (SIGKILL) on a cancel or when Twin stops reading, Pdeathsig, and
//     sevenZipLimits (address space, CPU time, no core, no data written to a file) set right
//     after it starts. A listing gets sevenZipListCPU seconds of CPU, a member
//     sevenZipReadCPU; a job's listing has no wall-clock bound (it can be paused and
//     cancelled), the preview's stops at archiveTimeBudget.
//   - The listing is read as it comes, line by line (at most sevenZipLineMax bytes a line),
//     into the same index as a zip or a tar (archive_index.go: the same name cleaning, the
//     same bounds, which stop the program once reached). An entry is "Path = " and the
//     "Key = Value" lines after it; a value the parser cannot read (a size that is no number
//     or over 2^62) leaves the entry out, counted. A name with a newline cannot fool it into
//     more than names: every entry is only ever a name in the index, and a member is read by
//     its name and checked (below). Encrypted names (-mhe) are refused whole:
//     errSevenZipLocked. A program that fails after listing some entries leaves those, with a
//     note; with none, it is an error.
//   - A member is read only when 7-Zip can be asked for it and nothing else: its name as
//     listed is its path in the index exactly (not "./a", "/a" or "a//b"), and no other entry
//     cleans to the same path (sevenZipMember.why). A folder is never asked for (7-Zip would
//     write everything below it). An encrypted member is refused before anything runs.
//   - Exactly the member. Its data is read to its listed size and checked against the CRC-32
//     the listing gave: more is an error at once (the program is killed), less or another
//     checksum at the end, and so is a program that exits with an error, whose first ERROR
//     line is the message. An empty member is never read: it has nothing to read.
//   - Symlinks: 7-Zip gives a link's target as its data. The index reads the targets of the
//     first sevenZipLinkReads links of at most archiveLinkMax bytes (sevenZipSolidLinkReads in
//     a solid archive, where each read unpacks the block up to the link), one run each; the
//     others keep no target (counted), which the import engine refuses (errImportNoLink).
//   - A folder is an entry whose attributes say so (D, a "d" mode, Folder = +) and whose
//     listing gives it no data: no size but 0, no CRC, method or block. One with data is left
//     out, counted (errSevenZipDirData), never copied out as an empty folder. An empty folder
//     without a folder's attributes is listed as an empty file. Entries left out count
//     against archiveIndexMax like the others. A name with a carriage return is listed and
//     refused (errSevenZipInexact): 7-Zip may print it otherwise than it is stored.
//   - Solid archives: each member read unpacks its block up to it, once per member (no
//     reading in order: one run of 7-Zip writes its members as one stream that cannot be
//     told apart safely). Slow for many small files in a big block; correct.

// sevenZipTool finds the 7-Zip program, "" when none is installed. Tests replace it.
var sevenZipTool = func() string { return findProgram("7zz", "7z", "7za") }

// sevenZipEnvExtra is added to the program's environment: for the tests' fake program.
var sevenZipEnvExtra []string

// The bounds of a run; variables, for tests.
var (
	sevenZipListCPU        uint64 = 120
	sevenZipReadCPU        uint64 = 3600
	sevenZipLinkReads             = 64
	sevenZipSolidLinkReads        = 8 // In a solid archive each read unpacks its block up to the link
)

// sevenZipLineMax is the longest line of a listing read: a name is at most a few KiB.
const sevenZipLineMax = 1 << 20

// sevenZipSeparator starts the entries of a technical listing.
const sevenZipSeparator = "----------"

// sevenZipMagic starts every 7z archive.
const sevenZipMagic = "7z\xbc\xaf\x27\x1c"

var (
	errSevenZipLocked   = errors.New("its names are encrypted; Twin cannot list it")
	errSevenZipMissing  = errors.New("needs 7-Zip to read: install 7zz or 7z (p7zip)")
	errSevenZipInexact  = errors.New("is stored under a path 7-Zip cannot be asked for exactly")
	errSevenZipTwice    = errors.New("is named more than once in the archive; 7-Zip cannot be asked for one of them")
	errSevenZipNotSaid  = errors.New("has no size in the listing")
	errSevenZipGarbled  = errors.New("listing could not be read")
	errSevenZipDirData  = errors.New("is listed as a folder with data")
	errSevenZipLongLine = fmt.Errorf("7-Zip wrote a line over %s", formatBytes(sevenZipLineMax))
)

// sevenZipListArgs is the argv of a listing (see the rules).
func sevenZipListArgs(prog string) []string {
	return []string{prog, "l", "-slt", "-t7z", "-p", "-bd", "--", "/proc/self/fd/3"}
}

// sevenZipReadArgs is the argv that writes the member name to standard output (see the rules).
func sevenZipReadArgs(prog, name string) []string {
	return []string{prog, "x", "-so", "-t7z", "-p", "-spd", "-ssc", "-r-", "-bd", "--", "/proc/self/fd/3", name}
}

// sevenZipLimits are the limits of a run, cpu seconds of CPU time.
func sevenZipLimits(cpu uint64) []procLimit {
	return []procLimit{
		{unix.RLIMIT_AS, 4 << 30}, // A dictionary of 1.5 GiB unpacks; a bomb fails to allocate
		{unix.RLIMIT_CPU, cpu},
		{unix.RLIMIT_CORE, 0},
		{unix.RLIMIT_FSIZE, 0}, // No data written to a file
	}
}

// sevenZipEnv is the whole environment of the program.
func sevenZipEnv() []string {
	env := []string{"LC_ALL=C.UTF-8", "TZ=UTC0"}
	if v, ok := os.LookupEnv("PATH"); ok {
		env = append(env, "PATH="+v)
	}
	return append(env, sevenZipEnvExtra...)
}

// sevenZipRun is a run of the program: its standard output to read, then finish or kill.
type sevenZipRun struct {
	ctx    context.Context // The caller's: a cancel ends the run with its error
	name   string
	cmd    *exec.Cmd
	out    io.ReadCloser
	stderr *cappedBuffer
	stop   context.CancelFunc
	once   sync.Once
	err    error // Of the end: nil for a clean exit
}

// start7z runs argv (argv[0] an absolute path) with f as its fd 3, under ctx (see the rules).
func start7z(ctx context.Context, argv []string, f *os.File, cpu uint64) (*sevenZipRun, error) {
	if len(argv) == 0 || !filepath.IsAbs(argv[0]) {
		return nil, fmt.Errorf("7-Zip %q: not an absolute path", argv)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	run, stop := context.WithCancel(ctx)
	cmd := exec.CommandContext(run, argv[0], argv[1:]...)
	cmd.Dir = "/"
	cmd.Env = sevenZipEnv()
	cmd.ExtraFiles = []*os.File{f}
	stderr := &cappedBuffer{limit: 4096}
	cmd.Stderr = stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		stop()
		return nil, err
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	name := filepath.Base(argv[0])
	if err := cmd.Start(); err != nil {
		stop()
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	r := &sevenZipRun{ctx: ctx, name: name, cmd: cmd, out: out, stderr: stderr, stop: stop}
	if err := limitProcess(cmd.Process.Pid, sevenZipLimits(cpu)...); err != nil {
		r.kill()
		return nil, fmt.Errorf("%s: limiting it: %w", name, err)
	}
	return r, nil
}

// wait waits for the program to end, once, and returns how it ended; why is the first error
// line its standard output gave (a listing's), if any.
func (r *sevenZipRun) wait(why string) error {
	r.once.Do(func() {
		err := r.cmd.Wait()
		r.stop()
		if err == nil {
			return
		}
		if cerr := r.ctx.Err(); cerr != nil {
			r.err = cerr
			return
		}
		line := sevenZipErrorLine(r.stderr.Bytes())
		if line == "" {
			line = why
		}
		if line != "" {
			r.err = fmt.Errorf("%s: %w: %s", r.name, err, safeText(line))
		} else {
			r.err = fmt.Errorf("%s: %w", r.name, err)
		}
	})
	return r.err
}

// kill stops the program (its whole group) unless it ended, and waits for it.
func (r *sevenZipRun) kill() {
	r.stop() // cmd.Cancel kills the group, while Wait has not reaped it
	_ = r.wait("")
}

// sevenZipErrorLine is the first line of out that says what went wrong: an "ERROR:" line,
// else the first line with text.
func sevenZipErrorLine(out []byte) string {
	first := ""
	for line := range strings.SplitSeq(string(out), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "ERROR:") {
			return line
		}
		if first == "" && line != "" {
			first = line
		}
	}
	return first
}

// sevenZipItem is an entry of a listing, as 7-Zip printed it.
type sevenZipItem struct {
	path      string
	size      int64
	mode      fs.FileMode
	mtime     time.Time
	crc       uint32
	hasCRC    bool
	encrypted bool
	garbled   error // Why the entry cannot be used; it is left out
	inexact   bool  // Its name holds a carriage return, which 7-Zip may print otherwise than stored

	data bool // Its listing gives it data: a size, a CRC, a method or a block
}

// sevenZipHead is what a listing says besides its entries.
type sevenZipHead struct {
	solid   bool
	errs    []string // ERROR lines and the like, in its order
	entries bool     // The separator came
}

// parse7zListing reads a technical listing from r, handing each entry to each; it stops at
// the first error each returns.
func parse7zListing(r io.Reader, head *sevenZipHead, each func(sevenZipItem) error) error {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), sevenZipLineMax)
	sc.Split(scanLinesKeepCR)
	var cur *sevenZipItem
	var sizeSaid bool
	flush := func() error {
		if cur == nil {
			return nil
		}
		it := *cur
		cur = nil
		switch {
		case it.garbled != nil:
		case it.mode.IsDir() && it.data: // A folder with data is a file that says it is one
			it.garbled = errSevenZipDirData
		case !sizeSaid && !it.mode.IsDir():
			it.garbled = errSevenZipNotSaid
		}
		return each(it)
	}
	for sc.Scan() {
		line := sc.Text()
		if !head.entries {
			switch {
			case line == sevenZipSeparator:
				head.entries = true
			case line == "Solid = +":
				head.solid = true
			case strings.HasPrefix(line, "ERROR:"), strings.Contains(line, "Wrong password"):
				head.errs = append(head.errs, line)
			}
			continue
		}
		if line == "" {
			if err := flush(); err != nil {
				return err
			}
			continue
		}
		key, value, ok := strings.Cut(line, " =")
		value = strings.TrimPrefix(value, " ")
		if !ok {
			if cur == nil && (strings.HasPrefix(line, "ERROR") || strings.HasPrefix(line, "Errors:")) {
				head.errs = append(head.errs, line)
			}
			continue
		}
		if key == "Path" {
			if err := flush(); err != nil {
				return err
			}
			cur, sizeSaid = &sevenZipItem{path: value, mode: 0o644, inexact: strings.IndexByte(value, '\r') >= 0}, false
			continue
		}
		if cur == nil {
			continue
		}
		switch key {
		case "Size":
			if value == "" {
				continue // Not said: a folder's may not be; a file's is left out (flush)
			}
			n, err := strconv.ParseInt(value, 10, 64)
			if err != nil || n < 0 || n > 1<<62 {
				cur.garbled = fmt.Errorf("size %q: %w", value, errSevenZipGarbled)
			} else {
				cur.size = n
			}
			cur.data = cur.data || n != 0 || err != nil
			sizeSaid = true
		case "Modified":
			cur.mtime = parse7zTime(value)
		case "Attributes":
			cur.mode = parse7zAttributes(value)
		case "Folder":
			if value == "+" {
				cur.mode = fs.ModeDir | cur.mode.Perm() | 0o700
			}
		case "CRC":
			if value != "" {
				c, err := strconv.ParseUint(value, 16, 32)
				if err != nil {
					cur.garbled = fmt.Errorf("CRC %q: %w", value, errSevenZipGarbled)
				}
				cur.crc, cur.hasCRC = uint32(c), err == nil
				cur.data = true
			}
		case "Method", "Block":
			cur.data = cur.data || value != ""
		case "Encrypted":
			cur.encrypted = value == "+"
		}
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return errSevenZipLongLine
		}
		return err
	}
	return flush()
}

// scanLinesKeepCR is bufio.ScanLines without dropping a carriage return before the newline:
// a name that ends in one must not read as a name without it.
func scanLinesKeepCR(data []byte, atEOF bool) (advance int, token []byte, err error) {
	if i := bytes.IndexByte(data, '\n'); i >= 0 {
		return i + 1, data[:i], nil
	}
	if atEOF && len(data) > 0 {
		return len(data), data, nil
	}
	return 0, nil, nil
}

// parse7zTime reads a time 7-Zip printed in UTC ("2006-01-02 15:04:05.1234567") and
// gives it in time.Local, as a zip, a tar and the local filesystem give theirs, since the
// views write a time in its own location; zero when it is none. TZ=UTC0 stays: 7-Zip turns
// a time into local time by the offset in force now, not the one of that date, so a summer
// time read in winter would be an hour off.
func parse7zTime(s string) time.Time {
	for _, layout := range []string{"2006-01-02 15:04:05.999999999", "2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.ParseInLocation(layout, s, time.UTC); err == nil {
			return t.Local()
		}
	}
	return time.Time{}
}

// parse7zAttributes reads 7-Zip's attributes: Windows' letters ("D", "A", "R", "....A"),
// then, when the archive has them, Unix's mode as ls writes it ("drwxr-xr-x"); or a number
// ("0x81A48020"), whose high 16 bits are the Unix mode when bit 15 is set.
func parse7zAttributes(s string) fs.FileMode {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return 0o644
	}
	if hex, ok := strings.CutPrefix(fields[0], "0x"); ok {
		v, err := strconv.ParseUint(hex, 16, 32)
		if err != nil {
			return 0o644
		}
		if v&0x8000 != 0 {
			if m := modeOfUnix(uint32(v >> 16)); m.Perm() != 0 || m.Type() != 0 {
				return withPerm(m)
			}
		}
		return windowsMode(v&0x10 != 0, v&1 != 0)
	}
	for _, f := range fields[1:] {
		if m, ok := parseLsMode(f); ok {
			return withPerm(m)
		}
	}
	if m, ok := parseLsMode(fields[0]); ok && len(fields) == 1 {
		return withPerm(m)
	}
	return windowsMode(strings.Contains(fields[0], "D"), strings.Contains(fields[0], "R"))
}

// windowsMode is the mode of an entry with only Windows' attributes.
func windowsMode(dir, readOnly bool) fs.FileMode {
	m := fs.FileMode(0o644)
	if dir {
		m = fs.ModeDir | 0o755
	}
	if readOnly {
		m &^= 0o222
	}
	return m
}

// withPerm is m with permissions when it has none recorded.
func withPerm(m fs.FileMode) fs.FileMode {
	if m.Perm() == 0 && m&(fs.ModeSetuid|fs.ModeSetgid|fs.ModeSticky) == 0 {
		m |= 0o644
		if m.IsDir() {
			m |= 0o111
		}
	}
	return m
}

// parseLsMode reads a mode as ls writes it: a type letter and nine permission letters.
func parseLsMode(s string) (fs.FileMode, bool) {
	if len(s) != 10 {
		return 0, false
	}
	var m uint32
	switch s[0] {
	case '-':
		m = 0x8000
	case 'd':
		m = 0x4000
	case 'l':
		m = 0xa000
	case 'c':
		m = 0x2000
	case 'b':
		m = 0x6000
	case 'p':
		m = 0x1000
	case 's':
		m = 0xc000
	default:
		return 0, false
	}
	bits := [9]uint32{0o400, 0o200, 0o100, 0o040, 0o020, 0o010, 0o004, 0o002, 0o001}
	want := "rwxrwxrwx"
	for i := range 9 {
		c := s[1+i]
		switch {
		case c == '-':
		case c == want[i]:
			m |= bits[i]
		case i == 2 && (c == 's' || c == 'S'):
			m |= 0o4000 | bits[i]*b2u(c == 's')
		case i == 5 && (c == 's' || c == 'S'):
			m |= 0o2000 | bits[i]*b2u(c == 's')
		case i == 8 && (c == 't' || c == 'T'):
			m |= 0o1000 | bits[i]*b2u(c == 't')
		default:
			return 0, false
		}
	}
	return modeOfUnix(m), true
}

func b2u(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

// sevenZipMember is how a member of a 7z archive is asked for.
type sevenZipMember struct {
	path      string // Its name as listed, which 7-Zip is given
	crc       uint32
	hasCRC    bool
	encrypted bool
	why       error // Why it cannot be asked for (see the rules); nil when it can
}

// build7zIndex indexes the 7z archive f of size bytes through the program (see the rules).
func build7zIndex(ctx context.Context, f *os.File, size int64, prog progress) (*archiveIndex, error) {
	tool := sevenZipTool()
	if tool == "" {
		return nil, fmt.Errorf("a 7z archive %w", errSevenZipMissing)
	}
	prog.start(0, 0)
	ix := newArchiveIndex(sevenZipArchive, uncompressed, size)
	in := &indexer{ctx: ctx, prog: prog, ix: ix}
	var links []*archiveNode
	head, err := list7z(ctx, tool, f, 0, func(it sevenZipItem) error {
		if err := in.step(it.path); err != nil {
			return err
		}
		if ix.nodes+ix.garbled >= archiveIndexMax { // Entries left out count too: the listing is bounded
			return fmt.Errorf("%w: it holds more than %d entries", errIndexFull, archiveIndexMax)
		}
		if it.garbled != nil {
			ix.garbled++
			return nil
		}
		parts, ok := (&archiveIndex{format: sevenZipArchive}).split(it.path) // Counts nothing in ix
		m := &sevenZipMember{path: it.path, crc: it.crc, hasCRC: it.hasCRC, encrypted: it.encrypted}
		switch {
		case !ok:
		case it.inexact:
			m.why = errSevenZipInexact
		case strings.Join(parts, "/") != it.path:
			m.why = errSevenZipInexact
		case ix.lookup("/"+it.path) != nil:
			m.why = errSevenZipTwice
		}
		if ok && m.why != nil {
			if old := ix.lookup("/" + strings.Join(parts, "/")); old != nil && old.at.sz != nil && old.at.sz.why == nil {
				old.at.sz.why = errSevenZipTwice // Another entry cleans to its path: it cannot be told apart
			}
		}
		n := &archiveNode{mode: oneType(it.mode), size: it.size, mtime: it.mtime, at: memberAt{sz: m}}
		if !n.mode.IsRegular() && n.mode&fs.ModeSymlink == 0 {
			n.size = 0
		}
		if err := ix.add(it.path, n); err != nil {
			return err
		}
		if n.mode&fs.ModeSymlink != 0 && n.parent != nil {
			links = append(links, n)
		}
		return nil
	})
	if cerr := ctx.Err(); cerr != nil {
		return nil, cerr
	}
	if isCancel(err) {
		return nil, err
	}
	ix.solid = head.solid
	if err != nil {
		ix.stop = err
	}
	if ix.stop != nil && ix.nodes == 0 && !errors.Is(ix.stop, errIndexFull) {
		if errors.Is(ix.stop, errSevenZipLocked) {
			return nil, ix.stop
		}
		return nil, fmt.Errorf("not an archive Twin can read: %v", oneLine(ix.stop))
	}
	read, linkReads := 0, sevenZipLinkReads
	if head.solid {
		linkReads = sevenZipSolidLinkReads
	}
	for _, n := range links {
		if n.parent.children[n.name] != n {
			continue // Replaced since
		}
		if read >= linkReads || n.size > archiveLinkMax || n.size <= 0 {
			ix.noLink++
			continue
		}
		read++
		if err := in.step(n.at.sz.path); err != nil {
			return nil, err
		}
		target, err := read7zLink(ctx, tool, f, n)
		if isCancel(err) || ctx.Err() != nil {
			return nil, cmpErr(ctx.Err(), err)
		}
		if err != nil {
			ix.noLink++
			continue
		}
		n.link = target
		ix.mem += int64(len(target))
		n.size = 0 // A link has no size of its own, as in a zip's index
	}
	for _, n := range links {
		if n.link == "" {
			n.size = 0
		}
	}
	return ix, nil
}

// cmpErr is a, else b.
func cmpErr(a, b error) error {
	if a != nil {
		return a
	}
	return b
}

// read7zLink reads the target of the symlink n: its data.
func read7zLink(ctx context.Context, tool string, f *os.File, n *archiveNode) (string, error) {
	r, err := open7zData(ctx, tool, f, n.at.sz, n.size)
	if err != nil {
		return "", err
	}
	defer r.Close()
	b, err := io.ReadAll(io.LimitReader(r, archiveLinkMax+1))
	if err != nil {
		return "", err
	}
	if len(b) > archiveLinkMax || bytes.IndexByte(b, 0) >= 0 {
		return "", errors.New("its target is not one")
	}
	return string(b), nil
}

// list7z runs the listing of f through tool, under cpu seconds (0: sevenZipListCPU), handing
// each entry to each. It returns what the head said and why it ended early: an error of
// each (the program is killed), of the reading, or of the program; a listing with encrypted
// names is errSevenZipLocked.
func list7z(ctx context.Context, tool string, f *os.File, cpu uint64, each func(sevenZipItem) error) (sevenZipHead, error) {
	if cpu == 0 {
		cpu = sevenZipListCPU
	}
	var head sevenZipHead
	run, err := start7z(ctx, sevenZipListArgs(tool), f, cpu)
	if err != nil {
		return head, err
	}
	err = parse7zListing(run.out, &head, each)
	if err != nil {
		run.kill()
		return head, err
	}
	why := ""
	if len(head.errs) > 0 {
		why = head.errs[0]
	}
	werr := run.wait(why)
	for _, line := range append(head.errs, strings.Split(string(run.stderr.Bytes()), "\n")...) {
		if strings.HasPrefix(line, "ERROR:") && (strings.Contains(line, "encrypted archive") || strings.Contains(line, "Wrong password")) {
			return head, errSevenZipLocked
		}
	}
	if werr != nil {
		return head, werr
	}
	if !head.entries && len(head.errs) > 0 {
		return head, fmt.Errorf("%s: %s", run.name, safeText(head.errs[0]))
	}
	return head, nil
}

// open7zMember opens the member n of the 7z archive ra (the archive's open file) for
// reading, checked as the rules say.
func open7zMember(ctx context.Context, ra io.ReaderAt, n *archiveNode) (io.ReadCloser, error) {
	f, ok := ra.(*os.File)
	if !ok || n.at.sz == nil {
		return nil, errors.New("is not in a 7z archive Twin can hand to 7-Zip")
	}
	tool := ""
	if n.size > 0 {
		if tool = sevenZipTool(); tool == "" {
			return nil, errSevenZipMissing
		}
	}
	return open7zData(ctx, tool, f, n.at.sz, n.size)
}

// open7zData reads the data of m, size bytes, from the archive f through tool.
func open7zData(ctx context.Context, tool string, f *os.File, m *sevenZipMember, size int64) (io.ReadCloser, error) {
	switch {
	case m.encrypted:
		return nil, errMemberEncrypted
	case m.why != nil:
		return nil, m.why
	case size == 0: // Nothing to read: no run
		return &checkedMember{r: bytes.NewReader(nil), close: func() error { return nil }, crc: crc32.NewIEEE(), want: m.crc, check: m.hasCRC}, nil
	}
	run, err := start7z(ctx, sevenZipReadArgs(tool, m.path), f, sevenZipReadCPU)
	if err != nil {
		return nil, err
	}
	out := &sevenZipOutput{run: run}
	return &checkedMember{r: out, close: out.Close, size: size, crc: crc32.NewIEEE(), want: m.crc, check: m.hasCRC}, nil
}

// sevenZipOutput is a member's data as the program writes it: its end is the program's,
// and a program that failed ends it with its error rather than io.EOF.
type sevenZipOutput struct {
	run    *sevenZipRun
	closed bool
}

func (o *sevenZipOutput) Read(p []byte) (int, error) {
	if o.closed {
		return 0, os.ErrClosed
	}
	n, err := o.run.out.Read(p)
	if errors.Is(err, io.EOF) {
		if werr := o.run.wait(""); werr != nil {
			return n, werr
		}
	}
	return n, err
}

// Close kills the program if it is still running (Twin read what it wanted), and waits.
func (o *sevenZipOutput) Close() error {
	if !o.closed {
		o.closed = true
		o.run.kill()
	}
	return nil
}

// has7zMagic reports whether head starts as a 7z archive does.
func has7zMagic(head []byte) bool { return bytes.HasPrefix(head, []byte(sevenZipMagic)) }

// named7z reports whether name is a 7z archive's.
func named7z(name string) bool { return strings.EqualFold(filepath.Ext(name), ".7z") }
