package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// Inserting names and paths into the command line: Alt+Enter (insert_names) types the names
// of the active pane's targets at the line's cursor, Ctrl+X (insert_menu) opens a short menu
// of what else to type (modal_insert_menu.go), and the palette has insert_dir,
// insert_other_dir and insert_paths. With the line closed, each opens it on the draft first.
//
// The rules:
//
//   - Every word is quoted for the shell the line runs in (quoterFor of [shell] program, else
//     $SHELL, see shell_quote.go), as a file operand: a name starting with "-" gets "./". A
//     name the shell cannot be given (a POSIX shell and a name that needs escapes, a shell
//     Twin does not know and a name with a quote) refuses the whole insertion, with the
//     quoter's reason: nothing is typed, never a part.
//   - It goes at the cursor, only where the shell reads a new word (insertionAt): never inside
//     an open quote, right after a "\" or a "$", or inside backquotes. A space goes before it
//     unless the cursor is at the start or after a blank, and after it when text follows.
//     The cursor ends after what was typed. The quoted text is what the field keeps (the
//     quoter writes no character textinput would drop or change); the insertion is refused
//     if it ever were not, so the line run is the line shown.
//   - The names are those of pane.targets(), in listing order, after checkSelection: a lost
//     or wholly hidden selection refuses, as Copy does, and selected entries the pane hides
//     are left out, with a note. ".." is never one: on it with nothing selected, nothing is
//     typed and the line says so.
//   - A name is relative to the active pane's folder, where the line runs. On the trash and
//     on search results the line runs in the folder the pane came from (pane.backDir), where
//     neither a trashed item's name (the trash renames what it holds) nor a result's path below
//     the folder searched (which need not be that folder) finds the file: there names are the
//     full paths, which are real local paths (localBacked). Any other source is refused.
//   - A folder (p, P) is the one a shell on that pane would start in: the pane's folder, or on
//     the trash and search results the folder it came from.
//   - A refusal shows after the line (cmdlineModal.note) until the next key, never as a toast,
//     which would wait behind the line; a refusal of the quoter is also logged, in full.

// insertAction names the insert keys in their messages.
const insertAction = "Insert"

// insertWhat is what an insertion types.
type insertWhat int

const (
	insertNames    insertWhat = iota // The targets' names (full paths on the trash and search results)
	insertPaths                      // The targets' full paths
	insertDir                        // The active pane's folder
	insertOtherDir                   // The other pane's folder
	insertCursor                     // The name of the entry under the cursor
)

// insertActions are the actions that insert, by name: inside the command line their keys
// insert rather than open it again.
var insertActions = map[string]insertWhat{
	"insert_names":     insertNames,
	"insert_paths":     insertPaths,
	"insert_dir":       insertDir,
	"insert_other_dir": insertOtherDir,
}

// insertInto returns the run function of an insert action: the command line opens on the
// draft, with what inserted at its cursor or the reason not.
func insertInto(what insertWhat) func(*model) tea.Cmd {
	return func(m *model) tea.Cmd {
		c := newCmdlineModal(m)
		c = c.insert(m, what)
		c.fit(m)
		m.openModal(c)
		return nil
	}
}

// openInsertMenu opens the command line on the draft and the insert menu over it.
func (m *model) openInsertMenu() tea.Cmd {
	m.openModal(newCmdlineModal(m))
	m.openModal(insertMenu{})
	return nil
}

// insertKey handles a key of the command line that inserts (an insert action's key, Alt+Enter
// by default) or opens the insert menu (Ctrl+X): ok is false for any other key.
func (c cmdlineModal) insertKey(m *model, msg tea.KeyPressMsg) (_ modal, _ tea.Cmd, ok bool) {
	if m.keyRuns(msg, "insert_menu") {
		m.openModal(insertMenu{})
		return c, nil, true
	}
	for name, what := range insertActions {
		if m.keyRuns(msg, name) {
			return c.insert(m, what), nil, true
		}
	}
	return c, nil, false
}

// insert types what at the cursor of the line, or puts the reason it cannot in the note.
func (c cmdlineModal) insert(m *model, what insertWhat) cmdlineModal {
	note, err := c.tryInsert(m, what)
	switch {
	case err != nil:
		c.note = err.Error()
	case note != "":
		c.note = note
	}
	return c
}

