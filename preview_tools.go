package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Previews made by other programs (5.8): the text of a PDF (pdftotext, and pdfinfo for its
// page count) and what an audio or video file holds (ffprobe). The file is untrusted and the
// programs parse it, so a program is run as if it were hostile too:
//
// Rules:
//
//   - Only for local files (localFS, localBacked: the trait localOnly), and only with
//     [preview] programs on (previewOptions.noPrograms off). A program is found with lookTool;
//     without it, or with programs off, the document is a note saying so, never an error.
//   - The program never gets a path it could open itself: the file is opened through the
//     source by req.open (a regular file, O_NONBLOCK, so a FIFO or a device is refused before
//     anything starts), checked to be the file the head was read from and, for an entry that
//     is not a symlink, the one listed (toolFile), and handed over as fd 3; the program reads
//     /dev/fd/3 (pdftotext) or fd: with -fd 3 (ffprobe). Close, after the program ended,
//     records whether it was still the file listed, without which the document is not cached.
//   - runPreviewTool runs an argv, never a shell: its standard input the null device, its
//     working directory "/", an environment of LC_ALL, PATH and HOME only, in a process group
//     of its own that is killed (SIGKILL) when the request is cancelled, after
//     previewToolTimeout, or once its standard output passes the limit; standard error keeps
//     its first 4 KiB, for the error. Right after it starts, prlimit gives it toolLimits
//     (address space, CPU time, no core file, no data written to a file): the moment between
//     exec and prlimit is unlimited, which the timeout still bounds. RLIMIT_FSIZE 0 stops
//     writes of data only, not creating, truncating, removing or renaming a file: what keeps
//     a program from changing files is its argv (pinned by a test, pdftotext's trailing "-"
//     included: its text goes to standard output, never to a file).
//   - The group is killed when the request ends early, not after a normal exit: Wait has
//     reaped the leader by then, and its pid (the group's id) may be someone else's. The
//     programs run here start no others; a child one left behind would outlive the preview.
//   - ffprobe may open nothing but fd: (-protocol_whitelist fd), so a playlist (HLS, concat)
//     that names another file or a URL is not followed. fd: with -fd needs FFmpeg 6.0; an
//     older ffprobe gets a note saying so, never another way in (a path, or /dev/fd/3 through
//     the file protocol, would let a playlist open other files). Its JSON is read into a summary of
//     container, duration, bitrate, streams and tags; every value goes through safeText.
//   - pdftotext's text goes through stripControls, then safePreview: a form feed ends a page
//     and is a blank line. The first pdfPages pages are read; the header gives the count when
//     pdfinfo tells it, and the document is partial past those pages (without the count: when
//     pdftotext ended pdfPages pages) or past the limit.
//   - A note (no program, programs off, ffprobe too old) is a transient stage: never cached,
//     so installing the program shows the preview the next time.

// The kinds of this file's documents.
const (
	pdfKind   previewKind = "pdf"
	mediaKind previewKind = "media"
)

func init() {
	registerPreviewer(pdfKind, pdfPreviewer{})
	registerMIMEs(pdfKind, "application/pdf")
	registerPreviewer(mediaKind, mediaPreviewer{})
	registerMIMEs(mediaKind, "audio/*", "video/*")
}

// previewToolTimeout is how long a program gets to make a preview; a variable for tests.
var previewToolTimeout = 3 * time.Second

// toolOutputLimit is how much of a program's standard output a preview takes.
const toolOutputLimit = 1 << 20

// pdfPages is how many pages of a PDF the preview reads.
const pdfPages = 20

// toolLimits are the resource limits a preview program runs under (see the rules).
var toolLimits = []procLimit{
	{unix.RLIMIT_AS, 2 << 30}, // Address space: a bomb of a file ends in a failed allocation
	{unix.RLIMIT_CPU, 5},      // Seconds; the timeout comes first unless the program has threads
	{unix.RLIMIT_CORE, 0},     // No core file of a crash
	{unix.RLIMIT_FSIZE, 0},    // No data written to a file: a write gets SIGXFSZ (see the rules)
}

// startPreviewTool starts cmd. Tests replace it, to see what would run or run something else.
var startPreviewTool = func(cmd *exec.Cmd) error { return cmd.Start() }

// errToolOutput is a program that wrote more than the limit; it was stopped there.
var errToolOutput = errors.New("wrote more than a preview takes; stopped")

// runPreviewTool runs argv (argv[0] an absolute path) with f, an open regular file, as its fd
// 3, and returns its standard output (see the rules). Past limit bytes it returns those
// bytes and errToolOutput. A program that fails returns its error with the first line of its
// standard error; a cancelled request returns ctx's error.
func runPreviewTool(ctx context.Context, argv []string, f *os.File, limit int) ([]byte, error) {
	if len(argv) == 0 || !filepath.IsAbs(argv[0]) {
		return nil, fmt.Errorf("preview program %q: not an absolute path", argv)
	}
	name := filepath.Base(argv[0])
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, notRegular(f.Name(), err)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	run, stop := context.WithTimeout(ctx, previewToolTimeout)
	defer stop()
	cmd := exec.CommandContext(run, argv[0], argv[1:]...)
	cmd.Dir = "/"
	cmd.Env = toolEnv()
	cmd.ExtraFiles = []*os.File{f}
	out := &cappedBuffer{limit: limit + 1, full: stop} // One byte past limit: it wrote too much
	stderr := &cappedBuffer{limit: 4096}
	cmd.Stdout, cmd.Stderr = out, stderr
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true, Pdeathsig: syscall.SIGKILL}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 500 * time.Millisecond
	if err := startPreviewTool(cmd); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if err := limitProcess(cmd.Process.Pid, toolLimits...); err != nil {
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return nil, fmt.Errorf("%s: limiting it: %w", name, err)
	}
	err := cmd.Wait()
	switch {
	case out.Over():
		return out.Bytes()[:limit], fmt.Errorf("%s %w at %s", name, errToolOutput, formatBytes(int64(limit)))
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case errors.Is(run.Err(), context.DeadlineExceeded):
		return nil, fmt.Errorf("%s took longer than %s; stopped", name, previewToolTimeout)
	case err != nil:
		if line := stderr.firstLine(); line != "" {
			return nil, fmt.Errorf("%s: %w: %s", name, err, line)
		}
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return out.Bytes(), nil
}

// toolEnv is the whole environment of a preview program.
func toolEnv() []string {
	env := []string{"LC_ALL=C.UTF-8"}
	for _, name := range []string{"PATH", "HOME"} {
		if v, ok := os.LookupEnv(name); ok {
			env = append(env, name+"="+v)
		}
	}
	return env
}

// toolFile opens req.file for a program: through req.open, a local regular file, and still
// the file the head was read from and, unless the entry is a symlink (whose listing is the
// link's), the one listed. Close the closer, not the file, once the program ended: it records
// whether the file was still the one listed (see previewRequest.open).
func toolFile(req previewRequest) (*os.File, io.Closer, error) {
	rc, err := req.open()
	if err != nil {
		return nil, nil, err
	}
	var of *os.File
	if cf, ok := rc.(*checkedFile); ok {
		of, _ = cf.rc.(*os.File)
	}
	if of == nil {
		rc.Close()
		return nil, nil, fmt.Errorf("%s: not a local file", req.file.Path)
	}
	st, err := fstatx(of)
	if err != nil {
		rc.Close()
		return nil, nil, err
	}
	id := statxID(st)
	if st.Mode&unix.S_IFMT != unix.S_IFREG {
		rc.Close()
		return nil, nil, notRegular(req.file.Path, nil)
	}
	if !id.same(req.check.read()) || !req.file.IsSymlink && !id.same(req.file.ID) {
		rc.Close()
		return nil, nil, changedSinceListed(req.file.Name)
	}
	return of, rc, nil
}

// toolNote is the document of kind that says why no program made it: programs are off, or
// the program is not installed (install names the package to install). Transient: never
// cached.
func toolNote(req previewRequest, kind previewKind, what, install string) previewStage {
	line := "Install " + install + " to preview " + what + "."
	if req.opts.noPrograms {
		line = "Previews of " + what + " need a program, and [preview] programs is off."
	}
	return noteStage(kind, line)
}

// noteStage is a transient document of kind holding line.
func noteStage(kind previewKind, line string) previewStage {
	return previewStage{doc: previewDoc{kind: kind, lines: []string{safeText(line)}}, transient: true}
}

// pdfPreviewer shows the text of a PDF.
type pdfPreviewer struct{}

func (pdfPreviewer) traits() previewTraits { return previewTraits{wholeFile: true, localOnly: true} }

func (pdfPreviewer) preview(req previewRequest) (previewStage, error) {
	text := ""
	if !req.opts.noPrograms {
		text = findProgram("pdftotext")
	}
	if text == "" {
		return toolNote(req, pdfKind, "PDFs", "pdftotext (poppler)"), nil
	}
	f, closer, err := toolFile(req)
	if err != nil {
		return previewStage{}, err
	}
	defer closer.Close()
	pages := -1
	if info := findProgram("pdfinfo"); info != "" {
		out, err := runPreviewTool(req.ctx, []string{info, "/dev/fd/3"}, f, 64<<10)
		if errors.Is(err, context.Canceled) {
			return previewStage{}, err
		}
		if err == nil || errors.Is(err, errToolOutput) { // The count is near the top
			pages = pdfPageCount(out)
		}
	}
	out, err := runPreviewTool(req.ctx, []string{text, "-q", "-l", strconv.Itoa(pdfPages), "-enc", "UTF-8", "-layout", "/dev/fd/3", "-"}, f, toolOutputLimit)
	capped := errors.Is(err, errToolOutput)
	if err != nil && !capped {
		return previewStage{}, err
	}
	doc := previewDoc{kind: pdfKind, lines: pdfLines(out, pages)}
	switch {
	case capped:
		doc.partial, doc.note = true, fmt.Sprintf("the first %s of its text", formatBytes(toolOutputLimit))
	case pages > pdfPages, pages < 0 && bytes.Count(out, []byte{'\f'}) >= pdfPages:
		doc.partial, doc.note = true, fmt.Sprintf("the first %d pages", pdfPages)
	}
	return previewStage{doc: doc}, nil
}

// pdfPageCount reads the page count from pdfinfo's output; -1 when it has none.
func pdfPageCount(out []byte) int {
	for line := range strings.SplitSeq(string(out), "\n") {
		if rest, ok := strings.CutPrefix(line, "Pages:"); ok {
			if n, err := strconv.Atoi(strings.TrimSpace(rest)); err == nil && n >= 0 {
				return n
			}
		}
	}
	return -1
}

// pdfLines are the lines of a PDF's text, under a header with its page count when known.
func pdfLines(text []byte, pages int) []string {
	body := strings.TrimRight(strings.ReplaceAll(string(text), "\f", "\n"), "\n")
	lines := docLines(safePreview(stripControls(body)))
	switch pages {
	case -1:
		return lines
	case 1:
		return append([]string{"PDF, 1 page", ""}, lines...)
	}
	return append([]string{fmt.Sprintf("PDF, %d pages", pages), ""}, lines...)
}

// mediaPreviewer sums up what an audio or video file holds.
type mediaPreviewer struct{}

func (mediaPreviewer) traits() previewTraits {
	return previewTraits{wholeFile: true, localOnly: true}
}

// ffprobeArgs are ffprobe's arguments after its path: JSON of the container and the streams
// of fd 3, no protocol but fd allowed.
var ffprobeArgs = []string{"-v", "error", "-protocol_whitelist", "fd", "-print_format", "json",
	"-show_format", "-show_streams", "-fd", "3", "fd:"}

func (mediaPreviewer) preview(req previewRequest) (previewStage, error) {
	probe := ""
	if !req.opts.noPrograms {
		probe = findProgram("ffprobe")
	}
	if probe == "" {
		return toolNote(req, mediaKind, "audio and video", "ffprobe (FFmpeg)"), nil
	}
	f, closer, err := toolFile(req)
	if err != nil {
		return previewStage{}, err
	}
	defer closer.Close()
	out, err := runPreviewTool(req.ctx, append([]string{probe}, ffprobeArgs...), f, toolOutputLimit)
	if err != nil && ffprobeTooOld(err) {
		return noteStage(mediaKind, "Previews of audio and video need ffprobe 6.0 or later (FFmpeg)."), nil
	}
	if err != nil {
		return previewStage{}, err
	}
	var p ffprobeOutput
	if err := json.Unmarshal(out, &p); err != nil {
		return previewStage{}, fmt.Errorf("ffprobe: reading its output: %w", err)
	}
	return previewStage{doc: previewDoc{kind: mediaKind, lines: p.summary()}}, nil
}

// ffprobeTooOld reports whether err is an ffprobe that does not know -fd: one before FFmpeg
// 6.0, which says "Unrecognized option 'fd'" first thing on its standard error.
func ffprobeTooOld(err error) bool {
	return strings.Contains(err.Error(), "Unrecognized option 'fd'")
}

// ffprobeOutput is the part of ffprobe's JSON the summary shows. Numbers come as strings.
type ffprobeOutput struct {
	Format struct {
		Name     string            `json:"format_name"`
		LongName string            `json:"format_long_name"`
		Duration string            `json:"duration"`
		BitRate  string            `json:"bit_rate"`
		Tags     map[string]string `json:"tags"`
	} `json:"format"`
	Streams []ffprobeStream `json:"streams"`
}

type ffprobeStream struct {
	Index         int               `json:"index"`
	Type          string            `json:"codec_type"`
	Codec         string            `json:"codec_name"`
	Profile       string            `json:"profile"`
	Width         int               `json:"width"`
	Height        int               `json:"height"`
	FrameRate     string            `json:"avg_frame_rate"`
	SampleRate    string            `json:"sample_rate"`
	Channels      int               `json:"channels"`
	ChannelLayout string            `json:"channel_layout"`
	BitRate       string            `json:"bit_rate"`
	Tags          map[string]string `json:"tags"`
}

// summary is the lines that sum up p, every value through safeText.
func (p ffprobeOutput) summary() []string {
	var lines []string
	add := func(label, value string) {
		if value != "" {
			lines = append(lines, safeText(fmt.Sprintf("%-10s %s", label+":", value)))
		}
	}
	container := p.Format.LongName
	if p.Format.Name != "" {
		container = strings.TrimSpace(container + " (" + p.Format.Name + ")")
	}
	add("Container", container)
	add("Duration", mediaDuration(p.Format.Duration))
	add("Bitrate", formatBitRate(p.Format.BitRate))
	for _, tag := range []string{"title", "artist", "album", "date", "genre"} {
		add(strings.ToUpper(tag[:1])+tag[1:], tagValue(p.Format.Tags, tag))
	}
	if len(p.Streams) > 0 {
		lines = append(lines, "", "Streams:")
		streams := append([]ffprobeStream(nil), p.Streams...)
		sort.SliceStable(streams, func(i, j int) bool { return streams[i].Index < streams[j].Index })
		for _, s := range streams {
			lines = append(lines, safeText("  "+s.describe()))
		}
	}
	return lines
}

// describe is one line on s: "#0 video: h264 (High), 1920×1080, 29.97 fps".
func (s ffprobeStream) describe() string {
	kind := s.Type
	if kind == "" {
		kind = "stream"
	}
	codec := s.Codec
	if codec == "" {
		codec = "unknown codec"
	}
	if s.Profile != "" {
		codec += " (" + s.Profile + ")"
	}
	parts := []string{codec}
	if s.Width > 0 && s.Height > 0 {
		parts = append(parts, fmt.Sprintf("%d×%d", s.Width, s.Height))
	}
	if fps := frameRate(s.FrameRate); fps != "" && s.Type == "video" {
		parts = append(parts, fps+" fps")
	}
	if s.SampleRate != "" && s.SampleRate != "0" {
		parts = append(parts, s.SampleRate+" Hz")
	}
	switch {
	case s.ChannelLayout != "":
		parts = append(parts, s.ChannelLayout)
	case s.Channels == 1:
		parts = append(parts, "1 channel")
	case s.Channels > 1:
		parts = append(parts, fmt.Sprintf("%d channels", s.Channels))
	}
	if br := formatBitRate(s.BitRate); br != "" {
		parts = append(parts, br)
	}
	if lang := tagValue(s.Tags, "language"); lang != "" && lang != "und" {
		parts = append(parts, lang)
	}
	if title := tagValue(s.Tags, "title"); title != "" {
		parts = append(parts, strconv.Quote(title))
	}
	return fmt.Sprintf("#%d %s: %s", s.Index, kind, strings.Join(parts, ", "))
}

// tagValue is tags' value for name, whatever case the file wrote the name in.
func tagValue(tags map[string]string, name string) string {
	if v, ok := tags[name]; ok {
		return strings.TrimSpace(v)
	}
	keys := make([]string, 0, len(tags))
	for k := range tags {
		keys = append(keys, k)
	}
	sort.Strings(keys) // The same tag in two cases gives the same answer every time
	for _, k := range keys {
		if strings.EqualFold(k, name) {
			return strings.TrimSpace(tags[k])
		}
	}
	return ""
}

// mediaDuration writes seconds ("62.5") as "1:02.5", "1:02:03"; "" when it is no duration.
func mediaDuration(s string) string {
	sec, err := strconv.ParseFloat(s, 64)
	if err != nil || sec < 0 || math.IsInf(sec, 0) || math.IsNaN(sec) || sec > 1e9 {
		return ""
	}
	whole := int64(sec)
	tenths := int64((sec - float64(whole)) * 10)
	h, m, ss := whole/3600, whole/60%60, whole%60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, ss)
	}
	return fmt.Sprintf("%d:%02d.%d", m, ss, tenths)
}

