package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

var (
	altF1 = tea.KeyPressMsg{Code: tea.KeyF1, Mod: tea.ModAlt}
	altF2 = tea.KeyPressMsg{Code: tea.KeyF2, Mod: tea.ModAlt}
)

// pickerHome points HOME at a new folder whose ~/.ssh/config is config ("" for none), so
// the picker never reads the user's own.
func pickerHome(t *testing.T, config string) {
	t.Helper()
	files := map[string]string{}
	if config != "" {
		files["config"] = config
	}
	sshHome(t, files)
}

// picker is the drive picker on top of m's stack.
func picker(t *testing.T, m model) drivesModal {
	t.Helper()
	if len(m.modals) == 0 {
		t.Fatal("no dialog open")
	}
	d, ok := m.modals[len(m.modals)-1].(drivesModal)
	if !ok {
		t.Fatalf("on top: %T", m.modals[len(m.modals)-1])
	}
	return d
}

// pickerTo moves the picker's cursor to the entry with key, by Down from the top.
func pickerTo(t *testing.T, m model, key string) model {
	t.Helper()
	m = send(t, m, press(tea.KeyHome))
	for range pickerEntries(&m) {
		if picker(t, m).key == key {
			return m
		}
		m = send(t, m, press(tea.KeyDown))
	}
	t.Fatalf("no entry %q in %v", key, pickerEntries(&m))
	return m
}

// The picker opens for either pane, making it the active one, and its key closes it; the
// other pane's key moves it there.
func TestDrivePickerOpensPerPane(t *testing.T) {
	pickerHome(t, "Host web\n  HostName web.example.org\n  User deploy\n  Port 2222\n")
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	m = send(t, m, tea.WindowSizeMsg{Width: 160, Height: 30})
	f := &fakeDrives{lsblk: []string{lsblkNew}}
	f.install(t)

	m = send(t, m, altF2)
	if d := picker(t, m); d.side != sideRight || d.paneID != m.rightPane.id || !m.rightPane.active || m.leftPane.active {
		t.Fatalf("right picker: %+v, right active %v", d, m.rightPane.active)
	}
	screen := ansi.Strip(m.render())
	for _, want := range []string{"STICK", "My Files", "not mounted", "/run/media/me/STICK", "SSH hosts", "web", "deploy@web.example.org:2222", "Cruzer"} {
		if !strings.Contains(screen, want) {
			t.Errorf("picker lacks %q:\n%s", want, screen)
		}
	}
	// It is drawn in the right pane's place: the left pane's border is still there.
	if lines := strings.Split(screen, "\n"); !strings.Contains(lines[0], filepath.Base(dir)) || strings.Index(lines[1], "Drives") < 80 {
		t.Errorf("not in the right pane's place:\n%s", screen)
	}
	if loops := slices.ContainsFunc(pickerEntries(&m), func(e pickEntry) bool { return strings.Contains(e.vol.path, "loop") }); loops {
		t.Error("a loop device is listed")
	}

	m = send(t, m, altF2)
	if len(m.modals) != 0 {
		t.Fatal("Alt+F2 did not close the right picker")
	}
	m = send(t, m, altF1)
	if d := picker(t, m); d.side != sideLeft || !m.leftPane.active {
		t.Fatalf("left picker: %+v", d)
	}
	m = send(t, m, altF2)
	if d := picker(t, m); d.side != sideRight || len(m.modals) != 1 || !m.rightPane.active {
		t.Fatalf("Alt+F2 over the left picker: %+v, %d dialogs", d, len(m.modals))
	}
	m = send(t, m, press(tea.KeyEscape))
	if len(m.modals) != 0 {
		t.Fatal("Esc did not close it")
	}
	// The palette reaches it too, by name.
	m = runAction(t, m, drivesLeftAction)
	if picker(t, m).side != sideLeft {
		t.Fatal("palette")
	}
}

