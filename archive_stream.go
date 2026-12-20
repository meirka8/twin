package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
)

// Copying out of a tar reads it in order (the import engine's "Order", import.go): a
// compressed tar is one stream, which a copy of many members unpacks once rather than from
// its start for each. Rules:
//
//   - One stream at a time. tarStream holds the archive open and one decoder: a member
//     at or after where it is gets there by unpacking what is between (counted as the job's
//     bytes, paused and cancelled every chunk); one before it starts the decoder over from
//     the archive's start. A plain tar is read by offset, from the file held open. An
//     empty member is never read: it has nothing to get to.
//   - Starting over is bounded. A tar can make any number of members (hard links to one
//     late member, say) each need a new pass over the whole stream; a copy starts over at
//     most streamMaxRestarts times, and a member that would need one more is refused
//     (errStreamRestarts), to be copied on its own.
//   - The same archive. Every open checks first that the archive is still the file
//     indexed (archiveFile.open for the first, archiveFile.changed after it), as
//     OpenContext does: one replaced or changed in the middle of a copy refuses every
//     member after (errArchiveChanged).
//   - Exactly the member. A member is read to its listed size and no further: a stream
//     that ends before is errMemberShorter. The import engine checks the size again.
//   - Damage. Once the decoder fails (damage, a decoder's panic, an end before the tar's),
//     the place where it failed is kept: members past the damage are refused at once, with
//     that error, without unpacking again; a member before it costs one more pass from the
//     start (a restart, bounded as above).
//   - The engine's checks. A member read through the stream goes through the same checks
//     as one opened alone: guardSource and guardedReader around every call, the size, the
//     temporary file.

// streamBuf is the size of the buffer tarStream skips through.
const streamBuf = 64 << 10

// streamMaxRestarts is how many times one copy starts the stream over; a variable, for
// tests.
var streamMaxRestarts = 8

var (
	errDecoderFailed  = errors.New("the decoder failed")
	errStreamRestarts = errors.New("would unpack the archive from its start once more, more often than one copy does; copy it on its own")
)

// tarStream reads members of the tar of s in its order (see the rules at the top).
type tarStream struct {
	ctx  context.Context
	s    *archiveSource
	prog progress

	ra   io.ReaderAt // The archive, held open from the first open; nil before
	done func()      // Lets go of ra
	dec  io.ReadCloser
	pos  int64 // Where dec is in the unpacked stream
	buf  []byte

	broken   error // Why the stream failed, at brokenAt; nil while it has not
	brokenAt int64
	reading  *streamMember // The member open, which the next open ends
	started  bool          // A decoder was made: another one is a restart
	restarts int
}

var _ streamSource = (*archiveSource)(nil)

// openStream returns the reading in order of a tar; a zip's members read as fast alone.
func (s *archiveSource) openStream(ctx context.Context, prog progress) fileStream {
	if s.idx.format != tarArchive {
		return nil
	}
	return &tarStream{ctx: ctx, s: s, prog: prog}
}

// at is where the data of the member p starts in the unpacked stream.
func (t *tarStream) at(p string) int64 {
	n := t.s.idx.lookup(p)
	if n == nil || !n.mode.IsRegular() || n.at.off < 0 {
		return math.MaxInt64
	}
	return n.at.off
}

func (t *tarStream) unpacks() bool { return t.s.idx.comp != uncompressed }

// open opens the regular member p (see the rules at the top).
func (t *tarStream) open(p, label string) (io.ReadCloser, error) {
	if t.reading != nil {
		t.reading.t = nil // Ended: it reads no more
		t.reading = nil
	}
	n := t.s.idx.lookup(p)
	switch {
	case n == nil:
		return nil, fmt.Errorf("%s: %w", p, fs.ErrNotExist)
	case !n.mode.IsRegular():
		return nil, notRegular(p, nil)
	case n.at.sparse:
		return nil, fmt.Errorf("%s %w", p, errMemberSparse)
	}
	if err := t.hold(); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if !t.unpacks() {
		r, err := openTarMember(t.ctx, t.ra, t.s.file.size, uncompressed, n.at, n.size)
		if err != nil {
			return nil, fmt.Errorf("%s %w", p, err)
		}
		return r, nil
	}
	if n.size == 0 {
		return &streamMember{}, nil // Read whole already
	}
	if t.broken != nil && n.at.off+n.size > t.brokenAt {
		return nil, fmt.Errorf("%s cannot be read: the archive is damaged before its end: %w", p, t.broken)
	}
	if t.dec == nil || n.at.off < t.pos {
		if t.started && t.restarts >= streamMaxRestarts {
			return nil, fmt.Errorf("%s %w", p, errStreamRestarts)
		}
		if t.started {
			t.restarts++
		}
		t.started = true
		if err := t.restart(); err != nil {
			return nil, fmt.Errorf("%s %w", p, err)
		}
	}
	if gap := n.at.off - t.pos; gap > skipChunk {
		t.prog.current(label + " (unpacking up to it)")
		defer t.prog.current(label)
	}
	if err := t.skip(n.at.off - t.pos); err != nil {
		if isCancel(err) {
			return nil, err
		}
		return nil, fmt.Errorf("%s cannot be read: %w", p, err)
	}
	t.reading = &streamMember{t: t, left: n.size}
	return t.reading, nil
}

