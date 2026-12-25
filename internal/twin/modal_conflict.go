package twin

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// conflictModal asks about each file of a copy or move batch that already exists at the
// destination, in a box in place of the active pane: what is in the source and what is at
// the destination side by side (size, time, which is newer and larger), and the choices
// Overwrite (Merge for a folder onto a folder), Skip, Rename and Overwrite if older. A
// letter answers the file shown, whatever its case (Caps Lock and Shift look alike in many
// terminals); with the "apply to all" box ticked (Tab) it answers the remaining ones too.
// Nothing is copied or moved before every conflict is decided; then the whole batch runs
// once: the files without a conflict, the ones to overwrite, and the ones renamed. Esc
// cancels the whole batch. The dialog comes up by itself, so a keyGuard keeps it from
// taking a key meant for something else, or a held one.
type conflictModal struct {
	conflicts []fileConflict // Still waiting for a decision; the first is asked about
	total     int            // Conflicts of the batch, for "conflict 2 of 7"
	clean     []file         // Files of the batch with no conflict
	decided   []transferItem // Conflicting files that go: overwritten, or renamed
	taken     map[string]bool
	src, dst  Source // Where the files come from, and where they go
	dest      string // Destination directory, of dst
	destID    fileID // dest as the destination pane listed it; see transferPlannedMsg
	destReal  string // The real folder the destination pane listed (a remote one); see transferPlannedMsg
	move      bool

	all  bool   // "Apply to all remaining" is ticked: an answer goes for every conflict left
	note string // Why the last answer was not taken, or not for all

	guard keyGuard

	renaming   bool            // The new name of the file shown is being typed
	input      textinput.Model // The new name
	err        string          // Why the name typed was refused
	renameNote string          // What the name offered changed from the file's name
}

// newConflictModal is the dialog for the conflicts of a planned batch.
func newConflictModal(msg transferPlannedMsg) conflictModal {
	return conflictModal{
		conflicts: msg.plan.conflicts,
		total:     len(msg.plan.conflicts),
		clean:     msg.plan.clean,
		taken:     msg.plan.taken,
		src:       msg.src,
		dst:       msg.dst,
		dest:      msg.destPath,
		destID:    msg.destID,
		destReal:  msg.destReal,
		move:      msg.move,
	}
}

// conflictChoice is an answer to a conflict.
type conflictChoice int

const (
	chooseOverwrite conflictChoice = iota // Replace what is there; merge a folder into one
	chooseSkip                            // Leave both alone
	chooseRename                          // Put the file there under a new name
	chooseOlder                           // Overwrite only if what is there is older
)

// conflictKeys are the keys of the choices. A letter means the same in either case: Caps
// Lock must never turn an answer for one file into one for all, so "all" is only ever the
// box ticked with Tab. n is the old key of skip, and Enter skips too; overwriting takes
// its own letter, never y, which a key meant for a yes/no question could be.
var conflictKeys = map[string]conflictChoice{
	"o": chooseOverwrite, "O": chooseOverwrite,
	"s": chooseSkip, "S": chooseSkip, "n": chooseSkip, "N": chooseSkip, "enter": chooseSkip,
	"r": chooseRename, "R": chooseRename,
	"u": chooseOlder, "U": chooseOlder,
}

// conflictKind is what is replaced by what.
type conflictKind int

const (
	fileOnFile conflictKind = iota // A file or symlink where one is
	dirOnDir                       // A folder where one is: overwriting merges them
	typeClash                      // A folder where a file is, or the other way round
)

// kind tells a conflict's kind by the types of the two entries themselves: a symlink is a
// file here, whatever it points at, as the copy treats it.
func (c fileConflict) kind() conflictKind {
	srcDir, dstDir := isRealDir(c.Source), isRealDir(c.Existing)
	switch {
	case srcDir && dstDir:
		return dirOnDir
	case srcDir != dstDir:
		return typeClash
	}
	return fileOnFile
}

// offers reports whether choice is an answer to c: a file and a folder cannot replace one
// another, and only files are compared by age.
func (c fileConflict) offers(choice conflictChoice) bool {
	switch choice {
	case chooseOverwrite:
		return c.kind() != typeClash
	case chooseOlder:
		return c.kind() == fileOnFile
	}
	return true
}

