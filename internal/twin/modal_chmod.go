package twin

import (
	"fmt"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// chmodModal is the Permissions dialog, in place of the active pane: the targets' mode as
// a grid of check boxes (read, write and execute for the owner, the group and others, then
// setuid, setgid and sticky) and in octal. Each box sets its bit, clears it, or leaves it
// as each entry has it ([-]): a box is [-] when the targets differ on it. Only the boxes
// changed here are applied (modeGrid.diff), so a bit changed on disk since the listing is
// not put back. Typing four octal digits fills the grid; three fill the permissions and
// leave the special row at [-].
//
// Recursive (r, when a target is a folder) changes everything inside the folders too,
// with one grid for the folders and one for the files (Tab), both starting at [-]: so
// "x for folders only" (chmod's +X) is the folders' grid with x set. Enter starts the job
// (chmodJob); Esc closes. Nothing is read from the disk here: the grid starts from the
// listing, and the job changes each entry from the mode it finds.
type chmodModal struct {
	src   Source
	dir   string
	dirID fileID
	files []file
	// grids: [gridFiles] is the targets' grid while not recursive, the files' one while
	// recursive; [gridDirs] the folders' one.
	grids      [2]modeGrid
	initial    modeGrid // The targets' mode, for the grid when recursive is turned off
	recursive  bool
	canRecurse bool
	tab        int // The grid shown while recursive
	row, col   int // The box under the cursor: rows owner, group, others, special
	octal      string
}

// The grids of a chmodModal.
const (
	gridFiles = 0
	gridDirs  = 1
)

// bitState is a box of the grid.
type bitState uint8

const (
	bitKeep  bitState = iota // [-] each entry keeps its own
	bitSet                   // [x]
	bitClear                 // [ ]
)

// chmodBits are the bits of the grid's boxes, row by row.
var chmodBits = [12]uint32{0o400, 0o200, 0o100, 0o40, 0o20, 0o10, 0o4, 0o2, 0o1, 0o4000, 0o2000, 0o1000}

// modeGrid is the boxes of the grid, in the order of chmodBits.
type modeGrid [12]bitState

// gridOf is the grid of files' modes: a bit all of them have is set, one none has is
// clear, and one they differ on is left as each has it.
func gridOf(files []file) modeGrid {
	var g modeGrid
	for i, bit := range chmodBits {
		on, off := 0, 0
		for _, f := range files {
			if unixMode(f.Mode)&bit != 0 {
				on++
			} else {
				off++
			}
		}
		switch {
		case off == 0:
			g[i] = bitSet
		case on == 0:
			g[i] = bitClear
		}
	}
	return g
}

// gridOfOctal is the grid that sets mode exactly; without special (three digits typed),
// setuid, setgid and sticky stay as each entry has them, as GNU chmod keeps a folder's
// setuid and setgid on "chmod 755".
func gridOfOctal(mode uint32, special bool) modeGrid {
	var g modeGrid
	for i, bit := range chmodBits {
		if i >= 9 && !special {
			continue
		}
		g[i] = bitClear
		if mode&bit != 0 {
			g[i] = bitSet
		}
	}
	return g
}

// diff is the change g asks for against from, the grid it started as: only the boxes the
// user changed, to set or to clear. So a bit another program changed since the listing
// is left as it is now, unless its box was changed here.
func (g modeGrid) diff(from modeGrid) modeBits {
	var b modeBits
	for i, bit := range chmodBits {
		if g[i] == from[i] {
			continue
		}
		switch g[i] {
		case bitSet:
			b.set |= bit
		case bitClear:
			b.clear |= bit
		}
	}
	return b
}

// bits is the change g makes.
func (g modeGrid) bits() modeBits {
	var b modeBits
	for i, bit := range chmodBits {
		switch g[i] {
		case bitSet:
			b.set |= bit
		case bitClear:
			b.clear |= bit
		}
	}
	return b
}

// octal spells the mode g sets, when it sets every bit one way ("0755"), or every
// permission bit one way and leaves the special ones alone ("755").
func (g modeGrid) octal() (string, bool) {
	b := g.bits()
	switch b.set | b.clear {
	case modeMask:
		return fmt.Sprintf("%04o", b.set), true
	case 0o777:
		return fmt.Sprintf("%03o", b.set), true
	}
	return "", false
}

// newChmodModal is the dialog for files, the targets of p.
func newChmodModal(p *pane, files []file) chmodModal {
	g := gridOf(files)
	return chmodModal{src: p.source, dir: p.path, dirID: p.dirID, files: files, initial: g,
		grids: [2]modeGrid{g, g}, canRecurse: canRecurse(files), tab: gridDirs}
}

// shown is the index of the grid on screen.
func (c chmodModal) shown() int {
	if !c.recursive {
		return gridFiles
	}
	return c.tab
}

// change is the chmod the dialog asks for: the boxes changed from where they started
// (the targets' modes, or all [-] when recursive).
func (c chmodModal) change() modeChange {
	if !c.recursive {
		b := c.grids[gridFiles].diff(c.initial)
		return modeChange{files: b, dirs: b}
	}
	var keep modeGrid
	return modeChange{files: c.grids[gridFiles].diff(keep), dirs: c.grids[gridDirs].diff(keep), recursive: true}
}

func (c chmodModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return c, nil
	}
	k := key.String()
	if len(k) == 1 && k[0] >= '0' && k[0] <= '7' {
		if len(c.octal) == 4 {
			c.octal = ""
		}
		c.octal += k
		if len(c.octal) >= 3 {
			var mode uint32
			_, _ = fmt.Sscanf(c.octal, "%o", &mode)                   // Octal digits only: it cannot fail
			c.grids[c.shown()] = gridOfOctal(mode, len(c.octal) == 4) // Three digits: the special row at [-]
		}
		return c, nil
	}
	if k == "backspace" {
		if c.octal != "" {
			c.octal = c.octal[:len(c.octal)-1]
		}
		return c, nil
	}
	c.octal = ""
	switch k {
	case "esc":
		return nil, nil
	case "up", "k":
		c.row = max(c.row-1, 0)
	case "down", "j":
		c.row = min(c.row+1, 3)
	case "left", "h":
		c.col = max(c.col-1, 0)
	case "right", "l":
		c.col = min(c.col+1, 2)
	case "space", "x":
		g := &c.grids[c.shown()]
		i := c.row*3 + c.col
		g[i] = [...]bitState{bitKeep: bitSet, bitSet: bitClear, bitClear: bitKeep}[g[i]]
	case "r":
		if !c.canRecurse {
			return c, m.notify("Recursive needs a folder among the targets")
		}
		c.recursive = !c.recursive
		if c.recursive { // Both grids start at "as it is": nothing changes until asked
			c.grids, c.tab = [2]modeGrid{}, gridDirs
		} else {
			c.grids = [2]modeGrid{c.initial, c.initial}
		}
	case "tab", "shift+tab":
		if c.recursive {
			c.tab = gridDirs + gridFiles - c.tab
		}
	case "enter":
		change := c.change()
		if change.none() {
			return nil, m.notify("Permissions: nothing to change")
		}
		return nil, tea.Batch(m.leftOutNote("Permissions"), m.startJob(chmodJob(c.src, c.dir, c.dirID, c.files, change)))
	}
	return c, nil
}

