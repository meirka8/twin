package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	tea "charm.land/bubbletea/v2"
)

// The job manager: copies, moves, deletes and trashes run as jobs in the background, a few
// at a time, each with its progress, and each can be paused, resumed and cancelled.
//
// How a job runs. Update adds it (m.startJob) and gets back the command that runs it. That
// command is the job: it works out the real paths the job touches, waits in the queue for
// its turn, does the work and reports a jobDoneMsg, whose apply reports the job's errors
// (one log line per file) and reloads the panes. Nothing else runs a job, so no goroutine
// outlives one, and none touches the model.
//
// The queue. At most limit jobs run at once ([jobs] concurrency; a paused job keeps its
// place). Jobs start in the order they were added, except that one may start before an
// earlier job that waits only if the two touch no common path. Two jobs overlap when a
// path one of them reads, writes or removes (its sources, for a copy or move their places
// at the destination, and for a trash the trash directories it may write into) is the
// same as, or inside, or holds, a path of the other. Paths are compared by name, with
// their directories' symlinks resolved, and by the identity (device and inode) of what is
// there and of the directories above it, so that a bind mount, a hard link or another
// case on a case-insensitive filesystem is the same path (see jobpaths.go). So a delete of
// a folder never starts while a copy out of it or into it runs, and a second copy to the
// same file waits for the first: the order the user gave is the order on disk. A delete
// of the trash waits for a trash into it; trash jobs into the same trash (all those of the
// home filesystem, into ~/.local/share/Trash) run one after another, and wait behind any
// job that touches that trash. A job that touches no path overlaps nothing. A queued job
// can be held (paused before it starts): it does not start until resumed, and still holds
// back the later jobs it overlaps. Working out a job's paths reads the disk, on the job's
// goroutine; until it is done, the job holds back every later job, and on a hung mount
// that lasts until the job is cancelled (see run).
//
// Progress. The job's progress (see copy.go's progress) is counted with atomics by the
// goroutine that does the work. The model hears about it through one subscription for
// all jobs (listenCmd): a command that waits for a change and returns a jobsTickMsg at
// most every jobTickInterval, and at least every jobHeartbeat while a job is not done,
// so that throughput falls while one is stalled or paused. Each tick takes a sample for
// the throughput, which is measured over the last jobRateWindow.
//
// Pause blocks the job in progress.wait, which the copy engine calls before each chunk
// of a file (so within copyChunk) and before each item, and a delete before each entry;
// cancel cancels the job's context, which stops it at the same points (see the top of
// copy.go for what a cancelled copy or move leaves, and deleteFiles for a delete). A job
// cancelled while queued never touches a file.
//
// Quitting. stop cancels every job, and every job added later, and waits a bounded time
// for those that had started to end. Twin asks before quitting while jobs are not done;
// a SIGHUP or SIGTERM cancels them without asking (see main).

// jobKind is what a job does.
type jobKind int

const (
	jobCopy jobKind = iota
	jobMove
	jobDelete
	jobTrash
	jobRestore // Out of the trash
	jobCount   // Counts what an operation would act on, before it asks: Empty Trash
	jobChmod   // Permissions (attrs.go)
	jobChown   // Owner (attrs.go)
	jobLink    // Symlinks or hard links (links.go)
	jobScan    // Compares two trees, for Synchronize Directories
	jobSync    // Runs a plan of Synchronize Directories: copies both ways, trashes
	jobPack    // Makes a new archive (pack.go)
	jobIndex   // Reads an archive's index, to enter it (archive_source.go)
	jobRename  // Renames in place, in one folder (rename.go, multirename.go)
	jobPlugin  // Runs a [[plugin]] of the config (plugin.go)
)

func (k jobKind) String() string {
	switch k {
	case jobCopy:
		return "copy"
	case jobMove:
		return "move"
	case jobTrash:
		return "trash"
	case jobRestore:
		return "restore"
	case jobCount:
		return "count"
	case jobChmod:
		return "chmod"
	case jobChown:
		return "chown"
	case jobLink:
		return "link"
	case jobScan:
		return "scan"
	case jobSync:
		return "sync"
	case jobPack:
		return "pack"
	case jobIndex:
		return "read"
	case jobRename:
		return "rename"
	case jobPlugin:
		return "plugin"
	default:
		return "delete"
	}
}

// jobState is where a job is in its life. queued, running and paused are active; the
// others are final.
type jobState int

const (
	jobQueued jobState = iota
	jobRunning
	jobPaused
	jobDone      // Ended without an error
	jobFailed    // Ended, and some files were not done: see its errors
	jobCancelled // Cancelled, while queued or while running
)

func (s jobState) String() string {
	return [...]string{"queued", "running", "paused", "done", "failed", "cancelled"}[s]
}

// active reports whether a job in state s is not over yet.
func (s jobState) active() bool { return s <= jobPaused }

const (
	// defaultJobConcurrency is how many jobs run at once unless [jobs] concurrency says.
	defaultJobConcurrency = 2
	// maxJobConcurrency is the most [jobs] concurrency may ask for.
	maxJobConcurrency = 16
	// maxFinishedJobs is how many finished jobs list keeps, the latest.
	maxFinishedJobs = 50
	// jobRateWindow is how far back throughput is measured.
	jobRateWindow = 5 * time.Second
)

