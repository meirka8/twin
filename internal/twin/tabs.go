package twin

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// Tabs, as in Total Commander: each side of the screen holds one or more tabs, each a pane
// of its own (directory, cursor, selection, sort, filter, history). m.leftPane and
// m.rightPane are always the tab each side shows; the others wait in m.tabs as saved pane
// values, and switching saves the shown pane into its slot and puts the other one in its
// place. Ctrl+T opens a tab on the directory shown, Ctrl+W closes one (never the last),
// Ctrl+Tab and Ctrl+Shift+Tab, or Alt+PgDn and Alt+PgUp where the terminal cannot tell
// Ctrl+Tab from Tab, go round them.
//
// Every pane has an id of its own, never given again, and every result names the pane it is
// for (see directoryLoadedMsg). What reaches a hidden tab:
//
//   - its directory listings: a navigation it asked for before it was hidden still takes it
//     there (directoryLoadedMsg.apply installs it in the saved pane, without git or watch);
//   - nothing else. Git statuses, sorts, watcher timers and the reloads after a job are for
//     the panes shown (m.panes()); a hidden tab drops them and is read again when it is shown
//     (showTab), which also climbs out of a directory that went away meanwhile.
//
// So the watcher only ever watches the two directories on screen.

// The sides of the screen, the index of a side's tabs in m.tabs.
const (
	sideLeft  = 0
	sideRight = 1
)

// tabSet is the tabs of a side. saved holds every tab, in order, as pane values, nil while
// the side has a single tab; saved[current] is out of date while it is shown, the live one
// being m.leftPane or m.rightPane. Like the model, a tabSet is a value: change a copy of
// saved, never the slice an older model may share.
type tabSet struct {
	saved   []pane
	current int
}

// count is how many tabs the side has.
func (t tabSet) count() int { return max(len(t.saved), 1) }

// sidePane is the pane side s shows.
func (m *model) sidePane(s int) *pane {
	if s == sideRight {
		return &m.rightPane
	}
	return &m.leftPane
}

// activeSide is the side of the active pane.
func (m *model) activeSide() int {
	if m.rightPane.active {
		return sideRight
	}
	return sideLeft
}

// hiddenTabs returns the tabs not shown, for changing them: the slices are copied first, so
// an older model keeps its own.
func (m *model) hiddenTabs() []*pane {
	var hidden []*pane
	for s := range m.tabs {
		t := &m.tabs[s]
		if len(t.saved) < 2 {
			continue
		}
		t.saved = slices.Clone(t.saved)
		for i := range t.saved {
			if i != t.current {
				hidden = append(hidden, &t.saved[i])
			}
		}
	}
	return hidden
}

// everyPane returns every pane, the two shown first, then the hidden tabs: for what applies
// to all of them alike, such as the config's order or listing mode.
func (m *model) everyPane() []*pane {
	shown := m.panes()
	return append(shown[:], m.hiddenTabs()...)
}

// isShown reports whether p is one of the two panes on screen.
func (m *model) isShown(p *pane) bool {
	return p == &m.leftPane || p == &m.rightPane
}

// hiddenTab returns the hidden tab with id, for changing it, nil if there is none. Only the
// side it is on has its slice copied.
func (m *model) hiddenTab(id int) *pane {
	for s := range m.tabs {
		t := &m.tabs[s]
		for i, p := range t.saved {
			if i != t.current && p.id == id {
				t.saved = slices.Clone(t.saved)
				return &t.saved[i]
			}
		}
	}
	return nil
}

// newPaneID returns an id no pane has had: a result for a closed tab never reaches a new one.
func (m *model) newPaneID() int {
	for _, p := range m.everyPane() {
		m.lastPaneID = max(m.lastPaneID, p.id)
	}
	m.lastPaneID++
	return m.lastPaneID
}

