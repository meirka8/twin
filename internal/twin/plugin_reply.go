package twin

import (
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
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
//   - A focus, a select and a goto apply only if the user gave Twin no input since the
//     request: no key, click, wheel or paste (model.inputs, counted in one place, route;
//     pluginTarget.inputs). They change what the next key acts on, or where it copies to, and
//     whoever pressed anything meant it for the panes as they were, whether it shows yet (a
//     listing, an archive being read, a server being connected to), does not show at all, or
//     was undone. In twin-fm a terminal plugin has the terminal, and what is typed then
//     never reaches Twin (flushInput). A reload, which keeps the folder, still applies,
//     but not to a pane on its way elsewhere (pane.leaving).
//   - Under that rule the state is still compared, for what changes without the user: they
//     are dropped (the log and the notice say why) while a dialog is open, while the pane
//     has a quick search, while it is on its way to another folder, when its cursor entry,
//     its selection or a lost selection is not what it was, and when the keyboard is on the
//     other pane, or was given to or taken from the side panel (pluginTarget).
//   - A goto is held to that for both panes of the request, whichever it is for: it moves the
//     folder the next key acts in, or the one it copies and moves to (userMovedOn). It is
//     checked before any move of the reply is applied, so a reply's own focus on one pane
//     does not stop its goto of the other, and again when its listing comes (pluginGoto,
//     heldGoto), against the panes as the reply left them.
//   - The request's "other" pane is that pane, by its id, whichever side it is on.
//   - Known limit: a pane's entries that went (the plugin removed the one under the cursor,
//     and auto-refresh read the pane again before the moves were done) are a change of state
//     too, so whether a goto applies then depends on which came first.
//   - Once a focus, select or goto has moved a pane, the operations that act on the
//     cursor's entry or the selection (pluginGuarded: copy, move, trash, delete, rename,
//     pack, the user menu, permissions, owner, and every plugin) refuse for
//     pluginMoveGuard, by keyClock, with "press again": a key pressed in the instant the
//     plugin moved things is not taken for a choice of what it moved to. The time counts from
//     the end of the moves, which keys wait for in the queue. action.do checks
//     by name, and the places that choose the work check again (pluginHeld:
//     openUserMenu, runMenuEntry, runPlugin, chmodTargets, chownTargets).
//   - Names are matched byte for byte against the entries the pane shows; "..", a name the
//     pane hides (a filter, hidden files), a name it does not list and a name two entries
//     have (search results) are never taken, and the notice counts what was left out.
//   - A selection a plugin sets to nothing where there was one sets selectionLost, so the
//     cursor's entry does not become the target in its place (as after a reload), and an
//     "add" to a lost selection leaves it lost: only the user's own choice ends it.
//   - After a terminal plugin both panes are read again (it may have changed any file):
//     the panes the moves need are listed (relisting), and once all have answered the moves
//     are applied to those listings (pluginRelistedMsg), so a focus finds files the plugin
//     made. The notice comes with them. A pane with a goto is read again only if it stays.
//     A pane may be on its way to another folder as the plugin ends (in a window Twin was in
//     use while it ran) or go there while the panes are read again. No reread of a plugin's
//     and no move calls it back: the moves wait until the panes they need have no listing on
//     its way (pluginMovesMsg), and are then checked as above; such a pane is read again
//     once its listing has come (rereadCmd, paneRereadMsg).
//   - No reply waits for long: after pluginHoldMax with a pane still loading, in either wait,
//     all its moves are dropped, and the notice and the log say so. The listing of a goto has
//     the same time (pluginGoto.until): one that comes later moves nothing.
//   - A goto lists the path on the local filesystem through loadDirectoryCmd: the pane
//     moves only if the listing works.
//   - Everything the reply names is drawn through safeText where it is shown.
//   - Whose reply it is: whatever could write to the plugin's reply. A program the plugin
//     started outside its group (setsid) may write after the plugin ended, until the pipe is
//     closed; in a window so may a process of the same user that took the terminal's place
//     (terminal_host.go). The rules above are what holds either. What else is known of a
//     terminal plugin in a window (an entry rewritten in place) is in plugin_terminal.go.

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
	// Where the keyboard was: active, the pane was the active one; panel, the side panel had it.
	active, panel bool
	inputs        uint64 // model.inputs
	// going is the pane's request (loadSeq) for the reply's own goto of it, 0 for none: that
	// it is on its way there is not the user's doing.
	going int
}

