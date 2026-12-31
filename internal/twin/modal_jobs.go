package twin

import (
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// jobsModal is the jobs panel, in place of the active pane: every job that is not over,
// in the order they were added, then the finished ones the manager keeps, newest first.
// Each shows its state, progress, bytes and files, throughput, time left, time taken and
// errors; p pauses or resumes the job under the cursor (a queued one is held: it does not
// start until resumed), c or Delete cancels it (asking first while it runs), Enter shows
// its errors, x forgets the finished jobs. It draws the model's snapshot of the jobs, so
// it follows them live, at each progress tick (see syncJobs).
type jobsModal struct {
	id     int    // The job under the cursor; when it is gone or has ended, the one at pos
	pos    int    // Its place in the list
	active bool   // The job under the cursor was not over when the cursor got there
	top    int    // The first job shown
	note   string // What the last key could not do, in place of the hints
	errors int    // The job whose errors are shown in place of the list; 0 for the list
	errTop int    // The first error line shown
}

// jobLines is how many lines a job takes in the panel.
const jobLines = 3

// jobsChrome is how many lines of the panel are neither jobs nor errors: the title and
// the hint line.
const jobsChrome = 2

// panelJobs are the jobs the panel lists: those not over in the order they were added,
// then those over, newest first.
func (m *model) panelJobs() []jobInfo {
	var active, over []jobInfo
	for _, in := range m.jobList {
		if in.state.active() {
			active = append(active, in)
		} else {
			over = append(over, in)
		}
	}
	slices.Reverse(over)
	return append(active, over...)
}

// cursor is the index of the job under the cursor in jobs, -1 when there is none.
func (j jobsModal) cursor(jobs []jobInfo) int {
	if len(jobs) == 0 {
		return -1
	}
	// The job, unless it ended since: it moved to the finished ones, and the cursor stays.
	if i := slices.IndexFunc(jobs, func(in jobInfo) bool { return in.id == j.id }); i >= 0 && (!j.active || jobs[i].state.active()) {
		return i
	}
	return min(max(j.pos, 0), len(jobs)-1)
}

// jobsPanelSize is the width and the number of text lines inside the panel.
func (m *model) jobsPanelSize() (width, rows int) {
	w, h := m.activePane().boxSize()
	return max(w-m.styles.panel.GetHorizontalFrameSize(), 0), max(h-m.styles.panel.GetVerticalFrameSize()-jobsChrome, 0)
}

// jobsShown is how many jobs fit in the panel; at least one.
func (m *model) jobsShown() int {
	_, rows := m.jobsPanelSize()
	return max(rows/jobLines, 1)
}

func (j jobsModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return j, nil
	}
	if m.keyRuns(key, "jobs") { // The key that opened it closes it, errors shown or not
		return nil, nil
	}
	j.note = ""
	if j.errors != 0 {
		return j.updateErrors(m, key), nil
	}
	jobs := m.panelJobs()
	i := j.cursor(jobs)
	page := m.jobsShown()
	switch key.String() {
	case "esc", "q":
		return nil, nil
	case "up", "k":
		i--
	case "down", "j":
		i++
	case "pgup":
		i -= page
	case "pgdown":
		i += page
	case "home", "g":
		i = 0
	case "end", "G":
		i = len(jobs) - 1
	case "x":
		m.jobs.clearFinished()
	case "p", "space":
		if i >= 0 {
			j.note = m.togglePause(jobs[i])
		}
	case "c", "delete":
		if i >= 0 {
			j.note = m.cancelJob(jobs[i])
		}
	case "enter":
		switch {
		case i < 0:
		case len(jobs[i].errors) == 0:
			j.note = "No errors in this job"
		default:
			j.errors, j.errTop = jobs[i].id, 0
		}
	}
	return j.moveTo(m, jobs, i), nil
}

// moveTo puts the cursor on job i of jobs, and scrolls it into view.
func (j jobsModal) moveTo(m *model, jobs []jobInfo, i int) jobsModal {
	if len(jobs) == 0 {
		j.id, j.pos, j.top, j.active = 0, 0, 0, false
		return j
	}
	i = min(max(i, 0), len(jobs)-1)
	j.id, j.pos, j.active = jobs[i].id, i, jobs[i].state.active()
	shown := m.jobsShown()
	j.top = min(max(j.top, i-shown+1), i)
	return j
}

// togglePause pauses the job in, or resumes it, or holds or releases a queued one; it
// returns a note when there is nothing to do.
func (m *model) togglePause(in jobInfo) string {
	switch {
	case in.state == jobPaused:
		m.jobs.resume(in.id)
	case in.state.active():
		m.jobs.pause(in.id)
	default:
		return "This job is over"
	}
	return ""
}

