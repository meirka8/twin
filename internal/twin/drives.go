package twin

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// Drives: the data layer of the drive picker. It lists block devices with lsblk and mounts,
// unmounts and powers them off with udisksctl, the way a desktop does, without root.
//
// Rules:
//
//   - Programs run through runDriveTool: an argv, never a shell, standard input on
//     /dev/null, under a timeout, output kept to driveOutputLimit. Tests replace it, and
//     TestMain makes it fail as "not installed", so no test runs lsblk, udisksctl or umount.
//   - A device is named by its /dev path only. Right before acting, the devices are listed
//     again and the device must be in the new listing under the same path with the same
//     identity (driveIdentity: type, MAJ:MIN, size, filesystem, UUID, PARTUUID, serial, WWN,
//     model);
//     anything else refuses. checkDrive is that check, pure.
//   - udisksctl gets the device fused to its option (--block-device=/dev/sdb1): a value
//     that starts with /dev/ is never an option, and the fused form leaves nothing for its
//     option parser to read as one. It runs with --no-user-interaction, so it never asks for
//     a password behind Twin's screen; polkit's refusal is a *driveAuthError
//     (errDriveNotAuthorized), whose terminalArgv is the same command without that flag,
//     for the UI to run in the terminal (runInTerminal), where polkit's agent can ask.
//   - What udisksctl prints is never trusted alone: the mount point it names is taken only
//     if a new listing shows the device mounted there, and an unmount is done only when a
//     new listing shows the device mounted nowhere.
//   - A drive that holds a system mount (/, /boot, /usr, /var, /home, swap, or the mount
//     Twin's home is on: by its path, its resolved path, or its device) is marked system:
//     it is listed, but never unmounted or powered off.
//   - A mount point is acted on only if it is valid UTF-8 without U+FFFD (lsblk's JSON
//     mangles other bytes) and statx shows it is the root of a mount (mountDevOf); else the
//     unmount or power-off refuses and says to do it another way.
//   - Nothing is unmounted or powered off while an active job (jobs.go) has a path on one
//     of its mount points, by name or by device (driveBusy). The jobs are asked after the
//     listing, right before each program runs (jobsOf); a job that starts after that holds
//     files open, and the unmount fails as busy: nothing is lost.
//   - A disk is never powered off while it is blocked (diskInfo.blocked): one of its devices
//     has a filesystem UUID another top-level device has too (btrfs, RAID, LVM spanning
//     disks, mounted from elsewhere, so no mount point shows on it), or a mount point on it
//     has no filesystem listed (no udev data: nothing Twin could unmount or check). Checked
//     before the unmounts and again on the listing right before the power-off.
//   - Power-off only for a disk lsblk calls removable or that is on USB (HOTPLUG alone can be
//     an internal disk on AHCI).
//   - The favorites' unmount falls back to umount without udisksctl or when polkit refuses
//     (a mount fstab lets users unmount); a listing that failed is reported with it.
//   - Power-off unmounts every mounted filesystem of the disk first, the deepest mount
//     point first, and stops at the first failure: what was unmounted stays unmounted, the
//     rest stays mounted, and the disk keeps its power. Only once a new listing shows the
//     disk, still the same, with nothing mounted is it powered off.
//   - Results are messages; their apply reloads the panes that were on an unmounted mount
//     (they climb out through refreshCmd) and the drives of the favorites.

// driveTimeout bounds one run of udisksctl or umount: an unmount flushes what is cached
// for the drive first, which a slow stick takes a while for. lsblkTimeout bounds lsblk.
var (
	driveTimeout = 2 * time.Minute
	lsblkTimeout = 5 * time.Second
)

// driveOutputLimit is the most of a drive program's output that is read.
const driveOutputLimit = 4 << 20

// runDriveTool runs argv and returns its standard output and the start of its standard
// error. A program not installed is an error wrapping exec.ErrNotFound. Tests replace it.
var runDriveTool = func(ctx context.Context, argv []string) (stdout []byte, stderr string, err error) {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.WaitDelay = time.Second
	out := &cappedBuffer{limit: driveOutputLimit + 1}
	errOut := &cappedBuffer{limit: 4096}
	cmd.Stdout, cmd.Stderr = out, errOut
	err = cmd.Run()
	if err == nil && out.Over() {
		err = fmt.Errorf("more than %d bytes of output", driveOutputLimit)
	}
	return out.Bytes(), string(errOut.Bytes()), err
}

// driveHome is the home directory, whose mount is a system one. Tests replace it.
var driveHome = os.UserHomeDir

// mountDevOf is the device number of the filesystem mounted at path, false if path is not
// the root of a mount (STATX_ATTR_MOUNT_ROOT, Linux 5.8) or cannot be looked at. It never
// follows a symlink or triggers an automount, nor waits for a network filesystem to sync.
// Tests replace it.
var mountDevOf = func(path string) (uint64, bool) {
	st, ok := statxNoFollow(path)
	if !ok || st.Attributes_mask&unix.STATX_ATTR_MOUNT_ROOT == 0 || st.Attributes&unix.STATX_ATTR_MOUNT_ROOT == 0 {
		return 0, false
	}
	return unix.Mkdev(st.Dev_major, st.Dev_minor), true
}

// homeDevOf is the device number of the filesystem the folder path is on (following a
// symlink: the home may be one). Tests replace it.
var homeDevOf = func(path string) (uint64, bool) {
	var st unix.Statx_t
	err := ignoringEINTR(func() error {
		return unix.Statx(unix.AT_FDCWD, path, unix.AT_NO_AUTOMOUNT|unix.AT_STATX_DONT_SYNC, 0, &st)
	})
	if err != nil {
		return 0, false
	}
	return unix.Mkdev(st.Dev_major, st.Dev_minor), true
}

