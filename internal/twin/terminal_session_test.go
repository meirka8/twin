package twin

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

// hostedSession is a session on dir (both panes), whose programs run in the emulator of
// mode, listed, with the cursor on the last entry. change sets the model up first.
func hostedSession(t *testing.T, l *hostedLab, mode, dir string, change func(m *model)) *Session {
	t.Helper()
	t.Setenv("HOME", l.dir)
	t.Setenv("XDG_CONFIG_HOME", l.dir) // No shell reads the config of whoever runs the tests
	m := newModel(dir, dir)
	m.cfg.GUI.Terminal = l.terminal(mode)
	if change != nil {
		change(&m)
	}
	s := mustStart(t, m, SessionOptions{Terminal: true})
	sendOK(t, s, tea.WindowSizeMsg{Width: 100, Height: 30})
	waitIdle(t, s)
	sendOK(t, s, press(tea.KeyEnd))
	waitIdle(t, s)
	return s
}

// reread fails unless both panes show the file the program made, which nothing but a reread
// after it can: no watcher runs.
func reread(t *testing.T, s *Session) {
	t.Helper()
	inspect(t, s, func(m *model) {
		for _, p := range m.panes() {
			if !strings.Contains(names(p.files), "made") {
				t.Errorf("a pane was not read again: %s", names(p.files))
			}
		}
	})
}

func sessionLog(m *model) string {
	var b strings.Builder
	for _, e := range m.errLog {
		b.WriteString(e.text + "\n")
	}
	return b.String()
}

