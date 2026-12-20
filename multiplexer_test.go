package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// noMuxProbe finds no multiplexer and runs nothing: what TestMain gives every model.
func noMuxProbe() muxProbe {
	return muxProbe{
		getenv:   func(string) string { return "" },
		lookPath: func(name string) (string, error) { return "", exec.ErrNotFound },
		run: func(context.Context, []string) ([]byte, error) {
			panic("a test ran a multiplexer through the default probe")
		},
		ttyDevice:    func() (uint64, error) { return 0, errors.New("no terminal in tests") },
		deviceOf:     func(string) (uint64, error) { return 0, errors.New("no terminal in tests") },
		leaderParent: func() (muxServer, error) { return muxServer{}, errors.New("no terminal in tests") },
	}
}

// fakeMux is a probe with a made-up environment; it records what it runs.
type fakeMux struct {
	mu      sync.Mutex
	env     map[string]string
	ownTTY  uint64
	noTTY   bool              // Twin's terminal cannot be read
	paneTTY string            // What tmux display prints
	tmuxErr error             // What tmux display returns
	devices map[string]uint64 // Terminal devices by path
	version string            // What tmux -V prints
	server  muxServer         // The session leader's parent
	noEnvC  bool              // env does not take -C
	failRun error             // What a split returns
	missing []string          // Programs lookPath does not find
	runs    [][]string
}

func (f *fakeMux) probe() muxProbe {
	return muxProbe{
		getenv: func(k string) string { return f.env[k] },
		lookPath: func(name string) (string, error) {
			if slices.Contains(f.missing, name) {
				return "", exec.ErrNotFound
			}
			if filepath.IsAbs(name) {
				return name, nil
			}
			return "/usr/bin/" + name, nil
		},
		run: func(_ context.Context, argv []string) ([]byte, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.runs = append(f.runs, slices.Clone(argv))
			switch {
			case slices.Equal(argv[:2], []string{"tmux", "display-message"}):
				return []byte(f.paneTTY + "\n"), f.tmuxErr
			case slices.Equal(argv, []string{"tmux", "-V"}):
				return []byte(f.version + "\n"), nil
			case slices.Equal(argv, []string{"/usr/bin/env", "-C", "/", "--", "/usr/bin/env"}):
				if f.noEnvC {
					return nil, fmt.Errorf("/usr/bin/env: %w: unrecognized option: C", &exec.ExitError{})
				}
				return []byte("PATH=/usr/bin\n"), nil
			}
			return nil, f.failRun
		},
		ttyDevice: func() (uint64, error) {
			if f.noTTY {
				return 0, errors.New("no controlling terminal")
			}
			return f.ownTTY, nil
		},
		deviceOf: func(path string) (uint64, error) {
			if dev, ok := f.devices[path]; ok {
				return dev, nil
			}
			return 0, os.ErrNotExist
		},
		leaderParent: func() (muxServer, error) {
			if f.server.comm == "" {
				return muxServer{}, errors.New("no parent")
			}
			return f.server, nil
		},
	}
}

// splits are the runs that are not detection.
func (f *fakeMux) splits() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out [][]string
	for _, r := range f.runs {
		if len(r) > 1 && (r[1] == "split-window" || r[1] == "run") {
			out = append(out, r)
		}
	}
	return out
}

// inTmux is a fakeMux of a Twin in tmux 3.4's pane %3.
func inTmux() *fakeMux {
	return &fakeMux{
		env:     map[string]string{"TMUX": "/tmp/tmux-1000/default,1,0", "TMUX_PANE": "%3"},
		ownTTY:  0x8809,
		paneTTY: "/dev/pts/9",
		devices: map[string]uint64{"/dev/pts/9": 0x8809, "/dev/pts/4": 0x8804},
		version: "tmux 3.4",
	}
}

// zellijServer is the server of session "work", whose socket zellij 0.44 and later name
// by a hash.
var zellijServer = muxServer{comm: "zellij", args: []string{"/usr/bin/zellij", "--server", "/run/user/1000/zellij/contract_version_1/7548442a79ce"}, session: "work"}

// inZellij is a fakeMux of a Twin in a pane of zellij session "work".
func inZellij() *fakeMux {
	return &fakeMux{
		env:    map[string]string{"ZELLIJ": "0", "ZELLIJ_SESSION_NAME": "work"},
		ownTTY: 0x8809,
		server: zellijServer,
	}
}

