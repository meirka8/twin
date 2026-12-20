package main

// The performance harness: how long the first paint of a big folder takes, and the counts
// that keep it from growing with the folder.
//
// The goal is 100 ms from the listing to the first frame for a folder of 100,000 entries
// with a warm cache on the user's machine, read off BenchmarkFirstPaint100k:
//
//	TWIN_XDEV_DIR=/dev/shm go test -run '^$' -bench FirstPaint100k -benchtime 10x .
//
// TestFirstPaint100k is the wall-clock gate CI runs without -race on a tmpfs
// (TWIN_PERF_REQUIRED=1): best of 5 under 250 ms, or TWIN_PERF_LIMIT_MS. The counting
// gates (TestPerf*) run in every `go test`: they count calls rather than time them, so
// they never flake, except TestPerfRenderFlat, which compares two renders' best times by
// a ratio far from what they are. The 100k on-disk cases of the counting gates run only
// with TWIN_PERF=1 (or TWIN_PERF_REQUIRED=1); the in-memory ones always do.

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// perfEntries is the size of the big folder.
const perfEntries = 100_000

// perfWidth and perfHeight are the terminal the frames are drawn for.
const perfWidth, perfHeight = 160, 50

// The names of the fixture: stems and extensions that hit the icon tables, LS_COLORS'
// suffixes and the natural order (each name has a number), with some non-ASCII.
var (
	perfStems = []string{"report", "IMG", "data", "notes", "main", "README", "backup", "test",
		"photo", "module", "Archive", "build", "café", "日本語", "Makefile", "song"}
	perfExts = []string{".go", ".txt", ".md", ".jpg", ".png", ".tar.gz", ".json", ".c", ".h",
		".mp4", ".pdf", ".zip", "", ".rs", ".py", ".log", ".flac", ".deb"}
)

// perfKind is what an entry of the fixture is.
type perfKind int

const (
	perfFile perfKind = iota
	perfDir
	perfLink   // To the file before it
	perfBroken // To nothing
)

// perfEntry is entry i of the fixture: about 10% folders, 1% symlinks (half of them
// broken), 2% hidden, 5% executable, sizes from 0 to 8 MiB.
func perfEntry(i int) (name string, kind perfKind, size int64, mode fs.FileMode) {
	stem := perfStems[i%len(perfStems)]
	switch {
	case i%200 == 7:
		kind = perfBroken
	case i%100 == 7:
		kind = perfLink
	case i%10 == 3:
		kind = perfDir
	}
	if kind == perfDir {
		name = fmt.Sprintf("%s_dir%d", stem, i)
	} else {
		name = fmt.Sprintf("%s-%d%s", stem, i, perfExts[(i/3)%len(perfExts)])
	}
	if i%50 == 1 {
		name = "." + name
	}
	mode = 0o644
	if kind == perfDir {
		mode = 0o755
	} else if i%20 == 9 {
		mode = 0o755
	}
	size = int64(i) * 7919 % (8 << 20)
	return name, kind, size, mode
}

// perfLinkTarget is the target of the link that is entry i.
func perfLinkTarget(i int, kind perfKind) string {
	if kind == perfBroken {
		return fmt.Sprintf("gone-%d", i)
	}
	name, _, _, _ := perfEntry(i - 1) // A file: i%10 is 6
	return name
}

// perfBase is where a fixture on disk goes: TWIN_XDEV_DIR (a tmpfs in CI) if set, else a
// temporary directory.
func perfBase(tb testing.TB) string {
	if dir := os.Getenv("TWIN_XDEV_DIR"); dir != "" {
		return dir
	}
	return tb.TempDir()
}

// buildPerfDir makes a folder of n entries of perfEntry under base and returns its path.
// Sizes are made by truncating, so the files take no space on a tmpfs.
func buildPerfDir(tb testing.TB, base string, n int) string {
	tb.Helper()
	dir, err := os.MkdirTemp(base, "twin-perf-")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	for i := range n {
		name, kind, size, mode := perfEntry(i)
		p := filepath.Join(dir, name)
		switch kind {
		case perfDir:
			err = unix.Mkdir(p, uint32(mode))
		case perfLink, perfBroken:
			err = unix.Symlink(perfLinkTarget(i, kind), p)
		default:
			var fd int
			fd, err = unix.Open(p, unix.O_CREAT|unix.O_EXCL|unix.O_WRONLY|unix.O_CLOEXEC, uint32(mode))
			if err == nil {
				err = unix.Ftruncate(fd, size)
				_ = unix.Close(fd)
			}
		}
		if err != nil {
			tb.Fatalf("making %s: %v", p, err)
		}
	}
	return dir
}

