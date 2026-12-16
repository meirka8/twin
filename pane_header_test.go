package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
)

func TestBreadcrumb(t *testing.T) {
	const home = "/home/me"
	for _, c := range []struct {
		dir, home string
		width     int
		want      string
		ok        bool
	}{
		{"/home/me/src/twin", home, 40, "~/src/twin", true},
		{"/home/me/src/twin", home, 8, "~/s/twin", true},
		{"/home/me/src/twin", "", 40, "/home/me/src/twin", true},
		{"/home/me/src/twin", "", 12, "/h/m/s/twin", true},
		{"/home/me", home, 5, "~", true},
		{"/home/meow/x", home, 40, "/home/meow/x", true}, // Not under home
		{"/", home, 5, "/", true},
		{"/", "/", 5, "/", true},
		{"/srv/projects/twin", "", 18, "/srv/projects/twin", true},
		{"/srv/projects/twin", "", 17, "/s/projects/twin", true}, // From the left, only as many as needed
		{"/srv/projects/twin", "", 15, "/s/p/twin", true},
		{"/a/.config/nvim", "", 10, "/a/.c/nvim", true},
		// Hebrew and CJK: a directory keeps its first character, as wide as it is.
		{"/home/me/מסמכים/עבודה/twin", home, 14, "~/מ/עבודה/twin", true},
		{"/home/me/מסמכים/עבודה/twin", home, 10, "~/מ/ע/twin", true},
		{"/data/日本語/資料/最終版", "", 24, "/data/日本語/資料/最終版", true},
		{"/data/日本語/資料/最終版", "", 15, "/d/日/資/最終版", true},
		{"/home/me/🎉 party/x", home, 6, "~/🎉/x", true},
		// The last directory is never cut to a letter; at last, the start goes.
		{"/a/very-long-leaf-name", "", 10, "…leaf-name", false},
		{"/data/日本語/資料/最終版", "", 14, "…/日/資/最終版", false},
		{"/x", "", 0, "", false},
		// Safe to draw, home or not.
		{"/tmp/evil\x1b[2J/x", "", 40, "/tmp/evil?[2J/x", true},
		{"/home/me/\u202eevil", home, 40, "~/?evil", true},
	} {
		got, ok := breadcrumb(c.dir, c.home, c.width)
		if got != c.want || ok != c.ok {
			t.Errorf("breadcrumb(%q, %q, %d) = %q, %v; want %q, %v", c.dir, c.home, c.width, got, ok, c.want, c.ok)
		}
		if w := ansi.StringWidth(got); w > max(c.width, 0) {
			t.Errorf("breadcrumb(%q, %d) is %d wide", c.dir, c.width, w)
		}
	}
}

// spaceFS is fixtureFS with free space, as a mounted disk has.
type spaceFS struct {
	*fixtureFS
	free int64
	err  error
}

var _ spaceReporter = spaceFS{}

func (s spaceFS) FreeSpace(string) (int64, error) { return s.free, s.err }

// headerStatus is the git status the header snapshots show: a branch one commit ahead of
// its upstream and two behind, with three changed paths.
func headerStatus(root string) *gitStatus {
	return &gitStatus{Root: root, Head: "main", OID: "0123456789abcdef", Upstream: "origin/main",
		Ahead: 1, Behind: 2, HasAB: true, Dirty: 3}
}

// withGit gives the left pane a git status and marks, as gitLoadedMsg would on a local
// directory: the fixtures are on another source, where git never runs.
func withGit(m model) model {
	m.leftPane.git = headerStatus(m.leftPane.path)
	m.leftPane.gitMarks = map[string]gitMark{
		"src": gitModified, "run.sh": gitStaged, "latest": gitUntracked, "dangling": gitConflicted,
		"שלום עולם.txt": gitModified,
	}
	return m
}

// The header and the footer as the panes narrow: the path shrinks, then the free space,
// the git details and the branch go; the footer drops the count, then the size.
func TestGoldenHeaderFooter(t *testing.T) {
	for _, width := range []int{120, 80, 60, 50, 36, 24, 20} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			src := spaceFS{fixtureFS: fixtureColumns(), free: 41 << 30}
			m := goldenModel(t, width, 12, src, "/home/user/mix", "/home/user/other")
			for _, msg := range []tea.Msg{press(tea.KeyDown), press(tea.KeyDown), press(tea.KeyInsert), press(tea.KeyInsert), press(tea.KeyDown)} {
				m = send(t, m, msg)
			}
			golden.RequireEqual(t, frame(withGit(m)))
		})
	}
}

