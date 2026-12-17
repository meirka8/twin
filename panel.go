package main

import (
	"bytes"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/gabriel-vasile/mimetype"
)

// Quick view (Ctrl+Q) and info (Ctrl+L), as in Total Commander: a display mode of the
// inactive pane, not a dialog. While one is on, the inactive side shows the start of the
// file under the active pane's cursor, or a folder's summary and names (quick view), or
// what the filesystem says about the entry (info), and follows the cursor as it moves.
//
// The pane underneath stays as it was, only out of sight: its directory, tabs, selection
// and history, its listing reloaded by the watcher and after jobs, its git status. So Copy
// and Move still go to its directory, which the panel's bottom border names, and turning the
// mode off shows it as it is now. The active pane stays the active one: Tab gives the
// keyboard to the panel, to scroll it, and Tab or Esc gives it back.
//
// The panel reads in a command, never in View: syncPanel, after every message, notices that
// the cursor is on another entry (or the same one changed: another size or time after a
// reload) and asks for a read panelDelay later, so that holding a key down reads only where
// the cursor stops. Each request is numbered (seq) and a result of another is dropped, so a
// slow read of an entry the cursor left never replaces the one it is on. Quick view reads
// through the pane's Source (any source can be read), at most previewLimit bytes; info gives
// the details of the local filesystem (local and localBacked sources, such as the trash) and
// what the listing says on any other source. What the model knows already (a folder's
// counted size, the git mark) is drawn from the model, so it follows the count as it goes.

// panelMode is what the inactive side shows.
type panelMode int8

const (
	panelOff   panelMode = iota // The inactive pane
	panelQuick                  // Quick view
	panelInfo                   // Info
)

// panelDelay is how long the cursor has to rest on an entry before the panel reads it. Tests
// set it to 0.
var panelDelay = 80 * time.Millisecond

// maxQuickNames is the most names quick view lists of a folder.
const maxQuickNames = 1000

// panelKey is what the panel is to show: the mode, and the entry under the active cursor as
// listed, its size and time included, so that a reload that finds it changed reads it again.
type panelKey struct {
	mode   panelMode
	source Source
	path   string
	id     fileID
	mod    int64 // Modification time, in nanoseconds
	size   int64
	ok     bool // There is an entry under the cursor
}

// sidePanel is the state of the panel. Like the model, a value.
type sidePanel struct {
	mode    panelMode
	focused bool     // Tab gave it the keyboard: it scrolls; see panelKeyPress
	want    panelKey // What the cursor is on, as syncPanel last saw it
	seq     int      // Number of the last read asked for; see panelReadMsg
	key     panelKey // What the content shown is of; the zero value before the first read
	file    file     // The entry shown, as listed
	quick   string   // Quick view's text, made safe to draw (see safePreview)
	info    entryInfo
	scrollY int // First line shown
	// lines is quick wrapped to wrapWidth, kept so that a key does not wrap the whole text
	// again; see wrapped.
	lines     []string
	wrapWidth int
}

// panelOn reports whether the inactive side shows the panel.
func (m *model) panelOn() bool { return m.panel.mode != panelOff }

// togglePanel turns mode on in place of the inactive pane, or off when it is on; the other
// mode gives way to it. The keyboard stays where it was, but goes back to the active pane
// when the panel goes. The requests stay numbered on, so that a read asked for before the
// toggle is never taken for one asked for after it (see panelReadMsg.apply).
func (m *model) togglePanel(mode panelMode) tea.Cmd {
	seq := m.panel.seq + 1
	if m.panel.mode == mode {
		m.panel = sidePanel{seq: seq}
		return nil
	}
	m.panel = sidePanel{mode: mode, focused: m.panel.focused, seq: seq}
	return nil // syncPanel, after this message, asks for the read
}

// panelWant is the panelKey of what the active pane's cursor is on.
func (m *model) panelWant() panelKey {
	p := m.activePane()
	f, ok := p.cursorFile()
	if !ok {
		return panelKey{mode: m.panel.mode, source: p.source}
	}
	return panelKey{mode: m.panel.mode, source: p.source, path: f.Path, id: f.ID, mod: f.ModTime.UnixNano(), size: f.Size, ok: true}
}

// syncPanel runs after every message (see Update): when the cursor is on something else
// than the panel shows or asked for, it numbers a new request and starts its delay
// (panelDueMsg). It also wraps quick view's text again for a new width.
func (m *model) syncPanel() tea.Cmd {
	pn := &m.panel
	if pn.mode == panelOff {
		return nil
	}
	*pn = pn.wrapped(m.panelTextWidth())
	// A new size or a new text may leave the scroll past the end.
	pn.scrollY = max(min(pn.scrollY, len(m.panelLines(pn.wrapWidth))-m.inactivePane().height), 0)
	want := m.panelWant()
	if want == pn.want {
		return nil
	}
	pn.want = want
	pn.seq++ // A read under way is for an entry the cursor left
	if want == pn.key {
		return nil // Back on the entry shown
	}
	seq := pn.seq
	return tea.Tick(panelDelay, func(time.Time) tea.Msg { return panelDueMsg{seq: seq} })
}

// panelTextWidth is the width the panel's text gets: the inactive pane's content, less a
// space on each side.
func (m *model) panelTextWidth() int {
	return max(m.inactivePane().width-rowFrame, 0)
}

// wrapped returns pn with quick view's text wrapped to width, wrapping it only if it is not
// already (see previewModal.wrapped).
func (pn sidePanel) wrapped(width int) sidePanel {
	if pn.lines == nil || pn.wrapWidth != width {
		pn.lines, pn.wrapWidth = calculateWrappedLines(pn.quick, width), width
	}
	return pn
}