// Up, Down, Home, End and PgDn move over the entries only, never onto a heading.
func TestDrivePickerNavigation(t *testing.T) {
	pickerHome(t, "Host a\nHost b\n")
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	f := &fakeDrives{lsblk: []string{lsblkNew}}
	f.install(t)
	m = send(t, m, altF1)
	entries := pickerEntries(&m)
	keys := make([]string, len(entries))
	for i, e := range entries {
		keys[i] = e.key()
	}
	want := []string{"v/dev/nvme0n1p1", "v/dev/nvme0n1p2", "v/dev/mapper/home", "v/dev/sda2", "v/dev/sdb1", "v/dev/sdb2", "ha", "hb"}
	if !slices.Equal(keys, want) {
		t.Fatalf("entries %q, want %q", keys, want)
	}
	if picker(t, m).key != "" && picker(t, m).key != want[0] {
		t.Fatalf("starts on %q", picker(t, m).key)
	}
	m = send(t, m, press(tea.KeyDown))
	if got := picker(t, m).key; got != want[1] {
		t.Fatalf("Down: %q", got)
	}
	m = send(t, m, press(tea.KeyEnd))
	if got := picker(t, m).key; got != "hb" {
		t.Fatalf("End: %q", got)
	}
	m = send(t, m, press(tea.KeyDown))
	if got := picker(t, m).key; got != "hb" {
		t.Fatalf("Down past the end: %q", got)
	}
	m = send(t, m, press(tea.KeyHome))
	m = send(t, m, press(tea.KeyPgDown))
	if got := picker(t, m).key; got == want[0] {
		t.Fatal("PgDn did not move")
	}
	// A new listing keeps the cursor on its entry, wherever it moved to.
	m = pickerTo(t, m, "v/dev/sdb2")
	m = send(t, m, drivesListedMsg{seq: m.driveSeq, list: mustParse(t, stickJSON("u1")+"")})
	if got := picker(t, m).key; got != "v/dev/sdb2" {
		// sdb2 is gone: the cursor stays at the same place, clamped.
		if i := picker(t, m).index(pickerEntries(&m)); i < 0 {
			t.Fatalf("cursor lost: %q", got)
		}
	}
}

func mustParse(t *testing.T, out string) driveListing {
	t.Helper()
	l, err := parseLsblk([]byte(out), "")
	if err != nil {
		t.Fatal(err)
	}
	return withMountDevs(l)
}

// Enter on a mounted filesystem moves the picker's pane to its mount point and closes it.
func TestDrivePickerEnterMounted(t *testing.T) {
	pickerHome(t, "")
	dir, mnt := t.TempDir(), t.TempDir()
	m := newTestModel(t, dir, dir)
	f := &fakeDrives{lsblk: []string{stickJSON("u1", mnt)}}
	f.install(t)
	m = send(t, m, altF2)
	m = pickerTo(t, m, "v/dev/sdd1")
	m = send(t, m, press(tea.KeyEnter))
	if len(m.modals) != 0 || m.rightPane.path != mnt || m.leftPane.path != dir {
		t.Fatalf("right pane on %q, left %q, %d dialogs", m.rightPane.path, m.leftPane.path, len(m.modals))
	}
	if calls := f.udisksCalls(); len(calls) != 0 {
		t.Fatalf("ran %q", calls)
	}
}

