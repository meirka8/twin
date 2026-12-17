package main

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
)

// emptyTree is the empty tree's id in a SHA-1 repository.
const emptyTree = "4b825dc642cb6eb9a060e54bf8d69288fbee4904"

// isDiffRun reports whether args run the diff itself, not a look-up before it.
func isDiffRun(args []string) bool {
	return slices.Contains(args, "diff-files") || slices.Contains(args, "diff-index")
}

// The argv of each kind of diff: the filters pinned before the command, the big-file
// threshold after them, then the plumbing command with the options that keep git from
// running anything the repository chose, then the paths after "--". Never `git diff`.
func TestGitDiffArgv(t *testing.T) {
	root := fakeRepo(t)
	opts := []string{"-p", "--no-ext-diff", "--no-textconv", "--no-color", "--submodule=short", "-O/dev/null"}
	cmd := func(name string, more ...string) []string {
		return append(append(append([]string{"-c", "core.bigFileThreshold=33554432", "-c", "core.packedGitWindowSize=32m",
			"-c", "core.packedGitLimit=128m", "--literal-pathspecs", name}, opts...), more...), "--")
	}
	for _, tt := range []struct {
		name string
		spec gitDiffSpec
		want []string
	}{
		{"worktree", gitDiffSpec{rel: "a.txt", mode: diffWorktree}, append(cmd("diff-files"), "a.txt")},
		{"staged", gitDiffSpec{rel: "sub/a.txt", mode: diffStaged}, append(cmd("diff-index", "-M", "--cached", "HEAD"), "sub/a.txt")},
		{"staged, no commit", gitDiffSpec{rel: "a.txt", mode: diffStaged, noHead: true}, append(cmd("diff-index", "-M", "--cached", emptyTree), "a.txt")},
		{"both", gitDiffSpec{rel: "a.txt", mode: diffHead}, append(cmd("diff-index", "-M", "HEAD"), "a.txt")},
		{"rename", gitDiffSpec{rel: "new.txt", orig: "old.txt", mode: diffStaged}, append(cmd("diff-index", "-M", "--cached", "HEAD"), "new.txt", "old.txt")},
		{"rename, work tree", gitDiffSpec{rel: "new.txt", orig: "old.txt", mode: diffWorktree}, append(cmd("diff-files"), "new.txt")},
		{"dash name", gitDiffSpec{rel: "-rf", mode: diffWorktree}, append(cmd("diff-files"), "-rf")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var diffs [][]string
			stubGit(t, func(_ context.Context, dir string, args ...string) ([]byte, error) {
				if dir != root {
					t.Errorf("git in %q, want %q", dir, root)
				}
				switch {
				case args[0] == "config":
					return cfg("local", "filter.x.clean", "evil", "local", "diff.x.textconv", "evil"), nil
				case slices.Contains(args, "diff"):
					t.Errorf("porcelain diff: %q", args)
				case slices.Contains(args, "hash-object"):
					return []byte(emptyTree + "\n"), nil
				case isDiffRun(args):
					diffs = append(diffs, args)
					return []byte("diff --git a/x b/x\n"), nil
				}
				if !slices.Equal(args[:2], []string{"-c", "filter.x.clean="}) {
					t.Errorf("look-up without the filters pinned: %q", args)
				}
				return nil, nil
			})
			tt.spec.root = root
			out, cut, err := gitDiff(t.Context(), tt.spec)
			if err != nil || cut || string(out) != "diff --git a/x b/x\n" {
				t.Fatalf("gitDiff = %q, %v, %v", out, cut, err)
			}
			want := append([]string{"-c", "filter.x.clean="}, tt.want...)
			if len(diffs) != 1 || !slices.Equal(diffs[0], want) {
				t.Errorf("argv\n%q\nwant\n%q", diffs, want)
			}
		})
	}
}

// A path that is not a plain path below the root never reaches git.
func TestGitDiffRefusesPaths(t *testing.T) {
	stubGit(t, func(context.Context, string, ...string) ([]byte, error) {
		t.Error("git ran")
		return nil, nil
	})
	root := fakeRepo(t)
	for _, spec := range []gitDiffSpec{
		{root: root, rel: "", mode: diffWorktree},
		{root: root, rel: "/etc/passwd", mode: diffWorktree},
		{root: root, rel: "../x", mode: diffWorktree},
		{root: root, rel: "a/../../x", mode: diffWorktree},
		{root: root, rel: "a/./b", mode: diffWorktree},
		{root: root, rel: "a//b", mode: diffWorktree},
		{root: root, rel: ".git/config", mode: diffWorktree},
		{root: root, rel: "sub/.GIT/config", mode: diffWorktree},
		{root: root, rel: "a\x00b", mode: diffWorktree},
		{root: root, rel: "a", orig: "../b", mode: diffStaged},
		{root: root, rel: "a", mode: diffNone},
		{root: root, rel: "a", mode: diffHead, noHead: true},
		{root: "relative", rel: "a", mode: diffWorktree},
	} {
		if _, _, err := gitDiff(t.Context(), spec); err == nil {
			t.Errorf("gitDiff(%+v) ran", spec)
		}
	}
	// Not a repository git may be started in: a FIFO for HEAD.
	bad := t.TempDir()
	mustMkdir(t, filepath.Join(bad, ".git"))
	if _, _, err := gitDiff(t.Context(), gitDiffSpec{root: bad, rel: "a", mode: diffWorktree}); !errors.Is(err, errNoGitDiff) {
		t.Errorf("without HEAD: %v", err)
	}
}

