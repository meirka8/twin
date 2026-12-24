package twin

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"time"

	tea "charm.land/bubbletea/v2"
)

// What a plugin's reply does to the panes (the moves of plugin_contract.go): put a cursor
// on an entry, select entries, list a local folder, list a folder again. The rules:
//
//   - Only the interface moves. Twin never changes a file on a plugin's say: a selection
//     or a cursor is what the user's next operation acts on, and that operation checks its
//     targets again as it always does (unchanged); a goto lists a folder like a favorite.
//   - A move is for the pane the request described (pluginTarget: the pane's id, source,
//     folder and the folder's identity when the plugin started). It applies only while that
//     pane is shown and still on that folder of that source, the same folder (not one put
//     at its path since); otherwise it is dropped, and the log says so. A pane hidden as a
//     tab counts as moved on.
//   - A focus and a select change what the next key acts on, so they are held to more:
//     they are dropped (the log and the notice say why) while a dialog is open, while the
//     pane has a quick search, and when the pane's cursor entry, its selection or a lost
//     selection is not what it was when the plugin started (pluginTarget.cursor, selected,
//     lost): the user moved on, and a selection appearing under the next key would act on
//     what the user never chose. A goto is dropped the same way while a dialog is open or
//     the pane has a quick search: the pane would move under the next key. It is checked
//     twice, when the reply comes and when its listing does (pluginGoto, heldGoto), since
//     a dialog may open in between. A reload, which keeps the folder, still applies.
//   - Once a focus, select or goto has moved a pane, the operations that act on the
//     cursor's entry or the selection (pluginGuarded: copy, move, trash, delete, rename,
//     pack, the user menu, permissions, owner, and every plugin) refuse for
//     pluginMoveGuard, by keyClock, with "press again": a key pressed in the instant the
//     plugin moved things is not taken for a choice of what it moved to. action.do checks
//     by name, and the places that choose the work check again (pluginHeld:
//     openUserMenu, runMenuEntry, runPlugin, chmodTargets, chownTargets).
//   - Names are matched byte for byte against the entries the pane shows; "..", a name the
//     pane hides (a filter, hidden files), a name it does not list and a name two entries
//     have (search results) are never taken, and the notice counts what was left out.
//   - A selection a plugin sets to nothing where there was one sets selectionLost, so the
//     cursor's entry does not become the target in its place (as after a reload), and an
//     "add" to a lost selection leaves it lost: only the user's own choice ends it.
//   - After a terminal plugin both panes are read again (it may have changed any file):
//     the gotos are asked for first, then the other panes are listed in one command
//     (pluginRelistedMsg), and the focus and select apply to those listings, so they find
//     files the plugin made. The notice comes with them.
//   - A goto lists the path on the local filesystem through loadDirectoryCmd: the pane
//     moves only if the listing works.
//   - Everything the reply names is drawn through safeText where it is shown.

// pluginTarget is a pane as the request described it, for the reply's moves.
type pluginTarget struct {
	id    int
	src   Source
	dir   string
	dirID fileID
	sent  bool // The request has it (the other pane may not be sent)
	// What the next key would act on: the cursor's entry ("" for none), the selection and
	// whether it was lost.
	cursor   string
	selected map[string]fileID
	lost     bool
}

// targetOf is p as a request describes it.
func targetOf(p *pane, sent bool) pluginTarget {
	t := pluginTarget{id: p.id, src: p.source, dir: p.path, dirID: p.dirID, sent: sent,
		selected: maps.Clone(p.selected), lost: p.selectionLost}
	if f, ok := p.cursorFile(); ok {
		t.cursor = f.Path
	}
	return t
}

// shownPane is the shown pane with id, nil if none is (a closed or hidden tab).
func (m *model) shownPane(id int) *pane {
	for _, p := range m.panes() {
		if p.id == id {
			return p
		}
	}
	return nil
}

// stillOn reports whether p still shows what t described.
func (t pluginTarget) stillOn(p *pane) bool {
	return paneSpot{src: t.src, dir: t.dir, dirID: t.dirID}.shownBy(p)
}

// paneSpot is the folder a pane shows.
type paneSpot struct {
	src   Source
	dir   string
	dirID fileID
}

