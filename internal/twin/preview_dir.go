package twin

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/charmbracelet/x/ansi"
	"golang.org/x/sys/unix"
)

// The preview of a folder (folderKind), in quick view and F3: a tree two levels deep, and,
// for a local folder, how its size is shared out among its entries.
//
// Rules:
//
//   - The tree is read through the pane's Source (List), so it works on any source, in the
//     pane's order (previewOptions.sort), hidden entries included. Only real folders are
//     opened: a symlink to a folder is shown as a link, never listed through. It shows at
//     most dirTreeMax entries: every entry of the folder comes before any of a subfolder,
//     and the room left is shared among the subfolders, so a large first one cannot take
//     it all; at most dirTreeMax/dirTreeMinPerFolder subfolders are listed, each List
//     after a look at req.ctx. What is left out of a listed folder is counted ("… N more").
//   - The sizes are a second stage, for a local folder that is not a symlink and not "..",
//     which the cursor is on after every move (its tree only): a read-only
//     walk of the folder's entries on the fdwalk.go helpers, the walk of dirsize.go
//     (sizeWalk.visit and step): by descriptor, never through a symlink (a link counts as
//     itself), never into another mount (such an entry is marked, not counted), a hard link
//     once. It writes nothing. It stops at dirSizeBudget (time) or dirSizeEntries (entries
//     looked at), whichever comes first, and then shows what it counted as lower bounds
//     ("≥") and the entries it did not reach as not counted. A folder the pane counted
//     already (its p.sizing, passed in previewRequest.counted) is taken as counted if it is
//     still the same folder with the same modification time, on the folder's own mount, and
//     not walked again.
//   - It never caches (noCache): a folder's time says nothing of changes two levels down,
//     nor of the sizes below it, so a cached tree or breakdown would show a state the
//     folder left long ago with nothing to tell it is stale. Reading it again is a List of
//     at most a few hundred folders, and the walk is bounded.
//   - The walk stops between entries once req.ctx ends (the cursor moved on, the viewer
//     closed), and closes every folder it opened before it returns.

// dirTreeMax is the most entries the tree shows; tests lower it.
var dirTreeMax = 300

// dirTreeMinPerFolder is how many entries of each subfolder the tree shows at least, while
// it has room.
const dirTreeMinPerFolder = 3

// The bounds of the size walk of a folder preview; tests lower them.
var (
	dirSizeBudget  = 2 * time.Second
	dirSizeEntries = 200_000
)

// dirSizeRows is how many entries the breakdown shows, largest first; the rest are summed
// on one line.
const dirSizeRows = 15

func init() {
	registerPreviewer(folderKind, dirPreviewer{})
}

// dirPreviewer shows a folder: its tree, then its size breakdown (local folders).
type dirPreviewer struct{}

func (dirPreviewer) traits() previewTraits { return previewTraits{noCache: true, bySize: true} }

func (dirPreviewer) preview(req previewRequest) (previewStage, error) {
	g := treeGlyphsFor(req.opts.ascii)
	tree, names, ok := folderTree(req)
	if !ok || !isLocal(req.source) || req.file.IsParent {
		// "..": the cursor lands on it after every move, and a walk of the folder above
		// (the home, the root) is not what the user came to see.
		return previewStage{doc: previewDoc{kind: folderKind, lines: tree, names: names}}, nil
	}
	if req.file.IsSymlink {
		lines := append(slices.Clip(tree), "", "Sizes are not counted through a symlink")
		return previewStage{doc: previewDoc{kind: folderKind, lines: lines, names: names}}, nil
	}
	first := append(slices.Clip(tree), "", "Counting sizes"+g.ellipsis)
	next := func(ctx context.Context) (previewStage, error) {
		b, err := folderBreakdown(ctx, req.file.Path, req.file.ID, req.counted)
		if err != nil && ctx.Err() != nil {
			return previewStage{}, ctx.Err()
		}
		lines, all := append(slices.Clip(tree), ""), names
		if err != nil {
			lines = append(lines, safeText("Sizes not counted: "+oneLine(err)))
		} else {
			sizes, sized := b.lines(req.width, req.opts.ascii, req.styles)
			all = append(slices.Clip(names), shiftNames(sized, len(lines))...)
			lines = append(lines, sizes...)
		}
		return previewStage{doc: previewDoc{kind: folderKind, lines: lines, names: all}}, nil
	}
	return previewStage{doc: previewDoc{kind: folderKind, lines: first, names: names}, next: next}, nil
}

