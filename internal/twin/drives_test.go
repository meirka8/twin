package twin

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// A machine as lsblk 2.37+ lists it: the system on an NVMe disk (/ and /boot/efi, home on
// an unlocked LUKS volume), a USB stick with two partitions, one mounted, a SATA disk
// with a data partition and active swap, a loop device and zram, which are skipped.
const lsblkNew = `{
 "blockdevices": [
  {"name":"loop0","path":"/dev/loop0","type":"loop","size":4096,"fstype":"squashfs","label":null,"uuid":null,"partuuid":null,"serial":null,"mountpoints":["/snap/core/1"],"rm":false,"hotplug":false,"ro":true,"model":null,"tran":null,"pkname":null},
  {"name":"nvme0n1","path":"/dev/nvme0n1","type":"disk","size":512000000000,"fstype":null,"label":null,"uuid":null,"partuuid":null,"serial":"S4EWNX0","mountpoints":[null],"rm":false,"hotplug":false,"ro":false,"model":"Samsung SSD 970","tran":"nvme","pkname":null,
   "children":[
    {"name":"nvme0n1p1","path":"/dev/nvme0n1p1","type":"part","size":536870912,"fstype":"vfat","label":"EFI","uuid":"AB-CD","partuuid":"p-1","serial":null,"mountpoints":["/boot/efi"],"rm":false,"hotplug":false,"ro":false,"model":null,"tran":"nvme","pkname":"nvme0n1"},
    {"name":"nvme0n1p2","path":"/dev/nvme0n1p2","type":"part","size":100000000000,"fstype":"ext4","label":"root","uuid":"u-root","partuuid":"p-2","serial":null,"mountpoints":["/"],"rm":false,"hotplug":false,"ro":false,"model":null,"tran":"nvme","pkname":"nvme0n1"},
    {"name":"nvme0n1p3","path":"/dev/nvme0n1p3","type":"part","size":400000000000,"fstype":"crypto_LUKS","label":null,"uuid":"u-luks","partuuid":"p-3","serial":null,"mountpoints":[null],"rm":false,"hotplug":false,"ro":false,"model":null,"tran":"nvme","pkname":"nvme0n1",
     "children":[
      {"name":"home","path":"/dev/mapper/home","type":"crypt","size":399000000000,"fstype":"ext4","label":null,"uuid":"u-home","partuuid":null,"serial":null,"mountpoints":["/home"],"rm":false,"hotplug":false,"ro":false,"model":null,"tran":null,"pkname":"nvme0n1p3"}
     ]}
   ]},
  {"name":"sda","path":"/dev/sda","type":"disk","size":2000000000000,"fstype":null,"label":null,"uuid":null,"partuuid":null,"serial":"WD-1","mountpoints":[null],"rm":false,"hotplug":false,"ro":false,"model":"WDC","tran":"sata","pkname":null,
   "children":[
    {"name":"sda1","path":"/dev/sda1","type":"part","size":8000000000,"fstype":"swap","label":null,"uuid":"u-swap","partuuid":"p-a1","serial":null,"mountpoints":["[SWAP]"],"rm":false,"hotplug":false,"ro":false,"model":null,"tran":null,"pkname":"sda"},
    {"name":"sda2","path":"/dev/sda2","type":"part","size":1900000000000,"fstype":"ext4","label":"data","uuid":"u-data","partuuid":"p-a2","serial":null,"mountpoints":["/data"],"rm":false,"hotplug":false,"ro":false,"model":null,"tran":null,"pkname":"sda"}
   ]},
  {"name":"sdb","path":"/dev/sdb","type":"disk","size":32000000000,"fstype":null,"label":null,"uuid":null,"partuuid":null,"serial":"STICK-9","mountpoints":[null],"rm":true,"hotplug":true,"ro":false,"model":"Cruzer ","tran":"usb","pkname":null,
   "children":[
    {"name":"sdb1","path":"/dev/sdb1","type":"part","size":16000000000,"fstype":"vfat","label":"STICK","uuid":"u-b1","partuuid":"p-b1","serial":null,"mountpoints":["/run/media/me/STICK"],"rm":true,"hotplug":true,"ro":false,"model":null,"tran":null,"pkname":"sdb"},
    {"name":"sdb2","path":"/dev/sdb2","type":"part","size":16000000000,"fstype":"exfat","label":"My Files","uuid":"u-b2","partuuid":"p-b2","serial":null,"mountpoints":[],"rm":true,"hotplug":true,"ro":false,"model":null,"tran":null,"pkname":"sdb"}
   ]},
  {"name":"zram0","path":"/dev/zram0","type":"disk","size":4000000000,"fstype":"swap","label":null,"uuid":null,"partuuid":null,"serial":null,"mountpoints":["[SWAP]"],"rm":false,"hotplug":false,"ro":false,"model":null,"tran":null,"pkname":null}
 ]
}`

// lsblkOld is lsblk before 2.33 with -p: every value a string, MOUNTPOINT singular, no
// PATH. A stick formatted without partitions.
const lsblkOld = `{
   "blockdevices": [
      {"name": "/dev/sdc", "type": "disk", "size": "8000000000", "fstype": "vfat", "label": "OLD", "uuid": "u-c", "partuuid": null, "serial": "OLD-1", "mountpoint": "/media/OLD", "rm": "1", "hotplug": "1", "ro": "0", "model": "Flash   ", "tran": "usb"},
      {"name": "/dev/ram0", "type": "disk", "size": "4096", "fstype": null, "label": null, "uuid": null, "partuuid": null, "serial": null, "mountpoint": null, "rm": "0", "hotplug": "0", "ro": "0", "model": null, "tran": null}
   ]
}`

func TestParseLsblkNew(t *testing.T) {
	l, err := parseLsblk([]byte(lsblkNew), "/home/me")
	if err != nil {
		t.Fatal(err)
	}
	var paths []string
	for _, v := range l.volumes {
		paths = append(paths, v.path)
	}
	want := []string{"/dev/nvme0n1p1", "/dev/nvme0n1p2", "/dev/mapper/home", "/dev/sda2", "/dev/sdb1", "/dev/sdb2"}
	if !slices.Equal(paths, want) {
		t.Fatalf("volumes %v, want %v (no loop, zram, swap or LUKS container)", paths, want)
	}
	stick, _ := l.volume("/dev/sdb1")
	if stick.disk != "/dev/sdb" || !stick.removable || !stick.hotplug || stick.system || stick.tran != "usb" ||
		!slices.Equal(stick.mounts, []string{"/run/media/me/STICK"}) || stick.label != "STICK" {
		t.Fatalf("stick %+v", stick)
	}
	files, _ := l.volume("/dev/sdb2")
	if files.mounted() || files.label != "My Files" {
		t.Fatalf("second partition %+v", files)
	}
	for _, dev := range []string{"/dev/nvme0n1p1", "/dev/nvme0n1p2", "/dev/mapper/home"} {
		if v, _ := l.volume(dev); !v.system {
			t.Errorf("%s is not marked system", dev)
		}
	}
	if v, _ := l.volume("/dev/sda2"); v.system {
		t.Error("/data is marked system")
	}
	disks := map[string]bool{}
	for _, d := range l.disks {
		disks[d.path] = d.system
	}
	if want := map[string]bool{"/dev/nvme0n1": true, "/dev/sda": true, "/dev/sdb": false}; !mapsEqual(disks, want) {
		t.Fatalf("disks (path: system) %v, want %v: swap and / make a disk system", disks, want)
	}
	usb, _ := l.disk("/dev/sdb")
	if usb.id.model != "Cruzer" || usb.id.serial != "STICK-9" || len(usb.mounted) != 1 || usb.mounted[0] != (driveMount{"/dev/sdb1", "/run/media/me/STICK"}) {
		t.Fatalf("usb disk %+v", usb)
	}
}

