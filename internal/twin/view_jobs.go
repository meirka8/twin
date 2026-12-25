package twin

import (
	"fmt"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// The job strip: a line for each job that is not over, between the panes and the status
// bar, as `⟳ copy 3/10 → /mnt/usb  ━━━━━━━╸───  58%  42 MB/s  12s left`, and for a moment
// a line for each job that just ended (`✓ copy 10/10 → /mnt/usb  done`). More than
// maxStripJobs lines, or a terminal too short for them, make one summary line instead
// (`⟳ 6 jobs: 1 paused, 3 queued  ━━━╸──  41%`); with no job, the strip is gone.
//
// The strip and the jobs panel (modal_jobs.go) draw the model's snapshot of the jobs
// (jobList), which syncJobs takes after every message, so that the layout and the view
// agree on how many lines the strip has.

// maxStripJobs is the most jobs the strip gives a line each; more make a summary line.
const maxStripJobs = 3

// minPaneWithStrip is the content height the panes keep when the strip shows a line per
// job; below it the strip makes do with a summary line.
const minPaneWithStrip = 6

// jobFlashDuration is how long the strip shows a job that ended; one that failed stays
// twice as long. Tests set it to 0.
var jobFlashDuration = 4 * time.Second

// jobGlyphs are the marks of the strip and the panel: one for each state, and the parts
// of a progress bar.
type jobGlyphs struct {
	states                    [jobCancelled + 1]string
	held                      string
	barDone, barHalf, barLeft string
	// Text: to a destination, a dash before the key of the panel, and keys in hints.
	arrow, dash, enter, upDown string
}

var (
	unicodeJobGlyphs = jobGlyphs{
		states:  [...]string{jobQueued: "○", jobRunning: "⟳", jobPaused: "‖", jobDone: "✓", jobFailed: "✗", jobCancelled: "⊘"},
		held:    "‖",
		barDone: "━", barHalf: "╸", barLeft: "─",
		arrow: " → ", dash: " — ", enter: "⏎", upDown: "↑/↓",
	}
	asciiJobGlyphs = jobGlyphs{
		states:  [...]string{jobQueued: "o", jobRunning: ">", jobPaused: "=", jobDone: "+", jobFailed: "x", jobCancelled: "-"},
		held:    "=",
		barDone: "#", barHalf: "#", barLeft: "-",
		arrow: " -> ", dash: " - ", enter: "Enter", upDown: "Up/Down",
	}
)

// jobGlyphs returns the glyphs for the terminal: ASCII on one whose font has little
// else (see terminalEnv.asciiOnly).
func (m *model) jobGlyphs() jobGlyphs {
	if m.env.asciiOnly {
		return asciiJobGlyphs
	}
	return unicodeJobGlyphs
}

// glyph is the mark of the job in: its state's, or held's.
func (g jobGlyphs) glyph(in jobInfo) string {
	if in.held {
		return g.held
	}
	if int(in.state) < len(g.states) {
		return g.states[in.state]
	}
	return "?"
}

// jobStateStyle is the style of the glyph and the word of state.
func (s *styles) jobStateStyle(state jobState) lipgloss.Style {
	if int(state) < len(s.jobStates) {
		return s.jobStates[state]
	}
	return lipgloss.NewStyle()
}

// stateWord names the state of in: "running", "paused", "held", "queued", "done"...
func stateWord(in jobInfo) string {
	if in.held {
		return "held"
	}
	return in.state.String()
}

// syncJobs takes a new snapshot of the jobs, after every message (see Update): a job seen
// active before and over now flashes in the strip until the returned command ends it, and
// the panes are laid out again when the bars are not the ones they were sized for (the
// strip grew or shrank, since this message or an earlier one).
func (m *model) syncJobs() tea.Cmd {
	list := m.jobs.list()
	var ticks []tea.Cmd
	flashes := slices.DeleteFunc(slices.Clone(m.jobFlashes), func(id int) bool { // Cleared from the list
		return !slices.ContainsFunc(list, func(in jobInfo) bool { return in.id == id })
	})
	for _, in := range list {
		if in.state.active() || !slices.ContainsFunc(m.jobList, func(was jobInfo) bool { return was.id == in.id && was.state.active() }) {
			continue
		}
		flashes = append(flashes, in.id)
		d, id := jobFlashDuration, in.id
		if in.state == jobFailed {
			d *= 2
		}
		ticks = append(ticks, tea.Tick(d, func(time.Time) tea.Msg { return jobFlashOverMsg{id: id} }))
	}
	m.jobList, m.jobFlashes, m.jobsAt = list, flashes, m.now()
	if !slices.Equal(m.laidBars, m.barHeights()) {
		m.relayout()
	}
	return tea.Batch(ticks...)
}

// jobFlashOverMsg ends the strip's line of the job id that ended.
type jobFlashOverMsg struct {
	id int
}

func (msg jobFlashOverMsg) apply(m *model) tea.Cmd {
	m.jobFlashes = slices.DeleteFunc(slices.Clone(m.jobFlashes), func(id int) bool { return id == msg.id })
	return nil // syncJobs, after this message, lays the panes out again
}

// stripJobs are the jobs the strip shows, oldest first: those not over, and those that
// just ended.
func (m *model) stripJobs() []jobInfo {
	var shown []jobInfo
	for _, in := range m.jobList {
		if in.state.active() || slices.Contains(m.jobFlashes, in.id) {
			shown = append(shown, in)
		}
	}
	slices.SortStableFunc(shown, func(a, b jobInfo) int { return a.id - b.id })
	return shown
}

// jobStripView is the job strip in lines lines: a line per job, or the summary line when
// lines is fewer than the jobs.
func (m *model) jobStripView(lines int) string {
	jobs := m.stripJobs()
	if lines <= 0 || len(jobs) == 0 {
		return ""
	}
	width := max(m.width-m.styles.jobStrip.GetHorizontalFrameSize(), 0)
	var rows []stripRow
	if lines < len(jobs) {
		rows = []stripRow{m.summaryRow(jobs)}
	} else {
		for _, in := range jobs {
			rows = append(rows, m.jobRow(in))
		}
	}
	out := make([]string, len(rows))
	for i, line := range m.layoutStrip(rows, width) {
		out[i] = ansi.Truncate(m.styles.jobStrip.Render(line), m.width, "") // Its padding too
	}
	return strings.Join(out, "\n")
}

// stripRow is a line of the strip before it is laid out: the label (glyph, what and
// where), and either the progress (fraction done, rate, time left) or a note in its place
// ("queued", "2 errors — Alt+J").
type stripRow struct {
	glyph      string
	glyphStyle lipgloss.Style
	what       string // "copy 3/10 → " or "delete 2/4 in "
	where      string // The directory, cut at its start when narrow
	between    string // What stands between the two directories of where, when it has two
	// The progress; percent is -1 for a row with a note.
	percent   int
	fraction  float64
	rate, eta string
	paused    bool // Shows "paused" in the rate's place
	note      string
	noteStyle lipgloss.Style
}

// jobRow is the strip's line of the job in.
func (m *model) jobRow(in jobInfo) stripRow {
	g := m.jobGlyphs()
	row := stripRow{glyph: g.glyph(in), glyphStyle: m.styles.jobStateStyle(in.state), percent: -1}
	row.what = in.kind.String()
	if in.totalFiles > 0 {
		row.what += fmt.Sprintf(" %d/%d", max(in.files, 0), in.totalFiles)
	}
	switch {
	case in.dest == "":
	case in.kind == jobCopy || in.kind == jobMove || in.kind == jobPack:
		row.what += g.arrow
		row.where = m.displayPath(in.dest)
	case in.kind == jobTrash: // Each item goes to the trash of its own filesystem
	case in.from != "": // Between two folders: a sync and its scan
		row.what += " "
		row.between = " " + m.syncGlyphs().both + " "
		row.where = m.displayPath(in.from) + row.between + m.displayPath(in.dest)
	default:
		row.what += " in "
		row.where = m.displayPath(in.dest)
	}
	switch {
	case in.state == jobRunning:
		row.percent = in.percent()
		row.fraction = in.fraction()
		row.rate, row.eta = formatRate(in.throughput), formatETA(in)
		if row.percent < 0 {
			row.note, row.noteStyle = "running", m.styles.secondary
		}
	case in.state == jobPaused && !in.held:
		row.percent = in.percent()
		row.fraction = in.fraction()
		row.paused = true
		if row.percent < 0 {
			row.note, row.noteStyle = "paused", m.styles.jobStateStyle(jobPaused)
		}
	case in.state == jobFailed:
		row.note, row.noteStyle = plural(len(in.errors), "error"), m.styles.jobStateStyle(jobFailed)
		if k := m.keyOf("jobs"); k != "" {
			row.note += g.dash + keyLabel(k)
		}
	default: // Queued, held, done, cancelled
		row.note, row.noteStyle = stateWord(in), m.styles.jobStateStyle(in.state)
	}
	return row
}

// summaryRow is the strip's one line for jobs: how many, how many of them wait, and their
// progress together.
func (m *model) summaryRow(jobs []jobInfo) stripRow {
	g := m.jobGlyphs()
	var counts [jobCancelled + 1]int
	held, active := 0, 0
	var sum jobInfo
	for _, in := range jobs {
		switch {
		case in.held:
			held++
		case int(in.state) < len(counts):
			counts[in.state]++
		}
		if in.state.active() {
			active++
			sum.bytes += in.bytes
			sum.totalBytes += in.totalBytes
			sum.files += in.files
			sum.totalFiles += in.totalFiles
			sum.throughput += in.throughput
		}
	}
	state := jobRunning
	for _, s := range []jobState{jobRunning, jobPaused, jobQueued, jobFailed, jobDone, jobCancelled} {
		if counts[s] > 0 || (s == jobPaused && held > 0) {
			state = s
			break
		}
	}
	row := stripRow{glyph: g.states[state], glyphStyle: m.styles.jobStateStyle(state), percent: -1}
	row.what = plural(len(jobs), "job")
	var parts []string
	for _, c := range []struct {
		n    int
		word string
	}{{counts[jobRunning], "running"}, {counts[jobPaused], "paused"}, {held, "held"}, {counts[jobQueued], "queued"}, {counts[jobDone], "done"}, {counts[jobFailed], "failed"}, {counts[jobCancelled], "cancelled"}} {
		if c.n == 0 {
			continue
		}
		part := fmt.Sprintf("%d %s", c.n, c.word)
		if k := m.keyOf("jobs"); c.word == "failed" && k != "" {
			part += " (" + keyLabel(k) + ")"
		}
		parts = append(parts, part)
	}
	row.what += " · " + strings.Join(parts, ", ")
	if active > 0 {
		row.percent, row.fraction = sum.percent(), sum.fraction()
		if counts[jobRunning] > 0 {
			sum.state = jobRunning
			sum.eta, sum.etaKnown = eta(sum.totalBytes-sum.bytes, sum.throughput)
			row.rate, row.eta = formatRate(sum.throughput), formatETA(sum)
		} else {
			row.paused = state == jobPaused && counts[jobPaused] > 0
		}
	}
	return row
}

// fraction is how much of the job is done, from 0 to 1, as percent counts it.
func (in jobInfo) fraction() float64 {
	switch {
	case in.totalBytes > 0:
		return min(float64(max(in.bytes, 0))/float64(in.totalBytes), 1)
	case in.totalFiles > 0:
		return min(float64(max(in.files, 0))/float64(in.totalFiles), 1)
	}
	return 0
}

// The widths of the strip's fields, so that the lines line up: "100%", "999 MB/s",
// "59m59s left"; and the fewest cells a label keeps before the fields drop.
const (
	pctWidth      = 4
	rateWidth     = 8
	etaWidth      = 11
	minBarWidth   = 8
	maxBarWidth   = 24
	minStripLabel = 20
	minLabel      = 8
	fieldSep      = "  "
)

// stripFields are the progress fields a strip of some width shows: they drop, the rate
// first, then the time left, then the bar, as it narrows, and the percentage last.
type stripFields struct {
	pct, bar, rate, eta bool
}

// width is the cells the fields take with a bar of barWidth, the separator before them
// included.
func (f stripFields) width(barWidth int) int {
	w := 0
	for _, field := range []struct {
		on    bool
		width int
	}{{f.pct, pctWidth}, {f.bar, barWidth}, {f.rate, rateWidth}, {f.eta, etaWidth}} {
		if field.on {
			w += field.width + len(fieldSep)
		}
	}
	return w
}

// layoutStrip writes rows in width cells each: the labels in a column as wide as the
// widest (or what is left), then the progress fields in columns, so that the lines line
// up. A row with a note writes it where the progress would start, if the label keeps
// minLabel cells.
func (m *model) layoutStrip(rows []stripRow, width int) []string {
	fields := stripFields{pct: true, bar: true, rate: true, eta: true}
	for _, drop := range []func(*stripFields){
		func(f *stripFields) { f.rate = false },
		func(f *stripFields) { f.eta = false },
		func(f *stripFields) { f.bar = false },
	} {
		if width-fields.width(minBarWidth) >= minStripLabel {
			break
		}
		drop(&fields)
	}
	if width-fields.width(minBarWidth) < minLabel {
		fields.pct = false
	}
	labelWidth := 0
	for _, r := range rows {
		labelWidth = max(labelWidth, ansi.StringWidth(r.glyph+" "+r.what+r.where))
	}
	labelWidth = max(min(labelWidth, width-fields.width(minBarWidth)), 0)
	barWidth := 0
	if fields.bar {
		barWidth = min(max(width-labelWidth-fields.width(0), minBarWidth), maxBarWidth)
	}

	lines := make([]string, len(rows))
	for i, r := range rows {
		right := m.stripFieldsView(r, fields, barWidth)
		room := width - ansi.StringWidth(right) - len(fieldSep)
		if right == "" || room < minLabel {
			lines[i] = m.stripLabel(r, width)
			continue
		}
		lines[i] = ansi.Truncate(m.stripLabel(r, min(labelWidth, room))+fieldSep+right, width, "")
	}
	return lines
}

// stripLabel writes r's glyph and label in exactly width cells: the directory loses its
// start first, then the label its end.
func (m *model) stripLabel(r stripRow, width int) string {
	head := r.glyph + " " + r.what
	where := r.where
	if room := width - ansi.StringWidth(head); ansi.StringWidth(where) > room {
		where = truncateStart(where, max(room, min(ansi.StringWidth(where), 1)))
	}
	// In a window the directories, as they are cut, are paths marked a folder at a time
	// (bidi.go), each of the two by itself.
	if from, to, two := strings.Cut(where, r.between); two && r.between != "" {
		where = m.styles.bidi.path(from) + r.between + m.styles.bidi.path(to)
	} else {
		where = m.styles.bidi.path(where)
	}
	text := ansi.Truncate(head+where, width, "…")
	pad := strings.Repeat(" ", max(width-ansi.StringWidth(text), 0))
	glyphWidth := ansi.StringWidth(r.glyph)
	if ansi.StringWidth(text) <= glyphWidth {
		return r.glyphStyle.Render(text) + pad
	}
	return r.glyphStyle.Render(r.glyph) + ansi.Cut(text, glyphWidth, ansi.StringWidth(text)) + pad
}

// stripFieldsView writes the progress fields of r that f keeps, or its note in their
// place; "" for none.
func (m *model) stripFieldsView(r stripRow, f stripFields, barWidth int) string {
	if r.percent < 0 {
		return r.noteStyle.Render(r.note)
	}
	if !f.pct {
		return ""
	}
	paused := m.styles.jobStateStyle(jobPaused)
	var parts []string
	switch {
	case f.bar && r.paused && !f.rate: // No column for the word but the bar's
		parts = append(parts, paused.Render(fmt.Sprintf("%-*s", barWidth, "paused")))
	case f.bar:
		parts = append(parts, m.progressBar(r.fraction, barWidth))
	}
	parts = append(parts, fmt.Sprintf("%*s", pctWidth, fmt.Sprintf("%d%%", r.percent)))
	switch {
	case r.paused && f.rate:
		parts = append(parts, paused.Render(fmt.Sprintf("%-*s", rateWidth, "paused")))
	case r.paused && !f.bar:
		parts = append(parts, paused.Render("paused"))
	case f.rate:
		parts = append(parts, m.styles.secondary.Render(fmt.Sprintf("%*s", rateWidth, r.rate)))
	}
	if f.eta && r.eta != "" {
		parts = append(parts, m.styles.secondary.Render(r.eta))
	}
	return strings.Join(parts, fieldSep)
}

// progressBar draws fraction of width cells as done, in half cells.
func (m *model) progressBar(fraction float64, width int) string {
	if width <= 0 {
		return ""
	}
	g := m.jobGlyphs()
	halves := int(fraction*float64(2*width) + 0.5)
	halves = min(max(halves, 0), 2*width)
	done := halves / 2
	bar := m.styles.barDone.Render(strings.Repeat(g.barDone, done))
	left := width - done
	if halves%2 == 1 && left > 0 {
		bar += m.styles.barDone.Render(g.barHalf)
		left--
	}
	return bar + m.styles.barLeft.Render(strings.Repeat(g.barLeft, left))
}

// displayPath writes a directory for the strip and the panel: home as "~", safe to draw.
func (m *model) displayPath(dir string) string {
	if h := m.home; h != "" && h != "/" {
		if dir == h {
			return "~"
		}
		if rest, ok := strings.CutPrefix(dir, h+"/"); ok {
			return safeText("~/" + rest)
		}
	}
	return safeText(dir)
}

// formatRate writes a throughput: "42 MB/s", "512 B/s"; "" while nothing moves.
func formatRate(bytesPerSecond float64) string {
	if bytesPerSecond <= 0 {
		return ""
	}
	text, scale := formatSize(int64(bytesPerSecond))
	if scale == 0 {
		return text + " B/s"
	}
	return text[:len(text)-1] + " " + text[len(text)-1:] + "B/s"
}

// formatETA writes the time a running job has left: "12s left"; "" when unknown.
func formatETA(in jobInfo) string {
	if !in.etaKnown || in.state != jobRunning {
		return ""
	}
	return formatDuration(in.eta) + " left"
}

// formatDuration writes d in at most 6 cells: "12s", "5m02s", "3h05m", "4d".
func formatDuration(d time.Duration) string {
	d = max(d, 0).Round(time.Second)
	s := int(d / time.Second)
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm%02ds", s/60, s%60)
	case s < 100*3600:
		return fmt.Sprintf("%dh%02dm", s/3600, s%3600/60)
	}
	return fmt.Sprintf("%dd", s/86400)
}
