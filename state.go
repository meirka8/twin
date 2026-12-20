package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"syscall"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// state is what Twin remembers between sessions. Unlike the config, Twin writes it itself.
// A save changes only what this session changed and keeps the rest of the file, so that two
// Twins running at once do not undo each other: the favorites when they change, the right
// pane's directory on exit.
type state struct {
	// Favorites is nil until they are first saved, and the defaults are used then; an empty
	// list is saved as one, so that removing every favorite sticks.
	Favorites []string `json:"favorites"`
	RightDir  string   `json:"right_dir,omitempty"` // Where the right pane was; it reopens there
	// Frecency counts the visits to each local directory, for the favorites' Recent section
	// (see history.go). Saves add a session's visits to it (mergeState), never replace it.
	Frecency map[string]frecencyEntry `json:"frecency,omitempty"`
	// Tabs are both sides' tabs as Twin last quit (see tabs.go); nil before any Twin saved
	// them, when the right pane reopens on RightDir. RightDir is still written, the right
	// side's tab shown, for an older Twin. Like RightDir, the last Twin to quit writes them:
	// between two Twins, the last writer wins.
	Tabs *savedTabs `json:"tabs,omitempty"`
	// Remotes are the SFTP targets last connected to, newest first (see modal_connect.go):
	// host, user, port and folder, checked on load. Saves change them through mergeState.
	Remotes []savedRemote `json:"remotes,omitempty"`
}

// statePath returns $XDG_STATE_HOME/twin/state.json, or ~/.local/state/twin/state.json.
func statePath() (string, error) {
	dir, err := xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state"))
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "twin", "state.json"), nil
}

// readState reads the state file at path; a missing file is an empty state.
func readState(path string) (state, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return state{}, nil
	}
	if err != nil {
		return state{}, err
	}
	var st state
	if err := json.Unmarshal(data, &st); err != nil {
		return state{}, fmt.Errorf("%s: %w", path, err)
	}
	return st, nil
}

// stateSaves puts the saves of each state file in order. Commands finish in any order, and
// Bubble Tea does not wait for them when it quits, so a save carries a number taken when it
// was asked for, and one older than the last written to its file is dropped.
var stateSaves = struct {
	sync.Mutex
	asked int            // Numbers given out so far
	last  map[string]int // State file → number of the last save written to it
}{last: make(map[string]int)}

// nextSave numbers a save; a later one gets a higher number.
func nextSave() int {
	stateSaves.Lock()
	defer stateSaves.Unlock()
	stateSaves.asked++
	return stateSaves.asked
}

// updateState applies change to the state file at path: it reads the file, changes it and
// writes it back, unless a save numbered later than seq was written already. change also
// gets the number of the last save written to the file. A file that cannot be read is never
// written over, since that would lose what it holds.
func updateState(path string, seq int, change func(st *state, written int)) error {
	stateSaves.Lock()
	defer stateSaves.Unlock()
	if seq <= stateSaves.last[path] {
		return nil
	}
	unlock, err := lockState(path)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := readState(path)
	if err != nil {
		return fmt.Errorf("%w; not saved over it", err)
	}
	change(&st, stateSaves.last[path])
	if err := writeState(path, st); err != nil {
		return err
	}
	stateSaves.last[path] = seq
	return nil
}

// mergeState applies change to the state file at path, as updateState does, but whatever
// saves were written before: change must only add to the file (visits to the frecency) or
// take out of it, so that the order of two such saves does not matter, and none is dropped.
func mergeState(path string, change func(st *state)) error {
	stateSaves.Lock()
	defer stateSaves.Unlock()
	unlock, err := lockState(path)
	if err != nil {
		return err
	}
	defer unlock()
	st, err := readState(path)
	if err != nil {
		return fmt.Errorf("%w; not saved over it", err)
	}
	change(&st)
	return writeState(path, st)
}

// lockState takes an exclusive flock on path's lock file (state.json.lock, beside it) and
// returns what releases it. Other Twins take it around the same read, change and write, so
// that a save from one never lands between another's read and write and is lost: with the
// visits saved every few seconds, that would otherwise be frequent. stateSaves orders the
// saves within this Twin; the lock, the Twins on one machine. The lock file is left in
// place, empty: removing it would let two Twins lock two different files. It waits for the
// lock as long as it takes; lockFile can stop waiting.
func lockState(path string) (unlock func(), err error) {
	return lockFile(path, -1)
}

// errLockFile marks a lock file that is not one: a symbolic link or another kind of file. Waiting or trying again does not help.
var errLockFile = errors.New("not a lock file")