// Each program Twin runs in a terminal runs in the emulator, as twin-fm would run it, and
// ends in what it ends in there: the panes read again, a failure reported as its caller asks.
func TestTrampolineCallers(t *testing.T) {
	noPause := false
	level := func(t *testing.T, seen hostedSeen, dir string) {
		t.Helper()
		if v, _ := seen.env(shellLevelVar); v != "1" {
			t.Errorf("%s is %q", shellLevelVar, v)
		}
		if v, _ := seen.env("PWD"); v != dir {
			t.Errorf("PWD is %q", v)
		}
	}
	for _, tt := range []struct {
		name   string
		env    func(l *hostedLab) (name, value string)
		change func(l *hostedLab, m *model)
		keys   []tea.KeyPressMsg
		line   func(l *hostedLab) string // Typed into the command line
		enter  bool                      // The program waits for Enter after it
		args   func(file string) []string
		check  func(t *testing.T, seen hostedSeen, dir string)
		log    string // How the log starts, "" for nothing in it
		toast  bool
	}{
		{name: "edit", env: func(l *hostedLab) (string, string) { return "VISUAL", strings.Join(l.program("0"), " ") + " -w" },
			keys: []tea.KeyPressMsg{press(tea.KeyF4)}, args: func(file string) []string { return []string{"-w", file} }},
		{name: "edit fails", env: func(l *hostedLab) (string, string) { return "VISUAL", strings.Join(l.program("3"), " ") },
			keys: []tea.KeyPressMsg{press(tea.KeyF4)}, args: func(file string) []string { return []string{file} },
			log: "Edit z.txt: ", toast: true},
		{name: "shell", change: func(l *hostedLab, m *model) { sh := l.script("sh1", "3"); m.cfg.Shell.Program = &sh },
			keys: []tea.KeyPressMsg{ctrl('o')}, check: level, log: "Shell: "},
		{name: "command line", change: func(_ *hostedLab, m *model) { sh := "/bin/sh"; m.cfg.Shell.Program = &sh },
			line: func(l *hostedLab) string { return strings.Join(l.program("0"), " ") + " 'a b'" }, enter: true,
			args: func(string) []string { return []string{"a b"} },
			check: func(t *testing.T, seen hostedSeen, dir string) {
				level(t, seen, dir)
				if v, _ := seen.env(cmdEnvVar); v != "1" || seen.FD3 == dir { // The script closed it
					t.Errorf("%s is %q, fd 3 is %q", cmdEnvVar, v, seen.FD3)
				}
			}},
		{name: "menu", change: func(l *hostedLab, m *model) {
			m.cfg.Menu = []menuEntry{{Title: "T", Key: "x", Command: strings.Join(l.program("4"), " ") + " %f"}}
		}, keys: []tea.KeyPressMsg{press(tea.KeyF2), key('x')}, enter: true, args: func(string) []string { return []string{"./z.txt"} }, log: "Menu T: "},
		{name: "menu without a pause", change: func(l *hostedLab, m *model) {
			m.cfg.Menu = []menuEntry{{Title: "T", Key: "x", Command: strings.Join(l.program("0"), " ") + " %f", Pause: &noPause}}
		}, keys: []tea.KeyPressMsg{press(tea.KeyF2), key('x')}, args: func(string) []string { return []string{"./z.txt"} }},
		{name: "open rule", change: func(l *hostedLab, m *model) {
			m.cfg.Open = []openRule{{Match: "*.txt", Command: append(l.program("0"), "--file={}"), Terminal: true}}
		}, keys: []tea.KeyPressMsg{press(tea.KeyEnter)}, args: func(file string) []string { return []string{"--file=" + file} }},
	} {
		t.Run(tt.name, func(t *testing.T) {
			l := newHostedLab(t)
			dir := realDir(t, t.TempDir())
			writeFiles(t, dir, "x", "a.txt", "z.txt")
			if tt.env != nil {
				t.Setenv(tt.env(l))
			}
			s := hostedSession(t, l, "pty", dir, func(m *model) {
				if tt.change != nil {
					tt.change(l, m)
				}
			})
			for _, k := range tt.keys {
				sendOK(t, s, k)
			}
			if tt.line != nil {
				sendOK(t, s, key(':'))
				sendOK(t, s, tea.PasteMsg{Content: tt.line(l)})
				sendOK(t, s, press(tea.KeyEnter))
			}
			seen := l.next("program")
			var want []string
			if tt.args != nil {
				want = tt.args(filepath.Join(dir, "z.txt"))
			}
			if got := seen.args(); !slices.Equal(got, want) || seen.Cwd != dir {
				t.Errorf("it got %q in %s, want %q in %s", got, seen.Cwd, want, dir)
			}
			if v, _ := seen.env("TERM"); v != "fake-term" {
				t.Errorf("TERM is %q", v)
			}
			if _, ok := seen.env("OF_THE_EMULATOR"); ok {
				t.Error("the emulator's environment reached the program")
			}
			if tt.check != nil {
				tt.check(t, seen, dir)
			}
			if tt.enter {
				l.typeKeys("\n")
			}
			l.next("terminal")
			waitIdle(t, s)
			reread(t, s)
			inspect(t, s, func(m *model) {
				if log := sessionLog(m); !strings.HasPrefix(log, tt.log) || (log == "") != (tt.log == "") || strings.Count(log, "\n") > 1 {
					t.Errorf("the log has %q, want %q", log, tt.log)
				}
				if shown := m.toastID > 0; shown != tt.toast { // Expired by now, but it was there
					t.Errorf("a toast: %v, want %v", shown, tt.toast)
				}
			})
			l.noSockets()
		})
	}
}

