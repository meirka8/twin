package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// jobResult runs cmd, a job's command as startJob returns it (with the subscription, if
// any), and returns the job's result.
func jobResult(t *testing.T, cmd tea.Cmd) jobDoneMsg {
	t.Helper()
	msgs := []tea.Msg{cmd()}
	if batch, ok := msgs[0].(tea.BatchMsg); ok {
		msgs = nil
		for _, c := range batch {
			if c != nil {
				msgs = append(msgs, c())
			}
		}
	}
	for _, msg := range msgs {
		if done, ok := msg.(jobDoneMsg); ok {
			return done
		}
	}
	t.Fatalf("no job result in %v", msgs)
	return jobDoneMsg{}
}

// hooked is a job's progress with hooks the test sets, each called with the bytes copied
// so far.
type hooked struct {
	progress
	bytes   atomic.Int64
	onBytes func(total int64) // After addBytes
	onWait  func(total int64) // Before wait
	onName  func(name string) // After current
}

func (h *hooked) addBytes(n int64) {
	h.progress.addBytes(n)
	total := h.bytes.Add(n)
	if h.onBytes != nil {
		h.onBytes(total)
	}
}

func (h *hooked) wait(ctx context.Context) error {
	if h.onWait != nil {
		h.onWait(h.bytes.Load())
	}
	return h.progress.wait(ctx)
}

func (h *hooked) current(name string) {
	h.progress.current(name)
	if h.onName != nil {
		h.onName(name)
	}
}

// hook makes spec report to the progress wrap makes of the job's.
func hook(spec jobSpec, wrap func(p progress) progress) jobSpec {
	work := spec.work
	spec.work = func(ctx context.Context, prog progress) (result, error) { return work(ctx, wrap(prog)) }
	return spec
}

// stateOfJob returns the state of job id as list shows it.
func stateOfJob(t *testing.T, jm *jobManager, id int) jobState {
	t.Helper()
	for _, in := range jm.list() {
		if in.id == id {
			return in.state
		}
	}
	t.Fatalf("no job %d", id)
	return 0
}

// tempFiles returns the copy engine's temporary files in dir.
func tempFiles(t *testing.T, dir string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(dir, ".twin-copy-*"))
	if err != nil {
		t.Fatal(err)
	}
	return matches
}

// startAsync runs cmd on a goroutine, as Bubble Tea does, and returns its message.
func startAsync(cmd tea.Cmd) <-chan tea.Msg {
	out := make(chan tea.Msg, 1)
	go func() { out <- cmd() }()
	return out
}

// pausedCopy starts a copy of a file of a few chunks from src to dst in jm that pauses
// itself after its first chunk, and returns it once it waits paused, with its message
// to come.
func pausedCopy(t *testing.T, jm *jobManager, src, dst string) (*job, <-chan tea.Msg, string) {
	t.Helper()
	data := strings.Repeat("x", 3*copyChunk+5)
	writeFiles(t, src, data, "big")
	var id atomic.Int64
	var once sync.Once
	paused := make(chan int64, 1)
	spec := hook(transferJob(localFS{}, cleanBatch(fileNamed(t, src, "big")), localFS{}, dst, false), func(p progress) progress {
		return &hooked{progress: p,
			onBytes: func(int64) { once.Do(func() { jm.pause(int(id.Load())) }) },
			onWait: func(total int64) {
				for _, in := range jm.list() {
					if in.id == int(id.Load()) && in.state == jobPaused {
						select {
						case paused <- total:
						default:
						}
					}
				}
			},
		}
	})
	j, cmd := jm.add(spec)
	id.Store(int64(j.id))
	result := startAsync(cmd)
	if got := <-paused; got != copyChunk {
		t.Fatalf("paused after %d bytes, want one chunk of %d", got, copyChunk)
	}
	return j, result, data
}

