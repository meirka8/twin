package twin

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"charm.land/bubbles/v2/textinput"
	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/sahilm/fuzzy"
)

// The Connect dialog (Alt+S, the palette's SFTP Connect, sftp_connect): in place of the
// active pane, a field for [user@]host[:port][/path] and under it the recent targets and
// the hosts of ~/.ssh/config, narrowed down by a fuzzy match of what is typed.
//
// The rules:
//   - What is typed is read by parseSSHTarget as it is typed: the line under the field says
//     what Enter will connect to, or why it cannot. Up and Down pick an entry of the list
//     instead (Up from the first goes back to the field); typing goes back to the field.
//   - Enter connects the typed target or the picked entry; Ctrl+T logs in in the terminal
//     first (connectInTerminal), for a host that asks for a password or a host key. Tab
//     puts the picked entry in the field, or completes the host name typed from the
//     config's hosts. Delete on a recent target forgets it (in the field it deletes).
//   - A new connection is made in a command (dialSFTP), numbered (dial); the dialog stays,
//     saying it is connecting, and takes only Esc meanwhile. connectReplyMsg closes it once
//     connected (sftpConnectedMsg names the pane), leaves a target that needs the terminal
//     to the login offer (offerSFTPLogin), and makes any other failure the dialog's note.
//     The failure also goes to the log (logNotice), on purpose and without a toast: the
//     note is where the user looks, the log keeps it. A reply for another dial applies as it
//     would without the dialog. A connection that a pane holds already is shared, and an
//     error startSFTP reports at once is a toast: either way the dialog closes at once.
//     After Esc the connection goes on and its result applies as without the dialog.
//   - The drive picker's hosts connect through the same dialSFTP (connectHost).
//   - Recent targets are the last recentRemotesMax connected (sftpConnectedMsg calls
//     rememberRemote), newest first, in state.json (state.Remotes): host, user, port and
//     folder only, never a password. Each is checked on load (validRemotes) and one that
//     is not a target ssh can be given is left out. Each save replays all of this
//     session's changes (remoteSaves.onto) on the file's list, through mergeState, and is
//     numbered by nextSave: one older than the last written (remoteWrites) is left out, so
//     a forget always wins over a remember asked for before it, a left-out save loses
//     nothing, and other Twins' targets are kept. saveOnExit replays them once more when
//     the last save was not written. The numbering is their own, so it never makes
//     updateState drop a save of the favorites.
//   - A paste of several lines, or of text that would not draw as itself, is refused with a
//     note: the field draws what it holds as it is.
//   - Everything from the config, the state and the typed text is drawn through safeText.

// connectAction is the name of the action that opens the dialog.
const connectAction = "sftp_connect"

// recentRemotesMax is how many recent targets are kept.
const recentRemotesMax = 10

// remotePathMax is the longest folder a recent target keeps.
const remotePathMax = 4096

// savedRemote is a recent target as state.json keeps it.
type savedRemote struct {
	Host string `json:"host"`
	User string `json:"user,omitempty"`
	Port int    `json:"port,omitempty"`
	Path string `json:"path,omitempty"` // Absolute; "" for the remote home
}

func (r savedRemote) target() sshTarget { return sshTarget{host: r.Host, user: r.User, port: r.Port} }

// valid says whether r is a target ssh can be given, with a clean absolute folder or none.
func (r savedRemote) valid() bool {
	if r.target().check() != nil || r.Port < 0 || len(r.Path) > remotePathMax || !utf8.ValidString(r.Path) {
		return false
	}
	// A folder that would not draw as itself (a control character, say) is not kept: Tab
	// puts it in the field.
	return r.Path == "" || path.IsAbs(r.Path) && path.Clean(r.Path) == r.Path && drawsAsItself(r.Path)
}

// noteNotShown is the note for text refused by drawsAsItself.
const noteNotShown = "Not taken: it holds characters that cannot be shown"

