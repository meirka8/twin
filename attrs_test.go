package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// permOf is the mode bits of path itself (07777), failing the test if it cannot be read.
func permOf(t *testing.T, path string) uint32 {
	t.Helper()
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		t.Fatal(err)
	}
	return st.Mode & modeMask
}

// chmodAll runs changeAttrs with the chmod c on the entries names of dir.
func chmodAll(t *testing.T, dir string, c modeChange, prog progress, names ...string) (int, error) {
	t.Helper()
	files := make([]file, len(names))
	for i, n := range names {
		files[i] = fileNamed(t, dir, n)
	}
	return changeAttrs(context.Background(), "chmod", localFS{}, dir, localID(dir, true), files, chmodOp{c}, c.recursive, prog)
}

// chmodTree is a folder tree of dir: tree/{f, sub/{g, deep/h}}, files 0644, folders 0755.
func chmodTree(t *testing.T, dir string) {
	t.Helper()
	mkdirs(t, dir, "tree/sub/deep")
	writeFiles(t, filepath.Join(dir, "tree"), "x", "f")
	writeFiles(t, filepath.Join(dir, "tree", "sub"), "x", "g")
	writeFiles(t, filepath.Join(dir, "tree", "sub", "deep"), "x", "h")
}

func TestModeBitsAndGrid(t *testing.T) {
	if got := (modeBits{set: 0o111, clear: 0o022}).apply(0o4666); got != 0o4755 {
		t.Errorf("apply: %o", got)
	}
	// +X: x on folders only.
	c := modeChange{dirs: modeBits{set: 0o111}, recursive: true}
	if c.newMode(0o644, true) != 0o755 || c.newMode(0o644, false) != 0o644 {
		t.Errorf("+X: dir %o, file %o", c.newMode(0o644, true), c.newMode(0o644, false))
	}
	if !(modeChange{}).none() || c.none() {
		t.Error("none")
	}
	g := gridOf([]file{{Mode: 0o755}, {Mode: 0o750 | os.ModeSetgid}})
	if b := g.bits(); b.set != 0o750 || b.clear != 0o5022 {
		t.Errorf("mixed grid: set %o clear %o", b.set, b.clear)
	}
	if _, ok := g.octal(); ok {
		t.Error("a mixed grid has an octal")
	}
	if o, ok := gridOfOctal(0o2755, true).octal(); !ok || o != "2755" {
		t.Errorf("octal %q", o)
	}
	if o, ok := gridOf([]file{{Mode: 0o644}}).octal(); !ok || o != "0644" {
		t.Errorf("one file: %q", o)
	}
}

func TestCheckChmodAndChown(t *testing.T) {
	parent := file{Name: "..", IsParent: true}
	link := file{Name: "l", IsSymlink: true}
	if checkChmod([]file{parent}) == nil || checkChown([]file{parent}) == nil {
		t.Error(".. accepted")
	}
	if err := checkChmod([]file{link}); !errors.Is(err, errLinkMode) {
		t.Errorf("chmod of a link: %v", err)
	}
	if checkChown([]file{link}) != nil {
		t.Error("chown of a link refused: it changes the link itself")
	}
	if checkChmod(nil) == nil || checkChown(nil) == nil {
		t.Error("nothing accepted")
	}
	if canRecurse([]file{{Name: "d", IsDir: true, IsSymlink: true}}) || !canRecurse([]file{{Name: "d", IsDir: true}}) {
		t.Error("canRecurse")
	}
}

// stubOwners makes the user database know alice (1500) and staff (1600), and nothing else.
func stubOwners(t *testing.T) {
	t.Helper()
	oldU, oldG := lookupUserID, lookupGroupID
	lookupUserID = func(name string) (string, error) {
		if name == "alice" {
			return "1500", nil
		}
		return "", user.UnknownUserError(name)
	}
	lookupGroupID = func(name string) (string, error) {
		if name == "staff" {
			return "1600", nil
		}
		return "", user.UnknownGroupError(name)
	}
	t.Cleanup(func() { lookupUserID, lookupGroupID = oldU, oldG })
}

// A lookup that fails for another reason than an unknown name says so, wrapped.
func TestResolveOwnerLookupFailure(t *testing.T) {
	old := lookupUserID
	broke := errors.New("directory service unreachable")
	lookupUserID = func(string) (string, error) { return "", broke }
	t.Cleanup(func() { lookupUserID = old })
	_, err := resolveOwner("alice", "")
	if !errors.Is(err, broke) || err.Error() != "owner: looking up the user alice: directory service unreachable" {
		t.Fatalf("%v", err)
	}
}

