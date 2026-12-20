package main

import (
	"bufio"
	"bytes"
	"compress/bzip2"
	"compress/gzip"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/therootcompany/xz"
)

// Reading archives, shared by their listing in the previews (preview_archive.go) and their
// index as a source (archive_index.go, archive_source.go): what format a file is, the
// directory of a zip record by record, the decoders of compressed streams with their
// memory bounds, and the guard that turns a decoder's panic into an error. Nothing here
// touches the filesystem: every function reads what it is given.

// archiveEntry is one entry of an archive, as stored.
type archiveEntry struct {
	name      string
	mode      fs.FileMode
	size      int64     // Unpacked, as declared; -1 for a folder or unknown
	mod       time.Time // Zero when not stored
	wall      bool      // mod is a wall time with no zone (a zip's DOS time): drawn as it is
	link      string    // A link's target
	hard      bool      // link is a hard link's
	encrypted bool
	unsafe    bool      // Its path or its link's target leads outside the archive; set by add
	zip       zipMember // Where a zip's member is; the listing reads none of it
}

// zipMember is where the data of a zip's member is and how it is stored, as its directory
// record says.
type zipMember struct {
	offset int64 // Of its local header, from the start of the zip
	csize  int64 // Stored (compressed) size
	method uint16
	flags  uint16
	crc    uint32
}

// The decoders' memory bounds: what xz -9 and zstd --ultra -22 need, no more.
const (
	xzDictMax     = 64 << 20
	zstdWindowMax = 128 << 20
)

// archiveFormat is what sniffArchive found.
type archiveFormat int

const (
	notArchive archiveFormat = iota
	zipArchive
	tarArchive
	sevenZipArchive
	compressedStream // A tar or one file, compressed
)

// compression is how a stream is compressed.
type compression int

const (
	uncompressed compression = iota
	gzipped
	bzipped
	xzed
	zstded
)

// The names of the compressions, and of a tar compressed with each.
var (
	compressionNames = [...]string{"", "gzip", "bzip2", "xz", "zstd"}
	tarNames         = [...]string{"tar", "tar.gz", "tar.bz2", "tar.xz", "tar.zst"}
)

// guardArchive runs read, a reading of an archive, and hands a panic of a decoder to
// failed as an error, so that what was read before it stays, with a note. A cancelled read
// returns its error.
func guardArchive(read func() error, failed func(error)) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = nil
			failed(fmt.Errorf("its decoder failed: %v", r))
		}
	}()
	return read()
}

// namedTar reports whether name says a compressed tar: "x.tar.gz", "x.tgz".
func namedTar(name string) bool {
	n := strings.ToLower(name)
	for _, suffix := range []string{".tgz", ".tbz", ".tbz2", ".txz", ".tzst", ".tar.gz", ".tar.bz2", ".tar.xz", ".tar.zst"} {
		if strings.HasSuffix(n, suffix) {
			return true
		}
	}
	return false
}

// sniffArchive says what an archive named name, whose content starts with head, is: by its
// magic bytes, else by its extension.
func sniffArchive(name string, head []byte) (archiveFormat, compression) {
	has := func(magic string) bool { return bytes.HasPrefix(head, []byte(magic)) }
	switch {
	case has("PK\x03\x04"), has("PK\x05\x06"), has("PK\x07\x08"):
		return zipArchive, uncompressed
	case has("7z\xbc\xaf\x27\x1c"):
		return sevenZipArchive, uncompressed
	case has("\x1f\x8b"):
		return compressedStream, gzipped
	case has("BZh") && len(head) > 3 && head[3] >= '1' && head[3] <= '9':
		return compressedStream, bzipped
	case has("\xfd7zXZ\x00"):
		return compressedStream, xzed
	case has("\x28\xb5\x2f\xfd"):
		return compressedStream, zstded
	case isTarHeader(head):
		return tarArchive, uncompressed
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".zip", ".jar":
		return zipArchive, uncompressed // A zip may have something in front: a stub
	case ".tar":
		return tarArchive, uncompressed
	case ".7z":
		return sevenZipArchive, uncompressed
	}
	return notArchive, uncompressed
}

