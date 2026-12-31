package twin

import (
	"image/color"
	"math"

	"charm.land/bubbles/v2/textinput"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// styles are every style the views draw with, built from a theme's palette by newStyles.
// The model holds them (m.styles), so a new theme or a new terminal background restyles
// the screen. Their sizes (borders, padding, margins) are the same in every theme: the
// layout depends on them.
type styles struct {
	paneActive, paneInactive lipgloss.Style // A pane's border

	// An entry's name by its kind, off the cursor row; a selected one, whatever its kind.
	names    [kindCount]lipgloss.Style
	selected lipgloss.Style
	// The cursor row, [0] in the inactive pane and [1] in the active one: by kind, and
	// selected. See newStyles for the colours of the text.
	onCursor         [2][kindCount]lipgloss.Style
	selectedOnCursor [2]lipgloss.Style
	cursor           lipgloss.Style // A cursor row in a list, such as the favorites

	// The columns of a pane in Full mode, off the cursor row (see pane_view.go): the size
	// by its unit, bytes to gigabytes and more, and the age by how recent it is.
	sizes [sizeScales]lipgloss.Style
	ages  [ageScales]lipgloss.Style
	dim   lipgloss.Style // What a column has nothing to say about: a directory's size
	perms lipgloss.Style // Permissions
	// The git column: a mark by gitMark (gitClean has none).
	gitMarks [gitMarkCount]lipgloss.Style
	// A folder's branch after its name (see folder_branches.go): the header's branch colour,
	// dimmed.
	folderBranch lipgloss.Style

	// A pane's border lines (see pane_header.go): the path, [0] in the inactive pane and
	// [1] in the active one; the branch, its distance from the upstream and the count of
	// changed paths; the notes (free space, item count) and the selection.
	headerPath  [2]lipgloss.Style
	branch      lipgloss.Style
	branchSync  lipgloss.Style
	dirtyCount  lipgloss.Style
	borderNote  lipgloss.Style
	selectCount lipgloss.Style
	sortMark    lipgloss.Style // The order in the header, when not by name: "↓size"
	// The tab strip in the header (see tabs.go): the tab shown, and the others.
	tabCurrent lipgloss.Style
	tabOther   lipgloss.Style

	// The quick filter's line at the top of a pane (see pane.filterLine): its glyph, the
	// pattern, and the pattern's field while it is typed.
	filterGlyph lipgloss.Style
	filterText  lipgloss.Style
	filterInput textinput.Styles

	statusBar   lipgloss.Style
	searchChip  lipgloss.Style // The quick-search query in the status bar
	inputPrompt lipgloss.Style // A text prompt in the status bar
	// The command line (modal_cmdline.go): its prompt (the folder and the glyph), on
	// inputPrompt, the note of a key it did not take (also the list of completions), and the
	// completion in the line among that list.
	cmdPrompt     lipgloss.Style
	cmdNote       lipgloss.Style
	cmdMatch      lipgloss.Style
	input         textinput.Styles
	confirmPrompt lipgloss.Style
	conflict      lipgloss.Style // The overwrite question
	// The conflict dialog (modal_conflict.go): its box and title, the side that is newer or
	// larger, and why a new name was refused.
	conflictBox    lipgloss.Style
	conflictTitle  lipgloss.Style
	conflictBetter lipgloss.Style
	conflictError  lipgloss.Style
	errorToast     lipgloss.Style
	infoToast      lipgloss.Style // A notice, such as a path copied

	preview   lipgloss.Style
	log       lipgloss.Style
	logTitle  lipgloss.Style
	popup     lipgloss.Style
	separator lipgloss.Style

	// The F-key bar: the key's number, then its label; a disabled action's are dimmed.
	hintKey   lipgloss.Style
	hintLabel lipgloss.Style
	disabled  lipgloss.Style // An action that cannot run now, in the key bar and the palette

	panel     lipgloss.Style // The box of the help screen and the palette
	heading   lipgloss.Style // A group of keys on the help screen
	secondary lipgloss.Style // Text that explains: the keys in the palette, its help line
	note      lipgloss.Style // Why the palette did not run an action

	// The job strip and the jobs panel (see view_jobs.go): the glyph and word of a job's
	// state, by jobState (a held job takes paused's); the done and the left part of a
	// progress bar, which differ by glyph too, for a terminal without colour.
	jobStrip  lipgloss.Style // A line of the strip: its padding
	jobStates [jobCancelled + 1]lipgloss.Style
	barDone   lipgloss.Style
	barLeft   lipgloss.Style

	// imageBg is what a picture's transparent parts are drawn over (preview_image.go): the
	// terminal's background when it said (restyle), else the theme's; nil without colour.
	imageBg color.Color

	// The preview's highlighted text (preview_text.go), by syntaxClass, and the colours of
	// its Markdown (preview_markdown.go). plain says there is no colour: the preview then
	// highlights nothing and draws Markdown without colour.
	syntax   [syntaxClasses]lipgloss.Style
	markdown markdownColors
	plain    bool

	// ls gives names their LS_COLORS styles instead of their kind's colour, with [theme]
	// ls_colors on; nil otherwise, and always without colour (see restyle).
	ls *lsColors
	// eza gives names the styles of eza's theme.yml (filenames, extensions), under
	// LS_COLORS' own; nil without colour or on 16 colours (see restyle, eza_theme.go).
	eza *ezaNames

	// bidi marks right-to-left text for a session's window (bidi.go): off, the zero value,
	// outside a session and with [gui] bidi = false (see restyle).
	bidi bidiMarks
}

// entryKind is what an entry is, as far as its colour goes.
type entryKind int

const (
	kindFile entryKind = iota
	kindDir
	kindExec
	kindSymlink
	kindBrokenSymlink
	kindCount
)

// minCursorContrast is the least WCAG contrast an entry's colour must have against the
// cursor row's background to keep it there; below it, the name takes cursor.fg.
const minCursorContrast = 3

// newStyles builds the styles from palette p, or without colour when plain is set: then
// reverse video marks the cursor and the chips, bold the directories, underline the
// selection and a double border the active pane.
//
// On the cursor row an entry keeps its kind's colour only where that reads on the bar (a
// contrast of minCursorContrast); otherwise, and always on a bar of the terminal's 16
// colours, whose real shades Twin cannot know, it takes cursor.fg. A selected entry there
// takes cursor.fg too, and shows its selection by bold and underline.
func newStyles(p palette, plain bool) styles {
	if plain {
		return plainStyles()
	}
	s := layoutStyles()
	s.paneActive = s.paneActive.BorderForeground(p.BorderActive)
	s.paneInactive = s.paneInactive.BorderForeground(p.Border)

	kinds := [kindCount]color.Color{kindDir: p.Dir, kindExec: p.Exec, kindSymlink: p.Symlink, kindBrokenSymlink: p.BrokenSymlink}
	for k, c := range kinds {
		if c != nil {
			s.names[k] = s.names[k].Foreground(c)
		}
	}
	s.selected = s.selected.Foreground(p.Selected).Bold(true)
	for active, bg := range [2]color.Color{p.CursorInactive, p.Cursor} {
		_, basic := bg.(ansi.BasicColor)
		for k, c := range kinds {
			fg := p.CursorFg
			if c != nil && !basic && contrast(c, bg) >= minCursorContrast {
				fg = c
			}
			s.onCursor[active][k] = lipgloss.NewStyle().Background(bg).Foreground(fg)
		}
		s.selectedOnCursor[active] = lipgloss.NewStyle().Background(bg).Foreground(p.CursorFg).Bold(true).Underline(true)
	}
	s.cursor = s.onCursor[1][kindFile]
	for i, c := range [sizeScales]color.Color{p.SizeB, p.SizeKB, p.SizeMB, p.SizeGB} {
		s.sizes[i] = lipgloss.NewStyle().Foreground(c)
	}
	for i, c := range [ageScales]color.Color{p.AgeHour, p.AgeDay, p.AgeMonth, p.AgeOlder} {
		s.ages[i] = lipgloss.NewStyle().Foreground(c)
	}
	s.dim = s.dim.Foreground(p.Muted)
	s.perms = s.perms.Foreground(p.Muted)
	for mark, c := range map[gitMark]color.Color{gitUntracked: p.GitUntracked, gitStaged: p.GitStaged, gitModified: p.GitModified, gitConflicted: p.GitConflicted} {
		s.gitMarks[mark] = lipgloss.NewStyle().Foreground(c)
	}
	s.gitMarks[gitConflicted] = s.gitMarks[gitConflicted].Bold(true)
	s.folderBranch = s.folderBranch.Foreground(p.Info).Faint(true)

	s.headerPath[0] = s.headerPath[0].Foreground(p.Subtle)
	s.headerPath[1] = s.headerPath[1].Foreground(p.Accent).Bold(true)
	s.branch = s.branch.Foreground(p.Info)
	s.branchSync = s.branchSync.Foreground(p.Subtle)
	s.dirtyCount = s.dirtyCount.Foreground(p.GitModified)
	s.borderNote = s.borderNote.Foreground(p.Subtle)
	s.selectCount = s.selectCount.Foreground(p.Selected).Bold(true)
	s.sortMark = s.sortMark.Foreground(p.Accent)
	s.tabCurrent = s.tabCurrent.Foreground(p.Accent).Bold(true).Underline(true)
	s.tabOther = s.tabOther.Foreground(p.Subtle)
	s.filterGlyph = s.filterGlyph.Foreground(p.Accent).Bold(true)
	s.filterText = s.filterText.Foreground(p.Fg)
	s.filterInput = inputStyles(s.filterText)

	s.statusBar = s.statusBar.Background(p.Surface).Foreground(p.Subtle)
	s.searchChip = s.searchChip.Background(p.Accent).Foreground(p.Bg)
	s.inputPrompt = s.inputPrompt.Background(p.Surface).Foreground(p.Fg)
	s.cmdPrompt = s.cmdPrompt.Background(p.Surface).Foreground(p.Accent).Bold(true)
	s.cmdNote = s.cmdNote.Background(p.Surface).Foreground(p.Warning)
	s.cmdMatch = s.cmdMatch.Background(p.Accent).Foreground(p.Bg).Bold(true)
	s.confirmPrompt = s.confirmPrompt.Background(p.Warning).Foreground(p.Bg)
	s.conflict = s.conflict.Background(p.Warning).Foreground(p.Bg).Bold(true)
	s.conflictBox = s.conflictBox.BorderForeground(p.Warning)
	s.conflictTitle = s.conflictTitle.Foreground(p.Warning).Bold(true)
	s.conflictBetter = s.conflictBetter.Foreground(p.Accent).Bold(true)
	s.conflictError = s.conflictError.Foreground(p.Error).Bold(true)
	s.errorToast = s.errorToast.Background(p.Error).Foreground(p.Bg).Bold(true)
	s.infoToast = s.infoToast.Background(p.Info).Foreground(p.Bg)

	s.preview = s.preview.BorderForeground(p.BorderActive)
	s.log = s.log.BorderForeground(p.Error)
	s.logTitle = s.logTitle.Foreground(p.Error).Bold(true)
	s.popup = s.popup.BorderForeground(p.Accent).Background(p.Overlay).Foreground(p.Fg)
	s.separator = s.separator.Foreground(p.Muted)

	s.hintKey = s.hintKey.Foreground(p.HintKey).Bold(true)
	s.hintLabel = s.hintLabel.Foreground(p.HintLabel).Background(p.Surface)
	// Off the bar's surface: in the 16-colour theme, muted is the surface's own colour.
	s.disabled = s.disabled.Foreground(p.Muted)

	s.panel = s.panel.BorderForeground(p.BorderActive)
	s.heading = s.heading.Foreground(p.Accent).Bold(true).Underline(true) // Unlike the keys under it
	s.secondary = s.secondary.Foreground(p.Subtle)
	s.note = s.note.Foreground(p.Warning).Bold(true)
	s.input = inputStyles(s.inputPrompt)

	for state, c := range map[jobState]color.Color{jobQueued: p.Subtle, jobRunning: p.Info, jobPaused: p.Warning, jobDone: p.Success, jobFailed: p.Error, jobCancelled: p.Muted} {
		s.jobStates[state] = lipgloss.NewStyle().Foreground(c)
	}
	s.jobStates[jobPaused] = s.jobStates[jobPaused].Bold(true)
	s.jobStates[jobFailed] = s.jobStates[jobFailed].Bold(true)
	s.barDone = s.barDone.Foreground(p.Accent)
	s.barLeft = s.barLeft.Foreground(p.Muted)

	n := lipgloss.NewStyle
	s.syntax = [syntaxClasses]lipgloss.Style{
		syntaxKeyword: n().Foreground(p.Accent), syntaxType: n().Foreground(p.Symlink),
		syntaxName: n().Foreground(p.Info), syntaxString: n().Foreground(p.Success),
		syntaxNumber: n().Foreground(p.Warning), syntaxComment: n().Foreground(p.Muted).Italic(true),
		syntaxMeta: n().Foreground(p.Warning), syntaxInserted: n().Foreground(p.Success),
		syntaxDeleted: n().Foreground(p.Error), syntaxHeading: n().Foreground(p.Accent).Bold(true),
		syntaxError: n().Foreground(p.Error).Underline(true),
	}
	s.markdown = markdownColors{heading: p.Accent, link: p.Info, linkText: p.Accent, code: p.Success,
		quote: p.Subtle, rule: p.Muted, image: p.Muted}
	s.imageBg = p.Bg
	return s
}

// syntaxClass is what a token of highlighted text is, as far as its colour goes: chroma's
// token types come down to these (syntaxClassOf), each a token of the palette.
type syntaxClass int8

const (
	syntaxText     syntaxClass = iota // Not coloured: names, operators, punctuation
	syntaxKeyword                     // Keywords, and the tags of HTML and XML
	syntaxType                        // Type keywords: int, string
	syntaxName                        // A function, a class, a builtin, an attribute
	syntaxString                      // String literals
	syntaxNumber                      // Number literals and other literals
	syntaxComment                     // Comments
	syntaxMeta                        // Preprocessor lines, decorators
	syntaxInserted                    // A diff's added lines
	syntaxDeleted                     // A diff's removed lines
	syntaxHeading                     // A diff's headings
	syntaxError                       // What the lexer could not read
	syntaxClasses
)

// markdownColors are the palette's colours of a rendered Markdown document; nil, the
// terminal's own.
type markdownColors struct {
	heading, link, linkText, code, quote, rule, image color.Color
}

// plainStyles are the styles without colour. The cursor is reverse video, faint in the
// inactive pane.
func plainStyles() styles {
	s := layoutStyles()
	// The same size as the normal border, so that the layout does not change.
	s.paneActive = s.paneActive.Border(lipgloss.DoubleBorder(), true)
	s.names[kindDir] = s.names[kindDir].Bold(true)
	s.names[kindBrokenSymlink] = s.names[kindBrokenSymlink].Strikethrough(true)
	s.dim = s.dim.Faint(true)
	s.selected = s.selected.Underline(true)
	s.gitMarks[gitConflicted] = s.gitMarks[gitConflicted].Bold(true)
	s.headerPath[1] = s.headerPath[1].Bold(true)
	s.selectCount = s.selectCount.Bold(true)
	s.sortMark = s.sortMark.Bold(true)
	s.tabCurrent = s.tabCurrent.Reverse(true)
	s.filterGlyph = s.filterGlyph.Bold(true)
	s.filterInput = inputStyles(s.filterText)
	for k, name := range s.names {
		s.onCursor[0][k] = name.Reverse(true).Faint(true)
		s.onCursor[1][k] = name.Reverse(true)
	}
	s.selectedOnCursor[0] = lipgloss.NewStyle().Reverse(true).Faint(true).Bold(true).Underline(true)
	s.selectedOnCursor[1] = lipgloss.NewStyle().Reverse(true).Bold(true).Underline(true)
	s.cursor = s.onCursor[1][kindFile]

	s.searchChip = s.searchChip.Reverse(true)
	s.confirmPrompt = s.confirmPrompt.Reverse(true)
	s.cmdPrompt = s.cmdPrompt.Bold(true)
	s.cmdNote = s.cmdNote.Underline(true)
	s.cmdMatch = s.cmdMatch.Reverse(true).Bold(true)
	s.conflict = s.conflict.Reverse(true).Bold(true)
	s.conflictTitle = s.conflictTitle.Bold(true)
	s.conflictBetter = s.conflictBetter.Bold(true)
	s.conflictError = s.conflictError.Bold(true).Underline(true)
	s.errorToast = s.errorToast.Reverse(true).Bold(true)
	s.infoToast = s.infoToast.Reverse(true)
	s.logTitle = s.logTitle.Bold(true)
	s.hintKey = s.hintKey.Bold(true)
	s.hintLabel = s.hintLabel.Reverse(true)
	s.disabled = s.disabled.Faint(true)
	s.heading = s.heading.Bold(true).Underline(true)
	s.note = s.note.Bold(true)
	s.input = inputStyles(s.inputPrompt)
	s.jobStates[jobPaused] = s.jobStates[jobPaused].Bold(true)
	s.jobStates[jobFailed] = s.jobStates[jobFailed].Bold(true)
	s.barDone = s.barDone.Bold(true)
	s.plain = true
	return s
}

// layoutStyles are the styles' borders, padding and margins, without colour.
func layoutStyles() styles {
	n := lipgloss.NewStyle
	return styles{
		paneActive:   n().Border(lipgloss.NormalBorder(), true),
		paneInactive: n().Border(lipgloss.NormalBorder(), true),

		statusBar:     n().Padding(0, 1),
		searchChip:    n().Padding(0, 1),
		inputPrompt:   n().Padding(0, 1),
		confirmPrompt: n().Padding(0, 1),
		conflict:      n().Padding(0, 1),
		errorToast:    n().Padding(0, 1),
		infoToast:     n().Padding(0, 1),

		preview: n().Border(lipgloss.DoubleBorder(), true).Padding(1, 2),
		log:     n().Border(lipgloss.NormalBorder(), true).Padding(0, 1),
		popup:   n().Border(lipgloss.RoundedBorder()).Padding(1, 2),

		conflictBox: n().Border(lipgloss.RoundedBorder()).Padding(0, 1),

		panel: n().Border(lipgloss.RoundedBorder()).Padding(0, 1),

		jobStrip: n().Padding(0, 1),
	}
}

// inputStyles styles a text field drawn on prompt. Each part carries the prompt's colours:
// it ends with a reset that would otherwise clear the prompt's own.
func inputStyles(prompt lipgloss.Style) textinput.Styles {
	text := lipgloss.NewStyle().Foreground(prompt.GetForeground()).Background(prompt.GetBackground())
	s := textinput.DefaultDarkStyles()
	s.Focused.Text, s.Focused.Prompt = text, text
	s.Blurred = s.Focused
	s.Cursor.Color = prompt.GetForeground()
	s.Cursor.Blink = false // A blinking cursor needs its timer messages routed to the field
	return s
}

// inactiveCursor is the cursor row of the inactive pane for a plain file: a cursor that is
// there but does not act, as on an action the palette cannot run.
func (s *styles) inactiveCursor() lipgloss.Style { return s.onCursor[0][kindFile] }

// kindOf tells what f is, for its colour.
func kindOf(f file) entryKind {
	switch {
	case f.IsDir:
		return kindDir
	case f.BrokenLink:
		return kindBrokenSymlink
	case f.IsSymlink:
		return kindSymlink
	case f.Mode.IsRegular() && f.Mode&0o111 != 0:
		return kindExec
	}
	return kindFile
}

// entry returns the style of a pane entry, selected or not, on the cursor row of the
// active pane or the inactive one or off it.
func (s *styles) entry(f file, selected, cursor, active bool) lipgloss.Style {
	if c := perfHooks.Load(); c != nil {
		c.entryStyle.Add(1)
	}
	pane := 0
	if active {
		pane = 1
	}
	if selected {
		if cursor {
			return s.selectedOnCursor[pane]
		}
		return s.selected
	}
	ls, ok := s.ls.style(f)
	if s.eza != nil && (!ok || !s.ls.beforeNames(f)) { // LS_COLORS over theme.yml, as in eza
		if st, named := s.eza.style(f); named {
			ls, ok = st, true
		}
	}
	switch {
	case ok && cursor:
		return s.lsOnCursor(ls, pane)
	case ok:
		return ls
	case cursor:
		return s.onCursor[pane][kindOf(f)]
	}
	return s.names[kindOf(f)]
}

// lsOnCursor is LS_COLORS style ls on the cursor row of pane, by the rule of newStyles:
// the bar's own background, and ls's colour only where it reads on the bar
// (minCursorContrast), otherwise cursor.fg. Of its attributes only bold stays: underline
// and reverse would look like a selection or hide the bar.
func (s *styles) lsOnCursor(ls lipgloss.Style, pane int) lipgloss.Style {
	bar := s.onCursor[pane][kindFile] // The bar in cursor.fg
	if ls.GetBold() {
		bar = bar.Bold(true)
	}
	fg, bg := ls.GetForeground(), bar.GetBackground()
	_, none := fg.(lipgloss.NoColor)
	_, basic := bg.(ansi.BasicColor)
	if !none && !basic && contrast(fg, bg) >= minCursorContrast {
		bar = bar.Foreground(fg)
	}
	return bar
}

// contrast is the WCAG 2 contrast ratio of colours a and b, from 1 to 21.
func contrast(a, b color.Color) float64 {
	la, lb := luminance(a), luminance(b)
	if la < lb {
		la, lb = lb, la
	}
	return (la + 0.05) / (lb + 0.05)
}

// luminance is the WCAG 2 relative luminance of c.
func luminance(c color.Color) float64 {
	r, g, b, _ := c.RGBA()
	lin := func(v uint32) float64 {
		x := float64(v) / 0xffff
		if x <= 0.04045 {
			return x / 12.92
		}
		return math.Pow((x+0.055)/1.055, 2.4)
	}
	return 0.2126*lin(r) + 0.7152*lin(g) + 0.0722*lin(b)
}
