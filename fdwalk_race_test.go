package main

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// The walks under attack: another local user who may write into a tree swaps a folder in
// it for a symlink to a folder outside (renameat2 RENAME_EXCHANGE, as fast as it can) while
// Twin copies, moves, merges or deletes the tree. Nothing outside the tree may be read,
// changed or removed. The swap is a race, so each walk runs many times: for a time budget
// by default, and TWIN_RACE_HEAVY=1 runs thousands of times (minutes).

const raceFiles = 16

// raceBudget is how many times each walk runs at most, and for how long.
func raceBudget() (int, time.Duration) {
	if os.Getenv("TWIN_RACE_HEAVY") != "" {
		return 3000, 10 * time.Minute
	}
	return 250, 700 * time.Millisecond
}

// raceTree is one round: base holds victim/ (raceFiles files "victim", outside the tree),
// src/item/sub/ (raceFiles files "tree") with src/item/swap, a symlink to victim/, and
// dst/, empty.
type raceTree struct{ base, victim, src, dst string }

func newRaceTree(t *testing.T, root string, i int) raceTree {
	t.Helper()
	base := filepath.Join(root, fmt.Sprint(i))
	r := raceTree{base: base, victim: filepath.Join(base, "victim"), src: filepath.Join(base, "src"), dst: filepath.Join(base, "dst")}
	mkdirs(t, base, "victim", "src/item/sub", "dst")
	for n := range raceFiles {
		writeFiles(t, r.victim, "victim", fmt.Sprintf("f%02d", n))
		writeFiles(t, filepath.Join(r.src, "item", "sub"), "tree", fmt.Sprintf("f%02d", n))
	}
	symlink(t, r.victim, filepath.Join(r.src, "item", "swap"))
	return r
}

// racer exchanges the folder a with the symlink b over and over until the returned stop is
// called. stop puts the folder back at a if the last exchange left the link there.
func racer(a, b string) (stop func()) {
	var done atomic.Bool
	var wg sync.WaitGroup
	wg.Go(func() {
		for !done.Load() {
			_ = unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE) // Gone once moved: fine
		}
	})
	return func() {
		done.Store(true)
		wg.Wait()
		if info, err := os.Lstat(a); err == nil && info.Mode()&fs.ModeSymlink != 0 {
			_ = unix.Renameat2(unix.AT_FDCWD, a, unix.AT_FDCWD, b, unix.RENAME_EXCHANGE)
		}
	}
}

// checkUntouched fails the test unless victim still holds exactly its raceFiles files, as
// they were, and no file under dst has a victim's contents (it was read).
func (r raceTree) checkUntouched(t *testing.T, round int) {
	t.Helper()
	entries, err := os.ReadDir(r.victim)
	if err != nil {
		t.Fatalf("round %d: %v", round, err)
	}
	if len(entries) != raceFiles {
		t.Fatalf("round %d: the folder outside the tree has %d entries, want %d", round, len(entries), raceFiles)
	}
	for n := range raceFiles {
		path := filepath.Join(r.victim, fmt.Sprintf("f%02d", n))
		if b, err := os.ReadFile(path); err != nil || string(b) != "victim" {
			t.Fatalf("round %d: %s outside the tree was changed or removed: %q, %v", round, path, b, err)
		}
	}
	_ = filepath.WalkDir(r.dst, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Type().IsRegular() {
			if b, err := os.ReadFile(p); err == nil && string(b) == "victim" {
				t.Fatalf("round %d: %s is a copy of a file outside the tree", round, p)
			}
		}
		return nil
	})
}

// racingProgress starts the racer: at the start of the batch, or, if late, once every
// file of the batch is done, so that the race falls on what a batch does last (the removal
// of the sources of a move across filesystems).
type racingProgress struct {
	noProgress
	late         bool
	total, files atomic.Int64
	once         sync.Once
	begin        func()
}

func (p *racingProgress) start(_, files int64) {
	p.total.Store(files)
	if !p.late {
		p.once.Do(p.begin)
	}
}

func (p *racingProgress) addFiles(n int64) {
	if p.files.Add(n) >= p.total.Load() && p.late {
		p.once.Do(p.begin)
	}
}

