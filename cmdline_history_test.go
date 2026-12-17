package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// historyIn returns the path of a history file in a folder of dir that does not exist yet.
func historyIn(t *testing.T) string {
	t.Helper()
	return filepath.Join(t.TempDir(), "state", "twin", "history")
}

// recordAndSave records each line in h and saves after each one.
func recordAndSave(t *testing.T, h *cmdHistory, lines ...string) {
	t.Helper()
	for _, line := range lines {
		if _, err := h.record(line); err != nil {
			t.Fatalf("record %q: %v", line, err)
		}
		if err := h.save(); err != nil {
			t.Fatalf("save %q: %v", line, err)
		}
	}
}

// loadedHistory returns a store on path with its file loaded.
func loadedHistory(t *testing.T, path string, limit int) *cmdHistory {
	t.Helper()
	h := newCmdHistory(path, limit)
	if err := h.load(); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestHistoryPath(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", "/xdg/state")
	if got, err := historyPath(); err != nil || got != "/xdg/state/twin/history" {
		t.Fatalf("historyPath() = %q, %v", got, err)
	}
}

func TestHistoryFileIsPrivate(t *testing.T) {
	path := historyIn(t)
	h := loadedHistory(t, path, 10)
	recordAndSave(t, h, "echo secret")
	if got := readFile(t, path); got != "echo secret\n" {
		t.Fatalf("file = %q", got)
	}
	for p, want := range map[string]os.FileMode{path: 0o600, filepath.Dir(path): 0o700 | os.ModeDir, path + ".lock": 0o600} {
		info, err := os.Lstat(p)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode() != want {
			t.Errorf("%s: mode %v, want %v", p, info.Mode(), want)
		}
	}
}

func TestHistoryKeepsLinesInOrder(t *testing.T) {
	path := historyIn(t)
	h := loadedHistory(t, path, 10)
	for _, line := range []string{"ls", "make test", "git status"} {
		if ok, err := h.record(line); !ok || err != nil {
			t.Fatalf("record %q = %v, %v", line, ok, err)
		}
	}
	if got := h.entries(); !slices.Equal(got, []string{"ls", "make test", "git status"}) {
		t.Fatalf("entries before save = %q", got)
	}
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "ls\nmake test\ngit status\n" {
		t.Fatalf("file = %q", got)
	}
	if got := loadedHistory(t, path, 10).entries(); !slices.Equal(got, []string{"ls", "make test", "git status"}) {
		t.Fatalf("entries read back = %q", got)
	}
}

func TestHistorySkipsSpaceBlankAndRepeat(t *testing.T) {
	path := historyIn(t)
	h := loadedHistory(t, path, 10)
	for _, c := range []struct {
		line string
		kept bool
	}{
		{"ls", true},
		{" export TOKEN=x", false},
		{"", false},
		{"   ", false},
		{"ls", false},
		{"pwd", true},
		{"ls", true},
	} {
		ok, err := h.record(c.line)
		if err != nil || ok != c.kept {
			t.Errorf("record %q = %v, %v; want %v", c.line, ok, err, c.kept)
		}
	}
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "ls\npwd\nls\n" {
		t.Fatalf("file = %q", got)
	}
}

func TestHistoryRefusesLineBreaksAndNUL(t *testing.T) {
	path := historyIn(t)
	h := loadedHistory(t, path, 10)
	for _, line := range []string{"echo a\necho b", "echo a\rb", "a\x00b", strings.Repeat("x", historyLineMax+1)} {
		if ok, err := h.record(line); ok || !errors.Is(err, errHistoryLine) {
			t.Errorf("record %.20q = %v, %v; want errHistoryLine", line, ok, err)
		}
	}
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	if len(h.entries()) != 0 {
		t.Fatalf("entries = %q", h.entries())
	}
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a file was written: %v", err)
	}
}

