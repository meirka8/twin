package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// sftpModel is a test model on a local folder, both panes, with the fake ssh serving a new
// folder with mode; the connections end with the test.
func sftpModel(t *testing.T, mode string) (m model, root, log, local string) {
	t.Helper()
	root, log = fakeServer(t, mode)
	local = t.TempDir()
	m = newTestModel(t, local, local)
	m.cfg.SSH.Program = fakeProgram(t)
	reg := m.sftp
	t.Cleanup(reg.closeAll)
	return m, root, log, local
}

// connectLeft connects the left pane to the fake on dir.
func connectLeft(t *testing.T, m model, target sshTarget, dir string) model {
	t.Helper()
	cmd := m.connectSFTP(m.leftPane.id, target, dir)
	if cmd == nil {
		t.Fatal("no command")
	}
	return send(t, m, cmd())
}

// fakeHost is the target of the fake.
var fakeHost = sshTarget{host: "fakehost"}

// remoteEntry is the entry name of p's listing.
func remoteEntry(t *testing.T, p pane, name string) file {
	t.Helper()
	for _, f := range p.all {
		if f.Name == name {
			return f
		}
	}
	t.Fatalf("%q not listed in %s: %+v", name, p.path, p.all)
	return file{}
}

// A pane connects through ssh as an argv, lists files, folders and links as the server has
// them, shows "host:" and the free space, and Esc at "/" goes back to where it came from,
// which closes the connection.
func TestSFTPConnectAndList(t *testing.T) {
	m, root, log, local := sftpModel(t, "")
	writeFiles(t, root, "hello", "a.txt")
	mkdirs(t, root, "d", "home/user/docs")
	writeFiles(t, filepath.Join(root, "d"), "x", "x")
	for link, target := range map[string]string{"ln": "a.txt", "dl": "d", "br": "nowhere"} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	m = connectLeft(t, m, fakeHost, "/")
	p := m.leftPane
	src, ok := p.source.(*sftpSource)
	if !ok || p.path != "/" || len(m.errLog) != 0 {
		t.Fatalf("pane on %T at %q, log %+v", p.source, p.path, m.errLog)
	}
	if src.home != "/home/user" {
		t.Errorf("home %q", src.home)
	}
	if f := remoteEntry(t, p, "a.txt"); f.Size != 5 || f.IsDir || f.Owner != strconv.Itoa(os.Getuid()) || f.ModTime.IsZero() {
		t.Errorf("a.txt %+v", f)
	}
	if f := remoteEntry(t, p, "d"); !f.IsDir || f.Path != "/d" {
		t.Errorf("d %+v", f)
	}
	if f := remoteEntry(t, p, "ln"); !f.IsSymlink || f.LinkTarget != "a.txt" || f.IsDir || f.BrokenLink {
		t.Errorf("ln %+v", f)
	}
	if f := remoteEntry(t, p, "dl"); !f.IsSymlink || !f.IsDir || f.LinkTarget != "d" {
		t.Errorf("dl %+v", f)
	}
	if f := remoteEntry(t, p, "br"); !f.IsSymlink || !f.BrokenLink {
		t.Errorf("br %+v", f)
	}
	if !p.freeKnown || p.free != 500*4096 {
		t.Errorf("free %d known %v", p.free, p.freeKnown)
	}
	if !p.all[0].IsParent {
		t.Errorf("no way out at the top: %+v", p.all[0])
	}
	screen := ansi.Strip(m.render())
	if !strings.Contains(screen, "fakehost:/") {
		t.Errorf("no host in the header:\n%s", screen)
	}

	argvs := fakeArgvs(t, log)
	if len(argvs) != 2 { // The main link and the listings' one
		t.Fatalf("ran %d times: %q", len(argvs), argvs)
	}
	dir, _ := m.sftp.controlDir()
	want := []string{"-o", "BatchMode=yes", "-o", "ControlMaster=auto", "-o", "ControlPath=" + dir + "/%C", "-o", "ControlPersist=60",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=2", "-o", "ConnectTimeout=15", "-s", "--", "fakehost", "sftp"}
	for _, argv := range argvs {
		if !slices.Equal(argv, want) {
			t.Errorf("argv\n%q\nwant\n%q", argv, want)
		}
	}
	if want := filepath.Join(os.Getenv("XDG_RUNTIME_DIR"), "twin", "ssh", strconv.Itoa(os.Getpid())); dir != want {
		t.Errorf("control folder %s, want %s", dir, want)
	}

	// Into a folder, its home shown as "~", and out again.
	m = send(t, m, m.leftPane.loadDirectoryCmd(src, "/home/user/docs", "")())
	if screen := ansi.Strip(m.render()); !strings.Contains(screen, "fakehost:~/docs") {
		t.Errorf("no home in the header:\n%s", screen)
	}
	m = send(t, m, m.leftPane.loadDirectoryCmd(src, "/", "")())
	m = send(t, m, press(tea.KeyEscape))
	if !isLocal(m.leftPane.source) || m.leftPane.path != local {
		t.Fatalf("pane on %T at %s after Esc", m.leftPane.source, m.leftPane.path)
	}
	if n := m.sftp.count(); n != 0 {
		t.Fatalf("%d connections left with no pane on them", n)
	}
	if _, err := src.List("/"); !errors.Is(err, errSFTPClosed) {
		t.Errorf("a closed connection lists: %v", err)
	}
}

// User and port go as -l and -p; a host, user or port that ssh would take for something
// else is refused before anything runs.
func TestSFTPTargetsAndArgv(t *testing.T) {
	m, root, log, _ := sftpModel(t, "")
	mkdirs(t, root, "srv")
	m = connectLeft(t, m, sshTarget{host: "fakehost", user: "me", port: 2222}, "/srv")
	if m.leftPane.path != "/srv" || len(m.errLog) != 0 {
		t.Fatalf("at %q, log %+v", m.leftPane.path, m.errLog)
	}
	argv := fakeArgvs(t, log)[0]
	if tail := argv[len(argv)-8:]; !slices.Equal(tail, []string{"-l", "me", "-p", "2222", "-s", "--", "fakehost", "sftp"}) {
		t.Errorf("argv %q", argv)
	}
	if screen := ansi.Strip(m.render()); !strings.Contains(screen, "me@fakehost:2222:/srv") {
		t.Errorf("header:\n%s", screen)
	}
	for _, bad := range []sshTarget{
		{host: "-oProxyCommand=touch x"}, {host: "a b"}, {host: "host;rm"}, {host: "ssh://h"}, {host: "u@h"}, {host: ""},
		{host: "h", user: "-l"}, {host: "h", user: "a b"}, {host: "h", port: 70000}, {host: "h\x1b[2J"},
	} {
		m2 := m
		if cmd := m2.connectSFTP(m2.leftPane.id, bad, ""); cmd != nil {
			m2 = send(t, m2, cmd())
		}
		if len(m2.errLog) == 0 {
			t.Errorf("%+v was not refused", bad)
		}
	}
	if n := len(fakeArgvs(t, log)); n != 2 {
		t.Errorf("ssh ran %d times", n)
	}
}

func TestParseSSHTarget(t *testing.T) {
	for _, c := range []struct {
		in   string
		want sshTarget
		dir  string
		bad  bool
	}{
		{in: "box", want: sshTarget{host: "box"}},
		{in: " me@box ", want: sshTarget{host: "box", user: "me"}},
		{in: "me@box:2222", want: sshTarget{host: "box", user: "me", port: 2222}},
		{in: "box:2222/srv/www", want: sshTarget{host: "box", port: 2222}, dir: "/srv/www"},
		{in: "box/srv", want: sshTarget{host: "box"}, dir: "/srv"},
		{in: "box:/srv", want: sshTarget{host: "box"}, dir: "/srv"},
		{in: "box:docs", want: sshTarget{host: "box"}, dir: "docs"},
		{in: "[::1]:22/tmp", want: sshTarget{host: "::1", port: 22}, dir: "/tmp"},
		{in: "box/a@b", want: sshTarget{host: "box"}, dir: "/a@b"},
		{in: "", bad: true},
		{in: "@box", bad: true},
		{in: "box:0", bad: true},
		{in: "box:99999", bad: true},
		{in: "-oProxyCommand=x", bad: true},
		{in: "[::1", bad: true},
		{in: "a b", bad: true},
		{in: "box/a\x00b", bad: true},
	} {
		got, dir, err := parseSSHTarget(c.in)
		if (err != nil) != c.bad || !c.bad && (got != c.want || dir != c.dir) {
			t.Errorf("%q: %+v %q %v", c.in, got, dir, err)
		}
	}
	if got := (sshTarget{host: "::1", user: "u", port: 22}).label(); got != "u@[::1]:22" {
		t.Errorf("label %q", got)
	}
}

// Names a server lists are kept only if they are names, once each, and are drawn inert;
// the hostile ones that are names are copied out under them.
func TestSFTPHostileNames(t *testing.T) {
	m, root, _, local := sftpModel(t, "badnames")
	for _, name := range hostileNames {
		writeFiles(t, root, "content of "+name, name)
	}
	m = connectLeft(t, m, fakeHost, "/")
	p := m.leftPane
	if got := len(p.all) - 1; got != len(hostileNames) {
		t.Fatalf("listed %d entries, want %d: %+v", got, len(hostileNames), p.all)
	}
	assertLog(t, m, "whose names are not names")
	assertLog(t, m, "under a name already listed")
	assertInert(t, "sftp pane", m.render())

	m = send(t, m, key('*')) // Select every file
	cmd := m.transfer(false)
	m = drive(t, m, cmd)
	for _, name := range hostileNames {
		if got := readFile(t, filepath.Join(local, name)); got != "content of "+name {
			t.Errorf("%q: %q", name, got)
		}
	}
	assertNoTemp(t, local)
}

// F3 shows a remote file, read through the connection; quick view too.
func TestSFTPViewRemoteFile(t *testing.T) {
	m, root, _, _ := sftpModel(t, "")
	writeFiles(t, root, "first line\nsecond line\n", "notes.txt")
	if err := os.WriteFile(filepath.Join(root, "blob.bin"), []byte{0, 1, 2, 0xff, 'A'}, 0o644); err != nil {
		t.Fatal(err)
	}
	m = connectLeft(t, m, fakeHost, "/")
	m = send(t, cursorTo(t, m, "notes.txt"), press(tea.KeyF3))
	pv, ok := top(m).(previewModal)
	if !ok || !strings.Contains(strings.Join(pv.lines, "\n"), "second line") {
		t.Fatalf("viewer %T %q, log %+v", top(m), pv.lines, m.errLog)
	}
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, cursorTo(t, m, "blob.bin"), press(tea.KeyF3))
	if pv, ok := top(m).(previewModal); !ok || !strings.Contains(strings.Join(pv.lines, "\n"), "0001 02ff") {
		t.Fatalf("hex %q, log %+v", pv.lines, m.errLog)
	}
	if n := len(m.previews.cache.entries); n != 0 {
		t.Errorf("%d remote documents cached", n)
	}
}

