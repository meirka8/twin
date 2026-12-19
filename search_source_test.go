package main

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
)

// findKey opens the find dialog.
var findKey = tea.KeyPressMsg{Code: tea.KeyF7, Mod: tea.ModAlt}

// findFor opens the find dialog in m's active pane, types name and starts the search, which
// send runs to the end.
func findFor(t *testing.T, m model, name string) model {
	t.Helper()
	m = send(t, m, findKey)
	if _, ok := top(m).(findModal); !ok {
		t.Fatalf("no find dialog, got %T", top(m))
	}
	m = send(t, m, tea.PasteMsg{Content: name})
	m = send(t, m, press(tea.KeyEnter))
	if top(m) != nil {
		t.Fatalf("%T still open", top(m))
	}
	if !isSearch(m.activePane().source) {
		t.Fatalf("pane on %T %s; log %+v", m.activePane().source, m.activePane().path, m.errLog)
	}
	return m
}

// shownNames are the names the left pane shows, ".." left out.
func shownNames(m model) []string {
	var names []string
	for _, f := range m.leftPane.files {
		if !f.IsParent {
			names = append(names, f.shownName())
		}
	}
	return names
}

// resultTo puts the left pane's cursor on the result shown as rel.
func resultTo(t *testing.T, m model, rel string) model {
	t.Helper()
	for i, f := range m.leftPane.files {
		if f.Shown == rel {
			m.leftPane.cursor = i
			return m
		}
	}
	t.Fatalf("%s not in the results %q", rel, shownNames(m))
	return m
}

func TestFindPanel(t *testing.T) {
	root, other := findTree(t), realDir(t, t.TempDir())
	fakeMountPoints(t, filepath.Join(root, "mnt"))
	m := newTestModel(t, root, other)
	m = findFor(t, m, "*.go")
	p := m.leftPane
	s := p.source.(*searchSource)
	if got := shownNames(m); !slices.Equal(got, []string{"a.go", "link.go", "sub/c.go", "sub/deep/d.go"}) {
		t.Fatalf("results %q", got)
	}
	m = resultTo(t, m, "sub/c.go")
	f, _ := m.leftPane.cursorFile()
	if f.Name != "c.go" || f.Path != filepath.Join(root, "sub", "c.go") || !f.ID.known() {
		t.Fatalf("result %+v", f)
	}
	if p.path != s.top || p.back != root || s.running() || len(m.searches) != 0 {
		t.Fatalf("path %q back %q running %v searches %d", p.path, p.back, s.running(), len(m.searches))
	}
	if foot := ansi.Strip(renderSpans(p.footer(&m.styles, 80).note, " ")); foot != "4 results" {
		t.Errorf("footer %q", foot)
	}
	if m.findSpec.name != "*.go" || m.findSpec.root != root {
		t.Errorf("spec kept %+v", m.findSpec)
	}

	// Enter goes to the result, in a local pane, with the cursor on it.
	jumped := send(t, m, press(tea.KeyEnter))
	if f, _ := jumped.leftPane.cursorFile(); !isLocal(jumped.leftPane.source) || jumped.leftPane.path != filepath.Join(root, "sub") || f.Name != "c.go" {
		t.Fatalf("went to %T %s, on %q", jumped.leftPane.source, jumped.leftPane.path, f.Name)
	}

	// Esc, Backspace and ".." leave the results, back to the folder searched.
	for _, k := range []tea.KeyPressMsg{press(tea.KeyEscape), press(tea.KeyBackspace), press(tea.KeyEnter)} {
		in := m
		if k.Code == tea.KeyEnter {
			in.leftPane.cursor = 0 // ".."
		}
		out := send(t, in, k)
		if !isLocal(out.leftPane.source) || out.leftPane.path != root {
			t.Errorf("%s: on %T %s", k, out.leftPane.source, out.leftPane.path)
		}
	}

	// The dialog offers the last search again.
	again := send(t, send(t, m, press(tea.KeyEscape)), findKey)
	if fm, ok := top(again).(findModal); !ok || fm.inputs[findRowName].Value() != "*.go" || fm.root != root {
		t.Fatalf("dialog %+v", top(again))
	}
}

