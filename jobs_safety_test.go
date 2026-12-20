package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/sys/unix"
)

// mountAt returns the mount of the directory dir.
func mountAt(t *testing.T, dir string) mountKey {
	t.Helper()
	key, err := mountOfPath(dir)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// fakeMountPoints makes the directories given, and what is in them, look like other mounts.
func fakeMountPoints(t *testing.T, dirs ...string) {
	t.Helper()
	for i, d := range dirs {
		real, err := filepath.EvalSymlinks(d)
		if err != nil {
			t.Fatal(err)
		}
		dirs[i] = real
	}
	old := mountOf
	mountOf = func(dirfd int, path string) (mountKey, error) {
		full := path
		if !filepath.IsAbs(path) {
			var base string
			if dirfd == unix.AT_FDCWD {
				base, _ = os.Getwd()
			} else {
				base, _ = os.Readlink(fmt.Sprintf("/proc/self/fd/%d", dirfd))
			}
			full = filepath.Join(base, path)
		}
		for i, d := range dirs {
			if within(full, d) {
				return mountKey{id: 1<<40 + uint64(i), hasID: true}, nil
			}
		}
		return old(dirfd, path)
	}
	t.Cleanup(func() { mountOf = old })
}

func TestDeleteNeverEntersAMount(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "tree/sub/m")
	writeFiles(t, filepath.Join(dir, "tree"), "x", "a")
	writeFiles(t, filepath.Join(dir, "tree", "sub", "m"), "precious", "keep")
	m := filepath.Join(dir, "tree", "sub", "m")
	fakeMountPoints(t, m)

	msg := deleteFiles(context.Background(), localFS{}, dir, []file{fileNamed(t, dir, "tree")}, noProgress{})
	if lines := errorLines(msg.err); len(lines) != 1 || lines[0] != "delete tree: tree/sub/m is a mount point; not deleted" {
		t.Fatalf("errors %q", lines)
	}
	if readFile(t, filepath.Join(m, "keep")) != "precious" {
		t.Fatal("the mount was emptied")
	}
	assertGone(t, filepath.Join(dir, "tree", "a"))

	// The mount point itself, deleted directly.
	sub := filepath.Join(dir, "tree", "sub")
	msg = deleteFiles(context.Background(), localFS{}, sub, []file{fileNamed(t, sub, "m")}, noProgress{})
	if lines := errorLines(msg.err); len(lines) != 1 || lines[0] != "delete m: m is a mount point; not deleted" || len(msg.deleted) != 0 {
		t.Fatalf("errors %q, deleted %v", lines, msg.deleted)
	}
	if readFile(t, filepath.Join(m, "keep")) != "precious" {
		t.Fatal("the mount was emptied")
	}
}

func TestCopyAndMoveSkipMounts(t *testing.T) {
	src := t.TempDir()
	mkdirs(t, src, "d/m")
	writeFiles(t, filepath.Join(src, "d"), "f", "f")
	writeFiles(t, filepath.Join(src, "d", "m"), "precious", "keep")
	m := filepath.Join(src, "d", "m")
	fakeMountPoints(t, m)
	if n := treeSize(context.Background(), filepath.Join(src, "d")); n.files != 1 {
		t.Errorf("treeSize counts the mount: %+v", n)
	}

	dst := t.TempDir()
	err := transferFiles(context.Background(), cleanBatch(fileNamed(t, src, "d")), dst, false, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "d/m is a mount point; skipped") {
		t.Fatalf("copy: %v", err)
	}
	if readFile(t, filepath.Join(dst, "d", "f")) != "f" {
		t.Fatal("the rest was not copied")
	}
	assertGone(t, filepath.Join(dst, "d", "m"))

	simulateCrossDevice(t)
	for _, item := range []string{"d", "d/m"} { // A tree holding a mount, and the mount itself
		dst := t.TempDir()
		dir, name := filepath.Split(filepath.Join(src, item))
		err := transferFiles(context.Background(), cleanBatch(fileNamed(t, dir, name)), dst, true, copyOptions{}, noProgress{})
		if err == nil || !strings.Contains(err.Error(), "is a mount point; skipped") {
			t.Fatalf("move %s: %v", item, err)
		}
		if readFile(t, filepath.Join(m, "keep")) != "precious" || readFile(t, filepath.Join(src, "d", "f")) != "f" {
			t.Fatalf("move %s removed sources", item)
		}
		assertGone(t, filepath.Join(dst, name))
	}
}