// treeGlyphs are the marks of the tree and the bars: Unicode, or ASCII for a terminal whose
// font has little more (terminalEnv.asciiOnly).
type treeGlyphs struct {
	branch, last, pipe, space string
	ellipsis                  string
	full                      string
	eighths                   []string // A bar's last cell by eighths: [0] is none
}

func treeGlyphsFor(ascii bool) treeGlyphs {
	if ascii {
		return treeGlyphs{branch: "|-- ", last: "`-- ", pipe: "|   ", space: "    ", ellipsis: "...",
			full: "#", eighths: []string{"", "", "", "", "#", "#", "#", "#"}}
	}
	return treeGlyphs{branch: "├── ", last: "└── ", pipe: "│   ", space: "    ", ellipsis: "…",
		full: "█", eighths: []string{"", "▏", "▎", "▍", "▌", "▋", "▊", "▉"}}
}

// folderTree is the summary line and the tree of the folder req.file, two levels deep (see
// the rules at the top), and where the names stand in its lines (bidi_doc.go). ok is false
// when the folder could not be listed at all; the lines then say why.
func folderTree(req previewRequest) (lines []string, names []docName, ok bool) {
	g := treeGlyphsFor(req.opts.ascii)
	files, err := req.source.List(req.file.Path)
	if len(files) == 0 && err != nil {
		return []string{safeText("Cannot list the folder: " + oneLine(err))}, nil, false
	}
	files = sortFiles(files, req.opts.sort)
	folders, bytes := 0, int64(0)
	var subdirs int
	for _, f := range files {
		if f.IsDir {
			folders++
			if !f.IsSymlink {
				subdirs++
			}
		} else {
			bytes = saturatingAdd(bytes, f.Size)
		}
	}
	summary := fmt.Sprintf("%s, %s", plural(folders, "folder"), plural(len(files)-folders, "file"))
	if len(files) > folders {
		summary += " of " + formatBytes(bytes)
	}
	lines = []string{summary}
	if err != nil {
		lines = append(lines, safeText("Some entries could not be read: "+oneLine(err)))
	}
	if len(files) == 0 {
		return lines, nil, true
	}
	lines = append(lines, "")

	shown := min(len(files), dirTreeMax)
	room := dirTreeMax - shown // For the entries of the subfolders
	perFolder := 0
	if subdirs > 0 {
		perFolder = max(room/subdirs, dirTreeMinPerFolder)
	}
	lists := dirTreeMax / dirTreeMinPerFolder // The most subfolders listed: each List reads a whole folder
	for i, f := range files[:shown] {
		if req.ctx != nil && req.ctx.Err() != nil {
			break // Nobody waits for it; the runner drops the result
		}
		lastTop := i == len(files)-1
		branch, under := g.branch, g.pipe
		if lastTop {
			branch, under = g.last, g.space
		}
		text, at := treeName(f, req, ansi.StringWidth(branch))
		names = append(names, at.names(len(lines), len(branch))...)
		lines = append(lines, branch+text)
		if !f.IsDir || f.IsSymlink || room <= 0 || lists <= 0 {
			continue
		}
		sub, subNames, used := subTree(req, f, min(perFolder, room), under, g)
		names = append(names, shiftNames(subNames, len(lines))...)
		lines, room, lists = append(lines, sub...), room-used, lists-1
	}
	if more := len(files) - shown; more > 0 {
		lines = append(lines, g.last+g.ellipsis+" "+strconv.Itoa(more)+" more")
	}
	return lines, names, true
}

// subTree is the lines of the subfolder f's entries, at most limit of them, each after
// prefix, where the names stand in them, and how many entries they show.
func subTree(req previewRequest, f file, limit int, prefix string, g treeGlyphs) (lines []string, names []docName, used int) {
	if req.ctx != nil && req.ctx.Err() != nil {
		return nil, nil, 0
	}
	files, err := req.source.List(f.Path)
	if len(files) == 0 && err != nil {
		return []string{prefix + g.last + safeText("(cannot list: "+oneLine(err)+")")}, nil, 0
	}
	files = sortFiles(files, req.opts.sort)
	n := min(len(files), limit)
	for i, c := range files[:n] {
		branch := g.branch
		if i == len(files)-1 && err == nil {
			branch = g.last
		}
		text, at := treeName(c, req, ansi.StringWidth(prefix+branch))
		names = append(names, at.names(len(lines), len(prefix+branch))...)
		lines = append(lines, prefix+branch+text)
	}
	switch more := len(files) - n; {
	case more > 0:
		lines = append(lines, prefix+g.last+g.ellipsis+" "+strconv.Itoa(more)+" more")
	case err != nil:
		lines = append(lines, prefix+g.last+safeText("(some entries could not be read: "+oneLine(err)+")"))
	}
	return lines, names, n
}