// ssh asks in the terminal, and the connection is tried once it has; udisksctl runs there
// when polkit wants to ask, and the drives are read again.
func TestTrampolineLoginAndDrives(t *testing.T) {
	t.Chdir(t.TempDir()) // ssh runs in Twin's own folder, where the fake makes its file
	l := newHostedLab(t)
	dir := t.TempDir()
	calls := filepath.Join(l.dir, "ssh-calls")
	script := func(path, text string) {
		t.Helper()
		if err := os.WriteFile(path, []byte("#!/bin/sh\n"+text), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	ssh := filepath.Join(l.dir, "ssh")
	script(ssh, `echo "$@" >> `+calls+"\n"+`case " $* " in *" -f -N "*) `+strings.Join(l.program("0"), " ")+`; exit;; esac; exit 1`+"\n")
	bin := t.TempDir()
	script(filepath.Join(bin, "udisksctl"), `exec `+strings.Join(l.program("0"), " ")+` "$@"`+"\n")
	t.Setenv("PATH", bin+":/usr/bin:/bin")
	s := hostedSession(t, l, "pty", dir, func(m *model) { m.cfg.SSH.Program = ssh })
	stick := stickJSON("u1")
	drives := &fakeDrives{lsblk: []string{stick}}
	drives.install(t)
	v, _ := pick(t, stick, "/dev/sdd1")

	act(t, s, func(m *model) tea.Cmd { return m.connectInTerminal(0, sshTarget{host: "nohost"}, "") })
	if seen := l.next("program"); !seen.Foreground {
		t.Error("ssh cannot ask in its terminal")
	}
	l.next("terminal")
	waitIdle(t, s)
	got := strings.Split(strings.TrimSpace(readFile(t, calls)), "\n")
	if len(got) < 2 || !strings.HasSuffix(got[0], "-f -N -- nohost") || !strings.Contains(got[1], "-s -- nohost sftp") {
		t.Errorf("ssh ran as %q, want the login and then a connection", got)
	}

	// udisksctl runs at "/": the file it would make there is why it cannot say 0.
	inspect(t, s, func(m *model) { m.errLog = nil })
	refused := &driveAuthError{argv: udisksArgv("mount", "/dev/sdd1"), op: driveMountOp, dev: "/dev/sdd1", id: v.id}
	yes := func() {
		t.Helper()
		act(t, s, func(m *model) tea.Cmd { return m.offerDriveTerminal(refused) })
		deadline := time.Now().Add(20 * time.Second)
		for open := true; open && time.Now().Before(deadline); { // The question takes no key for a moment
			sendOK(t, s, key('y'))
			select {
			case <-time.After(time.Second):
			case <-s.Done():
			}
			inspect(t, s, func(m *model) { open = len(m.modals) > 0 })
		}
	}
	yes()
	seen := l.next("program")
	if want := []string{"mount", "--block-device=/dev/sdd1"}; !slices.Equal(seen.args(), want) || seen.Cwd != "/" {
		t.Errorf("udisksctl got %q in %s, want %q", seen.args(), seen.Cwd, want)
	}
	l.next("terminal")
	waitIdle(t, s)

	// Unplugged and another plugged in while the question was open: not that one.
	inspect(t, s, func(m *model) { m.errLog = nil; drives.lsblk = []string{stickJSON("u2")} })
	yes()
	l.next("terminal") // Without a word of udisksctl
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		if log := sessionLog(m); log != "udisksctl: mount /dev/sdd1: it is another device than the one listed; list the drives again\n" {
			t.Errorf("the log has %q", log)
		}
	})
}

// What polkit refused is checked again by the rule for what it is.
func TestDriveRefusalRechecks(t *testing.T) {
	mounted := stickJSON("u1", "/mnt/a")
	v, _ := pick(t, mounted, "/dev/sdd1")
	_, disk := pick(t, mounted, "/dev/sdd")
	for _, tt := range []struct {
		op    driveOp
		dev   string
		id    driveIdentity
		now   string
		busy  driveBusy
		wants string // "" to go on
	}{
		{driveUnmountOp, "/dev/sdd1", v.id, mounted, nil, ""},
		{driveUnmountOp, "/dev/sdd1", v.id, mounted, driveBusy{{path: "/mnt/a/x"}}, "a job is working on /mnt/a/x"},
		{driveUnmountOp, "/dev/sdd1", v.id, stickJSON("u2", "/mnt/a"), nil, "another device"},
		{driveUnmountOp, "/dev/sdd1", v.id, `{"blockdevices":[]}`, nil, "no longer listed"},
		{drivePowerOffOp, "/dev/sdd", disk.id, stickJSON("u1"), nil, ""},
		{drivePowerOffOp, "/dev/sdd", disk.id, strings.Replace(stickJSON("u1"), `"serial":"SER"`, `"serial":"OTHER"`, 1), nil, "another device"},
	} {
		(&fakeDrives{lsblk: []string{tt.now}}).install(t)
		err := (&driveAuthError{op: tt.op, dev: tt.dev, id: tt.id}).recheck(jobsAt(tt.busy))
		if (err == nil) != (tt.wants == "") || err != nil && !strings.Contains(err.Error(), tt.wants) {
			t.Errorf("%s %s: %v, want %q", tt.op, tt.dev, err, tt.wants)
		}
	}
}

