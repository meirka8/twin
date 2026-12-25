package twin

import (
	"fmt"
	"maps"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// syncModal is the plan of Synchronize Directories (see sync.go), over both panes: every
// entry of the two trees that is not a folder on both sides, by path, with each side's
// size and time and what the run does with it. The user changes an item's direction,
// skips it, or sends an entry that is only on one side to the trash; shows or hides the
// entries that are the same, different or on one side only; and runs the plan, after a
// y/n that says what it does. Only the entries shown run: a hidden one is left alone.
//
// It arrives from a result, so it is opened with openBelow and its keyGuard holds keys
// back until a quiet spell after it comes on top by itself; Enter then y must both pass
// it.
type syncModal struct {
	keyGuard
	scan syncScan // Shared between copies of the model: never changed
	// actions are the user's choices, by index in scan.entries; a new map on every change,
	// since an older model may share the old one.
	actions map[int]syncAction
	hidden  [syncGroups]bool
	cursor  int // In the rows shown
	top     int // First row shown
	confirm bool
	note    string // Why the last key did nothing
}

// The groups the filter shows or hides.
const (
	groupSame = iota
	groupDifferent
	groupOneSide
	syncGroups
)

// groupOf is the filter group of an entry.
func groupOf(e syncEntry) int {
	switch e.state {
	case syncSame:
		return groupSame
	case syncLeftOnly, syncRightOnly:
		return groupOneSide
	}
	return groupDifferent
}

// newSyncModal is the plan of scan, with the entries that are the same hidden.
func newSyncModal(scan syncScan) syncModal {
	sm := syncModal{scan: scan}
	sm.hidden[groupSame] = true
	return sm
}

func (sm syncModal) wide() {}

// uncovered arms the keyGuard: the plan has come on top by itself (see uncoverer).
func (sm syncModal) uncovered(m *model) modal {
	sm.arm(m)
	return sm
}

// action is what the run does with entry i.
func (sm syncModal) action(i int) syncAction {
	if a, ok := sm.actions[i]; ok {
		return a
	}
	return sm.scan.entries[i].action
}

// shown reports whether entry i is shown, and so runs.
func (sm syncModal) shown(i int) bool { return !sm.hidden[groupOf(sm.scan.entries[i])] }

// rows are the indexes of the entries shown, in order.
func (sm syncModal) rows() []int {
	var rows []int
	for i := range sm.scan.entries {
		if sm.shown(i) {
			rows = append(rows, i)
		}
	}
	return rows
}

// ops is the plan as the run takes it.
func (sm syncModal) ops() []syncOp { return syncOps(sm.scan.entries, sm.action, sm.shown) }

// syncLayout shares out the lines inside the panel, from the bottom: the keys (or the
// question) always, then the totals, the entry's detail, the title, the column header and
// the filter line as there is room, and the rows the rest.
type syncLayout struct {
	keys, totals, detail, title, header, filter bool
	rows                                        int
}

func newSyncLayout(lines int) syncLayout {
	var l syncLayout
	for _, part := range []*bool{&l.keys, &l.totals, &l.detail, &l.title, &l.header, &l.filter} {
		if lines > 0 {
			*part, lines = true, lines-1
		}
	}
	l.rows = lines
	return l
}

// syncListRows is how many rows the plan shows on m's screen.
func (m *model) syncListRows() int {
	_, h := m.leftPane.boxSize()
	return max(newSyncLayout(h-m.styles.panel.GetVerticalFrameSize()).rows, 1)
}

func (sm syncModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if ok && key.String() == "esc" { // Leaving is always safe: never held back
		if sm.confirm {
			sm.confirm = false
			return sm, nil
		}
		return nil, nil
	}
	if sm.blocks(m, msg) || !ok {
		return sm, nil
	}
	sm.note = ""
	if sm.confirm {
		sm.confirm = false
		if strings.ToLower(key.String()) != "y" {
			return sm, nil
		}
		run := syncRun{left: sm.scan.left, right: sm.scan.right, leftID: sm.scan.leftID, rightID: sm.scan.rightID,
			ops: sm.ops(), opts: m.cfg.Copy.options().noFollow()}
		return nil, m.startJob(syncJob(run))
	}
	rows := sm.rows()
	page := m.syncListRows()
	switch key.String() {
	case "up", "k":
		sm.cursor--
	case "down", "j":
		sm.cursor++
	case "pgup":
		sm.cursor -= page
	case "pgdown":
		sm.cursor += page
	case "home":
		sm.cursor = 0
	case "end":
		sm.cursor = len(rows) - 1
	case "right", ">":
		sm = sm.choose(rows, syncToRight)
	case "left", "<":
		sm = sm.choose(rows, syncToLeft)
	case "s":
		sm = sm.choose(rows, syncSkip)
	case "d":
		sm = sm.choose(rows, syncTrash)
	case "space":
		sm = sm.choose(rows, -1)
	case "1", "2", "3":
		g := int(key.String()[0] - '1')
		at := -1
		if len(rows) > 0 {
			at = rows[clampIndex(sm.cursor, len(rows))]
		}
		sm.hidden[g] = !sm.hidden[g]
		sm.cursor = sm.rowOf(at)
	case "c":
		if sm.scan.content {
			sm.note = "The contents were compared already"
			break
		}
		if m.scanning() { // The plan stays: closing it would lose it for nothing
			sm.note = "Already scanning folders to synchronize"
			break
		}
		// Scanned again, with the same tops: the choices made here are not kept.
		return nil, m.startScan(sm.scan.left, sm.scan.right, sm.scan.leftID, sm.scan.rightID, true)
	case "enter":
		if len(sm.ops()) == 0 {
			sm.note = "Nothing to do: every entry shown is the same or skipped"
			break
		}
		sm.confirm = true
		sm.answered() // y must come a moment after Enter, never with it held down
	default:
		return sm, nil
	}
	sm.cursor = clampIndex(sm.cursor, len(rows))
	sm.top = keepInView(sm.top, sm.cursor, page, len(rows))
	return sm, nil
}

// rowOf is the row of entry i among those shown now, or the nearest one before it.
func (sm syncModal) rowOf(i int) int {
	row := 0
	for r, j := range sm.rows() {
		if j > i {
			break
		}
		row = r
	}
	return row
}

// choose sets the action of the entry under the cursor to a, or back to its default for
// a < 0, if it can take it; otherwise it says why.
func (sm syncModal) choose(rows []int, a syncAction) syncModal {
	if len(rows) == 0 {
		return sm
	}
	i := rows[clampIndex(sm.cursor, len(rows))]
	e := sm.scan.entries[i]
	if a < 0 {
		a = e.action
	}
	if err := allowSync(e, a); err != nil {
		sm.note = err.Error()
		if e.why != "" {
			sm.note += ": " + e.why
		}
		return sm
	}
	sm.actions = maps.Clone(sm.actions)
	if sm.actions == nil {
		sm.actions = make(map[int]syncAction)
	}
	if a == e.action {
		delete(sm.actions, i)
	} else {
		sm.actions[i] = a
	}
	return sm
}

// syncGlyphs are the marks of the plan: an action, and that a copy goes over a file that
// is not older.
type syncGlyphs struct {
	toRight, toLeft, same, differs, skip, trash, blocked, newer, both string
}

var (
	unicodeSyncGlyphs = syncGlyphs{toRight: "→", toLeft: "←", same: "=", differs: "≠", skip: "·", trash: "✗", blocked: "!", newer: "!", both: "⇄"}
	asciiSyncGlyphs   = syncGlyphs{toRight: ">", toLeft: "<", same: "=", differs: "#", skip: ".", trash: "x", blocked: "!", newer: "!", both: "<->"}
)

func (m *model) syncGlyphs() syncGlyphs {
	if m.env.asciiOnly {
		return asciiSyncGlyphs
	}
	return unicodeSyncGlyphs
}

// mark is the two cells between the sides of entry e with action a.
func (g syncGlyphs) mark(e syncEntry, a syncAction) string {
	var s string
	switch a {
	case syncNothing:
		s = g.same
	case syncToRight:
		s = g.toRight
	case syncToLeft:
		s = g.toLeft
	case syncTrash:
		s = g.trash
	default:
		switch e.state {
		case syncBlocked:
			s = g.blocked
		case syncDiffers, syncLeftNewer, syncRightNewer:
			s = g.differs
		default:
			s = g.skip
		}
	}
	if overwritesNewer(e, a) {
		return s + g.newer
	}
	return s + " "
}

// syncTimeLayout is how a side's time is written.
const syncTimeLayout = "2006-01-02 15:04"

// syncColumns are the widths of a row's parts for a panel width inside its frame.
type syncColumns struct {
	path        int
	size, times bool
}

// syncSizeWidth and syncTimeWidth are the cells of a size and a time, with the space before.
const (
	syncSizeWidth = 5
	syncTimeWidth = len(syncTimeLayout) + 1
	syncMarkWidth = 4 // " →! "
	syncMinPath   = 16
)

func syncColumnsFor(width int) syncColumns {
	c := syncColumns{size: true, times: true}
	side := func() int {
		n := 0
		if c.size {
			n += syncSizeWidth
		}
		if c.times {
			n += syncTimeWidth
		}
		return n
	}
	if width-2*side()-syncMarkWidth < syncMinPath+4 {
		c.times = false
	}
	if width-2*side()-syncMarkWidth < syncMinPath {
		c.size = false
	}
	c.path = max(width-2*side()-syncMarkWidth, 1)
	return c
}

// sideCells writes one side of a row: its size and time, as the columns have room for.
func (c syncColumns) sideCells(s syncSide) string {
	var b strings.Builder
	if c.size {
		size := ""
		switch s.kind {
		case sideFile, sideFolder:
			size, _ = formatSize(s.size)
		case sideLink:
			size = "link"
		case sideSpecial:
			size = "-"
		}
		b.WriteString(padLeft(size, syncSizeWidth))
	}
	if c.times {
		t := ""
		if s.present() {
			t = s.mtime.Format(syncTimeLayout)
		}
		b.WriteString(padLeft(t, syncTimeWidth))
	}
	return b.String()
}

// row writes entry i.
func (sm syncModal) row(m *model, c syncColumns, i int) string {
	e := sm.scan.entries[i]
	name := e.rel
	if e.left.kind == sideFolder || e.right.kind == sideFolder {
		name += "/"
	}
	// In a window the path is marked a folder at a time (bidi.go): the "…" of its cut is
	// in the folder it fell in, and the columns after it are Twin's.
	path := padRight(m.styles.bidi.path(truncateMiddle(safeText(name), c.path)), c.path)
	return path + c.sideCells(e.left) + "  " + m.syncGlyphs().mark(e, sm.action(i)) + c.sideCells(e.right)
}

// header writes the line above the rows.
func (c syncColumns) header() string {
	side := func(label string) string {
		w := 0
		if c.size {
			w += syncSizeWidth
		}
		if c.times {
			w += syncTimeWidth
		}
		return padLeft(label, w)
	}
	if !c.size && !c.times {
		return padRight("Path", c.path)
	}
	return padRight("Path", c.path) + side("Left") + strings.Repeat(" ", syncMarkWidth) + side("Right")
}

// detail says what the entry under the cursor is and what the run does with it.
func (sm syncModal) detail(i int) string {
	e := sm.scan.entries[i]
	var what string
	switch e.state {
	case syncSame:
		what = "the same"
	case syncLeftNewer:
		what = "newer on the left"
	case syncRightNewer:
		what = "newer on the right"
	case syncDiffers:
		what = "different, neither newer"
	case syncLeftOnly:
		what = "only on the left"
	case syncRightOnly:
		what = "only on the right"
	case syncBlocked:
		what = "not synced"
	}
	if e.why != "" {
		what += ": " + e.why
	}
	if s := e.left; e.state == syncLeftOnly && s.kind == sideFolder || e.state == syncRightOnly && e.right.kind == sideFolder {
		if e.state == syncRightOnly {
			s = e.right
		}
		what += fmt.Sprintf(" (a folder of %d files, %s)", s.files, byteCount(s.size))
	}
	a := sm.action(i)
	switch {
	case a == syncTrash:
		what += " · to the trash"
	case overwritesNewer(e, a): // First, so that a narrow panel never cuts it off
		return "Overwrites what is not older · " + e.rel + ": " + what
	}
	return e.rel + ": " + what
}

// totalsLine says what the run would do with the entries shown, and how many are hidden.
func (sm syncModal) totalsLine(g syncGlyphs) string {
	t := totalsOf(sm.ops())
	parts := []string{
		fmt.Sprintf("%s %d (%s)", g.toRight, t.toRight, byteCount(t.toRightBytes)),
		fmt.Sprintf("%s %d (%s)", g.toLeft, t.toLeft, byteCount(t.toLeftBytes)),
	}
	if t.trash > 0 {
		parts = append(parts, fmt.Sprintf("trash %d", t.trash))
	}
	skipped, hidden := 0, 0
	for i := range sm.scan.entries {
		switch {
		case !sm.shown(i):
			hidden++
		case sm.action(i) == syncSkip:
			skipped++
		}
	}
	if t.overwriteNewer > 0 {
		parts = append(parts, fmt.Sprintf("%s %d over not older", g.newer, t.overwriteNewer))
	}
	parts = append(parts, fmt.Sprintf("skip %d", skipped))
	if hidden > 0 {
		parts = append(parts, fmt.Sprintf("hidden %d", hidden))
	}
	return strings.Join(parts, " · ")
}

// filterLine shows the groups, their counts and which are hidden.
func (sm syncModal) filterLine() string {
	var counts [syncGroups]int
	for _, e := range sm.scan.entries {
		counts[groupOf(e)]++
	}
	names := [syncGroups]string{"same", "different", "on one side"}
	parts := make([]string, syncGroups)
	for g := range syncGroups {
		parts[g] = fmt.Sprintf("[%d] %d %s", g+1, counts[g], names[g])
		if sm.hidden[g] {
			parts[g] += " (hidden)"
		}
	}
	line := strings.Join(parts, "  ")
	if sm.scan.content {
		line += " · contents compared"
	}
	return line
}

// confirmLine is the question Enter asks.
func (sm syncModal) confirmLine(g syncGlyphs) string {
	t := totalsOf(sm.ops())
	var what []string
	if t.toRight > 0 {
		what = append(what, fmt.Sprintf("copy %d %s (%s)", t.toRight, g.toRight, byteCount(t.toRightBytes)))
	}
	if t.toLeft > 0 {
		what = append(what, fmt.Sprintf("copy %d %s (%s)", t.toLeft, g.toLeft, byteCount(t.toLeftBytes)))
	}
	if t.trash > 0 {
		what = append(what, fmt.Sprintf("trash %d", t.trash))
	}
	q := "Run? [y] Yes  [n] Back · "
	if t.overwriteNewer > 0 { // First, so that a narrow panel never cuts it off
		q += fmt.Sprintf("%d over files that are not older · ", t.overwriteNewer)
	}
	return q + strings.Join(what, ", ") + "?"
}

func (sm syncModal) paneView(m *model, width, height int) string {
	st := &m.styles
	g := m.syncGlyphs()
	inner := max(width-st.panel.GetHorizontalFrameSize(), 0)
	layout := newSyncLayout(height - st.panel.GetVerticalFrameSize())
	rowsRoom := layout.rows
	c := syncColumnsFor(inner)
	cut := func(s string) string { return ansi.Truncate(s, inner, "…") }

	// Both tops, each cut at its start to half the room left: their ends tell them apart.
	room := max(inner-ansi.StringWidth(syncTitle)-ansi.StringWidth(g.both)-4, 2)
	tops := fmt.Sprintf("  %s %s %s", st.bidi.path(truncateStart(m.displayPath(sm.scan.left), room/2)), g.both,
		st.bidi.path(truncateStart(m.displayPath(sm.scan.right), room-room/2)))
	title := st.heading.Render(cut(syncTitle)) + st.secondary.Render(tops)
	var lines []string
	if layout.title {
		lines = append(lines, ansi.Truncate(title, inner, "…"))
	}
	if layout.filter {
		lines = append(lines, st.secondary.Render(cut(sm.filterLine())))
	}
	if layout.header {
		lines = append(lines, st.secondary.Render(cut(c.header())))
	}
	above := len(lines)

	rows := sm.rows()
	cursor := clampIndex(sm.cursor, len(rows))
	top := keepInView(sm.top, cursor, rowsRoom, len(rows))
	if len(rows) == 0 && rowsRoom > 0 {
		lines = append(lines, cut("Nothing shown: 1, 2 and 3 show the groups"))
	}
	for r := top; r < min(top+rowsRoom, len(rows)); r++ {
		line := cut(sm.row(m, c, rows[r]))
		if r == cursor {
			line = st.cursor.Render(padRight(line, inner))
		}
		lines = append(lines, line)
	}
	for len(lines) < above+rowsRoom {
		lines = append(lines, "")
	}
	detail := ""
	if len(rows) > 0 {
		detail = sm.detail(rows[cursor])
	}
	if sm.note != "" {
		detail = sm.note
	}
	if layout.detail {
		lines = append(lines, st.note.Render(cut(safeText(detail))))
	}
	if layout.totals {
		lines = append(lines, cut(sm.totalsLine(g)))
	}
	switch {
	case !layout.keys:
	case sm.confirm:
		lines = append(lines, st.heading.Render(cut(sm.confirmLine(g))))
	default:
		lines = append(lines, st.secondary.Render(fitHint(inner,
			"[←/→] Direction  [s] Skip  [d] Trash  [Space] Default  [1-3] Show  [c] Contents  [Enter] Run  [Esc] Close",
			"[←/→] Way  [s] Skip  [d] Trash  [Space] Default  [1-3] Show  [c] Contents  [Enter] Run",
			"[←/→] Way [s]kip [d] Trash [1-3] Show [c]ontents [Enter] Run",
			"←→ s d Spc 1-3 c Enter Esc")))
	}
	return st.panel.Width(width).Height(height).Render(strings.Join(lines, "\n"))
}

// statusView is a short hint, since the panes whose entries the status bar would describe
// are hidden; an error or a notice shows instead while there is one.
func (sm syncModal) statusView(m *model) string {
	if m.toast != "" || m.notice != "" {
		return ""
	}
	g := m.syncGlyphs()
	hint := fmt.Sprintf("Synchronize: %s/%s choose the way, Enter runs, Esc closes", g.toLeft, g.toRight)
	if sm.confirm {
		hint = "Synchronize: y runs the plan, any other key goes back"
	}
	return m.styles.statusBar.Render(ansi.Truncate(hint, max(m.width-m.styles.statusBar.GetHorizontalFrameSize(), 0), "…"))
}

var (
	_ uncoverer = syncModal{}
	_ wideModal = syncModal{}
)

// scroll moves the cursor by step rows of the plan; never while it asks whether to run it.
func (sm syncModal) scroll(m *model, step int) modal {
	if sm.confirm {
		return sm
	}
	sm.cursor = clampIndex(sm.cursor+step, len(sm.rows()))
	sm.top = keepInView(sm.top, sm.cursor, m.syncListRows(), len(sm.rows()))
	return sm
}
