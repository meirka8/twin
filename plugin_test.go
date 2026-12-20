package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
	"golang.org/x/sys/unix"
)

// The fake plugin is the test binary, run with fakePluginEnv set to its mode (TestMain).
const (
	fakePluginEnv  = "TWIN_FAKE_PLUGIN"
	fakePluginLog  = "TWIN_FAKE_PLUGIN_LOG"  // Where it writes what it was given (fakePluginSeen)
	fakePluginText = "TWIN_FAKE_PLUGIN_TEXT" // What it writes: its reply, or its standard error
	fakePluginFIFO = "TWIN_FAKE_PLUGIN_FIFO" // A FIFO it writes "started" to before blocking
)

// fakePluginSeen is what the fake plugin was given.
type fakePluginSeen struct {
	Args   []string
	Cwd    string
	API    string
	PWD    string
	OldPWD bool
	Path   string
	CDPath bool
	Stdin  string
	// A terminal plugin's: the variables naming its descriptors, the request read from fd
	// 3, whether a write to it failed, and whether its group was the terminal's foreground.
	RequestFD, ReplyFD string
	Request            string
	Sealed             bool
	Foreground         bool
}

// fakePlugin is the test binary as a plugin, in mode: "reply" writes the text as its
// reply, "exit" writes it to standard error and exits 3, "block" says it started and waits
// to be killed, "flood" writes to standard output for ever.
func fakePlugin(mode string) int {
	if strings.HasPrefix(mode, "term") { // Terminal plugins (plugin_reply_test.go): stdin is the terminal
		return fakeTerminalPlugin(mode)
	}
	stdin, _ := io.ReadAll(os.Stdin)
	if log := os.Getenv(fakePluginLog); log != "" {
		cwd, _ := os.Getwd()
		_, old := os.LookupEnv("OLDPWD")
		_, cdpath := os.LookupEnv("CDPATH")
		b, _ := json.Marshal(fakePluginSeen{Args: os.Args, Cwd: cwd, API: os.Getenv("TWIN_PLUGIN_API"),
			PWD: os.Getenv("PWD"), Path: os.Getenv("PATH"), OldPWD: old, CDPath: cdpath, Stdin: string(stdin)})
		if err := os.WriteFile(log, b, 0o600); err != nil {
			return 9
		}
	}
	text := os.Getenv(fakePluginText)
	switch mode {
	case "reply":
		fmt.Print(text)
	case "exit":
		fmt.Fprint(os.Stderr, text)
		return 3
	case "block":
		if fifo := os.Getenv(fakePluginFIFO); fifo != "" {
			f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 5
			}
			if _, err := fmt.Fprintln(f, "started"); err != nil {
				return 6
			}
			f.Close()
		}
		time.Sleep(time.Hour) // Until it is killed
	case "leave", "escape":
		// Starts the test binary again as "linger", which stays: in the plugin's process
		// group, or out of it (escape); and replies once it holds the FIFO open.
		ready, signal, err := os.Pipe()
		if err != nil {
			return 7
		}
		exe, _ := os.Executable()
		child := exec.Command(exe)
		child.Env = append(os.Environ(), fakePluginEnv+"=linger")
		child.Stdout = os.Stdout // Held open while it lives
		child.ExtraFiles = []*os.File{signal}
		child.SysProcAttr = &syscall.SysProcAttr{Setsid: mode == "escape"}
		if err := child.Start(); err != nil {
			return 8
		}
		signal.Close()
		_, _ = io.ReadAll(ready) // Until the child closed its end: it holds the FIFO
		fmt.Print(`{"version":1,"notice":"left one behind"}`)
	case "linger":
		if fifo := os.Getenv(fakePluginFIFO); fifo != "" {
			f, err := os.OpenFile(fifo, os.O_WRONLY, 0)
			if err != nil {
				return 5
			}
			defer f.Close()
		}
		os.NewFile(3, "signal").Close()
		if os.Getenv(fakePluginText) == "short" {
			time.Sleep(3 * time.Second) // Out of the group: nothing kills it, so not for long
		} else {
			time.Sleep(time.Hour) // Until it is killed
		}
	case "flood":
		line := []byte(strings.Repeat("x", 4095) + "\n")
		for {
			if _, err := os.Stdout.Write(line); err != nil {
				return 4
			}
		}
	}
	return 0
}

