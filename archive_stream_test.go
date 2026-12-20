package main

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
)

// countDecoders counts the decoders made from now on (each a reading of a compressed
// stream from its start); wrap, if not nil, wraps each.
func countDecoders(t *testing.T, wrap func(io.ReadCloser) io.ReadCloser) *int {
	t.Helper()
	old := decompressor
	t.Cleanup(func() { decompressor = old })
	n := new(int)
	decompressor = func(c compression, r io.Reader) (io.ReadCloser, error) {
		*n++
		d, err := old(c, r)
		if err == nil && wrap != nil {
			d = wrap(d)
		}
		return d, err
	}
	return n
}

// recorder is a progress that keeps what it was told, and calls on, if set, at each
// addBytes with the bytes so far.
type recorder struct {
	mu           sync.Mutex
	total, bytes int64
	names        []string
	on           func(bytes int64)
	onName       func(name string)
}

func (r *recorder) start(total, _ int64) { r.mu.Lock(); r.total = total; r.mu.Unlock() }
func (r *recorder) current(name string) {
	r.mu.Lock()
	r.names = append(r.names, name)
	on := r.onName
	r.mu.Unlock()
	if on != nil {
		on(name)
	}
}
func (r *recorder) addBytes(n int64) {
	r.mu.Lock()
	r.bytes += n
	b, on := r.bytes, r.on
	r.mu.Unlock()
	if on != nil {
		on(b)
	}
}
func (r *recorder) addFiles(int64)                 {}
func (r *recorder) wait(ctx context.Context) error { return ctx.Err() }

// manyMembers is a tree of folders with count files each, as tar writes one: each folder's
// entries together. It returns the members and what each file holds, by path.
func manyMembers(count int) ([]tm, map[string]string) {
	var members []tm
	want := map[string]string{}
	for _, d := range []string{"d1", "d1/sub", "d2", "d3"} {
		members = append(members, tm{name: d + "/", typ: tar.TypeDir, mode: 0o755})
		for i := range count {
			name := fmt.Sprintf("%s/f%03d", d, i)
			body := strings.Repeat(fmt.Sprintf("%s ", name), i+1)
			members = append(members, tm{name: name, body: body})
			want[name] = body
		}
	}
	members = append(members, tm{name: "top", body: "top body"}, tm{name: "ln", typ: tar.TypeSymlink, link: "top"})
	want["top"] = "top body"
	return members, want
}

// topItems is every entry at the top of s as clean items, in reverse order.
func topItems(t *testing.T, s Source) []transferItem {
	t.Helper()
	files, err := s.List("/")
	if err != nil {
		t.Fatal(err)
	}
	var items []transferItem
	for _, f := range files {
		items = append(items, cleanItem(f))
	}
	slices.Reverse(items)
	return items
}

// itemsAt are the clean items of the members ps of s, in that order.
func itemsAt(t *testing.T, s *archiveSource, ps ...string) []transferItem {
	t.Helper()
	var items []transferItem
	for _, p := range ps {
		dir, name := filepath.Split(p)
		files, err := s.List(strings.TrimSuffix(dir, "/"))
		if dir == "/" {
			files, err = s.List("/")
		}
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(files, func(f file) bool { return f.Name == name })
		if i < 0 {
			t.Fatalf("%s not listed", p)
		}
		items = append(items, cleanItem(files[i]))
	}
	return items
}

// assertFiles checks every file of want is in dst with its content.
func assertFiles(t *testing.T, dst string, want map[string]string) {
	t.Helper()
	for name, body := range want {
		if got := readFile(t, filepath.Join(dst, name)); got != body {
			t.Errorf("%s: %.40q, want %.40q", name, got, body)
		}
	}
}