// isTarHeader reports whether b starts with a tar header: the ustar magic, or an old
// header whose checksum is right.
func isTarHeader(b []byte) bool {
	if len(b) < 512 {
		return false
	}
	b = b[:512]
	if string(b[257:262]) == "ustar" {
		return true
	}
	want, ok := parseOctal(b[148:156])
	if !ok {
		return false
	}
	var sum int64
	for i, c := range b {
		if i >= 148 && i < 156 {
			c = ' '
		}
		sum += int64(c)
	}
	return sum == want && sum != 8*' ' // A block of zeros is the end, not a header
}

// parseOctal reads an octal number padded with spaces and NULs.
func parseOctal(b []byte) (int64, bool) {
	s := strings.Trim(string(b), " \x00")
	if s == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(s, 8, 64)
	return n, err == nil
}

// overBound words an error of a decoder's memory bounds: an archive that may well be
// sound, but needs more memory than a preview may take.
func overBound(err error) (string, bool) {
	switch {
	case errors.Is(err, xz.ErrMemlimit):
		return fmt.Sprintf("it needs a dictionary over %s to unpack", formatBytes(xzDictMax)), true
	case errors.Is(err, zstd.ErrWindowSizeExceeded), errors.Is(err, zstd.ErrDecoderSizeExceeded):
		return fmt.Sprintf("it needs a window over %s to unpack", formatBytes(zstdWindowMax)), true
	}
	return "", false
}

// The zip records read.
const (
	zipEOCDSig      = "PK\x05\x06"
	zip64LocatorSig = "PK\x06\x07"
	zip64EOCDSig    = "PK\x06\x06"
	zipEntrySig     = "PK\x01\x02"
	zipEOCDLen      = 22
	zip64EOCDLen    = 56
	zipEntryLen     = 46
)

// zipDirectory finds the central directory of the zip ra of size bytes: where it starts,
// how long it is, where the zip starts in the file (base: after a stub in front of it,
// which the offsets of its records do not count) and how many entries it says it has.
func zipDirectory(ra io.ReaderAt, size int64) (off, n, base int64, count uint64, err error) {
	tail := min(size, 0xffff+zipEOCDLen)
	buf := make([]byte, tail)
	if _, err := ra.ReadAt(buf, size-tail); err != nil && !errors.Is(err, io.EOF) {
		return 0, 0, 0, 0, err
	}
	at := -1
	for i := len(buf) - zipEOCDLen; i >= 0; i-- {
		if string(buf[i:i+4]) == zipEOCDSig && i+zipEOCDLen+int(le16(buf[i+20:])) <= len(buf) {
			at = i
			break
		}
	}
	if at < 0 {
		return 0, 0, 0, 0, errors.New("no zip directory at its end")
	}
	e := buf[at:]
	count, n, off = uint64(le16(e[10:])), int64(le32(e[12:])), int64(le32(e[16:]))
	end := size - tail + int64(at) // Where the directory ends: at its end record
	if end >= 20 {
		loc := make([]byte, 20)
		if _, err := ra.ReadAt(loc, end-20); err == nil && string(loc[:4]) == zip64LocatorSig {
			// The record is where the locator says, counted from the start of the zip, or,
			// with a stub in front of the zip, right before the locator.
			r := make([]byte, zip64EOCDLen)
			at64 := int64(-1)
			for _, try := range []int64{int64(binary.LittleEndian.Uint64(loc[8:])), end - 20 - zip64EOCDLen} {
				if try < 0 || try > end-20-zip64EOCDLen {
					continue
				}
				if _, err := ra.ReadAt(r, try); err != nil {
					return 0, 0, 0, 0, err
				}
				if string(r[:4]) == zip64EOCDSig {
					at64 = try
					break
				}
			}
			if at64 < 0 {
				return 0, 0, 0, 0, errors.New("its zip64 directory record is missing")
			}
			count = binary.LittleEndian.Uint64(r[32:])
			n64, off64 := binary.LittleEndian.Uint64(r[40:]), binary.LittleEndian.Uint64(r[48:])
			if n64 > uint64(size) || off64 > uint64(size) {
				return 0, 0, 0, 0, errors.New("its directory is out of the file")
			}
			n, off, end = int64(n64), int64(off64), at64
		}
	}
	if n > end {
		return 0, 0, 0, 0, errors.New("its directory is out of the file")
	}
	if base = end - n - off; base > 0 { // Something in front of the zip (a stub): offsets count from its start
		off += base
	} else {
		base = 0
	}
	if off < 0 || off+n > end {
		return 0, 0, 0, 0, errors.New("its directory is out of the file")
	}
	return off, n, base, count, nil
}

