package main

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/ansi"
	"github.com/charmbracelet/x/exp/golden"
	"github.com/gabriel-vasile/mimetype"
	"github.com/klauspost/compress/zstd"
)

// archiveTime is the time of the entries the tests pack.
var archiveTime = time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC)

// zipSpec is an entry for makeZip.
type zipSpec struct {
	name, body string
	mode       fs.FileMode
	flags      uint16
}

// makeZip packs entries, stored, into a zip.
func makeZip(t *testing.T, entries ...zipSpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for _, e := range entries {
		h := &zip.FileHeader{Name: e.name, Method: zip.Store, Modified: archiveTime, Flags: e.flags}
		if e.mode != 0 {
			h.SetMode(e.mode)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, e.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// tarSpec is an entry for makeTar.
type tarSpec struct {
	name, body, link string
	typ              byte
	size             int64 // Of a body of zeros, when body is empty
}

// makeTar packs entries into a tar.
func makeTar(t *testing.T, entries ...tarSpec) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, e := range entries {
		h := &tar.Header{Name: e.name, Mode: 0o644, ModTime: archiveTime, Typeflag: e.typ, Linkname: e.link, Format: tar.FormatPAX}
		switch e.typ {
		case tar.TypeDir:
			h.Mode = 0o755
		case tar.TypeSymlink:
			h.Mode = 0o777
		case tar.TypeReg, 0:
			h.Typeflag, h.Size = tar.TypeReg, int64(len(e.body))
			if e.body == "" {
				h.Size = e.size
			}
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			if _, err := io.WriteString(tw, e.body); err != nil {
				t.Fatal(err)
			}
			if e.body == "" && e.size > 0 {
				if _, err := io.CopyN(tw, zeros{}, e.size); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// gzipOf is data gzipped, stored so that its size does not depend on Go's compressor, with
// name in its header.
func gzipOf(t *testing.T, data []byte, name string, level int) []byte {
	t.Helper()
	var buf bytes.Buffer
	zw, err := gzip.NewWriterLevel(&buf, level)
	if err != nil {
		t.Fatal(err)
	}
	zw.Name = name
	if _, err := zw.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zstdOf(t *testing.T, data []byte) []byte {
	t.Helper()
	enc, err := zstd.NewWriter(nil)
	if err != nil {
		t.Fatal(err)
	}
	defer enc.Close()
	return enc.EncodeAll(data, nil)
}

// archiveIn writes data as dir/name and returns its listing.
func archiveIn(t *testing.T, dir, name string, data []byte) file {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), data, 0o644); err != nil {
		t.Fatal(err)
	}
	return listLocal(t, dir)[name]
}

// previewAll runs the preview of f on src to its last stage, in the slot given.
func previewAll(t *testing.T, r *previewRunner, slot previewSlot, src Source, f file, st *styles) previewDoneMsg {
	t.Helper()
	msg := r.start(slot, 1, previewRequest{source: src, file: f, width: 100, styles: st})().(previewDoneMsg)
	for msg.next != nil && msg.err == nil {
		msg = msg.next().(previewDoneMsg)
	}
	return msg
}

// archiveLines is the archive listing of f, a local file, plain.
func archiveLines(t *testing.T, f file) []string {
	t.Helper()
	msg := previewAll(t, newPreviewRunner(), slotViewer, localFS{}, f, nil)
	if msg.err != nil || msg.doc.kind != archiveKind {
		t.Fatalf("%s: kind %s, %v\n%s", f.Name, msg.doc.kind, msg.err, msg.doc.text())
	}
	return msg.doc.lines
}

func mustContain(t *testing.T, lines []string, want ...string) {
	t.Helper()
	text := strings.Join(lines, "\n")
	for _, w := range want {
		if !strings.Contains(text, w) {
			t.Errorf("no %q in:\n%s", w, text)
		}
	}
}

func mustNotContain(t *testing.T, lines []string, unwanted ...string) {
	t.Helper()
	text := strings.Join(lines, "\n")
	for _, w := range unwanted {
		if strings.Contains(text, w) {
			t.Errorf("%q in:\n%s", w, text)
		}
	}
}

func TestSniffArchive(t *testing.T) {
	tarHead := makeTar(t, tarSpec{name: "a", body: "x"})
	v7 := append([]byte(nil), tarHead[:512]...) // An old header: no magic, a right checksum
	copy(v7[257:265], make([]byte, 8))
	var sum int64
	for i, c := range v7 {
		if i >= 148 && i < 156 {
			c = ' '
		}
		sum += int64(c)
	}
	copy(v7[148:156], fmt.Sprintf("%06o\x00 ", sum))
	for _, tt := range []struct {
		name   string
		head   []byte
		format archiveFormat
		comp   compression
	}{
		{"a.bin", []byte("PK\x03\x04rest"), zipArchive, uncompressed},
		{"a.bin", []byte("PK\x05\x06"), zipArchive, uncompressed},
		{"sfx.zip", []byte("MZ\x90\x00"), zipArchive, uncompressed},
		{"a", []byte("7z\xbc\xaf\x27\x1c\x00\x04"), sevenZipArchive, uncompressed},
		{"a", []byte("\x1f\x8b\x08"), compressedStream, gzipped},
		{"a", []byte("BZh91AY"), compressedStream, bzipped},
		{"a", []byte("BZhx"), notArchive, uncompressed},
		{"a", []byte("\xfd7zXZ\x00\x00"), compressedStream, xzed},
		{"a", []byte("\x28\xb5\x2f\xfd\x00"), compressedStream, zstded},
		{"a", tarHead, tarArchive, uncompressed},
		{"a", v7, tarArchive, uncompressed},
		{"a", make([]byte, 1024), notArchive, uncompressed},
		{"x.gz", []byte("plain text"), notArchive, uncompressed},
		{"x.tar", []byte("short"), tarArchive, uncompressed},
	} {
		if f, c := sniffArchive(tt.name, tt.head); f != tt.format || c != tt.comp {
			t.Errorf("%s %q: %v %v, want %v %v", tt.name, tt.head[:min(len(tt.head), 8)], f, c, tt.format, tt.comp)
		}
	}
}

// The archive types reach the archive previewer by their content, and so do formats that
// are zips inside (a docx); none is claimed by another previewer.
func TestArchiveKindsDetected(t *testing.T) {
	dir := t.TempDir()
	tarData := makeTar(t, tarSpec{name: "a.txt", body: "hello"})
	docx := makeZip(t, zipSpec{name: "[Content_Types].xml", body: "<Types/>"}, zipSpec{name: "word/document.xml", body: "<w/>"})
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("testdata", "archives", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, data := range map[string][]byte{
		"a":      makeZip(t, zipSpec{name: "a.txt", body: "x"}),
		"b":      tarData,
		"c":      gzipOf(t, tarData, "", gzip.BestCompression),
		"d":      zstdOf(t, tarData),
		"e":      read("small.tar.xz"),
		"f":      read("small.tar.bz2"),
		"g":      read("small.7z"),
		"report": docx,
	} {
		f := archiveIn(t, dir, name, data)
		if k := detectKind(f, data[:min(len(data), mimeHead)]); k != archiveKind {
			t.Errorf("%s (%s): %s", name, mimetype.Detect(data), k)
		}
	}
}

// A zip lists its entries from its directory, in the order stored: modes, sizes, times,
// a link, an encrypted entry; totals and the ratio.
func TestArchiveZipListing(t *testing.T) {
	dir := t.TempDir()
	data := makeZip(t,
		zipSpec{name: "proj/", mode: fs.ModeDir | 0o755},
		zipSpec{name: "proj/main.go", body: "package main\n", mode: 0o644},
		zipSpec{name: "proj/run.sh", body: "#!/bin/sh\n", mode: 0o755},
		zipSpec{name: "proj/link", body: "main.go", mode: fs.ModeSymlink | 0o777},
		zipSpec{name: "proj/secret.txt", body: "xxxxxxxx", flags: 1},
	)
	f := archiveIn(t, dir, "p.zip", data)
	lines := archiveLines(t, f)
	mustContain(t, lines,
		"zip archive, "+formatBytes(int64(len(data))),
		"4 files, 1 folder, 38 B unpacked\n",
		"1 entry encrypted: names and sizes only",
		"drwxr-xr-x     -  2024-05-01 12:00  proj/",
		"-rw-r--r--    13  2024-05-01 12:00  proj/main.go",
		"-rwxr-xr-x    10  2024-05-01 12:00  proj/run.sh",
		"lrwxrwxrwx     7  2024-05-01 12:00  proj/link",
		"proj/secret.txt (encrypted)",
	)
	if i, j := indexOf(lines, "proj/main.go"), indexOf(lines, "proj/link"); i < 0 || j < i {
		t.Errorf("not in the order stored:\n%s", strings.Join(lines, "\n"))
	}
	mustNotContain(t, lines, "more", "damaged", "unsafe")

	// Coloured, every line is inert; and the document is cached, since it is the file listed.
	m := newTestModel(t, dir, dir)
	st := m.styles
	r := newPreviewRunner()
	msg := previewAll(t, r, slotPanel, localFS{}, f, &st)
	for _, l := range msg.doc.lines {
		if !onlySGR(l) {
			t.Errorf("not inert: %q", l)
		}
	}
	if _, ok := r.lookup(previewRequest{source: localFS{}, file: f, width: 100, styles: &st}); !ok {
		t.Error("a listing of the file listed was not cached")
	}
}

func indexOf(lines []string, s string) int {
	for i, l := range lines {
		if strings.Contains(l, s) {
			return i
		}
	}
	return -1
}

// hostileEntryNames are entry names that would do harm if drawn or unpacked as they are.
var hostileEntryNames = []string{
	"../../etc/passwd",
	"/etc/shadow",
	`C:\Windows\evil.dll`,
	"..\\..\\up.txt",
	"evil\x1b]52;c;cHduZWQ=\x07\x1b[2J.txt",
	"new\nline\r.txt",
	"rtl\u202etxt.exe",
	"bad\xff\xfeutf8",
	"csi\x9b31m.txt",
}

// Hostile names are drawn inert and never touch the filesystem; those that lead outside
// are counted and marked. A link's hostile target too.
func TestArchiveHostileNames(t *testing.T) {
	dir := t.TempDir()
	var zs []zipSpec
	var ts []tarSpec
	for _, n := range hostileEntryNames {
		zs = append(zs, zipSpec{name: n, body: "x"})
		ts = append(ts, tarSpec{name: n, body: "x"})
	}
	ts = append(ts, tarSpec{name: "link", typ: tar.TypeSymlink, link: "/etc/\x1b]0;pwned\x07passwd"})
	m := newTestModel(t, dir, dir)
	st := m.styles
	for name, data := range map[string][]byte{
		"h.zip":    makeZip(t, zs...),
		"h.tar.gz": gzipOf(t, makeTar(t, ts...), "", gzip.DefaultCompression),
	} {
		want := 4 // The names; in the tar, the link's absolute target too
		if name == "h.tar.gz" {
			want = 5
		}
		f := archiveIn(t, dir, name, data)
		for _, s := range []*styles{nil, &st} {
			msg := previewAll(t, newPreviewRunner(), slotViewer, localFS{}, f, s)
			if msg.err != nil {
				t.Fatalf("%s: %v", name, msg.err)
			}
			for _, l := range msg.doc.lines {
				if !onlySGR(l) || strings.ContainsAny(l, "\n\r\a\u202e") {
					t.Errorf("%s: not inert: %q", name, l)
				}
			}
			mustContain(t, msg.doc.lines, fmt.Sprintf("%d entries with an unsafe path (absolute or ..)", want))
			if n := strings.Count(msg.doc.text(), "(unsafe path)"); n != want {
				t.Errorf("%s: %d marked unsafe, want %d", name, n, want)
			}
		}
	}
	got, err := os.ReadDir(dir)
	if err != nil || len(got) != 2 {
		t.Errorf("the folder holds %d entries, %v", len(got), err)
	}
}

// A name of half a megabyte (a PAX header can hold up to a megabyte) is kept cut, and still marked unsafe.
func TestArchiveLongNames(t *testing.T) {
	dir := t.TempDir()
	long := "../" + strings.Repeat("n", 512<<10)
	lines := archiveLines(t, archiveIn(t, dir, "long.tar", makeTar(t, tarSpec{name: long, body: "x"})))
	row := lines[len(lines)-1]
	if len(row) > archiveNameMax+100 || !strings.Contains(row, "…") || !strings.HasSuffix(row, "(unsafe path)") {
		t.Errorf("a row of %d bytes: %.80q…%q", len(row), row, row[max(len(row)-40, 0):])
	}
}

func TestUnsafeArchivePath(t *testing.T) {
	for name, want := range map[string]bool{
		"a/b": false, "a/..b": false, "..a": false, "ab:c": false, "a:b": true, "./a": false,
		"../a": true, "a/../../b": true, "/a": true, `\a\..\b`: true, "c:/x": true, "Z:x": true, "..": true,
	} {
		if got := unsafeArchivePath(name); got != want {
			t.Errorf("%q: %v", name, got)
		}
	}
}

// zipWithDirectory builds a zip whose central directory has records of the sizes given,
// with no data at all: the local headers point at garbage. Only a listing that never
// decompresses can show it; count is what the end record declares.
// wideZstd is a zstd frame that asks for a 256 MiB window (no content size, not a single
// segment), with one empty raw block.
var wideZstd = []byte{0x28, 0xb5, 0x2f, 0xfd, 0x00, 18 << 3, 0x01, 0x00, 0x00}

// zipWithDirectory builds a zip as zipWithRecords does, the records left as they are.
func zipWithDirectory(names []string, usize uint64, count uint16) []byte {
	return zipWithRecords(names, usize, count, nil)
}

// zipWithRecords builds a zip whose directory has a record of each name, of usize bytes
// declared and no data; edit, if set, changes record i's fixed part.
func zipWithRecords(names []string, usize uint64, count uint16, edit func(i int, rec []byte)) []byte {
	var b bytes.Buffer
	b.WriteString("PK\x03\x04garbage that no decompressor would take \xff\xfe\x00")
	dirAt := b.Len()
	for i, n := range names {
		rec := make([]byte, zipEntryLen)
		copy(rec, zipEntrySig)
		binary.LittleEndian.PutUint16(rec[4:], 3<<8|20) // Unix
		binary.LittleEndian.PutUint16(rec[10:], 8)      // Deflate
		binary.LittleEndian.PutUint16(rec[14:], 0x5821) // 2024-01-01
		binary.LittleEndian.PutUint32(rec[20:], 100)
		binary.LittleEndian.PutUint32(rec[24:], 0xffffffff)
		binary.LittleEndian.PutUint16(rec[28:], uint16(len(n)))
		binary.LittleEndian.PutUint16(rec[30:], 12)
		binary.LittleEndian.PutUint32(rec[38:], 0o100644<<16)
		if edit != nil {
			edit(i, rec)
		}
		b.Write(rec)
		b.WriteString(n)
		extra := make([]byte, 12)
		binary.LittleEndian.PutUint16(extra, 1)
		binary.LittleEndian.PutUint16(extra[2:], 8)
		binary.LittleEndian.PutUint64(extra[4:], usize)
		b.Write(extra)
	}
	dirLen := b.Len() - dirAt
	end := make([]byte, zipEOCDLen)
	copy(end, zipEOCDSig)
	binary.LittleEndian.PutUint16(end[8:], count)
	binary.LittleEndian.PutUint16(end[10:], count)
	binary.LittleEndian.PutUint32(end[12:], uint32(dirLen))
	binary.LittleEndian.PutUint32(end[16:], uint32(dirAt))
	b.Write(end)
	return b.Bytes()
}

// A zip bomb's declared sizes cost nothing: they are shown, never unpacked; a directory
// that declares more entries than it holds lists what it holds.
func TestArchiveZipBomb(t *testing.T) {
	dir := t.TempDir()
	names := []string{"a.bin", "b.bin", "c.bin"}
	lines := archiveLines(t, archiveIn(t, dir, "bomb.zip", zipWithDirectory(names, 1<<40, 3)))
	mustContain(t, lines, "3 files, 0 folders, 3.0T unpacked", "-rw-r--r--  1.0T  2024-01-01 00:00  c.bin")
	mustNotContain(t, lines, "damaged")

	lines = archiveLines(t, archiveIn(t, dir, "liar.zip", zipWithDirectory(names, 1, 0xfffe)))
	mustContain(t, lines, "Read so far: 3 files", "it says it has 65534 entries, its directory holds 3", "c.bin")
	mustNotContain(t, lines, "more")
}

// A tar.gz that unpacks to more than the budget is listed as far as the budget goes; so is
// one that takes longer than the time budget. A plain local tar skips data by seeking, so
// a huge entry costs nothing.
func TestArchiveTarBudgets(t *testing.T) {
	dir := t.TempDir()
	defer func(b int64, d time.Duration) { archiveReadBudget, archiveTimeBudget = b, d }(archiveReadBudget, archiveTimeBudget)
	archiveReadBudget, archiveTimeBudget = 1<<20, time.Hour // The bytes run out first
	bomb := makeTar(t, tarSpec{name: "first.txt", body: "x"}, tarSpec{name: "zeros", size: 8 << 20}, tarSpec{name: "after.txt", body: "y"})
	f := archiveIn(t, dir, "bomb.tar.gz", gzipOf(t, bomb, "", gzip.BestCompression))
	if f.Size > 64<<10 {
		t.Fatalf("not a bomb: %d bytes", f.Size)
	}
	lines := archiveLines(t, f)
	mustContain(t, lines, "Read so far: 2 files", "Listing stopped after unpacking 1.0M: the archive goes on", "first.txt", "zeros", "more")
	mustNotContain(t, lines, "after.txt", "damaged")

	// A plain tar on a local file: the 8 MiB entry is skipped, not read.
	lines = archiveLines(t, archiveIn(t, dir, "plain.tar", bomb))
	mustContain(t, lines, "3 files, 0 folders, 8.0M unpacked", "after.txt")
	mustNotContain(t, lines, "stopped")

	archiveTimeBudget = 0
	lines = archiveLines(t, f)
	mustContain(t, lines, "tar.gz archive", "Listing stopped after 0s")
	req := previewRequest{ctx: context.Background(), source: localFS{}, file: f, check: &readCheck{}}
	l := archiveListing{format: "tar.gz", declared: -1}
	if err := readTar(req, gzipped, &l); err != nil {
		t.Fatal(err)
	}
	lines = l.lines(nil, treeGlyphsFor(false), 0)
	mustContain(t, lines, "Listing stopped after 0s: the archive goes on")
	mustNotContain(t, lines, "first.txt", "damaged")
}

// A sparse plain tar with an entry of 1 GiB lists at once: its data is a hole, skipped.
func TestArchivePlainTarSeeks(t *testing.T) {
	defer func(b int64) { archiveReadBudget = b }(archiveReadBudget)
	archiveReadBudget = 64 << 10
	var head, tail bytes.Buffer
	tw := tar.NewWriter(&head)
	if err := tw.WriteHeader(&tar.Header{Name: "huge", Size: 1 << 30, Mode: 0o644, ModTime: archiveTime, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	tw = tar.NewWriter(&tail)
	if err := tw.WriteHeader(&tar.Header{Name: "next", Mode: 0o644, ModTime: archiveTime, Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	out, err := os.Create(filepath.Join(dir, "sparse.tar"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := out.Write(head.Bytes()); err != nil {
		t.Fatal(err)
	}
	if _, err := out.WriteAt(tail.Bytes(), int64(head.Len())+1<<30); err != nil {
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	lines := archiveLines(t, listLocal(t, dir)["sparse.tar"])
	mustContain(t, lines, "2 files, 0 folders, 1.0G unpacked", "next")
	mustNotContain(t, lines, "stopped", "damaged")
}

// Damaged archives show what was read before the damage and say so; nothing panics, and
// only a file that is no archive at all falls back.
func TestArchiveDamaged(t *testing.T) {
	dir := t.TempDir()
	tarData := makeTar(t, tarSpec{name: "one.txt", body: strings.Repeat("a", 3000)}, tarSpec{name: "two.txt", body: strings.Repeat("b", 3000)})
	gz := gzipOf(t, tarData, "", gzip.NoCompression)
	lines := archiveLines(t, archiveIn(t, dir, "cut.tar.gz", gz[:len(gz)*2/3]))
	mustContain(t, lines, "Read so far: 2 files", "The archive is damaged: ", "one.txt")

	zipData := makeZip(t, zipSpec{name: "one.txt", body: "1"}, zipSpec{name: "two.txt", body: "2"}, zipSpec{name: "three.txt", body: "3"})
	lines = archiveLines(t, archiveIn(t, dir, "cut.zip", zipData[:len(zipData)-10]))
	mustContain(t, lines, "The archive is damaged: no zip directory at its end")
	mustNotContain(t, lines, "Read so far")

	broken := append([]byte(nil), zipData...)
	second := nthIndex(broken, []byte(zipEntrySig), 2) // The second directory record
	copy(broken[second:], "XXXX")
	lines = archiveLines(t, archiveIn(t, dir, "broken.zip", broken))
	mustContain(t, lines, "Read so far: 1 file", "entry 2 of its directory is not one", "one.txt", "… 2 more")

	lines = archiveLines(t, archiveIn(t, dir, "junk.zip", []byte("PK\x03\x04 and then nothing a zip has")))
	mustContain(t, lines, "The archive is damaged")

	lines = archiveLines(t, archiveIn(t, dir, "junk.gz", []byte("\x1f\x8b\x08\x00\x00\x00\x00\x00\x00\x03garbage garbage")))
	mustContain(t, lines, "gzip-compressed file", "It is damaged: ")

	lines = archiveLines(t, archiveIn(t, dir, "junk.tar", bytes.Repeat([]byte{'z'}, 2048)))
	mustContain(t, lines, "The archive is damaged")

	// Not an archive at all: the text shows, and the error is told.
	f := archiveIn(t, dir, "text.gz", []byte("just some text"))
	msg := previewAll(t, newPreviewRunner(), slotViewer, localFS{}, f, nil)
	if !errors.Is(msg.err, errNotArchive) || msg.doc.kind != textKind || msg.doc.text() != "just some text" {
		t.Errorf("kind %s, %v: %q", msg.doc.kind, msg.err, msg.doc.text())
	}
}

func nthIndex(b, sep []byte, n int) int {
	at := -1
	for range n {
		i := bytes.Index(b[at+1:], sep)
		if i < 0 {
			return -1
		}
		at += i + 1
	}
	return at
}

// A decoder that panics is a note, not a crash.
func TestGuardArchiveRecovers(t *testing.T) {
	l := archiveListing{format: "tar.xz", size: 4096, declared: -1}
	err := guardArchive(func() error {
		l.add(archiveEntry{name: "before.txt", size: 10})
		var entries []archiveEntry
		_ = entries[3] // A decoder's bug
		return nil
	}, func(p error) { l.stop = p })
	if err != nil {
		t.Fatal(err)
	}
	mustContain(t, l.lines(nil, treeGlyphsFor(false), 0), "tar.xz archive, 4.0K", "Read so far: 1 file, 0 folders, 10 B unpacked",
		"The archive is damaged: its decoder failed: runtime error: index out of range", "before.txt")
	in := innerFile{size: -1}
	if err := guardArchive(func() error { panic("boom") }, func(p error) { in.damage = p }); err != nil || in.damage == nil {
		t.Fatalf("%+v, %v", in, err)
	}
	if err := guardArchive(func() error { return context.Canceled }, func(error) { t.Error("not a panic") }); !errors.Is(err, context.Canceled) {
		t.Errorf("a cancel: %v", err)
	}
}

// At most archiveMaxEntries entries are shown; the rest are counted.
func TestArchiveEntryCap(t *testing.T) {
	defer func(n int) { archiveMaxEntries = n }(archiveMaxEntries)
	archiveMaxEntries = 3
	dir := t.TempDir()
	var zs []zipSpec
	var ts []tarSpec
	for _, n := range []string{"a", "b", "c", "d", "e"} {
		zs = append(zs, zipSpec{name: n, body: "12"})
		ts = append(ts, tarSpec{name: n, body: "12"})
	}
	for name, data := range map[string][]byte{"five.zip": makeZip(t, zs...), "five.tar.zst": zstdOf(t, makeTar(t, ts...))} {
		lines := archiveLines(t, archiveIn(t, dir, name, data))
		mustContain(t, lines, "5 files, 0 folders, 10 B unpacked", "… 2 more")
		mustNotContain(t, lines, "  d", "  e")
	}
}

// Every compression is read: tars inside, and one file inside with its name and, where
// cheap, its size.
func TestArchiveCompressions(t *testing.T) {
	dir := t.TempDir()
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join("testdata", "archives", name))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for name, format := range map[string]string{"small.tar.xz": "tar.xz", "small.tar.bz2": "tar.bz2"} {
		lines := archiveLines(t, archiveIn(t, dir, name, read(name)))
		mustContain(t, lines, format+" archive", "3 files, 2 folders", "proj/src/main.go", "proj/link -> src/main.go")
	}
	body := bytes.Repeat([]byte("hello "), 1000)
	lines := archiveLines(t, archiveIn(t, dir, "big.tar.zst", zstdOf(t, makeTar(t, tarSpec{name: "hello.txt", body: string(body)}))))
	mustContain(t, lines, "tar.zst archive", "1 file, 0 folders, 5.9K unpacked, packed to 2%")
	lines = archiveLines(t, archiveIn(t, dir, "doc.gz", gzipOf(t, body, "report\x1b[31m.txt", gzip.BestCompression)))
	mustContain(t, lines, "gzip-compressed file", "Inside: report", "Unpacked: 5.9K, as gzip records it, modulo 4 GiB; packed to")
	mustNotContain(t, lines, "\x1b[31m")
	lines = archiveLines(t, archiveIn(t, dir, "doc.zst", zstdOf(t, body)))
	mustContain(t, lines, "zstd-compressed file", "Inside: doc", "Unpacked: 5.9K, as its first zstd frame records it")
	lines = archiveLines(t, archiveIn(t, dir, "note.txt.xz", read("note.txt.xz")))
	mustContain(t, lines, "xz-compressed file", "Inside: note.txt")
	mustNotContain(t, lines, "Unpacked", "damaged")
	lines = archiveLines(t, archiveIn(t, dir, "note.txt.bz2", read("note.txt.bz2")))
	mustContain(t, lines, "bzip2-compressed file", "Inside: note.txt")
	// Named a tar, it is listed as one, so one file in it is a damaged tar; not named one,
	// a tar is found by its start.
	lines = archiveLines(t, archiveIn(t, dir, "x.tgz", gzipOf(t, body, "", gzip.BestSpeed)))
	mustContain(t, lines, "tar.gz archive", "The archive is damaged")
	lines = archiveLines(t, archiveIn(t, dir, "backup.gz", gzipOf(t, makeTar(t, tarSpec{name: "in.txt", body: "x"}), "", gzip.BestSpeed)))
	mustContain(t, lines, "tar.gz archive", "1 file, 0 folders", "in.txt")

	// An xz whose dictionary is over the bound is refused before it is allocated.
	lines = archiveLines(t, archiveIn(t, dir, "bigdict.tar.xz", read("bigdict.tar.xz")))
	mustContain(t, lines, "Not listed further: it needs a dictionary over 64M to unpack")
	mustNotContain(t, lines, "damaged")

	// So is a zstd whose window is over the bound, a tar or one file.
	lines = archiveLines(t, archiveIn(t, dir, "wide.tar.zst", wideZstd))
	mustContain(t, lines, "tar.zst archive", "Not listed further: it needs a window over 128M to unpack")
	mustNotContain(t, lines, "damaged")
	lines = archiveLines(t, archiveIn(t, dir, "wide.zst", wideZstd))
	mustContain(t, lines, "zstd-compressed file", "Not unpacked: it needs a window over 128M to unpack")
	mustNotContain(t, lines, "damaged")

	lines = archiveLines(t, archiveIn(t, dir, "small.7z", read("small.7z")))
	mustContain(t, lines, "7z archive", "Twin does not list the contents of 7-Zip archives")
}

// A cancelled preview stops and reports the cancel, for a zip and a tar's second stage.
func TestArchiveCancel(t *testing.T) {
	dir := t.TempDir()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for name, data := range map[string][]byte{
		"a.zip":    makeZip(t, zipSpec{name: "a", body: "x"}),
		"a.tar.gz": gzipOf(t, makeTar(t, tarSpec{name: "a", body: "x"}), "", gzip.BestSpeed),
	} {
		f := archiveIn(t, dir, name, data)
		head, _ := os.ReadFile(f.Path)
		req := previewRequest{ctx: ctx, source: localFS{}, file: f, head: head, check: &readCheck{}}
		stage, err := archivePreviewer{}.preview(req)
		if err == nil && stage.next != nil {
			_, err = stage.next(ctx)
		}
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v", name, err)
		}
		if !req.check.fresh() {
			t.Errorf("%s: a file left open", name)
		}
	}
}

// Another source's zip is read whole, but only up to archiveMemLimit; a tar streams.
func TestArchiveOtherSources(t *testing.T) {
	defer func(n int64) { archiveMemLimit = n }(archiveMemLimit)
	zipData := makeZip(t, zipSpec{name: "inside.txt", body: strings.Repeat("z", 100)})
	src := newFixtureFS(map[string]string{"/a/x.zip": string(zipData), "/a/y.tgz": string(gzipOf(t, makeTar(t, tarSpec{name: "t.txt", body: "t"}), "", gzip.BestSpeed))})
	files, _ := src.List("/a")
	byName := map[string]file{}
	for _, f := range files {
		byName[f.Name] = f
	}
	msg := previewAll(t, newPreviewRunner(), slotViewer, src, byName["x.zip"], nil)
	mustContain(t, msg.doc.lines, "inside.txt")
	msg = previewAll(t, newPreviewRunner(), slotViewer, src, byName["y.tgz"], nil)
	mustContain(t, msg.doc.lines, "t.txt")
	archiveMemLimit = 64
	msg = previewAll(t, newPreviewRunner(), slotViewer, src, byName["x.zip"], nil)
	mustContain(t, msg.doc.lines, "A zip over 64 B is listed on local files only")
	mustNotContain(t, msg.doc.lines, "inside.txt")
}

// fixtureArchives is a folder with a small zip and a small tar.gz, fixture files, so that
// their sizes on the goldens never follow an encoder's output. project.zip holds a folder,
// main.go, build.sh and an encrypted key.pem; site.tar.gz a folder, index.html, a link and
// ../escape.sh.
func fixtureArchives(t *testing.T) *fixtureFS {
	read := func(name string) string {
		b, err := os.ReadFile(filepath.Join("testdata", "archives", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	return newFixtureFS(map[string]string{
		"/home/user/dl/project.zip": read("project.zip"),
		"/home/user/dl/site.tar.gz": read("site.tar.gz"),
		"/home/user/other/x":        "",
	})
}

func TestGoldenArchive(t *testing.T) {
	for _, tt := range []struct {
		name, file    string
		width, height int
		quick         bool
	}{
		{"zip_viewer_160", "project.zip", 160, 22, false},
		{"zip_viewer_80", "project.zip", 80, 22, false},
		{"zip_quick_80", "project.zip", 80, 22, true},
		{"targz_viewer_120", "site.tar.gz", 120, 22, false},
		{"targz_quick_40", "site.tar.gz", 40, 24, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			m := goldenModel(t, tt.width, tt.height, fixtureArchives(t), "/home/user/dl", "/home/user/other")
			k := press(tea.KeyF3)
			if tt.quick {
				k = ctrlQ
			}
			m = send(t, cursorTo(t, m, tt.file), k)
			golden.RequireEqual(t, frame(m))
		})
	}
}

func TestGoldenArchiveANSI(t *testing.T) {
	m := goldenModel(t, 140, 20, fixtureArchives(t), "/home/user/dl", "/home/user/other")
	m = send(t, cursorTo(t, m, "project.zip"), press(tea.KeyF3))
	golden.RequireEqual(t, m.render()+"\n")
	for i, l := range strings.Split(m.render(), "\n") {
		if !onlySGR(l) {
			t.Errorf("line %d: %q", i, l)
		}
	}
}

// zip64Of is data, a zip with no comment, with a zip64 end record and its locator before its
// end record, whose fields then say "see zip64"; with stub in front of it all.
func zip64Of(t *testing.T, data []byte, stub string) []byte {
	t.Helper()
	end := data[len(data)-zipEOCDLen:]
	if string(end[:4]) != zipEOCDSig {
		t.Fatal("no end record")
	}
	count, n, off := le16(end[10:]), le32(end[12:]), le32(end[16:])
	at64 := len(data) - zipEOCDLen
	rec := make([]byte, zip64EOCDLen)
	copy(rec, zip64EOCDSig)
	binary.LittleEndian.PutUint64(rec[4:], zip64EOCDLen-12)
	binary.LittleEndian.PutUint64(rec[24:], uint64(count))
	binary.LittleEndian.PutUint64(rec[32:], uint64(count))
	binary.LittleEndian.PutUint64(rec[40:], uint64(n))
	binary.LittleEndian.PutUint64(rec[48:], uint64(off))
	loc := make([]byte, 20)
	copy(loc, zip64LocatorSig)
	binary.LittleEndian.PutUint64(loc[8:], uint64(at64))
	binary.LittleEndian.PutUint32(loc[16:], 1)
	newEnd := append([]byte(nil), end...)
	binary.LittleEndian.PutUint16(newEnd[8:], 0xffff)
	binary.LittleEndian.PutUint16(newEnd[10:], 0xffff)
	binary.LittleEndian.PutUint32(newEnd[12:], 0xffffffff)
	binary.LittleEndian.PutUint32(newEnd[16:], 0xffffffff)
	out := append([]byte(stub), data[:at64]...)
	out = append(out, rec...)
	out = append(out, loc...)
	return append(out, newEnd...)
}

// A zip with a stub in front (a self-extracting one), a zip64 one, and both, list alike.
func TestArchiveZipLayouts(t *testing.T) {
	dir := t.TempDir()
	data := makeZip(t, zipSpec{name: "a.txt", body: "aaa"}, zipSpec{name: "sub/b.txt", body: "bb"})
	stub := "MZ" + strings.Repeat("\x90", 300)
	for name, z := range map[string][]byte{
		"plain.zip":      data,
		"stub.zip":       append([]byte(stub), data...),
		"zip64.zip":      zip64Of(t, data, ""),
		"stub-zip64.zip": zip64Of(t, data, stub),
	} {
		lines := archiveLines(t, archiveIn(t, dir, name, z))
		mustContain(t, lines, "2 files, 0 folders, 5 B unpacked", "a.txt", "sub/b.txt")
		mustNotContain(t, lines, "damaged", "more")
	}
}

// A record with a DOS time and no extended timestamp shows the wall time as stored; one
// made on MS-DOS or Windows takes its folder and read-only bits from the DOS attributes.
func TestArchiveZipRecords(t *testing.T) {
	dir := t.TempDir()
	data := zipWithRecords([]string{"unix.txt", "DIR", "RO.TXT", "ntfs.txt"}, 5, 4, func(i int, rec []byte) {
		binary.LittleEndian.PutUint16(rec[12:], 12<<11|34<<5|28) // 12:34:56
		binary.LittleEndian.PutUint16(rec[30:], 0)               // No extra: no zip64 size either
		binary.LittleEndian.PutUint32(rec[24:], 5)
		switch i {
		case 1:
			binary.LittleEndian.PutUint16(rec[4:], 20) // MS-DOS
			binary.LittleEndian.PutUint32(rec[38:], 0x10)
		case 2:
			binary.LittleEndian.PutUint16(rec[4:], 20)
			binary.LittleEndian.PutUint32(rec[38:], 0x01)
		case 3:
			binary.LittleEndian.PutUint16(rec[4:], 11<<8|20) // NTFS
			binary.LittleEndian.PutUint32(rec[38:], 0x20)
		}
	})
	data = fixExtraLess(data)
	lines := archiveLines(t, archiveIn(t, dir, "dos.zip", data))
	mustContain(t, lines,
		"-rw-r--r--     5  2024-01-01 12:34  unix.txt",
		"drwxr-xr-x     -  2024-01-01 12:34  DIR",
		"-r--r--r--     5  2024-01-01 12:34  RO.TXT",
		"-rw-r--r--     5  2024-01-01 12:34  ntfs.txt",
		"3 files, 1 folder")
	mustNotContain(t, lines, "damaged")
}

// fixExtraLess drops the 12 bytes of extra field zipWithRecords writes after each name, for
// records edited to have none, and fixes the directory's length in the end record.
func fixExtraLess(data []byte) []byte {
	end := data[len(data)-zipEOCDLen:]
	off, n := int(le32(end[16:])), int(le32(end[12:]))
	dir := data[off : off+n]
	var out []byte
	for len(dir) >= zipEntryLen {
		nameLen := int(le16(dir[28:]))
		out = append(out, dir[:zipEntryLen+nameLen]...)
		dir = dir[zipEntryLen+nameLen+12:]
	}
	res := append(append([]byte(nil), data[:off]...), out...)
	newEnd := append([]byte(nil), end...)
	binary.LittleEndian.PutUint32(newEnd[12:], uint32(len(out)))
	return append(res, newEnd...)
}

// A zip read past the time budget stops and says so.
func TestArchiveZipTimeBudget(t *testing.T) {
	defer func(d time.Duration) { archiveTimeBudget = d }(archiveTimeBudget)
	archiveTimeBudget = 0
	dir := t.TempDir()
	lines := archiveLines(t, archiveIn(t, dir, "a.zip", makeZip(t, zipSpec{name: "a", body: "x"})))
	mustContain(t, lines, "zip archive", "Listing stopped after 0s: the archive goes on")
	mustNotContain(t, lines, "damaged")
}

// listTar is the listing of data, a plain tar, read whole.
func listTar(t *testing.T, data []byte) archiveListing {
	t.Helper()
	f := archiveIn(t, t.TempDir(), "x.tar", data)
	l := archiveListing{format: "tar", size: f.Size, declared: -1}
	if err := readTar(previewRequest{ctx: context.Background(), source: localFS{}, file: f, check: &readCheck{}}, uncompressed, &l); err != nil {
		t.Fatal(err)
	}
	return l
}

// The tar extensions: a PAX global header is not an entry, a GNU long name is whole, a GNU
// sparse file shows its real size.
func TestArchiveTarFormats(t *testing.T) {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Typeflag: tar.TypeXGlobalHeader, PAXRecords: map[string]string{"comment": "global"}, Format: tar.FormatPAX}); err != nil {
		t.Fatal(err)
	}
	if err := tw.WriteHeader(&tar.Header{Name: "only.txt", Typeflag: tar.TypeReg, Mode: 0o644, ModTime: archiveTime}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	l := listTar(t, buf.Bytes())
	mustContain(t, l.lines(nil, treeGlyphsFor(false), 0), "1 file, 0 folders", "only.txt")

	long := strings.Repeat("deep/", 40) + "end.txt"
	buf.Reset()
	tw = tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: long, Typeflag: tar.TypeReg, Mode: 0o644, ModTime: archiveTime, Format: tar.FormatGNU}); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(buf.Bytes(), []byte("././@LongLink")) {
		t.Fatal("not a GNU long name")
	}
	l = listTar(t, buf.Bytes())
	mustContain(t, l.lines(nil, treeGlyphsFor(false), 0), "1 file, 0 folders", "  "+long)

	l = listTar(t, gnuSparse(t))
	mustContain(t, l.lines(nil, treeGlyphsFor(false), 0), "1 file, 0 folders, 1.0M unpacked", "1.0M  2024-05-01 12:00  sparse.img")
	mustNotContain(t, l.lines(nil, treeGlyphsFor(false), 0), "damaged")
}

// gnuSparse is a tar of one old GNU sparse file: 512 bytes of data at offset 0 of a file of
// 1 MiB.
func gnuSparse(t *testing.T) []byte {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{Name: "sparse.img", Typeflag: tar.TypeReg, Size: 512, Mode: 0o644, ModTime: archiveTime, Format: tar.FormatGNU}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(bytes.Repeat([]byte{'d'}, 512)); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	b := buf.Bytes()
	h := b[:512]
	h[156] = tar.TypeGNUSparse
	copy(h[386:398], fmt.Sprintf("%011o\x00", 0))   // The first region's offset
	copy(h[398:410], fmt.Sprintf("%011o\x00", 512)) // and length
	copy(h[483:495], fmt.Sprintf("%011o\x00", 1<<20))
	copy(h[148:156], "        ")
	var sum int64
	for _, c := range h {
		sum += int64(c)
	}
	copy(h[148:156], fmt.Sprintf("%06o\x00 ", sum))
	return b
}

// The auditor's listing: 5000 symlinks with names and targets of 4000 characters. Its
// document stays small, each row fits the width, and wrapping it is quick.
func TestArchiveLongLinksStaySmall(t *testing.T) {
	var ts []tarSpec
	for i := range 5000 {
		n := fmt.Sprintf("%04d", i)
		ts = append(ts, tarSpec{name: n + strings.Repeat("n", 3996), typ: tar.TypeSymlink, link: n + strings.Repeat("t", 3996)})
	}
	f := archiveIn(t, t.TempDir(), "links.tar.gz", gzipOf(t, makeTar(t, ts...), "", gzip.BestCompression))
	m := newTestModel(t, t.TempDir(), t.TempDir())
	st := m.styles
	msg := previewAll(t, newPreviewRunner(), slotViewer, localFS{}, f, &st)
	if msg.err != nil || msg.doc.partial {
		t.Fatalf("partial %v, %v", msg.doc.partial, msg.err)
	}
	text := msg.doc.text()
	if len(text) > archiveDocMax+1024 {
		t.Errorf("a document of %d bytes", len(text))
	}
	for _, l := range msg.doc.lines {
		if w := ansi.StringWidth(l); w > 100 {
			t.Fatalf("a row of %d cells: %q", w, l)
		}
	}
	mustContain(t, msg.doc.lines, "5000 files, 0 folders", "0000nnn", "…", "4999nnn")
	start := time.Now()
	calculateWrappedLines(text, 100)
	limit := 250 * time.Millisecond // It takes about 60 ms; the freeze was 9 s
	if raceEnabled {
		limit *= 20
	}
	if d := time.Since(start); d > limit {
		t.Errorf("wrapping took %s", d)
	}
	t.Logf("%d bytes, %d lines, wrapped in %s", len(text), len(msg.doc.lines), time.Since(start))
}

// The rows stop at archiveDocMax bytes; the rest are counted.
func TestArchiveDocCap(t *testing.T) {
	defer func(n int) { archiveDocMax = n }(archiveDocMax)
	archiveDocMax = 300
	var zs []zipSpec
	for i := range 20 {
		zs = append(zs, zipSpec{name: fmt.Sprintf("file-%02d.txt", i), body: "x"})
	}
	lines := archiveLines(t, archiveIn(t, t.TempDir(), "many.zip", makeZip(t, zs...)))
	if n := len(strings.Join(lines, "\n")); n > 400 {
		t.Errorf("%d bytes", n)
	}
	mustContain(t, lines, "20 files", "file-00.txt", " more")
	mustNotContain(t, lines, "file-19.txt")
}

// The runner cuts any document past previewDocMax bytes, with a line saying so.
func TestPreviewDocCap(t *testing.T) {
	defer func(n int) { previewDocMax = n }(previewDocMax)
	previewDocMax = 1000
	var big []string
	for range 100 {
		big = append(big, strings.Repeat("x", 99))
	}
	r := newPreviewRunner()
	req := previewRequest{ctx: context.Background(), source: localFS{}, check: &readCheck{}}
	msg := r.finish(slotViewer, 1, produced{req: req, p: textPreviewer{}, stage: previewStage{doc: previewDoc{kind: textKind, lines: big}}})
	n := len(msg.doc.lines)
	if !msg.doc.partial || n != 11 || msg.doc.lines[n-1] != "--- Preview cut at 1.0K ---" {
		t.Errorf("partial %v, %d lines, last %q", msg.doc.partial, n, msg.doc.lines[n-1])
	}
	small := r.finish(slotViewer, 2, produced{req: req, p: textPreviewer{}, stage: previewStage{doc: previewDoc{kind: textKind, lines: big[:5]}}})
	if small.doc.partial || len(small.doc.lines) != 5 {
		t.Errorf("a small document changed: %d lines", len(small.doc.lines))
	}
}