// drawsAsItself says whether safeText leaves s as it is.
func drawsAsItself(s string) bool { return safeText(s) == s }

// remoteOf is the recent target of a connection to t on dir, where home is the remote
// home (kept as "").
func remoteOf(t sshTarget, home, dir string) savedRemote {
	if dir == home {
		dir = ""
	}
	return savedRemote{Host: t.host, User: t.user, Port: t.port, Path: dir}
}

// validRemotes is rs less what is not valid and the later entries of a target, at most
// recentRemotesMax.
func validRemotes(rs []savedRemote) []savedRemote {
	var out []savedRemote
	for _, r := range rs {
		if len(out) == recentRemotesMax {
			break
		}
		if r.valid() && !slices.ContainsFunc(out, func(o savedRemote) bool { return o.target() == r.target() }) {
			out = append(out, r)
		}
	}
	return out
}

// withRemote is rs with r first, in place of the entry of its target.
func withRemote(rs []savedRemote, r savedRemote) []savedRemote {
	return validRemotes(append([]savedRemote{r}, rs...))
}

// withoutRemote is rs less the entry of t.
func withoutRemote(rs []savedRemote, t sshTarget) []savedRemote {
	return slices.DeleteFunc(slices.Clone(rs), func(r savedRemote) bool { return r.target() == t })
}

// targetText is t and dir written as the dialog's field reads them back.
func targetText(t sshTarget, dir string) string {
	host := t.host
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	s := host
	if t.user != "" {
		s = t.user + "@" + s
	}
	if t.port != 0 {
		s += ":" + strconv.Itoa(t.port)
	}
	if dir != "" && !strings.HasPrefix(dir, "/") {
		return s + ":" + dir // host:path, relative to the home
	}
	return s + dir
}

// remoteSaves is this session's part of the recent targets: what it connected to and what
// it forgot. Every save of them replays both on the file's list (onto), as saveOnExit does,
// so a save that updateState drops for a newer one loses nothing, and a forget is never
// undone by a remember asked for before it.
type remoteSaves struct {
	mine      []savedRemote      // Connected to this session, newest first
	forgotten map[sshTarget]bool // Forgotten this session and not connected to since
	asked     int                // The nextSave number of the last save asked for
}

// onto is the list of recent targets the file holds after this session's changes: mine
// first, then the file's own less what was forgotten.
func (r remoteSaves) onto(file []savedRemote) []savedRemote {
	var kept []savedRemote
	for _, f := range validRemotes(file) {
		if !r.forgotten[f.target()] {
			kept = append(kept, f)
		}
	}
	return validRemotes(append(slices.Clone(r.mine), kept...))
}

// touched says whether this session changed the recent targets.
func (r remoteSaves) touched() bool { return len(r.mine) > 0 || len(r.forgotten) > 0 }

// rememberRemote puts the connection to t on dir first among the recent targets and
// returns the command that saves them.
func (m *model) rememberRemote(t sshTarget, home, dir string) tea.Cmd {
	r := remoteOf(t, home, dir)
	if !r.valid() {
		return nil
	}
	m.remotes = withRemote(m.remotes, r)
	m.remoteSaves.mine = withRemote(m.remoteSaves.mine, r)
	if m.remoteSaves.forgotten[t] {
		m.remoteSaves.forgotten = maps.Clone(m.remoteSaves.forgotten)
		delete(m.remoteSaves.forgotten, t)
	}
	return m.saveRemotes()
}

// forgetRemote takes t out of the recent targets, here and in the state file.
func (m *model) forgetRemote(t sshTarget) tea.Cmd {
	m.remotes = withoutRemote(m.remotes, t)
	m.remoteSaves.mine = withoutRemote(m.remoteSaves.mine, t)
	m.remoteSaves.forgotten = maps.Clone(m.remoteSaves.forgotten)
	if m.remoteSaves.forgotten == nil {
		m.remoteSaves.forgotten = make(map[sshTarget]bool)
	}
	m.remoteSaves.forgotten[t] = true
	return m.saveRemotes()
}

