package twin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// TestMain points XDG_DATA_HOME at a temporary directory for the whole test binary, on the
// filesystem of t.TempDir(), so that a test that trashes without homeTrash never reaches
// the user's trash, nor makes a .Trash-$uid at the top of the temporary filesystem.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 { // Before the roles by environment, which these processes inherit too
		switch os.Args[1] {
		case fakeTerminalArg: // A terminal emulator (terminal_host_test.go)
			os.Exit(fakeTerminal(os.Args[2:]))
		case fakeHostedArg: // A program run in one
			os.Exit(fakeHosted(os.Args[2:]))
		}
	}
	ChildMain(TerminalRole)                          // The Markdown renderer, and the trampoline
	terminalRole.Store(false)                        // The tests are neither twin-fm nor twin-gui: one says when it is
	if path := os.Getenv(muxReportEnv); path != "" { // Re-executed in a tmux pane
		os.Exit(reportMux(path))
	}
	if os.Getenv(fakeSSHEnv) == "1" { // Re-executed as ssh by an SFTP test (sftp_fake_test.go)
		os.Exit(fakeSSH())
	}
	if os.Getenv(fake7zEnv) == "1" { // Re-executed as 7-Zip by a 7z test (archive_7z_test.go)
		os.Exit(fake7z())
	}
	if mode := os.Getenv(fakePluginEnv); mode != "" { // Re-executed as a plugin (plugin_test.go)
		os.Exit(fakePlugin(mode))
	}
	// No test starts a real terminal emulator: only one named by an absolute path, the fake.
	terminalLook = func(name string) (string, error) {
		if !filepath.IsAbs(name) {
			return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
		}
		return exec.LookPath(name)
	}
	_ = os.Unsetenv("TERMINAL")
	// Markdown renders in this process: the tests' frames never wait for a child. One test
	// runs the real child (TestMarkdownChild).
	renderMarkdownFunc = renderInProcess
	data, err := os.MkdirTemp("", "twin-test-data-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if err := os.Setenv("XDG_DATA_HOME", data); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	// No test depends on fd or rg being installed: those that run them stub them.
	lookTool = func(string) (string, error) { return "", exec.ErrNotFound }
	// Highlighting never runs out of time on a slow machine (or under -race): a frame does
	// not depend on it. The tests of the budget set their own.
	highlightBudget = time.Minute
	// No test finds the tmux or zellij it may run in, let alone splits it: those that
	// split give their model a probe of their own.
	newMuxProbe = noMuxProbe
	// No test runs lsblk, udisksctl or umount: those that list or unmount drives stub them.
	runDriveTool = func(context.Context, []string) ([]byte, string, error) { return nil, "", exec.ErrNotFound }
	processUmask = 0o022 // Imported modes are the same whatever the machine's umask
	code := m.Run()
	_ = removeTree(data)
	os.Exit(code)
}

// inTrash fails unless trash holds name in files/ with its .trashinfo, and returns what the
// .trashinfo says.
func inTrash(t *testing.T, trash, name string) string {
	t.Helper()
	if _, err := os.Lstat(filepath.Join(trash, "files", name)); err != nil {
		t.Fatalf("%s not in the trash: %v", name, err)
	}
	return readFile(t, filepath.Join(trash, "info", name+".trashinfo"))
}

// trashFixture is a directory of the home trash's filesystem, with its symlinks resolved,
// holding files named names, and a model with both panes on it, the cursor on the first.
func trashFixture(t *testing.T, names ...string) (trash, dir string, m model) {
	t.Helper()
	trash = homeTrash(t)
	dir = realDir(t, t.TempDir())
	writeFiles(t, dir, "data", names...)
	m = cursorTo(t, newTestModel(t, dir, dir), names[0])
	return trash, dir, m
}

func TestTrashKeysTrashWithoutAsking(t *testing.T) {
	for _, k := range []tea.KeyPressMsg{trashKey, press(tea.KeyDelete)} {
		t.Run(k.String(), func(t *testing.T) {
			trash, dir, m := trashFixture(t, "a", "b")
			m = send(t, m, k)
			if top(m) != nil || len(m.errLog) != 0 {
				t.Fatalf("%T opened, log %+v", top(m), m.errLog)
			}
			assertGone(t, filepath.Join(dir, "a"))
			if info := inTrash(t, trash, "a"); !strings.Contains(info, "\nPath="+encodeTrashPath(filepath.Join(dir, "a"))+"\n") {
				t.Errorf(".trashinfo:\n%s", info)
			}
			if names(m.leftPane.files) != ".. b" || cursorName(t, m.leftPane) != "b" {
				t.Errorf("pane %q, cursor on %s", names(m.leftPane.files), cursorName(t, m.leftPane))
			}
			if got := lastTrashed(m); len(got) != 1 || got[0].originalPath != filepath.Join(dir, "a") {
				t.Errorf("last trash %+v", got)
			}
			if in := m.jobs.list(); len(in) != 1 || in[0].kind != jobTrash || in[0].state != jobDone {
				t.Errorf("jobs %+v", in)
			}
		})
	}
}

