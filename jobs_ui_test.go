package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
)

func init() {
	jobFlashDuration = 0 // send runs every command synchronously, the strip's timers too
}

// fixtureJobs are jobs in every state, as the manager lists them, with times around
// goldenNow; flashing are those of them that just ended.
func fixtureJobs() (jobs map[string]jobInfo) {
	now := goldenNow()
	return map[string]jobInfo{
		"running": {id: 1, kind: jobCopy, title: "Copy 3 items to /mnt/usb/backup", dest: "/mnt/usb/backup", state: jobRunning,
			bytes: 580 << 20, totalBytes: 1000 << 20, files: 3, totalFiles: 10, throughput: 42 << 20, eta: 10 * time.Second, etaKnown: true,
			current: "photos/img_0042.jpg", startedAt: now.Add(-14 * time.Second)},
		"paused": {id: 2, kind: jobMove, title: "Move notes.txt to /home/user/archive", dest: "/home/user/archive", state: jobPaused,
			bytes: 5 << 20, totalBytes: 10 << 20, totalFiles: 1, startedAt: now.Add(-time.Minute)},
		"queued": {id: 3, kind: jobDelete, title: "Delete 4 items in /home/user/tmp", dest: "/home/user/tmp", state: jobQueued},
		"held":   {id: 4, kind: jobCopy, title: "Copy big.iso to /mnt/usb", dest: "/mnt/usb", state: jobPaused, held: true},
		"delete": {id: 5, kind: jobDelete, title: "Delete 2 items in /home/user/old", dest: "/home/user/old", state: jobRunning,
			files: 1, totalFiles: 4, startedAt: now.Add(-2 * time.Second)},
		"failed": {id: 6, kind: jobCopy, title: "Copy 3 items to /mnt/full", dest: "/mnt/full", state: jobFailed,
			bytes: 3 << 20, totalBytes: 9 << 20, files: 1, totalFiles: 3,
			errors:    []string{"b.txt: no space left on device", "c.txt: no space left on device"},
			startedAt: now.Add(-90 * time.Second), endedAt: now.Add(-time.Second)},
		"done": {id: 7, kind: jobCopy, title: "Copy report.pdf to /home/user/backup", dest: "/home/user/backup", state: jobDone,
			bytes: 4 << 10, totalBytes: 4 << 10, files: 1, totalFiles: 1, startedAt: now.Add(-3 * time.Second), endedAt: now},
	}
}

// jobSets are the strip's cases: the jobs, by name in fixtureJobs, of which the finished
// ones flash.
var jobSets = map[string][]string{
	"one":     {"running"},
	"three":   {"running", "paused", "queued"},
	"six":     {"running", "paused", "queued", "held", "delete", "failed"},
	"flashes": {"held", "failed", "done"},
}

// withJobs gives m the jobs named, as syncJobs would after they ended (the finished ones
// flash), with home at /home/user, and lays the screen out for them.
func withJobs(m model, names ...string) model {
	all := fixtureJobs()
	m.jobList, m.jobFlashes = nil, nil
	for _, n := range names {
		in := all[n]
		m.jobList = append(m.jobList, in)
		if !in.state.active() {
			m.jobFlashes = append(m.jobFlashes, in.id)
		}
	}
	m.home = "/home/user"
	m.jobsAt = goldenNow()
	m.relayout()
	return m
}

func TestGoldenJobStrip(t *testing.T) {
	for _, set := range []string{"one", "three", "six", "flashes"} {
		for _, size := range [][2]int{{120, 24}, {80, 24}, {40, 24}} {
			t.Run(fmt.Sprintf("%s_%d", set, size[0]), func(t *testing.T) {
				m := goldenModel(t, size[0], size[1], fixtureHome(), "/home/user/projects", "/home/user/backup")
				m = withJobs(m, jobSets[set]...)
				golden.RequireEqual(t, frame(m))
			})
		}
	}
}