// cancelJob cancels the job in: one that waits at once, since it has touched nothing, and
// one that runs or is paused after a y/n question. The manager decides which, not the
// snapshot, which may be older than a start. It returns a note when there is nothing to
// cancel.
func (m *model) cancelJob(in jobInfo) string {
	cancelled, active := m.jobs.cancelWaiting(in.id)
	switch {
	case !active:
		return "This job is over"
	case cancelled:
		return ""
	}
	id := in.id
	m.openModal(newConfirmModal(fmt.Sprintf("Cancel %s?", in.title), func(m *model) tea.Cmd {
		m.jobs.cancel(id)
		return nil
	}))
	return ""
}

// errorLines are the error lines of the job id, wrapped to width; nil when it is gone.
func (m *model) jobErrorLines(id, width int) []string {
	i := slices.IndexFunc(m.jobList, func(in jobInfo) bool { return in.id == id })
	if i < 0 {
		return nil
	}
	var lines []string
	for _, e := range m.jobList[i].errors {
		lines = append(lines, calculateWrappedLines(safeText(e), width)...)
	}
	return lines
}

// updateErrors handles a key while the errors of a job are shown: they scroll, and Esc,
// Enter or Backspace go back to the list.
func (j jobsModal) updateErrors(m *model, key tea.KeyPressMsg) jobsModal {
	width, rows := m.jobsPanelSize()
	last := max(len(m.jobErrorLines(j.errors, width))-max(rows, 1), 0)
	switch key.String() {
	case "esc", "q", "enter", "backspace":
		j.errors = 0
		return j
	case "up", "k":
		j.errTop--
	case "down", "j":
		j.errTop++
	case "pgup":
		j.errTop -= rows
	case "pgdown", "space":
		j.errTop += rows
	case "home", "g":
		j.errTop = 0
	case "end", "G":
		j.errTop = last
	}
	j.errTop = min(max(j.errTop, 0), last)
	return j
}

func (j jobsModal) paneView(m *model, width, height int) string {
	st := &m.styles
	inner := max(width-st.panel.GetHorizontalFrameSize(), 0)
	rows := max(height-st.panel.GetVerticalFrameSize()-jobsChrome, 0)
	var title, hint string
	var body []string
	if j.errors != 0 {
		title, hint, body = j.errorsView(m, inner, rows)
	} else {
		title, hint, body = j.listView(m, inner, rows)
	}
	if j.note != "" {
		hint = st.note.Render(ansi.Truncate(j.note, inner, "…"))
	}
	for len(body) < rows {
		body = append(body, "")
	}
	content := strings.Join(append(append([]string{title}, body[:rows]...), hint), "\n")
	return st.panel.Width(width).Height(height).Render(content)
}

// listView is the panel's title, hint line and the lines of the jobs that fit in rows.
func (j jobsModal) listView(m *model, width, rows int) (title, hint string, body []string) {
	st := &m.styles
	jobs := m.panelJobs()
	active := slices.IndexFunc(jobs, func(in jobInfo) bool { return !in.state.active() })
	if active < 0 {
		active = len(jobs)
	}
	title = st.heading.Render(ansi.Truncate("Jobs", width, "…"))
	if len(jobs) > 0 {
		counts := fmt.Sprintf(" · %d active · %d finished", active, len(jobs)-active)
		title += st.secondary.Render(ansi.Truncate(counts, max(width-ansi.StringWidth("Jobs"), 0), "…"))
	}
	hint = st.secondary.Render(fitHint(width, "[p] Pause/Resume  [c] Cancel  [Enter] Errors  [x] Clear finished  [Esc] Close", "[p]ause [c]ancel ["+m.jobGlyphs().enter+"]errors [x]clear"))
	if len(jobs) == 0 {
		return title, hint, []string{ansi.Truncate("No jobs. Copies, moves and deletes show here.", width, "…")}
	}
	cur := j.cursor(jobs)
	shown := max(rows/jobLines, 1)
	top := min(max(j.top, cur-shown+1, 0), cur) // The cursor stays in view as jobs come and go
	for i := top; i < len(jobs) && len(body)+jobLines <= max(rows, jobLines); i++ {
		body = append(body, m.jobEntry(jobs[i], width, i == cur)...)
	}
	return title, hint, body
}

// stateWidth is the width of the widest state word, "cancelled", so that the bars line
// up.
const stateWidth = 9

// jobEntryFixed is what the second line of a job in the panel takes besides its bar: the
// indent, the state, the percentage and the bytes ("580M/1.0G"), with their spaces.
const jobEntryFixed = 2 + stateWidth + 2 + 1 + pctWidth + 2 + 9

