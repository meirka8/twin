package main

import (
	"fmt"
	"slices"

	tea "charm.land/bubbletea/v2"
)

// conflictModal asks about each file of a copy or move batch that already exists at the
// destination, in the status bar, then runs the whole batch: the files without a conflict
// together with the ones chosen for overwriting. Nothing is copied or moved before every
// conflict is decided, and Esc cancels the whole batch.
type conflictModal struct {
	conflicts   []fileConflict // Still waiting for a decision; the first is asked about
	clean       []file         // Files of the batch with no conflict
	toOverwrite []fileConflict // Conflicting files the user chose to overwrite
	src, dst    Source         // Where the files come from, and where they go
	dest        string         // Destination directory, of dst
	move        bool
}

func (c conflictModal) update(m *model, msg tea.Msg) (modal, tea.Cmd) {
	key, ok := msg.(tea.KeyPressMsg)
	if !ok {
		return c, nil
	}
	switch key.String() {
	case "y", "Y": // Overwrite this file
		c = c.decide(1, true)
	case "n", "N": // Skip this file
		c = c.decide(1, false)
	case "a", "A": // Overwrite all remaining
		c = c.decide(len(c.conflicts), true)
	case "s", "S": // Skip all remaining
		c = c.decide(len(c.conflicts), false)
	case "esc": // Cancel the whole batch
		return nil, nil
	}
	if len(c.conflicts) > 0 {
		return c, nil
	}
	return nil, c.run(m)
}

// decide answers the next n conflicts: overwrite them, or skip them.
func (c conflictModal) decide(n int, overwrite bool) conflictModal {
	if overwrite {
		c.toOverwrite = slices.Clip(c.toOverwrite) // Appending must not write into an older copy's array
		c.toOverwrite = append(c.toOverwrite, c.conflicts[:n]...)
	}
	c.conflicts = c.conflicts[n:]
	return c
}

// run returns the command that copies or moves the batch once every conflict is decided:
// the clean files are only created, never replacing what may have appeared since the plan,
// and the ones to overwrite replace only what the plan saw there.
func (c conflictModal) run(m *model) tea.Cmd {
	items := make([]transferItem, 0, len(c.clean)+len(c.toOverwrite))
	for _, f := range c.clean {
		items = append(items, cleanItem(f))
	}
	for _, conflict := range c.toOverwrite {
		items = append(items, conflict.overwrite())
	}
	if len(items) == 0 {
		return nil
	}
	return transferFilesCmd(m.jobs, c.src, items, c.dst, c.dest, c.move)
}

func (c conflictModal) paneView(*model, int, int) string { return "" }

func (c conflictModal) statusView(m *model) string {
	return m.styles.conflict.Render(fmt.Sprintf("Overwrite %s? (y/n/A/s)", safeText(c.conflicts[0].Source.Name)))
}