// Copy, view and edit take results; move, rename, delete and anything that writes into the
// panel refuse; a batch of two results of the same name is refused whole.
func TestFindPanelOperations(t *testing.T) {
	root, other := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	mkdirs(t, root, "a", "b")
	writeFiles(t, filepath.Join(root, "a"), "from a", "x.txt", "y.txt")
	writeFiles(t, filepath.Join(root, "b"), "from b", "x.txt")
	m := findFor(t, newTestModel(t, root, other), ".txt")
	if got := shownNames(m); !slices.Equal(got, []string{"a/x.txt", "a/y.txt", "b/x.txt"}) {
		t.Fatalf("results %q", got)
	}

	m = send(t, resultTo(t, m, "a/y.txt"), press(tea.KeyF5))
	if readFile(t, filepath.Join(other, "y.txt")) != "from a" || len(m.errLog) != 0 {
		t.Fatalf("not copied out: %+v", m.errLog)
	}
	if !isSearch(m.leftPane.source) || len(m.leftPane.files) != 4 {
		t.Fatalf("the panel is %T with %d entries", m.leftPane.source, len(m.leftPane.files))
	}

	m = send(t, resultTo(t, m, "a/x.txt"), press(tea.KeyInsert))
	m = send(t, resultTo(t, m, "b/x.txt"), press(tea.KeyInsert))
	m = send(t, m, press(tea.KeyF5))
	assertLog(t, m, "Copy: more than one of the items is called x.txt")
	assertGone(t, filepath.Join(other, "x.txt"))

	m.leftPane.selected, m.leftPane.selectionLost = map[string]fileID{}, false
	m = resultTo(t, m, "b/x.txt")
	for _, c := range []struct {
		key  tea.KeyPressMsg
		want string
	}{
		{press(tea.KeyF6), "Move: search results can only be"},
		{delKey, "Delete: search results can only be"},
		{tea.KeyPressMsg{Code: tea.KeyF6, Mod: tea.ModShift}, "Rename: search results can only be"},
		{alt('n'), "MkDir: search results can only be"},
		{tea.KeyPressMsg{Code: tea.KeyF4, Mod: tea.ModShift}, "New File: search results can only be"},
		{alt('a'), "Add Fav: search results can only be"},
		{findKey, "Find: search results can only be"},
	} {
		out := send(t, m, c.key)
		if top(out) != nil {
			t.Fatalf("%s opened %T", c.key, top(out))
		}
		assertLog(t, out, c.want)
	}
	assertKept(t, filepath.Join(root, "b"), "x.txt")

	// The results are no destination.
	into := send(t, send(t, send(t, m, press(tea.KeyTab)), press(tea.KeyDown)), press(tea.KeyF5)) // y.txt, from the local pane
	if top(into) != nil {
		t.Fatalf("%T open", top(into))
	}
	assertLog(t, into, "Copy: search results can only be")

	// View and edit read the file itself.
	viewed := send(t, m, press(tea.KeyF3))
	if pv, ok := top(viewed).(previewModal); !ok || pv.path != filepath.Join(root, "b", "x.txt") {
		t.Fatalf("preview %+v", top(viewed))
	}
	calls := stubExec(t, nil)
	setEditor(t, "", "true")
	send(t, m, press(tea.KeyF4))
	if len(*calls) != 1 || !slices.Equal((*calls)[0].args, []string{"true", filepath.Join(root, "b", "x.txt")}) {
		t.Fatalf("ran %+v", *calls)
	}

	// Open in Other takes a folder found to the local filesystem.
	dirs := findFor(t, newTestModel(t, root, other), "a")
	dirs = send(t, resultTo(t, dirs, "a"), alt('o'))
	if !isLocal(dirs.rightPane.source) || dirs.rightPane.path != filepath.Join(root, "a") {
		t.Fatalf("other pane on %T %s", dirs.rightPane.source, dirs.rightPane.path)
	}
}

// Trash takes results from several folders, each one's job as from its own folder; the
// panel then lists them no more.
func TestFindPanelTrash(t *testing.T) {
	trash := homeTrash(t)
	root, other := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	mkdirs(t, root, "a", "b", "c/d")
	writeFiles(t, filepath.Join(root, "a"), "x", "one.log")
	writeFiles(t, filepath.Join(root, "b"), "x", "two.log", "keep.log")
	writeFiles(t, filepath.Join(root, "c", "d"), "x", "three.log")
	m := findFor(t, newTestModel(t, root, other), "*.log")
	for _, rel := range []string{"a/one.log", "b/two.log", "c/d/three.log"} {
		m = send(t, resultTo(t, m, rel), press(tea.KeyInsert))
	}
	next, cmd := m.Update(trashKey)
	m = drive(t, next.(model), cmd)
	for _, name := range []string{"one.log", "two.log", "three.log"} {
		inTrash(t, trash, name)
	}
	assertGone(t, filepath.Join(root, "a", "one.log"))
	if got := shownNames(m); !slices.Equal(got, []string{"b/keep.log"}) || len(m.errLog) != 0 {
		t.Fatalf("results %q, log %+v", got, m.errLog)
	}
	if len(m.undo.entries) != 1 || len(lastTrashed(m)) != 3 {
		t.Fatalf("%d undo entries, the last of %d items", len(m.undo.entries), len(lastTrashed(m)))
	}
	if in := m.jobs.list(); len(in) != 1 {
		t.Errorf("%d jobs", len(in))
	}

	// One Ctrl+Z puts all three back.
	m = send(t, m, undoKey)
	if _, ok := top(m).(confirmModal); !ok {
		t.Fatalf("Ctrl+Z opened %T", top(m))
	}
	next, cmd = m.Update(key('y'))
	m = drive(t, next.(model), cmd)
	assertKept(t, filepath.Join(root, "a"), "one.log")
	assertKept(t, filepath.Join(root, "b"), "two.log")
	assertKept(t, filepath.Join(root, "c", "d"), "three.log")
	if len(m.errLog) != 0 {
		t.Errorf("log %+v", m.errLog)
	}
}