// remoteWrites is, per state file, the number of the last save of the recent targets
// written; read and changed only under stateSaves' lock (in a change of mergeState or
// updateState). Their own numbering, not updateState's: a save of the recent targets
// must not make updateState drop an older save of the favorites, nor the other way round.
var remoteWrites = make(map[string]int)

// saveRemotes writes this session's recent targets onto the state file's, in a command,
// through mergeState and numbered by nextSave: one older than the last written is left
// out, since that one replayed the same changes and later ones. Without a state file, or
// with one that could not be read at start, they are kept for the session only.
func (m *model) saveRemotes() tea.Cmd {
	if m.statePath == "" || m.stateUnread {
		return nil
	}
	path, seq, saves := m.statePath, nextSave(), m.remoteSaves // mine and forgotten are never changed in place
	m.remoteSaves.asked = seq
	return func() tea.Msg {
		msg := remotesSavedMsg{seq: seq}
		msg.err = mergeState(path, func(st *state) {
			if seq <= remoteWrites[path] {
				return // A later save replayed this one's changes
			}
			st.Remotes = saves.onto(st.Remotes)
			remoteWrites[path] = seq
			msg.saved, msg.wrote = slices.Clone(st.Remotes), true
		})
		return msg
	}
}

// remotesUnsaved is saveOnExit's part: this session's recent targets onto st's, when the
// last save asked for was not written. Called under stateSaves' lock.
func (m model) remotesUnsaved(st *state) {
	if m.remoteSaves.touched() && m.remoteSaves.asked > remoteWrites[m.statePath] {
		st.Remotes = m.remoteSaves.onto(st.Remotes)
	}
}

// remotesSavedMsg reports the save seq of the recent targets: saved is what the file holds
// now, when it was written (wrote); a dropped save wrote nothing.
type remotesSavedMsg struct {
	seq   int
	saved []savedRemote
	wrote bool
	err   error
}

// apply takes the file's list, other Twins' targets included, from the last save asked for
// only: an older one's list is out of date.
func (msg remotesSavedMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		return m.reportError(fmt.Errorf("recent SFTP targets not saved: %w", msg.err))
	}
	if msg.wrote && msg.seq == m.remoteSaves.asked {
		m.remotes = msg.saved
	}
	return nil
}

// hostTarget is the target of a host of the ssh config: its name as written on the Host
// line, which ssh reads its config for (HostName, User, Port).
func hostTarget(h sshHost) sshTarget { return sshTarget{host: h.Name} }

// dialSFTP is the one way a dialog connects a pane: startSFTP, and when that makes a new
// connection, its result wrapped in a connectReplyMsg numbered dial (m.dialSeq), so the
// dialog waiting for that connection hears of it. dial is 0 when the command connects
// nothing: a connection shared at once, or an error reported at once.
func (m *model) dialSFTP(paneID int, t sshTarget, dir string) (cmd tea.Cmd, dial int) {
	inner, connecting := m.startSFTP(paneID, t, dir)
	if !connecting {
		return inner, 0
	}
	m.dialSeq++
	seq := m.dialSeq
	return func() tea.Msg { return connectReplyMsg{seq: seq, inner: inner().(sftpConnectedMsg)} }, seq
}

// connectReplyMsg is the result of dialSFTP's connection numbered seq.
type connectReplyMsg struct {
	seq   int
	inner sftpConnectedMsg
}

