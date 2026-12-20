package main

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"charm.land/lipgloss/v2"
	"golang.org/x/sys/unix"
)

// listingFixture makes a folder with every kind of entry a listing describes, and pad
// plain files more, and returns its path.
func listingFixture(t *testing.T, pad int) string {
	t.Helper()
	dir := t.TempDir()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	writeFiles(t, dir, "data", "plain", ".hidden", "café", "with space", "new\nline", "\xff\xfebad-utf8")
	must(os.Chmod(filepath.Join(dir, "plain"), 0o640))
	writeFiles(t, dir, "#!/bin/sh\n", "exec")
	must(os.Chmod(filepath.Join(dir, "exec"), 0o755))
	writeFiles(t, dir, "", "setuid", "empty")
	must(unix.Chmod(filepath.Join(dir, "setuid"), 0o4755))
	mkdirs(t, dir, "sub", "sticky", "locked")
	must(unix.Chmod(filepath.Join(dir, "sticky"), 0o1777))
	must(os.Chmod(filepath.Join(dir, "locked"), 0o000))
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(dir, "locked"), 0o755) })
	must(os.Link(filepath.Join(dir, "plain"), filepath.Join(dir, "hardlink")))
	must(os.Symlink("plain", filepath.Join(dir, "to-file")))
	must(os.Symlink("sub", filepath.Join(dir, "to-dir")))
	must(os.Symlink(filepath.Join(dir, "sub"), filepath.Join(dir, "to-dir-absolute")))
	must(os.Symlink("gone", filepath.Join(dir, "broken")))
	must(os.Symlink("loop", filepath.Join(dir, "loop")))
	must(os.Symlink("plain/inside", filepath.Join(dir, "through-file")))
	must(os.Symlink("locked/inside", filepath.Join(dir, "into-locked")))
	must(os.Symlink(strings.Repeat("long/", 100)+"target", filepath.Join(dir, "long-target")))
	must(unix.Mkfifo(filepath.Join(dir, "fifo"), 0o600))
	if l, err := net.Listen("unix", filepath.Join(dir, "sock")); err == nil {
		t.Cleanup(func() { _ = l.Close() })
	}
	for i := range pad {
		writeFiles(t, dir, strings.Repeat("x", i%7), fmt.Sprintf("pad-%05d.txt", i))
	}
	return dir
}

// referenceListing is how readDirectory listed a folder before it read by descriptor
// (8.6): os.ReadDir, and a statx, a stat and a readlink by path for each entry. The
// listing of today must describe every entry as it did.
func referenceListing(t *testing.T, dir string) []file {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	var files []file
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		st, err := statx(path, false)
		if err != nil {
			files = append(files, file{Name: entry.Name(), Path: path, Mode: entry.Type(), IsDir: entry.IsDir(), IsSymlink: entry.Type()&fs.ModeSymlink != 0})
			continue
		}
		mode := statxMode(st.Mode)
		isSymlink := mode&fs.ModeSymlink != 0
		isDir, broken := mode.IsDir(), false
		var target, owner string
		if isSymlink {
			info, err := os.Stat(path)
			if err == nil {
				isDir = info.IsDir()
			}
			broken = errors.Is(err, fs.ErrNotExist) || errors.Is(err, unix.ELOOP) || errors.Is(err, unix.ENOTDIR)
			target, _ = os.Readlink(path)
		}
		if st.Mask&unix.STATX_UID != 0 {
			owner = ownerName(st.Uid)
		}
		files = append(files, file{Name: entry.Name(), Path: path, Size: int64(st.Size), Mode: mode,
			ModTime: statxMtime(st), IsDir: isDir, IsSymlink: isSymlink, BrokenLink: broken,
			ID: statxID(st), Owner: owner, LinkTarget: target})
	}
	return files
}