// whyNot says why choice is not an answer to c.
func (c fileConflict) whyNot(choice conflictChoice) string {
	if c.kind() == typeClash {
		if isRealDir(c.Source) {
			return "A folder cannot replace a file: skip or rename it."
		}
		return "A file cannot replace a folder: skip or rename it."
	}
	if choice == chooseOlder {
		return "Folders are merged, not compared by age."
	}
	return ""
}

// uncovered arms the dialog's guard when it comes on top: put there once the batch is
// checked, or when the dialog over it closes. The key that closed that one, or the next
// one meant for it, must not answer this.
func (c conflictModal) uncovered(m *model) modal {
	c.guard.arm(m)
	return c
}

func (c conflictModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	// Cancelling and skipping change nothing on disk: never held back by the guard. Only the
	// keys that act (overwrite, rename, if older) wait for it.
	if !c.safeKey(msg) && c.guard.blocks(m, msg) {
		return c, nil
	}
	if c.renaming {
		return c.updateRename(m, msg)
	}
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return c, nil
	}
	switch k := key.String(); k {
	case "esc": // Cancel the whole batch
		return nil, nil
	case "tab":
		if len(c.conflicts) > 1 {
			c.all, c.note = !c.all, ""
		}
		return c, nil
	default:
		choice, ok := conflictKeys[k]
		if !ok {
			return c, nil
		}
		c.note = ""
		all := c.all && len(c.conflicts) > 1
		if choice == chooseRename && !all {
			return c.startRename(), nil
		}
		c = c.answer(choice, all)
		if c.note != "" { // Stopped short: the keys typed on must not answer what comes next
			c.guard.arm(m)
		} else {
			c.guard.answered()
		}
	}
	if len(c.conflicts) > 0 {
		return c, nil
	}
	return nil, c.run(m)
}

// safeKey reports whether msg is a key that only cancels or skips: Esc (the batch, or the
// new name being typed), or a skip key while no name is typed.
func (c conflictModal) safeKey(msg tea.Msg) bool {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return false
	}
	k := key.String()
	return k == "esc" || !c.renaming && slices.Contains(conflictSkipKeys, k)
}

// conflictSkipKeys are the keys of conflictKeys that skip (a test checks it).
var conflictSkipKeys = []string{"s", "S", "n", "N", "enter"}

// answer decides the conflict shown with choice, and with all every one after it too, up
// to one that choice is not an answer to, or, for an overwrite, one of another kind: files
// overwritten for all never merge a folder, and folders merged for all never overwrite a
// file. That one is asked about, with a note saying why.
func (c conflictModal) answer(choice conflictChoice, all bool) conflictModal {
	done := 0
	first := c.conflicts[0].kind()
	for len(c.conflicts) > 0 {
		cf := c.conflicts[0]
		why := ""
		switch {
		case !cf.offers(choice):
			why = cf.whyNot(choice)
		case done > 0 && choice == chooseOverwrite && cf.kind() != first:
			why = "A folder is merged only when you say so for it."
			if first == dirOnDir {
				why = "Merging folders does not overwrite files."
			}
		}
		if why != "" {
			c.note = why
			if done > 0 {
				c.note = fmt.Sprintf("Answered %s; this one needs its own answer. %s", plural(done, "conflict"), why)
				c.all = false // Ticked, the next key would go on past this one
			}
			return c
		}
		c = c.decide(cf, choice)
		done++
		if !all {
			break
		}
	}
	return c
}

// decide answers cf, the conflict shown, with choice; a file renamed gets the first free
// name of autoName.
func (c conflictModal) decide(cf fileConflict, choice conflictChoice) conflictModal {
	switch choice {
	case chooseOverwrite:
		c = c.add(cf.overwrite())
	case chooseRename:
		c = c.add(renamedItem(cf.Source, c.autoName(cf.Source.Name, isRealDir(cf.Source))))
	case chooseOlder:
		// By the times the plan saw; the batch looks again before it overwrites.
		if cf.Existing.ModTime.Before(cf.Source.ModTime) {
			it := cf.overwrite()
			it.ifOlder = true
			c = c.add(it)
		}
	}
	c.conflicts = c.conflicts[1:]
	return c
}

