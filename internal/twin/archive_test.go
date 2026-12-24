package twin

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/charmbracelet/x/exp/golden"
	"github.com/klauspost/compress/zstd"
)

// memberTime is the time of every member of a test archive.
var memberTime = time.Date(2024, 3, 1, 12, 0, 0, 0, time.UTC)

// tm is a member of a tar written by writeTar: a file unless typ says otherwise.
type tm struct {
	name, body string
	typ        byte
	link       string
	mode       int64
}

// tarBytes writes members as a tar, compressed as comp says (gzip or zstd).
func tarBytes(t *testing.T, comp compression, members ...tm) []byte {
	t.Helper()
	var raw bytes.Buffer
	tw := tar.NewWriter(&raw)
	for _, m := range members {
		h := &tar.Header{Name: m.name, Typeflag: m.typ, Linkname: m.link, Mode: m.mode, ModTime: memberTime, Format: tar.FormatPAX}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(m.body))
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatalf("%s: %v", m.name, err)
		}
		if _, err := io.WriteString(tw, m.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	switch comp {
	case gzipped:
		var out bytes.Buffer
		zw := gzip.NewWriter(&out)
		if _, err := zw.Write(raw.Bytes()); err != nil || zw.Close() != nil {
			t.Fatal(err)
		}
		return out.Bytes()
	case zstded:
		enc, err := zstd.NewWriter(nil)
		if err != nil {
			t.Fatal(err)
		}
		return enc.EncodeAll(raw.Bytes(), nil)
	}
	return raw.Bytes()
}

// zm is a member of a zip written by zipBytes: deflated unless method says, a folder when
// its name ends in "/", a symlink with mode set to one.
type zm struct {
	name, body string
	method     uint16
	mode       fs.FileMode
	raw        *zip.FileHeader // Written as it is, with body as its stored data (CreateRaw)
}