// A short terminal makes one summary line of three jobs, and a tiny one has no strip.
func TestGoldenJobStripShort(t *testing.T) {
	for _, size := range [][2]int{{80, 12}, {40, 8}, {20, 5}} {
		t.Run(fmt.Sprintf("%dx%d", size[0], size[1]), func(t *testing.T) {
			m := goldenModel(t, size[0], size[1], fixtureHome(), "/home/user/projects", "/home/user/backup")
			golden.RequireEqual(t, frame(withJobs(m, jobSets["three"]...)))
		})
	}
}

// The strip in colour: the states, the bar's two parts.
func TestGoldenJobStripANSI(t *testing.T) {
	m := withJobs(goldenModel(t, 100, 24, fixtureHome(), "/home/user/projects", "/home/user/backup"), "running", "paused", "failed")
	golden.RequireEqual(t, m.jobStripView(m.bars().strip)+"\n")
}

// The strip in ASCII, for the Linux console, and without colour, where the bar still
// tells done from left by its glyphs.
func TestJobStripGlyphs(t *testing.T) {
	m := withJobs(goldenModel(t, 100, 24, fixtureHome(), "/home/user/projects", "/home/user/backup"), "running", "paused", "queued")
	m.env.asciiOnly = true
	got := ansi.Strip(m.jobStripView(m.bars().strip))
	for _, want := range []string{"> copy 3/10 -> /mnt/usb/backup", "##########---------", "= move 0/1", "o delete in ~/tmp"} {
		if !strings.Contains(got, want) {
			t.Errorf("ASCII strip lacks %q:\n%s", want, got)
		}
	}
	if strings.ContainsAny(got, "⟳‖○━─╸") {
		t.Errorf("ASCII strip has other glyphs:\n%s", got)
	}
	if !readTerminalEnv(func(k string) string { return map[string]string{"TERM": "linux"}[k] }).asciiOnly {
		t.Error("the Linux console does not get ASCII")
	}

	m.env.asciiOnly = false
	m.styles = newStyles(palette{}, true)
	if got := ansi.Strip(m.progressBar(0.5, 10)); got != "━━━━━─────" {
		t.Errorf("plain bar %q", got)
	}
}

func TestGoldenJobsPanel(t *testing.T) {
	all := []string{"running", "paused", "queued", "held", "delete", "failed", "done"}
	for _, c := range []struct {
		name          string
		width, height int
		keys          []tea.Msg
	}{
		{"list_80", 80, 24, nil},
		{"list_40", 40, 16, nil},
		{"scrolled_80", 80, 24, []tea.Msg{press(tea.KeyEnd)}},
		{"errors_80", 80, 24, []tea.Msg{press(tea.KeyEnd), press(tea.KeyEnter)}},
		{"errors_40", 40, 16, []tea.Msg{press(tea.KeyEnd), press(tea.KeyEnter)}},
		{"note_80", 80, 24, []tea.Msg{press(tea.KeyEnd), press(tea.KeyUp), press(tea.KeyEnter)}},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := goldenModel(t, c.width, c.height, fixtureHome(), "/home/user/projects", "/home/user/backup")
			m = withJobs(send(t, m, alt('j')), all...)
			m.jobFlashes = nil // Only the panel
			m.relayout()
			for _, k := range c.keys {
				next, _ := m.Update(k) // Without the commands, which would take a new snapshot
				m = next.(model)
				m = withJobs(m, all...)
				m.jobFlashes = nil
				m.relayout()
			}
			golden.RequireEqual(t, frame(m))
		})
	}
}

// jobRunner runs a model as Bubble Tea does, every command on its own goroutine, while the
// test sends it keys: so a job can be paused and cancelled from the panel as it runs.
type jobRunner struct {
	t       *testing.T
	m       model
	msgs    chan tea.Msg
	pending int            // Commands whose message is not handled yet
	wg      sync.WaitGroup // Their goroutines
}

func newJobRunner(t *testing.T, m model) *jobRunner {
	return &jobRunner{t: t, m: m, msgs: make(chan tea.Msg, 64)}
}

func (r *jobRunner) start(cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	r.pending++
	r.wg.Add(1)
	go func() {
		defer r.wg.Done()
		r.msgs <- cmd()
	}()
}

