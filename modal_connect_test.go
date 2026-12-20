package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// connectDialog is the Connect dialog on top of m's stack.
func connectDialog(t *testing.T, m model) connectModal {
	t.Helper()
	c, ok := top(m).(connectModal)
	if !ok {
		t.Fatalf("on top: %T", top(m))
	}
	return c
}

// connectModel is sftpModel with the remote home made and HOME's ssh config config.
func connectModel(t *testing.T, mode, config string) (model, string, string) {
	t.Helper()
	m, root, log, _ := sftpModel(t, mode)
	mkdirs(t, root, "home/user", "srv/www")
	pickerHome(t, config)
	return m, root, log
}

// Alt+S opens the dialog for the active pane; what is typed is read as it is typed, and
// Enter connects it, closes the dialog and remembers the target. Esc and Alt+S close it.
func TestConnectTypedTarget(t *testing.T) {
	m, _, _ := connectModel(t, "", "")
	m = send(t, m, alt('s'))
	connectDialog(t, m)
	m = typeText(t, m, "fakehost/srv/www")
	if screen := ansi.Strip(m.render()); !strings.Contains(screen, "Enter connects to fakehost, /srv/www") {
		t.Errorf("no preview:\n%s", screen)
	}
	m = send(t, m, press(tea.KeyEnter))
	if !isSFTP(m.leftPane.source) || m.leftPane.path != "/srv/www" || top(m) != nil || len(m.errLog) != 0 {
		t.Fatalf("pane on %T at %q, %T on top, log %+v", m.leftPane.source, m.leftPane.path, top(m), m.errLog)
	}
	if want := []savedRemote{{Host: "fakehost", Path: "/srv/www"}}; !slices.Equal(m.remotes, want) {
		t.Errorf("recent %+v, want %+v", m.remotes, want)
	}
	for _, k := range []tea.KeyPressMsg{press(tea.KeyEscape), alt('s')} {
		if next := send(t, send(t, m, alt('s')), k); top(next) != nil {
			t.Errorf("%s leaves %T open", k, top(next))
		}
	}
}

// A target ssh could not be given is refused in the dialog's note, before ssh runs; so is
// an empty field.
func TestConnectRefusesBadTargets(t *testing.T) {
	m, _, log := connectModel(t, "", "")
	m = send(t, send(t, m, tea.WindowSizeMsg{Width: 300, Height: 24}), alt('s'))
	for typed, want := range map[string]string{
		"":                 "Type [user@]host",
		"-oProxyCommand=x": "is not a host ssh can be given",
		"box:99999":        "out of range",
		"@box":             "the user before",
	} {
		c := connectDialog(t, m)
		c.input.SetValue(typed)
		m.modals = []modal{c}
		if typed != "" && !strings.Contains(ansi.Strip(m.render()), want) {
			t.Errorf("%q: no live note %q:\n%s", typed, want, ansi.Strip(m.render()))
		}
		next := send(t, m, press(tea.KeyEnter))
		if c := connectDialog(t, next); !strings.Contains(c.note, want) || c.connecting {
			t.Errorf("%q: note %q, connecting %v", typed, c.note, c.connecting)
		}
		if len(next.errLog) != 0 || isSFTP(next.leftPane.source) {
			t.Errorf("%q: log %+v, pane on %T", typed, next.errLog, next.leftPane.source)
		}
	}
	if _, err := os.Stat(log); err == nil {
		t.Errorf("ssh ran: %q", fakeArgvs(t, log))
	}
}

