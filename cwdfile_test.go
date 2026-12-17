package main

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

func TestWriteCwdFileCreatesAndReplaces(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cwd")
	weird := "/some/dir with space/trail\n"
	if err := writeCwdFile(path, weird); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != weird {
		t.Fatalf("content %q", got)
	}
	info, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != 0o600 {
		t.Fatalf("mode %v, want 0600", info.Mode())
	}
	// An existing empty file, as mktemp makes it.
	empty := filepath.Join(dir, "empty")
	if err := os.WriteFile(empty, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeCwdFile(empty, "/b"); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, empty); got != "/b" {
		t.Fatalf("content %q", got)
	}
}

// A file with something in it is never emptied: TWIN_CWD_FILE could name any file.
func TestWriteCwdFileRefusesNonEmptyFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "authorized_keys")
	if err := os.WriteFile(path, []byte("ssh-ed25519 AAAA"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := writeCwdFile(path, "/x")
	if err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Fatalf("got %v", err)
	}
	if got := readFile(t, path); got != "ssh-ed25519 AAAA" {
		t.Fatalf("content %q", got)
	}
}

func TestWriteCwdFileRefusesSymlinks(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "target")
	if err := os.WriteFile(target, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	err := writeCwdFile(link, "/x")
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("got %v", err)
	}
	if got := readFile(t, target); got != "keep" {
		t.Fatalf("written through the link: %q", got)
	}
	// A dangling one: nothing is created where it points.
	dangling := filepath.Join(dir, "dangling")
	if err := os.Symlink(filepath.Join(dir, "made"), dangling); err != nil {
		t.Fatal(err)
	}
	if err := writeCwdFile(dangling, "/x"); err == nil {
		t.Fatal("wrote through a dangling link")
	}
	if _, err := os.Lstat(filepath.Join(dir, "made")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("created the link's target: %v", err)
	}
}

func TestWriteCwdFileRefusesHardLink(t *testing.T) {
	dir := t.TempDir()
	other := filepath.Join(dir, "other")
	if err := os.WriteFile(other, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "cwd")
	if err := os.Link(other, path); err != nil {
		t.Fatal(err)
	}
	err := writeCwdFile(path, "/x")
	if err == nil || !strings.Contains(err.Error(), "hard links") {
		t.Fatalf("got %v", err)
	}
	if got := readFile(t, other); got != "keep" {
		t.Fatalf("the other name changed: %q", got)
	}
}

// A FIFO is refused without being opened: a reader waiting on it is not woken, and one open
// already sees no writer come and go.
func TestWriteCwdFileRefusesFIFOWithoutOpeningIt(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(path, 0o600); err != nil {
		t.Fatal(err)
	}
	rfd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(rfd) }()
	// Linux reports POLLHUP to a FIFO's reader only once a writer has connected and gone:
	// that is how the test sees an open for writing.
	hungUp := func() bool {
		t.Helper()
		fds := []unix.PollFd{{Fd: int32(rfd), Events: unix.POLLIN}}
		if _, err := unix.Poll(fds, 0); err != nil {
			t.Fatal(err)
		}
		return fds[0].Revents&unix.POLLHUP != 0
	}
	if hungUp() {
		t.Fatal("POLLHUP before any writer: this test sees nothing")
	}
	err = writeCwdFile(path, "/x")
	if err == nil || !strings.Contains(err.Error(), "not a regular file") {
		t.Fatalf("got %v", err)
	}
	if hungUp() {
		t.Fatal("the FIFO was opened for writing")
	}
	// The test means something: a writer that comes and goes is seen.
	wfd, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	_ = unix.Close(wfd)
	if !hungUp() {
		t.Fatal("a writer went unseen")
	}
}

func TestWriteCwdFileRefusesDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := writeCwdFile(dir, "/x"); err == nil {
		t.Fatal("wrote into a directory")
	}
}

