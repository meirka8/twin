package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// syncSides is a side of a fake entry: a file of size and time, or another kind.
func fakeSide(kind syncKind, size int64, at time.Duration, ino uint64) syncSide {
	return syncSide{kind: kind, size: size, mtime: goldenTime.Add(at), id: fileID{dev: 1, ino: ino}}
}

func TestClassifySync(t *testing.T) {
	file := func(size int64, at time.Duration, ino uint64) syncSide { return fakeSide(sideFile, size, at, ino) }
	link := func(target string, at time.Duration, ino uint64) syncSide {
		s := fakeSide(sideLink, int64(len(target)), at, ino)
		s.target = target
		return s
	}
	for _, tt := range []struct {
		name  string
		l, r  syncSide
		state syncState
		act   syncAction
	}{
		{"same", file(5, 0, 1), file(5, 0, 2), syncSame, syncNothing},
		{"within the tolerance", file(5, 0, 1), file(5, 2*time.Second, 2), syncSame, syncNothing},
		{"left newer", file(5, time.Hour, 1), file(5, 0, 2), syncLeftNewer, syncToRight},
		{"right newer", file(5, 0, 1), file(9, 3*time.Second, 2), syncRightNewer, syncToLeft},
		{"sizes differ, one time", file(5, 0, 1), file(6, time.Second, 2), syncDiffers, syncSkip},
		{"left only", file(5, 0, 1), syncSide{}, syncLeftOnly, syncToRight},
		{"right only folder", syncSide{}, fakeSide(sideFolder, 0, 0, 2), syncRightOnly, syncToLeft},
		{"special alone", fakeSide(sideSpecial, 0, 0, 1), syncSide{}, syncBlocked, syncSkip},
		{"special pair", fakeSide(sideSpecial, 0, 0, 1), file(1, 0, 2), syncBlocked, syncSkip},
		{"folder against file", fakeSide(sideFolder, 0, 0, 1), file(1, 0, 2), syncBlocked, syncSkip},
		{"one file (hard link)", file(5, 0, 7), file(5, time.Hour, 7), syncSame, syncNothing},
		{"links alike", link("a", 0, 1), link("a", time.Hour, 2), syncSame, syncNothing},
		{"links differ, newer", link("a", time.Hour, 1), link("b", 0, 2), syncLeftNewer, syncToRight},
		{"links differ, one time", link("a", 0, 1), link("b", 0, 2), syncDiffers, syncSkip},
		{"link against file", link("a", 0, 1), file(1, 0, 2), syncDiffers, syncSkip},
		{"newer link against file", link("a", time.Hour, 1), file(1, 0, 2), syncDiffers, syncSkip},
		{"link against newer file", link("a", 0, 1), file(1, time.Hour, 2), syncDiffers, syncSkip},
	} {
		t.Run(tt.name, func(t *testing.T) {
			state, _ := classifySync(tt.l, tt.r)
			if state != tt.state || defaultSyncAction(state) != tt.act {
				t.Errorf("state %d, action %d; want %d, %d", state, defaultSyncAction(state), tt.state, tt.act)
			}
		})
	}
}

// The plan from two fake trees: the default actions, what the user may change and the ops a
// run gets, with only the entries shown.
func TestSyncPlan(t *testing.T) {
	file := func(size int64, at time.Duration, ino uint64) syncSide { return fakeSide(sideFile, size, at, ino) }
	entry := func(rel string, l, r syncSide) syncEntry {
		state, why := classifySync(l, r)
		return syncEntry{rel: rel, name: filepath.Base(rel), left: l, right: r, state: state, why: why, action: defaultSyncAction(state)}
	}
	entries := []syncEntry{
		entry("same", file(1, 0, 1), file(1, 0, 2)),
		entry("a/newer-left", file(10, time.Hour, 3), file(4, 0, 4)),
		entry("a/newer-right", file(1, 0, 5), file(20, time.Hour, 6)),
		entry("differs", file(1, 0, 7), file(2, 0, 8)),
		entry("only-left", file(100, 0, 9), syncSide{}),
		entry("only-right", syncSide{}, file(1000, 0, 10)),
		entry("clash", fakeSide(sideFolder, 0, 0, 11), file(1, 0, 12)),
		entry("kinds", fakeSide(sideLink, 1, time.Hour, 13), file(1, 0, 14)),
	}
	for _, tt := range []struct {
		name    string
		set     map[string]syncAction
		refused map[string]syncAction // Choices the plan must not take
		hide    []string
		want    []string // rel:action of the ops
		newer   int      // Of them, over a file that is not older
	}{
		{name: "defaults", want: []string{"a/newer-left:2", "a/newer-right:3", "only-left:2", "only-right:3"}},
		{
			name:  "explicit overwrites",
			set:   map[string]syncAction{"a/newer-right": syncToRight, "differs": syncToLeft, "same": syncToRight, "kinds": syncToRight},
			want:  []string{"same:2", "a/newer-left:2", "a/newer-right:2", "differs:3", "only-left:2", "only-right:3", "kinds:2"},
			newer: 4, // The newer link over a file counts too: another kind
		},
		{
			name: "trash and skip",
			set:  map[string]syncAction{"only-left": syncTrash, "only-right": syncSkip, "a/newer-left": syncSkip},
			want: []string{"a/newer-right:3", "only-left:4"},
		},
		{
			name:    "refused",
			refused: map[string]syncAction{"only-left": syncToLeft, "only-right": syncToRight, "a/newer-left": syncTrash, "clash": syncToRight, "differs": syncNothing},
			want:    []string{"a/newer-right:3"}, // An action the entry cannot take never runs
		},
		{name: "hidden entries do not run", hide: []string{"only-left", "only-right"}, want: []string{"a/newer-left:2", "a/newer-right:3"}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			actions := map[int]syncAction{}
			for i, e := range entries {
				if a, ok := tt.set[e.rel]; ok {
					if err := allowSync(e, a); err != nil {
						t.Fatalf("%s: %v", e.rel, err)
					}
					actions[i] = a
				}
				if a, ok := tt.refused[e.rel]; ok {
					if allowSync(e, a) == nil {
						t.Errorf("%s: %d allowed", e.rel, a)
					}
					actions[i] = a // The plan leaves it out all the same
				}
			}
			action := func(i int) syncAction {
				if a, ok := actions[i]; ok {
					return a
				}
				return entries[i].action
			}
			ops := syncOps(entries, action, func(i int) bool { return !slices.Contains(tt.hide, entries[i].rel) })
			var got []string
			for _, op := range ops {
				got = append(got, fmt.Sprintf("%s:%d", op.entry.rel, op.action))
			}
			if !slices.Equal(got, tt.want) {
				t.Errorf("ops %v, want %v", got, tt.want)
			}
			if n := totalsOf(ops).overwriteNewer; n != tt.newer {
				t.Errorf("%d over newer files, want %d", n, tt.newer)
			}
		})
	}
}