// The config's hosts are listed, narrowed down by what is typed; Down picks one and Enter
// connects it on the remote home, by its name; Tab completes a name or takes the picked one.
func TestConnectConfigHosts(t *testing.T) {
	m, _, log := connectModel(t, "", "Host fakehost\n  HostName real.example.org\n  User deploy\nHost other\nHost fakebox\n")
	m = send(t, send(t, m, tea.WindowSizeMsg{Width: 200, Height: 24}), alt('s'))
	screen := ansi.Strip(m.render())
	for _, want := range []string{"SSH hosts", "fakehost", "deploy@real.example.org", "other", "fakebox"} {
		if !strings.Contains(screen, want) {
			t.Errorf("no %q:\n%s", want, screen)
		}
	}
	filtered := typeText(t, m, "oth")
	if got := filtered.connectChoices(connectDialog(t, filtered).input.Value()); len(got) != 1 || got[0].host.Name != "other" {
		t.Errorf("filtered to %+v", got)
	}
	// Tab completes as far as the names agree, then whole.
	tab := press(tea.KeyTab)
	completed := send(t, typeText(t, m, "me@fa"), tab)
	if v := connectDialog(t, completed).input.Value(); v != "me@fake" {
		t.Errorf("Tab gave %q", v)
	}
	if v := connectDialog(t, send(t, typeText(t, completed, "h"), tab)).input.Value(); v != "me@fakehost" {
		t.Errorf("Tab gave %q", v)
	}
	if c := connectDialog(t, send(t, typeText(t, m, "zz"), tab)); !strings.Contains(c.note, "No host") {
		t.Errorf("note %q", c.note)
	}
	if v := connectDialog(t, send(t, send(t, m, press(tea.KeyDown)), tab)).input.Value(); v != "fakehost" {
		t.Errorf("Tab on a host gave %q", v)
	}
	// Up from the first entry goes back to the field; typing too.
	if c := connectDialog(t, send(t, send(t, m, press(tea.KeyDown)), press(tea.KeyUp))); c.cursor != -1 {
		t.Errorf("cursor %d after Down, Up", c.cursor)
	}
	m = send(t, m, press(tea.KeyDown))
	if screen := ansi.Strip(m.render()); !strings.Contains(screen, "Enter connects to fakehost, the home folder") {
		t.Errorf("no preview of the host:\n%s", screen)
	}
	m = send(t, m, press(tea.KeyEnter))
	if !isSFTP(m.leftPane.source) || m.leftPane.path != "/home/user" || top(m) != nil {
		t.Fatalf("pane on %T at %q, %T on top, log %+v", m.leftPane.source, m.leftPane.path, top(m), m.errLog)
	}
	if argv := fakeArgvs(t, log)[0]; !slices.Equal(argv[len(argv)-3:], []string{"--", "fakehost", "sftp"}) || slices.Contains(argv, "deploy") {
		t.Errorf("argv %q", argv)
	}
	if want := []savedRemote{{Host: "fakehost"}}; !slices.Equal(m.remotes, want) {
		t.Errorf("recent %+v", m.remotes)
	}
}

// Recent targets come first, newest first; Delete on one forgets it, and d types, there too.
func TestConnectRecentTargets(t *testing.T) {
	m, _, _ := connectModel(t, "", "Host fakehost\n")
	m.remotes = []savedRemote{{Host: "fakehost", User: "me", Port: 2222, Path: "/srv/www"}, {Host: "old"}}
	m = send(t, m, alt('s'))
	screen := ansi.Strip(m.render())
	if r, h := strings.Index(screen, "Recent"), strings.Index(screen, "SSH hosts"); r < 0 || h < r || !strings.Contains(screen, "me@fakehost:2222  /srv/www") {
		t.Errorf("recent targets not first:\n%s", screen)
	}
	on := send(t, m, press(tea.KeyDown))
	if screen := ansi.Strip(on.render()); !strings.Contains(screen, "[Del] Forget") {
		t.Errorf("no forget hint:\n%s", screen)
	}
	if v := connectDialog(t, send(t, on, press(tea.KeyTab))).input.Value(); v != "me@fakehost:2222/srv/www" {
		t.Errorf("Tab gave %q", v)
	}
	forgot := send(t, on, press(tea.KeyDelete))
	if want := []savedRemote{{Host: "old"}}; !slices.Equal(forgot.remotes, want) || connectDialog(t, forgot).input.Value() != "" {
		t.Errorf("recent %+v, field %q", forgot.remotes, connectDialog(t, forgot).input.Value())
	}
	if typed := send(t, on, key('d')); connectDialog(t, typed).input.Value() != "d" || len(typed.remotes) != 2 {
		t.Errorf("d on a recent target gave %q, recent %+v", connectDialog(t, typed).input.Value(), typed.remotes)
	}
	// Enter on one connects it there, and it moves up front.
	m = send(t, send(t, send(t, m, press(tea.KeyDown)), press(tea.KeyDown)), press(tea.KeyDown))
	m = send(t, m, press(tea.KeyEnter))
	if !isSFTP(m.leftPane.source) || m.leftPane.path != "/home/user" {
		t.Fatalf("pane on %T at %q, log %+v", m.leftPane.source, m.leftPane.path, m.errLog)
	}
	if m.remotes[0] != (savedRemote{Host: "fakehost"}) || len(m.remotes) != 3 {
		t.Errorf("recent %+v", m.remotes)
	}
}

