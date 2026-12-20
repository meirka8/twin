package main

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// Multi-rename (Ctrl+M, or Rename on two or more entries): new names for many entries of
// one folder at once, from a rule (modal_multirename.go is the dialog).
//
// The rule. A name mask and an extension mask, with placeholders as Total Commander has
// them: [N] the name without its extension, [E] the extension without its dot, [C] a
// counter (start, step and width are settings of the dialog), [P] the name of the folder,
// and ranges of characters: [N2-5] the 2nd to the 5th, [N3] the 3rd, [N4-] the 4th on
// ([E] takes them too). [[] and []] are a bracket. The extension is what follows the last
// dot, for a file whose name does not start with it; a folder has none. The new name is
// the name mask's text, then a dot and the extension mask's if that is not empty. Then
// find and replace (plain text, or a regular expression whose replacement may use ${1}),
// then the case (lower, upper, or a capital at the start of each word).
//
// The plan. planRenames checks the new names together, without looking at the disk
// again: each must be a file name (checkFileName), no two entries may get the same one,
// and none may be the name of an entry of the folder that is not part of the batch (as
// listed). An entry whose name does not change is left out of the batch, and keeps its
// name: another entry cannot take it.
//
// Execute. A job (multiRenameJob) opens the folder only if it is still the one listed
// (listedDir), checks every entry against its identity as listed (stillUnchanged) and every
// new name for being free, before it renames anything; then renameBatch renames the
// entries one by one, relative to the folder's descriptor, each with RENAME_NOREPLACE, so
// nothing is ever replaced. The order comes from the disk: an entry whose new name is free
// goes first; one whose new name is held by another entry of the batch waits for it; when
// every one left waits (a swap a→b, b→a, a cycle, or a name that finds the entry itself on
// a case-insensitive filesystem) one of them goes to a temporary name, ".twin-rename-*",
// first. Each entry is checked again right before each of its renames.
//
// Failure. If any rename fails, or an entry changed, or a new name was taken meanwhile,
// renameBatch puts back what it did, in reverse, each with RENAME_NOREPLACE and only while
// the entry is what it renamed: so the folder is as it was, and the error says so; what it
// could not put back, it names ("a is now called .twin-rename-x"). Never two entries
// under one name, never an entry lost.
//
// Undo. A batch pushes one undoRename entry with every item; its job (multiRenameBackJob)
// is renameBatch again in the other direction, in the folder the batch was in
// (openOrigin), with the same rules: all go back, or none.

// renameCase is the case a rule gives the new names.
type renameCase int

const (
	caseUnchanged renameCase = iota
	caseLower
	caseUpper
	caseTitle // A capital at the start of each word, the rest small
	caseCount
)

func (c renameCase) String() string {
	switch c {
	case caseLower:
		return "lower"
	case caseUpper:
		return "UPPER"
	case caseTitle:
		return "Title"
	}
	return "unchanged"
}

// renameRule is what the dialog asks for: how a new name is made from an old one.
type renameRule struct {
	nameMask, extMask string
	find, replace     string
	regex             bool
	letterCase        renameCase
	start, step       int // The counter: its first value, and what it adds for each entry
	width             int // The counter's digits at least, with zeros in front
}

// defaultRule keeps every name as it is.
func defaultRule() renameRule {
	return renameRule{nameMask: "[N]", extMask: "[E]", start: 1, step: 1, width: 1}
}

// maxCounterWidth is the widest a counter is padded to.
const maxCounterWidth = 10

// maskPart is a piece of a mask: literal text, or a placeholder.
type maskPart struct {
	text string // A literal, when kind is 0
	kind byte   // 'N', 'E', 'C' or 'P'
	// from and to are the characters a range takes, counted from 1 and inclusive; 0 for
	// to means to the end. A placeholder without a range is from 1 to 0.
	from, to int
}

// parseMask splits a mask into its parts, or says what is wrong with it.
func parseMask(mask string) ([]maskPart, error) {
	var parts []maskPart
	literal := func(s string) {
		if n := len(parts); n > 0 && parts[n-1].kind == 0 {
			parts[n-1].text += s
			return
		}
		parts = append(parts, maskPart{text: s})
	}
	for mask != "" {
		i := strings.IndexByte(mask, '[')
		if i < 0 {
			literal(mask)
			break
		}
		literal(mask[:i])
		mask = mask[i:]
		switch {
		case strings.HasPrefix(mask, "[[]"):
			literal("[")
			mask = mask[3:]
			continue
		case strings.HasPrefix(mask, "[]]"):
			literal("]")
			mask = mask[3:]
			continue
		}
		end := strings.IndexByte(mask, ']')
		if end < 0 {
			return nil, fmt.Errorf("%s has no ] after it; [[] is a [", safeText(mask))
		}
		p, err := parsePlaceholder(mask[1:end])
		if err != nil {
			return nil, err
		}
		parts = append(parts, p)
		mask = mask[end+1:]
	}
	return parts, nil
}