// add puts it in the batch.
func (c conflictModal) add(it transferItem) conflictModal {
	c.decided = append(slices.Clip(c.decided), it) // Appending must not write into an older copy's array
	return c
}

// items is the batch once every conflict is decided: the clean files, only created, never
// replacing what may have appeared since the plan; the ones to overwrite, replacing only
// what the plan saw there; and the ones renamed, created under their new names.
func (c conflictModal) items() []transferItem {
	items := make([]transferItem, 0, len(c.clean)+len(c.decided))
	for _, f := range c.clean {
		items = append(items, cleanItem(f))
	}
	return append(items, c.decided...)
}

// run returns the command that copies or moves the batch once every conflict is decided.
func (c conflictModal) run(m *model) tea.Cmd {
	items := c.items()
	if len(items) == 0 {
		return nil
	}
	opts := m.cfg.Copy.options()
	if _, ok := c.src.(localBacked); ok {
		// Links in the trash are what was trashed, and a search never follows one: copy
		// them as links
		opts = opts.noFollow()
	}
	return m.startJob(transferJobTo(c.src, items, c.dst, c.dest, c.destID, c.destReal, c.move, opts))
}

// startRename opens the field for the new name of the file shown, filled in with the first
// free name.
func (c conflictModal) startRename() conflictModal {
	input := textinput.New()
	input.Prompt = "> "
	input.SetStyles(inputStyles(lipgloss.NewStyle())) // No blinking; paneView gives the colours
	input.KeyMap.Paste.SetEnabled(false)              // The terminal's paste arrives as a tea.PasteMsg
	// Drawn in the field, so made safe first: a name with characters that cannot be shown
	// is offered with "?" in their place, and a note says so.
	f := c.conflicts[0].Source
	c.renameNote = ""
	if safe := safeText(f.Name); safe != f.Name {
		c.renameNote = "Characters that cannot be shown were replaced in the name offered."
	}
	input.SetValue(c.autoName(safeText(f.Name), isRealDir(f)))
	input.CursorEnd()
	input.Focus()
	c.renaming, c.input, c.err, c.all = true, input, "", false
	return c
}

// updateRename handles a message while the new name is typed: Enter takes it if it can be
// one, Esc goes back to the choices.
func (c conflictModal) updateRename(m *model, msg tea.Msg) (modal, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.KeyPressMsg:
		switch msg.String() {
		case "esc":
			c.renaming, c.err = false, ""
			return c, nil
		case "enter":
			name := c.input.Value()
			if err := c.checkNewName(name); err != nil {
				c.err = err.Error()
				c.guard.arm(m) // Keys typed on are not meant for the field as it is now
				return c, nil
			}
			c = c.add(renamedItem(c.conflicts[0].Source, name))
			c.conflicts = c.conflicts[1:]
			c.renaming, c.err = false, ""
			c.guard.answered()
			if len(c.conflicts) > 0 {
				return c, nil
			}
			return nil, c.run(m)
		}
	case tea.PasteMsg:
		msg = oneLinePaste(msg)
		return c.edit(msg)
	}
	return c.edit(msg)
}

// edit passes msg on to the name field; a change clears the error about the name before.
func (c conflictModal) edit(msg tea.Msg) (modal, tea.Cmd) {
	before := c.input.Value()
	var cmd tea.Cmd
	c.input, cmd = c.input.Update(msg)
	if c.input.Value() != before {
		c.err = ""
	}
	return c, cmd
}

// checkNewName returns an error unless name can be the new name of the file shown: a file
// name (see checkFileName) that is free in the destination as far as the plan saw, and
// that no other file of the batch goes to.
func (c conflictModal) checkNewName(name string) error {
	if err := checkFileName(name); err != nil {
		return err
	}
	if c.taken[name] {
		return fmt.Errorf("%s already exists in the destination", safeText(name))
	}
	if c.inBatch(name) {
		return fmt.Errorf("another file of this batch goes to %s", safeText(name))
	}
	return nil
}

