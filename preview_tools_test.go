package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// withTools makes lookTool find the named programs at the paths given (every other one
// missing), for the test.
func withTools(t *testing.T, paths map[string]string) {
	t.Helper()
	old := lookTool
	lookTool = func(name string) (string, error) {
		if p, ok := paths[name]; ok {
			return p, nil
		}
		return "", exec.ErrNotFound
	}
	t.Cleanup(func() { lookTool = old })
}

// withStarter replaces startPreviewTool for the test.
func withStarter(t *testing.T, start func(cmd *exec.Cmd) error) {
	t.Helper()
	old := startPreviewTool
	startPreviewTool = start
	t.Cleanup(func() { startPreviewTool = old })
}

// runAs makes cmd run the shell script instead of its program, keeping everything else
// (environment, fds, process group) as runPreviewTool set it.
func runAs(cmd *exec.Cmd, script string) error {
	cmd.Path, cmd.Args = "/bin/sh", []string{"sh", "-c", script}
	return cmd.Start()
}

// noStart fails the test if a program is started.
func noStart(t *testing.T) func(*exec.Cmd) error {
	return func(cmd *exec.Cmd) error {
		t.Errorf("started %q", cmd.Args)
		return errors.New("must not start")
	}
}

// minimalPDF is a one-page PDF that shows text.
func minimalPDF(text string) []byte {
	stream := fmt.Sprintf("BT /F1 24 Tf 72 720 Td (%s) Tj ET", text)
	objs := []string{
		"<< /Type /Catalog /Pages 2 0 R >>",
		"<< /Type /Pages /Kids [3 0 R] /Count 1 >>",
		"<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Contents 4 0 R /Resources << /Font << /F1 5 0 R >> >> >>",
		fmt.Sprintf("<< /Length %d >>\nstream\n%s\nendstream", len(stream), stream),
		"<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica >>",
	}
	var b bytes.Buffer
	b.WriteString("%PDF-1.4\n")
	offsets := make([]int, len(objs))
	for i, o := range objs {
		offsets[i] = b.Len()
		fmt.Fprintf(&b, "%d 0 obj\n%s\nendobj\n", i+1, o)
	}
	xref := b.Len()
	fmt.Fprintf(&b, "xref\n0 %d\n0000000000 65535 f \n", len(objs)+1)
	for _, off := range offsets {
		fmt.Fprintf(&b, "%010d 00000 n \n", off)
	}
	fmt.Fprintf(&b, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", len(objs)+1, xref)
	return b.Bytes()
}

// wavFile is a second of 8 kHz mono 16-bit silence.
func wavFile() []byte {
	const rate, samples = 8000, 8000
	var b bytes.Buffer
	le := func(v any) { _ = binary.Write(&b, binary.LittleEndian, v) }
	b.WriteString("RIFF")
	le(uint32(36 + samples*2))
	b.WriteString("WAVEfmt ")
	le(uint32(16))
	le(uint16(1))
	le(uint16(1))
	le(uint32(rate))
	le(uint32(rate * 2))
	le(uint16(2))
	le(uint16(16))
	b.WriteString("data")
	le(uint32(samples * 2))
	b.Write(make([]byte, samples*2))
	return b.Bytes()
}

// previewOf is the viewer's document of name, a file of dir, made by a runner of its own.
func previewOf(t *testing.T, dir, name string, opts previewOptions) previewDoneMsg {
	t.Helper()
	f, ok := listLocal(t, dir)[name]
	if !ok {
		t.Fatalf("%s not listed", name)
	}
	req := previewRequest{source: localFS{}, file: f, width: 80, height: 24, opts: opts}
	return newPreviewRunner().start(slotViewer, 1, req)().(previewDoneMsg)
}

func writeBytes(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestPreviewToolKinds(t *testing.T) {
	if got := detectKind(file{Name: "doc"}, minimalPDF("x")); got != pdfKind {
		t.Errorf("a PDF: %s", got)
	}
	if got := detectKind(file{Name: "a"}, wavFile()); got != mediaKind {
		t.Errorf("a WAV: %s", got)
	}
	mp4 := "\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"
	if got := detectKind(file{Name: "v"}, []byte(mp4)); got != mediaKind {
		t.Errorf("an MP4: %s", got)
	}
	fakeMIME(t, "fake mp4", &fakePreviewer{}, "video/mp4")
	if got := detectKind(file{Name: "v"}, []byte(mp4)); got != "fake mp4" {
		t.Errorf("an exact type lost to video/*: %s", got)
	}
	if got := detectKind(file{Name: "list.m3u8"}, []byte("#EXTM3U\nhttp://example.com/a.ts\n")); got == mediaKind {
		t.Error("a playlist went to ffprobe")
	}
}

// The program runs with fd 3 the file, an environment of three variables, no stdin, in "/",
// in a process group of its own; the argv is the one the previewer means.
func TestPreviewToolStartsWithTheFileOnly(t *testing.T) {
	dir := t.TempDir()
	writeBytes(t, filepath.Join(dir, "a.pdf"), minimalPDF("hello"))
	writeBytes(t, filepath.Join(dir, "a.wav"), wavFile())
	t.Setenv("PATH", "/usr/bin:/bin")
	t.Setenv("HOME", "/home/someone")
	t.Setenv("TWIN_SECRET", "leak")
	t.Setenv("LD_PRELOAD", "/tmp/evil.so")
	withTools(t, map[string]string{"pdftotext": "/opt/poppler/pdftotext", "ffprobe": "/opt/ff/ffprobe"})
	listed := listLocal(t, dir)
	var seen [][]string
	withStarter(t, func(cmd *exec.Cmd) error {
		seen = append(seen, cmd.Args)
		if want := []string{"LC_ALL=C.UTF-8", "PATH=/usr/bin:/bin", "HOME=/home/someone"}; !slices.Equal(cmd.Env, want) {
			t.Errorf("env %q, want %q", cmd.Env, want)
		}
		if cmd.Stdin != nil || cmd.Dir != "/" {
			t.Errorf("stdin %v, dir %q", cmd.Stdin, cmd.Dir)
		}
		if a := cmd.SysProcAttr; a == nil || !a.Setpgid || a.Pdeathsig != syscall.SIGKILL {
			t.Errorf("process attributes %+v", a)
		}
		if len(cmd.ExtraFiles) != 1 {
			t.Fatalf("%d extra files", len(cmd.ExtraFiles))
		}
		st, err := fstatx(cmd.ExtraFiles[0])
		if err != nil {
			t.Fatal(err)
		}
		name := "a.pdf"
		if strings.HasSuffix(cmd.Args[0], "ffprobe") {
			name = "a.wav"
		}
		if !statxID(st).same(listed[name].ID) {
			t.Errorf("fd 3 of %s is another file", cmd.Args[0])
		}
		for _, a := range cmd.Args {
			if strings.Contains(a, dir) {
				t.Errorf("argv %q names the file", cmd.Args)
			}
		}
		return errors.New("stubbed")
	})
	if msg := previewOf(t, dir, "a.pdf", previewOptions{}); msg.err == nil || !strings.Contains(msg.err.Error(), "stubbed") {
		t.Errorf("pdf: %v", msg.err)
	}
	if msg := previewOf(t, dir, "a.wav", previewOptions{}); msg.err == nil || !strings.Contains(msg.err.Error(), "stubbed") {
		t.Errorf("media: %v", msg.err)
	}
	want := [][]string{
		{"/opt/poppler/pdftotext", "-q", "-l", "20", "-enc", "UTF-8", "-layout", "/dev/fd/3", "-"},
		append([]string{"/opt/ff/ffprobe"}, ffprobeArgs...),
	}
	if !slices.EqualFunc(seen, want, slices.Equal) {
		t.Errorf("argv %q, want %q", seen, want)
	}
	if i := slices.Index(ffprobeArgs, "-protocol_whitelist"); i < 0 || ffprobeArgs[i+1] != "fd" {
		t.Errorf("ffprobe may open more than fd: %q", ffprobeArgs)
	}
}

// openTemp is an open regular file for runPreviewTool.
func openTemp(t *testing.T) *os.File {
	t.Helper()
	path := filepath.Join(t.TempDir(), "f")
	writeBytes(t, path, []byte("data"))
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { f.Close() })
	return f
}

// childPid starts script with fd 4 a pipe on which it writes the pid of a process it starts
// in the background, and returns a channel of that pid.
func childPid(t *testing.T, script string) chan int {
	t.Helper()
	pids := make(chan int, 1)
	withStarter(t, func(cmd *exec.Cmd) error {
		r, w, err := os.Pipe()
		if err != nil {
			return err
		}
		cmd.ExtraFiles = append(cmd.ExtraFiles, w)
		err = runAs(cmd, script)
		w.Close()
		go func() {
			defer r.Close()
			var pid int
			if _, err := fmt.Fscan(r, &pid); err == nil {
				pids <- pid
			}
			close(pids)
		}()
		return err
	})
	return pids
}

// gone fails unless the process pid ends within a few seconds (waited on through a pidfd,
// which becomes readable when it ends).
func gone(t *testing.T, pid int) {
	t.Helper()
	fd, err := unix.PidfdOpen(pid, 0)
	if errors.Is(err, unix.ESRCH) {
		return
	}
	if err != nil {
		t.Skipf("no pidfd: %v", err)
	}
	defer unix.Close(fd)
	fds := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	n, err := unix.Poll(fds, 5000)
	if err != nil || n != 1 {
		t.Errorf("process %d still runs (%d, %v)", pid, n, err)
	}
}

// A program past the timeout is killed with what it started.
func TestPreviewToolTimeoutKillsTheGroup(t *testing.T) {
	old := previewToolTimeout
	previewToolTimeout = 200 * time.Millisecond
	t.Cleanup(func() { previewToolTimeout = old })
	pids := childPid(t, "sleep 60 & echo $! >&4; exec 4>&-; wait")
	start := time.Now()
	out, err := runPreviewTool(context.Background(), []string{"/bin/true"}, openTemp(t), 1024)
	if err == nil || !strings.Contains(err.Error(), "took longer") || out != nil {
		t.Fatalf("%q, %v", out, err)
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Errorf("took %s", d)
	}
	pid, ok := <-pids
	if !ok {
		t.Fatal("no pid")
	}
	gone(t, pid)
}

// Cancelling the request kills the program at once.
func TestPreviewToolCancel(t *testing.T) {
	pids := childPid(t, "sleep 60 & echo $! >&4; exec 4>&-; wait")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	f := openTemp(t)
	go func() {
		_, err := runPreviewTool(ctx, []string{"/bin/true"}, f, 1024)
		done <- err
	}()
	pid, ok := <-pids // Running
	if !ok {
		t.Fatal("no pid")
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("%v", err)
	}
	gone(t, pid)
}

// A program that writes too much is killed there; what it wrote up to the limit is kept.
func TestPreviewToolOutputCap(t *testing.T) {
	old := previewToolTimeout
	previewToolTimeout = time.Minute // So only the cap can stop it
	t.Cleanup(func() { previewToolTimeout = old })
	withStarter(t, func(cmd *exec.Cmd) error { return runAs(cmd, "exec yes") })
	start := time.Now()
	out, err := runPreviewTool(context.Background(), []string{"/bin/true"}, openTemp(t), 1<<20)
	if !errors.Is(err, errToolOutput) || len(out) != 1<<20 || !bytes.HasPrefix(out, []byte("y\ny\n")) {
		t.Fatalf("%d bytes, %v", len(out), err)
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %s", d)
	}
}

// The limits are set on the program: it waits for them, then prints them.
func TestPreviewToolLimits(t *testing.T) {
	withStarter(t, func(cmd *exec.Cmd) error {
		return runAs(cmd, `while [ "$(ulimit -f)" != 0 ]; do :; done; ulimit -v; ulimit -t; ulimit -c; ulimit -f`)
	})
	out, err := runPreviewTool(context.Background(), []string{"/bin/true"}, openTemp(t), 1024)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Fields(string(out)); !slices.Equal(got, []string{"2097152", "5", "0", "0"}) {
		t.Errorf("limits %q", got)
	}
}

// A failing program's error carries its first line of stderr, safe to show.
func TestPreviewToolFailure(t *testing.T) {
	withStarter(t, func(cmd *exec.Cmd) error { return runAs(cmd, `printf 'bad \033]0;x\007file\nmore\n' >&2; exit 3`) })
	_, err := runPreviewTool(context.Background(), []string{"/usr/bin/tool"}, openTemp(t), 1024)
	if err == nil || !strings.Contains(err.Error(), "tool: exit status 3: bad") || !onlySGR(err.Error()) {
		t.Errorf("%q", err)
	}
	if _, err := runPreviewTool(context.Background(), []string{"tool"}, openTemp(t), 1024); err == nil {
		t.Error("a relative program ran")
	}
}

// Only a regular file is handed over: a FIFO, a device, a file replaced since it was listed
// are refused before anything starts.
func TestPreviewToolRefusesBeforeStart(t *testing.T) {
	withTools(t, map[string]string{"pdftotext": "/usr/bin/pdftotext", "ffprobe": "/usr/bin/ffprobe"})
	withStarter(t, noStart(t))
	dir := t.TempDir()
	if err := unix.Mkfifo(filepath.Join(dir, "fifo.pdf"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/dev/zero", filepath.Join(dir, "dev.wav")); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"fifo.pdf", "dev.wav"} {
		if msg := previewOf(t, dir, name, previewOptions{}); msg.err == nil {
			t.Errorf("%s: no error", name)
		}
	}

	writeBytes(t, filepath.Join(dir, "a.pdf"), minimalPDF("old"))
	listed := listLocal(t, dir)["a.pdf"]
	swapInFile(t, dir, "a.pdf", string(minimalPDF("new")))
	req := previewRequest{source: localFS{}, file: listed, width: 80}
	msg := newPreviewRunner().start(slotViewer, 1, req)().(previewDoneMsg)
	if msg.err == nil || !strings.Contains(msg.err.Error(), "changed since") {
		t.Errorf("replaced: %v", msg.err)
	}

	fifo, err := os.OpenFile(filepath.Join(dir, "fifo.pdf"), os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer fifo.Close()
	if _, err := runPreviewTool(context.Background(), []string{"/bin/true"}, fifo, 1024); err == nil {
		t.Error("ran on a FIFO")
	}
}

// Without the program, or with programs off, the document says so and nothing runs.
func TestPreviewToolNotes(t *testing.T) {
	dir := t.TempDir()
	writeBytes(t, filepath.Join(dir, "a.pdf"), minimalPDF("hello"))
	writeBytes(t, filepath.Join(dir, "a.wav"), wavFile())
	withStarter(t, noStart(t))
	for name, want := range map[string]string{"a.pdf": "Install pdftotext (poppler) to preview PDFs.", "a.wav": "Install ffprobe (FFmpeg) to preview audio and video."} {
		msg := previewOf(t, dir, name, previewOptions{})
		if msg.err != nil || msg.doc.text() != want {
			t.Errorf("%s missing: %q, %v", name, msg.doc.text(), msg.err)
		}
	}
	withTools(t, map[string]string{"pdftotext": "/usr/bin/pdftotext", "pdfinfo": "/usr/bin/pdfinfo", "ffprobe": "/usr/bin/ffprobe"})
	for _, name := range []string{"a.pdf", "a.wav"} {
		msg := previewOf(t, dir, name, previewOptions{noPrograms: true})
		if msg.err != nil || !strings.Contains(msg.doc.text(), "[preview] programs is off") {
			t.Errorf("%s off: %q, %v", name, msg.doc.text(), msg.err)
		}
	}
}

// [preview] programs reaches both requests; it is on unless set to false.
func TestPreviewProgramsSetting(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	writeBytes(t, path, []byte("[preview]\nprograms = false\n"))
	cfg, err := readConfig(path)
	if err != nil || !cfg.Preview.options().noPrograms {
		t.Fatalf("%+v, %v", cfg.Preview, err)
	}
	if (previewConfig{}).options().noPrograms {
		t.Error("off by default")
	}
	writeBytes(t, path, []byte("[preview]\nprogram = false\n"))
	if _, err := readConfig(path); err == nil {
		t.Error("an unknown setting was taken")
	}

	m := newModel("/a", "/b")
	m.cfg = cfg
	if !m.quickRequest(file{Name: "a"}).opts.noPrograms {
		t.Error("quick view runs programs")
	}
	m.cfg = config{}
	if m.quickRequest(file{Name: "a"}).opts.noPrograms {
		t.Error("quick view runs none")
	}
}

// What a program prints draws as text: escapes, controls and bidi marks are made inert.
func TestPreviewToolOutputInert(t *testing.T) {
	dir := t.TempDir()
	writeBytes(t, filepath.Join(dir, "a.pdf"), minimalPDF("hello"))
	writeBytes(t, filepath.Join(dir, "a.wav"), wavFile())
	withTools(t, map[string]string{"pdftotext": "/usr/bin/pdftotext", "pdfinfo": "/usr/bin/pdfinfo", "ffprobe": "/usr/bin/ffprobe"})
	hostile := "\x1b]52;c;ZXZpbA==\a\x1b[31mred\x1b[2J\r\t\b\u202eevil\u009b\xff"
	outs := t.TempDir()
	writeBytes(t, filepath.Join(outs, "pdfinfo"), []byte("Title: x\nPages:  3\n"))
	writeBytes(t, filepath.Join(outs, "pdftotext"), []byte("page one "+hostile+"\fpage two\f"))
	str, err := json.Marshal(hostile)
	if err != nil {
		t.Fatal(err)
	}
	probe := fmt.Sprintf(`{"format":{"format_name":%[1]s,"format_long_name":%[1]s,"duration":"62.5","bit_rate":"128000","tags":{"TITLE":%[1]s,"artist":%[1]s}},`+
		`"streams":[{"index":0,"codec_type":%[1]s,"codec_name":%[1]s,"profile":%[1]s,"sample_rate":%[1]s,"channel_layout":%[1]s,"tags":{"title":%[1]s,"language":%[1]s}}]}`, str)
	writeBytes(t, filepath.Join(outs, "ffprobe"), []byte(probe))
	withStarter(t, func(cmd *exec.Cmd) error {
		return runAs(cmd, "exec cat "+filepath.Join(outs, filepath.Base(cmd.Args[0])))
	})
	for _, name := range []string{"a.pdf", "a.wav"} {
		msg := previewOf(t, dir, name, previewOptions{})
		if msg.err != nil {
			t.Fatalf("%s: %v", name, msg.err)
		}
		if !strings.Contains(msg.doc.text(), "evil") {
			t.Errorf("%s: the text is gone: %q", name, msg.doc.lines)
		}
		for _, l := range append(viewerLines(msg.doc, msg.file), quickLines(msg.doc, msg.file)...) {
			if !onlySGR(l) {
				t.Errorf("%s: %q", name, l)
			}
		}
	}
	msg := previewOf(t, dir, "a.pdf", previewOptions{})
	if got := msg.doc.lines; len(got) < 4 || got[0] != "PDF, 3 pages" || !strings.HasPrefix(got[2], "page one") || got[len(got)-1] != "page two" {
		t.Errorf("pdf lines %q", got)
	}
}

// realTool makes lookTool find name in $PATH, or skips the test.
func realTool(t *testing.T, names ...string) {
	t.Helper()
	paths := map[string]string{}
	for _, name := range names {
		p, err := exec.LookPath(name)
		if err != nil {
			t.Skipf("%s is not installed", name)
		}
		paths[name] = p
	}
	withTools(t, paths)
}

func TestPreviewPDFForReal(t *testing.T) {
	realTool(t, "pdftotext", "pdfinfo")
	dir := t.TempDir()
	writeBytes(t, filepath.Join(dir, "a.pdf"), minimalPDF("Hello Twin"))
	msg := previewOf(t, dir, "a.pdf", previewOptions{})
	if msg.err != nil || msg.doc.kind != pdfKind {
		t.Fatalf("%s, %v", msg.doc.kind, msg.err)
	}
	if got := msg.doc.text(); !strings.HasPrefix(got, "PDF, 1 page\n") || !strings.Contains(got, "Hello Twin") || msg.doc.partial {
		t.Errorf("%q", got)
	}
}

func TestPreviewMediaForReal(t *testing.T) {
	realTool(t, "ffprobe")
	dir := t.TempDir()
	writeBytes(t, filepath.Join(dir, "a.wav"), wavFile())
	msg := previewOf(t, dir, "a.wav", previewOptions{})
	if msg.err != nil || msg.doc.kind != mediaKind {
		t.Fatalf("%s, %v", msg.doc.kind, msg.err)
	}
	got := msg.doc.text()
	for _, want := range []string{"Container: WAV", "Duration:  0:01.0", "Bitrate:   128 kb/s", "#0 audio: pcm_s16le", "8000 Hz"} {
		if !strings.Contains(got, want) {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
}

// A file that names other files or URLs (a playlist, a concat list, behind an ID3 tag that
// makes it audio/mpeg) makes ffprobe open neither: it reads fd 3 only.
func TestPreviewMediaFollowsNoReference(t *testing.T) {
	realTool(t, "ffprobe")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var calls atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			calls.Add(1)
			c.Close()
		}
	}()
	url := "http://" + ln.Addr().String() + "/seg.ts"
	dir := t.TempDir()
	wav := filepath.Join(dir, "seg.wav")
	writeBytes(t, wav, wavFile())
	id3 := "ID3\x04\x00\x00\x00\x00\x00\x00"
	files := map[string]string{
		"hls.m3u8":   "#EXTM3U\n#EXT-X-TARGETDURATION:10\n#EXTINF:1,\n" + wav + "\n#EXTINF:1,\nseg.wav\n#EXTINF:1,\n" + url + "\n#EXT-X-ENDLIST\n",
		"concat.txt": "ffconcat version 1.0\nfile seg.wav\nfile " + wav + "\nfile " + url + "\n",
		"id3.mp3":    id3 + "ffconcat version 1.0\nfile " + wav + "\nfile " + url + "\n",
		"id3hls.mp3": id3 + "#EXTM3U\n#EXTINF:1,\n" + wav + "\n#EXTINF:1,\n" + url + "\n",
	}
	for name, content := range files {
		writeBytes(t, filepath.Join(dir, name), []byte(content))
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		probe, _ := lookTool("ffprobe")
		out, _ := runPreviewTool(context.Background(), append([]string{probe}, ffprobeArgs...), f, toolOutputLimit)
		f.Close()
		if bytes.Contains(out, []byte("pcm_s16le")) {
			t.Errorf("%s: ffprobe read the WAV it names:\n%s", name, out)
		}
	}
	if msg := previewOf(t, dir, "id3.mp3", previewOptions{}); bytes.Contains([]byte(msg.doc.text()), []byte("pcm_s16le")) {
		t.Errorf("the previewer followed a reference: %q", msg.doc.lines)
	}
	ln.Close()
	if n := calls.Load(); n != 0 {
		t.Errorf("%d connections to the URL", n)
	}
}

// A process that cannot be limited is killed, with what it started, and nothing is read.
func TestPreviewToolLimitFailureKills(t *testing.T) {
	old := toolLimits
	toolLimits = []procLimit{{9999, 0}} // No such resource: EINVAL
	t.Cleanup(func() { toolLimits = old })
	pids := childPid(t, "sleep 60 & echo $! >&4; exec 4>&-; wait")
	out, err := runPreviewTool(context.Background(), []string{"/bin/true"}, openTemp(t), 1024)
	if err == nil || !strings.Contains(err.Error(), "limiting it") || out != nil {
		t.Fatalf("%q, %v", out, err)
	}
	if pid, ok := <-pids; ok { // Killed before it started its child, there is none
		gone(t, pid)
	}
}

// The notes are not cached: once the program is there, the next preview runs it.
func TestPreviewToolNotesAreNotCached(t *testing.T) {
	dir := t.TempDir()
	writeBytes(t, filepath.Join(dir, "a.wav"), wavFile())
	f := listLocal(t, dir)["a.wav"]
	req := previewRequest{source: localFS{}, file: f, width: 80, height: 24}
	r := newPreviewRunner()
	if msg := r.start(slotPanel, 1, req)().(previewDoneMsg); !strings.Contains(msg.doc.text(), "Install ffprobe") {
		t.Fatalf("%q", msg.doc.lines)
	}
	if _, ok := r.lookup(req); ok {
		t.Error("the note was cached")
	}

	withTools(t, map[string]string{"ffprobe": "/usr/bin/ffprobe"})
	withStarter(t, func(cmd *exec.Cmd) error {
		return runAs(cmd, `printf "Unrecognized option 'fd'.\nError splitting the argument list: Option not found\n" >&2; exit 1`)
	})
	msg := r.start(slotPanel, 2, req)().(previewDoneMsg)
	if msg.err != nil || msg.doc.text() != "Previews of audio and video need ffprobe 6.0 or later (FFmpeg)." {
		t.Fatalf("old ffprobe: %q, %v", msg.doc.lines, msg.err)
	}
	if _, ok := r.lookup(req); ok {
		t.Error("the old-ffprobe note was cached")
	}

	withStarter(t, func(cmd *exec.Cmd) error {
		return runAs(cmd, `printf '{"format":{"format_name":"wav"},"streams":[]}'`)
	})
	if msg := r.start(slotPanel, 3, req)().(previewDoneMsg); msg.err != nil || msg.doc.text() != "Container: (wav)" {
		t.Errorf("with ffprobe: %q, %v", msg.doc.lines, msg.err)
	}
	if _, ok := r.lookup(req); !ok {
		t.Error("the summary was not cached")
	}
}

// Without a page count, a PDF whose text ends the pages read is partial; a pdfinfo that says
// too much still gives the count it printed first.
func TestPreviewPDFPartial(t *testing.T) {
	dir := t.TempDir()
	writeBytes(t, filepath.Join(dir, "a.pdf"), minimalPDF("x"))
	withTools(t, map[string]string{"pdftotext": "/usr/bin/pdftotext"})
	withStarter(t, func(cmd *exec.Cmd) error {
		return runAs(cmd, `i=0; while [ $i -lt 20 ]; do printf 'page\f'; i=$((i+1)); done`)
	})
	msg := previewOf(t, dir, "a.pdf", previewOptions{})
	if msg.err != nil || !msg.doc.partial || msg.doc.note != "the first 20 pages" || msg.doc.lines[0] != "page" {
		t.Errorf("no count: %v %q %q, %v", msg.doc.partial, msg.doc.note, msg.doc.lines, msg.err)
	}

	withTools(t, map[string]string{"pdftotext": "/usr/bin/pdftotext", "pdfinfo": "/usr/bin/pdfinfo"})
	withStarter(t, func(cmd *exec.Cmd) error {
		if filepath.Base(cmd.Args[0]) == "pdfinfo" {
			return runAs(cmd, `printf 'Pages:   30\n'; exec yes`)
		}
		return runAs(cmd, `printf 'one page\f'`)
	})
	msg = previewOf(t, dir, "a.pdf", previewOptions{})
	if msg.err != nil || msg.doc.lines[0] != "PDF, 30 pages" || !msg.doc.partial || msg.doc.note != "the first 20 pages" {
		t.Errorf("long pdfinfo: %v %q %q, %v", msg.doc.partial, msg.doc.note, msg.doc.lines, msg.err)
	}
}