func TestDetectMultiplexer(t *testing.T) {
	for _, tt := range []struct {
		name      string
		change    func(*fakeMux)
		zellij    bool
		want      muxKind
		why       string
		transient bool
	}{
		{name: "tmux pane", want: muxTmux},
		{name: "no variables", change: func(f *fakeMux) { f.env = nil }, why: "neither $TMUX nor $ZELLIJ"},
		{name: "inherited $TMUX", change: func(f *fakeMux) { f.paneTTY = "/dev/pts/4" }, why: "does not run in tmux pane %3"},
		{name: "pane tty gone", change: func(f *fakeMux) { f.paneTTY = "/dev/pts/77" }, why: "does not run in tmux pane"},
		{name: "no pane tty", change: func(f *fakeMux) { f.paneTTY = "" }, why: "no terminal"},
		{name: "bad TMUX_PANE", change: func(f *fakeMux) { f.env["TMUX_PANE"] = "%3; kill-server" }, why: "names no pane"},
		{name: "no TMUX_PANE", change: func(f *fakeMux) { delete(f.env, "TMUX_PANE") }, why: "names no pane"},
		{name: "old tmux", change: func(f *fakeMux) { f.version = "tmux 2.9a" }, why: "older than tmux 3.0"},
		{name: "no env -C", change: func(f *fakeMux) { f.noEnvC = true }, why: "a split needs env -C"},
		{name: "no env", change: func(f *fakeMux) { f.missing = []string{"env"} }, why: "a split needs env -C"},
		{name: "tmux fails", change: func(f *fakeMux) { f.tmuxErr = errors.New("no server") }, why: "no server", transient: true},
		{name: "no terminal", change: func(f *fakeMux) { f.noTTY = true }, why: "no controlling terminal", transient: true},
		{name: "unknown version", change: func(f *fakeMux) { f.version = "something" }, why: "older than tmux 3.0"},
		{name: "zellij pane", zellij: true, want: muxZellij},
		{name: "inherited $ZELLIJ", zellij: true, change: func(f *fakeMux) { f.server = muxServer{comm: "alacritty", args: []string{"alacritty"}} }, why: "does not run in a zellij pane"},
		{name: "zellij client, not server", zellij: true, change: func(f *fakeMux) { f.server.args = []string{"zellij", "attach", "work"} }, why: "does not run in a zellij pane"},
		{name: "server of another session", zellij: true, change: func(f *fakeMux) { f.server.session = "other" }, why: `another zellij session than "work"`},
		{name: "server not telling its session", zellij: true, change: func(f *fakeMux) { f.server.session = "" }, why: "another zellij session"},
		{
			name: "older zellij: socket named by the session", zellij: true, want: muxZellij,
			change: func(f *fakeMux) {
				f.server = muxServer{comm: "zellij", args: []string{"zellij", "--server", "/run/user/1000/zellij/0.39.2/work"}}
			},
		},
		{name: "no leader", zellij: true, change: func(f *fakeMux) { f.server = muxServer{} }, why: "Twin's terminal", transient: true},
		{name: "zellij, no env -C", zellij: true, change: func(f *fakeMux) { f.noEnvC = true }, why: "a split needs env -C"},
		{name: "no session name", zellij: true, change: func(f *fakeMux) { delete(f.env, "ZELLIJ_SESSION_NAME") }, why: "$ZELLIJ_SESSION_NAME"},
		{name: "no zellij program", zellij: true, change: func(f *fakeMux) { f.missing = []string{"zellij"} }, why: "zellij:"},
		{
			name: "zellij inside tmux, $TMUX inherited", zellij: true, want: muxZellij,
			change: func(f *fakeMux) {
				f.env["TMUX"], f.env["TMUX_PANE"] = "/tmp/tmux-1000/default,1,0", "%1"
				f.paneTTY, f.devices = "/dev/pts/4", map[string]uint64{"/dev/pts/4": 0x8804}
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := inTmux()
			if tt.zellij {
				f = inZellij()
			}
			if tt.change != nil {
				tt.change(f)
			}
			got := detectMultiplexer(context.Background(), f.probe())
			if got.kind != tt.want || !strings.Contains(got.why, tt.why) || got.transient != tt.transient {
				t.Errorf("found %+v, want %v (why %q, transient %v)", got, tt.want, tt.why, tt.transient)
			}
			if got.kind != muxNone && got.env != "/usr/bin/env" {
				t.Errorf("env %q", got.env)
			}
			if got.kind == muxTmux && got.pane != "%3" {
				t.Errorf("pane %q", got.pane)
			}
		})
	}
}

