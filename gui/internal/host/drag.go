package host

import (
	"errors"
	"fmt"
	"math"

	tea "charm.land/bubbletea/v2"
	"github.com/go-gui-org/go-gui/gui"

	"github.com/meirka8/twin/internal/twin"
)

// Dragging files out of the window, onto another application: a video onto a player, a
// file onto a browser's attach field. Twin decides which files (Session.DragPaths; its
// rules are in internal/twin/drag.go and drag_screen.go, and none of them is decided or
// repeated here), the window system runs the drag (go-gui's Window.StartFileDrag, which the
// fork gui/go.mod names adds: Wayland only), and this file is only the gesture between
// them.
//
// Rules:
//
//   - A press becomes a drag when the pointer has moved dragThreshold from where the
//     button went down, with that button still down. Only the left button, pressed with
//     no Shift, Ctrl or Alt (those select, in Twin: a Shift+click or Ctrl+click stays a
//     click whatever the pointer does after it), with no other button down, and only the
//     last press: a button pressed after it makes that one the last. What is held as the
//     pointer moves does not count.
//   - The press was sent to Twin as a click when the button went down, as every press is
//     (mouse.go), and nothing of what a pointer event sends Twin changes here: the moves are
//     only looked at, after what they send was sent. So a click, a double click, the wheel
//     and a press on anything that is no entry are what they were, and Painted is called
//     when and with what it was.
//   - Twin is asked once a press, when the threshold is crossed, for the cell of the press,
//     never the pointer's. The answer can take a second (Twin waits for its loop and looks
//     at the disk), so it is asked on a goroutine and comes back to the window's thread as a
//     queued command: the window never stands still for it, and by then every event read
//     with that move has been handled, a release among them.
//   - Before it is asked, Twin is told that the press became a drag attempt
//     (Session.DragTried), on the window's thread, so that it is ahead of every later click:
//     the click after such a press is never the second of a double click on it. A drag
//     that Twin refuses ("press again", it says), that the user lets go of before the
//     answer, or that the window system does not start, and that is tried again at once,
//     would otherwise be Enter on the entry, which opens it or runs its program. Twin is
//     told for every such press, on X11 too, where it is then asked nothing.
//   - An answer is used at once and once, and only for the press it was asked for, while
//     its button is still down: a press since then (even on the same cell) drops it, paths,
//     note and refusal alike. No entry under the press (twin.ErrNothingToDrag) and a session
//     that ended are silent; any other refusal is shown in Twin's status bar, once, as is
//     the note of a drag that starts (how many files go, where a link leads). The rest of
//     that press's moves ask nothing more.
//   - The files are offered to be copied, never moved (gui.DragCopy): no choice of the
//     application they are dropped on removes a file. Nothing is done when a drag ends,
//     however it ends, so no OnDone is given: a drop says nothing (the application that
//     took the files shows it), a drag given up says nothing, and nothing here waits for an
//     end that an old compositor never reports.
//   - When a drag starts the window system takes the pointer: a leave follows and no
//     release of that press, ever. So the button is released for Twin there and then, as
//     when the keyboard is lost (pointer.blur), and Twin is told (Session.DragStarted),
//     which forgets the click: the next click is a first click, not the second of a double
//     click on the press dragged, and no stray release follows when the pointer comes back.
//   - go-gui's refusals: no button down for it any more (gui.ErrFileDragNoPress) is silent,
//     the user let go; a window system that cannot drag out (gui.ErrFileDragUnsupported:
//     X11, or a compositor with no data device) is said once a run, and Twin is not asked
//     again (it is still told of each attempt); a drag that has not ended for go-gui (gui.ErrFileDragBusy) is said: a button
//     can only be pressed here again once the pointer has come back, so that drag is over
//     for the user, who is dragging again and would see nothing happen. That is go-gui's
//     Wayland backend as the fork first had it, which took a drag for running until its
//     source ended (the last drop's application not finished with it yet, or a start the
//     compositor ignored). With the fix (see CLAUDE.md, "The go-gui fork") the backend lets
//     go of the last drag when the next can start and never answers this: the case stays,
//     for the older fork and for whatever backend answers it one day.
//   - What is handed over is bounded here too, whatever Twin's own bound and whatever
//     go-gui's: dragPathsMax paths, a list of URIs of dragListMax bytes, and no line of it
//     (a URI and its CR LF) longer than dragLineMax; more is refused whole with a notice,
//     before anything starts, and never cut. go-gui makes the URIs (gui.FileURI: every byte
//     but letters, digits and "-._~/" as %XX, so no name can add a line to the list), and
//     the list is measured as it makes it. Why a line has a bound: the application dropped
//     on reads the list from a pipe, which takes a write of up to dragLineMax bytes whole or
//     not at all; the fixed fork writes the list a line a write, so a reader that stops, or
//     a pipe closed early, leaves a list that ends between two lines: fewer files than were
//     dragged, never the path of another one (half a path is a path too).
//   - Drops onto the window do nothing: go-gui accepts none on Linux (its Wayland data
//     device never accepts an offer, its X11 window is not XdndAware) and sends
//     EventFileDropped only on macOS; onEvent ignores it by name all the same.

