package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// linkAll runs makeLinks of kind in dest to the entries names of dir, each under its own
// name.
func linkAll(t *testing.T, ctx context.Context, kind linkKind, dir, dest string, prog progress, names ...string) ([]createdLink, error) {
	t.Helper()
	files := make([]file, len(names))
	for i, n := range names {
		files[i] = fileNamed(t, dir, n)
	}
	made, _, err := makeLinks(ctx, kind, localFS{}, dir, localID(dir, true), files, names, localFS{}, dest, localID(dest, true), prog)
	return made, err
}

// inodeOf is the device and inode of path itself.
func inodeOf(t *testing.T, path string) fileKey {
	t.Helper()
	st, err := statx(path, false)
	if err != nil {
		t.Fatal(err)
	}
	return statxKey(st)
}

func TestRelativeTarget(t *testing.T) {
	for _, tt := range []struct{ dir, target, want string }{
		{"/a/b", "/a/b/f", "f"},
		{"/a/b", "/a/c/f", "../c/f"},
		{"/a/b/c", "/f", "../../../f"},
		{"/", "/a/f", "a/f"},
		{"/a/b/", "/a/b/sub/f", "sub/f"},
		{"/a/b", "/a", ".."},
		{"/a", "/a", "."},
		{"/a/./b/../c", "/a/c/f", "f"},
	} {
		if got, err := relativeTarget(tt.dir, tt.target); err != nil || got != tt.want {
			t.Errorf("relativeTarget(%q, %q) = %q, %v; want %q", tt.dir, tt.target, got, err, tt.want)
		}
	}
	if _, err := relativeTarget("a", "/b"); err == nil {
		t.Error("a relative folder accepted")
	}
}

func TestCheckLinks(t *testing.T) {
	a, d := file{Name: "a"}, file{Name: "d", IsDir: true}
	dirLink := file{Name: "dl", IsDir: true, IsSymlink: true}
	for _, tt := range []struct {
		kind  linkKind
		files []file
		names []string
		err   string
	}{
		{linkSymbolic, []file{a, d}, []string{"a", "d"}, ""},
		{linkHard, []file{a, dirLink}, []string{"a", "dl"}, ""},
		{linkHard, []file{d}, []string{"d"}, "Hard link: d is a folder, which cannot have hard links; make a symlink instead"},
		{linkSymbolic, []file{{Name: "..", IsParent: true}}, []string{".."}, "Symlink: .. is the parent entry, which is never a target"},
		{linkRelative, []file{a}, []string{"x/y"}, "Relative symlink a: "},
		{linkSymbolic, []file{a}, []string{""}, "Symlink a: "},
		{linkSymbolic, []file{a, d}, []string{"x", "x"}, "Symlink: more than one link would be called x; take them one at a time"},
		{linkSymbolic, nil, nil, "Symlink: nothing to link"},
	} {
		err := checkLinks(tt.kind, tt.files, tt.names)
		switch {
		case tt.err == "" && err != nil:
			t.Errorf("%v %q: %v", tt.kind, tt.names, err)
		case tt.err != "" && (err == nil || !strings.HasPrefix(err.Error(), tt.err)):
			t.Errorf("%v %q: %v, want %q", tt.kind, tt.names, err, tt.err)
		}
	}
}

func TestSymlinkAbsoluteAndRelative(t *testing.T) {
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "src/d", "deep/x/y")
	writeFiles(t, filepath.Join(root, "src"), "data", "a")
	// The pane on the links' folder is on a symlink to it: the relative path goes from
	// where the folder really is.
	if err := os.Symlink(filepath.Join(root, "deep", "x", "y"), filepath.Join(root, "ly")); err != nil {
		t.Fatal(err)
	}
	src, dest := filepath.Join(root, "src"), filepath.Join(root, "ly")
	if made, err := linkAll(t, context.Background(), linkSymbolic, src, dest, noProgress{}, "a", "d"); err != nil || len(made) != 2 {
		t.Fatalf("made %+v, %v", made, err)
	}
	if got, _ := os.Readlink(filepath.Join(dest, "a")); got != filepath.Join(src, "a") {
		t.Errorf("absolute link holds %q", got)
	}
	if err := os.Remove(filepath.Join(dest, "a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dest, "d")); err != nil {
		t.Fatal(err)
	}
	if made, err := linkAll(t, context.Background(), linkRelative, src, dest, noProgress{}, "a", "d"); err != nil || len(made) != 2 {
		t.Fatalf("made %+v, %v", made, err)
	}
	if got, _ := os.Readlink(filepath.Join(dest, "a")); got != "../../../src/a" {
		t.Errorf("relative link holds %q", got)
	}
	if readFile(t, filepath.Join(dest, "a")) != "data" {
		t.Error("the relative link does not lead to the file")
	}
	if st, err := os.Stat(filepath.Join(dest, "d")); err != nil || !st.IsDir() {
		t.Errorf("the link to the folder: %v", err)
	}
}

