package main

import (
	"context"
	"maps"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// countingHeadsFS is branchesFS that counts the FolderHeads calls (commands run in the
// test's goroutine, see send).
type countingHeadsFS struct {
	*fixtureFS
	calls int
}

func (s *countingHeadsFS) FolderHeads(ctx context.Context, dir string, id fileID, folders []file) map[string]folderHead {
	s.calls++
	return s.fixtureFS.FolderHeads(ctx, dir, id, folders)
}

// holdHeads is send that keeps back the folderHeadsMsgs instead of applying them: the reads
// still on their way.
func holdHeads(t *testing.T, m model, msg tea.Msg, held *[]folderHeadsMsg) model {
	t.Helper()
	return sendDropping(t, m, msg, func(msg tea.Msg) bool {
		h, ok := msg.(folderHeadsMsg)
		if ok {
			*held = append(*held, h)
		}
		return ok
	})
}

// Found by the safety audit: a read that hangs must not have reloads pile more up behind
// it. A pane has one read on its way; the listings that come meanwhile get theirs read
// once it returns, for the last of them.
func TestFolderHeadsOneReadAtATime(t *testing.T) {
	src := &countingHeadsFS{fixtureFS: branchesFS()}
	m := branchesModel(t, src, "/code", true)
	start := src.calls
	var held []folderHeadsMsg
	m = holdHeads(t, m, m.leftPane.reloadCmd("")(), &held)
	if src.calls != start+1 || len(held) != 1 || !m.leftPane.headsBusy {
		t.Fatalf("first reload: %d reads, %d held, busy %v", src.calls-start, len(held), m.leftPane.headsBusy)
	}
	m = holdHeads(t, m, m.leftPane.reloadCmd("")(), &held)
	m = holdHeads(t, m, m.leftPane.reloadCmd("")(), &held)
	if src.calls != start+1 || len(held) != 1 || !m.leftPane.headsAgain {
		t.Fatalf("reloads while one is on its way: %d reads, %d held, again %v", src.calls-start, len(held), m.leftPane.headsAgain)
	}
	// The listings are installed all the same.
	if m.leftPane.shownSeq <= held[0].seq {
		t.Fatalf("listing %d not installed past the read's %d", m.leftPane.shownSeq, held[0].seq)
	}
	// It returns: the one asked for meanwhile runs, for the listing shown now.
	m = send(t, m, held[0])
	if src.calls != start+2 || m.leftPane.headsBusy || m.leftPane.headsAgain {
		t.Fatalf("after the first returned: %d reads, busy %v, again %v", src.calls-start, m.leftPane.headsBusy, m.leftPane.headsAgain)
	}
	if m.leftPane.headsSeq != m.leftPane.shownSeq || m.leftPane.heads["/code/twin"].ref != "main" {
		t.Errorf("heads of listing %d installed, shown %d: %v", m.leftPane.headsSeq, m.leftPane.shownSeq, m.leftPane.heads)
	}
}

// A stale result (another folder, an older listing) still ends the read, and the one asked
// for meanwhile runs for the folder shown.
func TestFolderHeadsStaleResultEndsTheRead(t *testing.T) {
	src := &countingHeadsFS{fixtureFS: branchesFS()}
	m := branchesModel(t, src, "/code", true)
	var held []folderHeadsMsg
	m = holdHeads(t, m, m.leftPane.reloadCmd("")(), &held)
	m = holdHeads(t, m, m.leftPane.loadDirectoryCmd(src, "/elsewhere", "")(), &held)
	if len(held) != 1 || held[0].dir != "/code" || !m.leftPane.headsAgain {
		t.Fatalf("held %+v, again %v", held, m.leftPane.headsAgain)
	}
	m = send(t, m, held[0])
	want := map[string]folderHead{"/elsewhere/inner": {ref: "dev"}}
	if m.leftPane.headsBusy || !maps.Equal(m.leftPane.heads, want) {
		t.Errorf("busy %v, heads %v, want %v", m.leftPane.headsBusy, m.leftPane.heads, want)
	}
	// One that matches nothing at all ends the read too.
	m.leftPane.headsBusy = true
	m = send(t, m, folderHeadsMsg{paneID: m.leftPane.id, seq: -1, source: src, dir: "/gone"})
	if m.leftPane.headsBusy {
		t.Error("a stale result left the pane busy")
	}
	// With the setting off by then, too.
	m.leftPane.headsBusy = true
	off := false
	m.cfg.View.FolderBranches = &off
	if m = send(t, m, folderHeadsMsg{paneID: m.leftPane.id, seq: m.leftPane.shownSeq, source: src, dir: "/elsewhere"}); m.leftPane.headsBusy {
		t.Error("a result with the setting off left the pane busy")
	}
}

// A read whose tab is hidden when it returns ends there, and the tab reads its heads
// again when shown. A new tab made meanwhile reads its own (found by the review: it would
// have kept the original's, or none, until a reload).
func TestFolderHeadsReadOfAHiddenTab(t *testing.T) {
	src := &countingHeadsFS{fixtureFS: branchesFS()}
	m := branchesModel(t, src, "/code", true)
	m.leftPane.heads, m.leftPane.headsFor = nil, "" // As before a first read returned
	var held []folderHeadsMsg
	m = holdHeads(t, m, m.leftPane.reloadCmd("")(), &held)
	first := m.leftPane.id
	m = holdHeads(t, m, ctrl('t'), &held) // A new tab, shown; the first is hidden
	if m.leftPane.id == first || len(held) != 2 || held[1].paneID != m.leftPane.id {
		t.Fatalf("new tab %d: held %+v", m.leftPane.id, held)
	}
	m = send(t, m, held[1])
	if m.leftPane.headsBusy || m.leftPane.heads["/code/twin"].ref != "main" {
		t.Fatalf("new tab: busy %v, heads %v", m.leftPane.headsBusy, m.leftPane.heads)
	}
	m = send(t, m, held[0])
	hidden := m.hiddenTab(first)
	if hidden == nil || hidden.headsBusy || hidden.headsAgain {
		t.Fatalf("hidden tab after its read returned: %+v", hidden)
	}
	calls := src.calls
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyPgDown, Mod: tea.ModAlt}) // Back to the first
	if m.leftPane.id != first || src.calls != calls+1 || m.leftPane.headsBusy {
		t.Errorf("shown again: pane %d, %d reads, busy %v", m.leftPane.id, src.calls-calls, m.leftPane.headsBusy)
	}
}