// apply closes the dialog waiting for this connection once it is made, or for the login
// offer; another failure is its note. With no dialog waiting for it (closed, or waiting
// for a later dial), the result applies as it would without one.
func (msg connectReplyMsg) apply(m *model) tea.Cmd {
	i := -1
	var c connectModal
	for j, md := range m.modals {
		if d, ok := md.(connectModal); ok && d.connecting && d.dial == msg.seq {
			i, c = j, d
		}
	}
	res := msg.inner
	if i < 0 {
		return res.apply(m)
	}
	if res.err != nil && !errors.Is(res.err, errSSHNeedsTerminal) {
		// The note is the error, where the user looks; the log keeps it, with no toast.
		m.logNotice(res.err.Error())
		c.connecting, c.note = false, res.err.Error()
		m.setModal(i, c)
		return res.release(m)
	}
	m.setModal(i, nil) // Connected, or the login offer takes over
	return res.apply(m)
}

// connectModal is the Connect dialog for the pane paneID.
type connectModal struct {
	input      textinput.Model
	paneID     int
	cursor     int    // Index into connectChoices; -1 for the field
	top        int    // The first line of the list shown
	note       string // Why the last key did nothing, or why the connection failed
	connecting bool   // The connection numbered dial is being made
	dial       int    // dialSFTP's number of the connection under way
	label      string // What the dialog says it connects to
}

func newConnectModal(paneID int) connectModal {
	input := textinput.New()
	input.Prompt = "> "
	input.Placeholder = "[user@]host[:port][/path]"
	input.SetStyles(inputStyles(lipgloss.NewStyle())) // No blinking; layout gives the colours
	input.KeyMap.Paste.SetEnabled(false)              // The terminal's paste arrives as a tea.PasteMsg
	input.Focus()
	return connectModal{input: input, paneID: paneID, cursor: -1}
}

// openConnect opens the Connect dialog for the active pane and reads the ssh config again.
func (m *model) openConnect() tea.Cmd {
	m.openModal(newConnectModal(m.activePane().id))
	return m.loadSSHHosts()
}

// connectChoice is an entry of the dialog's list: a recent target or a config host.
type connectChoice struct {
	recent bool
	remote savedRemote
	host   sshHost
}

// target is where the entry connects.
func (c connectChoice) target() (sshTarget, string) {
	if c.recent {
		return c.remote.target(), c.remote.Path
	}
	return hostTarget(c.host), ""
}

// text is what the entry is matched by, and what Tab puts in the field.
func (c connectChoice) text() string {
	t, dir := c.target()
	return targetText(t, dir)
}

// key names the entry, so the cursor can stay on it.
func (c connectChoice) key() string {
	if c.recent {
		return "r" + c.text()
	}
	return "h" + c.host.Name
}

// connectChoices are the recent targets, then the config's hosts, each narrowed down by
// a fuzzy match of query and best first; all of them, in order, for an empty one.
func (m *model) connectChoices(query string) []connectChoice {
	var recents, hosts []connectChoice
	for _, r := range m.remotes {
		recents = append(recents, connectChoice{recent: true, remote: r})
	}
	for _, h := range m.sshHosts {
		hosts = append(hosts, connectChoice{host: h})
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return append(recents, hosts...)
	}
	return append(fuzzyChoices(query, recents, func(c connectChoice) string { return c.text() }),
		fuzzyChoices(query, hosts, func(c connectChoice) string { return c.host.Name + " " + hostDetail(c.host) })...)
}

// fuzzyChoices are the choices whose text matches query, best first.
func fuzzyChoices(query string, cs []connectChoice, text func(connectChoice) string) []connectChoice {
	data := make([]string, len(cs))
	for i, c := range cs {
		data[i] = text(c)
	}
	var out []connectChoice
	for _, match := range fuzzy.Find(query, data) {
		out = append(out, cs[match.Index])
	}
	return out
}