// A recursive chown skips a mount point inside the tree and changes the rest.
func TestChownRecursiveSkipsANestedMount(t *testing.T) {
	dir := t.TempDir()
	chmodTree(t, dir)
	fakeMountPoints(t, filepath.Join(dir, "tree", "sub"))
	files := []file{fileNamed(t, dir, "tree")}
	gid := os.Getgid()
	if groups, err := os.Getgroups(); err == nil {
		for _, g := range groups {
			if g != gid {
				gid = g
				break
			}
		}
	}
	done, err := changeAttrs(context.Background(), "chown", localFS{}, dir, localID(dir, true), files, chownOp{ownerChange{uid: -1, gid: gid}}, true, noProgress{})
	if lines := errorLines(err); done != 0 || len(lines) != 1 || lines[0] != "chown tree: sub is a mount point; skipped" {
		t.Fatalf("done %d, errors %q", done, lines)
	}
	gidOf := func(p string) int {
		var st unix.Stat_t
		if err := unix.Lstat(filepath.Join(dir, p), &st); err != nil {
			t.Fatal(err)
		}
		return int(st.Gid)
	}
	if gidOf("tree") != gid || gidOf("tree/f") != gid {
		t.Error("the rest of the tree was not changed")
	}
	if gid != os.Getgid() && (gidOf("tree/sub") == gid || gidOf("tree/sub/g") == gid) {
		t.Error("the mount was changed")
	}
}

func TestResolveOwner(t *testing.T) {
	stubOwners(t)
	for _, tt := range []struct {
		user, group string
		want        ownerChange
		err         string
	}{
		{user: "alice", want: ownerChange{1500, -1}},
		{group: "staff", want: ownerChange{-1, 1600}},
		{user: "alice", group: "staff", want: ownerChange{1500, 1600}},
		{user: "42", group: "7", want: ownerChange{42, 7}}, // Numbers need no name
		{user: "bob", err: "owner: there is no user called bob"},
		{group: "wheel", err: "owner: there is no group called wheel"},
		{user: "4294967295", err: "owner: 4294967295 is not a user id"},
		{err: "owner: give a user, a group or both"},
	} {
		got, err := resolveOwner(tt.user, tt.group)
		if tt.err != "" {
			if err == nil || err.Error() != tt.err {
				t.Errorf("%q:%q: error %v, want %q", tt.user, tt.group, err, tt.err)
			}
			continue
		}
		if err != nil || got != tt.want {
			t.Errorf("%q:%q: %+v, %v", tt.user, tt.group, got, err)
		}
	}
}

func TestChmodOneFileExactly(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	mkdirs(t, dir, "d")
	writeFiles(t, filepath.Join(dir, "d"), "x", "in")
	b := gridOfOctal(0o750, true).bits()
	done, err := chmodAll(t, dir, modeChange{files: b, dirs: b}, noProgress{}, "a", "d")
	if err != nil || done != 2 {
		t.Fatalf("done %d, %v", done, err)
	}
	if permOf(t, filepath.Join(dir, "a")) != 0o750 || permOf(t, filepath.Join(dir, "d")) != 0o750 {
		t.Errorf("modes %o %o", permOf(t, filepath.Join(dir, "a")), permOf(t, filepath.Join(dir, "d")))
	}
	if permOf(t, filepath.Join(dir, "d", "in")) != 0o644 {
		t.Error("not recursive, yet what is inside changed")
	}
}

// A recursive chmod changes files and folders apart, leaves symlinks and what they lead
// to alone, and changes a folder the walk could not enter as it was.
func TestChmodRecursiveFilesAndFoldersApart(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	chmodTree(t, dir)
	writeFiles(t, outside, "victim", "v")
	if err := os.Chmod(filepath.Join(outside, "v"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "v"), filepath.Join(dir, "tree", "sub", "lf")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "tree", "ld")); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(dir, "tree", "sub", "deep")
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	// Folders: u+rwx, o-rx. Files: g+w, o-r.
	c := modeChange{dirs: modeBits{set: 0o700, clear: 0o005}, files: modeBits{set: 0o020, clear: 0o004}, recursive: true}
	done, err := chmodAll(t, dir, c, noProgress{}, "tree")
	if err != nil || done != 1 {
		t.Fatalf("done %d, %v", done, err)
	}
	for path, want := range map[string]uint32{
		"tree": 0o750, "tree/sub": 0o750, "tree/sub/deep": 0o700,
		"tree/f": 0o660, "tree/sub/g": 0o660, "tree/sub/deep/h": 0o660,
	} {
		if got := permOf(t, filepath.Join(dir, path)); got != want {
			t.Errorf("%s: %o, want %o", path, got, want)
		}
	}
	if permOf(t, filepath.Join(outside, "v")) != 0o600 || permOf(t, outside)&0o005 == 0 {
		t.Error("a symlink was followed out of the tree")
	}
}