// A login that ends connects the pane that asked, if it still shows what it did; one the
// user took elsewhere meanwhile stays there, and is told.
func TestTrampolineLoginLands(t *testing.T) {
	for _, moved := range []bool{false, true} {
		t.Run(map[bool]string{false: "still there", true: "moved"}[moved], func(t *testing.T) {
			l := newHostedLab(t)
			root, _ := fakeServer(t, "")
			writeFiles(t, root, "x", "remote.txt")
			ssh := filepath.Join(l.dir, "ssh")
			script := "#!/bin/sh\ncase \" $* \" in *\" -f -N \"*) exec " + strings.Join(l.program("wait"), " ") + ";; esac\nexec " + fakeProgram(t) + " \"$@\"\n"
			if err := os.WriteFile(ssh, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			dir := realDir(t, t.TempDir())
			mkdirs(t, dir, "sub")
			s := hostedSession(t, l, "pty", dir, func(m *model) { m.cfg.SSH.Program = ssh })
			act(t, s, func(m *model) tea.Cmd { return m.connectInTerminal(m.leftPane.id, fakeHost, "/") })
			l.next("program")
			if moved { // Into sub, under the cursor
				sendOK(t, s, press(tea.KeyEnter))
				w := time.Now().Add(20 * time.Second)
				for in := false; !in; {
					if time.Now().After(w) {
						t.Fatal("the pane did not move")
					}
					inspect(t, s, func(m *model) { in = m.leftPane.path == filepath.Join(dir, "sub") })
				}
			}
			notice := 0
			inspect(t, s, func(m *model) { notice = m.noticeID })
			l.typeKeys("\n")
			l.next("terminal")
			waitIdle(t, s)
			inspect(t, s, func(m *model) {
				_, remote := m.leftPane.source.(*sftpSource)
				switch {
				case moved && (remote || m.leftPane.path != filepath.Join(dir, "sub") || m.noticeID == notice || m.sftp.count() != 0):
					t.Errorf("pane on %T %s, %d connections, a notice: %v", m.leftPane.source, m.leftPane.path, m.sftp.count(), m.noticeID != notice)
				case !moved && (!remote || !strings.Contains(names(m.leftPane.files), "remote.txt")):
					t.Errorf("pane on %T %s, log %q", m.leftPane.source, m.leftPane.path, sessionLog(m))
				}
			})
		})
	}
}

// A result that lands while a pane is on its way elsewhere does not call it back: the reread
// waits for the listing, as does the connection of a login.
func TestTrampolineResultsWaitForThePane(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	m.onScreen.on = true
	m.watchTick = func(_ time.Duration, f func(time.Time) tea.Msg) tea.Cmd {
		return func() tea.Msg { return f(time.Time{}) }
	}
	id := m.leftPane.id
	was := spotOf(&m.leftPane)
	for _, msg := range []result{programExitedMsg{ran: true}, paneRereadMsg{paneID: id, until: m.keyClock().Add(time.Hour)}, sshLoginMsg{paneID: id, target: fakeHost, was: was}} {
		c := m
		c.leftPane.loadSeq, c.leftPane.pending = 7, 7
		seq := c.leftPane.loadSeq
		if msg.apply(&c) == nil || c.leftPane.loadSeq != seq || c.sftp.count() != 0 {
			t.Errorf("%T: the pane was asked to list again (%d, was %d), or connected", msg, c.leftPane.loadSeq, seq)
		}
	}
	c := m
	if (paneRereadMsg{paneID: id}).apply(&c); c.leftPane.loadSeq != m.leftPane.loadSeq+1 {
		t.Error("the pane was not read again once it could be")
	}
	// In twin-fm nothing moves meanwhile, and nothing waits.
	c = m
	c.onScreen.on = false
	c.leftPane.loadSeq, c.leftPane.pending = 7, 7
	if (programExitedMsg{ran: true}).apply(&c); c.leftPane.loadSeq != 8 {
		t.Error("twin-fm did not read the pane again at once")
	}
	// A cd typed for a folder the pane no longer shows moves nothing.
	target := m.cmdTargetOf()
	target.path = "/elsewhere"
	if cmd, ran, err := m.runCmdline("cd /", target); ran || cmd != nil || !errors.Is(err, errTargetMoved) {
		t.Errorf("cd: ran %v, %v", ran, err)
	}
}

// A line no terminal took is the draft again; nothing says a program failed, and no pane is
// read again.
func TestTrampolineNothingStarted(t *testing.T) {
	l := newHostedLab(t)
	dir := t.TempDir()
	writeFiles(t, dir, "x", "z.txt")
	s := hostedSession(t, l, "pty", dir, func(m *model) { sh := "/bin/sh"; m.cfg.GUI.Terminal, m.cfg.Shell.Program = nil, &sh })
	seq := 0
	inspect(t, s, func(m *model) { seq = m.leftPane.loadSeq })
	sendOK(t, s, key(':'))
	sendOK(t, s, tea.PasteMsg{Content: "echo hi"})
	sendOK(t, s, press(tea.KeyEnter))
	waitIdle(t, s)
	sendOK(t, s, ctrl('o'))
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		if want := "Command: " + errNoTerminal.Error() + "\nShell: " + errNoTerminal.Error() + "\n"; sessionLog(m) != want {
			t.Errorf("the log has %q, want %q", sessionLog(m), want)
		}
		if m.cmdDraft.text != "echo hi" || m.leftPane.loadSeq != seq {
			t.Errorf("draft %q, listing %d, was %d", m.cmdDraft.text, m.leftPane.loadSeq, seq)
		}
	})
}

