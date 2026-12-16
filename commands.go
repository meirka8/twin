package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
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
	folderPath string
}

// apply reloads the active pane with the cursor on the new folder.
func (msg folderCreatedMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		return m.reportError(msg.err)
	}
	return m.activePane().reloadCmd(msg.folderPath)
}

func createFolderCmd(src Source, path string) tea.Cmd {
	return func() tea.Msg {
		if err := localOnly("MkDir", src); err != nil {
			return folderCreatedMsg{err: err}
		}
		err := os.Mkdir(path, 0755)
		return folderCreatedMsg{err: err, folderPath: path}
	}
}

type fileDeletedMsg struct {
	err error
}

// apply reloads the active pane, even after a failure: some of the files may be gone.
func (msg fileDeletedMsg) apply(m *model) tea.Cmd {
	cmd := m.reportError(msg.err)
	p := m.activePane()
	// Adjust cursor if it's out of bounds after deletion
	if p.cursor >= len(p.files)-1 && p.cursor > 0 {
		p.cursor--
	}
	return tea.Batch(cmd, p.reloadCmd(""))
}

func deleteFilesCmd(src Source, files []file) tea.Cmd {
	return func() tea.Msg {
		if err := localOnly("Delete", src); err != nil {
			return fileDeletedMsg{err: err}
		}
		var errors []string
		for _, f := range files {
			if f.IsParent {
				continue // Never delete the parent through its ".." entry
			}
			var err error
			if f.IsDir && !f.IsSymlink { // A link is removed, never what it points to
				err = os.RemoveAll(f.Path)
			} else {
				err = os.Remove(f.Path)
			}
			if err != nil {
				errors = append(errors, fmt.Sprintf("%s: %v", f.Name, err))
			}
		}
		if len(errors) > 0 {
			return fileDeletedMsg{err: fmt.Errorf("failed to delete: %s", strings.Join(errors, ", "))}
		}
		return fileDeletedMsg{err: nil}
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
	return tea.Batch(cmd, c.run())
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
func (msg fileOperationMsg) apply(m *model) tea.Cmd {
	cmd := m.reportError(msg.err)
	return tea.Batch(cmd, m.leftPane.reloadCmd(""), m.rightPane.reloadCmd(""))
}

func transferFilesCmd(src Source, files []file, dst Source, destDir string, move bool) tea.Cmd {
	return func() tea.Msg {
		if err := localOnly(transferAction(move), src, dst); err != nil {
			return fileOperationMsg{err: err}
		}
		return fileOperationMsg{err: transferFiles(files, destDir, move)}
	}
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

func (msg driveUnmountedMsg) apply(m *model) tea.Cmd {
	if msg.err != nil {
		return m.reportError(msg.err)
	}
	m.drives = getMountedDrives() // The favorites list clamps its cursor to the new list
	return nil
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

func copyToClipboardCmd(text string) tea.Cmd {
	return func() tea.Msg {
		if err := clipboard.WriteAll(text); err != nil {
			// No clipboard tool (wl-copy, xclip, xsel): ask the terminal to set the clipboard
			// with OSC 52. Whether it does cannot be known, so there is nothing to report.
			return tea.SetClipboard(text)()
		}
		return nil
	}
}