// A last directory too long for the header gives way to the branch: it loses its start,
// down to minHeaderPath cells, before the branch loses its details, then itself.
func TestGoldenHeaderLongLeaf(t *testing.T) {
	const leaf = "/home/user/worktrees/agent-a0862f40be42076df-feature"
	for _, width := range []int{120, 80, 60, 44} {
		t.Run(fmt.Sprint(width), func(t *testing.T) {
			src := spaceFS{fixtureFS: newFixtureFS(map[string]string{leaf + "/main.go": ""}), free: 41 << 30}
			m := goldenModel(t, width, 6, src, leaf, leaf)
			m.leftPane.git = headerStatus(leaf)
			m.leftPane.git.Head = "feature"
			golden.RequireEqual(t, frame(m))
		})
	}
}

// The colours of the git column and the border lines.
func TestGoldenHeaderANSI(t *testing.T) {
	src := spaceFS{fixtureFS: fixtureColumns(), free: 41 << 30}
	m := goldenModel(t, 100, 12, src, "/home/user/mix", "/home/user/other")
	m = send(t, m, press(tea.KeyInsert))
	m = send(t, m, press(tea.KeyInsert))
	golden.RequireEqual(t, withGit(m).render()+"\n")
}

// A detached head shows its commit; without git details, only the branch.
func TestGitSpans(t *testing.T) {
	st := newStyles(palette{}, true)
	text := func(spans []span) string {
		var s []string
		for _, sp := range spans {
			s = append(s, sp.text)
		}
		return strings.Join(s, " ")
	}
	for _, c := range []struct {
		status      *gitStatus
		full, short string
	}{
		{nil, "", ""},
		{&gitStatus{Head: "main"}, "main", "main"},
		{&gitStatus{Head: "main", HasAB: true}, "main", "main"},
		{&gitStatus{Head: "main", Ahead: 1, Behind: 2, HasAB: true, Dirty: 3}, "main ↑1 ↓2 ●3", "main"},
		{&gitStatus{Head: "dev", Behind: 4, HasAB: true}, "dev ↓4", "dev"},
		{&gitStatus{Detached: true, OID: "0123456789abcdef", Dirty: 1}, "0123456 ●1", "0123456"},
		{&gitStatus{Detached: true}, "", ""}, // Nothing to name it by
		{&gitStatus{Head: "evil\x1b]0;x\x07"}, "evil?]0;x?", "evil?]0;x?"},
	} {
		p := pane{git: c.status}
		full, short := p.gitSpans(&st)
		if text(full) != c.full || text(short) != c.short {
			t.Errorf("%+v: %q and %q, want %q and %q", c.status, text(full), text(short), c.full, c.short)
		}
	}
}

func TestFooter(t *testing.T) {
	st := newStyles(palette{}, true)
	p := newPane(0, localFS{}, "/d")
	p.files = []file{
		{Name: "..", Path: "/", IsParent: true, IsDir: true},
		{Name: "dir", Path: "/d/dir", IsDir: true, Size: 4096},
		{Name: "a", Path: "/d/a", Size: 20 << 10},
		{Name: "b", Path: "/d/b", Size: 5 << 10},
	}
	p.itemCount = 3 // As applyListing counts them
	footer := func(inner int) string {
		t := p.footer(&st, inner)
		s := renderSpans(t.title, t.sep)
		if len(t.note) > 0 {
			s += " | " + renderSpans(t.note, t.sep)
		}
		return ansi.Strip(s)
	}
	if got := footer(40); got != " | 3 items" {
		t.Errorf("no selection: %q", got)
	}
	p.selected = map[string]fileID{"/d/a": {}, "/d/b": {}}
	if got := footer(40); got != "2 selected · 25K | 3 items" {
		t.Errorf("two files: %q", got)
	}
	if got := footer(20); got != "2 selected · 25K" {
		t.Errorf("narrow: %q", got)
	}
	if got := footer(14); got != "2 selected" {
		t.Errorf("narrower: %q", got)
	}
	p.selected = map[string]fileID{"/d/dir": {}}
	if got := footer(40); got != "1 selected | 3 items" {
		t.Errorf("a directory, whose size is not known: %q", got)
	}
	p.files, p.itemCount = p.files[:1], 0
	p.selected = map[string]fileID{}
	if got := footer(40); got != " | 0 items" {
		t.Errorf("empty: %q", got)
	}
}