// The folder of a command swapped while the terminal opens is refused, as twin-fm refuses it
// swapped while the shell starts: nothing runs, in either folder. The shell of Ctrl+O starts
// in the folder that was checked.
func TestTrampolineSwappedFolder(t *testing.T) {
	for _, name := range []string{"bash", "zsh", "dash", "fish"} {
		t.Run(name, func(t *testing.T) {
			program, err := exec.LookPath(name)
			if err != nil {
				if os.Getenv("TWIN_SHELLS_REQUIRED") == "1" {
					t.Fatalf("%s is not installed", name)
				}
				t.Skipf("%s is not installed", name)
			}
			l := newHostedLab(t)
			t.Setenv("ZDOTDIR", l.dir)
			mustWrite(t, filepath.Join(l.dir, ".zshrc"), "") // Without one zsh asks a new user questions
			// Ubuntu's /etc/zsh/zshrc runs compinit, which asks on the terminal what to do about
			// folders others can write to, as /usr/share is on a GitHub runner, and waits.
			mustWrite(t, filepath.Join(l.dir, ".zshenv"), "skip_global_compinit=1\n")
			t.Cleanup(func() { // After a failure, what the shell wrote: registered last, so it runs before the lab is removed
				if screen, err := os.ReadFile(filepath.Join(l.dir, "screen")); t.Failed() && err == nil {
					t.Logf("the terminal showed %q", screen)
				}
			})
			base := realDir(t, t.TempDir())
			mkdirs(t, base, "pane", "victim")
			pane, victim := filepath.Join(base, "pane"), filepath.Join(base, "victim")
			moves, _ := json.Marshal([][2]string{{pane, pane + ".old"}, {victim, pane}})
			mustWrite(t, filepath.Join(l.dir, "swap"), string(moves))
			noPause := false
			s := hostedSession(t, l, "swap", pane, func(m *model) { m.cfg.Shell.Program, m.cfg.Shell.Pause = &program, &noPause })
			sendOK(t, s, key(':'))
			sendOK(t, s, tea.PasteMsg{Content: "touch marker"})
			sendOK(t, s, press(tea.KeyEnter))
			l.next("terminal")
			waitIdle(t, s)
			for _, d := range []string{pane, pane + ".old"} {
				if _, err := os.Lstat(filepath.Join(d, "marker")); err == nil {
					t.Errorf("the line ran in %s", d)
				}
			}
			inspect(t, s, func(m *model) {
				if !strings.Contains(sessionLog(m), "exit status 125") {
					t.Errorf("the log has %q", sessionLog(m))
				}
			})
			if screen := readFile(t, filepath.Join(l.dir, "screen")); !strings.Contains(screen, "not the folder Twin checked") {
				t.Errorf("the terminal shows %q", screen)
			}
		})
	}
	l := newHostedLab(t)
	base := realDir(t, t.TempDir())
	mkdirs(t, base, "pane", "victim")
	pane, victim := filepath.Join(base, "pane"), filepath.Join(base, "victim")
	moves, _ := json.Marshal([][2]string{{pane, pane + ".old"}, {victim, pane}})
	mustWrite(t, filepath.Join(l.dir, "swap"), string(moves))
	s := hostedSession(t, l, "swap", pane, func(m *model) { sh := l.script("sh1", "0"); m.cfg.Shell.Program = &sh })
	sendOK(t, s, ctrl('o'))
	if seen := l.next("program"); seen.Cwd != pane+".old" {
		t.Errorf("the shell started in %s", seen.Cwd)
	}
	l.next("terminal")
	waitIdle(t, s)
}

