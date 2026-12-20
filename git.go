package main

// Git status for the panes: which entries are modified, staged, untracked or conflicted, and
// the branch with its upstream. Nothing here writes: git runs with --no-optional-locks, so
// it never refreshes the index behind the user's back or holds index.lock while they commit.
//
// The flow is cache.get(ctx, source, dir), with a gitCache from newGitCache that the model
// owns: the repository root is found by walking up from dir to a .git directory or file (a
// linked worktree or a submodule has a file); the status of the whole repository is read
// once per root with `git status --porcelain=v2 -z` through runGit, parsed by
// parseGitStatus and cached until invalidate(root). A directory that is not in a repository,
// a source that is not the local filesystem and a machine without git all give no status
// and no error. Everything that touches the disk or runs git does I/O, so it belongs in a
// tea.Cmd, never in Update or View; the *gitStatus it returns is never changed afterwards,
// so the view may read it from the model.
//
// Trust. Browsing into a directory must never run a program that directory chose, and a
// repository's own configuration (.git/config, config.worktree and whatever they include) is
// written by whoever made the repository: a cloned archive, a USB stick. The user's and the
// system's configuration are trusted. So that `git status` runs nothing the repository
// configured, every run of git here:
//   - sets core.fsmonitor=false (a hook git would start before reading the work tree);
//   - pins every filter.<driver>.clean, .smudge, .process and .required that the repository's
//     configuration sets (the empty driver name included) to the user's or system's value,
//     or to empty (no filter) and false: git hashes a changed file through its clean filter
//     (see repoConfigOverrides; a driver name with '=' cannot be pinned with -c, so such a
//     repository gets no status);
//   - passes --ignore-submodules=dirty, so git never looks into a submodule's work tree,
//     whose configuration was not vetted;
//   - sets GIT_NO_LAZY_FETCH=1, so a partial clone never fetches a missing object through a
//     transport (core.sshCommand, a remote helper) it configured, and, should a fetch happen
//     anyway, GIT_ALLOW_PROTOCOL to nothing, which no configuration can widen
//     (protocol.allow=never is passed too, but a repository's protocol.<name>.allow beats it);
//   - sets GIT_CEILING_DIRECTORIES to the root's parent, so git never reports a repository
//     above the root findRepoRoot chose as this one;
//   - sets status.submoduleSummary=false and --no-pager, which porcelain ignores anyway;
//   - sets diff.orderFile=/dev/null: status compares HEAD with the index through the diff
//     machinery, which reads the file diff.orderFile names, and a FIFO there would block
//     git until gitTimeout.
//   - sets core.hooksPath=/dev/null, so that no hook of the repository's could run even if
//     a command did write the index (post-index-change) or ran one;
//   - is found over PATH's absolute entries only and gets a PATH of those only
//     (absoluteEnv), so neither git nor a program git starts through a shell (the user's
//     own git-lfs filter) is looked for in the repository through a relative PATH entry;
//   - drops GIT_CONFIG from the environment: with it, `git config --list` reads that file
//     alone, so the repository's filters would go unseen and unpinned while the command
//     itself still reads .git/config (see gitEnv).
// The diff the viewer shows (gitDiff, `d` in the viewer and quick view) runs under the same
// rules, the filters pinned the same way (diffing the work tree hashes a file through its
// clean filter). It uses the plumbing diff-files and diff-index, never `git diff`, which
// refreshes the index of a stat-dirty file and writes it (running post-index-change),
// whatever --no-optional-locks says. It also passes --no-ext-diff (diff.external,
// diff.<driver>.command, GIT_EXTERNAL_DIFF), --no-textconv (diff.<driver>.textconv),
// --no-color, --submodule=short (diff.submodule=diff would read a submodule's unvetted
// configuration), -O/dev/null (as diff.orderFile=/dev/null above), core.bigFileThreshold
// pinned after the repository's settings, and --literal-pathspecs, so a name with '*' or
// ':(...)' is only itself. Its paths are checked to be plain paths relative to the root,
// never outside it (gitDiffSpec.check); before it runs, the size of every blob and file it
// would compare is looked up without reading it (ls-tree -l, ls-files -s with cat-file -s,
// lstat), and a side over gitDiffMaxFile is refused, since git holds both sides and more in
// memory; its output is cut at gitDiffLimit: git is killed past it.
// Other configuration status reads (core.autocrlf, core.attributesFile, includes, ...) is
// interpreted by git itself and runs nothing. Hooks do not run on status or on the
// plumbing diffs, and neither writes the index. The user's own filters (git-lfs,
// say) are trusted and do run, and may write under .git while status runs: that is the
// user's own configuration doing what it says.
//
// Folder branches ([view] folder_branches) do not run git at all: folder_head.go reads the
// file HEAD of each listed subfolder that is a repository's top, through its .git directory
// or the gitdir a .git file names, and nothing else: never a configuration file, never a
// process. Its header comment has the rules (local filesystems only, no symlinks, no FIFOs,
// size limits, a time budget).
//
// Hangs. Git is never started on a root whose .git, HEAD or config is anything but a regular
// file or a directory (a FIFO would block it; see checkGitDir). That covers the common cases
// only: a FIFO elsewhere (a ref, packed-refs, an included file) still blocks git until
// gitTimeout kills it. A repository whose run
// timed out (a core.worktree of "/", a slow disk) gets no new run for gitRetryDelay.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// gitTimeout bounds one read of a repository's status. A variable so that tests need not
// wait for it.
var gitTimeout = 2 * time.Second

// gitRetryDelay is how long a repository whose status timed out goes without one before git
// is tried on it again.
const gitRetryDelay = 30 * time.Second