func TestTmuxNewEnough(t *testing.T) {
	for v, want := range map[string]bool{
		"tmux 3.0": true, "tmux 3.0a": true, "tmux 3.4": true, "tmux 3.8": true, "tmux 10.1": true,
		"tmux next-3.6": true, "tmux master": true, "tmux openbsd-7.5": true, "tmux 3": true,
		"tmux 2.9a": false, "tmux 1.8": false, "tmux next-2.9": false, "tmux": false, "": false,
		"screen 4.9": false, "tmux x.y": false,
	} {
		if got := tmuxNewEnough(v); got != want {
			t.Errorf("tmuxNewEnough(%q) = %v", v, got)
		}
	}
}

// Detection runs the programs once per cache, however many copies of the model ask, once
// it is for sure; a failure that may pass is asked again.
func TestMuxDetectionIsCached(t *testing.T) {
	f := inTmux()
	c := newMuxCache(f.probe())
	for range 3 {
		if got := c.get(); got.kind != muxTmux {
			t.Fatalf("found %+v", got)
		}
	}
	if len(f.runs) != 3 {
		t.Errorf("ran %q, want display, -V and env once", f.runs)
	}

	f = inTmux()
	f.tmuxErr = errors.New("timed out")
	c = newMuxCache(f.probe())
	if got := c.get(); got.kind != muxNone || !got.transient {
		t.Fatalf("found %+v", got)
	}
	f.tmuxErr = nil
	if got := c.get(); got.kind != muxTmux {
		t.Errorf("asked again: found %+v", got)
	}

	f = inTmux()
	f.paneTTY = "/dev/pts/4" // Not Twin's: for sure
	c = newMuxCache(f.probe())
	c.get()
	c.get()
	if len(f.runs) != 1 {
		t.Errorf("ran %q, want display once", f.runs)
	}
}

func TestEnvWrapped(t *testing.T) {
	got, err := envWrapped("/usr/bin/env", "/a b/$(x)", "/usr/bin:/bin", []string{"/bin/zsh", "-l"})
	want := []string{"/usr/bin/env", "-C", "/a b/$(x)", "-u", "OLDPWD", "-u", "CDPATH", "-u", "TWIN_SHELL_LEVEL", "--", "PWD=/a b/$(x)", "PATH=/usr/bin:/bin", "/bin/zsh", "-l"}
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("got %q, %v; want %q", got, err, want)
	}
	for _, bad := range []struct {
		dir, path string
		argv      []string
	}{
		{"/d", "/bin", []string{"/opt/a=b/vim"}}, {"/d", "/bin", nil}, {"d", "/bin", []string{"/bin/sh"}},
		{"/d", "/bin", []string{"vim"}}, {"/d", "/bin:", []string{"/bin/sh"}}, {"/d", ".:/bin", []string{"/bin/sh"}},
	} {
		if got, err := envWrapped("/usr/bin/env", bad.dir, bad.path, bad.argv); err == nil {
			t.Errorf("%q in %q went to env: %q", bad.argv, bad.dir, got)
		}
	}
}

func TestSplitArgv(t *testing.T) {
	program := []string{"/usr/bin/env", "-C", "/w/#[x]#(touch pwned)", "--", "PWD=/w", "/usr/bin/vi", "/w/$(rm x) 'q'"}
	tmux := multiplexer{kind: muxTmux, pane: "%12"}
	got, err := splitArgv(tmux, "Twin: Edit", program)
	want := append([]string{"tmux", "split-window", "-t", "%12", "-c", "/", "--"}, program...)
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("tmux: got %q, %v\nwant %q", got, err, want)
	}
	got, err = splitArgv(multiplexer{kind: muxZellij}, "Twin: Edit", program)
	want = append([]string{"zellij", "run", "--name", "Twin: Edit", "--cwd", "/", "--"}, program...)
	if err != nil || !slices.Equal(got, want) {
		t.Errorf("zellij: got %q, %v\nwant %q", got, err, want)
	}

	for _, tt := range []struct {
		name    string
		mx      multiplexer
		program []string
		unsafe  bool
	}{
		{name: "argument ending in ;", mx: tmux, program: []string{"/usr/bin/env", "/w/a;"}, unsafe: true},
		{name: "folder ending in ;", mx: tmux, program: []string{"/usr/bin/env", "-C", "/w/b;", "/bin/sh"}, unsafe: true},
		{name: "one argument: sh -c", mx: tmux, program: []string{"/bin/sh"}},
		{name: "no program", mx: multiplexer{kind: muxZellij}},
		{name: "not UTF-8 for zellij", mx: multiplexer{kind: muxZellij}, program: []string{"/usr/bin/env", "-C", "/w/\xff", "/bin/sh"}, unsafe: true},
		{name: "bad pane", mx: multiplexer{kind: muxTmux, pane: "x"}, program: program},
		{name: "none", program: program},
	} {
		got, err := splitArgv(tt.mx, "t", tt.program)
		if err == nil || errors.Is(err, errSplitUnsafe) != tt.unsafe {
			t.Errorf("%s: got %q, %v", tt.name, got, err)
		}
	}
	// ";" inside an argument is no separator: only at the end.
	if _, err := splitArgv(tmux, "t", []string{"/usr/bin/env", ";x", "a;b"}); err != nil {
		t.Errorf("; inside: %v", err)
	}
}