// tryInsert is insert: the note to show after a success, or the refusal.
func (c *cmdlineModal) tryInsert(m *model, what insertWhat) (string, error) {
	program, _ := m.cfg.Shell.program(os.Getenv) // A $SHELL that cannot be used is logged by Enter
	q := quoterFor(program)
	line, cursor := c.input.Value(), c.input.Position()
	before, after, err := q.insertionAt(line, cursor)
	if err != nil {
		// The reason first, so that it shows on a narrow line: "the cursor is inside a quote".
		why := strings.TrimPrefix(err.Error(), errNoInsertHere.Error()+": ")
		return "", fmt.Errorf("%s; nothing typed", capitalize(why))
	}
	words, note, err := m.insertWords(what)
	if err != nil {
		return "", err
	}
	quoted, err := q.quoteWords(words, true)
	if err != nil {
		err = fmt.Errorf("%s: %w", insertAction, err)
		m.logNotice(err.Error())
		return "", err
	}
	rs := []rune(line)
	typed := before + quoted
	value := string(rs[:cursor]) + typed + after + string(rs[cursor:])
	next := c.input
	next.SetValue(value)
	if next.Value() != value {
		return "", fmt.Errorf("%s: the line could not hold the text as it is", insertAction) // Never, by the quoter's rules
	}
	next.SetCursor(cursor + utf8.RuneCountInString(typed+after))
	c.input = next
	return note, nil
}

// errNothingToInsert is an insertion with no entry to name.
var errNothingToInsert = errors.New("nothing to insert")

// insertWords are the words what names, unquoted, from m's panes, and a note to show (the
// selected entries left out).
func (m *model) insertWords(what insertWhat) ([]string, string, error) {
	p := m.activePane()
	switch what {
	case insertDir:
		dir, err := shellFolder(p)
		return []string{dir}, "", err
	case insertOtherDir:
		dir, err := shellFolder(m.inactivePane())
		return []string{dir}, "", err
	case insertCursor:
		full, err := insertFull(p)
		if err != nil {
			return nil, "", err
		}
		f, ok := p.cursorFile()
		switch {
		case !ok:
			return nil, "", fmt.Errorf("%s: %w: no entry under the cursor", insertAction, errNothingToInsert)
		case f.IsParent:
			return nil, "", fmt.Errorf("%s: the cursor is on ..; nothing inserted", insertAction)
		}
		return []string{insertWord(f, full)}, "", nil
	}
	full, err := insertFull(p)
	if err != nil {
		return nil, "", err
	}
	if err := p.checkSelection(insertAction); err != nil {
		return nil, "", err
	}
	files := p.targets()
	if len(files) == 0 {
		if f, ok := p.cursorFile(); ok && f.IsParent {
			return nil, "", fmt.Errorf("%s: the cursor is on ..; nothing inserted", insertAction)
		}
		return nil, "", fmt.Errorf("%s: %w", insertAction, errNothingToInsert)
	}
	words := make([]string, 0, len(files))
	for _, f := range files {
		words = append(words, insertWord(f, full || what == insertPaths))
	}
	return words, p.leftOut(insertAction), nil
}

// insertWord is what names f on the line: its full path, or its name.
func insertWord(f file, full bool) string {
	if full {
		return f.Path
	}
	return f.Name
}

// insertFull says whether the entries of p are named by their full paths (the trash, search
// results), and refuses a source whose paths are not local ones.
func insertFull(p *pane) (bool, error) {
	if isLocal(p.source) {
		return false, nil
	}
	if shellBacked(p.source) {
		return true, nil
	}
	return false, fmt.Errorf("%s works on the local filesystem only", insertAction)
}

// shellBacked reports whether src is one a shell on it starts in the folder the pane came
// from: a nestedSource whose paths are real local ones (the trash, search results).
func shellBacked(src Source) bool {
	_, nested := src.(nestedSource)
	_, backed := src.(localBacked)
	return nested && backed
}

// shellFolder is the folder a shell on p starts in: its own, or the one it came from (see
// the rules).
func shellFolder(p *pane) (string, error) {
	switch {
	case isLocal(p.source):
		return p.path, nil
	case shellBacked(p.source):
		return p.backDir(), nil
	}
	return "", fmt.Errorf("%s works on the local filesystem only", insertAction)
}
