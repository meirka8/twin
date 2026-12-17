package main

import (
	"slices"

	tea "charm.land/bubbletea/v2"
)

// confirmNoKeys say no to a confirmModal.
var confirmNoKeys = []string{"n", "N", "esc"}

// confirmModal asks a yes/no question in the status bar: y runs onYes, n or Esc closes it,
// and any other key is ignored.
//
// Its keyGuard blocks nothing while the question is opened by a key, as most are. One that
// comes up by itself (opened with openBelow from a command result, or uncovered when the
// dialog over it closes) waits for a quiet spell before a key counts, and so does one after
// a key it ignored: keys typed on before it was seen never answer it (see keyGuard). Only
// yes is guarded: no, which changes nothing, always counts.
type confirmModal struct {
	keyGuard
	prompt string // The question, without the (y/n)
	onYes  func(m *model) tea.Cmd
}

func newConfirmModal(prompt string, onYes func(m *model) tea.Cmd) confirmModal {
	return confirmModal{prompt: prompt, onYes: onYes}
}

// uncovered arms the keyGuard: the question has come on top by itself (see uncoverer).
func (c confirmModal) uncovered(m *model) modal {
	c.arm(m)
	return c
}

func (c confirmModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if ok && slices.Contains(confirmNoKeys, key.String()) {
		return nil, nil // Saying no is always safe: never held back by the guard
	}
	if c.blocks(m, msg) || !ok {
		return c, nil
	}
	switch key.String() {
	case "y", "Y":
		c.answered()
		return nil, c.onYes(m)
	}
	c.arm(m) // A key it does not take: keys typed on after it must wait for a quiet spell
	return c, nil
}

func (c confirmModal) paneView(*model, int, int) string { return "" }

func (c confirmModal) statusView(m *model) string {
	return m.styles.confirmPrompt.Render(safeText(c.prompt) + " (y/n)") // It may quote a name
}

var _ uncoverer = confirmModal{}
