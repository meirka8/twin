package twin

import (
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// listingMode is how a pane lays out its entries; Alt+T switches it, as in mc.
type listingMode int

const (
	listingFull  listingMode = iota // One entry a row, with its columns
	listingBrief                    // Names only, in columns side by side
)

// listingModes are the names of the modes in the config, in the order of listingMode.
var listingModes = []string{"full", "brief"}

// viewConfig is the [view] section of the config file.
type viewConfig struct {
	Mode string `toml:"mode"` // One of listingModes, for both panes at start; "" is full
	// Columns are the columns of Full mode after the name, left to right, from
	// columnNames; nil is all of them, and an empty list none.
	Columns []string `toml:"columns"`
	Icons   string   `toml:"icons"` // One of iconModes; "" is auto. See icons.go
	// Git shows the git status of local directories: false never runs git. nil is true.
	Git *bool `toml:"git"`
	// Watch rereads a local directory a pane shows when it changes: false leaves it to the
	// reread key. nil is true. See watch.go.
	Watch *bool `toml:"watch"`
	// Mouse has the terminal report the mouse to Twin: false leaves it to the terminal, to
	// select text. nil is true. See mouse.go.
	Mouse *bool `toml:"mouse"`
	// FolderBranches shows the branch of a folder that is the top of a git repository after
	// its name. nil is false. See folder_branches.go.
	FolderBranches *bool `toml:"folder_branches"`
}

// check validates the section. Every mistake is reported.
func (v viewConfig) check() error {
	var errs []error
	if v.Mode != "" && !slices.Contains(listingModes, v.Mode) {
		errs = append(errs, fmt.Errorf("view.mode: %q is not a mode; the modes are %s", v.Mode, strings.Join(listingModes, ", ")))
	}
	if v.Icons != "" && !slices.Contains(iconModes, v.Icons) {
		errs = append(errs, fmt.Errorf("view.icons: %q is not a choice; write one of %s", v.Icons, strings.Join(iconModes, ", ")))
	}
	seen := make(map[string]bool)
	for _, c := range v.Columns {
		switch {
		case !slices.Contains(columnNames, c):
			errs = append(errs, fmt.Errorf("view.columns: no column is called %q; the columns are %s (the name always comes first)", c, strings.Join(columnNames, ", ")))
		case seen[c]:
			errs = append(errs, fmt.Errorf("view.columns: %s is listed twice", c))
		}
		seen[c] = true
	}
	return errors.Join(errs...)
}

// listingMode is the mode the section gives the panes.
func (v viewConfig) listingMode() listingMode {
	if v.Mode == listingModes[listingBrief] {
		return listingBrief
	}
	return listingFull
}

// A column is one of the cells of a row in Full mode, after the name.
type column struct {
	name  string // In the config's [view] columns
	width int    // In cells; a longer text is cut
	// cell returns the column's text for f, in the row's context, and its style off the
	// cursor row.
	cell func(f file, row rowContext, st *styles) (string, lipgloss.Style)
}

// rowContext is what a column's cell knows besides its file: the time the ages count
// from, and the file's git mark.
type rowContext struct {
	now  time.Time
	git  gitMark
	home string // Written as "~", in the trash's origin column
	// dirSize is the size counted of a folder, if sized; see dirsize.go.
	dirSize dirSize
	sized   bool
	ascii   bool // Glyphs in ASCII: the marks of a folder's size
}

// columns are the columns Full mode can show after the name, in their default order. When
// a pane is too narrow for all of them and minNameWidth, they drop from the right: the
// permissions first, then the age, the size and the git status. The git column takes room
// only in a pane that has a git status (see pane_git.go).
var columns = []column{
	{name: "git", width: 1, cell: gitCell},
	{name: "size", width: sizeWidth, cell: sizeCell},
	{name: "age", width: ageWidth, cell: ageCell},
	{name: "perms", width: len("drwxr-xr-x"), cell: permsCell},
}

// columnNames are the names of the columns, in their default order.
var columnNames = func() []string {
	var names []string
	for _, c := range columns {
		names = append(names, c.name)
	}
	return names
}()

const (
	rowFrame            = 2  // A space before the name and one at the end of a row or a Brief column
	minNameWidth        = 16 // Full mode drops columns rather than give the name less
	minBriefColumnWidth = 16 // Brief mode shows as many columns of names as fit this
	maxBriefColumns     = 3
	sizeWidth           = 4 // "1023", "9.5K", "512M": see formatSize
	ageWidth            = 4 // "now", "59m", "11mo": see formatAge
)

// listing is what a pane's view takes from the model, besides the styles: the time the
// ages are counted from, the columns of Full mode, whether names have icons, and the home
// a header writes as "~".
type listing struct {
	now     time.Time
	columns []string // Names of columns, left to right
	icons   bool     // An icon in front of each name; see icons.go
	home    string
	ascii   bool // Glyphs in ASCII: the filter line's and the sort's arrows
	// tabs are the tabs of the pane's side, for its header; empty with one tab (see tabs.go).
	tabs tabStrip
}

// listing returns the model's current listing options for the panes' views. The time
// comes from m.now, which tests fix, so the ages are the same at every run.
func (m *model) listing() listing {
	now := time.Now
	if m.now != nil {
		now = m.now
	}
	names := m.cfg.View.Columns
	if names == nil {
		names = columnNames
	}
	return listing{now: now(), columns: names, icons: m.showIcons(), home: m.home, ascii: m.env.asciiOnly}
}

// view renders the pane with st: the entries that fit, in its border, with the header in
// the top border and the footer in the bottom one (see pane_header.go).
func (p pane) view(st *styles, l listing) string {
	var s strings.Builder
	if p.filterShown() {
		s.WriteString(p.filterLine(st, l.ascii) + "\n")
	}
	if p.mode == listingBrief {
		p.briefRows(&s, st, l)
	} else {
		p.fullRows(&s, st, l)
	}

	style := st.paneInactive
	if p.active {
		style = st.paneActive
	}
	width, _ := p.boxSize()
	b, line, inner := style.GetBorderStyle(), borderStyle(style), max(width-2, 0)
	top := borderLine(width, b.TopLeft, b.Top, b.TopRight, line, p.header(st, l, inner))
	bottom := borderLine(width, b.BottomLeft, b.Bottom, b.BottomRight, line, p.footer(st, inner))
	if p.height == 0 {
		return top + "\n" + bottom
	}
	body := style.BorderTop(false).BorderBottom(false).Width(width).Height(p.height).Render(strings.TrimSuffix(s.String(), "\n"))
	return top + "\n" + body + "\n" + bottom
}

// filterPromptWidth is the width of the filter line before the pattern: a space, the
// glyph and a space.
const filterPromptWidth = 3

// filterLine is the pane's first content line while it has a quick filter: "⌕" and the
// pattern, with the text cursor while it is typed (see filterModal); "/" for the glyph in
// ASCII.
func (p pane) filterLine(st *styles, ascii bool) string {
	glyph := "⌕"
	if ascii {
		glyph = "/"
	}
	in := p.filter
	in.SetStyles(st.filterInput)
	text := st.bidi.text(safeText(in.Value())) // In a window a text of its own, as it is while typed (bidi_input.go)
	if in.Focused() {
		text = st.bidi.input(in, fieldLine) // The text cursor; what is typed is one line, see oneLinePaste
	}
	line := " " + st.filterGlyph.Render(glyph) + " " + st.filterText.Render(text)
	return fitRow(padRight(line, p.width), p.width)
}

// fitColumns returns the columns named that fit a row width cells wide, and the width the
// name gets: columns drop from the right until the name has minNameWidth, or there are no
// more. A row is a space, the name, a space and a column for each, and a space. The git
// column is left out without git, a pane outside a repository.
func fitColumns(names []string, width int, git bool) (shown []column, nameWidth int) {
	for _, n := range names {
		if n == "git" && !git {
			continue
		}
		if i := slices.IndexFunc(columns, func(c column) bool { return c.name == n }); i >= 0 {
			shown = append(shown, columns[i])
		} else if n == originColumn.name {
			shown = append(shown, originColumn)
		}
	}
	for {
		nameWidth = width - rowFrame
		for _, c := range shown {
			nameWidth -= c.width + 1
		}
		if nameWidth >= minNameWidth || len(shown) == 0 {
			return shown, max(nameWidth, 0)
		}
		shown = shown[:len(shown)-1]
	}
}

// fitColumns is fitColumns for the listing's columns, with the room of the icons on top of
// the name's: the columns drop for the name, not for its icon. git is whether the pane has
// a git status, for the git column.
func (l listing) fitColumns(width int, git bool) (shown []column, nameWidth int) {
	if !l.icons {
		return fitColumns(l.columns, width, git)
	}
	shown, _ = fitColumns(l.columns, width-iconWidth, git)
	nameWidth = width - rowFrame
	for _, c := range shown {
		nameWidth -= c.width + 1
	}
	return shown, max(nameWidth, 0)
}

// fullRows writes the rows of Full mode: one entry a row, its name and then its columns.
func (p pane) fullRows(s *strings.Builder, st *styles, l listing) {
	if isTrash(p.source) && p.path == trashRoot {
		l.columns = trashColumns(l.columns)
	}
	cols, nameWidth := l.fitColumns(p.width, p.git != nil)
	for i := p.viewportY; i < len(p.files) && i < p.viewportY+p.listRows(); i++ {
		s.WriteString(fitRow(p.fullRow(i, cols, nameWidth, st, l), p.width) + "\n")
	}
}

// fitRow cuts a row to the pane's width. Rows are built to be exactly that wide, from a
// width of 2 on, so this is only a guard: a row wider than the pane would wrap in its
// border and push every row below it down.
func fitRow(row string, width int) string {
	return ansi.Truncate(row, width, "")
}

// fullRow is the row of entry i in Full mode, with the columns cols after a name of
// nameWidth cells (see fitColumns), the icon included.
func (p pane) fullRow(i int, cols []column, nameWidth int, st *styles, l listing) string {
	f := p.files[i]
	_, selected := p.selected[f.Path]
	cursor := i == p.cursor
	name := " " + nameCell(f, nameWidth, l.icons, st.bidi)
	branch := p.branchOf(f, 1+nameWidth-ansi.StringWidth(name), l.icons, st.bidi) // In the cells the name leaves
	pad := strings.Repeat(" ", max(1+nameWidth-ansi.StringWidth(name)-ansi.StringWidth(branch), 0))

	var cells []string // Each with the space before it
	var cellStyles []lipgloss.Style
	for _, c := range cols {
		text, style := "", lipgloss.Style{}
		if !f.IsParent {
			ds, sized := p.sizing.sizes[f.Path]
			text, style = c.cell(f, rowContext{now: l.now, git: p.gitMarks[f.Name], home: l.home, dirSize: ds, sized: sized, ascii: l.ascii}, st)
		}
		// A column's text is marked like a name: the folder an item was trashed from is a path.
		cells = append(cells, " "+padLeft(st.bidi.path(ansi.Truncate(text, c.width, "")), c.width))
		cellStyles = append(cellStyles, style)
	}

	var row string
	if cursor { // A bar across the pane, the columns in the bar's own text colour
		row = branchOnCursor(st.entry(f, selected, true, p.active), name, branch, pad, st.onCursor[activeIndex(p.active)][kindFile]) +
			st.onCursor[activeIndex(p.active)][kindFile].Render(strings.Join(cells, "")+" ")
	} else {
		row = st.entry(f, selected, false, p.active).Render(name) + styled(st.folderBranch, branch) + pad
		for j, cell := range cells {
			row += " " + cellStyles[j].Render(cell[1:])
		}
		row += " "
	}
	return row
}

// briefColumns is how many columns of names the pane shows: as many as fit
// minBriefColumnWidth, up to maxBriefColumns, in Brief mode, and one in Full mode.
func (p pane) briefColumns() int {
	if p.mode != listingBrief {
		return 1
	}
	return max(min((p.width+1)/(minBriefColumnWidth+1), maxBriefColumns), 1)
}

// briefCellWidth is the width of a column of Brief mode but the last, which takes the odd
// cells: each column is the name between two spaces, and a line between two columns.
func (p pane) briefCellWidth() int {
	cols := p.briefColumns()
	return (p.width - (cols - 1)) / cols
}

// briefRows writes the rows of Brief mode: names in columns, running down each column and
// then on to the next, split by a line.
func (p pane) briefRows(s *strings.Builder, st *styles, l listing) {
	for r := 0; r < p.listRows() && p.viewportY+r < len(p.files); r++ {
		s.WriteString(fitRow(p.briefRow(r, st, l), p.width) + "\n")
	}
}

// briefRow is row r of Brief mode, counted from the top of the pane.
func (p pane) briefRow(r int, st *styles, l listing) string {
	cols, rows := p.briefColumns(), p.listRows()
	cellWidth := p.briefCellWidth()
	var row strings.Builder
	for c := range cols {
		width := cellWidth
		if c > 0 {
			row.WriteString(st.separator.Render("│"))
		}
		if c == cols-1 {
			width = p.width - (cols-1)*(cellWidth+1) // The last column takes the odd cells
		}
		i := p.viewportY + c*rows + r
		if i >= len(p.files) {
			row.WriteString(strings.Repeat(" ", max(width, 0)))
			continue
		}
		f := p.files[i]
		_, selected := p.selected[f.Path]
		name := " " + nameCell(f, width-rowFrame, l.icons, st.bidi)
		branch := p.branchOf(f, width-1-ansi.StringWidth(name), l.icons, st.bidi) // In the cells the name leaves
		pad := strings.Repeat(" ", max(width-ansi.StringWidth(name)-ansi.StringWidth(branch), 0))
		if i == p.cursor { // The bar spans the column
			row.WriteString(branchOnCursor(st.entry(f, selected, true, p.active), name, branch, pad, st.onCursor[activeIndex(p.active)][kindFile]))
		} else {
			row.WriteString(st.entry(f, selected, false, p.active).Render(name) + styled(st.folderBranch, branch) + pad)
		}
	}
	return row.String()
}

// branchOnCursor is the name and its padding on the cursor row in the entry's style, with
// the branch label between them in bar, the bar's style of a column.
func branchOnCursor(entry lipgloss.Style, name, branch, pad string, bar lipgloss.Style) string {
	if branch == "" {
		return entry.Render(name + pad)
	}
	return entry.Render(name) + bar.Render(branch) + entry.Render(pad)
}

// styled is s rendered in style, or "" for "": a style may draw codes around nothing.
func styled(style lipgloss.Style, s string) string {
	if s == "" {
		return ""
	}
	return style.Render(s)
}

// activeIndex is the index of the cursor styles of an active pane, or an inactive one.
func activeIndex(active bool) int {
	if active {
		return 1
	}
	return 0
}

// nameCell is f's name as a row shows it in width cells or fewer: fitName, after f's icon
// when icons is set and there is room for the icon and a cell of the name. The icon is
// outside the name's marks (bidi.go).
func nameCell(f file, width int, icons bool, marks bidiMarks) string {
	if !icons || width < iconWidth+1 {
		return fitName(f, width, marks)
	}
	return iconOf(f) + " " + fitName(f, width-iconWidth, marks)
}

// fitName is f's name as a pane shows it (see safeText), cut in the middle to width cells:
// a symlink's ends in "@", as in ls -F, which is never cut off. In a window the name is
// marked as one text when it has right-to-left letters (bidi.go), after it is cut, a
// search result's path folder by folder; the "!" and the "@" stay outside the marks.
func fitName(f file, width int, marks bidiMarks) string {
	name := safeText(f.shownName())
	wrong := ""
	if f.Trash != nil && f.Trash.err != nil {
		wrong = "!" // Its record is wrong: the status line says how
	}
	link := ""
	switch {
	case !f.IsSymlink:
		name = truncateMiddle(wrong+name, width)
	case width <= 1:
		name = truncateMiddle(wrong+name+"@", width)
	default:
		name, link = truncateMiddle(wrong+name, width-1), "@"
	}
	if !marks {
		return name + link
	}
	// The "!" is the first cell of what is left of the name, or cut away with it.
	text, cut := strings.CutPrefix(name, wrong)
	if !cut {
		wrong = ""
	}
	return wrong + marks.entry(f, text) + link
}

// padRight pads s with spaces to width cells.
func padRight(s string, width int) string {
	return s + strings.Repeat(" ", max(width-ansi.StringWidth(s), 0))
}

// padLeft pads s with spaces in front to width cells.
func padLeft(s string, width int) string {
	return strings.Repeat(" ", max(width-ansi.StringWidth(s), 0)) + s
}

// The cells of the columns.

// gitMarkText are the marks of the git column, by gitMark: untracked, staged (changed in
// the index only), modified in the working tree, conflicted. A directory shows the
// strongest mark below it.
var gitMarkText = [gitMarkCount]string{gitUntracked: "?", gitStaged: "●", gitModified: "M", gitConflicted: "U"}

func gitCell(_ file, row rowContext, st *styles) (string, lipgloss.Style) {
	return gitMarkText[row.git], st.gitMarks[row.git]
}

func sizeCell(f file, row rowContext, st *styles) (string, lipgloss.Style) {
	switch {
	case f.IsDir:
		return dirSizeCell(row.dirSize, row.sized, row.ascii, st) // "-" until counted
	case f.ModTime.IsZero():
		return "", st.dim // Could not be read: the size is not known either
	}
	text, scale := formatSize(f.Size)
	return text, st.sizes[scale]
}

func ageCell(f file, row rowContext, st *styles) (string, lipgloss.Style) {
	when := f.ModTime
	if f.Trash != nil { // In the trash: how long ago it was trashed
		when = f.Trash.deleted
	}
	if when.IsZero() {
		return "", st.dim
	}
	text, scale := formatAge(when, row.now)
	return text, st.ages[scale]
}

func permsCell(f file, _ rowContext, st *styles) (string, lipgloss.Style) {
	if f.ModTime.IsZero() {
		return "", st.dim // Could not be read: only the type is known
	}
	return permissions(f.Mode), st.perms
}

// sizeScales are the steps of the size heat scale: bytes, kilobytes, megabytes, and
// gigabytes or more.
const sizeScales = 4

// formatSize writes a size in at most four cells, in powers of 1024 as ls -h does: "512",
// "1.5K", "12K", "88M". It returns the step of the size heat scale too.
func formatSize(n int64) (string, int) {
	if n < 1000 {
		return strconv.FormatInt(max(n, 0), 10), 0
	}
	v := float64(n)
	for i, unit := range "KMGTPE" {
		v /= 1024
		switch {
		case v < 9.95:
			return fmt.Sprintf("%.1f%c", v, unit), min(i+1, sizeScales-1)
		case v < 999.5:
			return fmt.Sprintf("%.0f%c", v, unit), min(i+1, sizeScales-1)
		}
	}
	return "big", sizeScales - 1 // Beyond int64
}

// ageScales are the steps of the age gradient: changed within the hour, the day, the
// month (30 days), and before.
const ageScales = 4

// formatAge writes how long ago t was, seen at now, in at most four cells: "now" (under a
// minute, or in the future), "5m", "3h", "2d", "3w", "3mo", "1y". It returns the step of
// the age gradient too.
func formatAge(t, now time.Time) (string, int) {
	const day = 24 * time.Hour
	d := now.Sub(t)
	days := int(d / day)
	switch {
	case d < time.Minute:
		return "now", 0
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d/time.Minute)), 0
	case d < day:
		return fmt.Sprintf("%dh", int(d/time.Hour)), 1
	case d < 7*day:
		return fmt.Sprintf("%dd", days), 2
	case d < 30*day:
		return fmt.Sprintf("%dw", days/7), 2
	case d < 365*day:
		return fmt.Sprintf("%dmo", days/30), 3
	}
	return fmt.Sprintf("%dy", days/365), 3
}