// lockFile takes an exclusive flock on path + ".lock", as lockState does, waiting at most
// wait for another program to release it (a negative wait: as long as it takes). The lock
// file is opened without following a symbolic link and must be a regular file.
func lockFile(path string, wait time.Duration) (unlock func(), err error) {
	lockPath := path + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	f, err := os.OpenFile(lockPath, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0o600)
	if errors.Is(err, unix.ELOOP) {
		return nil, fmt.Errorf("lock %s: %w: a symbolic link", lockPath, errLockFile)
	}
	if err != nil {
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	info, err := f.Stat()
	if err == nil {
		// The owner is not checked: the lock lives in the user's 0700 folder, and an NFS
		// home with idmapping can show the user's own file as nobody's.
		if !info.Mode().IsRegular() {
			err = fmt.Errorf("%w: not a regular file", errLockFile)
		}
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	deadline := time.Now().Add(wait)
	how := unix.LOCK_EX
	if wait >= 0 {
		how |= unix.LOCK_NB
	}
	for {
		err = unix.Flock(int(f.Fd()), how)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if errors.Is(err, unix.EWOULDBLOCK) && time.Now().Before(deadline) {
			time.Sleep(lockRetry)
			continue
		}
		break
	}
	if errors.Is(err, unix.EWOULDBLOCK) {
		err = fmt.Errorf("another program has held it for over %v", wait)
	}
	if err != nil {
		f.Close()
		return nil, fmt.Errorf("lock %s: %w", lockPath, err)
	}
	return func() { f.Close() }, nil // Closing the file releases the lock
}

// lockRetry is how long lockFile waits between two tries at a held lock.
const lockRetry = 20 * time.Millisecond

// writeState writes st to path through a temporary file, so that the file is never left
// half written.
func writeState(path string, st state) error {
	if err := writeStateFile(path, st); err != nil {
		return fmt.Errorf("save %s: %w", path, err)
	}
	return nil
}

func writeStateFile(path string, st state) error {
	data, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".state-*.json")
	if err != nil {
		return err
	}
	_, err = f.Write(append(data, '\n'))
	if err == nil {
		err = f.Sync() // On disk before the rename makes it the state file
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		if rmErr := os.Remove(f.Name()); rmErr != nil {
			err = errors.Join(err, rmErr)
		}
	}
	return err
}

type stateSavedMsg struct {
	err error
}

func (msg stateSavedMsg) apply(m *model) tea.Cmd { return m.reportError(msg.err) }

// setFavorites makes favs the favorites and returns the command that saves them. If the
// state file could not be read at start, the favorites are the defaults rather than the
// file's, so they are not saved: that would write over the file's once it is fixed.
func (m *model) setFavorites(favs []string) tea.Cmd {
	m.favorites = favs
	if m.statePath == "" {
		return nil
	}
	if m.stateUnread {
		return m.reportError(fmt.Errorf("favorites not saved: %s could not be read when Twin started; fix or remove it, then restart Twin", m.statePath))
	}
	path, seq, favs := m.statePath, nextSave(), slices.Clone(favs)
	m.favoritesSave = seq
	return func() tea.Msg {
		return stateSavedMsg{err: updateState(path, seq, func(st *state, _ int) { st.Favorites = favs })}
	}
}

// saveOnExit saves the state of the model Twin ended with, final, as the program's Run
// returned it: the right pane's directory, both sides' tabs, the visits not saved yet (see frecencyState),
// and the favorites if their last save has not been written. Once it has, they stay as they are in the file, which another Twin may have
// changed since. A directory of another source than the local filesystem is not saved,
// since a new session starts on the local one.
func saveOnExit(final tea.Model) error {
	m, ok := final.(model)
	if !ok || m.statePath == "" {
		return nil
	}
	return updateState(m.statePath, nextSave(), func(st *state, written int) {
		if _, local := m.rightPane.source.(localFS); local {
			st.RightDir = m.rightPane.path
		}
		st.Tabs = m.savedTabs()
		if m.favoritesSave > written {
			st.Favorites = slices.Clone(m.favorites)
		}
		if len(m.frecency.pending) > 0 {
			st.Frecency = addVisits(st.Frecency, m.frecency.pending, m.now())
		}
		for dir := range m.frecency.forgotten {
			delete(st.Frecency, dir)
		}
		m.remotesUnsaved(st)
	})
}

// startDir returns dir if it is a directory, and otherwise fallback: the directory the
// right pane was in may be gone, or on a drive no longer mounted.
func startDir(dir, fallback string) string {
	if info, err := os.Stat(dir); dir != "" && err == nil && info.IsDir() {
		return dir
	}
	return fallback
}