// A link is never made over anything: a file, a symlink, a broken symlink keep their
// place, and each target is a line of the error.
func TestLinkNeverReplaces(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b", "c")
	writeFiles(t, dest, "keep", "a")
	if err := os.Symlink(filepath.Join(dest, "a"), filepath.Join(dest, "b")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nowhere", filepath.Join(dest, "c")); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []linkKind{linkSymbolic, linkRelative, linkHard} {
		made, err := linkAll(t, context.Background(), kind, src, dest, noProgress{}, "a", "b", "c")
		lines := errorLines(err)
		if len(made) != 0 || len(lines) != 3 {
			t.Fatalf("%s: made %+v, errors %q", kind.title(), made, lines)
		}
		for _, l := range lines {
			if !strings.Contains(l, "already exists in the other pane's folder; nothing was replaced") {
				t.Errorf("%s: %q", kind.title(), l)
			}
		}
	}
	if readFile(t, filepath.Join(dest, "a")) != "keep" {
		t.Error("a was replaced")
	}
	if got, _ := os.Readlink(filepath.Join(dest, "c")); got != "nowhere" {
		t.Error("the broken link was replaced")
	}
}

func TestHardLink(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a")
	if err := os.Symlink("a", filepath.Join(src, "l")); err != nil {
		t.Fatal(err)
	}
	made, err := linkAll(t, context.Background(), linkHard, src, dest, noProgress{}, "a", "l")
	if err != nil || len(made) != 2 || !made[0].hard {
		t.Fatalf("made %+v, %v", made, err)
	}
	if inodeOf(t, filepath.Join(dest, "a")) != inodeOf(t, filepath.Join(src, "a")) {
		t.Error("a is not a hard link of the file")
	}
	// A symlink is linked itself, not what it points to.
	if inodeOf(t, filepath.Join(dest, "l")) != inodeOf(t, filepath.Join(src, "l")) {
		t.Error("l is not a hard link of the symlink")
	}
	if got, _ := os.Readlink(filepath.Join(dest, "l")); got != "a" {
		t.Errorf("l holds %q", got)
	}
}

// A hard link across filesystems is refused, by the device check and by linkat's EXDEV.
func TestHardLinkAcrossRealDevicesRefused(t *testing.T) {
	dest := xdevDir(t)
	src := t.TempDir()
	writeFiles(t, src, "data", "a")
	made, err := linkAll(t, context.Background(), linkHard, src, dest, noProgress{}, "a")
	if len(made) != 0 || !errors.Is(err, errOtherDevice) {
		t.Fatalf("made %+v, %v", made, err)
	}
	assertGone(t, filepath.Join(dest, "a"))
	// Symlinks go across filesystems.
	if made, err := linkAll(t, context.Background(), linkRelative, src, dest, noProgress{}, "a"); err != nil || len(made) != 1 {
		t.Fatalf("symlink: made %+v, %v", made, err)
	}
	if readFile(t, filepath.Join(dest, "a")) != "data" {
		t.Error("the symlink does not lead to the file")
	}
}