// statxNoFollow is statx of path itself, never through a symlink or an automount.
func statxNoFollow(path string) (unix.Statx_t, bool) {
	var st unix.Statx_t
	err := ignoringEINTR(func() error {
		return unix.Statx(unix.AT_FDCWD, path, unix.AT_SYMLINK_NOFOLLOW|unix.AT_NO_AUTOMOUNT|unix.AT_STATX_DONT_SYNC, 0, &st)
	})
	return st, err == nil
}

// homePaths are the home directory as named and with its symlinks resolved (a home at
// /home/u that leads to /mnt/big/u is on /mnt/big's drive), without repeats.
func homePaths() []string {
	home, err := driveHome()
	if err != nil || home == "" {
		return nil
	}
	homes := []string{filepath.Clean(home)}
	if real, err := filepath.EvalSymlinks(home); err == nil && real != homes[0] {
		homes = append(homes, real)
	}
	return homes
}

var (
	errNoUdisksctl = errors.New("udisksctl is not installed")
	// errDriveNotAuthorized is what polkit's refusal is: errors.Is finds it in a
	// *driveAuthError, which carries the argv to run in the terminal instead.
	errDriveNotAuthorized = errors.New("not authorized")
)

// driveAuthError is udisksctl refused by polkit without asking (--no-user-interaction).
type driveAuthError struct {
	argv   []string // What was run
	detail string   // udisksctl's message
	// What it was run for, so that a session checks it again before it runs in a terminal.
	op  driveOp
	dev string
	id  driveIdentity
}

// recheck is checkDrive on a new listing, right before what was refused runs in a
// terminal: /dev/sdX may be another disk by then. busy is what the jobs touch then.
func (e *driveAuthError) recheck(busy func() driveBusy) error {
	now, err := listDrives(context.Background())
	if err != nil {
		return err
	}
	_, err = checkDrive(e.op, e.dev, e.id, now, busy())
	return err
}

func (e *driveAuthError) Error() string {
	return fmt.Sprintf("%s: not authorized (%s)", strings.Join(e.argv[:2], " "), e.detail)
}

func (e *driveAuthError) Is(target error) bool { return target == errDriveNotAuthorized }

// terminalArgv is the command that was refused, to run in the terminal (runInTerminal),
// where polkit's agent can ask for a password: the same argv without
// --no-user-interaction.
func (e *driveAuthError) terminalArgv() []string {
	return slices.DeleteFunc(slices.Clone(e.argv), func(a string) bool { return a == "--no-user-interaction" })
}

// driveRefusal is polkit's refusal in err, whose terminalArgv is what to run in the
// terminal; nil if err holds none.
func driveRefusal(err error) *driveAuthError {
	var auth *driveAuthError
	if errors.As(err, &auth) {
		return auth
	}
	return nil
}

// driveIdentity is what tells a device from another one later given the same /dev path.
type driveIdentity struct {
	kind, fsType, uuid, partUUID, serial, model, majMin, wwn string
	size                                                     int64
}

// driveInfo is a filesystem on a block device: a partition, a whole disk formatted without
// partitions, an unlocked LUKS volume or an LVM volume.
type driveInfo struct {
	path     string // /dev/sdb1
	name     string // sdb1
	label    string
	tran     string // usb, sata, nvme: of its disk
	mounts   []string
	disk     string // The whole disk it is on, to power off; "" when not one disk
	system   bool   // It holds a system mount: never unmounted by Twin
	readOnly bool
	// removable and hotplug are its disk's: a USB stick, an SD card.
	removable, hotplug bool
	id                 driveIdentity
}

// mounted reports whether the filesystem is mounted anywhere.
func (v driveInfo) mounted() bool { return len(v.mounts) > 0 }

// diskInfo is a whole disk, what power-off acts on.
type diskInfo struct {
	path, name, tran   string
	removable, hotplug bool
	// system: something on it is a system mount or active swap; never powered off.
	system bool
	// mounted is every filesystem on it that is mounted, with where.
	mounted []driveMount
	// blocked says why it must keep its power whatever else holds: a filesystem it shares
	// with another device (a member of btrfs, RAID, LVM spanning disks: mounted from
	// elsewhere, so no mount point here shows it), or a mount point lsblk gives no
	// filesystem for (no udev data), which Twin cannot unmount or check. "" when none.
	blocked string
	id      driveIdentity
}

// driveMount is a device mounted at a mount point.
type driveMount struct{ dev, at string }

// driveListing is what lsblk listed. read is false until a listing came; noLsblk says it
// came from a system without lsblk, and is empty.
type driveListing struct {
	volumes  []driveInfo
	disks    []diskInfo
	mountDev map[string]uint64 // Mount point → device number, for the ones looked at
	read     bool
	noLsblk  bool
}

// volume is the filesystem at dev, false if there is none.
func (l driveListing) volume(dev string) (driveInfo, bool) {
	i := slices.IndexFunc(l.volumes, func(v driveInfo) bool { return v.path == dev })
	if i < 0 {
		return driveInfo{}, false
	}
	return l.volumes[i], true
}

// disk is the disk at dev, false if there is none.
func (l driveListing) disk(dev string) (diskInfo, bool) {
	i := slices.IndexFunc(l.disks, func(d diskInfo) bool { return d.path == dev })
	if i < 0 {
		return diskInfo{}, false
	}
	return l.disks[i], true
}

// mountedAt is the filesystem mounted at dir, false if lsblk lists none there.
func (l driveListing) mountedAt(dir string) (driveInfo, bool) {
	for _, v := range l.volumes {
		if slices.Contains(v.mounts, dir) {
			return v, true
		}
	}
	return driveInfo{}, false
}

