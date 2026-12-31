package twin

import (
	"fmt"
	"maps"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// The drive picker (Alt+F1 for the left pane, Alt+F2 for the right one, as in mc): the
// drives lsblk lists, grouped by disk, and the hosts of ~/.ssh/config, in place of the pane
// it is for. Opening it makes that pane the active one, since a dialog is drawn in place of
// the active pane. It reads the drives and the hosts again when it opens and on r.
//
// Rules:
//
//   - Enter on a mounted filesystem moves the pane to its mount point; on one that is not
//     mounted it mounts it (udisksctl, drives.go) and the pane goes there when the mount
//     is done: driveMountedMsg names the pane, and the picker closes then.
//   - u unmounts without asking (nothing is lost: a busy filesystem stays mounted). p
//     powers off the filesystem's disk, always after a question that names the disk, armed
//     (keyGuard) so a key typed on never answers it. What checkDrive refuses on the listing
//     shown (a system drive, a blocked or fixed disk, a mount point Twin cannot check) is
//     the picker's note, with no question. The command checks everything again on a new
//     listing before it acts.
//   - polkit's refusal offers to run the same udisksctl command in the terminal, where its
//     agent can ask for a password (offerDriveTerminal); the drives are read again after.
//   - Without lsblk the picker lists the mounted drives of /proc/mounts (getMountedDrives),
//     which Enter goes to and u unmounts as the favorites do.
//   - Enter on a host is connectHost: dialSFTP, as the Connect dialog (modal_connect.go).
//   - Everything from lsblk, the mounts and the ssh config is drawn through safeText.

// drivesModal is the drive picker for the pane paneID, on side side.
type drivesModal struct {
	side   int
	paneID int
	cursor int    // Index into pickerEntries, when key is not found
	key    string // The entry under the cursor (pickEntry.key), kept as the list changes
	top    int    // The first line of the list shown; moved only to keep the cursor in view
	note   string // Why the last key did nothing; cleared by the next key
}

// pickKind is what an entry of the picker is.
type pickKind int

const (
	pickVolume pickKind = iota // A filesystem lsblk lists
	pickMount                  // A mount point of /proc/mounts, without lsblk
	pickHost                   // A host of the ssh config
)

// pickEntry is an entry of the picker the cursor can be on.
type pickEntry struct {
	kind pickKind
	vol  driveInfo
	path string // pickMount
	host sshHost
}

// key names the entry, so that the cursor stays on it when the listing changes.
func (e pickEntry) key() string {
	switch e.kind {
	case pickVolume:
		return "v" + e.vol.path
	case pickMount:
		return "m" + e.path
	}
	return "h" + e.host.Name
}

// pickSection is a group of lines of the picker: a heading, a disk's line or a line of
// text (any of them, or none), then its entries.
type pickSection struct {
	heading string
	disk    *diskInfo
	text    string
	entries []pickEntry
}

// driveGlyphs mark a removable drive and a system one, in Unicode and in ASCII.
type driveGlyphs struct{ removable, system string }

var (
	driveGlyphsUnicode = driveGlyphs{removable: "⏏", system: "⌂"}
	driveGlyphsASCII   = driveGlyphs{removable: "^", system: "#"}
)

func (m *model) driveGlyphs() driveGlyphs {
	if m.env.asciiOnly {
		return driveGlyphsASCII
	}
	return driveGlyphsUnicode
}

// The actions that open the picker.
const (
	drivesLeftAction  = "drives_left"
	drivesRightAction = "drives_right"
)

// openDrives makes the pane on side the active one and opens its picker, reading the
// drives and the hosts again.
func (m *model) openDrives(side int) tea.Cmd {
	m.activate(side)
	m.openModal(drivesModal{side: side, paneID: m.activePane().id})
	return m.rereadPicker()
}

// rereadPicker reads again what the picker lists.
func (m *model) rereadPicker() tea.Cmd {
	return tea.Batch(m.listDrivesCmd(), refreshDrivesCmd(), m.loadSSHHosts())
}

// pickerSections are the picker's groups, in its order: the drives by disk (or the mounted
// drives without lsblk), then the ssh hosts.
func pickerSections(m *model) []pickSection {
	var secs []pickSection
	l := m.driveList
	switch {
	case l.noLsblk:
		sec := pickSection{heading: "Mounted drives", text: "lsblk is not installed: only the mounted drives are listed"}
		for _, p := range m.drives {
			sec.entries = append(sec.entries, pickEntry{kind: pickMount, path: p})
		}
		if len(m.drives) == 0 {
			sec.text = "lsblk is not installed, and no drive is mounted under /media, /mnt or /run/media"
		}
		secs = append(secs, sec)
	case !l.read && m.driveErr != "":
		secs = append(secs, pickSection{heading: "Drives", text: "Could not list the drives: " + m.driveErr})
	case !l.read:
		secs = append(secs, pickSection{heading: "Drives", text: "Reading the drives…"})
	default:
		secs = append(secs, pickSection{heading: "Drives"})
		placed := make(map[string]bool)
		for i := range l.disks {
			d := &l.disks[i]
			sec := pickSection{disk: d}
			for _, v := range l.volumes {
				if v.disk == d.path {
					sec.entries = append(sec.entries, pickEntry{kind: pickVolume, vol: v})
					placed[v.path] = true
				}
			}
			if len(sec.entries) > 0 {
				secs = append(secs, sec)
			}
		}
		other := pickSection{heading: "Other"}
		for _, v := range l.volumes {
			if !placed[v.path] {
				other.entries = append(other.entries, pickEntry{kind: pickVolume, vol: v})
			}
		}
		if len(other.entries) > 0 {
			secs = append(secs, other)
		}
		if len(l.volumes) == 0 {
			secs[0].text = "No drives found"
		}
	}
	hosts := pickSection{heading: "SSH hosts"}
	for _, h := range m.sshHosts {
		hosts.entries = append(hosts.entries, pickEntry{kind: pickHost, host: h})
	}
	if len(m.sshHosts) == 0 {
		hosts.text = "No hosts in ~/.ssh/config"
	}
	return append(secs, hosts)
}

// pickerEntries are the entries of the picker, in its order.
func pickerEntries(m *model) []pickEntry {
	var es []pickEntry
	for _, s := range pickerSections(m) {
		es = append(es, s.entries...)
	}
	return es
}

// index is the entry under the cursor: the one it was on, else the same place.
func (d drivesModal) index(entries []pickEntry) int {
	for i, e := range entries {
		if e.key() == d.key {
			return i
		}
	}
	return clampIndex(d.cursor, len(entries))
}

// moveTo puts the cursor on entry i of entries, scrolled into view.
func (d drivesModal) moveTo(m *model, entries []pickEntry, i int) drivesModal {
	d.cursor = clampIndex(i, len(entries))
	d.key = ""
	if d.cursor >= 0 && d.cursor < len(entries) {
		d.key = entries[d.cursor].key()
	}
	width, height := m.activePane().boxSize()
	_, _, d.top = d.body(m, width, height)
	return d
}

// action is the name of the action that opens this picker, and other the other side's.
func (d drivesModal) action() (this, other string) {
	if d.side == sideLeft {
		return drivesLeftAction, drivesRightAction
	}
	return drivesRightAction, drivesLeftAction
}

func (d drivesModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return d, nil
	}
	entries := pickerEntries(m)
	i := d.index(entries)
	d.note = ""
	this, other := d.action()
	switch {
	case m.keyRuns(key, this): // The key that opened it closes it
		return nil, nil
	case m.keyRuns(key, other): // The other pane's picker in its place
		side := sideRight
		if d.side == sideRight {
			side = sideLeft
		}
		return nil, m.openDrives(side)
	}
	switch key.String() {
	case "esc":
		return nil, nil
	case "up":
		i--
	case "down":
		i++
	case "home":
		i = 0
	case "end":
		i = len(entries) - 1
	case "pgup":
		i -= d.pageRows(m)
	case "pgdown":
		i += d.pageRows(m)
	case "r":
		return d.moveTo(m, entries, i), m.rereadPicker()
	case "enter":
		if i >= 0 && i < len(entries) {
			return d.enter(m, entries[i])
		}
	case "u":
		if i >= 0 && i < len(entries) {
			var cmd tea.Cmd
			d, cmd = d.unmount(m, entries[i])
			return d.moveTo(m, entries, i), cmd
		}
	case "p":
		if i >= 0 && i < len(entries) {
			d = d.powerOff(m, entries[i])
		}
	}
	return d.moveTo(m, entries, i), nil
}