// parsePlaceholder reads what is between the brackets of a placeholder: N, E, C, P, and
// for N and E a range of characters (N3, N2-5, N4-).
func parsePlaceholder(s string) (maskPart, error) {
	bad := fmt.Errorf("[%s] is not a placeholder: [N] name, [E] extension, [C] counter, [P] folder, [N2-5] characters", safeText(s))
	if s == "" {
		return maskPart{}, bad
	}
	p := maskPart{kind: s[0], from: 1}
	rest := s[1:]
	switch p.kind {
	case 'N', 'E':
	case 'C', 'P':
		if rest != "" {
			return maskPart{}, bad
		}
		return p, nil
	default:
		return maskPart{}, bad
	}
	if rest == "" {
		return p, nil
	}
	from, to, isRange := strings.Cut(rest, "-")
	n, err := strconv.Atoi(from)
	if err != nil || n < 1 || n > maxNameBytes {
		return maskPart{}, bad
	}
	p.from, p.to = n, n
	if isRange {
		p.to = 0
		if to != "" {
			m, err := strconv.Atoi(to)
			if err != nil || m < n || m > maxNameBytes {
				return maskPart{}, bad
			}
			p.to = m
		}
	}
	return p, nil
}

// compiledRule is a rule ready to make names: its masks parsed and its pattern compiled.
type compiledRule struct {
	renameRule
	name, ext []maskPart
	re        *regexp.Regexp
}

// compile checks the rule and makes it ready, or says what is wrong in it, field by field.
func (r renameRule) compile() (compiledRule, error) {
	c := compiledRule{renameRule: r}
	var err error
	if c.name, err = parseMask(r.nameMask); err != nil {
		return c, fmt.Errorf("name: %w", err)
	}
	if c.ext, err = parseMask(r.extMask); err != nil {
		return c, fmt.Errorf("extension: %w", err)
	}
	if r.regex && r.find != "" {
		if c.re, err = regexp.Compile(r.find); err != nil {
			return c, fmt.Errorf("find: %w", err)
		}
	}
	if r.width < 0 || r.width > maxCounterWidth {
		return c, fmt.Errorf("counter width: from 0 to %d", maxCounterWidth)
	}
	return c, nil
}

// splitExt splits name into what comes before its last dot and what follows it; a folder,
// a name whose only dot starts it (".bashrc"), a name that ends in its dot ("file.") and a
// name without one have no extension.
func splitExt(name string, dir bool) (stem, ext string, hasExt bool) {
	i := strings.LastIndexByte(name, '.')
	if dir || i <= 0 || i == len(name)-1 {
		return name, "", false
	}
	return name[:i], name[i+1:], true
}

// newName is the name the rule gives f, the entry at index i of the batch (for the
// counter), in the folder called folder.
func (c compiledRule) newName(f file, i int, folder string) string {
	stem, ext, _ := splitExt(f.Name, f.IsDir)
	counter := c.start + i*c.step
	expand := func(parts []maskPart) string {
		var s strings.Builder
		for _, p := range parts {
			switch p.kind {
			case 0:
				s.WriteString(p.text)
			case 'N':
				s.WriteString(runeRange(stem, p.from, p.to))
			case 'E':
				s.WriteString(runeRange(ext, p.from, p.to))
			case 'C':
				if counter < 0 {
					fmt.Fprintf(&s, "-%0*d", c.width, -counter)
				} else {
					fmt.Fprintf(&s, "%0*d", c.width, counter)
				}
			case 'P':
				s.WriteString(folder)
			}
		}
		return s.String()
	}
	name := expand(c.name)
	if e := expand(c.ext); e != "" {
		name += "." + e
	}
	switch {
	case c.find == "":
	case c.re != nil:
		name = c.re.ReplaceAllString(name, c.replace)
	default:
		name = strings.ReplaceAll(name, c.find, c.replace)
	}
	return applyCase(name, c.letterCase)
}