// Copying a whole compressed tar out reads its stream once, in whatever order the items
// come, and the progress ends at its total.
func TestExtractReadsTheStreamOnce(t *testing.T) {
	members, want := manyMembers(50)
	for _, comp := range []compression{gzipped, zstded, uncompressed} {
		t.Run(fmt.Sprint(comp), func(t *testing.T) {
			s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar", tarBytes(t, comp, members...)))
			opened := countDecoders(t, nil)
			dst := t.TempDir()
			prog := &recorder{}
			if _, err := importBatch(context.Background(), topItems(t, s), s, dst, fileID{}, copyOptions{}, prog); err != nil {
				t.Fatal(err)
			}
			if comp != uncompressed && *opened != 1 {
				t.Errorf("the stream was opened %d times", *opened)
			}
			if comp == uncompressed && *opened != 0 {
				t.Errorf("a plain tar was unpacked %d times", *opened)
			}
			assertFiles(t, dst, want)
			if target, err := os.Readlink(filepath.Join(dst, "ln")); err != nil || target != "top" {
				t.Errorf("ln: %q, %v", target, err)
			}
			if prog.bytes != prog.total {
				t.Errorf("progress at %d of %d", prog.bytes, prog.total)
			}
			assertNoTemp(t, dst)
		})
	}
}

// The tars of testdata compressed with xz and bzip2 are read once too.
func TestExtractXzAndBzip2Once(t *testing.T) {
	for _, name := range []string{"small.tar.xz", "small.tar.bz2"} {
		s := readArchiveAt(t, filepath.Join("testdata", "archives", name))
		want := map[string]string{"proj/src/main.go": member(t, s, "/proj/src/main.go"), "proj/readme.txt": member(t, s, "/proj/readme.txt")}
		opened := countDecoders(t, nil)
		dst := t.TempDir()
		if _, err := importBatch(context.Background(), topItems(t, s), s, dst, fileID{}, copyOptions{}, noProgress{}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if *opened != 1 {
			t.Errorf("%s: opened %d times", name, *opened)
		}
		assertFiles(t, dst, want)
	}
}

// A few members chosen in another order than the stream's are read in one pass, and the
// members skipped over count in the progress, with a label while it takes long.
func TestExtractSelectionInAnotherOrder(t *testing.T) {
	big := strings.Repeat("x", 3*skipChunk)
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar.gz", tarBytes(t, gzipped,
		tm{name: "a", body: "alpha"}, tm{name: "filler", body: big}, tm{name: "m", body: "middle"},
		tm{name: "filler2", body: big}, tm{name: "z", body: "zulu"})))
	opened := countDecoders(t, nil)
	dst := t.TempDir()
	prog := &recorder{}
	if _, err := importBatch(context.Background(), itemsAt(t, s, "/z", "/a", "/m"), s, dst, fileID{}, copyOptions{}, prog); err != nil {
		t.Fatal(err)
	}
	if *opened != 1 {
		t.Errorf("opened %d times", *opened)
	}
	assertFiles(t, dst, map[string]string{"a": "alpha", "m": "middle", "z": "zulu"})
	if got := entries(t, dst); len(got) != 3 {
		t.Errorf("copied %q", got)
	}
	if prog.bytes != prog.total || prog.total < 2*int64(len(big)) {
		t.Errorf("progress at %d of %d", prog.bytes, prog.total)
	}
	if !slices.Contains(prog.names, "z (unpacking up to it)") {
		t.Errorf("no label for the skip: %q", prog.names)
	}
}

// A hard link is copied as a file with its target's data, through the stream, which
// starts over for it.
func TestExtractHardLinks(t *testing.T) {
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar.zst", tarBytes(t, zstded,
		tm{name: "a", body: "alpha"}, tm{name: "d/", typ: tar.TypeDir, mode: 0o755}, tm{name: "d/h", typ: tar.TypeLink, link: "a"},
		tm{name: "b", body: "bravo"}, tm{name: "h2", typ: tar.TypeLink, link: "b"})))
	opened := countDecoders(t, nil)
	dst := t.TempDir()
	if _, err := importBatch(context.Background(), topItems(t, s), s, dst, fileID{}, copyOptions{}, noProgress{}); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, dst, map[string]string{"a": "alpha", "d/h": "alpha", "b": "bravo", "h2": "bravo"})
	if *opened > 3 {
		t.Errorf("opened %d times", *opened)
	}
	for _, name := range []string{"d/h", "h2"} {
		if st, err := os.Lstat(filepath.Join(dst, name)); err != nil || !st.Mode().IsRegular() {
			t.Errorf("%s: %v, %v", name, st, err)
		}
	}
}