// perfSource is an in-memory folder of perfEntry entries at dir: the first paint without
// the disk. List gives a new copy, as a real listing would.
type perfSource struct {
	dir   string
	files []file
}

var _ = assertComparable[*perfSource]

func newPerfSource(dir string, n int) *perfSource {
	s := &perfSource{dir: dir, files: make([]file, 0, n)}
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := range n {
		name, kind, size, mode := perfEntry(i)
		f := file{Name: name, Path: path.Join(dir, name), Size: size, Mode: mode,
			ModTime: base.Add(-time.Duration(i) * time.Minute), ID: fileID{dev: 1, ino: uint64(i) + 1}, Owner: "user"}
		switch kind {
		case perfDir:
			f.Mode |= fs.ModeDir
			f.IsDir, f.Size = true, 4096
		case perfLink, perfBroken:
			f.Mode = fs.ModeSymlink | 0o777
			f.IsSymlink, f.BrokenLink, f.LinkTarget = true, kind == perfBroken, perfLinkTarget(i, kind)
		}
		s.files = append(s.files, f)
	}
	return s
}

func (s *perfSource) List(dir string) ([]file, error) {
	if dir != s.dir {
		return nil, fs.ErrNotExist
	}
	return slices.Clone(s.files), nil
}

func (s *perfSource) Parent(dir string) (string, bool) { return path.Dir(dir), dir != "/" }

func (s *perfSource) Open(string) (io.ReadCloser, error) { return nil, fs.ErrNotExist }

// perfLSColors is dircolors' default LS_COLORS (testdata/dircolors_b.txt).
func perfLSColors(tb testing.TB) string {
	tb.Helper()
	b, err := os.ReadFile("testdata/dircolors_b.txt")
	if err != nil {
		tb.Fatal(err)
	}
	_, rest, ok := strings.Cut(string(b), "LS_COLORS='")
	value, _, ok2 := strings.Cut(rest, "';")
	if !ok || !ok2 {
		tb.Fatal("no LS_COLORS in testdata/dircolors_b.txt")
	}
	return value
}

// perfModel is a model whose left pane is about to show dir of src, with icons and
// LS_COLORS on, as a terminal with a Nerd Font and dircolors gives them. The right pane is
// not listed, so the frame is the left pane's work.
func perfModel(src Source, dir, lsColors string) model {
	m := newModel(dir, "/")
	m.now = goldenNow
	m.leftPane = newPane(0, src, dir)
	m.leftPane.active = true
	m.rightPane = newPane(1, &perfSource{dir: "/other"}, "/other")
	m.env.lsColors = lsColors
	m.env.nerdFont = true
	m.cfg.View.Icons = "nerd"
	m.cfg.Theme.LSColors = true
	m.restyle()
	next, _ := m.Update(tea.WindowSizeMsg{Width: perfWidth, Height: perfHeight})
	return next.(model)
}

// paintTimes are the stages of a first paint: read is the pane's listing command (List,
// the sort, the folder's identity and free space), apply is Update installing it, render
// the first frame.
type paintTimes struct{ read, apply, render time.Duration }

func (t paintTimes) total() time.Duration { return t.read + t.apply + t.render }

func (t paintTimes) String() string {
	ms := func(d time.Duration) string { return strconv.FormatFloat(float64(d)/1e6, 'f', 1, 64) + " ms" }
	return fmt.Sprintf("total %s (read %s, apply %s, render %s)", ms(t.total()), ms(t.read), ms(t.apply), ms(t.render))
}

// firstPaint does what Twin does from a pane's first listing to the first frame: the
// listing's command, Update with its result and render. The commands Update returns
// (git, folder branches, the watch) come after the frame and are left out.
func firstPaint(m model) (model, string, paintTimes) {
	var t paintTimes
	start := time.Now()
	msg := m.leftPane.initialLoadCmd()()
	t.read = time.Since(start)
	start = time.Now()
	next, _ := m.Update(msg)
	m = next.(model)
	t.apply = time.Since(start)
	start = time.Now()
	frame := m.render()
	t.render = time.Since(start)
	return m, frame, t
}

