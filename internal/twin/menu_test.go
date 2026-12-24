package twin

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "charm.land/bubbletea/v2"
)

var menuKey = press(tea.KeyF2)

// menuCall splits the argv of a menu command into the command and its values.
func menuCall(args []string) (command string, values []string) {
	if len(args) > 4 && args[2] == menuPauseScript {
		return args[4], args[5:]
	}
	return args[2], args[4:]
}

// The hostile values the shell is given in these tests.
var (
	pwnedName  = "$(touch PWNED1)"
	pwnedIndex = "a[$(touch PWNED2)]"
	pwnedGroup = "GROUPS[$(touch PWNED3)]"
)

// runMenuSh expands cmd for ctx and runs it in a real /bin/sh, with or without the pause
// script, in dir, and returns its output; ok is false when cmd is refused.
func runMenuSh(t *testing.T, cmd string, ctx menuContext, pause bool) (out string, ok bool) {
	t.Helper()
	parts, err := parseMenuCommand(cmd)
	if err != nil {
		return "", false
	}
	command, values, err := expandMenuCommand(parts, ctx)
	if err != nil {
		t.Fatalf("expand %q: %v", cmd, err)
	}
	argv := menuArgv(command, values, pause)
	c := exec.Command(argv[0], argv[1:]...)
	c.Dir = ctx.dir
	b, _ := c.Output() // A failing command is fine; what it made is what counts
	return string(b), true
}

// noPwned fails if any file of dir starts with PWNED.
func noPwned(t *testing.T, dir, what string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "PWNED") {
			t.Errorf("%s made %s", what, e.Name())
			_ = os.Remove(filepath.Join(dir, e.Name()))
		}
	}
}

// hostileContext is a menuContext on dir whose names are hostile.
func hostileContext(dir string) menuContext {
	return menuContext{
		dir: dir, otherDir: dir,
		cursor:    file{Name: pwnedIndex, Path: filepath.Join(dir, pwnedIndex)},
		hasCursor: true,
		targets: []file{
			{Name: pwnedName, Path: filepath.Join(dir, pwnedName)},
			{Name: pwnedIndex, Path: filepath.Join(dir, pwnedIndex)},
			{Name: pwnedGroup, Path: filepath.Join(dir, pwnedGroup)},
		},
	}
}

func TestMenuName(t *testing.T) {
	for _, in := range []string{"-rf", "+x", "host:path", "a-b", "$(touch pwned)", "sub", ""} {
		if got := menuName(in); got != "./"+in {
			t.Errorf("menuName(%q) = %q", in, got)
		}
	}
}

func TestExpandMenuCommand(t *testing.T) {
	ctx := menuContext{
		dir:       "/home/u/it's here",
		otherDir:  "/mnt/$(x)",
		cursor:    file{Name: "a b.txt", Path: "/home/u/it's here/a b.txt"},
		hasCursor: true,
		targets: []file{
			{Name: "a b.txt", Path: "/home/u/it's here/a b.txt"},
			{Name: "-rf", Path: "/home/u/it's here/-rf"},
			{Name: "$(touch pwned)", Path: "/home/u/it's here/$(touch pwned)"},
		},
	}
	names := []string{"./a b.txt", "./-rf", "./$(touch pwned)"}
	for _, tt := range []struct {
		cmd, want string
		values    []string
	}{
		{"echo %f", `echo "${1}"`, []string{"./a b.txt"}},
		{"echo %F", `echo "${1}"`, []string{"/home/u/it's here/a b.txt"}},
		{"rm %s", `rm "${1}" "${2}" "${3}"`, names},
		{"ls %S", `ls "${1}" "${2}" "${3}"`, []string{"/home/u/it's here/a b.txt", "/home/u/it's here/-rf", "/home/u/it's here/$(touch pwned)"}},
		{"cd %d && cp %f %D", `cd "${1}" && cp "${2}" "${3}"`, []string{"/home/u/it's here", "./a b.txt", "/mnt/$(x)"}},
		{"tar czf %f.tar.gz %s", `tar czf "${1}".tar.gz "${2}" "${3}" "${4}"`, append([]string{"./a b.txt"}, names...)},
		{"echo %%f 100%%", `echo %f 100%`, nil},
		{"date '+%%Y-%%m'", `date '+%Y-%m'`, nil},
		{"echo %f # it's 100%% done\necho %d", "echo \"${1}\" # it's 100% done\necho \"${2}\"", []string{"./a b.txt", "/home/u/it's here"}},
		{"echo \\$HOME %f", `echo \$HOME "${1}"`, []string{"./a b.txt"}},
		{`echo \\%f`, `echo \\"${1}"`, []string{"./a b.txt"}},
		{`grep -v '^$' %f; grep 'foo$' %f; grep "end$" %f`, `grep -v '^$' "${1}"; grep 'foo$' "${2}"; grep "end$" "${3}"`, []string{"./a b.txt", "./a b.txt", "./a b.txt"}},
		{"scp %f me@Pi: && rsync %f backup@Prod:/x", `scp "${1}" me@Pi: && rsync "${2}" backup@Prod:/x`, []string{"./a b.txt", "./a b.txt"}},
		{"[ -f %f ] && echo yes", `[ -f "${1}" ] && echo yes`, []string{"./a b.txt"}},
		{"cc --out=%f x.c", `cc --out="${1}" x.c`, []string{"./a b.txt"}},
		{`echo $(basename %F)`, `echo $(basename "${1}")`, []string{"/home/u/it's here/a b.txt"}},
		{"echo $(echo %f) `echo %f`", "echo $(echo \"${1}\") `echo \"${2}\"`", []string{"./a b.txt", "./a b.txt"}},
		// Without a placeholder, the command is the shell's business.
		{`echo "$(date '+%%Y')" ${HOME} $((1+1)) <<EOF`, `echo "$(date '+%Y')" ${HOME} $((1+1)) <<EOF`, nil},
	} {
		parts, err := parseMenuCommand(tt.cmd)
		if err != nil {
			t.Errorf("parseMenuCommand(%q): %v", tt.cmd, err)
			continue
		}
		got, values, err := expandMenuCommand(parts, ctx)
		if err != nil || got != tt.want || !slices.Equal(values, tt.values) {
			t.Errorf("expand %q = %q %q, %v; want %q %q", tt.cmd, got, values, err, tt.want, tt.values)
		}
	}

	parts, _ := parseMenuCommand("echo %f %s")
	if _, _, err := expandMenuCommand(parts, menuContext{dir: "/"}); err == nil {
		t.Error("a placeholder for the cursor entry expanded with none")
	}
	nul := ctx
	nul.cursor.Name = "a\x00b"
	if _, _, err := expandMenuCommand(parts, nul); err == nil || !strings.Contains(err.Error(), "NUL") {
		t.Errorf("a NUL byte: %v", err)
	}
}