func zipBytes(t *testing.T, members ...zm) []byte {
	t.Helper()
	var out bytes.Buffer
	zw := zip.NewWriter(&out)
	for _, m := range members {
		if m.raw != nil {
			w, err := zw.CreateRaw(m.raw)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := io.WriteString(w, m.body); err != nil {
				t.Fatal(err)
			}
			continue
		}
		h := &zip.FileHeader{Name: m.name, Method: m.method, Modified: memberTime}
		if m.method == 0 && !strings.HasSuffix(m.name, "/") {
			h.Method = zip.Deflate
		}
		if m.method == 1 { // Stored
			h.Method = zip.Store
		}
		if m.mode != 0 {
			h.SetMode(m.mode)
		}
		w, err := zw.CreateHeader(h)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.WriteString(w, m.body); err != nil {
			t.Fatal(err)
		}
	}
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

// writeArchive writes b as name in dir and returns its path.
func writeArchive(t *testing.T, dir, name string, b []byte) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// readArchiveAt indexes the local archive at p as a pane entering it from its folder would.
func readArchiveAt(t *testing.T, p string) *archiveSource {
	t.Helper()
	f := file{Name: filepath.Base(p), Path: p, ID: localID(p, false)}
	s, err := readArchive(context.Background(), archiveRequest{outer: localFS{}, outerDir: filepath.Dir(p), f: f}, noProgress{})
	if err != nil {
		t.Fatalf("%s: %v", p, err)
	}
	return s
}

// listNames lists dir of src: the names, sorted, with "/" after a folder's.
func listNames(t *testing.T, src Source, dir string) ([]string, error) {
	t.Helper()
	files, err := src.List(dir)
	var names []string
	for _, f := range files {
		n := f.Name
		if f.IsDir {
			n += "/"
		}
		names = append(names, n)
	}
	slices.Sort(names)
	return names, err
}

// member reads the file p of src whole.
func member(t *testing.T, src Source, p string) string {
	t.Helper()
	r, err := src.Open(p)
	if err != nil {
		t.Fatalf("open %s: %v", p, err)
	}
	defer r.Close()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return string(b)
}

// The members of every format list and read the same.
func TestArchiveFormatsListAndOpen(t *testing.T) {
	dir := t.TempDir()
	members := []tm{{name: "top.txt", body: "top"}, {name: "dir/", typ: tar.TypeDir, mode: 0o750},
		{name: "dir/inner.txt", body: strings.Repeat("inner ", 5000)}, {name: "implied/deep/f", body: "deep"}}
	var zips []zm
	for _, m := range members {
		zips = append(zips, zm{name: m.name, body: m.body})
	}
	zips[0].method = 1 // Stored
	for name, b := range map[string][]byte{
		"a.tar":     tarBytes(t, uncompressed, members...),
		"a.tar.gz":  tarBytes(t, gzipped, members...),
		"a.tar.zst": tarBytes(t, zstded, members...),
		"a.zip":     zipBytes(t, zips...),
	} {
		t.Run(name, func(t *testing.T) {
			s := readArchiveAt(t, writeArchive(t, dir, name, b))
			if got, err := listNames(t, s, "/"); err != nil || !slices.Equal(got, []string{"dir/", "implied/", "top.txt"}) {
				t.Errorf("top lists %q, %v", got, err)
			}
			if got, _ := listNames(t, s, "/implied"); !slices.Equal(got, []string{"deep/"}) {
				t.Errorf("an implied folder lists %q", got)
			}
			if got := member(t, s, "/dir/inner.txt"); got != strings.Repeat("inner ", 5000) {
				t.Errorf("inner.txt reads %d bytes", len(got))
			}
			if got := member(t, s, "/top.txt"); got != "top" {
				t.Errorf("top.txt reads %q", got)
			}
			if got := member(t, s, "/implied/deep/f"); got != "deep" {
				t.Errorf("f reads %q", got)
			}
			files, _ := s.List("/")
			for _, f := range files {
				if f.Name == "top.txt" && (f.Size != 3 || !f.ModTime.Equal(memberTime) || !f.Mode.IsRegular()) {
					t.Errorf("top.txt listed as %+v", f)
				}
			}
			if _, err := s.Open("/dir"); err == nil {
				t.Error("a folder opened")
			}
			if _, err := s.Open("/nothing"); !errors.Is(err, fs.ErrNotExist) {
				t.Errorf("a missing member: %v", err)
			}
			if _, err := s.List("/top.txt"); err == nil {
				t.Error("a file listed as a folder")
			}
			if p, ok := s.Parent("/"); p != "" || !ok {
				t.Errorf("the top's parent is %q", p)
			}
			if p, _ := s.Parent("/dir"); p != "/" {
				t.Errorf("dir's parent is %q", p)
			}
		})
	}
}

// Hostile names never make a path outside the index, and every one is accounted for.
func TestArchiveHostileTarMembers(t *testing.T) {
	dir := t.TempDir()
	deep := strings.Repeat("d/", 60) + "bottom"
	b := tarBytes(t, gzipped,
		tm{name: "../evil", body: "x"},
		tm{name: "/etc/passwd", body: "root"},
		tm{name: "a/../../b", body: "x"},
		tm{name: "./ok/./f", body: "ok"},
		tm{name: "dup", body: "first"},
		tm{name: "dup", body: "second"},
		tm{name: "clash", body: "a file"},
		tm{name: "clash/", typ: tar.TypeDir},
		tm{name: "clash/in", body: "in"},
		tm{name: "folder/", typ: tar.TypeDir},
		tm{name: "folder", body: "a file after a folder"},
		tm{name: "ln", typ: tar.TypeSymlink, link: "../../etc/shadow"},
		tm{name: "hl", typ: tar.TypeLink, link: "dup"},
		tm{name: "hl-missing", typ: tar.TypeLink, link: "nowhere"},
		tm{name: "suid", body: "#!", mode: 0o4755},
		tm{name: "dev", typ: tar.TypeChar, mode: 0o600},
		tm{name: "fifo", typ: tar.TypeFifo},
		tm{name: "\xff\xfe-not-utf8", body: "bytes"},
		tm{name: deep, body: "deep"},
	)
	s := readArchiveAt(t, writeArchive(t, dir, "evil.tgz", b))
	got, err := listNames(t, s, "/")
	want := []string{"clash/", "d/", "dev", "dup", "etc/", "fifo", "folder/", "hl", "ln", "ok/", "suid", "\xff\xfe-not-utf8"}
	if !slices.Equal(got, want) {
		t.Errorf("top lists %q, want %q", got, want)
	}
	var note listNote
	if !errors.As(err, &note) {
		t.Fatalf("no note at the top: %v", err)
	}
	for _, w := range []string{`2 entries with ".." in their path left out`, "1 entry with an absolute path",
		"1 entry named more than once", "2 entries of the same name as a folder", "1 entry left out as hard links"} {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("the note %q does not say %q", err, w)
		}
	}
	if _, err := listNames(t, s, "/ok"); err != nil {
		t.Errorf("a folder below the top has a note: %v", err)
	}
	if got := member(t, s, "/dup"); got != "second" {
		t.Errorf("dup reads %q: not the last one", got)
	}
	if got := member(t, s, "/hl"); got != "second" {
		t.Errorf("the hard link reads %q", got)
	}
	if got := member(t, s, "/etc/passwd"); got != "root" {
		t.Errorf("/etc/passwd reads %q", got)
	}
	if got := member(t, s, "/clash/in"); got != "in" {
		t.Errorf("clash/in reads %q", got)
	}
	if got := member(t, s, "/"+deep); got != "deep" {
		t.Errorf("the deep file reads %q", got)
	}
	if got := member(t, s, "/\xff\xfe-not-utf8"); got != "bytes" {
		t.Errorf("the non-UTF-8 name reads %q", got)
	}
	files, _ := s.List("/")
	byName := map[string]file{}
	for _, f := range files {
		byName[f.Name] = f
	}
	if ln := byName["ln"]; !ln.IsSymlink || ln.LinkTarget != "../../etc/shadow" || ln.IsDir {
		t.Errorf("the symlink is listed as %+v", ln)
	}
	if _, err := s.Open("/ln"); err == nil {
		t.Error("a symlink member opened")
	}
	if dev := byName["dev"]; dev.Mode&fs.ModeCharDevice == 0 || importKindOf(dev) != entrySpecial {
		t.Errorf("the device is listed as %v", dev.Mode)
	}
	if _, err := s.Open("/dev"); err == nil {
		t.Error("a device member opened")
	}
	if suid := byName["suid"]; suid.Mode&fs.ModeSetuid == 0 || importMode(suid.Mode, false)&^0o777 != 0 {
		t.Errorf("setuid listed as %v", suid.Mode)
	}
	if f := byName["folder"]; !f.IsDir {
		t.Error("a file after a folder of its name replaced it")
	}
}