func mapsEqual(a, b map[string]bool) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// The mount Twin's home is on is a system one, wherever it is.
func TestParseLsblkHomeMount(t *testing.T) {
	l, err := parseLsblk([]byte(lsblkNew), "/run/media/me/STICK/me")
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := l.volume("/dev/sdb1"); !v.system {
		t.Fatal("the stick holding the home is not system")
	}
	if d, _ := l.disk("/dev/sdb"); !d.system {
		t.Fatal("the disk holding the home is not system")
	}
}

func TestParseLsblkOld(t *testing.T) {
	l, err := parseLsblk([]byte(lsblkOld), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(l.volumes) != 1 || len(l.disks) != 1 {
		t.Fatalf("listing %+v: want the stick only, as a volume and a disk", l)
	}
	v := l.volumes[0]
	if v.path != "/dev/sdc" || v.disk != "/dev/sdc" || !v.removable || v.id.size != 8000000000 ||
		!slices.Equal(v.mounts, []string{"/media/OLD"}) || v.readOnly {
		t.Fatalf("old stick %+v", v)
	}
	if _, err := parseLsblk([]byte(`{"blockdevices":[{"name":"x","rm":"maybe"}]}`), ""); err == nil {
		t.Fatal("a bad boolean was taken")
	}
	if _, err := parseLsblk([]byte(`not json`), ""); err == nil {
		t.Fatal("garbage was taken")
	}
}

// fakeDrives stands in for lsblk, udisksctl and umount: lsblk answers with the outputs in
// turn (the last one again once they run out), a program in fail fails with that standard
// error, and every argv is recorded.
type fakeDrives struct {
	lsblk    []string
	mountOut string
	fail     map[string]string // "udisksctl mount", "lsblk MOUNTPOINTS", "umount": standard error
	missing  map[string]bool   // Programs not installed
	calls    [][]string
	onUdisks func(verb string) // Changes lsblk's next answers, as the real change would
	onLsblk  func()            // Runs as lsblk lists: something starting meanwhile
}

func (f *fakeDrives) install(t *testing.T) {
	t.Helper()
	old, oldDev, oldHome, oldHomeDev := runDriveTool, mountDevOf, driveHome, homeDevOf
	runDriveTool = f.run
	mountDevOf = func(at string) (uint64, bool) { return fakeDev(at), true }
	driveHome = func() (string, error) { return "/nonexistent/home/me", nil }
	homeDevOf = func(string) (uint64, bool) { return 0, false }
	t.Cleanup(func() { runDriveTool, mountDevOf, driveHome, homeDevOf = old, oldDev, oldHome, oldHomeDev })
}

// fakeDev is a device number for a mount point in the tests: each its own, never 0.
func fakeDev(at string) uint64 {
	h := uint64(1469598103934665603)
	for i := 0; i < len(at); i++ {
		h = (h ^ uint64(at[i])) * 1099511628211
	}
	return h | 1
}

// withMountDevs gives every mount point of l a device, as listDrives would for real
// mount roots.
func withMountDevs(l driveListing) driveListing {
	l.mountDev = make(map[string]uint64)
	for _, v := range l.volumes {
		for _, at := range v.mounts {
			l.mountDev[at] = fakeDev(at)
		}
	}
	return l
}

// noJobs is a job manager with nothing running; jobsAt one whose jobs touch b.
func noJobs() driveBusy { return nil }

func jobsAt(b driveBusy) func() driveBusy { return func() driveBusy { return b } }

func (f *fakeDrives) run(_ context.Context, argv []string) ([]byte, string, error) {
	f.calls = append(f.calls, slices.Clone(argv))
	if f.missing[argv[0]] {
		return nil, "", &exec.Error{Name: argv[0], Err: exec.ErrNotFound}
	}
	key := argv[0]
	switch argv[0] {
	case "lsblk":
		if strings.Contains(strings.Join(argv, " "), "MOUNTPOINTS") {
			key = "lsblk MOUNTPOINTS"
		}
	case "udisksctl":
		key += " " + argv[1]
	}
	if stderr, ok := f.fail[key]; ok {
		return nil, stderr, errors.New("exit status 1")
	}
	switch argv[0] {
	case "lsblk":
		if f.onLsblk != nil {
			f.onLsblk()
		}
		out := f.lsblk[0]
		if len(f.lsblk) > 1 {
			f.lsblk = f.lsblk[1:]
		}
		return []byte(out), "", nil
	case "udisksctl":
		if f.onUdisks != nil {
			f.onUdisks(argv[1])
		}
		if argv[1] == "mount" {
			return []byte(f.mountOut), "", nil
		}
	}
	return nil, "", nil
}

// udisksCalls are the udisksctl and umount argvs, joined.
func (f *fakeDrives) udisksCalls() []string {
	var calls []string
	for _, c := range f.calls {
		if c[0] != "lsblk" {
			calls = append(calls, strings.Join(c, " "))
		}
	}
	return calls
}

// stickJSON is a listing of one USB stick, its partition mounted at the given places.
func stickJSON(uuid string, mounts ...string) string {
	return stickDisk("", uuid, mounts...)
}

// stickDisk is stickJSON with a second partition, sdd2, mounted at second ("" for none).
func stickDisk(second, uuid string, mounts ...string) string {
	quoted := make([]string, len(mounts))
	for i, m := range mounts {
		quoted[i] = `"` + m + `"`
	}
	part2 := ""
	if second != "" {
		part2 = `,{"name":"sdd2","path":"/dev/sdd2","type":"part","size":500,"fstype":"ext4","label":"B","uuid":"u-d2","partuuid":"p-d2","serial":null,"mountpoints":["` + second + `"],"rm":true,"hotplug":true,"ro":false,"model":null,"tran":null}`
	}
	return `{"blockdevices":[{"name":"sdd","path":"/dev/sdd","type":"disk","size":1000,"fstype":null,"label":null,"uuid":null,"partuuid":null,"serial":"SER","mountpoints":[null],"rm":true,"hotplug":true,"ro":false,"model":"Stick","tran":"usb",
	 "children":[{"name":"sdd1","path":"/dev/sdd1","type":"part","size":500,"fstype":"vfat","label":"A","uuid":"` + uuid + `","partuuid":"p-d1","serial":null,"mountpoints":[` + strings.Join(quoted, ",") + `],"rm":true,"hotplug":true,"ro":false,"model":null,"tran":null}` + part2 + `]}]}`
}

// pick is the volume or disk dev of a listing, as the user would pick it.
func pick(t *testing.T, out, dev string) (driveInfo, diskInfo) {
	t.Helper()
	l, err := parseLsblk([]byte(out), "")
	if err != nil {
		t.Fatal(err)
	}
	v, okV := l.volume(dev)
	d, okD := l.disk(dev)
	if !okV && !okD {
		t.Fatalf("%s not in the listing", dev)
	}
	return v, d
}

func TestListDrivesFallsBackToOlderColumns(t *testing.T) {
	f := &fakeDrives{lsblk: []string{lsblkOld}, fail: map[string]string{"lsblk MOUNTPOINTS": "lsblk: unknown column: MOUNTPOINTS"}}
	f.install(t)
	l, err := listDrives(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(f.calls) != 2 || !slices.Contains(f.calls[1], "-J") || !strings.Contains(f.calls[1][len(f.calls[1])-1], "MOUNTPOINT,") {
		t.Fatalf("calls %q: want MOUNTPOINTS, then MOUNTPOINT", f.calls)
	}
	if _, ok := l.volume("/dev/sdc"); !ok {
		t.Fatalf("old listing not read: %+v", l)
	}

	// Every set refused: the last refusal is the error.
	f = &fakeDrives{fail: map[string]string{"lsblk MOUNTPOINTS": "no", "lsblk": "lsblk: unknown column: PATH"}}
	f.install(t)
	if _, err := listDrives(context.Background()); err == nil || !strings.Contains(err.Error(), "unknown column: PATH") || len(f.calls) != len(lsblkColumnSets) {
		t.Fatalf("err %v after %d calls", err, len(f.calls))
	}

	// No lsblk: an empty listing that says so, no error.
	f = &fakeDrives{missing: map[string]bool{"lsblk": true}}
	f.install(t)
	if l, err := listDrives(context.Background()); err != nil || !l.noLsblk || !l.read {
		t.Fatalf("without lsblk: %+v, %v", l, err)
	}
}

func TestListDrivesTimeout(t *testing.T) {
	old, oldTimeout := runDriveTool, lsblkTimeout
	lsblkTimeout = 0
	runDriveTool = func(ctx context.Context, _ []string) ([]byte, string, error) {
		<-ctx.Done()
		return nil, "", ctx.Err()
	}
	t.Cleanup(func() { runDriveTool, lsblkTimeout = old, oldTimeout })
	if _, err := listDrives(context.Background()); err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Fatalf("err %v", err)
	}
}

func TestCheckDriveRefusals(t *testing.T) {
	now, err := parseLsblk([]byte(lsblkNew), "/home/me")
	if err != nil {
		t.Fatal(err)
	}
	now = withMountDevs(now)
	stick, _ := now.volume("/dev/sdb1")
	usb, _ := now.disk("/dev/sdb")
	sys, _ := now.disk("/dev/sda")
	root, _ := now.volume("/dev/nvme0n1p2")
	free, _ := now.volume("/dev/sdb2")
	other := stick.id
	other.uuid = "another"

	cases := []struct {
		name string
		op   driveOp
		dev  string
		id   driveIdentity
		busy driveBusy
		want string
	}{
		{"not under /dev", driveUnmountOp, "/tmp/sdb1", stick.id, nil, "not a device"},
		{"climbs out of /dev", driveMountOp, "/dev/../etc/passwd", stick.id, nil, "not a device"},
		{"/dev itself", driveMountOp, "/dev/", stick.id, nil, "not a device"},
		{"relative", drivePowerOffOp, "sdb", usb.id, nil, "not a device"},
		{"unknown device", driveMountOp, "/dev/sdz1", stick.id, nil, "no longer listed"},
		{"another device under the path", driveUnmountOp, "/dev/sdb1", other, nil, "another device"},
		{"a disk changed", drivePowerOffOp, "/dev/sdb", stick.id, nil, "another device"},
		{"not mounted", driveUnmountOp, "/dev/sdb2", free.id, nil, "not mounted"},
		{"system mount", driveUnmountOp, "/dev/nvme0n1p2", root.id, nil, "system mount"},
		{"system disk", drivePowerOffOp, "/dev/sda", sys.id, nil, "system mount"},
		{"a job on the mount", driveUnmountOp, "/dev/sdb1", stick.id, driveBusy{{path: "/run/media/me/STICK/a/b"}}, "a job is working on /run/media/me/STICK/a/b"},
		{"a job on the mount point", drivePowerOffOp, "/dev/sdb", usb.id, driveBusy{{path: "/run/media/me/STICK"}}, "a job is working"},
		{"a partition is not a disk", drivePowerOffOp, "/dev/sdb1", stick.id, nil, "no longer listed"},
	}
	for _, c := range cases {
		if _, err := checkDrive(c.op, c.dev, c.id, now, c.busy); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err %v, want %q", c.name, err, c.want)
		}
	}

	// A job next to the mount point is not on it.
	if _, err := checkDrive(driveUnmountOp, "/dev/sdb1", stick.id, now, driveBusy{{path: "/run/media/me/STICKS/x"}}); err != nil {
		t.Errorf("a job on a sibling refused it: %v", err)
	}
	// A job reached through a bind mount or a symlink is on the device.
	now.mountDev["/run/media/me/STICK"] = 42
	busy := driveBusy{{path: "/elsewhere/x", known: true, chain: []fileKey{{dev: 42, ino: 9}, {dev: 1, ino: 2}}}}
	if _, err := checkDrive(driveUnmountOp, "/dev/sdb1", stick.id, now, busy); err == nil || !strings.Contains(err.Error(), "/elsewhere/x") {
		t.Errorf("a job on the device elsewhere: %v", err)
	}
	// Not removable.
	internal, _ := now.disk("/dev/nvme0n1")
	now.disks = slices.Clone(now.disks)
	for i := range now.disks {
		if now.disks[i].path == "/dev/nvme0n1" {
			now.disks[i].system = false
		}
	}
	if _, err := checkDrive(drivePowerOffOp, "/dev/nvme0n1", internal.id, now, nil); err == nil || !strings.Contains(err.Error(), "not a removable") {
		t.Errorf("internal disk: %v", err)
	}
	// The ones that pass.
	if _, err := checkDrive(driveMountOp, "/dev/sdb2", free.id, now, nil); err != nil {
		t.Error(err)
	}
	if tg, err := checkDrive(drivePowerOffOp, "/dev/sdb", usb.id, now, nil); err != nil || tg.disk.path != "/dev/sdb" {
		t.Error(tg, err)
	}
}