func TestHistoryKeepsBytesThatAreNotUTF8(t *testing.T) {
	path := historyIn(t)
	line := "cat caf\xe9 \xff\xfe \u202e"
	recordAndSave(t, loadedHistory(t, path, 10), line)
	if got := loadedHistory(t, path, 10).entries(); !slices.Equal(got, []string{line}) {
		t.Fatalf("entries = %q, want %q", got, line)
	}
}

func TestHistoryTrimsToTheLimit(t *testing.T) {
	path := historyIn(t)
	h := loadedHistory(t, path, 3)
	recordAndSave(t, h, "1", "2", "3", "4")
	if got := readFile(t, path); got != "1\n2\n3\n4\n" {
		t.Fatalf("within the slack (3 + 3/10 + 1), file = %q", got)
	}
	if got := h.entries(); !slices.Equal(got, []string{"2", "3", "4"}) {
		t.Fatalf("entries within the slack = %q", got)
	}
	recordAndSave(t, h, "5")
	if got := readFile(t, path); got != "3\n4\n5\n" {
		t.Fatalf("over the limit, file = %q", got)
	}
	if got := h.entries(); !slices.Equal(got, []string{"3", "4", "5"}) {
		t.Fatalf("entries = %q", got)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("rewritten file: %v, %v", info, err)
	}
	leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".history-*"))
	if len(leftovers) != 0 {
		t.Fatalf("temporary files left: %q", leftovers)
	}
	// A smaller limit at the next start shows only the newest lines.
	if got := loadedHistory(t, path, 2).entries(); !slices.Equal(got, []string{"4", "5"}) {
		t.Fatalf("entries with limit 2 = %q", got)
	}
}

func TestHistoryTrimFailureLeavesTheFile(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes in a read-only folder")
	}
	path := historyIn(t)
	h := loadedHistory(t, path, 2)
	recordAndSave(t, h, "1", "2", "3")
	dir := filepath.Dir(path)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if _, err := h.record("4"); err != nil {
		t.Fatal(err)
	}
	// The append works (the file is writable); the rewrite cannot make its temporary file.
	if err := h.save(); err == nil || !strings.Contains(err.Error(), "trim") {
		t.Fatalf("save = %v, want a trim error", err)
	}
	if got := readFile(t, path); got != "1\n2\n3\n4\n" {
		t.Fatalf("file = %q, want it whole", got)
	}
	if got := h.entries(); !slices.Equal(got, []string{"3", "4"}) {
		t.Fatalf("entries = %q", got)
	}
}

func TestHistoryTwoWritersKeepEachOthersLines(t *testing.T) {
	path := historyIn(t)
	a := loadedHistory(t, path, 100)
	b := loadedHistory(t, path, 100)
	recordAndSave(t, a, "from a 1")
	recordAndSave(t, b, "from b 1")
	recordAndSave(t, a, "from a 2")
	if got := readFile(t, path); got != "from a 1\nfrom b 1\nfrom a 2\n" {
		t.Fatalf("file = %q", got)
	}
	// Each save takes in what the other wrote.
	if got := a.entries(); !slices.Equal(got, []string{"from a 1", "from b 1", "from a 2"}) {
		t.Fatalf("a's entries = %q", got)
	}
	// A line equal to the file's last line, written by the other, is not written again.
	recordAndSave(t, b, "from a 2")
	if got := readFile(t, path); got != "from a 1\nfrom b 1\nfrom a 2\n" {
		t.Fatalf("file after a repeat = %q", got)
	}
}