// nameTaken reports whether something is at name in the destination, as far as the plan
// saw, or a file of the batch goes there.
func (c conflictModal) nameTaken(name string) bool {
	return c.taken[name] || c.inBatch(name)
}

// inBatch reports whether a file of the batch goes to name: a clean one, one decided, or
// one still asked about, which is at that name already.
func (c conflictModal) inBatch(name string) bool {
	for _, f := range c.clean {
		if f.Name == name {
			return true
		}
	}
	for _, it := range c.decided {
		if it.dstName() == name {
			return true
		}
	}
	for _, cf := range c.conflicts {
		if cf.Source.Name == name {
			return true
		}
	}
	return false
}

// isRealDir reports whether f is a directory itself, not a symlink to one.
func isRealDir(f file) bool { return f.IsDir && !f.IsSymlink }

// autoName is the first free name in the destination (see nameTaken) for a file named name,
// a directory if dir: "name (1).ext", "name (2).ext"..., counting on from a number the name
// already ends with, and keeping a directory's name whole and ".tar.gz" together.
func (c conflictModal) autoName(name string, dir bool) string {
	stem, ext := splitName(name, dir)
	start := 1
	if base, n, ok := numbered(stem); ok {
		stem, start = base, n+1
	}
	for n := start; ; n++ {
		suffix := fmt.Sprintf(" (%d)%s", n, ext)
		name := cutBytes(stem, maxNameBytes-len(suffix)) + suffix
		if !c.nameTaken(name) {
			return name
		}
	}
}

// maxExtBytes is the longest extension splitName takes for one: a longer one is more
// likely a part of the name after a dot, and the number goes at the end.
const maxExtBytes = 16

// splitName splits a file's name into its stem and its extension, dot included: none for a
// directory, a hidden file without another dot (".bashrc"), a name ending in a dot or one
// whose last dot is followed by more than maxExtBytes; ".tar.gz" and the like as one.
func splitName(name string, dir bool) (stem, ext string) {
	i := strings.LastIndexByte(name, '.')
	if dir || i <= 0 || i == len(name)-1 || len(name)-i > maxExtBytes {
		return name, ""
	}
	stem, ext = name[:i], name[i:]
	if j := strings.LastIndexByte(stem, '.'); j > 0 && strings.EqualFold(stem[j:], ".tar") {
		stem, ext = stem[:j], stem[j:]+ext
	}
	return stem, ext
}

// numbered splits a stem that ends in " (n)" into what comes before and n.
func numbered(stem string) (base string, n int, ok bool) {
	rest, found := strings.CutSuffix(stem, ")")
	i := strings.LastIndex(rest, " (")
	if !found || i < 0 || i+2 == len(rest) || len(rest)-i-2 > 6 {
		return stem, 0, false
	}
	for _, r := range rest[i+2:] {
		if r < '0' || r > '9' {
			return stem, 0, false
		}
		n = n*10 + int(r-'0')
	}
	return rest[:i], n, true
}

// cutBytes cuts s to at most n bytes, between two characters.
func cutBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	n = max(n, 0)
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

// The dialog's layout.

// conflictWide is the inner width from which the dialog puts the choices two to a line.
const conflictWide = 40

// conflictSideBySide is the inner width from which the dialog puts the source and the
// destination side by side, rather than one under the other.
const conflictSideBySide = 30

// conflictLabel is the width of the labels of the side-by-side table.
const conflictLabel = 5

// shown reports whether this dialog is the one to draw: only while it owns the keyboard,
// so that a question whose keys go to a dialog opened over it is not shown as if it could
// be answered. The topmost conflict dialog is the one on top then, as panesView draws the
// topmost pane view.
func (c conflictModal) shown(m *model) bool {
	n := len(m.modals)
	if n == 0 {
		return true // Not on the stack: drawn on its own, as tests do
	}
	_, top := m.modals[n-1].(conflictModal)
	return top
}