// F5 of a remote folder copies it out through the import engine: files, folders and links
// as links.
func TestSFTPDownload(t *testing.T) {
	m, root, _, local := sftpModel(t, "")
	mkdirs(t, root, "tree/sub")
	writeFiles(t, filepath.Join(root, "tree"), "top", "a")
	writeFiles(t, filepath.Join(root, "tree", "sub"), "deep", "b")
	if err := os.Symlink("../a", filepath.Join(root, "tree", "sub", "up")); err != nil {
		t.Fatal(err)
	}
	m = connectLeft(t, m, fakeHost, "/")
	m = cursorTo(t, m, "tree")
	cmd := m.transfer(false)
	m = drive(t, m, cmd)
	if readFile(t, filepath.Join(local, "tree", "a")) != "top" || readFile(t, filepath.Join(local, "tree", "sub", "b")) != "deep" {
		t.Fatalf("not copied: %+v", m.errLog)
	}
	if target, err := os.Readlink(filepath.Join(local, "tree", "sub", "up")); err != nil || target != "../a" {
		t.Errorf("link %q %v", target, err)
	}
	if n := m.sftp.count(); n != 1 {
		t.Errorf("%d connections", n)
	}
}

// A server that lies about a size copies nothing of the file; one whose tree never ends,
// nothing past the bound.
func TestSFTPDownloadFromALyingServer(t *testing.T) {
	m, root, _, local := sftpModel(t, "bigsize,deep")
	writeFiles(t, root, "12345", "f")
	m = connectLeft(t, m, fakeHost, "/")
	if f := remoteEntry(t, m.leftPane, "f"); f.Size != 10 {
		t.Fatalf("listed %+v", f)
	}
	m = cursorTo(t, m, "f")
	cmd := m.transfer(false)
	m = drive(t, m, cmd)
	assertLog(t, m, "shorter than its listing")
	assertGone(t, filepath.Join(local, "f"))
	mkdirs(t, root, "deep")
	m = send(t, m, m.leftPane.reloadCmd("")())
	m = cursorTo(t, m, "deep")
	cmd = m.transfer(false)
	m = drive(t, m, cmd)
	assertLog(t, m, "folders deep") // What is above the bound is copied; the rest is not
	if _, err := os.Lstat(filepath.Join(local, "deep", strings.Repeat("d/", importMaxDepth))); err == nil {
		t.Error("copied past the bound")
	}
	assertNoTemp(t, local)
}