// pageRows is how far PgUp and PgDn move: the list's rows.
func (d drivesModal) pageRows(m *model) int {
	width, height := m.activePane().boxSize()
	return max(d.listRows(m, width, height), 1)
}

// connectHost is Enter on a host of the picker: the command that connects the pane paneID
// to h over SFTP, on the remote home, or why not. ssh gets the name as written on the Host
// line and reads its config for the rest (HostName, User, Port).
func (m *model) connectHost(paneID int, h sshHost) (tea.Cmd, error) {
	t := hostTarget(h)
	if err := t.check(); err != nil {
		return nil, err
	}
	cmd, _ := m.dialSFTP(paneID, t, "") // As the Connect dialog connects; no dialog waits for it
	return cmd, nil
}

// enter goes to the entry: a mount point, a filesystem to mount first, a host.
func (d drivesModal) enter(m *model, e pickEntry) (modal, tea.Cmd) {
	switch e.kind {
	case pickHost:
		cmd, err := m.connectHost(d.paneID, e.host)
		if err != nil {
			d.note = err.Error()
			return d, nil
		}
		return nil, cmd
	case pickMount:
		return d.goTo(m, e.path)
	}
	v := e.vol
	if doing := m.driveDoing[v.path]; doing != "" {
		d.note = fmt.Sprintf("%s: %s", v.path, doing)
		return d, nil
	}
	if v.mounted() {
		return d.goTo(m, v.mounts[0])
	}
	m.setDriveDoing("mounting…", v.path)
	return d, mountDriveCmd(v, d.paneID)
}