func TestHistoryWritersAtOnce(t *testing.T) {
	path := historyIn(t)
	const each = 40
	limit := 2*each - 10 // So the writers trim while the other appends
	stores := []*cmdHistory{loadedHistory(t, path, limit), loadedHistory(t, path, limit)}
	var wg sync.WaitGroup
	errs := make(chan error, 2*each)
	for i, h := range stores {
		wg.Go(func() {
			for n := range each {
				if _, err := h.record(fmt.Sprintf("writer %d line %d", i, n)); err != nil {
					errs <- err
				}
				if err := h.save(); err != nil {
					errs <- err
				}
			}
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSuffix(readFile(t, path), "\n"), "\n")
	if len(lines) < limit || len(lines) > limit+limit/10+1 {
		t.Fatalf("%d lines, want %d to %d: %q", len(lines), limit, limit+limit/10+1, lines)
	}
	next := []int{0, 0} // Each writer's lines stay in its order
	seen := map[int]int{}
	for _, line := range lines {
		var w, n int
		if _, err := fmt.Sscanf(line, "writer %d line %d", &w, &n); err != nil {
			t.Fatalf("line %q is not whole: %v", line, err)
		}
		if seen[w] > 0 && n <= next[w] {
			t.Fatalf("writer %d's lines out of order: %q", w, lines)
		}
		next[w], seen[w] = n, seen[w]+1
	}
	// Both writers' last lines made it.
	for w := range 2 {
		if !slices.Contains(lines, fmt.Sprintf("writer %d line %d", w, each-1)) {
			t.Fatalf("writer %d's last line missing: %q", w, lines)
		}
	}
}

func TestHistoryRecordedBeforeLoad(t *testing.T) {
	path := historyIn(t)
	recordAndSave(t, loadedHistory(t, path, 10), "old")
	h := newCmdHistory(path, 10)
	if _, err := h.record("new"); err != nil {
		t.Fatal(err)
	}
	if err := h.load(); err != nil {
		t.Fatal(err)
	}
	if got := h.entries(); !slices.Equal(got, []string{"old", "new"}) {
		t.Fatalf("entries = %q", got)
	}
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "old\nnew\n" {
		t.Fatalf("file = %q", got)
	}
}

// TestHistoryDropsACutLine checks a last line without its newline (a write cut short) is
// never an entry, and is cut off before the next line is written.
func TestHistoryDropsACutLine(t *testing.T) {
	path := historyIn(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, "a\n\nrm -rf /home/u/")
	h := loadedHistory(t, path, 10)
	if got := h.entries(); !slices.Equal(got, []string{"a"}) {
		t.Fatalf("entries = %q", got)
	}
	recordAndSave(t, h, "c")
	if got := readFile(t, path); got != "a\n\nc\n" {
		t.Fatalf("file = %q", got)
	}
}

func TestHistorySizeZeroKeepsNoFile(t *testing.T) {
	path := historyIn(t)
	h := loadedHistory(t, path, 0)
	recordAndSave(t, h, "ls", "pwd")
	if got := h.entries(); !slices.Equal(got, []string{"ls", "pwd"}) {
		t.Fatalf("entries = %q", got)
	}
	if _, err := os.Lstat(filepath.Dir(path)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("something was written: %v", err)
	}
}

// TestHistoryLeavesBadFilesAlone checks every file that is not a history file: it is
// reported once, never written, and the session's lines stay in memory.
func TestHistoryLeavesBadFilesAlone(t *testing.T) {
	for _, c := range []struct {
		name string
		make func(t *testing.T, path string) (check func(t *testing.T))
		want string
	}{
		{"symlink", func(t *testing.T, path string) func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "elsewhere")
			mustWrite(t, target, "keep\n")
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			return func(t *testing.T) {
				if got := readFile(t, target); got != "keep\n" {
					t.Errorf("target = %q", got)
				}
				if info, err := os.Lstat(path); err != nil || info.Mode()&os.ModeSymlink == 0 {
					t.Errorf("link replaced: %v, %v", info, err)
				}
			}
		}, "symbolic link"},
		{"dangling symlink", func(t *testing.T, path string) func(t *testing.T) {
			target := filepath.Join(t.TempDir(), "absent")
			if err := os.Symlink(target, path); err != nil {
				t.Fatal(err)
			}
			return func(t *testing.T) {
				if _, err := os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("created through the link: %v", err)
				}
			}
		}, "symbolic link"},
		{"hard link", func(t *testing.T, path string) func(t *testing.T) {
			other := filepath.Join(filepath.Dir(path), "other")
			mustWrite(t, other, "keep\n")
			if err := os.Link(other, path); err != nil {
				t.Fatal(err)
			}
			return func(t *testing.T) {
				if got := readFile(t, other); got != "keep\n" {
					t.Errorf("other name = %q", got)
				}
			}
		}, "hard links"},
		{"fifo", func(t *testing.T, path string) func(t *testing.T) {
			if err := syscall.Mkfifo(path, 0o600); err != nil {
				t.Fatal(err)
			}
			return func(*testing.T) {}
		}, "not a regular file"},
		{"directory", func(t *testing.T, path string) func(t *testing.T) {
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			return func(*testing.T) {}
		}, "not a regular file"},
		{"NUL byte", func(t *testing.T, path string) func(t *testing.T) {
			mustWrite(t, path, "ls\n\x00\x01binary")
			return func(t *testing.T) {
				if got := readFile(t, path); got != "ls\n\x00\x01binary" {
					t.Errorf("file = %q", got)
				}
			}
		}, "NUL"},
		{"unreadable", func(t *testing.T, path string) func(t *testing.T) {
			if os.Geteuid() == 0 {
				t.Skip("root reads a 0000 file")
			}
			mustWrite(t, path, "ls\n")
			if err := os.Chmod(path, 0); err != nil {
				t.Fatal(err)
			}
			return func(t *testing.T) {
				_ = os.Chmod(path, 0o600)
				if got := readFile(t, path); got != "ls\n" {
					t.Errorf("file = %q", got)
				}
			}
		}, "permission denied"},
	} {
		t.Run(c.name, func(t *testing.T) {
			path := historyIn(t)
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			check := c.make(t, path)
			h := newCmdHistory(path, 10)
			err := h.load()
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("load = %v, want %q", err, c.want)
			}
			recordAndSave(t, h, "echo one", "echo two") // Said once: save returns nil
			if got := h.entries(); !slices.Equal(got, []string{"echo one", "echo two"}) {
				t.Errorf("entries = %q", got)
			}
			check(t)

			// Found by a save rather than at load: said once, by that save.
			h = loadedHistoryAfter(t, path, c.name)
			if h == nil {
				return
			}
			if _, err := h.record("echo three"); err != nil {
				t.Fatal(err)
			}
			if err := h.save(); err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("save = %v, want %q", err, c.want)
			}
			recordAndSave(t, h, "echo four")
			check(t)
		})
	}
}