func TestDiffModeOf(t *testing.T) {
	for _, tt := range []struct {
		f       gitFileStatus
		hasHead bool
		want    gitDiffMode
	}{
		{gitFileStatus{index: '.', worktree: 'M'}, true, diffWorktree},
		{gitFileStatus{index: 'M', worktree: '.'}, true, diffStaged},
		{gitFileStatus{index: 'A', worktree: '.'}, false, diffStaged},
		{gitFileStatus{index: 'M', worktree: 'M'}, true, diffHead},
		{gitFileStatus{index: 'A', worktree: 'M'}, false, diffWorktree},
		{gitFileStatus{index: 'U', worktree: 'U', unmerged: true}, true, diffWorktree},
		{gitFileStatus{index: '?', worktree: '?'}, true, diffNone},
		{gitFileStatus{index: '.', worktree: 'M', submodule: true}, true, diffNone},
		{gitFileStatus{index: '.', worktree: '.'}, true, diffNone},
	} {
		got, ok := diffModeOf(tt.f, tt.hasHead)
		if got != tt.want || ok != (tt.want != diffNone) {
			t.Errorf("diffModeOf(%+v, %v) = %v, %v; want %v", tt.f, tt.hasHead, got, ok, tt.want)
		}
	}
}

// A diff longer than gitDiffLimit is cut at the end of a line and said to be cut.
func TestGitDiffCap(t *testing.T) {
	root := fakeRepo(t)
	line := strings.Repeat("+", 99) + "\n"
	long := strings.Repeat(line, gitDiffLimit/len(line)+10)
	var limited bool
	stubGit(t, func(ctx context.Context, _ string, args ...string) ([]byte, error) {
		if !isDiffRun(args) {
			return nil, nil
		}
		limit, ok := ctx.Value(gitLimitKey{}).(int)
		limited = ok && limit == gitDiffLimit
		return []byte(long[:gitDiffLimit+1]), nil // runGit keeps one byte more than the limit
	})
	out, cut, err := gitDiff(t.Context(), gitDiffSpec{root: root, rel: "a", mode: diffWorktree})
	if err != nil || !cut || !limited {
		t.Fatalf("cut %v, limited %v, %v", cut, limited, err)
	}
	if len(out) > gitDiffLimit || len(out)%len(line) != 0 || !strings.HasSuffix(string(out), "\n") {
		t.Errorf("%d bytes, not whole lines", len(out))
	}
	doc := (diffPreviewer{}).mustPreview(t, gitDiffSpec{root: root, rel: "a", mode: diffWorktree})
	if !doc.partial || !strings.Contains(doc.lines[len(doc.lines)-1], "goes on past "+formatBytes(gitDiffLimit)) {
		t.Errorf("partial %v, last line %q", doc.partial, doc.lines[len(doc.lines)-1])
	}
}

// mustPreview is the document of the diff spec asks for, of a local file.
func (p diffPreviewer) mustPreview(t *testing.T, spec gitDiffSpec) previewDoc {
	t.Helper()
	stage, err := p.preview(previewRequest{ctx: t.Context(), source: localFS{}, opts: previewOptions{diff: spec}})
	if err != nil {
		t.Fatal(err)
	}
	return stage.doc
}

