package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/gabriel-vasile/mimetype"
)

// launchCall is a program Twin started detached: its directory and arguments.
type launchCall struct {
	dir  string
	argv []string
}

// stubLaunch records the programs Twin starts detached instead of starting them; each
// start fails with err.
func stubLaunch(t *testing.T, err error) *[]launchCall {
	t.Helper()
	var calls []launchCall
	old := launch
	launch = func(dir string, argv []string) error {
		calls = append(calls, launchCall{dir: dir, argv: slices.Clone(argv)})
		return err
	}
	t.Cleanup(func() { launch = old })
	return &calls
}

// pngHead is the start of a PNG file, enough for mimetype to tell it.
var pngHead = "\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x02\x00\x00\x00"

func TestPickOpener(t *testing.T) {
	pdf := openRule{Match: "*.pdf", Command: []string{"zathura"}}
	images := openRule{MIME: "image/*", Command: []string{"imv"}}
	png := openRule{MIME: "image/png", Command: []string{"pngview"}}
	text := openRule{MIME: "text/plain", Command: []string{"less"}, Terminal: true}
	anything := openRule{MIME: "application/*", Command: []string{"hexyl"}}
	both := openRule{Match: "*.txt", MIME: "text/plain", Command: []string{"cat"}}
	for _, tt := range []struct {
		name    string
		content string // "" for no content to tell
		rules   []openRule
		want    string // The program, or "" for no rule
	}{
		{"Paper.PDF", "", []openRule{pdf}, "zathura"}, // Case does not count
		{"paper.pdf.txt", "", []openRule{pdf}, ""},
		{"x.png", pngHead, []openRule{images}, "imv"},
		{"no-extension", pngHead, []openRule{images}, "imv"}, // By content, not by name
		{"x.png", pngHead, []openRule{png, images}, "pngview"},
		{"x.png", pngHead, []openRule{images, png}, "imv"}, // The first that matches wins
		{"x.html", "<html><body>hi</body></html>", []openRule{text}, "less"},
		{"x.txt", "plain words", []openRule{anything}, ""}, // octet-stream is everyone's root, not a family
		{"x.bin", "\x00\x01\x02\x03", []openRule{anything}, "hexyl"},
		{"x.txt", "plain words", []openRule{both}, "cat"},
		{"x.md", "plain words", []openRule{both}, ""},
		{"x.txt", pngHead, []openRule{both}, ""},
	} {
		var mt *mimetype.MIME
		if tt.content != "" {
			mt = mimetype.Detect([]byte(tt.content))
		}
		got, ok := pickOpener(tt.rules, tt.name, func() *mimetype.MIME { return mt })
		if prog := strings.Join(got.Command, " "); ok != (tt.want != "") || prog != tt.want {
			t.Errorf("%s (%v): %q, %v; want %q", tt.name, mt, prog, ok, tt.want)
		}
	}

	// The file is read only once, and only when a rule with a type is reached.
	reads := 0
	detect := func() *mimetype.MIME { reads++; return mimetype.Detect([]byte(pngHead)) }
	pickOpener([]openRule{pdf, images}, "a.pdf", detect)
	if reads != 0 {
		t.Errorf("read %d times for a rule by name", reads)
	}
	pickOpener([]openRule{text, png, images}, "a.png", detect)
	if reads != 1 {
		t.Errorf("read %d times for three rules by type", reads)
	}
}

func TestOpenRuleArgv(t *testing.T) {
	const path = "/x/$(touch pwned) a.pdf"
	for _, tt := range []struct {
		command, want []string
	}{
		{[]string{"zathura"}, []string{"zathura", path}},
		{[]string{"zathura", "{}", "--fork"}, []string{"zathura", path, "--fork"}},
		{[]string{"mpv", "--sub-file={}.srt", "{}"}, []string{"mpv", "--sub-file=" + path + ".srt", path}},
	} {
		if got := (openRule{Command: tt.command}).argv(path); !slices.Equal(got, tt.want) {
			t.Errorf("%q: %q, want %q", tt.command, got, tt.want)
		}
	}
}