func TestPauseStopsAtAChunkAndResumeGoesOn(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	jm := newJobManager(2)
	j, result, data := pausedCopy(t, jm, src, dst)

	select {
	case msg := <-result:
		t.Fatalf("the job ended while paused: %v", msg)
	default:
	}
	if len(tempFiles(t, dst)) != 1 {
		t.Fatalf("temporary files while paused: %v", tempFiles(t, dst))
	}
	assertGone(t, filepath.Join(dst, "big"))
	if in := jm.list()[0]; in.state != jobPaused || in.bytes != copyChunk || in.totalBytes != int64(len(data)) || in.current != "big" {
		t.Fatalf("snapshot while paused: %+v", in)
	}
	if jm.pause(j.id) {
		t.Error("paused a job that is paused")
	}

	if !jm.resume(j.id) {
		t.Fatal("resume refused")
	}
	msg := (<-result).(jobDoneMsg)
	if err := msg.res.(fileOperationMsg).err; err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(dst, "big")) != data {
		t.Fatal("copy differs")
	}
	if s := stateOfJob(t, jm, j.id); s != jobDone {
		t.Fatalf("state %v", s)
	}
	if jm.resume(j.id) || jm.cancel(j.id) {
		t.Error("resumed or cancelled a job that is over")
	}
}

// Cancelling a paused copy wakes it: the temporary file goes, nothing is left at the
// destination, and the source is kept.
func TestCancelAPausedCopy(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	jm := newJobManager(2)
	j, result, data := pausedCopy(t, jm, src, dst)
	if !jm.cancel(j.id) {
		t.Fatal("cancel refused")
	}
	msg := (<-result).(jobDoneMsg)
	if err := msg.res.(fileOperationMsg).err; err == nil || !strings.Contains(err.Error(), "Copy cancelled") {
		t.Fatalf("error %v", err)
	}
	if tmp := tempFiles(t, dst); len(tmp) != 0 {
		t.Fatalf("temporary files left: %v", tmp)
	}
	assertGone(t, filepath.Join(dst, "big"))
	if readFile(t, filepath.Join(src, "big")) != data {
		t.Fatal("source changed")
	}
	if s := stateOfJob(t, jm, j.id); s != jobCancelled {
		t.Fatalf("state %v", s)
	}
}

// Cancelled in the middle of a file, a copy over an existing file leaves the old one.
func TestCancelMidCopyLeavesTheDestinationUntouched(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, strings.Repeat("n", 3*copyChunk), "f")
	writeFiles(t, dst, "old", "f")
	jm := newJobManager(1)
	var id atomic.Int64
	items := []transferItem{{file: fileNamed(t, src, "f"), replace: true, dstID: localID(filepath.Join(dst, "f"), false)}}
	spec := hook(transferJob(localFS{}, items, localFS{}, dst, false), func(p progress) progress {
		return &hooked{progress: p, onBytes: func(total int64) {
			if total >= copyChunk {
				jm.cancel(int(id.Load()))
			}
		}}
	})
	j, cmd := jm.add(spec)
	id.Store(int64(j.id))
	msg := cmd().(jobDoneMsg)
	if err := msg.res.(fileOperationMsg).err; err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("error %v", err)
	}
	if got := readFile(t, filepath.Join(dst, "f")); got != "old" {
		t.Fatalf("destination %q", got[:min(len(got), 10)])
	}
	if tmp := tempFiles(t, dst); len(tmp) != 0 {
		t.Fatalf("temporary files left: %v", tmp)
	}
	if in := jm.list()[0]; in.state != jobCancelled || len(in.errors) != 1 {
		t.Fatalf("snapshot %+v", in)
	}
}

// blocker is a job that does nothing but wait to be let go (or cancelled).
type blocker struct {
	started chan string   // Gets its name once it runs
	release chan struct{} // Closed to let it end
}

func newBlocker() blocker {
	return blocker{started: make(chan string, 16), release: make(chan struct{})}
}