// goTo moves the picker's pane to the folder dir and closes the picker.
func (d drivesModal) goTo(m *model, dir string) (modal, tea.Cmd) {
	if !filepath.IsAbs(dir) { // [SWAP]
		d.note = fmt.Sprintf("%s is not a folder", dir)
		return d, nil
	}
	p := m.paneWithID(d.paneID)
	if p == nil {
		return nil, nil
	}
	return nil, p.loadDirectoryCmd(localFS{}, dir, "")
}

// unmount unmounts the entry's filesystem, unless the listing shown says it cannot be.
func (d drivesModal) unmount(m *model, e pickEntry) (drivesModal, tea.Cmd) {
	switch e.kind {
	case pickHost:
		return d, nil
	case pickMount:
		if doing := m.driveDoing[e.path]; doing != "" {
			d.note = fmt.Sprintf("%s: %s", e.path, doing)
			return d, nil
		}
		m.setDriveDoing("unmounting…", e.path)
		return d, unmountDriveCmd(e.path, m.jobs)
	}
	v := e.vol
	if doing := m.driveDoing[v.path]; doing != "" {
		d.note = fmt.Sprintf("%s: %s", v.path, doing)
		return d, nil
	}
	if _, err := checkDrive(driveUnmountOp, v.path, v.id, m.driveList, nil); err != nil {
		d.note = err.Error()
		return d, nil
	}
	m.setDriveDoing("unmounting…", v.path)
	return d, unmountVolumeCmd(v, m.jobs)
}

// powerOff asks to power off the disk of the entry's filesystem, unless the listing shown
// says it cannot be.
func (d drivesModal) powerOff(m *model, e pickEntry) drivesModal {
	switch e.kind {
	case pickHost:
		return d
	case pickMount:
		d.note = "Power off needs lsblk, which is not installed"
		return d
	}
	disk, ok := m.driveList.disk(e.vol.disk)
	if !ok {
		d.note = fmt.Sprintf("power off: %s is not on one disk Twin can power off", e.vol.path)
		return d
	}
	if doing := m.driveDoing[disk.path]; doing != "" {
		d.note = fmt.Sprintf("%s: %s", disk.path, doing)
		return d
	}
	if _, err := checkDrive(drivePowerOffOp, disk.path, disk.id, m.driveList, nil); err != nil {
		d.note = err.Error()
		return d
	}
	what := disk.path
	if model := strings.TrimSpace(disk.id.model); model != "" {
		what += " (" + model + ")"
	}
	prompt := fmt.Sprintf("Power off %s? Its mounted filesystems are unmounted first", what)
	c := newConfirmModal(prompt, func(m *model) tea.Cmd {
		m.setDriveDoing("powering off…", disk.path)
		return powerOffCmd(disk, m.jobs)
	})
	c.arm(m) // A key typed on after p never answers it
	m.openModal(c)
	return d
}