func (c conflictModal) paneView(m *model, width, height int) string {
	if !c.shown(m) || len(c.conflicts) == 0 {
		return ""
	}
	st := &m.styles
	box := st.conflictBox
	inner := max(width-box.GetHorizontalFrameSize(), 0)
	innerHeight := max(height-box.GetVerticalFrameSize(), 0)
	cf := c.conflicts[0]

	title := fmt.Sprintf("%s: conflict %d of %d", transferAction(c.move), c.total-len(c.conflicts)+1, c.total)
	head := []string{
		st.conflictTitle.Render(ansi.Truncate(title, inner, "…")),
		// In a window the name is a text of its own, as a pane draws it (bidi.go).
		lipgloss.NewStyle().Bold(true).Render(st.bidi.name(truncateMiddle(safeText(cf.Source.Name), inner))),
	}
	exists := "already exists in the destination"
	if cf.kind() == dirOnDir {
		exists = "folder exists in the destination"
	}
	head = append(head, st.secondary.Render(ansi.Truncate(exists, inner, "…")))

	table, short := c.table(m, cf, inner, true), c.table(m, cf, inner, false)
	body := c.choices(m, cf, inner)
	if c.renaming {
		body = c.renameField(m, cf, inner)
	}
	foot := c.footer(m, cf, inner)

	layouts := [][][]string{
		{head, {""}, table, {""}, body, {""}, foot},
		{head, table, body, foot},
		{head, short, body, foot},
		{head[:2], body, foot}, // The title and the name
		{body, foot},
	}
	var lines []string
	for _, l := range layouts {
		lines = slices.Concat(l...)
		if len(lines) <= innerHeight {
			break
		}
	}
	lines = lines[:min(len(lines), innerHeight)]
	// Cut to the box given: on a tiny terminal the box's frame alone is larger.
	return lipgloss.NewStyle().MaxWidth(width).MaxHeight(height).Render(box.Width(width).Height(height).Render(strings.Join(lines, "\n")))
}

// conflictSide is what the dialog says about one side of a conflict.
type conflictSide struct {
	dir           string // Where it is, as a breadcrumb
	size, age     string
	time          time.Time // When it was last modified
	larger, newer bool
}

// sides describes the source and the destination of cf, each made safe to draw and cut to
// width cells where it could be long.
func (c conflictModal) sides(m *model, cf fileConflict, width int) (src, dst conflictSide) {
	now := m.now()
	describe := func(f file, dir string, src Source) conflictSide {
		home := m.home
		if !isLocal(src) {
			home = "" // "~" is the local home: another source's paths are its own
		}
		crumb, _ := breadcrumb(dir, home, width)
		age, _ := formatAge(f.ModTime, now)
		if age != "now" {
			age += " ago"
		}
		return conflictSide{dir: crumb, size: sideSize(f), age: age, time: f.ModTime}
	}
	src = describe(cf.Source, filepath.Dir(cf.Source.Path), c.src)
	dst = describe(cf.Existing, c.dest, c.dst)
	if sized(cf.Source) && sized(cf.Existing) {
		src.larger = cf.Source.Size > cf.Existing.Size
		dst.larger = cf.Existing.Size > cf.Source.Size
	}
	src.newer = cf.Source.ModTime.After(cf.Existing.ModTime)
	dst.newer = cf.Existing.ModTime.After(cf.Source.ModTime)
	return src, dst
}

// sized reports whether f's size says how much it holds: a file's does, a folder's or a
// symlink's does not.
func sized(f file) bool { return !f.IsDir && !f.IsSymlink }

// sideSize is the size cell of one side: the size of a file, or what it is otherwise.
func sideSize(f file) string {
	switch {
	case f.IsSymlink:
		return "symlink"
	case f.IsDir:
		return "folder"
	}
	return formatBytes(f.Size)
}