func TestParentOfStat(t *testing.T) {
	for stat, want := range map[string]int{
		"1234 (zsh) S 99 1234 1234 34816":          99,
		"1234 (a) b (c) S 77 1234 1234 34816":      77,
		"1234 (with space ) S 5 1234 1234 34816\n": 5,
	} {
		if got, err := parentOfStat([]byte(stat)); err != nil || got != want {
			t.Errorf("parentOfStat(%q) = %d, %v", stat, got, err)
		}
	}
	for _, bad := range []string{"", "1234 zsh S 1", "1 (x)"} {
		if _, err := parentOfStat([]byte(bad)); err == nil {
			t.Errorf("parentOfStat(%q) read a parent", bad)
		}
	}
}

func TestShellSplitConfig(t *testing.T) {
	for value, ok := range map[string]bool{"off": true, "auto": true, "on": false, "": false, "Auto": false} {
		v := value
		err := shellConfig{Split: &v}.check()
		if (err == nil) != ok || !ok && !strings.Contains(err.Error(), "shell.split") {
			t.Errorf("split = %q: %v", value, err)
		}
	}
	auto, off := "auto", "off"
	if (shellConfig{}).splitAuto() || (shellConfig{Split: &off}).splitAuto() || !(shellConfig{Split: &auto}).splitAuto() {
		t.Error("splitAuto")
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[shell]\nsplit = \"auto\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfig(path)
	if err != nil || !cfg.Shell.splitAuto() {
		t.Errorf("read %+v, %v", cfg.Shell, err)
	}
}

// withMux gives m a multiplexer probe of f.
func withMux(m model, f *fakeMux) model {
	m.mux = newMuxCache(f.probe())
	return m
}

// doAction runs the action called name as the palette does, and its command to the end.
func doAction(t *testing.T, m model, name string) model {
	t.Helper()
	i := slices.IndexFunc(m.actions, func(a action) bool { return a.name == name })
	if i < 0 {
		t.Fatalf("no action %s", name)
	}
	cmd := m.actions[i].do(&m)
	if cmd == nil {
		return m
	}
	return sendDropping(t, m, cmd(), keepToasts)
}

func autoSplit(m model) model {
	auto := "auto"
	m.cfg.Shell.Split = &auto
	return m
}

func TestShellSplitInTmux(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SHELL", "/bin/zsh")
	calls := stubExec(t, nil)
	f := inTmux()
	m := withMux(newTestModel(t, dir, dir), f)
	m.shellLevel = 1 // Not raised in a split: removed
	m = doAction(t, m, "shell_split")
	want := []string{"tmux", "split-window", "-t", "%3", "-c", "/", "--",
		"/usr/bin/env", "-C", dir, "-u", "OLDPWD", "-u", "CDPATH", "-u", "TWIN_SHELL_LEVEL", "--", "PWD=" + dir, "PATH=" + defaultPATH, "/bin/zsh"}
	if s := f.splits(); len(s) != 1 || !slices.Equal(s[0], want) {
		t.Fatalf("split %q\nwant %q", s, want)
	}
	if len(*calls) != 0 {
		t.Errorf("also ran in Twin's terminal: %+v", *calls)
	}
	if !strings.Contains(m.notice, "Shell runs in a new tmux pane") || len(m.errLog) > 0 {
		t.Errorf("notice %q, log %+v", m.notice, m.errLog)
	}
}

func TestEditSplitInZellij(t *testing.T) {
	dir := t.TempDir()
	name := `-rf $(touch pwned) a'b`
	writeFiles(t, dir, "x", name)
	setEditor(t, "", "nvim -p")
	calls := stubExec(t, nil)
	f := inZellij()
	m := withMux(cursorTo(t, newTestModel(t, dir, dir), name), f)
	m = doAction(t, m, "edit_split")
	path := filepath.Join(dir, name)
	want := []string{"zellij", "run", "--name", "Twin: Edit", "--cwd", "/", "--",
		"/usr/bin/env", "-C", dir, "-u", "OLDPWD", "-u", "CDPATH", "-u", "TWIN_SHELL_LEVEL", "--", "PWD=" + dir, "PATH=" + defaultPATH, "/usr/bin/nvim", "-p", path}
	if s := f.splits(); len(s) != 1 || !slices.Equal(s[0], want) {
		t.Fatalf("split %q\nwant %q", s, want)
	}
	if len(*calls) != 0 || len(m.errLog) > 0 || !strings.Contains(m.notice, "zellij") {
		t.Errorf("ran %+v, log %+v, notice %q", *calls, m.errLog, m.notice)
	}
	if _, err := os.Stat(filepath.Join(dir, "pwned")); err == nil {
		t.Error("the name ran as a command")
	}
}

// With no multiplexer, the actions refuse and say why; nothing runs anywhere.
func TestSplitActionsRefuseWithoutAMultiplexer(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	calls := stubExec(t, nil)
	for _, action := range []string{"shell_split", "edit_split"} {
		f := inTmux()
		f.env = nil
		m := withMux(cursorTo(t, newTestModel(t, dir, dir), "a"), f)
		m = doAction(t, m, action)
		if len(f.splits()) != 0 || len(*calls) != 0 {
			t.Errorf("%s ran %q / %+v", action, f.splits(), *calls)
		}
		if !logHas(m, "no tmux or zellij pane to split: neither $TMUX nor $ZELLIJ is set") {
			t.Errorf("%s: log %+v", action, m.errLog)
		}
	}
}

// [shell] split = "auto": Ctrl+O and F4 split when there is a multiplexer, and run in
// Twin's terminal as before when there is none or the split cannot take the arguments.
func TestAutoSplit(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b;")
	t.Setenv("SHELL", "/bin/sh")
	setEditor(t, "", "vi")
	calls := stubExec(t, nil)

	f := inTmux()
	m := autoSplit(withMux(cursorTo(t, newTestModel(t, dir, dir), "a"), f))
	m = sendDropping(t, m, shellKey, keepToasts)
	m = sendDropping(t, m, editKey, keepToasts)
	if len(f.splits()) != 2 || len(*calls) != 0 || len(m.errLog) > 0 {
		t.Fatalf("split %q, ran %+v, log %+v", f.splits(), *calls, m.errLog)
	}

	// A name tmux would cut: F4 runs in Twin's terminal. edit_split refuses.
	m = cursorTo(t, m, "b;")
	m = sendDropping(t, m, editKey, keepToasts)
	if len(f.splits()) != 2 || len(*calls) != 1 || !strings.HasSuffix((*calls)[0].args[1], "b;") {
		t.Errorf("split %q, ran %+v", f.splits(), *calls)
	}
	m = doAction(t, m, "edit_split")
	if len(f.splits()) != 2 || len(*calls) != 1 || !logHas(m, `ends in ";"`) {
		t.Errorf("edit_split: split %q, ran %+v, log %+v", f.splits(), *calls, m.errLog)
	}

	// No multiplexer: as before.
	none := inTmux()
	none.env = nil
	m = autoSplit(withMux(cursorTo(t, newTestModel(t, dir, dir), "a"), none))
	m = sendDropping(t, m, shellKey, keepToasts)
	m = sendDropping(t, m, editKey, keepToasts)
	if len(none.splits()) != 0 || len(*calls) != 3 || len(m.errLog) > 0 {
		t.Errorf("split %q, ran %+v, log %+v", none.splits(), *calls, m.errLog)
	}

	// split = "off" never asks.
	off := inTmux()
	m = withMux(cursorTo(t, newTestModel(t, dir, dir), "a"), off)
	m = sendDropping(t, m, shellKey, keepToasts)
	if len(off.runs) != 0 || len(*calls) != 4 {
		t.Errorf("off: ran %q, %+v", off.runs, *calls)
	}
}

// A split that fails is reported, and the program does not run in Twin's terminal.
func TestSplitFailureIsReported(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SHELL", "/bin/sh")
	calls := stubExec(t, nil)
	f := inTmux()
	f.failRun = errors.New("tmux: exit status 1: no space for new pane")
	m := autoSplit(withMux(newTestModel(t, dir, dir), f))
	m = sendDropping(t, m, shellKey, keepToasts)
	if len(*calls) != 0 || !logHas(m, "no space for new pane") || !strings.Contains(m.toast, "Shell") {
		t.Errorf("ran %+v, log %+v, toast %q", *calls, m.errLog, m.toast)
	}
}

// The checks of Ctrl+O and F4 come first: a folder or a file replaced since it was listed
// is refused, a split or not.
func TestSplitKeepsTheChecks(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "work")
	mkdirs(t, base, "work")
	writeFiles(t, dir, "x", "a")
	calls := stubExec(t, nil)
	f := inTmux()
	m := withMux(cursorTo(t, newTestModel(t, dir, base), "a"), f)

	shell := m.shellSplit()
	edit := m.editSplit()
	if err := os.Rename(dir, filepath.Join(base, "old")); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, base, "work")
	writeFiles(t, dir, "y", "a")
	for name, cmd := range map[string]func() any{"shell": func() any { return shell() }, "edit": func() any { return edit() }} {
		msg, ok := cmd().(programExitedMsg)
		if !ok || msg.err == nil || msg.ran {
			t.Errorf("%s: %#v", name, msg)
		}
	}
	if len(f.splits()) != 0 || len(*calls) != 0 {
		t.Errorf("split %q, ran %+v", f.splits(), *calls)
	}

	// A folder is never edited; the trash and other sources are refused as by F4.
	mkdirs(t, dir, "sub")
	m = cursorTo(t, send(t, m, ctrlR), "sub")
	m = doAction(t, m, "edit_split")
	if len(f.splits()) != 0 {
		t.Errorf("split %q", f.splits())
	}
}