// runeRange is the characters from to to of s, counted from 1 and inclusive; to 0 is to
// the end. A range past the end is cut to it.
func runeRange(s string, from, to int) string {
	if from <= 1 && to == 0 {
		return s
	}
	r := []rune(s)
	if to == 0 || to > len(r) {
		to = len(r)
	}
	if from > to {
		return ""
	}
	return string(r[from-1 : to])
}

// applyCase gives name the case c. Title puts a capital at the start of each word (after
// a space, "_", "-", "(", "[" or at the start) and makes the rest small; the extension, after a
// dot, stays small.
func applyCase(name string, c renameCase) string {
	switch c {
	case caseLower:
		return strings.ToLower(name)
	case caseUpper:
		return strings.ToUpper(name)
	case caseTitle:
		var s strings.Builder
		start := true
		for _, r := range name {
			if start {
				s.WriteRune(unicode.ToTitle(r))
			} else {
				s.WriteRune(unicode.ToLower(r))
			}
			start = strings.ContainsRune(" _-([", r)
		}
		return s.String()
	}
	return name
}

// renameProblem is why a new name of a batch cannot be used.
type renameProblem int

const (
	renameOK        renameProblem = iota
	renameSame                    // The name does not change: left out of the batch
	renameInvalid                 // Not a file name
	renameDuplicate               // Another entry of the batch gets it too
	renameTaken                   // An entry of the folder outside the batch has it
)

// renameCheck is the plan for one entry of a batch: its new name and what is wrong with it.
type renameCheck struct {
	to      string
	problem renameProblem
	why     string // What is wrong, for the dialog: "b.txt already exists"
}

// planRenames checks the new names news of the entries files (in the same order) of one
// folder, whose other entries' names are taken: see the top of this file.
func planRenames(files []file, news []string, taken map[string]bool) []renameCheck {
	checks := make([]renameCheck, len(files))
	count := map[string]int{} // How many entries end up with a name
	kept := map[string]bool{} // The names of the entries that keep theirs
	for i, f := range files {
		checks[i].to = news[i]
		count[news[i]]++
		if news[i] == f.Name {
			checks[i].problem = renameSame
			kept[f.Name] = true
		}
	}
	for i := range files {
		c := &checks[i]
		switch {
		case c.problem == renameSame:
		case checkFileName(c.to) != nil:
			c.problem, c.why = renameInvalid, checkFileName(c.to).Error()
		case mangled(files[i].Name, c.to):
			c.problem, c.why = renameInvalid, errMangled.Error()
		case kept[c.to]:
			c.problem, c.why = renameDuplicate, fmt.Sprintf("%s keeps that name", safeText(c.to))
		case count[c.to] > 1:
			c.problem, c.why = renameDuplicate, fmt.Sprintf("another entry gets %s too", safeText(c.to))
		case taken[c.to]:
			c.problem, c.why = renameTaken, fmt.Sprintf("%s already exists", safeText(c.to))
		}
	}
	return checks
}

// errMangled is why a new name that would lose bytes of the old one cannot be used.
var errMangled = errors.New("the name is not valid UTF-8; this rule would change bytes it cannot show")

// mangled reports whether newName, made by a rule from oldName, which is not valid UTF-8,
// lost some of its bytes: a case or a range of characters turns each byte that is not
// UTF-8 into U+FFFD. Only a rule that keeps such bytes as they are (a mask that takes [N]
// whole, plain find and replace) may rename such an entry.
func mangled(oldName, newName string) bool {
	return !utf8.ValidString(oldName) && strings.Count(newName, "\uFFFD") > strings.Count(oldName, "\uFFFD")
}

// renameItem is an entry of a batch and its new name.
type renameItem struct {
	file file
	to   string
}

// checkRenameItems returns an error unless items can be a batch, by what is known without
// looking at the disk: the job checks it again (see planRenames).
func checkRenameItems(items []renameItem) error {
	seen := map[string]bool{}
	for _, it := range items {
		if it.file.IsParent {
			return fmt.Errorf("rename: %s is the parent entry, which cannot be renamed", it.file.Name)
		}
		if err := checkFileName(it.to); err != nil {
			return fmt.Errorf("rename %s: %w", safeText(it.file.Name), err)
		}
		if mangled(it.file.Name, it.to) {
			return fmt.Errorf("rename %s: %w", safeText(it.file.Name), errMangled)
		}
		if seen[it.to] {
			return fmt.Errorf("rename: two entries would be called %s", safeText(it.to))
		}
		seen[it.to] = true
	}
	return nil
}