// send hands msg to Update and starts its command.
func (r *jobRunner) send(msg tea.Msg) {
	r.t.Helper()
	next, cmd := r.m.Update(msg)
	r.m = next.(model)
	r.start(cmd)
}

// step handles the next message a command returns.
func (r *jobRunner) step() {
	r.t.Helper()
	if r.pending == 0 {
		r.t.Fatal("nothing left to run")
	}
	var msg tea.Msg
	select {
	case msg = <-r.msgs:
	case <-time.After(10 * time.Second):
		r.t.Fatal("no message in 10 s")
	}
	r.pending--
	switch msg := msg.(type) {
	case nil:
	case tea.BatchMsg:
		for _, c := range msg {
			r.start(c)
		}
	default:
		r.send(msg)
	}
}

// until handles messages until cond holds.
func (r *jobRunner) until(what string, cond func(m model) bool) {
	r.t.Helper()
	for !cond(r.m) {
		if r.pending == 0 {
			r.t.Fatalf("waiting for %s, with nothing left to run", what)
		}
		r.step()
	}
}

// finish handles messages until no command is left, and waits for their goroutines.
func (r *jobRunner) finish() model {
	r.t.Helper()
	for r.pending > 0 {
		r.step()
	}
	r.wg.Wait()
	return r.m
}

// jobListed is job id as the model's snapshot has it.
func jobListed(t *testing.T, m model, id int) jobInfo {
	t.Helper()
	for _, in := range m.jobList {
		if in.id == id {
			return in
		}
	}
	t.Fatalf("job %d not in the snapshot", id)
	return jobInfo{}
}

// stoppedCopy starts a copy of a file of a few chunks from src to dst in m's job manager
// that stops after its first chunk and again after its second, each time until release
// gets a value or is closed, and returns once it has stopped at the first. So a test can
// look at the job between two chunks, where it cannot end by itself. waiting gets the
// bytes done each time the job waits while paused.
func stoppedCopy(t *testing.T, r *jobRunner, src, dst string) (id int, release chan struct{}, waiting chan int64, data string) {
	t.Helper()
	data = strings.Repeat("x", 3*copyChunk+5)
	writeFiles(t, src, data, "big")
	release, waiting = make(chan struct{}), make(chan int64, 16)
	reached := make(chan struct{})
	var chunks atomic.Int32
	var jobID atomic.Int64
	jm := r.m.jobs
	spec := hook(transferJobTo(localFS{}, cleanBatch(fileNamed(t, src, "big")), localFS{}, dst, fileID{}, "", false, copyOptions{}), func(p progress) progress {
		return &hooked{progress: p,
			onBytes: func(int64) {
				switch chunks.Add(1) {
				case 1:
					close(reached)
					<-release
				case 2:
					<-release
				}
			},
			onWait: func(total int64) {
				for _, in := range jm.list() {
					if in.id == int(jobID.Load()) && in.state == jobPaused {
						waiting <- total
					}
				}
			},
		}
	})
	j, run := r.m.jobs.add(spec)
	jobID.Store(int64(j.id))
	r.start(run)
	r.start(r.m.jobs.listen())
	r.send(tea.WindowSizeMsg{Width: r.m.width, Height: r.m.height}) // Update takes the snapshot
	<-reached
	return j.id, release, waiting, data
}