// hold opens the archive at the first open, and checks it is still the one indexed at
// every one after.
func (t *tarStream) hold() error {
	if t.ra != nil {
		if t.s.file.changed() {
			return errArchiveChanged
		}
		return nil
	}
	ra, done, err := t.s.file.open()
	if err != nil {
		return err
	}
	t.ra, t.done = ra, done
	return nil
}

// restart starts the decoder over at the start of the archive.
func (t *tarStream) restart() (err error) {
	t.drop()
	t.pos = 0
	ok := false
	defer func() {
		if !ok { // A panic, which guardSource reports
			t.fail(errDecoderFailed)
		}
	}()
	dec, err := decompressor(t.s.idx.comp, io.NewSectionReader(t.ra, 0, t.s.file.size))
	ok = true
	if err != nil {
		t.fail(err)
		return err
	}
	t.dec = dec
	return nil
}

// read reads the decoder into b, keeping pos and failing the stream on an error of it.
// It is io.EOF only at the stream's end.
func (t *tarStream) read(b []byte) (n int, err error) {
	if t.dec == nil {
		if t.broken != nil {
			return 0, t.broken
		}
		return 0, errDecoderFailed
	}
	ok := false
	defer func() {
		if !ok { // A panic, which guardSource reports
			t.fail(errDecoderFailed)
		}
	}()
	n, err = t.dec.Read(b)
	ok = true
	if n < 0 || n > len(b) {
		err = fmt.Errorf("%w: it returned %d bytes for a buffer of %d", errDecoderFailed, n, len(b))
		t.fail(err)
		return 0, err
	}
	t.pos += int64(n)
	switch {
	case errors.Is(err, io.EOF):
		t.fail(io.ErrUnexpectedEOF) // A member needs more: no more is there
	case err != nil:
		t.fail(err)
	}
	return n, err
}

// skip unpacks k bytes of the stream, counted as progress, waiting while the job is paused.
func (t *tarStream) skip(k int64) error {
	if t.buf == nil && k > 0 {
		t.buf = make([]byte, streamBuf)
	}
	for k > 0 {
		if err := t.prog.wait(t.ctx); err != nil {
			return err
		}
		n, err := t.read(t.buf[:min(k, int64(len(t.buf)))])
		k -= int64(n)
		t.prog.addBytes(int64(n))
		if err != nil {
			if errors.Is(err, io.EOF) {
				return errMemberShorter
			}
			return err
		}
	}
	return nil
}

// fail keeps err as why the stream failed, where it is, and lets go of the decoder.
func (t *tarStream) fail(err error) {
	if t.broken == nil || t.pos < t.brokenAt {
		t.broken, t.brokenAt = err, t.pos
	}
	t.drop()
}

// drop lets go of the decoder, if any.
func (t *tarStream) drop() {
	if t.dec == nil {
		return
	}
	dec := t.dec
	t.dec = nil
	_ = guardSource("close", dec.Close) // Given up: what it says does not matter
}

func (t *tarStream) close() error {
	t.drop()
	if t.done != nil {
		t.done()
		t.ra, t.done = nil, nil
	}
	return nil
}

// streamMember is the data of one member read from a tarStream, left bytes of it to go.
type streamMember struct {
	t    *tarStream // nil once the stream went on to another member
	left int64
}

func (m *streamMember) Read(b []byte) (int, error) {
	if m.left == 0 {
		return 0, io.EOF
	}
	if m.t == nil {
		return 0, errors.New("the archive's stream went on to another member")
	}
	n, err := m.t.read(b[:min(int64(len(b)), m.left)])
	m.left -= int64(n)
	switch {
	case m.left == 0:
		return n, nil // Its end, even at the stream's
	case errors.Is(err, io.EOF):
		return n, errMemberShorter
	}
	return n, err
}

// Close ends the member; the stream stays where it is.
func (m *streamMember) Close() error {
	if m.t != nil && m.t.reading == m {
		m.t.reading = nil
	}
	m.t = nil
	return nil
}
