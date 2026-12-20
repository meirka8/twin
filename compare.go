package main

import (
	"fmt"
	"maps"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

// Compare (Shift+F2) selects, in each pane, what the other pane's directory lacks or has
// older: the entries whose names only one side lists, and of the files both list, the
// newer one. It reads nothing from the disk: it compares the two listings the panes
// show, so it is instant and never blocks. It does not go into folders (sync-dirs will
// compare trees), and it does not read contents: two files of the same size whose times
// differ count as one newer than the other.
//
// Names are matched exactly, byte for byte, even on a filesystem that ignores case (FAT,
// exFAT, NTFS on a USB drive): there "Readme" and "README" are one file, which Compare
// takes for two, each only on its side.

// compareTolerance is how far apart two modification times may be and still count as the
// same: FAT keeps times to 2 seconds, so a file copied to a USB drive comes back up to 2
// seconds older or newer than it was.
const compareTolerance = 2 * time.Second

// compareReason is why Compare selects an entry.
type compareReason int8

const (
	compareOnly    compareReason = iota + 1 // The other side has no entry of that name
	compareNewer                            // Both have the file, and this one is newer
	compareDiffers                          // Both have it but differ, and neither is newer: sizes differ within the tolerance, a file against a folder, or a name the side lists twice
)

// compareListings compares two directories' listings by name, and returns for each side
// the names it selects, with why. ".." is never compared. Two folders of the same name
// are the same, whatever is in them; two files are the same when their sizes are equal
// and their times are within compareTolerance; otherwise the one with the later time is
// newer, or when the times are within the tolerance both differ. An entry that is a
// folder on one side and a file on the other differs on both. A name listed twice on a
// side (the trash may hold two items of one name) cannot be paired, so every entry of
// that name differs on both sides. It is pure: it reads only the listings.
//
// hourApart reports that there are newer files, and that every one of them has the size of
// the other side's and a time exactly an hour from it, within the tolerance: the mark of a
// FAT drive, which keeps local time, read on the other side of a daylight saving change.
// Compare does not make up for it (a real edit an hour later looks the same); it says so.
func compareListings(a, b []file) (aPicks, bPicks map[string]compareReason, hourApart bool) {
	aNames, bNames := byName(a), byName(b)
	aPicks, bPicks = make(map[string]compareReason), make(map[string]compareReason)
	newer, hour := 0, 0
	for name, as := range aNames {
		bs, both := bNames[name]
		if !both {
			aPicks[name] = compareOnly
			continue
		}
		if r, s := compareFiles(as, bs); r != 0 || s != 0 {
			if r != 0 {
				aPicks[name] = r
			}
			if s != 0 {
				bPicks[name] = s
			}
			if r == compareNewer || s == compareNewer {
				newer++
				if anHourApart(as[0], bs[0]) {
					hour++
				}
			}
		}
	}
	for name := range bNames {
		if _, both := aNames[name]; !both {
			bPicks[name] = compareOnly
		}
	}
	return aPicks, bPicks, newer > 0 && hour == newer
}

// anHourApart reports whether two files have one size and times an hour apart, within
// compareTolerance; see compareListings.
func anHourApart(a, b file) bool {
	d := a.ModTime.Sub(b.ModTime).Abs() - time.Hour
	return a.Size == b.Size && d.Abs() <= compareTolerance
}

// byName groups a listing's entries by name, ".." left out.
func byName(files []file) map[string][]file {
	names := make(map[string][]file, len(files))
	for _, f := range files {
		if !f.IsParent {
			names[f.Name] = append(names[f.Name], f)
		}
	}
	return names
}

// compareFiles compares the entries of one name on the two sides, and returns why each
// side is selected, 0 for not selected; see compareListings.
func compareFiles(as, bs []file) (compareReason, compareReason) {
	if len(as) != 1 || len(bs) != 1 {
		return compareDiffers, compareDiffers
	}
	a, b := as[0], bs[0]
	switch {
	case a.IsDir != b.IsDir:
		return compareDiffers, compareDiffers
	case a.IsDir:
		return 0, 0 // No recursion: two folders of one name are taken as the same
	}
	switch d := a.ModTime.Sub(b.ModTime); {
	case d > compareTolerance:
		return compareNewer, 0
	case d < -compareTolerance:
		return 0, compareNewer
	case a.Size != b.Size:
		return compareDiffers, compareDiffers
	}
	return 0, 0
}

// compareCount is what Compare selected in a pane, by reason, and how many entries it
// would have selected that the pane hides (filtered out, or hidden files).
type compareCount struct {
	newer, differs, only int
	hidden               int
	causes               map[hideCause]bool
}

func (c compareCount) selected() int { return c.newer + c.differs + c.only }

// String says what Compare selected in a pane: "3 newer, 2 only here", "nothing".
func (c compareCount) String() string {
	var parts []string
	if c.newer > 0 {
		parts = append(parts, fmt.Sprintf("%d newer", c.newer))
	}
	if c.differs > 0 {
		parts = append(parts, fmt.Sprintf("%d different", c.differs))
	}
	if c.only > 0 {
		parts = append(parts, fmt.Sprintf("%d only here", c.only))
	}
	if len(parts) == 0 {
		return "nothing"
	}
	return strings.Join(parts, ", ")
}

// selectCompared replaces the pane's selection with the entries of picks that it shows,
// and counts them; the ones it hides are counted, never selected. ".." never is. The
// selection is a new map, since an older model may share the old one.
func (p *pane) selectCompared(picks map[string]compareReason) compareCount {
	c := compareCount{causes: make(map[hideCause]bool)}
	sel := make(map[string]fileID)
	hide := p.hider()
	for _, f := range p.all {
		r, ok := picks[f.Name]
		if !ok || f.IsParent {
			continue
		}
		if why := hide(&f); why != shown {
			c.hidden++
			c.causes[why] = true
			continue
		}
		sel[f.Path] = f.ID
		switch r {
		case compareNewer:
			c.newer++
		case compareDiffers:
			c.differs++
		case compareOnly:
			c.only++
		}
	}
	p.selected = sel
	p.selectionLost = false // The user chose this selection
	return c
}

// hourNote ends the notice of a Compare whose newer files are all an hour apart from the
// other side's; see compareListings.
const hourNote = " · all newer by exactly 1 hour: a FAT drive across a DST change?"

// compareNote is the notice of a Compare whose counts are left and right: "Left: 3 newer,
// 2 only here · Right: 1 newer, 4 only here", and how many entries that differ the panes
// hide: "· not selected: 2 different entries hidden by the filter (Esc clears it)".
func compareNote(left, right compareCount) string {
	var note string
	if left.selected()+right.selected() == 0 {
		note = "No differences (folders compared by name only)"
		if left.hidden+right.hidden > 0 {
			note = "No differences shown"
		}
	} else {
		note = "Left: " + left.String() + " · Right: " + right.String()
	}
	if n := left.hidden + right.hidden; n > 0 {
		causes := maps.Clone(left.causes)
		maps.Copy(causes, right.causes)
		what := "1 different entry"
		if n > 1 {
			what = fmt.Sprintf("%d different entries", n)
		}
		note += fmt.Sprintf(" · not selected: %s hidden %s", what, hiddenWhy(causes))
	}
	return note
}

// compareTitle names Compare in its messages.
const compareTitle = "Compare"

// errCompareSource is Compare's refusal of a pane on a source whose paths are not local.
// The action's name is an argument, as in localOnly, since a literal error string may not
// start with a capital (staticcheck ST1005).
var errCompareSource = fmt.Errorf("%s works on the local filesystem only", compareTitle)

// compareSource reports whether Compare can work on src: the local filesystem, or a
// source of local paths (the trash, search results). Compare only reads the listings, but
// it selects entries for copy and move to act on.
func compareSource(src Source) bool {
	if isLocal(src) {
		return true
	}
	_, ok := src.(localBacked)
	return ok
}

// compareDirs is the run function of Compare: it drops the selections of both panes and
// selects in each what differs from the other, then says what it selected. Every refusal
// leaves both selections as they were: a pane on another source; a pane with no listing
// yet, or still reading one, rather than compare a listing about to change; a listing
// that missed entries, which would show what it missed as only on the other side; and
// one directory in both panes.
func (m *model) compareDirs() tea.Cmd {
	l, r := &m.leftPane, &m.rightPane
	if !compareSource(l.source) || !compareSource(r.source) {
		return m.reportError(errCompareSource)
	}
	if l.pending != 0 || r.pending != 0 || l.shownSeq < 0 || r.shownSeq < 0 {
		return m.notify("A pane is still being read; compare again in a moment")
	}
	for _, p := range m.panes() {
		if !p.complete {
			again := "read it again"
			if k := m.keyOf("reread"); k != "" {
				again = "reload it with " + keyLabel(k)
			}
			return m.reportError(fmt.Errorf("%s: %s could not be read in full (see the log); %s and compare again", compareTitle, safeText(p.path), again))
		}
	}
	if l.source == r.source && (l.path == r.path || l.dirID.same(r.dirID)) {
		return m.notify("Both panes show the same directory")
	}
	lp, rp, hourApart := compareListings(l.all, r.all)
	left, right := l.selectCompared(lp), r.selectCompared(rp)
	note := compareNote(left, right)
	if hourApart && left.newer+right.newer > 0 {
		note += hourNote
	}
	return m.notify(note)
}