// gitSafeArgs come before every git command (see Trust above).
var gitSafeArgs = []string{
	"--no-pager", "--no-optional-locks",
	"-c", "core.fsmonitor=false",
	"-c", "protocol.allow=never",
	"-c", "status.submoduleSummary=false",
	"-c", "diff.orderFile=/dev/null",
	"-c", "core.hooksPath=/dev/null",
}

// runGit runs git with args in dir and returns its standard output. Tests replace it. Git
// gets no standard input, so it never prompts, and its stderr comes back in the
// *exec.ExitError. It runs in a process group of its own, so that when ctx ends whatever it
// started dies with it; Wait gives up on the pipes a moment later regardless. A ctx from
// withGitLimit bounds the output: see execGitCapped.
var runGit = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
	if limit, ok := ctx.Value(gitLimitKey{}).(int); ok {
		return execGitCapped(ctx, dir, limit, args...)
	}
	return gitCommand(ctx, dir, args...).Output()
}

// gitCommand is the command runGit runs: git with gitSafeArgs, in dir, with gitEnv. git is
// found over the absolute entries of PATH only (absoluteLookPath), and its environment keeps
// only those (absoluteEnv): git runs in the browsed repository, and so do the programs it
// starts through a shell (the user's filter.lfs.clean `git-lfs clean -- %f`, say), which a
// relative PATH entry would find there (see Trust).
func gitCommand(ctx context.Context, dir string, args ...string) *exec.Cmd {
	argv := append(append(append([]string{}, gitSafeArgs...), "-C", dir), args...)
	prog, lookErr := absoluteLookPath("git")
	if lookErr != nil {
		prog = "/nonexistent/git" // Never looked up: cmd.Err makes Start fail
	}
	cmd := exec.CommandContext(ctx, prog, argv...)
	if lookErr != nil {
		cmd.Err = lookErr // An *exec.Error wrapping exec.ErrNotFound: no git status
	}
	cmd.Env = absoluteEnv(gitEnv(os.Environ(), gitCeiling(dir)))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd
}

// gitLimitKey is the context key of the output limit withGitLimit sets.
type gitLimitKey struct{}

// withGitLimit is ctx telling runGit to keep at most limit+1 bytes of output: one more
// than limit says the output went on.
func withGitLimit(ctx context.Context, limit int) context.Context {
	return context.WithValue(ctx, gitLimitKey{}, limit)
}

// gitMemLimit and gitCPULimit bound the address space and the CPU seconds of a git run
// with a limited output (the diff): a backstop for whatever diffSizes cannot see (a blob
// that grows between the look-up and the diff, a work-tree file swapped meanwhile). With
// pack windows pinned small (gitDiffArgs), git needs far less. Variables for tests.
var (
	gitMemLimit uint64 = 1 << 30
	gitCPULimit uint64 = 10
)

// limitGit sets gitMemLimit and gitCPULimit on the process pid, just started. It is set
// from outside after the start, so for the moment between the two git runs unlimited:
// enough to load itself, not to read a blob. A git over the limit fails to allocate and
// says so ("Out of memory"), or is killed by the kernel; either is a failed diff.
func limitGit(pid int) error {
	return limitProcess(pid, procLimit{unix.RLIMIT_AS, gitMemLimit}, procLimit{unix.RLIMIT_CPU, gitCPULimit})
}

// gitStderrLimit is how much of git's stderr a capped run keeps for its error.
const gitStderrLimit = 64 << 10