// Pause from the panel stops a running copy at its next chunk, and p again lets it end.
func TestJobsPanelPausesAndResumes(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	r := newJobRunner(t, newTestModel(t, src, dst))
	id, release, waiting, data := stoppedCopy(t, r, src, dst)

	r.send(alt('j'))
	if _, ok := top(r.m).(jobsModal); !ok {
		t.Fatalf("Alt+J opened %T", top(r.m))
	}
	r.send(key('p'))
	if in := jobListed(t, r.m, id); in.state != jobPaused || in.held {
		t.Fatalf("after p: %+v", in)
	}
	release <- struct{}{} // On from the first chunk, into the pause
	if got := <-waiting; got != copyChunk {
		t.Fatalf("paused after %d bytes, want %d", got, copyChunk)
	}
	r.until("a tick", func(m model) bool { return jobListed(t, m, id).bytes == copyChunk })
	screen := frame(r.m)
	if !strings.Contains(screen, "‖ Copy big to") || !strings.Contains(screen, "paused") {
		t.Fatalf("the screen does not show the pause:\n%s", screen)
	}
	if strip := ansi.Strip(r.m.jobStripView(r.m.bars().strip)); !strings.Contains(strip, "‖ copy") || !strings.Contains(strip, "paused") {
		t.Fatalf("strip %q", strip)
	}

	// The job goes on, and stops after its second chunk until release is closed: without
	// that it could end before Update takes the snapshot looked at here.
	r.send(key('p'))
	if s := jobListed(t, r.m, id).state; s != jobRunning {
		t.Fatalf("after p again: %v", s)
	}
	close(release)
	m := r.finish()
	if readFile(t, filepath.Join(dst, "big")) != data {
		t.Fatal("not copied")
	}
	if in := jobListed(t, m, id); in.state != jobDone {
		t.Fatalf("at the end: %+v", in)
	}
	if m.bars().strip != 0 || len(m.jobFlashes) != 0 {
		t.Fatalf("the strip stays after the flash: %d lines, flashes %v", m.bars().strip, m.jobFlashes)
	}
	if _, ok := top(m).(jobsModal); !ok {
		t.Fatalf("the panel closed: %T", top(m))
	}
}

// Cancel asks first for a running job; n keeps it, y cancels it, and nothing is left at
// the destination.
func TestJobsPanelCancelsARunningJobAfterAsking(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	r := newJobRunner(t, newTestModel(t, src, dst))
	id, release, _, _ := stoppedCopy(t, r, src, dst)

	r.send(alt('j'))
	r.send(key('c'))
	c, ok := top(r.m).(confirmModal)
	if !ok {
		t.Fatalf("c opened %T", top(r.m))
	}
	if got := ansi.Strip(c.statusView(&r.m)); !strings.Contains(got, "Cancel Copy big to "+dst+"? (y/n)") {
		t.Fatalf("question %q", got)
	}
	if !strings.Contains(frame(r.m), "Copy big to") {
		t.Fatalf("the panel is not under the question:\n%s", frame(r.m))
	}
	r.send(key('n'))
	if _, ok := top(r.m).(jobsModal); !ok || jobListed(t, r.m, id).state != jobRunning {
		t.Fatalf("n: %T, %v", top(r.m), jobListed(t, r.m, id).state)
	}
	r.send(press(tea.KeyDelete))
	r.send(key('y'))
	close(release)
	m := r.finish()
	if s := jobListed(t, m, id).state; s != jobCancelled {
		t.Fatalf("state %v", s)
	}
	if _, err := os.Stat(filepath.Join(dst, "big")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("the copy is there: %v", err)
	}
	if tmp := tempFiles(t, dst); len(tmp) != 0 {
		t.Fatalf("temporary files left: %v", tmp)
	}
	if _, ok := top(m).(jobsModal); !ok {
		t.Fatalf("back to %T", top(m))
	}
	// A job that is over is not cancelled again.
	m = send(t, m, key('c'))
	if j := top(m).(jobsModal); j.note == "" {
		t.Fatal("no note for a job that is over")
	}
}