// A symlink is trashed as the link: what it points to stays.
func TestTrashKeyTrashesTheLinkNotItsTarget(t *testing.T) {
	trash := homeTrash(t)
	dir, target := realDir(t, t.TempDir()), t.TempDir()
	writeFiles(t, target, "keep", "inside")
	if err := os.Symlink(target, filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	m := send(t, cursorTo(t, newTestModel(t, dir, dir), "link"), trashKey)
	if st, err := os.Lstat(filepath.Join(trash, "files", "link")); err != nil || st.Mode()&fs.ModeSymlink == 0 {
		t.Fatalf("link in the trash: %v, %v", st, err)
	}
	if readFile(t, filepath.Join(target, "inside")) != "keep" || len(m.errLog) != 0 {
		t.Errorf("target touched, log %+v", m.errLog)
	}
}

// selectAll selects every entry of the left pane.
func selectAll(m model) model {
	for i := range m.leftPane.files {
		m.leftPane.cursor = i
		m.leftPane.toggleSelection()
	}
	return m
}

func TestTrashAsksOnlyForALargeBatch(t *testing.T) {
	var names []string
	for i := range trashAskAbove + 1 {
		names = append(names, fmt.Sprintf("f%03d", i))
	}

	// trashAskAbove items go at once.
	trash, dir, m := trashFixture(t, names[:trashAskAbove]...)
	if m = send(t, selectAll(m), trashKey); top(m) != nil {
		t.Fatalf("%T opened for %d items", top(m), trashAskAbove)
	}
	if entries, _ := os.ReadDir(filepath.Join(trash, "files")); len(entries) != trashAskAbove {
		t.Fatalf("%d in the trash", len(entries))
	}

	// One more asks; n keeps them all, and the selection.
	writeFiles(t, dir, "data", names...)
	m = selectAll(reload(t, m, ""))
	m = send(t, m, trashKey)
	c, ok := top(m).(confirmModal)
	if want := fmt.Sprintf("Move %d items to the trash?", trashAskAbove+1); !ok || c.prompt != want {
		t.Fatalf("asked %#v, want %q", top(m), want)
	}
	if m = send(t, m, key('n')); len(m.leftPane.selected) != trashAskAbove+1 {
		t.Fatalf("selection after n: %d", len(m.leftPane.selected))
	}
	if entries, _ := os.ReadDir(dir); len(entries) != trashAskAbove+1 {
		t.Fatalf("%d left after n", len(entries))
	}

	// y trashes them.
	m = send(t, send(t, m, trashKey), key('y'))
	if entries, _ := os.ReadDir(dir); len(entries) != 0 || len(m.leftPane.selected) != 0 || len(m.errLog) != 0 {
		t.Fatalf("%d left, selection %d, log %+v", len(entries), len(m.leftPane.selected), m.errLog)
	}
	if got := lastTrashed(m); len(got) != trashAskAbove+1 {
		t.Errorf("last trash holds %d", len(got))
	}
}

func TestShiftF8DeletesForGoodAfterAsking(t *testing.T) {
	for _, k := range []tea.KeyPressMsg{delKey, {Code: tea.KeyDelete, Mod: tea.ModShift}} {
		t.Run(k.String(), func(t *testing.T) {
			trash := homeTrash(t)
			dir := t.TempDir()
			mkdirs(t, dir, "d/sub")
			writeFiles(t, dir, "data", "f")
			m := cursorTo(t, newTestModel(t, dir, dir), "d")
			m = send(t, m, k)
			if c, ok := top(m).(confirmModal); !ok || c.prompt != "Delete folder d and everything in it?" {
				t.Fatalf("asked %#v", top(m))
			}
			m = send(t, m, key('n'))
			if _, err := os.Stat(filepath.Join(dir, "d", "sub")); err != nil {
				t.Fatalf("n deleted: %v", err)
			}
			m = send(t, send(t, m, k), key('y'))
			assertGone(t, filepath.Join(dir, "d"))
			assertGone(t, trash) // Not trashed
			if readFile(t, filepath.Join(dir, "f")) != "data" || len(m.errLog) != 0 {
				t.Errorf("log %+v", m.errLog)
			}
		})
	}
}

// noTrashFor makes the trash refuse the files named, as a filesystem without a usable trash
// does (a rename into it crosses devices).
func noTrashFor(t *testing.T, names ...string) {
	t.Helper()
	var real func(int, string, int, string, uint) error
	real = stubRename(t, func(olddirfd int, oldpath string, newdirfd int, newpath string, flags uint) error {
		for _, n := range names {
			if filepath.Base(oldpath) == n {
				return syscall.EXDEV
			}
		}
		return real(olddirfd, oldpath, newdirfd, newpath, flags)
	})
}

// fakeKeyClock gives m a key clock that stands still until advance moves it.
func fakeKeyClock(m *model) (advance func(d time.Duration)) {
	now := time.Date(2026, 3, 14, 15, 9, 26, 0, time.UTC)
	m.keyClock = func() time.Time { return now }
	return func(d time.Duration) { now = now.Add(d) }
}

// assertKept fails unless each of names is still in dir.
func assertKept(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, n := range names {
		if _, err := os.Lstat(filepath.Join(dir, n)); err != nil {
			t.Errorf("%s: %v", n, err)
		}
	}
}

func TestNoTrashOffersAPermanentDeleteOfExactlyThose(t *testing.T) {
	trash, dir, m := trashFixture(t, "a", "b", "c", "d")
	advance := fakeKeyClock(&m)
	mkdirs(t, dir, "e")
	noTrashFor(t, "b", "c", "e")
	m = reload(t, m, "")
	for _, name := range []string{"a", "b", "c", "e"} { // Not d
		m = send(t, cursorTo(t, m, name), press(tea.KeyInsert))
	}
	m = send(t, m, trashKey)
	c, ok := top(m).(asyncConfirm)
	if !ok {
		t.Fatalf("asked %#v", top(m))
	}
	body := strings.Join(c.body, "\n")
	for _, want := range []string{"3 items can't go to the trash.", "Tried " + trash + ": it is on another filesystem than the item",
		"e, b, c.", "Delete them for good? 1 of them is a folder: it goes with everything in it."} {
		if !strings.Contains(body, want) {
			t.Errorf("body lacks %q:\n%s", want, body)
		}
	}
	inTrash(t, trash, "a")
	if len(m.errLog) != 3 || !strings.Contains(m.errLog[0].text, "no usable trash") {
		t.Errorf("log %+v", m.errLog)
	}
	if in := m.jobs.list(); in[len(in)-1].state != jobDone {
		t.Errorf("a job with only files the trash cannot take: %v", in[len(in)-1].state)
	}

	// Esc keeps them, and selects them again.
	advance(surfaceDelay)
	m = send(t, m, press(tea.KeyEscape))
	assertKept(t, dir, "b", "c", "d", "e")
	if len(m.leftPane.selected) != 3 {
		t.Fatalf("selected after Esc: %v", m.leftPane.selected)
	}
	for _, n := range []string{"b", "c", "e"} {
		if _, ok := m.leftPane.selected[filepath.Join(dir, n)]; !ok {
			t.Errorf("%s not selected again", n)
		}
	}

	// Confirmed, it deletes exactly those, each checked again to be the file listed: c was
	// replaced meanwhile.
	m = send(t, m, trashKey)
	replace(t, filepath.Join(dir, "c"), "new")
	m = confirmForGood(t, m, advance)
	assertGone(t, filepath.Join(dir, "b"))
	assertGone(t, filepath.Join(dir, "e"))
	assertGone(t, filepath.Join(trash, "files", "b"))
	if readFile(t, filepath.Join(dir, "c")) != "new" || readFile(t, filepath.Join(dir, "d")) != "data" {
		t.Error("c or d deleted")
	}
	if !slices.ContainsFunc(m.errLog, func(e logEntry) bool {
		return strings.HasPrefix(e.text, "c changed since it was listed")
	}) {
		t.Errorf("log %+v", m.errLog)
	}
}

// shiftDel is Shift+Delete, which confirms an asyncConfirm.
var shiftDel = tea.KeyPressMsg{Code: tea.KeyDelete, Mod: tea.ModShift}

// confirmForGood confirms the asyncConfirm on top as a user does: Shift+Delete, once it has
// been up for its delay.
func confirmForGood(t *testing.T, m model, advance func(time.Duration)) model {
	t.Helper()
	if _, ok := top(m).(asyncConfirm); !ok {
		t.Fatalf("no question open: %#v", top(m))
	}
	advance(surfaceDelay)
	return send(t, m, shiftDel)
}

// The question about a permanent delete never takes keys meant for something else.
func TestNoTrashQuestionIsNeverAnsweredByAccident(t *testing.T) {
	// question opens the question about a, which has no trash, with the clock stopped.
	question := func(t *testing.T) (string, model, func(time.Duration)) {
		_, dir, m := trashFixture(t, "a", "yy")
		advance := fakeKeyClock(&m)
		noTrashFor(t, "a")
		m = send(t, m, trashKey)
		if _, ok := top(m).(asyncConfirm); !ok {
			t.Fatalf("no question: %#v", top(m))
		}
		return dir, m, advance
	}
	stillAsked := func(t *testing.T, m model, dir string) {
		t.Helper()
		assertKept(t, dir, "a")
		if _, ok := top(m).(asyncConfirm); !ok {
			t.Fatalf("question gone: %#v", top(m))
		}
	}

	t.Run("quick search y right after F8", func(t *testing.T) {
		dir, m, advance := question(t)
		for _, k := range []tea.KeyPressMsg{key('y'), key('y'), shiftDel} {
			m = send(t, m, k) // Within the delay: nothing
		}
		for _, k := range []tea.KeyPressMsg{key('y'), key('Y'), key('D'), press(tea.KeySpace), press(tea.KeyRight),
			press(tea.KeyLeft), press(tea.KeyTab), press(tea.KeyDelete), delKey} {
			advance(time.Second)
			m = send(t, m, k) // No key that types or moves answers it, nor Delete, nor Shift+F8 itself is taken here…
			if top(m) == nil {
				break // …except Shift+F8, which confirms like Shift+Delete
			}
		}
		if _, err := os.Lstat(filepath.Join(dir, "a")); err == nil {
			t.Fatal("Shift+F8 did not confirm")
		}
	})
	t.Run("screen and dismissal", func(t *testing.T) {
		dir, m, advance := question(t)
		screen := ansi.Strip(m.render())
		for _, want := range []string{"Delete for good?", "a can't go to the trash.", "[Shift+Delete] Delete for good", "[Esc/Enter] Keep"} {
			if !strings.Contains(screen, want) {
				t.Errorf("screen lacks %q:\n%s", want, screen)
			}
		}
		advance(surfaceDelay)
		m = send(t, m, key('N')) // Caps Lock on: still n
		if top(m) != nil {
			t.Fatalf("N left %T open", top(m))
		}
		assertKept(t, dir, "a")
	})
	t.Run("slow Right, Enter (E)", func(t *testing.T) {
		dir, m, advance := question(t)
		advance(600 * time.Millisecond)
		m = send(t, m, press(tea.KeyRight))
		advance(600 * time.Millisecond)
		m = send(t, m, press(tea.KeyEnter)) // Keeps
		assertKept(t, dir, "a")
		if top(m) != nil {
			t.Fatalf("%T open after Enter", top(m))
		}
	})
	t.Run("slow Left, Left, Enter, Enter (E2)", func(t *testing.T) {
		dir, m, advance := question(t)
		for _, k := range []tea.KeyPressMsg{press(tea.KeyLeft), press(tea.KeyLeft), press(tea.KeyEnter), press(tea.KeyEnter)} {
			advance(600 * time.Millisecond)
			m = send(t, m, k)
		}
		assertKept(t, dir, "a")
	})
	t.Run("a second y after the confirm of a large batch", func(t *testing.T) {
		var names []string
		for i := range trashAskAbove + 1 {
			names = append(names, fmt.Sprintf("f%03d", i))
		}
		_, dir, m := trashFixture(t, names...)
		advance := fakeKeyClock(&m)
		noTrashFor(t, names...)
		m = send(t, selectAll(m), trashKey)
		m = send(t, m, key('y')) // Answers "Move 101 items to the trash?"
		m = send(t, m, key('y')) // Double press
		advance(time.Second)
		m = send(t, m, key('y'))
		advance(keyGap / 2)
		m = send(t, m, shiftDel) // Within 200 ms of the y: nothing
		if entries, _ := os.ReadDir(dir); len(entries) != trashAskAbove+1 {
			t.Fatalf("%d left", len(entries))
		}
		if _, ok := top(m).(asyncConfirm); !ok {
			t.Fatalf("question gone: %#v", top(m))
		}
	})
	t.Run("Shift+Delete held from before it showed", func(t *testing.T) {
		dir, m, advance := question(t)
		for range 100 { // Every 30 ms for 3 s: never 200 ms apart
			m = send(t, m, shiftDel)
			advance(30 * time.Millisecond)
		}
		stillAsked(t, m, dir)
	})
	t.Run("keys while it surfaces restart the window", func(t *testing.T) {
		dir, m, advance := question(t)
		for range 3 { // At 300, 600 and 900 ms after it surfaced
			advance(300 * time.Millisecond)
			m = send(t, m, shiftDel)
		}
		stillAsked(t, m, dir)
		advance(surfaceDelay) // A pause of 500 ms
		send(t, m, shiftDel)
		assertGone(t, filepath.Join(dir, "a"))
	})
	t.Run("after another dialog closes", func(t *testing.T) {
		_, dir, m := trashFixture(t, "a")
		advance := fakeKeyClock(&m)
		noTrashFor(t, "a")
		m, cmd := hold(t, m, trashKey)
		m = send(t, m, alt('n')) // MkDir, opened while the job runs
		m = send(t, m, cmd())
		if _, ok := top(m).(inputModal); !ok || len(m.modals) != 2 {
			t.Fatalf("modals %#v", m.modals)
		}
		advance(time.Second) // The question has waited long under the prompt
		m = send(t, m, key('y'))
		m = send(t, m, press(tea.KeyEnter)) // Closes the prompt (empty: does nothing)
		m = send(t, m, shiftDel)            // Within the delay since it came up: nothing
		stillAsked(t, m, dir)
		advance(surfaceDelay)
		m = send(t, m, shiftDel) // Up for 500 ms, 500 ms after the last key: confirms
		assertGone(t, filepath.Join(dir, "a"))
		if top(m) != nil {
			t.Fatalf("%T open", top(m))
		}
	})
}

// Only a structural refusal offers a permanent delete: a trash that is there but cannot be
// written into is a plain error.
func TestTrashWriteFailureIsAPlainError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	trash, dir, m := trashFixture(t, "a")
	mkdirs(t, trash, "files", "info")
	info := filepath.Join(trash, "info")
	if err := os.Chmod(info, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(info, 0700) })
	m = send(t, m, trashKey)
	if top(m) != nil || len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "permission denied") ||
		strings.Contains(m.errLog[0].text, "no usable trash") {
		t.Fatalf("%T open, log %+v", top(m), m.errLog)
	}
	assertKept(t, dir, "a")
}

