package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/exp/golden"
)

// syncKeys runs Synchronize Directories from the palette and drives the scan to its end.
func syncKeys(t *testing.T, m model) model {
	t.Helper()
	m = send(t, m, tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	m = typeText(t, m, "synchronize directories")
	next, cmd := m.Update(press(tea.KeyEnter))
	return driveKeepingNotice(t, next.(model), cmd)
}

// driveKeepingNotice is drive, except that the notice set on the way does not expire, so
// a test can read it.
func driveKeepingNotice(t *testing.T, m model, cmd tea.Cmd) model {
	t.Helper()
	r := newJobRunner(t, m)
	r.start(cmd)
	for r.pending > 0 {
		var msg tea.Msg
		select {
		case msg = <-r.msgs:
		case <-time.After(10 * time.Second):
			t.Fatal("no message in 10 s")
		}
		r.pending--
		switch msg := msg.(type) {
		case nil, noticeExpiredMsg:
		case tea.BatchMsg:
			for _, c := range msg {
				r.start(c)
			}
		default:
			r.send(msg)
		}
	}
	r.wg.Wait()
	return r.m
}

// syncPlanOf is the plan on top of m.
func syncPlanOf(t *testing.T, m model) syncModal {
	t.Helper()
	sm, ok := top(m).(syncModal)
	if !ok {
		t.Fatalf("no plan, got %T (notice %q, log %v)", top(m), m.notice, m.errLog)
	}
	return sm
}

// syncSample makes two trees with an entry of each kind the plan shows.
func syncSample(t *testing.T, base string) (left, right string) {
	t.Helper()
	mkdirs(t, base, "left", "right")
	left, right = filepath.Join(base, "left"), filepath.Join(base, "right")
	writeFiles(t, left, "same", "same.txt")
	writeFiles(t, right, "same", "same.txt")
	mkdirs(t, left, "docs/old", "photos")
	mkdirs(t, right, "docs")
	writeFiles(t, filepath.Join(left, "docs"), "the newer report", "report — отчёт.txt")
	writeFiles(t, filepath.Join(right, "docs"), "old report", "report — отчёт.txt")
	writeFiles(t, filepath.Join(left, "docs", "old"), strings.Repeat("x", 3000), "a", "b")
	writeFiles(t, filepath.Join(left, "photos"), "jpeg", "trip.jpg")
	writeFiles(t, filepath.Join(right, "docs"), "only here", "notes.md")
	writeFiles(t, left, "aaaa", "sizes.txt")
	writeFiles(t, right, "bbbbbbbb", "sizes.txt")
	writeFiles(t, right, "zzz", "zzz-right-only.txt")
	return left, right
}

// fixSample gives the sample its fixed times, the left report an hour newer.
func fixSample(t *testing.T, base, left string) {
	t.Helper()
	fixLocal(t, base)
	newer := goldenTime.Add(time.Hour)
	if err := os.Chtimes(filepath.Join(left, "docs", "report — отчёт.txt"), newer, newer); err != nil {
		t.Fatal(err)
	}
}

func TestSyncFromThePalette(t *testing.T) {
	trash := homeTrash(t)
	left, right := syncSample(t, t.TempDir())
	fixSample(t, filepath.Dir(left), left)
	m := syncKeys(t, newTestModel(t, left, right))
	sm := syncPlanOf(t, m)
	if n := len(sm.rows()); n != 6 { // Every entry but same.txt
		t.Fatalf("%d rows: %v", n, states(sm.scan))
	}

	// Down to sizes.txt (rows: docs/notes.md, docs/old/, docs/report, photos/, sizes.txt,
	// zzz-right-only.txt): copy it right, explicitly over a file that is not older; trash
	// the right-only file instead of copying it; skip the photos.
	m = send(t, m, press(tea.KeyEnd))
	m = send(t, m, key('d'))
	m = send(t, m, press(tea.KeyUp))
	m = send(t, m, press(tea.KeyRight))
	m = send(t, m, press(tea.KeyUp))
	m = send(t, m, key('s'))
	m = send(t, m, press(tea.KeyEnter))
	sm = syncPlanOf(t, m)
	if !sm.confirm || !strings.HasPrefix(sm.confirmLine(unicodeSyncGlyphs), "Run? [y] Yes  [n] Back · 1 over files that are not older · ") || !strings.HasSuffix(sm.confirmLine(unicodeSyncGlyphs), "trash 1?") {
		t.Fatalf("confirm %v: %q", sm.confirm, sm.confirmLine(unicodeSyncGlyphs))
	}
	next, cmd := m.Update(key('y'))
	m = driveKeepingNotice(t, next.(model), cmd)
	if top(m) != nil || len(m.errLog) != 0 {
		t.Fatalf("%T open, log %v", top(m), m.errLog)
	}
	for path, want := range map[string]string{
		filepath.Join(right, "docs", "report — отчёт.txt"): "the newer report",
		filepath.Join(right, "docs", "old", "a"):           strings.Repeat("x", 3000),
		filepath.Join(left, "docs", "notes.md"):            "only here",
		filepath.Join(right, "sizes.txt"):                  "aaaa",
	} {
		if got := readFile(t, path); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	assertGone(t, filepath.Join(right, "photos"))
	assertGone(t, filepath.Join(right, "zzz-right-only.txt"))
	inTrash(t, trash, "zzz-right-only.txt")
	if !strings.Contains(m.notice, "4 copied, 1 trashed") {
		t.Errorf("notice %q", m.notice)
	}
	// Undo puts the trashed file back.
	if e, ok := m.undo.last(); !ok || e.kind != undoTrash {
		t.Errorf("undo entry %+v", e)
	}
}

func TestSyncModalKeys(t *testing.T) {
	left, right := syncSample(t, t.TempDir())
	fixSample(t, filepath.Dir(left), left)
	m := syncKeys(t, newTestModel(t, left, right))

	// The groups: the same entries shown, then the one-sided ones hidden.
	m = send(t, m, key('1'))
	if n := len(syncPlanOf(t, m).rows()); n != 7 {
		t.Errorf("%d rows with the same shown", n)
	}
	m = send(t, m, key('3'))
	if n := len(syncPlanOf(t, m).rows()); n != 3 {
		t.Errorf("%d rows with one-sided hidden", n)
	}
	m = send(t, m, key('1'))
	m = send(t, m, key('3'))

	// A choice the entry cannot take says why and changes nothing.
	m = send(t, m, press(tea.KeyHome)) // docs/notes.md, only on the right
	m = send(t, m, press(tea.KeyRight))
	if sm := syncPlanOf(t, m); sm.note == "" || len(sm.actions) != 0 {
		t.Errorf("note %q, actions %v", sm.note, sm.actions)
	}
	// Space puts the default back.
	m = send(t, m, key('d'))
	m = send(t, m, key(' '))
	if sm := syncPlanOf(t, m); len(sm.actions) != 0 {
		t.Errorf("actions %v after Space", sm.actions)
	}
	// Enter, then anything but y, runs nothing; Esc closes.
	m = send(t, m, press(tea.KeyEnter))
	m = send(t, m, key('n'))
	if sm := syncPlanOf(t, m); sm.confirm || m.jobs.activeCount() != 0 {
		t.Error("ran without a y")
	}
	m = send(t, m, press(tea.KeyEscape))
	if top(m) != nil {
		t.Errorf("%T still open", top(m))
	}
	if readFile(t, filepath.Join(right, "docs", "report — отчёт.txt")) != "old report" {
		t.Error("something was synced")
	}
}

// The plan comes from a result: keys typed as it appears do not answer it.
func TestSyncPlanWaitsForAQuietSpell(t *testing.T) {
	left, right := syncSample(t, t.TempDir())
	m := newTestModel(t, left, right)
	now := goldenNow()
	m.keyClock = func() time.Time { return now }
	m = syncKeys(t, m)
	m = send(t, m, press(tea.KeyEnter))
	m = send(t, m, key('y'))
	if sm := syncPlanOf(t, m); sm.confirm || m.jobs.activeCount() != 0 {
		t.Error("keys typed on answered the plan")
	}
}

func TestSyncRefusals(t *testing.T) {
	dir := t.TempDir()
	mkdirs(t, dir, "in")
	for _, tt := range []struct {
		name        string
		left, right string
		want        string
	}{
		{"same folder", dir, dir, "same directory"},
		{"nested", dir, filepath.Join(dir, "in"), "inside the other"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := syncKeys(t, newTestModel(t, tt.left, tt.right))
			if top(m) != nil || !strings.Contains(m.notice, tt.want) || len(m.jobs.list()) != 0 {
				t.Errorf("%T open, notice %q, jobs %v", top(m), m.notice, m.jobs.list())
			}
		})
	}
	t.Run("other source", func(t *testing.T) {
		m := newTestModel(t, dir, filepath.Join(dir, "in"))
		m.rightPane.source = newFixtureFS(map[string]string{"/x/a": ""})
		m = syncKeys(t, m)
		if len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "local filesystem only") {
			t.Errorf("log %v", m.errLog)
		}
	})
	t.Run("no differences", func(t *testing.T) {
		left, right := syncTrees(t)
		writeAt(t, filepath.Join(left, "a"), "a", goldenTime)
		writeAt(t, filepath.Join(right, "a"), "a", goldenTime)
		m := syncKeys(t, newTestModel(t, left, right))
		if top(m) != nil || !strings.Contains(m.notice, "no differences") {
			t.Errorf("%T open, notice %q", top(m), m.notice)
		}
	})
}