// The batch engine.

// renameOp is a rename of a batch: the entry's name, its new one, and its identity as the
// batch saw it (unknown: not checked).
type renameOp struct {
	from, to string
	was      fileID
}

// renameDir is the folder a batch renames in: dirHandle's in Twin, a fake in tests.
type renameDir interface {
	// id is the identity of the entry name, not following a link: fs.ErrNotExist if none.
	id(name string) (fileID, error)
	// rename renames from to to, never replacing anything: an error wrapping
	// errNameTaken when to exists.
	rename(from, to string) error
}

// handleDir is a renameDir of an open folder.
type handleDir struct{ d *dirHandle }

func (h handleDir) id(name string) (fileID, error) {
	st, err := statxAt(h.d.fd(), name)
	if err != nil {
		return fileID{}, err
	}
	return statxID(st), nil
}

func (h handleDir) rename(from, to string) error {
	return renameNoReplaceAs(h.d, from, to, fmt.Errorf("%s %w", safeText(to), errNameTaken))
}

// renameTemp is a new temporary name of a batch; tests replace it.
var renameTemp = func() string { return ".twin-rename-" + rand.Text()[:12] }

// renameBatch renames each op in d; see the top of this file. On success it returns the
// identity of each entry under its new name, in the order of ops. Otherwise it puts back
// what it did and returns why, with what it could not put back; changed is the text for an
// entry that is not what was any more.
func renameBatch(ctx context.Context, d renameDir, ops []renameOp, changed string) ([]fileID, error) {
	n := len(ops)
	cur := make([]string, n) // Where each entry is now
	ids := make([]fileID, n) // What it is: checked before each of its renames
	for i, op := range ops {
		cur[i] = op.from
		now, err := d.id(op.from)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return nil, fmt.Errorf("%s: it is gone; nothing was renamed", safeText(op.from))
		case err != nil:
			return nil, fmt.Errorf("%s: %w; nothing was renamed", safeText(op.from), err)
		case op.was.known() && !stillUnchanged(op.was, now):
			return nil, fmt.Errorf("%s: %s; nothing was renamed", safeText(op.from), changed)
		}
		ids[i] = now
	}
	// holder is the entry of the batch, not yet renamed to its new name, that is at name
	// (by identity: on a case-insensitive filesystem, under another spelling).
	pending := make([]bool, n)
	for i := range pending {
		pending[i] = true
	}
	parked := make([]bool, n) // Gone to a temporary name: it no longer holds its new name itself
	holds := func(at fileID, i int) bool {
		for j := range ops {
			if pending[j] && at.same(ids[j]) && (j != i || !parked[i]) {
				return true
			}
		}
		return false
	}
	// Every new name must be free, or held by an entry of the batch, before anything moves.
	for i, op := range ops {
		at, err := d.id(op.to)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, fmt.Errorf("%s: %w; nothing was renamed", safeText(op.to), err)
		case !holds(at, i):
			return nil, fmt.Errorf("%s %w; nothing was renamed", safeText(op.to), errNameTaken)
		}
	}

	type step struct {
		op       int
		from, to string
	}
	var done []step
	move := func(i int, to string) error {
		now, err := d.id(cur[i])
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return fmt.Errorf("%s: it is gone", safeText(cur[i]))
		case err != nil:
			return fmt.Errorf("%s: %w", safeText(cur[i]), err)
		case !stillUnchanged(ids[i], now):
			return fmt.Errorf("%s: %s", safeText(cur[i]), changed)
		}
		if err := d.rename(cur[i], to); err != nil {
			return fmt.Errorf("rename %s: %w", safeText(cur[i]), err)
		}
		done = append(done, step{op: i, from: cur[i], to: to})
		cur[i] = to
		after, err := d.id(to)
		if err != nil || !after.same(now) {
			return fmt.Errorf("%s changed while it was renamed", safeText(to))
		}
		ids[i] = after
		return nil
	}
	fail := func(cause error) ([]fileID, error) {
		var lost []string
		gone := make([]bool, n) // An entry that could not go back a step stays where it is
		for k := len(done) - 1; k >= 0; k-- {
			s := done[k]
			if gone[s.op] {
				continue
			}
			now, err := d.id(s.to)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				gone[s.op] = true
				lost = append(lost, fmt.Sprintf("nothing is at %s any more; %s was not seen again", safeText(s.to), safeText(ops[s.op].from)))
				continue
			case err == nil && !stillUnchanged(ids[s.op], now):
				gone[s.op] = true
				lost = append(lost, fmt.Sprintf("another file is now at %s; %s was not seen again", safeText(s.to), safeText(ops[s.op].from)))
				continue
			case err == nil:
				err = d.rename(s.to, s.from)
			}
			if err != nil {
				gone[s.op] = true
				lost = append(lost, fmt.Sprintf("%s is now called %s (%v)", safeText(ops[s.op].from), safeText(s.to), err))
				continue
			}
			cur[s.op] = s.from
			if now, err := d.id(s.from); err == nil {
				ids[s.op] = now
			}
		}
		switch {
		case len(done) == 0:
			return nil, fmt.Errorf("%w; nothing was renamed", cause)
		case len(lost) == 0:
			return nil, fmt.Errorf("%w; every entry was put back", cause)
		}
		return nil, fmt.Errorf("%w; not put back: %s", cause, strings.Join(lost, "; "))
	}

	left := n
	for left > 0 {
		if ctx.Err() != nil {
			return fail(cancelLine("rename cancelled"))
		}
		moved := false
		for i := range ops {
			if !pending[i] {
				continue
			}
			at, err := d.id(ops[i].to)
			switch {
			case errors.Is(err, fs.ErrNotExist):
			case err != nil:
				return fail(fmt.Errorf("%s: %w", safeText(ops[i].to), err))
			case holds(at, i):
				continue // Its new name is held by an entry still to go
			default:
				return fail(fmt.Errorf("%s %w", safeText(ops[i].to), errNameTaken))
			}
			if err := move(i, ops[i].to); err != nil {
				return fail(err)
			}
			pending[i], moved = false, true
			left--
		}
		if !moved { // Every one left waits for another: a cycle, or a name that finds itself
			i := -1
			for j := range ops {
				if pending[j] && !parked[j] {
					i = j
					break
				}
			}
			if i < 0 { // Cannot be: a parked entry's own name is free for the one it held
				return fail(errors.New("the new names wait for each other"))
			}
			if err := move(i, renameTemp()); err != nil {
				return fail(err)
			}
			parked[i] = true
		}
	}
	return ids, nil
}

