package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
	"github.com/atotto/clipboard"
)

// Commands that do I/O off the UI thread and report back with a message. The pane's own
// listing command, loadDirectoryCmd, is in pane.go.

// The commands below that change files or hand them to another program check their
// sources with localOnly themselves, although the shortcuts refuse earlier for the user's
// sake: a path of another source must never reach the disk.

// launch opens path with its default application. Tests replace it, so that they never start
// one.
var launch = func(path string) error { return exec.Command("xdg-open", path).Run() }

type fileOpenedMsg struct {
	err error
}

func (msg fileOpenedMsg) apply(m *model) tea.Cmd { return m.reportError(msg.err) }

// openFileCmd opens the file at path of src with its default application.
func openFileCmd(src Source, path string) tea.Cmd {
	return func() tea.Msg {
		if err := localOnly("Open", src); err != nil {
			return fileOpenedMsg{err: err}
		}
		if err := launch(path); err != nil {
			return fileOpenedMsg{err: fmt.Errorf("open %s: %w", filepath.Base(path), err)}
		}
		return fileOpenedMsg{}
	}
}

type folderCreatedMsg struct {
	err        error
	paneID     int    // The pane that asked for the folder
	source     Source // Where the folder was created
	dirID      fileID // Identity of the directory it was created in
	folderPath string
}

// apply reloads every pane on the directory the folder was created in, whichever pane is
// active by then; the pane that asked for it gets the cursor on the new folder, if it is
// still there.
func (msg folderCreatedMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		return m.reportError(msg.err)
	}
	var cmds []tea.Cmd
	for _, p := range m.panesShowing(msg.source, filepath.Dir(msg.folderPath), msg.dirID) {
		focus := ""
		if p.id == msg.paneID {
			focus = msg.folderPath
		}
		cmds = append(cmds, p.reloadCmd(focus))
	}
	return tea.Batch(cmds...)
}

// createFolderCmd creates the folder name in directory dir of src for the pane with
// paneID. The name must be one entry of dir (checkFolderName), checked here as well as
// where it is typed.
func createFolderCmd(paneID int, src Source, dir, name string) tea.Cmd {
	return func() tea.Msg {
		path := filepath.Join(dir, name)
		msg := folderCreatedMsg{paneID: paneID, source: src, folderPath: path}
		if err := localOnly("MkDir", src); err != nil {
			msg.err = err
			return msg
		}
		if err := checkFolderName(name); err != nil {
			msg.err = err
			return msg
		}
		if err := os.Mkdir(path, 0755); err != nil {
			msg.err = fmt.Errorf("create folder: %w", err)
		}
		msg.dirID = localID(dir, true)
		return msg
	}
}

type fileDeletedMsg struct {
	err     error
	source  Source
	dir     string              // The directory the files were deleted from
	dirID   fileID              // Its identity, to find it under another path
	deleted map[string]struct{} // Paths of the files that are gone
}

// apply drops the deleted files from both selections and reloads both panes, even after a
// failure: some of the files may be gone. A pane on the directory the files were deleted
// from, under any path, whose cursor was on a deleted file gets it on the nearest entry
// that is still there, the next one first. A pane inside a deleted directory goes up to
// the nearest one that is left.
func (msg fileDeletedMsg) apply(m *model) tea.Cmd {
	cmds := []tea.Cmd{m.reportError(msg.err)}
	showing := m.panesShowing(msg.source, msg.dir, msg.dirID)
	for _, p := range m.panes() {
		focus := ""
		if slices.Contains(showing, p) {
			gone := msg.goneFrom(p.path)
			kept := make(map[string]fileID, len(p.selected))
			for path, id := range p.selected {
				if !gone(path) {
					kept[path] = id
				}
			}
			p.selected = kept
			focus = p.survivorNearCursor(gone)
		}
		cmds = append(cmds, p.refreshCmd(focus))
	}
	return tea.Batch(cmds...)
}

// goneFrom tells whether a path in dir, the directory the files were deleted from under
// this or another path, is one of the deleted files. It goes by name, never by the file's
// identity: a hard link of a deleted file is another entry, and it is still there.
func (msg fileDeletedMsg) goneFrom(dir string) func(path string) bool {
	return func(path string) bool {
		if filepath.Dir(path) != dir {
			return false
		}
		_, ok := msg.deleted[filepath.Join(msg.dir, filepath.Base(path))]
		return ok
	}
}

