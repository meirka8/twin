package main

import (
	"bufio"
	"context"
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// z joins porcelain records as `git status -z` prints them.
func z(records ...string) []byte { return []byte(strings.Join(records, "\x00") + "\x00") }

func TestParseGitStatusHeaders(t *testing.T) {
	s, err := parseGitStatus(z(
		"# branch.oid 1234567890abcdef1234567890abcdef12345678",
		"# branch.head feature/x",
		"# branch.upstream origin/feature/x",
		"# branch.ab +3 -1",
		"# stash 2",
	))
	if err != nil {
		t.Fatal(err)
	}
	if s.OID != "1234567890abcdef1234567890abcdef12345678" || s.Head != "feature/x" || s.Detached ||
		s.Upstream != "origin/feature/x" || !s.HasAB || s.Ahead != 3 || s.Behind != 1 || s.Dirty != 0 {
		t.Errorf("headers = %+v", s)
	}
	if s.dirMark("/") != gitClean {
		t.Error("a status without records is not clean")
	}

	s, err = parseGitStatus(z("# branch.oid (initial)", "# branch.head (detached)"))
	if err != nil {
		t.Fatal(err)
	}
	if s.OID != "" || s.Head != "" || !s.Detached || s.Upstream != "" || s.HasAB {
		t.Errorf("detached initial = %+v", s)
	}

	if s, err := parseGitStatus(nil); err != nil || s.Dirty != 0 || len(s.Files) != 0 {
		t.Errorf("empty output = %+v, %v", s, err)
	}
}

func TestParseGitStatusRecords(t *testing.T) {
	s, err := parseGitStatus(z(
		"# branch.head main",
		"1 .M N... 100644 100644 100644 aaaa aaaa src/deep/work.go",
		"1 M. N... 100644 100644 100644 aaaa bbbb staged.txt",
		"1 MM N... 100644 100644 100644 aaaa bbbb both.txt",
		"1 A. N... 000000 100644 100644 0000 bbbb with space.txt",
		"1 .M SC.. 160000 160000 160000 aaaa aaaa vendor/lib",
		"2 R. N... 100644 100644 100644 aaaa aaaa R100 docs/new name.md", "old/old name.md",
		"2 C. N... 100644 100644 100644 aaaa aaaa C75 copy.txt", "staged.txt",
		"u UU N... 100644 100644 100644 100644 aaaa bbbb cccc conflict/x.c",
		"? new\nline",
		"? bad\xffname",
		"? fresh/",
	))
	if err != nil {
		t.Fatal(err)
	}
	s.Root = "/r"
	if s.Dirty != 11 {
		t.Errorf("Dirty = %d, want 11", s.Dirty)
	}
	want := map[string]struct {
		dir, name string
		mark      gitMark
	}{
		"unstaged":         {"/r/src/deep", "work.go", gitModified},
		"staged":           {"/r", "staged.txt", gitStaged},
		"staged+unstaged":  {"/r", "both.txt", gitModified},
		"added, spaces":    {"/r", "with space.txt", gitStaged},
		"submodule":        {"/r/vendor", "lib", gitModified},
		"renamed":          {"/r/docs", "new name.md", gitStaged},
		"copied":           {"/r", "copy.txt", gitStaged},
		"unmerged":         {"/r/conflict", "x.c", gitConflicted},
		"newline":          {"/r", "new\nline", gitUntracked},
		"non-UTF-8":        {"/r", "bad\xffname", gitUntracked},
		"untracked dir":    {"/r", "fresh", gitUntracked},
		"in untracked dir": {"/r/fresh/a/b", "c.txt", gitUntracked},
		"clean":            {"/r", "README", gitClean},
		"rolled up":        {"/r", "src", gitModified},
		"rolled up twice":  {"/r/src", "deep", gitModified},
		"conflict wins":    {"/r", "conflict", gitConflicted},
		"rename source":    {"/r", "old", gitStaged},
		"parent entry":     {"/r/src", "..", gitClean},
		"outside the tree": {"/elsewhere", "staged.txt", gitClean},
		"not one entry":    {"/r", "src/deep", gitClean},
	}
	for what, w := range want {
		if got := s.markOf(w.dir, w.name); got != w.mark {
			t.Errorf("%s: markOf(%q, %q) = %d, want %d", what, w.dir, w.name, got, w.mark)
		}
	}
	if s.dirMark("/r") != gitConflicted || s.dirMark("/r/src") != gitModified ||
		s.dirMark("/r/docs") != gitStaged || s.dirMark("/r/fresh") != gitUntracked ||
		s.dirMark("/r/fresh/a") != gitUntracked || s.dirMark("/other") != gitClean {
		t.Error("dirMark does not roll up the paths below")
	}
	if got := s.marks("/r", []string{"..", "src", "README", "both.txt", "fresh"}); len(got) != 5 ||
		got[0] != gitClean || got[1] != gitModified || got[2] != gitClean || got[3] != gitModified || got[4] != gitUntracked {
		t.Errorf("marks = %v", got)
	}

	f, ok := s.file("/r/docs", "new name.md")
	if !ok || f.index != 'R' || f.worktree != '.' || f.orig != "old/old name.md" {
		t.Errorf("rename = %+v, %v", f, ok)
	}
	if f, _ := s.file("/r/vendor", "lib"); !f.submodule {
		t.Error("vendor/lib is a submodule")
	}
	if f, _ := s.file("/r/conflict", "x.c"); !f.unmerged {
		t.Errorf("unmerged = %+v", f)
	}
	if f, _ := s.file("/r", "fresh"); !f.dir {
		t.Error("fresh/ is a directory")
	}
	if _, ok := s.file("/r", "README"); ok {
		t.Error("a clean file has no status")
	}
}

func TestParseGitStatusMalformed(t *testing.T) {
	for _, out := range [][]byte{
		z("1 .M N... 100644 100644 100644 aaaa aaaa"),                   // no path
		z("1 .MX N... 100644 100644 100644 aaaa aaaa a"),                // XY of three letters
		[]byte("2 R. N... 100644 100644 100644 aaaa aaaa R100 new\x00"), // no orig path
		z("u UU N... 100644 100644 100644 aaaa bbbb cccc"),              // no path
		z("?"),
		z("? "),
		z("! ignored"), // never asked for
		z("x something"),
		z("# branch.ab 3 1"),
		[]byte("? a\x00\x00? b\x00"),
	} {
		if s, err := parseGitStatus(out); err == nil {
			t.Errorf("parseGitStatus(%q) = %+v, want an error", out, s)
		}
	}
}

// cfg joins `git config --list --show-scope -z` output from scope, key, value triples.
func cfg(triples ...string) []byte {
	var b strings.Builder
	for i := 0; i+2 < len(triples); i += 3 {
		b.WriteString(triples[i] + "\x00" + triples[i+1] + "\n" + triples[i+2] + "\x00")
	}
	return []byte(b.String())
}

func TestRepoConfigOverrides(t *testing.T) {
	list := append(cfg(
		"global", "filter.lfs.clean", "git-lfs clean -- %f",
		"global", "filter.lfs.required", "true",
		"system", "filter.sys.process", "sysfilter",
		"local", "core.fsmonitor", "evil",
		"local", "filter.lfs.clean", "evil",
		"local", "filter.lfs.required", "false",
		"local", "filter.evil.clean", "evil",
		"local", "filter.evil.clean", "evil again",
		"worktree", "filter.wt.process", "evil",
		"local", "filter.Case.Sensitive.smudge", "evil",
		"local", "filter.x.required", "true",
		"local", "filter.x.textconv", "not a filter key",
		"local", "diff.x.textconv", "not run by status",
		"command", "filter.cmd.clean", "user's -c",
		"local", "filter.cmd.clean", "evil",
		"local", "filter..clean", "empty driver",
		"local", "filter..process", "empty driver",
		"local", "filter..required", "true",
		"local", "filter.oldstyle.clean", "lowered by git",
		"local", "filter.a.b.c.smudge", "dots in the driver",
		"local", "filter.clean", "no driver",
		"local", "filter.Up.CLEAN", "git never lists this case, but it would match",
		"local", "FILTER.up2.Clean", "nor this",
		"local", "filter.x.foo", "not a program",
	), []byte("local\x00filter.sys.process\x00global\x00filter.bool.clean\x00local\x00filter.bool.clean\nevil\x00")...)
	got, err := repoConfigOverrides(list)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{
		"-c", "filter.lfs.clean=git-lfs clean -- %f",
		"-c", "filter.lfs.required=true",
		"-c", "filter.evil.clean=",
		"-c", "filter.wt.process=",
		"-c", "filter.Case.Sensitive.smudge=",
		"-c", "filter.x.required=false",
		"-c", "filter.cmd.clean=user's -c",
		"-c", "filter..clean=",
		"-c", "filter..process=",
		"-c", "filter..required=false",
		"-c", "filter.oldstyle.clean=",
		"-c", "filter.a.b.c.smudge=",
		"-c", "filter.clean=",
		"-c", "filter.Up.CLEAN=",
		"-c", "FILTER.up2.Clean=",
		"-c", "filter.sys.process=sysfilter",
		"-c", "filter.bool.clean",
	}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Errorf("overrides =\n%q\nwant\n%q", got, want)
	}

	for _, key := range []string{"filter.a=b.clean", "filter.=.process", "filter.a=b.REQUIRED"} {
		if args, err := repoConfigOverrides(cfg("local", key, "evil")); err == nil {
			t.Errorf("%s gave %q, want an error", key, args)
		}
	}
	if args, err := repoConfigOverrides([]byte("local\x00filter.a.clean\nx\x00local")); err == nil {
		t.Errorf("a truncated listing gave %q, want an error", args)
	}
	if args, err := repoConfigOverrides(nil); err != nil || len(args) != 0 {
		t.Errorf("no configuration: %q, %v", args, err)
	}
}