// box draws a box of the grid.
func (s bitState) box() string {
	return [...]string{bitKeep: "[-]", bitSet: "[x]", bitClear: "[ ]"}[s]
}

func (c chmodModal) paneView(m *model, width, height int) string {
	room := max(width-m.styles.popup.GetHorizontalFrameSize(), 0)
	var s strings.Builder
	// In a window the name after Twin's words is a text of its own (bidi.go).
	const label = "Permissions of "
	what := truncateMiddle(safeText(label+countItems(c.files)), room)
	s.WriteString(m.styles.bidi.inside(what, label, "", false, m.styles.bidi.name) + "\n\n")
	if c.recursive {
		tabs := [2]string{gridFiles: " Files ", gridDirs: " Folders "}
		tabs[c.tab] = m.styles.cursor.Render(tabs[c.tab])
		s.WriteString("For:" + tabs[gridDirs] + tabs[gridFiles] + "\n")
	}
	g := c.grids[c.shown()]
	cell := func(i int) string {
		text := fmt.Sprintf("%-7s", g[i].box())
		if i == c.row*3+c.col {
			return m.styles.cursor.Render(g[i].box()) + strings.Repeat(" ", 4)
		}
		return text
	}
	labels := [4]string{"Owner", "Group", "Others", "Special"}
	fmt.Fprintf(&s, "%-9s%-7s%-7s%s\n", "", "Read", "Write", "Exec")
	for r := range 4 {
		if r == 3 {
			fmt.Fprintf(&s, "%-9s%-7s%-7s%s\n", "", "Setuid", "Setgid", "Sticky")
		}
		s.WriteString(fmt.Sprintf("%-9s", labels[r]) + cell(r*3) + cell(r*3+1) + cell(r*3+2) + "\n")
	}
	octal, ok := g.octal()
	switch {
	case len(c.octal) == 4:
		octal = c.octal
	case c.octal != "":
		octal = c.octal + "_"
	case !ok:
		octal = "mixed"
	}
	fmt.Fprintf(&s, "\n%-9s%s\n", "Octal", octal)
	if c.canRecurse {
		box := bitClear
		if c.recursive {
			box = bitSet
		}
		s.WriteString(box.box() + " Recursive: all inside too\n")
	}
	s.WriteString(m.styles.secondary.Render("[x] set  [ ] clear  [-] as is") + "\n\n")
	hints := []string{"[Space] Toggle", "[0-7] Octal"}
	if c.canRecurse {
		hints = append(hints, "[r] Recursive")
	}
	if c.recursive {
		hints = append(hints, "[Tab] Folders/Files")
	}
	hints = append(hints, "[Enter] Apply", "[Esc] Cancel")
	s.WriteString(strings.Join(wrapHints(room, hints...), "\n"))
	return lipgloss.Place(width, height, lipgloss.Center, lipgloss.Center, m.styles.popup.Render(s.String()))
}

func (chmodModal) statusView(*model) string { return "" }