// execGitCapped is runGit keeping at most limit+1 bytes of standard output: once git has
// written more, it is killed with its process group and what was kept is returned without
// an error, the kill being Twin's own doing. Memory stays bounded however much git writes,
// and git's own memory and CPU time are bounded too (limitGit).
func execGitCapped(ctx context.Context, dir string, limit int, args ...string) ([]byte, error) {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	cmd := gitCommand(ctx, dir, args...)
	out := &cappedBuffer{limit: limit + 1, full: stop}
	errOut := &cappedBuffer{limit: gitStderrLimit}
	cmd.Stdout, cmd.Stderr = out, errOut
	err := cmd.Start()
	if err == nil {
		if lerr := limitGit(cmd.Process.Pid); lerr != nil {
			_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
			_ = cmd.Wait()
			return nil, fmt.Errorf("could not limit git's memory: %w", lerr)
		}
		err = cmd.Wait() // Wait has finished the copies: out is no longer written
	}
	if out.Over() {
		return out.Bytes(), nil
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		exitErr.Stderr = errOut.Bytes()
	}
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// gitConfigArgs list every configuration setting with its scope, includes followed.
var gitConfigArgs = []string{"config", "--list", "--show-scope", "-z"}

// gitStatusArgs read the status of the whole repository: branch headers, then one record
// per path, NUL-terminated and unquoted, paths relative to the repository root.
var gitStatusArgs = []string{"status", "--porcelain=v2", "-z", "--branch", "--untracked-files=normal",
	"--ignore-submodules=dirty"}

// gitEnv is env without the variables that would point git at another repository than the
// one in -C, with messages in English, which loadGitStatus matches, with no transport
// allowed and lazy fetching off, and with ceiling, if any, as GIT_CEILING_DIRECTORIES.
func gitEnv(env []string, ceiling string) []string {
	drop := map[string]bool{
		"GIT_DIR": true, "GIT_WORK_TREE": true, "GIT_INDEX_FILE": true, "GIT_COMMON_DIR": true,
		"GIT_OBJECT_DIRECTORY": true, "GIT_ALTERNATE_OBJECT_DIRECTORIES": true,
		"GIT_NAMESPACE": true, "GIT_PREFIX": true, "LC_ALL": true, "LANGUAGE": true,
		"GIT_NO_LAZY_FETCH": true, "GIT_ALLOW_PROTOCOL": true, "GIT_CEILING_DIRECTORIES": true,
		// git config --list would read this file alone, not the repository's (see Trust).
		"GIT_CONFIG": true,
		// Pathspecs are as the command line says (gitDiff passes --literal-pathspecs).
		"GIT_LITERAL_PATHSPECS": true, "GIT_GLOB_PATHSPECS": true, "GIT_NOGLOB_PATHSPECS": true,
		"GIT_ICASE_PATHSPECS": true,
	}
	out := make([]string, 0, len(env)+4)
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		if !drop[name] {
			out = append(out, kv)
		}
	}
	out = append(out, "LC_ALL=C", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
	if ceiling != "" {
		out = append(out, "GIT_CEILING_DIRECTORIES="+ceiling)
	}
	return out
}

// gitCeiling is the directory git must not search above root: its parent, symlinks
// resolved as git resolves them, or "" for "/". A root that cannot be resolved keeps its
// spelling; git then fails to start in it anyway.
func gitCeiling(root string) string {
	if real, err := filepath.EvalSymlinks(root); err == nil {
		root = real
	}
	if parent := filepath.Dir(root); parent != root {
		return parent
	}
	return ""
}

// repoConfigOverrides reads the output of `git config --list --show-scope -z` and returns
// the -c arguments that pin each filter setting the repository's configuration makes (scope
// local or worktree, includes counted as the file that includes them) to the value the
// user's or system's configuration gives it, or to no filter.
func repoConfigOverrides(list []byte) ([]string, error) {
	type setting struct {
		value    string
		hasValue bool
	}
	trusted := map[string]setting{}
	var untrusted []string
	seen := map[string]bool{}
	fields := bytes.Split(list, []byte{0})
	for i := 0; i < len(fields); i += 2 {
		if i == len(fields)-1 && len(fields[i]) == 0 {
			break // the terminator of the last setting
		}
		if i+1 >= len(fields) {
			return nil, fmt.Errorf("git config: truncated listing")
		}
		scope := string(fields[i])
		key, value, hasValue := strings.Cut(string(fields[i+1]), "\n")
		if !isFilterProgramKey(key) {
			continue
		}
		switch scope {
		case "system", "global", "command":
			trusted[key] = setting{value, hasValue}
		default:
			if !seen[key] {
				seen[key] = true
				untrusted = append(untrusted, key)
			}
		}
	}
	var args []string
	for _, key := range untrusted {
		if strings.Contains(key, "=") {
			return nil, fmt.Errorf("the repository configures a filter git cannot be told to ignore: %q", key)
		}
		switch t, ok := trusted[key]; {
		case ok && t.hasValue:
			args = append(args, "-c", key+"="+t.value)
		case ok:
			args = append(args, "-c", key) // set without a value: true
		case strings.EqualFold(key[strings.LastIndexByte(key, '.')+1:], "required"):
			args = append(args, "-c", key+"=false")
		default:
			args = append(args, "-c", key+"=")
		}
	}
	return args, nil
}

// isFilterProgramKey reports whether key sets a filter driver's program, or whether one is
// required. git config --list spells the section and the name in lower case and the
// subsection, the driver, as written (in lower case too for the old [filter.name] syntax);
// the driver may be empty ("filter..clean", which `* filter=` selects) and may contain dots,
// so the name is what follows the last dot. Case is ignored all the same, so that no key git
// might match is let through. A key with no subsection ("filter.clean") names no driver;
// pinning it does no harm.
func isFilterProgramKey(key string) bool {
	if len(key) < len("filter.") || !strings.EqualFold(key[:len("filter.")], "filter.") {
		return false
	}
	switch strings.ToLower(key[strings.LastIndexByte(key, '.')+1:]) {
	case "clean", "smudge", "process", "required":
		return true
	}
	return false
}

// gitMark is what the view shows for an entry, ordered so that a directory shows the
// strongest mark of the paths below it.
type gitMark uint8

const (
	gitClean      gitMark = iota // unchanged, or not in a repository
	gitUntracked                 // not tracked
	gitStaged                    // changed in the index only
	gitModified                  // changed in the working tree (maybe in the index too)
	gitConflicted                // unmerged
	gitMarkCount
)

// gitFileStatus is one path of the status.
type gitFileStatus struct {
	// index and worktree are porcelain's X and Y: '.' unchanged, 'M' modified, 'T' type
	// changed, 'A' added, 'D' deleted, 'R' renamed, 'C' copied, 'U' unmerged; both are '?'
	// for an untracked path.
	index, worktree byte
	orig            string // the path a rename or copy came from, relative to the root
	unmerged        bool
	submodule       bool // the path is a submodule
	dir             bool // an untracked directory, reported as a whole
}

func (f gitFileStatus) mark() gitMark {
	switch {
	case f.unmerged:
		return gitConflicted
	case f.index == '?':
		return gitUntracked
	case f.worktree != '.':
		return gitModified
	case f.index != '.':
		return gitStaged
	}
	return gitClean
}

// gitStatus is the status of one repository. It is never changed once built.
type gitStatus struct {
	Root     string // the work tree, absolute, spelled as the pane's path was
	Head     string // the branch; empty when detached
	Detached bool
	OID      string // the commit checked out; empty before the first commit
	Upstream string // empty without one
	// Ahead and Behind count commits against the upstream; HasAB is false when git could not
	// tell (no upstream, or it is gone).
	Ahead, Behind int
	HasAB         bool
	Files         map[string]gitFileStatus // by path relative to the root, with '/'
	Dirty         int                      // paths changed, untracked or conflicted
	dirs          map[string]gitMark       // rolled up: the strongest mark below each directory ("" is the root)
}

// parseGitStatus parses the output of `git status --porcelain=v2 -z --branch`. Paths are
// kept as the bytes git gave, so names with spaces, newlines or invalid UTF-8 match the names
// readDirectory returns. A malformed record is an error rather than a guess, since the
// records after it could not be framed.
func parseGitStatus(out []byte) (gitStatus, error) {
	s := gitStatus{Files: map[string]gitFileStatus{}, dirs: map[string]gitMark{}}
	fields := bytes.Split(out, []byte{0})
	for i := 0; i < len(fields); i++ {
		rec := string(fields[i])
		if rec == "" {
			if i == len(fields)-1 {
				break // the terminator of the last record
			}
			return gitStatus{}, fmt.Errorf("git status: empty record %d", i)
		}
		bad := func() (gitStatus, error) {
			return gitStatus{}, fmt.Errorf("git status: malformed record %q", rec)
		}
		var (
			p string
			f gitFileStatus
		)
		switch rec[0] {
		case '#':
			if err := s.header(rec); err != nil {
				return gitStatus{}, err
			}
			continue
		case '1':
			// 1 XY sub mH mI mW hH hI path
			parts := strings.SplitN(rec, " ", 9)
			if len(parts) != 9 || !f.setXY(parts[1], parts[2]) {
				return bad()
			}
			p = parts[8]
		case '2':
			// 2 XY sub mH mI mW hH hI Xscore path NUL origPath
			parts := strings.SplitN(rec, " ", 10)
			if len(parts) != 10 || !f.setXY(parts[1], parts[2]) || i+1 >= len(fields) || len(fields[i+1]) == 0 {
				return bad()
			}
			p = parts[9]
			i++
			f.orig = string(fields[i])
		case 'u':
			// u XY sub m1 m2 m3 mW h1 h2 h3 path
			parts := strings.SplitN(rec, " ", 11)
			if len(parts) != 11 || !f.setXY(parts[1], parts[2]) {
				return bad()
			}
			p = parts[10]
			f.unmerged = true
		case '?':
			if len(rec) < 3 || rec[1] != ' ' {
				return bad()
			}
			p = rec[2:]
			f.index, f.worktree = '?', '?'
			if strings.HasSuffix(p, "/") {
				p, f.dir = strings.TrimSuffix(p, "/"), true
			}
		default:
			return bad()
		}
		if p == "" {
			return bad()
		}
		s.Files[p] = f
		s.Dirty++
		m := f.mark()
		s.rollUp(p, m)
		if f.orig != "" {
			s.rollUp(f.orig, m) // the directory a file was moved out of changed too
		}
	}
	return s, nil
}

// setXY reads the XY and submodule fields of a record.
func (f *gitFileStatus) setXY(xy, sub string) bool {
	if len(xy) != 2 || len(sub) != 4 {
		return false
	}
	f.index, f.worktree, f.submodule = xy[0], xy[1], sub[0] == 'S'
	return true
}

// header reads a "# branch.*" line. Other headers (such as "# stash") are ignored.
func (s *gitStatus) header(rec string) error {
	key, value, _ := strings.Cut(strings.TrimPrefix(rec, "# "), " ")
	switch key {
	case "branch.oid":
		if value != "(initial)" {
			s.OID = value
		}
	case "branch.head":
		if value == "(detached)" {
			s.Detached = true
		} else {
			s.Head = value
		}
	case "branch.upstream":
		s.Upstream = value
	case "branch.ab":
		a, b, ok := strings.Cut(value, " ")
		ahead, err1 := strconv.Atoi(strings.TrimPrefix(a, "+"))
		behind, err2 := strconv.Atoi(strings.TrimPrefix(b, "-"))
		if !ok || err1 != nil || err2 != nil || !strings.HasPrefix(a, "+") || !strings.HasPrefix(b, "-") {
			return fmt.Errorf("git status: malformed header %q", rec)
		}
		s.Ahead, s.Behind, s.HasAB = ahead, behind, true
	}
	return nil
}

// rollUp raises every directory above p, the root included, to at least m.
func (s *gitStatus) rollUp(p string, m gitMark) {
	for d := path.Dir(p); ; d = path.Dir(d) {
		if d == "." {
			d = ""
		}
		if s.dirs[d] < m {
			s.dirs[d] = m
		}
		if d == "" {
			return
		}
	}
}

// rel returns the path of name in dir relative to the root, with '/'; ok is false for "..",
// for names that are not a single entry and for paths outside the work tree.
func (s *gitStatus) rel(dir, name string) (string, bool) {
	if name == "" || name == "." || name == ".." || strings.ContainsRune(name, '/') {
		return "", false
	}
	return s.relDir(filepath.Join(dir, name))
}

func (s *gitStatus) relDir(dir string) (string, bool) {
	r, err := filepath.Rel(s.Root, dir)
	if err != nil || r == ".." || strings.HasPrefix(r, "../") {
		return "", false
	}
	if r == "." {
		return "", true
	}
	return filepath.ToSlash(r), true
}

// file returns the status git reported for the entry name in dir, which must be the path of
// a directory in this work tree spelled as Root is. A path inside an untracked directory is
// untracked too. ok is false for a clean path.
func (s *gitStatus) file(dir, name string) (gitFileStatus, bool) {
	r, ok := s.rel(dir, name)
	if !ok {
		return gitFileStatus{}, false
	}
	if f, ok := s.Files[r]; ok {
		return f, true
	}
	for d := path.Dir(r); d != "."; d = path.Dir(d) {
		if f, ok := s.Files[d]; ok && f.dir {
			return f, true
		}
	}
	return gitFileStatus{}, false
}

// markOf returns the mark of the entry name in dir: its own status, or for a directory the
// strongest mark of the paths below it, whichever is stronger.
func (s *gitStatus) markOf(dir, name string) gitMark {
	m := gitClean
	if f, ok := s.file(dir, name); ok {
		m = f.mark()
	}
	if r, ok := s.rel(dir, name); ok && s.dirs[r] > m {
		m = s.dirs[r]
	}
	return m
}

// marks returns the mark of each of names, entries of dir, so that a command computes them
// once with the listing and the view only indexes the result.
func (s *gitStatus) marks(dir string, names []string) []gitMark {
	out := make([]gitMark, len(names))
	for i, name := range names {
		out[i] = s.markOf(dir, name)
	}
	return out
}

// dirMark returns the strongest mark below dir, a directory of this work tree (the root
// gives the repository's).
func (s *gitStatus) dirMark(dir string) gitMark {
	r, ok := s.relDir(dir)
	if !ok {
		return gitClean
	}
	m := s.dirs[r]
	if r != "" {
		if f, ok := s.file(filepath.Dir(dir), filepath.Base(dir)); ok && f.mark() > m {
			m = f.mark()
		}
	}
	return m
}

// findRepoRoot walks up from dir, an absolute path, to the nearest directory with a .git
// directory, or a .git file pointing elsewhere as in a linked worktree or a submodule. The
// root keeps dir's spelling (not resolved through symlinks, unlike `git rev-parse
// --show-toplevel`), so paths in the pane compare with it directly, and a directory outside
// any repository costs a few stats instead of starting git. The walk stops at a symlink to
// a directory: the directory above a symlink is not the parent of what it points to, so a
// repository found there would not be the one git sees. A directory inside a .git directory
// is in no work tree.
func findRepoRoot(dir string) (string, bool) {
	dir = filepath.Clean(dir)
	if !filepath.IsAbs(dir) {
		return "", false
	}
	for _, part := range strings.Split(dir, string(filepath.Separator)) {
		if part == ".git" {
			return "", false
		}
	}
	for {
		if isGitMarker(filepath.Join(dir, ".git")) {
			return dir, true
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		if info, err := os.Lstat(dir); err != nil || info.Mode()&os.ModeSymlink != 0 {
			return "", false
		}
		dir = parent
	}
}

// isGitMarker reports whether p is a git directory or a "gitdir: " file.
func isGitMarker(p string) bool {
	info, err := os.Stat(p)
	if err != nil {
		return false
	}
	if info.IsDir() {
		_, err := os.Stat(filepath.Join(p, "HEAD"))
		return err == nil
	}
	if !info.Mode().IsRegular() {
		return false
	}
	data, ok := readSmallFile(p)
	return ok && strings.HasPrefix(string(data), "gitdir: ")
}

// readSmallFile reads up to 4 KiB of the regular file p. It opens p non-blocking and checks
// it again, so a FIFO put in its place cannot block it.
func readSmallFile(p string) ([]byte, bool) {
	f, err := os.OpenFile(p, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, false
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(f, 4096))
	return data, err == nil
}

// checkGitDir reports whether git may be started in root: its .git is a directory, or a
// regular file naming one, and the HEAD (required), config, config.worktree and commondir
// of that directory, and the config of the common directory, are regular files where they
// exist. A FIFO or a device there would block git until it times out, at every reload.
// Only Lstat is used, and the two small files read are opened non-blocking.
func checkGitDir(root string) bool {
	gitDir := filepath.Join(root, ".git")
	info, err := os.Lstat(gitDir)
	switch {
	case err != nil:
		return false
	case info.Mode().IsRegular():
		data, ok := readSmallFile(gitDir)
		line, _, _ := strings.Cut(string(data), "\n")
		target, found := strings.CutPrefix(line, "gitdir: ")
		if !ok || !found || target == "" {
			return false
		}
		if !filepath.IsAbs(target) {
			target = filepath.Join(root, target)
		}
		gitDir = target
		if info, err := os.Lstat(gitDir); err != nil || !info.IsDir() {
			return false
		}
	case !info.IsDir():
		return false
	}
	regularOrAbsent := func(p string) bool {
		info, err := os.Lstat(p)
		return errors.Is(err, os.ErrNotExist) || err == nil && info.Mode().IsRegular()
	}
	if info, err := os.Lstat(filepath.Join(gitDir, "HEAD")); err != nil || !info.Mode().IsRegular() {
		return false
	}
	for _, name := range []string{"config", "config.worktree", "commondir"} {
		if !regularOrAbsent(filepath.Join(gitDir, name)) {
			return false
		}
	}
	if data, ok := readSmallFile(filepath.Join(gitDir, "commondir")); ok {
		common := strings.TrimSpace(string(data))
		if !filepath.IsAbs(common) {
			common = filepath.Join(gitDir, common)
		}
		if !regularOrAbsent(filepath.Join(common, "config")) {
			return false
		}
	}
	return true
}

// errNoGitStatus means a directory has no status: git is not installed, does not see a
// repository there, will not read one owned by someone else, or must not be started there
// (checkGitDir). It never reaches the user.
var errNoGitStatus = errors.New("no git status")

// loadGitStatus reads the repository's configuration, then runs git status in root with the
// repository's filters pinned (see Trust above) and parses it. It returns errNoGitStatus
// when there is quietly no status, and an error naming root on a timeout, another failure
// of git or output it cannot parse.
func loadGitStatus(ctx context.Context, root string) (*gitStatus, error) {
	// GIT_CEILING_DIRECTORIES is a list separated by ':', so a ceiling containing one would
	// let git search above root and report a parent repository's status as root's.
	if !checkGitDir(root) || strings.Contains(gitCeiling(root), ":") {
		return nil, errNoGitStatus
	}
	overrides, err := gitOverrides(ctx, "status", root)
	if err != nil {
		return nil, err
	}
	out, err := runGit(ctx, root, append(overrides, gitStatusArgs...)...)
	if err != nil {
		return nil, gitFailure(ctx, "status", root, err)
	}
	s, err := parseGitStatus(out)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", root, err)
	}
	s.Root = root
	return &s, nil
}

// gitOverrides reads the configuration of the repository at root and returns the -c
// arguments that pin its filters (see Trust above); what names the git command for errors.
func gitOverrides(ctx context.Context, what, root string) ([]string, error) {
	overrides, _, err := gitOverridesList(ctx, what, root)
	return overrides, err
}

// gitOverridesList is gitOverrides that also returns the configuration it read (the output
// of gitConfigArgs).
func gitOverridesList(ctx context.Context, what, root string) ([]string, []byte, error) {
	list, err := runGit(ctx, root, gitConfigArgs...)
	if err != nil {
		return nil, nil, gitFailure(ctx, what, root, err)
	}
	overrides, err := repoConfigOverrides(list)
	if err != nil {
		return nil, nil, fmt.Errorf("git %s in %s: %w", what, root, err)
	}
	return overrides, list, nil
}

// configSets reports whether the configuration list (the output of gitConfigArgs) sets key,
// a lower-case section.name, in any scope.
func configSets(list []byte, key string) bool {
	fields := bytes.Split(list, []byte{0})
	for i := 1; i < len(fields); i += 2 {
		k, _, _ := strings.Cut(string(fields[i]), "\n")
		if strings.EqualFold(k, key) {
			return true
		}
	}
	return false
}

// gitFailure says why git (the command what) failed in root, or errNoGitStatus when that
// is no failure.
func gitFailure(ctx context.Context, what, root string, err error) error {
	var exitErr *exec.ExitError
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return errNoGitStatus
	case ctx.Err() != nil:
		return fmt.Errorf("git %s in %s: %w", what, root, ctx.Err())
	case errors.As(err, &exitErr):
		msg := strings.TrimSpace(string(exitErr.Stderr))
		if strings.Contains(msg, "not a git repository") || strings.Contains(msg, "detected dubious ownership") {
			return errNoGitStatus
		}
		if first, _, _ := strings.Cut(msg, "\n"); first != "" {
			return fmt.Errorf("git %s in %s: %s", what, root, strings.TrimPrefix(first, "fatal: "))
		}
	}
	return fmt.Errorf("git %s in %s: %w", what, root, err)
}