// The scan is a job: it shows in the jobs, and a second one waits for none.
func TestSyncScanIsOneJob(t *testing.T) {
	left, right := syncSample(t, t.TempDir())
	m := newTestModel(t, left, right)
	m = send(t, m, tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	m = typeText(t, m, "synchronize directories")
	m, run := hold(t, m, press(tea.KeyEnter))
	if in := m.jobs.list(); len(in) != 1 || in[0].kind != jobScan {
		t.Fatalf("jobs %+v", in)
	}
	m = send(t, m, tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	m = typeText(t, m, "synchronize directories")
	m = sendKeepingNotice(t, m, press(tea.KeyEnter))
	if !strings.Contains(m.notice, "Already scanning") || len(m.jobs.list()) != 1 {
		t.Errorf("notice %q, %d jobs", m.notice, len(m.jobs.list()))
	}
	m = drive(t, m, run)
	syncPlanOf(t, m)
}

func TestGoldenSync(t *testing.T) {
	for _, tt := range []struct {
		name          string
		width, height int
		keys          []tea.Msg
		ascii         bool
	}{
		{name: "sync_plan_80", width: 80, height: 24},
		{name: "sync_plan_120", width: 120, height: 30, keys: []tea.Msg{key('1'), press(tea.KeyDown), key('d')}},
		{name: "sync_plan_narrow", width: 50, height: 20},
		{name: "sync_plan_confirm", width: 80, height: 24, keys: []tea.Msg{press(tea.KeyEnd), press(tea.KeyUp), press(tea.KeyRight), press(tea.KeyEnter)}},
		{name: "sync_plan_ascii", width: 80, height: 24, ascii: true},
		{name: "sync_plan_short", width: 80, height: 8, keys: []tea.Msg{press(tea.KeyEnd), press(tea.KeyUp), press(tea.KeyRight), press(tea.KeyEnter)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			base := longTempDir(t)
			left, _ := syncSample(t, base)
			fixSample(t, base, left)
			m := newTestModel(t, left, filepath.Join(base, "right"))
			m.home = filepath.Dir(base)
			m.env.asciiOnly = tt.ascii
			m = send(t, m, tea.WindowSizeMsg{Width: tt.width, Height: tt.height})
			m = syncKeys(t, m)
			for _, k := range tt.keys {
				m = send(t, m, k)
			}
			syncPlanOf(t, m)
			golden.RequireEqual(t, frame(m))
		})
	}
}

// c in the plan scans again with the contents, and the new plan says so; while a scan
// runs, c keeps the plan open.
func TestSyncContentsFromThePlan(t *testing.T) {
	left, right := syncSample(t, t.TempDir())
	fixSample(t, filepath.Dir(left), left)
	m := syncKeys(t, newTestModel(t, left, right))
	if syncPlanOf(t, m).scan.content {
		t.Fatal("contents compared unasked")
	}
	next, cmd := m.Update(key('c'))
	m = driveKeepingNotice(t, next.(model), cmd)
	sm := syncPlanOf(t, m)
	if !sm.scan.content || !strings.Contains(sm.filterLine(), "contents compared") {
		t.Fatalf("content %v, %q", sm.scan.content, sm.filterLine())
	}
	if e := entryAt(t, sm.scan, "sizes.txt"); e.state != syncDiffers {
		t.Errorf("sizes.txt: %d", e.state)
	}
	m = send(t, m, key('c'))
	if syncPlanOf(t, m).note == "" {
		t.Error("no note on a second c")
	}

	// A scan running: c says so, and the plan stays.
	m = send(t, m, press(tea.KeyEscape))
	m = syncKeys(t, m)
	// The job manager is a pointer every copy of the model shares: the scan added through
	// this copy is the one the next key sees running. Its command is never run, so it stays
	// queued and touches nothing.
	if m.startScan(left, right, fileID{}, fileID{}, false) == nil { // Added, never run
		t.Fatal("no scan started")
	}
	m = send(t, m, key('c'))
	if sm := syncPlanOf(t, m); !strings.Contains(sm.note, "Already scanning") {
		t.Errorf("note %q", sm.note)
	}
}

// A scan whose top cannot be read says so, and opens nothing.
func TestSyncScanOfAnUnreadableTop(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads anything")
	}
	left, right := syncSample(t, t.TempDir())
	m := newTestModel(t, left, right)
	if err := os.Chmod(left, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(left, 0o755) })
	m = syncKeys(t, m)
	if top(m) != nil || len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "permission denied") {
		t.Errorf("%T open, log %v", top(m), m.errLog)
	}
}