// nEntries writes n entries: "1 entry", "3 entries".
func nEntries(n int) string {
	if n == 1 {
		return "1 entry"
	}
	return fmt.Sprintf("%d entries", n)
}

// treeAt is where the name stands in what treeName wrote, and a link's target after it:
// bytes from and to, both 0 for none.
type treeAt struct {
	name, target [2]int
	path         bool // The name is a path: a search result's
}

// names are the places of t in line number line, whose text starts at byte at of it.
func (t treeAt) names(line, at int) []docName {
	var out []docName
	if t.name[1] > t.name[0] {
		out = append(out, docName{line: int32(line), from: int32(at + t.name[0]), to: int32(at + t.name[1]), path: t.path})
	}
	if t.target[1] > t.target[0] {
		out = append(out, docName{line: int32(line), from: int32(at + t.target[0]), to: int32(at + t.target[1]), path: true})
	}
	return out
}

// treeName is how the tree writes f, after indent cells of tree marks: its icon if the pane
// shows icons, its name made safe and cut to the text area, "/" after a folder, where a
// symlink points. at is where the name and the target stand in it.
func treeName(f file, req previewRequest, indent int) (_ string, at treeAt) {
	name := safeText(f.shownName())
	suffix, arrow := "", ""
	switch {
	case f.IsDir && !f.IsSymlink:
		suffix = "/"
	case f.IsSymlink && f.LinkTarget != "":
		arrow = " → "
		if req.opts.ascii {
			arrow = " -> "
		}
		suffix = arrow + safeText(f.LinkTarget)
	case f.IsSymlink:
		suffix = "@"
	}
	icon := ""
	if req.opts.icons {
		icon = iconOf(f) + " "
	}
	if req.width > 0 {
		room := req.width - indent - ansi.StringWidth(icon)
		if w := ansi.StringWidth(name + suffix); w > room {
			if ansi.StringWidth(suffix) >= room/2 { // A long link target gives way first
				suffix = ""
			}
			name = truncateMiddle(name, max(room-ansi.StringWidth(suffix), 1))
		}
	}
	text, styled := name+suffix, name+suffix
	if req.styles != nil {
		styled = req.styles.names[kindOf(f)].Render(text)
	}
	if start := styledAt(styled, text); start >= 0 {
		start += len(icon)
		at.name, at.path = [2]int{start, start + len(name)}, f.Shown != ""
		if arrow != "" && suffix != "" {
			at.target = [2]int{start + len(name) + len(arrow), start + len(text)}
		}
	}
	return icon + styled, at
}

// oneLine is err's text on one line.
func oneLine(err error) string { return strings.ReplaceAll(err.Error(), "\n", "; ") }

// sizedEntry is an entry of the folder with what the walk found of its size.
type sizedEntry struct {
	name    string
	dir     bool
	bytes   int64
	partial bool // Something below it was not counted: bytes is a lower bound
	over    bool // A hard link below it may be counted twice
	mount   bool // Another mount: not counted
	reached bool // The walk came to it (false: the budget ran out first)
	counted bool // The pane's count was taken
}

// breakdown is what folderBreakdown found.
type breakdown struct {
	entries    []sizedEntry // Largest first, the ones not reached at the end
	cut        bool         // The budget ran out
	unreadable int          // Entries that could not be read
	firstErr   error
}