// The values are arguments of their own, with or without the pause, never in the text.
func TestMenuArgv(t *testing.T) {
	values := []string{"$(touch pwned)", "x"}
	want := []string{"/bin/sh", "-c", `cp "${1}" "${2}"`, "twin-menu", "$(touch pwned)", "x"}
	if got := menuArgv(`cp "${1}" "${2}"`, values, false); !slices.Equal(got, want) {
		t.Errorf("no pause: %q, want %q", got, want)
	}
	if !strings.HasPrefix(menuPauseScript, "trap : INT; cmd=$1; shift; /bin/sh -c \"$cmd\" twin-menu \"$@\";") {
		t.Errorf("pause script %q", menuPauseScript)
	}
	want = []string{"/bin/sh", "-c", menuPauseScript, "twin-menu", `cp "${1}" "${2}"`, "$(touch pwned)", "x"}
	if got := menuArgv(`cp "${1}" "${2}"`, values, true); !slices.Equal(got, want) {
		t.Errorf("pause: %q, want %q", got, want)
	}

	// The real shell gives the command its values as they are, with and without the pause.
	dir := t.TempDir()
	ctx := hostileContext(dir)
	for _, pause := range []bool{false, true} {
		out, ok := runMenuSh(t, `printf '<%%s>' %f %s; printf '[%%s]' "$0" "$#"`, ctx, pause)
		want := fmt.Sprintf("<./%s><./%s><./%s><./%s>[twin-menu][4]", pwnedIndex, pwnedName, pwnedIndex, pwnedGroup)
		if !ok || !strings.HasPrefix(out, want) {
			t.Errorf("pause %v: %q, want %q", pause, out, want)
		}
	}
	noPwned(t, dir, "printf")
}

// A thousand names: each its own argument.
func TestMenuManyNames(t *testing.T) {
	dir := t.TempDir()
	ctx := menuContext{dir: dir}
	for i := range 1000 {
		name := fmt.Sprintf("%s %d", pwnedName, i)
		ctx.targets = append(ctx.targets, file{Name: name, Path: filepath.Join(dir, name)})
	}
	out, ok := runMenuSh(t, `printf '%%s\n' %s | wc -l; printf '%%s\n' %S | tail -n 1`, ctx, false)
	want := fmt.Sprintf("1000\n%s\n", ctx.targets[999].Path)
	if !ok || strings.TrimLeft(out, " ") != want {
		t.Errorf("%q, want %q", out, want)
	}
	noPwned(t, dir, "a thousand names")
}