// checkPainted fails unless m shows the n entries of the fixture.
func checkPainted(tb testing.TB, m model, frame string, n int) {
	tb.Helper()
	if m.leftPane.totalCount != n {
		tb.Fatalf("the pane lists %d entries, want %d", m.leftPane.totalCount, n)
	}
	if !strings.Contains(frame, "_dir") {
		tb.Fatalf("no folder in the first frame:\n%s", frame)
	}
}

// counting turns the counters on for the test, and off at its end.
func counting(tb testing.TB) *perfCounts {
	c := &perfCounts{}
	perfHooks.Store(c)
	tb.Cleanup(func() { perfHooks.Store(nil) })
	return c
}

// perfOnDisk says whether the 100k on-disk cases of the counting gates run.
func perfOnDisk() bool {
	return os.Getenv("TWIN_PERF") == "1" || os.Getenv("TWIN_PERF_REQUIRED") == "1"
}

// shownCells is how many entries the panes of m can show at once: what a frame may style.
func shownCells(m model) int {
	n := 0
	for _, p := range []pane{m.leftPane, m.rightPane} {
		n += min(p.listRows()*p.briefColumns(), len(p.files))
	}
	return n
}

// BenchmarkFirstPaint100k times the first paint of a folder of 100,000 entries, on disk
// (local) and in memory (memory), as a whole (total, with each stage in ms/op) and stage by
// stage: List alone, the sort alone, apply and render.
func BenchmarkFirstPaint100k(b *testing.B) {
	ls := perfLSColors(b)
	local := buildPerfDir(b, perfBase(b), perfEntries)
	if _, err := (localFS{}).List(local); err != nil { // Warm the cache
		b.Fatal(err)
	}
	variants := []struct {
		name string
		src  Source
		dir  string
	}{
		{"local", localFS{}, local},
		{"memory", newPerfSource("/perf", perfEntries), "/perf"},
	}
	for _, v := range variants {
		b.Run(v.name+"/total", func(b *testing.B) {
			var sum paintTimes
			for range b.N {
				b.StopTimer()
				m := perfModel(v.src, v.dir, ls)
				runtime.GC()
				b.StartTimer()
				m, frame, t := firstPaint(m)
				b.StopTimer()
				checkPainted(b, m, frame, perfEntries)
				sum.read += t.read
				sum.apply += t.apply
				sum.render += t.render
				b.StartTimer()
			}
			per := func(d time.Duration) float64 { return float64(d) / 1e6 / float64(b.N) }
			b.ReportMetric(per(sum.total()), "ms/op")
			b.ReportMetric(per(sum.read), "read-ms/op")
			b.ReportMetric(per(sum.apply), "apply-ms/op")
			b.ReportMetric(per(sum.render), "render-ms/op")
		})
		b.Run(v.name+"/list", func(b *testing.B) {
			for range b.N {
				if _, err := v.src.List(v.dir); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(b.Elapsed())/1e6/float64(b.N), "ms/op")
		})
		listing, err := v.src.List(v.dir)
		if err != nil {
			b.Fatal(err)
		}
		b.Run(v.name+"/sort", func(b *testing.B) {
			for range b.N {
				sortFiles(listing, defaultSort)
			}
			b.ReportMetric(float64(b.Elapsed())/1e6/float64(b.N), "ms/op")
		})
		msg := perfModel(v.src, v.dir, ls).leftPane.initialLoadCmd()().(directoryLoadedMsg)
		b.Run(v.name+"/apply", func(b *testing.B) {
			for range b.N {
				b.StopTimer()
				m := perfModel(v.src, v.dir, ls)
				own := msg
				own.files = slices.Clone(msg.files)
				runtime.GC()
				b.StartTimer()
				m.Update(own)
			}
			b.ReportMetric(float64(b.Elapsed())/1e6/float64(b.N), "ms/op")
		})
		b.Run(v.name+"/render", func(b *testing.B) {
			b.StopTimer()
			m, frame, _ := firstPaint(perfModel(v.src, v.dir, ls))
			checkPainted(b, m, frame, perfEntries)
			b.StartTimer()
			for range b.N {
				m.render()
			}
			b.ReportMetric(float64(b.Elapsed())/1e6/float64(b.N), "ms/op")
		})
	}
}