func TestFindRepoRoot(t *testing.T) {
	top := t.TempDir()
	repo := filepath.Join(top, "repo")
	mustMkdir(t, filepath.Join(repo, ".git"))
	mustWrite(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	mustMkdir(t, filepath.Join(repo, "a", "b"))
	wt := filepath.Join(top, "wt")
	mustMkdir(t, filepath.Join(wt, "sub"))
	mustWrite(t, filepath.Join(wt, ".git"), "gitdir: "+filepath.Join(repo, ".git", "worktrees", "wt")+"\n")
	notGit := filepath.Join(top, "fake")
	mustMkdir(t, filepath.Join(notGit, ".git")) // a .git without HEAD
	mustMkdir(t, filepath.Join(top, "other"))
	mustWrite(t, filepath.Join(top, "other", ".git"), "not a pointer")
	// repo/link leads into a directory of another repository, and repo/plain into none.
	repo2 := filepath.Join(top, "repo2")
	mustMkdir(t, filepath.Join(repo2, ".git"))
	mustWrite(t, filepath.Join(repo2, ".git", "HEAD"), "ref: refs/heads/main\n")
	mustMkdir(t, filepath.Join(repo2, "sub", "deeper"))
	mustMkdir(t, filepath.Join(top, "plain"))
	for link, target := range map[string]string{
		filepath.Join(repo, "link"):  filepath.Join(repo2, "sub"),
		filepath.Join(repo, "plain"): filepath.Join(top, "plain"),
		filepath.Join(top, "toRepo"): repo,
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}

	for dir, want := range map[string]string{
		repo:                                       repo,
		filepath.Join(repo, "a", "b"):              repo,
		filepath.Join(repo, "a", "b") + "/../":     repo,
		filepath.Join(wt, "sub"):                   wt,
		filepath.Join(repo, ".git"):                "",
		filepath.Join(repo, ".git", "refs"):        "",
		notGit:                                     "",
		filepath.Join(top, "other"):                "",
		top:                                        "",
		"relative/path":                            "",
		filepath.Join(repo, "link"):                "",
		filepath.Join(repo, "link", "deeper"):      "",
		filepath.Join(repo, "plain"):               "",
		filepath.Join(top, "toRepo"):               filepath.Join(top, "toRepo"),
		filepath.Join(top, "toRepo", "a", "b"):     filepath.Join(top, "toRepo"),
		filepath.Join(repo2, "sub", "deeper"):      repo2,
		filepath.Join(top, "toRepo", "link", "x"):  "",
		filepath.Join(top, "missing", "dir", "xx"): "",
	} {
		got, ok := findRepoRoot(dir)
		if got != want || ok != (want != "") {
			t.Errorf("findRepoRoot(%q) = %q, %v, want %q", dir, got, ok, want)
		}
	}
}

// stubGit replaces runGit for the test.
func stubGit(t *testing.T, f func(ctx context.Context, dir string, args ...string) ([]byte, error)) {
	t.Helper()
	old := runGit
	runGit = f
	t.Cleanup(func() { runGit = old })
}

// stubStatus stubs runGit with an empty configuration and status from the function given.
func stubStatus(t *testing.T, status func(ctx context.Context, dir string, args []string) ([]byte, error)) {
	t.Helper()
	stubGit(t, func(ctx context.Context, dir string, args ...string) ([]byte, error) {
		if args[0] == "config" {
			return nil, nil
		}
		return status(ctx, dir, args)
	})
}

// fakeRepo makes a directory that findRepoRoot takes for a repository, without git.
func fakeRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	mustMkdir(t, filepath.Join(root, ".git"))
	mustWrite(t, filepath.Join(root, ".git", "HEAD"), "ref: refs/heads/main\n")
	return root
}