// A job's end reads the results panel again: a result trashed from a local pane goes.
func TestFindPanelRefreshedAfterAJob(t *testing.T) {
	homeTrash(t)
	root := realDir(t, t.TempDir())
	writeFiles(t, root, "x", "a.log", "b.log")
	m := findFor(t, newTestModel(t, root, root), "*.log")
	m = send(t, m, press(tea.KeyTab)) // The right pane, local on root
	m.rightPane.cursor = slices.IndexFunc(m.rightPane.files, func(f file) bool { return f.Name == "a.log" })
	next, cmd := m.Update(trashKey)
	m = drive(t, next.(model), cmd)
	if got := shownNames(m); !slices.Equal(got, []string{"b.log"}) {
		t.Fatalf("results %q", got)
	}
}

// The filter, the quick search, Select Group and the hidden files go by the path shown.
func TestFindPanelMatchesThePathShown(t *testing.T) {
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "src/deep", ".cache", "docs")
	writeFiles(t, filepath.Join(root, "src", "deep"), "x", "x.go")
	writeFiles(t, filepath.Join(root, ".cache"), "x", "y.go")
	writeFiles(t, filepath.Join(root, "docs"), "x", "z.go")
	m := send(t, newTestModel(t, root, root), findKey)
	for range findRowHidden {
		m = send(t, m, press(tea.KeyTab))
	}
	m = send(t, m, key(' ')) // Hidden files too
	for range findRows - findRowHidden {
		m = send(t, m, press(tea.KeyTab)) // Round to the name
	}
	m = send(t, m, tea.PasteMsg{Content: "*.go"})
	m = send(t, m, press(tea.KeyEnter))
	if got := shownNames(m); !slices.Equal(got, []string{".cache/y.go", "docs/z.go", "src/deep/x.go"}) {
		t.Fatalf("results %q", got)
	}

	hidden := send(t, m, alt('.'))
	if got := shownNames(hidden); !slices.Equal(got, []string{"docs/z.go", "src/deep/x.go"}) {
		t.Errorf("hidden files hidden: %q", got)
	}

	filtered := send(t, m, ctrl('f'))
	filtered = typeText(t, filtered, "deep")
	filtered = send(t, filtered, press(tea.KeyEnter))
	if got := shownNames(filtered); !slices.Equal(got, []string{"src/deep/x.go"}) {
		t.Errorf("filtered: %q", got)
	}

	searched := typeText(t, m, "do")
	if f, _ := searched.leftPane.cursorFile(); f.Shown != "docs/z.go" {
		t.Errorf("quick search on %q", f.Shown)
	}

	grouped := send(t, m, key('+'))
	grouped = typeText(t, grouped, "src*")
	grouped = send(t, grouped, press(tea.KeyEnter))
	if sel := grouped.leftPane.selectedFiles(); len(sel) != 1 || sel[0].Shown != "src/deep/x.go" {
		t.Errorf("selected %+v", sel)
	}
}

// startFindHeld starts a search on a stubbed fd that prints one result and then holds on
// until cancelled, shows its first batch, and returns the commands that wait for the next.
func startFindHeld(t *testing.T) (m model, s *searchSource, rest tea.Cmd, release func()) {
	t.Helper()
	root := realDir(t, t.TempDir())
	writeFiles(t, root, "x", "a.go")
	block := make(chan struct{})
	stubTools(t, &toolStub{out: filepath.Join(root, "a.go") + "\x00", block: block})
	m = send(t, newTestModel(t, root, root), findKey)
	next, cmd := m.Update(press(tea.KeyEnter))
	m = next.(model)
	var first tea.Msg
	for _, msg := range runCmds(cmd) {
		if b, ok := msg.(findBatchMsg); ok {
			first = b // The search started; its first batch comes within findTick
			continue
		}
		m = send(t, m, msg) // The panel, empty
	}
	next, rest = m.Update(first)
	m = next.(model)
	s = m.leftPane.source.(*searchSource)
	if !s.running() || len(m.searches) != 1 {
		t.Fatalf("not running: %+v", s)
	}
	return m, s, rest, func() { close(block) }
}

// Esc stops a search under way and keeps its results; the next Esc leaves them.
func TestFindStop(t *testing.T) {
	m, s, rest, release := startFindHeld(t)
	defer release()
	m = send(t, m, press(tea.KeyEscape))
	m = send(t, m, rest()) // The search ends, cancelled
	if s.running() || len(m.searches) != 0 || len(m.errLog) != 0 {
		t.Fatalf("running %v, searches %d, log %+v", s.running(), len(m.searches), m.errLog)
	}
	if got := shownNames(m); !slices.Equal(got, []string{"a.go"}) {
		t.Fatalf("results %q", got)
	}
	if foot := ansi.Strip(renderSpans(m.leftPane.footer(&m.styles, 80).note, " ")); foot != "1 result, stopped" {
		t.Errorf("footer %q", foot)
	}
	m = send(t, m, press(tea.KeyEscape))
	if !isLocal(m.leftPane.source) {
		t.Fatalf("still on %T", m.leftPane.source)
	}
}