// What the safety audits ran code with: each is refused, or runs in a real sh without
// running a name.
func TestMenuAuditCommandsNeverRunAName(t *testing.T) {
	dir := t.TempDir()
	ctx := hostileContext(dir)
	refused := []string{
		// Arithmetic reads a variable's text as an expression.
		"(( %f ))", "echo $(( %f ))", "$[%f]", "[[ %f -eq 0 ]]", "let %f", "let x=%f",
		"declare -i n=%f", "declare -i n; n=%f", "typeset -i n=%f", "f() { local -i n=%f; }; f",
		"a[%f]=1", "x=y[%f]", "echo ${a[%f]}", "n=%f; echo $((n))", "RANDOM=%f", "export n=%f", "readonly n=%f",
		"(\\( %f ))", "[\\[ %f -eq 0 ]]", "l\\et %f",
		// Reading a value as code or a variable's name.
		"eval echo %f", "e\\val echo %f", "\"eval\" echo %f", "'eval' echo %f", "e=eval; $e echo %f",
		"alias x=eval\nx echo %f", "trap %f EXIT", "[ -v %f ]", "test -v %f", "printf -v %f x", "printf -v x %f",
		"read %f", "read -r x %f",
		// A backslash and a newline join lines and hide what is after.
		"cat <\\\n<EOF\n%f\nEOF", "ev\\\nal echo %f", "echo $\\\n%f",
		// Quotes and comments.
		"echo \\# '%f'", "echo '%f'", `echo "%f"`, "echo %f # %f", `echo $%f`, `echo \%f`,
		`echo $'a\' %f #'`, `echo $"%f"`, `echo "${x:-'}"'}" %f #'`, `echo "$(basename %F)"`,
		// Arithmetic, indirection and names inside ${...}; unset and compgen read a name.
		"echo ${x:%f}", "echo ${x:0:%f}", "echo ${*:%f}", "echo ${%f}", "echo ${x#%f}", "echo \"${x:-%f}\"",
		"echo ${x:-%f}", "printf -v%f x", "unset %f", "unset -v %f", "compgen -W %f", "echo %f ${!1}", "echo %f ${1@P}",
		"echo %F ${!x}",
		// A here-document's body takes "${1}" as text when its word is quoted.
		"cat <<EOF\n%f\nEOF", "cat <<'EOF'\n%f\nEOF", "cat <<< %f",
		// Backquotes around a refused word.
		"`eval echo %f`", "echo `read`; echo %f", "x=`printf -v y z` %f",
	}
	for _, cmd := range refused {
		if _, err := parseMenuCommand(cmd); err == nil {
			t.Errorf("%q was taken", cmd)
		}
		runMenuSh(t, cmd, ctx, false) // Refused: runs nothing
		noPwned(t, dir, cmd)
	}
	// Taken: the names stay values, whatever reads them.
	for _, cmd := range []string{
		`echo "$(case a in a) echo ";%f;" ;; esac)"`,
		`echo "$(case x in x) echo " %f " ;; esac)"`,
		"echo $(echo %f) `echo %f` ${x:-y} %f",
		"for f in %s; do echo $f; done", "for f in %s; do echo \"$f\"; done",
		"case %f in *) echo %f ;; esac",
		"test %f -eq 1; [ %f -eq 1 ]; printf %%d %f",
		"echo %f | xargs echo", "cp -v %f %D/x",
	} {
		if _, ok := runMenuSh(t, cmd, ctx, false); !ok {
			_, err := parseMenuCommand(cmd)
			t.Errorf("%q refused: %v", cmd, err)
		}
		noPwned(t, dir, cmd)
	}
}