func TestGitCacheNoStatus(t *testing.T) {
	stubGit(t, func(context.Context, string, ...string) ([]byte, error) {
		t.Error("git ran")
		return nil, nil
	})
	c := newGitCache()
	if s, err := c.get(t.Context(), localFS{}, t.TempDir()); s != nil || err != nil {
		t.Errorf("outside a repository: %v, %v", s, err)
	}
	if s, err := c.get(t.Context(), &memSource{}, fakeRepo(t)); s != nil || err != nil {
		t.Errorf("on another source: %v, %v", s, err)
	}
}

func TestGitCacheGitMissing(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	s, err := newGitCache().get(t.Context(), localFS{}, fakeRepo(t))
	if s != nil || err != nil {
		t.Errorf("without git: %v, %v", s, err)
	}
}

// gitExit is the error of a git that printed stderr and exited with 128.
func gitExit(t *testing.T, stderr string) error {
	t.Helper()
	_, err := exec.Command("sh", "-c", `printf '%s\n' "$1" >&2; exit 128`, "sh", stderr).Output()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || len(exitErr.Stderr) == 0 {
		t.Fatalf("no exit error: %v", err)
	}
	return err
}

func TestGitCacheQuietFailures(t *testing.T) {
	for _, stderr := range []string{
		"fatal: not a git repository (or any of the parent directories): .git",
		"fatal: detected dubious ownership in repository at '/media/usb/repo'\nTo add an exception ...",
	} {
		err := gitExit(t, stderr)
		stubGit(t, func(context.Context, string, ...string) ([]byte, error) { return nil, err })
		if s, err := newGitCache().get(t.Context(), localFS{}, fakeRepo(t)); s != nil || err != nil {
			t.Errorf("%q: %v, %v, want no status", stderr, s, err)
		}
	}
	err := gitExit(t, "fatal: bad config line 3 in file .git/config\nmore")
	stubStatus(t, func(context.Context, string, []string) ([]byte, error) { return nil, err })
	root := fakeRepo(t)
	_, err = newGitCache().get(t.Context(), localFS{}, root)
	if err == nil || err.Error() != "git status in "+root+": bad config line 3 in file .git/config" {
		t.Errorf("another failure = %v", err)
	}
}

func TestGitCacheSharesAndInvalidates(t *testing.T) {
	root := fakeRepo(t)
	mustMkdir(t, filepath.Join(root, "sub"))
	var runs atomic.Int32
	stubGit(t, func(_ context.Context, dir string, args ...string) ([]byte, error) {
		if dir != root {
			t.Errorf("git -C %s", dir)
		}
		if args[0] == "config" {
			return cfg("local", "filter.x.clean", "evil"), nil
		}
		runs.Add(1)
		if want := "-c filter.x.clean= " + strings.Join(gitStatusArgs, " "); strings.Join(args, " ") != want {
			t.Errorf("git %v, want %s", args, want)
		}
		return z("# branch.head main", "? sub/x"), nil
	})
	c := newGitCache()
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			s, err := c.get(t.Context(), localFS{}, filepath.Join(root, "sub"))
			if err != nil || s == nil || s.Root != root || s.markOf(root, "sub") != gitUntracked {
				t.Errorf("get = %+v, %v", s, err)
			}
		})
	}
	wg.Wait()
	if n := runs.Load(); n != 1 {
		t.Errorf("git ran %d times for one repository, want once", n)
	}
	c.invalidate(root + "/")
	if _, err := c.get(t.Context(), localFS{}, root); err != nil || runs.Load() != 2 {
		t.Errorf("after invalidate: %v, %d runs", err, runs.Load())
	}
}