// The job.

// multiRenamedMsg is the result of a multi-rename job.
type multiRenamedMsg struct {
	paneID int
	source Source
	dir    string
	dirID  fileID
	// placed are the entries renamed, as they are now, for undo and the panes: src the old
	// path, dst the new one.
	placed   []placedItem
	undoable bool // Every entry renamed could be told to be the one renamed
	err      error
}

// apply reports an error and reloads the panes, or pushes the undo entry and lets the
// panes follow the entries to their new names.
func (msg multiRenamedMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		cmd := m.reportError(msg.err)
		return tea.Batch(cmd, m.leftPane.refreshCmd(""), m.rightPane.refreshCmd(""))
	}
	if msg.undoable && localOnly("Rename", msg.source) == nil {
		m.undo.push(renameUndo(msg.placed...))
	}
	renames := make(map[string]string, len(msg.placed))
	for _, it := range msg.placed {
		renames[it.src] = it.dst
	}
	text := fmt.Sprintf("Renamed %s", countOf(len(msg.placed), "item"))
	if len(msg.placed) == 1 {
		text = fmt.Sprintf("Renamed %s to %s", safeText(filepath.Base(msg.placed[0].src)), safeText(filepath.Base(msg.placed[0].dst)))
	}
	cmds := append([]tea.Cmd{m.notify(text)},
		m.followRenames(msg.paneID, msg.source, msg.dir, msg.dirID, renames)...)
	return tea.Batch(cmds...)
}