// A home trash that cannot be made (a ~/.local/share made by root through sudo) is a plain
// error: its permissions can be fixed, and nothing is offered for a permanent delete.
func TestHomeTrashThatCannotBeMadeIsAPlainError(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	data := homeTrash(t)
	data = filepath.Dir(data)
	if err := os.Chmod(data, 0500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(data, 0700) })
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a")
	m := send(t, cursorTo(t, newTestModel(t, dir, dir), "a"), trashKey)
	if top(m) != nil || len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "permission denied") ||
		strings.Contains(m.errLog[0].text, "no usable trash") {
		t.Fatalf("%T open, log %+v", top(m), m.errLog)
	}
	assertKept(t, dir, "a")
}

func TestNoTrashOr(t *testing.T) {
	mkdirErr := func(errno syscall.Errno) error { return &fs.PathError{Op: "mkdir", Path: ".Trash-1000", Err: errno} }
	for _, c := range []struct {
		err    error
		made   bool
		reason noTrashReason
		plain  bool
	}{
		{mkdirErr(syscall.EACCES), true, noTrashNoDir, false},
		{mkdirErr(syscall.EPERM), true, noTrashNoDir, false},
		{mkdirErr(syscall.EACCES), false, 0, true}, // files/ or info/ in a trash that is there
		{mkdirErr(syscall.ENOSPC), true, 0, true},
		{mkdirErr(syscall.EDQUOT), true, 0, true},
		{mkdirErr(syscall.EROFS), true, 0, true},
		{&fs.PathError{Op: "open", Path: "x", Err: syscall.EIO}, true, 0, true},
		{&fs.PathError{Op: "open", Path: "x", Err: syscall.EMFILE}, true, 0, true},
		{fmt.Errorf("x: %w", checkError{"is open to other users"}), false, noTrashChecks, false},
	} {
		err := noTrashOr("/t", c.made, c.err)
		var why *noTrashError
		if got := errors.As(err, &why); got == c.plain || !c.plain && (why.reason != c.reason || why.trash != "/t") {
			t.Errorf("noTrashOr(%v, %v) = %#v", c.err, c.made, err)
		}
		if c.plain && err != c.err {
			t.Errorf("noTrashOr(%v) changed it: %v", c.err, err)
		}
	}
}