var (
	// jobTickInterval is the shortest time between two progress updates of the model: at
	// most 10 a second, whatever the number of jobs.
	jobTickInterval = 100 * time.Millisecond
	// jobHeartbeat is the longest time between two updates while a job is not over.
	jobHeartbeat = time.Second
)

// clock is the time as the job manager sees it; tests give it a fake one.
type clock interface {
	now() time.Time
	after(d time.Duration) <-chan time.Time
}

type realClock struct{}

func (realClock) now() time.Time                         { return time.Now() }
func (realClock) after(d time.Duration) <-chan time.Time { return time.After(d) }

// jobSpec is a job to add: what it is and the work it does.
type jobSpec struct {
	kind  jobKind
	title string // "Copy 3 items to /mnt/usb"
	dest  string // The destination directory of a copy or move, or the directory of a delete
	// from is the other folder of a job between two (a sync, its scan), shown before dest.
	from string
	// paths are every path the job reads, writes or removes, for the overlap rule.
	paths []string
	// keys are the opaque keys of the files it reads of a source that is not local (see
	// jobKeyer, sourceJobPaths), which the overlap rule compares with other keys only.
	keys []string
	// sources are the sources that are not local the job reads (an SFTP connection): kept
	// open while the job is queued or running (see holds, syncConns).
	sources []Source
	// morePaths, if set, adds to paths those that take reading the disk to know (the trash
	// directory a trash writes into). It runs on the job's goroutine, as paths are resolved.
	morePaths func() []string
	// work does the job, reporting to prog and stopping soon after ctx is cancelled. It
	// returns the result to apply when the job is over and the error that result reports,
	// one line per file not done.
	work func(ctx context.Context, prog progress) (result, error)
	// skipped is the result of a job cancelled before it started, with err saying so.
	skipped func(err error) result
	// undoWait: the job's result pushes an undo entry (a move, a trash), or the job undoes
	// one. Undo waits until its result is in (see undo.go).
	undoWait bool
}

// job is a job in the manager. The fields under jobManager.mu are marked; the counters are
// atomics, written by the job's goroutine and read by list.
type job struct {
	jobSpec
	id     int
	ctx    context.Context
	cancel context.CancelFunc

	// Under jobManager.mu.
	state     jobState
	resolved  []jobPath     // paths as the overlap rule compares them; see isResolved
	isResolv  bool          // resolved is set: until then the job holds back later ones
	scheduled bool          // It got a place: ready is closed
	ready     chan struct{} // Closed when the job may start
	started   bool          // It got past the queue, and does its work; stop waits for it
	done      chan struct{} // Closed once a started job's work has ended
	gate      chan struct{} // Non-nil while a scheduled job is paused; closed to resume
	rate      rateWindow    // Samples for the throughput
	errLines  []string      // The lines of the error it ended with, one per file not done
	startedAt time.Time     // When its work began; zero until then
	endedAt   time.Time     // When it was over; zero until then

	totalBytes, totalFiles atomic.Int64
	bytes, files           atomic.Int64
	nameMu                 sync.Mutex
	name                   string // The entry being worked on

	m *jobManager
}

// jobManager runs the jobs: see the top of this file. Its methods are safe from any
// goroutine. The model holds a pointer to it, so every copy of the model shares it; it is
// never nil (newModel makes one), and no method accepts a nil one.
type jobManager struct {
	mu       sync.Mutex
	limit    int
	nextID   int
	queue    []*job // Active jobs, in the order they were added
	finished []*job // The latest jobs that are over, oldest first
	stopped  bool   // Twin is quitting: no job starts any more

	clock clock
	// changed wakes the subscription; it holds one signal, so changes coalesce.
	changed   chan struct{}
	quit      chan struct{} // Closed by stop: the subscription returns
	listening bool          // A listenCmd is out; only Update sets it
	lastTick  time.Time     // When the subscription last returned
}

func newJobManager(limit int) *jobManager {
	return &jobManager{
		limit:   max(limit, 1),
		clock:   realClock{},
		changed: make(chan struct{}, 1),
		quit:    make(chan struct{}),
	}
}

// notify wakes the subscription, without ever blocking.
func (jm *jobManager) notify() {
	select {
	case jm.changed <- struct{}{}:
	default:
	}
}

// setLimit sets how many jobs may run at once, and starts more if they now can.
func (jm *jobManager) setLimit(n int) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	jm.limit = max(n, 1)
	jm.schedule()
}

// add puts a job in the queue and returns it with the command that runs it. After stop,
// the job is cancelled from the start, and its command touches nothing.
func (jm *jobManager) add(spec jobSpec) (*job, tea.Cmd) {
	ctx, cancel := context.WithCancel(context.Background())
	jm.mu.Lock()
	jm.nextID++
	j := &job{jobSpec: spec, id: jm.nextID, ctx: ctx, cancel: cancel, ready: make(chan struct{}), done: make(chan struct{}), m: jm}
	jm.queue = append(jm.queue, j)
	if jm.stopped {
		jm.end(j, jobCancelled)
	}
	jm.mu.Unlock()
	jm.notify()
	return j, func() tea.Msg { return jm.run(j) }
}