// spec is a job named name that touches paths.
func (b blocker) spec(name string, paths ...string) jobSpec {
	return jobSpec{
		kind: jobCopy, title: name, paths: paths,
		work: func(ctx context.Context, _ progress) (result, error) {
			b.started <- name
			select {
			case <-b.release:
			case <-ctx.Done():
			}
			return fileOperationMsg{}, ctx.Err()
		},
		skipped: func(err error) result { return fileOperationMsg{err: err} },
	}
}

// expectStarted takes the names of the next n jobs that started, in any order.
func expectStarted(t *testing.T, b blocker, want ...string) {
	t.Helper()
	got := map[string]bool{}
	for range want {
		got[<-b.started] = true
	}
	for _, w := range want {
		if !got[w] {
			t.Fatalf("started %v, want %v", got, want)
		}
	}
}

func TestQueueRunsAtMostConcurrencyJobs(t *testing.T) {
	root := t.TempDir()
	jm := newJobManager(2)
	b := newBlocker()
	var results []<-chan tea.Msg
	var ids []int
	for _, name := range []string{"a", "b", "c", "d"} {
		j, cmd := jm.add(b.spec(name, filepath.Join(root, name)))
		ids = append(ids, j.id)
		results = append(results, startAsync(cmd))
	}
	expectStarted(t, b, "a", "b") // In the order they were added
	if s := stateOfJob(t, jm, ids[2]); s != jobQueued {
		t.Fatalf("third job %v with two running", s)
	}
	if jm.activeCount() != 4 {
		t.Fatalf("active %d", jm.activeCount())
	}

	jm.setLimit(3)
	expectStarted(t, b, "c")
	jm.cancel(ids[0])
	expectStarted(t, b, "d")
	close(b.release)
	for _, r := range results {
		<-r
	}
	if jm.activeCount() != 0 {
		t.Fatalf("active %d after all ended", jm.activeCount())
	}
}

func TestCancelAQueuedJob(t *testing.T) {
	root := t.TempDir()
	jm := newJobManager(1)
	b := newBlocker()
	_, first := jm.add(b.spec("first", filepath.Join(root, "a")))
	firstDone := startAsync(first)
	expectStarted(t, b, "first")

	var ran atomic.Bool
	spec := b.spec("second", filepath.Join(root, "b"))
	spec.work = func(context.Context, progress) (result, error) { ran.Store(true); return fileOperationMsg{}, nil }
	j, cmd := jm.add(spec)
	if !jm.cancel(j.id) {
		t.Fatal("cancel refused")
	}
	if s := stateOfJob(t, jm, j.id); s != jobCancelled {
		t.Fatalf("state %v", s)
	}
	msg := cmd().(jobDoneMsg) // Returns at once: the job is over
	if err := msg.res.(fileOperationMsg).err; err == nil || !strings.Contains(err.Error(), "cancelled before it started") {
		t.Fatalf("error %v", err)
	}
	if ran.Load() {
		t.Fatal("a job cancelled while queued ran")
	}
	close(b.release)
	<-firstDone
}