// A search whose results no pane shows any more is cancelled at its next batch, and one
// under way when Twin quits.
func TestFindAbandoned(t *testing.T) {
	m, s, rest, release := startFindHeld(t)
	defer release()
	m = send(t, m, press(tea.KeyBackspace)) // Leaves the panel
	if !isLocal(m.leftPane.source) || !s.running() {
		t.Fatalf("on %T, running %v", m.leftPane.source, s.running())
	}
	m = send(t, m, rest())
	if s.running() || len(m.searches) != 0 {
		t.Fatalf("running %v, searches %d", s.running(), len(m.searches))
	}

	m, s, rest, release2 := startFindHeld(t)
	defer release2()
	next, _ := m.Update(alt('q'))
	m = next.(model)
	if !m.quitting {
		t.Fatal("did not quit")
	}
	for _, msg := range runCmds(rest) {
		if b, ok := msg.(findBatchMsg); ok && (!b.done || b.src != s) {
			t.Fatal("the search goes on after quitting")
		}
	}
}

// runCmds runs cmd, and every command of a batch, one after the other, and returns their
// messages.
func runCmds(cmd tea.Cmd) []tea.Msg {
	if cmd == nil {
		return nil
	}
	msg := cmd()
	batch, ok := msg.(tea.BatchMsg)
	if !ok {
		return []tea.Msg{msg}
	}
	var msgs []tea.Msg
	for _, c := range batch {
		msgs = append(msgs, runCmds(c)...)
	}
	return msgs
}

