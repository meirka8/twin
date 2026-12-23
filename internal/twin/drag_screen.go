package twin

import (
	"maps"
	"time"

	tea "charm.land/bubbletea/v2"
)

// What a Session's window showed when the button went down, so that a drag (drag.go) is
// only ever of what the user saw. The model runs ahead of the screen: a listing that comes
// just before a press, or is not drawn yet, puts another file under the pointer than the one
// aimed at. So a press drags only if its row had shown its entry, and the pane its selection,
// on the screen for dragRowGuard when the press was made:
//
//   - syncScreen, after every message, marks each row that came to show another entry, or the
//     same one selected or deselected, and each selection that changed, with the time. What
//     stayed the same keeps its mark, so a file added below a row, a tick of the job strip or
//     a cursor that moves does not hold a drag from it. It compares states, so a new way to
//     move rows or to change a selection needs no hook here.
//   - Once the session has published the frame of that message, the new marks get its Seq
//     (published): the first frame that shows the change. A change that leaves the frame as
//     it was (another file under the same name) gets the Seq shown; its time still counts.
//   - The host says when it has drawn a frame (Session.Painted; paintLog). A click is
//     stamped when it is sent, not when the loop comes to it, with the last frame that had
//     been on the screen for dragRowGuard by then (clickStamp).
//   - The press keeps the marks of its row and selection and the stamp (pressMemo), and
//     dragAt asks whether both marks were settled. A host that never calls Painted gets no
//     drag at all.
//
// A selection of more than dragMax entries is not looked through, as it is never dragged.
// twin-fm has no drags: outside a Session none of this runs (screenSeen.on).

// dragRowGuard is how long a row and the selection must have been on the screen as they are
// before a press can drag them.
const dragRowGuard = 500 * time.Millisecond

// screenSeen is what the model knows of the screen for drags.
type screenSeen struct {
	on    bool // The model runs in a Session
	rows  [2]rowsSeen
	sel   [2]selSeen
	fresh bool       // Some marks have no Seq yet
	stamp clickStamp // Of the click being handled; zero otherwise
}

// changeMark is when something came to be as it is: by keyClock, and the Seq of the first
// frame that shows it, 0 until that frame is published.
type changeMark struct {
	since time.Time
	seq   uint64
}

// settledAt reports whether what k marks had been on the screen for dragRowGuard at the
// click stamped c.
func (k changeMark) settledAt(c clickStamp) bool {
	return k.seq != 0 && k.seq <= c.settled && c.at.Sub(k.since) >= dragRowGuard
}

// rowsSeen is what the rows of a side's pane show.
type rowsSeen struct {
	layout rowsLayout
	rows   []rowSeen // From the pane's viewportY on; never changed once made
}

// rowsLayout is what, beside the entries, decides which one a cell shows. The zero value is
// a pane not on the screen, under a dialog or the side panel.
type rowsLayout struct {
	src         Source
	pane        int
	path        string
	mode        listingMode
	filter      bool // The filter line is shown, above the rows
	left, width int
	rows        int // In Brief mode, where the height decides which entry heads a column
}

// rowSeen is the entry of a row.
type rowSeen struct {
	path     string
	id       fileID
	selected bool
	mark     changeMark
}

func (r rowSeen) shows(p *pane, f *file) bool {
	_, selected := p.selected[f.Path]
	return r.path == f.Path && r.selected == selected && r.id.stillIs(f.ID)
}

// selSeen is the selection of a side's pane.
type selSeen struct {
	src  Source
	pane int
	path string
	many bool              // More than dragMax: not kept
	sel  map[string]fileID // A copy, never changed
	mark changeMark
}

// is reports whether p's selection is s, as far as it is kept.
func (s selSeen) is(p *pane) bool {
	return s.src == p.source && s.pane == p.id && s.path == p.path && s.many == (len(p.selected) > dragMax) &&
		(s.many || maps.EqualFunc(s.sel, p.selected, fileID.stillIs))
}

