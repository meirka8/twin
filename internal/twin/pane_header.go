package twin

import (
	"fmt"
	"math"
	"slices"
	"strings"

	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
)

// A pane's header and footer are drawn in its top and bottom border, as starship draws a
// prompt:
//
//	┌─ ~/src/twin  main ↑1 ●3 ──────── 41G free ─┐
//	└─ 2 selected · 25K ─────────────── 9 items ─┘
//
// The header has the path as a breadcrumb, the git branch with its distance from the
// upstream and the count of changed paths, and the free space of the directory's
// filesystem; the footer has the selection and its size, and how many entries the
// directory has. As the pane narrows, the path's directories shrink to their first
// letter, then the free space goes, then the path loses its start down to minHeaderPath
// cells, then the git details go, then the branch, and last the path is cut further. All of it comes from the model (see pane_git.go and listCmd):
// drawing does no I/O.

// span is a piece of text of a border line, safe to draw, with its style.
type span struct {
	text  string
	style lipgloss.Style
	// part is what a click on the span does, for a pane's header (see mouse.go); 0 for
	// nothing.
	part headerPart
	tab  int // The tab, of a span with part headerTab, from 0
	// drawn is text as a window draws it, with the marks of its right-to-left text
	// (bidi.go); "" draws text. The widths, the fitting and the clicks go by text alone,
	// which has no mark: only renderSpans reads drawn.
	drawn string
}

// as is s drawn as drawn, which is its text with marks. The border is laid out by the
// text and drawn by this, so it is taken only if it is as wide as the text: no mark
// stands inside a cluster (bidi.go, marked), and should one ever, the span is drawn
// without its marks rather than a cell wider or narrower, which would move the pane
// beside it away from where a click finds it. The width is all this looks at: two marks
// whose mistakes cancel would pass, and it is marked and TestBidiMarksAtClusterEdges
// that keep the cells themselves the text's.
func (s span) as(drawn string) span {
	if drawn != s.text && ansi.StringWidth(drawn) == ansi.StringWidth(s.text) {
		s.drawn = drawn
	}
	return s
}

// spansWidth is the width of spans drawn one after the other with sep between them.
func spansWidth(spans []span, sep int) int {
	w := 0
	for i, s := range spans {
		if i > 0 {
			w += sep
		}
		w += ansi.StringWidth(s.text)
	}
	return w
}

// renderSpans draws spans with sep between them.
func renderSpans(spans []span, sep string) string {
	var b strings.Builder
	for i, s := range spans {
		if i > 0 {
			b.WriteString(sep)
		}
		text := s.text
		if s.drawn != "" {
			text = s.drawn
		}
		b.WriteString(s.style.Render(text))
	}
	return b.String()
}

// borderText is what a border line shows: title after its start, note before its end.
type borderText struct {
	title, note []span
	sep         string // Between the spans of the title and of the note
	// bare draws the title right after the corner, with no line before it, for a pane too
	// narrow for one; there is no note then.
	bare bool
}

func (t borderText) titleWidth() int { return spansWidth(t.title, ansi.StringWidth(t.sep)) }
func (t borderText) noteWidth() int  { return spansWidth(t.note, ansi.StringWidth(t.sep)) }

// borderDecor is the cells a border line takes besides its text: the line before the
// title and after the note, with a space on each side of either.
const borderDecor = 3

// fits reports whether t fits a border line with inner cells between its corners: a cell
// of line at least after the title, before the note or the corner.
func (t borderText) fits(inner int) bool {
	if t.bare {
		return t.titleWidth() <= inner
	}
	need := 0
	if len(t.title) > 0 {
		need += t.titleWidth() + borderDecor + 1
	}
	if len(t.note) > 0 {
		need += t.noteWidth() + borderDecor
		if len(t.title) == 0 {
			need++
		}
	}
	return need <= inner
}

// borderLine draws a border line width cells wide (at least 2), the corners left and
// right, filled with fill in line, with t's text set in it; t must fit (see fits).
func borderLine(width int, left, fill, right string, line lipgloss.Style, t borderText) string {
	inner := max(width-2, 0)
	titleAt, noteAt := t.placement(width)
	var title, note string
	used := 0
	switch {
	case titleAt >= 0 && t.bare:
		title = renderSpans(t.title, t.sep)
		used = t.titleWidth()
	case titleAt >= 0:
		title = line.Render(fill) + " " + renderSpans(t.title, t.sep) + " "
		used += t.titleWidth() + borderDecor
	}
	if noteAt >= 0 {
		note = " " + renderSpans(t.note, t.sep) + " " + line.Render(fill)
		used += t.noteWidth() + borderDecor
	}
	return line.Render(left) + title + line.Render(strings.Repeat(fill, max(inner-used, 0))) + note + line.Render(right)
}