func TestChmodRefusesALinkAndAChangedTarget(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	if err := os.Symlink("a", filepath.Join(dir, "l")); err != nil {
		t.Fatal(err)
	}
	files := []file{fileNamed(t, dir, "b"), fileNamed(t, dir, "l")}
	// b is replaced after it was listed; l is a link (refused by checkChmod already, and
	// by the walk if one comes this far).
	if err := os.Remove(filepath.Join(dir, "b")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "new", "b")
	c := modeChange{files: modeBits{set: 0o111}, dirs: modeBits{set: 0o111}}
	done, err := changeAttrs(context.Background(), "chmod", localFS{}, dir, localID(dir, true), files, chmodOp{c}, false, noProgress{})
	lines := errorLines(err)
	if done != 0 || len(lines) != 2 || !strings.Contains(lines[0], "chmod b: it changed since it was listed") || !strings.Contains(lines[1], "chmod l: is a link") {
		t.Fatalf("done %d, errors %q", done, lines)
	}
	if permOf(t, filepath.Join(dir, "a")) != 0o644 || permOf(t, filepath.Join(dir, "b")) != 0o644 {
		t.Error("changed anyway")
	}
}

func TestChmodNeverEntersAMount(t *testing.T) {
	dir := t.TempDir()
	chmodTree(t, dir)
	fakeMountPoints(t, filepath.Join(dir, "tree", "sub"))
	c := modeChange{files: modeBits{set: 0o111}, dirs: modeBits{clear: 0o005}, recursive: true}
	done, err := chmodAll(t, dir, c, noProgress{}, "tree")
	if lines := errorLines(err); done != 0 || len(lines) != 1 || lines[0] != "chmod tree: sub is a mount point; skipped" {
		t.Fatalf("done %d, errors %q", done, lines)
	}
	if permOf(t, filepath.Join(dir, "tree", "f")) != 0o755 || permOf(t, filepath.Join(dir, "tree")) != 0o750 {
		t.Error("the rest of the tree was not changed")
	}
	if permOf(t, filepath.Join(dir, "tree", "sub")) != 0o755 || permOf(t, filepath.Join(dir, "tree", "sub", "g")) != 0o644 {
		t.Error("the mount was changed")
	}
}

// A folder swapped for a symlink to a folder outside the tree, as the walk reaches it, is
// never gone into: the link is left alone, and what it leads to too.
func TestChmodFolderSwappedForALinkMidWalk(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	chmodTree(t, dir)
	writeFiles(t, outside, "victim", "v")
	sub := filepath.Join(dir, "tree", "sub")
	prog := &hooked{progress: noProgress{}, onName: func(name string) {
		if name == filepath.Join("tree", "sub") {
			if err := os.Rename(sub, filepath.Join(dir, "away")); err != nil {
				t.Error(err)
			}
			if err := os.Symlink(outside, sub); err != nil {
				t.Error(err)
			}
		}
	}}
	c := modeChange{files: modeBits{set: 0o111}, dirs: modeBits{clear: 0o077}, recursive: true}
	if _, err := chmodAll(t, dir, c, prog, "tree"); err != nil {
		t.Fatal(err)
	}
	if permOf(t, filepath.Join(outside, "v")) != 0o644 || permOf(t, outside)&0o077 == 0 {
		t.Error("the walk went through the link")
	}
	if permOf(t, filepath.Join(dir, "away", "g")) != 0o644 {
		t.Error("the folder moved away was changed")
	}
	if permOf(t, filepath.Join(dir, "tree", "f")) != 0o755 {
		t.Error("the rest of the tree was not changed")
	}
}