// A job that failed for some files and found no trash for others reports the failure with a
// toast, and then asks about the others.
func TestTrashMixedFailureReportsThenAsks(t *testing.T) {
	_, dir, m := trashFixture(t, "a", "b")
	m = selectAll(m)
	noTrashFor(t, "b")
	replace(t, filepath.Join(dir, "a"), "new")
	m, cmd := hold(t, m, trashKey)
	done := jobResult(t, cmd)
	next, _ := m.Update(done)
	m = next.(model)
	if !strings.Contains(m.toast, "a changed since it was listed") {
		t.Errorf("toast %q", m.toast)
	}
	if len(m.errLog) != 2 || !strings.Contains(m.errLog[0].text, "a changed since it was listed") ||
		!strings.Contains(m.errLog[1].text, "trash b: no usable trash") {
		t.Errorf("log %+v", m.errLog)
	}
	if c, ok := top(m).(asyncConfirm); !ok || c.statusView(&m) != "" { // The toast shows with it
		t.Errorf("question %#v", top(m))
	}
	if in := m.jobs.list(); in[len(in)-1].state != jobFailed || len(in[len(in)-1].errors) != 1 {
		t.Errorf("job %+v", in[len(in)-1])
	}
	assertKept(t, dir, "a", "b")
}

// Delete edits the quick search while it has text; with none, it trashes.
func TestDeleteKeyGoesToTheQuickSearch(t *testing.T) {
	trash, dir, m := trashFixture(t, "alpha", "beta")
	m = typeText(t, m, "be")
	m = send(t, m, press(tea.KeyDelete))
	if m.leftPane.search.Value() != "be" || top(m) != nil {
		t.Fatalf("search %q, %T", m.leftPane.search.Value(), top(m))
	}
	assertKept(t, dir, "alpha", "beta")
	m = send(t, m, press(tea.KeyEscape)) // Ends the search
	m = send(t, cursorTo(t, m, "beta"), press(tea.KeyDelete))
	inTrash(t, trash, "beta")
}