// fakePluginProgram is the path of the fake plugin: the test binary, or a copy of it that no
// group or other may write to, as a plugin must be.
func fakePluginProgram(t *testing.T) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(exe)
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm()&0o022 == 0 {
		return exe
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	copied := filepath.Join(t.TempDir(), "fake-plugin")
	if err := os.WriteFile(copied, data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(copied, 0o755); err != nil {
		t.Fatal(err)
	}
	return copied
}

// fakeRun is a run of the fake plugin in mode, in dir, writing text.
func fakeRun(t *testing.T, mode, text string) pluginRun {
	t.Helper()
	t.Setenv(fakePluginEnv, mode)
	t.Setenv(fakePluginText, text)
	dir := t.TempDir()
	return pluginRun{what: "Plugin Fake", argv: []string{fakePluginProgram(t)}, dir: dir, timeout: 30 * time.Second,
		req: pluginRequest{Version: pluginAPIVersion, Plugin: "fake", Active: pluginPane{Source: "local", Folder: &dir}}}
}

// withPlugins is m with the config c and its actions.
func withPlugins(t *testing.T, m model, c config) model {
	t.Helper()
	if err := checkPlugins(c.Plugins); err != nil {
		t.Fatal(err)
	}
	actions, err := c.actions()
	if err != nil {
		t.Fatal(err)
	}
	m.setConfig(c, actions)
	return m
}

// fakeConfig has the fake plugin as plugin.fake on Alt+G, its program given args.
func fakeConfig(t *testing.T, e pluginEntry, args ...string) config {
	t.Helper()
	e.Name = "fake"
	if e.Title == "" {
		e.Title = "Fake"
	}
	e.Program = append([]string{fakePluginProgram(t)}, args...)
	return config{Plugins: []pluginEntry{e}, Keys: map[string][]string{"plugin.fake": {"alt+g"}}}
}

// pin gives the entry at path (a symlink itself, not followed) mode, unless 0, and a fixed
// modification time.
func pin(t *testing.T, path string, mode os.FileMode) {
	t.Helper()
	if mode != 0 {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	ts := []unix.Timespec{unix.NsecToTimespec(1714979289e9), unix.NsecToTimespec(1714979289e9)} // 2024-05-06T07:08:09Z
	if err := unix.UtimesNanoAt(unix.AT_FDCWD, path, ts, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		t.Fatal(err)
	}
}

func TestPluginRunsWithTheRequest(t *testing.T) {
	src, dst := realDir(t, t.TempDir()), realDir(t, t.TempDir())
	writeFiles(t, src, "data", "a.txt", "b.txt")
	mkdirs(t, src, "sub")
	writeFiles(t, dst, "x", "other.txt")
	link := filepath.Join(src, "link")
	if err := os.Symlink("sub", link); err != nil {
		t.Fatal(err)
	}
	pin(t, filepath.Join(src, "a.txt"), 0o640)
	pin(t, filepath.Join(src, "b.txt"), 0o644)
	pin(t, filepath.Join(dst, "other.txt"), 0o755|os.ModeSetuid)
	pin(t, link, 0)
	log := filepath.Join(t.TempDir(), "seen.json")
	t.Setenv(fakePluginEnv, "reply")
	t.Setenv(fakePluginLog, log)
	t.Setenv(fakePluginText, `{"version": 1, "notice": "hello", "later": {"a": 1}}`)
	t.Setenv("CDPATH", "/tmp")
	t.Setenv("OLDPWD", "/somewhere")
	t.Setenv("PATH", "/usr/bin::.:bin:/bin")

	m := withPlugins(t, newTestModel(t, src, dst), fakeConfig(t, pluginEntry{}, "--flag", "two words"))
	m = cursorTo(t, m, "a.txt")
	m = send(t, m, press(tea.KeyInsert))
	m = cursorTo(t, m, "link")
	m = send(t, m, press(tea.KeyInsert))
	m = cursorTo(t, m, "b.txt")
	m.rightPane.cursor = slices.IndexFunc(m.rightPane.files, func(f file) bool { return f.Name == "other.txt" })
	next, cmd := m.Update(alt('g'))
	m = driveKeepingNotice(t, next.(model), cmd)
	if m.notice != "Plugin Fake: hello" {
		t.Fatalf("notice %q, log %q", m.notice, logText(m))
	}

	var seen fakePluginSeen
	if err := json.Unmarshal([]byte(readFile(t, log)), &seen); err != nil {
		t.Fatal(err)
	}
	if want := []string{fakePluginProgram(t), "--flag", "two words"}; !slices.Equal(seen.Args, want) {
		t.Errorf("argv %q, want %q", seen.Args, want)
	}
	if seen.Cwd != src || seen.PWD != src || seen.API != "1" || seen.OldPWD || seen.CDPath || seen.Path != "/usr/bin:/bin" {
		t.Errorf("seen %+v", seen)
	}
	// The request, field for field: version 1 of the contract.
	q := func(s string) string { b, _ := json.Marshal(s); return string(b) }
	entry := func(name, path, rest string) string {
		return `{"name":` + q(name) + `,"path":` + q(path) + `,"location":null,` + rest + `}`
	}
	a := entry("a.txt", filepath.Join(src, "a.txt"), `"is_dir":false,"is_symlink":false,"size":4,"mode":"0640","mtime":"2024-05-06T07:08:09Z"`)
	b := entry("b.txt", filepath.Join(src, "b.txt"), `"is_dir":false,"is_symlink":false,"size":4,"mode":"0644","mtime":"2024-05-06T07:08:09Z"`)
	l := entry("link", link, `"is_dir":true,"is_symlink":true,"size":3,"mode":"0777","mtime":"2024-05-06T07:08:09Z"`)
	o := entry("other.txt", filepath.Join(dst, "other.txt"), `"is_dir":false,"is_symlink":false,"size":1,"mode":"4755","mtime":"2024-05-06T07:08:09Z"`)
	want := `{"version":1,"plugin":"fake","twin_version":` + q(twinVersion()) +
		`,"active":{"source":"local","folder":` + q(src) + `,"folder_location":null,"real_dir":` + q(src) +
		`,"cursor":` + b + `,"selected":[` + l + `,` + a + `],"targets":[` + l + `,` + a + `]}` +
		`,"other":{"source":"local","folder":` + q(dst) + `,"folder_location":null,"real_dir":` + q(dst) +
		`,"cursor":` + o + `,"selected":[],"targets":[` + o + `]}}`
	if seen.Stdin != want {
		t.Errorf("request\n%s\nwant\n%s", seen.Stdin, want)
	}
	if jobs := m.jobs.list(); len(jobs) != 1 || jobs[0].kind != jobPlugin || jobs[0].state != jobDone || jobs[0].dest != src {
		t.Errorf("jobs %+v", jobs)
	}
}

// A real shell script as a plugin: its interpreter reads it through /proc/self/fd/3.
func TestPluginScript(t *testing.T) {
	dir := t.TempDir()
	out := filepath.Join(t.TempDir(), "stdin.json")
	script := filepath.Join(t.TempDir(), "plugin.sh")
	body := "#!/bin/sh\ncat > \"$1\"\nprintf '{\"version\":1,\"notice\":\"from sh in %s\"}' \"$(pwd)\"\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	run := pluginRun{what: "Plugin S", argv: []string{script, out}, dir: dir, timeout: 30 * time.Second,
		req: pluginRequest{Version: 1, Plugin: "s", Active: pluginPane{Source: "local", Folder: &dir, Selected: []pluginFile{}, Targets: []pluginFile{}}}, realActive: true}
	done := runPluginProgram(context.Background(), run)
	if done.err != nil || done.notice != "from sh in "+realDir(t, dir) {
		t.Fatalf("%+v", done)
	}
	if s := readFile(t, out); !strings.Contains(s, `"real_dir":"`+realDir(t, dir)+`"`) || !strings.Contains(s, `"other":null`) {
		t.Errorf("stdin %s", s)
	}
}

func TestPluginReplies(t *testing.T) {
	for _, tt := range []struct {
		reply, notice, err string
	}{
		{reply: `{"version":1,"notice":"done"}`, notice: "done"},
		{reply: " \n", notice: ""},
		{reply: `{"version":1,"error":"no repo\nsecond"}`, err: "Plugin Fake: no repo\nPlugin Fake: second"},
		{reply: `{"version":1,"notice":"n","error":"e"}`, notice: "n", err: "Plugin Fake: e"},
		{reply: `{"version":1,"unknown":[1,2]}`},
		{reply: `not json`, err: "Plugin Fake: the reply is not a JSON object"},
		{reply: `{"notice":"x"}`, err: `Plugin Fake: the reply has no "version" this Twin speaks: it has none`},
		{reply: `{"version":2,"notice":"x"}`, err: "it is 2, and this Twin speaks 1"},
		{reply: `{"version":1}{"version":1}`, err: "more after its JSON object"},
		{reply: `[1]`, err: "not a JSON object"},
	} {
		done := runPluginProgram(context.Background(), fakeRun(t, "reply", tt.reply))
		if done.notice != tt.notice {
			t.Errorf("%s: notice %q, want %q", tt.reply, done.notice, tt.notice)
		}
		switch {
		case tt.err == "" && done.err != nil:
			t.Errorf("%s: %v", tt.reply, done.err)
		case tt.err != "" && (done.err == nil || !strings.Contains(done.err.Error(), tt.err)):
			t.Errorf("%s: error %v, want %q", tt.reply, done.err, tt.err)
		}
	}

	// A long error is cut to its lines.
	var lines []string
	for i := range 50 {
		lines = append(lines, fmt.Sprintf("line %d %s", i, strings.Repeat("y", 600)))
	}
	b, _ := json.Marshal(map[string]any{"version": 1, "error": strings.Join(lines, "\n")})
	done := runPluginProgram(context.Background(), fakeRun(t, "reply", string(b)))
	got := strings.Split(done.err.Error(), "\n")
	if len(got) != pluginReplyLines || !strings.HasSuffix(got[len(got)-1], "(31 more lines)") || !strings.HasSuffix(got[0], "…") {
		t.Errorf("%d lines, last %q", len(got), got[len(got)-1])
	}
}

func TestPluginExitStatusWithStderr(t *testing.T) {
	var stderr strings.Builder
	for i := range 30 {
		fmt.Fprintf(&stderr, "err %d\n", i)
	}
	done := runPluginProgram(context.Background(), fakeRun(t, "exit", stderr.String()))
	if done.err == nil {
		t.Fatal("no error")
	}
	text := done.err.Error()
	if !strings.Contains(text, "exit status 3") || !strings.Contains(text, "err 29") || !strings.Contains(text, "err 20") || strings.Contains(text, "err 19") {
		t.Errorf("error %q", text)
	}
	if isCancel(done.err) {
		t.Error("a failure counts as a cancel")
	}
}

func TestPluginTimeoutKills(t *testing.T) {
	run := fakeRun(t, "block", "")
	run.timeout = 100 * time.Millisecond
	start := time.Now()
	done := runPluginProgram(context.Background(), run)
	if done.err == nil || !strings.Contains(done.err.Error(), "took longer than 100ms; stopped") || isCancel(done.err) {
		t.Fatalf("%v", done.err)
	}
	if time.Since(start) > 20*time.Second {
		t.Error("not killed at its timeout")
	}
}

func TestPluginOutputFloodIsCapped(t *testing.T) {
	done := runPluginProgram(context.Background(), fakeRun(t, "flood", ""))
	if done.err == nil || !strings.Contains(done.err.Error(), "wrote more than "+formatBytes(pluginOutputLimit)+" to its standard output; stopped") {
		t.Fatalf("%v", done.err)
	}
}

func TestPluginProgramChecks(t *testing.T) {
	me := uint32(os.Getuid())
	for _, tt := range []struct {
		mode, uid uint32
		want      string
	}{
		{unix.S_IFREG | 0o755, me, ""},
		{unix.S_IFREG | 0o700, 0, ""},
		{unix.S_IFREG | 0o4755, 0, ""},
		{unix.S_IFDIR | 0o755, me, "not a regular file"},
		{unix.S_IFREG | 0o644, me, "not executable"},
		{unix.S_IFREG | 0o755, me + 1, "owned by uid"},
		{unix.S_IFREG | 0o775, me, "group or others"},
		{unix.S_IFREG | 0o757, me, "group or others"},
	} {
		err := checkPluginProgram("/p", tt.mode, tt.uid, me)
		if (tt.want == "") != (err == nil) || (err != nil && !strings.Contains(err.Error(), tt.want)) {
			t.Errorf("%o uid %d: %v, want %q", tt.mode, tt.uid, err, tt.want)
		}
	}

	dir := t.TempDir()
	writable := filepath.Join(dir, "writable")
	writeFiles(t, dir, "#!/bin/sh\necho '{\"version\":1,\"notice\":\"ran\"}'\n", "writable", "plain")
	if err := os.Chmod(writable, 0o777); err != nil { // Whatever the umask
		t.Fatal(err)
	}
	run := fakeRun(t, "reply", `{"version":1,"notice":"ran"}`)
	refused := func(argv0, want string) {
		t.Helper()
		r := run
		r.argv = []string{argv0}
		done := runPluginProgram(context.Background(), r)
		if done.err == nil || !strings.Contains(done.err.Error(), want) || done.notice != "" {
			t.Errorf("%s: %+v, want %q", argv0, done, want)
		}
	}
	refused(writable, "may be written to by its group or others (mode 0777)")
	refused(filepath.Join(dir, "plain"), "not executable")
	refused(dir, "not a regular file")
	refused(filepath.Join(dir, "missing"), "no such file")
	linkToWritable := filepath.Join(dir, "to-writable")
	if err := os.Symlink(writable, linkToWritable); err != nil {
		t.Fatal(err)
	}
	refused(linkToWritable, linkToWritable+" (that is "+writable+") may be written to") // The file reached is checked, and named

	// A symlink to a good program runs it, and so does its name in $PATH.
	bin := t.TempDir()
	if err := os.Symlink(fakePluginProgram(t), filepath.Join(bin, "twin-fake-plugin")); err != nil {
		t.Fatal(err)
	}
	for _, argv0 := range []string{filepath.Join(bin, "twin-fake-plugin"), "twin-fake-plugin"} {
		t.Setenv("PATH", bin)
		r := run
		r.argv = []string{argv0}
		if done := runPluginProgram(context.Background(), r); done.err != nil || done.notice != "ran" {
			t.Errorf("%s: %+v", argv0, done)
		}
	}
	refused("no-such-plugin", "not a program in $PATH")
	old := pluginLookPath
	t.Cleanup(func() { pluginLookPath = old })
	pluginLookPath = func(string) (string, error) { return "rel/plugin", nil }
	refused("plugin", "not an absolute path")
}

// The checked file is the one run: a program put at its path once it is checked is not.
func TestPluginRunsTheFileChecked(t *testing.T) {
	run := fakeRun(t, "reply", `{"version":1,"notice":"the checked one"}`)
	path := filepath.Join(t.TempDir(), "plugin")
	if err := os.Link(run.argv[0], path); err != nil {
		data, err := os.ReadFile(run.argv[0])
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, data, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	run.argv = []string{path}
	old := pluginChecked
	t.Cleanup(func() { pluginChecked = old })
	pluginChecked = func(p string) {
		if p != path {
			t.Errorf("checked %s", p)
		}
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
		if err := os.WriteFile(path, []byte("#!/bin/sh\necho '{\"version\":1,\"notice\":\"swapped\"}'\n"), 0o755); err != nil {
			t.Error(err)
		}
	}
	if done := runPluginProgram(context.Background(), run); done.err != nil || done.notice != "the checked one" {
		t.Fatalf("%+v", done)
	}
}

func TestPluginWhenAndSources(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a.png", "b.txt")
	mkdirs(t, dir, "sub")
	m := newTestModel(t, dir, dir)
	p := m.activePane()
	at := func(name string) {
		t.Helper()
		m = cursorTo(t, m, name)
		p = m.activePane()
	}
	for _, tt := range []struct {
		when, cursor string
		want         bool
	}{
		{"", "..", true},
		{"file", "a.png", true},
		{"file", "sub", false},
		{"file", "..", false},
		{"dir", "sub", true},
		{"dir", "b.txt", false},
		{"selection", "a.png", false},
		{"*.PNG", "a.png", true},
		{"*.png", "b.txt", false},
		{"*.png", "..", false},
	} {
		at(tt.cursor)
		if got := pluginApplies(pluginEntry{When: tt.when}, p); got != tt.want {
			t.Errorf("when %q on %s: %v", tt.when, tt.cursor, got)
		}
	}
	// A pattern must match every selected entry.
	at("a.png")
	m = send(t, m, press(tea.KeyInsert))
	p = m.activePane()
	if !pluginApplies(pluginEntry{When: "*.png"}, p) || !pluginApplies(pluginEntry{When: "selection"}, p) {
		t.Error("the selection of a.png")
	}
	m = cursorTo(t, m, "b.txt")
	m = send(t, m, press(tea.KeyInsert))
	p = m.activePane()
	if pluginApplies(pluginEntry{When: "*.png"}, p) {
		t.Error("b.txt is selected too")
	}

	// sources: a pane that is not local only with "any".
	mem := &memSource{files: map[string]string{"/r/f.txt": "x"}}
	p.source, p.path, p.files, p.cursor, p.selected = mem, "/r", []file{{Name: "f.txt", Path: "/r/f.txt"}}, 0, nil
	if pluginApplies(pluginEntry{}, p) || !pluginApplies(pluginEntry{Sources: "any"}, p) || !pluginApplies(pluginEntry{Sources: "any", When: "file"}, p) {
		t.Error("sources")
	}
	for _, src := range []Source{trashSource{}, &searchSource{}} {
		if !pluginApplies(pluginEntry{}, &pane{source: src}) {
			t.Errorf("%T is local enough", src)
		}
	}
	for _, e := range []pluginEntry{{}, {When: "file"}, {Sources: "any", When: "dir"}, {When: "*.go"}} {
		if n := pluginNeeds(e); n == "" {
			t.Errorf("%+v needs nothing", e)
		}
	}
}

// Through the keys: a plugin whose when does not hold does nothing, nor does one on a pane
// it does not take; one with sources = "any" is given labelled paths and runs in the folder
// the pane came from.
func TestPluginKeyGating(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "f.txt")
	mkdirs(t, dir, "sub")
	log := filepath.Join(t.TempDir(), "seen.json")
	t.Setenv(fakePluginEnv, "reply")
	t.Setenv(fakePluginLog, log)
	t.Setenv(fakePluginText, `{"version":1,"notice":"ran"}`)

	m := withPlugins(t, newTestModel(t, dir, dir), fakeConfig(t, pluginEntry{When: "file"}))
	m = send(t, cursorTo(t, m, "sub"), alt('g'))
	if len(m.jobs.list()) != 0 {
		t.Fatal("ran on a folder")
	}
	m = cursorTo(t, m, "f.txt")
	next, cmd := m.Update(alt('g'))
	if m = driveKeepingNotice(t, next.(model), cmd); m.notice != "Plugin Fake: ran" {
		t.Fatalf("notice %q, log %q", m.notice, logText(m))
	}

	// A pane inside an archive: only with sources = "any", which is given its location, and
	// runs in the folder the pane came from.
	zip := &archiveSource{outer: localFS{}, path: "/home/me/a.zip", name: "a.zip"}
	inArchive := func(m model, src Source) model {
		p := &m.leftPane
		p.source, p.path, p.back, p.cursor, p.selected = src, "/r", dir, 0, nil
		p.files = []file{{Name: "f.txt", Path: "/r/f.txt", Size: 1}}
		return m
	}
	m = withPlugins(t, newTestModel(t, dir, dir), fakeConfig(t, pluginEntry{}))
	if m = send(t, inArchive(m, zip), alt('g')); len(m.jobs.list()) != 0 {
		t.Fatal("ran on a pane that is not local")
	}
	m = withPlugins(t, newTestModel(t, dir, dir), fakeConfig(t, pluginEntry{Sources: "any"}))
	next, cmd = inArchive(m, zip).Update(alt('g'))
	if m = driveKeepingNotice(t, next.(model), cmd); m.notice != "Plugin Fake: ran" {
		t.Fatalf("notice %q, log %q", m.notice, logText(m))
	}
	var seen fakePluginSeen
	if err := json.Unmarshal([]byte(readFile(t, log)), &seen); err != nil {
		t.Fatal(err)
	}
	loc := `{"source":"archive","archive":["/home/me/a.zip"],"member":"/r/f.txt"}`
	if seen.Cwd != dir || !strings.Contains(seen.Stdin, `"active":{"source":"archive","folder":null,"folder_location":{"source":"archive","archive":["/home/me/a.zip"],"member":"/r"},"real_dir":""`) ||
		!strings.Contains(seen.Stdin, `{"name":"f.txt","path":null,"location":`+loc) {
		t.Errorf("cwd %s, stdin %s", seen.Cwd, seen.Stdin)
	}

	// A source a request cannot describe is never sent, whatever sources says.
	mem := &memSource{files: map[string]string{"/r/f.txt": "x"}}
	m = withPlugins(t, newTestModel(t, dir, dir), fakeConfig(t, pluginEntry{Sources: "any"}))
	if m = send(t, inArchive(m, mem), alt('g')); len(m.jobs.list()) != 0 || !strings.Contains(logText(m), "cannot be given this pane's files") {
		t.Fatalf("log %q", logText(m))
	}
}

func TestPluginLocations(t *testing.T) {
	s := &sftpSource{label: "me@host:2222", conn: &sshConn{target: sshTarget{user: "me", host: "host", port: 2222}}}
	inner := &archiveSource{outer: localFS{}, path: "/home/me/a!/b.zip"}
	nested := &archiveSource{outer: inner, path: "/in/c.tar"}
	remote := &archiveSource{outer: s, path: "/srv/%2e%2e#?.zip"}
	for _, tt := range []struct {
		src        Source
		path, want string
	}{
		{localFS{}, "/home/me/x", `{"name":"x","path":"/home/me/x","location":null`},
		{trashSource{}, "/home/me/.local/share/Trash/files/x", `{"name":"x","path":"/home/me/.local/share/Trash/files/x","location":null`},
		{s, "/srv/a b#?%2e", `{"name":"x","path":null,"location":{"source":"sftp","server":{"user":"me","host":"host","port":2222},"path":"/srv/a b#?%2e"}`},
		{inner, "/docs/x", `{"name":"x","path":null,"location":{"source":"archive","archive":["/home/me/a!/b.zip"],"member":"/docs/x"}`},
		{nested, "/y!", `{"name":"x","path":null,"location":{"source":"archive","archive":["/home/me/a!/b.zip","/in/c.tar"],"member":"/y!"}`},
		{remote, "/z", `{"name":"x","path":null,"location":{"source":"archive","server":{"user":"me","host":"host","port":2222},"archive":["/srv/%2e%2e#?.zip"],"member":"/z"}`},
	} {
		b, _ := json.Marshal(pluginFileOf(tt.src, file{Name: "x", Path: tt.path}))
		if !strings.HasPrefix(string(b), tt.want+",") {
			t.Errorf("%T %s:\n%s\nwant\n%s", tt.src, tt.path, b, tt.want)
		}
	}
	for _, src := range []Source{&memSource{}, &archiveSource{outer: &memSource{}, path: "/a.zip"}} {
		if _, ok := pluginSourceKind(src); ok {
			t.Errorf("%T is sent", src)
		}
	}
	if got := pluginMode(0o755 | os.ModeSetuid | os.ModeSticky | os.ModeDir); got != "5755" {
		t.Errorf("mode %s", got)
	}
}

func TestPluginRefusals(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "ok.txt", "bad\xff.txt")
	t.Setenv(fakePluginEnv, "reply")
	t.Setenv(fakePluginText, `{"version":1,"notice":"ran"}`)
	m := withPlugins(t, newTestModel(t, dir, dir), fakeConfig(t, pluginEntry{}))

	// A name that is not UTF-8.
	got := send(t, cursorTo(t, m, "bad\xff.txt"), alt('g'))
	if len(got.jobs.list()) != 0 || !strings.Contains(logText(got), `"bad\xff.txt" is not UTF-8`) {
		t.Errorf("log %q", logText(got))
	}
	// A lost selection, on either pane.
	lost := cursorTo(t, m, "ok.txt")
	lost.leftPane.selectionLost = true
	if got := send(t, lost, alt('g')); len(got.jobs.list()) != 0 || !strings.Contains(logText(got), "the selection changed on disk") {
		t.Errorf("log %q", logText(got))
	}
	lost = cursorTo(t, m, "ok.txt")
	lost.rightPane.selectionLost = true
	if got := send(t, lost, alt('g')); len(got.jobs.list()) != 0 || !strings.Contains(logText(got), "(the other pane): the selection changed") {
		t.Errorf("log %q", logText(got))
	}
	// A file replaced between the key and the run.
	at := cursorTo(t, m, "ok.txt")
	next, cmd := at.Update(alt('g'))
	if err := os.Remove(filepath.Join(dir, "ok.txt")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "new", "ok.txt")
	got = drive(t, next.(model), cmd)
	if !strings.Contains(logText(got), "Plugin Fake: ok.txt changed since") || !strings.Contains(logText(got), "nothing was run") {
		t.Errorf("log %q", logText(got))
	}
	// A folder replaced since it was listed.
	run := fakeRun(t, "reply", `{"version":1}`)
	run.dirID = fileID{dev: 1, ino: 2}
	if done := runPluginProgram(context.Background(), run); done.err == nil || !strings.Contains(done.err.Error(), "changed since it was listed") {
		t.Errorf("%v", done.err)
	}
}