// A target folder swapped for another folder after it was looked at is refused: what is
// opened must be the device and inode looked at.
func TestChmodTargetSwappedForAnotherFolder(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "tree/sub", "other")
	writeFiles(t, filepath.Join(dir, "other"), "x", "o")
	d, _, err := openTop(filepath.Join(dir, "tree"))
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	st, err := statIn(d, "sub")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "tree", "sub"), filepath.Join(dir, "gone")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(dir, "other"), filepath.Join(dir, "tree", "sub")); err != nil {
		t.Fatal(err)
	}
	w := attrWalk{ctx: context.Background(), prog: noProgress{}, op: chmodOp{modeChange{files: modeBits{set: 0o111}, recursive: true}}, recursive: true}
	w.entry(d, "sub", "", "sub", st, nil, 1)
	if !errors.Is(w.first, errSwapped) || w.changed != 0 {
		t.Fatalf("first %v, changed %d", w.first, w.changed)
	}
	if permOf(t, filepath.Join(dir, "tree", "sub", "o")) != 0o644 {
		t.Error("the folder swapped in was changed")
	}
}

func TestChmodCancelLeavesTheRestAsItWas(t *testing.T) {
	dir := t.TempDir()
	chmodTree(t, dir)
	writeFiles(t, dir, "x", "later")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prog := &hooked{progress: noProgress{}, onName: func(name string) {
		if name == filepath.Join("tree", "f") {
			cancel()
		}
	}}
	c := modeChange{files: modeBits{set: 0o100}, dirs: modeBits{clear: 0o005}, recursive: true}
	files := []file{fileNamed(t, dir, "tree"), fileNamed(t, dir, "later")}
	done, err := changeAttrs(ctx, "chmod", localFS{}, dir, localID(dir, true), files, chmodOp{c}, true, prog)
	if lines := errorLines(err); done != 0 || !isCancel(err) || len(lines) != 1 || lines[0] != "chmod cancelled: tree was changed in part; 2 of 2 items not changed" {
		t.Fatalf("done %d, errors %q", done, lines)
	}
	if permOf(t, filepath.Join(dir, "tree", "f")) != 0o744 {
		t.Error("an entry before the cancel was not changed")
	}
	for _, p := range []string{"tree/sub/deep/h", "later"} {
		if permOf(t, filepath.Join(dir, p)) != 0o644 {
			t.Errorf("%s changed after the cancel", p)
		}
	}
	if permOf(t, filepath.Join(dir, "tree")) != 0o755 {
		t.Error("a bit was cleared on the folder though the walk inside it did not end")
	}
}

// One line per target that failed, naming the first entry inside and the count of more.
func TestChownNotPermittedIsOneLinePerItem(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may give files away")
	}
	dir := t.TempDir()
	chmodTree(t, dir)
	writeFiles(t, dir, "x", "a")
	files := []file{fileNamed(t, dir, "tree"), fileNamed(t, dir, "a")}
	done, err := changeAttrs(context.Background(), "chown", localFS{}, dir, localID(dir, true), files, chownOp{ownerChange{uid: 0, gid: -1}}, true, noProgress{})
	lines := errorLines(err)
	if done != 0 || len(lines) != 2 {
		t.Fatalf("done %d, errors %q", done, lines)
	}
	if !strings.HasPrefix(lines[0], "chown tree: f: operation not permitted (only root can give a file to another user") || !strings.HasSuffix(lines[0], "(and 5 more inside)") {
		t.Errorf("line %q", lines[0])
	}
	if !strings.HasPrefix(lines[1], "chown a: operation not permitted") {
		t.Errorf("line %q", lines[1])
	}
}

// A real chown: to the user's own uid and another group of theirs when there is one; a
// symlink is changed itself.
func TestChownToOwnUserAndGroup(t *testing.T) {
	dir := t.TempDir()
	chmodTree(t, dir)
	if err := os.Symlink("/nonexistent", filepath.Join(dir, "tree", "l")); err != nil {
		t.Fatal(err)
	}
	gid := os.Getgid()
	if groups, err := os.Getgroups(); err == nil {
		for _, g := range groups {
			if g != gid {
				gid = g
				break
			}
		}
	}
	files := []file{fileNamed(t, dir, "tree")}
	done, err := changeAttrs(context.Background(), "chown", localFS{}, dir, localID(dir, true), files, chownOp{ownerChange{uid: os.Getuid(), gid: gid}}, true, noProgress{})
	if err != nil || done != 1 {
		t.Fatalf("done %d, %v", done, err)
	}
	for _, p := range []string{"tree", "tree/f", "tree/sub/deep/h", "tree/l"} {
		var st unix.Stat_t
		if err := unix.Lstat(filepath.Join(dir, p), &st); err != nil {
			t.Fatal(err)
		}
		if int(st.Uid) != os.Getuid() || int(st.Gid) != gid {
			t.Errorf("%s: %d:%d, want %d:%d", p, st.Uid, st.Gid, os.Getuid(), gid)
		}
	}
}