func TestOldDeleteKeyNameIsExplained(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[keys]\ndelete = [\"ctrl+x\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_, actions, err := loadConfig(path)
	if actions != nil || err == nil || !strings.Contains(err.Error(), `no action is called "delete" any more; it is now "trash" (move to the trash) or "delete_permanently"`) {
		t.Errorf("error %v", err)
	}
}

// A plain failure is logged, the rest of the batch goes on, and nothing is offered.
func TestTrashFailureHalfwayIsLogged(t *testing.T) {
	trash, dir, m := trashFixture(t, "a", "b", "c")
	m = selectAll(m)
	replace(t, filepath.Join(dir, "b"), "new")
	m = send(t, m, trashKey)
	if top(m) != nil || len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "b changed since it was listed") {
		t.Fatalf("%T open, log %+v", top(m), m.errLog)
	}
	inTrash(t, trash, "a")
	inTrash(t, trash, "c")
	if readFile(t, filepath.Join(dir, "b")) != "new" {
		t.Error("b touched")
	}
	if in := m.jobs.list(); in[0].state != jobFailed {
		t.Errorf("job %v", in[0].state)
	}
}

func TestTrashJobCancelMidBatch(t *testing.T) {
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a", "b", "c")
	jm := newJobManager(1)
	var j *job
	files := []file{fileNamed(t, dir, "a"), fileNamed(t, dir, "b"), fileNamed(t, dir, "c")}
	spec := hook(trashJob(localFS{}, dir, files), func(p progress) progress {
		return &hooked{progress: p, onName: func(name string) {
			if name == "b" {
				jm.cancel(j.id) // b is on its way: it is never trashed
			}
		}}
	})
	j, cmd := jm.add(spec)
	res := cmd().(jobDoneMsg).res.(trashDoneMsg)
	if len(res.trashed) != 1 || res.trashed[0].name != "a" || !isCancel(res.err) {
		t.Fatalf("trashed %+v, err %v", res.trashed, res.err)
	}
	if s := stateOfJob(t, jm, j.id); s != jobCancelled {
		t.Errorf("state %v", s)
	}
	assertInfos(t, trash, "a.trashinfo")
	for _, name := range []string{"b", "c"} {
		if readFile(t, filepath.Join(dir, name)) != "data" {
			t.Errorf("%s touched", name)
		}
	}

	// A cancelled job offers nothing for good: what the trash refused is only reported.
	m := newTestModel(t, dir, dir)
	m = send(t, m, trashDoneMsg{source: localFS{}, dir: dir, noTrash: files[1:2],
		noTrashErr: fmt.Errorf("trash b: %w", errNoTrashHere), err: res.err})
	if top(m) != nil || len(m.errLog) != 2 {
		t.Errorf("%T opened, log %+v", top(m), m.errLog)
	}
}