// targetOf is p as a request describes it.
func (m *model) targetOf(p *pane, sent bool) pluginTarget {
	t := pluginTarget{id: p.id, src: p.source, dir: p.path, dirID: p.dirID, sent: sent,
		selected: maps.Clone(p.selected), lost: p.selectionLost, active: p.active, panel: m.panel.focused, inputs: m.inputs}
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

// changed says why p is not as t described it, "" if it is: what a focus, a select or a goto
// may not apply over (see the top of the file). name is what the reason calls the pane.
func (m *model) changed(t pluginTarget, p *pane, name string) string {
	at := ""
	if f, ok := p.cursorFile(); ok {
		at = f.Path
	}
	switch {
	case len(m.modals) > 0:
		return "a dialog is open"
	case p.typing():
		return name + " has a quick search"
	case p.leaving() && p.pending != t.going:
		return name + " is on its way to another folder"
	case p.active != t.active || m.panel.focused != t.panel:
		return "you switched panes since the plugin started"
	case at != t.cursor || p.selectionLost != t.lost || !maps.Equal(p.selected, t.selected):
		return "the cursor or the selection changed since the plugin started"
	}
	return ""
}

// pressedSince says that the user gave Twin any input since t was made, "" if not. It is
// looked at after what changed, whose reason says more.
func (m *model) pressedSince(t pluginTarget) string {
	if m.inputs != t.inputs {
		return "you pressed a key or clicked since the plugin started"
	}
	return ""
}

// holdsFocus says why a focus or select of the pane p, on what t described, may not apply
// now; "" if it may.
func (m *model) holdsFocus(t pluginTarget, p *pane) string {
	if why := m.changed(t, p, "the pane"); why != "" {
		return why
	}
	return m.pressedSince(t)
}

// userMovedOn says why a goto of the pane i of the request may not apply now, targets being
// the panes as they should still be: holdsFocus's rules for each of the two; "" if it may.
func (m *model) userMovedOn(i int, targets [2]pluginTarget) string {
	for j, t := range targets {
		p, name := m.shownPane(t.id), "the pane"
		if j != i {
			name = "the " + replyPaneNames[j] + " pane"
			if !t.stillOn(p) {
				return fmt.Sprintf("%s is no longer on %s", name, t.dir)
			}
		}
		if why := m.changed(t, p, name); why != "" {
			return why
		}
	}
	return m.pressedSince(targets[i])
}

// pluginHoldMax is how long the moves of a terminal plugin's reply wait for a pane that is
// loading, and a reread after any program (paneRereadMsg); a variable for the tests.
var pluginHoldMax = 5 * time.Second

// needs reports whether the moves need the pane i listed and settled: it has one, or a pane
// has a goto, which looks at both.
func (moves pluginMoves) needs(i int) bool {
	return moves[i].any() || moves[replyActive].gotoPath != "" || moves[replyOther].gotoPath != ""
}

// dropHeld is the note that all the moves of a reply were dropped after pluginHoldMax.
func (m *model) dropHeld(what string) string {
	note := "nothing was moved: a pane was still loading"
	m.logNotice(what + ": " + note)
	return note
}

// startMoves reads the shown panes again after a terminal plugin, those the moves of msg
// need for pluginRelistedMsg, which does them. It waits for a pane of those that has a
// listing on its way, until until (zero: not waiting yet).
func (m *model) startMoves(msg pluginDoneMsg, notes []string, until time.Time) tea.Cmd {
	loading := func(p *pane) bool { return p != nil && p.pending != 0 }
	for i, t := range msg.targets {
		if !msg.moves.needs(i) || !loading(m.shownPane(t.id)) {
			continue
		}
		now := m.keyClock()
		if until.IsZero() {
			until = now.Add(pluginHoldMax)
		}
		if now.Before(until) {
			return m.whenListed(pluginMovesMsg{done: msg, notes: notes, until: until})
		}
		msg.moves = pluginMoves{}
		notes = append(slices.Clone(notes), m.dropHeld(msg.what))
	}
	needed, going := map[int]bool{}, map[int]bool{}
	for i, t := range msg.targets {
		needed[t.id], going[t.id] = msg.moves.needs(i), msg.moves[i].gotoPath != ""
	}
	r := &relisting{all: make(chan struct{})}
	var cmds []tea.Cmd
	for _, p := range m.panes() {
		switch {
		case going[p.id]: // Read again if it stays
		case loading(p):
			cmds = append(cmds, m.rereadLater(p))
		case needed[p.id]:
			cmds = append(cmds, r.list(p.refreshCmd(""))) // The cursor stays on its entry
		default:
			cmds = append(cmds, p.refreshCmd(""))
		}
	}
	return tea.Batch(append(cmds, func() tea.Msg {
		relisted := pluginRelistedMsg{what: msg.what, targets: msg.targets, moves: msg.moves, notes: notes}
		relisted.listings, relisted.late = r.wait()
		return relisted
	})...)
}

// relisting gathers the listings the moves of a reply wait for, each made by a command of
// its own, so that a source that hangs holds up no other pane's.
type relisting struct {
	mu   sync.Mutex
	want int // Asked for and not come yet; set before any command runs
	got  []tea.Msg
	over bool          // Nobody waits any more
	all  chan struct{} // Closed when want comes to 0
}

// list is the command list, its message kept for wait, or handed on as usual if it comes
// after that.
func (r *relisting) list(list tea.Cmd) tea.Cmd {
	r.want++
	return func() tea.Msg {
		msg := list()
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.over {
			return msg
		}
		r.got = append(r.got, msg)
		if r.want--; r.want == 0 {
			close(r.all)
		}
		return nil
	}
}

// wait waits for the listings, at most pluginHoldMax; late says one had not come.
func (r *relisting) wait() (got []tea.Msg, late bool) {
	r.mu.Lock()
	none := r.want == 0
	r.mu.Unlock()
	if !none {
		timer := time.NewTimer(pluginHoldMax)
		defer timer.Stop()
		select {
		case <-r.all:
		case <-timer.C:
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.over = true
	return r.got, r.want > 0
}

// pluginMovesMsg is startMoves again: a pane its moves need had a listing on its way.
type pluginMovesMsg struct {
	done  pluginDoneMsg
	notes []string
	until time.Time // When they are given up
}

func (msg pluginMovesMsg) apply(m *model) tea.Cmd {
	return m.startMoves(msg.done, msg.notes, msg.until)
}

// pluginRelistedMsg is the panes listed again after a terminal plugin, with the moves of
// its reply still to do and the notes of its notice.
type pluginRelistedMsg struct {
	what     string
	targets  [2]pluginTarget
	moves    pluginMoves
	notes    []string
	listings []tea.Msg
	late     bool // A pane did not answer in time: no move is done
}

// apply installs the listings, then does the moves.
func (msg pluginRelistedMsg) apply(m *model) tea.Cmd {
	var cmds []tea.Cmd
	notes := slices.Clone(msg.notes)
	moves := pluginMoves{}
	if msg.late {
		notes = append(notes, m.dropHeld(msg.what))
	} else {
		// Before the listings, which may change a cursor themselves. A pane the user has sent
		// elsewhere since (leaving) is seen here as well: no listing below ends that.
		var more []string
		moves, more = m.checkGotos(msg.what, msg.targets, msg.moves)
		notes = append(notes, more...)
	}
	for _, l := range msg.listings {
		if r, ok := l.(result); ok {
			cmds = append(cmds, r.apply(m))
		}
	}
	for i := range moves {
		moves[i].reload = false // They were all read again
		if p := m.shownPane(msg.targets[i].id); p != nil && msg.moves[i].gotoPath != "" && moves[i].gotoPath == "" {
			cmds = append(cmds, m.rereadCmd(p)) // Left out for its goto
		}
	}
	more, said := m.doMoves(msg.what, msg.targets, moves, true)
	cmds = append(cmds, more...)
	if notes = append(notes, said...); len(notes) > 0 {
		cmds = append(cmds, m.notify(msg.what+": "+strings.Join(notes, "; ")))
	}
	return tea.Batch(cmds...)
}

// rereadCmd reads p again, after the listing on its way to it, if any: it never calls the
// pane back from where the user is taking it.
func (m *model) rereadCmd(p *pane) tea.Cmd {
	if p.pending != 0 {
		return m.rereadLater(p)
	}
	return p.refreshCmd("")
}

// checkGotos is moves without the gotos that may not apply (the log says why, and notes,
// for the notice, where the user should know): the pane is no longer on what the request
// described, or userMovedOn. Called before any move of the reply is done.
func (m *model) checkGotos(what string, targets [2]pluginTarget, moves pluginMoves) (pluginMoves, []string) {
	var notes []string
	for i, mv := range moves {
		if mv.gotoPath == "" {
			continue
		}
		t := targets[i]
		if !t.sent || !t.stillOn(m.shownPane(t.id)) {
			m.logNotice(fmt.Sprintf("%s: its goto of the %s pane was dropped: the pane is no longer on %s", what, replyPaneNames[i], t.dir))
			moves[i] = paneMoves{}
			continue
		}
		if why := m.userMovedOn(i, targets); why != "" {
			note := fmt.Sprintf("the %s pane stayed where it is: %s", replyPaneNames[i], why)
			m.logNotice(what + ": " + note)
			notes = append(notes, note)
			moves[i] = paneMoves{}
		}
	}
	return moves, notes
}

// gotoMove is the listing of the goto mv for the pane i, which checkGotos let through.
// expect is the panes as the reply left them, shared by its gotos; ran: a terminal plugin's.
func (m *model) gotoMove(what string, i int, expect *[2]pluginTarget, mv paneMoves, ran bool) tea.Cmd {
	p := m.shownPane(expect[i].id)
	focus := ""
	if mv.gotoName != "" {
		focus = filepath.Join(mv.gotoPath, mv.gotoName)
	}
	list := p.loadDirectoryCmd(localFS{}, mv.gotoPath, focus)
	expect[i].going = p.loadSeq
	g := &pluginGoto{what: what, pane: i, expect: expect, seq: p.loadSeq, until: m.keyClock().Add(pluginHoldMax), ran: ran}
	return func() tea.Msg {
		out := list()
		if msg, ok := out.(directoryLoadedMsg); ok {
			msg.byPlugin = g
			return msg
		}
		return out
	}
}

// pluginGoto marks the listing of a plugin's goto (directoryLoadedMsg.byPlugin). What
// checkGotos looked at is checked again when the listing comes (heldGoto), since the user
// may have acted meanwhile: the pane moves only if the two panes are still as the reply left
// them, the listing is still the last its pane asked for, and it came in time.
type pluginGoto struct {
	what string
	pane int // replyActive or replyOther
	// expect is the two panes as the reply left them. Its gotos share it: one that lands
	// (landed) is no change of the user's to the other. Only Update touches it, in place:
	// this relies on each message being applied once.
	expect *[2]pluginTarget
	seq    int       // The pane's loadSeq for the listing
	until  time.Time // By keyClock: it moves nothing if it comes later
	ran    bool      // After a terminal plugin: a pane that stays is read again
}

// heldGoto reports whether msg is a plugin's goto that may not move its pane now, and the
// command to run then: the notice (none when the pane simply moved on, which the log says).
func (m *model) heldGoto(msg directoryLoadedMsg) (held bool, cmd tea.Cmd) {
	g := msg.byPlugin
	if g == nil {
		return false, nil
	}
	p := m.shownPane(msg.paneID)
	last := p != nil && p.loadSeq == g.seq
	if p == nil { // Under another tab: nothing is on its way any more, so it is read when shown
		if tab := m.hiddenTab(msg.paneID); tab != nil && tab.pending == msg.seq {
			tab.pending = 0
		}
	}
	var cmds []tea.Cmd
	if !last || !g.expect[g.pane].stillOn(p) {
		m.logNotice(fmt.Sprintf("%s: its goto of the %s pane was dropped: the pane moved on before the folder was listed", g.what, replyPaneNames[g.pane]))
	} else {
		why := m.userMovedOn(g.pane, *g.expect)
		if why == "" && !m.keyClock().Before(g.until) {
			why = "the folder took too long to list"
		}
		if why == "" {
			return false, nil
		}
		note := fmt.Sprintf("%s: the %s pane stayed where it is: %s", g.what, replyPaneNames[g.pane], why)
		m.logNotice(note)
		cmds = append(cmds, m.notify(note))
	}
	if last {
		p.pending = 0
		if g.ran {
			cmds = append(cmds, m.rereadCmd(p))
		}
	}
	return true, tea.Batch(cmds...)
}

// landed notes that the goto g moved its pane p: see pluginGuarded.
func (m *model) landed(g *pluginGoto, p *pane) {
	g.expect[g.pane] = m.targetOf(p, true)
	m.pluginMoved = m.keyClock()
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
	moves, notes = m.checkGotos(what, targets, moves)
	cmds, more := m.doMoves(what, targets, moves, false)
	return cmds, append(notes, more...)
}

// doMoves is applyMoves once checkGotos took out the gotos that may not apply. ran: after a
// terminal plugin.
func (m *model) doMoves(what string, targets [2]pluginTarget, moves pluginMoves, ran bool) (cmds []tea.Cmd, notes []string) {
	moved := false
	for i, mv := range moves {
		t := targets[i]
		if !mv.any() || !t.sent || mv.gotoPath != "" {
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
				moved = true
				entries := p.entryNames()
				if mv.selecting {
					notes = append(notes, p.selectNamed(entries, mv.names, mv.selectAdd)...)
				}
				if mv.focus != "" {
					if note := p.focusNamed(entries, mv.focus); note != "" {
						notes = append(notes, note)
					}
				}
			}
		}
		switch {
		case !mv.reload:
		case p.leaving(): // It would call the pane back
			m.logNotice(fmt.Sprintf("%s: its reload of the %s pane was left out: the pane is on its way to another folder", what, replyPaneNames[i]))
		default:
			cmds = append(cmds, p.refreshCmd(""))
		}
	}
	if moved { // Once all is done: a large select takes a while. See pluginGuarded
		m.pluginMoved = m.keyClock()
	}
	expect := new([2]pluginTarget)
	for i, t := range targets {
		if p := m.shownPane(t.id); p != nil {
			expect[i] = m.targetOf(p, t.sent)
		}
	}
	for i, mv := range moves {
		if mv.gotoPath != "" {
			cmds = append(cmds, m.gotoMove(what, i, expect, mv, ran))
		}
	}
	return cmds, notes
}

// entryNames finds a pane's entries by name: the index in p.files of each it lists once, or
// entryTwice or entryHidden. ".." is none of them.
type entryNames map[string]int

const (
	entryTwice  = -1 // The pane lists two of that name
	entryHidden = -2 // It has it, and does not show it
)

// entryNames looks at each entry of p once, for any number of names.
func (p *pane) entryNames() entryNames {
	names := make(entryNames, len(p.all))
	for i, f := range p.files {
		if f.IsParent {
			continue
		}
		if _, twice := names[f.Name]; twice {
			i = entryTwice
		}
		names[f.Name] = i
	}
	for _, f := range p.all {
		if _, shown := names[f.Name]; !shown && !f.IsParent {
			names[f.Name] = entryHidden
		}
	}
	if c := perfHooks.Load(); c != nil {
		c.entryNames.Add(int64(len(p.files) + len(p.all)))
	}
	return names
}

// find is the index in the pane's files of the entry name, or why not.
func (n entryNames) find(name string) (int, string) {
	switch i, ok := n[name]; {
	case !ok:
		return -1, "missing"
	case i == entryTwice:
		return -1, "twice"
	case i == entryHidden:
		return -1, "hidden"
	default:
		return i, ""
	}
}

// focusNamed puts p's cursor on its entry name, and says why not if it cannot.
func (p *pane) focusNamed(entries entryNames, name string) string {
	i, why := entries.find(name)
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
func (p *pane) selectNamed(entries entryNames, names []string, add bool) []string {
	sel := map[string]fileID{}
	if add && p.selected != nil {
		sel = maps.Clone(p.selected)
	}
	had := len(p.selected) > 0
	var missing, hidden, twice int
	picked := 0
	for _, name := range names {
		i, why := entries.find(name)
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