// A job that touches a path of an earlier one waits for it, even with a place free, also
// when it names the path through a symlink; one that does not starts.
func TestOverlappingJobsWait(t *testing.T) {
	root := t.TempDir()
	mkdirs(t, root, "src", "dst")
	if err := os.Symlink(filepath.Join(root, "dst"), filepath.Join(root, "link")); err != nil {
		t.Fatal(err)
	}
	jm := newJobManager(4)
	b := newBlocker()
	copyA, cmdA := jm.add(b.spec("copy", filepath.Join(root, "src", "a"), filepath.Join(root, "dst", "a")))
	doneA := startAsync(cmdA)
	expectStarted(t, b, "copy")

	del, cmdDel := jm.add(b.spec("delete", filepath.Join(root, "link", "a"))) // dst/a through the link
	doneDel := startAsync(cmdDel)
	inside, cmdInside := jm.add(b.spec("inside", filepath.Join(root, "src", "a", "x"))) // Inside src/a
	doneInside := startAsync(cmdInside)
	_, cmdOther := jm.add(b.spec("other", filepath.Join(root, "src", "b")))
	doneOther := startAsync(cmdOther)
	expectStarted(t, b, "other") // Started past the two that wait: places are free
	for _, id := range []int{del.id, inside.id} {
		if s := stateOfJob(t, jm, id); s != jobQueued {
			t.Fatalf("job %d %v while an overlapping one runs", id, s)
		}
	}

	jm.cancel(copyA.id)
	<-doneA
	expectStarted(t, b, "delete", "inside")
	close(b.release)
	for _, d := range []<-chan tea.Msg{doneDel, doneInside, doneOther} {
		<-d
	}
}

func TestOverlap(t *testing.T) {
	for _, c := range []struct {
		a, b string
		want bool
	}{
		{"/x/a", "/x/a", true},
		{"/x/a", "/x/a/b", true},
		{"/x/a/b", "/x", true},
		{"/x/a", "/x/ab", false},
		{"/x/a", "/y/a", false},
		{"/", "/x", true},
	} {
		if got := overlap([]jobPath{{path: c.a}}, []jobPath{{path: c.b}}); got != c.want {
			t.Errorf("overlap(%s, %s) = %v", c.a, c.b, got)
		}
	}
}

// fakeClock is a clock the test sets; after records how long was asked for and returns a
// channel that has fired already, or never fires for the heartbeat while noHeartbeat.
type fakeClock struct {
	mu          sync.Mutex
	t           time.Time
	waited      []time.Duration
	noHeartbeat bool
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (c *fakeClock) after(d time.Duration) <-chan time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.waited = append(c.waited, d)
	ch := make(chan time.Time, 1)
	if !c.noHeartbeat || d != jobHeartbeat {
		ch <- c.t
	}
	return ch
}

// Many changes make one tick, and two ticks are at least jobTickInterval apart.
func TestProgressTicksAreCoalesced(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0), noHeartbeat: true}
	jm := newJobManager(2)
	jm.clock = clk
	for range 1000 {
		jm.notify()
	}
	if len(jm.changed) != 1 {
		t.Fatalf("%d signals pending", len(jm.changed))
	}
	if _, ok := jm.listenCmd()().(jobsTickMsg); !ok {
		t.Fatal("no tick")
	}
	if len(jm.changed) != 0 || len(clk.waited) != 1 { // Only the heartbeat's timer: no wait
		t.Fatalf("pending %d, waited %v", len(jm.changed), clk.waited)
	}

	clk.advance(30 * time.Millisecond)
	jm.notify()
	jm.listenCmd()()
	if got := clk.waited[len(clk.waited)-1]; got != jobTickInterval-30*time.Millisecond {
		t.Fatalf("waited %v before the second tick, want %v", got, jobTickInterval-30*time.Millisecond)
	}
	// With no change, the heartbeat ends the wait.
	clk.advance(time.Hour)
	clk.noHeartbeat = false
	if _, ok := jm.listenCmd()().(jobsTickMsg); !ok || clk.waited[len(clk.waited)-1] != jobHeartbeat {
		t.Fatalf("heartbeat: waited %v", clk.waited)
	}
	// After stop the subscription ends at once, with nothing.
	jm.stop(time.Second)
	jm.clock = realClock{}
	if msg := jm.listenCmd()(); msg != nil {
		t.Fatalf("after stop: %v", msg)
	}
}