// perfLimit is the wall-clock gate of TestFirstPaint100k: 250 ms, or TWIN_PERF_LIMIT_MS.
func perfLimit(t *testing.T) time.Duration {
	t.Helper()
	limit := 250 * time.Millisecond
	if v := os.Getenv("TWIN_PERF_LIMIT_MS"); v != "" {
		ms, err := strconv.Atoi(v)
		if err != nil || ms <= 0 {
			t.Fatalf("TWIN_PERF_LIMIT_MS=%q: want a number of milliseconds", v)
		}
		limit = time.Duration(ms) * time.Millisecond
	}
	return limit
}

// The first paint of a folder of 100,000 entries on a tmpfs, warm, best of 5, is under
// the limit. Only with TWIN_PERF_REQUIRED=1 (a separate CI step), never under -race.
func TestFirstPaint100k(t *testing.T) {
	if os.Getenv("TWIN_PERF_REQUIRED") != "1" {
		t.Skip("TWIN_PERF_REQUIRED=1 runs the wall-clock gate")
	}
	if raceEnabled {
		t.Skip("the race detector slows the code ten times: no wall-clock gate under -race")
	}
	limit := perfLimit(t)
	ls := perfLSColors(t)
	dir := buildPerfDir(t, perfBase(t), perfEntries)
	if _, err := (localFS{}).List(dir); err != nil { // Warm
		t.Fatal(err)
	}
	var best paintTimes
	for i := range 5 {
		m := perfModel(localFS{}, dir, ls)
		runtime.GC()
		m, frame, times := firstPaint(m)
		checkPainted(t, m, frame, perfEntries)
		t.Logf("run %d: %v", i+1, times)
		if i == 0 || times.total() < best.total() {
			best = times
		}
	}
	t.Logf("best of 5: %v; limit %v", best, limit)
	if best.total() >= limit {
		t.Errorf("first paint of %d entries took %v at best, want under %v", perfEntries, best, limit)
	}
}

// A frame styles and puts icons on the entries it shows, never more, whatever the size of
// the folder, in Full and Brief mode, at the top and at the end of the listing; and the
// listing is sorted once on its way to the first frame.
func TestPerfDrawsOnlyShownRows(t *testing.T) {
	ls := perfLSColors(t)
	src := newPerfSource("/perf", perfEntries)
	c := counting(t)
	m, frame, _ := firstPaint(perfModel(src, "/perf", ls))
	checkPainted(t, m, frame, perfEntries)
	if n := c.sorts.Load(); n != 1 {
		t.Errorf("the first paint sorted %d times, want once", n)
	}
	for _, brief := range []bool{false, true} {
		m := m
		if brief {
			m = send(t, m, alt('t'))
			if m.leftPane.mode != listingBrief {
				t.Fatal("Alt+T did not switch to Brief mode")
			}
		}
		for _, key := range []rune{tea.KeyHome, tea.KeyEnd} {
			m = send(t, m, press(key))
			c.entryStyle.Store(0)
			c.icons.Store(0)
			c.sorts.Store(0)
			m.render()
			cells := shownCells(m)
			if n := c.entryStyle.Load(); n == 0 || n > int64(cells) {
				t.Errorf("brief %v, key %v: a frame styled %d entries, want 1 to %d", brief, key, n, cells)
			}
			if n := c.icons.Load(); n == 0 || n > int64(cells) {
				t.Errorf("brief %v, key %v: a frame drew %d icons, want 1 to %d", brief, key, n, cells)
			}
			if n := c.sorts.Load(); n != 0 {
				t.Errorf("brief %v, key %v: a frame sorted %d times", brief, key, n)
			}
		}
	}
}