// chmodProc, the way to chmod an O_PATH descriptor before Linux 6.6, changes the file the
// descriptor is open on.
func TestChmodThroughProc(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	d, _, err := openTop(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer d.close()
	fd, _, err := openPathIn(d, "a")
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	if err := chmodProc(fd, 0o600); err != nil {
		t.Fatal(err)
	}
	if permOf(t, filepath.Join(dir, "a")) != 0o600 {
		t.Error("not changed")
	}
}

// However deep the tree, a recursive chmod holds a bounded number of descriptors. Run in a
// child process whose limit of open files is 64 (see TestDeepTreeUnderALowLimitOfOpenFiles).
func TestChmodDeepTreeUnderALowLimitOfOpenFiles(t *testing.T) {
	const depth = 300
	if os.Getenv("TWIN_LOW_NOFILE") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestChmodDeepTreeUnderALowLimitOfOpenFiles$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), "TWIN_LOW_NOFILE=1")
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS") {
			t.Fatalf("in the child: %v\n%s", err, out)
		}
		return
	}
	dir := t.TempDir()
	var was unix.Rlimit
	if err := unix.Getrlimit(unix.RLIMIT_NOFILE, &was); err != nil {
		t.Fatal(err)
	}
	low := unix.Rlimit{Cur: 64, Max: was.Max}
	if err := unix.Setrlimit(unix.RLIMIT_NOFILE, &low); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Setrlimit(unix.RLIMIT_NOFILE, &was) })
	deep := dir
	for i := range depth {
		deep = filepath.Join(deep, "d")
		if err := os.Mkdir(deep, 0o755); err != nil {
			t.Fatal(err)
		}
		writeFiles(t, deep, fmt.Sprint(i), "f")
	}
	c := modeChange{files: modeBits{set: 0o100}, dirs: modeBits{clear: 0o005}, recursive: true}
	if done, err := chmodAll(t, dir, c, noProgress{}, "d"); err != nil || done != 1 {
		t.Fatalf("done %d, %v", done, err)
	}
	bottom := filepath.Join(dir, strings.Repeat("d/", depth))
	if permOf(t, filepath.Join(bottom, "f")) != 0o744 || permOf(t, bottom) != 0o750 || permOf(t, filepath.Join(dir, "d")) != 0o750 {
		t.Errorf("bottom %o, its file %o", permOf(t, bottom), permOf(t, filepath.Join(bottom, "f")))
	}
}

// The dialog through Update: the palette's action opens it on the targets' mode, typed
// octal digits fill the grid, and Enter runs the job.
func TestChmodDialog(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a")
	m := cursorTo(t, newTestModel(t, dir, t.TempDir()), "a")
	m = runAction(t, m, "chmod")
	c, ok := top(m).(chmodModal)
	if !ok {
		t.Fatalf("opened %T, log %+v", top(m), m.errLog)
	}
	if o, _ := c.grids[gridFiles].octal(); o != "0644" || c.canRecurse {
		t.Fatalf("grid %q, recursive %v", o, c.canRecurse)
	}
	m = typeText(t, m, "751")
	if o, _ := top(m).(chmodModal).grids[gridFiles].octal(); o != "751" {
		t.Fatalf("after typing: %q", o)
	}
	m = send(t, m, press(tea.KeySpace)) // Owner read: set → clear
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if top(m) != nil || len(m.errLog) != 0 {
		t.Fatalf("modal %T, log %+v", top(m), m.errLog)
	}
	if got := permOf(t, filepath.Join(dir, "a")); got != 0o351 {
		t.Errorf("mode %o", got)
	}
	if m.notice != "Permissions changed: a" {
		t.Errorf("notice %q", m.notice)
	}
}

