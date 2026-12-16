package main

import tea "charm.land/bubbletea/v2"

// A result is what a command reports back: a message that knows how to apply itself to the
// model. Update hands every result to its apply method, whatever modal is open, before it
// routes keys and pastes. Each result type lives next to the command that returns it; one
// that belongs to a modal (previewReadyMsg, transferPlannedMsg) finds that modal on the
// stack itself, so a stale result changes nothing.
type result interface {
	// apply changes m by the result and returns the command to run next, if any.
	apply(m *model) tea.Cmd
}