func TestOpenRulesInTheConfig(t *testing.T) {
	c, _, err := loadConfig(writeConfig(t, `
[[open]]
match = "*.pdf"
command = ["zathura", "{}"]

[[open]]
mime = "video/*"
command = ["mpv", "--vo=tct"]
terminal = true
`))
	if err != nil {
		t.Fatal(err)
	}
	want := []openRule{
		{Match: "*.pdf", Command: []string{"zathura", "{}"}},
		{MIME: "video/*", Command: []string{"mpv", "--vo=tct"}, Terminal: true},
	}
	if !slices.EqualFunc(c.Open, want, func(a, b openRule) bool {
		return a.Match == b.Match && a.MIME == b.MIME && a.Terminal == b.Terminal && slices.Equal(a.Command, b.Command)
	}) {
		t.Errorf("rules %+v", c.Open)
	}

	for _, tt := range []struct{ rule, want string }{
		{`command = ["x"]`, `open[1]: give match`},
		{`match = "*.pdf"`, `open[1]: command is empty`},
		{"match = \"*.pdf\"\ncommand = [\"\"]", `open[1]: command is empty`},
		{"match = \"docs/*.pdf\"\ncommand = [\"x\"]", `"/"`},
		{"match = \"[a\"\ncommand = [\"x\"]", `is not a pattern`},
		{"mime = \"image\"\ncommand = [\"x\"]", `mime "image" is not a type`},
		{"mime = \"*/*\"\ncommand = [\"x\"]", `mime "*/*" is not a type`},
		{"mime = \"image/x-*\"\ncommand = [\"x\"]", `mime "image/x-*" is not a type`},
		{"match = \"*.sh\"\ncommand = [\"{}\"]", `the program cannot be the file itself`},
		{"match = \"*.sh\"\ncommand = [\"{}.bin\", \"x\"]", `the program cannot be the file itself`},
		{"mime = \"image/*\"\ncommand = [\"x\"]\nwait = true", `unknown setting open.wait`},
	} {
		path := writeConfig(t, "[[open]]\n"+tt.rule+"\n")
		if _, _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), path) {
			t.Errorf("%s: %v, want %q", tt.rule, err, tt.want)
		}
	}
}

func TestEnterOpensWithTheRules(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "doc.pdf", "notes.txt", "$(touch pwned).bin")
	writeFiles(t, dir, pngHead, "picture")
	launches := stubLaunch(t, nil)
	execs := stubExec(t, nil)
	m := newTestModel(t, dir, dir)
	m.cfg.Open = []openRule{
		{Match: "*.pdf", Command: []string{"zathura", "{}"}},
		{MIME: "image/*", Command: []string{"less"}, Terminal: true},
	}
	open := func(name string) {
		t.Helper()
		m = send(t, cursorTo(t, m, name), press(tea.KeyEnter))
	}

	open("doc.pdf")
	open("notes.txt") // No rule: xdg-open
	open("$(touch pwned).bin")
	want := []launchCall{
		{dir, []string{"zathura", filepath.Join(dir, "doc.pdf")}},
		{dir, []string{"xdg-open", filepath.Join(dir, "notes.txt")}},
		{dir, []string{"xdg-open", filepath.Join(dir, "$(touch pwned).bin")}},
	}
	if !slices.EqualFunc(*launches, want, func(a, b launchCall) bool { return a.dir == b.dir && slices.Equal(a.argv, b.argv) }) {
		t.Errorf("started %q, want %q", *launches, want)
	}
	if len(*execs) != 0 || len(m.errLog) != 0 {
		t.Errorf("ran %+v in the terminal, log %+v", *execs, m.errLog)
	}

	// A terminal program takes the terminal, and the panes are read again after it.
	writeFiles(t, dir, "x", "later")
	open("picture")
	if len(*execs) != 1 || !slices.Equal((*execs)[0].args, []string{"less", filepath.Join(dir, "picture")}) {
		t.Errorf("ran %+v in the terminal", *execs)
	}
	if len(*launches) != 3 {
		t.Errorf("started %d programs, want 3", len(*launches))
	}
	if !strings.Contains(names(m.leftPane.files), "later") {
		t.Errorf("not read again: %s", names(m.leftPane.files))
	}
}

func TestOpenReportsAFailureToStart(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a.txt")
	stubLaunch(t, errors.New("no such program"))
	m := cursorTo(t, newTestModel(t, dir, dir), "a.txt")
	m = send(t, m, press(tea.KeyEnter))
	assertLog(t, m, "open a.txt: xdg-open: no such program")
}