// placement is where borderLine draws t's text in a line width cells wide: the cell of the
// title's first span and of the note's, from the line's left corner, or -1 for what it
// leaves out. borderLine draws by it, and a click finds a span by it (see spanAt).
func (t borderText) placement(width int) (titleAt, noteAt int) {
	titleAt, noteAt = -1, -1
	if !t.fits(max(width-2, 0)) {
		return titleAt, noteAt
	}
	switch {
	case t.bare:
		return 1, -1 // Right after the corner
	case len(t.title) > 0:
		titleAt = 3 // After the corner, a cell of line and a space
	}
	if len(t.note) > 0 {
		noteAt = width - borderDecor - t.noteWidth() // Then a space, a cell of line and the corner
	}
	return titleAt, noteAt
}

// spanAt is the span of t that cell x of its border line, width cells wide, is on, and the
// cell of the span's text x is on (0 for its first); ok is false off every span.
func (t borderText) spanAt(width, x int) (_ span, offset int, ok bool) {
	titleAt, noteAt := t.placement(width)
	sep := ansi.StringWidth(t.sep)
	find := func(spans []span, at int) (span, int, bool) {
		for i, s := range spans {
			if i > 0 {
				at += sep
			}
			w := ansi.StringWidth(s.text)
			if x >= at && x < at+w {
				return s, x - at, true
			}
			at += w
		}
		return span{}, 0, false
	}
	if titleAt >= 0 {
		if s, off, ok := find(t.title, titleAt); ok {
			return s, off, true
		}
	}
	if noteAt >= 0 {
		return find(t.note, noteAt)
	}
	return span{}, 0, false
}

// borderStyle is the style the border lines of a pane drawn with box are drawn in.
func borderStyle(box lipgloss.Style) lipgloss.Style {
	return lipgloss.NewStyle().Foreground(box.GetBorderTopForeground())
}

// header is the text of the pane's top border, fitted to inner cells (see the top of the
// file for what goes first). With two or more tabs on its side, the tab strip comes before
// the path. With the tabs' names, whole or cut short, it gives way first: it is shown only
// when the rest of the header fits as it would without it. The numbers alone, or else "2/5",
// win over the free space and over the path's directories shrinking to their first letter,
// never over anything else (see keepsWithTabs).
func (p pane) header(st *styles, l listing, inner int) borderText {
	plain := p.pathHeader(st, l, inner)
	if len(l.tabs.labels) < 2 || plain.bare {
		return plain
	}
	for level := range stripLevels {
		strip := l.tabs.spans(st, l.ascii, level)
		rest := inner - spansWidth(strip, 1) - 1 // A space between the strip and the path
		t := p.pathHeader(st, l, rest)
		if t.bare || !sameText(t, plain) && (level < stripNumbers || !p.keepsWithTabs(t, plain, l)) {
			continue
		}
		t.title = append(strip, t.title...)
		t.sep = " "
		return t
	}
	return plain
}

// keepsWithTabs reports whether t, a header with less room than plain, has made room for the
// numbers of the tabs only as they may: the same branch and git details, the same order
// mark, at most without the free space, and the path whole or with its directories shrunk
// to their first letter, the last one whole.
func (p pane) keepsWithTabs(t, plain borderText, l listing) bool {
	text := func(spans []span) []string {
		var out []string
		for _, s := range spans {
			out = append(out, strings.TrimSpace(s.text))
		}
		return out
	}
	if len(t.title) == 0 || len(plain.title) == 0 || !slices.Equal(text(t.title[1:]), text(plain.title[1:])) {
		return false
	}
	var order []string
	if label := p.sort.label(l.ascii); label != "" {
		order = []string{label}
	}
	if note := text(t.note); !slices.Equal(note, text(plain.note)) && !slices.Equal(note, order) {
		return false
	}
	path, whole := strings.TrimSpace(t.title[0].text), strings.TrimSpace(plain.title[0].text)
	if path == whole {
		return true
	}
	home := l.home
	if !isLocal(p.source) {
		home = ""
	}
	full, _ := p.breadcrumb(home, math.MaxInt)
	leaf := full[strings.LastIndex(full, "/")+1:]
	return !strings.HasPrefix(path, "…") && strings.HasSuffix(path, "/"+leaf)
}