func TestParseMenuCommandErrors(t *testing.T) {
	const script = "put it in a script and pass the names as arguments"
	for _, tt := range []struct{ cmd, want string }{
		{`echo "%f"`, "inside quotes"},
		{`echo '%f'`, "inside quotes"},
		{`date '+%Y'`, "%Y is not a placeholder"},
		{"echo %x", "%x is not a placeholder"},
		{"echo 100%", "lone %"},
		{"echo %f # %f", "comment"},
		{"echo \\# '%f'", "inside quotes"},
		{"echo %f # it's\necho %s '", "not closed"},
		{`echo %f 'unclosed`, "not closed"},
		{`echo \%f`, `\`},
		{`echo $%f`, `$`},
		{"a[%f]=1", "array subscript"},
		{"X=%f", "assigned to a variable"},
		{"(( %f ))", "arithmetic (( )); " + script},
		{"$[%f]", "arithmetic $[ ]"},
		{"[[ %f -eq 0 ]]", "[[ ]]"},
		{"ev\\\nal %f", "a backslash before a newline"},
		{"let %f", "with the word let (refused anywhere, even as an argument); " + script},
		{"e\\val %f", "the word eval "},
		{"printf -v %f x", "with printf -v;"},
		{"[ -v %f ]", "with [ -v;"},
		{"echo 100%ы %f", "%ы is not a placeholder"},
		{"cat <<'EOF'\n%f\nEOF", "a here-document (<<); " + script},
		{"cat <<< %f", "a here-string (<<<)"},
		{"mv %s export", "the word export (refused anywhere, even as an argument)"},
		{"echo %f ${1@P}", "prompt expansion"},
		{`echo $"x" %f`, `with $"..."; ` + script},
		{`echo $'a\' %f #'`, "with $'...'"},
	} {
		if parts, err := parseMenuCommand(tt.cmd); err == nil || !strings.Contains(err.Error(), tt.want) {
			t.Errorf("parseMenuCommand(%q) = %v, %v; want an error with %q", tt.cmd, parts, err, tt.want)
		}
	}
	// A word that only contains one of those is not one.
	for _, cmd := range []string{"grep -v '^$' %f", "grep 'foo$' %f", `grep "end$" %f`, "scp %f me@Pi:", "rsync %s backup@Prod:/x", `echo \\%f`, "ls /usr/local/bin %f", "echo outlet letter readme %%f %f", "cp %f %f.case", "echo %f -export", "cp -v %f %D", "cc --out=%f"} {
		if _, err := parseMenuCommand(cmd); err != nil {
			t.Errorf("parseMenuCommand(%q): %v", cmd, err)
		}
	}
}

func TestMenuConfigErrors(t *testing.T) {
	path := writeConfig(t, `
[[menu]]
title = "Compress"
key = "c"
command = "tar czf %f.tar.gz %s"
confirm = true
when = "selection"

[[menu]]
title = "Images"
key = "日"
command = "feh %F"
when = "*.png"
pause = false
`)
	c, _, err := loadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Menu) != 2 || c.Menu[0].Key != "c" || !c.Menu[0].Confirm || !c.Menu[0].pauses() || c.Menu[1].pauses() || c.Menu[1].When != "*.png" {
		t.Errorf("menu %+v", c.Menu)
	}

	for _, tt := range []struct{ entry, want string }{
		{`command = "ls"`, `menu[1]: title is empty`},
		{`title = "x"`, `menu[1]: command is empty`},
		{"title = \"x\"\ncommand = \"  \"", `menu[1]: command is empty`},
		{"title = \"x\"\ncommand = \"echo '%f'\"", `menu[1]: command: %f is inside quotes`},
		{"title = \"x\"\ncommand = \"echo %q\"", `menu[1]: command: %q is not a placeholder`},
		{"title = \"x\"\ncommand = \"ls\"\nkey = \"ab\"", `menu[1]: key "ab" is not one character`},
		{"title = \"x\"\ncommand = \"ls\"\nkey = \" \"", `menu[1]: key " " is not one character`},
		{"title = \"x\"\ncommand = \"ls\"\nwhen = \"a/*\"", `menu[1]: when "a/*" has a "/"`},
		{"title = \"x\"\ncommand = \"ls\"\nwhen = \"[a\"", `menu[1]: when "[a" is not "file", "dir", "selection" or a pattern`},
		{"title = \"x\"\ncommand = \"ls\"\nwait = true", `unknown setting menu.wait`},
		{"title = \"x\"\ncommand = \"ls\"\nkey = \"c\"\n[[menu]]\ntitle = \"y\"\ncommand = \"ls\"\nkey = \"c\"", `menu[2]: key "c" is menu[1]'s already`},
	} {
		path := writeConfig(t, "[[menu]]\n"+tt.entry+"\n")
		if _, _, err := loadConfig(path); err == nil || !strings.Contains(err.Error(), tt.want) || !strings.Contains(err.Error(), path) {
			t.Errorf("%s: %v, want %q", tt.entry, err, tt.want)
		}
	}
}

// menuTitles are the titles the user menu lists on m.
func menuTitles(m model) []string {
	var titles []string
	for _, e := range newMenuModal(&m).entries {
		titles = append(titles, e.Title)
	}
	return titles
}

func TestMenuShowsTheEntriesThatApply(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "photo.PNG", "notes.txt")
	mkdirs(t, dir, "folder")
	m := newTestModel(t, dir, t.TempDir())
	m.cfg.Menu = []menuEntry{
		{Title: "always", Command: "ls %d"},
		{Title: "file", Command: "ls", When: whenFile},
		{Title: "dir", Command: "ls", When: whenDir},
		{Title: "selection", Command: "ls", When: whenSelection},
		{Title: "png", Command: "ls", When: "*.png"},
		{Title: "cursor", Command: "ls %f"},
		{Title: "targets", Command: "ls %S"},
		{Title: "other", Command: "ls %D"},
	}
	for _, tt := range []struct {
		on   string // The entry under the cursor; ".." at the top
		keys []tea.Msg
		want []string
	}{
		{"..", nil, []string{"always", "other"}},
		{"folder", nil, []string{"always", "dir", "cursor", "targets", "other"}},
		{"notes.txt", nil, []string{"always", "file", "cursor", "targets", "other"}},
		{"photo.PNG", nil, []string{"always", "file", "png", "cursor", "targets", "other"}},
		// Insert selects notes.txt and moves on to photo.PNG.
		{"notes.txt", []tea.Msg{press(tea.KeyInsert)}, []string{"always", "file", "selection", "png", "cursor", "targets", "other"}},
		{"..", []tea.Msg{key('*')}, []string{"always", "selection", "targets", "other"}},
	} {
		mm := m
		if tt.on != ".." {
			mm = cursorTo(t, m, tt.on)
		}
		for _, k := range tt.keys {
			mm = send(t, mm, k)
		}
		if got := menuTitles(mm); !slices.Equal(got, tt.want) {
			t.Errorf("on %s after %v: %q, want %q", tt.on, tt.keys, got, tt.want)
		}
	}
}

func TestMenuRefusesOtherSources(t *testing.T) {
	m := goldenModel(t, 80, 24, fixtureHome(), "/home/user/projects", "/home/user/backup")
	m.cfg.Menu = []menuEntry{{Title: "x", Command: "ls"}}
	m = send(t, m, menuKey)
	if top(m) != nil || len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "Menu works on the local filesystem only") {
		t.Errorf("modal %T, log %v", top(m), m.errLog)
	}

	// %D gives the other pane's directory to the command: it must be local too.
	calls := stubExec(t, nil)
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	m = newTestModel(t, dir, dir)
	m.rightPane.source = fixtureHome()
	m.cfg.Menu = []menuEntry{{Title: "x", Command: "cp %f %D"}}
	m = send(t, cursorTo(t, m, "a"), menuKey)
	m = send(t, m, press(tea.KeyEnter))
	if len(*calls) != 0 || len(m.errLog) != 1 || !strings.Contains(m.errLog[0].text, "local filesystem only") {
		t.Errorf("ran %v, log %v", *calls, m.errLog)
	}
}