func TestMountDrive(t *testing.T) {
	before := stickJSON("u1")
	f := &fakeDrives{lsblk: []string{before, stickJSON("u1", "/run/media/me/A")}, mountOut: "Mounted /dev/sdd1 at /run/media/me/A.\n"}
	f.install(t)
	v, _ := pick(t, before, "/dev/sdd1")
	at, err := mountDrive(context.Background(), v)
	if err != nil || at != "/run/media/me/A" {
		t.Fatalf("mounted at %q, %v", at, err)
	}
	if got := f.udisksCalls(); !slices.Equal(got, []string{"udisksctl mount --block-device=/dev/sdd1 --no-user-interaction"}) {
		t.Fatalf("calls %q", got)
	}

	// udisksctl names a place the listing does not have: the listing's one place wins.
	f = &fakeDrives{lsblk: []string{before, stickJSON("u1", "/run/media/me/A B")}, mountOut: "Mounted /dev/sdd1 at /somewhere/else\n"}
	f.install(t)
	if at, err := mountDrive(context.Background(), v); err != nil || at != "/run/media/me/A B" {
		t.Fatalf("mounted at %q, %v", at, err)
	}
	// It says it mounted, the listing says not.
	f = &fakeDrives{lsblk: []string{before}, mountOut: "Mounted /dev/sdd1 at /x\n"}
	f.install(t)
	if _, err := mountDrive(context.Background(), v); err == nil || !strings.Contains(err.Error(), "not listed as mounted") {
		t.Fatalf("err %v", err)
	}
	// Already mounted: where, with no udisksctl.
	f = &fakeDrives{lsblk: []string{stickJSON("u1", "/mnt/a")}}
	f.install(t)
	if at, err := mountDrive(context.Background(), v); err != nil || at != "/mnt/a" || len(f.udisksCalls()) != 0 {
		t.Fatalf("already mounted: %q, %v, %q", at, err, f.udisksCalls())
	}
	// Another device under the path since the listing: refused before udisksctl.
	f = &fakeDrives{lsblk: []string{stickJSON("u2")}}
	f.install(t)
	if _, err := mountDrive(context.Background(), v); err == nil || !strings.Contains(err.Error(), "another device") || len(f.udisksCalls()) != 0 {
		t.Fatalf("changed: %v, %q", err, f.udisksCalls())
	}
	// Changed while it was mounted.
	f = &fakeDrives{lsblk: []string{before, stickJSON("u2", "/mnt/a")}, mountOut: "Mounted /dev/sdd1 at /mnt/a\n"}
	f.install(t)
	if _, err := mountDrive(context.Background(), v); err == nil || !strings.Contains(err.Error(), "changed") {
		t.Fatalf("changed while mounting: %v", err)
	}
	// A path that is not a device never reaches lsblk.
	f = &fakeDrives{lsblk: []string{before}}
	f.install(t)
	bad := v
	bad.path = "/home/me/sdd1"
	if _, err := mountDrive(context.Background(), bad); err == nil || len(f.calls) != 0 {
		t.Fatalf("non-device: %v, %q", err, f.calls)
	}
}