// formatBitRate writes bits per second ("128000") as "128 kb/s"; "" when it is none.
func formatBitRate(s string) string {
	bps, err := strconv.ParseFloat(s, 64)
	if err != nil || bps <= 0 || math.IsInf(bps, 0) || math.IsNaN(bps) {
		return ""
	}
	switch {
	case bps >= 1e6:
		return strconv.FormatFloat(bps/1e6, 'f', 1, 64) + " Mb/s"
	case bps >= 1e3:
		return strconv.FormatFloat(bps/1e3, 'f', 0, 64) + " kb/s"
	}
	return strconv.FormatFloat(bps, 'f', 0, 64) + " b/s"
}

// frameRate writes a rate ffprobe gives as a fraction ("30000/1001") as "29.97".
func frameRate(s string) string {
	num, den, ok := strings.Cut(s, "/")
	n, err1 := strconv.ParseFloat(num, 64)
	d := 1.0
	var err2 error
	if ok {
		d, err2 = strconv.ParseFloat(den, 64)
	}
	if err1 != nil || err2 != nil || d == 0 || n <= 0 || math.IsInf(n/d, 0) || math.IsNaN(n/d) {
		return ""
	}
	r := strconv.FormatFloat(n/d, 'f', 2, 64)
	return strings.TrimSuffix(strings.TrimSuffix(r, "0"), ".0")
}
