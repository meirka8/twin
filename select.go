package main

import (
	"fmt"
	"maps"
	"strings"

	tea "charm.land/bubbletea/v2"
)

// Selecting many entries at once: by pattern (+ and -), inverted (*), by the extension of
// the entry under the cursor, by the names of the other pane, and over a range with
// Shift+Up and Shift+Down. Every one of them acts on the entries the pane shows: an entry
// hidden by the filter or as a hidden file is never selected or deselected by them, and
// ".." never is. A selected entry keeps its identity (fileID) as Insert's does, so a file
// replaced under the same name drops out of the selection on the next reload.

// rangeMode is what Shift+Up and Shift+Down do to the entries they pass over: the first
// press decides, from the entry under the cursor, and the next ones do the same, so a
// range comes out all selected or all deselected, as in mc and Total Commander.
type rangeMode int8

const (
	rangeNone     rangeMode = iota // No range under way: the next Shift+arrow starts one
	rangeSelect                    // The range selects
	rangeDeselect                  // The range deselects
)

// groupMatcher tells which entries a select or unselect pattern takes: the files whose
// names match it, or, with a "/" at the end of the pattern, the folders. The pattern is
// matched as the quick filter's (see filterMatcher): a glob such as *.go, or else a part of
// the name, in any case.
type groupMatcher struct {
	names   filterMatcher
	folders bool
}

func newGroupMatcher(pattern string) groupMatcher {
	trimmed, folders := strings.CutSuffix(pattern, "/")
	return groupMatcher{names: newFilterMatcher(trimmed), folders: folders}
}

// match reports whether the pattern takes f. ".." never matches.
func (g groupMatcher) match(f file) bool {
	return !f.IsParent && f.IsDir == g.folders && g.names.match(f.shownName()) // A search result by its path
}

// what names an entry the pattern takes, for messages: "file" or "folder".
func (g groupMatcher) what() string {
	if g.folders {
		return "folder"
	}
	return "file"
}

// mark selects the shown entries for which take is true (on), or deselects them, and
// returns how many changed. ".." is never selected. The selection is a new map, since an
// older model may share the old one.
func (p *pane) mark(on bool, take func(f file) bool) int {
	sel := maps.Clone(p.selected)
	if sel == nil {
		sel = make(map[string]fileID)
	}
	n := 0
	for _, f := range p.files {
		if f.IsParent || !take(f) {
			continue
		}
		_, was := sel[f.Path]
		switch {
		case on && !was:
			sel[f.Path] = f.ID
			n++
		case !on && was:
			delete(sel, f.Path)
			n++
		}
	}
	p.selected = sel
	if n > 0 {
		p.selectionLost = false // The user chose a selection again
	}
	return n
}

// invertFiles turns the selection of every file the pane shows around, as mc does: the
// folders keep theirs, and the entries the pane does not show keep theirs too.
func (p *pane) invertFiles() {
	sel := maps.Clone(p.selected)
	if sel == nil {
		sel = make(map[string]fileID)
	}
	for _, f := range p.files {
		if f.IsParent || f.IsDir {
			continue
		}
		if _, was := sel[f.Path]; was {
			delete(sel, f.Path)
		} else {
			sel[f.Path] = f.ID
		}
	}
	p.selected = sel
	p.selectionLost = false
}

// rangeStep is Shift+Up (step -1) or Shift+Down (step 1): it selects or deselects the
// entry under the cursor, as the first press of the range decided (see rangeMode), and
// moves the cursor on. ".." is passed over, never selected; at the end of the listing the
// cursor stays, and the last entry keeps the range's state.
func (p *pane) rangeStep(step int) {
	f, ok := p.cursorFile()
	if !ok {
		return
	}
	if p.ranging == rangeNone {
		p.ranging = rangeSelect
		if _, was := p.selected[f.Path]; was && !f.IsParent {
			p.ranging = rangeDeselect
		}
	}
	if !f.IsParent { // Only this entry changes, so the map is changed in place, as Insert does
		if p.ranging == rangeSelect {
			p.selected[f.Path] = f.ID
		} else {
			delete(p.selected, f.Path)
		}
	}
	p.selectionLost = false
	p.cursor = clampIndex(p.cursor+step, len(p.files))
}