// Recent targets are saved in state.json and read at start, checked: what ssh could not be
// given, a relative or unclean folder, a duplicate and past recentRemotesMax are left out.
func TestConnectRecentTargetsSaved(t *testing.T) {
	_, stateDir := startIn(t, "", `{"remotes": [
		{"host": "a", "user": "u", "port": 22, "path": "/srv"},
		{"host": "-oProxyCommand=x"},
		{"host": "b", "path": "rel"},
		{"host": "c", "path": "/x/../y"},
		{"host": "d", "path": "/e\u001b[2J"},
		{"host": "a", "user": "u", "port": 22},
		{"host": "e", "port": 70000},
		{"host": "f"}, {"host": "g"}, {"host": "h"}, {"host": "i"}, {"host": "j"}, {"host": "k"}, {"host": "l"}, {"host": "m"}, {"host": "n"}, {"host": "o"}]}`)
	m := initialModel()
	if m.startErr != nil {
		t.Fatal(m.startErr)
	}
	var hosts []string
	for _, r := range m.remotes {
		hosts = append(hosts, r.Host)
	}
	if want := []string{"a", "f", "g", "h", "i", "j", "k", "l", "m", "n"}; !slices.Equal(hosts, want) || m.remotes[0].Path != "/srv" {
		t.Fatalf("loaded %+v", m.remotes)
	}

	// A connection is saved first, and forgetting takes it out of the file.
	m = send(t, m, m.rememberRemote(sshTarget{host: "new", port: 2200}, "/home/me", "/home/me")())
	st, err := readState(filepath.Join(stateDir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Remotes) != recentRemotesMax || st.Remotes[0] != (savedRemote{Host: "new", Port: 2200}) || slices.ContainsFunc(st.Remotes, func(r savedRemote) bool { return r.Host == "n" }) {
		t.Errorf("saved %+v", st.Remotes)
	}
	if !slices.Equal(m.remotes, st.Remotes) {
		t.Errorf("model %+v, file %+v", m.remotes, st.Remotes)
	}
	m = send(t, m, m.forgetRemote(sshTarget{host: "a", user: "u", port: 22})())
	if st, _ = readState(filepath.Join(stateDir, "state.json")); slices.ContainsFunc(st.Remotes, func(r savedRemote) bool { return r.Host == "a" }) || len(m.remotes) != len(st.Remotes) {
		t.Errorf("after forget: file %+v, model %+v", st.Remotes, m.remotes)
	}
	data, err := os.ReadFile(filepath.Join(stateDir, "state.json"))
	if err != nil || strings.Contains(string(data), "password") {
		t.Errorf("state %s, %v", data, err)
	}
}

// While it connects the dialog stays, says so and takes only Esc; it closes once
// connected. A failure is its note (and in the log, without a toast), and the dialog takes
// keys again.
func TestConnectWhileConnecting(t *testing.T) {
	m, _, _ := connectModel(t, "", "")
	m = send(t, m, alt('s'))
	m = typeText(t, m, "fakehost")
	next, cmd := m.Update(press(tea.KeyEnter))
	m = next.(model)
	if c := connectDialog(t, m); !c.connecting || cmd == nil {
		t.Fatalf("not connecting: %+v", c)
	}
	if screen := ansi.Strip(m.render()); !strings.Contains(screen, "Connecting to fakehost…") {
		t.Errorf("no connecting line:\n%s", screen)
	}
	m = send(t, m, key('x'))
	if v := connectDialog(t, m).input.Value(); v != "fakehost" {
		t.Errorf("typed while connecting: %q", v)
	}
	m = send(t, m, cmd())
	if top(m) != nil || !isSFTP(m.leftPane.source) {
		t.Fatalf("%T on top, pane on %T", top(m), m.leftPane.source)
	}

	// Refused: the note, and no connection kept.
	f, _, _ := connectModel(t, "refused", "")
	f = send(t, typeText(t, send(t, f, alt('s')), "fakehost"), press(tea.KeyEnter))
	c := connectDialog(t, f)
	if c.connecting || !strings.Contains(c.note, "Connection refused") || f.toast != "" || isSFTP(f.leftPane.source) {
		t.Fatalf("connecting %v, note %q, toast %q", c.connecting, c.note, f.toast)
	}
	assertLog(t, f, "Connection refused")
	if n := f.sftp.count(); n != 0 || len(f.remotes) != 0 {
		t.Errorf("%d connections, recent %+v", n, f.remotes)
	}
	if v := connectDialog(t, send(t, f, key('x'))).input.Value(); v != "fakehostx" {
		t.Errorf("no typing after the failure: %q", v)
	}

	// Esc while connecting: the connection goes on, and the pane goes there.
	e, _, _ := connectModel(t, "", "")
	e = typeText(t, send(t, e, alt('s')), "fakehost")
	next, cmd = e.Update(press(tea.KeyEnter))
	e = send(t, next.(model), press(tea.KeyEscape))
	if top(e) != nil {
		t.Fatalf("%T on top after Esc", top(e))
	}
	if e = send(t, e, cmd()); !isSFTP(e.leftPane.source) {
		t.Errorf("pane on %T", e.leftPane.source)
	}
}

// A host that needs to ask closes the dialog for the login offer; Ctrl+T logs in in the
// terminal at once.
func TestConnectNeedsTerminal(t *testing.T) {
	m, _, _ := connectModel(t, "auth", "")
	m = send(t, typeText(t, send(t, m, alt('s')), "fakehost"), press(tea.KeyEnter))
	if _, ok := top(m).(sftpLoginOffer); !ok || len(m.modals) != 1 {
		t.Fatalf("%T on top of %d", top(m), len(m.modals))
	}

	m, _, log := connectModel(t, "auth", "")
	calls := stubExec(t, func(c *exec.Cmd) error {
		t.Setenv(fakeSSHMode, "") // Logged in
		return c.Run()
	})
	m = send(t, typeText(t, send(t, m, alt('s')), "me@fakehost/srv/www"), ctrl('t'))
	if len(*calls) != 1 || !isSFTP(m.leftPane.source) || m.leftPane.path != "/srv/www" || top(m) != nil {
		t.Fatalf("calls %d, pane on %T at %q, %T on top, log %+v", len(*calls), m.leftPane.source, m.leftPane.path, top(m), m.errLog)
	}
	if login := fakeArgvs(t, log)[0]; !slices.Contains(login, "-N") || !slices.Contains(login, "me") {
		t.Errorf("login argv %q", login)
	}
	if want := []savedRemote{{Host: "fakehost", User: "me", Path: "/srv/www"}}; !slices.Equal(m.remotes, want) {
		t.Errorf("recent %+v", m.remotes)
	}
}

// A connection a pane holds already is shared: the dialog closes at once.
func TestConnectSharedConnection(t *testing.T) {
	m, _, _ := connectModel(t, "", "")
	m = connectLeft(t, m, fakeHost, "/")
	m = send(t, m, press(tea.KeyTab))
	m = send(t, typeText(t, send(t, m, alt('s')), "fakehost/srv"), press(tea.KeyEnter))
	if top(m) != nil || !isSFTP(m.rightPane.source) || m.rightPane.path != "/srv" || m.sftp.count() != 1 {
		t.Fatalf("%T on top, right pane on %T at %q, %d connections", top(m), m.rightPane.source, m.rightPane.path, m.sftp.count())
	}
}

// The drive picker's hosts connect as the dialog does.
func TestConnectFromThePicker(t *testing.T) {
	m, _, _ := connectModel(t, "", "Host fakehost\n")
	(&fakeDrives{lsblk: []string{lsblkNew}}).install(t)
	m = send(t, m, altF1)
	m = send(t, pickerTo(t, m, "hfakehost"), press(tea.KeyEnter))
	if top(m) != nil || !isSFTP(m.leftPane.source) || !slices.Equal(m.remotes, []savedRemote{{Host: "fakehost"}}) {
		t.Fatalf("%T on top, pane on %T, recent %+v", top(m), m.leftPane.source, m.remotes)
	}
}

// The dialog fits any box without panicking, and its list scrolls with the cursor.
func TestConnectSizes(t *testing.T) {
	m, _, _ := connectModel(t, "", "")
	var hosts []sshHost
	for i := range 30 {
		hosts = append(hosts, sshHost{Name: "host" + string(rune('a'+i%26)) + strings.Repeat("x", i)})
	}
	m = send(t, m, alt('s'))
	m = send(t, m, sshHostsMsg{seq: m.sshSeq, hosts: hosts})
	for _, size := range [][2]int{{120, 30}, {40, 12}, {20, 5}, {1, 1}} {
		s := send(t, m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		for range 35 {
			s = send(t, s, press(tea.KeyDown))
		}
		frameFits(t, s, size[0], size[1])
	}
	m = send(t, m, tea.WindowSizeMsg{Width: 80, Height: 20})
	for range 30 {
		m = send(t, m, press(tea.KeyDown))
	}
	if screen := ansi.Strip(m.render()); !strings.Contains(screen, "> "+hosts[29].Name[:8]) {
		t.Errorf("cursor out of view:\n%s", screen)
	}
}

// frameFits fails if m's screen is wider or taller than width×height.
func frameFits(t *testing.T, m model, width, height int) {
	t.Helper()
	lines := strings.Split(m.render(), "\n")
	if len(lines) > max(height, 1) {
		t.Errorf("%dx%d: %d lines", width, height, len(lines))
	}
	for _, l := range lines {
		if w := ansi.StringWidth(l); w > width {
			t.Errorf("%dx%d: a line of %d cells", width, height, w)
		}
	}
}

// A click picks an entry; a double click connects it.
func TestConnectMouse(t *testing.T) {
	m, _, _ := connectModel(t, "", "Host fakehost\nHost other\n")
	m = send(t, m, alt('s'))
	c := connectDialog(t, m)
	width, height := m.activePane().boxSize()
	_, rows, _ := c.layout(&m, width, height)
	y := slices.Index(rows, 1) + m.pickerBox().GetBorderTopSize()
	picked, _ := c.pick(&m, c.entryAt(&m, 3, y), false)
	if picked.(connectModal).cursor != 1 {
		t.Errorf("click at line %d picked %d", y, picked.(connectModal).cursor)
	}
	if s := c.scroll(&m, 1).(connectModal); s.cursor != 0 {
		t.Errorf("wheel to %d", s.cursor)
	}
}

// Saves of the recent targets are numbered: a save dropped for a newer one, or an older
// one's list, is not taken; a forget wins over a remember asked for before it, whatever
// order they run in; a failure is reported; nothing is saved when the state was unread.
func TestConnectRecentSavesInOrder(t *testing.T) {
	_, stateDir := startIn(t, "", `{"remotes": [{"host": "other"}]}`)
	file := filepath.Join(stateDir, "state.json")
	m := initialModel()
	a := sshTarget{host: "a"}
	remember := m.rememberRemote(a, "/home", "/srv")
	forget := m.forgetRemote(a)
	// The forget runs first; the older remember is then dropped, and its reply too.
	m = send(t, m, forget())
	m = send(t, m, remember())
	st, err := readState(file)
	if err != nil {
		t.Fatal(err)
	}
	if want := []savedRemote{{Host: "other"}}; !slices.Equal(st.Remotes, want) || !slices.Equal(m.remotes, want) {
		t.Errorf("file %+v, model %+v", st.Remotes, m.remotes)
	}

	// Run in the other order, the forget still has the last word.
	remember = m.rememberRemote(a, "/home", "/srv")
	forget = m.forgetRemote(a)
	m = send(t, m, remember())
	if !slices.Equal(m.remotes, []savedRemote{{Host: "other"}}) {
		t.Errorf("an older save's list was taken: %+v", m.remotes)
	}
	m = send(t, m, forget())
	if st, _ = readState(file); slices.ContainsFunc(st.Remotes, func(r savedRemote) bool { return r.Host == "a" }) {
		t.Errorf("forgotten target in the file: %+v", st.Remotes)
	}

	// A save of the favorites written after a remember's does not drop it, nor the other
	// way round; a forget whose save never ran is written on exit.
	b := m.rememberRemote(sshTarget{host: "b"}, "/home", "/home")
	favs := m.setFavorites([]string{"/fav"})
	m = send(t, m, favs())
	m = send(t, m, b())
	if st, _ = readState(file); !slices.Equal(st.Favorites, []string{"/fav"}) || st.Remotes[0].Host != "b" {
		t.Fatalf("file %+v", st)
	}
	favs = m.setFavorites([]string{"/fav2"})
	_ = m.forgetRemote(sshTarget{host: "b"}) // Never runs
	m = send(t, m, favs())
	if err := saveOnExit(m); err != nil {
		t.Fatal(err)
	}
	if st, _ = readState(file); !slices.Equal(st.Remotes, []savedRemote{{Host: "other"}}) || !slices.Equal(st.Favorites, []string{"/fav2"}) {
		t.Errorf("after exit %+v", st)
	}

	// A failure is reported.
	m = send(t, m, remotesSavedMsg{seq: m.remoteSaves.asked, err: errors.New("disk full")})
	assertLog(t, m, "recent SFTP targets not saved: disk full")

	// Unread state: kept for the session, never written.
	m.stateUnread = true
	if cmd := m.rememberRemote(sshTarget{host: "c"}, "", ""); cmd != nil || m.remotes[0].Host != "c" {
		t.Errorf("saved with the state unread, or not kept: %+v", m.remotes)
	}
	if cmd := m.forgetRemote(sshTarget{host: "c"}); cmd != nil {
		t.Error("a forget saved with the state unread")
	}
}

// A double click on an entry connects it; Ctrl+T on a picked entry logs in to it in the
// terminal first.
func TestConnectPickedEntry(t *testing.T) {
	m, _, _ := connectModel(t, "", "Host fakehost\n")
	m = send(t, m, alt('s'))
	c := connectDialog(t, m)
	next, cmd := c.pick(&m, 0, true)
	m.modals = []modal{next}
	if c, ok := next.(connectModal); !ok || !c.connecting || cmd == nil {
		t.Fatalf("double click: %T %+v", next, next)
	}
	if m = send(t, m, cmd()); top(m) != nil || !isSFTP(m.leftPane.source) || m.leftPane.path != "/home/user" {
		t.Fatalf("%T on top, pane on %T at %q", top(m), m.leftPane.source, m.leftPane.path)
	}

	m, _, log := connectModel(t, "auth", "Host fakehost\n")
	calls := stubExec(t, func(c *exec.Cmd) error {
		t.Setenv(fakeSSHMode, "")
		return c.Run()
	})
	m = send(t, send(t, send(t, m, alt('s')), press(tea.KeyDown)), ctrl('t'))
	if len(*calls) != 1 || !isSFTP(m.leftPane.source) || top(m) != nil {
		t.Fatalf("calls %d, pane on %T, %T on top", len(*calls), m.leftPane.source, top(m))
	}
	if login := fakeArgvs(t, log)[0]; !slices.Equal(login[len(login)-4:], []string{"-f", "-N", "--", "fakehost"}) {
		t.Errorf("login argv %q", login)
	}
}

// A reply for an older dial is not the dialog's: it applies as without the dialog, which
// keeps waiting for its own connection.
func TestConnectOlderReply(t *testing.T) {
	m, _, _ := connectModel(t, "refused", "")
	m = typeText(t, send(t, m, alt('s')), "fakehost")
	next, first := m.Update(press(tea.KeyEnter))
	m = next.(model)
	old := first()
	c := connectDialog(t, m)
	c.dial++ // As if Enter had been pressed again since
	m.dialSeq++
	m.modals = []modal{c}
	m = send(t, m, old)
	if c := connectDialog(t, m); !c.connecting || c.note != "" {
		t.Errorf("connecting %v, note %q", c.connecting, c.note)
	}
	assertLog(t, m, "Connection refused") // Reported as without the dialog
	if n := m.sftp.count(); n != 0 {
		t.Errorf("%d connections kept", n)
	}
}

// A closed registry is reported at once: the dialog closes rather than say it connects.
func TestConnectRegistryClosed(t *testing.T) {
	m, _, _ := connectModel(t, "", "")
	m.sftp.closeAll()
	m = send(t, typeText(t, send(t, m, alt('s')), "fakehost"), press(tea.KeyEnter))
	if top(m) != nil {
		t.Fatalf("%T on top", top(m))
	}
	assertLog(t, m, "connection is closed")
}

// A paste of several lines is refused, and says so; so is one that cannot be shown.
func TestConnectPasteRefused(t *testing.T) {
	m, _, _ := connectModel(t, "", "")
	m = send(t, m, alt('s'))
	for paste, want := range map[string]string{
		"fakehost\nrm -rf /": "Paste refused: it holds more than one line",
		"fake\x1b[2Jhost":    "Paste refused: it holds characters that cannot be shown",
		"fakehost/srv\n":     "",
	} {
		c := connectDialog(t, send(t, m, tea.PasteMsg{Content: paste}))
		if c.note != want || (want == "") != (c.input.Value() == strings.TrimRight(paste, "\n")) {
			t.Errorf("%q: note %q, field %q", paste, c.note, c.input.Value())
		}
	}
}