// A server that does not answer ends the connection after sftpTimeout; the next listing
// connects again.
func TestSFTPTimeout(t *testing.T) {
	_, root, log := sftpReg(t, "hang")
	mkdirs(t, root, "hang", "ok")
	old := sftpTimeout
	sftpTimeout = 300 * time.Millisecond
	t.Cleanup(func() { sftpTimeout = old })
	reg, s := newFakeSource(t)
	if err := s.connect(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err := s.List("/hang")
	if !errors.Is(err, errSFTPTimeout) || time.Since(start) > 10*time.Second {
		t.Fatalf("listing a hanging folder: %v after %v", err, time.Since(start))
	}
	if _, err := s.Stat("/ok"); err != nil { // The listings' link went, not the main one
		t.Errorf("stat: %v", err)
	}
	if _, err := s.List("/ok"); err != nil {
		t.Fatalf("listing again: %v", err)
	}
	if n := len(fakeArgvs(t, log)); n != 3 { // Main, listings, listings again
		t.Errorf("connected %d times, want 3", n)
	}
	reg.closeAll()
}

// sftpReg points ssh at the fake (see fakeServer).
func sftpReg(t *testing.T, mode string) (string, string, string) {
	t.Helper()
	root, log := fakeServer(t, mode)
	return "", root, log
}

// newFakeSource is a registry and a source of it for the fake, not connected.
func newFakeSource(t *testing.T) (*sshRegistry, *sftpSource) {
	t.Helper()
	reg := newSSHRegistry()
	t.Cleanup(reg.closeAll)
	return reg, reg.newSource(fakeHost, fakeProgram(t))
}

// An ssh that never speaks is given up after sshDialTimeout.
func TestSFTPDialTimeout(t *testing.T) {
	sftpReg(t, "hangdial")
	old := sshDialTimeout
	sshDialTimeout = 300 * time.Millisecond
	t.Cleanup(func() { sshDialTimeout = old })
	_, s := newFakeSource(t)
	if err := s.connect(); err == nil || !strings.Contains(err.Error(), "no connection within") {
		t.Fatalf("connect: %v", err)
	}
}

// A connection whose ssh went away fails clearly, and the next listing connects again.
func TestSFTPConnectionLost(t *testing.T) {
	_, root, _ := sftpReg(t, "")
	writeFiles(t, root, "x", "f")
	_, s := newFakeSource(t)
	if err := s.connect(); err != nil {
		t.Fatal(err)
	}
	s.conn.mu.Lock()
	l := s.conn.slots[linkMain].cur
	s.conn.mu.Unlock()
	_ = l.proc.cmd.Process.Kill()
	<-l.proc.done
	if _, err := s.Stat("/f"); err == nil || !strings.Contains(err.Error(), "connection was lost") {
		t.Fatalf("stat after the link went: %v", err)
	}
	files, err := s.List("/")
	if err != nil || len(files) != 1 {
		t.Fatalf("listing again: %v %+v", err, files)
	}
	// A file opened before reads within sftpReadMax at a time.
	big := strings.Repeat("z", sftpReadMax+100)
	writeFiles(t, root, big, "big")
	rc, err := s.Open("/big")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 2*sftpReadMax)
	if n, err := rc.Read(buf); err != nil || n > sftpReadMax {
		t.Errorf("read %d %v", n, err)
	}
	rest, err := io.ReadAll(rc)
	if err != nil || len(rest) != 100 {
		t.Errorf("rest %d %v", len(rest), err)
	}
	if err := rc.Close(); err != nil {
		t.Error(err)
	}
	if _, err := s.Open("/"); err == nil {
		t.Error("opened a folder")
	}
}