// A file replaced while the terminal opens is not edited, given to a menu command or opened.
func TestTrampolineReplacedFile(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(l *hostedLab, m *model)
		keys   []tea.KeyPressMsg
		log    string
	}{
		"edit": {nil, []tea.KeyPressMsg{press(tea.KeyF4)}, "Edit z.txt: z.txt changed since"},
		"menu": {func(l *hostedLab, m *model) {
			m.cfg.Menu = []menuEntry{{Title: "T", Key: "x", Command: strings.Join(l.program("0"), " ") + " %f"}}
		}, []tea.KeyPressMsg{press(tea.KeyF2), key('x')}, "Menu T: z.txt changed since"},
		"open": {func(l *hostedLab, m *model) {
			m.cfg.Open = []openRule{{Match: "*.txt", Command: l.program("0"), Terminal: true}}
		}, []tea.KeyPressMsg{press(tea.KeyEnter)}, "open z.txt: z.txt was replaced"},
	} {
		t.Run(name, func(t *testing.T) {
			l := newHostedLab(t)
			t.Setenv("VISUAL", strings.Join(l.program("0"), " "))
			dir := realDir(t, t.TempDir())
			writeFiles(t, dir, "x", "z.txt")
			other := filepath.Join(l.dir, "other")
			mustWrite(t, other, "another")
			moves, _ := json.Marshal([][2]string{{other, filepath.Join(dir, "z.txt")}})
			mustWrite(t, filepath.Join(l.dir, "swap"), string(moves))
			s := hostedSession(t, l, "swap", dir, func(m *model) {
				if tt.change != nil {
					tt.change(l, m)
				}
			})
			for _, k := range tt.keys {
				sendOK(t, s, k)
			}
			l.next("terminal") // Not a word of the program
			waitIdle(t, s)
			inspect(t, s, func(m *model) {
				if log := sessionLog(m); strings.Count(log, "\n") != 1 || !strings.HasPrefix(log, tt.log) {
					t.Errorf("the log has %q, want %q", log, tt.log)
				}
			})
		})
	}
	// The folders of %d and %D go by their paths: one swapped meanwhile gets nothing.
	for _, tt := range []struct{ placeholder, swapped, log string }{
		{"%d", "pane", "Menu T: the folder "}, {"%D", "other", "Menu T: the other pane's folder "},
	} {
		t.Run("menu "+tt.placeholder, func(t *testing.T) {
			l := newHostedLab(t)
			base := realDir(t, t.TempDir())
			mkdirs(t, base, "pane", "other", "victim")
			at := filepath.Join(base, tt.swapped)
			moves, _ := json.Marshal([][2]string{{at, at + ".old"}, {filepath.Join(base, "victim"), at}})
			mustWrite(t, filepath.Join(l.dir, "swap"), string(moves))
			s := hostedSession(t, l, "swap", filepath.Join(base, "pane"), func(m *model) {
				m.rightPane = newPane(1, localFS{}, filepath.Join(base, "other"))
				m.cfg.Menu = []menuEntry{{Title: "T", Key: "x", Command: "touch " + tt.placeholder + "/marker"}}
			})
			sendOK(t, s, press(tea.KeyF2))
			sendOK(t, s, key('x'))
			l.next("terminal")
			waitIdle(t, s)
			if found, _ := filepath.Glob(filepath.Join(base, "*", "marker")); len(found) != 0 {
				t.Errorf("the command ran: %v", found)
			}
			inspect(t, s, func(m *model) {
				if log := sessionLog(m); !strings.HasPrefix(log, tt.log+at+" changed since it was listed") {
					t.Errorf("the log has %q", log)
				}
			})
		})
	}
}