// Recursive in the dialog: both grids start at "as it is", and setting x on the folders
// only is chmod's +X.
func TestChmodDialogRecursivePlusX(t *testing.T) {
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "d/sub")
	writeFiles(t, filepath.Join(dir, "d", "sub"), "x", "f")
	if err := os.Chmod(filepath.Join(dir, "d", "sub"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "d", "sub"), 0o755) })
	m := cursorTo(t, newTestModel(t, dir, t.TempDir()), "d")
	m = runAction(t, m, "chmod")
	m = send(t, m, key('r'))
	c := top(m).(chmodModal)
	if !c.recursive || c.tab != gridDirs || !c.change().none() {
		t.Fatalf("recursive %v, tab %d, change %+v", c.recursive, c.tab, c.change())
	}
	for _, k := range []tea.KeyPressMsg{press(tea.KeyRight), press(tea.KeyRight), press(tea.KeySpace), press(tea.KeyDown), press(tea.KeySpace), press(tea.KeyDown), press(tea.KeySpace)} {
		m = send(t, m, k)
	}
	if b := top(m).(chmodModal).change(); b.dirs.set != 0o111 || b.files.set|b.files.clear|b.dirs.clear != 0 {
		t.Fatalf("change %+v", b)
	}
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if len(m.errLog) != 0 {
		t.Fatalf("log %+v", m.errLog)
	}
	if permOf(t, filepath.Join(dir, "d", "sub")) != 0o755 || permOf(t, filepath.Join(dir, "d", "sub", "f")) != 0o644 {
		t.Errorf("sub %o, f %o", permOf(t, filepath.Join(dir, "d", "sub")), permOf(t, filepath.Join(dir, "d", "sub", "f")))
	}
}

// ctrlU clears a text field up to its cursor.
var ctrlU = tea.KeyPressMsg{Code: 'u', Mod: tea.ModCtrl}