// A listing of a local folder is sorted once, has one statx an entry, and one stat and one
// readlink a symlink: nothing per entry is asked twice.
func TestPerfOneStatxPerEntry(t *testing.T) {
	sizes := []int{2000}
	if perfOnDisk() {
		sizes = append(sizes, perfEntries)
	}
	ls := perfLSColors(t)
	for _, n := range sizes {
		dir := buildPerfDir(t, perfBase(t), n)
		links := 0
		for i := range n {
			if _, kind, _, _ := perfEntry(i); kind == perfLink || kind == perfBroken {
				links++
			}
		}
		c := counting(t)
		m, frame, _ := firstPaint(perfModel(localFS{}, dir, ls))
		checkPainted(t, m, frame, n)
		if got := c.statx.Load(); got != int64(n) {
			t.Errorf("%d entries: %d statx calls, want one an entry", n, got)
		}
		if got := c.linkStat.Load(); got != int64(links) {
			t.Errorf("%d entries: %d stats of link targets, want %d, one a link", n, got, links)
		}
		if got := c.readlink.Load(); got != int64(links) {
			t.Errorf("%d entries: %d readlinks, want %d, one a link", n, got, links)
		}
		if got := c.sorts.Load(); got != 1 {
			t.Errorf("%d entries: sorted %d times, want once", n, got)
		}
		var broken int
		for _, f := range m.leftPane.all {
			if f.BrokenLink {
				broken++
			}
		}
		if want := links / 2; broken < want-1 || broken > want+1 {
			t.Errorf("%d entries: %d broken links listed, want about %d", n, broken, want)
		}
	}
}

// The owner of each uid is looked up once a run, not once an entry, and a second listing
// looks up none.
func TestPerfOwnerLookupOncePerUID(t *testing.T) {
	dir := buildPerfDir(t, t.TempDir(), 500)
	uids := map[uint32]bool{}
	for _, p := range []string{dir, filepath.Dir(dir)} {
		names := []string{""}
		if p == dir {
			entries, err := os.ReadDir(dir)
			if err != nil {
				t.Fatal(err)
			}
			names = names[:0]
			for _, e := range entries {
				names = append(names, e.Name())
			}
		}
		for _, name := range names {
			info, err := os.Lstat(filepath.Join(p, name))
			if err != nil {
				t.Fatal(err)
			}
			uids[info.Sys().(*syscall.Stat_t).Uid] = true
		}
	}
	old := lookupUser
	calls := 0
	lookupUser = func(uid string) (string, error) {
		calls++
		return old(uid)
	}
	ownerNames.Clear()
	t.Cleanup(func() {
		lookupUser = old
		ownerNames.Clear()
	})
	ls := perfLSColors(t)
	m, frame, _ := firstPaint(perfModel(localFS{}, dir, ls))
	checkPainted(t, m, frame, 500)
	if calls != len(uids) {
		t.Errorf("%d owner lookups for %d uids, want one a uid", calls, len(uids))
	}
	calls = 0
	firstPaint(perfModel(localFS{}, dir, ls))
	if calls != 0 {
		t.Errorf("listing again looked up %d owners, want none", calls)
	}
}

// Drawing a pane of 100,000 entries takes about as long as one of 1,000: under three
// times, by the best of many renders each. In memory, so the disk plays no part.
//
// At 8.6 the ratio is 2.5 to 2.9: the key bar asks every F-key action whether it is
// available (keyBarView → hasTargets → pane.targets → selectedFiles), which scans every
// entry, and a frame draws the key bar twice (bars draws it for its height). 8.7 takes
// that out; this gate keeps it out. Until then it runs only in the perf step of CI
// (TWIN_PERF=1, no -race), which may fail.
func TestPerfRenderFlat(t *testing.T) {
	if !perfOnDisk() || raceEnabled {
		t.Skip("wall-clock ratio, near its limit until 8.7: TWIN_PERF=1, no -race")
	}
	ls := perfLSColors(t)
	small, _, _ := firstPaint(perfModel(newPerfSource("/perf", 1000), "/perf", ls))
	big, _, _ := firstPaint(perfModel(newPerfSource("/perf", perfEntries), "/perf", ls))
	best := func(m model, was time.Duration) time.Duration {
		start := time.Now()
		m.render()
		if d := time.Since(start); was == 0 || d < was {
			return d
		}
		return was
	}
	var bestSmall, bestBig time.Duration
	runtime.GC()
	for range 25 {
		bestSmall = best(small, bestSmall)
		bestBig = best(big, bestBig)
	}
	t.Logf("render: 1k %v, 100k %v", bestSmall, bestBig)
	if bestBig > 3*bestSmall {
		t.Errorf("rendering 100k entries took %v, 1k %v: more than three times", bestBig, bestSmall)
	}
}