// The folder of %D is still the one the other pane lists when the command runs, or nothing
// does: it goes by its path, and "rm %D/x" must not reach a folder put in its place.
func TestMenuOtherFolderReplaced(t *testing.T) {
	calls := stubExec(t, nil)
	base := t.TempDir()
	mkdirs(t, base, "here", "other")
	other := filepath.Join(base, "other")
	m := newTestModel(t, filepath.Join(base, "here"), other)
	m.cfg.Menu = []menuEntry{{Title: "D", Key: "x", Command: "rm %D/x"}, {Title: "no D", Key: "y", Command: "ls"}}
	m = send(t, send(t, m, menuKey), key('x'))
	if len(*calls) != 1 || len(m.errLog) != 0 {
		t.Fatalf("ran %d, log %v", len(*calls), m.errLog)
	}
	m.rightPane.dirID = localID(other, true) // Listed, then replaced
	if err := os.Rename(other, other+".old"); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, base, "other")
	stale := m
	m = send(t, send(t, m, menuKey), key('x'))
	if len(*calls) != 1 || !logHas(m, "the other pane's folder "+other+" changed since it was listed") {
		t.Errorf("ran %d, log %v", len(*calls), m.errLog)
	}
	m = send(t, send(t, stale, menuKey), key('y')) // One that does not name it is not held up
	if len(*calls) != 2 || logHas(m, "Menu no D") {
		t.Errorf("without %%D: ran %d, log %v", len(*calls), m.errLog)
	}
}

func TestMenuKeys(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	calls := stubExec(t, nil)
	m := cursorTo(t, newTestModel(t, dir, t.TempDir()), "a")
	m.cfg.Menu = []menuEntry{
		{Title: "first", Command: "echo 1 %f"},
		{Title: "second", Key: "s", Command: "echo 2 %f", Pause: new(bool)},
		{Title: "third", Key: "t", Command: "echo 3 %f", Confirm: true},
	}
	ran := func() string {
		t.Helper()
		if len(*calls) == 0 {
			return ""
		}
		c := (*calls)[len(*calls)-1]
		*calls = nil
		if c.dir != dir || c.args[0] != "/bin/sh" || c.args[1] != "-c" {
			t.Errorf("ran %q in %s", c.args, c.dir)
		}
		command, values := menuCall(c.args)
		return strings.TrimSpace(command + " " + strings.Join(values, " "))
	}

	open := send(t, m, menuKey)
	if _, ok := top(open).(menuModal); !ok {
		t.Fatalf("F2 opened %T", top(open))
	}
	for _, tt := range []struct {
		keys []tea.Msg
		want string // The command run, "" for none
		open bool   // The menu is still open
	}{
		{[]tea.Msg{press(tea.KeyEnter)}, `echo 1 "${1}" ./a`, false},
		{[]tea.Msg{press(tea.KeyDown), press(tea.KeyEnter)}, `echo 2 "${1}" ./a`, false},
		{[]tea.Msg{press(tea.KeyEnd), press(tea.KeyUp), press(tea.KeyEnter)}, `echo 2 "${1}" ./a`, false},
		{[]tea.Msg{press(tea.KeyDown), press(tea.KeyDown), press(tea.KeyDown), press(tea.KeyUp), press(tea.KeyHome), press(tea.KeyEnter)}, `echo 1 "${1}" ./a`, false},
		{[]tea.Msg{key('s')}, `echo 2 "${1}" ./a`, false},
		{[]tea.Msg{key('x')}, "", true}, // No entry has it
		{[]tea.Msg{key('j')}, "", true}, // Letters are the entries' own: no vi keys
		{[]tea.Msg{press(tea.KeyEscape)}, "", false},
		{[]tea.Msg{menuKey}, "", false},
		{[]tea.Msg{key('t'), key('n')}, "", false},
		{[]tea.Msg{key('t'), key('y')}, `echo 3 "${1}" ./a`, false},
		{[]tea.Msg{press(tea.KeyEnd), press(tea.KeyEnter), key('y')}, `echo 3 "${1}" ./a`, false},
	} {
		mm := open
		for _, k := range tt.keys {
			mm = send(t, mm, k)
		}
		if got := ran(); got != tt.want {
			t.Errorf("%v ran %q, want %q", tt.keys, got, tt.want)
		}
		if _, ok := top(mm).(menuModal); ok != tt.open {
			t.Errorf("%v: menu open %v, want %v (top %T)", tt.keys, ok, tt.open, top(mm))
		}
		if len(mm.errLog) > 0 {
			t.Errorf("%v: errors %v", tt.keys, mm.errLog)
		}
	}

	// The second entry does not pause; the others run under the pause script.
	send(t, open, key('s'))
	if c := (*calls)[0]; len(c.args) != 5 || c.args[2] == menuPauseScript {
		t.Errorf("pause = false ran %q", c.args)
	}
	*calls = nil
	send(t, open, press(tea.KeyEnter))
	if c := (*calls)[0]; len(c.args) != 6 || c.args[2] != menuPauseScript {
		t.Errorf("a pause ran %q", c.args)
	}

	// An empty menu says so, and Enter closes it.
	empty := m
	empty.cfg.Menu = nil
	empty = send(t, empty, menuKey)
	if !strings.Contains(frame(empty), "No [[menu]] entries") {
		t.Errorf("empty menu:\n%s", frame(empty))
	}
	if empty = send(t, empty, press(tea.KeyEnter)); top(empty) != nil {
		t.Errorf("Enter left %T open", top(empty))
	}
}