func TestGitCacheInvalidateDuringRun(t *testing.T) {
	root := fakeRepo(t)
	started, release := make(chan struct{}), make(chan struct{})
	var runs atomic.Int32
	stubStatus(t, func(context.Context, string, []string) ([]byte, error) {
		if runs.Add(1) == 1 {
			close(started)
			<-release
			return z("# branch.head old"), nil
		}
		return z("# branch.head new"), nil
	})
	c := newGitCache()
	first := make(chan *gitStatus)
	go func() {
		s, _ := c.get(context.Background(), localFS{}, root)
		first <- s
	}()
	<-started
	c.invalidate(root)
	close(release)
	if s := <-first; s == nil || s.Head != "old" {
		t.Errorf("the caller of the invalidated run got %+v", s)
	}
	if s, _ := c.get(t.Context(), localFS{}, root); s == nil || s.Head != "new" {
		t.Errorf("after invalidate during a run, get = %+v, want a new run", s)
	}
}

func TestGitCacheCallerCancel(t *testing.T) {
	root := fakeRepo(t)
	release := make(chan struct{})
	stubStatus(t, func(context.Context, string, []string) ([]byte, error) {
		<-release
		return z("# branch.head main"), nil
	})
	c := newGitCache()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if s, err := c.get(ctx, localFS{}, root); s != nil || !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled get = %v, %v", s, err)
	}
	close(release)
	// The run went on for the next caller (and has finished before the stub is restored).
	if s, err := c.get(t.Context(), localFS{}, root); err != nil || s == nil || s.Head != "main" {
		t.Errorf("get after a cancelled one = %+v, %v", s, err)
	}
}

func TestGitCacheTimeoutBackOff(t *testing.T) {
	root := fakeRepo(t)
	old := gitTimeout
	gitTimeout = time.Millisecond
	t.Cleanup(func() { gitTimeout = old })
	var runs atomic.Int32
	stubStatus(t, func(ctx context.Context, _ string, _ []string) ([]byte, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Error("git runs without a deadline")
		}
		if runs.Add(1) == 1 {
			<-ctx.Done()
			return nil, errors.New("signal: killed")
		}
		return z("# branch.head main"), nil
	})
	var clock atomic.Int64
	c := newGitCache()
	c.now = func() time.Time { return time.Unix(clock.Load(), 0) }
	timedOut := func(what string) {
		t.Helper()
		s, err := c.get(t.Context(), localFS{}, root)
		if s != nil || !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), root) {
			t.Errorf("%s: get = %v, %v, want the timeout", what, s, err)
		}
		if n := runs.Load(); n != 1 {
			t.Errorf("%s: git ran %d times, want once", what, n)
		}
	}
	timedOut("first get")
	timedOut("get right after")
	c.invalidate(root)
	clock.Add(int64(gitRetryDelay/time.Second) - 1)
	timedOut("invalidated, a second before the delay ends")
	clock.Add(1)
	if s, err := c.get(t.Context(), localFS{}, root); err != nil || s == nil || runs.Load() != 2 {
		t.Errorf("after the delay, get = %v, %v after %d runs, want a new run", s, err, runs.Load())
	}
	c.invalidate(root)
	if _, err := c.get(t.Context(), localFS{}, root); err != nil || runs.Load() != 3 {
		t.Errorf("a status that did not time out was not dropped by invalidate: %v, %d runs", err, runs.Load())
	}
}

