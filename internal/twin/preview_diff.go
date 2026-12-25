package twin

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"

	tea "charm.land/bubbletea/v2"
	"charm.land/lipgloss/v2"
)

// The git diff of a file, in the viewer (F3) and quick view: `d` shows it in place of the
// content of a file git reports changed (modified, staged, both, conflicted), and `d` again
// shows the content. The content stays the default.
//
// Rules:
//
//   - Only on the local filesystem (localFS itself: a localBacked source such as search
//     results has no git status), only for a file, and only with the pane's git status:
//     diffSpecFor takes the paths and the mode from it, so a path git did not report never
//     reaches git. An untracked file, a clean one or one outside a repository gets a note,
//     no diff.
//   - git runs through gitDiff (git.go), under the Trust rules there: the repository's
//     filters pinned, no external diff, no textconv, no colour, no pager, the output cut at
//     gitDiffLimit and gitTimeout; a blob or a file over gitDiffMaxFile is not diffed, and
//     the document says so.
//   - git's output is the file's text: every line goes through safePreview before it is
//     coloured, and the coloured line through sgrOnly, so nothing in the file draws more
//     than text. The colours are the theme's git tokens (see diffStyles).
//   - A diff depends on the index as well as on the file, which the listing does not
//     describe: it is never cached (noCache), and it is read afresh each time it is shown.

// diffKind is the kind of a git diff; it is never detected, only asked for with
// previewOptions.diff (see previewRunner.produce).
const diffKind previewKind = "git diff"

func init() {
	registerPreviewer(diffKind, diffPreviewer{})
}

// diffPreviewer shows the git diff req.opts.diff names.
type diffPreviewer struct{}

func (diffPreviewer) traits() previewTraits { return previewTraits{noCache: true, localOnly: true} }

func (diffPreviewer) preview(req previewRequest) (previewStage, error) {
	if req.source != (localFS{}) {
		return previewStage{}, errors.New("a git diff is only for files on the local filesystem")
	}
	out, cut, err := gitDiff(req.ctx, req.opts.diff)
	if errors.Is(err, errTooBigToDiff) { // Not a failure: what the user is to know
		return previewStage{doc: previewDoc{kind: diffKind, lines: docLines(safePreview(capitalize(err.Error())))}}, nil
	}
	if err != nil {
		return previewStage{}, err
	}
	doc := previewDoc{kind: diffKind, partial: cut}
	if kindsByExt[strings.ToLower(filepath.Ext(req.file.Name))] != syntaxKind {
		doc.reads = readDiffText // Of a text: its lines are paragraphs, as the file's are
	}
	if len(out) == 0 {
		doc.lines = []string{"(no differences: git sees none now)"}
	} else {
		doc.lines = diffLines(string(out), req.styles)
	}
	if cut {
		doc.lines = append(doc.lines, fmt.Sprintf("--- The diff goes on past %s ---", formatBytes(gitDiffLimit)))
	}
	return previewStage{doc: doc}, nil
}

// produceDiff is produce for a request with a diff: the diff previewer, whatever the file
// holds. A failure shows a line saying so and is told (kept), so the viewer stays open.
func (r *previewRunner) produceDiff(req previewRequest) produced {
	req.kind = diffKind
	p := previewers[diffKind]
	stage, err := p.preview(req)
	if err != nil && !errors.Is(err, context.Canceled) {
		doc := previewDoc{kind: diffKind, lines: []string{safeText("No diff: " + strings.ReplaceAll(err.Error(), "\n", "; "))}}
		return produced{req: req, p: p, stage: previewStage{doc: doc}, err: err, kept: true}
	}
	return produced{req: req, p: p, stage: stage, err: err}
}

// diffStyle is what a line of a diff is drawn as.
type diffStyle int8

const (
	diffPlain   diffStyle = iota // Context, and what git says in a hunk ("\ No newline")
	diffMeta                     // The headers of a file: diff --git, index, ---, +++
	diffHunk                     // @@ -1,2 +1,3 @@
	diffAdded                    // +
	diffRemoved                  // -
	diffStyleCount
)

// diffStyles are the styles of a diff's lines, from the theme's git tokens: added lines
// take git.staged (green in the built-in themes), removed ones git.conflicted (red), the
// hunk headers git.untracked; the file headers are bold. With no styles (or no colour), the
// lines are plain but for the bold.
func diffStyles(st *styles) [diffStyleCount]lipgloss.Style {
	var out [diffStyleCount]lipgloss.Style
	out[diffMeta] = lipgloss.NewStyle().Bold(true)
	if st == nil {
		return out
	}
	fg := func(m gitMark) lipgloss.Style { return lipgloss.NewStyle().Foreground(st.gitMarks[m].GetForeground()) }
	out[diffAdded], out[diffRemoved], out[diffHunk] = fg(gitStaged), fg(gitConflicted), fg(gitUntracked)
	return out
}

