package main

import (
	"context"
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

// headRepo makes the folder name of dir a repository top whose .git/HEAD holds head.
func headRepo(t *testing.T, dir, name, head string) string {
	t.Helper()
	top := filepath.Join(dir, name)
	mkdirs(t, top, ".git")
	if err := os.WriteFile(filepath.Join(top, ".git", "HEAD"), []byte(head), 0o644); err != nil {
		t.Fatal(err)
	}
	return top
}

// writeFile writes content to path.
func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mkfifo makes a FIFO at path.
func mkfifo(t *testing.T, path string) {
	t.Helper()
	if err := syscall.Mkfifo(path, 0o644); err != nil {
		t.Fatal(err)
	}
}

// listedHeads lists dir as a pane does and reads its folders' heads, failing the test if
// that takes long (a FIFO opened for reading would block it).
func listedHeads(t *testing.T, dir string) map[string]folderHead {
	t.Helper()
	files, err := localFS{}.List(dir)
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(files, func(a, b file) int { return strings.Compare(a.Name, b.Name) })
	return headsOf(t, dir, localFS{}.DirID(dir), files)
}

// headsOf runs FolderHeads with a guard against blocking.
func headsOf(t *testing.T, dir string, id fileID, files []file) map[string]folderHead {
	t.Helper()
	done := make(chan map[string]folderHead, 1)
	go func() { done <- localFS{}.FolderHeads(context.Background(), dir, id, files) }()
	select {
	case h := <-done:
		return h
	case <-time.After(10 * time.Second):
		t.Fatal("FolderHeads blocked")
		return nil
	}
}

// wantHeads checks got against want, by the folder's name in dir.
func wantHeads(t *testing.T, dir string, got map[string]folderHead, want map[string]folderHead) {
	t.Helper()
	full := map[string]folderHead{}
	for name, h := range want {
		full[filepath.Join(dir, name)] = h
	}
	if len(got) != len(full) {
		t.Fatalf("heads = %+v, want %+v", got, full)
	}
	for p, h := range full {
		if got[p] != h {
			t.Fatalf("heads = %+v, want %+v", got, full)
		}
	}
}

func TestFolderHeadsBranchesAndDetached(t *testing.T) {
	dir := t.TempDir()
	sha1 := strings.Repeat("0123456789", 4)
	sha256 := strings.Repeat("abcdef0123456789", 4)
	headRepo(t, dir, "branch", "ref: refs/heads/main\n")
	headRepo(t, dir, "slash", "ref: refs/heads/feature/x\n")
	headRepo(t, dir, "remote", "ref: refs/remotes/origin/dev\n")
	headRepo(t, dir, "sha1", sha1+"\n")
	headRepo(t, dir, "sha256", sha256+"\n")
	headRepo(t, dir, "hostile", "ref: refs/heads/a\x1b[31mb\x07c\n")
	mkdirs(t, dir, "plain")
	// A bare repository: HEAD in the folder itself, no .git.
	mkdirs(t, dir, "bare.git/refs")
	writeFile(t, filepath.Join(dir, "bare.git", "HEAD"), "ref: refs/heads/main\n")
	// A file is never looked at.
	writeFile(t, filepath.Join(dir, "file"), "x")

	wantHeads(t, dir, listedHeads(t, dir), map[string]folderHead{
		"branch":  {ref: "main"},
		"slash":   {ref: "feature/x"},
		"remote":  {ref: "remotes/origin/dev"},
		"sha1":    {ref: "0123456", detached: true},
		"sha256":  {ref: "abcdef0", detached: true},
		"hostile": {ref: "a\x1b[31mb\x07c"}, // Raw: escaped where it is drawn
	})
}

func TestFolderHeadsWorktreeAndSubmodule(t *testing.T) {
	dir := t.TempDir()
	main := headRepo(t, dir, "main", "ref: refs/heads/main\n")
	wtGit := filepath.Join(main, ".git", "worktrees", "wt")
	subGit := filepath.Join(main, ".git", "modules", "sub")
	mkdirs(t, "/", wtGit, subGit)
	writeFile(t, filepath.Join(wtGit, "HEAD"), "ref: refs/heads/feature\n")
	writeFile(t, filepath.Join(subGit, "HEAD"), strings.Repeat("f", 40)+"\n")
	mkdirs(t, dir, "wt", "sub")
	writeFile(t, filepath.Join(dir, "wt", ".git"), "gitdir: "+wtGit+"\n")
	writeFile(t, filepath.Join(dir, "sub", ".git"), "gitdir: ../main/.git/modules/sub\n")

	wantHeads(t, dir, listedHeads(t, dir), map[string]folderHead{
		"main": {ref: "main"},
		"wt":   {ref: "feature"},
		"sub":  {ref: "fffffff", detached: true},
	})
}

func TestFolderHeadsRefusesOddFiles(t *testing.T) {
	dir := t.TempDir()
	real := headRepo(t, dir, "real", "ref: refs/heads/main\n")
	// A .git that is a symlink to a real git directory.
	mkdirs(t, dir, "gitlink")
	if err := os.Symlink(filepath.Join(real, ".git"), filepath.Join(dir, "gitlink", ".git")); err != nil {
		t.Fatal(err)
	}
	// A HEAD that is a symlink to a real HEAD.
	mkdirs(t, dir, "headlink/.git")
	if err := os.Symlink(filepath.Join(real, ".git", "HEAD"), filepath.Join(dir, "headlink", ".git", "HEAD")); err != nil {
		t.Fatal(err)
	}
	// A HEAD that is a FIFO: opening it for reading would wait for a writer.
	mkdirs(t, dir, "fifo/.git")
	mkfifo(t, filepath.Join(dir, "fifo", ".git", "HEAD"))
	// Too long, missing, reftable's placeholder, not a ref, two lines.
	headRepo(t, dir, "long", "ref: refs/heads/"+strings.Repeat("x", 250)+"\n")
	mkdirs(t, dir, "missing/.git")
	headRepo(t, dir, "reftable", "ref: refs/heads/.invalid\n")
	headRepo(t, dir, "garbage", "hello\n")
	headRepo(t, dir, "notrefs", "ref: HEAD\n")
	headRepo(t, dir, "twolines", "ref: refs/heads/a\nref: refs/heads/b\n")
	headRepo(t, dir, "shorthex", "0123456789abcdef\n")
	headRepo(t, dir, "upperhex", strings.Repeat("A", 40)+"\n")
	// .git files: without a gitdir line, too long, naming a file, a FIFO, nothing there.
	mkdirs(t, dir, "nogitdir", "bigfile", "atfile", "atfifo", "atnothing", "gitfifo")
	writeFile(t, filepath.Join(dir, "nogitdir", ".git"), "something else\n")
	writeFile(t, filepath.Join(dir, "bigfile", ".git"), "gitdir: "+filepath.Join(real, ".git")+"\n"+strings.Repeat("#", 1100))
	writeFile(t, filepath.Join(dir, "atfile", ".git"), "gitdir: "+filepath.Join(real, ".git", "HEAD")+"\n")
	mkfifo(t, filepath.Join(dir, "target-fifo"))
	writeFile(t, filepath.Join(dir, "atfifo", ".git"), "gitdir: ../target-fifo\n")
	writeFile(t, filepath.Join(dir, "atnothing", ".git"), "gitdir: ../gone\n")
	// A .git that is a FIFO.
	mkfifo(t, filepath.Join(dir, "gitfifo", ".git"))

	wantHeads(t, dir, listedHeads(t, dir), map[string]folderHead{"real": {ref: "main"}})
}

func TestFolderHeadsSkipsSymlinkedFolders(t *testing.T) {
	dir := t.TempDir()
	elsewhere := t.TempDir()
	repo := headRepo(t, elsewhere, "repo", "ref: refs/heads/main\n")
	if err := os.Symlink(repo, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	files, err := localFS{}.List(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || !files[0].IsSymlink || !files[0].IsDir {
		t.Fatalf("listing = %+v, want the link to a folder", files)
	}
	wantHeads(t, dir, headsOf(t, dir, localFS{}.DirID(dir), files), nil)

	// A listing that says it is a folder while a symlink is there now: O_NOFOLLOW.
	files[0].IsSymlink = false
	wantHeads(t, dir, headsOf(t, dir, localFS{}.DirID(dir), files), nil)
}

func TestFolderHeadsStopsAtTheLimit(t *testing.T) {
	old := folderHeadLimit
	folderHeadLimit = 2
	t.Cleanup(func() { folderHeadLimit = old })
	dir := t.TempDir()
	for _, n := range []string{"a", "b", "c", "d"} {
		headRepo(t, dir, n, "ref: refs/heads/"+n+"\n")
	}
	writeFile(t, filepath.Join(dir, "0file"), "") // Not a folder: does not count
	wantHeads(t, dir, listedHeads(t, dir), map[string]folderHead{"a": {ref: "a"}, "b": {ref: "b"}})
}

func TestFolderHeadsStopsOnBudgetAndCancel(t *testing.T) {
	dir := t.TempDir()
	headRepo(t, dir, "a", "ref: refs/heads/a\n")
	files, err := localFS{}.List(dir)
	if err != nil {
		t.Fatal(err)
	}
	id := localFS{}.DirID(dir)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if got := (localFS{}).FolderHeads(ctx, dir, id, files); len(got) != 0 {
		t.Fatalf("cancelled: heads = %+v, want none", got)
	}

	old := folderHeadBudget
	folderHeadBudget = 0
	t.Cleanup(func() { folderHeadBudget = old })
	if got := (localFS{}).FolderHeads(context.Background(), dir, id, files); len(got) != 0 {
		t.Fatalf("no budget: heads = %+v, want none", got)
	}
}

func TestFolderHeadsSkipsMountPoints(t *testing.T) {
	dir := t.TempDir()
	headRepo(t, dir, "here", "ref: refs/heads/main\n")
	mounted := headRepo(t, dir, "mounted", "ref: refs/heads/main\n")
	fakeMountPoints(t, mounted)
	wantHeads(t, dir, listedHeads(t, dir), map[string]folderHead{"here": {ref: "main"}})
}

// fakeFSType makes the filesystem of every file opened under one of the paths look like
// NFS.
func fakeFSType(t *testing.T, paths ...string) {
	t.Helper()
	old := fsType
	fsType = func(f *os.File) (int64, error) {
		for _, p := range paths {
			if within(f.Name(), p) {
				return 0x6969, nil // NFS_SUPER_MAGIC
			}
		}
		return old(f)
	}
	t.Cleanup(func() { fsType = old })
}

func TestFolderHeadsOnlyOnLocalFilesystems(t *testing.T) {
	dir := t.TempDir()
	headRepo(t, dir, "repo", "ref: refs/heads/main\n")
	fakeFSType(t, dir)
	if got := listedHeads(t, dir); got != nil {
		t.Fatalf("heads = %+v, want nil on NFS", got)
	}
}

func TestFolderHeadsGitdirOnAnotherFilesystem(t *testing.T) {
	dir := t.TempDir()
	remote := t.TempDir()
	headRepo(t, dir, "local", "ref: refs/heads/main\n")
	git := filepath.Join(remote, "wt")
	mkdirs(t, remote, "wt")
	writeFile(t, filepath.Join(git, "HEAD"), "ref: refs/heads/wt\n")
	mkdirs(t, dir, "wt")
	writeFile(t, filepath.Join(dir, "wt", ".git"), "gitdir: "+git+"\n")
	wantHeads(t, dir, listedHeads(t, dir), map[string]folderHead{"local": {ref: "main"}, "wt": {ref: "wt"}})
	fakeFSType(t, remote)
	wantHeads(t, dir, listedHeads(t, dir), map[string]folderHead{"local": {ref: "main"}})
}

func TestFolderHeadsReplacedFolder(t *testing.T) {
	dir := t.TempDir()
	headRepo(t, dir, "repo", "ref: refs/heads/main\n")
	files, err := localFS{}.List(dir)
	if err != nil {
		t.Fatal(err)
	}
	other := localFS{}.DirID(t.TempDir())
	if got := headsOf(t, dir, other, files); got != nil {
		t.Fatalf("heads = %+v, want nil for another folder", got)
	}
	if got := headsOf(t, dir, fileID{}, files); got != nil {
		t.Fatalf("heads = %+v, want nil for an unknown folder", got)
	}
	if got := headsOf(t, filepath.Join(dir, "gone"), localFS{}.DirID(dir), files); got != nil {
		t.Fatalf("heads = %+v, want nil for a folder gone", got)
	}
}

func TestParseHead(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want folderHead
		ok   bool
	}{
		{"ref: refs/heads/main", folderHead{ref: "main"}, true},
		{"ref: refs/heads/main\r\n", folderHead{ref: "main"}, true},
		{"ref: refs/tags/v1", folderHead{ref: "tags/v1"}, true},
		{"ref: refs/heads/", folderHead{}, false},
		{"ref: refs/", folderHead{}, false},
		{"ref: refs/heads/.invalid", folderHead{}, false},
		{"ref: refs/heads/a\x00b", folderHead{}, false},
		{"", folderHead{}, false},
		{strings.Repeat("9", 64), folderHead{ref: "9999999", detached: true}, true},
		{strings.Repeat("9", 41), folderHead{}, false},
		{strings.Repeat("g", 40), folderHead{}, false},
	} {
		got, ok := parseHead([]byte(tc.in))
		if got != tc.want || ok != tc.ok {
			t.Errorf("parseHead(%q) = %+v, %v; want %+v, %v", tc.in, got, ok, tc.want, tc.ok)
		}
	}
}

func TestMemSourceFolderHeads(t *testing.T) {
	s := &memSource{
		files: map[string]string{"/r/a/x": "", "/r/b/x": "", "/r/c": ""},
		heads: map[string]folderHead{"/r/a": {ref: "main"}, "/r/c": {ref: "no"}, "/r/z": {ref: "no"}},
	}
	files, err := s.List("/r")
	if err != nil {
		t.Fatal(err)
	}
	got := s.FolderHeads(context.Background(), "/r", fileID{}, files)
	if len(got) != 1 || got["/r/a"] != (folderHead{ref: "main"}) {
		t.Fatalf("heads = %+v, want only /r/a", got)
	}
}

// fakeHeadStatx passes what headStatx says of each path through change, which may make it
// look like another mount or the root of one, and records the paths looked at in seen.
func fakeHeadStatx(t *testing.T, change func(path string, st *unix.Statx_t)) (seen *[]string) {
	t.Helper()
	seen = new([]string)
	var mu sync.Mutex
	old := headStatx
	headStatx = func(dirfd int, name string, flags int) (unix.Statx_t, error) {
		st, err := old(dirfd, name, flags)
		base, _ := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", dirfd))
		path := filepath.Join(base, name)
		mu.Lock()
		*seen = append(*seen, path)
		mu.Unlock()
		if err == nil {
			change(path, &st)
		}
		return st, err
	}
	t.Cleanup(func() { headStatx = old })
	return seen
}

// fakeMountAt makes every path within dir look like it is on the mount id, dir its root.
func fakeMountAt(t *testing.T, dir string, id uint64) func(string, *unix.Statx_t) {
	t.Helper()
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatal(err)
	}
	return func(path string, st *unix.Statx_t) {
		if within(path, real) {
			st.Mask |= unix.STATX_MNT_ID
			st.Mnt_id = id
			if path == real {
				st.Attributes_mask |= unix.STATX_ATTR_MOUNT_ROOT
				st.Attributes |= unix.STATX_ATTR_MOUNT_ROOT
			}
		}
	}
}

// stubMountKinds makes mountinfo list only the mounts of kinds, by id.
func stubMountKinds(t *testing.T, kinds map[uint64]string) {
	t.Helper()
	old := readMountKinds
	readMountKinds = func() mountKinds { return mountKinds{byID: kinds, byDev: map[uint64]string{}} }
	t.Cleanup(func() { readMountKinds = old })
}

// recordOpens records the names of the listed folders opened to look at their .git.
func recordOpens(t *testing.T) *[]string {
	t.Helper()
	opened := new([]string)
	var mu sync.Mutex
	old := headOpenDir
	headOpenDir = func(dirfd int, name string) (int, error) {
		mu.Lock()
		*opened = append(*opened, name)
		mu.Unlock()
		return old(dirfd, name)
	}
	t.Cleanup(func() { headOpenDir = old })
	return opened
}

// Found by the safety audit: a folder that is the root of a mount (an automount point, a
// FUSE mount) or on another mount is looked at, never opened: an open would mount it or
// wait for its daemon.
func TestFolderHeadsNeverOpensMountPoints(t *testing.T) {
	dir := t.TempDir()
	headRepo(t, dir, "here", "ref: refs/heads/main\n")
	auto := headRepo(t, dir, "auto", "ref: refs/heads/main\n")
	other := headRepo(t, dir, "other", "ref: refs/heads/main\n")
	realAuto, err := filepath.EvalSymlinks(auto)
	if err != nil {
		t.Fatal(err)
	}
	realOther, err := filepath.EvalSymlinks(other)
	if err != nil {
		t.Fatal(err)
	}
	fakeHeadStatx(t, func(path string, st *unix.Statx_t) {
		switch path {
		case realAuto: // The root of a mount, as autofs shows one not mounted yet
			st.Attributes_mask |= unix.STATX_ATTR_MOUNT_ROOT
			st.Attributes |= unix.STATX_ATTR_MOUNT_ROOT
		case realOther: // Only on another mount, as a kernel without the attribute shows it
			st.Mask |= unix.STATX_MNT_ID
			st.Mnt_id = 1 << 41
		}
	})
	opened := recordOpens(t)
	wantHeads(t, dir, listedHeads(t, dir), map[string]folderHead{"here": {ref: "main"}})
	if !slices.Equal(*opened, []string{"here"}) {
		t.Errorf("opened %v, want only here", *opened)
	}
}

// gitdirRepo makes the folder name of dir a worktree whose .git names gitdir.
func gitdirRepo(t *testing.T, dir, name, gitdir string) {
	t.Helper()
	mkdirs(t, dir, name)
	writeFile(t, filepath.Join(dir, name, ".git"), "gitdir: "+gitdir+"\n")
}

// A gitdir is resolved by hand as the kernel would: through symlinks (relative and
// absolute, with ".." after one going up from its target), at most gitdirHops of them, and
// not through a loop.
func TestFolderHeadsGitdirThroughSymlinks(t *testing.T) {
	dir := t.TempDir()
	main := headRepo(t, dir, "main", "ref: refs/heads/main\n")
	wt := filepath.Join(main, ".git", "worktrees", "wt")
	mkdirs(t, "/", wt)
	writeFile(t, filepath.Join(wt, "HEAD"), "ref: refs/heads/wt\n")
	symlink(t, "main", filepath.Join(dir, "rel"))
	symlink(t, filepath.Join(main, ".git"), filepath.Join(dir, "abs"))
	gitdirRepo(t, dir, "viarel", "../rel/.git/worktrees/wt")
	gitdirRepo(t, dir, "viaabs", "../abs/./worktrees//wt/")
	gitdirRepo(t, dir, "dotdot", "../rel/../main/.git/worktrees/wt")
	gitdirRepo(t, dir, "rootdotdot", "/../.."+wt)
	// A loop, and chains of 40 and 41 symlinks.
	symlink(t, "loopb", filepath.Join(dir, "loopa"))
	symlink(t, "loopa", filepath.Join(dir, "loopb"))
	gitdirRepo(t, dir, "loop", "../loopa/x")
	for i := 0; i <= gitdirHops; i++ {
		next := fmt.Sprintf("hop%d", i+1)
		if i == gitdirHops {
			next = "main/.git/worktrees/wt"
		}
		symlink(t, next, filepath.Join(dir, fmt.Sprintf("hop%d", i)))
	}
	gitdirRepo(t, dir, "hops40", "../hop1")
	gitdirRepo(t, dir, "hops41", "../hop0")
	// What the path reaches must be a folder; a file on the way ends it.
	gitdirRepo(t, dir, "throughfile", "../main/.git/HEAD/x")

	wt1 := folderHead{ref: "wt"}
	wantHeads(t, dir, listedHeads(t, dir), map[string]folderHead{
		"main": {ref: "main"}, "viarel": wt1, "viaabs": wt1, "dotdot": wt1, "rootdotdot": wt1, "hops40": wt1,
	})
}

// Found by the safety audit: a gitdir that leads onto another mount (NFS, FUSE, autofs
// under /net) is followed only onto a mount of a local type that mountinfo lists, and not
// looked into otherwise: listing must not hang on a server or reach out to one.
func TestFolderHeadsGitdirOntoAnotherMount(t *testing.T) {
	const remoteID = 1 << 42
	for _, tc := range []struct {
		name  string
		kinds map[uint64]string
		want  bool
	}{
		{"local type", map[uint64]string{remoteID: "ext4"}, true},
		{"fuse", map[uint64]string{remoteID: "fuse.sshfs"}, false},
		{"autofs", map[uint64]string{remoteID: "autofs"}, false},
		{"nfs", map[uint64]string{remoteID: "nfs4"}, false},
		{"not in mountinfo", map[uint64]string{}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, remote := t.TempDir(), t.TempDir()
			headRepo(t, dir, "local", "ref: refs/heads/main\n")
			git := filepath.Join(remote, "repo", "wt")
			mkdirs(t, "/", git)
			writeFile(t, filepath.Join(git, "HEAD"), "ref: refs/heads/wt\n")
			gitdirRepo(t, dir, "abs", git)
			symlink(t, remote, filepath.Join(dir, "link"))
			gitdirRepo(t, dir, "rel", "../link/repo/wt")
			// A .git folder that is itself the root of another mount: never, whatever its type.
			mounted := headRepo(t, dir, "gitmount", "ref: refs/heads/main\n")
			onRemote := fakeMountAt(t, remote, remoteID)
			onGit := fakeMountAt(t, filepath.Join(mounted, ".git"), remoteID)
			seen := fakeHeadStatx(t, func(path string, st *unix.Statx_t) {
				onRemote(path, st)
				onGit(path, st)
			})
			stubMountKinds(t, tc.kinds)
			want := map[string]folderHead{"local": {ref: "main"}}
			if tc.want {
				want["abs"], want["rel"] = folderHead{ref: "wt"}, folderHead{ref: "wt"}
			}
			wantHeads(t, dir, listedHeads(t, dir), want)
			realRemote, err := filepath.EvalSymlinks(remote)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range *seen {
				if !tc.want && within(p, realRemote) && p != realRemote {
					t.Errorf("looked into the other mount: %s", p)
				}
			}
		})
	}
}