func TestSearchSource(t *testing.T) {
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "sub", "elsewhere")
	writeFiles(t, filepath.Join(root, "sub"), "found", "a.txt", "b.txt")
	writeFiles(t, filepath.Join(root, "elsewhere"), "planted", "a.txt", "b.txt")
	writeFiles(t, root, "top", "c.txt")
	spec := findSpec{root: root, name: ".txt"}
	fm, _ := spec.compile()
	s := newSearch(spec, fm, "")
	key := func(dir string) fileKey {
		st, err := statx(dir, true)
		if err != nil {
			t.Fatal(err)
		}
		return statxKey(st)
	}
	s.add([]foundItem{
		{path: filepath.Join(root, "sub", "a.txt"), dir: key(filepath.Join(root, "sub"))},
		{path: filepath.Join(root, "sub", "b.txt"), dir: key(filepath.Join(root, "sub"))},
		{path: filepath.Join(root, "c.txt"), dir: key(root)},
	})
	if n := s.add([]foundItem{{path: filepath.Join(root, "c.txt"), dir: key(root)}}); n != 0 {
		t.Errorf("a result added twice")
	}
	files, err := s.List(s.top)
	if err != nil || len(files) != 3 {
		t.Fatalf("%d listed, %v", len(files), err)
	}
	for _, f := range files {
		if f.Name != filepath.Base(f.Path) || f.Shown != s.shownName(f.Path) || !f.ID.known() {
			t.Errorf("listed %+v", f)
		}
	}
	if _, err := s.List(root); err == nil {
		t.Error("a local folder listed")
	}
	if p, ok := s.Parent(s.top); p != "" || !ok {
		t.Errorf("parent %q %v", p, ok)
	}
	if _, ok := s.Parent(root); ok {
		t.Error("a parent below the top")
	}
	if out, outDir, _, ok := s.Leave(s.top); !ok || !isLocal(out) || outDir != "" {
		t.Errorf("leave %v %v", out, ok)
	}
	if _, _, _, ok := s.Leave(root); ok {
		t.Error("left from below the top")
	}
	r, err := s.Open(filepath.Join(root, "c.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(r); string(b) != "top" {
		t.Errorf("read %q", b)
	}
	r.Close()
	if _, err := s.Open(filepath.Join(root, "elsewhere", "a.txt")); err == nil {
		t.Error("opened a file that is no result")
	}

	// A result gone is left out; results whose folder is now a link to another one are
	// dropped, with an error, never listed from there.
	if err := os.Remove(filepath.Join(root, "c.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(root, "sub"), filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("elsewhere", filepath.Join(root, "sub")); err != nil {
		t.Fatal(err)
	}
	files, err = s.List(s.top)
	if len(files) != 0 || err == nil || !strings.Contains(err.Error(), "2 results dropped") {
		t.Fatalf("%+v, %v", files, err)
	}
	if files, err = s.List(s.top); len(files) != 0 || err != nil {
		t.Fatalf("again: %+v, %v", files, err)
	}

	// Copy may read from it; nothing else.
	local := localFS{}
	if err := transferSources(false, s, local); err != nil {
		t.Errorf("copy out: %v", err)
	}
	for _, err := range []error{transferSources(true, s, local), transferSources(false, local, s), localOnly("Delete", s)} {
		if !errors.Is(err, errSearchReadOnly) {
			t.Errorf("allowed: %v", err)
		}
	}
	if localFiles("Edit", s) != nil || localFiles("Edit", trashSource{}) == nil {
		t.Error("localFiles")
	}
}

// Two files of the same name go nowhere: planBatch refuses both, and so does the batch.
func TestBatchRefusesTheSameNameTwice(t *testing.T) {
	src, dst := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	mkdirs(t, src, "a", "b")
	writeFiles(t, filepath.Join(src, "a"), "a", "same.txt")
	writeFiles(t, filepath.Join(src, "b"), "b", "same.txt")
	writeFiles(t, src, "c", "other.txt")
	files := []file{fileNamed(t, filepath.Join(src, "a"), "same.txt"), fileNamed(t, filepath.Join(src, "b"), "same.txt"), fileNamed(t, src, "other.txt")}
	plan := planBatch(localFS{}, files, dst)
	if len(plan.rejected) != 2 || !strings.Contains(plan.rejected[0], "2 items of the batch are called that") || len(plan.clean) != 1 {
		t.Fatalf("plan %+v", plan)
	}
	err := transferFiles(context.Background(), cleanBatch(files...), dst, false, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "same.txt: 2 items of the batch") {
		t.Fatalf("batch: %v", err)
	}
	assertGone(t, filepath.Join(dst, "same.txt"))
	if readFile(t, filepath.Join(dst, "other.txt")) != "c" {
		t.Error("the other file not copied")
	}
}

func TestFindDialog(t *testing.T) {
	root := realDir(t, t.TempDir())
	m := send(t, newTestModel(t, root, root), findKey)
	fd := top(m).(findModal)
	if fd.root != root || !fd.checks[findRowOneFS] || fd.checks[findRowHidden] || fd.focus != findRowName {
		t.Fatalf("dialog %+v", fd)
	}
	m = typeText(t, m, "a b")
	m = send(t, m, press(tea.KeyTab))                 // Content
	m = send(t, m, press(tea.KeyTab))                 // Depth
	m = typeText(t, m, "1x2")                         // Digits only
	m = send(t, m, tea.PasteMsg{Content: "9 levels"}) // Refused whole
	for range findRowHidden - findRowDepth {
		m = send(t, m, press(tea.KeyDown))
	}
	m = send(t, m, key(' ')) // Hidden ticked
	m = send(t, m, press(tea.KeyDown))
	m = send(t, m, key(' ')) // Stay on this filesystem unticked
	m = send(t, m, key('z')) // Nothing on a box
	spec, err := top(m).(findModal).spec()
	if err != nil {
		t.Fatal(err)
	}
	if want := (findSpec{root: root, name: "a b", maxDepth: 12, hidden: true, otherFS: true}); spec != want {
		t.Fatalf("spec %+v, want %+v", spec, want)
	}
	m = send(t, m, press(tea.KeyTab)) // Round to the name
	if top(m).(findModal).focus != findRowName {
		t.Fatal("focus does not go round")
	}

	// A bad pattern keeps the dialog open and says why.
	bad := send(t, m, tea.PasteMsg{Content: "["})
	bad = send(t, bad, press(tea.KeyEnter))
	if _, ok := top(bad).(findModal); !ok {
		t.Fatalf("closed on a bad pattern: %T", top(bad))
	}
	assertLog(t, bad, "is not a valid pattern")

	// Its key closes it, as Esc does.
	for _, k := range []tea.KeyPressMsg{findKey, press(tea.KeyEscape)} {
		if out := send(t, m, k); top(out) != nil {
			t.Errorf("%s: %T open", k, top(out))
		}
	}

	// Not in the trash.
	tm := send(t, load(t, send(t, m, press(tea.KeyEscape)), false, trashSource{}, trashRoot), findKey)
	if top(tm) != nil {
		t.Fatalf("%T open in the trash", top(tm))
	}
	assertLog(t, tm, "Find: the trash")
}

// A search no pane ever shows (its listing was superseded) is given up after its first batch.
func TestFindNeverShownIsAbandoned(t *testing.T) {
	root := realDir(t, t.TempDir())
	writeFiles(t, root, "x", "a.go")
	block := make(chan struct{})
	defer close(block)
	stubTools(t, &toolStub{out: filepath.Join(root, "a.go") + "\x00", block: block})
	m := send(t, newTestModel(t, root, root), findKey)
	next, cmd := m.Update(press(tea.KeyEnter))
	m = next.(model)
	s := m.searches[0]
	var first tea.Msg
	for _, msg := range runCmds(cmd) {
		if b, ok := msg.(findBatchMsg); ok {
			first = b // The panel's listing is dropped, superseded by another one
		}
	}
	m = load(t, m, false, localFS{}, root)
	m = send(t, m, first)
	if s.running() || len(m.searches) != 0 || !isLocal(m.leftPane.source) {
		t.Fatalf("running %v, searches %d", s.running(), len(m.searches))
	}
	if st := s.status(0, 0); st != "0 results, stopped" {
		t.Errorf("status %q", st)
	}
}

// Results that came while the panel's listing was on its way show at the next batch, even
// one with nothing new.
func TestFindPanelCatchesUp(t *testing.T) {
	old := findTick
	findTick = time.Millisecond
	t.Cleanup(func() { findTick = old })
	root := realDir(t, t.TempDir())
	writeFiles(t, root, "x", "a.go", "b.go")
	spec := findSpec{root: root, name: "*.go"}
	fm, _ := spec.compile()
	s := newSearch(spec, fm, "")
	st, _ := statx(root, true)
	s.add([]foundItem{{path: filepath.Join(root, "a.go"), dir: statxKey(st)}})
	m := load(t, newTestModel(t, root, root), false, s, s.top)
	if got := shownNames(m); !slices.Equal(got, []string{"a.go"}) {
		t.Fatalf("results %q", got)
	}
	reloads := func(m model, msg tea.Msg) int {
		_, cmd := m.Update(msg)
		n := 0
		for _, msg := range runCmds(cmd) {
			if _, ok := msg.(directoryLoadedMsg); ok {
				n++
			}
		}
		return n
	}
	// A batch arrives while a listing is on its way: no reload asked then.
	m.leftPane.pending = m.leftPane.loadSeq + 1
	more := findBatchMsg{src: s, found: []foundItem{{path: filepath.Join(root, "b.go"), dir: statxKey(st)}}}
	if n := reloads(m, more); n != 0 {
		t.Fatalf("%d reloads while one is on its way", n)
	}
	// The next batch, with nothing new, reloads: the listing shown is behind.
	m.leftPane.pending = 0
	if n := reloads(m, findBatchMsg{src: s}); n != 1 {
		t.Fatalf("%d reloads", n)
	}
	m = load(t, m, false, s, s.top)
	if got := shownNames(m); !slices.Equal(got, []string{"a.go", "b.go"}) {
		t.Fatalf("results %q", got)
	}
	if n := reloads(m, findBatchMsg{src: s}); n != 0 {
		t.Fatalf("%d reloads when up to date", n)
	}
}

// A search stops at findMaxResults and says so.
func TestFindStopsAtTheLimit(t *testing.T) {
	old := findMaxResults
	findMaxResults = 3
	t.Cleanup(func() { findMaxResults = old })
	root := realDir(t, t.TempDir())
	var out strings.Builder
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		writeFiles(t, root, "x", n+".go")
		out.WriteString(filepath.Join(root, n+".go") + "\x00")
	}
	stubTools(t, &toolStub{out: out.String()})
	m := findFor(t, newTestModel(t, root, root), "*.go")
	if got := shownNames(m); len(got) != 3 {
		t.Fatalf("results %q", got)
	}
	if foot := ansi.Strip(renderSpans(m.leftPane.footer(&m.styles, 80).note, " ")); foot != "3 results, stopped at the limit" {
		t.Errorf("footer %q", foot)
	}
	assertLog(t, m, "find: stopped at 3 results")
}