// Enter on a filesystem that is not mounted mounts it, then the pane that asked goes there.
func TestDrivePickerEnterMounts(t *testing.T) {
	pickerHome(t, "")
	dir, mnt := t.TempDir(), t.TempDir()
	m := newTestModel(t, dir, dir)
	f := &fakeDrives{lsblk: []string{stickJSON("u1"), stickJSON("u1"), stickJSON("u1", mnt)}, mountOut: "Mounted /dev/sdd1 at " + mnt + ".\n"}
	f.install(t)
	m = send(t, m, altF2)
	if s := ansi.Strip(m.render()); !strings.Contains(s, "not mounted") || !strings.Contains(s, "[Enter] Mount") {
		t.Fatalf("not shown as unmounted:\n%s", s)
	}
	m = pickerTo(t, m, "v/dev/sdd1")
	m = send(t, m, press(tea.KeyEnter))
	if got := f.udisksCalls(); !slices.Equal(got, []string{"udisksctl mount --block-device=/dev/sdd1 --no-user-interaction"}) {
		t.Fatalf("calls %q", got)
	}
	if len(m.modals) != 0 || m.rightPane.path != mnt || m.leftPane.path != dir || len(m.driveDoing) != 0 {
		t.Fatalf("right pane on %q, %d dialogs, doing %v", m.rightPane.path, len(m.modals), m.driveDoing)
	}
	if !m.driveList.read || !m.driveList.volumes[0].mounted() {
		t.Fatal("the drives were not read again")
	}
}

// A mount that ends for a pane no longer shown, or whose picker is closed, moves nothing
// and says where it went; a picker of another pane stays open.
func TestDriveMountedStale(t *testing.T) {
	pickerHome(t, "")
	dir, mnt := t.TempDir(), t.TempDir()
	m := newTestModel(t, dir, dir)
	f := &fakeDrives{lsblk: []string{stickJSON("u1", mnt)}}
	f.install(t)
	m = send(t, m, altF1)
	m = send(t, m, driveMountedMsg{dev: "/dev/sdd1", mountPoint: mnt, paneID: 99})
	if m.leftPane.path != dir || m.rightPane.path != dir || len(m.modals) != 1 {
		t.Fatalf("a mount for no pane moved one: %q %q, %d dialogs", m.leftPane.path, m.rightPane.path, len(m.modals))
	}
	said := m
	if cmd := (driveMountedMsg{dev: "/dev/sdd1", mountPoint: mnt, paneID: m.rightPane.id}).apply(&said); cmd == nil ||
		said.notice != "Mounted at "+mnt || len(said.modals) != 1 {
		t.Fatalf("notice %q, %d dialogs (the left picker must stay)", said.notice, len(said.modals))
	}
	m = send(t, m, driveMountedMsg{dev: "/dev/sdd1", mountPoint: mnt, paneID: m.rightPane.id})
	if m.rightPane.path != dir || m.leftPane.path != dir || len(m.modals) != 1 {
		t.Fatalf("right pane %q, left %q, %d dialogs (the left picker must stay)", m.rightPane.path, m.leftPane.path, len(m.modals))
	}
	// A listing older than the last one asked for is dropped, and the picker says reading.
	m.driveSeq++
	if !strings.Contains(ansi.Strip(m.render()), "Reading") {
		t.Error("no reading while a listing is under way")
	}
	m = send(t, m, drivesListedMsg{seq: m.driveSeq - 1, list: mustParse(t, stickJSON("u9"))})
	if m.driveList.volumes[0].id.uuid != "u1" {
		t.Fatal("a stale listing was installed")
	}
}