// A zip's hostile names: a NUL, backslashes, "..", and a symlink whose target is its data.
func TestArchiveHostileZipMembers(t *testing.T) {
	dir := t.TempDir()
	b := zipBytes(t,
		zm{name: "nul\x00name", body: "x"},
		zm{name: `..\..\win`, body: "x"},
		zm{name: `win\dir\f`, body: "backslashes"},
		zm{name: "link", body: "/etc/passwd", mode: fs.ModeSymlink | 0o777},
		zm{name: "C:/x", body: "drive"},
		zm{name: "ok", body: "ok"},
	)
	s := readArchiveAt(t, writeArchive(t, dir, "evil.zip", b))
	got, err := listNames(t, s, "/")
	if want := []string{"C:/", "link", "ok", "win/"}; !slices.Equal(got, want) {
		t.Errorf("top lists %q, want %q", got, want)
	}
	if err == nil || !strings.Contains(err.Error(), "1 entry with a NUL byte") || !strings.Contains(err.Error(), `1 entry with ".."`) {
		t.Errorf("note %v", err)
	}
	if got := member(t, s, "/win/dir/f"); got != "backslashes" {
		t.Errorf("win/dir/f reads %q", got)
	}
	files, _ := s.List("/")
	for _, f := range files {
		if f.Name == "link" && (!f.IsSymlink || f.LinkTarget != "/etc/passwd") {
			t.Errorf("the zip symlink is listed as %+v", f)
		}
	}
}

// An encrypted member, an unknown method and a damaged one are refused when opened, each
// with its reason; the others read.
func TestArchiveZipMembersRefused(t *testing.T) {
	dir := t.TempDir()
	good := zipBytes(t, zm{name: "x", body: "hello"})
	r, _ := zip.NewReader(bytes.NewReader(good), int64(len(good)))
	crc := r.File[0].CRC32
	b := zipBytes(t,
		zm{raw: &zip.FileHeader{Name: "secret", Method: zip.Store, Flags: 1, CRC32: crc, CompressedSize64: 5, UncompressedSize64: 5}, body: "hello"},
		zm{raw: &zip.FileHeader{Name: "odd", Method: 77, CRC32: crc, CompressedSize64: 5, UncompressedSize64: 5}, body: "hello"},
		zm{raw: &zip.FileHeader{Name: "damaged", Method: zip.Store, CRC32: crc + 1, CompressedSize64: 5, UncompressedSize64: 5}, body: "hello"},
		zm{raw: &zip.FileHeader{Name: "liar", Method: zip.Store, CRC32: crc, CompressedSize64: 5, UncompressedSize64: 4}, body: "hello"},
		zm{name: "fine", body: "fine"},
	)
	s := readArchiveAt(t, writeArchive(t, dir, "refused.zip", b))
	for name, want := range map[string]string{"secret": "encrypted", "odd": "method 77"} {
		if _, err := s.Open("/" + name); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", name, err, want)
		}
	}
	for name, want := range map[string]error{"damaged": errMemberDamaged, "liar": errMemberLonger} {
		r, err := s.Open("/" + name)
		if err != nil {
			t.Fatal(err)
		}
		_, err = io.ReadAll(r)
		r.Close()
		if !errors.Is(err, want) {
			t.Errorf("%s reads with %v, want %v", name, err, want)
		}
	}
	if member(t, s, "/fine") != "fine" {
		t.Error("fine does not read")
	}
}

// A tar whose header claims more than the file holds is listed up to the damage.
func TestArchiveTruncatedTar(t *testing.T) {
	dir := t.TempDir()
	b := tarBytes(t, uncompressed, tm{name: "first", body: "1"}, tm{name: "big", body: strings.Repeat("b", 4096)})
	cut := b[:512+512+512+100] // first's header and data, big's header, part of its data
	s := readArchiveAt(t, writeArchive(t, dir, "cut.tar", cut))
	got, err := listNames(t, s, "/")
	if !slices.Contains(got, "first") || err == nil || !strings.Contains(err.Error(), "damaged") {
		t.Errorf("lists %q, %v", got, err)
	}
	if r, err := s.Open("/big"); err == nil {
		_, err = io.ReadAll(r)
		if err == nil {
			t.Error("a cut member read whole")
		}
	}
	if _, err := readArchive(context.Background(), archiveRequest{outer: localFS{}, f: file{Name: "x.zip", Path: writeArchive(t, dir, "x.zip", []byte("not a zip"))}}, noProgress{}); err == nil {
		t.Error("a zip with no directory was read")
	}
}