// run is the job's command: it works out what the job touches, waits for its turn, does
// its work, and reports.
//
// Working out the paths reads the disk, here on the job's own goroutine, never in Update.
// On a hung mount it may not return; the job then holds back the jobs added after it (it
// is not known what they would overlap) until it is cancelled, which takes it out of the
// queue at once, so the others go on.
func (jm *jobManager) run(j *job) tea.Msg {
	jm.mu.Lock()
	over := !j.state.active() // Cancelled already: not even the paths are looked at
	jm.mu.Unlock()
	var resolved []jobPath
	if !over { // Both read the disk: not under the lock
		paths := j.paths
		if j.morePaths != nil {
			paths = slices.Concat(paths, j.morePaths())
		}
		resolved = append(resolveJobPaths(paths), virtualJobPaths(j.keys)...)
	}
	jm.mu.Lock()
	j.resolved, j.isResolv = resolved, true
	jm.schedule()
	jm.mu.Unlock()

	select {
	case <-j.ready:
	case <-j.ctx.Done():
	}
	jm.mu.Lock()
	if !j.state.active() || j.ctx.Err() != nil || jm.stopped {
		if j.state.active() {
			jm.end(j, jobCancelled)
		}
		jm.mu.Unlock()
		jm.notify()
		err := fmt.Errorf("%s cancelled before it started; nothing was changed", j.title)
		res := j.skipped(err)
		jm.mu.Lock()
		j.release()
		jm.mu.Unlock()
		return jobDoneMsg{id: j.id, res: res}
	}
	j.started = true
	j.startedAt = jm.clock.now()
	jm.mu.Unlock()

	res, err := j.work(j.ctx, j)

	jm.mu.Lock()
	j.errLines = errorLines(err)
	jm.end(j, endState(err))
	j.release()
	jm.mu.Unlock()
	close(j.done)
	jm.notify()
	return jobDoneMsg{id: j.id, res: res}
}

// release lets go of what the job's functions hold (an archive's index, its copy of a
// member), which a finished job kept in the list would keep alive. Called with mu held,
// once the job's command is done with them.
func (j *job) release() {
	j.work, j.skipped, j.morePaths = nil, nil, nil
}

// endState is the state of a job whose work returned err: by what the work says, not by
// whether it was cancelled meanwhile, since a cancel that came as the work completed
// changed nothing.
func endState(err error) jobState {
	switch {
	case err == nil:
		return jobDone
	case isCancel(err):
		return jobCancelled
	default:
		return jobFailed
	}
}

// errorLines returns the lines of err, one per file not done.
func errorLines(err error) []string {
	if err == nil {
		return nil
	}
	return strings.Split(err.Error(), "\n")
}

// end makes j's state final, takes it out of the queue and starts what can start now.
// Called with mu held.
func (jm *jobManager) end(j *job, state jobState) {
	j.state = state
	j.endedAt = jm.clock.now()
	if j.gate != nil {
		close(j.gate)
		j.gate = nil
	}
	j.cancel() // Its context is done with
	jm.queue = slices.DeleteFunc(jm.queue, func(q *job) bool { return q == j })
	jm.finished = append(jm.finished, j)
	if len(jm.finished) > maxFinishedJobs {
		jm.finished = slices.Delete(jm.finished, 0, len(jm.finished)-maxFinishedJobs)
	}
	jm.schedule()
}

// schedule starts the queued jobs that may start: in the order they were added, as long
// as a place is free, each one that overlaps no earlier active job. A held job (paused
// while queued) does not start, but still holds back the later ones it overlaps. A job
// whose paths are not worked out yet holds back every later one, since it is not known
// what it overlaps. Called with mu held.
func (jm *jobManager) schedule() {
	if jm.stopped {
		return
	}
	running := 0
	for _, j := range jm.queue {
		if j.scheduled {
			running++
		}
	}
	for i, j := range jm.queue {
		if running >= jm.limit || !j.isResolv {
			return
		}
		if j.state != jobQueued {
			continue
		}
		if slices.ContainsFunc(jm.queue[:i], func(e *job) bool { return overlap(e.resolved, j.resolved) }) {
			continue
		}
		j.state, j.scheduled = jobRunning, true
		close(j.ready)
		running++
	}
}

// pause pauses the job id. A running one stops at its next chunk or entry and keeps its
// place; a queued one is held: it does not start until resumed. It reports whether the
// job was running or queued.
func (jm *jobManager) pause(id int) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	j := jm.find(id)
	if j == nil || (j.state != jobRunning && j.state != jobQueued) {
		return false
	}
	if j.scheduled {
		j.gate = make(chan struct{})
	}
	j.state = jobPaused
	jm.notify()
	return true
}

// resume lets the paused job id go on, or puts a held one back in the queue. It reports
// whether the job was paused.
func (jm *jobManager) resume(id int) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	j := jm.find(id)
	if j == nil || j.state != jobPaused {
		return false
	}
	if j.scheduled {
		j.state = jobRunning
		close(j.gate)
		j.gate = nil
	} else {
		j.state = jobQueued
		jm.schedule()
	}
	jm.notify()
	return true
}