// A listing the server never ends stops at sftpListBytes.
func TestSFTPFloodedListing(t *testing.T) {
	sftpReg(t, "flood")
	old := sftpListBytes
	sftpListBytes = 1 << 20
	t.Cleanup(func() { sftpListBytes = old })
	_, s := newFakeSource(t)
	if err := s.connect(); err != nil {
		t.Fatal(err)
	}
	files, err := s.List("/flood")
	if err == nil || !strings.Contains(err.Error(), "only part of it is listed") || len(files) == 0 || len(files) > 10000 {
		t.Fatalf("%d entries, %v", len(files), err)
	}
}

// When ssh would have to ask, the pane offers to log in in the terminal: y runs ssh there
// (as the control master) and connects again.
func TestSFTPNeedsTerminal(t *testing.T) {
	m, root, log, _ := sftpModel(t, "auth")
	writeFiles(t, root, "x", "f")
	calls := stubExec(t, func(c *exec.Cmd) error {
		t.Setenv(fakeSSHMode, "") // Logged in: the next connection goes through
		return c.Run()
	})
	m = connectLeft(t, m, fakeHost, "/")
	if _, ok := top(m).(sftpLoginOffer); !ok || !isLocal(m.leftPane.source) {
		t.Fatalf("%T on top, pane on %T", top(m), m.leftPane.source)
	}
	assertLog(t, m, "Permission denied (publickey)")
	if n := m.sftp.count(); n != 0 {
		t.Errorf("%d connections kept after a failure", n)
	}
	m = send(t, m, key('y'))
	if len(*calls) != 1 || !isSFTP(m.leftPane.source) || m.leftPane.path != "/" {
		t.Fatalf("calls %+v, pane on %T at %s, log %+v", *calls, m.leftPane.source, m.leftPane.path, m.errLog)
	}
	argvs := fakeArgvs(t, log)
	login := argvs[1]
	dir, _ := m.sftp.controlDir()
	if !slices.Contains(login, "ControlPath="+dir+"/%C") || slices.Contains(login, "BatchMode=yes") ||
		!slices.Equal(login[len(login)-4:], []string{"-f", "-N", "--", "fakehost"}) {
		t.Errorf("login argv %q", login)
	}

	for mode, want := range map[string]bool{"hostkey": true, "refused": false} {
		t.Setenv(fakeSSHMode, mode)
		_, s := newFakeSource(t)
		err := s.connect()
		if errors.Is(err, errSSHNeedsTerminal) != want || err == nil {
			t.Errorf("%s: %v", mode, err)
		}
	}
}

// isSFTP says whether src is an SFTP source.
func isSFTP(src Source) bool {
	_, ok := src.(*sftpSource)
	return ok
}

// Panes on one target share a connection, kept while one of them (or a job) holds it and
// closed once none does; quitting asks every master to exit and removes the folder.
func TestSFTPConnectionsAreShared(t *testing.T) {
	m, root, log, local := sftpModel(t, "")
	writeFiles(t, root, "x", "f")
	m = connectLeft(t, m, fakeHost, "/")
	m = send(t, m, m.connectSFTP(m.rightPane.id, fakeHost, "/")())
	if m.leftPane.source != m.rightPane.source || m.sftp.count() != 1 || len(fakeArgvs(t, log)) != 2 {
		t.Fatalf("panes on %p and %p, %d connections", m.leftPane.source, m.rightPane.source, m.sftp.count())
	}
	src := m.leftPane.source
	m = send(t, m, m.leftPane.loadDirectoryCmd(localFS{}, local, "")())
	if m.sftp.count() != 1 {
		t.Fatal("closed while the right pane holds it")
	}
	// A job reading from it holds it too.
	f := remoteEntry(t, m.rightPane, "f")
	spec := transferJob(src, cleanBatch(f), localFS{}, local, fileID{}, false, copyOptions{})
	if !slices.Contains(spec.sources, src) {
		t.Fatalf("the job does not name its source: %+v", spec.sources)
	}
	j, _ := m.jobs.add(spec)
	m = send(t, m, m.rightPane.loadDirectoryCmd(localFS{}, local, "")())
	if m.sftp.count() != 1 {
		t.Fatal("closed while a job holds it")
	}
	m.jobs.mu.Lock()
	m.jobs.end(j, jobCancelled) // As its command would, had it run
	m.jobs.mu.Unlock()
	m = send(t, m, tea.WindowSizeMsg{Width: 84, Height: 28})
	if m.sftp.count() != 0 {
		t.Fatal("not closed once nothing holds it")
	}

	dir, _ := m.sftp.controlDir()
	m.sftp.closeAll()
	argvs := fakeArgvs(t, log)
	exit := argvs[len(argvs)-1]
	if !slices.Equal(exit, []string{"-o", "BatchMode=yes", "-o", "ControlPath=" + dir + "/%C", "-O", "exit", "--", "fakehost"}) {
		t.Errorf("exit argv %q", exit)
	}
	assertGone(t, dir)
	if cmd := m.connectSFTP(m.leftPane.id, fakeHost, "/"); cmd != nil {
		if m = send(t, m, cmd()); isSFTP(m.leftPane.source) {
			t.Error("connected after quitting")
		}
	}
}

