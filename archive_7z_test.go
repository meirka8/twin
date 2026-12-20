package main

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"io/fs"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// The fake 7-Zip: the test binary re-executed (TestMain calls fake7z first when fake7zEnv is
// set). It prints the listing of its fixture for "l" and the data of a member for "x", and
// logs its argv, after checking fd 3 is an open 7z archive.
const (
	fake7zEnv     = "TWIN_FAKE_7Z"
	fake7zFixture = "TWIN_FAKE_7Z_FIXTURE" // A folder: "listing", and "data/<hex of the name>"
	fake7zMode    = "TWIN_FAKE_7Z_MODE"
	fake7zLog     = "TWIN_FAKE_7Z_LOG"
)

// fake7z is the fake program; its exit status.
func fake7z() int {
	args := os.Args[1:]
	if log := os.Getenv(fake7zLog); log != "" { // A datagram: RLIMIT_FSIZE 0 keeps it from writing a file
		b, _ := json.Marshal(args)
		if c, err := net.DialUnix("unixgram", nil, &net.UnixAddr{Name: log, Net: "unixgram"}); err == nil {
			_, _ = c.Write(b)
			c.Close()
		}
	}
	var st unix.Stat_t
	head := make([]byte, 6)
	if unix.Fstat(3, &st) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG {
		fmt.Fprintln(os.Stderr, "ERROR: no archive as fd 3")
		return 2
	}
	if n, _ := unix.Pread(3, head, 0); n != 6 || !has7zMagic(head) {
		fmt.Fprintln(os.Stderr, "ERROR: fd 3 is not a 7z archive")
		return 2
	}
	if len(os.Environ()) > 8 {
		fmt.Fprintln(os.Stderr, "ERROR: an environment of", len(os.Environ()))
		return 2
	}
	dir, mode := os.Getenv(fake7zFixture), os.Getenv(fake7zMode)
	if len(args) == 0 {
		return 7
	}
	out := os.Stdout
	switch args[0] {
	case "l":
		switch mode {
		case "flood":
			_, _ = fmt.Fprint(out, "--\nPath = /proc/self/fd/3\nType = 7z\n\n----------\n")
			for i := 0; ; i++ {
				if _, err := fmt.Fprintf(out, "Path = f%d\nSize = 1\nAttributes = A -rw-r--r--\n\n", i); err != nil {
					return 1
				}
			}
		case "longline":
			_, _ = fmt.Fprint(out, "----------\nPath = ")
			chunk := bytes.Repeat([]byte("a"), 1<<16)
			for {
				if _, err := out.Write(chunk); err != nil {
					return 1
				}
			}
		case "hang":
			_, _ = fmt.Fprint(out, "----------\nPath = first\nSize = 1\n\n")
			time.Sleep(time.Hour)
			return 0
		case "locked":
			_, _ = fmt.Fprint(out, "Listing archive: /proc/self/fd/3\n\n\nERROR: /proc/self/fd/3 : Cannot open encrypted archive. Wrong password?\n\nERRORS:\nHeaders Error\n")
			return 2
		}
		b, err := os.ReadFile(filepath.Join(dir, "listing"))
		if err != nil {
			return 2
		}
		_, _ = out.Write(b)
		if mode == "fail" {
			fmt.Fprintln(os.Stderr, "ERROR: Headers Error")
			return 2
		}
		return 0
	case "x":
		name := args[len(args)-1]
		b, _ := os.ReadFile(filepath.Join(dir, "data", hex.EncodeToString([]byte(name))))
		switch mode {
		case "more":
			b = append(b, "EXTRA"...)
		case "flood":
			for {
				if _, err := out.Write(bytes.Repeat([]byte("z"), 1<<16)); err != nil {
					return 1
				}
			}
		case "hang":
			_, _ = out.Write(b[:len(b)/2])
			time.Sleep(time.Hour)
		case "fail":
			_, _ = out.Write(b)
			fmt.Fprintln(os.Stderr, "\nERROR: Data Error : "+name)
			return 2
		case "write": // A 7-Zip that writes a file anyway
			if f, err := os.Create(filepath.Join(dir, "written")); err == nil {
				_, err = f.Write(b)
				f.Close()
				if err != nil {
					fmt.Fprintln(os.Stderr, "write:", err)
				}
			}
		}
		_, _ = out.Write(b)
		return 0
	}
	return 7
}

// sz is an entry of a fake listing.
type sz struct {
	path, attrs, size, crc string
	enc                    bool
	data                   string
	noData                 bool // No data file: the fake writes nothing for it
}