// duplicate returns a new pane, numbered id, on p's directory with p's listing, cursor,
// order, hidden files, mode and history, but without its selection, quick search or filter:
// a new tab there, shown at once and read again only if p was never read.
func (p pane) duplicate(id int) pane {
	d := newPane(id, p.source, p.path)
	d.all, d.files, d.cursor, d.viewportY = p.all, p.files, p.cursor, p.viewportY
	d.width, d.height, d.active, d.mode = p.width, p.height, p.active, p.mode
	d.sort, d.hideHidden, d.dirID, d.back, d.history = p.sort, p.hideHidden, p.dirID, p.back, p.history
	d.git, d.gitMarks, d.gitRoot, d.gitAsked = p.git, p.gitMarks, p.gitRoot, p.gitAsked
	d.heads = p.heads // Replaced whole, never changed: the map can be shared
	d.free, d.freeKnown, d.complete = p.free, p.freeKnown, p.complete
	d.sizing.sizes = maps.Clone(p.sizing.sizes) // The sizes counted, not a count under way
	maps.DeleteFunc(d.sizing.sizes, func(_ string, ds dirSize) bool {
		return ds.state == sizeQueued || ds.state == sizeCounting
	})
	if p.shownSeq >= 0 {
		d.shownSeq = 0 // Shows a listing, which any later one of its own supersedes
	}
	if p.filter.Value() != "" {
		d.files = d.visible(d.all) // p's filter stays with p
		d.cursor = 0
	}
	d.countItems()
	d.cursor = clampIndex(d.cursor, len(d.files))
	d.followCursor()
	return d
}

// hide is called on a pane that goes out of sight, as a tab hidden or closed: what a key
// was in the middle of (the quick search, a Shift range, typing the filter) ends, and the
// watcher's burst is dropped. The tab is marked stale, to be read again when it is shown
// (see showTab and directoryLoadedMsg.apply). Work a pane runs on its own while shown stops
// here too: a folder-size count under way or queued is dropped (Space counts it again),
// and the sizes already counted stay.
func (p *pane) hide() {
	p.endTyping()
	p.filter.Blur()
	p.watch = watchBurst{}
	p.sizing.stop() // A hidden pane counts nothing: its slices would report to no one
	p.stale = true
}

// install makes next the pane side s shows, in the place and with the focus of the one there.
func (m *model) install(s int, next pane) {
	cur := m.sidePane(s)
	next.width, next.height, next.active = cur.width, cur.height, cur.active
	next.followCursor()
	*cur = next
}

// showTab shows tab i of side s, saving the one shown in its slot. With reload, the tab is
// read again, unless a listing it asked for is still on its way (if that one fails, apply
// reads it then): what it shows is as old as when it was hidden, and its directory may be
// gone.
func (m *model) showTab(s, i int, reload bool) tea.Cmd {
	t := m.tabs[s]
	if i == t.current || i < 0 || i >= len(t.saved) {
		return nil
	}
	saved := slices.Clone(t.saved)
	cur := m.sidePane(s)
	cur.hide()
	saved[t.current] = *cur
	m.tabs[s] = tabSet{saved: saved, current: i}
	m.install(s, saved[i])
	return m.shownCmd(s, reload)
}

// shownCmd is what showing a tab on side s starts: the reload (see showTab), and the
// watcher's new directories.
func (m *model) shownCmd(s int, reload bool) tea.Cmd {
	m.closeStaleFilters() // A filter being typed in the tab hidden
	var cmds []tea.Cmd
	if p := m.sidePane(s); reload && p.pending == 0 {
		cmds = append(cmds, p.refreshCmd(""))
	}
	return tea.Batch(append(cmds, m.retargetWatch())...)
}

// The run functions of the tab actions, on the active pane's side.

// swapPanes is swap_panes: the two sides trade their panes, each with its tabs, history,
// selection and cursor, and the keyboard stays with the pane it was on, now on the other
// side. Nothing is read: the directories shown are the same, so the watcher keeps them.
// The sizes are laid out again, since the right side may be a cell wider.
func (m *model) swapPanes() tea.Cmd {
	m.leftPane, m.rightPane = m.rightPane, m.leftPane
	m.tabs[sideLeft], m.tabs[sideRight] = m.tabs[sideRight], m.tabs[sideLeft]
	m.lastClick = clickMemo{} // A click before is on the other pane now
	m.relayout()
	return nil
}

// newTab opens a tab after the last one on the active pane's directory, and shows it.
func (m *model) newTab() tea.Cmd {
	s := m.activeSide()
	cur := m.sidePane(s)
	t := m.tabs[s]
	saved := slices.Clone(t.saved)
	if saved == nil {
		saved = []pane{*cur}
	}
	tab := cur.duplicate(m.newPaneID())
	m.tabs[s] = tabSet{saved: append(saved, tab), current: t.current}
	cmd := m.showTab(s, len(saved), false)
	if p := m.sidePane(s); p.shownSeq < 0 { // Nothing to copy yet: the tab reads its own
		cmd = tea.Batch(cmd, p.reloadCmd(""))
	} else {
		// Its own heads: the original's may still be on their way, to a tab now hidden.
		cmd = tea.Batch(cmd, m.headsCmd(p))
	}
	return cmd
}