// Everything that writes or runs a program refuses an SFTP pane; copying into one is not
// there yet.
func TestSFTPRefusesWrites(t *testing.T) {
	m, root, _, local := sftpModel(t, "")
	writeFiles(t, root, "x", "f")
	writeFiles(t, local, "y", "g")
	m = send(t, m, m.rightPane.reloadCmd("")())
	m = connectLeft(t, m, fakeHost, "/")
	m = cursorTo(t, m, "f")
	for k, want := range map[tea.KeyPressMsg]string{
		press(tea.KeyF6):                     "can only be copied",
		delKey:                               "can only be viewed and copied out",
		trashKey:                             "can only be viewed and copied out",
		press(tea.KeyF7):                     "can only be viewed and copied out",
		press(tea.KeyF4):                     "can only be viewed and copied out",
		{Code: 'o', Mod: tea.ModCtrl}:        "can only be viewed and copied out",
		{Code: tea.KeyF6, Mod: tea.ModShift}: "can only be viewed and copied out",
	} {
		m.errLog = nil
		m2 := send(t, m, k)
		assertLog(t, m2, want)
		for _, mo := range m2.modals {
			if _, ok := mo.(inputModal); ok {
				t.Errorf("%s opened a prompt", k)
			}
		}
	}
	// Local → SFTP.
	m = send(t, m, press(tea.KeyTab))
	m.errLog = nil
	m = send(t, cursorTo2(t, m, "g"), press(tea.KeyF5))
	assertLog(t, m, "not supported yet")
	if _, err := os.Lstat(filepath.Join(root, "g")); err == nil {
		t.Error("copied into the server")
	}
}

// cursorTo2 puts the right pane's cursor on name.
func cursorTo2(t *testing.T, m model, name string) model {
	t.Helper()
	for i, f := range m.rightPane.files {
		if f.Name == name {
			m.rightPane.cursor = i
			return m
		}
	}
	t.Fatalf("%q not in the right pane", name)
	return m
}