// fake7zArchive makes a fixture of entries and points the program at the fake, in mode;
// it returns the log of the runs' argvs.
func fake7zArchive(t *testing.T, mode string, solid bool, entries ...sz) *fakeLog {
	t.Helper()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString("\n7-Zip (fake)\n\nListing archive: /proc/self/fd/3\n\n--\nPath = /proc/self/fd/3\nType = 7z\n")
	if solid {
		b.WriteString("Solid = +\n")
	}
	b.WriteString("\n" + sevenZipSeparator + "\n")
	for _, e := range entries {
		size, crc, attrs := e.size, e.crc, e.attrs
		if attrs == "" {
			attrs = "A -rw-r--r--"
		}
		if size == "" && !strings.HasPrefix(attrs, "D") {
			size = fmt.Sprint(len(e.data))
		}
		if crc == "" && e.data != "" {
			crc = fmt.Sprintf("%08X", crc32.ChecksumIEEE([]byte(e.data)))
		}
		enc := "-"
		if e.enc {
			enc = "+"
		}
		method, block := "LZMA2:12", "0"
		if strings.HasPrefix(attrs, "D") && e.data == "" && e.size == "" {
			method, block = "", "" // A folder: no data
		}
		fmt.Fprintf(&b, "Path = %s\nSize = %s\nPacked Size = \nModified = 2024-05-06 07:08:09.1234567\nAttributes = %s\nCRC = %s\nEncrypted = %s\nMethod = %s\nBlock = %s\n\n",
			e.path, size, attrs, crc, enc, method, block)
		if !e.noData {
			if err := os.WriteFile(filepath.Join(dir, "data", hex.EncodeToString([]byte(e.path))), []byte(e.data), 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "listing"), []byte(b.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return useFake7z(t, dir, mode)
}

// fakeLog receives the argv of every run of the fake, a datagram each.
type fakeLog struct {
	dir  string // The fixture
	conn *net.UnixConn
	all  [][]string
}

// useFake7z makes the fake the 7-Zip program, on the fixture dir in mode; it returns its log.
func useFake7z(t *testing.T, dir, mode string) *fakeLog {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(t.TempDir(), "argv.sock")
	conn, err := net.ListenUnixgram("unixgram", &net.UnixAddr{Name: sock, Net: "unixgram"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	log := &fakeLog{dir: dir, conn: conn}
	oldTool, oldEnv := sevenZipTool, sevenZipEnvExtra
	sevenZipTool = func() string { return exe }
	sevenZipEnvExtra = []string{fake7zEnv + "=1", fake7zFixture + "=" + dir, fake7zMode + "=" + mode, fake7zLog + "=" + sock}
	t.Cleanup(func() { sevenZipTool, sevenZipEnvExtra = oldTool, oldEnv })
	return log
}

// set7zMode changes the fake's mode.
func set7zMode(t *testing.T, mode string) {
	t.Helper()
	for i, kv := range sevenZipEnvExtra {
		if strings.HasPrefix(kv, fake7zMode+"=") {
			env := slices.Clone(sevenZipEnvExtra)
			env[i] = fake7zMode + "=" + mode
			sevenZipEnvExtra = env
		}
	}
}

// runs are the argvs the fake was run with, so far: every run has ended, so its datagram
// is queued, and the queue is read without waiting.
func runs(t *testing.T, log *fakeLog) [][]string {
	t.Helper()
	raw, err := log.conn.SyscallConn()
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 64<<10)
	for {
		n := -1
		var rerr error
		if err := raw.Read(func(fd uintptr) bool {
			n, _, rerr = unix.Recvfrom(int(fd), buf, unix.MSG_DONTWAIT)
			return true
		}); err != nil {
			t.Fatal(err)
		}
		if errors.Is(rerr, unix.EAGAIN) {
			return log.all
		}
		if rerr != nil {
			t.Fatal(rerr)
		}
		var args []string
		if err := json.Unmarshal(buf[:n], &args); err != nil {
			t.Fatalf("%v: %q", err, buf[:n])
		}
		log.all = append(log.all, args)
	}
}

// a7z writes a file that starts as a 7z archive (the fake reads nothing else of it).
func a7z(t *testing.T, dir, name string) string {
	t.Helper()
	return writeArchive(t, dir, name, []byte(sevenZipMagic+"\x00\x04 the rest of a fake archive"))
}

// readMember reads p of src whole, or returns why not.
func readMember(src Source, p string) (string, error) {
	r, err := src.Open(p)
	if err != nil {
		return "", err
	}
	b, err := io.ReadAll(r)
	if cerr := r.Close(); err == nil {
		err = cerr
	}
	return string(b), err
}

// The argvs are the pinned ones, a hostile name always one argument after "--" and the
// archive; no run writes a file (no -o, -so always with x) or reads a list file.
func TestSevenZipArgv(t *testing.T) {
	if got := sevenZipListArgs("/bin/7z"); !slices.Equal(got, []string{"/bin/7z", "l", "-slt", "-t7z", "-p", "-bd", "--", "/proc/self/fd/3"}) {
		t.Errorf("listing argv %q", got)
	}
	for _, name := range []string{"@etc/passwd", "-x", "-o/tmp", "*", "?", "[a]", "a b", "--", "-so"} {
		got := sevenZipReadArgs("/bin/7z", name)
		want := []string{"/bin/7z", "x", "-so", "-t7z", "-p", "-spd", "-ssc", "-r-", "-bd", "--", "/proc/self/fd/3", name}
		if !slices.Equal(got, want) {
			t.Errorf("%q: argv %q", name, got)
		}
		for _, a := range got[1 : len(got)-1] {
			if strings.HasPrefix(a, "-o") || strings.HasPrefix(a, "@") || strings.HasPrefix(a, "-i") {
				t.Errorf("%q: argument %q", name, a)
			}
		}
	}
	local := t.TempDir()
	log := fake7zArchive(t, "", false, sz{path: "@etc/passwd", data: "not a list file"}, sz{path: "-x", data: "dash"})
	s := readArchiveAt(t, a7z(t, local, "a.7z"))
	if got := member(t, s, "/@etc/passwd"); got != "not a list file" {
		t.Errorf("@etc/passwd read %q", got)
	}
	if got := member(t, s, "/-x"); got != "dash" {
		t.Errorf("-x read %q", got)
	}
	all := runs(t, log)
	if len(all) != 3 || !slices.Equal(all[0], sevenZipListArgs("")[1:]) ||
		!slices.Equal(all[1], sevenZipReadArgs("", "@etc/passwd")[1:]) || !slices.Equal(all[2], sevenZipReadArgs("", "-x")[1:]) {
		t.Errorf("runs %q", all)
	}
}

// A technical listing reads as 7-Zip writes it, in its forms.
func TestParse7zListing(t *testing.T) {
	out := "7-Zip [64] 16.02\n\nListing archive: /proc/self/fd/3\n\n--\nPath = /proc/self/fd/3\nType = 7z\nSolid = +\nBlocks = 1\n\n" +
		"----------\n" +
		"Path = dir\nSize = 0\nModified = 2024-05-06 07:08:09\nAttributes = D....\n\n" +
		"Path = unix\nSize = 12\nModified = 2024-05-06 07:08:09.1234567\nAttributes = A_ -rwsr-x--T\nCRC = 0000ABCD\nEncrypted = -\n\n" +
		"Path = win\nSize = 3\nAttributes = ....A\n\n" +
		"Path = ro\nSize = 3\nAttributes = RA\n\n" +
		"Path = hexdir\nSize = \nAttributes = 0x41ED8010\n\n" +
		"Path = hexlink\nSize = 4\nAttributes = 0xA1FF8020\n\n" +
		"Path = enc\nSize = 1\nEncrypted = +\n\n" +
		"Path = huge\nSize = 99999999999999999999\n\n" +
		"Path = nosize\nAttributes = A\n\n" +
		"Path = badcrc\nSize = 1\nCRC = XYZ\n\n" +
		"Path = joined\nSize = 1\nPath = next\nSize = 2\n"
	var head sevenZipHead
	var got []sevenZipItem
	if err := parse7zListing(strings.NewReader(out), &head, func(it sevenZipItem) error { got = append(got, it); return nil }); err != nil {
		t.Fatal(err)
	}
	if !head.solid || !head.entries {
		t.Errorf("head %+v", head)
	}
	byName := map[string]sevenZipItem{}
	for _, it := range got {
		byName[it.path] = it
	}
	check := func(name string, mode fs.FileMode, size int64, bad bool) {
		t.Helper()
		it, ok := byName[name]
		if !ok {
			t.Errorf("%s not listed", name)
			return
		}
		if it.mode != mode || it.size != size || (it.garbled != nil) != bad {
			t.Errorf("%s: mode %v size %d garbled %v", name, it.mode, it.size, it.garbled)
		}
	}
	check("dir", fs.ModeDir|0o755, 0, false)
	check("unix", fs.ModeSetuid|fs.ModeSticky|0o750, 12, false)
	check("win", 0o644, 3, false)
	check("ro", 0o444, 3, false)
	check("hexdir", fs.ModeDir|0o755, 0, false)
	check("hexlink", fs.ModeSymlink|0o777, 4, false)
	check("enc", 0o644, 1, false)
	check("huge", 0o644, 0, true)
	check("nosize", 0o644, 0, true)
	check("badcrc", 0o644, 1, true)
	check("joined", 0o644, 1, false)
	check("next", 0o644, 2, false)
	if it := byName["unix"]; !it.hasCRC || it.crc != 0xabcd || !it.mtime.Equal(time.Date(2024, 5, 6, 7, 8, 9, 123456700, time.UTC)) {
		t.Errorf("unix: %+v", it)
	}
	if !byName["enc"].encrypted || byName["win"].encrypted {
		t.Error("encrypted flags")
	}
}

// A 7z archive lists into the index with the same cleaning, and its members read through
// the program only when they can be asked for exactly; the others are refused.
func TestSevenZipIndexAndMembers(t *testing.T) {
	local := t.TempDir()
	fake7zArchive(t, "", true,
		sz{path: "d", attrs: "D drwxr-x---"},
		sz{path: "d/f.txt", data: "hello"},
		sz{path: "*", data: "star"},
		sz{path: "[a]", data: "bracket"},
		sz{path: "../evil", data: "out"},
		sz{path: "/abs", data: "absolute"},
		sz{path: "dup", data: "one"},
		sz{path: "dup", data: "two"},
		sz{path: "./twice", data: "dot"},
		sz{path: "twice", data: "plain"},
		sz{path: "secret", data: "s", enc: true},
		sz{path: "link", attrs: "A lrwxrwxrwx", data: "d/f.txt"},
		sz{path: "longlink", attrs: "A lrwxrwxrwx", size: "5000", noData: true},
		sz{path: "huge", size: "99999999999999999999", noData: true},
		sz{path: "empty", size: "0", noData: true},
		sz{path: "badcrc", data: "data", crc: "00000001"},
		sz{path: "short", size: "10", data: "tiny"},
		sz{path: "-dash", data: "dash"},
	)
	s := readArchiveAt(t, a7z(t, local, "a.7z"))
	names, err := listNames(t, s, "/")
	want := []string{"*", "-dash", "[a]", "abs", "badcrc", "d/", "dup", "empty", "link", "longlink", "secret", "short", "twice"}
	if !slices.Equal(names, want) {
		t.Errorf("lists %q", names)
	}
	for _, note := range []string{`".." in their path left out`, "absolute path", "named more than once", "listing by 7-Zip", "symlinks whose target"} {
		if err == nil || !strings.Contains(err.Error(), note) {
			t.Errorf("note %q missing: %v", note, err)
		}
	}
	files, _ := s.List("/")
	for _, f := range files {
		switch f.Name {
		case "link":
			if !f.IsSymlink || f.LinkTarget != "d/f.txt" || f.Size != 0 {
				t.Errorf("link: %+v", f)
			}
		case "longlink":
			if !f.IsSymlink || f.LinkTarget != "" {
				t.Errorf("longlink: %+v", f)
			}
		case "d":
			if f.Mode != fs.ModeDir|0o750 {
				t.Errorf("d: %v", f.Mode)
			}
		case "short":
			if !f.ModTime.Equal(time.Date(2024, 5, 6, 7, 8, 9, 123456700, time.UTC)) {
				t.Errorf("time %v", f.ModTime)
			}
		}
	}
	for p, body := range map[string]string{"/d/f.txt": "hello", "/*": "star", "/[a]": "bracket", "/-dash": "dash", "/empty": ""} {
		if got, err := readMember(s, p); err != nil || got != body {
			t.Errorf("%s: %q, %v", p, got, err)
		}
	}
	for p, refusal := range map[string]error{"/abs": errSevenZipInexact, "/dup": errSevenZipTwice, "/twice": errSevenZipTwice,
		"/secret": errMemberEncrypted, "/badcrc": errMemberDamaged, "/short": errMemberShorter} {
		if _, err := readMember(s, p); !errors.Is(err, refusal) {
			t.Errorf("%s: %v, want %v", p, err, refusal)
		}
	}
	if _, err := readMember(s, "/d"); err == nil {
		t.Error("a folder was read")
	}
}

// A program that writes more than the member's size is stopped there; one that fails gives
// its ERROR line; a changed archive is refused before anything runs.
func TestSevenZipMemberFailures(t *testing.T) {
	local := t.TempDir()
	log := fake7zArchive(t, "", false, sz{path: "a", data: "hello"})
	p := a7z(t, local, "a.7z")
	s := readArchiveAt(t, p)
	for mode, want := range map[string]string{"more": errMemberLonger.Error(), "flood": errMemberLonger.Error(), "fail": "Data Error : a"} {
		set7zMode(t, mode)
		if _, err := readMember(s, "/a"); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v", mode, err)
		}
	}
	// RLIMIT_FSIZE 0: a 7-Zip that writes a file anyway writes no data
	set7zMode(t, "write")
	if got, err := readMember(s, "/a"); err != nil || got != "hello" {
		t.Errorf("write: %q, %v", got, err)
	}
	if b, err := os.ReadFile(filepath.Join(log.dir, "written")); len(b) != 0 {
		t.Errorf("the program wrote %q to a file, %v", b, err)
	}
	set7zMode(t, "")
	s2 := readArchiveAt(t, a7z(t, local, "b.7z"))
	before := len(runs(t, log))
	if err := os.WriteFile(p, []byte(sevenZipMagic+"another archive"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := readMember(s, "/a"); !errors.Is(err, errArchiveChanged) {
		t.Errorf("changed archive: %v", err)
	}
	if len(runs(t, log)) != before {
		t.Error("7-Zip ran on a changed archive")
	}
	// The program gone since the index was read
	sevenZipTool = func() string { return "" }
	if _, err := readMember(s2, "/a"); !errors.Is(err, errSevenZipMissing) {
		t.Errorf("read with no 7-Zip: %v", err)
	}
}

// A listing that names more entries than an index holds, or a line with no end, stops the
// program; encrypted names and a failing program are errors; with entries, a note.
func TestSevenZipListingBounds(t *testing.T) {
	local := t.TempDir()
	p := a7z(t, local, "a.7z")
	f := file{Name: "a.7z", Path: p, ID: localID(p, false)}
	req := archiveRequest{outer: localFS{}, outerDir: local, f: f}

	dir := t.TempDir()
	useFake7z(t, dir, "flood")
	old := archiveIndexMax
	archiveIndexMax = 100
	t.Cleanup(func() { archiveIndexMax = old })
	s, err := readArchive(context.Background(), req, noProgress{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.List("/"); err == nil || !strings.Contains(err.Error(), "only the first 100 entries") {
		t.Errorf("flood: %v", err)
	}

	set7zMode(t, "longline")
	if _, err := readArchive(context.Background(), req, noProgress{}); err == nil || !strings.Contains(err.Error(), "a line over") {
		t.Errorf("long line: %v", err)
	}
	set7zMode(t, "locked")
	if _, err := readArchive(context.Background(), req, noProgress{}); !errors.Is(err, errSevenZipLocked) {
		t.Errorf("locked: %v", err)
	}

	fake7zArchive(t, "fail", false, sz{path: "a", data: "a"})
	s, err = readArchive(context.Background(), req, noProgress{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.List("/"); err == nil || !strings.Contains(err.Error(), "Headers Error") {
		t.Errorf("failed with entries: %v", err)
	}
	fake7zArchive(t, "fail", false)
	if _, err := readArchive(context.Background(), req, noProgress{}); err == nil || !strings.Contains(err.Error(), "Headers Error") {
		t.Errorf("failed with none: %v", err)
	}
	// A file named .7z that is not one is not handed to 7-Zip
	q := writeArchive(t, local, "fake.7z", []byte("plain text"))
	if _, err := readArchive(context.Background(), archiveRequest{outer: localFS{}, outerDir: local,
		f: file{Name: "fake.7z", Path: q, ID: localID(q, false)}}, noProgress{}); !errors.Is(err, errNotIndexed) {
		t.Errorf("not a 7z: %v", err)
	}
}

// cancelOnCurrent cancels a context when the job names its first entry.
type cancelOnCurrent struct {
	noProgress
	cancel context.CancelFunc
}

func (c cancelOnCurrent) current(string) { c.cancel() }

// A cancel stops a listing and a member's read that the program never finishes.
func TestSevenZipCancel(t *testing.T) {
	local := t.TempDir()
	p := a7z(t, local, "a.7z")
	f := file{Name: "a.7z", Path: p, ID: localID(p, false)}
	useFake7z(t, t.TempDir(), "hang")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err := readArchive(ctx, archiveRequest{outer: localFS{}, outerDir: local, f: f}, cancelOnCurrent{cancel: cancel})
	if !isCancel(err) {
		t.Errorf("hanging listing: %v", err)
	}

	fake7zArchive(t, "", false, sz{path: "a", data: "0123456789"})
	s := readArchiveAt(t, p)
	set7zMode(t, "hang")
	ctx, cancel = context.WithCancel(context.Background())
	defer cancel()
	r, err := s.OpenContext(ctx, "/a")
	if err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 5)
	if _, err := io.ReadFull(r, buf); err != nil || string(buf) != "01234" {
		t.Fatalf("first half: %q %v", buf, err)
	}
	cancel()
	if _, err := io.ReadAll(r); !isCancel(err) {
		t.Errorf("after cancel: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Error(err)
	}
}

// Copying out of a 7z pane goes through the import engine: files, folders and links land;
// a member that fails halfway (the program errors) fails alone.
func TestCopyOutOf7zPane(t *testing.T) {
	local, dst := t.TempDir(), t.TempDir()
	fake7zArchive(t, "", true,
		sz{path: "d", attrs: "D drwxr-xr-x"},
		sz{path: "d/x", data: "x body"},
		sz{path: "top", data: "top body", attrs: "A -rwsr-xr-x"},
		sz{path: "ln", attrs: "A lrwxrwxrwx", data: "top"},
		sz{path: "bad", data: "bad body", crc: "00000001"},
	)
	a7z(t, local, "a.7z")
	m := enterArchive(t, newTestModel(t, local, dst), "a.7z")
	if _, ok := m.leftPane.source.(*archiveSource); !ok {
		t.Fatalf("not entered: %v", m.errLog)
	}
	m.leftPane.selected = map[string]fileID{"/d": {}, "/top": {}, "/ln": {}, "/bad": {}}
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
	if _, err := os.Lstat(filepath.Join(dst, "bad")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the damaged member was put in place: %v", err)
	}
	assertLog(t, m, "checksum")
	assertNoTemp(t, dst)
	m = drive(t, cursorTo(t, m, "top"), func() tea.Msg { return press(tea.KeyF6) })
	assertLog(t, m, "only be copied, not moved")
}

// Without 7-Zip, Enter on a 7z archive opens it and says what to install; with it, a 7z
// inside a zip is entered through its unnamed copy.
func TestEnter7z(t *testing.T) {
	local := t.TempDir()
	a7z(t, local, "x.7z")
	calls := stubLaunch(t, nil)
	m := enterArchive(t, newTestModel(t, local, local), "x.7z")
	if !isLocal(m.leftPane.source) || len(*calls) != 1 {
		t.Errorf("pane on %T, launched %v, log %v", m.leftPane.source, *calls, m.errLog)
	}
	f := listLocal(t, local)["x.7z"]
	msg := enterOrOpenCmd(openFileMsg{src: localFS{}, dir: local, f: f}, nil)()
	if o, ok := msg.(fileOpenedMsg); !ok || o.err != nil || !strings.Contains(o.hint, "Install 7-Zip") {
		t.Fatalf("Enter gave %#v", msg)
	}
	msg.(fileOpenedMsg).apply(&m)
	if !strings.Contains(m.notice, "Install 7-Zip") {
		t.Errorf("notice %q", m.notice)
	}
	fileOpenedMsg{err: errors.New("no program"), hint: "Install 7-Zip"}.apply(&m)
	assertLog(t, m, "no program. Install 7-Zip")

	fake7zArchive(t, "", false, sz{path: "inner.txt", data: "inner"})
	writeArchive(t, local, "outer.zip", zipBytes(t, zm{name: "in.7z", body: sevenZipMagic + "\x00\x04 rest"}))
	m = enterArchive(t, newTestModel(t, local, local), "outer.zip")
	m = enterArchive(t, m, "in.7z")
	s, ok := m.leftPane.source.(*archiveSource)
	if !ok || s.file.spill == nil || names(m.leftPane.files) != ".. inner.txt" {
		t.Fatalf("not in the 7z: %T %s %v", m.leftPane.source, names(m.leftPane.files), m.errLog)
	}
	if got := member(t, s, "/inner.txt"); got != "inner" {
		t.Errorf("read %q", got)
	}
}

// The preview lists a 7z archive through the program, says what to install without it, and
// stops a listing that does not end at its time budget.
func TestSevenZipPreview(t *testing.T) {
	dir := t.TempDir()
	data := []byte(sevenZipMagic + "\x00\x04 rest")
	lines := archiveLines(t, archiveIn(t, dir, "a.7z", data))
	mustContain(t, lines, "7z archive", "Install 7-Zip")

	fake7zArchive(t, "", true, sz{path: "d", attrs: "D drwxr-xr-x"}, sz{path: "d/f.txt", data: "hello"}, sz{path: "s", data: "s", enc: true})
	lines = archiveLines(t, archiveIn(t, dir, "b.7z", data))
	mustContain(t, lines, "7z archive", "2 files, 1 folder", "Solid", "d/f.txt", "encrypted")

	set7zMode(t, "locked")
	mustContain(t, archiveLines(t, archiveIn(t, dir, "c.7z", data)), "names are encrypted")

	set7zMode(t, "hang")
	old := archiveTimeBudget
	archiveTimeBudget = 50 * time.Millisecond
	t.Cleanup(func() { archiveTimeBudget = old })
	mustContain(t, archiveLines(t, archiveIn(t, dir, "d.7z", data)), "Listing stopped after")
}

// realSevenZip is the installed 7-Zip, or the test is skipped (fails, in CI: TWIN_7Z_REQUIRED).
func realSevenZip(t *testing.T) string {
	t.Helper()
	for _, name := range []string{"7zz", "7z", "7za"} {
		if p, err := exec.LookPath(name); err == nil {
			return p
		}
	}
	if os.Getenv("TWIN_7Z_REQUIRED") == "1" {
		t.Fatal("no 7-Zip installed (7zz, 7z or 7za), and TWIN_7Z_REQUIRED is set")
	}
	t.Skip("no 7-Zip installed")
	return ""
}

// The real program: an archive with hostile names lists and reads member by member,
// exactly; encrypted members and encrypted names are refused.
func TestSevenZipRealProgram(t *testing.T) {
	tool := realSevenZip(t)
	old := sevenZipTool
	sevenZipTool = func() string { return tool }
	t.Cleanup(func() { sevenZipTool = old })
	src, work := t.TempDir(), t.TempDir()
	files := map[string]string{"@etc": "at", "-x": "dash", "*": "star", "[a]": "bracket", "?": "q", "a": "plain",
		"d/e/f.txt": "deep", "big": strings.Repeat("0123456789", 100_000)}
	for name, body := range files {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(src, name)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("d/e/f.txt", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}
	make7z := func(name string, extra ...string) string {
		t.Helper()
		arc := filepath.Join(work, name)
		args := append([]string{"a", "-snl", "-bd"}, extra...)
		args = append(args, "--", arc, ".")
		cmd := exec.Command(tool, args...)
		cmd.Dir = src
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("7z a: %v\n%s", err, out)
		}
		return arc
	}
	s := readArchiveAt(t, make7z("a.7z"))
	names, err := listNames(t, s, "/")
	if err != nil || !slices.Equal(names, []string{"*", "-x", "?", "@etc", "[a]", "a", "big", "d/", "link"}) {
		t.Errorf("lists %q, %v", names, err)
	}
	for name, body := range files {
		if got, err := readMember(s, "/"+name); err != nil || got != body {
			t.Errorf("%s: %.20q, %v", name, got, err)
		}
	}
	lf, _ := s.List("/")
	i := slices.IndexFunc(lf, func(f file) bool { return f.Name == "link" })
	if i < 0 || !lf[i].IsSymlink || lf[i].LinkTarget != "d/e/f.txt" {
		t.Errorf("link: %+v", lf)
	}
	if f := lf[slices.IndexFunc(lf, func(f file) bool { return f.Name == "a" })]; f.Mode.Perm() != 0o640 || f.Size != 5 {
		t.Errorf("a: %v %d", f.Mode, f.Size)
	}

	e := readArchiveAt(t, make7z("e.7z", "-psecret"))
	if _, err := readMember(e, "/a"); !errors.Is(err, errMemberEncrypted) {
		t.Errorf("encrypted member: %v", err)
	}
	p := make7z("h.7z", "-psecret", "-mhe=on")
	_, err = readArchive(context.Background(), archiveRequest{outer: localFS{}, outerDir: work,
		f: file{Name: "h.7z", Path: p, ID: localID(p, false)}}, noProgress{})
	if !errors.Is(err, errSevenZipLocked) {
		t.Errorf("encrypted names: %v", err)
	}
	// A zip with a 7z inside: the copy goes to 7-Zip as fd 3
	var zb bytes.Buffer
	zw := zip.NewWriter(&zb)
	w, _ := zw.Create("in.7z")
	inner, _ := os.ReadFile(filepath.Join(work, "a.7z"))
	_, _ = w.Write(inner)
	if err := zw.Close(); err != nil {
		t.Fatal(err)
	}
	outer := readArchiveAt(t, writeArchive(t, work, "o.zip", zb.Bytes()))
	of, _ := outer.List("/")
	nested, err := readArchive(context.Background(), archiveRequest{outer: outer, outerDir: "/", f: of[0]}, noProgress{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := readMember(nested, "/d/e/f.txt"); err != nil || got != "deep" {
		t.Errorf("nested: %q, %v", got, err)
	}
}

// An entry whose attributes say folder but that has data is left out and counted, never
// copied out as an empty folder; a name with a carriage return is listed and refused; the
// entries left out count against the bound of the index.
func TestSevenZipOddEntries(t *testing.T) {
	local, dst := t.TempDir(), t.TempDir()
	fake7zArchive(t, "", false,
		sz{path: "fakedir", attrs: "D drwxr-xr-x", data: "fourteen bytes"},
		sz{path: "realdir", attrs: "D drwxr-xr-x"},
		sz{path: "cr\r", data: "carriage"},
		sz{path: "ok", data: "ok"},
	)
	a7z(t, local, "a.7z")
	m := enterArchive(t, newTestModel(t, local, dst), "a.7z")
	s, ok := m.leftPane.source.(*archiveSource)
	if !ok {
		t.Fatalf("not entered: %v", m.errLog)
	}
	names, err := listNames(t, s, "/")
	if !slices.Equal(names, []string{"cr\r", "ok", "realdir/"}) {
		t.Errorf("lists %q", names)
	}
	if err == nil || !strings.Contains(err.Error(), "1 entry whose listing by 7-Zip Twin could not read left out") {
		t.Errorf("note: %v", err)
	}
	if _, err := readMember(s, "/cr\r"); !errors.Is(err, errSevenZipInexact) {
		t.Errorf("cr: %v", err)
	}
	m.leftPane.selected = map[string]fileID{"/ok": {}, "/realdir": {}}
	m = drive(t, m, func() tea.Msg { return press(tea.KeyF5) })
	if readFile(t, filepath.Join(dst, "ok")) != "ok" {
		t.Fatalf("not copied: %v", m.errLog)
	}
	if _, err := os.Lstat(filepath.Join(dst, "fakedir")); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("fakedir made: %v", err)
	}

	var head sevenZipHead
	var got []sevenZipItem
	in := "----------\nPath = d\nSize = 0\nAttributes = D\nCRC = 00000001\n\nPath = e\nSize = 0\nAttributes = D\nMethod = Copy\n\nPath = f\nSize = 0\nFolder = +\n\n"
	if err := parse7zListing(strings.NewReader(in), &head, func(it sevenZipItem) error { got = append(got, it); return nil }); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || !errors.Is(got[0].garbled, errSevenZipDirData) || !errors.Is(got[1].garbled, errSevenZipDirData) || got[2].garbled != nil || !got[2].mode.IsDir() {
		t.Errorf("folders %+v", got)
	}

	var bad []sz
	for i := range 30 {
		bad = append(bad, sz{path: fmt.Sprint("huge", i), size: "99999999999999999999", noData: true})
	}
	fake7zArchive(t, "", false, append(bad, sz{path: "late", data: "late"})...)
	old := archiveIndexMax
	archiveIndexMax = 10
	t.Cleanup(func() { archiveIndexMax = old })
	s = readArchiveAt(t, a7z(t, local, "b.7z"))
	if _, err := s.List("/"); err == nil || !strings.Contains(err.Error(), "more than 10 entries") {
		t.Errorf("garbled flood: %v", err)
	}
}

// A solid archive reads only a few link targets up front.
func TestSevenZipSolidLinks(t *testing.T) {
	local := t.TempDir()
	var links []sz
	for i := range sevenZipSolidLinkReads + 3 {
		links = append(links, sz{path: fmt.Sprint("l", i), attrs: "A lrwxrwxrwx", data: "target"})
	}
	log := fake7zArchive(t, "", true, links...)
	s := readArchiveAt(t, a7z(t, local, "a.7z"))
	if n := len(runs(t, log)); n != 1+sevenZipSolidLinkReads {
		t.Errorf("%d runs", n)
	}
	if _, err := s.List("/"); err == nil || !strings.Contains(err.Error(), "3 entries listed as symlinks whose target") {
		t.Errorf("note: %v", err)
	}
}

// A preview cut by its time budget or by a failing program is not cached; a whole one is.
func TestSevenZipPreviewNotCachedWhenCut(t *testing.T) {
	dir := t.TempDir()
	data := []byte(sevenZipMagic + "\x00\x04 rest")
	fake7zArchive(t, "", false, sz{path: "a", data: "a"})
	cached := func(name string) bool {
		t.Helper()
		f := archiveIn(t, dir, name, data)
		r := newPreviewRunner()
		previewAll(t, r, slotViewer, localFS{}, f, nil)
		_, ok := r.lookup(previewRequest{source: localFS{}, file: f, width: 100})
		return ok
	}
	if !cached("whole.7z") {
		t.Error("a whole listing was not cached")
	}
	set7zMode(t, "fail")
	if cached("failed.7z") {
		t.Error("a failed listing was cached")
	}
	set7zMode(t, "locked")
	if !cached("locked.7z") {
		t.Error("encrypted names were not cached")
	}
	set7zMode(t, "hang")
	old := archiveTimeBudget
	archiveTimeBudget = 50 * time.Millisecond
	t.Cleanup(func() { archiveTimeBudget = old })
	if cached("cut.7z") {
		t.Error("a listing cut by the budget was cached")
	}
}

// inBerlin makes time.Local a zone east of UTC with summer time for the test, as a user's
// would be: 7-Zip prints UTC (TZ=UTC0), and the pane must show it in local time.
func inBerlin(t *testing.T) {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		loc = time.FixedZone("CEST", 2*60*60) // No tzdata: the summer offset, all the dates below are in summer
	}
	old := time.Local
	time.Local = loc
	t.Cleanup(func() { time.Local = old })
}

// A 7z member's time is the instant 7-Zip printed in UTC, given in local time as a tar's
// is, so the pane shows the same wall clock for both.
func TestSevenZipTimesLocal(t *testing.T) {
	inBerlin(t)
	local := t.TempDir()
	fake7zArchive(t, "", false, sz{path: "f", data: "x"})
	files, err := readArchiveAt(t, a7z(t, local, "a.7z")).List("/")
	if err != nil || len(files) != 1 {
		t.Fatalf("lists %+v, %v", files, err)
	}
	f := files[0]
	if want := time.Date(2024, 5, 6, 7, 8, 9, 123456700, time.UTC); !f.ModTime.Equal(want) {
		t.Errorf("time %v, want %v", f.ModTime, want)
	}
	if got := f.ModTime.Format("2006-01-02 15:04:05"); got != "2024-05-06 09:08:09" {
		t.Errorf("shows %s, want the local 09:08:09", got)
	}
	tf, _ := readArchiveAt(t, writeArchive(t, local, "a.tar", tarBytes(t, uncompressed, tm{name: "f", body: "x"}))).List("/")
	if got, want := f.ModTime.Location(), tf[0].ModTime.Location(); got != want {
		t.Errorf("7z time in %v, tar time in %v", got, want)
	}
}

// The real program: a file's modification time lists as the same instant in local time,
// whatever the zone Twin runs in (7-Zip runs with TZ=UTC0).
func TestSevenZipRealTimes(t *testing.T) {
	tool := realSevenZip(t)
	old := sevenZipTool
	sevenZipTool = func() string { return tool }
	t.Cleanup(func() { sevenZipTool = old })
	inBerlin(t)
	src, work := t.TempDir(), t.TempDir()
	when := time.Date(2024, 6, 1, 4, 10, 49, 0, time.UTC) // 06:10:49 in Berlin
	p := filepath.Join(src, "f")
	if err := os.WriteFile(p, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(p, when, when); err != nil {
		t.Fatal(err)
	}
	arc := filepath.Join(work, "a.7z")
	cmd := exec.Command(tool, "a", "-bd", "--", arc, "f")
	cmd.Dir = src
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("7z a: %v\n%s", err, out)
	}
	files, err := readArchiveAt(t, arc).List("/")
	if err != nil || len(files) != 1 {
		t.Fatalf("lists %+v, %v", files, err)
	}
	if f := files[0]; !f.ModTime.Equal(when) || f.ModTime.Format("15:04:05") != "06:10:49" {
		t.Errorf("time %v (shows %s), want %v (06:10:49)", f.ModTime, f.ModTime.Format("15:04:05"), when)
	}
}