// paneWithID is the shown pane with id, nil when none is (its tab is hidden or closed).
func (m *model) paneWithID(id int) *pane {
	for _, p := range m.panes() {
		if p.id == id {
			return p
		}
	}
	return nil
}

// setDriveDoing notes that the picker started what on the devices (or mount points) devs.
func (m *model) setDriveDoing(what string, devs ...string) {
	m.driveDoing = maps.Clone(m.driveDoing)
	if m.driveDoing == nil {
		m.driveDoing = make(map[string]string)
	}
	for _, dev := range devs {
		m.driveDoing[dev] = what
	}
}

// driveFinished notes that what was started on devs (devices or mount points) is over.
func (m *model) driveFinished(devs ...string) {
	if len(m.driveDoing) == 0 {
		return
	}
	m.driveDoing = maps.Clone(m.driveDoing)
	for _, dev := range devs {
		delete(m.driveDoing, dev)
	}
}

// mountedGo moves the pane paneID to at, where the drive it asked for was mounted, and
// closes its picker, only while that picker is still open: once the user closed it, the
// pane may be showing something else they chose, and the mount is only said.
func (m *model) mountedGo(paneID int, at string) tea.Cmd {
	if at == "" {
		return nil
	}
	p := m.paneWithID(paneID)
	open := false
	for i := len(m.modals) - 1; i >= 0; i-- {
		if d, ok := m.modals[i].(drivesModal); ok && d.paneID == paneID {
			m.setModal(i, nil)
			open = true
		}
	}
	if p == nil || !open {
		return m.notify("Mounted at " + at) // The status bar draws it through safeText
	}
	return p.loadDirectoryCmd(localFS{}, at, "")
}

// offerDriveTerminal asks, when err is polkit's refusal, to run the refused udisksctl
// command in the terminal, where polkit's agent can ask for a password. The question comes
// from a result: over the picker when it is on top (armed, so keys typed on do not answer
// it), else under the dialogs open (openBelow).
func (m *model) offerDriveTerminal(err error) tea.Cmd {
	auth := driveRefusal(err)
	if auth == nil {
		return nil
	}
	argv := auth.terminalArgv()
	if len(argv) < 2 {
		return nil
	}
	c := newConfirmModal(fmt.Sprintf("udisksctl %s needs authorisation: run it in the terminal to authorise?", argv[1]), func(m *model) tea.Cmd {
		recheck := func() error { return auth.recheck(jobsOf(m.jobs)) }
		return func() tea.Msg {
			return runWith("udisksctl", argv, "/", noPane, "", runOptions{relist: true, recheck: recheck})
		}
	})
	if n := len(m.modals); n > 0 {
		if _, ok := m.modals[n-1].(drivesModal); ok {
			c.arm(m)
			m.openModal(c)
			return nil
		}
	}
	m.openBelow(c)
	return nil
}

// pickerBox is the style of the picker's box: the popup's, the size of the pane's box,
// with a padding of one cell either side only, as a list that fills the pane needs no more.
func (m *model) pickerBox() lipgloss.Style {
	return m.styles.popup.Padding(0, 1)
}

func (d drivesModal) paneView(m *model, width, height int) string {
	body, _, _ := d.body(m, width, height)
	return m.pickerBox().Width(max(width, 0)).Height(max(height, 0)).Render(body)
}

func (drivesModal) statusView(*model) string { return "" }

// footer is the lines under the list in a box of room×inner cells: the note and the hints
// for the entry e (nil for none), wrapped to room cells. When they would leave the list
// fewer than minListRows, the hints are left out, and then the note is cut to a line.
func (d drivesModal) footer(m *model, e *pickEntry, room, inner int) []string {
	lines := d.footerLines(m, e, room, true)
	if inner-1-len(lines) >= minListRows {
		return lines
	}
	lines = d.footerLines(m, e, room, false)
	if inner-1-len(lines) >= minListRows || len(lines) <= 1 {
		return lines
	}
	return lines[:1]
}

// minListRows is the fewest lines of the list the footer leaves, as far as the box allows.
const minListRows = 3

