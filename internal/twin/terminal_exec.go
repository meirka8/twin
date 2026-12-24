package twin

import (
	"io"
	"os"
	"os/exec"

	"golang.org/x/sys/unix"
)

// flushingExec runs a program in Twin's terminal (tea.Exec) and, once it has exited,
// throws away what was typed into the terminal and not read: keys pressed while the program
// ran, or while its output was being read, would otherwise reach Twin once it takes the
// terminal back, and Delete or Shift+F8 then y act on the panes nobody was looking at. The
// flush happens in Run, after the program exits and before Bubble Tea reads the terminal
// again; keys typed in the instant between are the only ones left.
type flushingExec struct {
	*exec.Cmd
	in io.Reader // Twin's terminal input, given by SetStdin
	// hosted is programInTerminal's, for a session: Run uses none of it.
	hosted hostedHooks
}

func (c *flushingExec) SetStdin(r io.Reader) {
	c.in = r
	if c.Stdin == nil {
		c.Stdin = r
	}
}

func (c *flushingExec) SetStdout(w io.Writer) {
	if c.Stdout == nil {
		c.Stdout = w
	}
}

func (c *flushingExec) SetStderr(w io.Writer) {
	if c.Stderr == nil {
		c.Stderr = w
	}
}

func (c *flushingExec) Run() error {
	err := c.Cmd.Run()
	flushInput(c.in)
	return err
}

// flushInput discards the unread input of the terminal r reads, or of the controlling
// terminal if r is not one. Best effort: a terminal it cannot reach is left as it is.
func flushInput(r io.Reader) {
	if f, ok := r.(interface{ Fd() uintptr }); ok && flushTerminal(int(f.Fd())) {
		return
	}
	tty, err := os.OpenFile("/dev/tty", os.O_RDONLY|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return
	}
	defer tty.Close()
	flushTerminal(int(tty.Fd()))
}

// flushTerminal discards the unread input of the terminal fd; false if fd is not one.
func flushTerminal(fd int) bool {
	return ignoringEINTR(func() error { return unix.IoctlSetInt(fd, unix.TCFLSH, unix.TCIFLUSH) }) == nil
}
