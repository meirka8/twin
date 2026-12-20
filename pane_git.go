package main

import (
	"context"
	"errors"
	"maps"
	"strings"
	"syscall"

	tea "charm.land/bubbletea/v2"
)

// The git status of the panes: after each listing of a local directory, gitCmd reads the
// status of its repository through the model's gitCache (git.go) and returns a
// gitLoadedMsg with the marks of the entries listed and the status for the header.

// gitOn reports whether the config lets Twin run git: [view] git, true when unset.
func (v viewConfig) gitOn() bool { return v.Git == nil || *v.Git }

// gitCmd reads the git status for the listing pane p shows now, or clears it when there is
// none to read: git is off, or the pane is not on the local filesystem. With refresh (a
// reload of the pane's own directory), the repository's cached status is dropped first;
// so it is when the pane comes into a repository it did not show, so that a status read
// long ago is not shown as today's. Moving around inside a repository uses the cache.
func (m *model) gitCmd(p *pane, refresh bool) tea.Cmd {
	if _, local := p.source.(localFS); !local || !m.cfg.View.gitOn() || m.gitCache == nil {
		p.git, p.gitMarks, p.gitRoot = nil, nil, ""
		return nil
	}
	names := make([]string, 0, len(p.all))
	for i := range p.all { // Hidden ones too, for when they are shown
		if !p.all[i].IsParent {
			names = append(names, p.all[i].Name)
		}
	}
	known := p.gitRoot
	first := !p.gitAsked
	p.gitAsked = true
	cache, id, seq, src, dir := m.gitCache, p.id, p.shownSeq, p.source, p.path
	return func() tea.Msg {
		msg := gitLoadedMsg{paneID: id, seq: seq, source: src, dir: dir}
		root, ok := findRepoRoot(dir)
		if !ok {
			return msg
		}
		msg.root = root
		if refresh && root == known || !first && root != known {
			cache.invalidate(root)
		}
		msg.status, msg.err = cache.get(context.Background(), src, dir)
		if msg.status != nil {
			msg.marks = map[string]gitMark{}
			for i, mark := range msg.status.marks(dir, names) {
				if mark != gitClean {
					msg.marks[names[i]] = mark
				}
			}
		}
		return msg
	}
}

// gitLoadedMsg is the git status for the listing number seq of the pane paneID, of dir.
type gitLoadedMsg struct {
	paneID, seq int
	source      Source
	dir         string
	root        string // The repository's root; "" outside one
	status      *gitStatus
	marks       map[string]gitMark // By entry name; clean entries are left out
	err         error
}

// apply shows the status in its pane, if the pane still shows that directory and has no
// status of a later listing. A failure is reported once per repository: the cache keeps
// it, and every reload would bring it back. Once git reads the repository again, a new
// failure is reported again.
func (msg gitLoadedMsg) apply(m *model) tea.Cmd {
	for _, p := range m.panes() {
		if p.id == msg.paneID && p.source == msg.source && p.path == msg.dir && msg.seq >= p.gitSeq && m.cfg.View.gitOn() {
			p.git, p.gitMarks, p.gitSeq, p.gitRoot = msg.status, msg.marks, msg.seq, msg.root
		}
	}
	if msg.root == "" {
		return nil
	}
	if msg.err == nil {
		if m.gitErrs[msg.root] {
			m.gitErrs = maps.Clone(m.gitErrs) // An older model may share the map
			delete(m.gitErrs, msg.root)
		}
		return nil
	}
	if m.gitErrs[msg.root] {
		return nil
	}
	errs := maps.Clone(m.gitErrs)
	if errs == nil {
		errs = map[string]bool{}
	}
	errs[msg.root] = true
	m.gitErrs = errs
	return m.reportError(msg.err)
}

// setGit switches git on or off for the panes after the config changed from was: off,
// it forgets their status; on again, it returns the commands that read it.
func (m *model) setGit(was bool) tea.Cmd {
	now := m.cfg.View.gitOn()
	if now == was {
		return nil
	}
	var cmds []tea.Cmd
	for _, p := range m.panes() {
		cmds = append(cmds, m.gitCmd(p, true))
	}
	if !now {
		for _, p := range m.hiddenTabs() { // Read again when shown, if git is on by then
			p.git, p.gitMarks, p.gitRoot = nil, nil, ""
		}
	}
	return tea.Batch(cmds...)
}

// insideDir reports whether path is dir or below it; both are clean absolute paths.
func insideDir(path, dir string) bool {
	return path == dir || strings.HasPrefix(path, strings.TrimSuffix(dir, "/")+"/")
}

// quietSpaceError reports whether err from FreeSpace only means the filesystem cannot tell,
// which is no news for the user: the header then shows no free space.
func quietSpaceError(err error) bool {
	return errors.Is(err, syscall.ENOSYS) || errors.Is(err, syscall.EOPNOTSUPP)
}