// A trash job counts the trash it writes into: a delete of the trash (or of a folder above
// it) waits for it, and a trash waits for such a delete.
func TestTrashJobOverlapsADeleteOfTheTrash(t *testing.T) {
	trash := homeTrash(t)
	data := filepath.Dir(trash)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a", "z")
	mkdirs(t, trash, "files", "info")
	jm := newJobManager(4)

	release := make(chan struct{})
	waiting := make(chan struct{})
	var once sync.Once
	trashA, cmdA := jm.add(hook(trashJob(localFS{}, dir, []file{fileNamed(t, dir, "a")}), func(p progress) progress {
		return &hooked{progress: p, onWait: func(int64) {
			once.Do(func() { close(waiting); <-release })
		}}
	}))
	doneA := startAsync(cmdA)
	<-waiting

	del, cmdDel := jm.add(deleteJob(localFS{}, data, []file{fileNamed(t, data, "Trash")}))
	doneDel := startAsync(cmdDel)
	// A job added later that overlaps nothing starts: so the delete has been placed.
	b := newBlocker()
	_, cmdOther := jm.add(b.spec("other", filepath.Join(t.TempDir(), "x")))
	doneOther := startAsync(cmdOther)
	expectStarted(t, b, "other")
	if s := stateOfJob(t, jm, del.id); s != jobQueued {
		t.Fatalf("delete of the trash %v while a trash into it runs", s)
	}
	close(release)
	if res := (<-doneA).(jobDoneMsg).res.(trashDoneMsg); len(res.trashed) != 1 || res.err != nil {
		t.Fatalf("trash: %+v", res)
	}
	if res := (<-doneDel).(jobDoneMsg).res.(fileDeletedMsg); res.err != nil {
		t.Fatalf("delete: %v", res.err)
	}
	assertGone(t, trash)
	close(b.release)
	<-doneOther
	if s := stateOfJob(t, jm, trashA.id); s != jobDone {
		t.Errorf("trash %v", s)
	}

	// The other way round: a trash waits for a delete of the folder holding the trash.
	mkdirs(t, trash, "files", "info")
	b = newBlocker()
	blockDel, cmdBlock := jm.add(b.spec("delete data", data))
	doneBlock := startAsync(cmdBlock)
	expectStarted(t, b, "delete data")
	trashZ, cmdZ := jm.add(trashJob(localFS{}, dir, []file{fileNamed(t, dir, "z")}))
	doneZ := startAsync(cmdZ)
	_, cmdOther = jm.add(b.spec("other", filepath.Join(t.TempDir(), "x")))
	doneOther = startAsync(cmdOther)
	expectStarted(t, b, "other")
	if s := stateOfJob(t, jm, trashZ.id); s != jobQueued {
		t.Fatalf("trash %v while a delete of its trash runs", s)
	}
	jm.cancel(blockDel.id)
	<-doneBlock
	close(b.release)
	<-doneOther
	if res := (<-doneZ).(jobDoneMsg).res.(trashDoneMsg); len(res.trashed) != 1 {
		t.Fatalf("trash: %+v", res)
	}
}