func TestSSHControlDir(t *testing.T) {
	uid := os.Getuid()
	rt, err := os.MkdirTemp("", "tw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(rt) })
	env := func(vals map[string]string) func(string) string { return func(k string) string { return vals[k] } }
	dir, err := sshControlDir(env(map[string]string{"XDG_RUNTIME_DIR": rt}), 42)
	if err != nil || dir != filepath.Join(rt, "twin", "ssh", "42") {
		t.Fatalf("%s %v", dir, err)
	}
	for _, d := range []string{filepath.Join(rt, "twin"), filepath.Join(rt, "twin", "ssh"), dir} {
		if info, err := os.Lstat(d); err != nil || info.Mode().Perm() != 0o700 {
			t.Errorf("%s: %v %v", d, info.Mode(), err)
		}
	}
	// A level open to others, or a symlink, is refused; the next base is tried (TMPDIR).
	tmp, err := os.MkdirTemp("", "tw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(tmp) })
	t.Setenv("TMPDIR", tmp)
	if err := os.Chmod(filepath.Join(rt, "twin", "ssh"), 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err = sshControlDir(env(map[string]string{"XDG_RUNTIME_DIR": rt}), 43)
	if err != nil || dir != filepath.Join(tmp, "twin-"+strconv.Itoa(uid), "ssh", "43") {
		t.Fatalf("%s %v", dir, err)
	}
	if err := checkOwnDir(filepath.Join(rt, "twin", "ssh"), uid); err == nil {
		t.Error("a folder others may enter is taken")
	}
	if err := os.Symlink(rt, filepath.Join(tmp, "link")); err != nil {
		t.Fatal(err)
	}
	if err := checkOwnDir(filepath.Join(tmp, "link"), uid); err == nil {
		t.Error("a symlink is taken")
	}
	if err := checkOwnDir(rt, uid+1); err == nil {
		t.Error("another user's folder is taken")
	}
	// A base whose path ssh would read as a token, or with a space, is never used.
	for _, bad := range []string{"/tmp/a%h", "/tmp/a b", "relative", "/" + strings.Repeat("x", 80)} {
		if safeControlPath(bad) && filepath.IsAbs(bad) && len(bad) < sshPathMax {
			t.Errorf("%q taken", bad)
		}
	}
}

func TestSSHConfigProgram(t *testing.T) {
	for p, ok := range map[string]bool{"": true, "ssh": true, "/usr/bin/ssh": true, "bin/ssh": false, "ssh -v": false, "  ": false, "a\x00": false} {
		if err := (sshConfig{Program: p}).check(); (err == nil) != ok {
			t.Errorf("%q: %v", p, err)
		}
	}
	if (sshConfig{}).program() != "ssh" {
		t.Error("no default")
	}
	cfg, err := readConfig(writeConfig(t, "[ssh]\nprogram = \"/opt/ssh\"\n"))
	if err != nil || cfg.SSH.Program != "/opt/ssh" {
		t.Fatalf("%+v %v", cfg.SSH, err)
	}
}

// sshFailure tells what ssh would have asked from other failures.
func TestSSHFailure(t *testing.T) {
	exit255 := exitWith(t, 255)
	for stderr, want := range map[string]bool{
		"me@h: Permission denied (publickey,password).\r\n":                               true,
		"Host key verification failed.\r\n":                                               true,
		"ssh: Could not resolve hostname h: Name or service not known\r\n":                false,
		"Warning: Permanently added 'h'.\r\nssh: connect to host h port 22: No route\r\n": false,
	} {
		err := sshFailure(fakeHost, exit255, stderr)
		if errors.Is(err, errSSHNeedsTerminal) != want {
			t.Errorf("%q: %v", stderr, err)
		}
		if strings.Contains(err.Error(), "Warning") {
			t.Errorf("the warning was given as the reason: %v", err)
		}
	}
	if err := sshFailure(fakeHost, exitWith(t, 1), "Permission denied\n"); errors.Is(err, errSSHNeedsTerminal) {
		t.Errorf("not ssh's own failure: %v", err)
	}
	if err := sshFailure(fakeHost, exit255, "evil\x1b]0;x\x07\n"); strings.ContainsRune(err.Error(), 0x1b) {
		t.Errorf("unsafe %q", err.Error())
	}
}

// exitWith is the error of a program that exited with code.
func exitWith(t *testing.T, code int) error {
	t.Helper()
	err := exec.Command("sh", "-c", "exit "+strconv.Itoa(code)).Run()
	if err == nil {
		t.Fatal("no error")
	}
	return err
}

// cancelAfterBytes is a progress that cancels the job once bytes have been copied.
type cancelAfterBytes struct {
	noProgress
	cancel context.CancelFunc
}

func (c cancelAfterBytes) addBytes(n int64) {
	if n > 0 {
		c.cancel()
	}
}

// A download goes on after a remote file that cannot be read, and a cancel stops it within
// a read, leaving no temporary file.
func TestSFTPDownloadFailsHalfwayAndCancels(t *testing.T) {
	_, root, _ := sftpReg(t, "")
	writeFiles(t, root, "alpha", "a")
	writeFiles(t, root, "secret", "locked")
	writeFiles(t, root, strings.Repeat("b", 4*sftpReadMax), "big")
	writeFiles(t, root, "gamma", "c")
	if err := os.Chmod(filepath.Join(root, "locked"), 0); err != nil {
		t.Fatal(err)
	}
	_, s := newFakeSource(t)
	if err := s.connect(); err != nil {
		t.Fatal(err)
	}
	listed, err := s.List("/")
	if err != nil {
		t.Fatal(err)
	}
	byName := func(names ...string) []transferItem {
		var items []transferItem
		for _, n := range names {
			for _, f := range listed {
				if f.Name == n {
					items = append(items, cleanItem(f))
				}
			}
		}
		return items
	}
	dst := t.TempDir()
	_, err = importBatch(context.Background(), byName("a", "locked", "c"), s, dst, fileID{}, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "locked") || strings.Contains(err.Error(), "a:") {
		t.Errorf("error %v", err)
	}
	if readFile(t, filepath.Join(dst, "a")) != "alpha" || readFile(t, filepath.Join(dst, "c")) != "gamma" {
		t.Error("the others were not copied")
	}
	assertGone(t, filepath.Join(dst, "locked"))

	dst = t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = importBatch(ctx, byName("big", "c"), s, dst, fileID{}, copyOptions{}, cancelAfterBytes{cancel: cancel})
	if !isCancel(err) {
		t.Fatalf("error %v", err)
	}
	if got := entries(t, dst); len(got) != 0 {
		t.Errorf("left %q", got)
	}
}

// The palette's SFTP Connect asks for the target and connects the active pane.
func TestSFTPConnectPrompt(t *testing.T) {
	m, root, _, _ := sftpModel(t, "")
	mkdirs(t, root, "srv/www")
	m.openSFTPConnect()
	m = typeText(t, m, "fakehost/srv/www")
	m = send(t, m, press(tea.KeyEnter))
	if !isSFTP(m.leftPane.source) || m.leftPane.path != "/srv/www" || top(m) != nil {
		t.Fatalf("pane on %T at %q, %T on top, log %+v", m.leftPane.source, m.leftPane.path, top(m), m.errLog)
	}
	m.openSFTPConnect()
	m = typeText(t, m, "-oProxyCommand=x")
	m = send(t, m, press(tea.KeyEnter))
	assertLog(t, m, "is not a host ssh can be given")
}

// A listing counts only its own bytes: one made while a download runs on the same
// connection is whole, however much the download brings.
func TestSFTPListingDuringADownload(t *testing.T) {
	_, root, _ := sftpReg(t, "")
	const n = 300
	mkdirs(t, root, "many")
	for i := range n {
		writeFiles(t, filepath.Join(root, "many"), "x", "file-"+strconv.Itoa(i))
	}
	writeFiles(t, root, strings.Repeat("d", 8<<20), "big")
	old := sftpListBytes
	sftpListBytes = 256 << 10 // Far more than the listing, far less than the download
	t.Cleanup(func() { sftpListBytes = old })
	_, s := newFakeSource(t)
	if err := s.connect(); err != nil {
		t.Fatal(err)
	}
	rc, err := s.Open("/big")
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	done := make(chan error, 1)
	go func() {
		_, err := io.Copy(io.Discard, rc)
		done <- err
	}()
	for range 5 {
		files, err := s.List("/many")
		if err != nil || len(files) != n {
			t.Fatalf("%d entries, %v", len(files), err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// The timeout is of silence: a call that takes longer than sftpTimeout in all, with bytes
// coming all along, goes through.
func TestSFTPTimeoutIsIdle(t *testing.T) {
	_, root, _ := sftpReg(t, "slow")
	writeFiles(t, root, strings.Repeat("s", 2*sftpReadMax), "slow-file")
	old := sftpTimeout
	sftpTimeout = 3 * fakeSlowRead
	t.Cleanup(func() { sftpTimeout = old })
	_, s := newFakeSource(t)
	if err := s.connect(); err != nil {
		t.Fatal(err)
	}
	rc, err := s.Open("/slow-file")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	b, err := io.ReadAll(rc)
	if err != nil || len(b) != 2*sftpReadMax {
		t.Fatalf("read %d: %v", len(b), err)
	}
	if took := time.Since(start); took < sftpTimeout {
		t.Skipf("the read took %v, not more than the timeout: nothing shown", took)
	}
	_ = rc.Close()
}

// Links that cannot be looked at (the server does not answer) make the listing say so; it
// keeps its entries.
func TestSFTPListingReportsLinksNotRead(t *testing.T) {
	_, root, _ := sftpReg(t, "hanglinks")
	writeFiles(t, root, "x", "f")
	if err := os.Symlink("f", filepath.Join(root, "ln")); err != nil {
		t.Fatal(err)
	}
	old := sftpTimeout
	sftpTimeout = 300 * time.Millisecond
	t.Cleanup(func() { sftpTimeout = old })
	_, s := newFakeSource(t)
	if err := s.connect(); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Open("/nothing"); err == nil || !strings.Contains(err.Error(), "fakehost:/nothing") {
		t.Errorf("open: %v", err)
	}
	files, err := s.List("/")
	if len(files) != 2 || err == nil || !strings.Contains(err.Error(), "symlinks could not be looked at") {
		t.Fatalf("%d entries, %v", len(files), err)
	}
}

// killLinks ends every link of s's connection, as ssh going away would.
func killLinks(t *testing.T, s *sftpSource) {
	t.Helper()
	s.conn.mu.Lock()
	var procs []*sshProc
	for i := range s.conn.slots {
		if l := s.conn.slots[i].cur; l != nil {
			procs = append(procs, l.proc)
		}
	}
	s.conn.mu.Unlock()
	for _, p := range procs {
		_ = p.cmd.Process.Kill()
		<-p.done
	}
}

// A connection that comes back needing a login (its master expired) offers the terminal
// on Ctrl+R, once, and logs in through it.
func TestSFTPRedialNeedsTerminal(t *testing.T) {
	m, root, _, _ := sftpModel(t, "")
	writeFiles(t, root, "x", "f")
	m = connectLeft(t, m, fakeHost, "/")
	src := m.leftPane.source.(*sftpSource)
	killLinks(t, src)
	_, _ = src.Stat("/f") // Finds the links gone
	t.Setenv(fakeSSHMode, "auth")
	m.errLog = nil
	m = send(t, m, tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	m = send(t, m, tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	offers := 0
	for _, md := range m.modals {
		if _, ok := md.(sftpLoginOffer); ok {
			offers++
		}
	}
	if offers != 1 || m.toast != "" {
		t.Fatalf("%d offers, toast %q, modals %+v", offers, m.toast, m.modals)
	}
	assertLog(t, m, "Permission denied")
	stubExec(t, func(c *exec.Cmd) error {
		t.Setenv(fakeSSHMode, "")
		return c.Run()
	})
	m = send(t, m, key('y'))
	if m.leftPane.source != Source(src) || len(m.modals) != 0 {
		t.Fatalf("pane on %T, modals %+v, log %+v", m.leftPane.source, m.modals, m.errLog)
	}
	if _, err := src.Stat("/f"); err != nil {
		t.Errorf("not connected again: %v", err)
	}
}

// A copy out being planned holds its connection, though the pane went elsewhere.
func TestSFTPPlanHoldsTheConnection(t *testing.T) {
	m, root, _, local := sftpModel(t, "")
	writeFiles(t, root, "data", "f")
	m = connectLeft(t, m, fakeHost, "/")
	m = cursorTo(t, m, "f")
	plan := m.transfer(false)
	m = send(t, m, m.leftPane.loadDirectoryCmd(localFS{}, local, "")())
	if n := m.sftp.count(); n != 1 {
		t.Fatalf("closed while the copy is planned (%d)", n)
	}
	m = drive(t, m, plan)
	if readFile(t, filepath.Join(local, "f")) != "data" {
		t.Fatalf("not copied: %+v", m.errLog)
	}
	m = send(t, m, tea.WindowSizeMsg{Width: 84, Height: 28})
	if n := m.sftp.count(); n != 0 || len(m.planning) != 0 {
		t.Errorf("%d connections, planning %v", n, m.planning)
	}
}

// Nothing records a master once Twin quits.
func TestSFTPNoMasterAfterQuit(t *testing.T) {
	reg := newSSHRegistry()
	reg.closeAll()
	if err := reg.addMaster("ssh", fakeHost); !errors.Is(err, errSFTPClosed) {
		t.Errorf("addMaster: %v", err)
	}
	if reg.newSource(fakeHost, "ssh") != nil {
		t.Error("a source after quitting")
	}
}

// A server that trickles a byte now and then never lets a read end by the idle timeout:
// cancelling ends it at once (after sftpCancelGrace), a whole download included, and its
// limit in all ends it without.
func TestSFTPTrickle(t *testing.T) {
	_, root, _ := sftpReg(t, "trickle")
	// Small enough for one SFTP request a read, which pkg/sftp asks again for what is short.
	writeFiles(t, root, strings.Repeat("t", 20<<10), "trickle")
	old := sftpTimeout
	sftpTimeout = 4 * fakeTrickle // Never silent that long
	t.Cleanup(func() { sftpTimeout = old })
	_, s := newFakeSource(t)
	if err := s.connect(); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	rc, err := s.OpenContext(ctx, "/trickle")
	if err != nil {
		t.Fatal(err)
	}
	time.AfterFunc(300*time.Millisecond, cancel)
	start := time.Now()
	_, err = rc.Read(make([]byte, 20<<10))
	if !isCancel(err) || time.Since(start) > 300*time.Millisecond+sftpCancelGrace+2*time.Second {
		t.Fatalf("read: %v after %v", err, time.Since(start))
	}
	_ = rc.Close()

	// The limit in all.
	oldRate := sftpMinRate
	sftpMinRate = 1 << 20
	t.Cleanup(func() { sftpMinRate = oldRate })
	rc, err = s.Open("/trickle") // The listing dials the main link again
	if err != nil {
		if _, lerr := s.List("/"); lerr != nil {
			t.Fatal(lerr)
		}
		if rc, err = s.Open("/trickle"); err != nil {
			t.Fatal(err)
		}
	}
	start = time.Now()
	_, err = rc.Read(make([]byte, 20<<10))
	if !errors.Is(err, errSFTPTooSlow) || time.Since(start) > sftpReadLimit(20<<10)+2*time.Second {
		t.Fatalf("read: %v after %v", err, time.Since(start))
	}

	// A download, cancelled: the job returns promptly.
	if _, err := s.List("/"); err != nil {
		t.Fatal(err)
	}
	sftpMinRate = oldRate
	listed, err := s.List("/")
	if err != nil || len(listed) != 1 {
		t.Fatalf("%v %+v", err, listed)
	}
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	time.AfterFunc(300*time.Millisecond, cancel)
	dst := t.TempDir()
	start = time.Now()
	_, err = importBatch(ctx, []transferItem{cleanItem(listed[0])}, s, dst, fileID{}, copyOptions{}, noProgress{})
	if !isCancel(err) || time.Since(start) > 300*time.Millisecond+sftpCancelGrace+2*time.Second {
		t.Fatalf("import: %v after %v", err, time.Since(start))
	}
	if got := entries(t, dst); len(got) != 0 {
		t.Errorf("left %q", got)
	}
}

// A listing whose links take it past its deadline says so.
func TestSFTPListingPastItsDeadline(t *testing.T) {
	_, root, _ := sftpReg(t, "slowlinks")
	const links = 100
	for i := range links {
		if err := os.Symlink("x", filepath.Join(root, "ln"+strconv.Itoa(i))); err != nil {
			t.Fatal(err)
		}
	}
	old := sftpTimeout
	sftpTimeout = fakeSlowRead * 5 / 2 // Never silent that long; the deadline is 10 reads, 13 rounds of 8 come
	t.Cleanup(func() { sftpTimeout = old })
	_, s := newFakeSource(t)
	if err := s.connect(); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	files, err := s.List("/")
	if err == nil || !strings.Contains(err.Error(), "took longer than") || len(files) != links {
		t.Fatalf("%d entries, %v", len(files), err)
	}
	if took := time.Since(start); took > sftpListDeadline()+sftpCancelGrace+2*time.Second {
		t.Errorf("took %v", took)
	}
}

// A reload that fails for the connection keeps the listing shown; ssh's own "ssh:" is not
// said twice; a runtime folder with a longer path than /tmp's form is still taken.
func TestSFTPSmallFixes(t *testing.T) {
	m, root, _, _ := sftpModel(t, "")
	writeFiles(t, root, "x", "a", "b")
	m = connectLeft(t, m, fakeHost, "/")
	src := m.leftPane.source.(*sftpSource)
	src.conn.close() // The connection is gone: every listing fails for it
	m = send(t, m, tea.KeyPressMsg{Code: 'r', Mod: tea.ModCtrl})
	if n := len(m.leftPane.all); n != 3 || !isSFTP(m.leftPane.source) {
		t.Errorf("listing after a failed reload: %+v", m.leftPane.all)
	}
	assertLog(t, m, "connection is closed")

	if err := sshFailure(fakeHost, exitWith(t, 255), "ssh: connect to host h port 22: Connection refused\r\n"); strings.Contains(err.Error(), "ssh: ssh:") {
		t.Errorf("%v", err)
	}

	base, err := os.MkdirTemp("", "tw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })
	rt := filepath.Join(base, "abcdefghijklm") // Too long for the old rule, which counted the /tmp form
	if err := os.Mkdir(rt, 0o700); err != nil {
		t.Fatal(err)
	}
	if len(filepath.Join(rt, "twin", "ssh", "42")) > sshPathMax {
		t.Skipf("the temporary folder %s is too long for the case", base)
	}
	dir, err := sshControlDir(func(k string) string { return map[string]string{"XDG_RUNTIME_DIR": rt}[k] }, 42)
	if err != nil || dir != filepath.Join(rt, "twin", "ssh", "42") {
		t.Errorf("%s %v", dir, err)
	}
}

// An archive entered from a remote pane keeps the connection: leaving it goes back there.
func TestSFTPArchiveKeepsTheConnection(t *testing.T) {
	m, root, _, _ := sftpModel(t, "")
	writeArchive(t, root, "a.zip", zipBytes(t, zm{name: "in.txt", body: "inside"}))
	m = connectLeft(t, m, fakeHost, "/")
	src := m.leftPane.source
	m = enterArchive(t, m, "a.zip")
	if _, ok := m.leftPane.source.(*archiveSource); !ok {
		t.Fatalf("pane on %T: %+v", m.leftPane.source, m.errLog)
	}
	if n := m.sftp.count(); n != 1 {
		t.Fatalf("closed while an archive of it is shown (%d)", n)
	}
	m = send(t, m, press(tea.KeyEscape))
	if m.leftPane.source != src || m.leftPane.path != "/" {
		t.Fatalf("left to %T at %q: %+v", m.leftPane.source, m.leftPane.path, m.errLog)
	}
}