func TestCheckPlugins(t *testing.T) {
	five, big := 5, 121
	good := pluginEntry{Name: "git-ui_2", Program: []string{"gitui"}, Timeout: &five, Sources: "any", When: "*.go"}
	if err := checkPlugins([]pluginEntry{good, {Name: "b", Program: []string{"/bin/true"}}}); err != nil {
		t.Fatal(err)
	}
	err := checkPlugins([]pluginEntry{
		{Name: "", Program: []string{"x"}},
		{Name: "a b", Program: []string{"x"}},
		{Name: "dup", Program: []string{}},
		{Name: "dup", Program: []string{"bin/x"}},
		{Name: "t", Program: []string{"x\x00"}, Timeout: &big, Sources: "remote", When: "a/b"},
		{Name: "u", Program: []string{"x"}, Title: "red\x1b[31m", Help: "rtl\u202e", When: "*\u200b.go"},
	})
	for _, want := range []string{
		"plugin[1]: name is empty",
		`plugin[2]: name "a b" may have only`,
		"plugin[3]: program is empty",
		`plugin[4]: name "dup" is plugin[3]'s already`,
		`plugin[4]: program "bin/x" is a relative path`,
		"plugin[5]: program has a NUL byte",
		"plugin[5]: timeout 121 is out of range",
		`plugin[5]: sources "remote" is not a choice`,
		`plugin[5]: when "a/b" has a "/"`,
		`plugin[6]: title "red\x1b[31m" has a character that cannot be shown`,
		`plugin[6]: help "rtl\u202e" has a character`,
		`plugin[6]: when "*\u200b.go" has a character`,
	} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("no %q in %v", want, err)
		}
	}

	// Keys reach plugin.NAME only for a plugin of the config.
	if _, err := (config{Plugins: []pluginEntry{good}, Keys: map[string][]string{"plugin.nope": {"alt+g"}}}).actions(); err == nil || !strings.Contains(err.Error(), `no [[plugin]] is called "nope"`) {
		t.Errorf("%v", err)
	}
	actions, err := config{Plugins: []pluginEntry{good}, Keys: map[string][]string{"plugin.git-ui_2": {"Alt+G"}}}.actions()
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(actions, func(a action) bool { return a.name == "plugin.git-ui_2" })
	if i != len(defaultActions()) || !slices.Equal(actions[i].keys, []string{"alt+g"}) || actions[i].group != groupPlugins || actions[i].title != "git-ui_2" {
		t.Errorf("%+v", actions[i])
	}

	// From a file.
	path := filepath.Join(t.TempDir(), "config.toml")
	writeFiles(t, filepath.Dir(path), "[keys]\n\"plugin.wc\" = [\"alt+g\"]\n\n[[plugin]]\nname = \"wc\"\nprogram = [\"wc\", \"-l\"]\ntimeout = 3\nsources = \"local\"\nwhen = \"file\"\n", "config.toml")
	c, acts, err := loadConfig(path)
	if err != nil || len(c.Plugins) != 1 || c.Plugins[0].timeout() != 3*time.Second || !slices.ContainsFunc(acts, func(a action) bool { return a.name == "plugin.wc" }) {
		t.Fatalf("%v %+v", err, c.Plugins)
	}
	// [keys] with plugin.wc unquoted, which TOML reads as a table plugin.
	writeFiles(t, filepath.Dir(path), "[keys]\nplugin.wc = [\"alt+g\"]\n\n[[plugin]]\nname = \"wc\"\nprogram = [\"wc\"]\n", "config.toml")
	if _, _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), `keys: plugin.wc must be in quotes, "plugin.wc" = [...]`) {
		t.Errorf("%v", err)
	}
	writeFiles(t, filepath.Dir(path), "[[plugin]]\nname = \"wc\"\nprogram = [\"wc\"]\nshell = true\n", "config.toml")
	if _, _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), "unknown setting plugin.shell") {
		t.Errorf("%v", err)
	}
}

