package main

import (
	"testing"

	"golang.org/x/sys/unix"
)

// The buffer keeps limit bytes, is Over once it holds them and calls full once.
func TestCappedBuffer(t *testing.T) {
	calls := 0
	b := &cappedBuffer{limit: 5, full: func() { calls++ }}
	if n, err := b.Write([]byte("abcd")); n != 4 || err != nil || b.Over() || calls != 0 {
		t.Fatalf("under: %d, %v, over %v, %d calls", n, err, b.Over(), calls)
	}
	if n, err := b.Write([]byte("efgh")); n != 4 || err != nil || !b.Over() || calls != 1 {
		t.Fatalf("past: %d, %v, over %v, %d calls", n, err, b.Over(), calls)
	}
	_, _ = b.Write([]byte("ijk"))
	if string(b.Bytes()) != "abcde" || b.Len() != 5 || calls != 1 {
		t.Errorf("kept %q, %d calls", b.Bytes(), calls)
	}
	quiet := &cappedBuffer{limit: 3} // No full: Over still tells
	_, _ = quiet.Write([]byte("abc\ndef"))
	if !quiet.Over() || quiet.firstLine() != "abc" {
		t.Errorf("over %v, line %q", quiet.Over(), quiet.firstLine())
	}
}

// A process that is gone is not an error; a limit the kernel refuses is.
func TestLimitProcess(t *testing.T) {
	if err := limitProcess(1<<22+12345, procLimit{unix.RLIMIT_CPU, 5}); err != nil {
		t.Errorf("no such process: %v", err)
	}
	if err := limitProcess(unix.Getpid(), procLimit{9999, 0}); err == nil {
		t.Error("an unknown resource was taken")
	}
}