// header is the top border of the left pane, as plain text.
func header(m model) string {
	return ansi.Strip(strings.Split(m.leftPane.view(&m.styles, m.listing()), "\n")[0])
}

// The free space comes from a source that reports it, through the listing: the local
// filesystem's (diskFree is stubbed in the tests) or another one's; a source without it
// shows none, and a failure is reported unless it only means the filesystem cannot tell.
func TestFreeSpaceInTheHeader(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	if h := header(m); !strings.Contains(h, " 41G free ─") {
		t.Errorf("local header %q", h)
	}

	src := spaceFS{fixtureFS: fixtureHome(), free: 1536 << 20}
	m = load(t, m, false, src, "/home/user/projects")
	if h := header(m); !strings.Contains(h, " 1.5G free ─") || !m.leftPane.freeKnown {
		t.Errorf("header of a spaceReporter %q", h)
	}
	m = load(t, m, false, fixtureHome(), "/home/user/projects")
	if h := header(m); strings.Contains(h, "free") || m.leftPane.freeKnown {
		t.Errorf("header of a source without free space %q", h)
	}

	logged := len(m.errLog)
	m = load(t, m, false, spaceFS{fixtureFS: fixtureHome(), err: syscall.ENOSYS}, "/home/user/projects")
	if len(m.errLog) != logged || strings.Contains(header(m), "free") {
		t.Errorf("a filesystem that cannot tell: %v, %q", m.errLog[logged:], header(m))
	}
	m = load(t, m, false, spaceFS{fixtureFS: fixtureHome(), err: errors.New("statfs: broken")}, "/home/user/projects")
	if len(m.errLog) != logged+1 || !strings.Contains(m.errLog[logged].text, "statfs: broken") {
		t.Errorf("a failure is reported: %v", m.errLog[logged:])
	}
}

// The status bar shows the owner, the size and a link's target.
func TestStatusLine(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "12345", "file")
	if err := os.Symlink("some/where\x1b[2J", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, dir, "sub")
	m := newTestModel(t, dir, dir)
	lines := strings.Split(ansi.Strip(m.leftPane.view(&m.styles, m.listing())), "\n")
	if footer := lines[len(lines)-1]; !strings.Contains(footer, " 3 items ─") {
		t.Errorf("footer %q, want the 3 entries counted with the listing", footer)
	}
	status := func(name string) string { return ansi.Strip(cursorTo(t, m, name).statusBarView()) }
	if s := status("file"); !strings.Contains(s, "file | -rw-r--r-- | user | 5 B | ") {
		t.Errorf("file: %q", s)
	}
	if s := status("link"); !strings.Contains(s, "link | lrwxrwxrwx | user | ") || !strings.HasSuffix(strings.TrimSpace(s), " | → some/where?[2J") {
		t.Errorf("link: %q", s)
	}
	if s := status("sub"); !strings.Contains(s, "sub | drwxr-xr-x | user | 2") || strings.Contains(s, " B |") {
		t.Errorf("directory: %q", s)
	}

	// A long name is cut in the middle, so that the fields after it stay.
	long := strings.Repeat("n", 100) + ".txt"
	writeFiles(t, dir, "", long)
	m = reload(t, m, "")
	if s := status(long); !strings.Contains(s, "…") || !strings.Contains(s, "n.txt | -rw-r--r-- | user | 0 B | 20") {
		t.Errorf("long name: %q", s)
	}
}