// Once the archive changes, its members are refused, until it is read again.
func TestArchiveChangedRefused(t *testing.T) {
	dir := t.TempDir()
	p := writeArchive(t, dir, "a.zip", zipBytes(t, zm{name: "f", body: "old"}))
	s := readArchiveAt(t, p)
	if member(t, s, "/f") != "old" {
		t.Fatal("not read")
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	writeArchive(t, dir, "a.zip", zipBytes(t, zm{name: "f", body: "new"}))
	if _, err := s.Open("/f"); !errors.Is(err, errArchiveChanged) {
		t.Errorf("opened after the change: %v", err)
	}
	if !s.file.changed() {
		t.Error("not seen as changed")
	}
}

// The bounds: entries, the depth of nesting, the size of a copy.
func TestArchiveBounds(t *testing.T) {
	dir := t.TempDir()
	defer func(n int) { archiveIndexMax = n }(archiveIndexMax)
	archiveIndexMax = 3
	s := readArchiveAt(t, writeArchive(t, dir, "many.tar", tarBytes(t, uncompressed,
		tm{name: "a", body: "a"}, tm{name: "b", body: "b"}, tm{name: "c", body: "c"}, tm{name: "d", body: "d"})))
	got, err := listNames(t, s, "/")
	if len(got) != 3 || err == nil || !strings.Contains(err.Error(), "only the first 3 entries") {
		t.Errorf("lists %q, %v", got, err)
	}
	archiveIndexMax = 1000
	defer func(n int64) { archiveIndexMemMax = n }(archiveIndexMemMax)
	archiveIndexMemMax = 2*archiveNodeCost + 10
	s = readArchiveAt(t, writeArchive(t, dir, "names.tar", tarBytes(t, uncompressed,
		tm{name: "a", body: "a"}, tm{name: "b", body: "b"}, tm{name: strings.Repeat("c", 100), body: "c"})))
	if got, err := listNames(t, s, "/"); len(got) != 2 || err == nil || !strings.Contains(err.Error(), "of memory") {
		t.Errorf("lists %q, %v", got, err)
	}
	archiveIndexMemMax = 512 << 20

	inner := zipBytes(t, zm{name: "in", body: "inside"})
	outer := readArchiveAt(t, writeArchive(t, dir, "outer.zip", zipBytes(t, zm{name: "inner.zip", body: string(inner), method: 1})))
	f := file{Name: "inner.zip", Path: "/inner.zip", Size: int64(len(inner))}
	defer func(n int) { archiveMaxDepth = n }(archiveMaxDepth)
	archiveMaxDepth = 1
	if _, err := readArchive(context.Background(), archiveRequest{outer: outer, outerDir: "/", f: f}, noProgress{}); !errors.Is(err, errArchiveDepth) {
		t.Errorf("too deep: %v", err)
	}
	archiveMaxDepth = 4
	defer func(n int64) { archiveSpillMax = n }(archiveSpillMax)
	archiveSpillMax = 10
	if _, err := readArchive(context.Background(), archiveRequest{outer: outer, outerDir: "/", f: f}, noProgress{}); err == nil || !strings.Contains(err.Error(), "the most Twin copies out") {
		t.Errorf("too big: %v", err)
	}
	f.Size = 1 // Listed small, read big
	if _, err := readArchive(context.Background(), archiveRequest{outer: outer, outerDir: "/", f: f}, noProgress{}); err == nil || !strings.Contains(err.Error(), "the most Twin copies out") {
		t.Errorf("read too big: %v", err)
	}
	archiveSpillMax = 1 << 20
	f.Size = int64(len(inner))
	in, err := readArchive(context.Background(), archiveRequest{outer: outer, outerDir: "/", f: f}, noProgress{})
	if err != nil {
		t.Fatal(err)
	}
	if member(t, in, "/in") != "inside" || in.depth != 2 {
		t.Errorf("inner depth %d", in.depth)
	}
	if out, outDir, focus, ok := in.Leave("/"); !ok || out != Source(outer) || outDir != "/" || focus != "/inner.zip" {
		t.Errorf("leaves to %v %q %q", out, outDir, focus)
	}
	if key, local := in.JobKey("/in"); !local || key != filepath.Join(dir, "outer.zip", "inner.zip", "in") {
		t.Errorf("job key %q %v", key, local)
	}
}

// A cancelled index ends with the cancel, and so does a long skip into a compressed tar.
func TestArchiveIndexCancel(t *testing.T) {
	dir := t.TempDir()
	p := writeArchive(t, dir, "a.tar.gz", tarBytes(t, gzipped, tm{name: "a", body: strings.Repeat("x", 10<<20)}, tm{name: "b", body: "b"}))
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	f := file{Name: "a.tar.gz", Path: p}
	if _, err := readArchive(ctx, archiveRequest{outer: localFS{}, f: f}, noProgress{}); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled index: %v", err)
	}
	s := readArchiveAt(t, p)
	r, err := s.OpenContext(ctx, "/b") // Behind 10 MiB to unpack first
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := io.ReadAll(r); !errors.Is(err, context.Canceled) {
		t.Errorf("cancelled read: %v", err)
	}
	if member(t, s, "/b") != "b" {
		t.Error("b after a skip")
	}
}

// enterArchive presses Enter on name in the left pane and runs the index job.
func enterArchive(t *testing.T, m model, name string) model {
	t.Helper()
	return drive(t, cursorTo(t, m, name), func() tea.Msg { return press(tea.KeyEnter) })
}