// A cancel while the stream skips, or while it reads a member, stops the batch with no
// temporary file left; what was copied stays.
func TestExtractCancelMidStream(t *testing.T) {
	big := strings.Repeat("y", 3*skipChunk)
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar.gz", tarBytes(t, gzipped,
		tm{name: "a", body: "alpha"}, tm{name: "filler", body: big}, tm{name: "b", body: big}, tm{name: "c", body: "c"})))
	for _, at := range []string{"skip", "member"} {
		t.Run(at, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			dst := t.TempDir()
			prog := &recorder{}
			items := itemsAt(t, s, "/a", "/b", "/c")
			if at == "skip" {
				prog.on = func(n int64) {
					if n > 2*skipChunk { // Inside the filler
						cancel()
					}
				}
			} else {
				prog.onName = func(name string) {
					if name == "b" {
						prog.on = func(n int64) {
							if n > int64(len(big))+copyChunk {
								cancel()
							}
						}
					}
				}
			}
			_, err := importBatch(ctx, items, s, dst, fileID{}, copyOptions{}, prog)
			if !isCancel(err) || !strings.Contains(err.Error(), "2 of 3 items not done") {
				t.Fatalf("error %v", err)
			}
			if got := entries(t, dst); !slices.Equal(got, []string{"a -rw-r--r--"}) {
				t.Errorf("left %q", got)
			}
		})
	}
}

// failAfter is a decoder that fails once n bytes of it are read.
type failAfter struct {
	r io.ReadCloser
	n int64
}

func (f *failAfter) Read(p []byte) (int, error) {
	if f.n <= 0 {
		return 0, errors.New("gzip: invalid checksum")
	}
	if int64(len(p)) > f.n {
		p = p[:f.n]
	}
	n, err := f.r.Read(p)
	f.n -= int64(n)
	return n, err
}

func (f *failAfter) Close() error { return f.r.Close() }

// A stream damaged halfway: the members before the damage are copied, every one after it
// is reported, without unpacking the archive again for each.
func TestExtractDamagedHalfway(t *testing.T) {
	var members []tm
	for i := range 10 {
		members = append(members, tm{name: fmt.Sprintf("f%d", i), body: strings.Repeat("z", 2000)})
	}
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar.gz", tarBytes(t, gzipped, members...)))
	mid := s.idx.lookup("/f5").at.off + 100 // Inside f5
	opened := countDecoders(t, func(d io.ReadCloser) io.ReadCloser { return &failAfter{r: d, n: mid} })
	dst := t.TempDir()
	_, err := importBatch(context.Background(), topItems(t, s), s, dst, fileID{}, copyOptions{}, noProgress{})
	if err == nil {
		t.Fatal("no error")
	}
	for i := range 10 {
		_, serr := os.Lstat(filepath.Join(dst, fmt.Sprintf("f%d", i)))
		if copied := serr == nil; copied != (i < 5) {
			t.Errorf("f%d copied: %v", i, copied)
		}
		if i >= 5 && !strings.Contains(err.Error(), fmt.Sprintf("f%d", i)) {
			t.Errorf("f%d not reported: %v", i, err)
		}
	}
	if !strings.Contains(err.Error(), "invalid checksum") {
		t.Errorf("error %v", err)
	}
	if *opened != 1 {
		t.Errorf("opened %d times", *opened)
	}
	assertNoTemp(t, dst)
}