// The trash pane's shell runs in the folder the pane came from, in the split too.
func TestShellSplitInTheTrash(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	t.Setenv("SHELL", "/bin/sh")
	stubExec(t, nil)
	f := inTmux()
	m := withMux(load(t, newTestModel(t, dir, other), false, trashSource{}, trashRoot), f)
	m = doAction(t, m, "shell_split")
	if s := f.splits(); len(s) != 1 || s[0][9] != dir || !slices.Contains(s[0], "PWD="+dir) {
		t.Fatalf("split %q, want in %s", s, dir)
	}
	if !strings.Contains(m.notice, "the folder the pane came from") {
		t.Errorf("notice %q", m.notice)
	}
}

// realTmuxEnv returns the env that takes -C, skipping the test without one, or failing it
// in CI (TWIN_TMUX_REQUIRED).
func realTmuxEnv(t *testing.T) string {
	t.Helper()
	envPath, err := exec.LookPath("env")
	if err == nil {
		err = exec.Command(envPath, "-C", "/", "true").Run()
	}
	if err != nil {
		skipOrFail(t, fmt.Sprintf("no env -C: %v", err))
	}
	return envPath
}

// skipOrFail skips the test, or fails it when CI asks for the real tmux tests to run.
func skipOrFail(t *testing.T, why string) {
	t.Helper()
	if os.Getenv("TWIN_TMUX_REQUIRED") == "1" {
		t.Fatal(why)
	}
	t.Skip(why)
}