// Enter enters an archive, "..", Esc and Backspace leave it with the cursor on it, and an
// archive inside it is entered and left one level at a time.
func TestEnterAndLeaveArchive(t *testing.T) {
	local, other := t.TempDir(), t.TempDir()
	inner := zipBytes(t, zm{name: "deep.txt", body: "deep"})
	writeArchive(t, local, "outer.zip", zipBytes(t, zm{name: "in/inner.zip", body: string(inner)}, zm{name: "a.txt", body: "a"}))
	for _, k := range []tea.KeyPressMsg{press(tea.KeyEscape), press(tea.KeyBackspace), press(tea.KeyEnter)} {
		t.Run(k.String(), func(t *testing.T) {
			m := enterArchive(t, newTestModel(t, local, other), "outer.zip")
			outer, ok := m.leftPane.source.(*archiveSource)
			if !ok || m.leftPane.path != "/" || m.leftPane.back != local {
				t.Fatalf("pane on %T at %q: %v", m.leftPane.source, m.leftPane.path, m.errLog)
			}
			if names(m.leftPane.files) != ".. in a.txt" {
				t.Errorf("lists %s", names(m.leftPane.files))
			}
			m = send(t, cursorTo(t, m, "in"), press(tea.KeyEnter))
			m = enterArchive(t, m, "inner.zip")
			if _, ok := m.leftPane.source.(*archiveSource); !ok || m.leftPane.source == Source(outer) || names(m.leftPane.files) != ".. deep.txt" {
				t.Fatalf("not in the inner archive: %s %v", names(m.leftPane.files), m.errLog)
			}
			m.leftPane.cursor = 0
			m = send(t, m, k)
			if f, _ := m.leftPane.cursorFile(); m.leftPane.source != Source(outer) || m.leftPane.path != "/in" || f.Name != "inner.zip" {
				t.Fatalf("left to %T %q on %q", m.leftPane.source, m.leftPane.path, f.Name)
			}
			m = send(t, m, press(tea.KeyBackspace)) // Up to the top of the archive; Backspace in a folder goes nowhere
			m = send(t, cursorTo(t, m, ".."), press(tea.KeyEnter))
			m.leftPane.cursor = 0
			m = send(t, m, k)
			if f, _ := m.leftPane.cursorFile(); !isLocal(m.leftPane.source) || m.leftPane.path != local || f.Name != "outer.zip" {
				t.Fatalf("left to %T %q on %q", m.leftPane.source, m.leftPane.path, f.Name)
			}
		})
	}
}

// [archives] enter = false, an [[open]] rule by name, a document that is a zip, a single
// compressed file and a 7z archive all open as files.
func TestEnterOpensWhatItDoesNotEnter(t *testing.T) {
	local := t.TempDir()
	z := zipBytes(t, zm{name: "word/document.xml", body: "<w/>"}, zm{name: "[Content_Types].xml", body: "<Types/>"})
	writeArchive(t, local, "a.zip", z)
	writeArchive(t, local, "report.docx", z)
	writeArchive(t, local, "app.jar", z)
	var gz bytes.Buffer
	zw := gzip.NewWriter(&gz)
	if _, err := zw.Write([]byte("just text")); err != nil || zw.Close() != nil {
		t.Fatal(err)
	}
	writeArchive(t, local, "notes.txt.gz", gz.Bytes())
	writeArchive(t, local, "x.7z", []byte("7z\xbc\xaf\x27\x1c rest"))
	f := false
	for _, c := range []struct {
		name  string
		setup func(m *model)
	}{
		{"a.zip", func(m *model) { m.cfg.Archives.Enter = &f }},
		{"a.zip", func(m *model) { m.cfg.Open = []openRule{{Match: "*.ZIP", Command: []string{"unzipper"}}} }},
		{"report.docx", nil},
		{"notes.txt.gz", nil},
		{"x.7z", nil},
		{"app.jar", nil},
	} {
		calls := stubLaunch(t, nil)
		m := newTestModel(t, local, local)
		if c.setup != nil {
			c.setup(&m)
		}
		m = enterArchive(t, m, c.name)
		if !isLocal(m.leftPane.source) || len(*calls) != 1 {
			t.Errorf("%s: pane on %T, launched %v, log %v", c.name, m.leftPane.source, *calls, m.errLog)
		}
	}
	// A rule by type, also one with a name, still lets Enter enter.
	m := newTestModel(t, local, local)
	m.cfg.Open = []openRule{{Match: "*.zip", MIME: "image/*", Command: []string{"x"}}}
	if m = enterArchive(t, m, "a.zip"); isLocal(m.leftPane.source) {
		t.Errorf("a rule by name and type kept Enter from entering: %v", m.errLog)
	}
	m = newTestModel(t, local, local)
	m.cfg.Open = []openRule{{MIME: "application/zip", Command: []string{"x"}}}
	if m = enterArchive(t, m, "a.zip"); isLocal(m.leftPane.source) {
		t.Errorf("a rule by type kept Enter from entering: %v", m.errLog)
	}
	// Enter on a file inside an archive that is no archive refuses to open it.
	m = send(t, cursorTo(t, m, "word"), press(tea.KeyEnter))
	m = send(t, cursorTo(t, m, "document.xml"), press(tea.KeyEnter))
	assertLog(t, m, "files there can only be viewed and copied out")
}

// A member copied out to the other pane goes through the import engine; writes into the
// archive pane are refused.
func TestCopyOutOfArchivePane(t *testing.T) {
	local, dst := t.TempDir(), t.TempDir()
	writeArchive(t, local, "a.tar.zst", tarBytes(t, zstded, tm{name: "d/", typ: tar.TypeDir, mode: 0o755},
		tm{name: "d/x", body: "x body"}, tm{name: "top", body: "top body", mode: 0o4755}, tm{name: "ln", typ: tar.TypeSymlink, link: "top"}))
	m := enterArchive(t, newTestModel(t, local, dst), "a.tar.zst")
	if _, ok := m.leftPane.source.(*archiveSource); !ok {
		t.Fatalf("not entered: %v", m.errLog)
	}
	m = send(t, cursorTo(t, m, "d"), press(tea.KeyInsert))
	m = send(t, cursorTo(t, m, "top"), press(tea.KeyInsert))
	m = send(t, cursorTo(t, m, "ln"), press(tea.KeyInsert))
	m = drive(t, m, func() tea.Msg { return press(tea.KeyF5) })
	if readFile(t, filepath.Join(dst, "d", "x")) != "x body" || readFile(t, filepath.Join(dst, "top")) != "top body" {
		t.Fatalf("not copied: %v", m.errLog)
	}
	if st, err := os.Stat(filepath.Join(dst, "top")); err != nil || st.Mode()&fs.ModeSetuid != 0 {
		t.Errorf("top copied as %v, %v", st.Mode(), err)
	}
	if target, err := os.Readlink(filepath.Join(dst, "ln")); err != nil || target != "top" {
		t.Errorf("ln copied as %q, %v", target, err)
	}
	assertNoTemp(t, dst)
	m = send(t, cursorTo(t, m, "top"), trashKey)
	assertLog(t, m, "files there can only be viewed and copied out")
	m = drive(t, cursorTo(t, m, "top"), func() tea.Msg { return press(tea.KeyF6) })
	assertLog(t, m, "only be copied, not moved")
}