// fakeMountRoots makes each of paths look like the root of a mount, of its own (ids from
// 1<<43) with newID, else of the one it is on, when looked at with any of the flags in when
// (0: always).
func fakeMountRoots(t *testing.T, when int, newID bool, paths ...string) func(string, int, *unix.Statx_t) {
	t.Helper()
	real := make([]string, len(paths))
	for i, p := range paths {
		r, err := filepath.EvalSymlinks(p)
		if err != nil {
			t.Fatal(err)
		}
		real[i] = r
	}
	return func(path string, flags int, st *unix.Statx_t) {
		if when != 0 && flags&when == 0 {
			return
		}
		for i, r := range real {
			if path == r {
				if newID {
					st.Mask |= unix.STATX_MNT_ID
					st.Mnt_id = 1<<43 + uint64(i)
				}
				st.Attributes_mask |= unix.STATX_ATTR_MOUNT_ROOT
				st.Attributes |= unix.STATX_ATTR_MOUNT_ROOT
			}
		}
	}
}

// fakeHeadStatxFlags is fakeHeadStatx with the flags of each look.
func fakeHeadStatxFlags(t *testing.T, change func(path string, flags int, st *unix.Statx_t)) {
	t.Helper()
	old := headStatx
	headStatx = func(dirfd int, name string, flags int) (unix.Statx_t, error) {
		st, err := old(dirfd, name, flags)
		base, _ := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", dirfd))
		if err == nil {
			change(filepath.Join(base, name), flags, &st)
		}
		return st, err
	}
	t.Cleanup(func() { headStatx = old })
}