// Each uid is looked up once; a uid without a name shows as a number.
func TestOwnerName(t *testing.T) {
	old := lookupUser
	t.Cleanup(func() { lookupUser = old })
	ownerNames.Clear()
	t.Cleanup(ownerNames.Clear)
	var calls atomic.Int32
	var down atomic.Bool // The directory service does not answer
	down.Store(true)
	lookupUser = func(uid string) (string, error) {
		calls.Add(1)
		if uid == "4242002" || uid == "4242003" && down.Load() {
			return "", errors.New("unknown user")
		}
		return "name-of-" + uid, nil
	}
	if got := ownerName(4242001); got != "name-of-4242001" {
		t.Errorf("ownerName = %q", got)
	}
	if got := ownerName(4242001); got != "name-of-4242001" || calls.Load() != 1 {
		t.Errorf("second lookup: %q after %d calls", got, calls.Load())
	}
	if got := ownerName(4242002); got != "4242002" {
		t.Errorf("unknown uid: %q", got)
	}
	// A failure is not kept: the name shows once the lookup works.
	if got := ownerName(4242003); got != "4242003" {
		t.Errorf("lookup failing: %q", got)
	}
	down.Store(false)
	if got := ownerName(4242003); got != "name-of-4242003" {
		t.Errorf("lookup working again: %q", got)
	}
}

// gitRepo makes a real repository with a committed tree, then changes it: a.txt
// modified, b.txt staged, new.txt untracked, sub/x.txt modified.
func gitRepo(t *testing.T) string {
	t.Helper()
	isolateGit(t)
	root := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, filepath.Join(root, "sub"))
	gitCmd(t, root, "init", "-q")
	for _, name := range []string{"a.txt", "b.txt", "clean.txt", "sub/x.txt"} {
		mustWrite(t, filepath.Join(root, name), "v1")
	}
	gitCmd(t, root, "add", ".")
	gitCmd(t, root, "commit", "-q", "-m", "init")
	mustWrite(t, filepath.Join(root, "a.txt"), "v2")
	mustWrite(t, filepath.Join(root, "b.txt"), "v2")
	gitCmd(t, root, "add", "b.txt")
	mustWrite(t, filepath.Join(root, "new.txt"), "v1")
	mustWrite(t, filepath.Join(root, "sub", "x.txt"), "v2")
	return root
}

// gitRow is the row of name in the left pane, as plain text.
func gitRow(t *testing.T, m model, name string) string {
	t.Helper()
	for _, line := range strings.Split(ansi.Strip(m.leftPane.view(&m.styles, m.listing())), "\n") {
		if strings.Contains(line, " "+name+" ") {
			return line
		}
	}
	t.Fatalf("no row for %s", name)
	return ""
}

func TestGitMarksOfARealRepository(t *testing.T) {
	root := gitRepo(t)
	m := newTestModel(t, root, t.TempDir())
	p := m.leftPane
	if p.git == nil || p.git.Head != "main" || p.git.Dirty != 4 {
		t.Fatalf("status %+v", p.git)
	}
	want := map[string]gitMark{"a.txt": gitModified, "b.txt": gitStaged, "new.txt": gitUntracked, "sub": gitModified}
	if fmt.Sprint(p.gitMarks) != fmt.Sprint(want) {
		t.Errorf("marks %v, want %v", p.gitMarks, want)
	}
	if h := header(m); !strings.Contains(h, "repo  main ●4 ") {
		t.Errorf("header %q", h)
	}
	for name, mark := range map[string]string{"a.txt": "M", "b.txt": "●", "new.txt": "?", "sub": "M", "clean.txt": " "} {
		if row := gitRow(t, m, name); !strings.Contains(row, " "+mark+"   ") {
			t.Errorf("row of %s has no mark %q: %q", name, mark, row)
		}
	}
	if m.rightPane.git != nil || strings.Contains(m.rightPane.view(&m.styles, m.listing()), "main") {
		t.Error("a pane outside a repository shows a status")
	}

	// Inside a directory of the repository, its entries' marks.
	m = send(t, cursorTo(t, m, "sub"), press(tea.KeyEnter))
	if m.leftPane.gitMarks["x.txt"] != gitModified || m.leftPane.git == nil {
		t.Errorf("in sub: %v", m.leftPane.gitMarks)
	}

	// A reload reads the status again.
	gitCmd(t, root, "add", "sub/x.txt")
	m = reload(t, m, "")
	if m.leftPane.gitMarks["x.txt"] != gitStaged {
		t.Errorf("after a reload: %v", m.leftPane.gitMarks)
	}
	if len(m.errLog) > 0 {
		t.Errorf("errors: %v", m.errLog)
	}
}