// raceRounds runs op on a new tree, with the racer swapping the folder at sub(r) and the
// link at swap(r), until the budget is spent, checking after each round. Every other round
// the racer starts late (see racingProgress).
func raceRounds(t *testing.T, sub, swap func(r raceTree) string, setup func(r raceTree), op func(r raceTree, prog progress)) {
	t.Helper()
	root := realDir(t, t.TempDir())
	n, budget := raceBudget()
	deadline := time.Now().Add(budget)
	rounds := 0
	for i := 0; i < n && (i < 20 || time.Now().Before(deadline)); i++ {
		r := newRaceTree(t, root, i)
		if setup != nil {
			setup(r)
		}
		stop := func() {}
		prog := &racingProgress{late: i%2 == 1, begin: func() { stop = racer(sub(r), swap(r)) }}
		op(r, prog)
		stop()
		r.checkUntouched(t, i)
		if err := removeTree(r.base); err != nil {
			t.Fatal(err)
		}
		rounds++
	}
	t.Logf("%d rounds", rounds)
}

func srcSub(r raceTree) string  { return filepath.Join(r.src, "item", "sub") }
func srcSwap(r raceTree) string { return filepath.Join(r.src, "item", "swap") }

func TestRaceCopyNeverReadsOutsideTheTree(t *testing.T) {
	raceRounds(t, srcSub, srcSwap, nil, func(r raceTree, prog progress) {
		_ = transferFiles(context.Background(), cleanBatch(fileNamed(t, r.src, "item")), r.dst, false, copyOptions{verify: true, preserveOwner: true}, prog)
	})
}

// A move on one filesystem onto a folder the user chose to overwrite merges, entry by
// entry, into it: never an entry of a folder swapped in.
func TestRaceMergeNeverMovesFromOutsideTheTree(t *testing.T) {
	raceRounds(t, srcSub, srcSwap, func(r raceTree) {
		mkdirs(t, r.dst, "item/sub")
		writeFiles(t, filepath.Join(r.dst, "item", "sub"), "old", "old")
	}, func(r raceTree, prog progress) {
		f := fileNamed(t, r.src, "item")
		it := transferItem{file: f, replace: true, dstID: localID(filepath.Join(r.dst, "item"), false)}
		_ = transferFiles(context.Background(), []transferItem{it}, r.dst, true, copyOptions{}, prog)
	})
}

// The bug the safety-auditor reproduced: a move across filesystems removed a file outside
// the tree, through a folder swapped for a symlink between its check and the unlink.
func TestRaceMoveAcrossDevicesNeverRemovesOutsideTheTree(t *testing.T) {
	simulateCrossDevice(t)
	raceRounds(t, srcSub, srcSwap, nil, func(r raceTree, prog progress) {
		_ = transferFiles(context.Background(), cleanBatch(fileNamed(t, r.src, "item")), r.dst, true, copyOptions{}, prog)
	})
}

// The same, across real filesystems (TWIN_XDEV_DIR).
func TestRaceMoveAcrossRealDevicesNeverRemovesOutsideTheTree(t *testing.T) {
	xdev := xdevDir(t)
	raceRounds(t, srcSub, srcSwap, nil, func(r raceTree, prog progress) {
		dst, err := os.MkdirTemp(xdev, "dst-")
		if err != nil {
			t.Fatal(err)
		}
		_ = transferFiles(context.Background(), cleanBatch(fileNamed(t, r.src, "item")), dst, true, copyOptions{}, prog)
		_ = filepath.WalkDir(dst, func(p string, d fs.DirEntry, err error) error {
			if err == nil && d.Type().IsRegular() {
				if b, err := os.ReadFile(p); err == nil && string(b) == "victim" {
					t.Fatalf("%s is a copy of a file outside the tree", p)
				}
			}
			return nil
		})
		if err := removeTree(dst); err != nil {
			t.Fatal(err)
		}
	})
}

func TestRaceDeleteNeverRemovesOutsideTheTree(t *testing.T) {
	raceRounds(t, srcSub, srcSwap, nil, func(r raceTree, prog progress) {
		_ = deleteFiles(context.Background(), localFS{}, r.src, []file{fileNamed(t, r.src, "item")}, prog)
	})
}

// Deleting for good from the trash browser walks the item in files/ by descriptor too.
func TestRaceTrashDeleteNeverRemovesOutsideTheTree(t *testing.T) {
	trash := homeTrash(t)
	var name string
	inTrash := func(r raceTree, entry string) string { return filepath.Join(trash, "files", name, entry) }
	raceRounds(t, func(r raceTree) string { return inTrash(r, "sub") }, func(r raceTree) string { return inTrash(r, "swap") },
		func(r raceTree) {
			it, err := trashFile(context.Background(), fileNamed(t, r.src, "item"))
			if err != nil {
				t.Fatal(err)
			}
			name = it.name
		}, func(r raceTree, prog progress) {
			entries, err := listTrash(trash)
			if err != nil && !errors.Is(err, fs.ErrNotExist) {
				t.Fatal(err)
			}
			_, _ = removeTrashEntries(context.Background(), entries, prog)
		})
}