// gitCache holds one status per repository root, safe for concurrent use. A status is read
// once, however many panes ask for it at the same time, and kept until invalidate; so is a
// failure, except a timeout, which is kept for gitRetryDelay, invalidate or not, and then
// tried again.
type gitCache struct {
	mu    sync.Mutex
	repos map[string]*gitCacheEntry
	now   func() time.Time // the clock; tests set their own
}

type gitCacheEntry struct {
	done    chan struct{} // closed once status and err are set
	status  *gitStatus
	err     error
	retryAt time.Time // after a timeout, when git may run again; guarded by gitCache.mu
}

func newGitCache() *gitCache { return &gitCache{repos: map[string]*gitCacheEntry{}, now: time.Now} }

// backingOff reports whether e timed out less than gitRetryDelay ago. c.mu must be held.
func (c *gitCache) backingOff(e *gitCacheEntry) bool {
	return !e.retryAt.IsZero() && c.now().Before(e.retryAt)
}

// get returns the status of the repository dir is in, or nil without an error when there is
// none: src is not the local filesystem (its paths must never reach git), dir is not in a
// repository, or git is missing. It waits for git at most gitTimeout, and returns early with
// ctx's error when ctx ends; the run then finishes in the background within gitTimeout and
// is cached for the next caller.
func (c *gitCache) get(ctx context.Context, src Source, dir string) (*gitStatus, error) {
	if _, ok := src.(localFS); !ok {
		return nil, nil
	}
	root, ok := findRepoRoot(dir)
	if !ok {
		return nil, nil
	}
	c.mu.Lock()
	e := c.repos[root]
	if e == nil || !e.retryAt.IsZero() && !c.backingOff(e) {
		e = &gitCacheEntry{done: make(chan struct{})}
		c.repos[root] = e
		go c.load(root, e)
	}
	c.mu.Unlock()
	select {
	case <-e.done:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if errors.Is(e.err, errNoGitStatus) {
		return nil, nil
	}
	return e.status, e.err
}

// load runs git for the entry. It does not take the caller's context, since other callers
// may be waiting for the same run; gitTimeout bounds it instead. A timeout is kept for
// gitRetryDelay, so that a repository git hangs on costs gitTimeout twice a minute at most
// rather than at every reload.
func (c *gitCache) load(root string, e *gitCacheEntry) {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	e.status, e.err = loadGitStatus(ctx, root)
	if errors.Is(e.err, context.DeadlineExceeded) {
		c.mu.Lock()
		e.retryAt = c.now().Add(gitRetryDelay)
		c.mu.Unlock()
	}
	close(e.done)
}

// invalidate drops the status of the repository at root (gitStatus.Root), so the next get
// runs git again; but a timeout stays until gitRetryDelay has passed. A run already going
// on still answers the callers waiting for it, but is not kept. It does no I/O, so Update
// may call it.
func (c *gitCache) invalidate(root string) {
	root = filepath.Clean(root)
	c.mu.Lock()
	if e := c.repos[root]; e != nil && !c.backingOff(e) {
		delete(c.repos, root)
	}
	c.mu.Unlock()
}

// gitDiffMode is what a diff compares.
type gitDiffMode uint8

const (
	diffNone     gitDiffMode = iota // No diff: the zero value of gitDiffSpec
	diffWorktree                    // The index with the work tree: diff-files
	diffStaged                      // HEAD (or the empty tree) with the index: diff-index --cached
	diffHead                        // HEAD with the work tree: diff-index HEAD
)

// gitDiffLimit is the most bytes of a diff that are shown: the viewer wraps and styles all
// of it whenever its width changes.
const gitDiffLimit = 256 << 10

// gitDiffMaxFile is the largest blob or file a diff compares: git holds both sides of a
// diff in memory, several times over, and inflates a blob whole.
const gitDiffMaxFile = 32 << 20

// gitDiffSpec says which diff to show: of the file rel (and orig, the path a rename or copy
// came from, if any), both relative to the repository root, compared as mode says; noHead
// says the branch has no commit yet. Comparable: it is part of previewOptions.
type gitDiffSpec struct {
	root, rel, orig string
	mode            gitDiffMode
	noHead          bool
}

// diffModeOf is the diff that shows f's changes, and false for an entry that has none to
// show: untracked, a submodule, clean. A file changed in both the index and the work tree is
// compared with HEAD, if there is one; before the first commit, the index with the work tree.
// A conflicted file shows git's combined diff.
func diffModeOf(f gitFileStatus, hasHead bool) (gitDiffMode, bool) {
	switch {
	case f.submodule || f.index == '?':
		return diffNone, false
	case f.unmerged:
		return diffWorktree, true
	case f.index != '.' && f.worktree != '.' && hasHead:
		return diffHead, true
	case f.worktree != '.':
		return diffWorktree, true
	case f.index != '.':
		return diffStaged, true
	}
	return diffNone, false
}

// errBadDiffPath refuses a path gitDiff will not hand to git.
var errBadDiffPath = errors.New("not a path inside the repository")

// errOtherWorktree refuses a diff in a repository whose configuration sets core.worktree.
var errOtherWorktree = errors.New("the repository's configuration puts its work tree elsewhere (core.worktree)")

// errTooBigToDiff refuses a diff of a blob or a file over gitDiffMaxFile.
var errTooBigToDiff = errors.New("too big to diff")

// check refuses a spec whose paths are not plain paths below the root: empty, absolute,
// not clean, with a ".." or a .git part. root must be absolute.
func (d gitDiffSpec) check() error {
	if d.mode == diffNone || d.mode > diffHead || d.mode == diffHead && d.noHead {
		return fmt.Errorf("git diff: no diff asked for")
	}
	if !filepath.IsAbs(d.root) {
		return fmt.Errorf("git diff in %q: %w", d.root, errBadDiffPath)
	}
	for _, p := range d.paths() {
		bad := p == "" || path.IsAbs(p) || path.Clean(p) != p || strings.ContainsRune(p, 0)
		for _, part := range strings.Split(p, "/") {
			bad = bad || part == ".." || part == "." || strings.EqualFold(part, ".git")
		}
		if bad {
			return fmt.Errorf("git diff of %q: %w", p, errBadDiffPath)
		}
	}
	return nil
}

// paths are the paths the diff is of: rel, and orig for a diff with HEAD, where git pairs
// the two as a rename. The index and the work tree have no orig.
func (d gitDiffSpec) paths() []string {
	if d.orig != "" && d.mode != diffWorktree {
		return []string{d.rel, d.orig}
	}
	return []string{d.rel}
}

// gitDiffOptions are the options of every diff (see Trust above).
var gitDiffOptions = []string{"-p", "--no-ext-diff", "--no-textconv", "--no-color", "--submodule=short", "-O/dev/null"}

// gitDiffArgs are the arguments of the diff d asks for, after the -c overrides (see Trust);
// tree is the empty tree's id, for a diff of the index before the first commit.
func gitDiffArgs(d gitDiffSpec, tree string) []string {
	args := []string{"-c", fmt.Sprintf("core.bigFileThreshold=%d", gitDiffMaxFile),
		"-c", "core.packedGitWindowSize=32m", "-c", "core.packedGitLimit=128m", "--literal-pathspecs"}
	switch d.mode {
	case diffWorktree:
		args = append(append(args, "diff-files"), gitDiffOptions...)
	case diffStaged:
		args = append(append(append(args, "diff-index"), gitDiffOptions...), "-M", "--cached", tree)
	case diffHead:
		args = append(append(append(args, "diff-index"), gitDiffOptions...), "-M", "HEAD")
	}
	return append(append(args, "--"), d.paths()...)
}

// errNoGitDiff means there is no repository git may be started in at the root, or git is
// missing.
var errNoGitDiff = errors.New("no git repository here, or git is not installed")

// gitDiff runs the diff d asks for (see Trust above) and returns its output, at most
// gitDiffLimit bytes, cut at the end of a line, and whether it was cut. It writes nothing,
// refuses a side over gitDiffMaxFile with errTooBigToDiff, and takes at most gitTimeout.
func gitDiff(ctx context.Context, d gitDiffSpec) ([]byte, bool, error) {
	if err := d.check(); err != nil {
		return nil, false, err
	}
	if !checkGitDir(d.root) || strings.Contains(gitCeiling(d.root), ":") {
		return nil, false, fmt.Errorf("git diff in %s: %w", d.root, errNoGitDiff)
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	out, cut, err := runGitDiff(ctx, d)
	if errors.Is(err, errNoGitStatus) {
		err = fmt.Errorf("git diff in %s: %w", d.root, errNoGitDiff)
	}
	return out, cut, err
}

// runGitDiff is gitDiff once d is checked.
func runGitDiff(ctx context.Context, d gitDiffSpec) ([]byte, bool, error) {
	overrides, list, err := gitOverridesList(ctx, "diff", d.root)
	if err != nil {
		return nil, false, err
	}
	if configSets(list, "core.worktree") {
		// Git would diff files elsewhere than the ones diffSizes looks at.
		return nil, false, fmt.Errorf("git diff in %s: %w", d.root, errOtherWorktree)
	}
	run := func(ctx context.Context, args ...string) ([]byte, error) {
		out, err := runGit(ctx, d.root, append(slices.Clone(overrides), args...)...)
		if err != nil {
			return nil, gitFailure(ctx, "diff", d.root, err)
		}
		return out, nil
	}
	if err := diffSizes(ctx, d, run); err != nil {
		return nil, false, err
	}
	tree := ""
	if d.mode == diffStaged {
		if tree = "HEAD"; d.noHead {
			out, err := run(ctx, "hash-object", "-t", "tree", "--no-filters", os.DevNull)
			if tree = strings.TrimSpace(string(out)); err == nil && !isObjectID(tree) {
				err = fmt.Errorf("git diff in %s: no empty tree but %q", d.root, tree)
			}
			if err != nil {
				return nil, false, err
			}
		}
	}
	out, err := runGit(withGitLimit(ctx, gitDiffLimit), d.root, append(slices.Clone(overrides), gitDiffArgs(d, tree)...)...)
	if overLimit(ctx, err) {
		return nil, false, fmt.Errorf("git diff of %s: %w (git ran out of its %s of memory)", d.rel, errTooBigToDiff, formatBytes(int64(gitMemLimit)))
	}
	if err != nil {
		return nil, false, gitFailure(ctx, "diff", d.root, err)
	}
	if len(out) <= gitDiffLimit {
		return out, false, nil
	}
	out = out[:gitDiffLimit]
	if i := bytes.LastIndexByte(out, '\n'); i >= 0 {
		out = out[:i+1]
	}
	return out, true, nil
}

// diffSizes refuses, with errTooBigToDiff, a diff that would compare a blob or a file over
// gitDiffMaxFile, and one whose work-tree side is neither a file nor a symlink. It looks
// the sizes up without reading the contents: ls-tree -r -l for HEAD, ls-files -s and
// cat-file -s for the index (every stage of a conflict), lstat for the work tree. A pathspec
// also matches what is below a folder of that name: any entry git lists that is not one of
// the paths themselves refuses the diff, since its work-tree file would not be looked at.
func diffSizes(ctx context.Context, d gitDiffSpec, run func(context.Context, ...string) ([]byte, error)) error {
	paths := d.paths()
	tooBig := func(p string, size int64) error {
		if size > gitDiffMaxFile {
			return fmt.Errorf("git diff of %s: %w (%s, over %s)", p, errTooBigToDiff, formatBytes(size), formatBytes(gitDiffMaxFile))
		}
		return nil
	}
	// records lists git's records of the paths: each one's fields and path.
	records := func(args ...string) ([][]string, []string, error) {
		out, err := run(ctx, append(append([]string{"--literal-pathspecs"}, args...), paths...)...)
		if err != nil {
			return nil, nil, err
		}
		var metas [][]string
		var names []string
		for rec := range bytes.SplitSeq(out, []byte{0}) {
			if len(rec) == 0 {
				continue
			}
			meta, p, ok := strings.Cut(string(rec), "\t")
			if !ok {
				return nil, nil, fmt.Errorf("git diff in %s: malformed record %q", d.root, rec)
			}
			if !slices.Contains(paths, p) {
				return nil, nil, fmt.Errorf("git diff of %s: git has %s, below it, as well", paths[0], p)
			}
			metas, names = append(metas, strings.Fields(meta)), append(names, p)
		}
		return metas, names, nil
	}
	if (d.mode == diffStaged || d.mode == diffHead) && !d.noHead {
		metas, names, err := records("ls-tree", "-r", "-l", "-z", "HEAD", "--")
		if err != nil {
			return err
		}
		for i, f := range metas {
			if len(f) != 4 || f[1] != "blob" {
				continue // A submodule's commit: --submodule=short shows its id
			}
			size, err := strconv.ParseInt(f[3], 10, 64)
			if err != nil {
				return fmt.Errorf("git diff of %s: size %q", names[i], f[3])
			}
			if err := tooBig(names[i], size); err != nil {
				return err
			}
		}
	}
	metas, names, err := records("ls-files", "-s", "-z", "--")
	if err != nil {
		return err
	}
	// Every mode sizes the index blobs: diff-index HEAD (diffHead) takes the work-tree side
	// from the index blob when the entry is stat-clean and an attribute converts it.
	{
		for i, f := range metas {
			if len(f) != 3 || !isObjectID(f[1]) || f[0] == "160000" {
				continue
			}
			sized, err := run(ctx, "cat-file", "-s", f[1])
			if err != nil {
				return err
			}
			size, err := strconv.ParseInt(strings.TrimSpace(string(sized)), 10, 64)
			if err != nil {
				return fmt.Errorf("git diff of %s: size %q", names[i], sized)
			}
			if err := tooBig(names[i], size); err != nil {
				return err
			}
		}
	}
	if d.mode == diffWorktree || d.mode == diffHead {
		for _, p := range paths {
			info, err := os.Lstat(filepath.Join(d.root, filepath.FromSlash(p)))
			switch {
			case errors.Is(err, os.ErrNotExist):
				continue
			case err != nil:
				return fmt.Errorf("git diff: %w", err)
			case !info.Mode().IsRegular() && info.Mode()&os.ModeSymlink == 0:
				return fmt.Errorf("git diff of %s: not a file", p)
			}
			if err := tooBig(p, info.Size()); err != nil {
				return err
			}
		}
	}
	return nil
}

// overLimit reports whether err is git's failure to stay within limitGit's limits: it says
// it is out of memory or could not map a file, or a signal killed it while ctx was still on
// (SIGKILL or SIGXCPU past the CPU limit, SIGSEGV on a stack it could not grow).
func overLimit(ctx context.Context, err error) bool {
	var exitErr *exec.ExitError
	if ctx.Err() != nil || !errors.As(err, &exitErr) {
		return false
	}
	stderr := string(exitErr.Stderr)
	if strings.Contains(stderr, "Out of memory") || strings.Contains(stderr, "mmap failed") {
		return true
	}
	if ws, ok := exitErr.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		switch ws.Signal() {
		case syscall.SIGKILL, syscall.SIGXCPU, syscall.SIGSEGV:
			return true
		}
	}
	return false
}

// isObjectID reports whether s is a full object id: 40 (SHA-1) or 64 (SHA-256) hex digits.
func isObjectID(s string) bool {
	return (len(s) == 40 || len(s) == 64) && strings.Trim(s, "0123456789abcdef") == ""
}