// The source of a move across filesystems is not removed through a mount that appeared
// on its directory after it was copied.
func TestRemoveSourcesRefusesAnotherMount(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "f")
	writeFiles(t, dst, "data", "f")
	e := copied{src: filepath.Join(src, "f"), dst: filepath.Join(dst, "f"), name: "f",
		srcDir: topNode(t, src), srcName: "f", dstDir: topNode(t, dst), dstName: "f",
		source: stateOf(filepath.Join(src, "f")), placed: stateOf(filepath.Join(dst, "f")), mount: mountAt(t, src)}
	fakeMountPoints(t, src)
	c := newCopier()
	c.removeSources([][]copied{{e}})
	if len(c.errs) != 1 || !strings.Contains(c.errs[0].Error(), "another mount") {
		t.Fatalf("errors %q", c.errs)
	}
	if readFile(t, filepath.Join(src, "f")) != "data" {
		t.Fatal("source removed")
	}
}

// Real mounts, in a user and mount namespace of the test's own (unshare -rm), where it may
// mount tmpfs and bind mounts.
func TestRealMountsUnderUnshare(t *testing.T) {
	if os.Getenv("TWIN_IN_MOUNT_NS") == "" {
		if _, err := exec.LookPath("unshare"); err != nil {
			t.Skip("no unshare")
		}
		if err := exec.Command("unshare", "-rm", "true").Run(); err != nil {
			t.Skipf("unshare -rm does not work here: %v", err)
		}
		cmd := exec.Command("unshare", "-rm", os.Args[0], "-test.run=^TestRealMountsUnderUnshare$", "-test.count=1", "-test.v")
		cmd.Env = append(os.Environ(), "TWIN_IN_MOUNT_NS=1")
		if out, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(out), "--- PASS") {
			t.Fatalf("in the namespace: %v\n%s", err, out)
		}
		return
	}

	root := t.TempDir()
	mkdirs(t, root, "tree/m", "tree/b", "other", "R/D", "A", "dst", "dst2")
	writeFiles(t, filepath.Join(root, "tree"), "f", "f")
	writeFiles(t, filepath.Join(root, "other"), "precious", "keep")
	at := func(p string) string { return filepath.Join(root, p) }
	mount := func(source, target, fstype string, flags uintptr) {
		if err := unix.Mount(source, target, fstype, flags, ""); err != nil {
			t.Fatalf("mount %s on %s: %v", source, target, err)
		}
		t.Cleanup(func() { _ = unix.Unmount(target, unix.MNT_DETACH) })
	}
	mount("tmpfs", at("tree/m"), "tmpfs", 0)
	writeFiles(t, at("tree/m"), "precious", "keep")
	mount(at("other"), at("tree/b"), "", unix.MS_BIND)
	mount("tmpfs", at("dst"), "tmpfs", 0)
	mount("tmpfs", at("dst2"), "tmpfs", 0)
	mount(at("R/D"), at("A"), "", unix.MS_BIND)
	intact := func(step string) {
		t.Helper()
		if readFile(t, at("tree/m/keep")) != "precious" || readFile(t, at("other/keep")) != "precious" {
			t.Fatalf("%s: a mount was emptied", step)
		}
	}

	err := transferFiles(context.Background(), cleanBatch(fileNamed(t, root, "tree")), at("dst"), false, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "tree/m is a mount point") || !strings.Contains(err.Error(), "tree/b is a mount point") {
		t.Fatalf("copy: %v", err)
	}
	assertGone(t, at("dst/tree/m"))

	err = transferFiles(context.Background(), cleanBatch(fileNamed(t, root, "tree")), at("dst2"), true, copyOptions{}, noProgress{})
	if err == nil {
		t.Fatal("moved a tree holding mounts")
	}
	intact("move")
	assertGone(t, at("dst2/tree"))
	err = transferFiles(context.Background(), cleanBatch(fileNamed(t, at("tree"), "m")), at("dst2"), true, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "m is a mount point") {
		t.Fatalf("move of a mount point: %v", err)
	}
	intact("move of the mount point")

	msg := deleteFiles(context.Background(), localFS{}, root, []file{fileNamed(t, root, "tree")}, noProgress{})
	if lines := errorLines(msg.err); len(lines) != 1 || !strings.Contains(lines[0], "is a mount point; not deleted") {
		t.Fatalf("delete: %q", lines)
	}
	intact("delete")
	msg = deleteFiles(context.Background(), localFS{}, at("tree"), []file{fileNamed(t, at("tree"), "m")}, noProgress{})
	if msg.err == nil {
		t.Fatal("deleted a mount point")
	}
	intact("delete of the mount point")

	// A bind mount is the directory it shows: a delete of R/D and a move into A/x overlap.
	if !overlap(resolveJobPaths([]string{at("R/D")}), resolveJobPaths([]string{at("A/x")})) {
		t.Fatal("a bind mount is not seen as its directory")
	}
	if overlap(resolveJobPaths([]string{at("R/D")}), resolveJobPaths([]string{at("other/x")})) {
		t.Fatal("unrelated paths overlap")
	}

	// A destination inside the source, through a bind mount the path checks cannot see:
	// the copy refuses the folder it is writing into, rather than copy its copy forever.
	mkdirs(t, root, "loop/item/sub", "mnt")
	writeFiles(t, at("loop/item/sub"), "x", "f")
	mount(at("loop/item/sub"), at("mnt"), "", unix.MS_BIND)
	for _, move := range []bool{false, true} {
		err = transferFiles(context.Background(), cleanBatch(fileNamed(t, at("loop"), "item")), at("mnt"), move, copyOptions{}, noProgress{})
		if err == nil || !strings.Contains(err.Error(), "is a folder this copy is already in") {
			t.Fatalf("move %v into a bind mount of the source: %v", move, err)
		}
		if readFile(t, at("loop/item/sub/f")) != "x" {
			t.Fatalf("move %v: the source changed", move)
		}
		_ = removeTree(at("mnt/item"))
	}
}