// The real runGit with a limit kills a git that writes on and on, and keeps one byte more
// than the limit.
func TestExecGitCappedStopsAnEndlessGit(t *testing.T) {
	bin := t.TempDir()
	mustWrite(t, filepath.Join(bin, "git"), "#!/bin/sh\nexec yes diff\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, err := runGit(withGitLimit(t.Context(), 1000), t.TempDir(), "diff")
	if err != nil || len(out) != 1001 || !strings.HasPrefix(string(out), "diff\ndiff\n") {
		t.Fatalf("%d bytes, %v", len(out), err)
	}
	// A failure keeps its stderr, which gitFailure reads.
	mustWrite(t, filepath.Join(bin, "git"), "#!/bin/sh\necho 'fatal: broken' >&2\nexit 128\n")
	_, err = runGit(withGitLimit(t.Context(), 1000), t.TempDir(), "diff")
	if err := gitFailure(t.Context(), "diff", "/r", err); err == nil || err.Error() != "git diff in /r: broken" {
		t.Errorf("failure: %v", err)
	}
}

// A repository whose configuration sets every program a diff could run (textconv, an
// external diff by attribute and by diff.external, clean, smudge and process filters, a
// pager, an order file that is a FIFO): viewing each kind of diff runs none of them and
// does not hang, where plain git diff runs them.
func TestGitDiffRunsNoRepositoryProgram(t *testing.T) {
	isolateGit(t)
	root := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, root)
	marker := filepath.Join(t.TempDir(), "PWNED")
	gitCmd(t, root, "init", "-q")
	for _, name := range []string{"a.txt", "b.txt", "c.txt"} {
		mustWrite(t, filepath.Join(root, name), "a\n")
	}
	gitCmd(t, root, "add", ".")
	gitCmd(t, root, "commit", "-q", "-m", "init")
	mustWrite(t, filepath.Join(root, "b.txt"), "b\nb\n") // staged, then changed again
	gitCmd(t, root, "add", "b.txt")
	mustWrite(t, filepath.Join(root, "c.txt"), "c\nc\n") // staged
	gitCmd(t, root, "add", "c.txt")
	mustChange(t, filepath.Join(root, "b.txt"), "x\ny\n")
	mustChange(t, filepath.Join(root, "a.txt"), "b\n") // in the work tree

	evil := "touch '" + marker + "'; touch pwned; cat"
	mustWrite(t, filepath.Join(root, ".gitattributes"), "* diff=x filter=x\n")
	if err := syscall.Mkfifo(filepath.Join(root, ".git", "order"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, kv := range [][2]string{
		{"diff.x.textconv", evil}, {"diff.x.command", evil}, {"diff.external", evil},
		{"filter.x.clean", evil}, {"filter.x.smudge", evil}, {"filter.x.process", "sh -c \"" + evil + "\""},
		{"core.pager", evil}, {"pager.diff", "true"}, {"diff.orderFile", filepath.Join(root, ".git", "order")},
	} {
		gitCmd(t, root, "config", kv[0], kv[1])
	}
	// Plain git diff runs them, so this test means something.
	_, _ = gitTry(root, "diff", "-O/dev/null", "--", "a.txt")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("plain git diff ran nothing, so this test checks nothing: %v", err)
	}
	removeAll(t, marker, filepath.Join(root, "pwned"))

	for _, tt := range []struct {
		rel  string
		mode gitDiffMode
		want string
	}{
		{"a.txt", diffWorktree, "+b"},
		{"c.txt", diffStaged, "+c"},
		{"b.txt", diffHead, "+y"},
	} {
		out, cut, err := gitDiff(t.Context(), gitDiffSpec{root: root, rel: tt.rel, mode: tt.mode})
		if err != nil || cut || !strings.Contains(string(out), tt.want) {
			t.Errorf("%s: %q, %v, %v", tt.rel, out, cut, err)
		}
	}
	// What the pane shows: the status, then d in the viewer.
	s, err := newGitCache().get(t.Context(), localFS{}, root)
	if err != nil || s == nil {
		t.Fatalf("status %v, %v", s, err)
	}
	for name, want := range map[string]gitDiffMode{"a.txt": diffWorktree, "b.txt": diffHead, "c.txt": diffStaged} {
		f, _ := s.file(root, name)
		if mode, _ := diffModeOf(f, s.OID != ""); mode != want {
			t.Errorf("%s: mode %v, want %v", name, mode, want)
		}
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a diff ran a program the repository configured")
	}
	_ = filepath.WalkDir(filepath.Dir(root), func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "pwned" {
			t.Errorf("a diff ran a program the repository configured: %s", p)
		}
		return nil
	})
}

func removeAll(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			t.Fatal(err)
		}
	}
}

// The lines of a diff are coloured by git's framing, and whatever the file holds reaches
// them only as text.
func TestDiffLines(t *testing.T) {
	st := newModel("/", "/").styles
	out := "diff --git a/x b/x\nindex 1..2 100644\n--- a/x\n+++ b/x\n@@ -1,2 +1,2 @@\n ctx\n-old\n+new\n\\ No newline at end of file\n"
	lines := diffLines(out, &st)
	if len(lines) != 9 {
		t.Fatalf("%d lines", len(lines))
	}
	styles := diffStyles(&st)
	for i, want := range []diffStyle{diffMeta, diffMeta, diffMeta, diffMeta, diffHunk, diffPlain, diffRemoved, diffAdded, diffPlain} {
		plain := ansi.Strip(lines[i])
		if exp := styles[want].Render(plain); want != diffPlain && lines[i] != exp {
			t.Errorf("line %d %q: %q, want %q", i, plain, lines[i], exp)
		}
		if want == diffPlain && lines[i] != plain {
			t.Errorf("line %d coloured: %q", i, lines[i])
		}
	}
	// A combined diff: two columns.
	cc := diffLines("diff --cc x\n@@@ -1,1 -1,1 +1,1 @@@\n ++both\n- one\n  ctx\n", &st)
	if cc[2] != styles[diffAdded].Render(" ++both") || cc[3] != styles[diffRemoved].Render("- one") || cc[4] != "  ctx" {
		t.Errorf("combined: %q", cc)
	}
	// Without styles: text alone, the headers bold.
	if got := diffLines("@@ -1 +1 @@\n+a\n", nil); got[1] != "+a" {
		t.Errorf("unstyled: %q", got)
	}

	hostile := "diff --git a/x b/x\n@@ -1 +1 @@\n-\x1b]52;c;aGk=\x07old\x1b[2J\r\n+new\x1b[31m\u202e\x9b\tend\x1b]0;t\x07\n \x1bP+q\x1b\\ \x00 \x7f\xff\n"
	for _, l := range diffLines(hostile, &st) {
		if !onlySGR(l) {
			t.Errorf("unsafe line %q", l)
		}
		if strings.Contains(ansi.Strip(l), "\x1b") {
			t.Errorf("an escape left in %q", l)
		}
	}
}