const (
	// dragThreshold is how far the pointer moves from a press, in logical pixels, before
	// the press is a drag: 8, the default of GTK's gtk-dnd-drag-threshold (Qt's
	// startDragDistance is 10, Windows' is 4). No desktop setting is read for it: the
	// settings portal has none.
	dragThreshold = 8
	// dragPathsMax is the most files one drag hands over: Twin's own bound (dragMax), held
	// here again because the list goes to another program.
	dragPathsMax = 1000
	// dragListMax is the longest list of URIs one drag hands over, in bytes: 64 KiB, what
	// a pipe usually takes at once on Linux, so that an ordinary receiver has the whole
	// list before it reads a byte. It is a bound on what is handed to another program, not
	// what keeps a list whole: a pipe can be smaller (the kernel hands out pipes of a page
	// to a user with many), and what holds then is dragLineMax.
	dragListMax = 64 << 10
	// dragLineMax is the longest line of the list, a URI and its CR LF, in bytes: PIPE_BUF,
	// the most a pipe takes whole or not at all (see the rules). The fixed fork refuses a
	// longer one itself (gui.FileDragLineMax); it is refused here first, in words for the
	// status bar, and whichever fork the window is built with.
	dragLineMax = 4096
)

// What the status bar says for go-gui's refusals.
const (
	dragUnsupportedNote = "Drag: this window system cannot drag files out of the window (it works on Wayland)"
	dragBusyNote        = "Drag: the last drag has not ended yet (the application it was dropped on still holds it); try again"
)

// dragging is what the window keeps of drags, on its thread only.
type dragging struct {
	asks        int  // The answers of DragPaths still on their way
	unsupported bool // The window system cannot drag out, and it has been said
}

// dragDue reports whether the move e, which event has taken already, makes the last press
// a drag to ask Twin about, and marks the press as asked: see the rules. A place that is
// no number is no move.
func (p *pointer) dragDue(e *gui.Event) bool {
	pr := &p.press
	if e.Type != gui.EventMouseMove || !pr.down || pr.asked || pr.button != tea.MouseLeft || pr.mod != 0 || p.heldCount() != 1 {
		return false
	}
	d := math.Hypot(float64(e.MouseX-pr.x), float64(e.MouseY-pr.y))
	if !(d >= dragThreshold) || math.IsInf(d, 0) {
		return false
	}
	pr.asked = true
	return true
}

// heldCount is how many buttons are down.
func (p *pointer) heldCount() int {
	n := 0
	for _, h := range p.held {
		if h {
			n++
		}
	}
	return n
}

// dragOut tells Twin that the last press became a drag attempt, asks it what a drag from
// that press takes, on a goroutine of its own, and has the answer brought back to the
// window's thread (dragAnswer). Once the window system is known not to drag, Twin is still
// told of the attempt, and asked nothing.
func (a *app) dragOut() {
	s := a.session()
	if s == nil {
		return
	}
	// First, and from this thread, which sends the clicks: a click that follows is behind
	// it in Twin's queue, wherever the goroutine below has got to. And always: whoever
	// drags a file where the window cannot drag (X11) does not mean to open it either.
	s.DragTried()
	if a.drag.unsupported {
		return
	}
	pr := a.ptr.press
	a.drag.asks++
	go func() {
		paths, note, err := s.DragPaths(pr.col, pr.row)
		select {
		case <-a.ended:
			return // No window to drag from
		default:
		}
		a.win.QueueCommand(func(w *gui.Window) {
			a.drag.asks--
			a.dragAnswer(w, s, pr.n, paths, note, err)
		})
	}()
}

// dragAnswer is Twin's answer for press n, on the window's thread: the drag starts, or the
// user is told why not, or nothing (see the rules).
func (a *app) dragAnswer(w *gui.Window, s session, n uint64, paths []string, note string, err error) {
	pr := &a.ptr.press
	switch {
	case pr.n != n:
		return // Another press since: an old answer is never used, nor said
	case errors.Is(err, twin.ErrNothingToDrag), errors.Is(err, twin.ErrSessionEnded):
		return
	case err != nil:
		s.Notify(err.Error())
		return
	case !pr.down || len(paths) == 0:
		return // Let go meanwhile
	}
	if why := dragBound(paths); why != "" {
		s.Notify(why)
		return
	}
	// Copy only, and no OnDone: nothing is done when it ends.
	switch err := a.startDrag(w, gui.FileDragCfg{Paths: paths, Actions: gui.DragCopy}); {
	case err == nil:
	case errors.Is(err, gui.ErrFileDragNoPress):
		return
	case errors.Is(err, gui.ErrFileDragUnsupported):
		a.drag.unsupported = true
		s.Notify(dragUnsupportedNote)
		return
	case errors.Is(err, gui.ErrFileDragBusy):
		s.Notify(dragBusyNote)
		return
	default:
		s.Notify("Drag: " + err.Error())
		return
	}
	// The window system has the pointer now, and the release will not come.
	a.msgs = a.ptr.blur(a.msgs[:0])
	a.sendAll()
	s.DragStarted()
	if note != "" {
		s.Notify(note)
	}
}

// dragBound says why paths are more than a drag hands over, "" when they are not: too
// many, a path whose line of the list is too long (dragLineMax), or a list of URIs too
// long (dragListMax). A path go-gui makes no URI of is refused as go-gui would refuse it;
// Twin names none.
func dragBound(paths []string) string {
	if n := len(paths); n > dragPathsMax {
		return fmt.Sprintf("Drag: %d items are more than a drag takes (%d); drag their folder instead", n, dragPathsMax)
	}
	size := 0
	for _, p := range paths {
		uri, err := gui.FileURI(p)
		if err != nil {
			return "Drag: " + err.Error()
		}
		if len(uri)+len("\r\n") > dragLineMax {
			// Not named: it is some thousand bytes, and the status bar is a line.
			return fmt.Sprintf("Drag: one of these %d items has a path too long to be dragged (%d bytes as an address, at most %d)", len(paths), len(uri), dragLineMax-len("\r\n"))
		}
		if size += len(uri) + len("\r\n"); size > dragListMax {
			return fmt.Sprintf("Drag: the paths of these %d items make a longer list than a drag takes (%d KiB); drag fewer, or their folder", len(paths), dragListMax>>10)
		}
	}
	return ""
}