func (c connectModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.PasteMsg:
		if c.connecting {
			return c, nil
		}
		msg = oneLinePaste(msg)
		switch {
		case strings.ContainsAny(msg.Content, "\r\n"):
			c.note = "Paste refused: it holds more than one line"
			return c, nil
		case !drawsAsItself(msg.Content):
			c.note = "Paste refused: it holds characters that cannot be shown"
			return c, nil
		}
		return c.edit(m, msg)
	case tea.KeyPressMsg:
		if m.keyRuns(msg, connectAction) || msg.String() == "esc" { // The key that opened it closes it
			return nil, nil
		}
		if c.connecting {
			return c, nil
		}
		choices := m.connectChoices(c.input.Value())
		c.cursor = min(max(c.cursor, -1), len(choices)-1)
		rows := max(c.listRows(m), 1)
		switch msg.String() {
		case "up":
			c.cursor = max(c.cursor-1, -1)
		case "down":
			c.cursor = min(c.cursor+1, len(choices)-1)
		case "pgup":
			c.cursor = max(c.cursor-rows, -1)
		case "pgdown":
			c.cursor = min(c.cursor+rows, len(choices)-1)
		case "enter":
			return c.connect(m, choices, false)
		case "ctrl+t":
			return c.connect(m, choices, true)
		case "tab":
			return c.complete(m, choices), nil
		case "delete":
			if c.cursor >= 0 && choices[c.cursor].recent {
				t, _ := choices[c.cursor].target()
				cmd := m.forgetRemote(t)
				c.note = ""
				return c.keep(m), cmd
			}
			return c.edit(m, msg)
		default:
			return c.edit(m, msg)
		}
		c.note = ""
		return c.keep(m), nil
	}
	return c, nil
}

// edit passes msg on to the field; a change of the text goes back to the field. Text that
// would not draw as itself (a control or bidi character) is refused: the field draws what
// it holds as it is, and no host or folder ssh can be given holds one.
func (c connectModal) edit(m *model, msg tea.Msg) (modal, tea.Cmd) {
	var text string
	switch msg := msg.(type) {
	case tea.PasteMsg:
		text = msg.Content
	case tea.KeyPressMsg:
		text = msg.Text
	}
	if !drawsAsItself(text) {
		c.note = noteNotShown
		return c, nil
	}
	before := c.input.Value()
	var cmd tea.Cmd
	c.input, cmd = c.input.Update(msg)
	if c.input.Value() != before {
		c.cursor, c.top, c.note = -1, 0, ""
	}
	return c.keep(m), cmd
}

// keep clamps the cursor to the list and scrolls it into view.
func (c connectModal) keep(m *model) connectModal {
	width, height := m.activePane().boxSize()
	_, _, c.top = c.layout(m, width, height)
	return c
}

// listRows is how many lines of the list the dialog shows in the active pane's place.
func (c connectModal) listRows(m *model) int {
	width, height := m.activePane().boxSize()
	return c.plan(m, width, height).rows
}

// connect connects the typed target or the picked entry, in the terminal first when
// terminal is set.
func (c connectModal) connect(m *model, choices []connectChoice, terminal bool) (modal, tea.Cmd) {
	var t sshTarget
	var dir string
	if c.cursor >= 0 && c.cursor < len(choices) {
		t, dir = choices[c.cursor].target()
	} else {
		value := strings.TrimSpace(c.input.Value())
		if value == "" {
			c.note = "Type [user@]host[:port][/path], or pick a host with Down"
			return c, nil
		}
		var err error
		if t, dir, err = parseSSHTarget(value); err != nil {
			c.note = err.Error()
			return c, nil
		}
	}
	if err := t.check(); err != nil {
		c.note = err.Error()
		return c, nil
	}
	if terminal {
		return nil, m.connectInTerminal(c.paneID, t, dir)
	}
	cmd, dial := m.dialSFTP(c.paneID, t, dir)
	if dial == 0 {
		return nil, cmd
	}
	c.connecting, c.dial, c.label, c.note = true, dial, targetText(t, dir), ""
	return c, cmd
}

