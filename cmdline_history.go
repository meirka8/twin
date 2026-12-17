package main

// The command line's history: the lines run from it, kept in $XDG_STATE_HOME/twin/history,
// one per line, oldest first. It is not in state.json because a command may hold a secret:
// the file is the user's alone (its folder 0700, the file 0600, made so if it is not, and
// refused unless it is a regular file owned by the user with one name), and a line that starts
// with a space is never kept, as bash's ignorespace does.
//
// The rules:
//   - record runs in Update and only changes memory; save runs in a command and writes what
//     was recorded since, in the order it was recorded, so two commands that finish in any
//     order never swap two lines. A line save could not write goes back in the queue, in
//     order, for the next save.
//   - Every load and save happens under an flock on history.lock beside the file (lockFile,
//     as state.json does), waiting at most historyLockWait for it, so two Twins never lose
//     each other's lines: a save rereads the file, appends to it and takes what the other Twin
//     wrote into memory.
//   - Each line is one write of the line and its newline to a file opened O_APPEND; the file is
//     opened O_NOFOLLOW|O_NONBLOCK (a symlink is refused, a FIFO never blocks) and checked on
//     its descriptor before a byte is read or written.
//   - Only whole lines count: a last line without its newline (a write cut short by a crash)
//     is never shown, and a save cuts it off before appending, so a command cut in the middle
//     ("rm -rf /home/u/" of a longer path) never becomes an entry. A write that fails cuts the
//     file back to the size it had before it.
//   - The file is rewritten with its newest lines (through a temporary file in the same folder,
//     fsynced and renamed over it) when it is over the limit by a tenth, or over
//     historyTrimAt() bytes; a file over historyFileMax is read from its last historyFileMax
//     bytes, and trimmed at the next save.
//   - A file that cannot be read, or is not a history file (a symlink, another owner, another
//     kind of file, a NUL byte), is never written over: the store says so once, from load or
//     from the save that found it, and keeps the session's lines in memory only.
//   - Seeds (another program's history, 6.9) come before the lines in entries and are never
//     saved.
//
// A caller that moves through the history (Ctrl+Up/Down) takes entries() once when the
// moving starts and moves in that snapshot: a save can change the lines at any time.
//
// What a failure leaves: a failed append leaves the file as it was (cut back; if even that
// fails, the cut line is dropped by the next load and save). A failed rewrite leaves the old
// file whole (the rename is the only change), plus at worst a .history-* temporary file, which
// a later load removes once it is a minute old.

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

const (
	// defaultHistorySize is how many lines the history keeps when [shell] history_size is
	// not set; it is also what memory keeps when the size is 0 (no file).
	defaultHistorySize = 1000
	// maxHistorySize is the largest [shell] history_size.
	maxHistorySize = 100000
	// historyLineMax is the longest line kept, in bytes.
	historyLineMax = 64 << 10
	// historyTempPrefix starts the name of a rewrite's temporary file.
	historyTempPrefix = ".history-"
)

var (
	// historyFileMax is the most of the history file read, its last bytes; the file is
	// trimmed well below it. Tests make it smaller.
	historyFileMax int64 = 16 << 20
	// historyLockWait is how long a load or save waits for another Twin's lock.
	historyLockWait = 2 * time.Second
	// historyTempAge is how old a temporary file of a rewrite is before a load removes it.
	historyTempAge = time.Minute
	// historyWrite writes one line to the file; tests make it fail.
	historyWrite = func(f *os.File, b []byte) (int, error) { return f.Write(b) }
)

// historyTrimAt is the size over which a save rewrites the file: one more line still keeps it
// within historyFileMax.
func historyTrimAt() int64 { return historyFileMax - historyLineMax - 1 }

// errHistoryLine refuses a line the history cannot hold: it has a newline, a carriage
// return or a NUL, or it is longer than historyLineMax.
var errHistoryLine = errors.New("a command with a line break or a NUL byte, or over 64 KiB, cannot be kept in the history")

