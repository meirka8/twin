package main

import (
	"bytes"
	"errors"
	"flag"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseArgs(t *testing.T) {
	noEnv := func(string) string { return "" }
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		args   []string
		env    string
		want   cliOptions
		errHas string
	}{
		{name: "nothing"},
		{name: "version", args: []string{"--version"}, want: cliOptions{version: true}},
		{name: "one dash", args: []string{"-version"}, want: cliOptions{version: true}},
		{name: "shell init", args: []string{"--shell-init", "zsh"}, want: cliOptions{shellInit: "zsh", script: shellInitSh}},
		{name: "shell init =", args: []string{"--shell-init=fish"}, want: cliOptions{shellInit: "fish", script: shellInitFish}},
		{name: "unknown shell", args: []string{"--shell-init", "tcsh"}, errHas: "unknown shell"},
		{name: "cwd file", args: []string{"--cwd-file", "/tmp/x"}, want: cliOptions{cwdFile: "/tmp/x"}},
		{name: "relative cwd file", args: []string{"--cwd-file", "x"}, want: cliOptions{cwdFile: filepath.Join(wd, "x")}},
		{name: "from the environment", env: "/tmp/e", want: cliOptions{cwdFile: "/tmp/e"}},
		{name: "relative in the environment", env: "cwd", errHas: "absolute"},
		{name: "relative flag over a relative environment", args: []string{"--cwd-file", "x"}, env: "cwd", want: cliOptions{cwdFile: filepath.Join(wd, "x")}},
		{name: "flag over environment", args: []string{"--cwd-file=/tmp/f"}, env: "/tmp/e", want: cliOptions{cwdFile: "/tmp/f"}},
		{name: "unknown flag", args: []string{"--bogus"}, errHas: "bogus"},
		{name: "stray argument", args: []string{"somewhere"}, errHas: "unexpected argument"},
		{name: "missing value", args: []string{"--cwd-file"}, errHas: "cwd-file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getenv := noEnv
			if tt.env != "" {
				getenv = func(k string) string {
					if k == cwdFileEnv {
						return tt.env
					}
					return ""
				}
			}
			got, err := parseArgs(tt.args, getenv)
			if tt.errHas != "" {
				if err == nil || !strings.Contains(err.Error(), tt.errHas) {
					t.Fatalf("error %v, want one about %q", err, tt.errHas)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got != tt.want {
				t.Fatalf("got %+v, want %+v", got, tt.want)
			}
		})
	}
	if _, err := parseArgs([]string{"--help"}, noEnv); !errors.Is(err, flag.ErrHelp) {
		t.Fatalf("--help: %v", err)
	}
}

func TestShellInitIsConstant(t *testing.T) {
	for _, sh := range []string{"bash", "zsh", "fish"} {
		s, err := shellInit(sh)
		if err != nil {
			t.Fatal(err)
		}
		// Never eval what Twin wrote; always the real twin, the file removed, the directory
		// quoted (fish: no "--", which cd wrappers such as zoxide's do not take).
		cd := `builtin cd '--' "$__tw_d"`
		if sh == "fish" {
			cd = "\n        cd \"$__tw_d\"\n"
		}
		for _, want := range []string{"command twin-fm '--cwd-file' \"$__tw_f\"", "command rm '-f' '--' \"$__tw_f\"", cd} {
			if !strings.Contains(s, want) {
				t.Errorf("%s: no %q", sh, want)
			}
		}
		if strings.Contains(s, "eval") {
			t.Errorf("%s: the script evaluates something", sh)
		}
	}
}

// stubTwin is a twin that checks it got --cwd-file and a file mktemp made, records its other
// arguments (NUL-terminated) and the file's path, writes the bytes of $STUB_DIR_FILE into the
// cwd file and exits with 7.
const stubTwin = `#!/bin/sh
[ "$1" = --cwd-file ] || exit 99
f=$2
shift 2
[ -f "$f" ] && [ ! -s "$f" ] || exit 98
printf '%s' "$f" > "$STUB_OUT/cwdfile"
: > "$STUB_OUT/args"
for a in "$@"; do printf '%s\0' "$a" >> "$STUB_OUT/args"; done
cat -- "$STUB_DIR_FILE" > "$f"
exit 7
`

// shellRun is how a test runs tw in one shell: argv makes the command line of a script, whose
// arguments are tw's; plain runs tw as an rc file would set it up, and hostile after the user
// defined functions and aliases (zsh global ones too) for every name tw uses, under errexit.
type shellRun struct {
	name           string
	argv           func(script string, args []string) []string
	plain, hostile string
}

// twTail runs tw and records its status and the directory after it, in bash and zsh.
const twTail = `
s=0
tw "$@" || s=$?
builtin printf '%s' "$s" > "$STUB_OUT/status"
builtin printf '%s' "$PWD" > "$STUB_OUT/pwd"
`

// twPlainScript is the plain script of bash and zsh.
const twPlainScript = `eval "$(command cat '--' "$INIT")"
builtin cd '--' "$START" || exit 90
` + twTail

// twHostileFuncs are the user's functions and aliases in bash and zsh, set before tw is.
const twHostileFuncs = `set -e
printf() { builtin echo /etc; }
test() { return 0; }
cat() { builtin echo /etc; }
rm() { return 0; }
mktemp() { builtin echo /etc/passwd; }
cd() { builtin cd /; }
twin() { return 0; }
true() { return 1; }
`

// twHostileAliases are aliases for every name tw uses.
const twHostileAliases = `alias tw=false printf=false cat=false rm=false mktemp=false cd=false test=false true=false
`

// twHostileEnd sets tw up and goes to the start, after the user's own definitions.
const twHostileEnd = `eval "$(command cat '--' "$INIT")"
unalias tw
builtin cd '--' "$START" || exit 90
` + twTail

var shellRuns = []shellRun{
	{
		name: "bash",
		argv: func(script string, args []string) []string {
			return append([]string{"bash", "--noprofile", "--norc", "-c", script, "bash"}, args...)
		},
		plain:   twPlainScript,
		hostile: twHostileFuncs + "shopt -s expand_aliases\n" + twHostileAliases + twHostileEnd,
	},
	{
		name: "zsh",
		argv: func(script string, args []string) []string {
			return append([]string{"zsh", "-f", "-c", script, "zsh"}, args...)
		},
		plain: twPlainScript,
		hostile: twHostileFuncs + twHostileAliases +
			"alias -g -- f=/etc d=/etc s=/etc x=/etc --=/etc -f=/etc -d=/etc --cwd-file=/etc __tw_f=/etc __tw_d=/etc\n" +
			twHostileEnd,
	},
	{
		name: "fish",
		argv: func(script string, args []string) []string {
			return append([]string{"fish", "--no-config", "-c", script}, args...)
		},
		plain: `source $INIT
builtin cd $START; or exit 90
tw $argv
set -l s $status
builtin printf '%s' $s > $STUB_OUT/status
builtin printf '%s' $PWD > $STUB_OUT/pwd
`,
		hostile: `function printf; echo /etc; end
function cat; echo /etc; end
function rm; end
function mktemp; echo /etc/passwd; end
function twin; end
function cd --description 'A wrapper like that of zoxide: one argument, no options'
    if builtin test (count $argv) -ne 1; or string match -q -- '-*' $argv[1]
        return 1
    end
    builtin cd $argv[1]
end
function tw; end
source $INIT
builtin cd $START; or exit 90
tw $argv
set -l s $status
builtin printf '%s' $s > $STUB_OUT/status
builtin printf '%s' $PWD > $STUB_OUT/pwd
`,
	},
}

// The tw function of each shell installed changes to the directory Twin wrote, whatever its
// name, and runs nothing from it. CI installs every shell (TWIN_SHELLS_REQUIRED=1).
func TestShellInitChangesDirectory(t *testing.T) {
	for _, sh := range shellRuns {
		t.Run(sh.name, func(t *testing.T) {
			if _, err := exec.LookPath(sh.name); err != nil {
				if os.Getenv("TWIN_SHELLS_REQUIRED") == "1" {
					t.Fatalf("%s is not installed", sh.name)
				}
				t.Skipf("%s is not installed", sh.name)
			}
			testShellInit(t, sh)
		})
	}
}

func testShellInit(t *testing.T, sh shellRun) {
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stubDir := filepath.Join(base, "bin")
	home := filepath.Join(base, "home")
	tmp := filepath.Join(base, "tmp")
	out := filepath.Join(base, "out")
	start := filepath.Join(base, "start")
	dirs := filepath.Join(base, "dirs")
	for _, d := range []string{stubDir, home, tmp, out, start, dirs} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(start, "plain"), 0o700); err != nil { // So a relative "plain" would lead somewhere
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stubDir, "twin-fm"), []byte(stubTwin), 0o700); err != nil {
		t.Fatal(err)
	}
	script, err := shellInit(sh.name)
	if err != nil {
		t.Fatal(err)
	}
	initFile := filepath.Join(base, "init")
	if err := os.WriteFile(initFile, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	dirFile := filepath.Join(base, "dirfile")
	env := []string{
		"PATH=" + stubDir + ":/usr/local/bin:/usr/bin:/bin",
		"HOME=" + home, "TMPDIR=" + tmp, "LANG=C.UTF-8",
		"XDG_CONFIG_HOME=" + filepath.Join(home, ".config"),
		"XDG_DATA_HOME=" + filepath.Join(home, ".local/share"),
		"XDG_CACHE_HOME=" + filepath.Join(home, ".cache"),
		"INIT=" + initFile, "START=" + start, "STUB_OUT=" + out, "STUB_DIR_FILE=" + dirFile,
	}
	args := []string{"a b", "-x", "$(touch PWNED)", ""}

	// run makes tw read content as the directory in script, and returns the shell's
	// directory at the end.
	run := func(t *testing.T, script, content string) string {
		t.Helper()
		if err := os.WriteFile(dirFile, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		argv := sh.argv(script, args)
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Env, cmd.Dir = env, base
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s: %v\n%s", sh.name, err, stderr.String())
		}
		if got := readFile(t, filepath.Join(out, "status")); got != "7" {
			t.Fatalf("tw returned %q, want Twin's 7; stderr: %s", got, stderr.String())
		}
		if got := readFile(t, filepath.Join(out, "args")); got != strings.Join(args, "\x00")+"\x00" {
			t.Fatalf("Twin got the arguments %q", got)
		}
		cwdFile := readFile(t, filepath.Join(out, "cwdfile"))
		if !strings.HasPrefix(cwdFile, tmp+"/") {
			t.Fatalf("cwd file %q not in TMPDIR", cwdFile)
		}
		if left, err := os.ReadDir(tmp); err != nil || len(left) != 0 {
			t.Fatalf("temporary files left behind: %v %v", left, err)
		}
		assertNoPWNED(t, base)
		return readFile(t, filepath.Join(out, "pwd"))
	}

	names := []string{
		"plain",
		"with space  and\ttab",
		"trail\n",
		"\n\nlead",
		"$(touch PWNED)",
		"`touch PWNED`",
		"; touch PWNED; '\"",
		"-rf",
		"-",
		"~",
		"*",
		"\x1b]0;title\a",
		"\xff\xfe non-UTF-8",
	}
	for _, name := range names {
		dir := filepath.Join(dirs, name)
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if got := run(t, sh.plain, dir); got != dir {
			t.Errorf("%q: ended in %q", name, got)
		}
		if got := run(t, sh.hostile, dir); got != dir {
			t.Errorf("%q, with the user's functions and aliases: ended in %q", name, got)
		}
	}
	// Nothing to change to: the shell stays where it was.
	for _, content := range []string{"", "plain", "./plain", "../dirs/plain", filepath.Join(dirs, "missing"), filepath.Join(base, "init")} {
		for _, script := range []string{sh.plain, sh.hostile} {
			if got := run(t, script, content); got != start {
				t.Errorf("%q: ended in %q, want %q", content, got, start)
			}
		}
	}
}

// assertNoPWNED fails if a command hidden in a name ran: it would have made PWNED.
func assertNoPWNED(t *testing.T, base string) {
	t.Helper()
	err := filepath.WalkDir(base, func(p string, _ fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if filepath.Base(p) == "PWNED" {
			t.Fatalf("a name ran a command: %s", p)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}