// A real tmux server, on a socket of the test's own: the split runs the program with its
// arguments as they are, in the folder, with PWD and without OLDPWD or TWIN_SHELL_LEVEL.
// The folder's name holds what tmux formats would expand.
func TestRealTmuxSplit(t *testing.T) {
	envPath := realTmuxEnv(t)
	base := t.TempDir()
	dir := filepath.Join(base, "C#[old]#(touch pwned)#{pane_id}x")
	mkdirs(t, base, filepath.Base(dir))
	fifo := filepath.Join(base, "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	sock, pane := tmuxServer(t, base)
	// The client finds the server through $TMUX, as in a real pane.
	t.Setenv("TMUX", sock+",0,0")
	t.Setenv(shellLevelVar, "3") // The server's environment: removed in the split

	script := `{ pwd; printf '<%s>\n' "$@"; printf 'level=%s pwd=%s oldpwd=%s\n' "${TWIN_SHELL_LEVEL-unset}" "$PWD" "${OLDPWD-unset}"; } > "$0"`
	program, err := envWrapped(envPath, dir, absolutePATH(os.Getenv("PATH")), []string{"/bin/sh", "-c", script, fifo, "$(touch pwned)", "a b", "", "-x", "#{pane_id}", "x;y"})
	if err != nil {
		t.Fatal(err)
	}
	argv, err := splitArgv(multiplexer{kind: muxTmux, pane: pane}, "t", program)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), muxTimeout)
	defer cancel()
	if _, err := runMuxProgram(ctx, argv); err != nil {
		t.Fatal(err)
	}
	text := readFIFO(t, fifo)
	want := fmt.Sprintf("%s\n<$(touch pwned)>\n<a b>\n<>\n<-x>\n<#{pane_id}>\n<x;y>\nlevel=unset pwd=%s oldpwd=unset\n", dir, dir)
	if text != want {
		t.Errorf("the split wrote\n%s\nwant\n%s", text, want)
	}
	for _, d := range []string{base, dir} {
		if _, err := os.Stat(filepath.Join(d, "pwned")); err == nil {
			t.Errorf("a name ran as a command in %s", d)
		}
	}
}