// jobEntry is the panel's jobLines lines for the job in, width cells wide: its title; its
// state, progress bar and bytes; its files, throughput, time left, time taken, errors and
// the entry it works on.
func (m *model) jobEntry(in jobInfo, width int, cursor bool) []string {
	st := &m.styles
	g := m.jobGlyphs()
	stateStyle := st.jobStateStyle(in.state)
	name := truncateMiddle(safeText(in.title), max(width-2, 0))
	var first string
	if cursor {
		line := g.glyph(in) + " " + name
		first = st.cursor.Render(line + strings.Repeat(" ", max(width-ansi.StringWidth(line), 0)))
	} else {
		first = stateStyle.Render(g.glyph(in)) + " " + name
	}

	const indent = "  "
	progress := []string{stateStyle.Render(fmt.Sprintf("%-*s", stateWidth, stateWord(in)))}
	switch p := in.percent(); {
	case in.held:
		progress = append(progress, "waits until resumed")
	case in.state == jobQueued:
		progress = append(progress, "waits for its turn")
	case p >= 0:
		barWidth := min(max(width-jobEntryFixed, 4), maxBarWidth)
		progress = append(progress, m.progressBar(in.fraction(), barWidth)+" "+fmt.Sprintf("%*s", pctWidth, fmt.Sprintf("%d%%", p)))
	}
	if in.totalBytes > 0 {
		progress = append(progress, formatBytes(max(in.bytes, 0))+"/"+formatBytes(in.totalBytes))
	}

	var details []string
	if n := len(in.errors); n > 0 {
		details = append(details, st.jobStateStyle(jobFailed).Render(plural(n, "error")+" (Enter)"))
	}
	if in.totalFiles > 0 {
		details = append(details, fmt.Sprintf("%d/%d files", max(in.files, 0), in.totalFiles))
	}
	if r := formatRate(in.throughput); r != "" && in.state == jobRunning {
		details = append(details, r)
	}
	if e := formatETA(in); e != "" {
		details = append(details, e)
	}
	if !in.startedAt.IsZero() {
		end := in.endedAt
		if end.IsZero() {
			end = m.jobsAt
		}
		details = append(details, formatDuration(end.Sub(in.startedAt))+" elapsed")
	}
	line := func(parts []string) string {
		return ansi.Truncate(indent+strings.Join(parts, "  "), width, "…")
	}
	last := line(details)
	if in.current != "" && in.state.active() {
		// The entry worked on is a path below the batch, the last thing on the line: in a
		// window what the line's cut left of it is marked a folder at a time (bidi.go).
		before := indent + strings.Join(append(slices.Clone(details), ""), "  ")
		last = st.bidi.inside(line(append(details, safeText(in.current))), before, "", false, st.bidi.path)
	}
	return []string{first, line(progress), st.secondary.Render(last)}
}

// errorsView is the panel's title, hint line and the error lines of the job shown that
// fit in rows.
func (j jobsModal) errorsView(m *model, width, rows int) (title, hint string, body []string) {
	st := &m.styles
	head := "Errors of a job no longer listed"
	if i := slices.IndexFunc(m.jobList, func(in jobInfo) bool { return in.id == j.errors }); i >= 0 {
		head = fmt.Sprintf("%s: %s", plural(len(m.jobList[i].errors), "error"), safeText(m.jobList[i].title))
	}
	lines := m.jobErrorLines(j.errors, width)
	title = st.logTitle.Render(ansi.Truncate(head, width, "…"))
	hint = st.secondary.Render(ansi.Truncate("["+m.jobGlyphs().upDown+"/PgUp/PgDn] Scroll  [Esc] Back", width, "…"))
	first := min(max(j.errTop, 0), max(len(lines)-rows, 0))
	return title, hint, lines[first:min(first+rows, len(lines))]
}

func (j jobsModal) statusView(*model) string { return "" }

// fitHint is the first of hints that fits in width cells, or the last cut to width.
func fitHint(width int, hints ...string) string {
	for _, h := range hints {
		if ansi.StringWidth(h) <= width {
			return h
		}
	}
	return ansi.Truncate(hints[len(hints)-1], width, "…")
}

// scroll moves the cursor a job up (step < 0) or down, or scrolls the errors shown by
// step lines.
func (j jobsModal) scroll(m *model, step int) modal {
	if j.errors != 0 {
		width, rows := m.jobsPanelSize()
		last := max(len(m.jobErrorLines(j.errors, width))-max(rows, 1), 0)
		j.errTop = min(max(j.errTop+step, 0), last)
		return j
	}
	jobs := m.panelJobs()
	if len(jobs) == 0 {
		return j
	}
	i := j.cursor(jobs)
	if step < 0 {
		i--
	} else {
		i++
	}
	return j.moveTo(m, jobs, i)
}