func TestDriveNotAuthorized(t *testing.T) {
	before := stickJSON("u1")
	f := &fakeDrives{lsblk: []string{before}, fail: map[string]string{
		"udisksctl mount": "Error mounting /dev/sdd1: GDBus.Error:org.freedesktop.UDisks2.Error.NotAuthorizedCanObtain: Not authorized to perform operation\n",
	}}
	f.install(t)
	v, _ := pick(t, before, "/dev/sdd1")
	_, err := mountDrive(context.Background(), v)
	if !errors.Is(err, errDriveNotAuthorized) {
		t.Fatalf("err %v, want errDriveNotAuthorized", err)
	}
	auth := driveRefusal(err)
	ok := auth != nil
	var argv []string
	if ok {
		argv = auth.terminalArgv()
	}
	if !ok || !slices.Equal(argv, []string{"udisksctl", "mount", "--block-device=/dev/sdd1"}) {
		t.Fatalf("terminal argv %q", argv)
	}
	if driveRefusal(errNoUdisksctl) != nil {
		t.Fatal("another error gave an argv")
	}

	// Another failure keeps udisksctl's words, without the D-Bus name.
	f = &fakeDrives{lsblk: []string{before}, fail: map[string]string{
		"udisksctl mount": "Error mounting /dev/sdd1: GDBus.Error:org.freedesktop.UDisks2.Error.Failed: Error mounting /dev/sdd1 at /run/media/me/A: wrong fs type, bad option, bad superblock on /dev/sdd1\n",
	}}
	f.install(t)
	if _, err := mountDrive(context.Background(), v); err == nil || errors.Is(err, errDriveNotAuthorized) ||
		err.Error() != "Error mounting /dev/sdd1 at /run/media/me/A: wrong fs type, bad option, bad superblock on /dev/sdd1" {
		t.Fatalf("err %v", err)
	}

	// No udisksctl.
	f = &fakeDrives{lsblk: []string{before}, missing: map[string]bool{"udisksctl": true}}
	f.install(t)
	if _, err := mountDrive(context.Background(), v); !errors.Is(err, errNoUdisksctl) {
		t.Fatalf("err %v", err)
	}
}

func TestUnmountVolume(t *testing.T) {
	before := stickJSON("u1", "/run/media/me/A")
	v, _ := pick(t, before, "/dev/sdd1")
	f := &fakeDrives{lsblk: []string{before, stickJSON("u1")}}
	f.install(t)
	mounts, err := unmountVolume(context.Background(), v.path, v.id, noJobs)
	if err != nil || !slices.Equal(mounts, []string{"/run/media/me/A"}) {
		t.Fatalf("%q, %v", mounts, err)
	}
	if got := f.udisksCalls(); !slices.Equal(got, []string{"udisksctl unmount --block-device=/dev/sdd1 --no-user-interaction"}) {
		t.Fatalf("calls %q", got)
	}
	// udisksctl said yes, the listing says still mounted.
	f = &fakeDrives{lsblk: []string{before}}
	f.install(t)
	if _, err := unmountVolume(context.Background(), v.path, v.id, noJobs); err == nil || !strings.Contains(err.Error(), "still mounted") {
		t.Fatalf("err %v", err)
	}
	// Busy.
	f = &fakeDrives{lsblk: []string{before}, fail: map[string]string{"udisksctl unmount": "Error unmounting /dev/sdd1: GDBus.Error:org.freedesktop.UDisks2.Error.DeviceBusy: Error unmounting /dev/sdd1: target is busy\n"}}
	f.install(t)
	if _, err := unmountVolume(context.Background(), v.path, v.id, noJobs); err == nil || !strings.Contains(err.Error(), "target is busy") {
		t.Fatalf("err %v", err)
	}
	// A job on it: nothing run.
	f = &fakeDrives{lsblk: []string{before}}
	f.install(t)
	if _, err := unmountVolume(context.Background(), v.path, v.id, jobsAt(driveBusy{{path: "/run/media/me/A/f"}})); err == nil || len(f.udisksCalls()) != 0 {
		t.Fatalf("busy: %v, %q", err, f.udisksCalls())
	}
}