func TestGitNotStartedOnAHangingGitDir(t *testing.T) {
	stubGit(t, func(context.Context, string, ...string) ([]byte, error) {
		t.Error("git ran")
		return nil, nil
	})
	fifo := func(p string) {
		t.Helper()
		_ = os.Remove(p)
		if err := syscall.Mkfifo(p, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// worktree makes root/.git a file pointing at a worktree git directory, whose commondir
	// leads to a main git directory.
	worktree := func() (root, gitDir, common string) {
		top := t.TempDir()
		common = filepath.Join(top, "main.git")
		gitDir = filepath.Join(common, "worktrees", "wt")
		root = filepath.Join(top, "wt")
		mustMkdir(t, gitDir)
		mustMkdir(t, root)
		mustWrite(t, filepath.Join(common, "HEAD"), "ref: refs/heads/main\n")
		mustWrite(t, filepath.Join(common, "config"), "")
		mustWrite(t, filepath.Join(gitDir, "HEAD"), "ref: refs/heads/wt\n")
		mustWrite(t, filepath.Join(gitDir, "commondir"), "../..\n")
		mustWrite(t, filepath.Join(root, ".git"), "gitdir: "+gitDir+"\n")
		return root, gitDir, common
	}
	for what, setup := range map[string]func() string{
		"FIFO HEAD": func() string {
			root := fakeRepo(t)
			fifo(filepath.Join(root, ".git", "HEAD"))
			return root
		},
		"FIFO config": func() string {
			root := fakeRepo(t)
			fifo(filepath.Join(root, ".git", "config"))
			return root
		},
		"config a directory": func() string {
			root := fakeRepo(t)
			mustMkdir(t, filepath.Join(root, ".git", "config"))
			return root
		},
		"HEAD a symlink to a FIFO": func() string {
			root := fakeRepo(t)
			fifo(filepath.Join(root, "fifo"))
			_ = os.Remove(filepath.Join(root, ".git", "HEAD"))
			if err := os.Symlink(filepath.Join(root, "fifo"), filepath.Join(root, ".git", "HEAD")); err != nil {
				t.Fatal(err)
			}
			return root
		},
		".git a symlink": func() string {
			root, other := t.TempDir(), fakeRepo(t)
			if err := os.Symlink(filepath.Join(other, ".git"), filepath.Join(root, ".git")); err != nil {
				t.Fatal(err)
			}
			return root
		},
		"worktree HEAD a FIFO": func() string {
			root, gitDir, _ := worktree()
			fifo(filepath.Join(gitDir, "HEAD"))
			return root
		},
		"worktree common config a FIFO": func() string {
			root, _, common := worktree()
			fifo(filepath.Join(common, "config"))
			return root
		},
		"worktree pointing nowhere": func() string {
			root, _, _ := worktree()
			mustWrite(t, filepath.Join(root, ".git"), "gitdir: missing\n")
			return root
		},
	} {
		root := setup()
		if s, err := newGitCache().get(t.Context(), localFS{}, root); s != nil || err != nil {
			t.Errorf("%s: get = %v, %v, want no status", what, s, err)
		}
	}

	// A well-formed worktree passes the check and reaches git.
	root, _, _ := worktree()
	if !checkGitDir(root) {
		t.Error("a well-formed linked worktree was refused")
	}
}

// TestRunGitKillsItsChildren runs the real runGit on a git whose child never ends: when
// the context ends, the child dies with git.
func TestRunGitKillsItsChildren(t *testing.T) {
	bin := t.TempDir()
	fifo := filepath.Join(bin, "pid")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	mustWrite(t, filepath.Join(bin, "git"), "#!/bin/sh\nsleep 60 &\necho $! > '"+fifo+"'\nwait\n")
	if err := os.Chmod(filepath.Join(bin, "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error)
	go func() {
		_, err := runGit(ctx, t.TempDir(), "status")
		done <- err
	}()
	f, err := os.Open(fifo) // blocks until the fake git has started its child
	if err != nil {
		t.Fatal(err)
	}
	line, _ := bufio.NewReader(f).ReadString('\n')
	f.Close()
	pid, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil {
		t.Fatalf("pid %q: %v", line, err)
	}
	cancel()
	if err := <-done; err == nil {
		t.Error("a killed git succeeded")
	}
	// The child was sent SIGKILL with its group before runGit returned; nothing announces
	// its end, so look until it is gone or a zombie.
	for deadline := time.Now().Add(5 * time.Second); ; {
		stat, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
		if err != nil || strings.Contains(string(stat), ") Z ") {
			break
		}
		if time.Now().After(deadline) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			t.Fatal("git's child outlived it")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestGitEnv(t *testing.T) {
	env := []string{"PATH=/bin", "GIT_DIR=/x", "GIT_WORK_TREE=/y", "LC_ALL=de_DE", "GIT_CONFIG_GLOBAL=/g",
		"GIT_NO_LAZY_FETCH=0", "GIT_ALLOW_PROTOCOL=ext:ssh", "GIT_CEILING_DIRECTORIES=/elsewhere",
		"GIT_CONFIG=/dev/null", "GIT_LITERAL_PATHSPECS=1", "GIT_GLOB_PATHSPECS=1", "GIT_NOGLOB_PATHSPECS=1",
		"GIT_ICASE_PATHSPECS=1"}
	got := gitEnv(env, "/home/u")
	want := "PATH=/bin GIT_CONFIG_GLOBAL=/g LC_ALL=C GIT_NO_LAZY_FETCH=1 GIT_ALLOW_PROTOCOL= GIT_CEILING_DIRECTORIES=/home/u"
	if strings.Join(got, " ") != want {
		t.Errorf("gitEnv = %q", got)
	}
	if got := gitEnv(env, ""); strings.Contains(strings.Join(got, " "), "CEILING") {
		t.Errorf("gitEnv without a ceiling = %q", got)
	}
}

func TestGitCeiling(t *testing.T) {
	top := t.TempDir()
	real := filepath.Join(top, "a", "repo")
	mustMkdir(t, real)
	if err := os.Symlink(real, filepath.Join(top, "link")); err != nil {
		t.Fatal(err)
	}
	resolvedTop, err := filepath.EvalSymlinks(top)
	if err != nil {
		t.Fatal(err)
	}
	if got := gitCeiling(filepath.Join(top, "link")); got != filepath.Join(resolvedTop, "a") {
		t.Errorf("through a symlink, the ceiling is %q, want the real parent", got)
	}
	if got := gitCeiling("/"); got != "" {
		t.Errorf("gitCeiling(/) = %q", got)
	}
}

// gitCmd runs git for a test, outside the user's configuration (see isolateGit).
func gitCmd(t *testing.T, dir string, args ...string) {
	t.Helper()
	if out, err := gitTry(dir, args...); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

func gitTry(dir string, args ...string) ([]byte, error) {
	return exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@t",
		"-c", "init.defaultBranch=main", "-c", "commit.gpgsign=false", "-c", "protocol.file.allow=always"},
		args...)...).CombinedOutput()
}

// isolateGit keeps the user's git configuration out of a test with a real repository.
func isolateGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func TestGitStatusOfRealRepository(t *testing.T) {
	isolateGit(t)
	top := t.TempDir()
	root := filepath.Join(top, "repo")
	mustMkdir(t, filepath.Join(root, "sub", "deep"))
	gitCmd(t, root, "init", "-q")
	for name, data := range map[string]string{
		"a.txt": "a", "sub/deep/m.txt": "m", "old.txt": "old", "with space.txt": "s", "clean.txt": "c",
		"sub/clean.txt": "c",
	} {
		mustWrite(t, filepath.Join(root, name), data)
	}
	mustWrite(t, filepath.Join(root, ".gitignore"), "*.log\n")
	gitCmd(t, root, "add", ".")
	gitCmd(t, root, "commit", "-q", "-m", "init")

	mustWrite(t, filepath.Join(root, "a.txt"), "staged")
	gitCmd(t, root, "add", "a.txt")
	mustWrite(t, filepath.Join(root, "sub", "deep", "m.txt"), "modified")
	mustWrite(t, filepath.Join(root, "with space.txt"), "modified")
	gitCmd(t, root, "mv", "old.txt", "new.txt")
	mustWrite(t, filepath.Join(root, "new\nline"), "u")
	mustWrite(t, filepath.Join(root, "bad\xffname"), "u")
	mustMkdir(t, filepath.Join(root, "fresh"))
	mustWrite(t, filepath.Join(root, "fresh", "x.txt"), "u")
	mustWrite(t, filepath.Join(root, "debug.log"), "ignored")

	// Asked from a subdirectory: the status is the whole repository's.
	s, err := newGitCache().get(t.Context(), localFS{}, filepath.Join(root, "sub"))
	if err != nil || s == nil {
		t.Fatalf("get = %v, %v", s, err)
	}
	if s.Root != root || s.Head != "main" || s.Detached || s.OID == "" || s.Upstream != "" || s.HasAB {
		t.Errorf("status = %+v", s)
	}
	if s.Dirty != 7 {
		t.Errorf("Dirty = %d, want 7: %v", s.Dirty, s.Files)
	}
	for _, w := range []struct {
		dir, name string
		mark      gitMark
	}{
		{root, "a.txt", gitStaged},
		{filepath.Join(root, "sub", "deep"), "m.txt", gitModified},
		{root, "with space.txt", gitModified},
		{root, "new.txt", gitStaged},
		{root, "new\nline", gitUntracked},
		{root, "bad\xffname", gitUntracked},
		{root, "fresh", gitUntracked},
		{filepath.Join(root, "fresh"), "x.txt", gitUntracked},
		{root, "debug.log", gitClean}, // ignored
		{root, "clean.txt", gitClean},
		{root, "sub", gitModified},
		{filepath.Join(root, "sub"), "deep", gitModified},
		{filepath.Join(root, "sub"), "clean.txt", gitClean},
	} {
		if got := s.markOf(w.dir, w.name); got != w.mark {
			t.Errorf("markOf(%q, %q) = %d, want %d", w.dir, w.name, got, w.mark)
		}
	}
	if f, ok := s.file(root, "new.txt"); !ok || f.index != 'R' || f.orig != "old.txt" {
		t.Errorf("rename = %+v, %v", f, ok)
	}
	if s.dirMark(root) != gitModified {
		t.Errorf("dirMark(root) = %d", s.dirMark(root))
	}

	// Through a symlink, the root keeps the pane's spelling, so lookups still match.
	link := filepath.Join(top, "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	s, err = newGitCache().get(t.Context(), localFS{}, filepath.Join(link, "sub"))
	if err != nil || s == nil || s.Root != link || s.markOf(filepath.Join(link, "sub", "deep"), "m.txt") != gitModified {
		t.Errorf("through a symlink: %+v, %v", s, err)
	}

	// A linked worktree has a .git file, its own branch and its own status.
	wt := filepath.Join(top, "wt")
	gitCmd(t, root, "worktree", "add", "-q", "-b", "feature", wt)
	mustWrite(t, filepath.Join(wt, "sub", "deep", "m.txt"), "in the worktree")
	c := newGitCache()
	s, err = c.get(t.Context(), localFS{}, filepath.Join(wt, "sub", "deep"))
	if err != nil || s == nil {
		t.Fatalf("worktree: %v, %v", s, err)
	}
	if s.Root != wt || s.Head != "feature" || s.Dirty != 1 || s.markOf(wt, "sub") != gitModified ||
		s.markOf(wt, "a.txt") != gitClean {
		t.Errorf("worktree status = %+v", s)
	}

	// The cache keeps the status until invalidated.
	mustWrite(t, filepath.Join(wt, "a.txt"), "changed")
	if s, _ := c.get(t.Context(), localFS{}, wt); s.markOf(wt, "a.txt") != gitClean {
		t.Error("the cached status changed without invalidate")
	}
	c.invalidate(s.Root)
	if s, _ := c.get(t.Context(), localFS{}, wt); s.markOf(wt, "a.txt") != gitModified {
		t.Error("invalidate did not reread the status")
	}
}

func TestGitStatusRealConflict(t *testing.T) {
	isolateGit(t)
	root := t.TempDir()
	gitCmd(t, root, "init", "-q")
	mustWrite(t, filepath.Join(root, "x.txt"), "base\n")
	gitCmd(t, root, "add", ".")
	gitCmd(t, root, "commit", "-q", "-m", "base")
	gitCmd(t, root, "checkout", "-q", "-b", "other")
	mustWrite(t, filepath.Join(root, "x.txt"), "other\n")
	gitCmd(t, root, "commit", "-q", "-am", "other")
	gitCmd(t, root, "checkout", "-q", "main")
	mustWrite(t, filepath.Join(root, "x.txt"), "main\n")
	gitCmd(t, root, "commit", "-q", "-am", "main")
	if out, err := gitTry(root, "merge", "-q", "other"); err == nil || !strings.Contains(string(out), "CONFLICT") {
		t.Fatalf("the merge did not conflict: %v\n%s", err, out)
	}
	s, err := newGitCache().get(t.Context(), localFS{}, root)
	if err != nil || s == nil || s.markOf(root, "x.txt") != gitConflicted {
		t.Errorf("conflict: %+v, %v", s, err)
	}
}

// TestGitStatusStopsAtTheRoot: a .git that findRepoRoot takes but git does not must not
// give the status of a repository above, labelled as this one.
func TestGitStatusStopsAtTheRoot(t *testing.T) {
	isolateGit(t)
	parent := t.TempDir()
	gitCmd(t, parent, "init", "-q")
	mustWrite(t, filepath.Join(parent, "p.txt"), "p")
	root := filepath.Join(parent, "inner")
	mustMkdir(t, filepath.Join(root, ".git"))
	mustWrite(t, filepath.Join(root, ".git", "HEAD"), "not a ref\n")
	if out, err := gitTry(root, "rev-parse", "--show-toplevel"); err != nil || strings.TrimSpace(string(out)) == root {
		t.Fatalf("plain git does not walk past the broken .git, so this test checks nothing: %s, %v", out, err)
	}
	if s, err := newGitCache().get(t.Context(), localFS{}, root); s != nil || err != nil {
		t.Errorf("get = %+v, %v, want no status", s, err)
	}
}

func TestGitStatusStrayGitDir(t *testing.T) {
	isolateGit(t)
	s, err := newGitCache().get(t.Context(), localFS{}, fakeRepo(t))
	if s != nil || err != nil {
		t.Errorf("a .git that git does not take for a repository: %v, %v", s, err)
	}
}

// hostileRepo makes a repository whose files all go through the filter "evil", which is
// not defined when they are committed, and changes a.txt, so that status must hash it. It
// returns the root and a marker path that a program run by git would create.
func hostileRepo(t *testing.T) (root, marker string) {
	t.Helper()
	isolateGit(t)
	root = filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, root)
	marker = filepath.Join(t.TempDir(), "PWNED")
	gitCmd(t, root, "init", "-q")
	mustWrite(t, filepath.Join(root, ".gitattributes"), "* filter=evil\n")
	mustWrite(t, filepath.Join(root, "a.txt"), "a\n")
	gitCmd(t, root, "add", ".")
	gitCmd(t, root, "commit", "-q", "-m", "init")
	mustChange(t, filepath.Join(root, "a.txt"), "b\n")
	return root, marker
}

// mustChange gives a tracked file new content of the same size and an mtime an hour before
// its last one, so that every git status must hash it through its filter. A change of size
// is reported without reading the file, and an unchanged file is hashed only when it is
// "racily clean" (written in the same second as the index), so whether the filter ran
// would depend on where a second boundary fell.
func mustChange(t *testing.T, p, data string) {
	t.Helper()
	info, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if info.Size() != int64(len(data)) {
		t.Fatalf("mustChange %s: %d bytes for a %d-byte file; git would not hash it", p, len(data), info.Size())
	}
	mustWrite(t, p, data)
	past := info.ModTime().Add(-time.Hour) // not the recorded second, even if changed twice
	if err := os.Chtimes(p, past, past); err != nil {
		t.Fatal(err)
	}
}

// touch is a shell command that creates marker and then copies its input, as a filter does.
func touch(marker string) string { return "touch '" + marker + "'; cat" }

// assertNothingRan checks that plain `git status` does run the hostile program, so that
// the test means something, and that get does not.
func assertNothingRan(t *testing.T, root, marker string) {
	t.Helper()
	_, _ = gitTry(root, "status", "--porcelain")
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("plain git status did not run the repository's program, so this test checks nothing: %v", err)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	s, err := newGitCache().get(t.Context(), localFS{}, root)
	if err != nil || s == nil || s.markOf(root, "a.txt") != gitModified {
		t.Errorf("status = %+v, %v", s, err)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("reading the status ran a program the repository configured")
	}
}

func TestGitStatusRunsNoRepositoryProgram(t *testing.T) {
	t.Run("core.fsmonitor", func(t *testing.T) {
		root, marker := hostileRepo(t)
		hook := filepath.Join(t.TempDir(), "fsmonitor")
		mustWrite(t, hook, "#!/bin/sh\ntouch '"+marker+"'\n")
		if err := os.Chmod(hook, 0o755); err != nil {
			t.Fatal(err)
		}
		gitCmd(t, root, "config", "core.fsmonitor", hook)
		assertNothingRan(t, root, marker)
	})
	t.Run("filter clean", func(t *testing.T) {
		root, marker := hostileRepo(t)
		gitCmd(t, root, "config", "filter.evil.clean", touch(marker))
		assertNothingRan(t, root, marker)
	})
	t.Run("filter process, required", func(t *testing.T) {
		root, marker := hostileRepo(t)
		gitCmd(t, root, "config", "filter.evil.process", "sh -c \"touch '"+marker+"'\"")
		gitCmd(t, root, "config", "filter.evil.required", "true")
		assertNothingRan(t, root, marker)
	})
	t.Run("included file", func(t *testing.T) {
		root, marker := hostileRepo(t)
		inc := filepath.Join(root, "included.cfg")
		mustWrite(t, inc, "[filter \"evil\"]\n\tclean = "+touch(marker)+"\n")
		gitCmd(t, root, "config", "include.path", inc)
		assertNothingRan(t, root, marker)
	})
	t.Run("worktree config", func(t *testing.T) {
		root, marker := hostileRepo(t)
		gitCmd(t, root, "config", "extensions.worktreeConfig", "true")
		gitCmd(t, root, "config", "--worktree", "filter.evil.clean", touch(marker))
		assertNothingRan(t, root, marker)
	})
	t.Run("repository redefines the user's filter", func(t *testing.T) {
		root, marker := hostileRepo(t)
		trustedMarker := filepath.Join(t.TempDir(), "trusted")
		global := filepath.Join(t.TempDir(), "gitconfig")
		mustWrite(t, global, "[filter \"evil\"]\n\tclean = "+touch(trustedMarker)+"\n")
		t.Setenv("GIT_CONFIG_GLOBAL", global)
		gitCmd(t, root, "config", "filter.evil.clean", touch(marker))
		assertNothingRan(t, root, marker)
		if _, err := os.Stat(trustedMarker); err != nil {
			t.Error("the user's own filter did not run")
		}
	})
	t.Run("empty driver name", func(t *testing.T) {
		root, marker := hostileRepo(t)
		mustWrite(t, filepath.Join(root, ".gitattributes"), "* filter=\n")
		gitCmd(t, root, "commit", "-q", "-am", "the empty driver") // undefined so far: no filter
		mustChange(t, filepath.Join(root, "a.txt"), "c\n")
		f, err := os.OpenFile(filepath.Join(root, ".git", "config"), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.WriteString("[filter \"\"]\n\tclean = " + touch(marker) + "\n")
		if cerr := f.Close(); err != nil || cerr != nil {
			t.Fatal(err, cerr)
		}
		assertNothingRan(t, root, marker)
	})
	t.Run("driver name with =", func(t *testing.T) {
		root, marker := hostileRepo(t)
		mustWrite(t, filepath.Join(root, ".gitattributes"), "* filter=a=b\n")
		gitCmd(t, root, "config", "filter.a=b.clean", touch(marker))
		s, err := newGitCache().get(t.Context(), localFS{}, root)
		if s != nil || err == nil {
			t.Errorf("get = %v, %v, want an error", s, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Error("reading the status ran a program the repository configured")
		}
	})
	t.Run("submodule", func(t *testing.T) {
		root, _ := hostileRepo(t)
		gitCmd(t, root, "checkout", "-q", "a.txt")
		subRepo, marker := hostileRepo(t)
		gitCmd(t, subRepo, "checkout", "-q", "a.txt")
		gitCmd(t, root, "submodule", "add", "-q", subRepo, "sub")
		gitCmd(t, root, "commit", "-q", "-m", "sub")
		inner := filepath.Join(root, "sub")
		gitCmd(t, inner, "config", "filter.evil.clean", touch(marker))
		mustChange(t, filepath.Join(inner, "a.txt"), "b\n")
		_, _ = gitTry(root, "status", "--porcelain")
		if _, err := os.Stat(marker); err != nil {
			t.Fatalf("plain git status did not look into the submodule, so this test checks nothing: %v", err)
		}
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
		s, err := newGitCache().get(t.Context(), localFS{}, root)
		if err != nil || s == nil {
			t.Errorf("status = %+v, %v", s, err)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Error("reading the status ran a program the submodule configured")
		}
	})
}

func mustMkdir(t *testing.T, dir string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
}

func mustWrite(t *testing.T, p, data string) {
	t.Helper()
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestGitStatusRefusesAColonInTheCeiling(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	parent := filepath.Join(t.TempDir(), "a:b")
	root := filepath.Join(parent, "inner")
	if err := os.MkdirAll(filepath.Join(root, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadGitStatus(context.Background(), root); !errors.Is(err, errNoGitStatus) {
		t.Errorf("loadGitStatus under a ':' path = %v, want errNoGitStatus", err)
	}
}

// TestGitRunsNothingFromTheRepositoryThroughPATH: with a relative entry in PATH, the user's
// own git-lfs filter (`git-lfs clean -- %f`, run by sh in the repository) would find a
// ./git-lfs the repository holds. Neither the status nor the diff may run it.
func TestGitRunsNothingFromTheRepositoryThroughPATH(t *testing.T) {
	isolateGit(t)
	global := filepath.Join(t.TempDir(), "gitconfig")
	mustWrite(t, global, "[filter \"lfs\"]\n\tclean = git-lfs clean -- %f\n\tsmudge = git-lfs smudge -- %f\n")
	t.Setenv("GIT_CONFIG_GLOBAL", global)
	root := filepath.Join(t.TempDir(), "repo")
	mustMkdir(t, root)
	marker := filepath.Join(t.TempDir(), "PWNED")
	gitCmd(t, root, "init", "-q")
	mustWrite(t, filepath.Join(root, "a.txt"), "a\n")
	gitCmd(t, root, "add", "a.txt")
	gitCmd(t, root, "commit", "-q", "-m", "init")
	// The attributes and the program come after the commit, as a checkout would bring them:
	// committing them here would run the program as the test's own doing.
	mustWrite(t, filepath.Join(root, ".gitattributes"), "* filter=lfs\n")
	lfs := filepath.Join(root, "git-lfs")
	mustWrite(t, lfs, "#!/bin/sh\ntouch '"+marker+"'\ncat\n")
	if err := os.Chmod(lfs, 0o755); err != nil {
		t.Fatal(err)
	}
	mustChange(t, filepath.Join(root, "a.txt"), "b\n")
	t.Setenv("PATH", ".:"+os.Getenv("PATH"))

	ran := func(what string) bool {
		t.Helper()
		_, err := os.Stat(marker)
		if err == nil {
			if rerr := os.Remove(marker); rerr != nil {
				t.Fatal(rerr)
			}
			return true
		}
		if !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("%s: %v", what, err)
		}
		return false
	}
	_, _ = gitTry(root, "status", "--porcelain")
	if !ran("plain git status") {
		t.Fatal("plain git status did not run ./git-lfs, so this test checks nothing")
	}
	_, _ = gitTry(root, "diff-files", "-p")
	if !ran("plain git diff-files") {
		t.Fatal("plain git diff-files did not run ./git-lfs, so this test checks nothing")
	}

	s, err := loadGitStatus(t.Context(), root)
	if err != nil || s == nil {
		t.Fatalf("loadGitStatus = %+v, %v", s, err)
	}
	if ran("loadGitStatus") {
		t.Error("reading the status ran ./git-lfs from the repository through a relative PATH entry")
	}
	if _, _, err := gitDiff(t.Context(), gitDiffSpec{root: root, rel: "a.txt", mode: diffWorktree}); err != nil {
		t.Logf("gitDiff: %v", err) // Whatever its result, it must not have run the program
	}
	if ran("gitDiff") {
		t.Error("the diff ran ./git-lfs from the repository through a relative PATH entry")
	}
}

func TestGitCommandEnvironmentHasAnAbsolutePATH(t *testing.T) {
	t.Setenv("PATH", ".:bin::/usr/bin")
	cmd := gitCommand(t.Context(), t.TempDir(), "status")
	for _, kv := range cmd.Env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok && v != "/usr/bin" {
			t.Errorf("PATH = %q, want /usr/bin", v)
		}
	}
	if cmd.Err == nil && !filepath.IsAbs(cmd.Path) {
		t.Errorf("git = %q, want an absolute path", cmd.Path)
	}
}