// folderBreakdown counts the size of each entry of the local folder path, still the folder
// listed as id, within the budget (see the rules at the top). counted is the pane's sizes
// of folders, by path. It returns ctx's error once ctx ends, every folder closed.
func folderBreakdown(ctx context.Context, path string, id fileID, counted map[string]dirSize) (breakdown, error) {
	var b breakdown
	w, err := openSizeWalk(path, id)
	if err != nil {
		return b, err
	}
	// The folder stays at the bottom of the walk's stack, as in a count of its own, so that
	// the depth and the check for a folder already on the way down count it; its names are
	// taken here, one entry at a time, and the walk below each runs while the stack is
	// higher than it.
	top := w.stack[0]
	names := top.names
	top.names = nil
	defer w.close()

	deadline := time.Now().Add(dirSizeBudget)
	looked := 0
	spent := func() bool {
		return looked >= dirSizeEntries || looked%32 == 0 && time.Now().After(deadline)
	}

	// Look at every entry first, so that the files, which take one look each, come before
	// the folders, which take a walk.
	type entry struct {
		name string
		st   *unix.Statx_t
	}
	var files, dirs []entry
	for i, name := range names {
		if err := ctx.Err(); err != nil {
			return b, err
		}
		if looked++; spent() {
			b.cut = true
			for _, rest := range names[i:] {
				b.entries = append(b.entries, sizedEntry{name: rest})
			}
			break
		}
		st, err := statxAt(top.h.fd(), name)
		switch {
		case errors.Is(err, unix.ENOENT):
			continue
		case err != nil:
			w.fail(&fs.PathError{Op: "statx", Path: top.h.join(name), Err: err})
			b.entries = append(b.entries, sizedEntry{name: name, partial: true, reached: true})
			continue
		}
		if statxMode(st.Mode).IsDir() {
			dirs = append(dirs, entry{name, st})
		} else {
			files = append(files, entry{name, st})
		}
	}
	for _, e := range append(files, dirs...) {
		if err := ctx.Err(); err != nil {
			return b, err
		}
		se := sizedEntry{name: e.name, dir: statxMode(e.st.Mode).IsDir()}
		if b.cut && se.dir { // A file looked at already costs one more look: counted still
			b.entries = append(b.entries, se)
			continue
		}
		se.reached = true
		if ds, ok := counted[filepath.Join(path, e.name)]; se.dir && ok && ds.state == sizeDone &&
			ds.id.stillIs(statxID(e.st)) && ds.mod.Equal(statxMtime(e.st)) && sameMount(top.h, e.name, e.st, w.mount) {
			se.bytes, se.partial, se.over, se.counted = ds.bytes, ds.partial, ds.over, true
			b.entries = append(b.entries, se)
			continue
		}
		before, unreadable := w.bytes, w.unreadable
		w.partial, w.over = false, false
		w.visit(top, e.name)
		if se.dir && len(w.stack) == 1 && w.partial && w.unreadable == unreadable {
			se.mount = true // Not entered, and nothing failed: another mount (see sizeWalk.enter)
		}
		for len(w.stack) > 1 { // step takes one step a call, so it never comes to the top
			if err := ctx.Err(); err != nil {
				return b, err
			}
			if looked++; spent() {
				b.cut = true
				w.partial = true
				for _, d := range w.stack[1:] {
					d.h.close()
				}
				w.stack = w.stack[:1]
				break
			}
			w.step(ctx, 0)
		}
		se.bytes, se.partial, se.over = w.bytes-before, w.partial, w.over
		b.entries = append(b.entries, se)
	}
	b.unreadable, b.firstErr = w.unreadable, w.firstErr
	slices.SortStableFunc(b.entries, func(x, y sizedEntry) int {
		switch {
		case x.reached != y.reached:
			if x.reached {
				return -1
			}
			return 1
		case x.bytes != y.bytes:
			if x.bytes > y.bytes {
				return -1
			}
			return 1
		}
		return strings.Compare(x.name, y.name)
	})
	return b, nil
}

// sameMount reports whether the folder name of dir, found as st, is on the mount m, the
// walk's: a folder on another (a drive mounted there) is never counted, even if a pane
// counted it on its own.
func sameMount(dir *dirHandle, name string, st *unix.Statx_t, m mountKey) bool {
	if unix.Mkdev(st.Dev_major, st.Dev_minor) != m.dev {
		return false
	}
	key, err := mountOf(dir.fd(), name)
	return err == nil && otherMount("", m, key) == nil
}