// p on a queued job holds it: it does not start when its turn comes, until p again.
func TestJobsPanelHoldsAQueuedJob(t *testing.T) {
	dir := t.TempDir()
	r := newJobRunner(t, newTestModel(t, dir, dir))
	r.m.jobs.setLimit(1)
	b := newBlocker()
	first, run1 := r.m.jobs.add(b.spec("first", filepath.Join(dir, "a")))
	second, run2 := r.m.jobs.add(b.spec("second", filepath.Join(dir, "b")))
	r.start(run1)
	r.start(run2)
	r.start(r.m.jobs.listen())
	expectStarted(t, b, "first")
	r.send(tea.WindowSizeMsg{Width: r.m.width, Height: r.m.height})

	r.send(alt('j'))
	r.send(press(tea.KeyDown))
	r.send(key('p'))
	if in := jobListed(t, r.m, second.id); !in.held || in.state != jobPaused {
		t.Fatalf("after p: %+v", in)
	}
	strip := ansi.Strip(r.m.jobStripView(r.m.bars().strip))
	if !strings.Contains(strip, "‖ copy") || !strings.Contains(strip, "held") {
		t.Fatalf("strip %q", strip)
	}
	close(b.release) // The first ends; the second would start now
	r.until("the first to end", func(m model) bool { return jobListed(t, m, first.id).state == jobDone })
	// The first one's end scheduled what could start, under the manager's lock: the held
	// one did not get a place.
	if running, queued := r.m.jobs.counts(); running != 0 || queued != 1 {
		t.Fatalf("after the first: %d running, %d queued", running, queued)
	}
	if in := r.m.jobs.list(); in[len(in)-1].id != second.id || !in[len(in)-1].held || len(b.started) != 0 {
		t.Fatalf("no longer held: %+v, started %d", in, len(b.started))
	}
	r.send(key('p')) // The cursor stayed on the second job
	expectStarted(t, b, "second")
	m := r.finish()
	if s := jobListed(t, m, second.id).state; s != jobDone {
		t.Fatalf("second: %v", s)
	}
}

// Enter shows a failed job's errors, Esc goes back, x clears the finished jobs.
func TestJobsPanelErrorsAndClear(t *testing.T) {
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
	m = send(t, m, alt('j'))
	if !strings.Contains(frame(m), "2 errors (Enter)") {
		t.Fatalf("the panel does not show the errors:\n%s", frame(m))
	}
	m = send(t, m, press(tea.KeyEnter))
	screen := frame(m)
	for _, want := range []string{"2 errors: Copy 3 items to", "a: ", "b: ", "permission denied"} {
		if !strings.Contains(screen, want) {
			t.Fatalf("errors view lacks %q:\n%s", want, screen)
		}
	}
	m = send(t, m, press(tea.KeyEsc))
	if j, ok := top(m).(jobsModal); !ok || j.errors != 0 {
		t.Fatalf("Esc: %T %+v", top(m), top(m))
	}
	m = send(t, m, key('x'))
	if len(m.jobList) != 0 || !strings.Contains(frame(m), "No jobs") {
		t.Fatalf("x left %+v", m.jobList)
	}
	if m = send(t, m, alt('j')); top(m) != nil {
		t.Fatalf("Alt+J left %T open", top(m))
	}
}

// Many error lines scroll, and the errors view closes with Alt+J too.
func TestJobsPanelErrorsScroll(t *testing.T) {
	m := goldenModel(t, 60, 14, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, alt('j'))
	in := fixtureJobs()["failed"]
	in.errors = nil
	for i := range 40 {
		in.errors = append(in.errors, fmt.Sprintf("file%02d: no space left on device", i))
	}
	m.jobList = []jobInfo{in}
	j := top(m).(jobsModal)
	j, _ = updateJobs(t, &m, j, press(tea.KeyEnter))
	if j.errors != in.id {
		t.Fatalf("Enter: %+v", j)
	}
	j, _ = updateJobs(t, &m, j, press(tea.KeyEnd))
	m.modals[len(m.modals)-1] = j
	if s := frame(m); !strings.Contains(s, "file39") || strings.Contains(s, "file00") {
		t.Fatalf("End:\n%s", s)
	}
	j, _ = updateJobs(t, &m, j, press(tea.KeyHome))
	m.modals[len(m.modals)-1] = j
	if s := frame(m); !strings.Contains(s, "file00") || strings.Contains(s, "file39") {
		t.Fatalf("Home:\n%s", s)
	}
	if next, _ := j.update(&m, alt('j')); next != nil {
		t.Fatal("Alt+J did not close the errors view")
	}
}

// updateJobs hands key to the panel j directly, keeping m's snapshot.
func updateJobs(t *testing.T, m *model, j jobsModal, key tea.KeyPressMsg) (jobsModal, tea.Cmd) {
	t.Helper()
	next, cmd := j.update(m, key)
	jm, ok := next.(jobsModal)
	if !ok {
		t.Fatalf("%s closed the panel", key)
	}
	return jm, cmd
}