// A member that is damaged fails alone: the batch copies the others.
func TestCopyOutOfArchiveHalfwayFailure(t *testing.T) {
	local, dst := t.TempDir(), t.TempDir()
	good := zipBytes(t, zm{name: "x", body: "hello"})
	r, _ := zip.NewReader(bytes.NewReader(good), int64(len(good)))
	crc := r.File[0].CRC32
	writeArchive(t, local, "a.zip", zipBytes(t, zm{name: "a", body: "a"},
		zm{raw: &zip.FileHeader{Name: "b", Method: zip.Store, CRC32: crc + 1, CompressedSize64: 5, UncompressedSize64: 5}, body: "hello"},
		zm{name: "c", body: "c"}))
	m := enterArchive(t, newTestModel(t, local, dst), "a.zip")
	m.leftPane.selected = map[string]fileID{"/a": {}, "/b": {}, "/c": {}}
	m = drive(t, m, func() tea.Msg { return press(tea.KeyF5) })
	if readFile(t, filepath.Join(dst, "a")) != "a" || readFile(t, filepath.Join(dst, "c")) != "c" {
		t.Errorf("the good members were not copied: %v", m.errLog)
	}
	if _, err := os.Lstat(filepath.Join(dst, "b")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the damaged member was put in place: %v", err)
	}
	assertLog(t, m, "checksum")
	assertNoTemp(t, dst)
}

// An archive that changed is read again by Ctrl+R; an unchanged one keeps its index.
func TestRereadArchive(t *testing.T) {
	local := t.TempDir()
	p := writeArchive(t, local, "a.zip", zipBytes(t, zm{name: "d/old", body: "old"}))
	m := enterArchive(t, newTestModel(t, local, local), "a.zip")
	m = send(t, cursorTo(t, m, "d"), press(tea.KeyEnter))
	first := m.leftPane.source
	m = drive(t, m, func() tea.Msg { return ctrl('r') })
	if m.leftPane.source != first || m.leftPane.path != "/d" {
		t.Errorf("an unchanged archive was read again")
	}
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	writeArchive(t, local, "a.zip", zipBytes(t, zm{name: "d/old", body: "old"}, zm{name: "d/new", body: "new"}))
	m = drive(t, m, func() tea.Msg { return ctrl('r') })
	if m.leftPane.source == first || m.leftPane.path != "/d" || names(m.leftPane.files) != ".. new old" {
		t.Errorf("after the change: %s at %q, %v", names(m.leftPane.files), m.leftPane.path, m.errLog)
	}
	if member(t, m.leftPane.source, "/d/new") != "new" {
		t.Error("new member not read")
	}
}

// The header shows the archive's name and the path inside it.
func TestArchiveHeader(t *testing.T) {
	local := t.TempDir()
	writeArchive(t, local, "pack.zip", zipBytes(t, zm{name: "in/side/f", body: "f"}))
	m := enterArchive(t, newTestModel(t, local, local), "pack.zip")
	m = send(t, cursorTo(t, m, "in"), press(tea.KeyEnter))
	if crumb, ok := m.leftPane.breadcrumb("", 100); !ok || crumb != "pack.zip:/in" {
		t.Errorf("breadcrumb %q", crumb)
	}
	if crumb, _ := m.leftPane.breadcrumb("", 8); !strings.HasSuffix(crumb, "/in") {
		t.Errorf("cut breadcrumb %q", crumb)
	}
}

// An archive pane: the header names the archive and the folder inside it, the rows are the
// members with their modes, sizes and times, the status line the member under the cursor.
func TestGoldenArchivePane(t *testing.T) {
	dir := longTempDir(t)
	p := writeArchive(t, dir, "release-1.2.tar.gz", tarBytes(t, gzipped,
		tm{name: "release-1.2/", typ: tar.TypeDir, mode: 0o755},
		tm{name: "release-1.2/bin/", typ: tar.TypeDir, mode: 0o755},
		tm{name: "release-1.2/bin/twin", body: strings.Repeat("\x7fELF", 3000), mode: 0o755},
		tm{name: "release-1.2/README.md", body: "# Twin\n"},
		tm{name: "release-1.2/LICENSE", body: strings.Repeat("license ", 130)},
		tm{name: "release-1.2/latest", typ: tar.TypeSymlink, link: "bin/twin"},
		tm{name: "../escape", body: "x"},
	))
	s := readArchiveAt(t, p)
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m = send(t, m, m.leftPane.loadDirectoryCmd(s, "/release-1.2", "")())
	m = send(t, m, press(tea.KeyDown))
	golden.RequireEqual(t, frame(m))
}

