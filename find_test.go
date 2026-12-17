package main

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/sys/unix"
)

func TestNameMatcher(t *testing.T) {
	for _, c := range []struct {
		pattern      string
		regex, cased bool
		yes, no      []string
	}{
		{pattern: "", yes: []string{"a", ".x", "日本"}},
		{pattern: "main", yes: []string{"main.go", "MAIN.GO", "domain"}, no: []string{"mai.n"}},
		{pattern: "Main", cased: true, yes: []string{"Main.go"}, no: []string{"main.go"}},
		{pattern: "*.go", yes: []string{"a.go", "A.GO", ".go"}, no: []string{"a.go.txt", "ago"}},
		{pattern: "*.GO", cased: true, yes: []string{"a.GO"}, no: []string{"a.go"}},
		{pattern: "?.txt", yes: []string{"a.txt"}, no: []string{"ab.txt"}},
		{pattern: "[ab]*", yes: []string{"apple", "Banana"}, no: []string{"cherry"}},
		{pattern: "שלום", yes: []string{"שלום עולם.txt"}},
		{pattern: `^ma.*\.go$`, regex: true, yes: []string{"main.go", "MAP.GO"}, no: []string{"xmain.go"}},
		{pattern: `^Ma`, regex: true, cased: true, yes: []string{"Main"}, no: []string{"main"}},
		{pattern: "-rf", yes: []string{"-rf", "x-rf"}, no: []string{"rf"}},
	} {
		nm, err := newNameMatcher(c.pattern, c.regex, c.cased)
		if err != nil {
			t.Fatalf("%q: %v", c.pattern, err)
		}
		for _, name := range c.yes {
			if !nm.match(name) {
				t.Errorf("%q (regex %v, case %v) does not match %q", c.pattern, c.regex, c.cased, name)
			}
		}
		for _, name := range c.no {
			if nm.match(name) {
				t.Errorf("%q (regex %v, case %v) matches %q", c.pattern, c.regex, c.cased, name)
			}
		}
	}
	for _, c := range []struct {
		pattern string
		regex   bool
	}{{"[", false}, {"a[", false}, {"(", true}, {`\`, true}} {
		if _, err := newNameMatcher(c.pattern, c.regex, false); err == nil {
			t.Errorf("%q (regex %v) taken", c.pattern, c.regex)
		}
	}
}

func TestFindSpecCompile(t *testing.T) {
	root := t.TempDir()
	for _, spec := range []findSpec{
		{root: "relative"},
		{root: root, name: "a\x00b"},
		{root: root, content: "a\x00b"},
		{root: root, maxDepth: -1},
		{root: root, content: "(", contentRegex: true},
		{root: root, name: "(", nameRegex: true},
	} {
		if _, err := spec.compile(); err == nil {
			t.Errorf("%+v compiled", spec)
		}
	}
	fm, err := findSpec{root: root, content: "a.b"}.compile()
	if err != nil {
		t.Fatal(err)
	}
	if fm.content.MatchString("axb") || !fm.content.MatchString("A.B") {
		t.Error("plain content is a regular expression, or matched with its case")
	}
}

func TestContentMatches(t *testing.T) {
	re := func(text string, regex, cased bool) *regexp.Regexp {
		r, err := newContentMatcher(text, regex, cased)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	long := strings.Repeat("x", 200<<10) + "\nneedle\n"
	for _, c := range []struct {
		content string
		re      *regexp.Regexp
		want    bool
	}{
		{"one\ntwo TODO three\n", re("todo", false, false), true},
		{"one\ntwo TODO three\n", re("todo", false, true), false},
		{"end$ of line\n", re("end$", false, false), true},
		{"line one\nline two", re("^line two$", true, false), true},
		{"a\nb\n", re("a.b", true, false), false}, // Never across lines
		{"text\x00TODO", re("TODO", false, false), false},
		{long, re("needle", false, false), true},
		{"", re("x", false, false), false},
	} {
		got, err := contentMatches(context.Background(), strings.NewReader(c.content), c.re)
		if err != nil || got != c.want {
			t.Errorf("%q, %v: %v, %v", truncateMiddle(c.content, 30), c.re, got, err)
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	many := strings.Repeat("no\n", 1000)
	if got, err := contentMatches(ctx, strings.NewReader(many), re("x", false, false)); got || !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled: %v, %v", got, err)
	}
	if _, err := contentMatches(context.Background(), failingReader{}, re("x", false, false)); err == nil {
		t.Error("a read error is no error")
	}
}

// failingReader fails every read.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) { return 0, errors.New("i/o error") }

// findTree makes the tree the walk tests search, below a new directory, and returns it.
//
//	a.go  b.txt (TODO)  bin.dat (TODO, binary)  link.go → a.go  loop → .
//	.hidden.go  .hdir/x.go  sub/c.go (TODO)  sub/deep/d.go  mnt/m.go
func findTree(t *testing.T) string {
	t.Helper()
	root := realDir(t, t.TempDir())
	mkdirs(t, root, ".hdir", "sub/deep", "mnt")
	writeFiles(t, root, "package a\n// TODO in a link's target\n", "a.go")
	writeFiles(t, root, "note: TODO\n", "b.txt")
	writeFiles(t, root, "TODO\x00binary", "bin.dat")
	writeFiles(t, root, "x", ".hidden.go")
	writeFiles(t, filepath.Join(root, ".hdir"), "x", "x.go")
	writeFiles(t, filepath.Join(root, "sub"), "// TODO\n", "c.go")
	writeFiles(t, filepath.Join(root, "sub", "deep"), "x", "d.go")
	writeFiles(t, filepath.Join(root, "mnt"), "TODO", "m.go")
	for link, target := range map[string]string{"link.go": "a.go", "loop": "."} {
		if err := os.Symlink(target, filepath.Join(root, link)); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// collectFind runs the search of spec on the walk and returns the results, relative to the
// root, and the counts.
func collectFind(t *testing.T, spec findSpec) ([]string, *findCounts, error) {
	t.Helper()
	fm, err := spec.compile()
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	counts := &findCounts{}
	err = walkFind(context.Background(), spec, fm, func(it foundItem) bool {
		rel, _ := filepath.Rel(spec.root, it.path)
		got = append(got, rel)
		if st, err := statx(filepath.Dir(it.path), true); err != nil || statxKey(st) != it.dir {
			t.Errorf("%s: folder %+v, is %+v (%v)", rel, it.dir, st, err)
		}
		return true
	}, counts)
	slices.Sort(got)
	return got, counts, err
}

func TestWalkFind(t *testing.T) {
	root := findTree(t)
	fakeMountPoints(t, filepath.Join(root, "mnt"))
	for _, c := range []struct {
		name string
		spec findSpec
		want []string
	}{
		{"by name: links not followed, hidden and other mounts left out", findSpec{name: "*.go"}, []string{"a.go", "link.go", "sub/c.go", "sub/deep/d.go"}},
		{"everything", findSpec{}, []string{"a.go", "b.txt", "bin.dat", "link.go", "loop", "mnt", "sub", "sub/c.go", "sub/deep", "sub/deep/d.go"}},
		{"hidden", findSpec{name: ".go", hidden: true}, []string{".hdir/x.go", ".hidden.go", "a.go", "link.go", "sub/c.go", "sub/deep/d.go"}},
		{"depth 1", findSpec{name: "*.go", maxDepth: 1}, []string{"a.go", "link.go"}},
		{"depth 2", findSpec{name: "*.go", maxDepth: 2}, []string{"a.go", "link.go", "sub/c.go"}},
		{"other filesystems", findSpec{name: "*.go", otherFS: true}, []string{"a.go", "link.go", "mnt/m.go", "sub/c.go", "sub/deep/d.go"}},
		{"content: links and binaries never read", findSpec{content: "todo"}, []string{"a.go", "b.txt", "sub/c.go"}},
		{"content and name", findSpec{name: "*.go", content: "TODO", contentCase: true}, []string{"a.go", "sub/c.go"}},
		{"content regex", findSpec{content: `^note: \w+$`, contentRegex: true}, []string{"b.txt"}},
		{"case", findSpec{name: "A.GO", nameCase: true}, nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			c.spec.root = root
			got, counts, err := collectFind(t, c.spec)
			if err != nil || !slices.Equal(got, c.want) {
				t.Fatalf("got %q, %v; want %q", got, err, c.want)
			}
			if counts.unreadable.Load() != 0 {
				t.Errorf("unreadable: %v", counts.problem())
			}
		})
	}
}

// A folder that cannot be read is one entry that could not be searched; the rest is.
func TestWalkFindUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads every folder")
	}
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "locked", "open")
	writeFiles(t, filepath.Join(root, "locked"), "x", "a.go")
	writeFiles(t, filepath.Join(root, "open"), "x", "b.go")
	if err := os.Chmod(filepath.Join(root, "locked"), 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "locked"), 0o755) })
	got, counts, err := collectFind(t, findSpec{root: root, name: "*.go"})
	if err != nil || !slices.Equal(got, []string{"open/b.go"}) {
		t.Fatalf("got %q, %v", got, err)
	}
	if p := counts.problem(); p == nil || !strings.Contains(p.Error(), "locked") {
		t.Errorf("problem %v", p)
	}
	if _, _, err := collectFind(t, findSpec{root: filepath.Join(root, "gone")}); err == nil {
		t.Error("a folder that is not there searched")
	}
}

// Deeper than fdDepth, the walk still finds everything, with the folders above reopened.
func TestWalkFindDeep(t *testing.T) {
	root := realDir(t, t.TempDir())
	deep := root
	for range fdDepth + 5 {
		deep = filepath.Join(deep, "d")
	}
	if err := os.MkdirAll(deep, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, deep, "x", "bottom.go")
	writeFiles(t, root, "x", "top.go")
	got, _, err := collectFind(t, findSpec{root: root, name: "*.go"})
	if err != nil || len(got) != 2 || got[1] != "top.go" || !strings.HasSuffix(got[0], "/bottom.go") {
		t.Fatalf("got %q, %v", got, err)
	}
}

// A cancelled walk stops; one whose emit says stop ends without an error.
func TestWalkFindStops(t *testing.T) {
	root := findTree(t)
	fm, _ := findSpec{root: root}.compile()
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	err := walkFind(ctx, findSpec{root: root}, fm, func(foundItem) bool {
		n++
		cancel()
		return true
	}, &findCounts{})
	if !errors.Is(err, context.Canceled) || n != 1 {
		t.Fatalf("cancelled: %d results, %v", n, err)
	}
	n = 0
	err = walkFind(context.Background(), findSpec{root: root}, fm, func(foundItem) bool {
		n++
		return n < 3
	}, &findCounts{})
	if err != nil || n != 3 {
		t.Fatalf("stopped: %d results, %v", n, err)
	}
}

// toolStub is fd or rg as a test plays it: the argv it was started with, and its output.
type toolStub struct {
	mu    sync.Mutex
	argv  [][]string
	out   string
	err   error         // What wait returns
	block chan struct{} // If set, the output ends only once it is closed or ctx is cancelled
}

// stubTools makes fd and rg look installed and play stub.
func stubTools(t *testing.T, stub *toolStub) {
	t.Helper()
	oldLook, oldStart := lookTool, startTool
	lookTool = func(name string) (string, error) {
		if name == "fd" || name == "rg" {
			return "/usr/bin/" + name, nil
		}
		return "", exec.ErrNotFound
	}
	startTool = func(ctx context.Context, argv []string) (toolProc, error) {
		stub.mu.Lock()
		stub.argv = append(stub.argv, slices.Clone(argv))
		stub.mu.Unlock()
		pr, pw := io.Pipe()
		go func() {
			_, _ = io.WriteString(pw, stub.out)
			if stub.block != nil {
				select {
				case <-stub.block:
				case <-ctx.Done():
				}
			}
			pw.Close()
		}()
		return toolProc{out: pr, wait: func() error {
			if ctx.Err() != nil {
				return errors.New("signal: killed")
			}
			return stub.err
		}}, nil
	}
	t.Cleanup(func() { lookTool, startTool = oldLook, oldStart })
}

// The names fd and rg may print: a newline, leading dashes, controls.
var toolNames = []string{"new\nline.go", "-rf.go", "--help.go", "tab\tx.go", "esc\x1b[2J.go"}

func TestFindWithFd(t *testing.T) {
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "sub", ".hid")
	writeFiles(t, filepath.Join(root, "sub"), "x", toolNames...)
	writeFiles(t, filepath.Join(root, ".hid"), "x", "h.go")
	writeFiles(t, root, "x", "other.txt")
	var out strings.Builder
	for _, name := range toolNames {
		out.WriteString(filepath.Join(root, "sub", name) + "\x00")
	}
	out.WriteString(root + "/sub/\x00")                           // A folder, as fd prints it: does not match *.go
	out.WriteString(filepath.Join(root, ".hid", "h.go") + "\x00") // Hidden, not asked for
	out.WriteString(filepath.Join(root, "other.txt") + "\x00")    // Does not match
	out.WriteString("/etc/passwd.go\x00")                         // Outside the folder
	out.WriteString("sub/-rf.go\x00")                             // Not absolute
	out.WriteString(root + "\x00")                                // The folder itself
	out.WriteString(filepath.Join(root, "gone", "x.go") + "\x00") // Its folder is not there
	out.WriteString(filepath.Join(root, "sub", "cut.go"))         // Cut short: no NUL
	stub := &toolStub{out: out.String()}
	stubTools(t, stub)

	spec := findSpec{root: root, name: "*.go", maxDepth: 3}
	fm, _ := spec.compile()
	var got []string
	engine, err := runFind(context.Background(), spec, fm, func(it foundItem) bool {
		got = append(got, it.path)
		return true
	}, &findCounts{})
	if err != nil || engine != engineFd {
		t.Fatalf("engine %s, %v", engine, err)
	}
	var want []string
	for _, name := range toolNames {
		want = append(want, filepath.Join(root, "sub", name))
	}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q\nwant %q", got, want)
	}
	argv := stub.argv[0]
	if argv[0] != "/usr/bin/fd" || !slices.Contains(argv, "--print0") || !slices.Contains(argv, "--one-file-system") ||
		!slices.Contains(argv, "--glob") || !slices.Contains(argv, "--ignore-case") || !slices.Contains(argv, "--no-ignore") ||
		!slices.Contains(argv, "--max-depth=3") || slices.Contains(argv, "--hidden") || slices.ContainsFunc(argv, func(a string) bool { return a == "-L" || a == "--follow" }) {
		t.Errorf("argv %q", argv)
	}
	if tail := argv[len(argv)-3:]; !slices.Equal(tail, []string{"--", "*.go", root}) {
		t.Errorf("argv ends %q", tail)
	}

	// A pattern with a dash first, a part of a name, every filesystem and hidden files.
	stub.argv = nil
	spec = findSpec{root: root, name: "-rf", hidden: true, otherFS: true}
	fm, _ = spec.compile()
	got = nil
	if _, err := runFind(context.Background(), spec, fm, func(it foundItem) bool { got = append(got, it.path); return true }, &findCounts{}); err != nil {
		t.Fatal(err)
	}
	argv = stub.argv[0]
	if !slices.Contains(argv, "--fixed-strings") || !slices.Contains(argv, "--hidden") || slices.Contains(argv, "--one-file-system") ||
		!slices.Equal(argv[len(argv)-3:], []string{"--", "-rf", root}) {
		t.Errorf("argv %q", argv)
	}
	if !slices.Equal(got, []string{filepath.Join(root, "sub", "-rf.go")}) {
		t.Errorf("got %q", got)
	}
}

func TestFindWithRg(t *testing.T) {
	root := realDir(t, t.TempDir())
	writeFiles(t, root, "TODO", "-e.txt", "a.go")
	stub := &toolStub{out: filepath.Join(root, "-e.txt") + "\x00" + filepath.Join(root, "a.go") + "\x00"}
	stubTools(t, stub)
	spec := findSpec{root: root, content: "-TODO", name: "*.txt"}
	fm, _ := spec.compile()
	var got []string
	counts := &findCounts{}
	engine, err := runFind(context.Background(), spec, fm, func(it foundItem) bool { got = append(got, it.path); return true }, counts)
	if err != nil || engine != engineRg || !slices.Equal(got, []string{filepath.Join(root, "-e.txt")}) {
		t.Fatalf("engine %s, %v: %q", engine, err, got)
	}
	argv := stub.argv[0]
	for _, a := range []string{"--files-with-matches", "--null", "--no-config", "--no-ignore", "--no-follow", "--fixed-strings", "--ignore-case", "--iglob=*.txt", "--one-file-system"} {
		if !slices.Contains(argv, a) {
			t.Errorf("no %s in %q", a, argv)
		}
	}
	if !slices.Equal(argv[len(argv)-3:], []string{"--regexp=-TODO", "--", root}) {
		t.Errorf("argv ends %q", argv[len(argv)-3:])
	}

	// rg's exit status 1 is "nothing found"; anything else is reported.
	exit1 := exec.Command("sh", "-c", "exit 1").Run()
	stub.out, stub.err = "", exit1
	if _, err := runFind(context.Background(), spec, fm, func(foundItem) bool { return true }, counts); err != nil || counts.problem() != nil {
		t.Errorf("nothing found: %v, %v", err, counts.problem())
	}
	stub.err = errors.New("exit status 2: regex parse error")
	if _, err := runFind(context.Background(), spec, fm, func(foundItem) bool { return true }, counts); err != nil || counts.problem() == nil {
		t.Errorf("failed: %v, %v", err, counts.problem())
	}

	// A glob that rg reads otherwise, or a regular expression, is checked by Twin alone.
	for _, s := range []findSpec{{name: "{a,b}.txt"}, {name: "x", nameRegex: true}, {name: "!x"}} {
		if g, ok := rgGlob(s); ok {
			t.Errorf("%+v: glob %q", s, g)
		}
	}
}

// A program that cannot start gives way to the walk; a cancel kills it and stops the search.
func TestFindToolFailsOrCancels(t *testing.T) {
	root := realDir(t, t.TempDir())
	writeFiles(t, root, "x", "a.go")
	stubTools(t, &toolStub{})
	startTool = func(context.Context, []string) (toolProc, error) { return toolProc{}, exec.ErrNotFound }
	spec := findSpec{root: root, name: "*.go"}
	fm, _ := spec.compile()
	var got []string
	engine, err := runFind(context.Background(), spec, fm, func(it foundItem) bool { got = append(got, it.path); return true }, &findCounts{})
	if err != nil || engine != engineWalk || len(got) != 1 {
		t.Fatalf("engine %s, %v, %q", engine, err, got)
	}

	block := make(chan struct{})
	defer close(block)
	stubTools(t, &toolStub{out: filepath.Join(root, "a.go") + "\x00", block: block})
	ctx, cancel := context.WithCancel(context.Background())
	_, err = runFind(ctx, spec, fm, func(foundItem) bool { cancel(); return true }, &findCounts{})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled: %v", err)
	}
}

// With fd and rg installed, they find what the walk finds. Skipped without them; CI may
// have neither.
func TestFindRealToolsAgreeWithTheWalk(t *testing.T) {
	old := lookTool
	lookTool = exec.LookPath
	t.Cleanup(func() { lookTool = old })
	real := findTree(t)
	root := filepath.Join(t.TempDir(), "link") // Searched through a symlink, as a pane may be
	if err := os.Symlink(real, root); err != nil {
		t.Fatal(err)
	}
	ran := 0
	for _, spec := range []findSpec{
		{name: "*.go"}, {}, {name: ".go", hidden: true}, {name: "*.go", maxDepth: 1}, {name: "*.go", maxDepth: 2},
		{name: "^[a-c]", nameRegex: true}, {name: "A.GO", nameCase: true},
		{content: "todo"}, {name: "*.go", content: "TODO", contentCase: true}, {content: `^note: \w+$`, contentRegex: true},
	} {
		spec.root = root
		want, _, err := collectFind(t, spec)
		if err != nil {
			t.Fatal(err)
		}
		fm, _ := spec.compile()
		var got []string
		counts := &findCounts{}
		engine, err := runFind(context.Background(), spec, fm, func(it foundItem) bool {
			rel, _ := filepath.Rel(root, it.path)
			got = append(got, rel)
			return true
		}, counts)
		if engine == engineWalk {
			t.Logf("%+v: not installed here", spec) // fd for names, rg for content
			continue
		}
		ran++
		slices.Sort(got)
		if err != nil || counts.problem() != nil || !slices.Equal(got, want) {
			t.Errorf("%s, %+v: got %q (%v, %v), the walk %q", engine, spec, got, err, counts.problem(), want)
		}
	}
	if ran == 0 {
		t.Skip("neither fd nor rg is installed")
	}
}

// takeAll runs take on the paths, as fd printed them, for a search of spec.
func takeAll(t *testing.T, spec findSpec, paths ...string) []foundItem {
	t.Helper()
	fm, err := spec.compile()
	if err != nil {
		t.Fatal(err)
	}
	folders, err := newFolderResolver(spec.root)
	if err != nil {
		t.Fatal(err)
	}
	defer folders.close()
	out := findOutput{spec: spec, fm: fm, folders: folders, dirs: make(map[string]fileKey)}
	var got []foundItem
	for _, p := range paths {
		if it, ok := out.take(p); ok {
			got = append(got, it)
		}
	}
	return got
}

// A result whose folder is a symlink by the time it is taken is dropped: never a folder
// outside the tree recorded as the one found.
func TestFindOutputRefusesAFolderSwappedForALink(t *testing.T) {
	root, outside := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, outside, "secret", "x.go")
	mkdirs(t, root, "b/c")
	writeFiles(t, filepath.Join(root, "b", "c"), "x", "x.go")
	if err := os.Symlink(outside, filepath.Join(root, "a")); err != nil {
		t.Fatal(err)
	}
	spec := findSpec{root: root, name: "*.go"}
	got := takeAll(t, spec, filepath.Join(root, "a", "x.go"), filepath.Join(root, "b", "c", "x.go"))
	st, _ := statx(filepath.Join(root, "b", "c"), false)
	if len(got) != 1 || got[0].path != filepath.Join(root, "b", "c", "x.go") || got[0].dir != statxKey(st) {
		t.Fatalf("got %+v", got)
	}
	// A folder above swapped too.
	if err := os.Rename(filepath.Join(root, "b"), filepath.Join(root, "b.real")); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, outside, "c")
	writeFiles(t, filepath.Join(outside, "c"), "secret", "x.go")
	if err := os.Symlink(outside, filepath.Join(root, "b")); err != nil {
		t.Fatal(err)
	}
	if got := takeAll(t, spec, filepath.Join(root, "b", "c", "x.go")); len(got) != 0 {
		t.Fatalf("took %+v", got)
	}
}

// fd and rg enter a bind mount of the same filesystem; take refuses it unless asked.
func TestFindOutputRefusesAnotherMount(t *testing.T) {
	root := realDir(t, t.TempDir())
	mkdirs(t, root, "bind", "own")
	writeFiles(t, filepath.Join(root, "bind"), "x", "x.go")
	writeFiles(t, filepath.Join(root, "own"), "x", "y.go")
	fakeMountPoints(t, filepath.Join(root, "bind"))
	paths := []string{filepath.Join(root, "bind", "x.go"), filepath.Join(root, "own", "y.go")}
	if got := takeAll(t, findSpec{root: root, name: "*.go"}, paths...); len(got) != 1 || got[0].path != paths[1] {
		t.Fatalf("got %+v", got)
	}
	if got := takeAll(t, findSpec{root: root, name: "*.go", otherFS: true}, paths...); len(got) != 2 {
		t.Fatalf("other filesystems: got %+v", got)
	}
}

// While a folder flips between itself and a link out of the tree, nothing outside is ever
// taken from the programs' output, nor listed by the panel.
func TestFindFolderFlipperNeverLeadsOutside(t *testing.T) {
	root, outside := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	mkdirs(t, root, "a")
	writeFiles(t, filepath.Join(root, "a"), "inside", "x.go")
	writeFiles(t, outside, "outside", "x.go")
	if err := os.Symlink(outside, filepath.Join(root, "b")); err != nil {
		t.Fatal(err)
	}
	inside, _ := statx(filepath.Join(root, "a"), false)
	outsideFile, _ := statx(filepath.Join(outside, "x.go"), false)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { // Swaps a and b, the folder and the link, as fast as it can
		defer wg.Done()
		for {
			select {
			case <-stop:
				return
			default:
				_ = unix.Renameat2(unix.AT_FDCWD, filepath.Join(root, "a"), unix.AT_FDCWD, filepath.Join(root, "b"), unix.RENAME_EXCHANGE)
			}
		}
	}()
	spec := findSpec{root: root, name: "*.go"}
	fm, _ := spec.compile()
	s := newSearch(spec, fm, "")
	s.add([]foundItem{{path: filepath.Join(root, "a", "x.go"), dir: statxKey(inside)}})
	for range 300 {
		for _, it := range takeAll(t, spec, filepath.Join(root, "a", "x.go"), filepath.Join(root, "b", "x.go")) {
			if it.dir != statxKey(inside) {
				t.Errorf("took %s in %+v, not the folder of the tree", it.path, it.dir)
			}
		}
		s.mu.Lock()
		if _, ok := s.index[filepath.Join(root, "a", "x.go")]; !ok {
			s.index[filepath.Join(root, "a", "x.go")] = statxKey(inside)
			s.found = append(s.found, foundItem{path: filepath.Join(root, "a", "x.go"), dir: statxKey(inside)})
		}
		s.mu.Unlock()
		files, _ := s.List(s.top)
		for _, f := range files {
			if f.ID.same(statxID(outsideFile)) {
				t.Fatalf("listed the file outside: %+v", f)
			}
		}
	}
	close(stop)
	wg.Wait()
}

// A folder searched through a symlink: fd prints the paths under it as given.
func TestFindThroughALinkedRoot(t *testing.T) {
	real := realDir(t, t.TempDir())
	mkdirs(t, real, "sub")
	writeFiles(t, filepath.Join(real, "sub"), "x", "a.go")
	root := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(real, root); err != nil {
		t.Fatal(err)
	}
	stub := &toolStub{out: filepath.Join(root, "sub", "a.go") + "\x00"}
	stubTools(t, stub)
	spec := findSpec{root: root, name: "*.go"}
	fm, _ := spec.compile()
	var got []string
	if _, err := runFind(context.Background(), spec, fm, func(it foundItem) bool { got = append(got, it.path); return true }, &findCounts{}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(got, []string{filepath.Join(root, "sub", "a.go")}) {
		t.Fatalf("got %q", got)
	}
	if slices.Contains(stub.argv[0], "--absolute-path") {
		t.Errorf("argv %q", stub.argv[0])
	}
}