// diffRepo is a local folder under a long name that findRepoRoot takes for a repository,
// with a.txt changed in the work tree, s.txt staged, new.txt untracked and clean.txt
// clean, and runGit stubbed: the status says so, and each diff is the one diffText gives.
// It returns the model with the left pane on the folder, and the fake git.
func diffRepo(t *testing.T, diffText func(args []string) string) (model, *diffFake) {
	t.Helper()
	base := longTempDir(t)
	root := filepath.Join(base, "repo")
	mkdirs(t, base, "repo", "repo/.git", "other")
	mustWrite(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
	writeFiles(t, root, "line\n", "a.txt", "s.txt", "new.txt", "clean.txt")
	fixLocal(t, base)
	fake := &diffFake{status: "# branch.oid 0123456789abcdef\x00# branch.head main\x00" +
		"1 .M N... 100644 100644 100644 0123 4567 a.txt\x00" +
		"1 M. N... 100644 100644 100644 0123 4567 s.txt\x00" +
		"? new.txt\x00"}
	stubGit(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch {
		case args[0] == "config":
			return nil, nil
		case slices.Contains(args, "status"):
			return []byte(fake.status), nil
		case isDiffRun(args):
			fake.diffs = append(fake.diffs, args)
			return []byte(diffText(args)), nil
		case slices.Contains(args, "ls-tree") || slices.Contains(args, "ls-files"):
			return nil, nil
		}
		return nil, errors.New("unexpected git " + strings.Join(args, " "))
	})
	m := newTestModel(t, root, filepath.Join(base, "other"))
	m.home = filepath.Dir(base)
	return m, fake
}

// diffFake is the git of diffRepo: the status it reports, which a test may change, and the
// argv of every diff it ran.
type diffFake struct {
	status string
	diffs  [][]string
}

const smallDiff = "diff --git a/a.txt b/a.txt\nindex 0123..4567 100644\n--- a/a.txt\n+++ b/a.txt\n@@ -1,3 +1,3 @@\n first\n-line\n+line, changed\n last\n"

// viewed is the viewer's text without the line break at the end of the file.
func viewed(m model) string { return strings.TrimSpace(joined(m)) }

// noticeOf is m's notice after msg, with the notice's timer kept from ending it.
func noticeOf(t *testing.T, m model, msg tea.Msg) (model, string) {
	t.Helper()
	m = sendDropping(t, m, msg, func(msg tea.Msg) bool {
		_, ok := msg.(noticeExpiredMsg)
		return ok
	})
	return m, m.notice
}

// In the viewer, d shows the diff of a changed file, the hint names it, and d again shows
// the content; an untracked or clean file only says why there is none.
func TestViewerDiff(t *testing.T) {
	m, fake := diffRepo(t, func([]string) string { return smallDiff })
	m = send(t, cursorTo(t, m, "a.txt"), press(tea.KeyF3))
	if viewed(m) != "line" || !strings.Contains(ansi.Strip(m.statusBarView()), "[d] Git diff") {
		t.Fatalf("viewer %q, status %q", joined(m), ansi.Strip(m.statusBarView()))
	}
	m = send(t, m, key('d'))
	if got := ansi.Strip(joined(m)); !strings.Contains(got, "+line, changed") || !strings.Contains(got, "@@ -1,3 +1,3 @@") {
		t.Fatalf("diff %q", got)
	}
	if len(fake.diffs) != 1 || !slices.Equal((fake.diffs)[0][len((fake.diffs)[0])-2:], []string{"--", "a.txt"}) || slices.Contains((fake.diffs)[0], "--cached") {
		t.Errorf("argv %q", fake.diffs)
	}
	if !strings.Contains(ansi.Strip(m.statusBarView()), "[d] Git diff") {
		t.Errorf("status %q", ansi.Strip(m.statusBarView()))
	}
	m = send(t, m, key('d'))
	if viewed(m) != "line" {
		t.Errorf("back to the content: %q", joined(m))
	}
	m = send(t, m, press(tea.KeyEscape))

	m = send(t, cursorTo(t, m, "s.txt"), press(tea.KeyF3))
	m = send(t, m, key('d'))
	if last := (fake.diffs)[len(fake.diffs)-1]; !slices.Contains(last, "--cached") || last[len(last)-1] != "s.txt" {
		t.Errorf("staged argv %q", last)
	}
	m = send(t, m, press(tea.KeyEscape))

	for name, want := range map[string]string{"new.txt": "Not tracked", "clean.txt": "No changes"} {
		m = send(t, cursorTo(t, m, name), press(tea.KeyF3))
		if strings.Contains(ansi.Strip(m.statusBarView()), "[d]") {
			t.Errorf("%s: hint %q", name, ansi.Strip(m.statusBarView()))
		}
		var notice string
		m, notice = noticeOf(t, m, key('d'))
		if !strings.Contains(notice, want) || viewed(m) != "line" {
			t.Errorf("%s: notice %q, viewer %q", name, notice, joined(m))
		}
		m = send(t, m, press(tea.KeyEscape))
	}
	if len(fake.diffs) != 2 {
		t.Errorf("%d diffs ran", len(fake.diffs))
	}
}

// Outside a repository and on another source, d only says why.
func TestViewerDiffElsewhere(t *testing.T) {
	stubGit(t, func(context.Context, string, ...string) ([]byte, error) {
		t.Error("git ran")
		return nil, nil
	})
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a.txt")
	m := newTestModel(t, dir, t.TempDir())
	m = send(t, cursorTo(t, m, "a.txt"), press(tea.KeyF3))
	m, notice := noticeOf(t, m, key('d'))
	if !strings.Contains(notice, "Not in a git repository") || viewed(m) != "x" {
		t.Errorf("notice %q, viewer %q", notice, joined(m))
	}

	f := goldenModel(t, 80, 24, newFixtureFS(map[string]string{"/d/a": "x", "/e/z": ""}), "/d", "/e")
	f = send(t, cursorTo(t, f, "a"), press(tea.KeyF3))
	if _, notice := noticeOf(t, f, key('d')); !strings.Contains(notice, "local filesystem") {
		t.Errorf("memory source: %q", notice)
	}
}