// An index that comes after the pane moved on leaves the pane where it is and says so; a
// cancelled one says so; the job is a read, keyed by the archive's path.
func TestArchiveIndexedLate(t *testing.T) {
	local, other := t.TempDir(), t.TempDir()
	p := writeArchive(t, local, "a.zip", zipBytes(t, zm{name: "f", body: "f"}))
	if err := os.Symlink("a.zip", filepath.Join(local, "link.zip")); err != nil {
		t.Fatal(err)
	}
	m := newTestModel(t, local, other)
	req := archiveRequest{paneID: m.leftPane.id, outer: localFS{}, outerDir: local, f: fileNamed(t, local, "a.zip")}
	spec := archiveIndexJob(req)
	if spec.kind != jobIndex || !slices.Equal(spec.paths, []string{p}) || spec.kind.String() != "read" {
		t.Errorf("job %v %q", spec.kind, spec.paths)
	}
	res, err := spec.work(context.Background(), noProgress{})
	if err != nil {
		t.Fatal(err)
	}
	m = send(t, m, m.leftPane.loadDirectoryCmd(localFS{}, other, "")()) // The user went on
	// Update alone: send would run the notice's timer, which clears it
	if next, _ := m.Update(res); !strings.Contains(next.(model).notice, "a.zip was read, but the pane had moved on") {
		t.Errorf("a late index: notice %q", next.(model).notice)
	}
	m = send(t, m, res)
	if !isLocal(m.leftPane.source) || m.leftPane.path != other {
		t.Errorf("a late index took the pane to %T %q", m.leftPane.source, m.leftPane.path)
	}
	if next, _ := m.Update(archiveIndexedMsg{req: req, err: context.Canceled}); !strings.Contains(next.(model).notice, "Reading a.zip was cancelled") {
		t.Errorf("notice %q", next.(model).notice)
	}
	skipped := spec.skipped(errors.New("Read the archive a.zip cancelled before it started"))
	if next, _ := m.Update(skipped); !strings.Contains(next.(model).notice, "Reading a.zip was cancelled") || len(next.(model).errLog) != len(m.errLog) {
		t.Errorf("a job cancelled before it started: notice %q, log %v", next.(model).notice, next.(model).errLog)
	}
	// A symlink to an archive is entered as the archive it leads to.
	m = enterArchive(t, newTestModel(t, local, other), "link.zip")
	if s, ok := m.leftPane.source.(*archiveSource); !ok || s.name != "link.zip" || member(t, s, "/f") != "f" {
		t.Errorf("the link was not entered: %v", m.errLog)
	}
}

// A zip with a stub in front (a self-extracting one) reads by offsets from the zip's start.
func TestArchiveZipWithStub(t *testing.T) {
	dir := t.TempDir()
	stub := "#!/bin/sh\necho a self-extracting archive\nexit 0\n" + strings.Repeat("#", 300) + "\n"
	b := append([]byte(stub), zipBytes(t, zm{name: "a", body: "first"}, zm{name: "d/b", body: strings.Repeat("b", 3000)})...)
	s := readArchiveAt(t, writeArchive(t, dir, "sfx.zip", b))
	if member(t, s, "/a") != "first" || member(t, s, "/d/b") != strings.Repeat("b", 3000) {
		t.Error("members of a zip with a stub do not read")
	}
}

// A zip64 record gives the sizes and the offset that did not fit, in its extra field.
func TestZipEntryZip64(t *testing.T) {
	f := make([]byte, zipEntryLen)
	copy(f, zipEntrySig)
	binary.LittleEndian.PutUint16(f[10:], 8)
	binary.LittleEndian.PutUint32(f[16:], 0xdeadbeef)
	for _, at := range []int{20, 24, 42} { // Compressed size, size, offset: all in the extra
		binary.LittleEndian.PutUint32(f[at:], 0xffffffff)
	}
	extra := make([]byte, 4+24)
	binary.LittleEndian.PutUint16(extra, 1)
	binary.LittleEndian.PutUint16(extra[2:], 24)
	binary.LittleEndian.PutUint64(extra[4:], 6<<30)  // Size
	binary.LittleEndian.PutUint64(extra[12:], 5<<30) // Compressed size
	binary.LittleEndian.PutUint64(extra[20:], 7<<30) // Offset
	e := zipEntry(f, "big", extra)
	if e.size != 6<<30 || e.zip.csize != 5<<30 || e.zip.offset != 7<<30 || e.zip.method != 8 || e.zip.crc != 0xdeadbeef {
		t.Errorf("entry %+v", e)
	}
	// Only the offset: it comes first in the extra.
	binary.LittleEndian.PutUint32(f[20:], 10)
	binary.LittleEndian.PutUint32(f[24:], 20)
	binary.LittleEndian.PutUint16(extra[2:], 8)
	binary.LittleEndian.PutUint64(extra[4:], 9<<30)
	if e := zipEntry(f, "far", extra[:12]); e.size != 20 || e.zip.csize != 10 || e.zip.offset != 9<<30 {
		t.Errorf("entry %+v", e)
	}
}