// A plan that arrives under another dialog waits below it, and once uncovered takes no key
// before a quiet spell.
func TestSyncPlanUnderAnotherDialog(t *testing.T) {
	left, right := syncSample(t, t.TempDir())
	m := newTestModel(t, left, right)
	now := goldenNow()
	m.keyClock = func() time.Time { return now }
	m = send(t, m, tea.KeyPressMsg{Code: 'p', Mod: tea.ModCtrl})
	m = typeText(t, m, "synchronize directories")
	m, run := hold(t, m, press(tea.KeyEnter))
	m = send(t, m, alt('j')) // The jobs panel, open as the scan ends
	m = drive(t, m, run)
	if _, ok := top(m).(jobsModal); !ok || len(m.modals) != 2 {
		t.Fatalf("top %T, %d modals", top(m), len(m.modals))
	}
	m = send(t, m, press(tea.KeyEscape)) // Closes the panel: the plan comes on top
	m = send(t, m, press(tea.KeyEnter))
	if syncPlanOf(t, m).confirm {
		t.Fatal("Enter right after it came on top answered it")
	}
	now = now.Add(time.Second)
	m = send(t, m, press(tea.KeyEnter))
	if !syncPlanOf(t, m).confirm {
		t.Error("Enter after a quiet spell did nothing")
	}
}