// A job that ends flashes in the strip until its timer, and the panes get its line back.
func TestFinishedJobFlashes(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	height := m.leftPane.height
	b := newBlocker()
	j, run := m.jobs.add(b.spec("job", filepath.Join(dir, "x")))
	done := startAsync(run)
	expectStarted(t, b, "job")
	m = send(t, m, tea.WindowSizeMsg{Width: m.width, Height: m.height})
	if m.leftPane.height != height-1 || m.bars().strip != 1 {
		t.Fatalf("with a job: pane height %d (was %d), strip %d", m.leftPane.height, height, m.bars().strip)
	}
	close(b.release)
	<-done
	cmd := m.syncJobs()
	if cmd == nil || !slices.Equal(m.jobFlashes, []int{j.id}) {
		t.Fatalf("no flash: %v", m.jobFlashes)
	}
	if strip := ansi.Strip(m.jobStripView(m.bars().strip)); !strings.Contains(strip, "✓ copy") || !strings.Contains(strip, "done") {
		t.Fatalf("strip %q", strip)
	}
	m = send(t, m, cmd())
	if len(m.jobFlashes) != 0 || m.bars().strip != 0 || m.leftPane.height != height {
		t.Fatalf("after the flash: %v, strip %d, pane height %d", m.jobFlashes, m.bars().strip, m.leftPane.height)
	}
	// A job seen only once it was over does not flash.
	_, run = m.jobs.add(b.spec("quick", filepath.Join(dir, "y")))
	run()
	if m.syncJobs(); len(m.jobFlashes) != 0 {
		t.Fatalf("flash of a job never seen running: %v", m.jobFlashes)
	}
}

// The strip and the panel fit any terminal: no line wider than it, no more lines.
func TestJobStripAndPanelFit(t *testing.T) {
	all := []string{"running", "paused", "queued", "held", "delete", "failed", "done"}
	for _, set := range [][]string{jobSets["one"], jobSets["three"], jobSets["six"], jobSets["flashes"]} {
		for width := 1; width <= 130; width += 3 {
			for _, height := range []int{3, 5, 8, 12, 24} {
				m := withJobs(goldenModel(t, width, height, fixtureHome(), "/home/user/projects", "/home/user/backup"), set...)
				for _, line := range strings.Split(m.jobStripView(m.bars().strip), "\n") {
					if w := ansi.StringWidth(line); w > width {
						t.Fatalf("%v on %dx%d: strip line of %d cells: %q", set, width, height, w, ansi.Strip(line))
					}
				}
				screen := m.render()
				if w, h := lipgloss.Width(screen), lipgloss.Height(screen); w > width || h > height {
					t.Fatalf("%v on %dx%d: screen %dx%d", set, width, height, w, h)
				}
				if got := lipgloss.Height(m.panesView()) + sum(m.barHeights()); got != height && m.leftPane.height > 0 {
					t.Fatalf("%v on %dx%d: panes and bars take %d lines", set, width, height, got)
				}
				m = withJobs(send(t, m, alt('j')), all...)
				screen = m.render()
				if w, h := lipgloss.Width(screen), lipgloss.Height(screen); w > width || h > height {
					t.Fatalf("panel on %dx%d: screen %dx%d", width, height, w, h)
				}
			}
		}
	}
}

func sum(xs []int) int {
	s := 0
	for _, x := range xs {
		s += x
	}
	return s
}

// The help screen and the palette list the jobs panel.
func TestJobsActionInHelpAndPalette(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	found := false
	for _, line := range m.helpLines(80) {
		if l := ansi.Strip(line); strings.Contains(l, "Alt+J") && strings.Contains(l, "Jobs panel") {
			found = true
		}
	}
	if !found {
		t.Error("the help screen does not list Alt+J")
	}
	if got := paletteNames(paletteOpen(t, m, "jobs")); len(got) == 0 || got[0] != "jobs" {
		t.Errorf("the palette finds %v for jobs", got)
	}
	m = paletteOpen(t, m, "jobs")
	if m = send(t, m, press(tea.KeyEnter)); fmt.Sprintf("%T", top(m)) != "main.jobsModal" {
		t.Errorf("the palette opened %T", top(m))
	}
}

