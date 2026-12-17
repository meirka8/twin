package main

// cd-on-exit: with --cwd-file PATH (or TWIN_CWD_FILE), Twin writes the active pane's
// directory into PATH when it ends, and the shell function of shell_init.go changes to it.
//
// Rules:
//   - The file is written after the program ends, whichever way it ended (Quit, SIGHUP,
//     SIGTERM, an error), as long as there is a final model; after a panic there is none and
//     the file is left as it was.
//   - The directory is the active pane's when it is on the local filesystem, pane.back (the
//     local directory it came from; "" is the home directory, as leaving does) on a
//     nestedSource (trash, search results), and nothing for any other source.
//   - The file is created O_EXCL with mode 0600 when missing. An existing one is opened
//     O_PATH|O_NOFOLLOW first, which opens nothing, and opened for writing (through
//     /proc/self/fd, then checked to be the same file) only when fstat says an empty regular
//     file owned by the user with one link. So a planted symlink, even a dangling one, is
//     never written through; a hard link to another file, a FIFO, a device, someone else's
//     file or a file with something in it is refused; and a FIFO's reader is never woken.
//   - The content is the path's bytes, no newline: a name may end in one. Write, fsync. On a
//     failure the file is emptied again (a cut path could name a folder above the one
//     meant), so the shell stays where it was.

import (
	"errors"
	"fmt"
	"io"
	"os"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// cwdFileEnv names the variable that does what --cwd-file does. Twin removes it from its own
// environment at start, so a program it runs (a shell, an editor, another Twin) does not write
// the file.
const cwdFileEnv = "TWIN_CWD_FILE"

// cwdFileOwner is who must own the cwd file; tests change it.
var cwdFileOwner = os.Geteuid

// exitDir is the directory cd-on-exit hands to the shell for the final model, and false when
// there is none.
func exitDir(final tea.Model) (string, bool) {
	m, ok := final.(model)
	if !ok {
		return "", false
	}
	p := m.activePane()
	if isLocal(p.source) {
		return p.path, p.path != ""
	}
	if _, nested := p.source.(nestedSource); nested {
		dir := p.backDir()
		return dir, dir != ""
	}
	return "", false
}

// writeExitDir writes the final model's directory into the cwd file at path; nothing when
// path is "" or there is no directory.
func writeExitDir(path string, final tea.Model) error {
	if path == "" {
		return nil
	}
	dir, ok := exitDir(final)
	if !ok {
		return nil
	}
	return writeCwdFile(path, dir)
}

// writeCwdFile replaces the content of the file at path with dir; see the rules above.
func writeCwdFile(path, dir string) error {
	f, err := openCwdFile(path)
	if err != nil {
		return err
	}
	werr := fillCwdFile(f, dir)
	if cerr := f.Close(); werr == nil && cerr != nil {
		werr = fmt.Errorf("could not write the directory to %s: %w", path, cerr)
	}
	return werr
}

// openCwdFile opens the cwd file for writing, creating it if it is missing, and checks it.
// An existing file is looked at through an O_PATH descriptor first, which opens nothing (a
// FIFO's reader is not woken, a device's driver not called), and opened for writing through
// /proc/self/fd only once it passed; the file opened must be the one checked.
func openCwdFile(path string) (*os.File, error) {
	var fd int
	var err error
	created := false
	for range 2 { // Created by someone else between the two opens: look at it once more
		err = ignoringEINTR(func() (e error) {
			fd, e = unix.Open(path, unix.O_PATH|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
			return e
		})
		if !errors.Is(err, unix.ENOENT) {
			break
		}
		err = ignoringEINTR(func() (e error) {
			fd, e = unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC|unix.O_NOCTTY, 0o600)
			return e
		})
		if !errors.Is(err, unix.EEXIST) {
			created = err == nil
			break
		}
	}
	if err != nil {
		return nil, fmt.Errorf("could not open %s to write the directory: %w", path, err)
	}
	st, err := checkCwdFile(fd, path)
	if err != nil || created {
		if err != nil {
			_ = unix.Close(fd)
			return nil, err
		}
		return os.NewFile(uintptr(fd), path), nil
	}
	// The O_PATH descriptor passed: open the same file for writing through it.
	var wfd int
	err = ignoringEINTR(func() (e error) {
		wfd, e = unix.Open(fmt.Sprintf("/proc/self/fd/%d", fd), unix.O_WRONLY|unix.O_CLOEXEC|unix.O_NOCTTY|unix.O_NONBLOCK, 0)
		return e
	})
	_ = unix.Close(fd) // An O_PATH descriptor: closing it writes nothing
	if err != nil {
		return nil, fmt.Errorf("could not open %s to write the directory: %w", path, err)
	}
	wst, err := checkCwdFile(wfd, path)
	if err == nil && (wst.Dev != st.Dev || wst.Ino != st.Ino) {
		err = fmt.Errorf("did not write the directory to %s: it was replaced while Twin looked at it", path)
	}
	if err != nil {
		_ = unix.Close(wfd)
		return nil, err
	}
	return os.NewFile(uintptr(wfd), path), nil
}

// checkCwdFile returns the status of the cwd file open as fd, or why it is not one to write
// the directory into.
func checkCwdFile(fd int, path string) (unix.Stat_t, error) {
	var st unix.Stat_t
	if err := ignoringEINTR(func() error { return unix.Fstat(fd, &st) }); err != nil {
		return st, fmt.Errorf("could not check %s: %w", path, err)
	}
	if why := cwdFileRefusal(st); why != "" {
		return st, fmt.Errorf("did not write the directory to %s: %s", path, why)
	}
	return st, nil
}

// cwdFileRefusal says why a file with the status st is not one to write the directory into,
// "" if it is. It must be new or empty, as mktemp makes it: Twin never empties a file that
// holds something.
func cwdFileRefusal(st unix.Stat_t) string {
	switch {
	case st.Mode&unix.S_IFMT == unix.S_IFLNK:
		return "it is a symbolic link"
	case st.Mode&unix.S_IFMT != unix.S_IFREG:
		return "it is not a regular file"
	case int64(st.Uid) != int64(cwdFileOwner()):
		return "it belongs to another user"
	case st.Nlink != 1:
		return "it has other hard links"
	case st.Size != 0:
		return "it is not empty"
	}
	return ""
}

// fillCwdFile writes dir into the empty file f, then flushes it to the disk.
func fillCwdFile(f *os.File, dir string) error {
	err := func() error {
		if _, err := io.WriteString(f, dir); err != nil {
			return fmt.Errorf("could not write the directory to %s: %w", f.Name(), err)
		}
		if err := f.Sync(); err != nil {
			return fmt.Errorf("could not flush %s: %w", f.Name(), err)
		}
		return nil
	}()
	if err != nil {
		// A cut path can be a folder above the one meant; the file was empty, so empty it again.
		_ = f.Truncate(0) // Best effort: the error above is the one reported
	}
	return err
}