// A folder gone between Twin's check and the split: env fails and runs nothing; the
// program never starts in / or $HOME instead.
func TestRealTmuxSplitFolderGone(t *testing.T) {
	envPath := realTmuxEnv(t)
	base := t.TempDir()
	dir := filepath.Join(base, "gone")
	sock, pane := tmuxServer(t, base)
	t.Setenv("TMUX", sock+",0,0")
	tmux := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("tmux", append([]string{"-S", sock}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("tmux %q: %v: %s", args, err, out)
		}
	}
	// The pane stays when its program ends, and its end signals the channel "died".
	tmux("set-option", "-g", "remain-on-exit", "on")
	tmux("set-hook", "-g", "pane-died", "wait-for -S died")

	marker := filepath.Join(base, "ran")
	program, err := envWrapped(envPath, dir, absolutePATH(os.Getenv("PATH")), []string{"/bin/sh", "-c", `pwd > "$0"`, marker})
	if err != nil {
		t.Fatal(err)
	}
	argv, err := splitArgv(multiplexer{kind: muxTmux, pane: pane}, "t", program)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*muxTimeout)
	defer cancel()
	if _, err := runMuxProgram(ctx, argv); err != nil {
		t.Fatal(err)
	}
	if _, err := runMuxProgram(ctx, []string{"tmux", "-S", sock, "wait-for", "died"}); err != nil {
		t.Fatalf("the split's program did not end: %v", err)
	}
	if _, err := os.Stat(marker); err == nil {
		b, _ := os.ReadFile(marker)
		t.Errorf("the program ran, in %q", b)
	}
}

// muxReportEnv names the file a test binary re-executed in a tmux pane writes what
// detection found to (see TestMain).
const muxReportEnv = "TWIN_TEST_MUX_REPORT"

// reportMux writes what the real detection finds to path: "kind pane why".
func reportMux(path string) int {
	found := detectMultiplexer(context.Background(), realMuxProbe())
	if err := os.WriteFile(path, []byte(fmt.Sprintf("%v %s %s", found.kind, found.pane, found.why)), 0o600); err != nil {
		return 1
	}
	return 0
}

// tmuxServer starts a tmux server on a socket of the test's own, running argv in its
// first pane, and returns the socket and that pane's id. It skips without tmux 3.0 (fails
// in CI).
func tmuxServer(t *testing.T, base string, argv ...string) (sock, pane string) {
	t.Helper()
	tmux, err := exec.LookPath("tmux")
	if err != nil {
		skipOrFail(t, "no tmux")
	}
	out, err := exec.Command(tmux, "-V").Output()
	if err != nil || !tmuxNewEnough(strings.TrimSpace(string(out))) {
		skipOrFail(t, fmt.Sprintf("tmux %q: %v", out, err))
	}
	sock = filepath.Join(base, "sock")
	if len(sock) > 100 { // A socket's path is at most 107 bytes
		t.Skipf("socket path too long: %s", sock)
	}
	args := append([]string{"-S", sock, "-f", "/dev/null", "new-session", "-d", "-x", "80", "-y", "24", "-P", "-F", "#{pane_id}"}, argv...)
	out, err = exec.Command(tmux, args...).CombinedOutput()
	if err != nil {
		t.Fatalf("tmux %q: %v: %s", args, err, out)
	}
	t.Cleanup(func() { _ = exec.Command(tmux, "-S", sock, "kill-server").Run() })
	return sock, strings.TrimSpace(string(out))
}

// readFIFO reads what a program writes to the FIFO at path, and fails the test if
// nothing comes within 10 seconds.
func readFIFO(t *testing.T, path string) string {
	t.Helper()
	got := make(chan []byte, 1)
	go func() {
		b, _ := os.ReadFile(path) // Open blocks until the other end opens to write
		got <- b
	}()
	select {
	case b := <-got:
		return string(b)
	case <-time.After(10 * time.Second):
		// Opening the other end lets the reader go.
		if fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
			_ = unix.Close(fd)
		}
		<-got
		t.Fatal("nothing came through the FIFO")
		return ""
	}
}