// u unmounts without asking; what the listing shown refuses is the note, with nothing run.
func TestDrivePickerUnmount(t *testing.T) {
	pickerHome(t, "")
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	f := &fakeDrives{lsblk: []string{stickJSON("u1", "/mnt/a")}}
	f.onUdisks = func(verb string) {
		if verb == "unmount" {
			f.lsblk = []string{stickJSON("u1")}
		}
	}
	f.install(t)
	m = send(t, m, altF1)
	m = pickerTo(t, m, "v/dev/sdd1")
	var unmounted []tea.Msg
	pending := sendDropping(t, m, key('u'), func(msg tea.Msg) bool {
		_, ok := msg.(driveUnmountedMsg)
		if ok {
			unmounted = append(unmounted, msg)
		}
		return ok
	})
	if len(unmounted) != 1 || pending.driveDoing["/dev/sdd1"] != "unmounting…" || !strings.Contains(ansi.Strip(pending.render()), "unmounting…") {
		t.Fatalf("not shown unmounting: %v", pending.driveDoing)
	}
	if m = send(t, pending, unmounted[0]); len(m.driveDoing) != 0 {
		t.Fatalf("doing after the result: %v", m.driveDoing)
	}
	if got := f.udisksCalls(); !slices.Equal(got, []string{"udisksctl unmount --block-device=/dev/sdd1 --no-user-interaction"}) {
		t.Fatalf("calls %q", got)
	}
	if picker(t, m).note != "" || m.driveList.volumes[0].mounted() || len(m.driveDoing) != 0 {
		t.Fatalf("note %q, listing %+v", picker(t, m).note, m.driveList.volumes)
	}
	// Now it is not mounted: u says so.
	m = send(t, m, key('u'))
	if note := picker(t, m).note; !strings.Contains(note, "not mounted") || len(f.udisksCalls()) != 1 {
		t.Fatalf("note %q, calls %q", note, f.udisksCalls())
	}
	if !strings.Contains(ansi.Strip(m.render()), "not mounted") {
		t.Error("the note is not shown")
	}
	// The next key clears it.
	if m = send(t, m, press(tea.KeyDown)); picker(t, m).note != "" {
		t.Error("the note stayed")
	}

	// A system filesystem.
	f = &fakeDrives{lsblk: []string{lsblkNew}}
	f.install(t)
	m = send(t, m, key('r'))
	m = pickerTo(t, m, "v/dev/nvme0n1p2")
	m = send(t, m, key('u'))
	if note := picker(t, m).note; !strings.Contains(note, "system mount") || len(f.udisksCalls()) != 0 {
		t.Fatalf("note %q, calls %q", note, f.udisksCalls())
	}
}

// p asks first, naming the disk, through a guarded question; the refusals of the listing
// are the note, with no question.
func TestDrivePickerPowerOff(t *testing.T) {
	pickerHome(t, "")
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	f := &fakeDrives{lsblk: []string{stickJSON("u1", "/mnt/a")}}
	f.onUdisks = func(verb string) {
		if verb == "unmount" {
			f.lsblk = []string{stickJSON("u1")}
		}
	}
	f.install(t)
	m = send(t, m, altF1)
	m = pickerTo(t, m, "v/dev/sdd1")
	m = send(t, m, key('p'))
	c, ok := m.modals[len(m.modals)-1].(confirmModal)
	if !ok || !strings.Contains(c.prompt, "/dev/sdd (Stick)") {
		t.Fatalf("no question naming the disk: %T %+v", m.modals[len(m.modals)-1], m.modals)
	}
	// The picker stays drawn under the question, which is in the status bar.
	if s := ansi.Strip(m.render()); !strings.Contains(s, "SSH hosts") || !strings.Contains(s, "Power off /dev/sdd (Stick)?") {
		t.Fatalf("screen:\n%s", s)
	}
	// Armed: a y right after p does not answer it.
	now := goldenNow()
	clock := m.keyClock
	m.keyClock = func() time.Time { return now }
	m = send(t, m, key('y'))
	if _, ok := m.modals[len(m.modals)-1].(confirmModal); !ok || len(f.udisksCalls()) != 0 {
		t.Fatalf("a y typed on answered it: %q", f.udisksCalls())
	}
	m.keyClock = clock
	m = send(t, m, key('y'))
	if got := f.udisksCalls(); !slices.Equal(got, []string{
		"udisksctl unmount --block-device=/dev/sdd1 --no-user-interaction",
		"udisksctl power-off --block-device=/dev/sdd --no-user-interaction",
	}) {
		t.Fatalf("calls %q", got)
	}
	if len(m.errLog) != 0 || len(m.driveDoing) != 0 {
		t.Fatalf("errors %+v, doing %v", m.errLog, m.driveDoing)
	}
	picker(t, m) // Still open

	// n says no; nothing runs.
	f = &fakeDrives{lsblk: []string{stickJSON("u1")}}
	f.install(t)
	m = send(t, m, key('r'))
	m = pickerTo(t, m, "v/dev/sdd1")
	m = send(t, m, key('p'))
	m = send(t, m, key('n'))
	if picker(t, m); len(f.udisksCalls()) != 0 {
		t.Fatalf("calls %q", f.udisksCalls())
	}

	// Refusals: a system disk, a fixed one, a blocked one.
	f = &fakeDrives{lsblk: []string{lsblkNew}}
	f.install(t)
	m = send(t, m, key('r'))
	for dev, want := range map[string]string{"v/dev/nvme0n1p2": "system mount", "v/dev/sda2": "system mount"} {
		m = pickerTo(t, m, dev)
		m = send(t, m, key('p'))
		if note := picker(t, m).note; !strings.Contains(note, want) {
			t.Errorf("%s: note %q", dev, note)
		}
	}
	fixed := strings.NewReplacer(`"rm":true`, `"rm":false`, `"tran":"usb"`, `"tran":"sata"`).Replace(stickJSON("u1"))
	f = &fakeDrives{lsblk: []string{fixed}}
	f.install(t)
	m = send(t, m, key('r'))
	m = pickerTo(t, m, "v/dev/sdd1")
	m = send(t, m, key('p'))
	if note := picker(t, m).note; !strings.Contains(note, "not a removable or USB drive") {
		t.Errorf("fixed: note %q", note)
	}
	f = &fakeDrives{lsblk: []string{homeFSSpan}}
	f.install(t)
	m = send(t, m, key('r'))
	m = pickerTo(t, m, "v/dev/sdd1")
	m = send(t, m, key('p'))
	if note := picker(t, m).note; !strings.Contains(note, "btrfs HOMEFS") {
		t.Errorf("blocked: note %q", note)
	}
	if len(f.udisksCalls()) != 0 {
		t.Fatalf("calls %q", f.udisksCalls())
	}
}