func TestPowerOff(t *testing.T) {
	// Two partitions, the second mounted inside the first: the inner one goes first.
	before := stickDisk("/run/media/me/A/inner", "u1", "/run/media/me/A")
	_, d := pick(t, before, "/dev/sdd")
	f := &fakeDrives{lsblk: []string{before}}
	f.onUdisks = func(verb string) { // Each unmount shows in the next listings
		switch len(f.udisksCalls()) {
		case 1:
			f.lsblk = []string{stickDisk("", "u1", "/run/media/me/A")}
		case 2:
			f.lsblk = []string{stickDisk("", "u1")}
		}
	}
	f.install(t)
	unmounted, err := powerOff(context.Background(), d.path, d.id, noJobs)
	if err != nil || !slices.Equal(unmounted, []string{"/run/media/me/A/inner", "/run/media/me/A"}) {
		t.Fatalf("%q, %v", unmounted, err)
	}
	want := []string{
		"udisksctl unmount --block-device=/dev/sdd2 --no-user-interaction",
		"udisksctl unmount --block-device=/dev/sdd1 --no-user-interaction",
		"udisksctl power-off --block-device=/dev/sdd --no-user-interaction",
	}
	if got := f.udisksCalls(); !slices.Equal(got, want) {
		t.Fatalf("calls %q, want %q", got, want)
	}

	// The second unmount fails: it stops there, the disk keeps its power.
	f = &fakeDrives{lsblk: []string{before}, fail: map[string]string{}}
	f.onUdisks = func(string) {
		f.lsblk = []string{stickDisk("", "u1", "/run/media/me/A")}
		f.fail["udisksctl unmount"] = "Error unmounting /dev/sdd1: GDBus.Error:org.freedesktop.UDisks2.Error.DeviceBusy: Error unmounting /dev/sdd1: target is busy\n"
	}
	f.install(t)
	unmounted, err = powerOff(context.Background(), d.path, d.id, noJobs)
	if err == nil || !strings.Contains(err.Error(), "target is busy") || !slices.Equal(unmounted, []string{"/run/media/me/A/inner"}) {
		t.Fatalf("%q, %v", unmounted, err)
	}
	if got := f.udisksCalls(); len(got) != 2 || strings.Contains(strings.Join(got, "\n"), "power-off") {
		t.Fatalf("calls %q", got)
	}

	// Mounted again behind Twin's back between the unmounts and the power-off.
	f = &fakeDrives{lsblk: []string{stickJSON("u1", "/mnt/a")}}
	f.onUdisks = func(string) { f.lsblk = []string{stickJSON("u1"), stickJSON("u1", "/mnt/again")} }
	f.install(t)
	_, d1 := pick(t, stickJSON("u1", "/mnt/a"), "/dev/sdd")
	if _, err := powerOff(context.Background(), d1.path, d1.id, noJobs); err == nil || !strings.Contains(err.Error(), "mounted again") {
		t.Fatalf("err %v", err)
	}
	if strings.Contains(strings.Join(f.udisksCalls(), "\n"), "power-off") {
		t.Fatal("powered off with a mount on it")
	}

	// A system disk, a changed disk, a job: refused before anything runs.
	for _, c := range []struct {
		lsblk string
		dev   string
		busy  driveBusy
	}{
		{lsblkNew, "/dev/sda", nil},
		{stickJSON("u1", "/mnt/a"), "/dev/sdd", driveBusy{{path: "/mnt/a/x"}}},
	} {
		f = &fakeDrives{lsblk: []string{c.lsblk}}
		f.install(t)
		_, dd := pick(t, c.lsblk, c.dev)
		if _, err := powerOff(context.Background(), dd.path, dd.id, jobsAt(c.busy)); err == nil || len(f.udisksCalls()) != 0 {
			t.Fatalf("%s: %v, %q", c.dev, err, f.udisksCalls())
		}
	}
	f = &fakeDrives{lsblk: []string{strings.Replace(before, `"SER"`, `"OTHER"`, 1)}}
	f.install(t)
	if _, err := powerOff(context.Background(), d.path, d.id, noJobs); err == nil || !strings.Contains(err.Error(), "another device") || len(f.udisksCalls()) != 0 {
		t.Fatalf("changed disk: %v, %q", err, f.udisksCalls())
	}
}

// The favorites' unmount: udisksctl for a filesystem lsblk lists, umount otherwise or
// without udisksctl.
func TestUnmountDriveCmdRoutes(t *testing.T) {
	jm := newJobManager(1)
	f := &fakeDrives{lsblk: []string{stickJSON("u1", "/mnt/a"), stickJSON("u1")}}
	f.install(t)
	msg := unmountDriveCmd("/mnt/a", jm)().(driveUnmountedMsg)
	if msg.err != nil || msg.dev != "/dev/sdd1" || !slices.Equal(f.udisksCalls(), []string{"udisksctl unmount --block-device=/dev/sdd1 --no-user-interaction"}) {
		t.Fatalf("%+v, %q", msg, f.udisksCalls())
	}

	f = &fakeDrives{lsblk: []string{stickJSON("u1", "/mnt/a")}}
	f.install(t)
	msg = unmountDriveCmd("/mnt/other", jm)().(driveUnmountedMsg)
	if msg.err != nil || !slices.Equal(f.udisksCalls(), []string{"umount /mnt/other"}) || !slices.Equal(msg.mounts, []string{"/mnt/other"}) {
		t.Fatalf("%+v, %q", msg, f.udisksCalls())
	}

	f = &fakeDrives{lsblk: []string{stickJSON("u1", "/mnt/a")}, missing: map[string]bool{"udisksctl": true}}
	f.install(t)
	if msg = unmountDriveCmd("/mnt/a", jm)().(driveUnmountedMsg); msg.err != nil || !slices.Equal(f.udisksCalls(), []string{"udisksctl unmount --block-device=/dev/sdd1 --no-user-interaction", "umount /mnt/a"}) {
		t.Fatalf("%+v, %q", msg, f.udisksCalls())
	}

	f = &fakeDrives{missing: map[string]bool{"lsblk": true}, fail: map[string]string{"umount": "umount: /mnt/b: must be superuser to unmount."}}
	f.install(t)
	if msg = unmountDriveCmd("/mnt/b", jm)().(driveUnmountedMsg); msg.err == nil || !strings.Contains(msg.err.Error(), "must be superuser") {
		t.Fatalf("%+v", msg)
	}

	// A job working on the drive: neither program runs.
	jm.add(jobSpec{kind: jobCopy, title: "Copy", paths: []string{"/home/me/f", "/mnt/b/f"}, dest: "/mnt/b"})
	for _, l := range []string{stickJSON("u1", "/mnt/b"), stickJSON("u1")} {
		f = &fakeDrives{lsblk: []string{l}}
		f.install(t)
		if msg = unmountDriveCmd("/mnt/b", jm)().(driveUnmountedMsg); msg.err == nil || !strings.Contains(msg.err.Error(), "a job is working on /mnt/b") || len(f.udisksCalls()) != 0 {
			t.Fatalf("%+v, %q", msg, f.udisksCalls())
		}
	}
}

func TestActivePaths(t *testing.T) {
	jm := newJobManager(1)
	j, _ := jm.add(jobSpec{kind: jobCopy, title: "Copy", paths: []string{"/a/./b", "rel"}, dest: "/d", from: ""})
	got := jm.activePaths()
	var paths []string
	for _, p := range got {
		paths = append(paths, p.path)
	}
	if !slices.Equal(paths, []string{"/a/b", "/d"}) {
		t.Fatalf("paths %q", paths)
	}
	jm.cancel(j.id)
	if got := jm.activePaths(); len(got) != 0 {
		t.Fatalf("a cancelled job still counts: %v", got)
	}
}

// Through Update: a listing is installed, an unmount reloads the pane that was on the mount
// (it climbs out), a failure is reported, a power-off says it can be unplugged.
func TestDriveMessages(t *testing.T) {
	root := t.TempDir()
	mnt := filepath.Join(root, "mnt")
	inside := filepath.Join(mnt, "stick", "docs")
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeMounts(t)
	m := newTestModel(t, inside, root)

	l, err := parseLsblk([]byte(stickJSON("u1", filepath.Join(mnt, "stick"))), "")
	if err != nil {
		t.Fatal(err)
	}
	m = send(t, m, drivesListedMsg{list: l})
	if !m.driveList.read || len(m.driveList.volumes) != 1 {
		t.Fatalf("listing not installed: %+v", m.driveList)
	}
	m = send(t, m, drivesListedMsg{err: errors.New("list drives: boom")})
	if len(m.driveList.volumes) != 1 || len(m.errLog) == 0 {
		t.Fatalf("a failed listing replaced the last one or was not reported: %+v", m.driveList)
	}

	// The panes on the mount, and the one that is not.
	if on := m.panesOnMounts([]string{filepath.Join(mnt, "stick")}); len(on) != 1 || on[0] != &m.leftPane {
		t.Fatalf("panes on the mount: %v", on)
	}

	f := &fakeDrives{lsblk: []string{stickJSON("u1")}}
	f.install(t)
	if err := os.RemoveAll(filepath.Join(mnt, "stick")); err != nil { // udisks removes the mount point
		t.Fatal(err)
	}
	m = send(t, m, driveUnmountedMsg{dev: "/dev/sdd1", mounts: []string{filepath.Join(mnt, "stick")}})
	if m.leftPane.path != mnt {
		t.Fatalf("pane at %s, want it to climb to %s", m.leftPane.path, mnt)
	}
	if m.rightPane.path != root {
		t.Fatalf("the other pane moved: %s", m.rightPane.path)
	}

	before := len(m.errLog)
	m = send(t, m, driveUnmountedMsg{dev: "/dev/sdd1", err: errors.New("unmount /dev/sdd1: target is busy")})
	if len(m.errLog) != before+1 {
		t.Fatal("unmount failure not reported")
	}
	off := m
	drivePoweredOffMsg{disk: "/dev/sdd"}.apply(&off)
	if !strings.Contains(off.notice, "/dev/sdd is powered off") || len(off.errLog) != before+1 {
		t.Fatalf("power-off not said: %q", off.notice)
	}
	m = send(t, m, driveMountedMsg{dev: "/dev/sdd1", err: &driveAuthError{argv: udisksArgv("mount", "/dev/sdd1"), detail: "Not authorized"}})
	if len(m.errLog) != before+2 || !strings.Contains(m.errLog[len(m.errLog)-1].text, "not authorized") {
		t.Fatalf("auth failure: %+v", m.errLog)
	}
}