// listWith lists dir with readDirectory, parallel from min entries, with workers workers
// taking chunk entries at a time.
func listWith(t *testing.T, dir string, minimum, workers, chunk int) ([]file, error) {
	t.Helper()
	oldMin, oldWorkers, oldChunk := listParallelMin, listWorkers, listChunkSize
	listParallelMin, listWorkers, listChunkSize = minimum, workers, chunk
	defer func() { listParallelMin, listWorkers, listChunkSize = oldMin, oldWorkers, oldChunk }()
	return readDirectory(dir)
}

// sortedByName is files sorted by name, for comparing listings read in different orders.
func sortedByName(files []file) []file {
	files = slices.Clone(files)
	slices.SortFunc(files, func(a, b file) int { return strings.Compare(a.Name, b.Name) })
	return files
}

// sameListings fails unless got and want describe the same entries, field by field.
func sameListings(t *testing.T, what string, got, want []file) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: %d entries, want %d", what, len(got), len(want))
	}
	for i := range want {
		if !reflect.DeepEqual(got[i], want[i]) {
			t.Fatalf("%s: entry %d is\n%+v\nwant\n%+v", what, i, got[i], want[i])
		}
	}
}

// A listing read by workers is the one read by one goroutine, entry for entry and in the
// same order, and both describe every kind of entry as the listing by path did: the same
// identity (device, inode, birth and change time), mode, size, time, owner, link target,
// folder and broken-link marks. The name and the path are one string, the name its end.
func TestReadDirectoryParallelSameAsSerial(t *testing.T) {
	dir := listingFixture(t, 3000)
	want := referenceListing(t, dir)
	serial, serr := listWith(t, dir, 1<<30, 1, 1024)
	if serr != nil {
		t.Fatal(serr)
	}
	sameListings(t, "serial", sortedByName(serial), want)
	for _, c := range []struct{ minimum, workers, chunk int }{{1, 4, 7}, {1, 8, 1}, {100, 3, 1024}, {2000, 8, 1024}} {
		got, err := listWith(t, dir, c.minimum, c.workers, c.chunk)
		if err != nil {
			t.Fatal(err)
		}
		sameListings(t, fmt.Sprintf("parallel %+v", c), got, serial) // The same order, too
	}
	for _, f := range serial {
		if f.Path != filepath.Join(dir, f.Name) {
			t.Errorf("%q: path %q", f.Name, f.Path)
		}
	}
	kinds := map[string]func(f file) bool{
		"to-dir":       func(f file) bool { return f.IsSymlink && f.IsDir && !f.BrokenLink },
		"broken":       func(f file) bool { return f.IsSymlink && f.BrokenLink && !f.IsDir },
		"loop":         func(f file) bool { return f.BrokenLink },
		"through-file": func(f file) bool { return f.BrokenLink },
		"long-target":  func(f file) bool { return f.LinkTarget == strings.Repeat("long/", 100)+"target" },
		"fifo":         func(f file) bool { return f.Mode&fs.ModeNamedPipe != 0 },
		"setuid":       func(f file) bool { return f.Mode&fs.ModeSetuid != 0 },
		"sticky":       func(f file) bool { return f.IsDir && f.Mode&fs.ModeSticky != 0 },
		"hardlink":     func(f file) bool { return f.ID.known() },
	}
	for _, f := range serial {
		if ok, has := kinds[f.Name]; has && !ok(f) {
			t.Errorf("%s listed as %+v", f.Name, f)
		}
		delete(kinds, f.Name)
	}
	if len(kinds) > 0 {
		t.Errorf("not listed: %v", kinds)
	}
	if os.Geteuid() != 0 {
		for _, f := range serial {
			if f.Name == "into-locked" && f.BrokenLink {
				t.Error("a link into a folder Twin may not look in is marked broken")
			}
		}
	}
}

