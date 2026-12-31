package twin

import "sync/atomic"

// perfCounts counts the work a listing and a frame do, for the counting gates of
// perf_test.go: what grows with the folder (a statx an entry, one sort a listing, one
// owner lookup a uid) and what must not (styles and icons only for the rows shown).
type perfCounts struct {
	statx      atomic.Int64 // entryFiles: the statx of an entry
	linkStat   atomic.Int64 // entryFiles: the stat of a symlink's target
	readlink   atomic.Int64 // entryFiles: the readlink of a symlink
	sorts      atomic.Int64 // sortFiles
	entryStyle atomic.Int64 // styles.entry, once a name drawn
	icons      atomic.Int64 // iconOf
	entryNames atomic.Int64 // pane.entryNames: the entries looked at for a plugin's names
}

// perfHooks is nil except in the tests of perf_test.go, so in Twin a hook is one load and
// a branch not taken: `if c := perfHooks.Load(); c != nil { c.x.Add(1) }`.
var perfHooks atomic.Pointer[perfCounts]