// syncTrees makes two trees under a temporary folder.
func syncTrees(t *testing.T) (left, right string) {
	t.Helper()
	base := t.TempDir()
	mkdirs(t, base, "left", "right")
	return filepath.Join(base, "left"), filepath.Join(base, "right")
}

// writeAt writes content to path with the modification time at.
func writeAt(t *testing.T, path, content string, at time.Time) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
}

// scan scans left and right, failing on any error.
func scan(t *testing.T, left, right string, content bool) syncScan {
	t.Helper()
	s, err := scanTrees(context.Background(), left, right, fileID{}, fileID{}, content, noProgress{})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// states lists the entries of s as "rel state".
func states(s syncScan) []string {
	var got []string
	for _, e := range s.entries {
		got = append(got, fmt.Sprintf("%s %d", e.rel, e.state))
	}
	return got
}

// entryAt is the entry of s at rel.
func entryAt(t *testing.T, s syncScan, rel string) syncEntry {
	t.Helper()
	for _, e := range s.entries {
		if e.rel == rel {
			return e
		}
	}
	t.Fatalf("no entry %s in %v", rel, states(s))
	return syncEntry{}
}

func TestScanTrees(t *testing.T) {
	left, right := syncTrees(t)
	old, now := goldenTime, goldenTime.Add(time.Hour)
	writeAt(t, filepath.Join(left, "same.txt"), "same", old)
	writeAt(t, filepath.Join(right, "same.txt"), "same", old)
	writeAt(t, filepath.Join(left, "sub", "deep", "newer.txt"), "new!", now)
	writeAt(t, filepath.Join(right, "sub", "deep", "newer.txt"), "old", old)
	writeAt(t, filepath.Join(left, "sub", "older.txt"), "old", old)
	writeAt(t, filepath.Join(right, "sub", "older.txt"), "newer", now)
	writeAt(t, filepath.Join(left, "size.txt"), "aa", old)
	writeAt(t, filepath.Join(right, "size.txt"), "aaa", old)
	writeAt(t, filepath.Join(left, "only-left", "x", "a"), "12345", old)
	writeAt(t, filepath.Join(left, "only-left", "b"), "67", old)
	writeAt(t, filepath.Join(right, "only-right.txt"), "r", old)
	writeAt(t, filepath.Join(left, "clash"), "file", old)
	mkdirs(t, right, "clash")
	symlink(t, "same.txt", filepath.Join(left, "link"))
	symlink(t, "same.txt", filepath.Join(right, "link"))
	symlink(t, "same.txt", filepath.Join(left, "link2"))
	symlink(t, "size.txt", filepath.Join(right, "link2"))
	symlink(t, "/", filepath.Join(left, "root-link")) // Never followed
	if err := syscall.Mkfifo(filepath.Join(right, "fifo"), 0o644); err != nil {
		t.Fatal(err)
	}

	s := scan(t, left, right, false)
	want := []string{
		fmt.Sprintf("clash %d", syncBlocked),
		fmt.Sprintf("fifo %d", syncBlocked),
		fmt.Sprintf("link %d", syncSame),
		fmt.Sprintf("link2 %d", syncDiffers),
		fmt.Sprintf("only-left %d", syncLeftOnly),
		fmt.Sprintf("only-right.txt %d", syncRightOnly),
		fmt.Sprintf("root-link %d", syncLeftOnly),
		fmt.Sprintf("same.txt %d", syncSame),
		fmt.Sprintf("size.txt %d", syncDiffers),
		fmt.Sprintf("sub/deep/newer.txt %d", syncLeftNewer),
		fmt.Sprintf("sub/older.txt %d", syncRightNewer),
	}
	if got := states(s); !slices.Equal(got, want) {
		t.Errorf("entries\n%v\nwant\n%v", got, want)
	}
	if e := entryAt(t, s, "only-left"); e.left.size != 7 || e.left.files != 2 {
		t.Errorf("only-left measured %d bytes, %d files", e.left.size, e.left.files)
	}
	if e := entryAt(t, s, "root-link"); e.left.kind != sideLink || e.left.target != "/" {
		t.Errorf("root-link %+v", e.left)
	}
}

func TestScanRefusals(t *testing.T) {
	left, right := syncTrees(t)
	mkdirs(t, left, "in")
	for _, tt := range []struct {
		name        string
		left, right string
		lid         fileID
		want        string
	}{
		{"same folder", left, left, fileID{}, "inside the other"},
		{"nested", left, filepath.Join(left, "in"), fileID{}, "inside the other"},
		{"gone", filepath.Join(left, "gone"), right, fileID{}, "no such file"},
		{"not the pane's folder", left, right, localID(right, true), "not the folder the pane shows"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := scanTrees(context.Background(), tt.left, tt.right, tt.lid, fileID{}, false, noProgress{})
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %v, want %q", err, tt.want)
			}
		})
	}
	// A bind mount or a symlink to the same folder: one folder, by identity.
	link := filepath.Join(t.TempDir(), "link")
	symlink(t, left, link)
	if _, err := scanTrees(context.Background(), link, left, fileID{}, fileID{}, false, noProgress{}); err == nil {
		t.Error("a link to the same folder scanned")
	}
}