// The same file under two names (a hard link here; a bind mount or another case on a
// case-insensitive filesystem alike) is one path for the queue.
func TestOverlapByIdentity(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "a", "b", "dst")
	writeFiles(t, filepath.Join(root, "a"), "x", "f")
	if err := os.Link(filepath.Join(root, "a", "f"), filepath.Join(root, "b", "g")); err != nil {
		t.Fatal(err)
	}
	at := func(p ...string) []jobPath { return resolveJobPaths(p) }
	p := func(s string) string { return filepath.Join(root, s) }
	for _, c := range []struct {
		a, b []jobPath
		want bool
	}{
		{at(p("a/f")), at(p("b/g")), true},            // Two names of one file
		{at(p("dst/new")), at(p("dst/other")), false}, // Two new files in one directory
		{at(p("dst/new")), at(p("dst/NEW")), true},    // Case is ignored for names not there yet
		{at(p("dst")), at(p("dst/new/deeper")), true},
		{at(p("a/f")), at(p("dst/f")), false},
		{at(), at(p("a")), false}, // A job that touches no path overlaps nothing
	} {
		if got := overlap(c.a, c.b); got != c.want {
			t.Errorf("overlap(%+v, %+v) = %v", c.a, c.b, got)
		}
	}
}

// A job is over in the state its work reports, even if a cancel came as it completed.
func TestCancelAsTheWorkReturns(t *testing.T) {
	for _, c := range []struct {
		err  error
		want jobState
	}{
		{nil, jobDone},
		{cancelLine("Copy cancelled: 1 of 1 items not done"), jobCancelled},
		{errors.New("a: permission denied"), jobFailed},
	} {
		jm := newJobManager(1)
		var id atomic.Int64
		j, cmd := jm.add(jobSpec{
			title: "job",
			work: func(context.Context, progress) (result, error) {
				jm.cancel(int(id.Load())) // Lands as the work is done
				return fileOperationMsg{err: c.err}, c.err
			},
			skipped: func(err error) result { return fileOperationMsg{err: err} },
		})
		id.Store(int64(j.id))
		cmd()
		if s := stateOfJob(t, jm, j.id); s != c.want {
			t.Errorf("work returned %v: state %v, want %v", c.err, s, c.want)
		}
	}
}

// A delete cancelled before it removed anything of an item does not say it removed part.
func TestDeleteCancelledBeforeAnyRemoval(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "tree")
	writeFiles(t, filepath.Join(dir, "tree"), "x", "a", "b")
	jm := newJobManager(1)
	var id atomic.Int64
	spec := hook(deleteJob(localFS{}, dir, []file{fileNamed(t, dir, "tree")}), func(p progress) progress {
		return &hooked{progress: p, onName: func(string) { jm.cancel(int(id.Load())) }}
	})
	j, cmd := jm.add(spec)
	id.Store(int64(j.id))
	msg := cmd().(jobDoneMsg).res.(fileDeletedMsg)
	if lines := errorLines(msg.err); len(lines) != 1 || lines[0] != "delete cancelled: 1 of 1 items not deleted" {
		t.Fatalf("errors %q", lines)
	}
	if s := stateOfJob(t, jm, j.id); s != jobCancelled {
		t.Fatalf("state %v", s)
	}
}

// A job whose paths cannot be worked out (a hung mount) holds back the later jobs until
// it is cancelled.
func TestCancelAJobStuckWorkingOutItsPaths(t *testing.T) {
	hung, release := make(chan struct{}), make(chan struct{})
	old := resolveJobPaths
	resolveJobPaths = func(paths []string) []jobPath {
		if len(paths) == 1 && paths[0] == "/hung" {
			close(hung)
			<-release
		}
		return old(paths)
	}
	t.Cleanup(func() { resolveJobPaths = old })

	jm := newJobManager(2)
	b := newBlocker()
	stuck, cmdStuck := jm.add(b.spec("stuck", "/hung"))
	doneStuck := startAsync(cmdStuck)
	<-hung
	later, cmdLater := jm.add(b.spec("later", "/elsewhere"))
	doneLater := startAsync(cmdLater)
	if s := stateOfJob(t, jm, later.id); s != jobQueued {
		t.Fatalf("later job %v behind one not worked out", s)
	}
	jm.cancel(stuck.id)
	expectStarted(t, b, "later")
	close(release)
	if msg := (<-doneStuck).(jobDoneMsg); msg.res.(fileOperationMsg).err == nil {
		t.Fatal("no error from the cancelled job")
	}
	close(b.release)
	<-doneLater
}