// permissions writes mode as ls -l does: its type ("d", "l", "-"...) and its permission
// bits, with setuid, setgid and sticky in place of the execute bits they share.
func permissions(mode fs.FileMode) string {
	b := []byte("----------")
	switch {
	case mode&fs.ModeDir != 0:
		b[0] = 'd'
	case mode&fs.ModeSymlink != 0:
		b[0] = 'l'
	case mode&fs.ModeNamedPipe != 0:
		b[0] = 'p'
	case mode&fs.ModeSocket != 0:
		b[0] = 's'
	case mode&fs.ModeCharDevice != 0:
		b[0] = 'c'
	case mode&fs.ModeDevice != 0:
		b[0] = 'b'
	}
	for i, c := range "rwxrwxrwx" {
		if mode&(1<<(8-i)) != 0 {
			b[i+1] = byte(c)
		}
	}
	special := func(at int, set bool, on, off byte) {
		if !set {
			return
		}
		if b[at] == 'x' {
			b[at] = on
		} else {
			b[at] = off
		}
	}
	special(3, mode&fs.ModeSetuid != 0, 's', 'S')
	special(6, mode&fs.ModeSetgid != 0, 's', 'S')
	special(9, mode&fs.ModeSticky != 0, 't', 'T')
	return string(b)
}

// originColumn is the column of the trash's top, in place of the permissions: the folder an
// item was trashed from, its end kept, "?" when its record does not say.
var originColumn = column{name: "origin", width: originWidth, cell: originCell}

// originWidth is the width of the origin column.
const originWidth = 16

// trashColumns are the columns names for the trash's top: the permissions give way to the
// origin.
func trashColumns(names []string) []string {
	out := slices.Clone(names)
	for i, n := range out {
		if n == "perms" {
			out[i] = originColumn.name
		}
	}
	return out
}

func originCell(f file, row rowContext, st *styles) (string, lipgloss.Style) {
	if f.Trash == nil || f.Trash.originalPath == "" {
		return "?", st.dim
	}
	dir, _ := breadcrumb(filepath.Dir(f.Trash.originalPath), row.home, 1<<20)
	return truncateStart(dir, originWidth), st.perms
}