// The favorites' d and y unmount through udisksctl, with the model's jobs as the check.
func TestFavoritesUnmountThroughUdisks(t *testing.T) {
	dir := t.TempDir()
	m := newTestModel(t, dir, dir)
	m.favorites = []string{dir}
	fakeMounts(t, "/mnt/a")
	f := &fakeDrives{lsblk: []string{stickJSON("u1", "/mnt/a"), stickJSON("u1")}}
	f.install(t)

	m = send(t, m, alt('f'))
	m = send(t, m, press(tea.KeyEnd))
	m = send(t, m, key('d'))
	m = send(t, m, key('y'))
	if got := f.udisksCalls(); !slices.Equal(got, []string{"udisksctl unmount --block-device=/dev/sdd1 --no-user-interaction"}) {
		t.Fatalf("calls %q", got)
	}
	if len(m.errLog) != 0 {
		t.Fatalf("errors: %+v", m.errLog)
	}
}

// The commands the picker runs report what the work did.
func TestDriveCommands(t *testing.T) {
	jm := newJobManager(1)
	before := stickJSON("u1")
	v, _ := pick(t, before, "/dev/sdd1")
	f := &fakeDrives{lsblk: []string{before, stickJSON("u1", "/run/media/me/A")}, mountOut: "Mounted /dev/sdd1 at /run/media/me/A\n"}
	f.install(t)
	if msg := mountDriveCmd(v, noPane)().(driveMountedMsg); msg.err != nil || msg.mountPoint != "/run/media/me/A" || msg.dev != "/dev/sdd1" {
		t.Fatalf("mount: %+v", msg)
	}

	mounted := stickJSON("u1", "/run/media/me/A")
	v, _ = pick(t, mounted, "/dev/sdd1")
	f = &fakeDrives{lsblk: []string{mounted, before}}
	f.install(t)
	if msg := unmountVolumeCmd(v, jm)().(driveUnmountedMsg); msg.err != nil || !slices.Equal(msg.mounts, []string{"/run/media/me/A"}) {
		t.Fatalf("unmount: %+v", msg)
	}

	_, d := pick(t, mounted, "/dev/sdd")
	f = &fakeDrives{lsblk: []string{mounted}}
	f.onUdisks = func(string) { f.lsblk = []string{before} }
	f.install(t)
	if msg := powerOffCmd(d, jm)().(drivePoweredOffMsg); msg.err != nil || msg.disk != "/dev/sdd" || !slices.Equal(msg.unmounted, []string{"/run/media/me/A"}) {
		t.Fatalf("power off: %+v", msg)
	}

	// A job on the stick: the command refuses through the manager's paths.
	jm.add(jobSpec{kind: jobCopy, title: "Copy", paths: []string{"/run/media/me/A/f"}, dest: "/home"})
	f = &fakeDrives{lsblk: []string{mounted}}
	f.install(t)
	if msg := powerOffCmd(d, jm)().(drivePoweredOffMsg); msg.err == nil || len(f.udisksCalls()) != 0 {
		t.Fatalf("power off under a job: %+v, %q", msg, f.udisksCalls())
	}
	if msg := unmountVolumeCmd(v, jm)().(driveUnmountedMsg); msg.err == nil || len(f.udisksCalls()) != 0 {
		t.Fatalf("unmount under a job: %+v, %q", msg, f.udisksCalls())
	}
}

// Review fixes: polkit's refusal in the favorites falls back to umount; a failed listing
// is reported with the fallback; stale listings are dropped.
func TestUnmountDriveCmdAuthAndListErrors(t *testing.T) {
	jm := newJobManager(1)
	auth := "Error unmounting /dev/sdd1: GDBus.Error:org.freedesktop.UDisks2.Error.NotAuthorizedCanObtain: Not authorized to perform operation\n"
	f := &fakeDrives{lsblk: []string{stickJSON("u1", "/mnt/a")}, fail: map[string]string{"udisksctl unmount": auth}}
	f.install(t)
	msg := unmountDriveCmd("/mnt/a", jm)().(driveUnmountedMsg)
	if msg.err != nil || !slices.Equal(f.udisksCalls(), []string{"udisksctl unmount --block-device=/dev/sdd1 --no-user-interaction", "umount /mnt/a"}) {
		t.Fatalf("fstab user mount: %+v, %q", msg, f.udisksCalls())
	}

	f = &fakeDrives{lsblk: []string{stickJSON("u1", "/mnt/a")}, fail: map[string]string{
		"udisksctl unmount": auth, "umount": "umount: /mnt/a: must be superuser to unmount.",
	}}
	f.install(t)
	msg = unmountDriveCmd("/mnt/a", jm)().(driveUnmountedMsg)
	if !errors.Is(msg.err, errDriveNotAuthorized) || !strings.Contains(msg.err.Error(), "must be superuser") {
		t.Fatalf("both refused: %v", msg.err)
	}
	if auth := driveRefusal(msg.err); auth == nil || !slices.Equal(auth.terminalArgv(), []string{"udisksctl", "unmount", "--block-device=/dev/sdd1"}) {
		t.Fatalf("terminal argv %q", msg.err)
	}

	// lsblk fails: umount runs, and the failure is reported, not dropped.
	f = &fakeDrives{fail: map[string]string{"lsblk MOUNTPOINTS": "boom", "lsblk": "lsblk: failed to access sysfs directory"}}
	f.install(t)
	msg = unmountDriveCmd("/mnt/a", jm)().(driveUnmountedMsg)
	if msg.err != nil || msg.listErr == nil || !strings.Contains(msg.listErr.Error(), "sysfs") || !slices.Equal(f.udisksCalls(), []string{"umount /mnt/a"}) {
		t.Fatalf("%+v, %q", msg, f.udisksCalls())
	}
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m = send(t, m, msg)
	if len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "sysfs") {
		t.Fatalf("listing error not reported: %+v", m.errLog)
	}
}

func TestDrivesListedStaleDropped(t *testing.T) {
	m := newTestModel(t, t.TempDir(), t.TempDir())
	f := &fakeDrives{lsblk: []string{stickJSON("u1")}}
	f.install(t)
	first := m.listDrivesCmd()
	second := m.listDrivesCmd()
	newer, older := second(), first()
	m = send(t, m, newer)
	if !m.driveList.read {
		t.Fatal("the latest listing was not installed")
	}
	m.driveList = driveListing{}
	m = send(t, m, older)
	if m.driveList.read {
		t.Fatal("a stale listing was installed")
	}
	m = send(t, m, drivesListedMsg{seq: m.driveSeq - 1, err: errors.New("old failure")})
	if len(m.errLog) != 0 {
		t.Fatal("a stale failure was reported")
	}
}