// gitStatusOut is the output of git status for the stubbed tests: detached, with a.txt
// modified and dir/b untracked.
const gitStatusOut = "# branch.oid 89abcdef0123456789\x00# branch.head (detached)\x00" +
	"1 .M N... 100644 100644 100644 0000 0000 a.txt\x00? dir/b\x00"

func TestGitMarksWithAStubbedGit(t *testing.T) {
	root := fakeRepo(t)
	mkdirs(t, root, "dir")
	writeFiles(t, root, "", "a.txt", "c.txt")
	var runs atomic.Int32
	stubStatus(t, func(_ context.Context, dir string, _ []string) ([]byte, error) {
		runs.Add(1)
		if dir != root {
			t.Errorf("git ran in %s", dir)
		}
		return []byte(gitStatusOut), nil
	})
	m := newTestModel(t, root, root)
	if n := runs.Load(); n != 1 {
		t.Errorf("git ran %d times for two panes on the same repository", n)
	}
	want := map[string]gitMark{"a.txt": gitModified, "dir": gitUntracked}
	if fmt.Sprint(m.leftPane.gitMarks) != fmt.Sprint(want) || fmt.Sprint(m.rightPane.gitMarks) != fmt.Sprint(want) {
		t.Errorf("marks %v and %v", m.leftPane.gitMarks, m.rightPane.gitMarks)
	}
	if h := header(m); !strings.Contains(h, "  89abcde ●2 ") {
		t.Errorf("header of a detached head %q", h)
	}

	// Moving inside the repository uses the cache; a reload reads it again.
	m = send(t, cursorTo(t, m, "dir"), press(tea.KeyEnter))
	if n := runs.Load(); n != 1 || m.leftPane.git == nil {
		t.Errorf("entering a directory ran git %d times in all", n)
	}
	m = reload(t, m, "")
	if n := runs.Load(); n != 2 {
		t.Errorf("a reload ran git %d times in all", n)
	}

	// Another source shows no status, and its listing never reaches git.
	m = load(t, m, false, fixtureHome(), "/home/user/projects")
	if m.leftPane.git != nil || m.leftPane.gitMarks != nil || runs.Load() != 2 {
		t.Errorf("on another source: %+v, %v", m.leftPane.git, m.leftPane.gitMarks)
	}
}

func TestGitOffByConfig(t *testing.T) {
	root := fakeRepo(t)
	writeFiles(t, root, "", "a.txt")
	var runs atomic.Int32
	stubStatus(t, func(context.Context, string, []string) ([]byte, error) {
		runs.Add(1)
		return []byte(gitStatusOut), nil
	})
	m := newModel(root, root)
	off, on := false, true
	m.cfg.View.Git = &off
	m = send(t, m, tea.WindowSizeMsg{Width: 84, Height: 28})
	m = send(t, m, m.Init()())
	m = reload(t, m, "")
	m = send(t, m, press(tea.KeyDown))
	if runs.Load() != 0 || m.leftPane.git != nil || m.rightPane.git != nil {
		t.Fatalf("git ran %d times with git = false", runs.Load())
	}
	if h := header(m); strings.Contains(h, "89abcde") {
		t.Errorf("header %q", h)
	}

	// Switched on in the config, the panes read the status; switched off, they drop it.
	m = applyConfig(t, m, config{View: viewConfig{Git: &on}})
	if runs.Load() == 0 || m.leftPane.git == nil || !strings.Contains(header(m), "89abcde") {
		t.Fatalf("git = true: %d runs, %+v", runs.Load(), m.leftPane.git)
	}
	ran := runs.Load()
	m = applyConfig(t, m, config{View: viewConfig{Git: &off}})
	m = reload(t, m, "")
	if runs.Load() != ran || m.leftPane.git != nil || m.leftPane.gitMarks != nil || strings.Contains(header(m), "89abcde") {
		t.Errorf("git = false again: %d runs, %+v", runs.Load(), m.leftPane.git)
	}

	path := writeConfig(t, "[view]\ngit = false\n")
	if c, _, err := loadConfig(path); err != nil || c.View.gitOn() {
		t.Errorf("git = false read as %v, %v", c.View.Git, err)
	}
	if _, _, err := loadConfig(writeConfig(t, "[view]\ngit = \"no\"\n")); err == nil {
		t.Error("git = \"no\" accepted")
	}
}