func TestThroughputAndETA(t *testing.T) {
	clk := &fakeClock{t: time.Unix(1000, 0)}
	jm := newJobManager(2)
	jm.clock = clk
	b := newBlocker()
	j, cmd := jm.add(b.spec("job", "/x"))
	done := startAsync(cmd)
	expectStarted(t, b, "job")
	const total = 1 << 30
	j.start(total, 10)
	etaAt := func(done int64, rate float64) time.Duration {
		return time.Duration(float64(total-done) / rate * float64(time.Second)).Round(time.Second)
	}

	sampleAt := func(bytes int64) jobInfo {
		j.bytes.Store(bytes)
		jm.sample()
		clk.advance(time.Second)
		return jm.list()[0]
	}
	if in := sampleAt(0); in.throughput != 0 || in.etaKnown {
		t.Fatalf("one sample: %+v", in)
	}
	in := sampleAt(10 << 20)
	if in.throughput != 10<<20 || !in.etaKnown || in.eta != etaAt(10<<20, 10<<20) || in.percent() != 0 {
		t.Fatalf("10 MiB in a second: %+v", in)
	}
	for i := 2; i <= 7; i++ { // 20 MiB a second from now on
		in = sampleAt(10<<20 + int64(i-1)*20<<20)
	}
	if in.throughput != 20<<20 { // The window holds only the last 5 s
		t.Fatalf("throughput %v, want %v", in.throughput, 20<<20)
	}
	// Stalled (paused, say): the throughput falls, and the time left grows.
	stall := in.bytes
	for range 3 {
		in = sampleAt(stall)
	}
	if in.throughput != 8<<20 || in.eta != etaAt(stall, 8<<20) {
		t.Fatalf("stalled: %+v", in)
	}
	close(b.release)
	<-done
	if in := jm.list()[0]; in.throughput != 0 || in.etaKnown {
		t.Fatalf("over: %+v", in)
	}

	var w rateWindow
	w.add(time.Unix(0, 0), 100)
	w.add(time.Unix(1, 0), 50) // A rolled-back copy
	if w.rate() != 0 {
		t.Fatalf("negative rate %v", w.rate())
	}
}

func TestJobsStatus(t *testing.T) {
	running := jobInfo{kind: jobCopy, state: jobRunning, dest: "/mnt/usb", totalFiles: 3, bytes: 58, totalBytes: 100, throughput: 42 << 20, eta: 3 * time.Second, etaKnown: true}
	for _, c := range []struct {
		infos []jobInfo
		want  string
	}{
		{nil, ""},
		{[]jobInfo{{state: jobDone}}, ""},
		{[]jobInfo{running}, "copy 0/3 → usb 58% 42M/s 3s left"},
		{[]jobInfo{{kind: jobDelete, state: jobQueued, totalFiles: 0}, running}, "copy 0/3 → usb 58% 42M/s 3s left +1"},
		{[]jobInfo{{kind: jobMove, state: jobPaused, dest: "/d", totalFiles: 1, files: 0, totalBytes: 10, bytes: 5}}, "move 0/1 → d paused 50%"},
		{[]jobInfo{{kind: jobDelete, state: jobRunning, totalFiles: 4, files: 1}}, "delete 1/4 25%"},
	} {
		if got := jobsStatus(c.infos); got != c.want {
			t.Errorf("jobsStatus(%+v) = %q, want %q", c.infos, got, c.want)
		}
	}
}

