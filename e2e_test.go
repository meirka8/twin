package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/exp/golden"
	"github.com/charmbracelet/x/exp/teatest/v2"
)

// End-to-end flows: Twin runs in a real Bubble Tea program (teatest), keys go in as a
// terminal would send them, and the commands run on the program's goroutines, as in use.
// Each flow waits for what a step should lead to, and compares the last frame with a
// golden file.

// e2eTimeout bounds every wait of a flow; the race detector slows the program down.
const e2eTimeout = 10 * time.Second

// probe runs a model in the program and reports what each message did to it, so that a
// flow can wait for a step to finish. The report is taken in Update, on the program's
// goroutine, and only strings leave it, through a channel.
type probe struct {
	m      model
	states chan<- probeReport
}

// probeReport is what the probed model looked like after a message.
type probeReport struct {
	state string // See probeState
	frame string
}

// probeBuffer is how many reports the program can send before a flow reads them; Update
// blocks on a full channel, and no flow comes near it.
const probeBuffer = 4096

// probeState sums up m for the conditions of a flow: for each pane, its directory, the
// number of the listing it shows (each reload counts), its entries, the entry under the
// cursor and how many are selected; then how many modals are open.
func probeState(m model) string {
	describe := func(p pane) string {
		f, _ := p.cursorFile()
		return fmt.Sprintf("%s#%d [%s] on %s, %d selected",
			filepath.Base(p.path), p.shownSeq, names(p.files), f.Name, len(p.selected))
	}
	return fmt.Sprintf("left %s | right %s | modals %d", describe(m.leftPane), describe(m.rightPane), len(m.modals))
}

func (p probe) Init() tea.Cmd { return p.m.Init() }

func (p probe) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	next, cmd := p.m.Update(msg)
	p.m = next.(model)
	p.states <- probeReport{state: probeState(p.m), frame: frame(p.m)}
	return p, cmd
}

func (p probe) View() tea.View { return p.m.View() }

// startProgram runs m in a teatest program on a width×height terminal, and returns the
// reports of its probe.
func startProgram(t *testing.T, m model, width, height int) (*teatest.TestModel, <-chan probeReport) {
	t.Helper()
	states := make(chan probeReport, probeBuffer)
	tm := teatest.NewTestModel(t, probe{m: m, states: states}, teatest.WithInitialTermSize(width, height))
	t.Cleanup(func() {
		if err := tm.Quit(); err != nil {
			t.Logf("quitting the program: %v", err)
		}
	})
	return tm, states
}

// waitState waits until the program reports the state want (see probeState), and returns
// the frame it reported with it.
func waitState(t *testing.T, states <-chan probeReport, want string) string {
	t.Helper()
	timeout := time.After(e2eTimeout)
	var last probeReport
	for {
		select {
		case r := <-states:
			if r.state == want {
				return r.frame
			}
			last = r
		case <-timeout:
			t.Fatalf("waited for state\n%s\ngot\n%s\nlast frame:\n%s", want, last.state, last.frame)
		}
	}
}

// finalFrame quits the program and returns its last frame.
func finalFrame(t *testing.T, tm *teatest.TestModel) string {
	t.Helper()
	if err := tm.Quit(); err != nil {
		t.Fatal(err)
	}
	return frame(tm.FinalModel(t, teatest.WithFinalTimeout(e2eTimeout)).(probe).m)
}

func TestE2EEnterDirectoryAndBack(t *testing.T) {
	m := newModel("", "")
	m.now = goldenNow
	src := fixtureHome()
	m.leftPane, m.rightPane = newPane(0, src, "/home/user/projects"), newPane(1, src, "/home/user/backup")
	m.leftPane.active = true
	tm, states := startProgram(t, m, 80, 24)

	const listing = "[.. docs locked src go.mod notes.txt Привет мир.md שלום עולם.txt 日本語のファイル.txt 🎉 party plan.md]"
	const right = " | right backup#0 [.. 2025 notes.txt] on .., 0 selected | modals 0"
	waitState(t, states, "left projects#0 "+listing+" on .., 0 selected"+right)

	tm.Send(press(tea.KeyDown))
	tm.Send(press(tea.KeyEnter))
	waitState(t, states, "left docs#1 [.. readme.md] on .., 0 selected"+right)

	tm.Send(press(tea.KeyEnter)) // On "..": back, with the cursor on the directory left
	waitState(t, states, "left projects#2 "+listing+" on docs, 0 selected"+right)

	golden.RequireEqual(t, finalFrame(t, tm))
}

