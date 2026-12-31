package twin

import (
	"context"
	"fmt"
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// Folder branches ([view] folder_branches, off by default): a folder of a listing that is
// the top of a git repository or worktree shows its HEAD after its name, as the branch
// glyph and "main" (or " [main]" without icons). The HEADs are read by the pane's source,
// if it is a folderHeadSource, in a command after each listing shown (headsCmd); the view
// only draws what folderHeadsMsg installed. A label takes only the cells the whole name
// leaves free in the name's column: it is cut first, then left out, and never cuts the
// name or takes a column's place (see branchLabel).

// folderBranchesOn reports whether the panes show the folders' branches: [view]
// folder_branches, false when unset.
func (v viewConfig) folderBranchesOn() bool { return v.FolderBranches != nil && *v.FolderBranches }

// headsCmd reads the HEADs of the folders pane p lists, or clears them when there are none
// to read: the setting is off, the source cannot tell, or no folder is listed. The heads
// shown stay until the result comes, so a reload does not flicker. A pane has at most one
// read on its way: while one is (headsBusy), another is only noted (headsAgain) and started
// when it returns, for the listing shown then. So a read that hangs (see folder_head.go)
// holds one goroutine, and reloads every second do not pile more up behind it.
func (m *model) headsCmd(p *pane) tea.Cmd {
	src, ok := p.source.(folderHeadSource)
	if !ok || !m.cfg.View.folderBranchesOn() {
		p.heads, p.headsSeq, p.headsAgain, p.headsFor = nil, p.shownSeq, false, ""
		return nil
	}
	var folders []file
	for _, f := range p.all { // Hidden ones too, for when they are shown
		if f.IsDir && !f.IsParent {
			folders = append(folders, f)
		}
	}
	if len(folders) == 0 {
		p.heads, p.headsSeq, p.headsAgain, p.headsFor = nil, p.shownSeq, false, ""
		return nil
	}
	if p.headsBusy {
		p.headsAgain = true
		return nil
	}
	p.headsBusy, p.headsAgain = true, false
	id, seq, source, dir, dirID, key := p.id, p.shownSeq, p.source, p.path, p.dirID, headsKey(p)
	return func() tea.Msg {
		heads := src.FolderHeads(context.Background(), dir, dirID, folders)
		return folderHeadsMsg{paneID: id, seq: seq, source: source, dir: dir, dirID: dirID, key: key, heads: heads}
	}
}

// listedHeadsCmd is headsCmd after a listing of p was installed. A reload of a watcher's
// burst (keepGit) reads them again only if the folders differ from those of the heads
// shown, so a folder that changes all the time does not have its HEADs read every second;
// a HEAD changes inside a subfolder, which the watcher does not see anyway.
func (m *model) listedHeadsCmd(p *pane, keepGit bool) tea.Cmd {
	if keepGit && !p.headsBusy && p.headsFor != "" && p.headsFor == headsKey(p) {
		return nil
	}
	return m.headsCmd(p)
}

// headsKey names the folders pane p lists, for listedHeadsCmd: the directory, its
// identity and the folders' names, sorted.
func headsKey(p *pane) string {
	var names []string
	for _, f := range p.all {
		if f.IsDir && !f.IsParent {
			names = append(names, f.Name)
		}
	}
	slices.Sort(names)
	return fmt.Sprintf("%s\x00%d:%d:%d\x00%s", p.path, p.dirID.dev, p.dirID.ino, p.dirID.btime, strings.Join(names, "\x00"))
}

// sameDir reports whether two identities of a directory are of the same one, or both
// unknown (a source that cannot tell).
func sameDir(a, b fileID) bool { return a.same(b) || (!a.known() && !b.known()) }

// folderHeadsMsg is the HEADs of the folders of the listing number seq of the pane paneID,
// of dir, by path.
type folderHeadsMsg struct {
	paneID, seq int
	source      Source
	dir         string
	dirID       fileID // The identity of dir when read: the heads of a replaced one never show
	key         string // headsKey of the listing read
	heads       map[string]folderHead
}

// apply ends the pane's read, stale or not, and starts the one a later listing asked for;
// it shows the heads in their pane, if it still shows that directory, has no heads of a
// later listing, is still the same directory, and the setting is still on. A hidden tab only ends its read: showing it
// reads it again. A closed tab's result reaches nothing (pane ids are never reused).
func (msg folderHeadsMsg) apply(m *model) tea.Cmd {
	if p := m.hiddenTab(msg.paneID); p != nil {
		p.headsBusy, p.headsAgain = false, false
		return nil
	}
	for _, p := range m.panes() {
		if p.id != msg.paneID {
			continue
		}
		p.headsBusy = false
		if m.cfg.View.folderBranchesOn() && p.source == msg.source && p.path == msg.dir &&
			sameDir(msg.dirID, p.dirID) && msg.seq >= p.headsSeq {
			p.heads, p.headsSeq, p.headsFor = msg.heads, msg.seq, msg.key
		}
		if p.headsAgain {
			return m.headsCmd(p)
		}
	}
	return nil
}

// setFolderBranches switches the folders' branches on or off after the config changed from
// was: on, it reads them for the panes shown; off, it forgets them in every tab.
func (m *model) setFolderBranches(was bool) tea.Cmd {
	now := m.cfg.View.folderBranchesOn()
	if now == was {
		return nil
	}
	var cmds []tea.Cmd
	for _, p := range m.panes() {
		cmds = append(cmds, m.headsCmd(p))
	}
	if !now {
		for _, p := range m.hiddenTabs() { // Read again when shown, if on by then
			p.heads, p.headsFor = nil, ""
		}
	}
	return tea.Batch(cmds...)
}

// branchGlyph is the Nerd Font branch glyph (Powerline's), in front of a folder's branch.
const branchGlyph = "\ue0a0"

// minBranchRef is the fewest cells of a cut ref a label shows besides its "…"; with less
// room the label is left out.
const minBranchRef = 2

// branchLabel is the label of head after a folder's name, in room cells or fewer: " " and
// the branch glyph and a space before the ref with icons, " [ref]" without. The ref is
// drawn through safeText and cut in the middle, keeping at least minBranchRef cells of it;
// with less room the label is "". In a window the ref, as it is cut, is marked as one text
// (bidi.go), the glyph and the brackets outside it.
func branchLabel(h folderHead, room int, icons bool, marks bidiMarks) string {
	if h.ref == "" {
		return ""
	}
	before, after := " [", "]"
	if icons {
		before, after = " "+branchGlyph+" ", ""
	}
	ref := safeText(h.ref)
	room -= ansi.StringWidth(before) + ansi.StringWidth(after)
	// A cut ref keeps at least minBranchRef cells besides its "…", or the label is left out:
	// "[…]" alone says nothing.
	if w := ansi.StringWidth(ref); room < 1 || (w > room && room < minBranchRef+1) {
		return ""
	}
	return before + marks.text(truncateMiddle(ref, room)) + after
}

// branchOf is the label of f's branch in room cells, "" if it has none to show.
func (p pane) branchOf(f file, room int, icons bool, marks bidiMarks) string {
	if f.IsParent || !f.IsDir || p.heads == nil {
		return ""
	}
	h, ok := p.heads[f.Path]
	if !ok {
		return ""
	}
	return branchLabel(h, room, icons, marks)
}