// errNotHistory marks a file that is not a history file, or cannot be read: it is left alone.
var errNotHistory = errors.New("left alone")

// historySize is how many lines the history file keeps.
func (c shellConfig) historySize() int {
	if c.HistorySize == nil {
		return defaultHistorySize
	}
	return *c.HistorySize
}

// checkHistorySize reports a [shell] history_size out of range.
func (c shellConfig) checkHistorySize() error {
	if n := c.HistorySize; n != nil && (*n < 0 || *n > maxHistorySize) {
		return fmt.Errorf("shell.history_size: %d is out of range; write a number from 0 to %d", *n, maxHistorySize)
	}
	return nil
}

// historyPath returns $XDG_STATE_HOME/twin/history, or ~/.local/state/twin/history.
func historyPath() (string, error) {
	dir, err := xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state"))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "twin", "history"), nil
}

// cmdHistory is the command line's history. It is shared between model copies, as a pointer:
// entries, record, seed and setLimit are for Update and never touch the disk; load and save
// do the I/O and run in a command.
type cmdHistory struct {
	path string // The history file

	ioMu sync.Mutex // Held by load and save, around the I/O, so they run one at a time

	mu      sync.Mutex // Guards what follows; never held during I/O, so Update never waits
	limit   int        // Lines the file keeps; 0 keeps no file
	lines   []string   // Oldest first, at most memoryLimit
	pending []string   // Recorded and not saved yet, oldest first
	seeds   []string   // Another program's history, before lines; never saved
	broken  error      // Why the file is left alone; nil while it is used
}

// newCmdHistory returns an empty history kept in the file at path, of at most limit lines
// (0 keeps no file). It does no I/O: load reads the file.
func newCmdHistory(path string, limit int) *cmdHistory {
	return &cmdHistory{path: path, limit: max(limit, 0)}
}

// memoryLimit is how many lines memory keeps. h.mu is held.
func (h *cmdHistory) memoryLimit() int {
	if h.limit == 0 {
		return defaultHistorySize
	}
	return h.limit
}

// setLimit makes the file keep n lines from the next save on (0: no file, and nothing
// recorded is written any more); memory keeps as many.
func (h *cmdHistory) setLimit(n int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.limit = max(n, 0)
	if h.limit == 0 {
		h.pending = nil
	}
	h.lines = keepLast(h.lines, h.memoryLimit())
	h.pending = keepLast(h.pending, h.memoryLimit())
	h.seeds = keepLast(h.seeds, h.memoryLimit())
}

// entries returns the history, oldest first: the seeds not among the lines, then the lines.
// The slice is the caller's.
func (h *cmdHistory) entries() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.seeds) == 0 {
		return slices.Clone(h.lines)
	}
	own := make(map[string]bool, len(h.lines))
	for _, line := range h.lines {
		own[line] = true
	}
	out := make([]string, 0, len(h.seeds)+len(h.lines))
	for _, line := range h.seeds {
		if !own[line] {
			out = append(out, line)
		}
	}
	return append(out, h.lines...)
}