// syncScreen marks what changed in the panes with the message just handled (see the top of
// the file).
func (m *model) syncScreen() {
	if !m.onScreen.on {
		return
	}
	var now time.Time
	mark := func() changeMark {
		if now.IsZero() {
			now = m.keyClock()
		}
		m.onScreen.fresh = true
		return changeMark{since: now}
	}
	for s := range m.onScreen.rows {
		p := m.sidePane(s)
		if !m.onScreen.sel[s].is(p) {
			sel := selSeen{src: p.source, pane: p.id, path: p.path, many: len(p.selected) > dragMax, mark: mark()}
			if !sel.many {
				sel.sel = maps.Clone(p.selected)
			}
			m.onScreen.sel[s] = sel
		}
		var l rowsLayout
		var files []file
		if len(m.modals) == 0 && (!m.panelOn() || p != m.inactivePane()) {
			l = rowsLayout{src: p.source, pane: p.id, path: p.path, mode: p.mode, filter: p.filterShown(), left: m.paneLeft(s), width: p.width}
			if p.mode == listingBrief {
				l.rows = p.listRows()
			}
			files = p.inView()
		}
		was := m.onScreen.rows[s]
		kept := func(i int) bool {
			return l == was.layout && i < len(was.rows) && was.rows[i].shows(p, &files[i])
		}
		same := 0
		for same < len(files) && kept(same) {
			same++
		}
		if l == was.layout && same == len(files) && same == len(was.rows) {
			continue
		}
		rows := make([]rowSeen, len(files))
		for i := range files {
			if i < same || kept(i) {
				rows[i] = was.rows[i]
				continue
			}
			_, selected := p.selected[files[i].Path]
			rows[i] = rowSeen{path: files[i].Path, id: files[i].ID, selected: selected, mark: mark()}
		}
		m.onScreen.rows[s] = rowsSeen{layout: l, rows: rows}
	}
}

// published gives the marks made since the last frame seq, the frame that shows them.
func (sc *screenSeen) published(seq uint64) {
	if !sc.fresh {
		return
	}
	sc.fresh = false
	for s := range sc.rows {
		if sc.sel[s].mark.seq == 0 {
			sc.sel[s].mark.seq = seq
		}
		rows := make([]rowSeen, len(sc.rows[s].rows)) // A new slice: an older model may share it
		copy(rows, sc.rows[s].rows)
		for i := range rows {
			if rows[i].mark.seq == 0 {
				rows[i].mark.seq = seq
			}
		}
		sc.rows[s].rows = rows
	}
}

// inView is the entries the pane has rows for, from viewportY on.
func (p pane) inView() []file {
	from := min(p.viewportY, len(p.files))
	return p.files[from:min(from+p.pageSize(), len(p.files))]
}

// pressMemo is what a press was on, for a drag from it; the zero value is no entry.
type pressMemo struct {
	on    bool
	pane  int
	src   Source
	row   rowSeen // The row pressed
	sel   selSeen // The pane's selection; a plain press leaves it as it is
	stamp clickStamp
}

// pressAt is what a press at cell (x, y) is on, before it is handled.
func (m *model) pressAt(x, y int) pressMemo {
	if !m.onScreen.on || len(m.modals) > 0 {
		return pressMemo{}
	}
	h := m.hitTest(x, y)
	if h.kind != hitRow {
		return pressMemo{}
	}
	p := m.sidePane(h.side)
	seen := m.onScreen.rows[h.side]
	i := h.index - p.viewportY
	if seen.layout.pane != p.id || i >= len(seen.rows) || !seen.rows[i].shows(p, &p.files[h.index]) {
		return pressMemo{} // Never: syncScreen ran after the last message
	}
	return pressMemo{on: true, pane: p.id, src: p.source, row: seen.rows[i], sel: m.onScreen.sel[h.side], stamp: m.onScreen.stamp}
}

// clickStamp is when a click was sent, and what was on the screen then.
type clickStamp struct {
	at      time.Time
	settled uint64 // The last frame that had been on the screen for dragRowGuard; 0 for none
	painted bool   // The host has said it drew a frame, ever
}

// stampedClick is a click in the session's queue.
type stampedClick struct {
	click tea.MouseClickMsg
	stamp clickStamp
}

// paintsKept bounds a paintLog: more frames than a screen draws in dragRowGuard.
const paintsKept = 256

// paintLog is when the host drew the last frames, the oldest first: each Seq once, when it
// or a later one was first on the screen.
type paintLog struct {
	paints []paintedFrame
}

type paintedFrame struct {
	seq uint64
	at  time.Time
}

// add records that frame seq is on the screen at now.
func (l *paintLog) add(seq uint64, now time.Time) {
	n := len(l.paints)
	if n > 0 && seq <= l.paints[n-1].seq {
		return
	}
	old := 0 // One settled frame is enough
	for old+1 < n && now.Sub(l.paints[old+1].at) >= dragRowGuard {
		old++
	}
	l.paints = append(l.paints[:0], l.paints[old:]...)
	if n = len(l.paints); n == paintsKept {
		l.paints = l.paints[:n-1] // That frame then counts from this one's time: never too early
	}
	l.paints = append(l.paints, paintedFrame{seq: seq, at: now})
}

// stamp is the stamp of a click sent at now.
func (l *paintLog) stamp(now time.Time) clickStamp {
	c := clickStamp{at: now, painted: len(l.paints) > 0}
	for _, p := range l.paints {
		if now.Sub(p.at) >= dragRowGuard {
			c.settled = p.seq
		}
	}
	return c
}