// The device check refuses before linkat is tried (a bind mount of the same filesystem
// would get EXDEV from linkat, which says the same).
func TestHardLinkRefusesAnotherDevice(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a")
	from, _, err := openTop(src)
	if err != nil {
		t.Fatal(err)
	}
	defer from.close()
	to, toSt, err := openTop(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer to.close()
	st, err := statIn(from, "a")
	if err != nil {
		t.Fatal(err)
	}
	other := *toSt
	other.Dev_minor++
	if err := hardLink(from, "a", st, &other, to, "a"); !errors.Is(err, errOtherDevice) {
		t.Fatalf("%v", err)
	}
	assertGone(t, filepath.Join(dest, "a"))
}

func TestLinkRefusesAChangedTarget(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a")
	f := fileNamed(t, src, "a")
	if err := os.Remove(filepath.Join(src, "a")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, src, "other", "a")
	for _, kind := range []linkKind{linkSymbolic, linkHard} {
		made, _, err := makeLinks(context.Background(), kind, localFS{}, src, localID(src, true), []file{f}, []string{"a"}, localFS{}, dest, localID(dest, true), noProgress{})
		if len(made) != 0 || err == nil || !strings.Contains(err.Error(), "it changed since it was listed") {
			t.Errorf("%s: made %+v, %v", kind.title(), made, err)
		}
	}
	assertGone(t, filepath.Join(dest, "a"))
	// And a destination folder that is not the one listed any more.
	gone := localID(dest, true)
	if err := os.Rename(dest, dest+".old"); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, filepath.Dir(dest), filepath.Base(dest))
	made, _, err := makeLinks(context.Background(), linkSymbolic, localFS{}, src, localID(src, true), []file{fileNamed(t, src, "a")}, []string{"a"}, localFS{}, dest, gone, noProgress{})
	if len(made) != 0 || err == nil || !strings.Contains(err.Error(), "is no longer the folder listed") {
		t.Errorf("made %+v, %v", made, err)
	}
}

// A destination that cannot be written fails each target on its own line, and makes
// nothing.
func TestLinksIntoAReadOnlyFolder(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes anywhere")
	}
	src, dest := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b")
	if err := os.Chmod(dest, 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dest, 0o755) })
	made, err := linkAll(t, context.Background(), linkSymbolic, src, dest, noProgress{}, "a", "b")
	if lines := errorLines(err); len(made) != 0 || len(lines) != 2 || !strings.Contains(lines[1], "Symlink b: symlink ") || !strings.Contains(lines[1], "permission denied") {
		t.Fatalf("made %+v, errors %q", made, lines)
	}
}

func TestLinksCancelled(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b", "c")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	prog := &hooked{progress: noProgress{}, onName: func(name string) {
		if name == "b" {
			cancel()
		}
	}}
	made, err := linkAll(t, ctx, linkSymbolic, src, dest, prog, "a", "b", "c")
	if lines := errorLines(err); len(made) != 2 || !isCancel(err) || len(lines) != 1 || lines[0] != "Symlink cancelled: 1 of 3 not linked" {
		t.Fatalf("made %+v, errors %q", made, lines)
	}
	assertGone(t, filepath.Join(dest, "c"))
}

// The undo of links removes each only while it is the link made, and never the last name
// of a file.
func TestRemoveLinksOnlyWhileTheyAreTheLinksMade(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b", "c")
	sym, err := linkAll(t, context.Background(), linkSymbolic, src, dest, noProgress{}, "a", "b")
	if err != nil {
		t.Fatal(err)
	}
	hard, err := linkAll(t, context.Background(), linkHard, src, dest, noProgress{}, "c")
	if err != nil {
		t.Fatal(err)
	}
	// b is replaced by a file of that name, c becomes the file's only name.
	if err := os.Remove(filepath.Join(dest, "b")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dest, "precious", "b")
	if err := os.Remove(filepath.Join(src, "c")); err != nil {
		t.Fatal(err)
	}
	done, err := removeLinks(context.Background(), dest, localID(dest, true), false, append(sym, hard...), noProgress{})
	lines := errorLines(err)
	if done != 1 || len(lines) != 2 || !strings.HasSuffix(lines[0], "it is no longer the symlink Twin made; it is kept") || !strings.HasSuffix(lines[1], "it is the file's last name now; it is kept") {
		t.Fatalf("done %d, errors %q", done, lines)
	}
	assertGone(t, filepath.Join(dest, "a"))
	if readFile(t, filepath.Join(dest, "b")) != "precious" || readFile(t, filepath.Join(dest, "c")) != "data" {
		t.Error("removed what was not the link made")
	}
	if readFile(t, filepath.Join(src, "a")) != "data" {
		t.Error("what the link led to was removed")
	}
}