// table compares the two sides of cf in width cells: in two columns when the dialog is
// wide enough, one under the other otherwise. Unless full, it leaves out where the two
// sides are and their dates, for a short dialog.
func (c conflictModal) table(m *model, cf fileConflict, width int, full bool) []string {
	st := &m.styles
	bold := lipgloss.NewStyle().Bold(true)
	mark := func(text string, better bool, word string, w int) string {
		if !better {
			return ansi.Truncate(text, w, "…")
		}
		return st.conflictBetter.Render(ansi.Truncate(text+" "+word, w, "…"))
	}
	if width >= conflictSideBySide {
		col := max((width-conflictLabel-1)/2, 0)
		src, dst := c.sides(m, cf, col)
		row := func(label, a, b string) string {
			return padRight(st.secondary.Render(label), conflictLabel) + padRight(ansi.Truncate(a, col, "…"), col) + " " + ansi.Truncate(b, col, "…")
		}
		lines := []string{row("", bold.Render("Source"), bold.Render("Destination"))}
		if full {
			// Each side's folder is a path of its own, marked a folder at a time once it is cut.
			lines = append(lines, row("In", st.bidi.path(ansi.Truncate(src.dir, col, "…")), st.bidi.path(ansi.Truncate(dst.dir, col, "…"))))
		}
		lines = append(lines,
			row("Size", mark(src.size, src.larger, "larger", col), mark(dst.size, dst.larger, "larger", col)),
			row("Age", mark(src.age, src.newer, "newer", col), mark(dst.age, dst.newer, "newer", col)),
		)
		if !full {
			return lines
		}
		if col >= ansi.StringWidth(conflictDate) {
			return append(lines, row("Date", src.time.Format(conflictDate), dst.time.Format(conflictDate)))
		}
		return append(lines, // The date, then the time under it
			row("Date", src.time.Format(conflictDay), dst.time.Format(conflictDay)),
			row("", src.time.Format(conflictClock), dst.time.Format(conflictClock)))
	}
	const indent = "  "
	w := max(width-len(indent), 0)
	src, dst := c.sides(m, cf, w)
	side := func(name string, s conflictSide) []string {
		lines := []string{bold.Render(ansi.Truncate(name, width, "…"))}
		if full {
			lines = append(lines, indent+st.bidi.path(ansi.Truncate(s.dir, w, "…")))
		}
		lines = append(lines, indent+mark(s.size, s.larger, "larger", w), indent+mark(s.age, s.newer, "newer", w))
		if full {
			lines = append(lines, indent+ansi.Truncate(s.time.Format(conflictDate), w, "…"))
		}
		return lines
	}
	return slices.Concat(side("Source", src), side("Destination", dst))
}

// The layouts of a date in the dialog: in full, and the day and the time apart.
const (
	conflictDate  = "2006-01-02 15:04"
	conflictDay   = "2006-01-02"
	conflictClock = "15:04"
)

// choice is an answer the dialog offers, by its key.
type choice struct {
	key, label string
}

// choicesFor lists the answers to cf, worded for cf's kind and for all the remaining
// conflicts when the box is ticked.
func (c conflictModal) choicesFor(cf fileConflict) []choice {
	all := c.all && len(c.conflicts) > 1
	var list []choice
	if cf.offers(chooseOverwrite) {
		label := "Overwrite"
		switch {
		case cf.kind() == dirOnDir && all:
			label = "Merge all folders"
		case cf.kind() == dirOnDir:
			label = "Merge"
		case all:
			label = "Overwrite all files"
		}
		list = append(list, choice{"o", label})
	}
	skip, rename := "Skip", "Rename…"
	if all {
		skip, rename = "Skip all", "Rename all"
	}
	list = append(list, choice{"s", skip}, choice{"r", rename})
	if cf.offers(chooseOlder) {
		label := "Overwrite if older"
		if all {
			label = "Overwrite all older"
		}
		list = append(list, choice{"u", label})
	}
	return list
}

// choices draws the answers to cf, two to a line in a wide dialog.
func (c conflictModal) choices(m *model, cf fileConflict, width int) []string {
	st := &m.styles
	list := c.choicesFor(cf)
	cell := func(ch choice, w int) string {
		return ansi.Truncate(st.hintKey.Render(ch.key)+" "+ch.label, w, "…")
	}
	var lines []string
	if width < conflictWide {
		for _, ch := range list {
			lines = append(lines, cell(ch, width))
		}
		return lines
	}
	col := width / 2
	for i := 0; i < len(list); i += 2 {
		line := padRight(cell(list[i], col), col)
		if i+1 < len(list) {
			line += cell(list[i+1], width-col)
		}
		lines = append(lines, line)
	}
	return lines
}