// sameText reports whether a and b show the same text.
func sameText(a, b borderText) bool {
	eq := func(x, y span) bool { return x.text == y.text }
	return a.bare == b.bare && slices.EqualFunc(a.title, b.title, eq) && slices.EqualFunc(a.note, b.note, eq)
}

// pathHeader is header without the tab strip.
func (p pane) pathHeader(st *styles, l listing, inner int) borderText {
	home := l.home
	pathStyle := st.headerPath[activeIndex(p.active)]
	var order, free []span
	if label := p.sort.label(l.ascii); label != "" {
		order = []span{{text: label, style: st.sortMark, part: headerSort}}
	}
	if p.freeKnown {
		free = []span{{text: formatFree(p.free), style: st.borderNote}}
	}
	both := free
	if order != nil && free != nil {
		both = append(slices.Clone(order), span{text: "·", style: st.borderNote}, free[0])
	} else if order != nil {
		both = order
	}
	full, short := p.gitSpans(st)
	if !isLocal(p.source) {
		home = "" // "~" is the local home: another source's paths are its own
	}
	// Each way to fit, in order: the path shrunk to letters with everything, then without
	// the free space; then with its last directory losing its start, down to minHeaderPath
	// cells, with the git details and the order (if not by name), then with the branch
	// and the order, then with the branch alone.
	for _, v := range []struct {
		git, note []span
		cut       bool
	}{{full, both, false}, {full, order, false}, {full, order, true}, {short, order, true}, {short, nil, true}} {
		budget := inner - borderDecor - 1
		if len(v.git) > 0 {
			budget -= spansWidth(v.git, 1) + 2 // Two spaces between the path and the branch
		}
		if len(v.note) > 0 {
			budget -= spansWidth(v.note, 1) + borderDecor
		}
		if budget < 1 {
			continue
		}
		if path, ok := p.breadcrumb(home, budget); ok || v.cut && budget >= minHeaderPath {
			if len(v.git) > 0 {
				path += " " // With the separator's own space, two
			}
			title := append([]span{p.pathSpan(st, path, pathStyle)}, v.git...)
			return borderText{title: title, note: v.note, sep: " "}
		}
	}
	// No room for the branch: the path alone, cut further, without the line before it when
	// the pane is too narrow even for that.
	if budget := inner - borderDecor - 1; budget >= minBorderTitle {
		path, _ := p.breadcrumb(home, budget)
		return borderText{title: []span{p.pathSpan(st, path, pathStyle)}}
	}
	path, _ := p.breadcrumb(home, inner)
	return borderText{title: []span{p.pathSpan(st, path, pathStyle)}, bare: true}
}

// pathSpan is the header's span of path, the pane's breadcrumb as it was fitted, a space
// after it or not: a click on it goes to the folder clicked, and a window draws each of its
// folders as a text of its own (crumbMarks).
func (p pane) pathSpan(st *styles, path string, style lipgloss.Style) span {
	return span{text: path, style: style, part: headerPath}.as(p.crumbMarks(st.bidi, path))
}

// crumbMarks is crumb, the pane's breadcrumb as it was fitted, marked for a window: its
// folders each by itself, an archive's name or a host's label before its ":" by itself,
// and what a search looked for left as it is. Which bytes are the name is worked out from
// the pane, never read off the text, where a folder's own name may hold ":" or ": find":
// a breadcrumb either starts with the name whole, or is the end of the whole text after
// "…" (pane.breadcrumb), and then what is left of the name is still a text of its own.
func (p pane) crumbMarks(marks bidiMarks, crumb string) string {
	if !marks {
		return crumb
	}
	label, tail := 0, 0
	body := strings.TrimRight(crumb, " ")
	// named is how many bytes of body, after the "…" of a cut, are of name, which the
	// whole text, name and ":" and the path, starts with.
	named := func(name, whole string) int {
		rest, cut := strings.CutPrefix(body, pathCut)
		if strings.HasPrefix(body, name+":") {
			return len(name) - (len(body) - len(rest)) // Whole; a name that starts with "…" loses it to crumb
		}
		gone := len(whole) - len(rest) // What the cut took
		if !cut || gone < 0 || gone >= len(name) || !strings.HasSuffix(whole, rest) {
			return 0
		}
		return len(name) - gone
	}
	switch src := p.source.(type) {
	case *archiveSource:
		name := safeText(src.name)
		label = named(name, name+":"+safeText(p.path))
	case *sftpSource:
		host := safeText(src.label)
		dir, _ := breadcrumb(p.path, src.home, math.MaxInt)
		label = named(host, host+":"+dir)
	case *searchSource:
		if what := safeText(src.what); p.path == src.top && strings.HasSuffix(body, what) {
			tail = len(what)
		}
	}
	return marks.crumb(crumb, max(label, 0), tail)
}