// polkit's refusal offers to run the command in the terminal: y runs udisksctl there
// without --no-user-interaction, and the drives are read again after.
func TestDrivePickerNotAuthorized(t *testing.T) {
	pickerHome(t, "")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "udisksctl"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	f := &fakeDrives{lsblk: []string{stickJSON("u1", "/mnt/a")}, fail: map[string]string{
		"udisksctl unmount": "Error unmounting /dev/sdd1: GDBus.Error:org.freedesktop.UDisks2.Error.NotAuthorizedCanObtain: Not authorized to perform operation\n",
	}}
	f.install(t)
	ran := stubExec(t, nil)
	m = send(t, m, altF1)
	m = pickerTo(t, m, "v/dev/sdd1")
	m = send(t, m, key('u'))
	c, ok := m.modals[len(m.modals)-1].(confirmModal)
	if !ok || !strings.Contains(c.prompt, "run it in the terminal") || len(m.modals) != 2 {
		t.Fatalf("no offer over the picker: %+v", m.modals)
	}
	if c.quietSince.IsZero() {
		t.Error("the offer is not armed")
	}
	lists := len(f.calls)
	m = send(t, m, key('y'))
	if len(*ran) != 1 || !slices.Equal((*ran)[0].args, []string{"udisksctl", "unmount", "--block-device=/dev/sdd1"}) {
		t.Fatalf("ran %+v", *ran)
	}
	if len(f.calls) == lists {
		t.Fatal("the drives were not read again after the terminal")
	}
	picker(t, m)

	// From a result with no picker on top: under the dialogs, as a result's question goes.
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, alt('l'))
	m = send(t, m, driveMountedMsg{dev: "/dev/sdd1", err: &driveAuthError{argv: udisksArgv("mount", "/dev/sdd1"), detail: "Not authorized"}})
	if _, ok := m.modals[0].(confirmModal); !ok || len(m.modals) != 2 {
		t.Fatalf("offer not below the log: %+v", m.modals)
	}
}