// A folder on another mount is never entered, on either side, nor counted.
func TestScanNeverEntersAMount(t *testing.T) {
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(left, "mnt", "a"), "a", goldenTime)
	writeAt(t, filepath.Join(right, "mnt", "b"), "b", goldenTime)
	writeAt(t, filepath.Join(left, "usb", "c"), "c", goldenTime)
	fakeMountPoints(t, filepath.Join(left, "mnt"), filepath.Join(left, "usb"))
	s := scan(t, left, right, false)
	want := []string{fmt.Sprintf("mnt %d", syncBlocked), fmt.Sprintf("usb %d", syncBlocked)}
	if got := states(s); !slices.Equal(got, want) {
		t.Errorf("entries %v, want %v", got, want)
	}
	if e := entryAt(t, s, "usb"); !strings.Contains(e.why, "mount point") || allowSync(e, syncToRight) == nil {
		t.Errorf("usb: %q, may be copied", e.why)
	}
}

// A folder swapped for a symlink while the scan runs is never entered through the link.
func TestScanNeverFollowsASwappedFolder(t *testing.T) {
	victim := victimDir(t, "secret")
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(left, "a"), "a", goldenTime)
	writeAt(t, filepath.Join(left, "b", "secret"), "mine", goldenTime)
	writeAt(t, filepath.Join(right, "b", "x"), "x", goldenTime)
	// Swapped after the scan looked at every entry of the folder, before it opens b.
	hook := &onCurrent{name: "a", f: func() { swapForLink(t, filepath.Join(right, "b"), victim) }}
	s, err := scanTrees(context.Background(), left, right, fileID{}, fileID{}, false, hook)
	if err == nil || !strings.Contains(err.Error(), "b was replaced while it was being scanned") {
		t.Fatalf("error %v", err)
	}
	for _, e := range s.entries {
		if strings.HasPrefix(e.rel, "b/") {
			t.Errorf("went through the link: %s", e.rel)
		}
	}
	if e := entryAt(t, s, "b"); e.state != syncBlocked {
		t.Errorf("b: state %d", e.state)
	}
	assertVictim(t, victim, "secret")
}

// The content compare reopens each folder from the top: one swapped since the walk is
// refused, and the pair is not compared.
func TestScanContentRefusesASwappedFolder(t *testing.T) {
	victim := victimDir(t, "f")
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(left, "d", "f"), "victim", goldenTime)
	writeAt(t, filepath.Join(right, "d", "f"), "VICTIM", goldenTime)
	writeAt(t, filepath.Join(left, "e"), "1", goldenTime)
	writeAt(t, filepath.Join(right, "e"), "1", goldenTime)
	hook := &onCurrent{name: "e", f: func() { swapForLink(t, filepath.Join(right, "d"), victim) }}
	s, err := scanTrees(context.Background(), left, right, fileID{}, fileID{}, true, hook)
	if err == nil || !strings.Contains(err.Error(), "contents not compared") {
		t.Fatalf("error %v", err)
	}
	if e := entryAt(t, s, "d/f"); e.state != syncDiffers || e.action != syncSkip || !strings.Contains(e.why, "not compared") || s.notCompared != 1 {
		t.Errorf("d/f: state %d, %q", e.state, e.why)
	}
}