// applyConfig applies c as a changed config file, and runs what that starts but the next
// check of the file.
func applyConfig(t *testing.T, m model, c config) model {
	t.Helper()
	defer func(d time.Duration) { configPollInterval = d }(configPollInterval)
	configPollInterval = 0
	actions, err := c.actions()
	if err != nil {
		t.Fatal(err)
	}
	next, cmd := m.Update(configMsg{changed: true, cfg: c, actions: actions})
	m = next.(model)
	if batch, ok := cmd().(tea.BatchMsg); ok {
		for _, c := range batch {
			if c == nil {
				continue
			}
			if msg := c(); msg != nil {
				if _, check := msg.(configMsg); !check {
					m = send(t, m, msg)
				}
			}
		}
	}
	return m
}

// A repository without a status (git fails on it) is not asked again while the pane moves
// inside it; a reload, or coming back into it, asks again.
func TestGitNotRerunInsideARepositoryWithoutStatus(t *testing.T) {
	root := fakeRepo(t)
	mkdirs(t, root, "a/b")
	var runs atomic.Int32
	stubStatus(t, func(context.Context, string, []string) ([]byte, error) {
		runs.Add(1)
		return nil, errors.New("boom")
	})
	outside := t.TempDir()
	m := newTestModel(t, root, outside)
	if n := runs.Load(); n != 1 || m.leftPane.gitRoot != root {
		t.Fatalf("start: %d runs, root %q", n, m.leftPane.gitRoot)
	}
	m = send(t, cursorTo(t, m, "a"), press(tea.KeyEnter))
	m = send(t, cursorTo(t, m, "b"), press(tea.KeyEnter))
	m = send(t, cursorTo(t, m, ".."), press(tea.KeyEnter))
	if n := runs.Load(); n != 1 {
		t.Errorf("moving inside the repository ran git %d times in all", n)
	}
	m = reload(t, m, "")
	if n := runs.Load(); n != 2 {
		t.Errorf("a reload ran git %d times in all", n)
	}
	m = load(t, m, false, localFS{}, outside)
	if m.leftPane.gitRoot != "" || m.leftPane.git != nil {
		t.Errorf("outside the repository: root %q", m.leftPane.gitRoot)
	}
	m = load(t, m, false, localFS{}, root)
	if n := runs.Load(); n != 3 {
		t.Errorf("coming back into the repository ran git %d times in all", n)
	}
	m = load(t, m, false, fixtureHome(), "/home/user/projects")
	if m.leftPane.gitRoot != "" {
		t.Errorf("on another source: root %q", m.leftPane.gitRoot)
	}
}

// A repository git fails on is reported once, not at every reload; once git reads it
// again, a new failure is reported again.
func TestGitErrorReportedOnce(t *testing.T) {
	root := fakeRepo(t)
	writeFiles(t, root, "", "a.txt")
	var fail atomic.Bool
	fail.Store(true)
	stubStatus(t, func(context.Context, string, []string) ([]byte, error) {
		if fail.Load() {
			return nil, errors.New("boom")
		}
		return []byte(gitStatusOut), nil
	})
	reported := func(m model) int {
		n := 0
		for _, e := range m.errLog {
			if strings.Contains(e.text, "boom") {
				n++
			}
		}
		return n
	}
	m := newTestModel(t, root, root) // Two panes, one repository
	for range 3 {
		m = reload(t, m, "")
	}
	if n := reported(m); n != 1 {
		t.Fatalf("reported %d times: %v", n, m.errLog)
	}
	if m.leftPane.git != nil {
		t.Error("a failed status is shown")
	}
	fail.Store(false)
	m = reload(t, m, "")
	if m.leftPane.git == nil {
		t.Fatal("no status once git works")
	}
	fail.Store(true)
	m = reload(t, m, "")
	if n := reported(m); n != 2 {
		t.Errorf("a new failure after a success: reported %d times in all", n)
	}
}