func le16(b []byte) uint16 { return binary.LittleEndian.Uint16(b) }
func le32(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }

// zipEntry is the entry of a directory record: f, its fixed part, its name and its extra
// fields.
func zipEntry(f []byte, name string, extra []byte) archiveEntry {
	flags, method := le16(f[8:]), le16(f[10:])
	usize := int64(le32(f[24:]))
	e := archiveEntry{name: name, size: usize, encrypted: flags&1 != 0 || method == 99}
	e.zip = zipMember{offset: int64(le32(f[42:])), csize: int64(le32(f[20:])), method: method, flags: flags, crc: le32(f[16:])}
	e.mod, e.wall = dosTime(le16(f[14:]), le16(f[12:])), true
	for len(extra) >= 4 {
		id, sz := le16(extra), int(le16(extra[2:]))
		if sz > len(extra)-4 {
			break
		}
		data := extra[4 : 4+sz]
		switch id {
		case 0x0001: // Zip64: the fields that did not fit, in this order
			if le32(f[24:]) == 0xffffffff && len(data) >= 8 {
				e.size = int64(min(binary.LittleEndian.Uint64(data), 1<<62))
				data = data[8:]
			}
			if le32(f[20:]) == 0xffffffff && len(data) >= 8 {
				e.zip.csize = int64(min(binary.LittleEndian.Uint64(data), 1<<62))
				data = data[8:]
			}
			if le32(f[42:]) == 0xffffffff && len(data) >= 8 {
				e.zip.offset = int64(min(binary.LittleEndian.Uint64(data), 1<<62))
			}
		case 0x5455: // Extended timestamp: the modification time, UTC
			if len(data) >= 5 && data[0]&1 != 0 {
				e.mod, e.wall = time.Unix(int64(le32(data[1:])), 0), false
			}
		}
		extra = extra[4+sz:]
	}
	attr := le32(f[38:])
	switch le16(f[4:]) >> 8 { // The system that made it
	case 3, 19: // Unix, macOS
		e.mode = modeOfUnix(attr >> 16)
	case 0, 11, 14: // MS-DOS, NTFS, VFAT
		e.mode = 0o644
		if attr&0x10 != 0 {
			e.mode = fs.ModeDir | 0o755
		}
		if attr&1 != 0 {
			e.mode &^= 0o222
		}
	}
	if strings.HasSuffix(name, "/") || strings.HasSuffix(name, `\`) {
		e.mode |= fs.ModeDir
	}
	if e.mode.Perm() == 0 { // Not recorded
		e.mode |= 0o644
		if e.mode.IsDir() {
			e.mode |= 0o111
		}
	}
	if e.mode.IsDir() {
		e.size = -1
	}
	return e
}

// dosTime is an MS-DOS date and time, as a wall time; zero when there is no date.
func dosTime(d, t uint16) time.Time {
	if d == 0 {
		return time.Time{}
	}
	return time.Date(int(d>>9)+1980, time.Month(d>>5&0xf), int(d&0x1f), int(t>>11), int(t>>5&0x3f), int(t&0x1f)*2, 0, time.UTC)
}

// modeOfUnix is the fs.FileMode of a Unix st_mode.
func modeOfUnix(m uint32) fs.FileMode {
	mode := fs.FileMode(m & 0o777)
	switch m & 0xf000 {
	case 0x4000:
		mode |= fs.ModeDir
	case 0xa000:
		mode |= fs.ModeSymlink
	case 0x1000:
		mode |= fs.ModeNamedPipe
	case 0x2000:
		mode |= fs.ModeDevice | fs.ModeCharDevice
	case 0x6000:
		mode |= fs.ModeDevice
	case 0xc000:
		mode |= fs.ModeSocket
	}
	if m&0o4000 != 0 {
		mode |= fs.ModeSetuid
	}
	if m&0o2000 != 0 {
		mode |= fs.ModeSetgid
	}
	if m&0o1000 != 0 {
		mode |= fs.ModeSticky
	}
	return mode
}

// decompressor unpacks r as c says; its Close releases the decoder. A variable, so that a
// test can give a decoder that panics.
var decompressor = func(c compression, r io.Reader) (io.ReadCloser, error) {
	switch c {
	case gzipped:
		return gzip.NewReader(r)
	case bzipped:
		return io.NopCloser(bzip2.NewReader(r)), nil
	case xzed:
		x, err := xz.NewReader(r, xzDictMax)
		if err != nil {
			return nil, err
		}
		return io.NopCloser(x), nil
	case zstded:
		d, err := zstd.NewReader(r, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true),
			zstd.WithDecoderMaxWindow(zstdWindowMax))
		if err != nil {
			return nil, err
		}
		return d.IOReadCloser(), nil
	}
	return io.NopCloser(r), nil
}

// walkZip reads the zip directory of ra, of size bytes, one record at a time, handing each
// entry to each, and to declared the number of entries the directory says it has when it
// can hold them; a damaged or cut directory stops it there, with an error. Offsets in the
// entries count from the start of the file (a stub in front of the zip included).
func walkZip(ra io.ReaderAt, size int64, declared func(int), each func(archiveEntry) error) error {
	off, n, base, count, err := zipDirectory(ra, size)
	if err != nil {
		return err
	}
	if count <= uint64(n/zipEntryLen) { // Else it cannot hold them: listed to its end
		declared(int(count))
	}
	r := bufio.NewReaderSize(io.NewSectionReader(ra, off, n), 64<<10)
	var fixed [zipEntryLen]byte
	for i := uint64(0); i < count; i++ {
		if _, err := r.Peek(1); errors.Is(err, io.EOF) {
			return fmt.Errorf("it says it has %d entries, its directory holds %d", count, i)
		}
		if _, err := io.ReadFull(r, fixed[:]); err != nil {
			if errors.Is(err, io.ErrUnexpectedEOF) {
				err = fmt.Errorf("its directory ends in entry %d", i+1)
			}
			return err
		}
		if string(fixed[:4]) != zipEntrySig {
			return fmt.Errorf("entry %d of its directory is not one", i+1)
		}
		f := fixed[:]
		name := make([]byte, le16(f[28:]))
		extra := make([]byte, le16(f[30:]))
		_, err := io.ReadFull(r, name)
		if err == nil {
			_, err = io.ReadFull(r, extra)
		}
		if err == nil {
			_, err = r.Discard(int(le16(f[32:])))
		}
		if err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				err = fmt.Errorf("its directory ends in entry %d", i+1)
			}
			return err
		}
		e := zipEntry(f, string(name), extra)
		e.zip.offset += base
		if err := each(e); err != nil {
			return err
		}
	}
	return nil
}