// The real detection, in a real tmux pane: the test binary runs in the pane and finds it.
// Outside the pane, with its $TMUX and $TMUX_PANE, it finds nothing.
func TestRealTmuxDetection(t *testing.T) {
	envPath := realTmuxEnv(t)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	fifo := filepath.Join(base, "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	sock, pane := tmuxServer(t, base, envPath, muxReportEnv+"="+fifo, exe)
	if got, want := readFIFO(t, fifo), "tmux "+pane+" "; got != want {
		t.Errorf("in the pane: found %q, want %q", got, want)
	}

	t.Setenv("TMUX", sock+",0,0")
	t.Setenv("TMUX_PANE", pane)
	t.Setenv("ZELLIJ", "")
	if got := detectMultiplexer(context.Background(), realMuxProbe()); got.kind != muxNone || got.why == "" {
		t.Errorf("outside the pane: found %+v", got)
	}
}

// A folder Twin cannot enter is refused before any split, with the reason; with "auto"
// the program goes to Twin's terminal, which reports the same.
func TestSplitRefusesAFolderItCannotEnter(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root enters any folder")
	}
	base := t.TempDir()
	dir := filepath.Join(base, "locked")
	mkdirs(t, base, "locked")
	if err := os.Chmod(dir, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	f := inTmux()
	sp := splitPlan{how: splitAlways, mux: newMuxCache(f.probe())}
	msg, ok := sp.start(shellAction, shellAction, []string{"/bin/sh"}, dir, "")
	done, isDone := msg.(splitStartedMsg)
	if !ok || !isDone || done.err == nil || !strings.Contains(done.err.Error(), "cannot enter "+dir) {
		t.Errorf("%v %#v", ok, msg)
	}
	sp.how = splitIfFound
	if _, ok := sp.start(shellAction, shellAction, []string{"/bin/sh"}, dir, ""); ok {
		t.Error("auto split a folder it cannot enter")
	}
	if len(f.splits()) != 0 {
		t.Errorf("split %q", f.splits())
	}
}

// A split never finds its program, nor lets it find one, in the folder it runs in: the
// program is looked for over PATH's absolute entries, given by its absolute path, and run
// with that PATH, whatever the multiplexer's is.
func TestSplitPATH(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("SHELL", "/bin/zsh")
	stubExec(t, nil)
	f := inTmux()
	f.env["PATH"] = ":/usr/bin:.:bin:~/bin:/bin:"
	m := withMux(newTestModel(t, dir, dir), f)
	doAction(t, m, "shell_split")
	if s := f.splits(); len(s) != 1 || !slices.Contains(s[0], "PATH=/usr/bin:/bin") || s[0][len(s[0])-1] != "/bin/zsh" {
		t.Fatalf("split %q", s)
	}

	// absoluteLookPath: a program planted in the working folder is not found through "."
	// or an empty entry; one in an absolute entry is.
	planted, bin := t.TempDir(), t.TempDir()
	for _, d := range []string{planted, bin} {
		writeFiles(t, d, "#!/bin/sh\n", "twin-prog")
		if err := os.Chmod(filepath.Join(d, "twin-prog"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(planted)
	t.Setenv("PATH", ".::bin")
	if got, err := absoluteLookPath("twin-prog"); err == nil {
		t.Errorf("found %s", got)
	}
	if _, err := absoluteLookPath("./twin-prog"); err == nil {
		t.Error("a relative path was taken")
	}
	t.Setenv("PATH", ".:"+bin)
	if got, err := absoluteLookPath("twin-prog"); err != nil || got != filepath.Join(bin, "twin-prog") {
		t.Errorf("%s, %v", got, err)
	}
}

// A real tmux server whose PATH searches the folder ("." and an empty entry): the split's
// program runs with Twin's absolute PATH, and a program planted in the folder never runs.
func TestRealTmuxSplitPATH(t *testing.T) {
	envPath := realTmuxEnv(t)
	base := t.TempDir()
	dir := filepath.Join(base, "work")
	mkdirs(t, base, "work")
	marker := filepath.Join(base, "planted-ran")
	writeFiles(t, dir, "#!/bin/sh\ntouch "+marker+"\n", "twin-planted")
	if err := os.Chmod(filepath.Join(dir, "twin-planted"), 0o755); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(base, "fifo")
	if err := unix.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	twinPATH := os.Getenv("PATH")
	t.Setenv("PATH", ".::"+twinPATH) // The server's
	sock, pane := tmuxServer(t, base)
	t.Setenv("TMUX", sock+",0,0")
	t.Setenv("PATH", twinPATH+":") // Twin's, with an empty entry

	script := `twin-planted 2>/dev/null; printf %s "$PATH" > "$0"`
	program, err := envWrapped(envPath, dir, absolutePATH(os.Getenv("PATH")), []string{"/bin/sh", "-c", script, fifo})
	if err != nil {
		t.Fatal(err)
	}
	argv, err := splitArgv(multiplexer{kind: muxTmux, pane: pane}, "t", program)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), muxTimeout)
	defer cancel()
	if _, err := runMuxProgram(ctx, argv); err != nil {
		t.Fatal(err)
	}
	if got := readFIFO(t, fifo); got != absolutePATH(twinPATH) {
		t.Errorf("PATH in the split %q, want %q", got, absolutePATH(twinPATH))
	}
	if _, err := os.Stat(marker); err == nil {
		t.Error("the program planted in the folder ran")
	}
}