// The plugins are in the help screen under their group, and in the palette; the
// documentation's table stays the default actions.
func TestPluginActions(t *testing.T) {
	m := withPlugins(t, newTestModel(t, t.TempDir(), t.TempDir()), config{Plugins: []pluginEntry{{Name: "wc", Title: "Word Count", Help: "Count the words", Program: []string{"wc"}}}})
	var section *helpSection
	for _, s := range m.helpSections() {
		if s.title == groupPlugins {
			section = &s
		}
	}
	if section == nil || len(section.entries) != 1 || section.entries[0].text != "Count the words" {
		t.Fatalf("help %+v", section)
	}
	if !slices.ContainsFunc(m.paletteMatches("word count"), func(i int) bool { return m.actions[i].name == "plugin.wc" }) {
		t.Error("not in the palette")
	}
}

// Cancel from the jobs panel kills the plugin while it runs.
func TestPluginCancelFromJobsPanel(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(t.TempDir(), "started")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakePluginEnv, "block")
	t.Setenv(fakePluginFIFO, fifo)
	limit := pluginTimeoutMax
	r := newJobRunner(t, withPlugins(t, newTestModel(t, dir, dir), fakeConfig(t, pluginEntry{Timeout: &limit})))
	// Opened for reading and writing, so neither side's open waits for the other; the read
	// waits for the plugin's line, which says it runs.
	f, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	r.send(alt('g'))
	r.until("the plugin's job runs", func(m model) bool {
		jobs := m.jobs.list()
		return len(jobs) == 1 && jobs[0].state == jobRunning
	})
	if err := f.SetReadDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	line := make([]byte, 8)
	if n, err := io.ReadFull(f, line); err != nil || string(line[:n]) != "started\n" {
		m := r.finish()
		t.Fatalf("read %q, %v; log %q", line[:n], err, logText(m))
	}
	r.send(alt('j'))
	r.send(key('c'))
	if _, ok := top(r.m).(confirmModal); !ok {
		t.Fatalf("c opened %T", top(r.m))
	}
	r.send(key('y'))
	m := r.finish()
	jobs := m.jobs.list()
	if len(jobs) != 1 || jobs[0].state != jobCancelled || jobs[0].kind != jobPlugin {
		t.Fatalf("jobs %+v", jobs)
	}
	if !strings.Contains(logText(m), "Plugin Fake cancelled; it was stopped") {
		t.Errorf("log %q", logText(m))
	}
}