// spotOf is the folder p shows, nil for no pane.
func spotOf(p *pane) *paneSpot {
	if p == nil {
		return nil
	}
	return &paneSpot{src: p.source, dir: p.path, dirID: p.dirID}
}

// shownBy reports whether p shows the folder s: the same source, path and folder there.
func (s paneSpot) shownBy(p *pane) bool {
	if p == nil || p.source != s.src || p.path != s.dir {
		return false
	}
	if s.dirID.known() != p.dirID.known() {
		return false
	}
	return !s.dirID.known() || s.dirID.same(p.dirID)
}

// holdsFocus says why a focus or select of the pane p, on what t described, may not apply
// now; "" if it may (see the top of the file).
func (m *model) holdsFocus(t pluginTarget, p *pane) string {
	at := ""
	if f, ok := p.cursorFile(); ok {
		at = f.Path
	}
	switch {
	case len(m.modals) > 0:
		return "a dialog is open"
	case p.typing():
		return "the pane has a quick search"
	case at != t.cursor || p.selectionLost != t.lost || !maps.Equal(p.selected, t.selected):
		return "the cursor or the selection changed since the plugin started"
	}
	return ""
}

// startMoves does the gotos of a reply after a terminal plugin, and returns the command
// that lists the other shown panes again for the rest of the moves (pluginRelistedMsg).
func (m *model) startMoves(msg pluginDoneMsg, notes []string) tea.Cmd {
	var cmds []tea.Cmd
	going := map[int]bool{}
	rest := msg.moves
	for i, mv := range msg.moves {
		if mv.gotoPath == "" {
			continue
		}
		rest[i] = paneMoves{}
		cmd, note := m.gotoMove(msg.what, i, msg.targets[i], mv)
		if cmd != nil {
			going[msg.targets[i].id] = true
			cmds = append(cmds, cmd)
		}
		if note != "" {
			notes = append(slices.Clone(notes), note)
		}
	}
	for i := range rest {
		rest[i].reload = false // They are all read again
	}
	var lists []tea.Cmd
	for _, p := range m.panes() {
		if !going[p.id] {
			lists = append(lists, p.refreshCmd("")) // The cursor stays on its entry
		}
	}
	relisted := pluginRelistedMsg{what: msg.what, targets: msg.targets, moves: rest, notes: notes}
	return tea.Batch(append(cmds, func() tea.Msg {
		for _, list := range lists {
			relisted.listings = append(relisted.listings, list())
		}
		return relisted
	})...)
}

// pluginRelistedMsg is the panes listed again after a terminal plugin, with the moves of
// its reply still to do and the notes of its notice.
type pluginRelistedMsg struct {
	what     string
	targets  [2]pluginTarget
	moves    pluginMoves
	notes    []string
	listings []tea.Msg
}

// apply installs the listings, then does the moves.
func (msg pluginRelistedMsg) apply(m *model) tea.Cmd {
	var cmds []tea.Cmd
	for _, l := range msg.listings {
		if r, ok := l.(result); ok {
			cmds = append(cmds, r.apply(m))
		}
	}
	more, notes := m.applyMoves(msg.what, msg.targets, msg.moves)
	cmds = append(cmds, more...)
	if notes = append(slices.Clone(msg.notes), notes...); len(notes) > 0 {
		cmds = append(cmds, m.notify(msg.what+": "+strings.Join(notes, "; ")))
	}
	return tea.Batch(cmds...)
}

// gotoMove is the listing of a reply's goto for the pane i of the request, nil when it is
// dropped (the log says why, and note, for the notice, when the user should know): the pane
// is no longer on what the request described, or a dialog is open or the pane has a quick
// search, where the next key would act on the new folder's entry.
func (m *model) gotoMove(what string, i int, t pluginTarget, mv paneMoves) (cmd tea.Cmd, note string) {
	p := m.shownPane(t.id)
	if !t.sent || !t.stillOn(p) {
		m.logNotice(fmt.Sprintf("%s: its goto of the %s pane was dropped: the pane is no longer on %s", what, replyPaneNames[i], t.dir))
		return nil, ""
	}
	why := ""
	switch {
	case len(m.modals) > 0:
		why = "a dialog is open"
	case p.typing():
		why = "the pane has a quick search"
	}
	if why != "" {
		note = fmt.Sprintf("the %s pane stayed where it is: %s", replyPaneNames[i], why)
		m.logNotice(what + ": " + note)
		return nil, note
	}
	focus := ""
	if mv.gotoName != "" {
		focus = filepath.Join(mv.gotoPath, mv.gotoName)
	}
	list := p.loadDirectoryCmd(localFS{}, mv.gotoPath, focus)
	g := &pluginGoto{what: what, pane: i, target: t, seq: p.loadSeq}
	return func() tea.Msg {
		out := list()
		if msg, ok := out.(directoryLoadedMsg); ok {
			msg.byPlugin = g
			return msg
		}
		return out
	}, ""
}