// loadedHistoryAfter returns, for the kinds of bad file a save can find (the file was
// replaced after a good load), a store loaded before the bad file appeared; nil for the
// others.
func loadedHistoryAfter(t *testing.T, path, kind string) *cmdHistory {
	t.Helper()
	if kind != "symlink" && kind != "NUL byte" {
		return nil
	}
	saved := path + ".aside"
	if err := os.Rename(path, saved); err != nil {
		t.Fatal(err)
	}
	h := loadedHistory(t, path, 10)
	if err := os.Rename(saved, path); err != nil {
		t.Fatal(err)
	}
	return h
}

func TestShellHistorySizeConfig(t *testing.T) {
	for _, c := range []struct {
		toml string
		want int
		err  string
	}{
		{"", defaultHistorySize, ""},
		{"[shell]\nhistory_size = 0\n", 0, ""},
		{"[shell]\nhistory_size = 50\n", 50, ""},
		{"[shell]\nhistory_size = -1\n", 0, "shell.history_size: -1 is out of range"},
		{fmt.Sprintf("[shell]\nhistory_size = %d\n", maxHistorySize+1), 0, "out of range"},
	} {
		path := filepath.Join(t.TempDir(), "config.toml")
		mustWrite(t, path, c.toml)
		cfg, _, err := loadConfig(path)
		if c.err != "" {
			if err == nil || !strings.Contains(err.Error(), c.err) {
				t.Errorf("%q: err = %v, want %q", c.toml, err, c.err)
			}
			continue
		}
		if err != nil {
			t.Errorf("%q: %v", c.toml, err)
		} else if got := cfg.Shell.historySize(); got != c.want {
			t.Errorf("%q: history size %d, want %d", c.toml, got, c.want)
		}
	}
}