// minHeaderPath is the fewest cells a header cuts the path to, to keep the branch next
// to it.
const minHeaderPath = 12

// minBorderTitle is the fewest cells of a path a header gives a line before it: a
// narrower pane gives it all its width, with no line.
const minBorderTitle = 6

// gitSpans are the git part of the header: the branch (or the commit, detached), how far
// it is ahead of and behind its upstream, and how many paths changed; short is the branch
// alone. Both are nil outside a repository.
func (p pane) gitSpans(st *styles) (full, short []span) {
	s := p.git
	if s == nil {
		return nil, nil
	}
	head := safeText(s.Head)
	if s.Detached || head == "" {
		head = s.OID
		if len(head) > 7 {
			head = head[:7]
		}
		head = safeText(head)
		if head == "" {
			return nil, nil
		}
	}
	short = []span{span{text: head, style: st.branch}.as(st.bidi.text(head))} // The branch alone is the text: the counts after it are outside
	full = short
	var sync []string
	if s.HasAB && s.Ahead > 0 {
		sync = append(sync, fmt.Sprintf("↑%d", s.Ahead))
	}
	if s.HasAB && s.Behind > 0 {
		sync = append(sync, fmt.Sprintf("↓%d", s.Behind))
	}
	if len(sync) > 0 {
		full = append(full, span{text: strings.Join(sync, " "), style: st.branchSync})
	}
	if s.Dirty > 0 {
		full = append(full, span{text: fmt.Sprintf("●%d", s.Dirty), style: st.dirtyCount})
	}
	return full, short
}

// footer is the text of the pane's bottom border, fitted to inner cells: the selection
// with the size of its files and of its folders counted (see dirsize.go; "≥" while a
// selected folder is not counted, waiting, being counted, or could not be counted whole;
// a file hard-linked into two selected folders counts twice), and how many selected entries
// are hidden, and how many
// entries the directory has (how many of them are shown, when some are hidden). As the pane
// narrows, the count goes first, then the size, then the selection.
func (p pane) footer(st *styles, inner int) borderText {
	var sel, size, items []span
	n, bytes, sized := 0, int64(0), 0 // sized: entries with a size
	partial, over := false, false
	if len(p.selected) > 0 { // Otherwise there is nothing to walk the listing for
		for _, f := range p.selectedFiles() {
			n++
			if f.IsSymlink && f.IsDir { // The link itself, as a copy takes it: its size is its target's text
				bytes = saturatingAdd(bytes, int64(len(f.LinkTarget)))
				sized++
				continue
			}
			if !f.IsDir {
				bytes = saturatingAdd(bytes, f.Size)
				sized++
				continue
			}
			ds, ok := p.sizing.sizes[f.Path]
			if !ok || ds.state == sizeFailed {
				partial = true // A folder not counted: the total is less than it holds
				continue
			}
			bytes = saturatingAdd(bytes, ds.bytes)
			sized++
			partial = partial || ds.partial || ds.state != sizeDone
			over = over || ds.over
		}
	}
	if hidden := p.hiddenSelected(); hidden > 0 {
		sel = []span{{text: fmt.Sprintf("%d selected", n), style: st.selectCount}, {text: fmt.Sprintf("+%d hidden", hidden), style: st.borderNote}}
	} else if n > 0 {
		sel = []span{{text: fmt.Sprintf("%d selected", n), style: st.selectCount}}
		if sized > 0 {
			size = []span{{text: "·", style: st.borderNote}, {text: sizeMark(partial, over) + formatBytes(bytes), style: st.borderNote}}
		}
	}
	items = []span{{text: plural(p.itemCount, "item"), style: st.borderNote}}
	if p.totalCount > p.itemCount { // Some are hidden
		items = []span{{text: fmt.Sprintf("%d of %s", p.itemCount, plural(p.totalCount, "item")), style: st.borderNote}}
	}
	if s, ok := p.source.(*searchSource); ok {
		items = []span{{text: s.status(p.itemCount, p.totalCount), style: st.borderNote}}
	}
	withSize := append(sel, size...)
	for _, t := range []borderText{
		{title: withSize, note: items, sep: " "},
		{title: withSize, sep: " "},
		{title: sel, note: items, sep: " "},
		{title: sel, sep: " "},
		{note: items, sep: " "},
	} {
		if t.fits(inner) && (len(t.title) > 0 || len(t.note) > 0) {
			return t
		}
	}
	return borderText{}
}