// footerLines is footer with the hints or without.
func (d drivesModal) footerLines(m *model, e *pickEntry, room int, withHints bool) []string {
	var lines []string
	if d.note != "" {
		for _, l := range wrapHints(room, safeText(d.note)) {
			lines = append(lines, m.styles.note.Render(l))
		}
	}
	if !withHints {
		return lines
	}
	var hints []string
	if e != nil {
		switch {
		case e.kind == pickHost:
			hints = append(hints, "[Enter] Connect")
		case e.kind == pickMount:
			hints = append(hints, "[Enter] Go", "[u] Unmount")
		case e.vol.mounted():
			hints = append(hints, "[Enter] Go", "[u] Unmount", "[p] Power off")
		default:
			hints = append(hints, "[Enter] Mount", "[p] Power off")
		}
	}
	hints = append(hints, "[r] Reread", "[Esc] Close")
	if m.driveList.read && len(m.driveList.volumes) > 0 {
		g := m.driveGlyphs()
		hints = append(hints, g.removable+" removable", g.system+" system")
	}
	if m.driveDone != m.driveSeq {
		hints = append([]string{"Reading…"}, hints...)
	}
	for _, l := range wrapHints(room, hints...) {
		lines = append(lines, m.styles.secondary.Render(l))
	}
	return lines
}

// inner is the content size of the popup in a box of width×height cells.
func (m *model) pickerInner(width, height int) (int, int) {
	st := m.pickerBox()
	return max(width-st.GetHorizontalFrameSize(), 0), max(height-st.GetVerticalFrameSize(), 0)
}

// listRows is how many lines of the list the popup shows: its content less a blank line
// and the footer.
func (d drivesModal) listRows(m *model, width, height int) int {
	room, inner := m.pickerInner(width, height)
	entries := pickerEntries(m)
	var e *pickEntry
	if i := d.index(entries); i >= 0 && i < len(entries) {
		e = &entries[i]
	}
	return max(inner-1-len(d.footer(m, e, room, inner)), 1)
}

// body is the text of the popup in a box of width×height cells, for each of its lines the
// entry on it (-1 for none), and the first line of the list it shows.
func (d drivesModal) body(m *model, width, height int) (string, []int, int) {
	room, inner := m.pickerInner(width, height)
	entries := pickerEntries(m)
	cursor := d.index(entries)
	var cur *pickEntry
	if cursor >= 0 && cursor < len(entries) {
		cur = &entries[cursor]
	}

	// The list, every line of it, and the line the cursor is on.
	var list []string
	var at []int
	cursorLine := 0
	add := func(line string, entry int) {
		list = append(list, line)
		at = append(at, entry)
	}
	g := m.driveGlyphs()
	cols := columnsOf(entries)
	// A heading on the popup's background: without one of its own, its underline would
	// end the background after its first cell.
	heading := m.styles.heading.Background(m.styles.popup.GetBackground())
	n := 0
	for _, s := range pickerSections(m) {
		if s.heading != "" {
			add(heading.Render(ansi.Truncate(s.heading, room, "…")), -1)
		}
		if s.disk != nil {
			add(m.styles.secondary.Render(ansi.Truncate(diskLine(m, *s.disk, g), room, "…")), -1)
		}
		if s.text != "" {
			for _, l := range wrapHints(max(room-2, 1), safeText(s.text)) {
				add(m.styles.secondary.Render("  "+l), -1)
			}
		}
		for _, e := range s.entries {
			if n == cursor {
				cursorLine = len(list)
			}
			add(entryLine(m, e, g, cols, room, n == cursor), n)
			n++
		}
	}

	rows := d.listRows(m, width, height)
	top := keepInView(d.top, cursorLine, rows, len(list))
	end := min(top+rows, len(list))

	var lines []string
	var rowsOf []int
	lines = append(lines, list[top:end]...)
	rowsOf = append(rowsOf, at[top:end]...)
	lines = append(lines, "")
	rowsOf = append(rowsOf, -1)
	for _, l := range d.footer(m, cur, room, inner) {
		lines = append(lines, l)
		rowsOf = append(rowsOf, -1)
	}
	return strings.Join(lines, "\n"), rowsOf, top
}