// smallHistoryFiles makes historyFileMax 256 KiB for the test.
func smallHistoryFiles(t *testing.T) {
	t.Helper()
	old := historyFileMax
	historyFileMax = 256 << 10
	t.Cleanup(func() { historyFileMax = old })
}

// historyLines returns n lines "line N" padded to width bytes, from first on.
func historyLines(first, n, width int) []string {
	lines := make([]string, n)
	for i := range lines {
		line := fmt.Sprintf("line %d ", first+i)
		lines[i] = line + strings.Repeat("x", max(width-len(line), 0))
	}
	return lines
}

// checkWholeLines fails unless the file at path is whole numbered lines, in order, ending with
// last.
func checkWholeLines(t *testing.T, path, last string) []string {
	t.Helper()
	data := readFile(t, path)
	if !strings.HasSuffix(data, "\n") {
		t.Fatalf("file does not end in a newline")
	}
	lines := strings.Split(strings.TrimSuffix(data, "\n"), "\n")
	prev := -1
	for _, line := range lines {
		var n int
		if _, err := fmt.Sscanf(line, "line %d ", &n); err != nil || n <= prev {
			t.Fatalf("line %.30q is not whole or not in order", line)
		}
		prev = n
	}
	if lines[len(lines)-1] != last {
		t.Fatalf("last line %.30q, want %.30q", lines[len(lines)-1], last)
	}
	return lines
}