func TestScanContent(t *testing.T) {
	left, right := syncTrees(t)
	big := strings.Repeat("z", copyChunk+3)
	writeAt(t, filepath.Join(left, "touched"), "same", goldenTime.Add(time.Hour))
	writeAt(t, filepath.Join(right, "touched"), "same", goldenTime)
	writeAt(t, filepath.Join(left, "edited"), "abcd", goldenTime)
	writeAt(t, filepath.Join(right, "edited"), "abce", goldenTime)
	writeAt(t, filepath.Join(left, "big"), big, goldenTime)
	writeAt(t, filepath.Join(right, "big"), big[:len(big)-1]+"y", goldenTime)
	writeAt(t, filepath.Join(left, "empty"), "", goldenTime.Add(time.Hour))
	writeAt(t, filepath.Join(right, "empty"), "", goldenTime)
	writeAt(t, filepath.Join(left, "newer"), "1234", goldenTime.Add(time.Hour))
	writeAt(t, filepath.Join(right, "newer"), "5678", goldenTime)

	byTime := scan(t, left, right, false)
	for rel, want := range map[string]syncState{"touched": syncLeftNewer, "edited": syncSame, "big": syncSame, "newer": syncLeftNewer} {
		if e := entryAt(t, byTime, rel); e.state != want {
			t.Errorf("by time, %s: %d, want %d", rel, e.state, want)
		}
	}
	byContent := scan(t, left, right, true)
	for rel, want := range map[string]syncState{"touched": syncSame, "empty": syncSame, "edited": syncDiffers, "big": syncDiffers, "newer": syncLeftNewer} {
		if e := entryAt(t, byContent, rel); e.state != want || e.action != defaultSyncAction(want) {
			t.Errorf("by content, %s: %d (%q), want %d", rel, e.state, e.why, want)
		}
	}

	// Cancelled while comparing: no plan.
	ctx, cancel := context.WithCancel(context.Background())
	hook := &onFirstBytes{f: cancel}
	if s, err := scanTrees(ctx, left, right, fileID{}, fileID{}, true, hook); !isCancel(err) || s.entries != nil || !hook.called {
		t.Errorf("cancelled scan: %v, %d entries", err, len(s.entries))
	}
}

// onFirstBytes calls f the first time bytes are reported: in a scan, once contents are read.
type onFirstBytes struct {
	noProgress
	f      func()
	called bool
}

func (h *onFirstBytes) addBytes(int64) {
	if !h.called {
		h.called = true
		h.f()
	}
}

func TestScanCancel(t *testing.T) {
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(left, "a", "b"), "x", goldenTime)
	ctx, cancel := context.WithCancel(context.Background())
	hook := &onCurrent{name: "a", f: cancel}
	s, err := scanTrees(ctx, left, right, fileID{}, fileID{}, false, hook)
	if !isCancel(err) || s.entries != nil {
		t.Errorf("error %v, %d entries", err, len(s.entries))
	}
}

// fdCounter records the most descriptors open while the scan reports.
type fdCounter struct {
	noProgress
	most int
}

func (c *fdCounter) current(string) {
	entries, _ := os.ReadDir("/proc/self/fd")
	c.most = max(c.most, len(entries))
}

// However deep the trees, the scan holds a bounded number of descriptors.
func TestScanDeepTreesHoldFewDescriptors(t *testing.T) {
	const depth = 4 * fdDepth
	left, right := syncTrees(t)
	rel := strings.Repeat("d/", depth)
	writeAt(t, filepath.Join(left, rel, "f"), "new", goldenTime.Add(time.Hour))
	writeAt(t, filepath.Join(right, rel, "f"), "old", goldenTime)
	before, _ := os.ReadDir("/proc/self/fd")
	c := &fdCounter{}
	s, err := scanTrees(context.Background(), left, right, fileID{}, fileID{}, true, c)
	if err != nil {
		t.Fatal(err)
	}
	if e := entryAt(t, s, filepath.Join(rel, "f")); e.state != syncLeftNewer {
		t.Errorf("bottom: %d", e.state)
	}
	if limit := len(before) + 2*fdDepth + 8; c.most > limit {
		t.Errorf("%d descriptors open at most, want at most %d", c.most, limit)
	}
	// And the run reaches the bottom through the same bound.
	if _, err := runSync(t, s, nil); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(right, rel, "f")) != "new" {
		t.Error("the bottom was not synced")
	}
}

// runSync runs the plan of s with the actions set by path, the others by default.
func runSync(t *testing.T, s syncScan, set map[string]syncAction) (syncDoneMsg, error) {
	t.Helper()
	return runSyncWith(context.Background(), s, set, noProgress{})
}

func runSyncWith(ctx context.Context, s syncScan, set map[string]syncAction, prog progress) (syncDoneMsg, error) {
	action := func(i int) syncAction {
		if a, ok := set[s.entries[i].rel]; ok {
			return a
		}
		return s.entries[i].action
	}
	ops := syncOps(s.entries, action, func(int) bool { return true })
	res, err := syncRun{left: s.left, right: s.right, ops: ops}.work(ctx, prog)
	return res.(syncDoneMsg), err
}

func TestSyncRunCopiesBothWays(t *testing.T) {
	left, right := syncTrees(t)
	old, now := goldenTime, goldenTime.Add(time.Hour)
	writeAt(t, filepath.Join(left, "sub", "newer"), "left new", now)
	writeAt(t, filepath.Join(right, "sub", "newer"), "right old", old)
	writeAt(t, filepath.Join(left, "older"), "left old", old)
	writeAt(t, filepath.Join(right, "older"), "right new", now)
	writeAt(t, filepath.Join(left, "folder", "in", "a"), "a", old)
	writeAt(t, filepath.Join(right, "r-only"), "r", old)
	writeAt(t, filepath.Join(left, "differs"), "aa", old)
	writeAt(t, filepath.Join(right, "differs"), "bbb", old)
	symlink(t, "../elsewhere", filepath.Join(left, "link"))

	s := scan(t, left, right, false)
	res, err := runSync(t, s, nil)
	if err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(right, "sub", "newer"):      "left new",
		filepath.Join(left, "older"):              "right new",
		filepath.Join(right, "folder", "in", "a"): "a",
		filepath.Join(left, "r-only"):             "r",
		filepath.Join(left, "differs"):            "aa", // Skipped: neither is newer
		filepath.Join(right, "differs"):           "bbb",
		filepath.Join(left, "sub", "newer"):       "left new",
		filepath.Join(right, "older"):             "right new",
		filepath.Join(left, "folder", "in", "a"):  "a",
		filepath.Join(right, "r-only"):            "r",
	} {
		if got := readFile(t, path); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
	if !isLink(t, filepath.Join(right, "link")) {
		t.Error("the link was not copied as a link")
	}
	if res.copied != 5 {
		t.Errorf("%d copied, want 5", res.copied)
	}
	if again := scan(t, left, right, false); slices.ContainsFunc(again.entries, func(e syncEntry) bool {
		return e.state != syncSame && e.rel != "differs"
	}) {
		t.Errorf("not in sync after the run: %v", states(again))
	}

	// The skipped pair, chosen explicitly: the left one goes over the right one, though
	// that one is not older.
	s = scan(t, left, right, false)
	if _, err := runSync(t, s, map[string]syncAction{"differs": syncToRight}); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, filepath.Join(right, "differs")); got != "aa" {
		t.Errorf("explicit overwrite: %q", got)
	}
}