// panelDueMsg is the end of the delay of request seq: if the cursor is still where it was,
// the read starts.
type panelDueMsg struct {
	seq int
}

func (msg panelDueMsg) apply(m *model) tea.Cmd {
	pn := m.panel
	if pn.mode == panelOff || msg.seq != pn.seq {
		return nil // The cursor moved on, or the panel is off
	}
	p := m.activePane()
	f, _ := p.cursorFile()
	return panelReadCmd(pn.seq, pn.want, f, p.sort)
}

// panelReadMsg is what panelReadCmd read for request seq.
type panelReadMsg struct {
	seq   int
	key   panelKey
	file  file
	quick string // Quick view: the text, safe to draw
	info  entryInfo
}

// apply shows what was read, if it is still what the panel asked for last, for what the
// cursor is on in the mode shown. The scroll goes to the top for another entry, and stays
// for the same one read again.
func (msg panelReadMsg) apply(m *model) tea.Cmd {
	pn := &m.panel
	if pn.mode == panelOff || msg.seq != pn.seq || msg.key != pn.want {
		return nil
	}
	if msg.key.path != pn.key.path || msg.key.source != pn.key.source || msg.key.mode != pn.key.mode {
		pn.scrollY = 0
	}
	pn.key, pn.file, pn.quick, pn.info, pn.lines = msg.key, msg.file, msg.quick, msg.info, nil
	*pn = pn.wrapped(m.panelTextWidth())
	return nil
}

// panelReadCmd reads what the panel shows of f, listed in src, for request seq: its text or
// a folder's summary in quick view, its details in info.
func panelReadCmd(seq int, k panelKey, f file, spec sortSpec) tea.Cmd {
	return func() tea.Msg {
		msg := panelReadMsg{seq: seq, key: k, file: f}
		switch {
		case !k.ok:
		case k.mode == panelQuick:
			msg.quick = quickText(k.source, f, spec)
		case k.mode == panelInfo:
			msg.info = readInfo(k.source, f)
		}
		return msg
	}
}

// quickText is quick view's text of f, listed in src: a folder's summary and names, a text
// file's start, or a line on what a file is when it is not text. Made safe to draw.
func quickText(src Source, f file, spec sortSpec) string {
	switch {
	case f.BrokenLink:
		return safeText("Broken link → " + f.LinkTarget)
	case f.IsDir:
		return folderSummary(src, f.Path, spec)
	}
	content, more, err := readHead(src, f.Path, previewLimit)
	switch {
	case err != nil:
		return safeText("No preview: " + strings.ReplaceAll(err.Error(), "\n", "; "))
	case len(content) == 0:
		return "(empty file)"
	case !utf8.Valid(content) || bytes.IndexByte(content, 0) >= 0: // Binary, as far as read
		return safeText(fmt.Sprintf("Binary file, %s, %s", mimetype.Detect(content).String(), formatBytes(f.Size)))
	case more:
		return safePreview(fmt.Sprintf("--- The first %d KB of %s ---\n%s", previewLimit/1024, formatBytes(f.Size), content))
	}
	return safePreview(string(content))
}

// folderSummary is quick view's text of the folder dir of src: how many folders and files it
// holds and the size of the files in it (not of the folders below), then their names in the
// pane's order, folders ending in "/", at most maxQuickNames of them.
func folderSummary(src Source, dir string, spec sortSpec) string {
	files, err := src.List(dir)
	if len(files) == 0 && err != nil {
		return safeText("Cannot list the folder: " + strings.ReplaceAll(err.Error(), "\n", "; "))
	}
	files = sortFiles(files, spec)
	folders, bytes := 0, int64(0)
	for _, f := range files {
		if f.IsDir {
			folders++
		} else {
			bytes = saturatingAdd(bytes, f.Size)
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s, %s", plural(folders, "folder"), plural(len(files)-folders, "file"))
	if len(files) > folders {
		fmt.Fprintf(&b, " of %s", formatBytes(bytes))
	}
	b.WriteString("\n")
	if err != nil {
		b.WriteString("Some entries could not be read: " + strings.ReplaceAll(err.Error(), "\n", "; ") + "\n")
	}
	if len(files) > 0 {
		b.WriteString("\n")
	}
	for i, f := range files {
		if i == maxQuickNames {
			fmt.Fprintf(&b, "… and %d more\n", len(files)-i)
			break
		}
		b.WriteString(f.Name)
		if f.IsDir {
			b.WriteString("/")
		}
		b.WriteString("\n")
	}
	return safePreview(strings.TrimSuffix(b.String(), "\n"))
}

// panelKeyPress handles a key while the panel has the keyboard: the keys that scroll it
// (arrows, PgUp, PgDn, Home, End), and Esc, which gives the keyboard back. Any other key
// runs its action, if it has one, and otherwise does nothing: the other keys of the pane
// (Enter, Backspace, Left, Right, Shift+Up/Down) and typing are for a pane not in view.
func (m *model) panelKeyPress(msg tea.KeyPressMsg) tea.Cmd {
	pn := &m.panel
	height := m.inactivePane().height
	maxScroll := max(len(m.panelLines(m.panelTextWidth()))-height, 0)
	switch msg.String() {
	case "esc":
		pn.focused = false
		return nil
	case "up":
		pn.scrollY--
	case "down":
		pn.scrollY++
	case "pgup":
		pn.scrollY -= height
	case "pgdown":
		pn.scrollY += height
	case "home":
		pn.scrollY = 0
	case "end":
		pn.scrollY = maxScroll
	default:
		cmd, _ := m.runKey(msg)
		return cmd
	}
	pn.scrollY = max(min(pn.scrollY, maxScroll), 0)
	return nil
}
