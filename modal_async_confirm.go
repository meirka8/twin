package main

import (
	"slices"
	"strings"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// asyncConfirm is a yes/no question that comes from a command result rather than from a key,
// about something that cannot be undone: a permanent delete. Since the user did not ask for
// it, keys meant for something else (a quick search, a second y for the dialog before it, a
// key held down, pane keys pressed slowly out of habit) must never answer it. So:
//
//   - It is a panel in place of the active pane that says what it asks.
//   - Only Shift+Delete (or Shift+F8, where the terminal reports it), the permanent-delete
//     keys, confirm: no pane, quick-search or dialog key does, so no habit can. Esc, Enter
//     and n dismiss it. Every other key does nothing, and arms its keyGuard again.
//   - Its keyGuard holds every key back until a quiet spell after it comes on top by itself,
//     and a key pressed too soon after the one before (see keyGuard).
//   - Letters are taken without regard to case, so Caps Lock changes nothing.
//
// It is opened with m.openBelow, below any dialog open at the time, as every modal that
// arrives from a result is; so is Trash's question on an SFTP pane, which has no trash
// (askRemoteDelete: remoteDeleteAskMsg, once the server said whether the path is safe). A
// question a key asks at once that must be answered the same strict way may also be opened
// on top with m.openModal after arm, so the key that asked, held down, does not run into it.
type asyncConfirm struct {
	keyGuard
	title   string   // Heading of the panel: "Delete for good?"
	body    []string // Paragraphs, wrapped to the panel; may quote names (drawn through safeText)
	confirm string   // What confirming does, for the hint: "Delete for good"
	onYes   func(m *model) tea.Cmd
	onNo    func(m *model) tea.Cmd // Optional: run when it is dismissed
}

// asyncConfirmKeys are the keys that confirm an asyncConfirm.
var asyncConfirmKeys = []string{"shift+delete", "shift+f8"}

// newAsyncConfirm returns the question titled title, saying body; confirm says what
// confirming does. onYes runs on confirmation; onNo, if not nil, when it is dismissed.
func newAsyncConfirm(title string, body []string, confirm string, onYes, onNo func(m *model) tea.Cmd) asyncConfirm {
	return asyncConfirm{title: title, body: body, confirm: confirm, onYes: onYes, onNo: onNo}
}

// uncovered arms the keyGuard: the question has come on top by itself (see uncoverer).
func (c asyncConfirm) uncovered(m *model) modal {
	c.arm(m)
	return c
}

func (c asyncConfirm) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if k := strings.ToLower(key.String()); ok && (k == "esc" || k == "enter" || k == "n") {
		// Keeping is always safe: never held back by the guard.
		if c.onNo == nil {
			return nil, nil
		}
		return nil, c.onNo(m)
	}
	if c.blocks(m, msg) || !ok {
		return c, nil
	}
	if slices.Contains(asyncConfirmKeys, strings.ToLower(key.String())) {
		c.answered()
		return nil, c.onYes(m)
	}
	c.arm(m) // A key it does not take: keys typed on after it must wait for a quiet spell
	return c, nil
}

func (c asyncConfirm) paneView(m *model, width, height int) string {
	st := &m.styles
	inner := max(width-st.panel.GetHorizontalFrameSize(), 1)
	lines := []string{st.heading.Render(ansi.Truncate(safeText(c.title), inner, "…")), ""}
	for _, p := range c.body {
		for _, l := range calculateWrappedLines(safeText(p), inner) {
			lines = append(lines, strings.TrimRight(l, " "))
		}
	}
	// The keys on lines of their own, so that a narrow pane never cuts them off.
	yes := ansi.Truncate(st.hintKey.Render("[Shift+Delete]")+" "+safeText(c.confirm), inner, "…")
	no := ansi.Truncate(st.hintKey.Render("[Esc/Enter]")+" Keep", inner, "…")
	rows := max(height-st.panel.GetVerticalFrameSize()-3, 0) // Less a gap and the two hints
	if len(lines) > rows {
		lines = append(lines[:max(rows-1, 0)], "…")
	}
	for len(lines) < rows {
		lines = append(lines, "")
	}
	lines = append(lines, "", yes, no)
	return st.panel.Width(width).Height(height).Render(strings.Join(lines, "\n"))
}

// statusView leaves the status bar to the toast: an error reported with the question shows.
func (c asyncConfirm) statusView(*model) string { return "" }

var _ uncoverer = asyncConfirm{}