// Contents that could not be compared are said in a notice when the plan opens.
func TestSyncNoticeOfContentsNotCompared(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	scan := syncScan{left: "/l", right: "/r", content: true, notCompared: 2,
		entries: []syncEntry{{rel: "x", state: syncDiffers, action: syncSkip}}}
	m = sendKeepingNotice(t, m, syncScannedMsg{scan: scan})
	syncPlanOf(t, m)
	if !strings.Contains(m.notice, "contents of 2 files not compared") {
		t.Errorf("notice %q", m.notice)
	}
}

// The job strip names both trees of a sync and of its scan.
func TestSyncJobNamesBothTrees(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	for _, kind := range []jobKind{jobScan, jobSync} {
		row := m.jobRow(jobInfo{kind: kind, from: "/a/left", dest: "/b/right", state: jobRunning})
		if row.where != "/a/left ⇄ /b/right" {
			t.Errorf("%v: %q", kind, row.where)
		}
	}
}

// After a run, the panes on either tree are read again: one on a top, and one on a folder
// below the other top.
func TestSyncDoneReloadsThePanes(t *testing.T) {
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(right, "from-right"), "r", goldenTime)
	writeAt(t, filepath.Join(left, "sub", "from-left"), "l", goldenTime)
	mkdirs(t, right, "sub")
	m := newTestModel(t, left, filepath.Join(right, "sub"))
	s := scan(t, left, right, false)
	ops := syncOps(s.entries, func(i int) syncAction { return s.entries[i].action }, func(int) bool { return true })
	m = drive(t, m, m.startJob(syncJob(syncRun{left: left, right: right, leftID: s.leftID, rightID: s.rightID, ops: ops})))
	has := func(p pane, name string) bool {
		return slices.ContainsFunc(p.all, func(f file) bool { return f.Name == name })
	}
	if !has(m.leftPane, "from-right") || !has(m.rightPane, "from-left") {
		t.Errorf("left %v, right %v", m.leftPane.all, m.rightPane.all)
	}
}