// diskLine is a disk's line: its name, model, size, transport and kind, and what the picker
// is doing to it.
func diskLine(m *model, d diskInfo, g driveGlyphs) string {
	// What lsblk names is in a window a text of its own, each part by itself (bidi.go).
	bd := m.styles.bidi
	parts := []string{bd.text(safeText(d.name))}
	if model := strings.TrimSpace(d.id.model); model != "" {
		parts = append(parts, bd.text(safeText(model)))
	}
	if d.id.size > 0 {
		parts = append(parts, formatBytes(d.id.size))
	}
	if d.tran != "" {
		parts = append(parts, bd.text(safeText(d.tran)))
	}
	switch {
	case d.system:
		parts = append(parts, g.system+" system")
	case d.removable || d.tran == "usb":
		parts = append(parts, g.removable+" removable")
	}
	if doing := m.driveDoing[d.path]; doing != "" {
		parts = append(parts, doing)
	}
	return strings.Join(parts, "  ")
}

// fitCell is s cut or padded to exactly w cells; right aligns it to the right.
func fitCell(s string, w int, right bool) string {
	s = ansi.Truncate(s, max(w, 0), "…")
	pad := strings.Repeat(" ", max(w-ansi.StringWidth(s), 0))
	if right {
		return pad + s
	}
	return s + pad
}

// entryLine is the line of an entry in room cells, the cursor's highlighted.
func entryLine(m *model, e pickEntry, g driveGlyphs, cols volumeColumns, room int, onCursor bool) string {
	lead := "  "
	if onCursor {
		lead = "> "
	}
	var plain, styled string // The line without and with its dimmed parts
	bd := m.styles.bidi
	switch e.kind {
	case pickHost:
		name := safeText(e.host.Name)
		detail := hostDetail(e.host)
		nameW := min(ansi.StringWidth(name), max(room-2, 0))
		if detail != "" {
			nameW = min(nameW, max((room-2)*3/5, 1))
		}
		name = truncateMiddle(name, nameW)
		restW := max(room-2-ansi.StringWidth(name)-2, 0)
		// In a window the host is a text of its own, and what it stands for is read as
		// ssh writes it: user, host and port (bidi.go).
		name, detail = bd.target(name), bd.target(ansi.Truncate(detail, restW, "…"))
		plain = name
		styled = name
		if detail != "" {
			plain += "  " + detail
			styled += "  " + m.styles.secondary.Render(detail)
		}
	case pickMount:
		where, doing := safeText(e.path), ""
		if d := m.driveDoing[e.path]; d != "" {
			where, doing = truncateStart(where, max(room-2-ansi.StringWidth(d)-2, 0)), "  "+d
		}
		plain = truncateStart(where+doing, max(room-2, 0))
		// The mount point is a path, marked a folder at a time; what is done to it is Twin's.
		if rest, whole := strings.CutSuffix(plain, doing); whole {
			plain = bd.path(rest) + doing
		}
		styled = plain
	default:
		plain, styled = volumeCells(m, e.vol, g, max(room-2, 0), cols.name, cols.fs)
	}
	if onCursor {
		return m.styles.cursor.Render(fitCell(lead+plain, room, false))
	}
	return lead + styled
}