// What changed between the scan and the run is refused, on either side, and left as it is.
func TestSyncRunRefusesWhatChangedSinceTheScan(t *testing.T) {
	left, right := syncTrees(t)
	old, now := goldenTime, goldenTime.Add(time.Hour)
	writeAt(t, filepath.Join(left, "src-edited"), "new", now)
	writeAt(t, filepath.Join(right, "src-edited"), "old", old)
	writeAt(t, filepath.Join(left, "dst-edited"), "new", now)
	writeAt(t, filepath.Join(right, "dst-edited"), "old", old)
	writeAt(t, filepath.Join(left, "appeared"), "mine", old)
	writeAt(t, filepath.Join(left, "fine"), "fine", now)
	s := scan(t, left, right, false)

	writeAt(t, filepath.Join(left, "src-edited"), "newer still", now.Add(time.Minute))
	writeAt(t, filepath.Join(right, "dst-edited"), "theirs", old.Add(time.Minute))
	writeAt(t, filepath.Join(right, "appeared"), "theirs", old)

	_, err := runSync(t, s, nil)
	if err == nil {
		t.Fatal("no error")
	}
	for _, want := range []string{"src-edited changed since the scan", "dst-edited changed since the scan", "appeared appeared at the destination"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error without %q:\n%v", want, err)
		}
	}
	for path, want := range map[string]string{
		filepath.Join(right, "src-edited"): "old",
		filepath.Join(right, "dst-edited"): "theirs",
		filepath.Join(right, "appeared"):   "theirs",
		filepath.Join(right, "fine"):       "fine",
	} {
		if got := readFile(t, path); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}

// A destination folder swapped for a symlink between the scan and the run is refused:
// nothing is written outside the trees.
func TestSyncRunNeverWritesThroughASwappedFolder(t *testing.T) {
	victim := victimDir(t, "f")
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(left, "d", "f"), "new", goldenTime.Add(time.Hour))
	writeAt(t, filepath.Join(right, "d", "f"), "old", goldenTime)
	writeAt(t, filepath.Join(left, "d", "g"), "new", goldenTime)
	s := scan(t, left, right, false)
	swapForLink(t, filepath.Join(right, "d"), victim)
	_, err := runSync(t, s, nil)
	if err == nil || !strings.Contains(err.Error(), "is not the folder it was") {
		t.Fatalf("error %v", err)
	}
	assertVictim(t, victim, "f")
}

// A failure halfway (an unreadable file, a read-only folder) fails those items; the others
// go through.
func TestSyncRunGoesOnAfterAFailure(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads and writes anything")
	}
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(left, "a-unreadable"), "x", goldenTime)
	writeAt(t, filepath.Join(left, "b"), "b", goldenTime)
	writeAt(t, filepath.Join(left, "ro", "c"), "c", goldenTime)
	mkdirs(t, right, "ro")
	if err := os.Chmod(filepath.Join(left, "a-unreadable"), 0); err != nil {
		t.Fatal(err)
	}
	s := scan(t, left, right, false)
	if err := os.Chmod(filepath.Join(right, "ro"), 0o555); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(filepath.Join(right, "ro"), 0o755) })
	res, err := runSync(t, s, nil)
	if err == nil || !strings.Contains(err.Error(), "a-unreadable") || !strings.Contains(err.Error(), "permission denied") {
		t.Fatalf("error %v", err)
	}
	if readFile(t, filepath.Join(right, "b")) != "b" || res.copied != 1 {
		t.Errorf("b not copied (%d copied)", res.copied)
	}
	assertGone(t, filepath.Join(right, "a-unreadable"))
	assertGone(t, filepath.Join(right, "ro", "c"))
}

func TestSyncRunCancel(t *testing.T) {
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(left, "a"), "a", goldenTime)
	writeAt(t, filepath.Join(left, "d", "b"), "b", goldenTime)
	writeAt(t, filepath.Join(right, "d", "x"), "x", goldenTime)
	s := scan(t, left, right, false)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runSyncWith(ctx, s, map[string]syncAction{"d/x": syncTrash}, noProgress{})
	if !isCancel(err) {
		t.Fatalf("error %v", err)
	}
	assertGone(t, filepath.Join(right, "a"))
	assertGone(t, filepath.Join(right, "d", "b"))
	if readFile(t, filepath.Join(right, "d", "x")) != "x" {
		t.Error("trashed though cancelled")
	}
}