// seed puts lines (oldest first) before the history, in place of the seeds before. They are
// shown and never saved; the lines record would not keep are left out.
func (h *cmdHistory) seed(lines []string) {
	var kept []string
	for _, line := range lines {
		if keepable(line) && historyLineOK(line) {
			kept = appendNew(kept, []string{line})
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seeds = keepLast(kept, h.memoryLimit())
}

// record adds line to the history in memory and queues it for save. It says whether it was
// added: a blank line, one that starts with a space and one equal to the last line are not.
// A line the file cannot hold is refused with errHistoryLine.
func (h *cmdHistory) record(line string) (bool, error) {
	if !keepable(line) {
		return false, nil
	}
	if !historyLineOK(line) {
		return false, errHistoryLine
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if n := len(h.lines); n > 0 && h.lines[n-1] == line {
		return false, nil
	}
	h.lines = keepLast(append(h.lines, line), h.memoryLimit())
	if h.limit > 0 && h.broken == nil {
		h.pending = keepLast(append(h.pending, line), h.memoryLimit())
	}
	return true, nil
}

// keepable says whether line is one to keep: not blank, not started with a space.
func keepable(line string) bool {
	return strings.TrimSpace(line) != "" && line[0] != ' '
}

// historyLineOK says whether line can be one line of the file.
func historyLineOK(line string) bool {
	return len(line) <= historyLineMax && !strings.ContainsAny(line, "\n\r\x00")
}

// load reads the history file into memory, ahead of the lines recorded since the store was
// made, and removes old temporary files of rewrites. A missing file is an empty history. A
// file that cannot be read or is not a history file returns the error, which the caller
// reports, and is left alone from then on; another error (the lock held too long) is
// returned and the next save tries again.
func (h *cmdHistory) load() error {
	h.ioMu.Lock()
	defer h.ioMu.Unlock()
	h.mu.Lock()
	limit := h.limit
	h.mu.Unlock()
	if limit == 0 {
		return nil
	}
	unlock, err := lockFile(h.path, historyLockWait)
	if err != nil {
		return h.failed("read", err)
	}
	defer unlock()
	cleanErr := removeOldTemps(filepath.Dir(h.path), time.Now())
	rd, f, err := readHistoryFile(h.path, os.O_RDONLY)
	if f != nil {
		f.Close()
	}
	if err != nil {
		return h.failed("read", err)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines = keepLast(appendNew(rd.lines, h.pending), h.memoryLimit())
	return cleanErr
}

// save appends the recorded lines to the history file, in order, skipping one equal to the
// line before it in the file; rewrites the file with its newest lines when it is over; and
// takes into memory what another Twin wrote. An error is returned once for a file that is not
// a history file (then left alone); another error every time, and the lines not written wait
// for the next save.
func (h *cmdHistory) save() error {
	h.ioMu.Lock()
	defer h.ioMu.Unlock()
	h.mu.Lock()
	batch, limit, broken := h.pending, h.limit, h.broken
	h.pending = nil
	h.mu.Unlock()
	if broken != nil || limit == 0 || len(batch) == 0 {
		return nil
	}
	unlock, err := lockFile(h.path, historyLockWait)
	if err != nil {
		h.requeue(batch)
		return h.failed("save", err)
	}
	defer unlock()
	rd, f, err := readHistoryFile(h.path, os.O_RDWR|os.O_APPEND|os.O_CREATE)
	if err != nil {
		if f != nil {
			f.Close()
		}
		h.requeue(batch)
		return h.failed("save", err)
	}
	lines, size, done, err := appendHistory(f, rd, batch)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		h.requeue(batch[done:])
		return fmt.Errorf("save the command history %s: %w", h.path, err)
	}
	var trimErr error
	if len(lines) > limit+limit/10+1 || size > historyTrimAt() {
		lines = keepBytes(keepLast(lines, limit), historyTrimAt()*9/10)
		if err := rewriteHistory(h.path, lines); err != nil {
			trimErr = fmt.Errorf("trim the command history %s: %w", h.path, err)
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.lines = keepLast(appendNew(lines, h.pending), h.memoryLimit())
	return trimErr
}

// failed returns err from doing what to the file. A file that is not a history file is left
// alone from then on, and said once.
func (h *cmdHistory) failed(what string, err error) error {
	if !errors.Is(err, errNotHistory) && !errors.Is(err, errLockFile) {
		return fmt.Errorf("%s the command history: %w", what, err)
	}
	err = fmt.Errorf("command history: %w; it is kept for this session only", err)
	h.mu.Lock()
	defer h.mu.Unlock()
	h.pending = nil
	if h.broken != nil {
		return nil // Said already
	}
	h.broken = err
	return err
}

// requeue puts lines back in front of the queue, for the next save.
func (h *cmdHistory) requeue(lines []string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.broken != nil || h.limit == 0 {
		return
	}
	h.pending = keepLast(append(slices.Clone(lines), h.pending...), h.memoryLimit())
}

// appendNew returns lines followed by the newer ones, skipping each one equal to the line
// before it.
func appendNew(lines, newer []string) []string {
	for _, line := range newer {
		if n := len(lines); n == 0 || lines[n-1] != line {
			lines = append(lines, line)
		}
	}
	return lines
}

// keepLast returns the last n lines of lines.
func keepLast(lines []string, n int) []string {
	if len(lines) <= n {
		return lines
	}
	return slices.Clone(lines[len(lines)-n:])
}

// keepBytes returns the newest lines that, each with its newline, fit in n bytes.
func keepBytes(lines []string, n int64) []string {
	var size int64
	for i := len(lines) - 1; i >= 0; i-- {
		size += int64(len(lines[i])) + 1
		if size > n {
			return lines[i+1:]
		}
	}
	return lines
}

// historyRead is what readHistoryFile found.
type historyRead struct {
	lines []string // The whole lines, oldest first
	size  int64    // The file's size
	end   int64    // Where the last whole line ends; below size when a cut line follows
}

// readHistoryFile opens the history file at path with flag (plus O_NOFOLLOW, O_NONBLOCK and
// O_CLOEXEC; with O_CREATE a new file is 0600), checks it is a history file and reads its
// whole lines, from its last historyFileMax bytes. A missing file opened without O_CREATE is
// no lines and no file. The file is returned open whenever it was opened; the caller closes
// it. An error wrapping errNotHistory is a file to leave alone.
func readHistoryFile(path string, flag int) (historyRead, *os.File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return historyRead{}, nil, err
	}
	f, err := os.OpenFile(path, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0o600)
	switch {
	case errors.Is(err, unix.ELOOP):
		return historyRead{}, nil, fmt.Errorf("%s is a symbolic link: %w", path, errNotHistory)
	case errors.Is(err, os.ErrNotExist) && flag&os.O_CREATE == 0:
		return historyRead{}, nil, nil
	case errors.Is(err, os.ErrPermission):
		return historyRead{}, nil, fmt.Errorf("%w: %w", err, errNotHistory)
	case err != nil:
		return historyRead{}, nil, err
	}
	size, err := checkHistoryFile(f)
	if err != nil {
		return historyRead{}, f, fmt.Errorf("%s: %w", path, err)
	}
	// A file over historyFileMax is read from its last historyFileMax bytes, plus the byte
	// before them, which says whether they start a line.
	start := max(size-historyFileMax-1, 0)
	data, err := io.ReadAll(io.NewSectionReader(f, start, size-start))
	if err != nil {
		return historyRead{}, f, fmt.Errorf("read %s: %w", path, err)
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return historyRead{}, f, fmt.Errorf("%s holds a NUL byte, not a history file: %w", path, errNotHistory)
	}
	base := start
	if start > 0 { // Read from the middle of a line, or from the end of one: drop up to its end
		i := bytes.IndexByte(data, '\n')
		if i < 0 {
			return historyRead{}, f, fmt.Errorf("%s has no line break in its last %d MiB, not a history file: %w",
				path, historyFileMax>>20, errNotHistory)
		}
		data, base = data[i+1:], start+int64(i)+1
	}
	whole := bytes.LastIndexByte(data, '\n') + 1
	return historyRead{lines: parseHistory(data[:whole]), size: size, end: base + int64(whole)}, f, nil
}

// checkHistoryFile refuses a file that is not a regular file owned by the user with one name,
// makes it 0600 if others may read it, and returns its size. It goes by f.Stat, not f.Fd,
// which would make the file blocking.
func checkHistoryFile(f *os.File) (int64, error) {
	info, err := f.Stat()
	if err != nil {
		return 0, err
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	switch {
	case !info.Mode().IsRegular():
		return 0, fmt.Errorf("not a regular file: %w", errNotHistory)
	case !ok || st.Uid != uint32(os.Geteuid()):
		return 0, fmt.Errorf("another user's file: %w", errNotHistory)
	case st.Nlink != 1:
		return 0, fmt.Errorf("has other hard links: %w", errNotHistory)
	}
	if info.Mode().Perm()&0o077 != 0 {
		if err := f.Chmod(0o600); err != nil {
			return 0, fmt.Errorf("make it private: %w: %w", err, errNotHistory)
		}
	}
	return info.Size(), nil
}

// parseHistory splits a history file into its lines, without empty ones. Bytes that are not
// UTF-8 stay as they are.
func parseHistory(data []byte) []string {
	var lines []string
	for line := range bytes.SplitSeq(data, []byte{'\n'}) {
		if len(line) > 0 {
			lines = append(lines, string(line))
		}
	}
	return lines
}

// appendHistory cuts off a cut last line, then writes each line of batch to f (opened
// O_APPEND) as one write, skipping one equal to the line before it. It returns the file's
// lines and size after it and how many lines of batch it is done with. A write that fails
// is cut back off the file.
func appendHistory(f *os.File, rd historyRead, batch []string) (lines []string, size int64, done int, err error) {
	lines = rd.lines
	if rd.end < rd.size {
		if err := f.Truncate(rd.end); err != nil {
			return lines, rd.size, 0, fmt.Errorf("cut off its cut last line: %w", err)
		}
	}
	for i, line := range batch {
		if n := len(lines); n > 0 && lines[n-1] == line {
			continue
		}
		info, err := f.Stat() // The size now, under the lock
		if err != nil {
			return lines, size, i, err
		}
		size = info.Size()
		buf := append([]byte(line), '\n')
		n, err := historyWrite(f, buf)
		if err == nil && n != len(buf) {
			err = io.ErrShortWrite
		}
		if err != nil {
			if cutErr := f.Truncate(size); cutErr != nil {
				err = errors.Join(err, fmt.Errorf("cut back what was written: %w", cutErr))
			}
			return lines, size, i, err
		}
		lines = append(lines, line)
	}
	info, err := f.Stat()
	if err != nil {
		return lines, 0, len(batch), err
	}
	return lines, info.Size(), len(batch), nil
}

// rewriteHistory replaces the file at path with lines, through a temporary file in its
// folder that is fsynced before the rename, so the file is never half written. The rename
// replaces the name itself, never what a symlink there points at.
func rewriteHistory(path string, lines []string) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, historyTempPrefix+"*") // 0600
	if err != nil {
		return err
	}
	var buf bytes.Buffer
	for _, line := range lines {
		buf.WriteString(line)
		buf.WriteByte('\n')
	}
	_, err = f.Write(buf.Bytes())
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		if rmErr := os.Remove(f.Name()); rmErr != nil {
			err = errors.Join(err, rmErr)
		}
		return err
	}
	return syncDir(dir)
}

// syncDir fsyncs the folder dir, so a rename in it is on disk.
func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}

// removeOldTemps removes the temporary files of rewrites in dir older than historyTempAge
// (left by a Twin that stopped in the middle of one): regular files of the user's named
// .history-*, looked at and removed relative to the folder, never through a symbolic link.
func removeOldTemps(dir string, now time.Time) error {
	d, err := os.OpenFile(dir, os.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return fmt.Errorf("remove old temporary files: %w", err)
	}
	defer d.Close()
	names, err := d.Readdirnames(-1)
	if err != nil {
		return fmt.Errorf("remove old temporary files in %s: %w", dir, err)
	}
	fd := int(d.Fd())
	var errs []error
	for _, name := range names {
		if !strings.HasPrefix(name, historyTempPrefix) {
			continue
		}
		var st unix.Stat_t
		if err := unix.Fstatat(fd, name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
			continue // Gone already
		}
		if st.Mode&unix.S_IFMT != unix.S_IFREG || st.Uid != uint32(os.Geteuid()) ||
			now.Sub(time.Unix(st.Mtim.Unix())) < historyTempAge {
			continue
		}
		if err := unix.Unlinkat(fd, name, 0); err != nil && !errors.Is(err, unix.ENOENT) {
			errs = append(errs, fmt.Errorf("remove %s: %w", filepath.Join(dir, name), err))
		}
	}
	return errors.Join(errs...)
}