// lines draws the breakdown in width cells: a heading with the total, then one line per
// entry, largest first, with a bar as long as its size against the largest, its size and
// its share of the total; past dirSizeRows the rest on one line; then the entries not
// reached and what could not be read.
func (b breakdown) lines(width int, ascii bool, st *styles) (out []string, names []docName) {
	g := treeGlyphsFor(ascii)
	var total int64
	var partial, over bool
	var reached []sizedEntry
	notReached := 0
	for _, e := range b.entries {
		if !e.reached {
			notReached++
			continue
		}
		reached = append(reached, e)
		total = saturatingAdd(total, e.bytes)
		partial = partial || e.partial || e.mount
		over = over || e.over
	}
	partial = partial || b.cut
	mark := func(p, o bool) string {
		m := sizeMark(p, o)
		if ascii {
			m = strings.NewReplacer("≥", ">=", "≤", "<=").Replace(m)
		}
		return m
	}
	out = []string{fmt.Sprintf("Size %s%s, by entry:", mark(partial, over), formatBytes(total))}
	if b.cut {
		out = append(out, fmt.Sprintf("Counting stopped after %s or %d entries: sizes are at least these", dirSizeBudget, dirSizeEntries))
	}

	type row struct {
		name           string
		bytes          int64
		partial, over  bool
		mount, counted bool
		entry          bool // The name is an entry's, not a count of the rest
	}
	var rows []row
	for i, e := range reached {
		if i == dirSizeRows-1 && len(reached) > dirSizeRows {
			rest := row{name: fmt.Sprintf("%d more", len(reached)-i)}
			for _, e := range reached[i:] {
				rest.bytes = saturatingAdd(rest.bytes, e.bytes)
				rest.partial = rest.partial || e.partial || e.mount
				rest.over = rest.over || e.over
			}
			rows = append(rows, rest)
			break
		}
		name := safeText(e.name)
		if e.dir {
			name += "/"
		}
		rows = append(rows, row{name: name, bytes: e.bytes, partial: e.partial, over: e.over, mount: e.mount, counted: e.counted, entry: true})
	}
	var largest int64
	nameWidth := 0
	for _, r := range rows {
		largest = max(largest, r.bytes)
		nameWidth = max(nameWidth, ansi.StringWidth(r.name))
	}
	const sizeWidth, shareWidth = 7, 4 // ">=1023K", "100%"
	if width <= 0 {
		width = 80
	}
	nameWidth = min(nameWidth, max(width/3, 8))
	barWidth := width - nameWidth - sizeWidth - shareWidth - 3 // The spaces between
	for _, r := range rows {
		name := truncateMiddle(r.name, nameWidth)
		if r.entry { // The name alone is a text, without a folder's "/"
			names = append(names, nameAt(len(out), 0, strings.TrimSuffix(name, "/"), false))
		}
		name += strings.Repeat(" ", max(nameWidth-ansi.StringWidth(name), 0))
		size := mark(r.partial, r.over) + formatBytes(r.bytes)
		if r.mount {
			size = "mount"
		}
		share := ""
		if total > 0 {
			share = fmt.Sprintf("%d%%", int(float64(r.bytes)/float64(total)*100+0.5))
		}
		line := name + " "
		if barWidth >= 4 {
			bar := sizeBar(r.bytes, largest, barWidth, g)
			if st != nil {
				bar = st.dim.Render(bar)
			}
			line += bar + strings.Repeat(" ", barWidth-ansi.StringWidth(ansi.Strip(bar))) + " "
		}
		line += fmt.Sprintf("%*s %*s", sizeWidth, size, shareWidth, share)
		if r.counted {
			line += " (counted)"
		}
		out = append(out, strings.TrimRight(line, " "))
	}
	if notReached > 0 {
		out = append(out, nEntries(notReached)+" not reached")
	}
	if b.unreadable > 0 {
		out = append(out, safeText(fmt.Sprintf("%s could not be read, the first: %s", nEntries(b.unreadable), oneLine(b.firstErr))))
	}
	if slices.ContainsFunc(reached, func(e sizedEntry) bool { return e.mount }) {
		out = append(out, "A mount is another filesystem: it is not counted")
	}
	return out, names
}

// sizeBar is a bar of n against largest in at most width cells, by eighths of a cell.
func sizeBar(n, largest int64, width int, g treeGlyphs) string {
	if largest <= 0 || n <= 0 {
		return ""
	}
	eighths := int(float64(n) / float64(largest) * float64(width*8))
	eighths = max(eighths, 1) // Something there shows
	return strings.Repeat(g.full, eighths/8) + g.eighths[eighths%8]
}