// Without lsblk the mounted drives are listed; Enter goes, u unmounts as the favorites
// do, p says it needs lsblk.
func TestDrivePickerWithoutLsblk(t *testing.T) {
	pickerHome(t, "")
	dir, mnt := t.TempDir(), "/mnt/twin-test-not-there"
	m := newTestModel(t, dir, dir)
	fakeMounts(t, mnt)
	f := &fakeDrives{missing: map[string]bool{"lsblk": true, "udisksctl": true}}
	f.install(t)
	m = send(t, m, altF1)
	if s := ansi.Strip(m.render()); !strings.Contains(s, "lsblk is not installed") {
		t.Fatalf("no note:\n%s", s)
	}
	m = pickerTo(t, m, "m"+mnt)
	m = send(t, m, key('p'))
	if note := picker(t, m).note; !strings.Contains(note, "needs lsblk") {
		t.Fatalf("note %q", note)
	}
	m = send(t, m, key('u'))
	if got := f.udisksCalls(); !slices.Equal(got, []string{"umount " + mnt}) {
		t.Fatalf("calls %q", got)
	}
	m = send(t, m, press(tea.KeyEnter)) // The folder is not there: the pane stays, and says why
	if len(m.modals) != 0 || len(m.errLog) == 0 || !strings.Contains(m.errLog[len(m.errLog)-1].text, mnt) {
		t.Fatalf("Enter: %d dialogs, log %+v", len(m.modals), m.errLog)
	}
}

// A mount that finishes after the user closed the picker leaves the pane where it is.
func TestDriveMountedAfterPickerClosed(t *testing.T) {
	pickerHome(t, "")
	dir, mnt := t.TempDir(), t.TempDir()
	m := newTestModel(t, dir, dir)
	f := &fakeDrives{lsblk: []string{stickJSON("u1"), stickJSON("u1"), stickJSON("u1", mnt)}, mountOut: "Mounted /dev/sdd1 at " + mnt + ".\n"}
	f.install(t)
	m = send(t, m, altF2)
	m = pickerTo(t, m, "v/dev/sdd1")
	var mounted []driveMountedMsg
	m = sendDropping(t, m, press(tea.KeyEnter), func(msg tea.Msg) bool {
		dm, ok := msg.(driveMountedMsg)
		if ok {
			mounted = append(mounted, dm)
		}
		return ok
	})
	if len(mounted) != 1 || m.driveDoing["/dev/sdd1"] != "mounting…" {
		t.Fatalf("mounted %+v, doing %v", mounted, m.driveDoing)
	}
	m = send(t, m, press(tea.KeyEscape))
	said := m
	(mounted[0]).apply(&said)
	if said.notice != "Mounted at "+mnt {
		t.Fatalf("notice %q", said.notice)
	}
	m = send(t, m, mounted[0])
	if m.rightPane.path != dir || len(m.driveDoing) != 0 {
		t.Fatalf("right pane moved to %q with its picker closed; doing %v", m.rightPane.path, m.driveDoing)
	}
}

// Only the program the offer ran reads the drives again: an editor or a shell does not.
func TestProgramExitRelistsOnlyForTheOffer(t *testing.T) {
	pickerHome(t, "")
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	f := &fakeDrives{lsblk: []string{stickJSON("u1")}}
	f.install(t)
	m = send(t, m, altF1)
	lsblk := func() int {
		n := 0
		for _, c := range f.calls {
			if c[0] == "lsblk" {
				n++
			}
		}
		return n
	}
	before := lsblk()
	m = send(t, m, programExitedMsg{ran: true, paneID: noPane})
	if lsblk() != before {
		t.Fatal("an unrelated program read the drives again")
	}
	send(t, m, programExitedMsg{ran: true, paneID: noPane, relist: true})
	if lsblk() == before {
		t.Fatal("the offer's program did not read the drives again")
	}
}

