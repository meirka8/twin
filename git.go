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
//   - sets status.submoduleSummary=false and --no-pager, which porcelain ignores anyway.
// Other configuration status reads (core.autocrlf, core.attributesFile, includes, ...) is
// interpreted by git itself and runs nothing. Hooks do not run on status, and the index,
// which post-index-change would follow, is never written. The user's own filters (git-lfs,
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
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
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
}

// runGit runs git with args in dir and returns its standard output. Tests replace it. Git
// gets no standard input, so it never prompts, and its stderr comes back in the
// *exec.ExitError. It runs in a process group of its own, so that when ctx ends whatever it
// started dies with it; Wait gives up on the pipes a moment later regardless.
var runGit = func(ctx context.Context, dir string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", append(append(append([]string{}, gitSafeArgs...), "-C", dir), args...)...)
	cmd.Env = gitEnv(os.Environ(), gitCeiling(dir))
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	return cmd.Output()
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
	list, err := runGit(ctx, root, gitConfigArgs...)
	if err != nil {
		return nil, gitFailure(ctx, root, err)
	}
	overrides, err := repoConfigOverrides(list)
	if err != nil {
		return nil, fmt.Errorf("git status in %s: %w", root, err)
	}
	out, err := runGit(ctx, root, append(overrides, gitStatusArgs...)...)
	if err != nil {
		return nil, gitFailure(ctx, root, err)
	}
	s, err := parseGitStatus(out)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", root, err)
	}
	s.Root = root
	return &s, nil
}

// gitFailure says why git failed in root, or errNoGitStatus when that is no failure.
func gitFailure(ctx context.Context, root string, err error) error {
	var exitErr *exec.ExitError
	switch {
	case errors.Is(err, exec.ErrNotFound):
		return errNoGitStatus
	case ctx.Err() != nil:
		return fmt.Errorf("git status in %s: %w", root, ctx.Err())
	case errors.As(err, &exitErr):
		msg := strings.TrimSpace(string(exitErr.Stderr))
		if strings.Contains(msg, "not a git repository") || strings.Contains(msg, "detected dubious ownership") {
			return errNoGitStatus
		}
		if first, _, _ := strings.Cut(msg, "\n"); first != "" {
			return fmt.Errorf("git status in %s: %s", root, strings.TrimPrefix(first, "fatal: "))
		}
	}
	return fmt.Errorf("git status in %s: %w", root, err)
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