// A command really runs in sh, in the active pane's directory, and the names it is given
// stay names: none of them is run, whatever it holds.
func TestMenuRunsHostileNamesInert(t *testing.T) {
	dir, other := t.TempDir(), t.TempDir()
	names := []string{"$(touch pwned)", "`touch pwned2`", "a'b; touch pwned3; '", "-rf", "line\nbreak", "bad\xff.txt", "x\"$(touch pwned4)\"", "x[$(touch pwned5)]", "y[0]", "+x", "host:path", "plain"}
	writeFiles(t, dir, "x", names...)
	calls := stubExec(t, func(c *exec.Cmd) error { return c.Run() })
	m := newTestModel(t, dir, other)
	m.cfg.Menu = []menuEntry{
		{Title: "list", Key: "l", Command: "printf '%%s\\000' %s > %D/names; printf '%%s\\000' %S > %D/paths; printf '%%s\\000' %f %F %d %D > %D/cursor; pwd > %D/pwd", Pause: new(bool)},
		{Title: "paused", Key: "p", Command: "printf '%%s\\000' %s > %D/paused"},
	}
	m = send(t, m, key('*')) // Select them all
	m = cursorTo(t, m, "$(touch pwned)")
	m = send(t, m, menuKey)
	m = send(t, m, key('l'))
	m = send(t, m, menuKey)
	m = send(t, m, key('p')) // With the pause: read finds no terminal, and the script goes on
	if len(*calls) != 2 {
		t.Fatalf("ran %d commands", len(*calls))
	}
	for _, d := range []string{dir, other} {
		entries, _ := os.ReadDir(d)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), "pwned") {
				t.Errorf("%s was made in %s", e.Name(), d)
			}
		}
	}
	if _, err := os.Lstat("pwned"); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("pwned in the test's directory: %v", err)
	}

	sorted := slices.Clone(names)
	slices.Sort(sorted)
	var shown, paths []string
	for _, f := range m.leftPane.files {
		if !f.IsParent {
			shown = append(shown, menuName(f.Name))
			paths = append(paths, f.Path)
		}
	}
	split := func(name string) []string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(other, name))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSuffix(string(data), "\x00"), "\x00")
	}
	if got := split("names"); !slices.Equal(got, shown) {
		t.Errorf("%%s gave %q, want %q", got, shown)
	}
	if got := split("paused"); !slices.Equal(got, shown) {
		t.Errorf("%%s with a pause gave %q, want %q", got, shown)
	}
	if got := split("paths"); !slices.Equal(got, paths) {
		t.Errorf("%%S gave %q, want %q", got, paths)
	}
	want := []string{"./$(touch pwned)", filepath.Join(dir, "$(touch pwned)"), dir, other}
	if got := split("cursor"); !slices.Equal(got, want) {
		t.Errorf("%%f %%F %%d %%D gave %q, want %q", got, want)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(other, "pwd"))); got != dir {
		t.Errorf("ran in %s, want %s", got, dir)
	}
	if len(m.errLog) > 0 {
		t.Errorf("errors: %v", m.errLog)
	}
	// Both panes were read again: the other one shows what the command wrote.
	if !slices.ContainsFunc(m.rightPane.files, func(f file) bool { return f.Name == "names" }) {
		t.Error("the other pane was not read again")
	}
}

// A file replaced after its entry was chosen is not given to the command.
func TestMenuRefusesAReplacedFile(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a")
	calls := stubExec(t, nil)
	m := cursorTo(t, newTestModel(t, dir, dir), "a")
	m.cfg.Menu = []menuEntry{{Title: "x", Command: "cat %f"}}
	cmd := m.runMenuEntry(m.cfg.Menu[0])
	if err := os.Remove(filepath.Join(dir, "a")); err != nil {
		t.Fatal(err)
	}
	writeFiles(t, dir, "other", "keep", "a")
	if err := os.Remove(filepath.Join(dir, "keep")); err != nil { // So "a" does not take back its inode
		t.Fatal(err)
	}
	msg, ok := cmd().(programExitedMsg)
	if !ok || msg.err == nil || !strings.Contains(msg.err.Error(), "changed since it was listed") || len(*calls) != 0 {
		t.Errorf("%#v, ran %v", msg, *calls)
	}
}

// menuModel is a model on a new directory with files a and b, the cursor on a, and the
// programs it runs recorded rather than run.
func menuModel(t *testing.T, entries ...menuEntry) (model, string, *[]execCall) {
	t.Helper()
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a", "b")
	calls := stubExec(t, nil)
	m := cursorTo(t, newTestModel(t, dir, t.TempDir()), "a")
	m.cfg.Menu = entries
	return m, dir, calls
}

// logHas reports whether an entry of m's log has text.
func logHas(m model, text string) bool {
	return slices.ContainsFunc(m.errLog, func(e logEntry) bool { return strings.Contains(e.text, text) })
}

// The key of an entry that asks, pressed twice or held, does not answer the question.
func TestMenuConfirmIgnoresTheEntryKeyTwice(t *testing.T) {
	m, _, calls := menuModel(t, menuEntry{Title: "yes", Key: "y", Command: "echo %f", Confirm: true})
	now := goldenNow()
	m.keyClock = func() time.Time { return now }
	m = send(t, m, menuKey)
	m = send(t, m, key('y'))
	m = send(t, m, key('y'))
	m = send(t, m, key('y'))
	if _, ok := top(m).(confirmModal); !ok || len(*calls) != 0 {
		t.Fatalf("top %T, ran %v", top(m), *calls)
	}
	now = now.Add(time.Second) // A deliberate answer, after a pause
	m = send(t, m, key('y'))
	if len(*calls) != 1 || top(m) != nil {
		t.Errorf("top %T, ran %v", top(m), *calls)
	}
}