// Found by the re-audit: a HEAD, a .git file or a .git folder that is a mount point (a FUSE
// file bind-mounted there) is never opened; nor a folder that became a mount point between
// the look before opening it and the open (seen on the descriptor).
func TestFolderHeadsRefusesMountedFiles(t *testing.T) {
	dir := t.TempDir()
	headRepo(t, dir, "here", "ref: refs/heads/main\n")
	head := headRepo(t, dir, "headmount", "ref: refs/heads/main\n")
	gitDir := headRepo(t, dir, "gitmount", "ref: refs/heads/main\n")
	main := headRepo(t, dir, "main", "ref: refs/heads/main\n")
	gitdirRepo(t, dir, "filemount", filepath.Join(main, ".git"))
	swapped := headRepo(t, dir, "swapped", "ref: refs/heads/main\n")
	// Each only flagged as a mount's root, on the mount it is on (as a bind mount of the
	// same filesystem shows), and a mount of a local type: only that flag refuses them.
	always := fakeMountRoots(t, 0, false, filepath.Join(head, ".git", "HEAD"), filepath.Join(gitDir, ".git"),
		filepath.Join(dir, "filemount", ".git"))
	onDescriptor := fakeMountRoots(t, unix.AT_EMPTY_PATH, false, swapped)
	fakeHeadStatxFlags(t, func(path string, flags int, st *unix.Statx_t) {
		always(path, flags, st)
		onDescriptor(path, flags, st)
	})
	opened := recordOpens(t)
	wantHeads(t, dir, listedHeads(t, dir), map[string]folderHead{"here": {ref: "main"}, "main": {ref: "main"}})
	if !slices.Contains(*opened, "swapped") {
		t.Errorf("opened %v: the swapped folder was refused before it was opened, so this tests nothing", *opened)
	}
}