// cancel cancels the job id: one that has no place yet (queued or held) is over at once,
// without touching any file, and a running or paused one stops at its next chunk or entry
// and then ends. It reports whether the job was active.
func (jm *jobManager) cancel(id int) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	j := jm.find(id)
	if j == nil {
		return false
	}
	j.cancel()
	if !j.scheduled {
		jm.end(j, jobCancelled) // Its command then reports it
	}
	jm.notify()
	return true
}

// cancelWaiting cancels the job id only if it has no place yet (queued or held), which is
// over at once without touching any file. It reports whether it cancelled it, and whether
// the job is active at all: one that runs or is paused is left alone, for the caller to
// ask first.
func (jm *jobManager) cancelWaiting(id int) (cancelled, active bool) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	j := jm.find(id)
	if j == nil {
		return false, false
	}
	if j.scheduled {
		return false, true
	}
	j.cancel()
	jm.end(j, jobCancelled) // Its command then reports it
	jm.notify()
	return true, true
}

// clearFinished forgets the jobs that are over.
func (jm *jobManager) clearFinished() {
	jm.mu.Lock()
	jm.finished = nil
	jm.mu.Unlock()
	jm.notify()
}

// find returns the active job id, or nil. Called with mu held.
func (jm *jobManager) find(id int) *job {
	for _, j := range jm.queue {
		if j.id == id {
			return j
		}
	}
	return nil
}

// activePaths are the paths of every job not over, for drives.go to refuse an unmount
// under one: each path, dest and from as given (cleaned), and, once worked out, as the
// overlap rule resolved them (with their identity chains).
func (jm *jobManager) activePaths() []jobPath {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	var paths []jobPath
	for _, j := range jm.queue {
		if !j.state.active() {
			continue
		}
		for _, p := range slices.Concat(j.paths, []string{j.dest, j.from}) {
			if filepath.IsAbs(p) {
				paths = append(paths, jobPath{path: filepath.Clean(p)})
			}
		}
		if j.isResolv {
			paths = append(paths, j.resolved...)
		}
	}
	return paths
}

// activeCount is how many jobs are not over: queued, held, running or paused.
func (jm *jobManager) activeCount() int {
	running, queued := jm.counts()
	return running + queued
}

// counts returns how many jobs have a place (running or paused) and how many wait for
// one (queued or held).
func (jm *jobManager) counts() (running, queued int) {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, j := range jm.queue {
		if j.scheduled {
			running++
		} else {
			queued++
		}
	}
	return running, queued
}

// stop cancels every job, and every job added later, and waits for those that had started
// to end, for at most timeout. It reports whether they all ended. Quitting calls it.
func (jm *jobManager) stop(timeout time.Duration) bool {
	jm.mu.Lock()
	if !jm.stopped {
		jm.stopped = true
		close(jm.quit)
	}
	var started []chan struct{}
	for _, j := range slices.Clone(jm.queue) {
		j.cancel()
		if j.started {
			started = append(started, j.done)
		} else {
			jm.end(j, jobCancelled)
		}
	}
	jm.mu.Unlock()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for _, done := range started {
		select {
		case <-done:
		case <-deadline.C:
			return false
		}
	}
	return true
}

// The job's progress, which copy.go's transferFiles and deleteFiles report to.

func (j *job) start(totalBytes, totalFiles int64) {
	j.totalBytes.Store(totalBytes)
	j.totalFiles.Store(totalFiles)
	j.m.notify()
}

func (j *job) current(name string) {
	j.nameMu.Lock()
	j.name = name
	j.nameMu.Unlock()
	j.m.notify()
}

func (j *job) addBytes(n int64) { j.bytes.Add(n); j.m.notify() }
func (j *job) addFiles(n int64) { j.files.Add(n); j.m.notify() }