// An entry gone between getdents and its statx is left out, by the workers too, and the
// others keep their order.
func TestReadDirectoryParallelSkipsVanished(t *testing.T) {
	dir := listingFixture(t, 50)
	fd, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	oldMin, oldWorkers, oldChunk := listParallelMin, listWorkers, listChunkSize
	// One part bigger than the folder: nothing reaches a worker before finish, so the
	// removals below happen between getdents and every statx, as the test means.
	listParallelMin, listWorkers, listChunkSize = 1, 4, 1000
	defer func() { listParallelMin, listWorkers, listChunkSize = oldMin, oldWorkers, oldChunk }()
	l := &dirLister{dirfd: fd, prefix: dir + "/"}
	if err := l.read(); err != nil {
		t.Fatal(err)
	}
	// Names the folder listed and then lost, before and after the workers took them.
	l.add(newListEntry(dir+"/", "gone-a", 0, true))
	if err := os.Remove(filepath.Join(dir, "pad-00007.txt")); err != nil {
		t.Fatal(err)
	}
	l.add(newListEntry(dir+"/", "gone-b", 0, true))
	l.finish(false)
	got, err := assembleListing(dir, l.chunks)
	if err != nil {
		t.Fatal(err)
	}
	sameListings(t, "after removals", sortedByName(got), sortedByName(referenceListing(t, dir)))
	for _, f := range got {
		if strings.HasPrefix(f.Name, "gone-") || f.Name == "pad-00007.txt" {
			t.Errorf("%s is listed", f.Name)
		}
	}
}

// Entries that cannot be looked at are listed by name and type, by the workers as by one
// goroutine, and the error names the first by name and counts the others.
func TestReadDirectoryParallelReportsUnreadable(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root can read any directory")
	}
	dir := filepath.Join(t.TempDir(), "d")
	mkdirs(t, dir, "sub")
	for i := range 40 {
		writeFiles(t, dir, "x", fmt.Sprintf("f%02d", 39-i))
	}
	if err := os.Chmod(dir, 0o444); err != nil { // Its names can be read, but not looked up
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	for _, workers := range []int{1, 4} {
		files, err := listWith(t, dir, 1, workers, 5)
		want := filepath.Join(dir, "f00")
		var pe *fs.PathError
		if !errors.As(err, &pe) || pe.Path != want || !errors.Is(err, fs.ErrPermission) ||
			!strings.HasSuffix(err.Error(), ", and 40 more entries of "+dir) {
			t.Fatalf("workers %d: want the error of %s and 40 more, got %v", workers, want, err)
		}
		if len(files) != 41 {
			t.Fatalf("workers %d: %d entries, want 41 by name", workers, len(files))
		}
		for _, f := range files {
			if f.IsDir != (f.Name == "sub") || f.ID.known() {
				t.Errorf("workers %d: %+v", workers, f)
			}
		}
	}
}

// A getdents that fails halfway, after the workers started, fails the listing: no
// entries, the error, and no worker left running.
func TestReadDirectoryFailsHalfway(t *testing.T) {
	dir := listingFixture(t, 2000)
	old := getdents
	calls := 0
	getdents = func(fd int, buf []byte) (int, error) {
		calls++
		if calls == 3 {
			return 0, unix.EIO
		}
		return old(fd, buf[:4096])
	}
	defer func() { getdents = old }()
	files, err := listWith(t, dir, 10, 4, 8)
	if files != nil || !errors.Is(err, unix.EIO) || !strings.Contains(err.Error(), "readdirent "+dir) {
		t.Fatalf("got %d entries and %v, want none and the error", len(files), err)
	}
}