// survivorNearCursor returns the path of the entry nearest the cursor that is not gone,
// looking down before up, or "" if the cursor's own entry is not gone (a reload keeps the
// cursor on it) or nothing is left.
func (p pane) survivorNearCursor(gone func(path string) bool) string {
	f, ok := p.cursorFile()
	if !ok || !gone(f.Path) {
		return ""
	}
	for d := 1; p.cursor+d < len(p.files) || p.cursor-d >= 0; d++ {
		for _, i := range []int{p.cursor + d, p.cursor - d} {
			if i >= 0 && i < len(p.files) && !gone(p.files[i].Path) {
				return p.files[i].Path
			}
		}
	}
	return ""
}

// deleteFilesCmd deletes files, the entries of dir of src, for good. It goes on after a
// failure, so a failed batch leaves the files it did not reach and the part of a directory
// it could not remove; each failure is a line of the error.
func deleteFilesCmd(src Source, dir string, files []file) tea.Cmd {
	return func() tea.Msg {
		msg := fileDeletedMsg{source: src, dir: dir, deleted: make(map[string]struct{})}
		if err := localOnly("Delete", src); err != nil {
			msg.err = err
			return msg
		}
		msg.dirID = localID(dir, true)
		var errs []error
		for _, f := range files {
			if f.IsParent {
				continue // Never delete the parent through its ".." entry
			}
			if err := unchanged(f); err != nil { // Never a file the user did not see
				errs = append(errs, err)
				continue
			}
			var err error
			if f.IsDir && !f.IsSymlink { // A link is removed, never what it points to
				err = os.RemoveAll(f.Path)
			} else {
				err = os.Remove(f.Path)
			}
			if err != nil {
				errs = append(errs, fmt.Errorf("delete %s: %w", f.Name, err))
				continue
			}
			msg.deleted[f.Path] = struct{}{}
		}
		msg.err = errors.Join(errs...)
		return msg
	}
}

// transferAction names a copy or a move for messages.
func transferAction(move bool) string {
	if move {
		return "Move"
	}
	return "Copy"
}

type transferPlannedMsg struct {
	plan     batchPlan
	src, dst Source // Where the files come from, and where they go
	destPath string
	move     bool
}

// apply reports the rejected files and runs the batch, or first asks about its conflicts.
func (msg transferPlannedMsg) apply(m *model) tea.Cmd {
	var cmd tea.Cmd
	if len(msg.plan.rejected) > 0 {
		cmd = m.reportError(errors.New(strings.Join(msg.plan.rejected, "\n")))
	}
	c := conflictModal{conflicts: msg.plan.conflicts, clean: msg.plan.clean, src: msg.src, dst: msg.dst, dest: msg.destPath, move: msg.move}
	if len(c.conflicts) > 0 {
		// Under any dialog opened while the batch was being planned: keys typed into that
		// dialog must not answer the overwrite questions. They come once it closes, and the
		// modal runs the batch when every conflict is decided.
		m.modals = slices.Insert(slices.Clone(m.modals), 0, modal(c))
		return cmd
	}
	return tea.Batch(cmd, c.run(m))
}

// planTransferCmd checks a copy/move batch from src against destDir of dst without touching
// any file; Update then resolves conflicts and runs transferFilesCmd for the whole batch.
func planTransferCmd(src Source, files []file, dst Source, destDir string, move bool) tea.Cmd {
	return func() tea.Msg {
		msg := transferPlannedMsg{src: src, dst: dst, destPath: destDir, move: move}
		if err := localOnly(transferAction(move), src, dst); err != nil {
			msg.plan.rejected = []string{err.Error()}
			return msg
		}
		msg.plan = planBatch(files, destDir)
		return msg
	}
}

type fileOperationMsg struct { // For copy/move
	err error
}

// apply reloads both panes, even after a failure: part of the batch may have gone through.
// A pane inside a directory that was moved away goes up to the nearest one that is left.
func (msg fileOperationMsg) apply(m *model) tea.Cmd {
	cmd := m.reportError(msg.err)
	return tea.Batch(cmd, m.leftPane.refreshCmd(""), m.rightPane.refreshCmd(""))
}

// transferFilesCmd copies or moves items from src into destDir of dst as a job of jobs, so
// that quitting cancels it (see jobSet).
func transferFilesCmd(jobs *jobSet, src Source, items []transferItem, dst Source, destDir string, move bool) tea.Cmd {
	return func() tea.Msg {
		if err := localOnly(transferAction(move), src, dst); err != nil {
			return fileOperationMsg{err: err}
		}
		ctx, end := jobs.begin()
		defer end()
		return fileOperationMsg{err: transferFiles(ctx, items, destDir, move, noProgress{})}
	}
}