// The Symlink action through Update: the name is asked for one target, the link is made in
// the other pane's folder, which shows it, and Ctrl+Z removes it.
func TestSymlinkActionAndUndo(t *testing.T) {
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a", "b")
	m := cursorTo(t, newTestModel(t, src, dest), "a")
	m = runAction(t, m, "symlink")
	in, ok := top(m).(inputModal)
	if !ok || in.input.Value() != "a" {
		t.Fatalf("opened %T", top(m))
	}
	m.modals[0] = in.withValue("link", 4)
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if len(m.errLog) != 0 {
		t.Fatalf("log %q", logText(m))
	}
	if got, _ := os.Readlink(filepath.Join(dest, "link")); got != filepath.Join(src, "a") {
		t.Fatalf("link holds %q", got)
	}
	if m.notice != "Made the symlink "+filepath.Join(dest, "link") {
		t.Errorf("notice %q", m.notice)
	}
	if names(m.rightPane.files) != ".. link" || cursorName(t, m.rightPane) != "link" {
		t.Errorf("other pane %q", names(m.rightPane.files))
	}
	m = undoConfirmed(t, m, "Undo: remove the link "+filepath.Join(dest, "link")+"?")
	assertGone(t, filepath.Join(dest, "link"))
	if readFile(t, filepath.Join(src, "a")) != "data" {
		t.Error("the target was touched")
	}

	// Two targets: asked once, each under its own name.
	m = send(t, send(t, m, press(tea.KeyInsert)), press(tea.KeyInsert))
	m = runAction(t, m, "hardlink")
	if c, ok := top(m).(confirmModal); !ok || c.prompt != "Make 2 hard links in "+dest+"?" {
		t.Fatalf("opened %#v", top(m))
	}
	m = sendKeepingNotice(t, m, key('y'))
	if len(m.errLog) != 0 || m.notice != "Made 2 hard links in "+dest {
		t.Fatalf("log %q, notice %q", logText(m), m.notice)
	}
	for _, n := range []string{"a", "b"} {
		if inodeOf(t, filepath.Join(dest, n)) != inodeOf(t, filepath.Join(src, n)) {
			t.Errorf("%s is not a hard link", n)
		}
	}
	if len(m.leftPane.selected) != 0 {
		t.Error("the selection was kept")
	}
}

// A hostile name stays the real name: the prompt shows it made safe, and the link gets
// the real one.
func TestSymlinkKeepsAHostileName(t *testing.T) {
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	name := "evil\x1b[2J\u202e"
	writeFiles(t, src, "data", name)
	m := cursorTo(t, newTestModel(t, src, dest), name)
	m = runAction(t, m, "symlink_relative")
	in := top(m).(inputModal)
	if in.input.Value() != safeText(name) {
		t.Fatalf("field %q", in.input.Value())
	}
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if got, err := os.Readlink(filepath.Join(dest, name)); err != nil || got != filepath.Join("..", filepath.Base(src), name) {
		t.Fatalf("link %q, %v; log %q", got, err, logText(m))
	}
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(dest, name), &st); err != nil {
		t.Fatal(err)
	}
}