// renameField draws the field the new name is typed in, and why the last one was refused.
func (c conflictModal) renameField(m *model, cf fileConflict, width int) []string {
	st := &m.styles
	c.input.SetStyles(st.input)
	field := max(width-st.inputPrompt.GetHorizontalFrameSize(), 0)
	c.input.SetWidth(max(field-ansi.StringWidth(c.input.Prompt)-1, 1))
	// The line is Twin's, the name in it a text of its own.
	const label, colon = "New name for ", ":"
	asked := label + safeText(cf.Source.Name) + colon
	cut := ansi.Truncate(asked, width, "…")
	lines := []string{
		st.bidi.inside(cut, label, colon, cut == asked, st.bidi.name),
		// Cut rather than wrapped, so that the field is one line however narrow.
		st.inputPrompt.Render(padRight(ansi.Truncate(st.bidi.input(c.input, fieldBox), field, ""), field)),
		st.secondary.Render(ansi.Truncate("Enter renames, Esc goes back", width, "…")),
	}
	if c.err != "" {
		for _, l := range calculateWrappedLines(safeText(c.err), width) {
			lines = append(lines, st.conflictError.Render(strings.TrimRight(l, " ")))
		}
	} else if c.renameNote != "" {
		for _, l := range calculateWrappedLines(c.renameNote, width) {
			lines = append(lines, st.note.Render(strings.TrimRight(l, " ")))
		}
	}
	return lines
}

// footer draws the "apply to all" box, how to cancel, and the note about the last answer.
func (c conflictModal) footer(m *model, cf fileConflict, width int) []string {
	st := &m.styles
	var lines []string
	if left := len(c.conflicts); left > 1 && !c.renaming {
		box := "[ ]"
		if c.all {
			box = "[x]"
		}
		// The longest wording that fits.
		texts := []string{
			fmt.Sprintf(" Apply to all %d remaining (Tab)", left),
			fmt.Sprintf(" Apply to all %d (Tab)", left),
			fmt.Sprintf(" All %d (Tab)", left),
		}
		text := texts[len(texts)-1]
		for _, t := range texts {
			if ansi.StringWidth(box+t) <= width {
				text = t
				break
			}
		}
		lines = append(lines, ansi.Truncate(st.hintKey.Render(box)+text, width, "…"))
	}
	if !c.renaming {
		lines = append(lines, st.secondary.Render(ansi.Truncate("Esc cancels the whole "+strings.ToLower(transferAction(c.move)), width, "…")))
	}
	note := c.note
	if note == "" && cf.kind() == typeClash && !c.renaming {
		note = cf.whyNot(chooseOverwrite)
	}
	if note != "" {
		for _, l := range calculateWrappedLines(safeText(note), width) {
			lines = append(lines, st.note.Render(strings.TrimRight(l, " ")))
		}
	}
	return lines
}

// statusView says in the status bar what the dialog asks, for a terminal too small to
// show the dialog whole.
func (c conflictModal) statusView(m *model) string {
	if len(c.conflicts) == 0 {
		return ""
	}
	cf := c.conflicts[0]
	// The name is a text of its own in Twin's line, cut before it is marked.
	name := m.styles.bidi.name(truncateMiddle(safeText(cf.Source.Name), 32))
	width := max(m.width-m.styles.conflict.GetHorizontalFrameSize(), 0)
	var text string
	if c.renaming {
		text = fmt.Sprintf("New name for %s: Enter renames, Esc goes back", name)
	} else {
		var keys, letters []string
		for _, ch := range c.choicesFor(cf) {
			keys = append(keys, ch.key+" "+strings.ToLower(strings.TrimSuffix(ch.label, "…")))
			letters = append(letters, ch.key)
		}
		text = fmt.Sprintf("%s exists: %s; Esc cancels", name, strings.Join(keys, ", "))
		if ansi.StringWidth(text) > width { // The keys first, where the name would push them out
			text = fmt.Sprintf("%s/Esc: %s exists", strings.Join(letters, "/"), name)
		}
	}
	return m.styles.conflict.Render(ansi.Truncate(text, width, "…"))
}