// quitWait is how long Twin waits on quitting for the copies and moves it cancels to clean
// up after themselves.
const quitWait = 5 * time.Second

// jobSet keeps the copies and moves that are running, so that quitting can cancel them and
// wait for each to remove its temporary file (the job engine will replace it). Its methods
// are safe from any goroutine; a nil jobSet runs jobs that nothing cancels.
type jobSet struct {
	mu      sync.Mutex
	stopped bool
	next    int
	running map[int]runningJob
}

type runningJob struct {
	cancel context.CancelFunc
	done   chan struct{} // Closed when the job has ended
}

func newJobSet() *jobSet { return &jobSet{running: make(map[int]runningJob)} }

// begin starts a job: ctx is cancelled when Twin quits, and end must be called once the
// job is over. After stop, the job's ctx is cancelled from the start.
func (s *jobSet) begin() (ctx context.Context, end func()) {
	ctx, cancel := context.WithCancel(context.Background())
	if s == nil {
		return ctx, cancel
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		cancel()
		return ctx, cancel
	}
	id, done := s.next, make(chan struct{})
	s.next++
	s.running[id] = runningJob{cancel: cancel, done: done}
	return ctx, func() {
		cancel()
		s.mu.Lock()
		delete(s.running, id)
		s.mu.Unlock()
		close(done)
	}
}

// stop cancels every job, and every job begun later, and waits for them to end for at most
// timeout. It reports whether they all ended.
func (s *jobSet) stop(timeout time.Duration) bool {
	if s == nil {
		return true
	}
	s.mu.Lock()
	s.stopped = true
	jobs := slices.Collect(maps.Values(s.running))
	s.mu.Unlock()
	for _, j := range jobs {
		j.cancel()
	}
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	for _, j := range jobs {
		select {
		case <-j.done:
		case <-deadline.C:
			return false
		}
	}
	return true
}

// previewLimit is how much of a file the preview reads and shows.
const previewLimit = 100 * 1024

// readHead reads at most limit bytes from the start of the file at path of src, without
// splitting a UTF-8 character at the end; more reports whether the file goes on.
func readHead(src Source, path string, limit int) (_ []byte, more bool, err error) {
	f, err := src.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer f.Close()
	content, err := io.ReadAll(io.LimitReader(f, int64(limit)+1)) // One byte over tells there is more
	if err != nil || len(content) <= limit {
		return content, false, err
	}
	content = content[:limit]
	for i := len(content) - 1; i >= max(len(content)-utf8.UTFMax, 0); i-- {
		if utf8.RuneStart(content[i]) {
			if !utf8.FullRune(content[i:]) {
				content = content[:i]
			}
			break
		}
	}
	return content, true, nil
}

type driveUnmountedMsg struct {
	err       error
	drivePath string
}

// apply rereads the drives after an unmount.
func (msg driveUnmountedMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		return m.reportError(msg.err)
	}
	return refreshDrivesCmd()
}

// drivesMsg is the list of drives from refreshDrivesCmd.
type drivesMsg struct {
	drives []string
	err    error
}

// apply installs the drives; the favorites list clamps its cursor to the new list. A list
// that could not be read leaves the old one.
func (msg drivesMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		return m.reportError(msg.err)
	}
	m.drives = msg.drives
	return nil
}

// refreshDrivesCmd reads the mounted drives again.
func refreshDrivesCmd() tea.Cmd {
	return func() tea.Msg {
		drives, err := getMountedDrives()
		return drivesMsg{drives: drives, err: err}
	}
}

func unmountDriveCmd(path string) tea.Cmd {
	return func() tea.Msg {
		out, err := exec.Command("umount", path).CombinedOutput()
		if err != nil {
			if detail := strings.TrimSpace(string(out)); detail != "" {
				err = errors.New(detail) // umount's own message names the reason
			}
			err = fmt.Errorf("unmount %s: %w", path, err)
		}
		return driveUnmountedMsg{err: err, drivePath: path}
	}
}

// writeClipboard puts text on the system clipboard; tests stub it, so that they never
// touch the real one.
var writeClipboard = clipboard.WriteAll

func copyToClipboardCmd(text string) tea.Cmd {
	return func() tea.Msg {
		if err := writeClipboard(text); err != nil {
			// No clipboard tool (wl-copy, xclip, xsel): ask the terminal to set the clipboard
			// with OSC 52. Whether it does cannot be known, so there is nothing to report.
			return tea.SetClipboard(text)()
		}
		return nil
	}
}
