package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"golang.org/x/sys/unix"
)

// The hex view (5.3): the bytes of a file as xxd shows them, an offset, the bytes in hex in
// groups of two, and the same bytes as ASCII, '.' standing for every byte that is not
// printable ASCII, so that nothing of the file reaches the terminal as it is:
//
//	00000000: 7f45 4c46 0201 0100 0000 0000 0000 0000  .ELF............
//
// Rules:
//
//   - It is the previewer of binaryKind, a file that is not text and that no other previewer
//     takes, and of any file once the user asks for hex (previewOptions.hex: h in the viewer
//     and in quick view, F4 in the viewer too). An empty file stays empty, a folder a folder.
//   - A row has 16 bytes when the text area is wide enough, else 8, 4, 2 or 1 (hexLayout);
//     the offset has 8 digits, more for a file past 4 GiB, as many as its last offset needs.
//     A document is made for its width (bySize).
//   - The document's lines are the hex of the head read: all of it on a source that is not
//     local (partial past previewLimit), the first hexHeadBytes on a local one, where a file
//     longer than that also gets a hexPager, through which the viewer pages the whole file
//     (quick view shows the lines only).
//   - A hexPager holds no open file: each fetch opens the file through the source, checks
//     that it is still the file the preview found (the one the head was read from, and the
//     one listed for a file that is not a link) and reads its rows with ReadAt. When the
//     pager cannot be made, the document is the head alone, with the error told. A file that shrank since shows what
//     it still has, then a note where it ends now on each row past it; one that grew shows
//     the length it had.

// hexKind is the kind of a hex document.
const hexKind previewKind = "hex"

// hexHeadBytes is how much of a local file a hex document holds as lines; the viewer pages
// the rest.
const hexHeadBytes = 16 * 1024

func init() {
	registerPreviewer(binaryKind, hexPreviewer{})
}

// hexPreviewer makes hex documents.
type hexPreviewer struct{}

func (hexPreviewer) traits() previewTraits { return previewTraits{bySize: true} }

func (hexPreviewer) preview(req previewRequest) (previewStage, error) {
	head, size := req.head, max(req.file.Size, int64(len(req.head)))
	var pager *hexPager
	var failed error
	if readsLocally(req.source) && (req.more || len(head) > hexHeadBytes) {
		pager, failed = newHexPager(req)
		if errors.Is(failed, context.Canceled) {
			return previewStage{}, failed
		}
		if pager != nil {
			size, head = pager.size, head[:min(len(head), hexHeadBytes)]
		}
	}
	layout := newHexLayout(req.width, size)
	doc := previewDoc{kind: hexKind, lines: layout.rows(head, 0, newHexPaint(req.styles))}
	if pager != nil {
		pager.layout = layout
		doc.pager = pager
	}
	if shown := int64(len(head)); shown < size {
		doc.partial, doc.note = true, fmt.Sprintf("the first %d KB", max(shown/1024, 1))
	}
	return previewStage{doc: doc}, failed // Failed: the head, told and not cached (see produce)
}

// hexLayout is the shape of the rows: bytes per row, digits of the offset, and whether the
// ASCII column is there.
type hexLayout struct {
	perRow, digits int
	noText         bool
}

// newHexLayout is the layout of a file of size bytes in width cells: the most bytes per row
// of 16, 8, 4, 2 and 1 that fit; where not even one does, the most that fit without the
// ASCII column, and at least 1 (the consumer cuts the row).
func newHexLayout(width int, size int64) hexLayout {
	l := hexLayout{perRow: 16, digits: 8}
	if size > 1<<32 { // Its last offset needs more than 8 digits
		l.digits = max(l.digits, len(strconv.FormatInt(size-1, 16)))
	}
	for l.perRow > 1 && l.width() > width {
		l.perRow /= 2
	}
	if l.width() > width {
		l.noText, l.perRow = true, 16
		for l.perRow > 1 && l.width() > width {
			l.perRow /= 2
		}
	}
	return l
}

// width is how many cells a full row takes: the offset and its colon, the hex in groups of
// two bytes, then two spaces and the ASCII column.
func (l hexLayout) width() int {
	groups := (l.perRow + 1) / 2
	w := l.digits + 2 + 2*l.perRow + groups - 1
	if !l.noText {
		w += 2 + l.perRow
	}
	return w
}

// count is how many rows size bytes take.
func (l hexLayout) count(size int64) int {
	return int((size + int64(l.perRow) - 1) / int64(l.perRow))
}

// hexPaint is how the parts of a row are coloured: the SGR before and after the offset and
// a run of stand-in dots, cut once from a rendered style so that a row costs no Render.
type hexPaint struct {
	offOn, offOff, dotOn, dotOff string
}