// Deleting an entry only on one side is a move to the trash, never a delete for good, and
// only of what the scan saw.
func TestSyncRunTrashesOrphans(t *testing.T) {
	trash := homeTrash(t)
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(right, "d", "gone"), "x", goldenTime)
	writeAt(t, filepath.Join(left, "d", "keep"), "k", goldenTime)
	writeAt(t, filepath.Join(right, "replaced"), "seen", goldenTime)
	s := scan(t, left, right, false)
	writeAt(t, filepath.Join(right, "replaced"), "not seen", goldenTime.Add(time.Hour))
	res, err := runSync(t, s, map[string]syncAction{"d/gone": syncTrash, "replaced": syncTrash, "d/keep": syncSkip})
	if err == nil || !strings.Contains(err.Error(), "replaced changed since the scan") {
		t.Fatalf("error %v", err)
	}
	assertGone(t, filepath.Join(right, "d", "gone"))
	inTrash(t, trash, "gone")
	if readFile(t, filepath.Join(right, "replaced")) != "not seen" || len(res.trashed) != 1 {
		t.Errorf("trashed %v", res.trashed)
	}
	assertGone(t, filepath.Join(right, "d", "keep"))
}

// An item whose filesystem has no usable trash is kept: Sync never deletes for good.
func TestSyncRunKeepsWhatTheTrashCannotTake(t *testing.T) {
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(right, "x"), "x", goldenTime)
	homeTrash(t)
	s := scan(t, left, right, false)
	stubRename(t, func(int, string, int, string, uint) error { return syscall.EXDEV }) // The trash is on another filesystem
	_, err := runSync(t, s, map[string]syncAction{"x": syncTrash})
	if err == nil || !strings.Contains(err.Error(), "Sync never deletes for good") {
		t.Fatalf("error %v", err)
	}
	if readFile(t, filepath.Join(right, "x")) != "x" {
		t.Error("x is gone")
	}
}

// With TWIN_XDEV_DIR: the two trees on different filesystems, synced both ways.
func TestSyncAcrossRealDevices(t *testing.T) {
	right := xdevDir(t)
	left := t.TempDir()
	writeAt(t, filepath.Join(left, "d", "newer"), "left", goldenTime.Add(time.Hour))
	writeAt(t, filepath.Join(right, "d", "newer"), "right", goldenTime)
	writeAt(t, filepath.Join(left, "only-left", "f"), "l", goldenTime)
	writeAt(t, filepath.Join(right, "only-right"), "r", goldenTime)
	s := scan(t, left, right, true)
	if _, err := runSync(t, s, nil); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]string{
		filepath.Join(right, "d", "newer"):     "left",
		filepath.Join(right, "only-left", "f"): "l",
		filepath.Join(left, "only-right"):      "r",
		filepath.Join(left, "d", "newer"):      "left",
	} {
		if got := readFile(t, path); got != want {
			t.Errorf("%s: %q, want %q", path, got, want)
		}
	}
}

// caseInsensitive makes the scan look up names under dir as a filesystem that ignores case
// would: a name not there finds an entry whose name differs only by case.
func caseInsensitive(t *testing.T, dir string) {
	t.Helper()
	old := syncLookAt
	syncLookAt = func(fd int, name string) (*unix.Statx_t, error) {
		st, err := old(fd, name)
		if !errors.Is(err, unix.ENOENT) {
			return st, err
		}
		path, _ := os.Readlink(fmt.Sprintf("/proc/self/fd/%d", fd))
		if !within(path, dir) {
			return st, err
		}
		entries, _ := os.ReadDir(path)
		for _, e := range entries {
			if strings.EqualFold(e.Name(), name) {
				return old(fd, e.Name())
			}
		}
		return st, err
	}
	t.Cleanup(func() { syncLookAt = old })
}

// checkCaseAliases scans left against right, a side that ignores case where "README" and
// "a" are, and left has "Readme" (newer) and "A": every entry touching them is blocked, and
// a run with the defaults leaves right as it was.
func checkCaseAliases(t *testing.T, left, right string) {
	t.Helper()
	writeAt(t, filepath.Join(left, "Readme"), "left, newer", goldenTime.Add(time.Hour))
	writeAt(t, filepath.Join(right, "README"), "right, older", goldenTime)
	writeAt(t, filepath.Join(left, "A"), "left A", goldenTime)
	writeAt(t, filepath.Join(right, "a"), "right a", goldenTime)
	writeAt(t, filepath.Join(left, "plain"), "x", goldenTime)
	s, err := scanTrees(context.Background(), left, right, fileID{}, fileID{}, false, noProgress{})
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"A", "README", "Readme", "a"} {
		if e := entryAt(t, s, rel); e.state != syncBlocked || !strings.Contains(e.why, "only by case") {
			t.Errorf("%s: state %d, %q", rel, e.state, e.why)
		}
	}
	if e := entryAt(t, s, "plain"); e.state != syncLeftOnly {
		t.Errorf("plain: %d", e.state)
	}
	if _, err := runSync(t, s, nil); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(right, "README")) != "right, older" || readFile(t, filepath.Join(right, "a")) != "right a" {
		t.Error("a file of the side that ignores case was replaced")
	}
}

// A side that ignores case finds another entry under a name it does not list: never paired.
func TestScanCaseAliasesAreBlocked(t *testing.T) {
	left, right := syncTrees(t)
	caseInsensitive(t, right)
	checkCaseAliases(t, left, right)
}