// complete is Tab: the picked entry into the field, else the host name typed completed
// as far as the config's hosts that start with it agree.
func (c connectModal) complete(m *model, choices []connectChoice) connectModal {
	c.note = ""
	if c.cursor >= 0 && c.cursor < len(choices) {
		if !drawsAsItself(choices[c.cursor].text()) {
			c.note = noteNotShown
			return c
		}
		c.input.SetValue(choices[c.cursor].text())
		c.input.CursorEnd()
		c.cursor, c.top = -1, 0
		return c.keep(m)
	}
	value := c.input.Value()
	user, host := "", value
	if at := strings.IndexByte(value, '@'); at >= 0 {
		user, host = value[:at+1], value[at+1:]
	}
	if strings.ContainsAny(host, ":/[") {
		c.note = "Tab completes a host name: the path or port is typed already"
		return c
	}
	var names []string
	for _, h := range m.sshHosts {
		if strings.HasPrefix(h.Name, host) {
			names = append(names, h.Name)
		}
	}
	if len(names) == 0 {
		c.note = fmt.Sprintf("No host of ~/.ssh/config starts with %q", host)
		return c
	}
	if !drawsAsItself(commonPrefix(names)) {
		c.note = noteNotShown
		return c
	}
	c.input.SetValue(user + commonPrefix(names))
	c.input.CursorEnd()
	return c.keep(m)
}

func (connectModal) statusView(*model) string { return "" }

// connectPlan is how the dialog shares out its box: which parts it shows and the list's
// rows.
type connectPlan struct {
	heading, blank, hints bool
	status                []string
	footer                []string
	rows                  int
}

// statusLines are the lines under the field, wrapped to room cells (at most two): the
// note, the connection under way, else what Enter connects to.
func (c connectModal) statusLines(m *model, room int) []string {
	st := &m.styles
	ell := "…"
	if m.env.asciiOnly {
		ell = "..."
	}
	// A note is a sentence as it came. The other two are Twin's words around a target and
	// a folder it holds apart: in a window those are texts of their own in the line (drawn;
	// bidi.go), marked before the line wraps and mended a line at a time after.
	text, drawn, style := "", "", st.secondary
	switch {
	case c.note != "":
		text, style = c.note, st.note
	case c.connecting:
		const before, after = "Connecting to ", " (Esc closes; the pane still goes there)"
		text = before + c.label + ell + after
		drawn = before + st.bidi.target(safeText(c.label)) + ell + after
	default:
		label, where, problem := c.connects(m)
		if text = problem; label != "" {
			text = fmt.Sprintf(connectsTo, label, where)
			drawn = fmt.Sprintf(connectsTo, st.bidi.target(safeText(label)), st.bidi.path(safeText(where)))
		}
	}
	if text == "" {
		return nil
	}
	text = safeText(text)
	if withoutMarks(drawn) == text { // Always, unless a value is not drawn as itself
		text = drawn
	}
	lines := calculateWrappedLines(text, room)
	for i, l := range lines {
		lines[i] = strings.TrimRight(l, " ")
	}
	lines = st.bidi.lines(lines)
	if len(lines) > 2 {
		lines = lines[:2]
		lines[1] = ansi.Truncate(lines[1], max(room-1, 0), "") + ell
	}
	for i, l := range lines {
		lines[i] = style.Render(ansi.Truncate(l, room, ell))
	}
	return lines
}

// connectsTo is the line that says what Enter connects to: a target, then a folder.
const connectsTo = "Enter connects to %s, %s"

// connects is what Enter connects to, the target's label and the folder there, or with no
// label why the typed text cannot be connected to ("" for no text).
func (c connectModal) connects(m *model) (label, where, problem string) {
	choices := m.connectChoices(c.input.Value())
	var t sshTarget
	var dir string
	switch {
	case c.cursor >= 0 && c.cursor < len(choices):
		t, dir = choices[c.cursor].target()
	case strings.TrimSpace(c.input.Value()) == "":
		return "", "", ""
	default:
		var err error
		if t, dir, err = parseSSHTarget(c.input.Value()); err != nil {
			return "", "", err.Error()
		}
	}
	where = "the home folder"
	switch {
	case strings.HasPrefix(dir, "/"):
		where = dir
	case dir != "":
		where = "~/" + dir
	}
	return t.label(), where, ""
}

