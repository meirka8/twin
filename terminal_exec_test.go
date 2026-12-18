package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// openPTY returns the two ends of a new pseudo-terminal.
func openPTY(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Skipf("no pseudo-terminal: %v", err)
	}
	t.Cleanup(func() { master.Close() })
	if err := unix.IoctlSetPointerInt(int(master.Fd()), unix.TIOCSPTLCK, 0); err != nil {
		t.Fatal(err)
	}
	n, err := unix.IoctlGetInt(int(master.Fd()), unix.TIOCGPTN)
	if err != nil {
		t.Fatal(err)
	}
	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|unix.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	return master, slave
}

// pending is how many bytes the terminal f has to read, once what was written got there.
func pending(t *testing.T, f *os.File, want bool) int {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		n, err := unix.IoctlGetInt(int(f.Fd()), unix.TIOCINQ)
		if err != nil {
			t.Fatal(err)
		}
		if (n > 0) == want || time.Now().After(deadline) {
			return n
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Keys typed while a program ran are thrown away when it exits, not read by Twin.
func TestFlushingExecDropsKeysTypedMeanwhile(t *testing.T) {
	master, slave := openPTY(t)
	c := &flushingExec{Cmd: exec.Command("/bin/sh", "-c", "exit 4")}
	c.SetStdin(slave)
	c.SetStdout(io.Discard)
	c.SetStderr(io.Discard)
	if _, err := master.WriteString("\x1b[3~y\n"); err != nil { // Delete, y, Enter
		t.Fatal(err)
	}
	if pending(t, slave, true) == 0 {
		t.Fatal("the keys did not reach the terminal")
	}
	var ee *exec.ExitError
	if err := c.Run(); !errors.As(err, &ee) || ee.ExitCode() != 4 {
		t.Errorf("Run: %v", err)
	}
	if n := pending(t, slave, false); n != 0 {
		t.Errorf("%d bytes left to read", n)
	}
	// A reader that is no terminal: nothing to flush, nothing breaks.
	flushInput(strings.NewReader("x"))
}

// SIGQUIT (Ctrl+\ for a command in Twin's process group) does not kill Twin, and the
// programs Twin starts keep its default.
func TestSurvivingQuit(t *testing.T) {
	stop := survivingQuit()
	defer stop()
	if err := syscall.Kill(os.Getpid(), syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond) // Still here: caught and dropped
	out, err := exec.Command("/bin/sh", "-c", "grep '^SigIgn:' /proc/self/status").Output()
	if err != nil {
		t.Fatal(err)
	}
	mask, err := strconv.ParseUint(strings.TrimSpace(strings.TrimPrefix(string(out), "SigIgn:")), 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	if mask&(1<<(syscall.SIGQUIT-1)) != 0 {
		t.Errorf("a child ignores SIGQUIT: %q", out)
	}
	// And a child stopped by it dies of it.
	child := exec.Command("sleep", "5")
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	if err := child.Process.Signal(syscall.SIGQUIT); err != nil {
		t.Fatal(err)
	}
	err = child.Wait()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.Sys().(syscall.WaitStatus).Signal() != syscall.SIGQUIT {
		t.Errorf("the child: %v", err)
	}
}

// The program starts in the folder opened and checked, not in whatever its path is by then.
func TestOpenRunDir(t *testing.T) {
	base := t.TempDir()
	mkdirs(t, base, "d")
	dir := filepath.Join(base, "d")
	writeFiles(t, base, "x", "file")
	id := localID(dir, true)
	f, err := openRunDir("Test", dir, id)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
	if _, err := openRunDir("Test", filepath.Join(base, "file"), fileID{}); err == nil || !strings.Contains(err.Error(), "not a folder") {
		t.Errorf("a file: %v", err)
	}
	if _, err := openRunDir("Test", "d", fileID{}); err == nil {
		t.Error("a relative path was taken")
	}
	if err := os.Rename(dir, dir+".old"); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, base, "d")
	if _, err := openRunDir("Test", dir, id); err == nil || !strings.Contains(err.Error(), "changed since it was listed") {
		t.Errorf("a replaced folder: %v", err)
	}
}

// The scripts of cmdArgv in the real shells found here: the rc file's aliases work, its cd
// is undone with the builtin cd (not its cd function), the line is read as typed (quotes,
// $), TWIN_LINE and TWIN_DIR are not passed on, and the exit status is the line's. A folder
// swapped for a symlink while the rc file runs is refused: nothing runs, status 125.
func TestCommandLineInRealShells(t *testing.T) {
	home := t.TempDir()
	posixRC := `alias twinalias='echo aliased'
cd /
cd() { echo hijacked-cd; }
if [ -n "$TWIN_SWAP" ]; then mv "$TWIN_DIR" "$TWIN_DIR.old"; ln -s "$TWIN_SWAP" "$TWIN_DIR"; fi
`
	mustWrite(t, filepath.Join(home, ".bashrc"), posixRC)
	mustWrite(t, filepath.Join(home, ".zshrc"), posixRC)
	mustWrite(t, filepath.Join(home, ".shrc"), posixRC)
	mkdirs(t, home, ".config", ".config/fish")
	mustWrite(t, filepath.Join(home, ".config/fish/config.fish"), `alias twinalias 'echo aliased'
cd /
function cd; echo hijacked-cd; end
if test -n "$TWIN_SWAP"; mv $TWIN_DIR $TWIN_DIR.old; ln -s $TWIN_SWAP $TWIN_DIR; end
`)
	line := `twinalias; pwd; v='it'"'"'s'; echo "$v \"q\" \$HOME"; env | grep -c '^TWIN_[LD]'; exit 7`
	fishLine := `twinalias; pwd; set v "it's"; echo "$v \"q\" \$HOME"; env | grep -c '^TWIN_[LD]'; exit 7`
	run := func(program, line, dir, swap string) ([]byte, []byte, error) {
		t.Helper()
		f, err := openRunDir("Test", dir, localID(dir, true))
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		argv := cmdArgv(program, line, false)
		c := exec.Command(argv[0], argv[1:]...)
		c.Dir = fmt.Sprintf("/proc/self/fd/%d", f.Fd())
		c.ExtraFiles = []*os.File{f}
		c.Env = append(cmdEnv(dir, line, 0), "HOME="+home, "ENV="+filepath.Join(home, ".shrc"),
			"XDG_CONFIG_HOME="+filepath.Join(home, ".config"), "ZDOTDIR="+home, "TWIN_SWAP="+swap)
		var stderr strings.Builder
		c.Stderr = &stderr
		out, err := c.Output()
		return out, []byte(stderr.String()), err
	}
	ran := 0
	for _, name := range []string{"bash", "zsh", "dash", "sh", "fish"} {
		program, err := exec.LookPath(name)
		if err != nil {
			continue
		}
		ran++
		t.Logf("%s: %s", name, program)
		l := line
		if name == "fish" {
			l = fishLine
		}
		dir := t.TempDir()
		out, _, err := run(program, l, dir, "")
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 7 {
			t.Errorf("%s: exit %v", name, err)
		}
		if want := "aliased\n" + dir + "\nit's \"q\" $HOME\n0\n"; !strings.HasSuffix(string(out), want) || strings.Contains(string(out), "hijacked") {
			t.Errorf("%s printed %q, want it to end in %q", name, out, want)
		}

		// The swap: the line must not run in the victim folder.
		base := t.TempDir()
		mkdirs(t, base, "pane", "victim")
		pane, victim := filepath.Join(base, "pane"), filepath.Join(base, "victim")
		out, stderr, err := run(program, "touch marker", pane, victim)
		if !errors.As(err, &ee) || ee.ExitCode() != 125 || !strings.Contains(string(stderr), "not the folder Twin checked") {
			t.Errorf("%s, swapped: exit %v, out %q, err %q", name, err, out, stderr)
		}
		for _, d := range []string{victim, pane + ".old"} {
			if _, err := os.Stat(filepath.Join(d, "marker")); err == nil {
				t.Errorf("%s, swapped: the line ran in %s", name, d)
			}
		}
	}
	if ran == 0 {
		t.Skip("no shell found")
	}
}