// inNamespace runs the test named name again in a user and mount namespace, after script
// (sh, with $1 a new empty folder) sets it up and exports what the test reads; in there,
// TWIN_IN_NAMESPACE is set and the test runs inner. The test skips where the namespace or
// the script cannot be had.
func inNamespace(t *testing.T, name, script string, inner func(t *testing.T)) {
	t.Helper()
	if os.Getenv("TWIN_IN_NAMESPACE") == name {
		inner(t)
		return
	}
	unshare, err := exec.LookPath("unshare")
	if err != nil {
		t.Skip("no unshare")
	}
	full := script + ` || exit 3
TWIN_IN_NAMESPACE="$3" exec "$2" -test.run="^$3\$" -test.count=1 -test.v`
	out, err := exec.Command(unshare, "-rm", "sh", "-c", full, "sh", t.TempDir(), os.Args[0], name).CombinedOutput()
	switch {
	case strings.Contains(string(out), "--- PASS"):
		t.Logf("in the namespace:\n%s", out)
	case strings.Contains(string(out), "--- FAIL"):
		t.Fatalf("in the namespace:\n%s", out)
	default:
		t.Skipf("not possible here (%v): %s", err, out)
	}
}

// casefoldScript mounts a tmpfs that can ignore case and makes $1/cf a folder that does.
const casefoldScript = `mount -t tmpfs -o casefold=utf8-12.1.0 none "$1" && mkdir "$1/cf" && chattr +F "$1/cf" && export TWIN_CASEFOLD_DIR="$1/cf"`

// The same on a real casefolded folder (tmpfs casefold, in a user and mount namespace),
// where the kernel allows it.
func TestScanCaseAliasesOnARealCasefoldedFolder(t *testing.T) {
	inNamespace(t, "TestScanCaseAliasesOnARealCasefoldedFolder", casefoldScript, func(t *testing.T) {
		checkCaseAliases(t, t.TempDir(), os.Getenv("TWIN_CASEFOLD_DIR"))
	})
}

// One top inside the other under another case of a name: refused by identity before the
// walk, as by path.
func TestScanRefusesNestingThroughCase(t *testing.T) {
	inNamespace(t, "TestScanRefusesNestingThroughCase", casefoldScript, func(t *testing.T) {
		cf := os.Getenv("TWIN_CASEFOLD_DIR")
		mkdirs(t, cf, "Sub/x/deep")
		writeAt(t, filepath.Join(cf, "Sub", "f"), "f", goldenTime)
		left, right := filepath.Join(cf, "Sub", "x", "deep"), filepath.Join(cf, "sub")
		for _, pair := range [][2]string{{left, right}, {right, left}} {
			if _, err := scanTrees(context.Background(), pair[0], pair[1], fileID{}, fileID{}, false, noProgress{}); !errors.Is(err, errSyncNested) {
				t.Errorf("%s and %s: %v", pair[0], pair[1], err)
			}
		}
	})
}

// The identity check, with paths that say nothing: resolveJobPaths finds them nested.
func TestScanRefusesNestingByIdentity(t *testing.T) {
	left, right := syncTrees(t)
	old := resolveJobPaths
	resolveJobPaths = func(paths []string) []jobPath {
		return []jobPath{{path: "/a", base: fileKey{1, 2}, known: true, chain: []fileKey{{1, 2}, {1, 1}}},
			{path: "/b", base: fileKey{1, 1}, known: true, chain: []fileKey{{1, 1}}}}
	}
	t.Cleanup(func() { resolveJobPaths = old })
	if _, err := scanTrees(context.Background(), left, right, fileID{}, fileID{}, false, noProgress{}); !errors.Is(err, errSyncNested) {
		t.Errorf("error %v", err)
	}
}

// A bind mount of a folder of one tree as the other's top: the folder only on one side that
// holds it is blocked, never copied into itself or trashed with the other tree in it.
func TestScanBlocksAFolderHoldingTheOtherTop(t *testing.T) {
	script := `mkdir -p "$1/a/y/x" "$1/m" && echo f > "$1/a/y/x/f" && mount --bind "$1/a/y/x" "$1/m" && export TWIN_BIND_BASE="$1"`
	inNamespace(t, "TestScanBlocksAFolderHoldingTheOtherTop", script, func(t *testing.T) {
		base := os.Getenv("TWIN_BIND_BASE")
		left, right := filepath.Join(base, "a"), filepath.Join(base, "m")
		s := scan(t, left, right, false)
		if e := entryAt(t, s, "y"); e.state != syncBlocked || !strings.Contains(e.why, "holds the other side's folder") || allowSync(e, syncTrash) == nil {
			t.Errorf("y: state %d, %q", e.state, e.why)
		}
		if _, err := runSync(t, s, nil); err != nil {
			t.Fatal(err)
		}
		assertGone(t, filepath.Join(right, "y"))
	})
}

