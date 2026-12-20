package main

import (
	"cmp"
	"encoding/binary"
	"fmt"
	"math"
	"path"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// A pane lists its directory in the order of its sortSpec, and shows only the entries its
// filters let through: dotfiles unless they are hidden (Alt+.), and the names that match
// the quick filter (Ctrl+F). The pane keeps the whole listing, sorted, in pane.all, and
// what it shows in pane.files; arrange makes the one from the other.

// sortKey is what a pane sorts its entries by.
type sortKey int

const (
	sortName sortKey = iota
	sortExt          // The extension, then the name
	sortTime         // The modification time, newest first
	sortSize         // The size, biggest first; folders by name
	sortKeyCount
)

// sortKeyNames are the names of the sort keys in the config and the header, in the order of
// sortKey.
var sortKeyNames = [sortKeyCount]string{"name", "ext", "time", "size"}

// sortSpec is how a pane orders its listing.
type sortSpec struct {
	key sortKey
	// reverse turns the key's own order around: z to a, oldest first, smallest first.
	reverse bool
	// dirsFirst puts the directories before the files, each sorted on its own.
	dirsFirst bool
	// natural compares names as people read them: digits as numbers ("file2" before
	// "file10"), letters in any case alike. Without it, names compare byte by byte.
	natural bool
}

// defaultSort is the order a pane starts with when the config does not set one.
var defaultSort = sortSpec{key: sortName, dirsFirst: true, natural: true}

// descending reports whether the key's own order is from the biggest to the smallest:
// newest first for times, biggest first for sizes, as in Total Commander.
func (k sortKey) descending() bool { return k == sortTime || k == sortSize }

// label is what a pane header shows for the order, "" for the default one (by name, a to
// z): an arrow for the direction of the values and the key, "↓size" for the biggest
// first, "↑name" never. ascii gives "+" and "-" for the arrows.
func (s sortSpec) label(ascii bool) string {
	if s.key == sortName && !s.reverse {
		return ""
	}
	up, down := "↑", "↓"
	if ascii {
		up, down = "+", "-"
	}
	arrow := up
	if s.key.descending() != s.reverse {
		arrow = down
	}
	return arrow + sortKeyNames[s.key]
}

// sortFiles returns files in the order of spec, in a new slice: ".." first, then, with
// dirsFirst, the directories and then the files, each in the order of the key. Entries
// the key finds equal are in the order of their names, and of their bytes when the names
// compare equal (natural order finds "a1" and "A01" alike), so the order never depends on
// the order files came in. Under the size key every directory has the same size, smaller
// than any file's, since its size is not what it holds (see sizeCell).
//
// The keys are worked out once per entry, not at every comparison: a pane may list a
// hundred thousand entries, and sorts them again at every Ctrl+F3 to Ctrl+F6.
func sortFiles(files []file, spec sortSpec) []file {
	if c := perfHooks.Load(); c != nil {
		c.sorts.Add(1)
	}
	// The comparisons read only items, small and side by side, never the files.
	type item struct {
		group     int   // ".." 0, then with dirsFirst the directories 1 and the files 2
		key       int64 // The time or the size, turned around for the reverse order
		name, ext string
	}
	keyOf := func(s string) string { return s }
	if spec.natural {
		keyOf = naturalKey
	}
	flip := spec.key.descending() != spec.reverse
	items := make([]item, len(files))
	for i := range files {
		f := &files[i]
		it := item{group: 2, name: keyOf(f.shownName())} // A search result by its path
		switch {
		case f.IsParent:
			it.group = 0
		case spec.dirsFirst && f.IsDir:
			it.group = 1
		}
		switch spec.key {
		case sortExt:
			it.ext = keyOf(extOf(*f))
		case sortTime:
			it.key = timeKey(f.ModTime)
		case sortSize:
			it.key = f.Size
			if f.IsDir {
				it.key = -1
			}
		}
		if flip {
			it.key = -it.key - 1 // Never overflows, unlike -key
		}
		items[i] = it
	}
	// Sorted by index, which moves four bytes an entry rather than the items.
	order := make([]int32, len(items))
	for i := range order {
		order[i] = int32(i)
	}
	slices.SortFunc(order, func(i, j int32) int {
		a, b := &items[i], &items[j]
		if a.group != b.group {
			return cmp.Compare(a.group, b.group)
		}
		var c int
		switch spec.key {
		case sortExt:
			c = strings.Compare(a.ext, b.ext)
		case sortTime, sortSize:
			c = cmp.Compare(a.key, b.key)
		default:
			c = strings.Compare(a.name, b.name)
		}
		if flip && (spec.key == sortExt || spec.key == sortName) {
			c = -c
		}
		if c != 0 {
			return c
		}
		if spec.key != sortName { // By name, a to z, whichever way the key goes
			if c := strings.Compare(a.name, b.name); c != 0 {
				return c
			}
		}
		// Equal keys: the name's bytes, then the path, so that the order is total.
		fa, fb := &files[i], &files[j]
		return cmp.Or(strings.Compare(fa.Name, fb.Name), strings.Compare(fa.Path, fb.Path))
	})
	out := make([]file, len(order))
	for j, i := range order {
		out[j] = files[i]
	}
	return out
}

// timeKey is t as a number that orders times as they go, the zero time first.
func timeKey(t time.Time) int64 {
	if t.IsZero() {
		return math.MinInt64 + 1 // So that turning it around stays in range
	}
	return t.Unix()*1e9 + int64(t.Nanosecond()) // Beyond 2262 it wraps: not a file's time
}

// extOf is f's extension without its dot, "" for none: a name's leading dot is no
// extension (".bashrc"), and neither is a trailing one.
func extOf(f file) string {
	i := strings.LastIndexByte(f.Name, '.')
	if i <= 0 {
		return ""
	}
	return f.Name[i+1:]
}

// naturalKey is a key of s whose bytes compare as people read names: a run of ASCII digits
// by its value, leading zeros left out ("2" < "10", "007" = "7"), and everything else rune
// by rune, letters in either case alike. A run of digits becomes "0", the length of its
// value in four bytes and the value's digits, so it compares with a run of digits at the
// same place by length and then digit by digit, and with any other character as a digit
// does. A byte that is not UTF-8 is kept, after the replacement character.
func naturalKey(s string) string {
	b := make([]byte, 0, len(s)+8)
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case isASCIIDigit(rune(c)):
			j := i
			for j < len(s) && isASCIIDigit(rune(s[j])) {
				j++
			}
			value := strings.TrimLeft(s[i:j], "0")
			b = append(b, '0')
			b = binary.BigEndian.AppendUint32(b, uint32(len(value)))
			b = append(b, value...)
			i = j
		case c < utf8.RuneSelf:
			b = append(b, byte(foldRune(rune(c))))
			i++
		default:
			r, size := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && size == 1 {
				b = utf8.AppendRune(b, utf8.RuneError)
				b = append(b, c)
			} else {
				b = utf8.AppendRune(b, foldRune(r))
			}
			i += size
		}
	}
	return string(b)
}