// markSystemDevice marks system every filesystem mounted from the device number dev (the
// home's), and its disk, whatever path the home is reached by.
func (l *driveListing) markSystemDevice(dev uint64) {
	hit := func(at string) bool { d, ok := l.mountDev[at]; return ok && d == dev }
	l.volumes = slices.Clone(l.volumes)
	for i := range l.volumes {
		if slices.ContainsFunc(l.volumes[i].mounts, hit) {
			l.volumes[i].system = true
		}
	}
	l.disks = slices.Clone(l.disks)
	for i := range l.disks {
		if slices.ContainsFunc(l.disks[i].mounted, func(m driveMount) bool { return hit(m.at) }) {
			l.disks[i].system = true
		}
	}
}

// lsblkColumnSets are tried in order: util-linux 2.37 has MOUNTPOINTS (every mount point
// of a device), older ones MOUNTPOINT only, and before 2.33 no PATH, which -p puts in
// NAME instead.
var lsblkColumnSets = [][]string{
	{"-o", "NAME,PATH,MAJ:MIN,TYPE,SIZE,FSTYPE,LABEL,UUID,PARTUUID,SERIAL,WWN,MOUNTPOINTS,RM,HOTPLUG,RO,MODEL,TRAN,PKNAME"},
	{"-o", "NAME,PATH,MAJ:MIN,TYPE,SIZE,FSTYPE,LABEL,UUID,PARTUUID,SERIAL,WWN,MOUNTPOINT,RM,HOTPLUG,RO,MODEL,TRAN,PKNAME"},
	{"-p", "-o", "NAME,MAJ:MIN,TYPE,SIZE,FSTYPE,LABEL,UUID,PARTUUID,SERIAL,WWN,MOUNTPOINT,RM,HOTPLUG,RO,MODEL,TRAN"},
	{"-p", "-o", "NAME,MAJ:MIN,TYPE,SIZE,FSTYPE,LABEL,UUID,PARTUUID,SERIAL,MOUNTPOINT,RM,HOTPLUG,RO,MODEL,TRAN"},
}

// listDrives runs lsblk and parses what it lists. Without lsblk it returns an empty
// listing with noLsblk set, and no error.
func listDrives(ctx context.Context) (driveListing, error) {
	ctx, cancel := context.WithTimeout(ctx, lsblkTimeout)
	defer cancel()
	var lastErr error
	for _, cols := range lsblkColumnSets {
		argv := slices.Concat([]string{"lsblk", "-J", "-b"}, cols)
		out, stderr, err := runDriveTool(ctx, argv)
		switch {
		case errors.Is(err, exec.ErrNotFound):
			return driveListing{read: true, noLsblk: true}, nil
		case ctx.Err() != nil:
			return driveListing{}, fmt.Errorf("list drives: lsblk gave no answer in %v", lsblkTimeout)
		case err != nil:
			lastErr = toolError("list drives", err, stderr)
			continue // An older lsblk refuses a column: try the next set
		}
		homes := homePaths()
		l, err := parseLsblk(out, homes...)
		if err != nil {
			return driveListing{}, fmt.Errorf("list drives: %w", err)
		}
		l.mountDev = make(map[string]uint64)
		for _, v := range l.volumes {
			for _, at := range v.mounts {
				if dev, ok := mountDevOf(at); ok {
					l.mountDev[at] = dev
				}
			}
		}
		for _, h := range homes {
			if dev, ok := homeDevOf(h); ok {
				l.markSystemDevice(dev)
			}
		}
		return l, nil
	}
	return driveListing{}, lastErr
}

// toolError is err of a drive program with the first line of what it said, prefixed with
// what was being done.
func toolError(doing string, err error, stderr string) error {
	if line, _, _ := strings.Cut(strings.TrimSpace(stderr), "\n"); line != "" {
		return fmt.Errorf("%s: %s", doing, line)
	}
	return fmt.Errorf("%s: %w", doing, err)
}

// lsblkDevice is one device of lsblk -J. Older lsblk writes every value as a string, and
// null for an empty one.
type lsblkDevice struct {
	Name        string        `json:"name"`
	Path        string        `json:"path"`
	MajMin      string        `json:"maj:min"`
	WWN         string        `json:"wwn"`
	Type        string        `json:"type"`
	Size        lsblkNumber   `json:"size"`
	FSType      string        `json:"fstype"`
	Label       string        `json:"label"`
	UUID        string        `json:"uuid"`
	PartUUID    string        `json:"partuuid"`
	Serial      string        `json:"serial"`
	MountPoints []string      `json:"mountpoints"`
	MountPoint  string        `json:"mountpoint"`
	RM          lsblkBool     `json:"rm"`
	Hotplug     lsblkBool     `json:"hotplug"`
	RO          lsblkBool     `json:"ro"`
	Model       string        `json:"model"`
	Tran        string        `json:"tran"`
	Children    []lsblkDevice `json:"children"`
}

// lsblkBool is true or false, "1" or "0", 1 or 0, or null.
type lsblkBool bool

func (b *lsblkBool) UnmarshalJSON(data []byte) error {
	switch s := strings.Trim(string(data), `"`); s {
	case "true", "1":
		*b = true
	case "false", "0", "null", "":
		*b = false
	default:
		return fmt.Errorf("not a boolean: %s", data)
	}
	return nil
}

// lsblkNumber is a number, a string of digits, or null.
type lsblkNumber int64

func (n *lsblkNumber) UnmarshalJSON(data []byte) error {
	s := strings.Trim(string(data), `"`)
	if s == "null" || s == "" {
		*n = 0
		return nil
	}
	v, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		return fmt.Errorf("not a size: %s", data)
	}
	*n = lsblkNumber(v)
	return nil
}