// Trashing goes relative to the folder checked: a folder swapped for a link to another one
// that holds a hard link of the item is refused, and nothing there is trashed.
func TestSyncTrashNeverGoesThroughASwappedFolder(t *testing.T) {
	trash := homeTrash(t)
	outside := t.TempDir()
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(right, "d", "x"), "mine", goldenTime)
	if err := os.Link(filepath.Join(right, "d", "x"), filepath.Join(outside, "x")); err != nil {
		t.Fatal(err)
	}
	writeAt(t, filepath.Join(left, "d", "keep"), "k", goldenTime)
	s := scan(t, left, right, false)

	// The folder held open since the check, its path then swapped: trashFilesIn refuses.
	d := openTopT(t, filepath.Join(right, "d"))
	files := []file{fileNamed(t, filepath.Join(right, "d"), "x")}
	swapForLink(t, filepath.Join(right, "d"), outside)
	res := trashFilesIn(context.Background(), d, files, noProgress{})
	if res.err == nil || !strings.Contains(res.err.Error(), "no longer the folder that was checked") || len(res.trashed) != 0 {
		t.Fatalf("trashed %v: %v", res.trashed, res.err)
	}

	// And the run, which reopens the folder from the top, refuses it before.
	_, err := runSync(t, s, map[string]syncAction{"d/x": syncTrash, "d/keep": syncSkip})
	if err == nil || !strings.Contains(err.Error(), "is not the folder it was") {
		t.Fatalf("error %v", err)
	}
	if readFile(t, filepath.Join(outside, "x")) != "mine" || readFile(t, filepath.Join(right, "d.real", "x")) != "mine" {
		t.Error("a file was trashed")
	}
	assertInfos(t, trash)
}

// A folder only on one side whose file was edited in place to the same size is kept.
func TestSyncTrashRefusesAFolderEditedInPlace(t *testing.T) {
	homeTrash(t)
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(right, "only", "f"), "AAAA", goldenTime)
	s := scan(t, left, right, false)
	writeAt(t, filepath.Join(right, "only", "f"), "BBBB", goldenTime) // Same size, same time; a new change time
	_, err := runSync(t, s, map[string]syncAction{"only": syncTrash})
	if err == nil || !strings.Contains(err.Error(), "changed since the scan") {
		t.Fatalf("error %v", err)
	}
	if readFile(t, filepath.Join(right, "only", "f")) != "BBBB" {
		t.Error("trashed")
	}
}

// A folder only on one side, to trash, whose contents changed since the scan is kept.
func TestSyncTrashRefusesAFolderThatChanged(t *testing.T) {
	homeTrash(t)
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(right, "only", "sub", "a"), "a", goldenTime)
	s := scan(t, left, right, false)
	writeAt(t, filepath.Join(right, "only", "sub", "b"), "new since", goldenTime) // Deep: the folder itself is unchanged
	_, err := runSync(t, s, map[string]syncAction{"only": syncTrash})
	if err == nil || !strings.Contains(err.Error(), "changed since the scan") || !strings.Contains(err.Error(), "it holds 2 files") {
		t.Fatalf("error %v", err)
	}
	if readFile(t, filepath.Join(right, "only", "sub", "b")) != "new since" {
		t.Error("trashed")
	}
}

// A folder above that cannot be opened again after a deep walk ends its walk: what was
// read inside it is dropped, and it is blocked.
func TestScanDropsWhatAFolderReplacedOnTheWayBackHeld(t *testing.T) {
	left, right := syncTrees(t)
	rel := filepath.Join("a", "b", strings.Repeat("d/", fdDepth+2))
	writeAt(t, filepath.Join(left, rel, "f"), "new", goldenTime.Add(time.Hour))
	writeAt(t, filepath.Join(right, rel, "f"), "old", goldenTime)
	writeAt(t, filepath.Join(left, "z"), "z", goldenTime)
	swap := func() {
		if err := os.Rename(filepath.Join(left, "a", "b"), filepath.Join(left, "a", "b.old")); err != nil {
			t.Fatal(err)
		}
		mkdirs(t, left, filepath.Join("a", "b"))
	}
	s, err := scanTrees(context.Background(), left, right, fileID{}, fileID{}, false, &onCurrent{name: filepath.Join(rel, "f"), f: swap})
	if err == nil || !strings.Contains(err.Error(), "not the folder it was") {
		t.Fatalf("error %v", err)
	}
	for _, e := range s.entries {
		if strings.HasSuffix(e.rel, "/f") {
			t.Errorf("kept %s from a folder that was not read in full", e.rel)
		}
	}
	if !slices.ContainsFunc(s.entries, func(e syncEntry) bool { return e.state == syncBlocked }) {
		t.Errorf("nothing blocked: %v", states(s))
	}
	entryAt(t, s, "z") // The rest of the walk goes on
}

// A folder only on one side that holds a folder the scan cannot list (exec only: the other
// top could be bound below it) is never trashed; copying it is still allowed.
func TestSyncNeverTrashesAFolderNotReadInFull(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root lists anything")
	}
	homeTrash(t)
	left, right := syncTrees(t)
	writeAt(t, filepath.Join(right, "only", "locked", "inside", "f"), "f", goldenTime)
	locked := filepath.Join(right, "only", "locked")
	if err := os.Chmod(locked, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	s := scan(t, left, right, false)
	e := entryAt(t, s, "only")
	if !e.right.partial || !strings.Contains(e.why, "could not be read in full") {
		t.Fatalf("only: partial %v, %q", e.right.partial, e.why)
	}
	if err := allowSync(e, syncTrash); !errors.Is(err, errSyncPartial) {
		t.Errorf("trash allowed: %v", err)
	}
	if allowSync(e, syncToLeft) != nil {
		t.Error("copy refused")
	}
	// The run refuses it too, measuring again, even if handed the op.
	res, err := syncRun{left: left, right: right, ops: []syncOp{{entry: e, action: syncTrash}}}.work(context.Background(), noProgress{})
	if err == nil || !strings.Contains(err.Error(), "could not be read in full; not trashed") || len(res.(syncDoneMsg).trashed) != 0 {
		t.Fatalf("error %v", err)
	}
	if err := os.Chmod(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if readFile(t, filepath.Join(locked, "inside", "f")) != "f" {
		t.Error("trashed")
	}
}