func TestQuitAsksWhileJobsRun(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	b := newBlocker()
	j, cmd := m.jobs.add(b.spec("job", filepath.Join(dir, "x")))

	m = send(t, m, alt('q'))
	c, ok := top(m).(confirmModal)
	if !ok || m.quitting {
		t.Fatalf("quit with a job queued: %T, quitting %v", top(m), m.quitting)
	}
	if got := strings.TrimSpace(ansi.Strip(c.statusView(&m))); got != "1 job queued: quit and cancel it? (y/n)" {
		t.Fatalf("question %q", got)
	}
	m = send(t, m, key('n'))
	if top(m) != nil || m.quitting {
		t.Fatalf("n: %T, quitting %v", top(m), m.quitting)
	}
	m.jobs.add(b.spec("other", filepath.Join(dir, "y")))
	m = send(t, m, press(tea.KeyF10))
	if got := strings.TrimSpace(ansi.Strip(top(m).statusView(&m))); !strings.HasPrefix(got, "2 jobs queued") {
		t.Fatalf("question %q", got)
	}
	m = send(t, m, key('y'))
	if !m.quitting {
		t.Fatal("y did not quit")
	}
	// What main does next: the jobs are cancelled, and the queued one never runs.
	if !m.jobs.stop(time.Minute) {
		t.Fatal("stop timed out")
	}
	if s := stateOfJob(t, m.jobs, j.id); s != jobCancelled {
		t.Fatalf("state %v", s)
	}
	if msg := cmd().(jobDoneMsg); msg.res.(fileOperationMsg).err == nil {
		t.Fatal("no error from a cancelled job")
	}
	select {
	case name := <-b.started:
		t.Fatalf("%s ran after quitting", name)
	default:
	}

	// Without jobs, quit does not ask.
	m = newTestModel(t, dir, dir)
	if m = send(t, m, alt('q')); !m.quitting {
		t.Fatal("quit asked with no job")
	}
}

// A job added after quitting never runs.
func TestJobAfterStopDoesNothing(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "data", "a")
	jm := newJobManager(2)
	jm.stop(time.Minute)
	_, cmd := jm.add(transferJob(localFS{}, cleanBatch(fileNamed(t, src, "a")), localFS{}, dst, false))
	msg := cmd().(jobDoneMsg)
	if err := msg.res.(fileOperationMsg).err; err == nil || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("error %v", err)
	}
	assertGone(t, filepath.Join(dst, "a"))
}

// A job that does not end within the time given makes stop report it.
func TestStopReportsAJobThatDoesNotEnd(t *testing.T) {
	jm := newJobManager(1)
	started, release := make(chan struct{}), make(chan struct{})
	_, cmd := jm.add(jobSpec{
		title: "stuck", paths: []string{"/stuck"},
		work: func(context.Context, progress) (result, error) {
			close(started)
			<-release // Deaf to the cancel, as on a hung device
			return fileOperationMsg{}, nil
		},
		skipped: func(err error) result { return fileOperationMsg{err: err} },
	})
	done := startAsync(cmd)
	<-started
	if jm.stop(0) {
		t.Fatal("stop reported a job that has not ended as ended")
	}
	close(release)
	<-done
	if !jm.stop(time.Minute) {
		t.Fatal("stop after the job ended")
	}
}

// SIGHUP (closing the terminal) ends Twin without asking: the running copy is cancelled
// and cleans up before runTwin returns.
func TestSIGHUPCancelsJobsWithoutAsking(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	m := newTestModel(t, src, dst)
	j, result, _ := pausedCopy(t, m.jobs, src, dst)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP)
	defer stop()
	var stderr bytes.Buffer
	ended := make(chan error, 1)
	go func() {
		_, err := runTwin(ctx, m, &stderr, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}), tea.WithWindowSize(80, 24))
		ended <- err
	}()
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	if err := <-ended; !errors.Is(err, tea.ErrProgramKilled) {
		t.Fatalf("program ended with %v", err)
	}
	// runTwin returned, so the job is over already.
	if s := stateOfJob(t, m.jobs, j.id); s != jobCancelled {
		t.Fatalf("state %v", s)
	}
	if tmp := tempFiles(t, dst); len(tmp) != 0 {
		t.Fatalf("temporary files left: %v", tmp)
	}
	assertGone(t, filepath.Join(dst, "big"))
	if stderr.Len() != 0 {
		t.Fatalf("stderr: %s", stderr.String())
	}
	<-result
}