func TestE2ECopyConflictAnsweredNo(t *testing.T) {
	base := longTempDir(t)
	mkdirs(t, base, "src", "dst")
	srcDir, dstDir := filepath.Join(base, "src"), filepath.Join(base, "dst")
	writeFiles(t, srcDir, "new", "a", "b")
	writeFiles(t, dstDir, "old", "b")
	fixLocal(t, base)
	m := newModel(srcDir, dstDir)
	m.now = goldenNow
	m.keyClock = steppingClock() // The keys answer the conflict dialog without waiting
	m.home = filepath.Dir(base)  // The headers start at "~", wherever the temporary directory is
	tm, states := startProgram(t, m, 84, 28)
	waitState(t, states, "left src#0 [.. a b] on .., 0 selected | right dst#0 [.. b] on .., 0 selected | modals 0")

	tm.Send(press(tea.KeyDown))
	tm.Send(press(tea.KeyInsert)) // Selects a, moves to b
	tm.Send(press(tea.KeyInsert)) // Selects b
	waitState(t, states, "left src#0 [.. a b] on b, 2 selected | right dst#0 [.. b] on .., 0 selected | modals 0")
	tm.Send(alt('c'))
	screen := waitState(t, states, "left src#0 [.. a b] on b, 0 selected | right dst#0 [.. b] on .., 0 selected | modals 1")
	if !strings.Contains(screen, "b exists: o overwrite") {
		t.Fatalf("the conflict prompt is not in the status bar:\n%s", screen)
	}

	tm.Send(key('n')) // Keep the old b; a has no conflict and is copied
	// Both panes reload after the copy: the left one too, though nothing changed in it.
	waitState(t, states, "left src#1 [.. a b] on b, 0 selected | right dst#1 [.. a b] on .., 0 selected | modals 0")
	if got := readFile(t, filepath.Join(dstDir, "b")); got != "old" {
		t.Errorf("b overwritten with %q", got)
	}
	if got := readFile(t, filepath.Join(dstDir, "a")); got != "new" {
		t.Errorf("a copied as %q", got)
	}

	golden.RequireEqual(t, finalFrame(t, tm))
}

func TestE2EQuitKeyEndsTheProgram(t *testing.T) {
	m := newModel("", "")
	m.now = goldenNow
	src := fixtureHome()
	m.leftPane, m.rightPane = newPane(0, src, "/home/user/backup"), newPane(1, src, "/home/user/backup")
	m.leftPane.active = true
	tm, states := startProgram(t, m, 80, 24)
	const pane = "backup#0 [.. 2025 notes.txt] on .., 0 selected"
	waitState(t, states, "left "+pane+" | right "+pane+" | modals 0")

	tm.Send(alt('q'))
	final := tm.FinalModel(t, teatest.WithFinalTimeout(e2eTimeout)).(probe).m // Returns once the program ends
	if !final.quitting {
		t.Fatal("the program ended without quitting")
	}
	golden.RequireEqual(t, frame(final))
}

// ":" opens the command line; a plain cd moves the pane, in the program, with no shell.
func TestE2ECommandLineCd(t *testing.T) {
	base := longTempDir(t)
	mkdirs(t, base, "work", "work/sub")
	work := filepath.Join(base, "work")
	writeFiles(t, filepath.Join(work, "sub"), "x", "inside")
	fixLocal(t, base)
	m := newModel(work, work)
	m.now = goldenNow
	m.home = filepath.Dir(base) // The headers start at "~", wherever the temporary directory is
	tm, states := startProgram(t, m, 84, 28)
	const right = " | right work#0 [.. sub] on .., 0 selected"
	waitState(t, states, "left work#0 [.. sub] on .., 0 selected"+right+" | modals 0")

	tm.Send(key(':'))
	for _, r := range "cd sub" {
		tm.Send(key(r))
	}
	waitState(t, states, "left work#0 [.. sub] on .., 0 selected"+right+" | modals 1")
	tm.Send(press(tea.KeyEnter))
	waitState(t, states, "left sub#1 [.. inside] on .., 0 selected"+right+" | modals 0")

	golden.RequireEqual(t, finalFrame(t, tm))
}