// volumeCells is a filesystem's line in w cells: its mark, label (or name), size, type and
// mount point, the columns dropped from the type on as the room shrinks. nameMax and fsW
// are the widest name and type of the listing, so that the columns line up.
func volumeCells(m *model, v driveInfo, g driveGlyphs, w, nameMax, fsW int) (plain, styled string) {
	mark := " "
	switch {
	case v.system:
		mark = g.system
	case v.removable || v.tran == "usb":
		mark = g.removable
	}
	name := volumeName(v)
	size := ""
	if v.id.size > 0 {
		size = formatBytes(v.id.size)
	}
	fs := safeText(v.id.fsType)
	where, dim := "not mounted", true
	more := "" // What Twin writes after a mount point
	if v.mounted() {
		where, dim = safeText(v.mounts[0]), false
		if len(v.mounts) > 1 {
			more = fmt.Sprintf(" +%d", len(v.mounts)-1)
			where += more
		}
	}
	if doing := m.driveDoing[v.path]; doing != "" {
		where, dim, more = doing, true, ""
	}
	// In a window the label, the type and the mount point are each a text of its own, cut to
	// its column first (bidi.go): the mark, the size and the blanks between are Twin's.
	bd := m.styles.bidi
	// The name as wide as the widest, up to two fifths of the line (a LUKS mapping's name is
	// long), the mount point at least as wide as "not mounted": the type goes first, then the
	// size, then the name gives way.
	const sizeW, mountMin = 6, 11
	rest := w - 2 // The mark and a space
	nameW := min(max(nameMax, 1), max(rest*2/5, 8), max(rest, 0))
	cols := []string{fitCell(size, sizeW, true), padRight(bd.text(ansi.Truncate(fs, max(fsW, 0), "…")), fsW)}
	colsW := func() int {
		n := 0
		for _, c := range cols {
			n += ansi.StringWidth(c) + 2
		}
		return n
	}
	for len(cols) > 0 && rest-nameW-2-colsW() < mountMin {
		cols = cols[:len(cols)-1]
	}
	if rest-nameW-2 < mountMin {
		nameW = max(rest-2-mountMin, min(6, rest))
	}
	mountW := rest - nameW - 2 - colsW()
	if mountW < mountMin-3 { // Too little to tell anything: the name has the line
		nameW, mountW = max(rest, 0), 0
	}
	head := mark + " " + padRight(bd.name(ansi.Truncate(truncateMiddle(name, nameW), max(nameW, 0), "…")), nameW)
	for _, c := range cols {
		head += "  " + c
	}
	if mountW == 0 { // No room for the mount point
		head = ansi.Truncate(head, max(w, 0), "")
		return head, head
	}
	where = truncateStart(where, mountW)
	if rest, whole := strings.CutSuffix(where, more); whole { // Twin's own words have nothing to mark
		where = bd.path(rest) + more
	}
	plain = head + "  " + where
	if dim {
		return plain, head + "  " + m.styles.secondary.Render(where)
	}
	return plain, plain
}

// volumeColumns are the widths of the name and the type columns: the widest of the listing.
type volumeColumns struct{ name, fs int }

func columnsOf(entries []pickEntry) volumeColumns {
	var c volumeColumns
	for _, e := range entries {
		if e.kind == pickVolume {
			c.name = max(c.name, ansi.StringWidth(volumeName(e.vol)))
			c.fs = max(c.fs, min(ansi.StringWidth(safeText(e.vol.id.fsType)), 8))
		}
	}
	return c
}

// volumeName is what a filesystem is called in the picker: its label, else its name.
func volumeName(v driveInfo) string {
	if v.label != "" {
		return safeText(v.label)
	}
	return safeText(v.name)
}

// hostDetail is what a host's line shows after its name: user@hostname:port, each part
// only if the config sets it.
func hostDetail(h sshHost) string {
	if h.HostName == "" && h.User == "" && h.Port == "" {
		return ""
	}
	s := h.HostName
	if s == "" {
		s = h.Name
	}
	if h.User != "" {
		s = h.User + "@" + s
	}
	if h.Port != "" {
		s += ":" + h.Port
	}
	return safeText(s)
}

// entryAt is the entry at cell (x, y) of the box, -1 for none.
func (d drivesModal) entryAt(m *model, x, y int) int {
	width, height := m.activePane().boxSize()
	_, rows, _ := d.body(m, width, height)
	st := m.pickerBox()
	line := y - st.GetBorderTopSize() - st.GetPaddingTop()
	if x < st.GetBorderLeftSize() || x >= width-st.GetBorderRightSize() || line < 0 || line >= len(rows) {
		return -1
	}
	return rows[line]
}

// entryKey names entry i.
func (d drivesModal) entryKey(m *model, i int) string {
	if entries := pickerEntries(m); i >= 0 && i < len(entries) {
		return entries[i].key()
	}
	return ""
}

// pick puts the cursor on entry i; a double click is Enter, which goes to a drive or mounts
// it, never more.
func (d drivesModal) pick(m *model, i int, double bool) (modal, tea.Cmd) {
	d = d.moveTo(m, pickerEntries(m), i)
	if double {
		return d.update(m, enterKey)
	}
	return d, nil
}

// scroll moves the cursor by step entries.
func (d drivesModal) scroll(m *model, step int) modal {
	entries := pickerEntries(m)
	return d.moveTo(m, entries, d.index(entries)+step)
}

var (
	_ clicker  = drivesModal{}
	_ scroller = drivesModal{}
)