// The conflict decisions hold through the stream: overwrite, rename, if older, skip.
func TestExtractConflicts(t *testing.T) {
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar.gz", tarBytes(t, gzipped,
		tm{name: "a", body: "new a"}, tm{name: "b", body: "new b"}, tm{name: "r", body: "new r"},
		tm{name: "young", body: "new young"}, tm{name: "skip", body: "new skip"})))
	dst := t.TempDir()
	writeFiles(t, dst, "old", "a", "b", "r", "young", "skip")
	setTime(t, filepath.Join(dst, "young"), memberTime.Add(1e12))
	files, _ := s.List("/")
	plan := planBatch(s, files, dst)
	if len(plan.conflicts) != 5 {
		t.Fatalf("plan %+v", plan)
	}
	by := map[string]fileConflict{}
	for _, c := range plan.conflicts {
		by[c.Source.Name] = c
	}
	young := by["young"].overwrite()
	young.ifOlder = true
	items := []transferItem{renamedItem(by["r"].Source, "r (1)"), young, by["b"].overwrite(), by["a"].overwrite()}
	writeFiles(t, dst, "changed b", "b") // Not what the plan saw: kept
	opened := countDecoders(t, nil)
	_, err := importBatch(context.Background(), items, s, dst, fileID{}, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "b at the destination changed since") || !strings.Contains(err.Error(), "young at the destination is no longer older") {
		t.Fatalf("error %v", err)
	}
	assertFiles(t, dst, map[string]string{"a": "new a", "b": "changed b", "r": "old", "r (1)": "new r", "young": "old", "skip": "old"})
	if *opened != 1 {
		t.Errorf("opened %d times", *opened)
	}
	assertNoTemp(t, dst)
}

// An archive replaced in the middle of a copy out: the members after it are refused.
func TestExtractArchiveReplacedMidway(t *testing.T) {
	dir := t.TempDir()
	body := tarBytes(t, gzipped, tm{name: "a", body: "alpha"}, tm{name: "b", body: "bravo"}, tm{name: "c", body: "charlie"})
	p := writeArchive(t, dir, "a.tar.gz", body)
	s := readArchiveAt(t, p)
	dst := t.TempDir()
	prog := &recorder{}
	prog.onName = func(name string) {
		if name == "b" {
			if err := os.Remove(p); err != nil {
				t.Error(err)
			}
			writeArchive(t, dir, "a.tar.gz", tarBytes(t, gzipped, tm{name: "a", body: "other"}, tm{name: "b", body: "other"}, tm{name: "c", body: "other"}))
		}
	}
	_, err := importBatch(context.Background(), itemsAt(t, s, "/a", "/b", "/c"), s, dst, fileID{}, copyOptions{}, prog)
	if !errors.Is(err, errArchiveChanged) && (err == nil || !strings.Contains(err.Error(), "the archive changed")) {
		t.Fatalf("error %v", err)
	}
	if got := entries(t, dst); !slices.Equal(got, []string{"a -rw-r--r--"}) {
		t.Errorf("copied %q", got)
	}
	assertFiles(t, dst, map[string]string{"a": "alpha"})
}

// A zip has no stream: its members open alone.
func TestExtractZipOpensEachMember(t *testing.T) {
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.zip", zipBytes(t, zm{name: "a", body: "alpha"}, zm{name: "d/b", body: "bravo"})))
	if s.openStream(context.Background(), noProgress{}) != nil {
		t.Error("a zip has a stream")
	}
	dst := t.TempDir()
	if _, err := importBatch(context.Background(), topItems(t, s), s, dst, fileID{}, copyOptions{}, noProgress{}); err != nil {
		t.Fatal(err)
	}
	assertFiles(t, dst, map[string]string{"a": "alpha", "d/b": "bravo"})
}

