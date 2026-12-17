package main

import (
	"slices"
	"time"

	tea "charm.land/bubbletea/v2"
)

// A modal is a dialog over the panes: a prompt in the status bar, or a panel in place of
// the active pane. Open modals form a stack; the one on top gets every key press, paste and
// any other message Update does not handle itself, so nothing reaches the panes or the
// modals below it until it closes. The panes show the topmost modal with a pane view, so a
// question asked from a panel leaves the panel visible; the status bar shows only the top
// modal's line.
//
// Modals are values, like the model: update returns the modal's new state.
type modal interface {
	// update handles a message while the modal is on top. It returns the modal's new state,
	// or nil to close it. It can open another modal over itself with m.openModal.
	update(m *model, msg tea.Msg) (modal, tea.Cmd)
	// paneView renders the modal in place of the active pane, in a box of width×height
	// cells border included, or returns "" to leave the pane to the modals below it.
	paneView(m *model, width, height int) string
	// statusView renders the modal's line in the status bar while it is on top, or returns
	// "" to leave the status bar to the file under the cursor and the error toast.
	statusView(m *model) string
}

// A wideModal is shown over both panes rather than in place of the active one: its
// paneView gets the width of both panes' boxes.
type wideModal interface {
	wide()
}

// A resizer is a modal that keeps something computed for the size of the pane it is shown
// in. relayout gives it the new size through resized, which returns its new state.
type resizer interface {
	resized(m *model) modal
}

// resizeModals lets every modal on the stack that keeps something sized (see resizer)
// compute it again for the current layout.
func (m *model) resizeModals() {
	for i, md := range m.modals {
		if r, ok := md.(resizer); ok {
			m.setModal(i, r.resized(m))
		}
	}
}

// openModal puts md on top of the stack.
func (m *model) openModal(md modal) {
	m.modals = append(slices.Clip(m.modals), md) // Never writes into a stack another model shares
}

// openBelow puts md at the bottom of the stack: a dialog that arrives from a command
// result rather than a key, so that keys typed into a dialog opened in the meantime never
// answer it. If it lands on top (the stack was empty), it is told so (see uncoverer).
func (m *model) openBelow(md modal) {
	m.modals = slices.Insert(slices.Clone(m.modals), 0, md)
	if len(m.modals) == 1 {
		if u, ok := md.(uncoverer); ok {
			m.modals[0] = u.uncovered(m)
		}
	}
}

// An uncoverer is a modal that wants to know when it comes on top by itself rather than by
// a key: put there by openBelow, or uncovered because the modal over it closed. It then
// gets the keys, and returns its new state from uncovered; a dialog with a keyGuard arms
// it there.
type uncoverer interface {
	uncovered(m *model) modal
}

// setModal replaces the modal at index i of the stack with md, or removes it if md is nil.
// A modal that comes back on top that way is told so (see uncoverer).
func (m *model) setModal(i int, md modal) {
	m.modals = slices.Clone(m.modals)
	if md != nil {
		m.modals[i] = md
		return
	}
	m.modals = slices.Delete(m.modals, i, i+1)
	if n := len(m.modals); n > 0 && i == n {
		if u, ok := m.modals[n-1].(uncoverer); ok {
			m.modals[n-1] = u.uncovered(m)
		}
	}
}

// The delays of a keyGuard.
const (
	// surfaceDelay is the quiet spell a dialog that comes on top by itself waits for before
	// it takes a key: no key at all for this long. A key pressed before that was most likely
	// meant for something else (the quick search being typed, the dialog that just closed,
	// a key pressed twice), and so is one typed on at the same pace.
	surfaceDelay = 500 * time.Millisecond
	// keyGap is how long before a key the previous one must have been pressed for the key
	// to count after an answer: a key held down repeats far faster, so it never answers
	// more than once. Terminals do not say that a key repeats (only the Kitty protocol's
	// event types would, which Twin does not ask for).
	keyGap = 200 * time.Millisecond
)

// keyGuard keeps a dialog that comes up by itself, and that a key can answer for good (an
// overwrite, a delete), from taking a key meant for something else, or a held one.
//
// Its rules, for key presses only (other messages always pass):
//
//   - Once armed, no key counts until there has been no key for surfaceDelay: each key
//     pressed sooner is ignored and starts the wait over. So steady typing that goes on as
//     the dialog appears never answers it, however slow, as long as the keys come less
//     than surfaceDelay apart; the first key after a real pause does.
//   - After an answer, the next key counts only if it comes keyGap after the one before;
//     a key that does not is ignored and the next one is held to the same rule. So a key
//     held down answers one question, not every one after it.
//
// How a dialog uses it: embed it as a value; arm it in uncovered (see uncoverer), so that
// it is armed whenever it comes on top by itself (put there by openBelow, or uncovered);
// ask blocks first thing in update and return the dialog's state either way, since blocks
// notes the key; call answered after each answer; and arm it again whenever the dialog
// refuses what a key asked for (a name it cannot take, an answer that stopped short), so
// that keys typed on in the meantime do not answer what it shows next. Times come from
// m.keyClock.
//
// The zero keyGuard is not armed: it blocks nothing but a key too soon after an answer.
type keyGuard struct {
	quietSince time.Time // Armed: no key counts until surfaceDelay after this, the last key
	lastKeyAt  time.Time // When the last key press reached blocks, counted or not
	gap        bool      // The next key counts only keyGap after the one before
}

// arm starts the wait for a quiet spell: the dialog has just come on top, or refused a key.
func (g *keyGuard) arm(m *model) {
	g.quietSince, g.gap = m.keyClock(), true
}

// answered makes the next key count only if it comes keyGap after the one before.
func (g *keyGuard) answered() { g.gap = true }

// blocks reports whether the dialog must ignore msg, by the rules on keyGuard, and notes
// the key press: a blocked one within the quiet spell starts the spell over.
func (g *keyGuard) blocks(m *model, msg tea.Msg) bool {
	if _, ok := msg.(tea.KeyPressMsg); !ok {
		return false
	}
	now := m.keyClock()
	last := g.lastKeyAt
	g.lastKeyAt = now
	if !g.quietSince.IsZero() {
		if now.Sub(g.quietSince) < surfaceDelay {
			g.quietSince = now // Not quiet yet: wait from this key on
			return true
		}
		g.quietSince = time.Time{}
	}
	if g.gap {
		if !last.IsZero() && now.Sub(last) < keyGap {
			return true
		}
		g.gap = false
	}
	return false
}

// updateTopModal hands msg to the modal on top of the stack. Any modal it opens stays above
// it, or takes its place if it closed.
func (m *model) updateTopModal(msg tea.Msg) tea.Cmd {
	i := len(m.modals) - 1
	next, cmd := m.modals[i].update(m, msg)
	m.setModal(i, next)
	return cmd
}