// naturalCompare compares names in natural order (see naturalKey). It returns 0 for names
// that differ only by case or leading zeros; sortFiles then orders them by their bytes.
func naturalCompare(a, b string) int { return strings.Compare(naturalKey(a), naturalKey(b)) }

func isASCIIDigit(r rune) bool { return '0' <= r && r <= '9' }

// foldRune is r in lower case, for comparing letters of either case alike.
func foldRune(r rune) rune {
	if r < utf8.RuneSelf {
		if 'A' <= r && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}
	return unicode.ToLower(unicode.ToUpper(r))
}

// A filterMatcher tells which names pass the quick filter pattern: a glob when the pattern
// has a wildcard ("*.go", "img_??.jpg", "[ab]*"), matching the whole name, and otherwise,
// or when the glob is malformed (a "[" being typed), a part of the name. Both ignore case.
// The pattern is prepared once, for a listing of any size.
type filterMatcher struct {
	pattern string // In lower case
	glob    bool
	ascii   bool // The pattern is ASCII: a name in ASCII is matched without a copy
	// stars are the parts of a glob whose only wildcard is "*" ("*.go" is "", ".go"),
	// matched without path.Match, which is slow on a big listing; nil for another glob.
	stars []string
}

func newFilterMatcher(pattern string) filterMatcher {
	lower := strings.ToLower(pattern)
	glob := false
	if strings.ContainsAny(lower, "*?[") {
		_, err := path.Match(lower, "")
		glob = err == nil
	}
	fm := filterMatcher{pattern: lower, glob: glob, ascii: isASCII(lower)}
	if glob && !strings.ContainsAny(lower, "?[\\") {
		fm.stars = strings.Split(lower, "*")
	}
	return fm
}