func TestFormatJobFields(t *testing.T) {
	for _, c := range []struct {
		d    time.Duration
		want string
	}{{0, "0s"}, {-time.Second, "0s"}, {59 * time.Second, "59s"}, {61 * time.Second, "1m01s"}, {3*time.Hour + 5*time.Minute, "3h05m"}, {200 * time.Hour, "8d"}} {
		if got := formatDuration(c.d); got != c.want {
			t.Errorf("formatDuration(%v) = %q, want %q", c.d, got, c.want)
		}
	}
	for _, c := range []struct {
		rate float64
		want string
	}{{0, ""}, {512, "512 B/s"}, {42 << 20, "42 MB/s"}, {1.5 * (1 << 30), "1.5 GB/s"}} {
		if got := formatRate(c.rate); got != c.want {
			t.Errorf("formatRate(%v) = %q, want %q", c.rate, got, c.want)
		}
	}
}

// Titles, paths and errors of jobs are drawn inert.
func TestJobTextIsSafe(t *testing.T) {
	m := goldenModel(t, 100, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, alt('j'))
	evil := "\x1b]52;c;aGk=\x07\x1b[2J"
	in := fixtureJobs()["failed"]
	in.title, in.dest, in.errors = "Copy "+evil+" to /x", "/mnt/"+evil, []string{"a" + evil + ": no space"}
	in.state = jobRunning // Shown in the strip without a flash
	in.current = "cur" + evil
	m.jobList = []jobInfo{in}
	m.relayout()
	j := top(m).(jobsModal)
	for _, screen := range []string{m.render(), m.jobStripView(1), j.paneView(&m, 50, 20)} {
		if strings.Contains(screen, "\x1b]52") || strings.Contains(screen, "\x07") || strings.Contains(screen, "\x1b[2J") {
			t.Fatalf("raw escape drawn: %q", screen)
		}
	}
	in.state = jobFailed
	m.jobList = []jobInfo{in}
	j.errors = in.id
	if s := j.paneView(&m, 50, 20); strings.Contains(s, "\x1b]52") || !strings.Contains(ansi.Strip(s), "a?]52") {
		t.Fatalf("errors view: %q", ansi.Strip(s))
	}
}