// The header shrinks the folder searched, never what was looked for, which may hold a "/".
func TestFindHeaderKeepsThePattern(t *testing.T) {
	spec := findSpec{root: "/home/user/projects/twin", name: "src/.*", nameRegex: true}
	fm, _ := spec.compile()
	s := newSearch(spec, fm, "/home/user")
	p := newPane(0, s, s.top)
	for _, c := range []struct {
		width int
		want  string
		ok    bool
	}{
		{80, "~/projects/twin: find src/.*", true},
		{25, "~/p/twin: find src/.*", true},
		{10, "…nd src/.*", false},
	} {
		if got, ok := p.breadcrumb("", c.width); got != c.want || ok != c.ok {
			t.Errorf("%d: %q %v, want %q", c.width, got, ok, c.want)
		}
	}
}

// swappedResult finds x.txt below root/a, then swaps root/a for a link to outside, which
// has an x.txt too: the panel still lists the result as it was.
func swappedResult(t *testing.T) (m model, root, outside, other string) {
	t.Helper()
	root, outside, other = realDir(t, t.TempDir()), realDir(t, t.TempDir()), realDir(t, t.TempDir())
	mkdirs(t, root, "a")
	writeFiles(t, filepath.Join(root, "a"), "inside", "x.txt")
	writeFiles(t, outside, "SECRET", "x.txt")
	m = resultTo(t, findFor(t, newTestModel(t, root, other), ".txt"), "a/x.txt")
	if err := os.Rename(filepath.Join(root, "a"), filepath.Join(root, "a.moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "a")); err != nil {
		t.Fatal(err)
	}
	return m, root, outside, other
}

// Edit, view, copy and trash of a result whose folder was swapped for a link since it was
// listed reach nothing outside the tree.
func TestFindResultAfterItsFolderWasSwapped(t *testing.T) {
	m, _, outside, other := swappedResult(t)
	calls := stubExec(t, nil)
	setEditor(t, "", "true")
	edited := send(t, m, press(tea.KeyF4))
	if len(*calls) != 0 {
		t.Fatalf("the editor ran on %+v", *calls)
	}
	assertLog(t, edited, "Edit: ")

	viewed := send(t, m, press(tea.KeyF3))
	if pv, ok := top(viewed).(previewModal); ok && strings.Contains(strings.Join(pv.content, "\n"), "SECRET") {
		t.Fatalf("viewed the file outside: %q", pv.content)
	}
	r, err := m.leftPane.source.Open(m.leftPane.files[m.leftPane.cursor].Path)
	if err == nil {
		r.Close()
		t.Fatal("opened through the swapped folder")
	}
	if !errors.Is(err, errFoundElsewhere) {
		t.Errorf("open: %v", err)
	}

	copied := send(t, m, press(tea.KeyF5))
	assertGone(t, filepath.Join(other, "x.txt"))
	if len(copied.errLog) == 0 {
		t.Error("copy refused without a word")
	}

	homeTrash(t)
	next, cmd := m.Update(trashKey)
	drive(t, next.(model), cmd)
	assertKept(t, outside, "x.txt")
}

// A result that is a symlink is not viewed through the results: its folder has it.
func TestFindOpenRefusesALinkResult(t *testing.T) {
	root := realDir(t, t.TempDir())
	writeFiles(t, root, "data", "target.txt")
	if err := os.Symlink("target.txt", filepath.Join(root, "link.txt")); err != nil {
		t.Fatal(err)
	}
	m := findFor(t, newTestModel(t, root, root), ".txt")
	s := m.leftPane.source.(*searchSource)
	if _, err := s.Open(filepath.Join(root, "link.txt")); err == nil || !strings.Contains(err.Error(), "symlink") {
		t.Errorf("link: %v", err)
	}
	r, err := s.Open(filepath.Join(root, "target.txt"))
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if _, err := s.Open(filepath.Join(root, "other.txt")); err == nil {
		t.Error("opened a path that is no result")
	}
}

// Results whose filesystem has no trash: the question names them by their paths, deletes
// exactly those still as found, and dismissed, selects them again where they are listed.
func TestFindDeleteForGoodFromResults(t *testing.T) {
	homeTrash(t)
	root, outside := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	mkdirs(t, root, "a", "b", "c")
	writeFiles(t, root, "root", "k.log")
	for _, d := range []string{"a", "b", "c"} {
		writeFiles(t, filepath.Join(root, d), d, "k.log")
	}
	writeFiles(t, outside, "SECRET", "k.log")
	start := func() model {
		m := findFor(t, newTestModel(t, root, filepath.Join(root, "a")), "k.log")
		for _, rel := range []string{"a/k.log", "b/k.log", "c/k.log"} {
			m = send(t, resultTo(t, m, rel), press(tea.KeyInsert))
		}
		return m
	}
	noTrashFor(t, "k.log")

	// Dismissed: selected again, by path, in the results and in the local pane on a.
	m := start()
	advance := fakeKeyClock(&m)
	next, cmd := m.Update(trashKey)
	m = drive(t, next.(model), cmd)
	q, ok := top(m).(asyncConfirm)
	if !ok {
		t.Fatalf("no question: %T, log %+v", top(m), m.errLog)
	}
	if body := strings.Join(q.body, "\n"); !strings.Contains(body, "a/k.log, b/k.log, c/k.log") {
		t.Errorf("question %q", body)
	}
	advance(surfaceDelay)
	m = send(t, m, press(tea.KeyEscape))
	var sel []string
	for _, f := range m.leftPane.selectedFiles() {
		sel = append(sel, f.Shown)
	}
	if !slices.Equal(sel, []string{"a/k.log", "b/k.log", "c/k.log"}) {
		t.Errorf("results selected %q", sel)
	}
	if _, ok := m.rightPane.selected[filepath.Join(root, "a", "k.log")]; !ok || len(m.rightPane.selected) != 1 {
		t.Errorf("local pane selected %v", m.rightPane.selected)
	}

	// Confirmed, with c swapped for a link meanwhile: a and b go, nothing else.
	m = start()
	advance = fakeKeyClock(&m)
	next, cmd = m.Update(trashKey)
	m = drive(t, next.(model), cmd)
	if err := os.Rename(filepath.Join(root, "c"), filepath.Join(root, "c.moved")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(root, "c")); err != nil {
		t.Fatal(err)
	}
	advance(surfaceDelay)
	next, cmd = m.Update(shiftDel)
	m = drive(t, next.(model), cmd)
	assertGone(t, filepath.Join(root, "a", "k.log"))
	assertGone(t, filepath.Join(root, "b", "k.log"))
	assertKept(t, root, "k.log")
	assertKept(t, outside, "k.log")
	assertKept(t, filepath.Join(root, "c.moved"), "k.log")
	assertLog(t, m, "c/k.log") // Named by its path
}

// A folder found and results inside it: trashing takes the folder, with them in it.
func TestFindTrashFolderWithResultsInside(t *testing.T) {
	trash := homeTrash(t)
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "logs")
	writeFiles(t, filepath.Join(root, "logs"), "x", "a.log")
	m := findFor(t, newTestModel(t, root, root), "log")
	for _, rel := range []string{"logs", "logs/a.log"} {
		m = send(t, resultTo(t, m, rel), press(tea.KeyInsert))
	}
	next, cmd := m.Update(trashKey)
	m = drive(t, next.(model), cmd)
	inTrash(t, trash, "logs")
	if _, err := os.Lstat(filepath.Join(trash, "files", "logs", "a.log")); err != nil || len(m.errLog) != 0 {
		t.Fatalf("a.log not in the folder trashed: %v, log %+v", err, m.errLog)
	}
	if got := shownNames(m); len(got) != 0 {
		t.Errorf("results %q", got)
	}
}