func TestTrashKeyRefusals(t *testing.T) {
	// The selection changed on disk.
	_, dir, m := trashFixture(t, "a", "b")
	m = send(t, cursorTo(t, m, "a"), press(tea.KeyInsert))
	replace(t, filepath.Join(dir, "a"), "new")
	m = cursorTo(t, reload(t, m, ""), "b")
	logged := len(m.errLog)
	m = send(t, m, trashKey)
	if top(m) != nil || len(m.errLog) != logged+1 || m.errLog[logged].text != "Trash: the selection changed on disk; select again" {
		t.Fatalf("%T, log %+v", top(m), m.errLog)
	}
	if readFile(t, filepath.Join(dir, "b")) != "data" {
		t.Error("b trashed")
	}

	// ".." is never trashed.
	m = send(t, newTestModel(t, dir, dir), trashKey) // The cursor on ".."
	if _, err := os.Stat(dir); err != nil || top(m) != nil || len(m.errLog) != 0 {
		t.Errorf("dir %v, %T, log %+v", err, top(m), m.errLog)
	}

	// Another source: the job refuses too, should its paths reach it.
	res := trashJob(&memSource{}, "/", []file{{Name: "a", Path: "/a"}})
	if paths := res.morePaths(); paths != nil {
		t.Errorf("trash paths of a memory source: %v", paths)
	}
	r, err := res.work(context.Background(), noProgress{})
	if err == nil || !strings.Contains(err.Error(), "local filesystem only") || r.(trashDoneMsg).err == nil {
		t.Errorf("work on a memory source: %v", err)
	}
}

func TestTrashKeyRebinds(t *testing.T) {
	trash := homeTrash(t)
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[keys]\ntrash = [\"ctrl+t\"]\ndelete_permanently = [\"alt+d\"]\n"), 0644); err != nil {
		t.Fatal(err)
	}
	_, actions, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "a")
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	m.setActions(actions)
	for _, k := range []tea.KeyPressMsg{trashKey, delKey, press(tea.KeyDelete)} {
		if m = send(t, m, k); top(m) != nil || readFile(t, filepath.Join(dir, "a")) != "data" {
			t.Fatalf("%s still acts: %T", k, top(m))
		}
	}
	if m = send(t, m, alt('d')); fmt.Sprintf("%T", top(m)) != "twin.confirmModal" {
		t.Fatalf("Alt+D opened %T, want the delete question", top(m))
	}
	m = send(t, m, key('n'))
	m = send(t, m, tea.KeyPressMsg{Code: 't', Mod: tea.ModCtrl})
	inTrash(t, trash, "a")
}

func TestNoTrashBody(t *testing.T) {
	f := file{Name: "a.txt"}
	d := file{Name: "src", IsDir: true}
	l := file{Name: "link", IsDir: true, IsSymlink: true}
	why := &noTrashError{trash: "/mnt/usb/.Trash-1000", reason: noTrashChecks, err: errors.New(".Trash-1000 is open to other users (mode 0755)")}
	for _, c := range []struct {
		files []file
		why   []*noTrashError
		want  string
	}{
		{[]file{f}, []*noTrashError{why}, "a.txt can't go to the trash.|Tried /mnt/usb/.Trash-1000: it fails the safety checks (.Trash-1000 is open to other users (mode 0755)).|Delete it for good?"},
		{[]file{d}, nil, "src can't go to the trash.|Delete the folder and everything in it for good?"},
		{[]file{l}, nil, "link can't go to the trash.|Delete it for good?"},
		{[]file{f, l}, []*noTrashError{why, why}, "2 items can't go to the trash.|Tried /mnt/usb/.Trash-1000: it fails the safety checks (.Trash-1000 is open to other users (mode 0755)).|a.txt, link.|Delete them for good?"},
		{[]file{d, d, f, f, f, f, f}, nil, "7 items can't go to the trash.|src, src, a.txt, a.txt, a.txt and 2 more.|Delete them for good? 2 of them are folders: they go with everything in them."},
	} {
		if got := strings.Join(noTrashBody(c.files, c.why), "|"); got != c.want {
			t.Errorf("noTrashBody(%v) =\n%q, want\n%q", c.files, got, c.want)
		}
	}
}

func TestTrashPlaces(t *testing.T) {
	trash := homeTrash(t)
	dir := realDir(t, t.TempDir())
	if dirs, _ := trashPlaces(dir); len(dirs) != 1 || dirs[0] != trash {
		t.Errorf("home filesystem: %v", dirs)
	}
	top := realDir(t, t.TempDir())
	mkdirs(t, top, "sub")
	fakeTop(t, top)
	uid := strconv.Itoa(os.Getuid())
	dirs, gotTop := trashPlaces(filepath.Join(top, "sub"))
	if gotTop != top || len(dirs) != 2 || dirs[0] != filepath.Join(top, ".Trash", uid) || dirs[1] != filepath.Join(top, ".Trash-"+uid) {
		t.Errorf("another filesystem: %v, top %s", dirs, gotTop)
	}
	assertGone(t, filepath.Join(top, ".Trash-"+uid)) // Named, never made
}