// Jobs that touch no path never wait for each other.
func TestPathlessJobsRunTogether(t *testing.T) {
	jm := newJobManager(2)
	b := newBlocker()
	_, c1 := jm.add(b.spec("one"))
	_, c2 := jm.add(b.spec("two"))
	d1, d2 := startAsync(c1), startAsync(c2)
	expectStarted(t, b, "one", "two")
	close(b.release)
	<-d1
	<-d2
}

// A queued job paused is held: it does not start until resumed, and it is in the list as
// held, with the times and error lines the jobs panel shows.
func TestHoldAQueuedJob(t *testing.T) {
	root := t.TempDir()
	jm := newJobManager(1)
	b := newBlocker()
	first, c1 := jm.add(b.spec("first", filepath.Join(root, "a")))
	d1 := startAsync(c1)
	expectStarted(t, b, "first")
	second, c2 := jm.add(b.spec("second", filepath.Join(root, "b")))
	if !jm.pause(second.id) {
		t.Fatal("could not hold a queued job")
	}
	d2 := startAsync(c2)

	jm.cancel(first.id)
	<-d1
	// The place is free, and the held job did not take it.
	for _, in := range jm.list() {
		if in.id == second.id && (in.state != jobPaused || !in.held || !in.startedAt.IsZero()) {
			t.Fatalf("held job %+v", in)
		}
	}
	if running, queued := jm.counts(); running != 0 || queued != 1 {
		t.Fatalf("counts %d running, %d queued", running, queued)
	}
	if !jm.resume(second.id) {
		t.Fatal("resume refused")
	}
	expectStarted(t, b, "second")
	close(b.release)
	<-d2
	in := jm.list()
	if len(in) != 2 || in[0].state != jobCancelled || len(in[0].errors) != 1 || in[1].state != jobDone || in[1].startedAt.IsZero() || in[1].endedAt.IsZero() {
		t.Fatalf("finished %+v", in)
	}
	jm.clearFinished()
	if in := jm.list(); len(in) != 0 {
		t.Fatalf("after clearFinished: %+v", in)
	}
}

func TestQuitQuestion(t *testing.T) {
	for _, c := range []struct {
		running, queued int
		want            string
	}{
		{1, 0, "1 job running: quit and cancel it?"},
		{2, 0, "2 jobs running: quit and cancel them?"},
		{0, 1, "1 job queued: quit and cancel it?"},
		{1, 2, "1 job running, 2 queued: quit and cancel them?"},
		{3, 1, "3 jobs running, 1 queued: quit and cancel them?"},
	} {
		if got := quitQuestion(c.running, c.queued); got != c.want {
			t.Errorf("quitQuestion(%d, %d) = %q, want %q", c.running, c.queued, got, c.want)
		}
	}
}

// The subscription ends with the last job and starts again with the next one.
func TestSubscriptionStopsAndStartsAgain(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a", "b")
	m := newTestModel(t, src, dst)
	for _, name := range []string{"a", "b"} {
		cmd := m.startJob(transferJobTo(localFS{}, cleanBatch(fileNamed(t, src, name)), localFS{}, dst, fileID{}, "", false, copyOptions{}))
		if !m.jobs.listening {
			t.Fatalf("%s: no subscription with a job", name)
		}
		m = drive(t, m, cmd)
		if m.jobs.listening {
			t.Fatalf("%s: the subscription outlives the jobs", name)
		}
		if readFile(t, filepath.Join(dst, name)) != "data" {
			t.Fatalf("%s not copied", name)
		}
	}
}

// A failure deep inside a deleted folder is one line, naming the entry.
func TestNestedDeleteFailureIsOneLine(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can delete anything")
	}
	dir := t.TempDir()
	mkdirs(t, dir, "d/sub")
	writeFiles(t, filepath.Join(dir, "d", "sub"), "x", "x")
	sub := filepath.Join(dir, "d", "sub")
	if err := os.Chmod(sub, 0555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(sub, 0755) })
	m := cursorTo(t, newTestModel(t, dir, dir), "d")
	m = send(t, m, delKey)
	m = send(t, m, key('y'))
	if len(m.errLog) != 1 || m.errLog[0].text != "delete d: d/sub/x: permission denied" {
		t.Fatalf("log %+v", m.errLog)
	}
}