// endTyping ends what the keys typed into the pane had under way: the quick search and a
// Shift range. An action does, before it runs.
func (p *pane) endTyping() {
	p.stopSearch()
	p.ranging = rangeNone
}

// stopSearch ends the quick search: its query, and the open search of quick_search.
func (p *pane) stopSearch() {
	p.search.Reset()
	p.searching = false
}

// typing reports whether the quick search takes the keys that type: while its query has
// text, or since quick_search opened it.
func (p pane) typing() bool { return p.searching || p.search.Value() != "" }

// keepSearch clears the quick search when the entry it found is no longer under the
// cursor after the listing changed (at was its path): it moved away, was deleted, or the
// filter hides it. So the status bar never shows a search for an entry that is gone.
func (p *pane) keepSearch(at string) {
	if p.search.Value() == "" {
		return
	}
	if f, ok := p.cursorFile(); !ok || f.Path != at {
		p.stopSearch() // A search quick_search opened too
	}
}

// The run functions of the selection actions.

// selectGroup asks for a pattern and selects the files it matches (folders with a "/" at
// its end) among those the active pane shows.
func (m *model) selectGroup() tea.Cmd {
	return m.askGroup("Select: ", true)
}

// unselectGroup asks for a pattern and deselects the files it matches (folders with a "/"
// at its end) among those the active pane shows.
func (m *model) unselectGroup() tea.Cmd {
	return m.askGroup("Unselect: ", false)
}

// askGroup opens the prompt of selectGroup (on) or unselectGroup, filled with "*". The
// answer applies to the pane that was active when it was asked.
func (m *model) askGroup(prompt string, on bool) tea.Cmd {
	id := m.activePane().id
	in := newInputModal(prompt, func(m *model, pattern string) tea.Cmd {
		if pattern == "" {
			return nil // Nothing typed: as good as Esc
		}
		for _, p := range m.panes() {
			if p.id == id {
				g := newGroupMatcher(pattern)
				return m.notify(groupNote(p.mark(on, g.match), on, g.what(), pattern))
			}
		}
		return nil
	})
	in.input.SetValue("*")
	in.input.CursorEnd()
	m.openModal(in)
	return nil
}

// groupNote says what a select or unselect pattern did.
func groupNote(n int, on bool, what, pattern string) string {
	switch {
	case n == 0 && on:
		return fmt.Sprintf("No more %ss to select match %s", what, safeText(pattern))
	case n == 0:
		return fmt.Sprintf("No selected %ss match %s", what, safeText(pattern))
	case on:
		return "Selected " + plural(n, what)
	}
	return "Deselected " + plural(n, what)
}

// invertSelection inverts the selection of the files the active pane shows.
func (m *model) invertSelection() tea.Cmd {
	m.activePane().invertFiles()
	return nil
}

// selectByExtension selects the files the active pane shows with the extension of the file
// under the cursor, in any case; on a file without one, the files without one.
func (m *model) selectByExtension() tea.Cmd {
	p := m.activePane()
	f, _ := p.cursorFile()
	ext := extOf(f)
	n := p.mark(true, func(g file) bool { return !g.IsDir && strings.EqualFold(extOf(g), ext) })
	what := "." + ext
	if ext == "" {
		what = "no extension"
	}
	return m.notify(fmt.Sprintf("Selected %s with %s", plural(n, "more file"), safeText(what)))
}

// selectSameAsOther selects the entries the active pane shows whose names the other pane
// lists too, a folder for a folder and a file for a file, hidden there or not.
func (m *model) selectSameAsOther() tea.Cmd {
	type key struct {
		name string
		dir  bool
	}
	there := make(map[key]bool)
	for _, f := range m.inactivePane().all {
		if !f.IsParent {
			there[key{f.Name, f.IsDir}] = true
		}
	}
	n := m.activePane().mark(true, func(f file) bool { return there[key{f.Name, f.IsDir}] })
	return m.notify(fmt.Sprintf("Selected %s also in the other pane", plural(n, "more item")))
}
