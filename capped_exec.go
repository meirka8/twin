package main

import (
	"bytes"
	"errors"
	"strings"
	"sync"

	"golang.org/x/sys/unix"
)

// Helpers shared by the programs Twin runs on untrusted input (git for a diff, the Markdown
// renderer's child, the preview programs, find's fd and rg): output kept within a bound, and
// resource limits set on a child after it starts.

// cappedBuffer keeps the first limit bytes written to it and drops the rest. Once it holds
// limit bytes it is Over and calls full (if set), once: give it one byte more than the
// output wanted, and Over means more came than wanted. Writes never fail, so the writer is
// never blocked. Safe for concurrent use: exec's copying goroutine writes while a caller may
// look.
type cappedBuffer struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	limit int
	over  bool
	full  func()
}

func (c *cappedBuffer) Write(p []byte) (int, error) {
	c.mu.Lock()
	if room := c.limit - c.buf.Len(); room > 0 {
		c.buf.Write(p[:min(len(p), room)])
	}
	call := len(p) > 0 && c.buf.Len() >= c.limit && !c.over
	if call {
		c.over = true
	}
	c.mu.Unlock()
	if call && c.full != nil {
		c.full()
	}
	return len(p), nil
}

// Over reports whether the buffer reached its limit.
func (c *cappedBuffer) Over() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.over
}

// Bytes is what the buffer kept. Read it once the writing is over (after cmd.Wait).
func (c *cappedBuffer) Bytes() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Bytes()
}

// Len is how many bytes the buffer kept.
func (c *cappedBuffer) Len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.buf.Len()
}

// firstLine is the first line written, safe to show: for a program's standard error.
func (c *cappedBuffer) firstLine() string {
	line, _, _ := strings.Cut(strings.TrimSpace(string(c.Bytes())), "\n")
	return safeText(line)
}

// procLimit is a resource limit (unix.RLIMIT_*) and its value, both soft and hard.
type procLimit struct {
	resource int
	value    uint64
}

// limitProcess sets limits on the process pid, just started, from outside (prlimit): for the
// moment between its start and this call it runs unlimited. A process that has ended already
// (ESRCH) is not an error: Wait tells how it ended.
func limitProcess(pid int, limits ...procLimit) error {
	for _, l := range limits {
		lim := unix.Rlimit{Cur: l.value, Max: l.value}
		if err := unix.Prlimit(pid, l.resource, &lim, nil); err != nil && !errors.Is(err, unix.ESRCH) {
			return err
		}
	}
	return nil
}