func TestOpenRefusesTheTrashAndOtherSources(t *testing.T) {
	launches := stubLaunch(t, nil)
	stubExec(t, nil)
	m := newTestModel(t, t.TempDir(), t.TempDir())
	m.cfg.Open = []openRule{{Match: "*", Command: []string{"x"}, Terminal: true}}
	mem := &memSource{files: map[string]string{"/docs/a.txt": "x"}}
	m = cursorTo(t, load(t, m, false, mem, "/docs"), "a.txt")
	m = send(t, m, press(tea.KeyEnter))
	assertLog(t, m, "Open works on the local filesystem only")

	_, _, _, m = trashBrowser(t, "gone.txt")
	m = send(t, cursorTo(t, m, "gone.txt"), press(tea.KeyEnter))
	assertLog(t, m, "Open: "+errTrashReadOnly.Error())
	if len(*launches) != 0 {
		t.Errorf("started %+v", *launches)
	}
}

// startDetached starts the program in a session of its own, with its output on /dev/null,
// and does not wait for it.
func TestStartDetached(t *testing.T) {
	out := filepath.Join(t.TempDir(), "out")
	script := `sleep 0.2; o=$(readlink /proc/$$/fd/1); i=$(readlink /proc/$$/fd/0); s=$(cut -d" " -f6 /proc/$$/stat)
echo $$ $s $o $i > "$1.tmp" && mv "$1.tmp" "$1"`
	if err := startDetached(t.TempDir(), []string{"sh", "-c", script, "sh", out}); err != nil {
		t.Fatal(err)
	}
	var lines []string
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if b, err := os.ReadFile(out); err == nil {
			lines = strings.Fields(string(b))
			break
		}
	}
	if len(lines) != 4 {
		t.Fatalf("the program wrote %q", lines)
	}
	if _, err := strconv.Atoi(lines[0]); err != nil || lines[1] != lines[0] {
		t.Errorf("pid %s, session %s: not a session of its own", lines[0], lines[1])
	}
	if lines[2] != os.DevNull || lines[3] != os.DevNull {
		t.Errorf("output on %s, input on %s", lines[2], lines[3])
	}

	if err := startDetached(t.TempDir(), []string{"twin-no-such-program"}); err == nil {
		t.Error("a program that is not there started")
	}
}

// A program that fails at once, as xdg-open does when nothing opens the file, is reported.
func TestStartDetachedReportsAnEarlyFailure(t *testing.T) {
	if err := startDetached(t.TempDir(), []string{"sh", "-c", "exit 3"}); err == nil || !strings.Contains(err.Error(), "exit status 3") {
		t.Errorf("sh -c 'exit 3': %v", err)
	}
	bin := t.TempDir()
	xdgOpen := filepath.Join(bin, "xdg-open")
	if err := os.WriteFile(xdgOpen, []byte("#!/bin/sh\nexit 3\n"), 0755); err != nil {
		t.Fatal(err)
	}
	err := startDetached(bin, []string{xdgOpen, "/x/a.weird"})
	if err == nil || !strings.Contains(err.Error(), "no program to open it with") {
		t.Errorf("xdg-open exit 3: %v", err)
	}
}

func TestOpenAndEditTakeOnlyAbsolutePaths(t *testing.T) {
	launches := stubLaunch(t, nil)
	calls := stubExec(t, nil)
	if msg := openWithCmd(localFS{}, "-rf", nil)().(fileOpenedMsg); msg.err == nil || !strings.Contains(msg.err.Error(), "not an absolute path") {
		t.Errorf("open of a relative path: %v", msg.err)
	}
	if msg := editFileCmd(noPane, localFS{}, file{Name: "-rf", Path: "-rf"}, splitPlan{})().(programExitedMsg); msg.err == nil || !strings.Contains(msg.err.Error(), "not an absolute path") {
		t.Errorf("edit of a relative path: %v", msg.err)
	}
	if len(*launches)+len(*calls) != 0 {
		t.Errorf("ran %+v %+v", *launches, *calls)
	}
}

func TestValidMIMEPattern(t *testing.T) {
	for p, want := range map[string]bool{
		"image/png": true, "image/*": true, "application/vnd.ms-excel": true, "text/x-go": true,
		"image": false, "*/*": false, "*/png": false, "image/x-*": false, "image/*png": false,
		"image/": false, "/png": false, "image/png; q=1": false, "a/b/c": false,
	} {
		if got := validMIMEPattern(p); got != want {
			t.Errorf("validMIMEPattern(%q) = %v", p, got)
		}
	}
}