// A symlink that would not lead to its target (a wrong relative path, a folder swapped
// meanwhile) is removed again, and the target is a line of the error.
func TestSymlinkThatLeadsElsewhereIsRemoved(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b")
	to, _, err := openTop(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer to.close()
	err = symlinkTo(filepath.Join(src, "b"), filepath.Join(src, "a"), to, "l")
	if err == nil || err.Error() != "the link would not lead to it; no link was made" {
		t.Fatalf("%v", err)
	}
	assertGone(t, filepath.Join(dest, "l"))
	// A target that leads nowhere (a broken link) is linked without the check.
	if err := os.Symlink("nowhere", filepath.Join(src, "broken")); err != nil {
		t.Fatal(err)
	}
	if err := symlinkTo(filepath.Join(src, "broken"), filepath.Join(src, "broken"), to, "l"); err != nil {
		t.Fatal(err)
	}
}

// The check after linkat: a link of another file than the one looked at is removed again,
// while it is a link of the file now at the target's name and not its only name.
func TestHardLinkOfAnotherFileIsRemovedAgain(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b")
	from, _, err := openTop(src)
	if err != nil {
		t.Fatal(err)
	}
	defer from.close()
	to, toSt, err := openTop(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer to.close()
	looked, err := statIn(from, "b") // As if a had been b when it was looked at
	if err != nil {
		t.Fatal(err)
	}
	if err := hardLink(from, "a", looked, toSt, to, "l"); err == nil || err.Error() != "it changed while it was being linked; no link was made" {
		t.Fatalf("%v", err)
	}
	assertGone(t, filepath.Join(dest, "l"))
	if readFile(t, filepath.Join(src, "a")) != "data" {
		t.Error("a was touched")
	}
}

// A name the system refuses keeps the prompt open with the name as typed.
func TestLinkPromptStaysOnABadName(t *testing.T) {
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a")
	m := cursorTo(t, newTestModel(t, src, dest), "a")
	m = runAction(t, m, "symlink")
	m = typeText(t, m, "/x")
	m = send(t, m, press(tea.KeyEnter))
	in, ok := top(m).(inputModal)
	if !ok || in.input.Value() != "a/x" || !strings.HasPrefix(logText(m), "Symlink a: ") {
		t.Fatalf("modal %T, log %q", top(m), logText(m))
	}
	assertGone(t, filepath.Join(dest, "a"))
}

// A hard link reloads the pane on the target's folder too (the link count and change time
// of the target changed), and Ctrl+Z removes a relative symlink.
func TestLinksReloadTheSourceAndUndoARelativeSymlink(t *testing.T) {
	src, dest := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a")
	m := cursorTo(t, newTestModel(t, src, dest), "a")
	before := fileNamed(t, src, "a").ID
	m = sendKeepingNotice(t, runAction(t, m, "hardlink"), press(tea.KeyEnter))
	if len(m.errLog) != 0 {
		t.Fatalf("log %q", logText(m))
	}
	if f := m.leftPane.files[1]; f.Name != "a" || f.ID.ctime == before.ctime {
		t.Errorf("the source pane was not read again: %+v", f.ID)
	}
	m = undoConfirmed(t, m, "Undo: remove the link "+filepath.Join(dest, "a")+"?")
	assertGone(t, filepath.Join(dest, "a"))

	m = cursorTo(t, m, "a")
	m = sendKeepingNotice(t, runAction(t, m, "symlink_relative"), press(tea.KeyEnter))
	if got, _ := os.Readlink(filepath.Join(dest, "a")); got != filepath.Join("..", filepath.Base(src), "a") {
		t.Fatalf("link holds %q; log %q", got, logText(m))
	}
	m = undoConfirmed(t, m, "Undo: remove the link "+filepath.Join(dest, "a")+"?")
	assertGone(t, filepath.Join(dest, "a"))
	if readFile(t, filepath.Join(src, "a")) != "data" || len(m.errLog) != 0 {
		t.Errorf("log %q", logText(m))
	}
}

// A hard link of another file than the one looked at is left for the user when it is not
// a link of what is now at the target's name: removing it could lose that file.
func TestWrongHardLinkLeftWhenTheTargetNameMovedOn(t *testing.T) {
	src, dest := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a")
	if err := os.Link(filepath.Join(src, "a"), filepath.Join(dest, "l")); err != nil {
		t.Fatal(err)
	}
	// a goes away under another name, and another file takes its name.
	if err := os.Rename(filepath.Join(src, "a"), filepath.Join(src, "kept")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, src, "other", "a")
	from, _, err := openTop(src)
	if err != nil {
		t.Fatal(err)
	}
	defer from.close()
	to, _, err := openTop(dest)
	if err != nil {
		t.Fatal(err)
	}
	defer to.close()
	now, err := statIn(to, "l")
	if err != nil {
		t.Fatal(err)
	}
	err = removeWrongLink(from, "a", to, "l", now)
	if err == nil || !strings.HasSuffix(err.Error(), "may be a link of another file: remove it by hand") {
		t.Fatalf("%v", err)
	}
	if readFile(t, filepath.Join(dest, "l")) != "data" {
		t.Error("the link was removed")
	}
}