// pluginGoto marks the listing of a plugin's goto (directoryLoadedMsg.byPlugin). The check
// of gotoMove is made again when the listing comes (heldGoto), since the user may have
// opened a dialog meanwhile: the pane moves only if no dialog is open, the pane has no
// quick search, it is still on what the request described, and the listing is still the
// last it asked for.
type pluginGoto struct {
	what   string
	pane   int // replyActive or replyOther
	target pluginTarget
	seq    int // The pane's loadSeq for the listing
}

// heldGoto reports whether msg is a plugin's goto that may not move its pane now, and the
// notice to show then ("" when the pane simply moved on, which the log says).
func (m *model) heldGoto(msg directoryLoadedMsg) (held bool, note string) {
	g := msg.byPlugin
	if g == nil {
		return false, ""
	}
	p := m.shownPane(msg.paneID)
	why := ""
	switch {
	case p == nil || p.loadSeq != g.seq || !g.target.stillOn(p):
		m.logNotice(fmt.Sprintf("%s: its goto of the %s pane was dropped: the pane moved on before the folder was listed", g.what, replyPaneNames[g.pane]))
		if p != nil && p.loadSeq == g.seq {
			p.pending = 0
		}
		return true, ""
	case len(m.modals) > 0:
		why = "a dialog is open"
	case p.typing():
		why = "the pane has a quick search"
	default:
		return false, ""
	}
	p.pending = 0
	note = fmt.Sprintf("%s: the %s pane stayed where it is: %s", g.what, replyPaneNames[g.pane], why)
	m.logNotice(note)
	return true, note
}

// pluginMoveGuard is how long after a plugin moved the panes the operations of
// pluginGuarded refuse (see model.pluginMoved).
const pluginMoveGuard = 500 * time.Millisecond

// pluginGuarded are the actions that act on the cursor's entry or the selection, which a
// plugin's reply may just have changed. A plugin's own action (pluginPrefix) is one too
// (isPluginGuarded). The places that choose the work check again (pluginHeld): opening the
// user menu and running its entry, running a plugin, opening Permissions and Owner, so
// that a way there other than the action (the menu's own keys, the palette) is held too.
var pluginGuarded = map[string]bool{
	"copy": true, "move": true, "trash": true, "trash_ask": true, "delete_permanently": true,
	"rename": true, "multi_rename": true, "pack": true,
	"user_menu": true, "chmod": true, "chown": true,
}

// isPluginGuarded reports whether the action called name refuses for pluginMoveGuard after
// a plugin moved the panes.
func isPluginGuarded(name string) bool {
	return pluginGuarded[name] || strings.HasPrefix(name, pluginPrefix)
}

// pluginJustMoved reports whether a plugin moved the panes less than pluginMoveGuard ago.
func (m *model) pluginJustMoved() bool {
	return !m.pluginMoved.IsZero() && m.keyClock().Sub(m.pluginMoved) < pluginMoveGuard
}

// pluginHeldNotice is what a guarded operation says while pluginJustMoved.
const pluginHeldNotice = "A plugin just changed the panes; press again"

// pluginHeld is the guard where an operation chooses its work: while pluginJustMoved it
// shows pluginHeldNotice and returns true, and the caller returns cmd and does nothing.
func (m *model) pluginHeld() (cmd tea.Cmd, held bool) {
	if !m.pluginJustMoved() {
		return nil, false
	}
	return m.notify(pluginHeldNotice), true
}