// A record saying the item came from inside the trash is never restored there.
func TestUntrashRefusesAFolderInsideTheTrash(t *testing.T) {
	homeTrash(t)
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "data", "f")
	it, err := trashFile(context.Background(), fileNamed(t, dir, "f"))
	if err != nil {
		t.Fatal(err)
	}
	for _, folder := range []string{it.trashDir, filepath.Join(it.trashDir, "files"), filepath.Join(it.trashDir, "info")} {
		back := it
		back.originalPath = filepath.Join(folder, "back")
		if err := untrash(back); err == nil || !strings.Contains(err.Error(), "inside the trash") {
			t.Errorf("restored into %s: %v", folder, err)
		}
		assertGone(t, back.originalPath)
	}
	// Through a symlink to the trash as well.
	link := filepath.Join(dir, "link")
	if err := os.Symlink(filepath.Join(it.trashDir, "files"), link); err != nil {
		t.Fatal(err)
	}
	back := it
	back.originalPath = filepath.Join(link, "back")
	if err := untrash(back); err == nil || !strings.Contains(err.Error(), "inside the trash") {
		t.Errorf("restored through a link: %v", err)
	}
	if readFile(t, it.filesPath()) != "data" {
		t.Fatal("lost from the trash")
	}
	// A folder next to the trash whose name starts like it is not inside it.
	beside := it.trashDir + "x"
	mkdirs(t, filepath.Dir(beside), filepath.Base(beside))
	back = it
	back.originalPath = filepath.Join(beside, "back")
	if err := untrash(back); err != nil || readFile(t, back.originalPath) != "data" {
		t.Fatalf("restore beside the trash: %v", err)
	}
	if err := os.Rename(back.originalPath, filepath.Join(dir, "f")); err != nil {
		t.Fatal(err)
	}
	if it, err = trashFile(context.Background(), fileNamed(t, dir, "f")); err != nil {
		t.Fatal(err)
	}
	if err := untrash(it); err != nil || readFile(t, filepath.Join(dir, "f")) != "data" {
		t.Errorf("plain restore: %v", err)
	}
}

// TestTrashKeyAcrossRealDevices trashes with F8 a file on $TWIN_XDEV_DIR's filesystem: it
// goes to that filesystem's .Trash-$uid, and the job's overlap paths name it.
func TestTrashKeyAcrossRealDevices(t *testing.T) {
	homeTrash(t)
	dir := realDir(t, xdevDir(t))
	dirs, topDir := trashPlaces(dir)
	own := filepath.Join(topDir, ".Trash-"+strconv.Itoa(os.Getuid()))
	if len(dirs) != 2 || dirs[1] != own {
		t.Fatalf("trash places %v", dirs)
	}
	if _, err := os.Lstat(filepath.Join(topDir, ".Trash")); err == nil {
		t.Skip("the administrator's .Trash at " + topDir + " would be used; not touching it")
	}
	if _, err := os.Lstat(own); errors.Is(err, fs.ErrNotExist) {
		t.Cleanup(func() { _ = removeTree(own) }) // Made by this test
	}
	writeFiles(t, dir, "data", "f")
	m := send(t, cursorTo(t, newTestModel(t, dir, dir), "f"), trashKey)
	if len(lastTrashed(m)) != 1 {
		if c, ok := top(m).(confirmModal); ok {
			t.Skipf("%s has no usable trash: %s", topDir, c.prompt)
		}
		t.Fatalf("log %+v", m.errLog)
	}
	it := lastTrashed(m)[0]
	t.Cleanup(func() { _ = os.Remove(it.filesPath()); _ = os.Remove(it.infoPath()) })
	if it.trashDir != own || readFile(t, it.filesPath()) != "data" {
		t.Errorf("trashed to %+v, want %s", it, own)
	}
	assertGone(t, filepath.Join(dir, "f"))
}

// Alt+D is Trash (Ask) in every preset but vim: a terminal sends Alt+D as Esc then d, so an Esc
// pressed just before a d (ending one quick search to start the next) can arrive as Alt+D. It
// asks, a y at once answers nothing, a y after a still moment trashes, and n says no.
func TestAltDAlwaysAsks(t *testing.T) {
	for _, preset := range []string{"twin", "mc", "tc"} {
		t.Run(preset, func(t *testing.T) {
			_, dir, m := trashFixture(t, "a", "b")
			m = withPreset(preset)(t, m)
			now := time.Unix(1000, 0)
			m.keyClock = func() time.Time { return now }
			m = send(t, m, alt('d'))
			if c, ok := top(m).(confirmModal); !ok || c.prompt != "Move a to the trash?" {
				t.Fatalf("Alt+D opened %#v", top(m))
			}
			if m = send(t, m, key('y')); top(m) == nil {
				t.Fatal("a y at once answered the question")
			}
			if _, err := os.Lstat(filepath.Join(dir, "a")); err != nil {
				t.Fatalf("a trashed before the answer: %v", err)
			}
			if m = send(t, m, key('n')); top(m) != nil {
				t.Fatalf("n left %T open", top(m))
			}
			if _, err := os.Lstat(filepath.Join(dir, "a")); err != nil {
				t.Fatalf("a trashed after n: %v", err)
			}
			now = now.Add(time.Second)
			m = send(t, m, alt('d'))
			now = now.Add(time.Second)
			if m = send(t, m, key('y')); top(m) != nil || len(m.errLog) != 0 {
				t.Fatalf("%T still open, log %+v", top(m), m.errLog)
			}
			assertGone(t, filepath.Join(dir, "a"))
		})
	}
}