// The Owner dialog through Update: an unknown name fails the job before anything changes;
// a user by number is a real chown, which the user may do to themselves.
func TestChownDialog(t *testing.T) {
	stubOwners(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a")
	m := cursorTo(t, newTestModel(t, dir, t.TempDir()), "a")
	m = runAction(t, m, "chown")
	if c, ok := top(m).(chownModal); !ok || c.canRecurse {
		t.Fatalf("opened %T", top(m))
	}
	m = typeText(t, send(t, m, ctrlU), "bob")
	m = send(t, m, press(tea.KeyEnter))
	if !strings.Contains(logText(m), "there is no user called bob") {
		t.Fatalf("log %q", logText(m))
	}
	m = runAction(t, m, "chown")
	m = typeText(t, send(t, m, ctrlU), fmt.Sprint(os.Getuid()))
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if len(m.errLog) != 1 || m.notice != "Owner: already as asked, nothing changed" {
		t.Fatalf("log %q, notice %q", logText(m), m.notice)
	}
}

// Recursive from the Owner dialog: Tab to the box, Space ticks it, and everything inside
// is changed (to the user's own group, which they may).
func TestChownDialogRecursive(t *testing.T) {
	dir := realDir(t, t.TempDir())
	chmodTree(t, dir)
	m := cursorTo(t, newTestModel(t, dir, t.TempDir()), "tree")
	m = runAction(t, m, "chown")
	m = send(t, m, ctrlU)
	m = typeText(t, send(t, m, press(tea.KeyTab)), fmt.Sprint(os.Getgid()))
	m = send(t, send(t, m, press(tea.KeyTab)), press(tea.KeySpace))
	if c := top(m).(chownModal); !c.recursive || c.group.Value() != fmt.Sprint(os.Getgid()) || c.user.Value() != "" {
		t.Fatalf("dialog %+v", c)
	}
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if len(m.errLog) != 0 || !strings.HasPrefix(m.notice, "Owner") {
		t.Fatalf("log %q, notice %q", logText(m), m.notice)
	}
	if j := m.jobs.list(); len(j) != 1 || !strings.Contains(j[0].title, "and everything inside") {
		t.Fatalf("jobs %+v", j)
	}
}

func TestAttrActionsAreLocalOnly(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	mem := &memSource{files: map[string]string{"/docs/a.txt": "x"}}
	m = cursorTo(t, load(t, m, false, mem, "/docs"), "a.txt")
	for _, name := range []string{"chmod", "chown", "symlink", "symlink_relative", "hardlink"} {
		mm := runAction(t, m, name)
		if top(mm) != nil || len(mm.errLog) != 1 || !strings.Contains(logText(mm), "local filesystem only") {
			t.Errorf("%s: modal %T, log %q", name, top(mm), logText(mm))
		}
	}
	// The jobs check again, and refuse a local-looking path of another source.
	f := m.leftPane.files[1]
	if _, err := chmodJob(mem, "/docs", fileID{}, []file{f}, modeChange{files: modeBits{set: 1}}).work(context.Background(), noProgress{}); err == nil || !strings.Contains(err.Error(), "local filesystem only") {
		t.Errorf("chmod job: %v", err)
	}
	if _, err := linkJob(linkSymbolic, mem, "/docs", fileID{}, []file{f}, []string{"l"}, localFS{}, t.TempDir(), fileID{}).work(context.Background(), noProgress{}); err == nil || !strings.Contains(err.Error(), "local filesystem only") {
		t.Errorf("link job: %v", err)
	}
}

// Enter on the boxes as they were changes nothing; and only the boxes changed are applied,
// so a chmod made by another program since the listing is not undone.
func TestChmodDialogAppliesOnlyWhatChanged(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a")
	m := cursorTo(t, newTestModel(t, dir, t.TempDir()), "a")
	m = sendKeepingNotice(t, runAction(t, m, "chmod"), press(tea.KeyEnter))
	if top(m) != nil || m.notice != "Permissions: nothing to change" || len(m.jobs.list()) != 0 {
		t.Fatalf("modal %T, notice %q, jobs %d", top(m), m.notice, len(m.jobs.list()))
	}
	if localID(filepath.Join(dir, "a"), false).btime == 0 {
		t.Skip("no birth time here: a chmod since the listing makes the file changed")
	}
	m = runAction(t, m, "chmod") // On 0644 as listed
	if err := os.Chmod(filepath.Join(dir, "a"), 0o600); err != nil {
		t.Fatal(err)
	}
	m = send(t, send(t, m, press(tea.KeyRight)), press(tea.KeyRight))
	m = send(t, send(t, m, press(tea.KeySpace)), press(tea.KeySpace)) // Owner x: clear → as it is → set
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if got := permOf(t, filepath.Join(dir, "a")); got != 0o700 || len(m.errLog) != 0 {
		t.Fatalf("mode %o, log %q", got, logText(m))
	}
}

// Three octal digits leave setuid, setgid and sticky as they are; four set them.
func TestChmodDialogOctal(t *testing.T) {
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "d")
	if err := unix.Chmod(filepath.Join(dir, "d"), 0o2775); err != nil { // os.Chmod takes fs.ModeSetgid, not 02000
		t.Fatal(err)
	}
	m := cursorTo(t, newTestModel(t, dir, t.TempDir()), "d")
	m = typeText(t, runAction(t, m, "chmod"), "75")
	if c := top(m).(chmodModal); c.octal != "75" || c.change().none() == false {
		t.Fatalf("two digits: %q, change %+v", c.octal, c.change())
	}
	m = send(t, m, press(tea.KeyBackspace))
	m = typeText(t, m, "50")
	c := top(m).(chmodModal)
	if o, _ := c.grids[gridFiles].octal(); c.octal != "750" || o != "750" || c.grids[gridFiles][10] != bitKeep {
		t.Fatalf("typed %q, grid %q", c.octal, o)
	}
	if !strings.Contains(frame(m), "Octal    750_") {
		t.Errorf("frame:\n%s", frame(m))
	}
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if got := permOf(t, filepath.Join(dir, "d")); got != 0o2750 {
		t.Fatalf("three digits: %o, log %q", got, logText(m))
	}
	m = typeText(t, runAction(t, m, "chmod"), "0700")
	if !strings.Contains(frame(m), "Octal    0700\n") && !strings.Contains(frame(m), "Octal    0700 ") {
		t.Errorf("four digits drawn with a cursor:\n%s", frame(m))
	}
	sendKeepingNotice(t, m, press(tea.KeyEnter))
	if got := permOf(t, filepath.Join(dir, "d")); got != 0o700 {
		t.Fatalf("four digits: %o", got)
	}
}