// A mount point that is not a folder ([SWAP]) is not gone to.
func TestDrivePickerGoToSwap(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	next, cmd := drivesModal{paneID: m.leftPane.id}.goTo(&m, "[SWAP]")
	d, ok := next.(drivesModal)
	if !ok || cmd != nil || !strings.Contains(d.note, "[SWAP] is not a folder") {
		t.Fatalf("%T %+v, cmd %v", next, next, cmd != nil)
	}
}

// Enter on a host connects the pane to it over SFTP, on the remote home, by the name as
// the config writes it.
func TestDrivePickerHost(t *testing.T) {
	pickerHome(t, "Host box\n")
	root, log := fakeServer(t, "")
	mkdirs(t, root, "home/user")
	writeFiles(t, filepath.Join(root, "home", "user"), "x", "notes")
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	m.cfg.SSH.Program = fakeProgram(t)
	t.Cleanup(m.sftp.closeAll)
	f := &fakeDrives{lsblk: []string{stickJSON("u1")}}
	f.install(t)
	m = send(t, m, altF1)
	m = pickerTo(t, m, "hbox")
	m = send(t, m, press(tea.KeyEnter))
	if !isSFTP(m.leftPane.source) || m.leftPane.path != "/home/user" || len(m.modals) != 0 {
		t.Fatalf("pane on %T at %q, modals %d, log %+v", m.leftPane.source, m.leftPane.path, len(m.modals), m.errLog)
	}
	if argv := fakeArgvs(t, log)[0]; argv[len(argv)-2] != "box" {
		t.Errorf("argv %q", argv)
	}
}

// A click puts the cursor on an entry, a double click is Enter; the wheel moves it.
func TestDrivePickerMouse(t *testing.T) {
	pickerHome(t, "")
	dir, mnt := t.TempDir(), t.TempDir()
	m := newTestModel(t, dir, dir)
	f := &fakeDrives{lsblk: []string{stickJSON("u1", mnt)}}
	f.install(t)
	m = send(t, m, altF2)
	x0 := m.paneLeft(sideRight)
	lines := strings.Split(ansi.Strip(m.render()), "\n")
	y := slices.IndexFunc(lines, func(l string) bool { return strings.Contains(l, "> ") && strings.Contains(l, " A ") })
	if y < 0 {
		t.Fatalf("no entry line:\n%s", strings.Join(lines, "\n"))
	}
	d := picker(t, m)
	if i := d.entryAt(&m, 10, y); i != 0 {
		t.Fatalf("entry at the line: %d", i)
	}
	if i := d.entryAt(&m, 10, 0); i != -1 {
		t.Fatalf("entry on the border: %d", i)
	}
	m.keyClock = goldenNow // Both clicks at once: a double click
	m = send(t, m, tea.MouseClickMsg{X: x0 + 10, Y: y, Button: tea.MouseLeft})
	m = send(t, m, tea.MouseClickMsg{X: x0 + 10, Y: y, Button: tea.MouseLeft})
	if m.rightPane.path != mnt || len(m.modals) != 0 {
		t.Fatalf("double click: right on %q, %d dialogs", m.rightPane.path, len(m.modals))
	}
}

// The picker fits a tiny terminal without a panic, and a narrow one keeps the names.
func TestDrivePickerSmall(t *testing.T) {
	pickerHome(t, "Host "+strings.Repeat("h", 80)+"\n  HostName "+strings.Repeat("x", 80)+"\n")
	dir := t.TempDir()
	f := &fakeDrives{lsblk: []string{lsblkNew}}
	f.install(t)
	for _, size := range [][2]int{{20, 5}, {1, 1}, {30, 8}, {44, 12}} {
		m := newTestModel(t, dir, dir)
		m = send(t, m, tea.WindowSizeMsg{Width: size[0], Height: size[1]})
		m = send(t, m, altF1)
		m = send(t, m, press(tea.KeyEnd))
		for _, line := range strings.Split(m.render(), "\n") {
			if w := ansi.StringWidth(line); w > size[0] {
				t.Errorf("%v: a line of %d cells", size, w)
			}
		}
	}
}