// Through the panes: F5 on a folder of an archive copies its tree, and everything at the
// top selected copies the whole archive, each in one pass.
func TestExtractFromThePane(t *testing.T) {
	local, dst := t.TempDir(), t.TempDir()
	members, want := manyMembers(20)
	writeArchive(t, local, "a.tar.gz", tarBytes(t, gzipped, members...))
	m := enterArchive(t, newTestModel(t, local, dst), "a.tar.gz")
	if _, ok := m.leftPane.source.(*archiveSource); !ok {
		t.Fatalf("not entered: %v", m.errLog)
	}
	opened := countDecoders(t, nil)
	m = drive(t, cursorTo(t, m, "d1"), func() tea.Msg { return press(tea.KeyF5) })
	if *opened != 1 {
		t.Errorf("a folder: opened %d times", *opened)
	}
	sub := map[string]string{}
	for k, v := range want {
		if strings.HasPrefix(k, "d1/") {
			sub[k] = v
		}
	}
	assertFiles(t, dst, sub)
	if len(m.errLog) != 0 {
		t.Fatalf("errors: %v", m.errLog)
	}

	dst2 := t.TempDir()
	load := m.rightPane.loadDirectoryCmd(localFS{}, dst2, "")
	m = drive(t, m, func() tea.Msg { return load() })
	*opened = 0
	m = selectAll(m)
	if _, parent := m.leftPane.selected[".."]; parent || len(m.leftPane.selected) != 5 {
		t.Fatalf("selected %v", m.leftPane.selected)
	}
	m = drive(t, m, func() tea.Msg { return press(tea.KeyF5) })
	if *opened != 1 {
		t.Errorf("the whole archive: opened %d times", *opened)
	}
	assertFiles(t, dst2, want)
	if len(m.errLog) != 0 {
		t.Errorf("errors: %v", m.errLog)
	}
	assertNoTemp(t, dst2)
}

// After the stream failed, a member before the failure is read by starting over, one past
// it is refused at once, and a decoder's panic is an error of the member, not of Twin.
func TestExtractStreamAfterAFailure(t *testing.T) {
	var members []tm
	for i := range 6 {
		members = append(members, tm{name: fmt.Sprintf("f%d", i), body: strings.Repeat(fmt.Sprint(i), 3000)})
	}
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar.gz", tarBytes(t, gzipped, members...)))
	mid := s.idx.lookup("/f3").at.off + 10
	opened := countDecoders(t, func(d io.ReadCloser) io.ReadCloser { return &failAfter{r: d, n: mid} })
	st := s.openStream(context.Background(), noProgress{})
	defer func() { _ = st.close() }()
	read := func(p string) (string, error) {
		var b []byte
		err := guardSource("open", func() error {
			r, err := st.open(p, p)
			if err != nil {
				return err
			}
			defer r.Close()
			b, err = io.ReadAll(guardedReader{r})
			return err
		})
		return string(b), err
	}
	if _, err := read("/f4"); err == nil || !strings.Contains(err.Error(), "invalid checksum") {
		t.Fatalf("f4: %v", err)
	}
	if _, err := read("/f5"); err == nil || !strings.Contains(err.Error(), "damaged before its end") {
		t.Errorf("f5: %v", err)
	}
	if *opened != 1 {
		t.Errorf("opened %d times", *opened)
	}
	if got, err := read("/f1"); err != nil || got != strings.Repeat("1", 3000) {
		t.Errorf("f1: %.20q, %v", got, err)
	}
	if *opened != 2 {
		t.Errorf("opened %d times", *opened)
	}

	// A decoder that panics: every member fails, none takes Twin down.
	decompressor = func(compression, io.Reader) (io.ReadCloser, error) { return panickyDecoder{}, nil }
	dst := t.TempDir()
	_, err := importBatch(context.Background(), topItems(t, s), s, dst, fileID{}, copyOptions{}, noProgress{})
	if !errors.Is(err, errImportPanicked) || !strings.Contains(err.Error(), "f5") {
		t.Errorf("error %v", err)
	}
	if got := entries(t, dst); len(got) != 0 {
		t.Errorf("copied %q", got)
	}
}