// closeTab closes the active pane's tab and shows the one after it, or the one before when
// it was the last. The last tab of a side is never closed (see hasTabs).
func (m *model) closeTab() tea.Cmd {
	s := m.activeSide()
	t := m.tabs[s]
	if len(t.saved) < 2 {
		return nil
	}
	m.sidePane(s).hide() // Closed
	saved := slices.Delete(slices.Clone(t.saved), t.current, t.current+1)
	next := min(t.current, len(saved)-1)
	m.install(s, saved[next])
	if len(saved) == 1 {
		saved = nil
	}
	m.tabs[s] = tabSet{saved: saved, current: next}
	return m.shownCmd(s, true)
}

// cycleTab shows the active pane's tab step places on, round the end.
func (m *model) cycleTab(step int) tea.Cmd {
	s := m.activeSide()
	t := m.tabs[s]
	n := t.count()
	return m.showTab(s, ((t.current+step)%n+n)%n, true)
}

// hasTabs: the active pane has a tab to close or go to.
func hasTabs(m *model) bool { return m.tabs[m.activeSide()].count() > 1 }

// tabStrip is what a pane header shows of its side's tabs: a label per tab, and the one
// shown. A side with one tab has none.
type tabStrip struct {
	labels  []string
	current int
	// searches says which tabs are on a search's results, whose label is the folder
	// searched and then what was looked for.
	searches []bool
}

// tabStrip returns the strip of side s, empty with a single tab.
func (m *model) tabStrip(s int) tabStrip {
	t := m.tabs[s]
	if len(t.saved) < 2 {
		return tabStrip{}
	}
	labels, searches := make([]string, len(t.saved)), make([]bool, len(t.saved))
	for i, p := range t.saved {
		if i == t.current {
			p = *m.sidePane(s)
		}
		labels[i] = tabLabel(p, m.home)
		found, ok := p.source.(*searchSource)
		searches[i] = ok && p.path == found.top
	}
	return tabStrip{labels: labels, current: t.current, searches: searches}
}

// maxTabLabel is the most cells of a directory's name a tab's label shows; a longer one is
// cut in the middle.
const maxTabLabel = 16

// tabLabel names a tab after its directory, as drawn: its last name, "~" for the home, "/"
// for the root.
func tabLabel(p pane, home string) string {
	name := filepath.Base(p.path)
	if s, ok := p.source.(*searchSource); ok && p.path == s.top {
		name = filepath.Base(s.folder) + s.what // "work: find *.go", the pattern whole
	}
	switch {
	case isLocal(p.source) && home != "" && p.path == home:
		name = "~"
	case p.path == "":
		name = "?"
	}
	return truncateMiddle(safeText(name), maxTabLabel)
}

// The levels of a tab strip, from the widest: numbers with names, names cut short, numbers
// alone, the tab shown of how many ("2/5"). A header too narrow for the last has no strip
// (see header).
const (
	stripFull = iota
	stripShort
	stripNumbers
	stripCount
	stripLevels
)

// shortTabLabel is the most cells of a name a tab's label keeps at stripShort.
const shortTabLabel = 6

// spans are the strip drawn at level, with the tabs separated by "│" ("|" in ASCII) and the
// shown one in tabCurrent, then a "─" ("-") before the path that follows it.
func (t tabStrip) spans(st *styles, ascii bool, level int) []span {
	bar, dash := "│", "─"
	if ascii {
		bar, dash = "|", "-"
	}
	if level == stripCount {
		return []span{{text: fmt.Sprintf("%d/%d", t.current+1, len(t.labels)), style: st.tabCurrent}, {text: dash, style: st.borderNote}}
	}
	var out []span
	for i, label := range t.labels {
		if i > 0 && level != stripNumbers {
			out = append(out, span{text: bar, style: st.borderNote})
		}
		number := strconv.Itoa(i + 1)
		switch level {
		case stripFull:
		case stripShort:
			label = truncateMiddle(label, shortTabLabel)
		default:
			label = ""
		}
		style := st.tabOther
		if i == t.current {
			style = st.tabCurrent
		}
		if label == "" {
			out = append(out, span{text: number, style: style, part: headerTab, tab: i})
			continue
		}
		// In a window the label alone is a text, its number outside: a folder's name, and
		// for a search's tab the folder's before what was looked for (": find …"). Which
		// of the two a tab is, its pane says: a folder's own name may hold ": ".
		name := label
		if i < len(t.searches) && t.searches[i] {
			name, _, _ = strings.Cut(label, ": ")
		}
		drawn := number + " " + st.bidi.name(name) + label[len(name):]
		out = append(out, span{text: number + " " + label, style: style, part: headerTab, tab: i}.as(drawn))
	}
	return append(out, span{text: dash, style: st.borderNote})
}