// hintLines are the dialog's key hints, wrapped to room cells.
func (c connectModal) hintLines(m *model, choices []connectChoice, room int) []string {
	hints := []string{"[Enter] Connect", "[Ctrl+T] Log in in terminal", "[Tab] Complete"}
	if c.cursor >= 0 && c.cursor < len(choices) && choices[c.cursor].recent {
		hints = append(hints, "[Del] Forget")
	}
	hints = append(hints, "[Esc] Close")
	var lines []string
	for _, l := range wrapHints(room, hints...) {
		lines = append(lines, m.styles.secondary.Render(ansi.Truncate(l, room, "")))
	}
	return lines
}

// plan shares out a box of width×height cells: the field always, then the line under it,
// the list, the hints, the heading and a blank line, the last ones left out first.
func (c connectModal) plan(m *model, width, height int) connectPlan {
	room, inner := m.pickerInner(width, height)
	choices := m.connectChoices(c.input.Value())
	p := connectPlan{status: c.statusLines(m, room), footer: c.hintLines(m, choices, room)}
	p.heading, p.blank, p.hints = true, true, true
	used := func() int {
		n := 1 + len(p.status)
		if p.heading {
			n++
		}
		if p.blank {
			n++
		}
		if p.hints {
			n += len(p.footer)
		}
		return n
	}
	for _, drop := range []*bool{&p.hints, &p.heading, &p.blank} {
		if inner-used() >= minListRows {
			break
		}
		*drop = false
	}
	for inner-used() < 1 && len(p.status) > 0 {
		p.status = p.status[:len(p.status)-1]
	}
	p.rows = max(inner-used(), 0)
	return p
}

// layout is the text of the dialog in a box of width×height cells, for each of its lines
// the entry on it (-1 for none), and the first line of the list shown.
func (c connectModal) layout(m *model, width, height int) (string, []int, int) {
	st := &m.styles
	room, inner := m.pickerInner(width, height)
	choices := m.connectChoices(c.input.Value())
	cursor := min(max(c.cursor, -1), len(choices)-1)
	p := c.plan(m, width, height)

	var list []string
	var at []int
	cursorLine := 0
	heading := st.heading.Background(st.popup.GetBackground())
	section := func(title string) {
		list = append(list, heading.Render(ansi.Truncate(title, room, "…")))
		at = append(at, -1)
	}
	text := func(s string) {
		list = append(list, st.secondary.Render(ansi.Truncate("  "+s, room, "…")))
		at = append(at, -1)
	}
	recents := 0
	for i, ch := range choices {
		if !ch.recent {
			break
		}
		if i == 0 {
			section("Recent")
		}
		if i == cursor {
			cursorLine = len(list)
		}
		t, dir := ch.target()
		where := "~"
		if dir != "" {
			where = safeText(dir)
		}
		list = append(list, choiceLine(m, safeText(t.label()), where, st.bidi.path, room, i == cursor))
		at = append(at, i)
		recents++
	}
	section("SSH hosts")
	switch {
	case len(m.sshHosts) == 0:
		text("No hosts in ~/.ssh/config")
	case recents == len(choices):
		text("No host matches")
	}
	for i := recents; i < len(choices); i++ {
		if i == cursor {
			cursorLine = len(list)
		}
		list = append(list, choiceLine(m, safeText(choices[i].host.Name), hostDetail(choices[i].host), st.bidi.target, room, i == cursor))
		at = append(at, i)
	}

	top := keepInView(c.top, cursorLine, p.rows, len(list))
	end := min(top+p.rows, len(list))

	var lines []string
	var rowsOf []int
	add := func(l string, entry int) {
		lines = append(lines, l)
		rowsOf = append(rowsOf, entry)
	}
	if p.heading {
		add(heading.Render(ansi.Truncate("Connect over SFTP", room, "…")), -1)
	}
	in := c.input
	in.SetStyles(st.input)
	in.SetWidth(max(room-st.inputPrompt.GetHorizontalFrameSize()-ansi.StringWidth(in.Prompt)-1, 1))
	add(st.inputPrompt.Width(room).MaxWidth(room).Render(st.bidi.input(in, fieldBox)), -1)
	for _, l := range p.status {
		add(l, -1)
	}
	if p.blank {
		add("", -1)
	}
	for i := top; i < end; i++ {
		add(list[i], at[i])
	}
	if p.hints {
		for len(lines) < inner-len(p.footer) {
			add("", -1)
		}
		for _, l := range p.footer {
			add(l, -1)
		}
	}
	lines, rowsOf = lines[:min(len(lines), inner)], rowsOf[:min(len(rowsOf), inner)]
	return strings.Join(lines, "\n"), rowsOf, top
}