// The mounts of the listed folder's own path are the ones a walk may stand on when
// mountinfo does not list them: "/" is one, a mount elsewhere is not.
func TestHeadWalkAncestors(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "a/b")
	d, _, err := openTop(filepath.Join(dir, "a", "b"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	root, err := headStatx(unix.AT_FDCWD, "/", 0)
	if err != nil {
		t.Fatal(err)
	}
	here, err := headStatx(d.fd(), "", unix.AT_EMPTY_PATH)
	if err != nil {
		t.Fatal(err)
	}
	w := &headWalk{listed: d, top: statxMount(&here)}
	if !w.ancestor(statxMount(&root)) || !w.ancestor(statxMount(&here)) {
		t.Errorf("ancestors %v: want / (%v) and the folder's own (%v)", w.ancestors, statxMount(&root), statxMount(&here))
	}
	stranger := mountKey{id: 1 << 44, hasID: true}
	if w.ancestor(stranger) {
		t.Errorf("a mount off the path is an ancestor: %v", w.ancestors)
	}
	stubMountKinds(t, map[uint64]string{})
	if !w.allowed(statxMount(&root)) || w.allowed(stranger) {
		t.Error("allowed: want / without mountinfo, and not a stranger")
	}
}

func TestParseMountInfoLine(t *testing.T) {
	for _, tc := range []struct {
		line string
		want mountInfoEntry
		ok   bool
	}{
		{"36 35 98:0 /mnt1 /mnt2 rw,noatime master:1 - ext3 /dev/root rw,errors=continue\n",
			mountInfoEntry{id: 36, dev: unix.Mkdev(98, 0), devOK: true, point: "/mnt2", kind: "ext3"}, true},
		{"25 1 0:22 / /run/media/me/My\\040Disk rw,relatime shared:5 master:2 propagate_from:1 - vfat /dev/sdb1 rw",
			mountInfoEntry{id: 25, dev: unix.Mkdev(0, 22), devOK: true, point: "/run/media/me/My Disk", kind: "vfat"}, true},
		{"40 1 0:50 / /net rw - autofs systemd-1 rw", // No optional field
			mountInfoEntry{id: 40, dev: unix.Mkdev(0, 50), devOK: true, point: "/net", kind: "autofs"}, true},
		{"41 1 x:y / /odd rw - fuse.sshfs host: rw",
			mountInfoEntry{id: 41, point: "/odd", kind: "fuse.sshfs"}, true},
		{"42 1 0:1 / /nodash rw shared:1", mountInfoEntry{}, false},
		{"42 1 0:1 / /lastdash rw -", mountInfoEntry{}, false},
		{"x 1 0:1 / /bad rw - ext4 /dev/x rw", mountInfoEntry{}, false},
		{"short line", mountInfoEntry{}, false},
		{"", mountInfoEntry{}, false},
	} {
		got, ok := parseMountInfoLine(tc.line)
		if ok != tc.ok || (ok && got != tc.want) {
			t.Errorf("parseMountInfoLine(%q) = %+v, %v; want %+v, %v", tc.line, got, ok, tc.want, tc.ok)
		}
	}
}

// Without a mount id (a kernel before 5.8) the type is found by the device.
func TestMountKindsByDevice(t *testing.T) {
	k := mountKinds{byID: map[uint64]string{7: "nfs4"}, byDev: map[uint64]string{unix.Mkdev(8, 1): "ext4"}}
	if kind, ok := k.of(mountKey{dev: unix.Mkdev(8, 1)}); !ok || kind != "ext4" {
		t.Errorf("by device: %q, %v", kind, ok)
	}
	if _, ok := k.of(mountKey{dev: 7}); ok {
		t.Error("a device found among the ids")
	}
	if kind, ok := k.of(mountKey{id: 7, dev: unix.Mkdev(8, 1), hasID: true}); !ok || kind != "nfs4" {
		t.Errorf("by id: %q, %v", kind, ok)
	}
	old := mountInfoFile
	mountInfoFile = filepath.Join(t.TempDir(), "mountinfo")
	t.Cleanup(func() { mountInfoFile = old })
	writeFile(t, mountInfoFile, "30 1 8:1 / / rw - ext4 /dev/sda1 rw\n31 30 0:40 / /net rw - autofs auto rw\n")
	read := readMountKinds()
	if read.byID[31] != "autofs" || read.byDev[unix.Mkdev(8, 1)] != "ext4" {
		t.Errorf("readMountKinds = %+v", read)
	}
}