// The active pane's folder replaced after the entry was chosen: the command does not run.
func TestMenuRefusesAReplacedFolder(t *testing.T) {
	base := t.TempDir()
	dir := filepath.Join(base, "work")
	mkdirs(t, base, "work")
	calls := stubExec(t, nil)
	m := newTestModel(t, dir, base)
	m.cfg.Menu = []menuEntry{{Title: "x", Command: "ls %d"}}
	cmd := m.runMenuEntry(m.cfg.Menu[0])
	if err := os.Rename(dir, filepath.Join(base, "old")); err != nil {
		t.Fatal(err)
	}
	mkdirs(t, base, "work")
	msg, ok := cmd().(programExitedMsg)
	if !ok || msg.err == nil || !strings.Contains(msg.err.Error(), "changed since it was listed") || len(*calls) != 0 {
		t.Errorf("%#v, ran %v", msg, *calls)
	}
}

// An entry the config changed while the menu, or its question, was open does not run.
func TestMenuRefusesAnEntryTheConfigChanged(t *testing.T) {
	entry := menuEntry{Title: "x", Command: "echo %f"}
	m, _, calls := menuModel(t, entry)
	open := send(t, m, menuKey)
	open.cfg.Menu = []menuEntry{{Title: "x", Command: "rm %f"}}
	got := send(t, open, press(tea.KeyEnter))
	if len(*calls) != 0 || !logHas(got, "the config changed") {
		t.Errorf("ran %v, log %v", *calls, got.errLog)
	}

	entry.Confirm = true
	m.cfg.Menu = []menuEntry{entry}
	asked := send(t, send(t, m, menuKey), press(tea.KeyEnter))
	asked.cfg.Menu = nil
	got = send(t, asked, key('y'))
	if len(*calls) != 0 || !logHas(got, "the config changed") {
		t.Errorf("after the question: ran %v, log %v", *calls, got.errLog)
	}
}

// A selection the filter hides is explained, not called "does not apply"; a lost one
// refuses; an entry that stopped applying says so.
func TestMenuRefusals(t *testing.T) {
	m, _, calls := menuModel(t, menuEntry{Title: "x", Command: "ls %s"}, menuEntry{Title: "y", Command: "cat %f"})
	hidden := send(t, m, press(tea.KeyInsert)) // Selects a
	hidden = send(t, hidden, ctrl('f'))
	hidden = send(t, typeText(t, hidden, "b"), press(tea.KeyEnter))
	hidden = send(t, send(t, hidden, menuKey), press(tea.KeyEnter))
	if len(*calls) != 0 || !logHas(hidden, "all hidden") {
		t.Errorf("hidden selection: ran %v, log %v", *calls, hidden.errLog)
	}

	lost := send(t, m, press(tea.KeyInsert))
	lost.leftPane.selectionLost = true
	lost = send(t, send(t, lost, menuKey), press(tea.KeyEnter))
	if len(*calls) != 0 || !logHas(lost, "the selection changed on disk") {
		t.Errorf("lost selection: ran %v, log %v", *calls, lost.errLog)
	}

	gone := send(t, m, menuKey)
	gone.leftPane.cursor = 0 // Now on ".."
	gone = send(t, send(t, gone, press(tea.KeyDown)), press(tea.KeyEnter))
	if len(*calls) != 0 || !logHas(gone, "it does not apply") {
		t.Errorf("no longer applies: ran %v, log %v", *calls, gone.errLog)
	}
}

func TestMenuPagesAndAReboundKey(t *testing.T) {
	var entries []menuEntry
	for i := range 12 {
		entries = append(entries, menuEntry{Title: string(rune('A' + i)), Command: "echo " + string(rune('A'+i))})
	}
	m, _, calls := menuModel(t, entries...)
	for _, tt := range []struct {
		keys []tea.Msg
		want string
	}{
		{[]tea.Msg{press(tea.KeyPgDown)}, "echo K"},
		{[]tea.Msg{press(tea.KeyPgDown), press(tea.KeyPgDown)}, "echo L"},
		{[]tea.Msg{press(tea.KeyPgDown), press(tea.KeyPgDown), press(tea.KeyPgUp)}, "echo B"},
		{[]tea.Msg{press(tea.KeyPgUp)}, "echo A"},
	} {
		mm := send(t, m, menuKey)
		for _, k := range tt.keys {
			mm = send(t, mm, k)
		}
		send(t, mm, press(tea.KeyEnter))
		if len(*calls) != 1 || (*calls)[0].args[len((*calls)[0].args)-1] != tt.want {
			t.Errorf("%v ran %v, want %q", tt.keys, *calls, tt.want)
		}
		*calls = nil
	}

	actions, err := config{Keys: map[string][]string{"user_menu": {"f12"}}}.actions()
	if err != nil {
		t.Fatal(err)
	}
	m.setActions(actions)
	f12 := press(tea.KeyF12)
	open := send(t, m, f12)
	if _, ok := top(open).(menuModal); !ok {
		t.Fatalf("F12 opened %T", top(open))
	}
	if got := send(t, open, menuKey); top(got) == nil {
		t.Error("F2, no longer the menu's key, closed it")
	}
	if got := send(t, open, f12); top(got) != nil {
		t.Errorf("F12 left %T open", top(got))
	}
}