// A folder put in the place of the one being listed, while it is read, is not taken for
// it: the listing is the folder opened, under that folder's identity, and says the path
// changed. A listing with nothing swapped has the identity of its path, complete.
func TestListingOfSwappedFolderKeepsItsIdentity(t *testing.T) {
	base := t.TempDir()
	dir, aside := filepath.Join(base, "d"), filepath.Join(base, "aside")
	other := filepath.Join(dir, "other") // Taken out of dir, and put in its place
	mkdirs(t, dir, "other")
	writeFiles(t, dir, "x", "a-1", "a-2")
	writeFiles(t, other, "x", "b-1")
	listedID, otherID := localID(dir, true), localID(other, true)

	p := newPane(0, localFS{}, dir)
	msg := p.initialLoadCmd()().(directoryLoadedMsg)
	if !msg.complete || msg.err != nil || !msg.dirID.same(listedID) {
		t.Fatalf("plain listing: complete %v, err %v, dirID %+v want %+v", msg.complete, msg.err, msg.dirID, listedID)
	}

	old := getdents
	swapped := false
	getdents = func(fd int, buf []byte) (int, error) {
		if !swapped { // The folder is open: another takes its path
			swapped = true
			if err := os.Rename(dir, aside); err != nil {
				return 0, err
			}
			if err := os.Rename(filepath.Join(aside, "other"), dir); err != nil {
				return 0, err
			}
		}
		return old(fd, buf)
	}
	defer func() { getdents = old }()
	msg = p.initialLoadCmd()().(directoryLoadedMsg)
	if !swapped {
		t.Fatal("the folder was not swapped")
	}
	if !msg.dirID.same(listedID) || msg.dirID.same(otherID) {
		t.Errorf("dirID %+v, want the folder read %+v, not the one at the path now %+v", msg.dirID, listedID, otherID)
	}
	if msg.complete || msg.err == nil || !strings.Contains(msg.err.Error(), "changed while it was listed") {
		t.Errorf("complete %v, err %v: want the change said", msg.complete, msg.err)
	}
	got := names(msg.files)
	if !strings.Contains(got, "a-1") || strings.Contains(got, "b-1") {
		t.Errorf("listed %q, want the entries of the folder read", got)
	}
}

// A path that is not a folder is refused at once: a file, and a FIFO, which opening for
// reading would block on.
func TestReadDirectoryRefusesNonFolders(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "file")
	if err := unix.Mkfifo(filepath.Join(dir, "fifo"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"file", "fifo"} {
		files, err := readDirectory(filepath.Join(dir, name))
		if files != nil || !errors.Is(err, unix.ENOTDIR) {
			t.Errorf("%s: got %v, %v; want ENOTDIR", name, files, err)
		}
	}
	if _, err := readDirectory(filepath.Join(dir, "missing")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("missing: %v", err)
	}
}

// statxNul hands the kernel only a string that ends in its one NUL.
func TestStatxNulWantsOneNUL(t *testing.T) {
	var st unix.Statx_t
	for _, at := range []string{"", "name", "a\x00b\x00"} {
		if err := statxNul(unix.AT_FDCWD, at, 0, unix.STATX_TYPE, &st); !errors.Is(err, unix.EINVAL) {
			t.Errorf("%q: %v, want EINVAL", at, err)
		}
	}
	if err := statxNul(unix.AT_FDCWD, "/\x00", 0, unix.STATX_TYPE, &st); err != nil || st.Mode&unix.S_IFMT != unix.S_IFDIR {
		t.Errorf("/: %v, mode %o", err, st.Mode)
	}
}