// wait blocks while the job is paused, and returns ctx's error once it is cancelled.
func (j *job) wait(ctx context.Context) error {
	for {
		j.m.mu.Lock()
		gate := j.gate
		j.m.mu.Unlock()
		if gate == nil {
			return ctx.Err()
		}
		select {
		case <-gate:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

var _ progress = (*job)(nil)

// rateWindow measures throughput from samples of the bytes done, over jobRateWindow.
type rateWindow struct {
	samples []rateSample
}

type rateSample struct {
	at    time.Time
	bytes int64
}

// add records that bytes were done at t, and forgets the samples older than the window,
// keeping one at or before its start to measure from.
func (w *rateWindow) add(t time.Time, bytes int64) {
	w.samples = append(w.samples, rateSample{at: t, bytes: bytes})
	cut := t.Add(-jobRateWindow)
	i := 0
	for i+1 < len(w.samples) && !w.samples[i+1].at.After(cut) {
		i++
	}
	w.samples = w.samples[i:]
}

// rate is the throughput over the window in bytes a second; 0 before two samples, and
// never negative (a rolled-back copy takes bytes back).
func (w rateWindow) rate() float64 {
	if len(w.samples) < 2 {
		return 0
	}
	first, last := w.samples[0], w.samples[len(w.samples)-1]
	dt := last.at.Sub(first.at).Seconds()
	if dt <= 0 {
		return 0
	}
	return max(float64(last.bytes-first.bytes)/dt, 0)
}

// sample takes a throughput sample of every running job; each tick does.
func (jm *jobManager) sample() {
	now := jm.clock.now()
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, j := range jm.queue {
		if j.scheduled {
			j.rate.add(now, j.bytes.Load())
		}
	}
}

// jobInfo is a snapshot of a job, for the display.
type jobInfo struct {
	id    int
	kind  jobKind
	title string
	dest  string
	from  string // See jobSpec.from
	state jobState

	bytes, totalBytes int64
	files, totalFiles int64
	current           string        // The entry being worked on, relative to its batch
	throughput        float64       // Bytes a second over the last jobRateWindow
	eta               time.Duration // Time left at that throughput; see etaKnown
	etaKnown          bool          // False while nothing is moving or the total is unknown
	errors            []string      // The lines of the error the job ended with
	// held: paused while queued, so it does not start until resumed (state is jobPaused).
	held               bool
	startedAt, endedAt time.Time // Zero until its work began, and until it is over
}

// list returns a snapshot of every job: the finished ones it keeps, oldest first, then the
// active ones in the order they were added.
func (jm *jobManager) list() []jobInfo {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	infos := make([]jobInfo, 0, len(jm.finished)+len(jm.queue))
	for _, j := range slices.Concat(jm.finished, jm.queue) {
		infos = append(infos, j.info())
	}
	return infos
}

// info is a snapshot of j. Called with mu held.
func (j *job) info() jobInfo {
	j.nameMu.Lock()
	name := j.name
	j.nameMu.Unlock()
	in := jobInfo{
		id: j.id, kind: j.kind, title: j.title, dest: j.dest, from: j.from, state: j.state,
		bytes: j.bytes.Load(), totalBytes: j.totalBytes.Load(),
		files: j.files.Load(), totalFiles: j.totalFiles.Load(),
		current: name, errors: slices.Clone(j.errLines),
		held:      j.state == jobPaused && !j.scheduled,
		startedAt: j.startedAt, endedAt: j.endedAt,
	}
	if j.scheduled && j.state.active() {
		in.throughput = j.rate.rate()
	}
	in.eta, in.etaKnown = eta(in.totalBytes-in.bytes, in.throughput)
	return in
}

// eta is how long left bytes take at rate bytes a second; unknown when nothing moves.
func eta(left int64, rate float64) (time.Duration, bool) {
	if rate <= 0 || left < 0 {
		return 0, false
	}
	return time.Duration(float64(left) / rate * float64(time.Second)).Round(time.Second), true
}

// percent is how much of the job is done, by bytes, else by files; -1 when unknown.
func (in jobInfo) percent() int {
	switch {
	case in.totalBytes > 0:
		return int(min(max(in.bytes, 0)*100/in.totalBytes, 100))
	case in.totalFiles > 0:
		return int(min(max(in.files, 0)*100/in.totalFiles, 100))
	}
	return -1
}

// jobsTickMsg tells the model the jobs' progress changed; see listenCmd.
type jobsTickMsg struct{}

// apply samples the throughput and listens for the next change while a job is active.
func (jobsTickMsg) apply(m *model) tea.Cmd {
	m.jobs.sample()
	return m.jobs.relisten()
}

// listenCmd is the subscription to the jobs' progress: it returns a jobsTickMsg once a job
// changed, or jobHeartbeat passed, but not sooner than jobTickInterval after the last one;
// at once after stop.
func (jm *jobManager) listenCmd() tea.Cmd {
	return func() tea.Msg {
		heartbeat := jm.clock.after(jobHeartbeat)
		select {
		case <-jm.changed:
		case <-heartbeat:
		case <-jm.quit:
			return nil
		}
		jm.mu.Lock()
		wait := jm.lastTick.Add(jobTickInterval).Sub(jm.clock.now())
		jm.mu.Unlock()
		if wait > 0 {
			select {
			case <-jm.clock.after(wait):
			case <-jm.quit:
				return nil
			}
		}
		jm.mu.Lock()
		jm.lastTick = jm.clock.now()
		jm.mu.Unlock()
		return jobsTickMsg{}
	}
}

// listen returns the subscription if none is out; from Update only.
func (jm *jobManager) listen() tea.Cmd {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if jm.listening {
		return nil
	}
	jm.listening = true
	return jm.listenCmd()
}

// relisten is listen for a tick that came back: the subscription goes on while a job is
// active, and ends with the last one. From Update only.
func (jm *jobManager) relisten() tea.Cmd {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	if len(jm.queue) == 0 || jm.stopped {
		jm.listening = false
		return nil
	}
	return jm.listenCmd()
}

// jobDoneMsg is what a job's command reports once the job is over.
type jobDoneMsg struct {
	id  int
	res result // What the job did, for the panes and the log
}

// apply reports the job's errors and reloads the panes, through its result, and ends
// Undo's wait for it, in the same update as its result pushes its undo entry.
func (msg jobDoneMsg) apply(m *model) tea.Cmd {
	m.undo.done(msg.id)
	cmd := msg.res.apply(m)
	return tea.Batch(cmd, m.refreshSearches()) // A result listed there may have gone
}

// holds reports whether a job that is not over reads from src.
func (jm *jobManager) holds(src Source) bool {
	jm.mu.Lock()
	defer jm.mu.Unlock()
	for _, j := range jm.queue {
		if slices.Contains(j.sources, src) {
			return true
		}
	}
	return false
}

// startJob adds a job and returns the commands that run it and, if none is out, the
// subscription to the progress. The job's command comes first.
func (m *model) startJob(spec jobSpec) tea.Cmd {
	j, run := m.jobs.add(spec)
	if spec.undoWait {
		m.undo.wait(j.id, spec.title)
	}
	return tea.Batch(run, m.jobs.listen())
}

// countItems says "3 items", or names the one file.
func countItems(files []file) string {
	if len(files) == 1 {
		return files[0].Name
	}
	return fmt.Sprintf("%d items", len(files))
}

// transferJobTo is the job that copies or moves items from src into destDir of dst, with
// the [copy] settings opts, only while destDir is still destID when that is known (the
// folder the destination pane listed: never one put at its path since): through the copier,
// or for an importSource the import engine (import.go), which the strip shows as a copy too
// (see transferRouteFor). For an upload, destReal is the real folder the destination pane
// listed (pane.realDir): it goes only while destDir still leads there (see
// sftpSource.workFolder), so "" refuses one; its jobs are keyed by that folder.
func transferJobTo(src Source, items []transferItem, dst Source, destDir string, destID fileID, destReal string, move bool, opts copyOptions) jobSpec {
	files := make([]file, len(items))
	srcPaths := make([]string, len(items))
	dstPaths := make([]string, len(items))
	keyDir := destDir
	if destReal != "" && !readsLocal(dst) { // Keyed by the folder it goes to, not by a link to it
		keyDir = destReal
	}
	for i, it := range items {
		files[i] = it.file
		srcPaths[i] = it.file.Path
		dstPaths[i] = filepath.Join(keyDir, it.dstName())
	}
	paths, keys := sourceJobPaths(dst, dstPaths) // Local paths, or a remote destination's keys
	local, srcKeys := sourceJobPaths(src, srcPaths)
	paths = append(paths, local...)
	keys = append(keys, srcKeys...)
	var sources []Source
	if !readsLocal(src) {
		sources = []Source{src}
	}
	where := destDir
	if !readsLocal(dst) { // An upload: held open while it runs, and one into a folder at a time
		sources = append(sources, dst)
		_, folder := sourceJobPaths(dst, []string{keyDir})
		keys = append(keys, folder...)
		if s, ok := dst.(*sftpSource); ok {
			where = s.where(destDir)
		}
	}
	kind := jobCopy
	if move {
		kind = jobMove
	}
	return jobSpec{
		kind:     kind,
		title:    fmt.Sprintf("%s %s to %s", transferAction(move), countItems(files), where),
		dest:     where, // "host:/dir" for an upload: never taken for a local path (activePaths)
		paths:    paths,
		keys:     keys,
		sources:  sources,
		undoWait: move,
		work: func(ctx context.Context, prog progress) (result, error) {
			route, err := transferRouteFor(move, src, dst)
			if err != nil {
				return fileOperationMsg{err: err}, err
			}
			if route == routeUpload {
				// No undo: an upload is a copy. See upload.go for what a partial one leaves.
				s, ok := dst.(*sftpSource)
				if !ok {
					err := fmt.Errorf("%s: %w", transferAction(move), errors.ErrUnsupported)
					return fileOperationMsg{err: err}, err
				}
				res, err := uploadBatch(ctx, items, s, destDir, destReal, prog)
				return fileOperationMsg{err: err, notice: res.notice}, err
			}
			if route == routeImport {
				// No undo: an import is a copy, and copies push nothing.
				res, err := importBatch(ctx, items, src, destDir, destID, opts, prog)
				return fileOperationMsg{err: err, notice: res.notice}, err
			}
			res, err := transferBatchInto(ctx, items, destDir, destID, move, opts, prog)
			return fileOperationMsg{err: err, move: move, placed: res.placed, merged: res.merged, notice: res.notice}, err
		},
		skipped: func(err error) result { return fileOperationMsg{err: err} },
	}
}

// deleteJob is the job that deletes files, the entries of dir of src, for good.
func deleteJob(src Source, dir string, files []file) jobSpec {
	return deleteJobIn(src, dir, "", files)
}

// deleteJobIn is deleteJob, with listed the real folder a remote dir was listed as
// (pane.realDir; see sftpSource.workFolder), by which its job is keyed; unused for others.
func deleteJobIn(src Source, dir, listed string, files []file) jobSpec {
	all := make([]string, 0, len(files))
	_, remote := src.(*sftpSource)
	for _, f := range files {
		if remote && listed != "" {
			all = append(all, filepath.Join(listed, f.Name))
		} else {
			all = append(all, f.Path)
		}
	}
	paths, keys := sourceJobPaths(src, all)
	var sources []Source
	where := dir
	if s, ok := src.(*sftpSource); ok { // Held open while it runs
		sources, where = []Source{src}, s.where(dir)
	}
	return jobSpec{
		kind:    jobDelete,
		title:   fmt.Sprintf("Delete %s in %s", countItems(files), where),
		dest:    where,
		paths:   paths,
		keys:    keys,
		sources: sources,
		work: func(ctx context.Context, prog progress) (result, error) {
			if s, ok := src.(*sftpSource); ok {
				msg := s.deleteFiles(ctx, dir, listed, files, prog)
				return msg, msg.err
			}
			msg := deleteFiles(ctx, src, dir, files, prog)
			return msg, msg.err
		},
		skipped: func(err error) result {
			return fileDeletedMsg{err: err, source: src, dir: dir, deleted: map[string]struct{}{}}
		},
	}
}

// trashJob is the job that moves files, the entries of dir of src, to the trash. Besides
// the files, the overlap rule counts the trash directories they may go to (see
// trashPlaces), so that a delete of the trash, or of a folder that holds it, waits for it.
// So trash jobs from the same filesystem run one after another, and wait behind any job
// that touches its trash (~/.local/share/Trash for the home filesystem).
func trashJob(src Source, dir string, files []file) jobSpec {
	paths := make([]string, 0, len(files))
	for _, f := range files {
		paths = append(paths, f.Path)
	}
	return jobSpec{
		kind:     jobTrash,
		title:    fmt.Sprintf("Trash %s in %s", countItems(files), dir),
		dest:     dir,
		paths:    paths,
		undoWait: true,
		morePaths: func() []string {
			if localOnly("Trash", src) != nil {
				return nil // Nothing is trashed: the work refuses
			}
			dirs, _ := trashPlaces(dir)
			return dirs
		},
		work: func(ctx context.Context, prog progress) (result, error) {
			res := trashFiles(ctx, src, files, prog)
			msg := trashDoneMsg{source: src, dir: dir, trashed: res.trashed, noTrash: res.noTrash,
				noTrashWhy: res.noTrashWhy, noTrashErr: res.noTrashErr, err: res.err}
			if localOnly("Trash", src) == nil {
				msg.dirID = localID(dir, true)
			}
			// The files the trash cannot take do not make the job fail: they are in the log as
			// notices, and the question that follows the job is about them. The job failed only
			// for the other files.
			return msg, res.err
		},
		skipped: func(err error) result { return trashDoneMsg{source: src, dir: dir, err: err} },
	}
}

// trashDoneMsg is the result of a trash job.
type trashDoneMsg struct {
	source Source
	dir    string // The directory the files were trashed from
	dirID  fileID // Its identity, to find it under another path
	// trashed are the items now in the trash, in the order trashed: the batch undo puts back.
	trashed []trashedItem
	// noTrash are the files whose filesystem has no usable trash, noTrashWhy which trash was
	// tried for each and why it cannot be used, and noTrashErr the same as one line each.
	noTrash    []file
	noTrashWhy []*noTrashError
	noTrashErr error
	err        error // One line per other file not trashed, or the cancel
	// parts are, for a job over several folders (search results, see trashFoundJob), what
	// each folder had trashed; dir is then the folder below which they all are.
	parts []trashPart
}

// trashPart is what a trash job over several folders trashed from one of them.
type trashPart struct {
	dir     string
	dirID   fileID
	trashed []trashedItem
}

// apply puts the batch on the undo stack, drops the trashed files from both selections and reloads
// the panes, as a delete does (see fileDeletedMsg.apply), and reports the errors, with a
// toast. Then the files the trash could not take are logged as notices and, unless the job
// was cancelled, offered for a permanent delete in one asyncConfirm: confirming deletes
// exactly those, as a delete job, which checks again that each is still the file listed;
// dismissing it selects them again where they are shown.
func (msg trashDoneMsg) apply(m *model) tea.Cmd {
	if len(msg.trashed) > 0 && localOnly("Trash", msg.source) == nil {
		m.undo.push(trashUndo(msg.trashed))
	}
	parts := msg.parts
	if parts == nil {
		parts = []trashPart{{dir: msg.dir, dirID: msg.dirID, trashed: msg.trashed}}
	}
	var cmds []tea.Cmd
	for i, part := range parts {
		deleted := make(map[string]struct{}, len(part.trashed))
		for _, it := range part.trashed {
			// The item's own name: the trash resolves only the directory's symlinks.
			deleted[filepath.Join(part.dir, filepath.Base(it.originalPath))] = struct{}{}
		}
		done := fileDeletedMsg{source: msg.source, dir: part.dir, dirID: part.dirID, deleted: deleted}
		if i == 0 {
			done.err = msg.err
			if len(msg.noTrash) > 0 && isCancel(msg.err) { // Cancelled: no question, just the reasons
				done.err = errors.Join(msg.err, msg.noTrashErr)
			}
		}
		cmds = append(cmds, done.apply(m)) // The toast is about the files that failed for real
	}
	cmd := tea.Batch(cmds...)
	if len(msg.noTrash) == 0 || isCancel(msg.err) {
		return cmd
	}
	for _, line := range errorLines(msg.noTrashErr) {
		m.logNotice(line)
	}
	src, dir, dirID, files, parts := msg.source, msg.dir, msg.dirID, msg.noTrash, msg.parts
	del := files
	if parts != nil {
		del = namedByPath(files) // The delete's lines name each result by its path
	}
	m.openBelow(newAsyncConfirm("Delete for good?", noTrashBody(files, msg.noTrashWhy), "Delete for good",
		func(m *model) tea.Cmd { return m.startJob(deleteJob(src, dir, del)) },
		func(m *model) tea.Cmd {
			if parts != nil {
				m.reselectFound(parts, files)
				return nil
			}
			m.reselect(src, dir, dirID, files)
			return nil
		}))
	return cmd
}

// namedByPath is files with each one's Name the name it is shown by (a search result's
// path below the folder searched), for a delete whose lines then say which is which: a
// delete names a file by Name and acts on its Path only.
func namedByPath(files []file) []file {
	named := slices.Clone(files)
	for i := range named {
		named[i].Name = named[i].shownName()
	}
	return named
}

// reselectFound selects again files, search results trashed by a job over parts, where
// they are still listed as the same file: by their paths in the panes on search results,
// and in the local panes on each part's folder.
func (m *model) reselectFound(parts []trashPart, files []file) {
	for _, p := range m.panes() {
		var want []file
		switch {
		case isSearch(p.source):
			want = files
		case isLocal(p.source):
			for _, part := range parts {
				if p.path == part.dir || p.dirID.same(part.dirID) {
					for _, f := range files {
						if filepath.Dir(f.Path) == part.dir {
							g := f
							g.Path = filepath.Join(p.path, filepath.Base(f.Path)) // The folder under the pane's path
							want = append(want, g)
						}
					}
				}
			}
		}
		for _, f := range want {
			i := slices.IndexFunc(p.all, func(g file) bool { return g.Path == f.Path && !g.IsParent })
			if i < 0 || !f.ID.stillIs(p.all[i].ID) {
				continue
			}
			if p.selected == nil {
				p.selected = make(map[string]fileID)
			}
			p.selected[f.Path] = p.all[i].ID
			p.selectionLost = false
		}
	}
}

// reselect selects again, in the panes showing directory dir of src (whose identity is
// dirID), those of files that are still listed there as the same file.
func (m *model) reselect(src Source, dir string, dirID fileID, files []file) {
	for _, p := range m.panesShowing(src, dir, dirID) {
		for _, f := range files {
			path := filepath.Join(p.path, f.Name)
			// The whole listing: a file the filter hides now is still the one to select again.
			i := slices.IndexFunc(p.all, func(g file) bool { return g.Path == path && !g.IsParent })
			if i < 0 || !f.ID.stillIs(p.all[i].ID) {
				continue
			}
			if p.selected == nil {
				p.selected = make(map[string]fileID)
			}
			p.selected[path] = p.all[i].ID
			p.selectionLost = false
		}
	}
}

// noTrashMaxNames is how many names the question lists before "and N more".
const noTrashMaxNames = 5

// noTrashBody is what the question about files the trash could not take says: which trash
// was tried and why it cannot be used, which files, and that a folder goes with everything
// in it.
func noTrashBody(files []file, why []*noTrashError) []string {
	what, it := fmt.Sprintf("%d items", len(files)), "them"
	if len(files) == 1 {
		what, it = files[0].shownName(), "it" // A search result by its path
	}
	body := []string{what + " can't go to the trash."}
	seen := make(map[string]bool)
	for _, w := range why {
		if w == nil {
			continue
		}
		line := fmt.Sprintf("Tried %s: %s (%v).", w.trash, w.reason, w.err)
		if !seen[line] {
			seen[line] = true
			body = append(body, line)
		}
	}
	if len(files) > 1 {
		var names []string
		for _, f := range files[:min(len(files), noTrashMaxNames)] {
			names = append(names, f.shownName())
		}
		list := strings.Join(names, ", ")
		if more := len(files) - len(names); more > 0 {
			list += fmt.Sprintf(" and %d more", more)
		}
		body = append(body, list+".")
	}
	folders := 0
	for _, f := range files {
		if f.IsDir && !f.IsSymlink {
			folders++
		}
	}
	ask := fmt.Sprintf("Delete %s for good?", it)
	switch {
	case len(files) == 1 && folders == 1:
		ask = "Delete the folder and everything in it for good?"
	case folders == 1:
		ask += " 1 of them is a folder: it goes with everything in it."
	case folders > 1:
		ask += fmt.Sprintf(" %d of them are folders: they go with everything in them.", folders)
	}
	return append(body, ask)
}

// quitQuestion is the question asked before quitting while jobs are not over: running
// ones (paused included) and queued ones (held included).
func quitQuestion(running, queued int) string {
	jobs := func(n int) string {
		if n == 1 {
			return "1 job"
		}
		return fmt.Sprintf("%d jobs", n)
	}
	var what string
	switch {
	case running > 0 && queued > 0:
		what = fmt.Sprintf("%s running, %d queued", jobs(running), queued)
	case running > 0:
		what = jobs(running) + " running"
	default:
		what = jobs(queued) + " queued"
	}
	it := "them"
	if running+queued == 1 {
		it = "it"
	}
	return fmt.Sprintf("%s: quit and cancel %s?", what, it)
}