// An empty member is copied even past the damage: it has no data to get to, and costs
// no skip in the progress.
func TestExtractEmptyMemberAfterDamage(t *testing.T) {
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar.gz", tarBytes(t, gzipped,
		tm{name: "a", body: strings.Repeat("a", 3000)}, tm{name: "b", body: strings.Repeat("b", 3000)}, tm{name: "empty"})))
	mid := s.idx.lookup("/b").at.off + 10
	real := decompressor
	countDecoders(t, func(d io.ReadCloser) io.ReadCloser { return &failAfter{r: d, n: mid} })
	dst := t.TempDir()
	_, err := importBatch(context.Background(), topItems(t, s), s, dst, fileID{}, copyOptions{}, noProgress{})
	if err == nil || !strings.Contains(err.Error(), "b") || strings.Contains(err.Error(), "empty") {
		t.Fatalf("error %v", err)
	}
	assertFiles(t, dst, map[string]string{"a": strings.Repeat("a", 3000), "empty": ""})
	assertNoTemp(t, dst)

	// Whole, the bar ends at its total with the empty member last.
	decompressor = real
	prog := &recorder{}
	if _, err := importBatch(context.Background(), topItems(t, s), s, t.TempDir(), fileID{}, copyOptions{}, prog); err != nil {
		t.Fatal(err)
	}
	if prog.bytes != prog.total {
		t.Errorf("progress at %d of %d", prog.bytes, prog.total)
	}
}

// Hard links to one late member, each a pass from the start: past streamMaxRestarts the
// rest are refused, and each copies on its own.
func TestExtractRestartsBounded(t *testing.T) {
	members := []tm{{name: "d/", typ: tar.TypeDir, mode: 0o755}}
	members = append(members, tm{name: "z/", typ: tar.TypeDir, mode: 0o755}, tm{name: "z/late", body: "late body"})
	for i := range 12 {
		members = append(members, tm{name: fmt.Sprintf("h%02d/", i), typ: tar.TypeDir, mode: 0o755},
			tm{name: fmt.Sprintf("h%02d/x", i), typ: tar.TypeLink, link: "z/late"})
	}
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar.gz", tarBytes(t, gzipped, members...)))
	opened := countDecoders(t, nil)
	dst := t.TempDir()
	_, err := importBatch(context.Background(), topItems(t, s), s, dst, fileID{}, copyOptions{}, noProgress{})
	if *opened != 1+streamMaxRestarts {
		t.Errorf("opened %d times", *opened)
	}
	// 13 files at one place: one pass, streamMaxRestarts more, the rest refused.
	if err == nil || strings.Count(err.Error(), "from its start once more") != 12-streamMaxRestarts {
		t.Fatalf("error %v", err)
	}
	copied := 0
	for i := range 12 {
		if _, err := os.Lstat(filepath.Join(dst, fmt.Sprintf("h%02d/x", i))); err == nil {
			copied++
			assertFiles(t, dst, map[string]string{fmt.Sprintf("h%02d/x", i): "late body"})
		}
	}
	if _, err := os.Lstat(filepath.Join(dst, "z", "late")); err == nil {
		copied++
	}
	if copied != 1+streamMaxRestarts {
		t.Errorf("%d files copied", copied)
	}
	assertNoTemp(t, dst)
	alone := t.TempDir()
	if _, err := importBatch(context.Background(), itemsAt(t, s, "/h11"), s, alone, fileID{}, copyOptions{}, noProgress{}); err != nil {
		t.Errorf("alone: %v", err)
	}
	assertFiles(t, alone, map[string]string{"h11/x": "late body"})
}

// A folder whose files are spread through the stream starts it over, and the progress
// still ends at its total, with verify too.
func TestExtractSpreadFolderProgress(t *testing.T) {
	pad := strings.Repeat("p", 5000)
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar.gz", tarBytes(t, gzipped,
		tm{name: "a/1", body: "a1" + pad}, tm{name: "b/1", body: "b1" + pad}, tm{name: "a/2", body: "a2" + pad}, tm{name: "c", body: "c"})))
	for _, verify := range []bool{false, true} {
		opened := countDecoders(t, nil)
		prog := &recorder{}
		dst := t.TempDir()
		if _, err := importBatch(context.Background(), topItems(t, s), s, dst, fileID{}, copyOptions{verify: verify}, prog); err != nil {
			t.Fatal(err)
		}
		if *opened != 2 {
			t.Errorf("verify %v: opened %d times", verify, *opened)
		}
		if prog.bytes != prog.total || prog.total <= 2*int64(len(pad)) {
			t.Errorf("verify %v: progress at %d of %d", verify, prog.bytes, prog.total)
		}
		assertFiles(t, dst, map[string]string{"a/1": "a1" + pad, "a/2": "a2" + pad, "b/1": "b1" + pad, "c": "c"})
	}
}