func TestDeleteIsACancellableJob(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "tree/sub")
	var names []string
	for i := range 40 {
		names = append(names, "f"+string(rune('a'+i%26))+string(rune('a'+i/26)))
	}
	writeFiles(t, filepath.Join(dir, "tree"), "x", names...)
	writeFiles(t, filepath.Join(dir, "tree", "sub"), "x", names...)
	writeFiles(t, dir, "x", "z")
	jm := newJobManager(1)
	var id atomic.Int64
	var seen atomic.Int64
	files := []file{fileNamed(t, dir, "tree"), fileNamed(t, dir, "z")}
	spec := hook(deleteJob(localFS{}, dir, files), func(p progress) progress {
		return &hooked{progress: p, onName: func(string) {
			if seen.Add(1) == 10 {
				jm.cancel(int(id.Load()))
			}
		}}
	})
	j, cmd := jm.add(spec)
	id.Store(int64(j.id))
	msg := cmd().(jobDoneMsg).res.(fileDeletedMsg)
	if msg.err == nil || !strings.Contains(msg.err.Error(), "delete cancelled") {
		t.Fatalf("error %v", msg.err)
	}
	if len(msg.deleted) != 0 {
		t.Fatalf("reported deleted: %v", msg.deleted)
	}
	if _, err := os.Lstat(filepath.Join(dir, "z")); err != nil {
		t.Fatalf("z, after the cancel: %v", err)
	}
	left, err := os.ReadDir(filepath.Join(dir, "tree"))
	if err != nil || len(left) == 0 {
		t.Fatalf("tree after the cancel: %d entries, %v", len(left), err)
	}
	if s := stateOfJob(t, jm, j.id); s != jobCancelled {
		t.Fatalf("state %v", s)
	}
}

// A delete removes symlinks, never what they point to, inside a directory or on top.
func TestDeleteJobLeavesWhatLinksPointTo(t *testing.T) {
	dir, outside := t.TempDir(), t.TempDir()
	writeFiles(t, outside, "precious", "keep")
	mkdirs(t, dir, "d")
	for _, link := range []string{"d/link", "top"} {
		if err := os.Symlink(outside, filepath.Join(dir, link)); err != nil {
			t.Fatal(err)
		}
	}
	jm := newJobManager(1)
	_, cmd := jm.add(deleteJob(localFS{}, dir, []file{fileNamed(t, dir, "d"), fileNamed(t, dir, "top")}))
	msg := cmd().(jobDoneMsg).res.(fileDeletedMsg)
	if msg.err != nil || len(msg.deleted) != 2 {
		t.Fatalf("deleted %v, %v", msg.deleted, msg.err)
	}
	assertGone(t, filepath.Join(dir, "d"))
	assertGone(t, filepath.Join(dir, "top"))
	if readFile(t, filepath.Join(outside, "keep")) != "precious" {
		t.Fatal("the link's target changed")
	}
}

// Each file a copy could not read is a line of the log.
func TestCopyJobErrorsAreLoggedOneEach(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads anything")
	}
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, "x", "a", "b", "c")
	for _, n := range []string{"a", "b"} {
		if err := os.Chmod(filepath.Join(src, n), 0); err != nil {
			t.Fatal(err)
		}
	}
	m := newTestModel(t, src, dst)
	for _, n := range []string{"a", "b", "c"} {
		m = send(t, cursorTo(t, m, n), press(tea.KeyInsert))
	}
	m = send(t, m, alt('c'))
	if len(m.errLog) != 2 || !strings.HasPrefix(m.errLog[0].text, "a: ") || !strings.HasPrefix(m.errLog[1].text, "b: ") {
		t.Fatalf("log %+v", m.errLog)
	}
	if readFile(t, filepath.Join(dst, "c")) != "x" {
		t.Fatal("c not copied")
	}
	if got := names(m.rightPane.files); got != ".. c" {
		t.Fatalf("destination pane not reloaded: %q", got)
	}
	if len(m.leftPane.selected) != 0 {
		t.Fatal("selection kept")
	}
	if in := m.jobs.list(); len(in) != 1 || in[0].state != jobFailed || len(in[0].errors) != 2 || in[0].startedAt.IsZero() || in[0].endedAt.IsZero() {
		t.Fatalf("jobs %+v", in)
	}
}