func TestWriteCwdFileRefusesAnotherUsersFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cwd")
	if err := os.WriteFile(path, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	old := cwdFileOwner
	cwdFileOwner = func() int { return os.Geteuid() + 1 } // As if the file were someone else's
	t.Cleanup(func() { cwdFileOwner = old })
	err := writeCwdFile(path, "/x")
	if err == nil || !strings.Contains(err.Error(), "another user") {
		t.Fatalf("got %v", err)
	}
	if got := readFile(t, path); got != "keep" {
		t.Fatalf("content %q", got)
	}
}

func TestWriteCwdFileMissingFolder(t *testing.T) {
	path := filepath.Join(t.TempDir(), "gone", "cwd")
	if err := writeCwdFile(path, "/x"); err == nil {
		t.Fatal("no error for a missing folder")
	}
}

func TestWriteCwdFileReadOnlyFolder(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes anywhere")
	}
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	if err := writeCwdFile(filepath.Join(dir, "cwd"), "/x"); err == nil {
		t.Fatal("no error for a read-only folder")
	}
}

func TestExitDir(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	m := newModel(left, right)
	if dir, ok := exitDir(m); !ok || dir != left {
		t.Fatalf("local: %q %v", dir, ok)
	}
	m.leftPane.active, m.rightPane.active = false, true
	if dir, ok := exitDir(m); !ok || dir != right {
		t.Fatalf("right pane: %q %v", dir, ok)
	}
	// In the trash or in search results: where the pane came from.
	m.rightPane.source, m.rightPane.path, m.rightPane.back = trashSource{}, trashRoot, left
	if dir, ok := exitDir(m); !ok || dir != left {
		t.Fatalf("trash: %q %v", dir, ok)
	}
	m.rightPane.source = &searchSource{}
	if dir, ok := exitDir(m); !ok || dir != left {
		t.Fatalf("search: %q %v", dir, ok)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	m.rightPane.back = "" // Never was on the local filesystem: home, as leaving does
	if dir, ok := exitDir(m); !ok || dir != home {
		t.Fatalf("no back: %q %v", dir, ok)
	}
	// Any other source: nothing to change to.
	m.rightPane.source = &memSource{}
	if dir, ok := exitDir(m); ok {
		t.Fatalf("memSource: %q", dir)
	}
	if _, ok := exitDir(nil); ok {
		t.Fatal("no final model")
	}
}

func TestWriteExitDir(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	path := filepath.Join(t.TempDir(), "cwd")
	if err := writeExitDir("", newModel(left, right)); err != nil {
		t.Fatal(err)
	}
	// No final model (a panic): the file is left as it was.
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := writeExitDir(path, nil); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != "" {
		t.Fatalf("content %q", got)
	}
	if err := writeExitDir(path, newModel(left, right)); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != left {
		t.Fatalf("content %q", got)
	}
}

// After SIGHUP (the terminal closed) runTwin still returns the final model, so main writes
// the cwd file as it saves the state.
func TestCwdFileWrittenAfterSIGHUP(t *testing.T) {
	left, right := t.TempDir(), t.TempDir()
	m := newTestModel(t, left, right)
	m = send(t, m, tea.KeyPressMsg{Code: tea.KeyTab}) // The right pane is active
	path := filepath.Join(t.TempDir(), "cwd")

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGHUP)
	defer stop()
	type ended struct {
		final tea.Model
		err   error
	}
	done := make(chan ended, 1)
	go func() {
		final, err := runTwin(ctx, m, &bytes.Buffer{}, tea.WithInput(nil), tea.WithOutput(&bytes.Buffer{}), tea.WithWindowSize(80, 24))
		done <- ended{final, err}
	}()
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	e := <-done
	if !errors.Is(e.err, tea.ErrProgramKilled) {
		t.Fatalf("program ended with %v", e.err)
	}
	if err := writeExitDir(path, e.final); err != nil {
		t.Fatal(err)
	}
	if got := readFile(t, path); got != right {
		t.Fatalf("content %q, want %q", got, right)
	}
}