// mountDevOf takes only the root of a mount.
func TestMountDevOfNeedsMountRoot(t *testing.T) {
	if _, ok := mountDevOf(t.TempDir()); ok {
		t.Fatal("a plain folder was taken as a mount point")
	}
	if _, ok := mountDevOf("/"); !ok {
		t.Skip("STATX_ATTR_MOUNT_ROOT not reported (kernel before 5.8)")
	}
}

// A job that starts while lsblk lists counts: the jobs are asked after the listing.
func TestJobStartedDuringListingCounts(t *testing.T) {
	mounted := stickJSON("u1", "/run/media/me/A")
	v, _ := pick(t, mounted, "/dev/sdd1")
	_, d := pick(t, mounted, "/dev/sdd")
	for name, run := range map[string]func(jm *jobManager) error{
		"unmount":   func(jm *jobManager) error { return unmountVolumeCmd(v, jm)().(driveUnmountedMsg).err },
		"power off": func(jm *jobManager) error { return powerOffCmd(d, jm)().(drivePoweredOffMsg).err },
		"favorites": func(jm *jobManager) error { return unmountDriveCmd("/run/media/me/A", jm)().(driveUnmountedMsg).err },
	} {
		jm := newJobManager(1)
		f := &fakeDrives{lsblk: []string{mounted}}
		f.onLsblk = func() {
			if len(jm.activePaths()) == 0 {
				jm.add(jobSpec{kind: jobCopy, title: "Copy", paths: []string{"/home/me/f"}, dest: "/run/media/me/A/in"})
			}
		}
		f.install(t)
		if err := run(jm); err == nil || !strings.Contains(err.Error(), "a job is working") || len(f.udisksCalls()) != 0 {
			t.Errorf("%s: %v, %q", name, err, f.udisksCalls())
		}
	}

	// A job that starts during the unmounts of a power-off stops it before the power-off.
	jm := newJobManager(1)
	f := &fakeDrives{lsblk: []string{mounted}}
	f.onUdisks = func(verb string) {
		f.lsblk = []string{stickJSON("u1")}
		jm.add(jobSpec{kind: jobCopy, title: "Copy", paths: []string{"/home/me/f"}, dest: "/run/media/me/A"})
	}
	f.install(t)
	if msg := powerOffCmd(d, jm)().(drivePoweredOffMsg); msg.err == nil || strings.Contains(strings.Join(f.udisksCalls(), " "), "power-off") {
		t.Fatalf("%+v, %q", msg, f.udisksCalls())
	}
}

func TestPowerOffDiskChangedAfterUnmount(t *testing.T) {
	mounted := stickJSON("u1", "/mnt/a")
	_, d := pick(t, mounted, "/dev/sdd")
	f := &fakeDrives{lsblk: []string{mounted}}
	f.onUdisks = func(string) {
		f.lsblk = []string{stickJSON("u1"), strings.Replace(stickJSON("u1"), `"SER"`, `"NEW"`, 1)}
	}
	f.install(t)
	unmounted, err := powerOff(context.Background(), d.path, d.id, noJobs)
	if err == nil || !strings.Contains(err.Error(), "the disk changed") || !slices.Equal(unmounted, []string{"/mnt/a"}) {
		t.Fatalf("%q, %v", unmounted, err)
	}
	if strings.Contains(strings.Join(f.udisksCalls(), " "), "power-off") {
		t.Fatal("powered off a changed disk")
	}
}

// Audit fixes in checkDrive: a job on the device by another path refuses a power-off, a
// mount point that is mangled or unverified refuses, MAJ:MIN and WWN are identity, and a
// hotplug disk that is neither removable nor USB is never powered off.
func TestCheckDriveAudit(t *testing.T) {
	now, err := parseLsblk([]byte(lsblkNew), "/home/me")
	if err != nil {
		t.Fatal(err)
	}
	now = withMountDevs(now)
	stick, _ := now.volume("/dev/sdb1")
	usb, _ := now.disk("/dev/sdb")

	byDevice := driveBusy{{path: "/bind/x", known: true, chain: []fileKey{{dev: fakeDev("/run/media/me/STICK"), ino: 5}}}}
	if _, err := checkDrive(drivePowerOffOp, "/dev/sdb", usb.id, now, byDevice); err == nil || !strings.Contains(err.Error(), "/bind/x") {
		t.Errorf("power off with a job on the device elsewhere: %v", err)
	}

	unverified := now
	unverified.mountDev = map[string]uint64{}
	for op, id := range map[driveOp]driveIdentity{driveUnmountOp: stick.id, drivePowerOffOp: usb.id} {
		dev := map[driveOp]string{driveUnmountOp: "/dev/sdb1", drivePowerOffOp: "/dev/sdb"}[op]
		if _, err := checkDrive(op, dev, id, unverified, nil); err == nil || !strings.Contains(err.Error(), "could not be checked") {
			t.Errorf("%v with an unverified mount point: %v", op, err)
		}
	}

	mangled, err := parseLsblk([]byte(strings.Replace(lsblkNew, "/run/media/me/STICK", "/run/media/me/ST\ufffdCK", 1)))
	if err != nil {
		t.Fatal(err)
	}
	mangled = withMountDevs(mangled)
	ms, _ := mangled.volume("/dev/sdb1")
	if _, err := checkDrive(driveUnmountOp, "/dev/sdb1", ms.id, mangled, nil); err == nil || !strings.Contains(err.Error(), "cannot read exactly") {
		t.Errorf("mangled mount point: %v", err)
	}

	for _, field := range []string{"majMin", "wwn"} {
		id := stick.id
		if field == "majMin" {
			id.majMin = "8:99"
		} else {
			id.wwn = "0x5000"
		}
		if _, err := checkDrive(driveUnmountOp, "/dev/sdb1", id, now, nil); err == nil || !strings.Contains(err.Error(), "another device") {
			t.Errorf("%s changed: %v", field, err)
		}
	}

	ahci := strings.Replace(lsblkNew, `"serial":"WD-1","mountpoints":[null],"rm":false,"hotplug":false`, `"serial":"WD-1","mountpoints":[null],"rm":false,"hotplug":true`, 1)
	ahci = strings.Replace(ahci, `"fstype":"swap","label":null,"uuid":"u-swap","partuuid":"p-a1","serial":null,"mountpoints":["[SWAP]"]`, `"fstype":"swap","label":null,"uuid":"u-swap","partuuid":"p-a1","serial":null,"mountpoints":[]`, 1)
	l, err := parseLsblk([]byte(ahci))
	if err != nil {
		t.Fatal(err)
	}
	l = withMountDevs(l)
	sata, _ := l.disk("/dev/sda")
	if !sata.hotplug || sata.system {
		t.Fatalf("fixture: %+v", sata)
	}
	if _, err := checkDrive(drivePowerOffOp, "/dev/sda", sata.id, l, nil); err == nil || !strings.Contains(err.Error(), "not a removable or USB") {
		t.Errorf("hotplug SATA disk: %v", err)
	}
}