// diffLines are the lines of git's diff out, safe to draw and coloured with st (nil for
// none). A line's kind comes from git's own framing: the file headers up to the first hunk,
// then in a hunk the first column (the first n-1 of a combined diff's n '@'), '+' or '-'.
func diffLines(out string, st *styles) []string {
	styles := diffStyles(st)
	raw := strings.Split(strings.TrimSuffix(out, "\n"), "\n")
	lines := make([]string, len(raw))
	cols := 0 // In a hunk: how many columns of '+' and '-' start a line; 0 in the headers
	for i, l := range raw {
		kind := diffPlain
		switch {
		case strings.HasPrefix(l, "diff "):
			cols, kind = 0, diffMeta
		case strings.HasPrefix(l, "@@"):
			cols, kind = max(len(l)-len(strings.TrimLeft(l, "@"))-1, 1), diffHunk
		case cols == 0:
			kind = diffMeta
		default:
			prefix := l[:min(cols, len(l))]
			switch {
			case strings.Contains(prefix, "+"):
				kind = diffAdded
			case strings.Contains(prefix, "-"):
				kind = diffRemoved
			}
		}
		text := safePreview(l)
		if kind != diffPlain && text != "" {
			text = styles[kind].Render(text)
		}
		lines[i] = sgrOnly(text)
	}
	return lines
}

// diffSpecFor is the diff `d` shows of f, listed in p, or why there is none: a note for the
// user. It takes everything from p's git status, so it does no I/O.
func diffSpecFor(p *pane, f file) (gitDiffSpec, string) {
	switch {
	case p.source != (localFS{}):
		return gitDiffSpec{}, "A git diff is only for files on the local filesystem"
	case f.IsParent || f.IsDir:
		return gitDiffSpec{}, "A git diff is only for files"
	case p.git == nil || filepath.Join(p.path, f.Name) != f.Path:
		return gitDiffSpec{}, "Not in a git repository"
	}
	st, ok := p.git.file(p.path, f.Name)
	if !ok {
		return gitDiffSpec{}, "No changes to show: git has the file as it is"
	}
	mode, ok := diffModeOf(st, p.git.OID != "")
	switch {
	case !ok && st.index == '?':
		return gitDiffSpec{}, "Not tracked by git: no diff to show"
	case !ok:
		return gitDiffSpec{}, "No diff to show"
	}
	rel, ok := p.git.rel(p.path, f.Name)
	if !ok {
		return gitDiffSpec{}, "Not in a git repository"
	}
	return gitDiffSpec{root: p.git.Root, rel: rel, orig: st.orig, mode: mode, noHead: p.git.OID == ""}, ""
}

// canDiff reports whether d has a diff to show of the viewer's file, by the active pane's
// git status as it is now.
func (p previewModal) canDiff(m *model) bool {
	pane := m.activePane()
	_, why := diffSpecFor(pane, p.file)
	return pane.source == p.source && why == ""
}

// toggleDiff shows the diff of the file in the viewer in place of its content, or the
// content again, read afresh; with no diff to show, it says why.
func (p previewModal) toggleDiff(m *model) (modal, tea.Cmd) {
	if p.diff.mode != diffNone {
		p.diff = gitDiffSpec{}
	} else {
		pn := m.activePane()
		if pn.source != p.source {
			return p, m.notify("A git diff is only for files on the local filesystem")
		}
		spec, why := diffSpecFor(pn, p.file)
		if why != "" {
			return p, m.notify(why)
		}
		p.diff = spec
	}
	p.scrollY = 0
	return p.reread(m) // Cancels the request before
}

// togglePanelDiff is `d` while quick view has the keyboard: the diff of each file git
// reports changed in place of its content, as the cursor moves, or the content again. Other
// files show their content meanwhile. With no diff to show of the file under the cursor,
// it says why and stays on the content. In info, d does nothing, as no pane action may run
// from a panel key (a preset can give d to trash_ask). The diff
// is part of what the panel wants (panelKey.diff, with the status it came from), so a new
// git status, after git add or a commit, reads it again.
func (m *model) togglePanelDiff() tea.Cmd {
	pn := &m.panel
	if pn.mode != panelQuick {
		return nil // The panel's key, whatever a preset gives it (vim's d): never a trash
	}
	p := m.activePane()
	f, ok := p.cursorFile()
	if !pn.diff {
		if !ok {
			return nil
		}
		if _, why := diffSpecFor(p, f); why != "" {
			return m.notify(why)
		}
	}
	pn.diff, pn.scrollY = !pn.diff, 0
	return nil // What the panel wants changed (panelWant): syncPanel, after this message, reads it
}

// capitalize is s with its first letter in upper case.
func capitalize(s string) string {
	r := []rune(s)
	if len(r) == 0 {
		return s
	}
	return strings.ToUpper(string(r[0])) + string(r[1:])
}