// With the pause, the user saw the exit status: a failure is logged without a toast.
func TestMenuFailureAfterAPauseIsOnlyLogged(t *testing.T) {
	for _, pause := range []bool{true, false} {
		m, _, _ := menuModel(t, menuEntry{Title: "fail", Command: "exit 3", Pause: &pause})
		stubExec(t, func(*exec.Cmd) error { return exec.Command("/bin/sh", "-c", "exit 3").Run() })
		m = sendDropping(t, send(t, m, menuKey), press(tea.KeyEnter), func(msg tea.Msg) bool {
			_, expired := msg.(toastExpiredMsg)
			return expired
		})
		if !logHas(m, "exit status 3") || (m.toast == "") != pause {
			t.Errorf("pause %v: toast %q, log %v", pause, m.toast, m.errLog)
		}
	}
}

// A pattern in when: with %s, every entry the command is given must match it.
func TestMenuWhenPatternTakesEveryTarget(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a.png", "b.PNG", "c.txt")
	m := newTestModel(t, dir, dir)
	m.cfg.Menu = []menuEntry{{Title: "all", Command: "feh %s", When: "*.png"}, {Title: "cursor", Command: "feh %f", When: "*.png"}}
	both := send(t, send(t, cursorTo(t, m, "a.png"), press(tea.KeyInsert)), press(tea.KeyInsert)) // a and b selected, cursor on c.txt
	if got := menuTitles(both); !slices.Equal(got, []string{"all"}) {
		t.Errorf("a and b selected, on c.txt: %q", got)
	}
	all := send(t, both, press(tea.KeyInsert)) // c.txt too
	if got := menuTitles(cursorTo(t, all, "a.png")); !slices.Equal(got, []string{"cursor"}) {
		t.Errorf("all selected, on a.png: %q", got)
	}
}

// cd %f goes to the folder in the pane even with CDPATH set: the name is "./name" and
// CDPATH is not passed on.
func TestMenuIgnoresCDPATH(t *testing.T) {
	dir, other, elsewhere := t.TempDir(), t.TempDir(), t.TempDir()
	mkdirs(t, dir, "sub")
	mkdirs(t, elsewhere, "sub")
	t.Setenv("CDPATH", elsewhere)
	stubExec(t, func(c *exec.Cmd) error { return c.Run() })
	m := cursorTo(t, newTestModel(t, dir, other), "sub")
	m.cfg.Menu = []menuEntry{{Title: "cd", Command: `cd %f && pwd > %D/where; echo "${CDPATH-unset}" > %D/env`, Pause: new(bool)}}
	m = send(t, send(t, m, menuKey), press(tea.KeyEnter))
	if got := strings.TrimSpace(readFile(t, filepath.Join(other, "where"))); got != filepath.Join(dir, "sub") {
		t.Errorf("cd went to %s", got)
	}
	if got := strings.TrimSpace(readFile(t, filepath.Join(other, "env"))); got != "unset" {
		t.Errorf("CDPATH is %q", got)
	}
	if len(m.errLog) > 0 {
		t.Errorf("errors: %v", m.errLog)
	}
}

// Names past what one command can be given say so in the menu; F4 and [[open]] keep the
// plain error.
func TestMenuTooManyNames(t *testing.T) {
	stubExec(t, func(c *exec.Cmd) error { return c.Run() })
	huge := strings.Repeat("x", 256<<10) // Past MAX_ARG_STRLEN
	parts, err := parseMenuCommand("echo %s")
	if err != nil {
		t.Fatal(err)
	}
	ctx := menuContext{dir: t.TempDir(), targets: []file{{Name: huge}}}
	msg, ok := menuRunCmd("Menu x", parts, ctx, false)().(programExitedMsg)
	if !ok || msg.err == nil || !strings.Contains(msg.err.Error(), "too many or too long names for one command; select fewer") {
		t.Errorf("menu: %v", msg.err)
	}
	msg, ok = runInTerminal("Edit x", []string{"/bin/echo", huge}, t.TempDir(), noPane, "").(programExitedMsg)
	if !ok || msg.err == nil || strings.Contains(msg.err.Error(), "select fewer") || !strings.Contains(msg.err.Error(), "argument list too long") {
		t.Errorf("edit: %v", msg.err)
	}
}

// A when pattern does not hide an entry whose selection the filter hides: Enter says why.
func TestMenuWhenPatternExplainsAHiddenSelection(t *testing.T) {
	dir := t.TempDir()
	writeFiles(t, dir, "x", "a.png", "c.txt")
	calls := stubExec(t, nil)
	m := cursorTo(t, newTestModel(t, dir, dir), "a.png")
	m.cfg.Menu = []menuEntry{{Title: "pngs", Command: "feh %s", When: "*.png"}}
	m = send(t, m, press(tea.KeyInsert))
	m = send(t, m, ctrl('f'))
	m = send(t, typeText(t, m, "c"), press(tea.KeyEnter))
	if got := menuTitles(m); !slices.Equal(got, []string{"pngs"}) {
		t.Fatalf("listed %q", got)
	}
	m = send(t, send(t, m, menuKey), press(tea.KeyEnter))
	if len(*calls) != 0 || !logHas(m, "all hidden") {
		t.Errorf("ran %v, log %v", *calls, m.errLog)
	}
}