func TestParseLsblkReadsMajMinAndWWN(t *testing.T) {
	l, err := parseLsblk([]byte(`{"blockdevices":[{"name":"sde","path":"/dev/sde","maj:min":"8:64","wwn":"0x50014ee","type":"disk","size":10,"fstype":"ext4","mountpoints":[null],"rm":true,"tran":"usb"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := l.volume("/dev/sde"); v.id.majMin != "8:64" || v.id.wwn != "0x50014ee" {
		t.Fatalf("identity %+v", v.id)
	}
}

// A home reached through a symlink makes the drive it really is on a system one, by path
// and by device.
func TestHomeThroughSymlinkIsSystem(t *testing.T) {
	big := `{"blockdevices":[{"name":"sdf","path":"/dev/sdf","type":"disk","size":10,"serial":"BIG","mountpoints":[null],"rm":true,"tran":"usb",
	 "children":[{"name":"sdf1","path":"/dev/sdf1","type":"part","size":9,"fstype":"ext4","uuid":"u-f","mountpoints":["/mnt/bigdisk"],"rm":true,"tran":"usb"}]}]}`
	l, err := parseLsblk([]byte(big), "/home/u", "/mnt/bigdisk/u")
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := l.volume("/dev/sdf1"); !v.system {
		t.Fatal("the resolved home's mount is not system")
	}

	// By device: lsblk names the mount another way than the home resolves to.
	root := t.TempDir()
	home := filepath.Join(root, "home")
	if err := os.Symlink("/mnt/bigdisk/u", home); err != nil {
		t.Fatal(err)
	}
	f := &fakeDrives{lsblk: []string{big}}
	f.install(t)
	driveHome = func() (string, error) { return home, nil }
	homeDevOf = func(string) (uint64, bool) { return fakeDev("/mnt/bigdisk"), true }
	got, err := listDrives(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	v, _ := got.volume("/dev/sdf1")
	d, _ := got.disk("/dev/sdf")
	if !v.system || !d.system {
		t.Fatalf("home's device not marked system: %+v %+v", v, d)
	}
	// homePaths resolves the link.
	real := filepath.Join(root, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	driveHome = func() (string, error) { return link, nil }
	if got := homePaths(); !slices.Equal(got, []string{link, real}) {
		t.Fatalf("home paths %q", got)
	}
}

// homeFSSpan is a btrfs filesystem (HOMEFS) on two disks: mounted at /home from the NVMe
// one; the USB stick's member has no mount point of its own.
const homeFSSpan = `{"blockdevices":[
 {"name":"nvme0n1","path":"/dev/nvme0n1","type":"disk","size":100,"serial":"N1","mountpoints":[null],"rm":false,"tran":"nvme",
  "children":[{"name":"nvme0n1p1","path":"/dev/nvme0n1p1","type":"part","size":99,"fstype":"btrfs","uuid":"HOMEFS","mountpoints":["/home"],"rm":false}]},
 {"name":"sdd","path":"/dev/sdd","type":"disk","size":1000,"serial":"SER","mountpoints":[null],"rm":true,"hotplug":true,"tran":"usb",
  "children":[{"name":"sdd1","path":"/dev/sdd1","type":"part","size":500,"fstype":"btrfs","uuid":"HOMEFS","mountpoints":[null],"rm":true}]}
]}`

// A disk holding a member of a filesystem that spans other devices keeps its power,
// although nothing on it is mounted.
func TestPowerOffRefusesSharedFilesystem(t *testing.T) {
	_, d := pick(t, homeFSSpan, "/dev/sdd")
	if d.system || len(d.mounted) != 0 || !strings.Contains(d.blocked, "btrfs HOMEFS") {
		t.Fatalf("fixture: %+v", d)
	}
	f := &fakeDrives{lsblk: []string{homeFSSpan}}
	f.install(t)
	if _, err := powerOff(context.Background(), d.path, d.id, noJobs); err == nil || !strings.Contains(err.Error(), "btrfs HOMEFS") || len(f.udisksCalls()) != 0 {
		t.Fatalf("%v, %q", err, f.udisksCalls())
	}

	// A RAID member the same way, whatever its type; a UUID on one disk only blocks nothing.
	raid := strings.ReplaceAll(strings.ReplaceAll(homeFSSpan, `"btrfs"`, `"linux_raid_member"`), `"/home"`, `null`)
	if _, d := pick(t, raid, "/dev/sdd"); !strings.Contains(d.blocked, "linux_raid_member") {
		t.Fatalf("raid member: %+v", d)
	}
	if _, d := pick(t, stickJSON("u1"), "/dev/sdd"); d.blocked != "" {
		t.Fatalf("a lone stick is blocked: %q", d.blocked)
	}

	// Spanning by the time of the power-off, after the unmounts: refused at the last check.
	mounted := stickJSON("HOMEFS", "/mnt/a")
	_, d = pick(t, mounted, "/dev/sdd")
	f = &fakeDrives{lsblk: []string{mounted}}
	nvme := `{"name":"nvme0n1","path":"/dev/nvme0n1","type":"disk","size":100,"serial":"N1","mountpoints":[null],"rm":false,"tran":"nvme",
	 "children":[{"name":"nvme0n1p1","path":"/dev/nvme0n1p1","type":"part","size":99,"fstype":"btrfs","uuid":"HOMEFS","mountpoints":["/home"],"rm":false}]},`
	spanning := strings.Replace(stickJSON("HOMEFS"), `{"blockdevices":[`, `{"blockdevices":[`+nvme, 1)
	f.onUdisks = func(string) { f.lsblk = []string{stickJSON("HOMEFS"), spanning} }
	f.install(t)
	if _, err := powerOff(context.Background(), d.path, d.id, noJobs); err == nil || !strings.Contains(err.Error(), "spans other devices") ||
		strings.Contains(strings.Join(f.udisksCalls(), " "), "power-off") {
		t.Fatalf("%v, %q", err, f.udisksCalls())
	}
}

// A mount point lsblk lists without a filesystem type (no udev data) is one Twin cannot
// unmount or check for jobs: the disk keeps its power, before and after the unmounts.
func TestPowerOffRefusesMountWithoutFilesystem(t *testing.T) {
	noType := strings.Replace(stickJSON("u1", "/mnt/x"), `"fstype":"vfat"`, `"fstype":null`, 1)
	_, d := pick(t, noType, "/dev/sdd")
	if len(d.mounted) != 0 || !strings.Contains(d.blocked, "/mnt/x") {
		t.Fatalf("fixture: %+v", d)
	}
	f := &fakeDrives{lsblk: []string{noType}}
	f.install(t)
	jm := newJobManager(1)
	jm.add(jobSpec{kind: jobCopy, title: "Copy", paths: []string{"/home/me/f"}, dest: "/mnt/x"})
	if msg := powerOffCmd(d, jm)().(drivePoweredOffMsg); msg.err == nil || !strings.Contains(msg.err.Error(), "lsblk lists no filesystem") || len(f.udisksCalls()) != 0 {
		t.Fatalf("%+v, %q", msg, f.udisksCalls())
	}

	// It shows up only after the unmounts.
	two := stickDisk("/mnt/b", "u1")
	_, d = pick(t, two, "/dev/sdd")
	f = &fakeDrives{lsblk: []string{two}}
	f.onUdisks = func(string) {
		f.lsblk = []string{stickJSON("u1"), strings.Replace(stickJSON("u1", "/mnt/x"), `"fstype":"vfat"`, `"fstype":null`, 1)}
	}
	f.install(t)
	if _, err := powerOff(context.Background(), d.path, d.id, noJobs); err == nil || !strings.Contains(err.Error(), "lsblk lists no filesystem") ||
		strings.Contains(strings.Join(f.udisksCalls(), " "), "power-off") {
		t.Fatalf("%v, %q", err, f.udisksCalls())
	}
}
