package main

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
)

// dirDoc runs the folder previewer on req: the lines of its first stage, and of its last
// (the same when there is no second), colours taken out.
func dirDoc(t *testing.T, req previewRequest) (first, last string) {
	t.Helper()
	if req.ctx == nil {
		req.ctx = context.Background()
	}
	stage, err := dirPreviewer{}.preview(req)
	if err != nil {
		t.Fatal(err)
	}
	assertOnlySGR(t, stage.doc.lines)
	first = ansi.Strip(stage.doc.text())
	if stage.next == nil {
		return first, first
	}
	next, err := stage.next(req.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if next.next != nil {
		t.Fatal("a third stage")
	}
	assertOnlySGR(t, next.doc.lines)
	return first, ansi.Strip(next.doc.text())
}

func assertOnlySGR(t *testing.T, lines []string) {
	t.Helper()
	for _, l := range lines {
		if !onlySGR(l) {
			t.Errorf("line %q draws more than text and colours", l)
		}
	}
}

// sizedFolder makes a folder of known sizes under a new temporary folder and returns the
// folder as its parent lists it:
//
//	box/big/a.bin (3000 B), box/big/sub/b.bin (1000 B), box/small.txt (100 B),
//	box/zz.log (10 B), box/empty/, box/link → big (a symlink of 3 B)
func sizedFolder(t *testing.T) file {
	t.Helper()
	parent := t.TempDir()
	box := filepath.Join(parent, "box")
	mkdirs(t, box, "big/sub", "empty")
	writeFile(t, filepath.Join(box, "big", "a.bin"), strings.Repeat("a", 3000))
	writeFile(t, filepath.Join(box, "big", "sub", "b.bin"), strings.Repeat("b", 1000))
	writeFile(t, filepath.Join(box, "small.txt"), strings.Repeat("s", 100))
	writeFile(t, filepath.Join(box, "zz.log"), strings.Repeat("z", 10))
	if err := os.Symlink("big", filepath.Join(box, "link")); err != nil {
		t.Fatal(err)
	}
	return listLocal(t, parent)["box"]
}

// The tree and the sizes of a local folder: the tree first, then the sizes; a symlinked
// folder is neither listed through nor counted through, only the link itself.
func TestGoldenDirSizes(t *testing.T) {
	f := sizedFolder(t)
	first, last := dirDoc(t, previewRequest{source: localFS{}, file: f, width: 60})
	if !strings.Contains(first, "Counting sizes…") || strings.Contains(first, "by entry") {
		t.Errorf("first stage:\n%s", first)
	}
	golden.RequireEqual(t, last+"\n")
	for _, want := range []string{"big/  ", "3.9K  97%", "link → big", "Size 4.0K, by entry:"} {
		if !strings.Contains(last, want) {
			t.Errorf("no %q in:\n%s", want, last)
		}
	}
	if strings.Contains(last, "link → big\n│   ") {
		t.Errorf("the link to a folder was listed through:\n%s", last)
	}
}

// ASCII glyphs for a terminal without more.
func TestDirPreviewASCII(t *testing.T) {
	f := sizedFolder(t)
	_, last := dirDoc(t, previewRequest{source: localFS{}, file: f, width: 60, opts: previewOptions{ascii: true}})
	for _, r := range last {
		if r > 0x7e {
			t.Fatalf("%q in the ASCII preview:\n%s", r, last)
		}
	}
	if !strings.Contains(last, "`-- zz.log") || !strings.Contains(last, "####") || !strings.Contains(last, "link -> big") {
		t.Errorf("ASCII preview:\n%s", last)
	}
}

// A symlink to a folder previewed: its tree, but no sizes, which are never counted through
// a link.
func TestDirPreviewOfALinkCountsNothing(t *testing.T) {
	f := sizedFolder(t)
	l := listLocal(t, f.Path)["link"]
	first, last := dirDoc(t, previewRequest{source: localFS{}, file: l})
	if first != last || !strings.Contains(last, "a.bin") || !strings.Contains(last, "not counted through a symlink") {
		t.Errorf("preview of a link to a folder:\n%s", last)
	}
}

// Another mount inside the folder is marked and not counted; one deeper makes its folder a
// lower bound.
func TestDirSizesSkipMounts(t *testing.T) {
	f := sizedFolder(t)
	mkdirs(t, f.Path, "mnt", "big/inner")
	writeFile(t, filepath.Join(f.Path, "mnt", "huge"), strings.Repeat("h", 50000))
	writeFile(t, filepath.Join(f.Path, "big", "inner", "huge"), strings.Repeat("h", 50000))
	fakeMountPoints(t, filepath.Join(f.Path, "mnt"), filepath.Join(f.Path, "big", "inner"))
	_, last := dirDoc(t, previewRequest{source: localFS{}, file: f, width: 60})
	for _, want := range []string{"Size ≥4.0K", "mnt/", "mount", "≥3.9K", "A mount is another filesystem"} {
		if !strings.Contains(last, want) {
			t.Errorf("no %q in:\n%s", want, last)
		}
	}
	if strings.Contains(last, "53K") || strings.Contains(last, "49K") {
		t.Errorf("a mount was counted:\n%s", last)
	}
}

// The walk stops at its budget of entries and says so: what it counted is a lower bound,
// what it did not reach is named as such.
func TestDirSizesBudgetCuts(t *testing.T) {
	f := sizedFolder(t)
	old := dirSizeEntries
	t.Cleanup(func() { dirSizeEntries = old })
	for _, budget := range []int{1, 3, 6, 8} {
		dirSizeEntries = budget
		_, last := dirDoc(t, previewRequest{source: localFS{}, file: f, width: 60})
		if !strings.Contains(last, "Counting stopped after") || !strings.Contains(last, "Size ≥") {
			t.Errorf("budget %d: no cut:\n%s", budget, last)
		}
		if budget < 6 && !strings.Contains(last, "not reached") {
			t.Errorf("budget %d: nothing left unreached:\n%s", budget, last)
		}
	}
	dirSizeEntries = 1000
	if _, last := dirDoc(t, previewRequest{source: localFS{}, file: f, width: 60}); strings.Contains(last, "stopped") {
		t.Errorf("cut within the budget:\n%s", last)
	}
}

// A folder the pane counted already is taken as counted while it is the same folder with
// the same time, and walked again when it changed.
func TestDirSizesTakeThePaneCount(t *testing.T) {
	f := sizedFolder(t)
	big := listLocal(t, f.Path)["big"]
	counted := map[string]dirSize{big.Path: {id: big.ID, mod: big.ModTime, bytes: 7 << 20, state: sizeDone}}
	_, last := dirDoc(t, previewRequest{source: localFS{}, file: f, width: 70, counted: counted})
	if !strings.Contains(last, "7.0M") || !strings.Contains(last, "(counted)") {
		t.Errorf("the pane's count was not taken:\n%s", last)
	}
	counted[big.Path] = dirSize{id: big.ID, mod: big.ModTime.Add(-1), bytes: 7 << 20, state: sizeDone}
	if _, last := dirDoc(t, previewRequest{source: localFS{}, file: f, width: 70, counted: counted}); strings.Contains(last, "7.0M") {
		t.Errorf("a stale count was taken:\n%s", last)
	}
	counted[big.Path] = dirSize{id: big.ID, mod: big.ModTime, bytes: 7 << 20, state: sizeCounting}
	if _, last := dirDoc(t, previewRequest{source: localFS{}, file: f, width: 70, counted: counted}); strings.Contains(last, "7.0M") {
		t.Errorf("a count under way was taken:\n%s", last)
	}
}

// Through the model: quick view of a folder shows both stages, and takes what the other
// pane counted inside it (Space); F3 opens the viewer on a folder.
func TestDirPreviewInTheModel(t *testing.T) {
	slicedSizes(t)
	f := sizedFolder(t)
	m := newTestModel(t, filepath.Dir(f.Path), f.Path)
	m = send(t, m, press(tea.KeyTab))
	cursorToIn(t, &m.rightPane, "big")
	m = send(t, m, space)
	m = send(t, m, press(tea.KeyTab))
	m = send(t, cursorTo(t, m, "box"), ctrlQ)
	text := strings.Join(m.panel.lines, "\n")
	if !strings.Contains(text, "big/") || !strings.Contains(text, "(counted)") || !strings.Contains(text, "by entry") {
		t.Errorf("quick view of a folder:\n%s", panelText(m))
	}
	m = send(t, m, ctrlQ)
	m = send(t, m, press(tea.KeyF3))
	pv, ok := top(m).(previewModal)
	if !ok {
		t.Fatalf("F3 on a folder opened %T", top(m))
	}
	if text := strings.Join(pv.content, "\n"); !strings.Contains(text, "└── zz.log") || !strings.Contains(text, "by entry") {
		t.Errorf("the viewer on a folder:\n%s", text)
	}
	m = send(t, send(t, m, press(tea.KeyEscape)), press(tea.KeyHome)) // On ".."
	if m = send(t, m, press(tea.KeyF3)); top(m) != nil {
		t.Errorf("F3 on .. opened %T", top(m))
	}
}

// cancelAfter is a context that ends after n looks at Err.
type cancelAfter struct {
	context.Context
	n *atomic.Int64
}

func (c cancelAfter) Err() error {
	if c.n.Add(-1) < 0 {
		return context.Canceled
	}
	return nil
}

// openFDs is how many descriptors the process has open.
func openFDs(t *testing.T) int {
	t.Helper()
	fds, err := os.ReadDir("/proc/self/fd")
	if err != nil {
		t.Skip("no /proc/self/fd")
	}
	return len(fds)
}

// Cancelled at any point, the walk ends with the context's error and leaves no folder open,
// deeper than fdDepth too.
func TestDirSizesCancelEndsTheWalk(t *testing.T) {
	f := sizedFolder(t)
	deep := strings.Repeat("d/", fdDepth+4)
	mkdirs(t, f.Path, deep)
	writeFile(t, filepath.Join(f.Path, deep, "x"), "x")
	before := openFDs(t)
	ended := false
	for n := range int64(200) {
		var left atomic.Int64
		left.Store(n)
		_, err := folderBreakdown(cancelAfter{context.Background(), &left}, f.Path, f.ID, nil)
		if got := openFDs(t); got != before {
			t.Fatalf("cancelled after %d looks: %d descriptors open, %d before", n, got, before)
		}
		if err == nil {
			ended = true
			break
		}
		if err != context.Canceled {
			t.Fatalf("cancelled after %d looks: %v", n, err)
		}
	}
	if !ended {
		t.Fatal("the walk never ended")
	}
	// Through the previewer: the next stage of a cancelled request reports the cancel,
	// which the runner drops.
	ctx, cancel := context.WithCancel(context.Background())
	stage, err := dirPreviewer{}.preview(previewRequest{ctx: ctx, source: localFS{}, file: f})
	if err != nil || stage.next == nil {
		t.Fatalf("no second stage: %v", err)
	}
	cancel()
	if _, err := stage.next(ctx); err != context.Canceled {
		t.Errorf("next stage after cancel: %v", err)
	}
}

// A folder replaced since it was listed is not counted.
func TestDirSizesRefuseAnotherFolder(t *testing.T) {
	f := sizedFolder(t)
	if err := os.Rename(f.Path, f.Path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(f.Path, 0o755); err != nil {
		t.Fatal(err)
	}
	_, last := dirDoc(t, previewRequest{source: localFS{}, file: f})
	if !strings.Contains(last, "Sizes not counted: it is another folder") {
		t.Errorf("a replaced folder:\n%s", last)
	}
}

// The tree shows at most dirTreeMax entries, the folder's own first, a share of the rest for
// each subfolder, and counts what it leaves out; another source gets no sizes.
func TestDirTreeBounds(t *testing.T) {
	files := map[string]string{}
	for _, n := range []string{"a", "b", "c"} {
		files["/top/"+n+".txt"] = "x"
	}
	for i := range 10 {
		files["/top/d1/"+string(rune('a'+i))] = "x"
		files["/top/d2/"+string(rune('a'+i))] = "x"
	}
	src := &memSource{files: files}
	req := previewRequest{source: src, file: file{Name: "top", Path: "/top", IsDir: true}, opts: previewOptions{sort: sortSpec{dirsFirst: true}}}
	old := dirTreeMax
	t.Cleanup(func() { dirTreeMax = old })

	dirTreeMax = 11 // 5 for the folder, 3 for each subfolder
	first, last := dirDoc(t, req)
	if first != last {
		t.Errorf("a second stage on another source:\n%s", last)
	}
	want := `2 folders, 3 files of 0 B

├── d1/
│   ├── a
│   ├── b
│   ├── c
│   └── … 7 more
├── d2/
│   ├── a
│   ├── b
│   ├── c
│   └── … 7 more
├── a.txt
├── b.txt
└── c.txt`
	if last != want {
		t.Errorf("tree:\n%s\nwant:\n%s", last, want)
	}
	dirTreeMax = 3
	if _, last := dirDoc(t, req); !strings.HasSuffix(last, "├── a.txt\n└── … 2 more") || strings.Contains(last, "│") {
		t.Errorf("tree cut at the folder's own entries:\n%s", last)
	}
	dirTreeMax = 300
	if _, last := dirDoc(t, req); !strings.Contains(last, "│   └── j\n") {
		t.Errorf("whole tree:\n%s", last)
	}
	locked := newFixtureFS(map[string]string{"/top/locked/x": "", "/top/open/y": ""}, "/top/locked")
	if _, last := dirDoc(t, previewRequest{source: locked, file: file{Name: "top", Path: "/top", IsDir: true}}); !strings.Contains(last, "├── locked/\n│   └── (cannot list: open /top/locked: permission denied)\n└── open/\n    └── y") {
		t.Errorf("an unreadable subfolder:\n%s", last)
	}
	gone := previewRequest{source: src, file: file{Name: "gone", Path: "/gone", IsDir: true}}
	if _, last := dirDoc(t, gone); !strings.HasPrefix(last, "Cannot list the folder") {
		t.Errorf("a folder that cannot be listed:\n%s", last)
	}
}

// Golden frames of a folder's tree on the fixtures: quick view of "..", with the unreadable
// folder below it, and the viewer on a folder; with icons, and in colour.
func TestGoldenDirPreview(t *testing.T) {
	for _, tt := range []struct {
		name  string
		icons bool
		keys  []tea.Msg
	}{
		{name: "quick_view_parent", keys: []tea.Msg{ctrlQ}},
		{name: "quick_view_icons", icons: true, keys: []tea.Msg{ctrlQ}},
		{name: "viewer", keys: []tea.Msg{press(tea.KeyDown), press(tea.KeyF3)}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := fixtureModel(t)
			if tt.icons {
				m.cfg.View.Icons = "nerd"
			}
			for _, k := range tt.keys {
				m = send(t, m, k)
			}
			golden.RequireEqual(t, frame(m))
		})
	}
}

func TestGoldenDirPreviewANSI(t *testing.T) {
	m := send(t, fixtureModel(t), ctrlQ)
	golden.RequireEqual(t, m.render()+"\n")
}

// Names are cut to the text area by cells, the tree marks counted as the cells they take.
func TestDirTreeNamesFitTheWidth(t *testing.T) {
	long := strings.Repeat("n", 80)
	src := &memSource{files: map[string]string{"/top/" + long: "", "/top/sub/" + long: ""}}
	for _, ascii := range []bool{false, true} {
		req := previewRequest{source: src, file: file{Name: "top", Path: "/top", IsDir: true}, width: 40, opts: previewOptions{ascii: ascii}}
		_, last := dirDoc(t, req)
		cut := 0
		for _, l := range strings.Split(last, "\n") {
			switch w := ansi.StringWidth(l); {
			case w > 40:
				t.Errorf("ascii %v: %q is %d cells, wider than 40", ascii, l, w)
			case strings.Contains(l, "…"):
				cut++
				if w != 40 {
					t.Errorf("ascii %v: %q is %d cells, want 40", ascii, l, w)
				}
			}
		}
		if cut != 2 {
			t.Errorf("ascii %v: %d names cut, want 2:\n%s", ascii, cut, last)
		}
	}
}

// listCounter counts the folders its source lists.
type listCounter struct {
	*memSource
	lists *int
}

func (s listCounter) List(dir string) ([]file, error) {
	*s.lists++
	return s.memSource.List(dir)
}

// The tree lists at most dirTreeMax/dirTreeMinPerFolder subfolders, and none once the
// request is cancelled.
func TestDirTreeBoundsItsListings(t *testing.T) {
	files := map[string]string{}
	for i := range 5 {
		files["/top/d"+strconv.Itoa(i)+"/x"] = ""
	}
	lists := 0
	src := listCounter{&memSource{files: files}, &lists}
	old := dirTreeMax
	t.Cleanup(func() { dirTreeMax = old })
	dirTreeMax = 9 // 5 entries, room for 4 below, 3 listings
	req := previewRequest{source: src, file: file{Name: "top", Path: "/top", IsDir: true}}
	_, last := dirDoc(t, req)
	if lists != 1+3 || strings.Count(last, "└── x") != 3 {
		t.Errorf("%d listings for:\n%s", lists, last)
	}
	lists = 0
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req.ctx = ctx
	if _, err := (dirPreviewer{}).preview(req); err != nil || lists != 1 {
		t.Errorf("cancelled: %d listings, %v", lists, err)
	}
}

// A folder the pane counted that is another mount (a drive mounted there) is not taken: it
// is marked as a mount and not counted.
func TestDirSizesNeverTakeACountedMount(t *testing.T) {
	f := sizedFolder(t)
	big := listLocal(t, f.Path)["big"]
	fakeMountPoints(t, big.Path)
	counted := map[string]dirSize{big.Path: {id: big.ID, mod: big.ModTime, bytes: 7 << 20, state: sizeDone}}
	_, last := dirDoc(t, previewRequest{source: localFS{}, file: f, width: 70, counted: counted})
	if strings.Contains(last, "7.0M") || strings.Contains(last, "(counted)") || !strings.Contains(last, "mount") {
		t.Errorf("a counted mount was taken:\n%s", last)
	}
}

// folderOptions passes the counts both panes finished of folders directly inside the folder,
// and nothing for a file, a symlink or another source; it sets only its own options.
func TestFolderOptionsTakesTheCountsInside(t *testing.T) {
	f := sizedFolder(t)
	m := newTestModel(t, filepath.Dir(f.Path), f.Path)
	in := func(name string) string { return filepath.Join(f.Path, name) }
	m.rightPane.sizing.sizes = map[string]dirSize{
		in("big"):                       {state: sizeDone, bytes: 1},
		in("empty"):                     {state: sizeCounting},
		filepath.Join(in("big"), "sub"): {state: sizeDone},
	}
	m.leftPane.sizing.sizes = map[string]dirSize{f.Path: {state: sizeDone}}
	req := m.folderOptions(&m.leftPane, previewRequest{file: f, opts: previewOptions{sort: sortSpec{reverse: true}}})
	if len(req.counted) != 1 || req.counted[in("big")].bytes != 1 {
		t.Errorf("counted %v", req.counted)
	}
	if req.opts.sort != m.leftPane.sort {
		t.Errorf("sort %+v, want the pane's", req.opts.sort)
	}
	link := f
	link.IsSymlink = true
	if req := m.folderOptions(&m.leftPane, previewRequest{file: link}); req.counted != nil {
		t.Errorf("counts for a link: %v", req.counted)
	}
	file := listLocal(t, f.Path)["small.txt"]
	if req := m.folderOptions(&m.leftPane, previewRequest{file: file, opts: previewOptions{sort: sortSpec{reverse: true}}}); req.counted != nil || !req.opts.sort.reverse {
		t.Errorf("a file's request changed: %+v", req)
	}
}

// Quick view of ".." shows its tree and never walks it.
func TestQuickViewOfParentSkipsTheWalk(t *testing.T) {
	f := sizedFolder(t)
	m := newTestModel(t, f.Path, t.TempDir())
	m = send(t, m, ctrlQ) // The cursor is on ".."
	text := strings.Join(m.panel.lines, "\n")
	if !strings.Contains(text, "box/") || strings.Contains(text, "Counting") || strings.Contains(text, "by entry") {
		t.Errorf("quick view of ..:\n%s", panelText(m))
	}
}