// The tabs in the state file (see state.go), saved when Twin quits and restored when it
// starts: each side's local directories with their order and filter, and the tab shown.

// savedTabs is both sides' tabs.
type savedTabs struct {
	Left  savedSide `json:"left"`
	Right savedSide `json:"right"`
}

// savedSide is a side's tabs, in order, and the index of the one shown.
type savedSide struct {
	Tabs    []savedTab `json:"tabs"`
	Current int        `json:"current"`
}

// savedTab is a tab: its directory, its order (see sortSpec; Sort is one of sortKeyNames)
// and its quick filter. Only the parts of the order the user changed from the config's
// [panes] are saved; the others follow the config, also when it changes between sessions.
type savedTab struct {
	Dir       string `json:"dir"`
	Sort      string `json:"sort,omitempty"`
	Reverse   *bool  `json:"reverse,omitempty"`
	DirsFirst *bool  `json:"dirs_first,omitempty"`
	Natural   *bool  `json:"natural,omitempty"`
	Filter    string `json:"filter,omitempty"`
}

// spec is the tab's order: base (the config's), with what the tab says; an unknown key is
// by name.
func (t savedTab) spec(base sortSpec) sortSpec {
	s := base
	if t.Sort != "" {
		s.key = sortName
		if i := slices.Index(sortKeyNames[:], t.Sort); i >= 0 {
			s.key = sortKey(i)
		}
	}
	for _, f := range []struct {
		set *bool
		to  *bool
	}{{t.Reverse, &s.reverse}, {t.DirsFirst, &s.dirsFirst}, {t.Natural, &s.natural}} {
		if f.set != nil {
			*f.to = *f.set
		}
	}
	return s
}

// savedTabOf is what the state keeps of p, with the parts of its order that differ from
// base (the config's); ok is false for a pane on another source than the local filesystem,
// which a new session cannot reopen.
func savedTabOf(p pane, base sortSpec) (_ savedTab, ok bool) {
	if !isLocal(p.source) {
		return savedTab{}, false
	}
	t := savedTab{Dir: p.path, Filter: p.filter.Value()}
	if p.sort.key != base.key {
		t.Sort = sortKeyNames[p.sort.key]
	}
	differs := func(v, b bool) *bool {
		if v == b {
			return nil
		}
		return &v
	}
	t.Reverse = differs(p.sort.reverse, base.reverse)
	t.DirsFirst = differs(p.sort.dirsFirst, base.dirsFirst)
	t.Natural = differs(p.sort.natural, base.natural)
	return t, true
}

// savedTabs returns the tabs to save, those of other sources left out.
func (m *model) savedTabs() *savedTabs {
	var sides [2]savedSide
	base := m.cfg.Panes.spec()
	for s := range m.tabs {
		t := m.tabs[s]
		panes := t.saved
		if len(panes) < 2 {
			panes, t.current = []pane{{}}, 0
		}
		for i, p := range panes {
			if i == t.current {
				p = *m.sidePane(s)
			}
			tab, ok := savedTabOf(p, base)
			if !ok {
				continue
			}
			if i <= t.current {
				sides[s].Current = len(sides[s].Tabs)
			}
			sides[s].Tabs = append(sides[s].Tabs, tab)
		}
	}
	return &savedTabs{Left: sides[sideLeft], Right: sides[sideRight]}
}

// restoreSide is the tabs a side starts with, from what was saved: those whose directory is
// gone (isDir false) are left out, and the one shown moves to the nearest kept tab before
// it. first, if given, is the directory of the first tab (the left side starts in the
// working directory): when the first tab saved is elsewhere, a new one on first comes
// before the saved ones. With no tab left, the side has one on fallback.
func restoreSide(side savedSide, first, fallback string, isDir func(string) bool) (tabs []savedTab, current int) {
	saved, shown := side.Tabs, side.Current
	if first != "" && (len(saved) == 0 || saved[0].Dir != first) {
		saved, shown = append([]savedTab{{Dir: first}}, saved...), shown+1
	}
	for i, t := range saved {
		if (i > 0 || first == "") && (t.Dir == "" || !filepath.IsAbs(t.Dir) || !isDir(t.Dir)) {
			continue
		}
		if i <= shown {
			current = len(tabs)
		}
		tabs = append(tabs, t)
	}
	if len(tabs) == 0 {
		dir := first
		if dir == "" {
			dir = fallback
		}
		return []savedTab{{Dir: dir}}, 0
	}
	return tabs, current
}