// A reload of a watcher's burst (keepGit) reads the heads again only when the folders
// changed (found by the review: up to folderHeadLimit folders every second).
func TestFolderHeadsWatchBurstKeepsThem(t *testing.T) {
	src := &countingHeadsFS{fixtureFS: branchesFS()}
	m := branchesModel(t, src, "/code", true)
	burst := func() {
		t.Helper()
		msg, ok := m.leftPane.reloadCmd("")().(directoryLoadedMsg)
		if !ok {
			t.Fatal("no listing")
		}
		msg.keepGit = true
		m = send(t, m, msg)
	}
	calls := src.calls
	burst()
	burst()
	if src.calls != calls {
		t.Fatalf("%d reads in a burst with the same folders", src.calls-calls)
	}
	src.files["/code/fresh/x"] = "" // A new folder
	burst()
	if src.calls != calls+1 {
		t.Fatalf("%d reads after a folder came", src.calls-calls)
	}
	delete(src.files, "/code/fresh/x")
	burst()
	if src.calls != calls+2 {
		t.Fatalf("%d reads after a folder went", src.calls-calls)
	}
	m = send(t, m, m.leftPane.reloadCmd("")()) // An ordinary reload reads them
	if src.calls != calls+3 {
		t.Fatalf("%d reads after a reload", src.calls-calls)
	}
}

// The heads read of a directory that has since been replaced by another under the same
// path are dropped (found by the review).
func TestFolderHeadsOfAReplacedDirectory(t *testing.T) {
	src := branchesFS()
	m := branchesModel(t, src, "/code", true)
	m.leftPane.dirID = fileID{dev: 1, ino: 2, ctime: 10}
	stale := map[string]folderHead{"/code/twin": {ref: "old"}}
	msg := folderHeadsMsg{paneID: m.leftPane.id, seq: m.leftPane.shownSeq, source: src, dir: "/code", heads: stale}
	for _, id := range []fileID{{}, {dev: 1, ino: 3, ctime: 10}} {
		msg.dirID = id
		if m = send(t, m, msg); m.leftPane.heads["/code/twin"].ref != "main" {
			t.Fatalf("heads of directory %+v installed: %v", id, m.leftPane.heads)
		}
	}
	msg.dirID = fileID{dev: 1, ino: 2, ctime: 11} // The same one, changed since
	if m = send(t, m, msg); m.leftPane.heads["/code/twin"].ref != "old" {
		t.Errorf("heads of the same directory dropped: %v", m.leftPane.heads)
	}
}