// plural writes n things: "1 item", "9 items".
func plural(n int, thing string) string {
	if n == 1 {
		return "1 " + thing
	}
	return fmt.Sprintf("%d %ss", n, thing)
}

// formatBytes writes a size as formatSize does, with a "B" after a size in bytes: "153 B",
// "25K".
func formatBytes(n int64) string {
	text, scale := formatSize(n)
	if scale == 0 {
		return text + " B"
	}
	return text
}

// formatFree writes free space for a header: "41G free".
func formatFree(n int64) string { return formatBytes(n) + " free" }

// isLocal reports whether src is the local filesystem.
func isLocal(src Source) bool {
	_, ok := src.(localFS)
	return ok
}

// breadcrumb writes the directory dir in at most width cells, made safe to draw (see
// safeText): home, if given, as "~"; then, while it is too wide, the directories from the
// left cut to their first character (a hidden one keeps its dot: ".c"), as starship does
// ("~/s/twin"). The last one is never cut that way; if the path is still too wide, its
// start goes (truncateStart) and ok is false.
func breadcrumb(dir, home string, width int) (_ string, ok bool) {
	if home != "" && home != "/" {
		if dir == home {
			dir = "~"
		} else if rest, found := strings.CutPrefix(dir, home+"/"); found {
			dir = "~/" + rest
		}
	}
	dir = safeText(dir)
	total := ansi.StringWidth(dir)
	if total <= width {
		return dir, true
	}
	segs := strings.Split(dir, "/")
	for i := 0; i < len(segs)-1 && total > width; i++ {
		if i == 0 && segs[i] == "~" {
			continue
		}
		short := firstLetter(segs[i])
		total -= ansi.StringWidth(segs[i]) - ansi.StringWidth(short)
		segs[i] = short
	}
	s := strings.Join(segs, "/")
	if total <= width {
		return s, true
	}
	return truncateStart(s, max(width, 0)), false
}

// firstLetter is the first character of a directory's name, what a user sees as one (a
// grapheme cluster), with the dot of a hidden one before it.
func firstLetter(name string) string {
	cs := clusters(name)
	switch {
	case len(cs) == 0:
		return ""
	case cs[0].text == "." && len(cs) > 1:
		return cs[0].text + cs[1].text
	}
	return cs[0].text
}

// breadcrumb is breadcrumb of the pane's path. In an archive, its name and ":" come first,
// whole, until the whole is cut at its start. At the top of search results, only the folder
// searched is a path whose folders shrink: what was looked for (which may hold a "/") stays
// whole after it, until the whole is cut at its start.
func (p pane) breadcrumb(home string, width int) (string, bool) {
	if a, ok := p.source.(*archiveSource); ok { // "x.zip:/in/side": the archive's name stays whole
		label := safeText(a.name) + ":"
		if w := ansi.StringWidth(label); width > w {
			if inner, ok := breadcrumb(p.path, "", width-w); ok {
				return label + inner, true
			}
		}
		full := label + safeText(p.path)
		return truncateStart(full, max(width, 0)), ansi.StringWidth(full) <= width
	}
	if r, ok := p.source.(*sftpSource); ok { // "host:" and the remote path, its home as "~"
		host := safeText(r.label) + ":"
		w := ansi.StringWidth(host)
		if width > w {
			if dir, ok := breadcrumb(p.path, r.home, width-w); ok {
				return host + dir, true
			}
		}
		full, _ := breadcrumb(p.path, r.home, math.MaxInt)
		full = host + full
		return truncateStart(full, max(width, 0)), ansi.StringWidth(full) <= width
	}
	s, ok := p.source.(*searchSource)
	if !ok || p.path != s.top {
		return breadcrumb(p.path, home, width)
	}
	what := safeText(s.what)
	if w := ansi.StringWidth(what); width > w {
		if folder, ok := breadcrumb(s.folder, "", width-w); ok {
			return folder + what, true
		}
	}
	full := safeText(s.folder) + what
	return truncateStart(full, max(width, 0)), ansi.StringWidth(full) <= width
}