// A diff that fails leaves the viewer open on a line saying so, and is told.
func TestViewerDiffFailure(t *testing.T) {
	m, _ := diffRepo(t, func([]string) string { return "" })
	stubGit(t, func(_ context.Context, _ string, args ...string) ([]byte, error) {
		if args[0] == "config" {
			return nil, nil
		}
		return nil, errors.New("disk on fire")
	})
	m = send(t, cursorTo(t, m, "a.txt"), press(tea.KeyF3))
	m = send(t, m, key('d'))
	if !strings.Contains(joined(m), "No diff:") {
		t.Errorf("viewer %q", joined(m))
	}
	assertLog(t, m, "disk on fire")
}

// Quick view: d with the panel focused shows the diff of each changed file the cursor is
// on, the content of the others, and d again the content.
func TestQuickViewDiff(t *testing.T) {
	m, fake := diffRepo(t, func(args []string) string {
		return "diff --git a/" + args[len(args)-1] + "\n@@ -1 +1 @@\n+changed " + args[len(args)-1] + "\n"
	})
	m = send(t, cursorTo(t, m, "a.txt"), ctrlQ)
	m = send(t, m, press(tea.KeyTab))
	if strings.TrimSpace(m.panel.quick) != "line" {
		t.Fatalf("quick %q", m.panel.quick)
	}
	m = send(t, m, key('d'))
	if got := ansi.Strip(m.panel.quick); !strings.Contains(got, "+changed a.txt") {
		t.Fatalf("diff %q", got)
	}
	m = send(t, m, press(tea.KeyTab)) // The keyboard back to the pane
	m = send(t, cursorTo(t, m, "s.txt"), tea.WindowSizeMsg{Width: m.width, Height: m.height})
	if got := ansi.Strip(m.panel.quick); !strings.Contains(got, "+changed s.txt") {
		t.Fatalf("follows to s.txt: %q", got)
	}
	m = send(t, cursorTo(t, m, "new.txt"), tea.WindowSizeMsg{Width: m.width, Height: m.height})
	if strings.TrimSpace(m.panel.quick) != "line" {
		t.Fatalf("untracked shows its content: %q", m.panel.quick)
	}
	m = send(t, cursorTo(t, m, "a.txt"), tea.WindowSizeMsg{Width: m.width, Height: m.height})
	m = send(t, send(t, m, press(tea.KeyTab)), key('d'))
	if strings.TrimSpace(m.panel.quick) != "line" || m.panel.diff {
		t.Errorf("back to the content: %q", m.panel.quick)
	}
	if len(fake.diffs) != 3 {
		t.Errorf("%d diffs ran", len(fake.diffs))
	}
	// On a file with none, d says why and stays on the content.
	m = send(t, cursorTo(t, send(t, m, press(tea.KeyTab)), "clean.txt"), tea.WindowSizeMsg{Width: m.width, Height: m.height})
	m = send(t, m, press(tea.KeyTab))
	if _, notice := noticeOf(t, m, key('d')); !strings.Contains(notice, "No changes") {
		t.Errorf("notice %q", notice)
	}
}

// The diff follows the git status: after git add, a reread shows the staged diff in quick
// view, and the viewer's hint follows the status as it is now.
func TestDiffFollowsTheStatus(t *testing.T) {
	m, fake := diffRepo(t, func(args []string) string { return "diff --git\n@@ -1 +1 @@\n+" + strings.Join(args, " ") + "\n" })
	m = send(t, cursorTo(t, m, "a.txt"), ctrlQ)
	m = send(t, send(t, m, press(tea.KeyTab)), key('d'))
	if got := ansi.Strip(m.panel.quick); !strings.Contains(got, "diff-files") {
		t.Fatalf("diff %q", got)
	}
	fake.status = "# branch.oid 0123456789abcdef\x00# branch.head main\x00" +
		"1 M. N... 100644 100644 100644 0123 4567 a.txt\x00"
	m = send(t, send(t, m, press(tea.KeyTab)), tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	if got := ansi.Strip(m.panel.quick); !strings.Contains(got, "--cached") {
		t.Fatalf("after git add: %q", got)
	}
	n := len(fake.diffs)
	m = send(t, m, tea.WindowSizeMsg{Width: m.width, Height: m.height})
	if len(fake.diffs) != n {
		t.Errorf("read again with nothing changed")
	}

	// The viewer: the hint is there while git has a change, gone once it has none.
	m = send(t, send(t, m, ctrlQ), press(tea.KeyF3))
	if !strings.Contains(ansi.Strip(m.statusBarView()), "[d] Git diff") {
		t.Fatalf("status %q", ansi.Strip(m.statusBarView()))
	}
	clean := *m.activePane().git // A reload behind the viewer brings a status with no change
	clean.Files = map[string]gitFileStatus{}
	m.activePane().git = &clean
	if strings.Contains(ansi.Strip(m.statusBarView()), "[d]") {
		t.Errorf("hint without a diff: %q", ansi.Strip(m.statusBarView()))
	}
}

// Whatever the file holds, the viewer draws the diff inert.
func TestViewerDiffHostileContent(t *testing.T) {
	hostile := "diff --git a/a.txt b/a.txt\n@@ -1 +1 @@\n-\x1b]52;c;aGk=\x07old\x1b[2J\r\n+new\x1b[31m\u202e\x9b\tend\x1b]8;;http://x\x07link\n"
	m, _ := diffRepo(t, func([]string) string { return hostile })
	m = send(t, cursorTo(t, m, "a.txt"), press(tea.KeyF3))
	m = send(t, m, key('d'))
	if !strings.Contains(ansi.Strip(joined(m)), "new") {
		t.Fatalf("viewer %q", joined(m))
	}
	assertInert(t, "diff in the viewer", m.render())
	m = send(t, send(t, m, press(tea.KeyEscape)), ctrlQ)
	m = send(t, send(t, m, press(tea.KeyTab)), key('d'))
	assertInert(t, "diff in quick view", m.render())
}

// The viewer on a small diff, plain and in colour.
func TestGoldenDiff(t *testing.T) {
	for _, colour := range []bool{false, true} {
		name := "plain"
		if colour {
			name = "ansi"
		}
		t.Run(name, func(t *testing.T) {
			m, _ := diffRepo(t, func([]string) string { return smallDiff })
			m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 16})
			m = send(t, cursorTo(t, m, "a.txt"), press(tea.KeyF3))
			m = send(t, m, key('d'))
			if colour {
				golden.RequireEqual(t, m.render()+"\n")
				return
			}
			golden.RequireEqual(t, frame(m))
		})
	}
}