// Every result dropped: the listing stands, empty, and says why.
func TestFindListingWithEveryResultDropped(t *testing.T) {
	m, _, _, _ := swappedResult(t)
	m = send(t, m, ctrl('r'))
	if got := shownNames(m); len(got) != 0 {
		t.Fatalf("results %q", got)
	}
	assertLog(t, m, "1 result dropped")
}

// A folder that cannot be read keeps its results, says why, and lists them once it can be.
func TestFindUnreadableFolderKeepsItsResults(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "locked/in")
	writeFiles(t, filepath.Join(root, "locked", "in"), "x", "a.go")
	m := findFor(t, newTestModel(t, root, root), "a.go")
	if err := os.Chmod(filepath.Join(root, "locked"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "locked"), 0o755) })
	m = send(t, m, ctrl('r'))
	if got := shownNames(m); len(got) != 0 {
		t.Fatalf("results %q", got)
	}
	assertLog(t, m, "permission denied")
	if slices.ContainsFunc(m.errLog, func(e logEntry) bool { return strings.Contains(e.text, "dropped") }) {
		t.Errorf("dropped: %+v", m.errLog)
	}
	if err := os.Chmod(filepath.Join(root, "locked"), 0o755); err != nil {
		t.Fatal(err)
	}
	m = send(t, m, ctrl('r'))
	if got := shownNames(m); !slices.Equal(got, []string{"locked/in/a.go"}) {
		t.Fatalf("results %q", got)
	}
}