// drive runs cmd as Bubble Tea would: every command on its own goroutine, every message
// through Update, until no command is left; and waits for the goroutines to end.
func drive(t *testing.T, m model, cmd tea.Cmd) model {
	t.Helper()
	msgs := make(chan tea.Msg)
	var wg sync.WaitGroup
	pending := 0
	start := func(c tea.Cmd) {
		if c == nil {
			return
		}
		pending++
		wg.Add(1)
		go func() {
			defer wg.Done()
			msgs <- c()
		}()
	}
	start(cmd)
	for pending > 0 {
		msg := <-msgs
		pending--
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, c := range batch {
				start(c)
			}
			continue
		}
		if msg == nil {
			continue
		}
		next, c := m.Update(msg)
		m = next.(model)
		start(c)
	}
	wg.Wait()
	return m
}

// Once every job is over, nothing of the jobs is left running: the jobs' commands and the
// subscription have all returned.
func TestNoGoroutineOutlivesTheJobs(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	writeFiles(t, src, strings.Repeat("y", 2*copyChunk), "a", "b", "c")
	m := newTestModel(t, src, dst)
	m.jobs.setLimit(1)
	before := runtime.NumGoroutine()
	var cmds []tea.Cmd
	for _, n := range []string{"a", "b", "c"} {
		cmds = append(cmds, m.startJob(transferJob(localFS{}, cleanBatch(fileNamed(t, src, n)), localFS{}, dst, false)))
	}
	cmds = append(cmds, m.startJob(deleteJob(localFS{}, dst, []file{{Name: "none", Path: filepath.Join(dst, "none")}})))
	m = drive(t, m, tea.Batch(cmds...))
	if m.jobs.activeCount() != 0 || m.jobs.listening {
		t.Fatalf("active %d, listening %v", m.jobs.activeCount(), m.jobs.listening)
	}
	for _, n := range []string{"a", "b", "c"} {
		if len(readFile(t, filepath.Join(dst, n))) != 2*copyChunk {
			t.Fatalf("%s not copied", n)
		}
	}
	for i := 0; i < 10000 && runtime.NumGoroutine() > before; i++ {
		runtime.Gosched() // A goroutine that called wg.Done may not have exited yet
	}
	if now := runtime.NumGoroutine(); now > before {
		t.Fatalf("%d goroutines, %d before the jobs", now, before)
	}
}

func TestJobsConcurrencyConfig(t *testing.T) {
	for _, c := range []struct {
		text string
		want int
		bad  bool
	}{
		{"", defaultJobConcurrency, false},
		{"[jobs]\nconcurrency = 3", 3, false},
		{"[jobs]\nconcurrency = 0", 0, true},
		{"[jobs]\nconcurrency = 17", 0, true},
		{"[jobs]\nconcurrency = \"2\"", 0, true},
		{"[jobs]\nparallel = 2", 0, true},
	} {
		cfg, _, err := loadConfig(writeConfig(t, c.text))
		if (err != nil) != c.bad {
			t.Errorf("%q: error %v", c.text, err)
			continue
		}
		if !c.bad && cfg.Jobs.concurrency() != c.want {
			t.Errorf("%q: concurrency %d", c.text, cfg.Jobs.concurrency())
		}
	}
	m := newModel(t.TempDir(), t.TempDir())
	cfg, actions, err := loadConfig(writeConfig(t, "[jobs]\nconcurrency = 5"))
	if err != nil {
		t.Fatal(err)
	}
	m.setConfig(cfg, actions)
	if m.jobs.limit != 5 {
		t.Fatalf("limit %d", m.jobs.limit)
	}
}