// tailOf is a tailBuffer that was written s.
func tailOf(s string) *tailBuffer {
	b := &tailBuffer{limit: pluginStderrLimit}
	_, _ = b.Write([]byte(s))
	return b
}

func TestTailBuffer(t *testing.T) {
	b := &tailBuffer{limit: 8}
	_, _ = b.Write([]byte("abc\ndef\n"))
	_, _ = b.Write([]byte("ghij\n"))
	if got := b.lastLines(5); !slices.Equal(got, []string{"ghij"}) { // "ef", a line cut, is left out
		t.Errorf("%q", got)
	}
	if got := tailOf("1\n2\n3\n").lastLines(2); !slices.Equal(got, []string{"2", "3"}) {
		t.Errorf("%q", got)
	}
	// One line longer than the buffer: its end is kept.
	long := &tailBuffer{limit: 8}
	_, _ = long.Write([]byte(strings.Repeat("x", 20) + "end"))
	if got := long.lastLines(5); !slices.Equal(got, []string{"xxxxxend"}) {
		t.Errorf("%q", got)
	}
}

func TestPluginEnv(t *testing.T) {
	t.Setenv("TWIN_PLUGIN_API", "7")
	t.Setenv("PWD", "/elsewhere")
	env := pluginEnv("/here")
	if !slices.Contains(env, "PWD=/here") || !slices.Contains(env, "TWIN_PLUGIN_API=1") || slices.Contains(env, "PWD=/elsewhere") || slices.Contains(env, "TWIN_PLUGIN_API=7") {
		t.Errorf("%q", env)
	}
}