// starMatch reports whether name, in lower case, matches the glob of parts split at "*".
func starMatch(name string, parts []string) bool {
	first, last := parts[0], parts[len(parts)-1]
	if !strings.HasPrefix(name, first) {
		return false
	}
	name = name[len(first):]
	for _, part := range parts[1 : len(parts)-1] {
		i := strings.Index(name, part)
		if i < 0 {
			return false
		}
		name = name[i+len(part):]
	}
	return strings.HasSuffix(name, last)
}

// match reports whether name passes.
func (fm filterMatcher) match(name string) bool {
	if fm.stars != nil {
		return starMatch(strings.ToLower(name), fm.stars)
	}
	if fm.glob {
		ok, err := path.Match(fm.pattern, strings.ToLower(name))
		return ok && err == nil
	}
	if fm.ascii && isASCII(name) {
		return containsFoldASCII(name, fm.pattern)
	}
	return strings.Contains(strings.ToLower(name), fm.pattern)
}

// filterMatch reports whether name passes the quick filter pattern (see filterMatcher).
func filterMatch(pattern, name string) bool { return newFilterMatcher(pattern).match(name) }

func isASCII(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= utf8.RuneSelf {
			return false
		}
	}
	return true
}

// containsFoldASCII reports whether s, in ASCII, contains sub, in lower case, in any case.
func containsFoldASCII(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		j := 0
		for j < len(sub) && byte(foldRune(rune(s[i+j]))) == sub[j] {
			j++
		}
		if j == len(sub) {
			return true
		}
	}
	return false
}

// panesConfig is the [panes] section of the config: how both panes sort, and whether they
// show hidden files, at start and whenever it changes. Ctrl+F3 to Ctrl+F6 and Alt+. change
// one pane until then.
type panesConfig struct {
	Sort    string `toml:"sort"`    // One of sortKeyNames; "" is name
	Reverse bool   `toml:"reverse"` // The key's order turned around
	// DirsFirst lists the directories before the files; nil is true.
	DirsFirst *bool `toml:"dirs_first"`
	// Natural sorts names with numbers by value and letters in any case alike; nil is true.
	Natural *bool `toml:"natural"`
	// ShowHidden shows the entries whose names start with a dot; nil is true.
	ShowHidden *bool `toml:"show_hidden"`
}

// check validates the section.
func (c panesConfig) check() error {
	if c.Sort != "" && !slices.Contains(sortKeyNames[:], c.Sort) {
		return fmt.Errorf("panes.sort: %q is not an order; write one of %s", c.Sort, strings.Join(sortKeyNames[:], ", "))
	}
	return nil
}

// spec is the order the section gives the panes.
func (c panesConfig) spec() sortSpec {
	s := defaultSort
	if i := slices.Index(sortKeyNames[:], c.Sort); i >= 0 {
		s.key = sortKey(i)
	}
	s.reverse = c.Reverse
	if c.DirsFirst != nil {
		s.dirsFirst = *c.DirsFirst
	}
	if c.Natural != nil {
		s.natural = *c.Natural
	}
	return s
}

// showHidden reports whether the panes show dotfiles.
func (c panesConfig) showHidden() bool { return c.ShowHidden == nil || *c.ShowHidden }

