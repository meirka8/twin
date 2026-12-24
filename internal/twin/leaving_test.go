package twin

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// sendWatchingMoves is send, and fails if a listing takes a pane to another folder that the
// pane did not say it was on its way to (pane.leaving). It returns how many did.
func sendWatchingMoves(t *testing.T, m model, msg tea.Msg) (model, int) {
	t.Helper()
	moves := 0
	queue := []tea.Msg{msg}
	for len(queue) > 0 {
		msg, queue = queue[0], queue[1:]
		if batch, ok := msg.(tea.BatchMsg); ok {
			for _, c := range batch {
				if c != nil {
					queue = append(queue, c())
				}
			}
			continue
		}
		before := m
		next, cmd := m.Update(msg)
		m = next.(model)
		if l, ok := msg.(directoryLoadedMsg); ok {
			was, is := before.shownPane(l.paneID), m.shownPane(l.paneID)
			if was != nil && is != nil && (was.source != is.source || was.path != is.path) {
				moves++
				if !was.leaving() || was.pendingDir != is.path || was.pendingSrc != is.source {
					t.Errorf("from %s to %s: leaving %v, to %s", was.path, is.path, was.leaving(), was.pendingDir)
				}
			}
			if was != nil && is != nil && l.err == nil && l.seq == was.loadSeq && was.source == is.source && was.path == is.path && was.leaving() {
				t.Errorf("%s read again, and it was leaving for %s", is.path, was.pendingDir)
			}
		}
		if cmd != nil {
			queue = append(queue, cmd())
		}
	}
	return m, moves
}

// Every way of taking a pane elsewhere says so while the listing is on its way; reading the
// same folder again does not.
func TestLeaving(t *testing.T) {
	homeTrash(t)
	dir := realDir(t, t.TempDir())
	mkdirs(t, dir, "sub/deep")
	if err := os.WriteFile(filepath.Join(dir, "z.zip"), makeZip(t, zipSpec{name: "in/f", body: "x"}), 0o600); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, dir, dir)
	m.favorites = []string{filepath.Join(dir, "sub")}
	step := func(name string, want int, msgs ...tea.Msg) {
		t.Helper()
		got := 0
		for _, msg := range msgs {
			var n int
			m, n = sendWatchingMoves(t, m, msg)
			got += n
		}
		if got != want {
			t.Errorf("%s: %d moves, want %d; on %s, log %q", name, got, want, m.leftPane.path, logText(m))
		}
	}
	run := func(f func(m *model) tea.Cmd) tea.Msg { return probeMsg{f: f, done: make(chan struct{})} }
	enter := press(tea.KeyEnter)
	m = cursorTo(t, m, "sub")
	step("Enter", 1, enter)
	step("reload", 0, ctrl('r'))
	step("..", 1, press(tea.KeyHome), enter)
	step("back", 1, alt('y'))
	step("forward", 1, alt('u'))
	step("favorites", 1, alt('f'), enter)
	step("up again", 1, press(tea.KeyHome), enter)
	step("open in the other", 1, press(tea.KeyHome), press(tea.KeyDown), alt('o'))
	step("sync panes", 1, alt('i'))
	step("cd", 1, run(func(m *model) tea.Cmd {
		cmd, _, err := m.runCmdline("cd sub/deep", m.cmdTargetOf())
		if err != nil {
			t.Error(err)
		}
		return cmd
	}))
	step("parent", 1, run((*model).goParent))
	step("parent", 1, run((*model).goParent))
	step("a tab, and back", 0, ctrl('t'), ctrl('w'))
	step("the history list", 1, alt('h'), press(tea.KeyDown), enter)
	step("cd back", 1, run(func(m *model) tea.Cmd {
		cmd, _, err := m.runCmdline("cd "+dir, m.cmdTargetOf())
		if err != nil {
			t.Error(err)
		}
		return cmd
	}))
	m = cursorTo(t, m, "z.zip")
	step("into an archive", 1, enter)
	if err := os.WriteFile(filepath.Join(dir, "z.zip"), makeZip(t, zipSpec{name: "in/f", body: "more"}), 0o600); err != nil {
		t.Fatal(err)
	}
	step("the archive changed", 1, ctrl('r'))
	step("in an archive", 1, press(tea.KeyHome), press(tea.KeyDown), enter)
	step("out of an archive", 2, press(tea.KeyHome), enter, press(tea.KeyBackspace))
	step("a plugin's goto", 1, replyFor(t, m, `{"version":1,"goto":{"path":"/"}}`, false))
	step("into the trash", 1, run((*model).openTrash))
	step("out of the trash", 1, press(tea.KeyBackspace))
	if m.leftPane.path != "/" {
		t.Errorf("ended on %s", m.leftPane.path)
	}
}

// Only pane.ask asks for a listing: another place would leave pendingDir as it was. A tab
// that follows a rename numbers one it does not ask for, to drop the listing on its way.
func TestOnlyAskSetsPending(t *testing.T) {
	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") {
			continue
		}
		fset := token.NewFileSet()
		parsed, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, d := range parsed.Decls {
			if fn, ok := d.(*ast.FuncDecl); ok && (fn.Name.Name == "ask" && path == "pane.go" || fn.Name.Name == "followRenames" && path == "tabs.go") {
				continue
			}
			ast.Inspect(d, func(n ast.Node) bool {
				var set []ast.Expr
				switch n := n.(type) {
				case *ast.AssignStmt:
					set = n.Lhs
				case *ast.IncDecStmt:
					set = []ast.Expr{n.X}
				}
				for _, to := range set {
					if sel, ok := to.(*ast.SelectorExpr); ok && slices.Contains([]string{"pendingSrc", "pendingDir", "loadSeq"}, sel.Sel.Name) {
						t.Errorf("%s sets %s: use pane.ask", fset.Position(to.Pos()), sel.Sel.Name)
					}
				}
				return true
			})
		}
	}
}