func TestHistoryReadsTheTailOfAnOversizedFile(t *testing.T) {
	smallHistoryFiles(t)
	path := historyIn(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	all := historyLines(0, 400, 1000) // About 400 KiB, over the 256 KiB read
	mustWrite(t, path, strings.Join(all, "\n")+"\n")
	h := loadedHistory(t, path, maxHistorySize)
	got := h.entries()
	if len(got) == 0 || len(got) > 262 || got[len(got)-1] != all[len(all)-1] || !slices.Contains(all, got[0]) {
		t.Fatalf("%d entries from %.20q to %.20q", len(got), got[0], got[len(got)-1])
	}
	// The next save trims it by size.
	recordAndSave(t, h, historyLines(400, 1, 1000)[0])
	if info, err := os.Stat(path); err != nil || info.Size() > historyTrimAt()*9/10 {
		t.Fatalf("after a save: %v, %v; want at most %d bytes", info, err, historyTrimAt()*9/10)
	}
	checkWholeLines(t, path, historyLines(400, 1, 1000)[0])
}

func TestHistoryTailKeepsALineThatStartsTheWindow(t *testing.T) {
	old := historyFileMax
	historyFileMax = 30
	t.Cleanup(func() { historyFileMax = old })
	path := historyIn(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, "L00000001\nL00000002\nL00000003\nL00000004\nL00000005\n")
	h := loadedHistory(t, path, maxHistorySize)
	if got, want := h.entries(), []string{"L00000003", "L00000004", "L00000005"}; !slices.Equal(got, want) {
		t.Fatalf("entries = %q, want %q", got, want)
	}
}

func TestHistoryTrimsBySize(t *testing.T) {
	smallHistoryFiles(t)
	path := historyIn(t)
	h := loadedHistory(t, path, maxHistorySize)
	lines := historyLines(0, 300, 1000)
	var biggest int64
	for _, line := range lines {
		recordAndSave(t, h, line)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		biggest = max(biggest, info.Size())
	}
	if biggest > historyFileMax {
		t.Fatalf("the file grew to %d bytes, over %d", biggest, historyFileMax)
	}
	kept := checkWholeLines(t, path, lines[len(lines)-1])
	if len(kept) >= len(lines) {
		t.Fatalf("not trimmed: %d lines", len(kept))
	}
}

func TestHistoryRefusesAnOversizedFileWithoutLines(t *testing.T) {
	smallHistoryFiles(t)
	path := historyIn(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, path, "ls\n"+strings.Repeat("x", int(historyFileMax)+10))
	before := readFile(t, path)
	h := newCmdHistory(path, 10)
	if err := h.load(); err == nil || !strings.Contains(err.Error(), "no line break") {
		t.Fatalf("load = %v", err)
	}
	recordAndSave(t, h, "pwd")
	if readFile(t, path) != before {
		t.Fatal("the file was written")
	}
}

// failWrites makes the history's writes write half of what they get and fail with err, from
// the write numbered from (0 is the first) on.
func failWrites(t *testing.T, from int, err error) {
	t.Helper()
	old := historyWrite
	n := 0
	historyWrite = func(f *os.File, b []byte) (int, error) {
		n++
		if n <= from {
			return f.Write(b)
		}
		w, _ := f.Write(b[:len(b)/2])
		return w, err
	}
	t.Cleanup(func() { historyWrite = old })
}

func TestHistoryWriteFailureCutsBackAndRetries(t *testing.T) {
	path := historyIn(t)
	h := loadedHistory(t, path, 10)
	recordAndSave(t, h, "ls")
	failWrites(t, 1, syscall.ENOSPC) // The second line of the next batch fails
	for _, line := range []string{"echo one", "rm -rf /home/u/projects", "echo three"} {
		if _, err := h.record(line); err != nil {
			t.Fatal(err)
		}
	}
	if err := h.save(); !errors.Is(err, syscall.ENOSPC) {
		t.Fatalf("save = %v, want ENOSPC", err)
	}
	if got := readFile(t, path); got != "ls\necho one\n" {
		t.Fatalf("file = %q, want no part of a line", got)
	}
	if got := h.entries(); !slices.Equal(got, []string{"ls", "echo one", "rm -rf /home/u/projects", "echo three"}) {
		t.Fatalf("entries = %q", got)
	}
	// Recorded after the failure, saved after the lines that waited.
	if _, err := h.record("echo four"); err != nil {
		t.Fatal(err)
	}
	historyWrite = func(f *os.File, b []byte) (int, error) { return f.Write(b) }
	if err := h.save(); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "ls\necho one\nrm -rf /home/u/projects\necho three\necho four\n" {
		t.Fatalf("file = %q", got)
	}
}

func TestHistoryWaitsBoundedlyForTheLock(t *testing.T) {
	old := historyLockWait
	historyLockWait = 30 * time.Millisecond
	t.Cleanup(func() { historyLockWait = old })
	path := historyIn(t)
	h := loadedHistory(t, path, 10)
	recordAndSave(t, h, "ls")

	unlock, err := lockState(path) // Another Twin holds it
	if err != nil {
		t.Fatal(err)
	}
	if err := newCmdHistory(path, 10).load(); err == nil || !strings.Contains(err.Error(), "held it") {
		t.Fatalf("load = %v, want the lock held", err)
	}
	if _, err := h.record("pwd"); err != nil {
		t.Fatal(err)
	}
	if err := h.save(); err == nil || !strings.Contains(err.Error(), "held it") {
		t.Fatalf("save = %v, want the lock held", err)
	}
	unlock()
	if err := h.save(); err != nil { // The line that waited, with nothing new recorded
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "ls\npwd\n" {
		t.Fatalf("file = %q", got)
	}
}

func TestHistoryRefusesASymlinkedLockFile(t *testing.T) {
	path := historyIn(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(t.TempDir(), "target")
	mustWrite(t, target, "keep")
	if err := os.Symlink(target, path+".lock"); err != nil {
		t.Fatal(err)
	}
	h := newCmdHistory(path, 10)
	if err := h.load(); !errors.Is(err, errLockFile) {
		t.Fatalf("load = %v, want errLockFile", err)
	}
	recordAndSave(t, h, "ls") // Said once
	if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("history written: %v", err)
	}
	if readFile(t, target) != "keep" {
		t.Fatal("target changed")
	}
}

func TestStateRefusesABadLockFile(t *testing.T) {
	for name, make := range map[string]func(t *testing.T, lock string){
		"symlink": func(t *testing.T, lock string) {
			if err := os.Symlink(filepath.Join(t.TempDir(), "absent"), lock); err != nil {
				t.Fatal(err)
			}
		},
		"fifo": func(t *testing.T, lock string) {
			if err := syscall.Mkfifo(lock, 0o600); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "state.json")
			make(t, path+".lock")
			err := updateState(path, nextSave(), func(st *state, _ int) { st.RightDir = "/x" })
			if !errors.Is(err, errLockFile) {
				t.Fatalf("updateState = %v, want errLockFile", err)
			}
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("state written: %v", err)
			}
		})
	}
}