// applyPanes gives both panes the order and the hidden files of c, where it differs from
// was: what the user changed in a pane stays until the config changes that setting.
func (m *model) applyPanes(was, c panesConfig) {
	for _, p := range m.everyPane() { // The hidden tabs too
		if spec := c.spec(); spec != was.spec() {
			p.setSort(spec)
		}
		if show := c.showHidden(); show != was.showHidden() {
			p.hideHidden = !show
			p.arrange()
		}
	}
}

// hideCause is why a pane does not show an entry; shown when it does.
type hideCause int

const (
	shown          hideCause = iota
	hiddenDotfile            // Its name starts with a dot, and hidden files are hidden
	hiddenByFilter           // Its name does not match the quick filter
)

// hider returns what the pane does with an entry: ".." always shown; a dotfile hidden
// while hidden files are; and with a quick filter, a name that does not match it hidden,
// a directory too: the filter is for finding names, not for walking. The filter is
// prepared once, for every entry of the listing.
func (p pane) hider() func(f file) hideCause {
	hideDot, q := p.hideHidden, p.filter.Value()
	fm := newFilterMatcher(q)
	return func(f file) hideCause {
		switch {
		case f.IsParent:
			return shown
		case hideDot && f.dotted():
			return hiddenDotfile
		case q != "" && !fm.match(f.shownName()): // A search result by its path
			return hiddenByFilter
		}
		return shown
	}
}

// visible is the entries of all the pane shows, in a new slice.
func (p pane) visible(all []file) []file {
	hide := p.hider()
	out := make([]file, 0, len(all))
	for _, f := range all {
		if hide(f) == shown {
			out = append(out, f)
		}
	}
	return out
}

// arrange makes the entries the pane shows from its whole listing, keeping the cursor on
// its entry when that is still shown. When it is not, the cursor goes to the first entry
// that matches the filter, or without one stays where it was, on the entry that took the
// place.
func (p *pane) arrange() {
	at, had := p.cursorFile()
	p.files = p.visible(p.all)
	p.countItems()
	if i := slices.IndexFunc(p.files, func(f file) bool { return f.Path == at.Path }); had && i >= 0 {
		p.cursor = i
	} else if p.filter.Value() != "" {
		p.cursor = max(slices.IndexFunc(p.files, func(f file) bool { return !f.IsParent }), 0)
	}
	p.cursor = clampIndex(p.cursor, len(p.files))
	p.keepSearch(at.Path) // The entry searched for may be hidden now
	p.viewportY = min(p.viewportY, p.cursor)
	p.followCursor()
}

// countItems counts the entries the footer tells of, ".." left out: those shown, and all
// of them.
func (p *pane) countItems() {
	p.itemCount, p.totalCount = 0, 0
	for _, f := range p.all {
		if !f.IsParent {
			p.totalCount++
		}
	}
	for _, f := range p.files {
		if !f.IsParent {
			p.itemCount++
		}
	}
}

// setSort sorts the pane's listing by spec, the cursor staying on its entry.
func (p *pane) setSort(spec sortSpec) {
	p.sort = spec
	p.all = sortFiles(p.all, spec)
	p.arrange()
}

// sortBy sorts the pane by key, in the key's own order, or the other way round when it is
// sorted by key already. The sorting runs in a command, since a big listing takes a while:
// the header shows the new order at once, and the entries follow (see sortedMsg).
func (p *pane) sortBy(key sortKey) tea.Cmd {
	spec := p.sort
	spec.reverse = spec.key == key && !spec.reverse
	spec.key = key
	p.sort = spec
	p.sortSeq++
	id, seq, listing, all := p.id, p.sortSeq, p.shownSeq, p.all
	return func() tea.Msg {
		return sortedMsg{paneID: id, seq: seq, listing: listing, spec: spec, files: sortFiles(all, spec)}
	}
}

// sortedMsg is the listing of a pane sorted again by sortBy.
type sortedMsg struct {
	paneID  int
	seq     int // The pane's sortSeq when it asked
	listing int // The pane's shownSeq: the listing sorted
	spec    sortSpec
	files   []file
}