// stepFind applies the batches rest brings, the listings too, once.
func stepFind(t *testing.T, m model, rest tea.Cmd) (model, tea.Cmd) {
	t.Helper()
	var next tea.Cmd
	for _, msg := range runCmds(rest) {
		if b, ok := msg.(findBatchMsg); ok {
			nm, cmd := m.Update(b)
			m, next = nm.(model), cmd
			continue
		}
		m = send(t, m, msg)
	}
	return m, next
}

// A search goes on while a tab holds its results, shown or not, duplicated or closed;
// once none does, it stops.
func TestFindResultsInTabs(t *testing.T) {
	nextTab := press(tea.KeyPgDown)
	nextTab.Mod = tea.ModAlt
	m, s, rest, release := startFindHeld(t)
	defer release()
	m = send(t, m, ctrl('t'))               // A second tab on the results, shown
	m = send(t, m, press(tea.KeyBackspace)) // which leaves them
	if isSearch(m.leftPane.source) || len(m.hiddenTabs()) != 1 || !isSearch(m.hiddenTabs()[0].source) {
		t.Fatalf("shown on %T", m.leftPane.source)
	}
	m, rest = stepFind(t, m, rest)
	if !s.running() {
		t.Fatal("stopped while a hidden tab holds the results")
	}
	m = send(t, m, nextTab) // The results again, with the other tab hidden
	m = send(t, m, ctrl('t'))
	m = send(t, m, ctrl('w')) // A duplicate, closed
	m, rest = stepFind(t, m, rest)
	if !s.running() {
		t.Fatal("stopped after a duplicate tab closed")
	}
	for i := 0; i < 3 && !isSearch(m.leftPane.source); i++ {
		m = send(t, m, nextTab)
	}
	if !isSearch(m.leftPane.source) {
		t.Fatal("no tab on the results")
	}
	m = send(t, m, ctrl('w')) // The last tab on the results, closed
	if isSearch(m.leftPane.source) {
		t.Fatal("still on the results")
	}
	for rest != nil && s.running() {
		m, rest = stepFind(t, m, rest)
	}
	if s.running() || len(m.searches) != 0 {
		t.Fatalf("running %v, searches %d", s.running(), len(m.searches))
	}
}

// The other pane's footer in a panel, and a tab's label, keep a search's pattern whole.
func TestFindLabelsKeepThePattern(t *testing.T) {
	root := realDir(t, t.TempDir())
	writeFiles(t, root, "x", "a.go")
	spec := findSpec{root: root, name: "a/.*", nameRegex: true}
	fm, _ := spec.compile()
	s := newSearch(spec, fm, "")
	m := load(t, newTestModel(t, root, root), true, s, s.top)
	foot := ansi.Strip(renderSpans(m.panelFooter(40).title, ""))
	if !strings.HasSuffix(foot, ": find a/.*") {
		t.Errorf("panel footer %q", foot)
	}
	if label := tabLabel(m.rightPane, ""); label != truncateMiddle(filepath.Base(root)+": find a/.*", maxTabLabel) {
		t.Errorf("tab label %q", label)
	}
}