// restoreTabs gives both sides the tabs saved, after the config is read: the left side's
// first tab is on cwd, and the left side shows it; the right one shows the tab it showed,
// or with none left, a tab on rightFallback. A tab takes the listing mode, the hidden files
// and the order of the config, the parts of the order the user changed, and its filter.
func (m *model) restoreTabs(st *savedTabs, cwd, rightFallback string, isDir func(string) bool) {
	for s, side := range [2]savedSide{st.Left, st.Right} {
		first := ""
		if s == sideLeft {
			first = cwd
		}
		tabs, current := restoreSide(side, first, rightFallback, isDir)
		base := m.cfg.Panes.spec()
		if s == sideLeft {
			current = 0
		}
		shown := m.sidePane(s)
		panes := make([]pane, len(tabs))
		for i, t := range tabs {
			id := shown.id
			if i != current {
				id = m.newPaneID()
			}
			p := newPane(id, localFS{}, t.Dir)
			p.mode, p.hideHidden, p.sort = m.cfg.View.listingMode(), !m.cfg.Panes.showHidden(), t.spec(base)
			p.filter.SetValue(t.Filter)
			panes[i] = p
		}
		m.install(s, panes[current])
		if len(panes) < 2 {
			panes = nil
		}
		m.tabs[s] = tabSet{saved: panes, current: current}
	}
}

// isDirectory reports whether path is a directory, following symlinks.
func isDirectory(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// followRename makes the hidden tab p follow the rename of oldPath to newPath on its
// source: followRenames of that one rename.
func (p *pane) followRename(oldPath, newPath string) {
	p.followRenames(map[string]string{oldPath: newPath})
}

// followRenames makes the hidden tab p follow renames, old path → new path, on its source:
// its directory, if it is a renamed path or below one, the entries it lists, its selection,
// its folder sizes, its history and where it left for the trash. So the tab shows the same
// place under the new names when it is shown, with the cursor and the selection on the same
// entries, rather than finding its directory gone. Every path moves at most once, by the
// rename of the original path it is or is below (a → b, b → a swaps, never moves twice). A
// listing it asked for is dropped (it is of the old paths); the tab is read when shown,
// being stale.
func (p *pane) followRenames(renames map[string]string) {
	if len(renames) == 0 {
		return
	}
	sep := string(filepath.Separator)
	moved := func(path string) (string, bool) {
		if to, ok := renames[path]; ok {
			return to, true
		}
		for from, to := range renames { // The old paths are entries of one folder: one at most is above path
			if rest, ok := strings.CutPrefix(path, from+sep); ok {
				return filepath.Join(to, rest), true
			}
		}
		return path, false
	}
	if p.pending != 0 { // A listing on its way may be of an old path: never install it; the tab is stale and is read again when shown
		p.loadSeq++
		p.pending = 0
	}
	p.path, _ = moved(p.path)
	p.back, _ = moved(p.back)
	movedFiles := func(files []file) []file {
		out := slices.Clone(files) // Older models share the listing
		for i, f := range out {
			if path, ok := moved(f.Path); ok {
				out[i].Path = path
				if _, renamed := renames[f.Path]; renamed {
					out[i].Name = filepath.Base(path)
				}
			}
		}
		return out
	}
	p.all, p.files = movedFiles(p.all), movedFiles(p.files)
	sel := make(map[string]fileID, len(p.selected))
	for path, id := range p.selected {
		path, _ = moved(path)
		sel[path] = id
	}
	p.selected = sel
	if p.sizing.sizes != nil {
		sizes := make(map[string]dirSize, len(p.sizing.sizes))
		for path, ds := range p.sizing.sizes {
			path, _ = moved(path)
			sizes[path] = ds
		}
		p.sizing.sizes = sizes
	}
	entries := slices.Clone(p.history.entries)
	for i, e := range entries {
		if e.focus != "" {
			if to, ok := renames[filepath.Join(e.path, e.focus)]; ok {
				entries[i].focus = filepath.Base(to)
			}
		}
		entries[i].path, _ = moved(e.path)
	}
	p.history.entries = entries
}