// apply installs the sorted listing, the cursor staying on its entry, if the pane still
// shows the listing that was sorted and wants this order. Otherwise a newer sort is on its
// way, or a newer listing came, which applyListing sorted in the pane's order.
func (msg sortedMsg) apply(m *model) tea.Cmd {
	for _, p := range m.panes() {
		if p.id == msg.paneID && p.sortSeq == msg.seq && p.shownSeq == msg.listing && p.sort == msg.spec {
			p.all = msg.files
			p.arrange()
		}
	}
	return nil
}

// clearFilter drops the quick filter: the pane shows everything again.
func (p *pane) clearFilter() {
	p.filter.Reset()
	p.arrange()
}

// hiddenSelected is how many selected entries the pane does not show: hidden by the filter
// or as hidden files. They stay selected, but are never targets.
func (p pane) hiddenSelected() int {
	n, _ := p.hiddenSelection()
	return n
}

// hiddenSelection is hiddenSelected, and what hides them, for messages (see hiddenWhy).
func (p pane) hiddenSelection() (n int, causes map[hideCause]bool) {
	if len(p.selected) == 0 {
		return 0, nil
	}
	hide := p.hider()
	causes = make(map[hideCause]bool)
	for _, f := range p.all {
		if _, ok := p.selected[f.Path]; ok {
			if c := hide(f); c != shown {
				n++
				causes[c] = true
			}
		}
	}
	return n, causes
}

// hiddenWhy says what hides entries, for messages: the filter, the hidden files' toggle, or
// both.
func hiddenWhy(causes map[hideCause]bool) string {
	switch {
	case causes[hiddenByFilter] && causes[hiddenDotfile]:
		return "by the filter and as hidden files"
	case causes[hiddenByFilter]:
		return "by the filter (Esc clears it)"
	}
	return "as hidden files"
}

// hiddenFocus is the notice that the entry at path, which an operation just made or put
// there and the cursor was to go to, is listed but hidden; "" if it is shown or not there.
func (p pane) hiddenFocus(path string) string {
	if path == "" {
		return ""
	}
	i := slices.IndexFunc(p.all, func(f file) bool { return f.Path == path })
	if i < 0 {
		return ""
	}
	c := p.hider()(p.all[i])
	if c == shown {
		return ""
	}
	return fmt.Sprintf("%s is there, hidden %s", safeText(p.all[i].shownName()), hiddenWhy(map[hideCause]bool{c: true}))
}

// leftOut is the notice that the selected entries the pane does not show are left out of
// action, "" when there are none.
func (p pane) leftOut(action string) string {
	n, causes := p.hiddenSelection()
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%s: %s hidden %s left out, still selected", action, plural(n, "selected item"), hiddenWhy(causes))
}

// deselect takes files out of the selection, leaving the selected entries the pane does not
// show selected, since nothing acted on them.
func (p *pane) deselect(files []file) {
	kept := make(map[string]fileID, len(p.selected))
	for path, id := range p.selected {
		kept[path] = id
	}
	for _, f := range files {
		delete(kept, f.Path)
	}
	p.selected = kept // A new map: an older model may share the old one
}

// The run functions of the sort and filter actions.

// sortAction returns the run function of the action that sorts the active pane by key.
func sortAction(key sortKey) func(*model) tea.Cmd {
	return func(m *model) tea.Cmd {
		return m.activePane().sortBy(key)
	}
}

// toggleHidden shows or hides the active pane's dotfiles.
func (m *model) toggleHidden() tea.Cmd {
	p := m.activePane()
	p.hideHidden = !p.hideHidden
	p.arrange()
	if p.hideHidden {
		return m.notify("Hidden files are hidden in this pane")
	}
	return m.notify("Hidden files are shown in this pane")
}

// openFilter opens the quick filter line of the active pane for typing.
func (m *model) openFilter() tea.Cmd {
	p := m.activePane()
	p.search.Reset()
	p.filter.Focus()
	p.followCursor() // The filter line takes a row
	m.openModal(filterModal{paneID: p.id})
	return nil
}