func TestHistoryMakesTheFilePrivate(t *testing.T) {
	path := historyIn(t)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("ls\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o644); err != nil { // Whatever the umask
		t.Fatal(err)
	}
	h := loadedHistory(t, path, 10)
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("after load: %v, %v", info, err)
	}
	if got := h.entries(); !slices.Equal(got, []string{"ls"}) {
		t.Fatalf("entries = %q", got)
	}
}

func TestHistorySeedsAreShownAndNeverSaved(t *testing.T) {
	path := historyIn(t)
	h := loadedHistory(t, path, 10)
	recordAndSave(t, h, "ls")
	h.seed([]string{"git log", " export TOKEN=x", "make", "make", "ls", "a\nb", ""})
	if got := h.entries(); !slices.Equal(got, []string{"git log", "make", "ls"}) {
		t.Fatalf("entries = %q", got)
	}
	recordAndSave(t, h, "pwd")
	if got := h.entries(); !slices.Equal(got, []string{"git log", "make", "ls", "pwd"}) {
		t.Fatalf("entries after a line = %q", got)
	}
	if got := readFile(t, path); got != "ls\npwd\n" {
		t.Fatalf("file = %q", got)
	}
}

func TestHistorySetLimit(t *testing.T) {
	path := historyIn(t)
	h := loadedHistory(t, path, 10)
	recordAndSave(t, h, "1", "2", "3", "4", "5")
	h.setLimit(2)
	if got := h.entries(); !slices.Equal(got, []string{"4", "5"}) {
		t.Fatalf("entries = %q", got)
	}
	recordAndSave(t, h, "6", "7") // 6 lines are over 2 + 0 + 1: trimmed to 5 6, then 7 fits the slack
	if got := readFile(t, path); got != "5\n6\n7\n" {
		t.Fatalf("file = %q", got)
	}
	h.setLimit(0)
	recordAndSave(t, h, "8")
	if got := readFile(t, path); got != "5\n6\n7\n" {
		t.Fatalf("file after limit 0 = %q", got)
	}
	if got := h.entries(); !slices.Equal(got, []string{"6", "7", "8"}) {
		t.Fatalf("entries after limit 0 = %q", got)
	}
}

func TestHistoryRemovesOldTemporaryFiles(t *testing.T) {
	path := historyIn(t)
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-2 * historyTempAge)
	at := func(name string) string { return filepath.Join(dir, name) }
	mustWrite(t, at(".history-old"), "secret\n")
	mustWrite(t, at(".history-new"), "secret\n")
	mustWrite(t, at("other-old"), "keep\n")
	target := filepath.Join(t.TempDir(), "target")
	mustWrite(t, target, "keep\n")
	if err := os.Symlink(target, at(".history-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(at(".history-dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".history-old", "other-old", ".history-dir"} {
		if err := os.Chtimes(at(name), old, old); err != nil {
			t.Fatal(err)
		}
	}
	ts := []unix.Timespec{unix.NsecToTimespec(old.UnixNano()), unix.NsecToTimespec(old.UnixNano())}
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, at(".history-link"), ts, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
	loadedHistory(t, path, 10)
	if _, err := os.Lstat(at(".history-old")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("old temporary file kept: %v", err)
	}
	for _, name := range []string{".history-new", "other-old", ".history-link", ".history-dir"} {
		if _, err := os.Lstat(at(name)); err != nil {
			t.Errorf("%s removed: %v", name, err)
		}
	}
	if readFile(t, target) != "keep\n" {
		t.Error("the link's target changed")
	}
}