// Members of a tar compressed with bzip2 and with xz read as those of a plain tar.
func TestArchiveTarBzip2AndXz(t *testing.T) {
	for _, name := range []string{"small.tar.bz2", "small.tar.xz"} {
		s := readArchiveAt(t, filepath.Join("testdata", "archives", name))
		if got, err := listNames(t, s, "/proj"); err != nil || !slices.Equal(got, []string{"link", "readme.txt", "src/"}) {
			t.Errorf("%s lists %q, %v", name, got, err)
		}
		if got := member(t, s, "/proj/src/main.go"); len(got) != 13 || !strings.HasPrefix(got, "package") {
			t.Errorf("%s: main.go reads %q", name, got)
		}
		if got := member(t, s, "/proj/readme.txt"); len(got) != 6 {
			t.Errorf("%s: readme.txt reads %q", name, got)
		}
	}
}

// What a member reads is never cached: the archive does not vouch for it (no exactSource),
// and the cache would hold the whole index.
func TestArchiveMemberPreviewNotCached(t *testing.T) {
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.zip", zipBytes(t, zm{name: "a.txt", body: "hello"})))
	files, _ := s.List("/")
	r := newPreviewRunner()
	req := previewRequest{source: s, file: files[0], width: 40, height: 10, styleGen: 1}
	if msg := r.start(slotViewer, 1, req)().(previewDoneMsg); msg.err != nil || msg.doc.text() != "hello" {
		t.Fatalf("doc %+v, %v", msg.doc, msg.err)
	}
	if _, ok := r.lookup(req); ok {
		t.Error("a member's preview was cached")
	}
}

// A finished job, and one cancelled before it started, let go of their functions.
func TestJobReleasesItsWork(t *testing.T) {
	jm := newJobManager(1)
	spec := jobSpec{kind: jobIndex, title: "t",
		work:      func(context.Context, progress) (result, error) { return fileOpenedMsg{}, nil },
		skipped:   func(error) result { return fileOpenedMsg{} },
		morePaths: func() []string { return nil }}
	done, run := jm.add(spec)
	run()
	held, runHeld := jm.add(spec)
	jm.pause(held.id) // Held: it never starts
	jm.cancel(held.id)
	runHeld()
	for _, j := range []*job{done, held} {
		jm.mu.Lock()
		if j.work != nil || j.skipped != nil || j.morePaths != nil {
			t.Errorf("job %d (%v) keeps its functions", j.id, j.state)
		}
		jm.mu.Unlock()
	}
}

// openCounter is a source that counts its opens: what an archive member's Enter reads.
type openCounter struct{ opens *int }

func (o openCounter) List(string) ([]file, error)  { return nil, nil }
func (o openCounter) Parent(string) (string, bool) { return "", false }
func (o openCounter) Open(string) (io.ReadCloser, error) {
	*o.opens++
	return nil, errors.New("never read")
}

// On a member of an archive, Enter decides by the name, and reads nothing.
func TestBrowsableMemberByName(t *testing.T) {
	opens := 0
	src := openCounter{opens: &opens}
	for name, want := range map[string]bool{"x.tar.gz": true, "x.tgz": true, "x.TAR.ZST": true, "x.zip": true, "x.tar": true,
		"x.gz": false, "x.jar": false, "x.docx": false, "x.7z": false, "x": false} {
		if got := browsable(src, file{Name: name, Path: "/" + name}); got != want {
			t.Errorf("%s: %v", name, got)
		}
	}
	if opens != 0 {
		t.Errorf("%d opens", opens)
	}
}

// panickyDecoder is a decoder that panics as it reads.
type panickyDecoder struct{}

func (panickyDecoder) Read([]byte) (int, error) { panic("a decoder's bug") }
func (panickyDecoder) Close() error             { return nil }

// A decoder's panic, as it is made or as it reads, is an error of the member, in a read and
// in a preview; the index is not the decoder's to lose.
func TestArchiveDecoderPanicIsAnError(t *testing.T) {
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar.gz", tarBytes(t, gzipped, tm{name: "a.txt", body: "hello"})))
	old := decompressor
	t.Cleanup(func() { decompressor = old })
	decompressor = func(compression, io.Reader) (io.ReadCloser, error) { return panickyDecoder{}, nil }
	r, err := s.Open("/a.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.ReadAll(r); !errors.Is(err, errImportPanicked) {
		t.Errorf("read: %v", err)
	}
	r.Close()
	files, _ := s.List("/")
	msg := newPreviewRunner().start(slotViewer, 1, previewRequest{source: s, file: files[0], width: 40, height: 10})().(previewDoneMsg)
	if msg.err == nil && !strings.Contains(msg.doc.text(), "failed") {
		t.Errorf("preview: %+v", msg.doc)
	}
	decompressor = func(compression, io.Reader) (io.ReadCloser, error) { panic("a constructor's bug") }
	if _, err := s.Open("/a.txt"); !errors.Is(err, errImportPanicked) {
		t.Errorf("open: %v", err)
	}
}

// A duplicate's place is not counted twice, and a folder that is now a file lists as gone,
// so that a pane on it climbs.
func TestArchiveIndexCounts(t *testing.T) {
	s := readArchiveAt(t, writeArchive(t, t.TempDir(), "a.tar", tarBytes(t, uncompressed,
		tm{name: "x", body: "1"}, tm{name: "x", body: "2"}, tm{name: "x", body: "3"}, tm{name: "f", body: "f"})))
	if s.idx.nodes != 2 || s.idx.mem != 2*archiveNodeCost+2 {
		t.Errorf("%d nodes, %d bytes", s.idx.nodes, s.idx.mem)
	}
	if _, err := s.List("/f"); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a file listed: %v", err)
	}
}
