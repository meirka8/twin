package twin

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

// launch, which starts a program detached, and openFileCmd are in open.go.

type folderCreatedMsg struct {
	err        error
	paneID     int    // The pane that asked for the folder
	source     Source // Where the folder was created
	dirID      fileID // Identity of the directory it was created in
	folderPath string
	folderID   fileID // Identity of the folder made, for undo; zero if unknown
}

// apply puts the new folder on the undo stack and reloads every pane on the directory the
// folder was created in, whichever pane is active by then; the pane that asked for it gets
// the cursor on the new folder, if it is still there.
func (msg folderCreatedMsg) apply(m *model) tea.Cmd {
	if i := slices.Index(m.planning, msg.source); i >= 0 { // Made, or not: see newFolder
		m.planning = slices.Delete(slices.Clone(m.planning), i, i+1)
	}
	if msg.err != nil {
		return m.reportError(msg.err)
	}
	if msg.folderID.known() && localOnly("MkDir", msg.source) == nil {
		m.undo.push(mkdirUndo(msg.folderPath, msg.folderID))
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
		if s, ok := src.(*sftpSource); ok { // No identity, and so no undo: see sftp_write.go
			msg.err = s.mkdir(context.Background(), dir, name)
			return msg
		}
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
		} else {
			// What undo may remove. Read right after the mkdir: another program would have to
			// replace the folder in between for this to be another one, and undo removes only
			// an empty folder.
			msg.folderID = localID(path, false)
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
	// destID is the identity of destPath as the destination pane listed it (zero if its
	// source does not tell): the batch goes only into that folder, never into one put at
	// its path since (a drive unmounted from under it, a folder replaced).
	destID fileID
	// destReal is the real path the destination pane listed destPath as (pane.realDir), for
	// a remote destination: the plan, the dialog and the batch all go to that folder only.
	destReal string
	move     bool
}

// apply reports the rejected files and runs the batch, or first asks about its conflicts.
func (msg transferPlannedMsg) apply(m *model) tea.Cmd {
	for _, src := range []Source{msg.src, msg.dst} { // The plan is in: see holdsSource
		if i := slices.Index(m.planning, src); i >= 0 {
			m.planning = slices.Delete(slices.Clone(m.planning), i, i+1)
		}
	}
	var cmd tea.Cmd
	if len(msg.plan.rejected) > 0 {
		cmd = m.reportError(errors.New(strings.Join(msg.plan.rejected, "\n")))
	}
	c := newConflictModal(msg)
	if len(c.conflicts) > 0 {
		// Under any dialog opened while the batch was being planned: keys typed into that
		// dialog must not answer the overwrite questions. They come once it closes, and the
		// modal runs the batch when every conflict is decided.
		m.openBelow(c) // Armed once it is on top (see keyGuard)
		return cmd
	}
	return tea.Batch(cmd, c.run(m))
}

// planTransferInto checks a copy/move batch from src against destDir of dst, listed as
// destID and, for a remote destination, as the real folder destReal (pane.realDir, which an
// upload must still go to: see sftpSource.workFolder), without touching any file; Update
// then resolves conflicts and runs the batch.
func planTransferInto(src Source, files []file, dst Source, destDir string, destID fileID, destReal string, move bool) tea.Cmd {
	return func() tea.Msg {
		msg := transferPlannedMsg{src: src, dst: dst, destPath: destDir, destID: destID, destReal: destReal, move: move}
		if err := transferSources(move, src, dst); err != nil {
			msg.plan.rejected = []string{err.Error()}
			return msg
		}
		if err := checkDestFolder(destDir, destID, move); err != nil {
			msg.plan.rejected = []string{err.Error()}
			return msg
		}
		if s, ok := dst.(*sftpSource); ok { // An upload: the destination is the server's
			msg.plan = planUpload(src, files, s, destDir, destReal)
			return msg
		}
		msg.plan = planBatch(src, files, destDir)
		return msg
	}
}

// errDestReplaced is a destination folder that is no longer the one the pane listed.
var errDestReplaced = errors.New("is not the folder it was any more (replaced, or a drive unmounted from it); reload and try again")

// checkDestFolder returns an error unless the local folder destDir is still destID, when
// that is known: the check at plan time, which the batch makes again when it opens it.
func checkDestFolder(destDir string, destID fileID, move bool) error {
	if !destID.known() {
		return nil
	}
	if now := localID(destDir, true); !destID.same(now) {
		return fmt.Errorf("%s: %s %w; nothing was %s", transferAction(move), destDir, errDestReplaced, transferred(move))
	}
	return nil
}

type fileOperationMsg struct { // For copy/move
	err  error
	move bool
	// placed are the items that went through whole, with where each was and is now (see
	// transferBatch); a move's go on the undo stack.
	placed []placedItem
	merged int    // Directories merged into existing ones, which undo cannot take apart
	notice string // Said in the status bar though nothing failed (see batchResult)
}

// apply puts a move's items on the undo stack and reloads both panes, even after a failure:
// part of the batch may have gone through. A pane inside a directory that was moved away
// goes up to the nearest one that is left.
func (msg fileOperationMsg) apply(m *model) tea.Cmd {
	if msg.move && len(msg.placed) > 0 {
		m.undo.push(moveUndo(msg.placed, msg.merged))
	}
	cmd := m.reportError(msg.err)
	if msg.notice != "" {
		cmd = tea.Batch(cmd, m.notify(msg.notice))
	}
	return tea.Batch(cmd, m.leftPane.refreshCmd(""), m.rightPane.refreshCmd(""))
}

// quitWait is how long Twin waits on quitting for the jobs it cancels to clean up after
// themselves (see jobManager.stop).
const quitWait = 5 * time.Second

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
	return readLimited(context.Background(), f, limit)
}

// readLimited is readHead of the open r, stopping with ctx's error once ctx ends (checked
// between reads: a read the source blocks in ends when it returns).
func readLimited(ctx context.Context, r io.Reader, limit int) (_ []byte, more bool, err error) {
	content, err := io.ReadAll(io.LimitReader(ctxReader{ctx: ctx, r: r}, int64(limit)+1)) // One byte over tells there is more
	if err != nil {
		return nil, false, err
	}
	if len(content) <= limit {
		return content, false, nil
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

// writeClipboard puts text on the system clipboard; tests stub it, so that they never
// touch the real one.
var writeClipboard = clipboard.WriteAll

// copyToClipboardCmd puts text on the clipboard: the system's (writeClipboard), else the
// terminal's through OSC 52. In a Session (session.go) it is the host's, else the system's,
// and a failure is reported, since no terminal reads an OSC 52 there.
func copyToClipboardCmd(text string) tea.Cmd {
	h := activeHost.Load() // The session's as the command is made, not when it runs
	return func() tea.Msg {
		if h != nil {
			return h.copy(text)
		}
		if err := writeClipboard(text); err != nil {
			// No clipboard tool (wl-copy, xclip, xsel): ask the terminal to set the clipboard
			// with OSC 52. Whether it does cannot be known, so there is nothing to report.
			return tea.SetClipboard(text)()
		}
		return nil
	}
}

// clipboardFailedMsg is a Session's clipboard that failed.
type clipboardFailedMsg struct{ err error }

func (msg clipboardFailedMsg) apply(m *model) tea.Cmd { return m.reportError(msg.err) }