// r: only with a folder among the targets; off again puts the targets' grid back. Tab goes
// between the folders' grid and the files'.
func TestChmodDialogRecursiveToggleAndTab(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a")
	mkdirs(t, dir, "d")
	m := cursorTo(t, newTestModel(t, dir, t.TempDir()), "a")
	m = sendKeepingNotice(t, runAction(t, m, "chmod"), key('r'))
	if c := top(m).(chmodModal); c.recursive || m.notice != "Recursive needs a folder among the targets" {
		t.Fatalf("recursive %v, notice %q", c.recursive, m.notice)
	}
	m.modals = nil
	m = cursorTo(t, m, "d")
	m = runAction(t, m, "chmod")
	initial := top(m).(chmodModal).grids[gridFiles]
	m = send(t, send(t, m, key('r')), press(tea.KeyTab))
	m = send(t, m, press(tea.KeySpace))
	c := top(m).(chmodModal)
	if c.tab != gridFiles || c.grids[gridFiles][0] != bitSet || c.grids[gridDirs][0] != bitKeep {
		t.Fatalf("tab %d, grids %v", c.tab, c.grids)
	}
	if ch := c.change(); ch.files.set != 0o400 || !ch.dirs.none() || !ch.recursive {
		t.Fatalf("change %+v", ch)
	}
	m = send(t, m, press(tea.KeyTab))
	if top(m).(chmodModal).tab != gridDirs {
		t.Fatal("Tab did not go back to the folders")
	}
	m = send(t, m, key('r'))
	if c := top(m).(chmodModal); c.recursive || c.grids[gridFiles] != initial || !c.change().none() {
		t.Fatalf("r off: %+v", c)
	}
}

// A target that is a mount point is changed alone, never with its whole filesystem.
func TestChmodRecursiveRefusesAMountPointTarget(t *testing.T) {
	dir := t.TempDir()
	chmodTree(t, dir)
	fakeMountPoints(t, filepath.Join(dir, "tree"))
	c := modeChange{files: modeBits{set: 0o111}, dirs: modeBits{clear: 0o005}, recursive: true}
	done, err := chmodAll(t, dir, c, noProgress{}, "tree")
	if lines := errorLines(err); done != 0 || len(lines) != 1 || lines[0] != "chmod tree: tree is a mount point; not changed: change it alone, without Recursive" {
		t.Fatalf("done %d, errors %q", done, lines)
	}
	if permOf(t, filepath.Join(dir, "tree")) != 0o755 || permOf(t, filepath.Join(dir, "tree", "f")) != 0o644 {
		t.Error("changed")
	}
	c.recursive = false
	if done, err := chmodAll(t, dir, c, noProgress{}, "tree"); err != nil || done != 1 || permOf(t, filepath.Join(dir, "tree")) != 0o750 {
		t.Fatalf("alone: done %d, %v", done, err)
	}
}

// Permissions and Owner say which selected entries hidden from view they leave out.
func TestAttrDialogsSayWhatTheyLeaveOut(t *testing.T) {
	stubOwners(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a", ".rc")
	for _, tt := range []struct{ action, want string }{
		{"chmod", "Permissions: 1 selected item hidden as hidden files left out"},
		{"chown", "Owner: 1 selected item hidden as hidden files left out"},
	} {
		m := selectAll(newTestModel(t, dir, t.TempDir()))
		m = send(t, m, alt('.'))
		m = runAction(t, m, tt.action)
		if tt.action == "chown" {
			m = typeText(t, send(t, m, ctrlU), fmt.Sprint(os.Getuid()))
		} else {
			m = send(t, m, key('x')) // Owner read: set → clear
		}
		next, _ := m.Update(press(tea.KeyEnter))
		if got := next.(model).notice; !strings.Contains(got, tt.want) {
			t.Errorf("%s: notice %q", tt.action, got)
		}
	}
}

func TestAttrsNotices(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	for _, tt := range []struct {
		msg  attrsDoneMsg
		want string
	}{
		{attrsDoneMsg{what: "Permissions", done: 1, total: 1, changed: 3, name: "a"}, "Permissions changed: a"},
		{attrsDoneMsg{what: "Owner", done: 3, total: 3, changed: 3}, "Owner changed: 3 items"},
		{attrsDoneMsg{what: "Permissions", done: 2, total: 3, changed: 2, err: errors.New("x")}, "Permissions changed: 2 of 3 items"},
		{attrsDoneMsg{what: "Owner", done: 2, total: 2}, "Owner: already as asked, nothing changed"},
		{attrsDoneMsg{what: "Permissions", done: 1, total: 2, err: errors.New("x")}, "Permissions: already as asked, nothing changed"},
	} {
		mm := m
		tt.msg.source = localFS{}
		tt.msg.apply(&mm)
		if mm.notice != tt.want {
			t.Errorf("notice %q, want %q", mm.notice, tt.want)
		}
	}
}