// Nothing the plugin leaves in its process group outlives it; a program that left the group
// and holds its output is waited for only pluginWaitDelay.
func TestPluginLeavesNothingBehind(t *testing.T) {
	fifo := filepath.Join(t.TempDir(), "held")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakePluginFIFO, fifo)
	// Opened before the child, so that its end means the child is gone (EOF once no writer).
	f, err := os.OpenFile(fifo, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	done := runPluginProgram(context.Background(), fakeRun(t, "leave", ""))
	if done.err != nil || done.notice != "left one behind" {
		t.Fatalf("%+v", done)
	}
	if err := f.SetReadDeadline(time.Now().Add(20 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if b, err := io.ReadAll(f); err != nil { // EOF: the child that held it was killed
		t.Fatalf("read %q: %v; the child lives", b, err)
	}

	run := fakeRun(t, "escape", "short")
	t.Setenv(fakePluginFIFO, "")
	done = runPluginProgram(context.Background(), run)
	if done.err == nil || !strings.Contains(done.err.Error(), "a program it started outside its process group kept its output open") {
		t.Fatalf("%v", done.err)
	}
}

func TestPluginLimitFailureKills(t *testing.T) {
	old := pluginLimit
	t.Cleanup(func() { pluginLimit = old })
	pluginLimit = func(int, ...procLimit) error { return errors.New("no prlimit") }
	done := runPluginProgram(context.Background(), fakeRun(t, "block", ""))
	if done.err == nil || !strings.Contains(done.err.Error(), "Plugin Fake: limiting it: no prlimit") {
		t.Fatalf("%v", done.err)
	}
}

func TestPluginRequestTooBig(t *testing.T) {
	old := pluginRequestMax
	t.Cleanup(func() { pluginRequestMax = old })
	pluginRequestMax = 10
	log := filepath.Join(t.TempDir(), "seen.json")
	t.Setenv(fakePluginLog, log)
	done := runPluginProgram(context.Background(), fakeRun(t, "reply", `{"version":1}`))
	if done.err == nil || !strings.Contains(done.err.Error(), "more than 10 B; select fewer entries") {
		t.Fatalf("%v", done.err)
	}
	if _, err := os.Stat(log); !errors.Is(err, os.ErrNotExist) {
		t.Error("the plugin ran")
	}
}

// On the trash and search results the plugin is given OS paths, and runs in the folder the
// pane came from.
func TestPluginOnTrashAndSearch(t *testing.T) {
	dir := realDir(t, t.TempDir())
	writeFiles(t, dir, "x", "found.go")
	log := filepath.Join(t.TempDir(), "seen.json")
	t.Setenv(fakePluginEnv, "reply")
	t.Setenv(fakePluginLog, log)
	t.Setenv(fakePluginText, `{"version":1,"notice":"ran"}`)
	found := filepath.Join(dir, "found.go")

	d, err := os.Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, err := fstatx(d)
	d.Close()
	if err != nil {
		t.Fatal(err)
	}
	spec := findSpec{root: dir, name: "*.go"}
	fm, _ := spec.compile()
	search := newSearch(spec, fm, "")
	search.add([]foundItem{{path: found, dir: statxKey(st)}})
	results, err := search.List(search.top)
	if err != nil || len(results) != 1 {
		t.Fatalf("%v %+v", err, results)
	}
	trashed := file{Name: "found.go", Path: found, Size: 1}
	for _, tt := range []struct {
		src    Source
		path   string
		files  []file
		folder string
	}{
		{trashSource{}, trashRoot, []file{trashed}, "null"},
		{search, search.top, results, `"` + dir + `"`},
	} {
		m := withPlugins(t, newTestModel(t, dir, dir), fakeConfig(t, pluginEntry{}))
		p := &m.leftPane
		p.source, p.path, p.back, p.files, p.cursor, p.selected = tt.src, tt.path, dir, tt.files, 0, nil
		next, cmd := m.Update(alt('g'))
		if m = driveKeepingNotice(t, next.(model), cmd); m.notice != "Plugin Fake: ran" {
			t.Fatalf("%T: notice %q, log %q", tt.src, m.notice, logText(m))
		}
		var seen fakePluginSeen
		if err := json.Unmarshal([]byte(readFile(t, log)), &seen); err != nil {
			t.Fatal(err)
		}
		kind, _ := pluginSourceKind(tt.src)
		if seen.Cwd != dir || !strings.Contains(seen.Stdin, `"active":{"source":"`+kind+`","folder":`+tt.folder+`,"folder_location":null,"real_dir":""`) ||
			!strings.Contains(seen.Stdin, `"targets":[{"name":"found.go","path":"`+found+`","location":null`) {
			t.Errorf("%T: cwd %s, stdin %s", tt.src, seen.Cwd, seen.Stdin)
		}
	}
}

// The other pane's real_dir is read from its folder opened, and only while it is the folder
// listed: a symlink pointed elsewhere since gives "".
func TestPluginOtherRealDir(t *testing.T) {
	base := realDir(t, t.TempDir())
	mkdirs(t, base, "a", "b", "here")
	link := filepath.Join(base, "link")
	if err := os.Symlink("a", link); err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "seen.json")
	t.Setenv(fakePluginEnv, "reply")
	t.Setenv(fakePluginLog, log)
	t.Setenv(fakePluginText, `{"version":1}`)
	realOf := func(swap bool) string {
		t.Helper()
		m := withPlugins(t, newTestModel(t, filepath.Join(base, "here"), link), fakeConfig(t, pluginEntry{}))
		next, cmd := m.Update(alt('g'))
		if swap {
			if err := os.Remove(link); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink("b", link); err != nil {
				t.Fatal(err)
			}
		}
		drive(t, next.(model), cmd)
		var seen fakePluginSeen
		if err := json.Unmarshal([]byte(readFile(t, log)), &seen); err != nil {
			t.Fatal(err)
		}
		var req pluginRequest
		if err := json.Unmarshal([]byte(seen.Stdin), &req); err != nil || req.Other == nil {
			t.Fatalf("%v %s", err, seen.Stdin)
		}
		return req.Other.RealDir
	}
	if got := realOf(false); got != filepath.Join(base, "a") {
		t.Errorf("real_dir %q", got)
	}
	if got := realOf(true); got != "" {
		t.Errorf("real_dir after the swap %q", got)
	}

	// A folder removed once opened has no path.
	gone := filepath.Join(base, "gone")
	mkdirs(t, base, "gone")
	f, err := os.Open(gone)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if got := pluginFolderPath(f); got != gone {
		t.Errorf("path %q", got)
	}
	if err := os.Remove(gone); err != nil {
		t.Fatal(err)
	}
	if got := pluginFolderPath(f); got != "" {
		t.Errorf("path of a removed folder %q", got)
	}
}

// The environment of menu commands, the shell and plugins has only PATH's absolute entries.
func TestAbsolutePATH(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"/usr/bin:/bin", "/usr/bin:/bin"},
		{":/usr/bin::.:bin:./x:/bin:", "/usr/bin:/bin"},
		{"", defaultPATH},
		{".:", defaultPATH},
	} {
		if got := absolutePATH(tt.in); got != tt.want {
			t.Errorf("%q: %q, want %q", tt.in, got, tt.want)
		}
	}
	t.Setenv("PATH", ".:/usr/bin:")
	for name, env := range map[string][]string{"menu": menuEnv(), "plugin": pluginEnv("/x")} {
		if !slices.Contains(env, "PATH=/usr/bin") || slices.ContainsFunc(env, func(kv string) bool { return kv == "PATH=.:/usr/bin:" }) {
			t.Errorf("%s: %q", name, env)
		}
	}
	if env := shellEnv("/x", 0); !slices.Contains(env, "PATH=/usr/bin") {
		t.Errorf("shell: %q", env)
	}
}