func newHexPaint(st *styles) hexPaint {
	if st == nil {
		return hexPaint{}
	}
	var p hexPaint
	p.offOn, p.offOff, _ = strings.Cut(st.secondary.Render("X"), "X")
	p.dotOn, p.dotOff, _ = strings.Cut(st.dim.Render("X"), "X")
	return p
}

// rows draws data, which starts at offset off of the file, as rows.
func (l hexLayout) rows(data []byte, off int64, paint hexPaint) []string {
	var lines []string
	for i := 0; i < len(data); i += l.perRow {
		lines = append(lines, l.row(data[i:min(i+l.perRow, len(data))], off+int64(i), paint))
	}
	return lines
}

const hexDigits = "0123456789abcdef"

// row draws one row: data, at most perRow bytes, starting at offset off. A short row keeps
// the ASCII column where a full one has it.
func (l hexLayout) row(data []byte, off int64, paint hexPaint) string {
	var b strings.Builder
	b.WriteString(paint.offOn)
	fmt.Fprintf(&b, "%0*x:", l.digits, off)
	b.WriteString(paint.offOff)
	b.WriteByte(' ')
	for i := range l.perRow {
		if i > 0 && i%2 == 0 {
			b.WriteByte(' ')
		}
		if i < len(data) {
			b.WriteByte(hexDigits[data[i]>>4])
			b.WriteByte(hexDigits[data[i]&0xf])
		} else {
			b.WriteString("  ")
		}
	}
	if l.noText {
		return strings.TrimRight(b.String(), " ")
	}
	b.WriteString("  ")
	dots := false
	for _, c := range data {
		printable := c >= 0x20 && c < 0x7f
		if !printable != dots {
			if dots {
				b.WriteString(paint.dotOff)
			} else {
				b.WriteString(paint.dotOn)
			}
			dots = !printable
		}
		if printable {
			b.WriteByte(c)
		} else {
			b.WriteByte('.')
		}
	}
	if dots {
		b.WriteString(paint.dotOff)
	}
	return b.String()
}

// hexPager pages a local file's hex; see the rules at the top. Its fields do not change
// once the document is made, so it is safe for concurrent use.
type hexPager struct {
	source Source
	path   string
	name   string
	id     fileID // The file the preview found
	size   int64  // Its length then
	layout hexLayout
	paint  hexPaint
}

// newHexPager is the pager of req's file: the file found at its path now, which must be the
// one the head was read from (req.check), and the one listed unless the listing is of a link.
func newHexPager(req previewRequest) (*hexPager, error) {
	if err := req.ctx.Err(); err != nil {
		return nil, err
	}
	of, st, err := openHex(req.source, req.file.Path)
	if err != nil {
		return nil, err
	}
	of.Close()
	id := statxID(st)
	if !id.same(req.check.read()) || !req.file.IsSymlink && !id.same(req.file.ID) {
		return nil, changedSinceListed(req.file.Name)
	}
	return &hexPager{source: req.source, path: req.file.Path, name: req.file.Name, id: id, size: int64(st.Size),
		paint: newHexPaint(req.styles)}, nil
}

// openHex opens path of src, a local file, and stats it.
func openHex(src Source, path string) (*os.File, *unix.Statx_t, error) {
	rc, err := src.Open(path)
	if err != nil {
		return nil, nil, err
	}
	of, ok := rc.(*os.File)
	if !ok {
		rc.Close()
		return nil, nil, errors.New("not a local file")
	}
	st, err := fstatx(of)
	if err != nil {
		of.Close()
		return nil, nil, err
	}
	return of, st, nil
}

func (p *hexPager) lines() int { return p.layout.count(p.size) }

// fetch reads rows from to from+n of the file, opened for this fetch only. Past where a file
// that shrank ends now, every row is a note on it, so that a view anywhere there shows it.
func (p *hexPager) fetch(ctx context.Context, from, n int) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	of, st, err := openHex(p.source, p.path)
	if err != nil {
		return nil, err
	}
	defer of.Close()
	if !statxID(st).same(p.id) {
		return nil, changedSinceListed(p.name)
	}
	per := int64(p.layout.perRow)
	start := int64(from) * per
	end := min(int64(from+n)*per, p.size)
	now := min(int64(st.Size), p.size)
	var lines []string
	if start < now {
		buf := make([]byte, min(end, now)-start)
		got, err := of.ReadAt(buf, start)
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lines = p.layout.rows(buf[:got], start, p.paint)
		now = start + int64(got) // A read may find it shorter still
	}
	if now < end { // Shrank: what it has, then where it ends, on every row past it
		note := p.paint.offOn + safeText(fmt.Sprintf("--- The file ends here now: %s, was %s ---", formatBytes(now), formatBytes(p.size))) + p.paint.offOff
		for range p.layout.count(end) - from - len(lines) {
			lines = append(lines, note)
		}
	}
	return lines, nil
}