// Twin is in use while a program runs, and the cursor stays where the user left it. Close
// then leaves the program alone in its terminal, and nothing of Twin's behind.
func TestTrampolineCloseLeavesProgram(t *testing.T) {
	l := newHostedLab(t)
	t.Setenv("VISUAL", strings.Join(l.program("hold"), " "))
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "a.txt", "z.txt")
	s := hostedSession(t, l, "pty", dir, nil)
	before := openFDs(t)
	sendOK(t, s, press(tea.KeyF4))
	first := l.next("program")
	sendOK(t, s, press(tea.KeyHome))
	sendOK(t, s, press(tea.KeyDown))
	l.typeKeys("\x03")
	l.next("signal")
	l.next("terminal")
	waitIdle(t, s)
	inspect(t, s, func(m *model) {
		if f, _ := m.activePane().cursorFile(); f.Name != "a.txt" {
			t.Errorf("the cursor went to %s", f.Name)
		}
	})
	if after := openFDs(t); after > before {
		t.Errorf("%d descriptors open, %d before", after, before)
	}

	sendOK(t, s, press(tea.KeyF4))
	seen := l.next("program")
	if seen.PID == first.PID {
		t.Fatal("the same program")
	}
	start := time.Now()
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("Close took %v", took)
	}
	l.noSockets()
	for _, pid := range []int{seen.PID, seen.PPID} {
		if err := syscall.Kill(pid, 0); err != nil {
			t.Errorf("process %d: %v", pid, err)
		}
	}
	l.typeKeys("\x03") // Its terminal still works
	if got := l.next("signal"); got.Signal != "interrupt" {
		t.Errorf("it ended by %q", got.Signal)
	}
	l.next("terminal") // The trampoline ended with it
}

// A wait for a terminal ends with the session, at once.
func TestTrampolineCloseWhileOpening(t *testing.T) {
	l := newHostedLab(t)
	t.Setenv("VISUAL", "/bin/true")
	dir := t.TempDir()
	writeFiles(t, dir, "x", "z.txt")
	s := hostedSession(t, l, "silent", dir, nil)
	sendOK(t, s, press(tea.KeyF4))
	l.socket()
	start := time.Now()
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("Close took %v", took)
	}
	l.noSockets()
}

// The splits of a multiplexer are disabled in any window, also after the config is read again; and Terminal
// needs a program that knows the trampoline's role.
func TestSessionTerminalOption(t *testing.T) {
	l := newHostedLab(t)
	dir := t.TempDir()
	writeFiles(t, dir, "x", "z.txt")
	s := hostedSession(t, l, "pty", dir, nil)
	inspect(t, s, func(m *model) {
		for range 2 {
			for _, name := range []string{"shell_split", "edit_split"} {
				if a, ok := m.actionNamed(name); !ok || a.available(m) || !strings.Contains(a.needs, "multiplexer") {
					t.Errorf("%s: %v, enabled, needs %q", name, ok, a.needs)
				}
			}
			actions, err := m.cfg.actions()
			if err != nil {
				t.Fatal(err)
			}
			m.setConfig(m.cfg, actions)
		}
	})
	if err := s.Close(5 * time.Second); err != nil {
		t.Fatal(err)
	}
	freeHost()
	m := newModel(dir, dir)
	if a, _ := m.actionNamed("shell_split"); !a.available(&m) {
		t.Error("shell_split is disabled in twin-fm")
	}
	if _, err := NewSession(SessionOptions{Terminal: true}); !errors.Is(err, errNoTerminalRole) {
		t.Errorf("without the role: %v", err)
	}
}