// Programs Twin starts in a pane's folder with its own environment (an opener, the editor,
// udisksctl) never search that folder: a planted "grep" does not run for a PATH with an
// empty or relative entry.
func TestProgramsNeverSearchTheFolder(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "ran")
	writeFiles(t, dir, "#!/bin/sh\ntouch "+marker+"\n", "planted")
	if err := os.Chmod(filepath.Join(dir, "planted"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{":/usr/bin:/bin", "/usr/bin:/bin:", ".:/usr/bin:/bin", "~/bin:/usr/bin:/bin"} {
		t.Setenv("PATH", path)
		out := filepath.Join(t.TempDir(), "path")
		// Ends within launchGrace, so it is over when startDetached returns.
		script := `planted 2>/dev/null; printf %s "$PATH" > "$1"`
		if err := startDetached(dir, []string{"/bin/sh", "-c", script, "sh", out}); err != nil {
			t.Fatal(err)
		}
		if got := readFile(t, out); got != "/usr/bin:/bin" {
			t.Errorf("PATH %q: the opener had %q", path, got)
		}
		if _, err := os.Stat(marker); err == nil {
			t.Fatalf("PATH %q: the planted program ran", path)
		}

		calls := stubExec(t, nil)
		_ = runWith("Edit", []string{"/bin/true"}, dir, noPane, "", runOptions{})
		if len(*calls) != 1 || !slices.Contains((*calls)[0].env, "PATH=/usr/bin:/bin") || slices.Contains((*calls)[0].env, "PATH="+path) {
			t.Errorf("PATH %q: the editor had %q", path, (*calls)[0].env)
		}
	}
	// No PATH at all: the default, not a shell's built-in one (which may end in ".").
	if err := os.Unsetenv("PATH"); err != nil {
		t.Fatal(err)
	}
	for name, env := range map[string][]string{"menu": menuEnv(), "absolute": absoluteEnv(os.Environ())} {
		if !slices.Contains(env, "PATH="+defaultPATH) {
			t.Errorf("%s: %q", name, env)
		}
	}
}