// multiRenameJob is the job that renames items, entries of src listed in the pane paneID
// in the folder dir, which was dirID.
func multiRenameJob(paneID int, src Source, dir string, dirID fileID, items []renameItem) jobSpec {
	paths := make([]string, 0, 2*len(items))
	for _, it := range items {
		paths = append(paths, it.file.Path, filepath.Join(dir, it.to))
	}
	msg := multiRenamedMsg{paneID: paneID, source: src, dir: dir, dirID: dirID}
	title := "Rename " + countOf(len(items), "item")
	if len(items) == 1 {
		title = fmt.Sprintf("Rename %s to %s", items[0].file.Name, items[0].to)
	}
	return jobSpec{
		kind:     jobRename,
		title:    title,
		dest:     dir,
		paths:    paths,
		undoWait: true,
		work: func(ctx context.Context, prog progress) (result, error) {
			msg := msg
			if msg.err = prog.wait(ctx); msg.err != nil {
				msg.err = cancelLine("rename cancelled: nothing was renamed")
				return msg, msg.err
			}
			if msg.err = localOnly("Rename", src); msg.err != nil {
				return msg, msg.err
			}
			if msg.err = checkRenameItems(items); msg.err != nil {
				return msg, msg.err
			}
			ops := make([]renameOp, len(items))
			for i, it := range items {
				if filepath.Dir(it.file.Path) != dir {
					msg.err = fmt.Errorf("rename %s: it is not in %s", safeText(it.file.Name), dir)
					return msg, msg.err
				}
				ops[i] = renameOp{from: it.file.Name, to: it.to, was: it.file.ID}
			}
			prog.start(0, int64(len(items)))
			prog.current(countOf(len(items), "item"))
			d, err := listedDir(dir, dirID)
			if err != nil {
				msg.err = fmt.Errorf("rename: %w", err)
				return msg, msg.err
			}
			defer d.close()
			ids, err := renameBatch(ctx, handleDir{d}, ops, "it changed since it was listed; reload and try again")
			if err != nil {
				msg.err = fmt.Errorf("rename: %w", err)
				return msg, msg.err
			}
			prog.addFiles(int64(len(items)))
			info, err := os.Lstat(dir)
			msg.undoable = err == nil // Else undo could not tell whether to follow a link there
			for i, it := range items {
				p := placedItem{src: it.file.Path, dst: filepath.Join(dir, it.to), id: ids[i], srcDir: dirID, pending: -1}
				p.srcDirLink = err == nil && info.Mode()&fs.ModeSymlink != 0
				msg.undoable = msg.undoable && ids[i].known()
				msg.placed = append(msg.placed, p)
			}
			return msg, nil
		},
		skipped: func(err error) result { msg := msg; msg.err = err; return msg },
	}
}

// multiRenameBackJob is the job that undoes a multi-rename (an undoRename entry of more
// than one item): every entry goes back to its old name, only while it is what the batch
// left (it.id), in the folder it was renamed in (openOrigin), or none does.
func multiRenameBackJob(items []placedItem, what string) jobSpec {
	paths := make([]string, 0, 2*len(items))
	for _, it := range items {
		paths = append(paths, it.src, it.dst)
	}
	dir := filepath.Dir(items[0].src)
	total := len(items)
	return jobSpec{
		kind:     jobRename,
		title:    "Undo: " + what,
		dest:     dir,
		paths:    paths,
		undoWait: true,
		work: func(ctx context.Context, prog progress) (result, error) {
			msg := undoDoneMsg{total: total, verb: "renamed back"}
			if err := prog.wait(ctx); err != nil {
				msg.err = cancelLine("undo cancelled: %s not renamed back", countOf(total, "item"))
				return msg, msg.err
			}
			msg.err = renameBatchBack(ctx, items)
			if msg.err == nil {
				msg.done, msg.renamed = total, make(map[string]string, total)
				msg.renamedDir, msg.renamedDirID = dir, items[0].srcDir
				for _, it := range items {
					msg.renamed[it.dst] = it.src
				}
			}
			return msg, msg.err
		},
		skipped: func(err error) result { return undoDoneMsg{total: total, verb: "renamed back", err: err} },
	}
}

// renameBatchBack renames the entries of a batch back to their old names, all or none.
func renameBatchBack(ctx context.Context, items []placedItem) error {
	dir := filepath.Dir(items[0].src)
	ops := make([]renameOp, len(items))
	for i, it := range items {
		if filepath.Dir(it.dst) != dir || filepath.Dir(it.src) != dir || it.srcDir != items[0].srcDir {
			return fmt.Errorf("not renamed back: %s is not in %s", safeText(filepath.Base(it.dst)), dir)
		}
		ops[i] = renameOp{from: filepath.Base(it.dst), to: filepath.Base(it.src), was: it.id}
	}
	d, err := openOrigin(dir, items[0].srcDir, items[0].srcDirLink) // Held open for the renames
	if err != nil {
		return fmt.Errorf("not renamed back: %w", err)
	}
	defer d.close()
	if _, err := renameBatch(ctx, handleDir{d}, ops, "it changed since it was renamed; it is kept as it is"); err != nil {
		return fmt.Errorf("not renamed back: %w", err)
	}
	return nil
}