// choiceLine is an entry's line in room cells: its name and, dimmed, its detail; the
// cursor's highlighted. Both are drawn through safeText already. In a window each is a
// text of its own once it is cut (bidi.go): the name as a host is written, user, host and
// port, and the detail through mark, a folder as a path and what a host stands for as a
// host.
func choiceLine(m *model, name, detail string, mark func(string) string, room int, onCursor bool) string {
	lead := "  "
	if onCursor {
		lead = "> "
	}
	nameW := min(ansi.StringWidth(name), max(room-2, 0))
	if detail != "" {
		nameW = min(nameW, max((room-2)*3/5, 1))
	}
	name = truncateMiddle(name, nameW)
	detail = mark(ansi.Truncate(detail, max(room-2-ansi.StringWidth(name)-2, 0), "…"))
	name = m.styles.bidi.target(name)
	plain, styled := name, name
	if detail != "" {
		plain += "  " + detail
		styled += "  " + m.styles.secondary.Render(detail)
	}
	if onCursor {
		return m.styles.cursor.Render(fitCell(lead+plain, room, false))
	}
	return lead + styled
}

func (c connectModal) paneView(m *model, width, height int) string {
	body, _, _ := c.layout(m, width, height)
	return m.pickerBox().Width(max(width, 0)).Height(max(height, 0)).Render(body)
}

// entryAt is the entry at cell (x, y) of the box, -1 for none.
func (c connectModal) entryAt(m *model, x, y int) int {
	width, height := m.activePane().boxSize()
	_, rows, _ := c.layout(m, width, height)
	st := m.pickerBox()
	line := y - st.GetBorderTopSize() - st.GetPaddingTop()
	if x < st.GetBorderLeftSize() || x >= width-st.GetBorderRightSize() || line < 0 || line >= len(rows) {
		return -1
	}
	return rows[line]
}

// entryKey names entry i.
func (c connectModal) entryKey(m *model, i int) string {
	if choices := m.connectChoices(c.input.Value()); i >= 0 && i < len(choices) {
		return choices[i].key()
	}
	return ""
}

// pick puts the cursor on entry i; a double click is Enter.
func (c connectModal) pick(m *model, i int, double bool) (modal, tea.Cmd) {
	if c.connecting {
		return c, nil
	}
	c.cursor, c.note = i, ""
	c = c.keep(m)
	if double {
		return c.update(m, enterKey)
	}
	return c, nil
}

// scroll moves the cursor by step entries.
func (c connectModal) scroll(m *model, step int) modal {
	if c.connecting {
		return c
	}
	n := len(m.connectChoices(c.input.Value()))
	c.cursor = min(max(c.cursor+step, -1), n-1)
	return c.keep(m)
}

var (
	_ clicker  = connectModal{}
	_ scroller = connectModal{}
)