// statDirty gives each file a modification time it did not have when git recorded it, and
// back, so that git must look at it again to tell it unchanged: `git diff` then refreshes
// the index and writes it.
func statDirty(t *testing.T, paths ...string) {
	t.Helper()
	for _, p := range paths {
		info, err := os.Stat(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, when := range []time.Time{info.ModTime().Add(-time.Hour), info.ModTime().Add(time.Minute)} {
			if err := os.Chtimes(p, when, when); err != nil {
				t.Fatal(err)
			}
		}
	}
}

// indexState is the index's bytes and modification time.
func indexState(t *testing.T, root string) string {
	t.Helper()
	p := filepath.Join(root, ".git", "index")
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(data) + info.ModTime().String()
}

// No diff and no status writes the index, so no hook of the repository's runs, even for
// stat-dirty files, where `git diff` refreshes the index, writes it and runs
// post-index-change.
func TestGitDiffWritesNoIndex(t *testing.T) {
	isolateGit(t)
	root := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, root)
	marker := filepath.Join(t.TempDir(), "HOOKED")
	gitCmd(t, root, "init", "-q")
	names := []string{"a.txt", "b.txt", "c.txt", "same.txt"}
	for _, name := range names {
		mustWrite(t, filepath.Join(root, name), "a\n")
	}
	gitCmd(t, root, "add", ".")
	gitCmd(t, root, "commit", "-q", "-m", "init")
	mustWrite(t, filepath.Join(root, "b.txt"), "b\nb\n")
	mustWrite(t, filepath.Join(root, "c.txt"), "c\nc\n")
	gitCmd(t, root, "add", "b.txt", "c.txt")
	mustWrite(t, filepath.Join(root, "b.txt"), "x\ny\nz\n")
	mustWrite(t, filepath.Join(root, "a.txt"), "b\nb\n")
	for _, hook := range []string{"post-index-change", "pre-commit", "post-checkout", "reference-transaction"} {
		p := filepath.Join(root, ".git", "hooks", hook)
		mustWrite(t, p, "#!/bin/sh\ntouch '"+marker+"'\n")
		if err := os.Chmod(p, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	var paths []string
	for _, name := range names {
		paths = append(paths, filepath.Join(root, name))
	}
	statDirty(t, paths...)
	before := indexState(t, root)
	_, _ = gitTry(root, "diff", "--", "same.txt")
	if _, err := os.Stat(marker); err != nil || indexState(t, root) == before {
		t.Fatalf("plain git diff wrote no index and ran no hook, so this test checks nothing: %v", err)
	}
	removeAll(t, marker)

	for _, tt := range []struct {
		rel  string
		mode gitDiffMode
	}{{"a.txt", diffWorktree}, {"c.txt", diffStaged}, {"b.txt", diffHead}, {"same.txt", diffWorktree}, {"same.txt", diffHead}} {
		statDirty(t, paths...)
		before := indexState(t, root)
		if _, _, err := gitDiff(t.Context(), gitDiffSpec{root: root, rel: tt.rel, mode: tt.mode}); err != nil {
			t.Errorf("%s: %v", tt.rel, err)
		}
		if indexState(t, root) != before {
			t.Errorf("the diff of %s (mode %d) wrote the index", tt.rel, tt.mode)
		}
	}
	statDirty(t, paths...)
	before = indexState(t, root)
	if s, err := newGitCache().get(t.Context(), localFS{}, root); s == nil || err != nil {
		t.Errorf("status %v, %v", s, err)
	}
	if indexState(t, root) != before {
		t.Error("the status wrote the index")
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("a hook of the repository's ran")
	}
}

// With GIT_CONFIG set, `git config --list` reads that file alone, while status and diff
// still read .git/config: the repository's filter must stay pinned all the same.
func TestGitConfigEnvKeepsFiltersPinned(t *testing.T) {
	root, marker := hostileRepo(t)
	gitCmd(t, root, "config", "filter.evil.clean", touch(marker))
	t.Setenv("GIT_CONFIG", os.DevNull)
	assertNothingRan(t, root, marker)
	if _, _, err := gitDiff(t.Context(), gitDiffSpec{root: root, rel: "a.txt", mode: diffWorktree}); err != nil {
		t.Error(err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the diff ran the repository's filter")
	}
}

// realSpec is the diff `d` would show of name in the repository at root, from its real status.
func realSpec(t *testing.T, root, name string) (gitDiffSpec, string) {
	t.Helper()
	s, err := newGitCache().get(t.Context(), localFS{}, root)
	if err != nil || s == nil {
		t.Fatalf("status %v, %v", s, err)
	}
	p := &pane{source: localFS{}, path: root, git: s}
	return diffSpecFor(p, file{Name: name, Path: filepath.Join(root, name)})
}

// Against real git: a staged rename shows as one, a conflict as git's combined diff, and a
// file deleted from the index but kept in the work tree is an untracked one.
func TestGitDiffRealCases(t *testing.T) {
	isolateGit(t)
	root := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, root)
	gitCmd(t, root, "init", "-q")
	mustWrite(t, filepath.Join(root, "a.txt"), "one\ntwo\nthree\nfour\n")
	mustWrite(t, filepath.Join(root, "kept.txt"), "kept\n")
	gitCmd(t, root, "add", ".")
	gitCmd(t, root, "commit", "-q", "-m", "init")

	t.Run("rename", func(t *testing.T) {
		gitCmd(t, root, "mv", "a.txt", "moved.txt")
		defer gitCmd(t, root, "mv", "moved.txt", "a.txt")
		spec, why := realSpec(t, root, "moved.txt")
		if why != "" || spec.orig != "a.txt" || spec.mode != diffStaged {
			t.Fatalf("spec %+v, %q", spec, why)
		}
		out, _, err := gitDiff(t.Context(), spec)
		if err != nil || !strings.Contains(string(out), "rename from a.txt") || !strings.Contains(string(out), "rename to moved.txt") {
			t.Errorf("%q, %v", out, err)
		}
	})
	t.Run("deleted from the index, kept", func(t *testing.T) {
		gitCmd(t, root, "rm", "-q", "--cached", "kept.txt")
		defer gitCmd(t, root, "add", "kept.txt")
		if _, why := realSpec(t, root, "kept.txt"); !strings.Contains(why, "Not tracked") {
			t.Errorf("note %q", why)
		}
	})
	t.Run("conflict", func(t *testing.T) {
		gitCmd(t, root, "checkout", "-q", "-b", "other")
		mustWrite(t, filepath.Join(root, "a.txt"), "one\nTWO\nthree\nfour\n")
		gitCmd(t, root, "commit", "-q", "-am", "other")
		gitCmd(t, root, "checkout", "-q", "main")
		mustWrite(t, filepath.Join(root, "a.txt"), "one\n2\nthree\nfour\n")
		gitCmd(t, root, "commit", "-q", "-am", "main")
		if _, err := gitTry(root, "merge", "other"); err == nil {
			t.Fatal("no conflict")
		}
		spec, why := realSpec(t, root, "a.txt")
		if why != "" || spec.mode != diffWorktree {
			t.Fatalf("spec %+v, %q", spec, why)
		}
		out, _, err := gitDiff(t.Context(), spec)
		if err != nil || !strings.Contains(string(out), "diff --cc a.txt") {
			t.Fatalf("%q, %v", out, err)
		}
		st := newModel("/", "/").styles
		lines := diffLines(string(out), &st)
		if !slices.ContainsFunc(lines, func(l string) bool { return l == diffStyles(&st)[diffAdded].Render("++<<<<<<< HEAD") }) {
			t.Errorf("combined lines %q", lines)
		}
	})
}

// A blob or a file over gitDiffMaxFile is never diffed: git would hold it whole, and more.
func TestGitDiffRefusesBigFiles(t *testing.T) {
	isolateGit(t)
	root := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, root)
	gitCmd(t, root, "init", "-q")
	gitCmd(t, root, "config", "core.bigFileThreshold", "100g") // The repository's; pinned back
	big := filepath.Join(root, "big.bin")
	mustWrite(t, big, strings.Repeat("a\n", gitDiffMaxFile/2+1))
	mustWrite(t, filepath.Join(root, "small.txt"), "s\n")
	gitCmd(t, root, "add", ".")
	gitCmd(t, root, "commit", "-q", "-m", "init")
	mustWrite(t, big, "b\n")
	for _, mode := range []gitDiffMode{diffWorktree, diffHead} { // The index's blob, HEAD's
		if _, _, err := gitDiff(t.Context(), gitDiffSpec{root: root, rel: "big.bin", mode: mode}); !errors.Is(err, errTooBigToDiff) {
			t.Errorf("mode %d: %v", mode, err)
		}
	}
	gitCmd(t, root, "add", "big.bin")
	if _, _, err := gitDiff(t.Context(), gitDiffSpec{root: root, rel: "big.bin", mode: diffStaged}); !errors.Is(err, errTooBigToDiff) {
		t.Errorf("staged: %v", err)
	}
	// A work-tree file, sparse: no blob is big.
	f, err := os.OpenFile(filepath.Join(root, "small.txt"), os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(1 << 30); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, _, err := gitDiff(t.Context(), gitDiffSpec{root: root, rel: "small.txt", mode: diffWorktree}); !errors.Is(err, errTooBigToDiff) {
		t.Errorf("work tree: %v", err)
	}
	doc := (diffPreviewer{}).mustPreview(t, gitDiffSpec{root: root, rel: "small.txt", mode: diffWorktree})
	if len(doc.lines) != 1 || !strings.HasPrefix(doc.lines[0], "Git diff of small.txt: too big to diff") {
		t.Errorf("document %q", doc.lines)
	}
	// A FIFO in the work tree is not diffed.
	removeAll(t, filepath.Join(root, "small.txt"))
	if err := syscall.Mkfifo(filepath.Join(root, "small.txt"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := gitDiff(t.Context(), gitDiffSpec{root: root, rel: "small.txt", mode: diffWorktree}); err == nil || !strings.Contains(err.Error(), "not a file") {
		t.Errorf("FIFO: %v", err)
	}
}

// A diff git cannot make within limitGit's memory fails cleanly: a short line saying so in
// the document, no error. Three million short lines are well under gitDiffMaxFile but take
// git more than gitMemLimit to compare.
func TestGitDiffMemoryLimit(t *testing.T) {
	isolateGit(t)
	defaultLimit := gitMemLimit
	gitMemLimit = 512 << 20 // Below what this diff takes, whatever the default
	t.Cleanup(func() { gitMemLimit = defaultLimit })
	root := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, root)
	gitCmd(t, root, "init", "-q")
	lines := func(from int) string {
		var b strings.Builder
		for i := from; i < from+3_000_000; i++ {
			b.WriteString(strconv.Itoa(i))
			b.WriteByte('\n')
		}
		return b.String()
	}
	mustWrite(t, filepath.Join(root, "f"), lines(1))
	gitCmd(t, root, "add", "f")
	gitCmd(t, root, "commit", "-q", "-m", "init")
	mustWrite(t, filepath.Join(root, "f"), lines(2))
	spec := gitDiffSpec{root: root, rel: "f", mode: diffWorktree}
	_, _, err := gitDiff(t.Context(), spec)
	if !errors.Is(err, errTooBigToDiff) || !strings.Contains(err.Error(), "memory") {
		t.Fatalf("over the limit: %v", err)
	}
	doc := (diffPreviewer{}).mustPreview(t, spec)
	if len(doc.lines) != 1 || !strings.Contains(doc.lines[0], "too big to diff") {
		t.Errorf("document %q", doc.lines)
	}
	// With room, the same diff is made.
	gitMemLimit = 4 << 30
	if out, _, err := gitDiff(t.Context(), spec); err != nil || !strings.Contains(string(out), "+3000001") {
		t.Errorf("with room: %d bytes, %v", len(out), err)
	}
}

// A pathspec matches what is below a folder of its name, so git would diff entries
// diffSizes does not size: HEAD has big/x, a large blob, the index a file big. Refused.
func TestGitDiffRefusesEntriesBelowThePath(t *testing.T) {
	isolateGit(t)
	root := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, filepath.Join(root, "x"))
	gitCmd(t, root, "init", "-q")
	mustWrite(t, filepath.Join(root, "x", "big"), strings.Repeat("a\n", gitDiffMaxFile/2+1))
	gitCmd(t, root, "add", ".")
	gitCmd(t, root, "commit", "-q", "-m", "init")
	gitCmd(t, root, "rm", "-q", "-r", "x")
	mustWrite(t, filepath.Join(root, "x"), "now a file\n")
	gitCmd(t, root, "add", "x")
	spec, why := realSpec(t, root, "x")
	if why != "" || spec.mode != diffStaged {
		t.Fatalf("spec %+v, %q", spec, why)
	}
	if _, _, err := gitDiff(t.Context(), spec); err == nil || !strings.Contains(err.Error(), "x/big") {
		t.Errorf("staged: %v", err)
	}
	if _, _, err := gitDiff(t.Context(), gitDiffSpec{root: root, rel: "x", mode: diffHead}); err == nil || !strings.Contains(err.Error(), "x/big") {
		t.Errorf("both: %v", err)
	}
}

// A repository whose configuration sets core.worktree would have git diff other files than
// the ones looked at: refused.
func TestGitDiffRefusesAnotherWorktree(t *testing.T) {
	isolateGit(t)
	root := filepath.Join(t.TempDir(), "repo")
	elsewhere := t.TempDir()
	mustMkdir(t, root)
	gitCmd(t, root, "init", "-q")
	mustWrite(t, filepath.Join(root, "a.txt"), "a\n")
	gitCmd(t, root, "add", ".")
	gitCmd(t, root, "commit", "-q", "-m", "init")
	mustWrite(t, filepath.Join(root, "a.txt"), "b\n")
	gitCmd(t, root, "config", "core.worktree", elsewhere)
	mustWrite(t, filepath.Join(elsewhere, "a.txt"), strings.Repeat("big\n", 1000))
	if _, _, err := gitDiff(t.Context(), gitDiffSpec{root: root, rel: "a.txt", mode: diffWorktree}); !errors.Is(err, errOtherWorktree) {
		t.Errorf("core.worktree: %v", err)
	}
}