// A sort in parts gives the order of one sort, under every key, either way, with and
// without folders first and natural order, for names that tie in every way but their
// bytes or their path (search results).
func TestSortInPartsSameAsWhole(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	stems := []string{"a", "A", "a1", "A01", "a10", "b", "", ".x", "\xff", "é", "É", "zz9", "img007", "img7"}
	var files []file
	for i := range 3000 {
		name := stems[r.IntN(len(stems))] + stems[r.IntN(len(stems))] + []string{"", ".go", ".GO", ".tar.gz", "."}[r.IntN(5)]
		if name == "" {
			name = "x"
		}
		f := file{Name: name, Path: fmt.Sprintf("/d%d/%s", r.IntN(3), name), Size: int64(r.IntN(4)),
			ModTime: goldenNow().Add(-time.Duration(r.IntN(3)) * time.Hour), IsDir: r.IntN(5) == 0}
		if i%2 == 0 {
			f.Shown = filepath.Join(fmt.Sprint(r.IntN(2)), name)
		}
		files = append(files, f)
	}
	files = append(files, file{Name: "..", Path: "/", IsParent: true, IsDir: true})
	r.Shuffle(len(files), func(i, j int) { files[i], files[j] = files[j], files[i] })
	old := sortPartMin
	defer func() { sortPartMin = old }()
	for _, key := range []sortKey{sortName, sortExt, sortTime, sortSize} {
		for _, spec := range []sortSpec{{key: key}, {key: key, reverse: true}, {key: key, dirsFirst: true, natural: true}, {key: key, reverse: true, natural: true}} {
			sortPartMin = 1 << 30
			whole := sortFiles(files, spec)
			sortPartMin = 100
			parts := sortFilesAfter(files, spec, 2)
			if parts[0] != (file{}) || parts[1] != (file{}) {
				t.Fatalf("%+v: the lead entries are not empty", spec)
			}
			for i := range whole {
				if whole[i].Path != parts[i+2].Path || whole[i].Shown != parts[i+2].Shown || whole[i].Name != parts[i+2].Name {
					t.Fatalf("%+v: entry %d is %q, want %q", spec, i, parts[i+2].Path, whole[i].Path)
				}
			}
			if whole[0].Name != ".." {
				t.Fatalf("%+v: %q first", spec, whole[0].Name)
			}
		}
	}
}

// keyHead orders two strings as strings.Compare does whenever their heads differ.
func TestKeyHeadOrdersAsStrings(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	alphabet := []byte{0, 1, 'a', 'b', 0x7f, 0x80, 0xff}
	gen := func() string {
		b := make([]byte, r.IntN(20))
		for i := range b {
			b[i] = alphabet[r.IntN(len(alphabet))]
		}
		return string(b)
	}
	for range 100000 {
		a, b := gen(), gen()
		ha, hb := keyHead(a), keyHead(b)
		c := compareHeads(ha, hb)
		if c == 0 {
			continue
		}
		if want := strings.Compare(a, b); c != want {
			t.Fatalf("%q, %q: heads compare %d, strings %d", a, b, c, want)
		}
	}
}

// compareHeads compares two keyHeads.
func compareHeads(a, b [2]uint64) int {
	return cmp.Or(cmp.Compare(a[0], b[0]), cmp.Compare(a[1], b[1]))
}

// hasTargets says what targets and hiddenSelected say, whatever the cursor and the
// selection: on an entry or "..", with nothing, shown, hidden or gone entries selected.
func TestHasTargetsAgreesWithTargets(t *testing.T) {
	all := []file{{Name: "..", Path: "/", IsParent: true, IsDir: true},
		{Name: "a", Path: "/d/a"}, {Name: ".h", Path: "/d/.h"}, {Name: "b", Path: "/d/b"}}
	sels := []map[string]fileID{nil, {}, {"/d/a": {}}, {"/d/.h": {}}, {"/gone": {}}, {"/": {}}, {"/d/.h": {}, "/gone": {}}}
	for _, hide := range []bool{false, true} {
		for _, sel := range sels {
			for _, listing := range [][]file{all, all[:1], nil} {
				for cursor := range 4 {
					p := newPane(0, localFS{}, "/d")
					p.all, p.hideHidden, p.selected = listing, hide, sel
					p.files = p.visible(p.all)
					p.cursor = cursor
					want := len(p.targets()) > 0 || p.hiddenSelected() > 0
					if got := p.hasTargets(); got != want {
						t.Errorf("hide %v, selected %v, %d entries, cursor %d: hasTargets %v, want %v", hide, sel, len(listing), cursor, got, want)
					}
				}
			}
		}
	}
}

// bars gives the key bar the height keyBarView draws, at every width.
func TestKeyBarHeightIsDrawn(t *testing.T) {
	m := newModel("/", "/")
	for w := 0; w <= 200; w += 3 {
		m.width, m.height = w, 40
		want := 0
		if bar := m.keyBarView(); bar != "" {
			want = lipgloss.Height(bar)
		}
		if got := m.bars().keys; got != want {
			t.Errorf("width %d: key bar height %d, drawn %d", w, got, want)
		}
	}
}