// applyMoves does the reply's moves on the panes still on what the request described (see
// the top of the file), and returns the commands (listings) and what to tell the user.
func (m *model) applyMoves(what string, targets [2]pluginTarget, moves pluginMoves) (cmds []tea.Cmd, notes []string) {
	for i, mv := range moves {
		t := targets[i]
		if !mv.any() || !t.sent {
			continue
		}
		if mv.gotoPath != "" {
			cmd, note := m.gotoMove(what, i, t, mv)
			if cmd != nil {
				cmds = append(cmds, cmd)
			}
			if note != "" {
				notes = append(notes, note)
			}
			continue
		}
		p := m.shownPane(t.id)
		if !t.stillOn(p) {
			m.logNotice(fmt.Sprintf("%s: its moves of the %s pane were dropped: the pane is no longer on %s", what, replyPaneNames[i], t.dir))
			continue
		}
		if mv.selecting || mv.focus != "" {
			if why := m.holdsFocus(t, p); why != "" {
				line := fmt.Sprintf("the cursor and selection of the %s pane were left as they are: %s", replyPaneNames[i], why)
				m.logNotice(what + ": " + line)
				notes = append(notes, line)
			} else {
				m.pluginMoved = m.keyClock() // See pluginGuarded
				if mv.selecting {
					notes = append(notes, p.selectNamed(mv.names, mv.selectAdd)...)
				}
				if mv.focus != "" {
					if note := p.focusNamed(mv.focus); note != "" {
						notes = append(notes, note)
					}
				}
			}
		}
		if mv.reload {
			cmds = append(cmds, p.refreshCmd(""))
		}
	}
	return cmds, notes
}

// namedEntry finds name among the entries p lists: its index in p.files, or why not.
func (p *pane) namedEntry(name string) (int, string) {
	at, count := -1, 0
	for i, f := range p.files {
		if !f.IsParent && f.Name == name {
			at, count = i, count+1
		}
	}
	switch {
	case count > 1:
		return -1, "twice"
	case count == 1:
		return at, ""
	}
	for _, f := range p.all {
		if !f.IsParent && f.Name == name {
			return -1, "hidden"
		}
	}
	return -1, "missing"
}

// focusNamed puts p's cursor on its entry name, and says why not if it cannot.
func (p *pane) focusNamed(name string) string {
	i, why := p.namedEntry(name)
	switch why {
	case "twice":
		return fmt.Sprintf("the cursor stayed: two entries are named %q", name)
	case "hidden":
		return fmt.Sprintf("the cursor stayed: %q is hidden", name)
	case "missing":
		return fmt.Sprintf("the cursor stayed: %q is not in the folder", name)
	}
	p.endTyping()
	p.cursor = i
	p.followCursor()
	return ""
}

// selectNamed selects p's entries names, making them the selection or adding them to it,
// and says what it left out and what it selected.
func (p *pane) selectNamed(names []string, add bool) []string {
	sel := map[string]fileID{}
	if add && p.selected != nil {
		sel = maps.Clone(p.selected)
	}
	had := len(p.selected) > 0
	var missing, hidden, twice int
	picked := 0
	for _, name := range names {
		i, why := p.namedEntry(name)
		switch why {
		case "twice":
			twice++
			continue
		case "hidden":
			hidden++
			continue
		case "missing":
			missing++
			continue
		}
		f := p.files[i]
		if _, was := sel[f.Path]; !was {
			sel[f.Path] = f.ID
		}
		picked++
	}
	p.endTyping()
	p.selected = sel // A new map: an older model may share the old one
	switch {
	case picked > 0 && !add: // An add to a lost selection leaves it lost
		p.selectionLost = false
	case had && len(sel) == 0:
		p.selectionLost = true // Never the cursor's entry in place of a selection
	}
	notes := []string{fmt.Sprintf("%s selected", plural(len(p.selectedFiles()), "item"))}
	var left []string
	if missing > 0 {
		left = append(left, fmt.Sprintf("%d not in the folder", missing))
	}
	if hidden > 0 {
		left = append(left, fmt.Sprintf("%d hidden", hidden))
	}
	if twice > 0 {
		left = append(left, fmt.Sprintf("%d named twice", twice))
	}
	if len(left) > 0 {
		notes = append(notes, "names left out: "+strings.Join(left, ", "))
	}
	return notes
}