// skippedTypes are devices never offered, nor anything on them.
var skippedTypes = map[string]bool{"loop": true, "ram": true, "zram": true}

// skippedName reports whether a device's name is one of a RAM disk, zram (swap in memory,
// of type disk) or a loop device, whatever its type says.
func skippedName(name string) bool {
	return strings.HasPrefix(name, "loop") || strings.HasPrefix(name, "zram") || strings.HasPrefix(name, "ram")
}

// unmountable are filesystem types that are containers or swap, never mounted.
var unmountable = map[string]bool{
	"swap": true, "crypto_LUKS": true, "LVM2_member": true, "linux_raid_member": true,
	"zfs_member": true, "bcache": true, "isw_raid_member": true, "ddf_raid_member": true,
}

// systemMounts are the mount points that make a drive a system one.
var systemMounts = []string{"/", "/boot", "/boot/efi", "/efi", "/usr", "/var", "/home", "[SWAP]"}

// parseLsblk reads lsblk -J into a listing; homes are the user's home directory as named
// and resolved (none if not known), whose mount is a system one. Pure.
func parseLsblk(out []byte, homes ...string) (driveListing, error) {
	var doc struct {
		Devices []lsblkDevice `json:"blockdevices"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		return driveListing{}, fmt.Errorf("lsblk's output: %w", err)
	}
	type diskAcc struct {
		disk  diskInfo
		marks []string            // Every mount point on it, swap included
		uuids map[string][]string // Filesystem UUID of a device on it → its types
	}
	var (
		disks   []*diskAcc
		volumes []driveInfo
		onDisks = make(map[string]map[string]bool) // Volume path → the disks it was found under
		all     []string                           // Every mount point listed
	)
	var walk func(d lsblkDevice, top *diskAcc)
	walk = func(d lsblkDevice, top *diskAcc) {
		path := d.Path
		if path == "" {
			path = d.Name // lsblk -p: the name is the path
		}
		if path == "" || skippedTypes[d.Type] || skippedName(filepath.Base(path)) {
			return
		}
		mounts := d.MountPoints
		if mounts == nil && d.MountPoint != "" {
			mounts = []string{d.MountPoint}
		}
		mounts = slices.DeleteFunc(slices.Clone(mounts), func(s string) bool { return s == "" })
		all = append(all, mounts...)
		if top == nil {
			top = &diskAcc{disk: diskInfo{
				path: path, name: filepath.Base(path), tran: d.Tran,
				removable: bool(d.RM), hotplug: bool(d.Hotplug),
				id: identityOf(d),
			}}
			disks = append(disks, top)
		}
		top.marks = append(top.marks, mounts...)
		if d.UUID != "" {
			if top.uuids == nil {
				top.uuids = make(map[string][]string)
			}
			top.uuids[d.UUID] = append(top.uuids[d.UUID], cmp.Or(d.FSType, "a filesystem"))
		}
		if d.FSType != "" && !unmountable[d.FSType] {
			abs := slices.DeleteFunc(slices.Clone(mounts), func(s string) bool { return !filepath.IsAbs(s) })
			if onDisks[path] == nil {
				onDisks[path] = make(map[string]bool)
				volumes = append(volumes, driveInfo{
					path: path, name: filepath.Base(path), label: strings.TrimSpace(d.Label),
					tran: top.disk.tran, mounts: abs, readOnly: bool(d.RO),
					removable: top.disk.removable || bool(d.RM), hotplug: top.disk.hotplug || bool(d.Hotplug),
					id: identityOf(d),
				})
			}
			onDisks[path][top.disk.path] = true
			for _, at := range abs {
				if !slices.ContainsFunc(top.disk.mounted, func(m driveMount) bool { return m == driveMount{path, at} }) {
					top.disk.mounted = append(top.disk.mounted, driveMount{dev: path, at: at})
				}
			}
		}
		for _, c := range d.Children {
			walk(c, top)
		}
	}
	for _, d := range doc.Devices {
		walk(d, nil)
	}

	system := slices.Clone(systemMounts)
	for _, home := range homes {
		homeMount := ""
		for _, at := range all {
			if home != "" && filepath.IsAbs(at) && within(home, at) && len(at) > len(homeMount) {
				homeMount = at
			}
		}
		if homeMount != "" {
			system = append(system, homeMount)
		}
	}
	isSystem := func(mounts []string) bool {
		return slices.ContainsFunc(mounts, func(at string) bool { return slices.Contains(system, at) })
	}

	l := driveListing{read: true}
	diskKind := make(map[string]string)
	// A filesystem UUID found on more than one top-level device: a filesystem (or RAID,
	// LVM group, a device lsblk shows under two parents) that spans them.
	uuidDisks := make(map[string]int)
	for _, acc := range disks {
		for u := range acc.uuids {
			uuidDisks[u]++
		}
	}
	for _, acc := range disks {
		acc.disk.system = isSystem(acc.marks)
		acc.disk.blocked = blockedReason(acc.uuids, uuidDisks, acc.marks, acc.disk.mounted)
		diskKind[acc.disk.path] = acc.disk.id.kind
		if acc.disk.id.kind == "disk" { // Not an optical drive or an md array: nothing to power off
			l.disks = append(l.disks, acc.disk)
		}
	}
	for _, v := range volumes {
		v.system = isSystem(v.mounts)
		if len(onDisks[v.path]) == 1 {
			for d := range onDisks[v.path] {
				if diskKind[d] == "disk" {
					v.disk = d
				}
			}
		}
		l.volumes = append(l.volumes, v)
	}
	return l, nil
}

// blockedReason is why a disk must not be powered off although nothing listed is mounted
// on it: a filesystem UUID of one of its devices that another top-level device also has
// (uuidDisks counts the devices per UUID), or a mount point on it with no filesystem listed
// in mounted. "" when neither.
func blockedReason(uuids map[string][]string, uuidDisks map[string]int, marks []string, mounted []driveMount) string {
	shared := make([]string, 0, len(uuids))
	for u := range uuids {
		if uuidDisks[u] > 1 {
			shared = append(shared, u)
		}
	}
	if len(shared) > 0 {
		slices.Sort(shared)
		return fmt.Sprintf("it holds part of %s %s, which spans other devices too", uuids[shared[0]][0], shared[0])
	}
	for _, at := range marks {
		if filepath.IsAbs(at) && !slices.ContainsFunc(mounted, func(m driveMount) bool { return m.at == at }) {
			return fmt.Sprintf("%s is mounted from it, but lsblk lists no filesystem there to unmount", at)
		}
	}
	return ""
}

// identityOf is what identifies d.
func identityOf(d lsblkDevice) driveIdentity {
	return driveIdentity{
		kind: d.Type, fsType: d.FSType, uuid: d.UUID, partUUID: d.PartUUID,
		serial: strings.TrimSpace(d.Serial), model: strings.TrimSpace(d.Model), size: int64(d.Size),
		majMin: strings.TrimSpace(d.MajMin), wwn: strings.TrimSpace(d.WWN),
	}
}

// driveOp is what is done to a drive.
type driveOp int

const (
	driveMountOp driveOp = iota
	driveUnmountOp
	drivePowerOffOp
)

func (op driveOp) String() string {
	return [...]string{"mount", "unmount", "power off"}[op]
}

// driveBusy is what the active jobs touch: their paths, by name and resolved (jobpaths.go).
type driveBusy []jobPath

// jobsOf asks jm what its jobs touch at the moment it is called; safe from a command's
// goroutine.
func jobsOf(jm *jobManager) func() driveBusy {
	return func() driveBusy { return jm.activePaths() }
}

// on reports whether a path of the jobs is at or below one of mounts, by name or by being
// on the device mounted there (devs: mount point → device number, as far as known).
func (b driveBusy) on(mounts []string, devs map[string]uint64) (string, bool) {
	for _, at := range mounts {
		dev, devKnown := devs[at]
		for _, jp := range b {
			if within(jp.path, at) {
				return jp.path, true
			}
			if devKnown && jp.known && slices.ContainsFunc(jp.chain, func(k fileKey) bool { return k.dev == dev }) {
				return jp.path, true
			}
		}
	}
	return "", false
}

// checkDevPath refuses a device path that is not a clean absolute path under /dev.
func checkDevPath(dev string) error {
	if !strings.HasPrefix(dev, "/dev/") || filepath.Clean(dev) != dev || len(dev) == len("/dev/") {
		return fmt.Errorf("%q is not a device under /dev", dev)
	}
	return nil
}

// driveTarget is what checkDrive found in the new listing: the filesystem (mount,
// unmount) or the disk (power off).
type driveTarget struct {
	volume driveInfo
	disk   diskInfo
}

// checkDrive is the rule before op on the device dev, which was id when the user chose it:
// it must be a /dev path in the listing now, still the same device, and for an unmount or
// a power-off not a system drive nor under an active job. Pure.
func checkDrive(op driveOp, dev string, id driveIdentity, now driveListing, busy driveBusy) (driveTarget, error) {
	if err := checkDevPath(dev); err != nil {
		return driveTarget{}, fmt.Errorf("%s: %w", op, err)
	}
	gone := fmt.Errorf("%s %s: no longer listed; list the drives again", op, dev)
	changed := fmt.Errorf("%s %s: it is another device than the one listed; list the drives again", op, dev)
	if op == drivePowerOffOp {
		d, ok := now.disk(dev)
		switch {
		case !ok:
			return driveTarget{}, gone
		case d.id != id:
			return driveTarget{}, changed
		case d.system:
			return driveTarget{}, fmt.Errorf("power off %s: it holds a system mount (/, /home, swap or your home)", dev)
		case d.blocked != "":
			return driveTarget{}, fmt.Errorf("power off %s: %s", dev, d.blocked)
		case !d.removable && d.tran != "usb": // Hotplug alone can be an internal disk on AHCI
			return driveTarget{}, fmt.Errorf("power off %s: it is not a removable or USB drive", dev)
		}
		mounts := make([]string, 0, len(d.mounted))
		for _, mt := range d.mounted {
			mounts = append(mounts, mt.at)
		}
		if err := now.checkMounts(mounts); err != nil {
			return driveTarget{}, fmt.Errorf("power off %s: %w", dev, err)
		}
		if p, ok := busy.on(mounts, now.mountDev); ok {
			return driveTarget{}, fmt.Errorf("power off %s: a job is working on %s; wait for it or cancel it", dev, p)
		}
		return driveTarget{disk: d}, nil
	}
	v, ok := now.volume(dev)
	switch {
	case !ok:
		return driveTarget{}, gone
	case v.id != id:
		return driveTarget{}, changed
	}
	if op == driveMountOp {
		return driveTarget{volume: v}, nil // Mounted already: udisksctl says so, and the mount point is reported
	}
	switch {
	case !v.mounted():
		return driveTarget{}, fmt.Errorf("unmount %s: it is not mounted", dev)
	case v.system:
		return driveTarget{}, fmt.Errorf("unmount %s: it is a system mount (%s)", dev, v.mounts[0])
	}
	if err := now.checkMounts(v.mounts); err != nil {
		return driveTarget{}, fmt.Errorf("unmount %s: %w", dev, err)
	}
	if p, ok := busy.on(v.mounts, now.mountDev); ok {
		return driveTarget{}, fmt.Errorf("unmount %s: a job is working on %s; wait for it or cancel it", dev, p)
	}
	return driveTarget{volume: v}, nil
}

// checkMounts refuses mount points Twin cannot be sure of: a name lsblk could not give as
// it is (not UTF-8: JSON turned its bytes into U+FFFD), or one that is not the root of a
// mount when looked at (mountDev has only those). Its jobs could not be told apart.
func (l driveListing) checkMounts(mounts []string) error {
	for _, at := range mounts {
		if !utf8.ValidString(at) || strings.ContainsRune(at, utf8.RuneError) {
			return fmt.Errorf("the mount point %q has a name Twin cannot read exactly; unmount it another way", at)
		}
		if _, ok := l.mountDev[at]; !ok {
			return fmt.Errorf("%s could not be checked as a mount point; unmount it another way", at)
		}
	}
	return nil
}

// udisksArgv is the argv of udisksctl verb on dev.
func udisksArgv(verb, dev string) []string {
	return []string{"udisksctl", verb, "--block-device=" + dev, "--no-user-interaction"}
}

// runUdisks runs udisksctl for op on dev, checked to be id, and returns its standard output. polkit's refusal is
// a *driveAuthError; udisksctl not installed is errNoUdisksctl.
func runUdisks(ctx context.Context, op driveOp, dev string, id driveIdentity) ([]byte, error) {
	verb := [...]string{"mount", "unmount", "power-off"}[op]
	ctx, cancel := context.WithTimeout(ctx, driveTimeout)
	defer cancel()
	argv := udisksArgv(verb, dev)
	out, stderr, err := runDriveTool(ctx, argv)
	switch {
	case err == nil:
		return out, nil
	case errors.Is(err, exec.ErrNotFound):
		return nil, errNoUdisksctl
	case ctx.Err() != nil:
		return nil, fmt.Errorf("%s %s: udisksctl gave no answer in %v", verb, dev, driveTimeout)
	case notAuthorized(stderr):
		return nil, &driveAuthError{argv: argv, detail: udisksMessage(stderr), op: op, dev: dev, id: id}
	case udisksMessage(stderr) != "":
		if msg := udisksMessage(stderr); strings.Contains(msg, dev) {
			return nil, errors.New(msg) // "Error unmounting /dev/sdb1: target is busy" says it all
		}
		return nil, fmt.Errorf("%s %s: %s", verb, dev, udisksMessage(stderr))
	}
	return nil, fmt.Errorf("%s %s: %w", verb, dev, err)
}

// notAuthorized reports whether udisksctl's error is polkit's refusal. The D-Bus error
// name is never translated; the text is for an older udisks.
func notAuthorized(stderr string) bool {
	return strings.Contains(stderr, "org.freedesktop.UDisks2.Error.NotAuthorized") ||
		strings.Contains(stderr, "Not authorized")
}

// udisksMessage is the first line of udisksctl's error without the D-Bus error name:
// "Error unmounting /dev/sdb1: target is busy".
func udisksMessage(stderr string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(stderr), "\n")
	if i := strings.Index(line, "GDBus.Error:"); i >= 0 {
		rest := line[i+len("GDBus.Error:"):]
		if _, msg, ok := strings.Cut(rest, ": "); ok {
			line = msg // udisksctl repeats "Error unmounting /dev/sdb1:" after the D-Bus name
		}
	}
	return strings.TrimSpace(line)
}

// parseMounted is the mount point in udisksctl mount's "Mounted /dev/sdb1 at /run/media/u/X."
// ("" if it says none): a hint only, which a new listing confirms.
func parseMounted(out []byte, dev string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(out)), "\n")
	_, at, ok := strings.Cut(line, " "+dev+" at ")
	if !ok {
		return ""
	}
	return strings.TrimSpace(at)
}

// mountPointOf picks where dev is mounted in the listing after a mount: the place udisksctl
// named if the listing has it there (with or without the full stop older versions end the
// line with), else the one place the listing has.
func mountPointOf(v driveInfo, said string) (string, bool) {
	for _, s := range []string{said, strings.TrimSuffix(said, ".")} {
		if s != "" && slices.Contains(v.mounts, s) {
			return s, true
		}
	}
	if len(v.mounts) == 1 {
		return v.mounts[0], true
	}
	return "", false
}

// drivesListedMsg is a listing from listDrivesCmd.
type drivesListedMsg struct {
	seq  int
	list driveListing
	err  error
}

// apply installs the listing; one that failed leaves the last one and is reported. A
// listing older than the last one asked for is dropped: commands end in any order.
func (msg drivesListedMsg) apply(m *model) tea.Cmd {
	if msg.seq != m.driveSeq {
		return nil
	}
	m.driveDone = msg.seq
	if msg.err != nil {
		m.driveErr = msg.err.Error()
		return m.reportError(msg.err)
	}
	m.driveList, m.driveErr = msg.list, ""
	return nil
}

// listDrivesCmd lists the drives, as request number m.driveSeq.
func (m *model) listDrivesCmd() tea.Cmd {
	m.driveSeq++
	seq := m.driveSeq
	return func() tea.Msg {
		l, err := listDrives(context.Background())
		return drivesListedMsg{seq: seq, list: l, err: err}
	}
}

// driveMountedMsg is a filesystem mounted: dev at mountPoint, for the pane paneID (noPane
// for none), which goes there.
type driveMountedMsg struct {
	dev, mountPoint string
	paneID          int
	err             error
}

// apply moves the pane that asked to the mount point (closing its picker), or reports the
// failure and offers to run a refused udisksctl in the terminal; it reads the drives again
// either way.
func (msg driveMountedMsg) apply(m *model) tea.Cmd {
	m.driveFinished(msg.dev)
	if msg.err != nil {
		return tea.Batch(m.reportError(msg.err), m.offerDriveTerminal(msg.err), m.drivesChanged())
	}
	return tea.Batch(m.mountedGo(msg.paneID, msg.mountPoint), m.drivesChanged())
}

// mountDriveCmd mounts v, the filesystem as the user chose it from a listing, for the pane
// paneID (noPane for none).
func mountDriveCmd(v driveInfo, paneID int) tea.Cmd {
	return func() tea.Msg {
		at, err := mountDrive(context.Background(), v)
		return driveMountedMsg{dev: v.path, mountPoint: at, paneID: paneID, err: err}
	}
}

// mountDrive mounts v through udisksctl and returns where, as a new listing shows it.
func mountDrive(ctx context.Context, v driveInfo) (string, error) {
	if err := checkDevPath(v.path); err != nil {
		return "", fmt.Errorf("mount: %w", err)
	}
	now, err := listDrives(ctx)
	if err != nil {
		return "", err
	}
	t, err := checkDrive(driveMountOp, v.path, v.id, now, nil)
	if err != nil {
		return "", err
	}
	if t.volume.mounted() {
		return t.volume.mounts[0], nil
	}
	out, err := runUdisks(ctx, driveMountOp, v.path, v.id)
	if err != nil {
		return "", err
	}
	after, err := listDrives(ctx)
	if err != nil {
		return "", err
	}
	nv, ok := after.volume(v.path)
	if !ok || nv.id != v.id {
		return "", fmt.Errorf("mount %s: the device changed while it was mounted; list the drives again", v.path)
	}
	at, ok := mountPointOf(nv, parseMounted(out, v.path))
	if !ok {
		return "", fmt.Errorf("mount %s: udisksctl reported it mounted, but it is not listed as mounted", v.path)
	}
	return at, nil
}

// driveUnmountedMsg is a filesystem unmounted (dev "" when it went through umount): mounts
// are the places it was mounted at, whose panes reload.
// listErr is a listing that failed before the favorites' unmount fell back to umount.
type driveUnmountedMsg struct {
	dev     string
	mounts  []string
	err     error
	listErr error
}

// apply reports a failure, reloads the panes that were on the mount points and reads the
// drives again.
func (msg driveUnmountedMsg) apply(m *model) tea.Cmd {
	m.driveFinished(append([]string{msg.dev}, msg.mounts...)...)
	cmds := []tea.Cmd{m.reportError(msg.listErr), m.reportError(msg.err), m.offerDriveTerminal(msg.err), m.drivesChanged()}
	if msg.err == nil {
		cmds = append(cmds, m.reloadPanesOn(msg.mounts))
	}
	return tea.Batch(cmds...)
}

// unmountVolumeCmd unmounts v, the filesystem as the user chose it from a listing.
func unmountVolumeCmd(v driveInfo, jm *jobManager) tea.Cmd {
	return func() tea.Msg {
		mounts, err := unmountVolume(context.Background(), v.path, v.id, jobsOf(jm))
		return driveUnmountedMsg{dev: v.path, mounts: mounts, err: err}
	}
}

// unmountVolume unmounts dev, which must still be id, through udisksctl, and confirms it
// with a new listing. It returns the mount points dev had. busy is asked after the listing,
// right before udisksctl runs, so a job started meanwhile counts.
func unmountVolume(ctx context.Context, dev string, id driveIdentity, busy func() driveBusy) ([]string, error) {
	now, err := listDrives(ctx)
	if err != nil {
		return nil, err
	}
	return unmountListed(ctx, now, dev, id, busy)
}

// unmountListed is unmountVolume with now, a listing just made.
func unmountListed(ctx context.Context, now driveListing, dev string, id driveIdentity, busy func() driveBusy) ([]string, error) {
	t, err := checkDrive(driveUnmountOp, dev, id, now, busy())
	if err != nil {
		return nil, err
	}
	if _, err := runUdisks(ctx, driveUnmountOp, dev, id); err != nil {
		return nil, err
	}
	return t.volume.mounts, confirmUnmounted(ctx, dev)
}

// confirmUnmounted lists the drives again and fails if dev is still mounted.
func confirmUnmounted(ctx context.Context, dev string) error {
	after, err := listDrives(ctx)
	if err != nil {
		return err
	}
	if v, ok := after.volume(dev); ok && v.mounted() {
		return fmt.Errorf("unmount %s: still mounted at %s", dev, v.mounts[0])
	}
	return nil
}

// unmountDriveCmd unmounts the drive mounted at dir, from the favorites: through udisksctl
// when lsblk lists a filesystem there (no root needed); else, without udisksctl, or when
// polkit refuses (a mount fstab lets users unmount), with umount as before. Either way not
// while a job works on it. When umount fails after polkit refused, the error holds both,
// so driveRefusal still finds udisksctl's argv.
func unmountDriveCmd(dir string, jm *jobManager) tea.Cmd {
	return func() tea.Msg {
		ctx := context.Background()
		busy := jobsOf(jm)
		now, listErr := listDrives(ctx)
		var authErr error
		if listErr == nil {
			if v, ok := now.mountedAt(dir); ok {
				mounts, err := unmountListed(ctx, now, v.path, v.id, busy)
				switch {
				case errors.Is(err, errNoUdisksctl):
				case errors.Is(err, errDriveNotAuthorized):
					authErr = err
				default:
					if mounts == nil {
						mounts = []string{dir}
					}
					return driveUnmountedMsg{dev: v.path, mounts: mounts, err: err}
				}
			}
		}
		if p, ok := busy().on([]string{dir}, now.mountDev); ok {
			return driveUnmountedMsg{mounts: []string{dir}, listErr: listErr,
				err: fmt.Errorf("unmount %s: a job is working on %s; wait for it or cancel it", dir, p)}
		}
		err := umountDir(ctx, dir)
		if err != nil && authErr != nil {
			err = errors.Join(authErr, err)
		}
		return driveUnmountedMsg{mounts: []string{dir}, err: err, listErr: listErr}
	}
}

// umountDir runs umount on dir, which needs the mount to allow users (fstab's user).
func umountDir(ctx context.Context, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, driveTimeout)
	defer cancel()
	_, stderr, err := runDriveTool(ctx, []string{"umount", dir})
	if err != nil {
		return toolError("unmount "+dir, err, stderr) // umount's own message names the reason
	}
	return nil
}

// drivePoweredOffMsg is a disk powered off, or not (err): unmounted are the mount points
// unmounted on the way, whose panes reload either way.
type drivePoweredOffMsg struct {
	disk      string
	unmounted []string
	err       error
}

// apply reports how it went, reloads the panes that were on what was unmounted and reads
// the drives again.
func (msg drivePoweredOffMsg) apply(m *model) tea.Cmd {
	m.driveFinished(msg.disk)
	cmds := []tea.Cmd{m.drivesChanged(), m.reloadPanesOn(msg.unmounted)}
	if msg.err != nil {
		cmds = append(cmds, m.reportError(msg.err), m.offerDriveTerminal(msg.err))
	} else {
		cmds = append(cmds, m.notify(fmt.Sprintf("%s is powered off: it can be unplugged", msg.disk)))
	}
	return tea.Batch(cmds...)
}

// powerOffCmd powers off d, the disk as the user chose it from a listing.
func powerOffCmd(d diskInfo, jm *jobManager) tea.Cmd {
	return func() tea.Msg {
		unmounted, err := powerOff(context.Background(), d.path, d.id, jobsOf(jm))
		return drivePoweredOffMsg{disk: d.path, unmounted: unmounted, err: err}
	}
}

// powerOff unmounts every filesystem mounted on the disk dev, the deepest mount point
// first, stopping at the first failure, then powers it off once a new listing shows it
// the same and with nothing mounted and no job on what was mounted. It returns the mount
// points it unmounted. busy is asked again right before each program runs.
func powerOff(ctx context.Context, dev string, id driveIdentity, busy func() driveBusy) ([]string, error) {
	now, err := listDrives(ctx)
	if err != nil {
		return nil, err
	}
	t, err := checkDrive(drivePowerOffOp, dev, id, now, busy())
	if err != nil {
		return nil, err
	}
	mounted := slices.Clone(t.disk.mounted)
	slices.SortStableFunc(mounted, func(a, b driveMount) int { return len(b.at) - len(a.at) })
	var unmounted []string
	done := make(map[string]bool)
	for _, mt := range mounted {
		if done[mt.dev] {
			continue
		}
		v, _ := now.volume(mt.dev)
		mounts, err := unmountVolume(ctx, mt.dev, v.id, busy)
		if err != nil {
			return unmounted, fmt.Errorf("power off %s: %w", dev, err)
		}
		done[mt.dev] = true
		unmounted = append(unmounted, mounts...)
	}
	after, err := listDrives(ctx)
	if err != nil {
		return unmounted, err
	}
	d, ok := after.disk(dev)
	switch {
	case !ok || d.id != id:
		return unmounted, fmt.Errorf("power off %s: the disk changed; list the drives again", dev)
	case len(d.mounted) > 0:
		return unmounted, fmt.Errorf("power off %s: %s is mounted again at %s", dev, d.mounted[0].dev, d.mounted[0].at)
	case d.blocked != "":
		return unmounted, fmt.Errorf("power off %s: %s", dev, d.blocked)
	case d.system:
		return unmounted, fmt.Errorf("power off %s: it holds a system mount now", dev)
	}
	var was []string
	for _, mt := range t.disk.mounted {
		was = append(was, mt.at)
	}
	if p, ok := busy().on(was, now.mountDev); ok {
		return unmounted, fmt.Errorf("power off %s: a job is working on %s; wait for it or cancel it", dev, p)
	}
	if _, err := runUdisks(ctx, drivePowerOffOp, dev, id); err != nil {
		return unmounted, err
	}
	return unmounted, nil
}

// drivesChanged reads the drives again: the favorites' list, and the listing once one was
// asked for.
func (m *model) drivesChanged() tea.Cmd {
	if m.driveList.read {
		return tea.Batch(refreshDrivesCmd(), m.listDrivesCmd())
	}
	return refreshDrivesCmd()
}

// panesOnMounts are the panes shown on a local folder at or below one of mounts.
func (m *model) panesOnMounts(mounts []string) []*pane {
	var on []*pane
	for _, p := range m.panes() {
		if p.source == (localFS{}) && slices.ContainsFunc(mounts, func(at string) bool { return within(p.path, at) }) {
			on = append(on, p)
		}
	}
	return on
}

// reloadPanesOn reloads the panes on mounts, which climb to the nearest folder still there.
// A hidden tab is read again when it is shown, the same way.
func (m *model) reloadPanesOn(mounts []string) tea.Cmd {
	var cmds []tea.Cmd
	for _, p := range m.panesOnMounts(mounts) {
		cmds = append(cmds, p.refreshCmd(""))
	}
	return tea.Batch(cmds...)
}