// A summary of jobs none of which runs still shows their progress, and says they are
// paused; one of queued jobs only says how many wait.
func TestStripSummaryWithoutARunningJob(t *testing.T) {
	m := goldenModel(t, 100, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	all := fixtureJobs()
	more := all["paused"]
	more.id = 8
	m = withJobs(m, "paused", "held", "done", "failed")
	m.jobList = append(m.jobList, more)
	m.relayout()
	got := ansi.Strip(m.jobStripView(m.bars().strip))
	for _, want := range []string{"‖ 5 jobs · 2 paused, 1 held, 1 done, 1 failed (Alt+J)", "50%", "paused"} {
		if !strings.Contains(got, want) {
			t.Errorf("summary %q lacks %q", got, want)
		}
	}
	m = withJobs(m, "queued", "held", "queued", "queued")
	if got := strings.TrimSpace(ansi.Strip(m.jobStripView(m.bars().strip))); got != "‖ 4 jobs · 1 held, 3 queued" {
		t.Errorf("summary of waiting jobs %q", got)
	}
}

// Cancel goes by the manager, not the snapshot: a job the snapshot has as queued but that
// started since asks first, and one that still waits is cancelled at once.
func TestJobsPanelCancelAsksForAJobThatJustStarted(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	m.jobs.setLimit(1)
	b := newBlocker()
	first, run1 := m.jobs.add(b.spec("first", filepath.Join(dir, "a")))
	second, run2 := m.jobs.add(b.spec("second", filepath.Join(dir, "b")))
	m = send(t, m, alt('j')) // The snapshot: both queued, their paths not worked out yet
	if s := jobListed(t, m, first.id).state; s != jobQueued {
		t.Fatalf("snapshot %v", s)
	}
	done1, done2 := startAsync(run1), startAsync(run2)
	expectStarted(t, b, "first")

	j := top(m).(jobsModal)
	if note := m.cancelJob(jobListed(t, m, first.id)); note != "" {
		t.Fatalf("note %q", note)
	}
	if _, ok := top(m).(confirmModal); !ok || stateOfJob(t, m.jobs, first.id) != jobRunning {
		t.Fatalf("a started job: %T, %v", top(m), stateOfJob(t, m.jobs, first.id))
	}
	m.modals = m.modals[:len(m.modals)-1] // As n would
	if note := m.cancelJob(jobListed(t, m, second.id)); note != "" || top(m) != j {
		t.Fatalf("a waiting job: note %q, %T", note, top(m))
	}
	if s := stateOfJob(t, m.jobs, second.id); s != jobCancelled {
		t.Fatalf("waiting job %v", s)
	}
	close(b.release)
	<-done1
	<-done2
	if note := m.cancelJob(jobListed(t, m, first.id)); note != "This job is over" {
		t.Fatalf("over: %q", note)
	}
}

// When the job under the cursor ends, the cursor stays where it was, on the next job,
// instead of following it down to the finished ones.
func TestJobsPanelCursorStaysWhenItsJobEnds(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = withJobs(send(t, m, alt('j')), "running", "paused", "queued")
	j := top(m).(jobsModal).moveTo(&m, m.panelJobs(), 0)
	if j.id != 1 {
		t.Fatalf("cursor on %d", j.id)
	}
	ended := fixtureJobs()["running"]
	ended.state, ended.endedAt = jobDone, goldenNow()
	m.jobList[0] = ended
	jobs := m.panelJobs()
	if i := j.cursor(jobs); i != 0 || jobs[i].id != 2 {
		t.Fatalf("cursor at %d, on job %d", i, jobs[i].id)
	}
	// Moving puts it on the job there, and a finished job keeps the cursor once chosen.
	j = j.moveTo(&m, jobs, len(jobs)-1)
	if i := j.cursor(m.panelJobs()); m.panelJobs()[i].id != 1 {
		t.Fatalf("on %d", m.panelJobs()[i].id)
	}
}

// On the Linux console, the strip and the panel's hints stay in ASCII.
func TestJobsASCIIText(t *testing.T) {
	m := goldenModel(t, 50, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m.env.asciiOnly = true
	m = withJobs(send(t, m, alt('j')), "running", "failed")
	strip := ansi.Strip(m.jobStripView(m.bars().strip))
	if !strings.Contains(strip, "copy 3/10 -> ") || !strings.Contains(strip, "2 errors - Alt+J") {
		t.Fatalf("strip %q", strip)
	}
	j := top(m).(jobsModal)
	list := ansi.Strip(j.paneView(&m, 44, 20))
	j.errors = fixtureJobs()["failed"].id
	errs := ansi.Strip(j.paneView(&m, 40, 20))
	for _, s := range []string{strip, list, errs} {
		if strings.ContainsAny(s, "⏎→—↑↓") {
			t.Errorf("not ASCII: %q", s)
		}
	}
	if !strings.Contains(list, "[Enter]errors") || !strings.Contains(errs, "Up/Down") {
		t.Errorf("hints: %q / %q", list, errs)
	}
}

// A trash job is "trash", without a destination: each item goes to its own filesystem's
// trash.
func TestJobStripTrash(t *testing.T) {
	m := goldenModel(t, 100, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = withJobs(m)
	m.jobList = []jobInfo{{id: 9, kind: jobTrash, title: "Trash 2 items in /home/user/tmp", dest: "/home/user/tmp",
		state: jobRunning, files: 1, totalFiles: 2}}
	m.relayout()
	got := strings.TrimSpace(ansi.Strip(m.jobStripView(m.bars().strip)))
	if !strings.HasPrefix(got, "⟳ trash 1/2  ") || strings.Contains(got, "→") || strings.Contains(got, "tmp") {
		t.Fatalf("strip %q", got)
	}
}