// A plain tar replaced in the middle of a copy refuses the members after it too.
func TestExtractPlainTarChanged(t *testing.T) {
	dir := t.TempDir()
	p := writeArchive(t, dir, "a.tar", tarBytes(t, uncompressed, tm{name: "a", body: "alpha"}, tm{name: "b", body: "bravo"}))
	s := readArchiveAt(t, p)
	st := s.openStream(context.Background(), noProgress{})
	defer func() { _ = st.close() }()
	r, err := st.open("/a", "a")
	if err != nil {
		t.Fatal(err)
	}
	r.Close()
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	writeArchive(t, dir, "a.tar", tarBytes(t, uncompressed, tm{name: "a", body: "other"}, tm{name: "b", body: "other"}))
	if _, err := st.open("/b", "b"); !errors.Is(err, errArchiveChanged) {
		t.Errorf("open after the change: %v", err)
	}
}

// A member left open when the next is opened reads no more.
func TestExtractStreamWentOn(t *testing.T) {
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar.gz", tarBytes(t, gzipped, tm{name: "a", body: "alpha"}, tm{name: "b", body: "bravo"})))
	st := s.openStream(context.Background(), noProgress{})
	defer func() { _ = st.close() }()
	first, err := st.open("/a", "a")
	if err != nil {
		t.Fatal(err)
	}
	second, err := st.open("/b", "b")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(first); err == nil || !strings.Contains(err.Error(), "went on to another member") {
		t.Errorf("first: %v", err)
	}
	if b, err := io.ReadAll(second); err != nil || string(b) != "bravo" {
		t.Errorf("second: %q, %v", b, err)
	}
}

// Pause holds the copy inside a skip, and resume lets it end.
func TestExtractPausesInsideASkip(t *testing.T) {
	local, dst := t.TempDir(), t.TempDir()
	filler := strings.Repeat("f", 4*skipChunk)
	s := readArchiveAt(t, writeArchive(t, local, "a.tar.gz", tarBytes(t, gzipped, tm{name: "filler", body: filler}, tm{name: "z", body: "zulu"})))
	r := newJobRunner(t, newTestModel(t, local, dst))
	release, waiting := make(chan struct{}), make(chan int64, 16)
	reached := make(chan struct{})
	var once sync.Once
	var jobID atomic.Int64
	jm := r.m.jobs
	spec := hook(transferJobTo(s, itemsAt(t, s, "/z"), localFS{}, dst, fileID{}, "", false, copyOptions{}), func(p progress) progress {
		return &hooked{progress: p,
			onBytes: func(int64) {
				once.Do(func() {
					close(reached)
					<-release
				})
			},
			onWait: func(total int64) {
				for _, in := range jm.list() {
					if in.id == int(jobID.Load()) && in.state == jobPaused {
						waiting <- total
					}
				}
			},
		}
	})
	j, run := r.m.jobs.add(spec)
	jobID.Store(int64(j.id))
	r.start(run)
	<-reached
	if !r.m.jobs.pause(j.id) {
		t.Fatal("not paused")
	}
	close(release)
	if got := <-waiting; got <= 0 || got >= int64(len(filler)) {
		t.Fatalf("paused at %d bytes, want inside the skip", got)
	}
	if _, err := os.Lstat(filepath.Join(dst, "z")); err == nil {
		t.Fatal("copied while paused")
	}
	r.m.jobs.resume(j.id)
	r.finish()
	if readFile(t, filepath.Join(dst, "z")) != "zulu" {
		t.Error("not copied after resume")
	}
	assertNoTemp(t, dst)
}
