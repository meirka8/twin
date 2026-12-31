package twin

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	tea "charm.land/bubbletea/v2"
)

// The user menu (F2) runs a shell command of the config's [[menu]] entries on the file
// under the cursor, the selection or the panes' directories, as mc's user menu does:
//
//	[[menu]]
//	title = "Compress"
//	key = "c"                  # optional: the key that picks it in the menu
//	command = "tar czf %f.tar.gz %s"
//	confirm = true             # optional: ask before running it
//	when = "selection"         # optional: "file", "dir", "selection" or a name pattern,
//	                           # which ignores case: "*.png" takes "A.PNG"; with %s or %S,
//	                           # every entry they give must match it
//	pause = false              # optional, true by default: wait for Enter after it
//
// The command runs as `sh -c` in the active pane's directory, in Twin's terminal, and both
// panes are read again after it. A name or path never goes into the command's text: each
// placeholder becomes references to positional parameters, "${1}" "${2}" ..., and the
// values go to sh as arguments of their own (see expandMenuCommand and menuArgv). So a file
// called "$(touch pwned)" is only ever the value of a parameter, which the shell expands
// once and never reads as code, unless the command itself hands it to something that does.
// parseMenuCommand refuses the ways a command could do that by accident (menuRefused,
// menuRefusedWords) and places where a reference would not be a reference (inside quotes or
// a comment, after a backslash or a $); that is defence in depth, not the protection. For
// anything more, write a script that takes the names as its arguments ("$@").

// menuEntry is one [[menu]] entry of the config.
type menuEntry struct {
	Title   string `toml:"title"`
	Key     string `toml:"key"`
	Command string `toml:"command"`
	Confirm bool   `toml:"confirm"`
	When    string `toml:"when"`
	Pause   *bool  `toml:"pause"`
}

// pauses reports whether Twin waits for Enter after the command: unless pause = false.
func (e menuEntry) pauses() bool { return e.Pause == nil || *e.Pause }

// menuAction names the user menu in its messages.
const menuAction = "Menu"

// The words of when that are not a name pattern. To match a file called "file", write the
// pattern "[f]ile".
const (
	whenFile      = "file"      // The cursor is on a file (not a folder, not "..")
	whenDir       = "dir"       // The cursor is on a folder (not "..")
	whenSelection = "selection" // Some entries the pane shows are selected
)

// menuPlaceholders are what a placeholder stands for, by its letter.
var menuPlaceholders = map[byte]string{
	'f': "the name of the file under the cursor",
	'F': "the full path of the file under the cursor",
	's': "the names of the selected entries, or of the file under the cursor",
	'S': "the full paths of the selected entries, or of the file under the cursor",
	'd': "the active pane's directory",
	'D': "the other pane's directory",
}

// menuPart is a piece of a parsed command: literal text, or a placeholder (its letter).
type menuPart struct {
	text        string
	placeholder byte
}

// menuRefused are the constructs a command with a placeholder may not have, with what to
// call them: the arithmetic of bash, which reads the text of a variable as an expression
// (and so runs "a[$(cmd)]"); a backslash before a newline, which joins lines and could
// hide any of these; and a here-document, whose body takes "${1}" as text when its word
// is quoted. Looked for in the command with its quotes and backslashes taken out (see
// shellWords), so that "((" written as "(\(" counts too. Checked in this order, so that
// "<<<" is not taken for "<<".
var menuRefused = []struct{ text, what string }{
	{"\\\n", "a backslash before a newline"},
	{"((", "arithmetic (( ))"},
	{"$[", "arithmetic $[ ]"},
	{"[[", "[[ ]]"},
	{"<<<", "a here-string (<<<)"},
	{"<<", "a here-document (<<)"},
}

// menuRefusedRaw are what a command with a placeholder may not have as written: bash's
// indirection and prompt expansion, which read a variable's value as a name or a prompt.
// ($'...' and $"...", quotes the scan does not follow, are refused by parseMenuCommand
// where they start a word's quote, so that the $ that ends a pattern, as in 'foo$', is not
// taken for one.)
var menuRefusedRaw = []struct{ text, what string }{
	{"${!", "indirection ${!...}"},
	{"@P}", "a prompt expansion (@P)"},
}

// menuRefusedWords are commands a command with a placeholder may not use, since they read
// a value as code, as arithmetic or as a variable's name: eval, trap, alias, let,
// declare/typeset/local (-i makes arithmetic), readonly/export (assignments), read, and
// printf -v, [ -v and test -v. They are refused anywhere in the command, even as a plain
// argument ("mv %s export"): the price of not having to tell a command from an argument.
var menuRefusedWords = regexp.MustCompile("(^|[\\s;&|()!=`])(eval|trap|alias|let|declare|typeset|local|readonly|export|read|unset|compgen)($|[\\s;&|()`])|(^|[\\s;&|()!`])(printf|\\[|test)(\\s[^;&|\\n]*)?\\s-v")

// placeholderAt reports whether cmd has a placeholder at i: a % and a letter of
// menuPlaceholders (%% is a percent sign).
func placeholderAt(cmd string, i int) bool {
	return cmd[i] == '%' && i+1 < len(cmd) && menuPlaceholders[cmd[i+1]] != ""
}

// hasPlaceholder reports whether cmd has a placeholder anywhere, %% aside.
func hasPlaceholder(cmd string) bool {
	for i := 0; i < len(cmd); i++ {
		if cmd[i] == '%' && i+1 < len(cmd) && cmd[i+1] == '%' {
			i++
			continue
		}
		if placeholderAt(cmd, i) {
			return true
		}
	}
	return false
}

// shellWords is cmd without quotes and with backslashes taken out, but a backslash before
// a newline kept: what menuRefused and menuRefusedWords look at, so that "e\val" or
// "'eval'" is eval to them, as it is to the shell.
func shellWords(cmd string) string {
	var b strings.Builder
	for i := 0; i < len(cmd); i++ {
		switch c := cmd[i]; {
		case c == '\\' && i+1 < len(cmd) && cmd[i+1] == '\n':
			b.WriteString("\\\n")
			i++
		case c == '\\' || c == '\'' || c == '"':
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// refusedIn returns what in cmd keeps it from taking a placeholder (see menuRefused), or "".
func refusedIn(cmd string) string {
	for _, r := range menuRefusedRaw {
		if strings.Contains(cmd, r.text) {
			return r.what
		}
	}
	words := shellWords(cmd)
	for _, r := range menuRefused {
		if strings.Contains(words, r.text) {
			return r.what
		}
	}
	if w := menuRefusedWords.FindStringSubmatch(words); w != nil {
		if w[2] != "" {
			return "the word " + w[2] + " (refused anywhere, even as an argument)"
		}
		return w[5] + " -v"
	}
	return ""
}

// assignment matches a word that assigns to a variable, up to the value: "X=", "a[1]+=".
var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\[[^]]*\])?\+?=`)

// The quoting states parseMenuCommand follows.
const (
	shPlain   = iota // Outside quotes
	shSingle         // Inside '...'
	shDouble         // Inside "..."
	shComment        // From a # that starts a word to the end of the line
)

// parseMenuCommand splits a [[menu]] command into text and placeholders. %% is a percent
// sign anywhere, and any other % that is not a placeholder is an error. A command with a
// placeholder may not have any of menuRefused or menuRefusedWords; a placeholder must be
// outside quotes and comments, not right after a \ or a $, not after a [ in its word (an
// array subscript, which bash reads as arithmetic), not inside ${...} and not the value of
// an assignment.
func parseMenuCommand(cmd string) ([]menuPart, error) {
	placeholders := hasPlaceholder(cmd)
	refuse := func(what string) error {
		return fmt.Errorf("a placeholder cannot be used in a command with %s; put it in a script and pass the names as arguments", what)
	}
	if placeholders {
		if what := refusedIn(cmd); what != "" {
			return nil, refuse(what)
		}
	}
	var parts []menuPart
	var text strings.Builder
	state := shPlain
	bracket := false // The word so far has a [
	braces := 0      // How many ${ are open
	word := 0        // Where the word so far starts
	boundary := true // The next byte starts a word: the one before is a blank or an operator, not escaped
	prev := byte(0)  // The byte before, unless a backslash escaped it
	for i := 0; i < len(cmd); i++ {
		c := cmd[i]
		if c == '%' {
			next := byte(0)
			if i+1 < len(cmd) {
				next = cmd[i+1]
			}
			switch {
			case next == '%':
				text.WriteByte('%')
				i++
				boundary, prev = false, '%'
				continue
			case next == 0:
				return nil, errors.New("it ends in a lone %; write %% for a percent sign")
			case menuPlaceholders[next] == "":
				r, _ := utf8.DecodeRuneInString(cmd[i+1:])
				return nil, fmt.Errorf("%%%c is not a placeholder; write %%%% for a percent sign", r)
			case state == shComment:
				return nil, fmt.Errorf("%%%c is in a comment", next)
			case state != shPlain:
				return nil, fmt.Errorf("%%%c is inside quotes; write it bare (it is quoted for the shell already)", next)
			case prev == '\\' || prev == '$':
				return nil, fmt.Errorf("%%%c comes right after a %c, which would change how the shell reads it", next, prev)
			case braces > 0:
				return nil, fmt.Errorf("%%%c is inside ${...}, which may read it as arithmetic or a variable's name", next)
			case bracket:
				return nil, fmt.Errorf("%%%c comes after a [ in its word, which bash may read as arithmetic (an array subscript)", next)
			case assignment.MatchString(cmd[word:i]):
				return nil, fmt.Errorf("%%%c is assigned to a variable, which bash may read as arithmetic; give it to a command", next)
			}
			if text.Len() > 0 {
				parts = append(parts, menuPart{text: text.String()})
				text.Reset()
			}
			parts = append(parts, menuPart{placeholder: next})
			i++
			boundary, prev = false, 0
			continue
		}
		text.WriteByte(c)
		prev = c
		atBoundary := boundary
		boundary = false
		switch state {
		case shPlain:
			switch {
			case c == '\\':
				if i+1 < len(cmd) && cmd[i+1] != '%' {
					text.WriteByte(cmd[i+1]) // Escaped: never a quote, a # or a blank
					i++
					prev = 0
				}
			case c == '$' && i+1 < len(cmd) && (cmd[i+1] == '\'' || cmd[i+1] == '"') && placeholders:
				return nil, refuse(cmd[i:i+2] + "..." + cmd[i+1:i+2])
			case c == '\'':
				state = shSingle
			case c == '"':
				state = shDouble
			case c == '#' && atBoundary:
				state = shComment
			case c == '$' && i+1 < len(cmd) && cmd[i+1] == '{':
				braces++
			case c == '}' && braces > 0:
				braces--
			case c == '[':
				bracket = true
			case strings.IndexByte(" \t\n;&|()<>", c) >= 0:
				bracket, boundary, word = false, true, i+1
			}
		case shSingle:
			if c == '\'' {
				state = shPlain
			}
		case shDouble:
			switch {
			case c == '\\' && i+1 < len(cmd) && cmd[i+1] != '%':
				text.WriteByte(cmd[i+1])
				i++
				prev = 0
			case c == '"':
				state = shPlain
			case c == '$' && i+1 < len(cmd) && cmd[i+1] == '{':
				braces++
			case c == '}' && braces > 0:
				braces--
			case c == '[':
				bracket = true
			}
		case shComment:
			if c == '\n' {
				state, bracket, boundary, word = shPlain, false, true, i+1
			}
		}
	}
	// Without a placeholder, the quotes are the shell's business: this scan does not
	// follow $(...) and the like, so it could be wrong about them.
	if placeholders && (state == shSingle || state == shDouble) {
		return nil, errors.New("a quote is not closed")
	}
	if text.Len() > 0 {
		parts = append(parts, menuPart{text: text.String()})
	}
	return parts, nil
}

// menuName is the value %f or %s gives for a name, which the command finds in its
// directory: always after "./", so that a program never takes it for options ("-rf",
// "+x"), rsync or scp for a host ("host:path"), cd for a folder of $CDPATH, or the shell
// for a command of $PATH when it is a command's first word.
func menuName(name string) string {
	return "./" + name
}

// menuEnv is the environment a menu command runs in (and, from it, a plugin and the
// shell): Twin's without CDPATH, so that "cd %f" goes to the folder in the pane and nowhere
// else, without the variables of a command line's command (cmdVars), which a Twin started
// from one would pass on, and with PATH's empty and relative entries taken out (absolutePATH).
func menuEnv() []string {
	return absoluteEnv(slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return name == "CDPATH" || slices.Contains(cmdVars, name)
	}))
}

// absoluteEnv is env, an environment Twin gives a program it starts (the menu, the shell, a
// plugin, an opener, the editor), with PATH's absolute entries only (absolutePATH), and
// PATH=defaultPATH when it has none: a shell's built-in default may end in ".". env is
// changed in place.
func absoluteEnv(env []string) []string {
	found := false
	for i, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			env[i] = "PATH=" + absolutePATH(v)
			found = true
		}
	}
	if !found {
		env = append(env, "PATH="+defaultPATH)
	}
	return env
}

// absoluteLookPath is exec.LookPath over the absolute entries of Twin's PATH only
// (absolutePATH): a name is never found in the folder a program runs in. A name with a "/"
// must be an absolute path.
func absoluteLookPath(name string) (string, error) {
	if strings.Contains(name, "/") {
		if !filepath.IsAbs(name) {
			return "", fmt.Errorf("%s: a relative path, which would be looked for in the folder it runs in", name)
		}
		return exec.LookPath(name)
	}
	for _, dir := range filepath.SplitList(absolutePATH(os.Getenv("PATH"))) {
		if found, err := exec.LookPath(filepath.Join(dir, name)); err == nil {
			return found, nil
		}
	}
	return "", &exec.Error{Name: name, Err: exec.ErrNotFound}
}

// defaultPATH is the PATH of a program whose PATH had no absolute entry.
const defaultPATH = "/usr/local/bin:/usr/bin:/bin"

// absolutePATH is the PATH v with only its absolute entries. An empty entry, ".", or any
// relative one is the folder a program runs in: the folder a pane shows, so a "python3"
// put there by anyone would run for "#!/usr/bin/env python3". A literal "~/bin" goes too:
// a shell expands ~ in PATH, execvp does not. With none left, defaultPATH (an empty PATH is
// the current folder too).
func absolutePATH(v string) string {
	var keep []string
	for dir := range strings.SplitSeq(v, ":") {
		if filepath.IsAbs(dir) {
			keep = append(keep, dir)
		}
	}
	if len(keep) == 0 {
		return defaultPATH
	}
	return strings.Join(keep, ":")
}

// usesPlaceholder reports whether the parsed command has any of the placeholders whose
// letters are in letters ("sS": %s or %S).
func usesPlaceholder(parts []menuPart, letters string) bool {
	for _, p := range parts {
		if p.placeholder != 0 && strings.IndexByte(letters, p.placeholder) >= 0 {
			return true
		}
	}
	return false
}

// menuContext is what a command's placeholders stand for, taken when it is chosen.
type menuContext struct {
	dir, otherDir string
	dirID         fileID // dir's identity when it was listed, if known
	otherID       fileID // otherDir's
	cursor        file   // The entry under the cursor, for %f and %F
	hasCursor     bool   // It is an entry, not ".." or nothing
	targets       []file // The selection, or the cursor entry, for %s and %S
}

// expandMenuCommand returns the command with each placeholder replaced by references to
// positional parameters, "${1}" for the first value, and the values, in that order, for
// sh to be given as its arguments: each occurrence of a placeholder has values of its own.
// No value is ever part of the command. A value no program can be given (with a NUL byte)
// is an error, as is a placeholder with nothing to stand for.
func expandMenuCommand(parts []menuPart, ctx menuContext) (string, []string, error) {
	var b strings.Builder
	var args []string
	add := func(values ...string) {
		for i, v := range values {
			if i > 0 {
				b.WriteByte(' ')
			}
			args = append(args, v)
			fmt.Fprintf(&b, `"${%d}"`, len(args))
		}
	}
	for _, p := range parts {
		switch p.placeholder {
		case 0:
			b.WriteString(p.text)
		case 'f', 'F':
			if !ctx.hasCursor {
				return "", nil, fmt.Errorf("%%%c needs a file or folder under the cursor", p.placeholder)
			}
			if p.placeholder == 'f' {
				add(menuName(ctx.cursor.Name))
			} else {
				add(ctx.cursor.Path)
			}
		case 's', 'S':
			if len(ctx.targets) == 0 {
				return "", nil, fmt.Errorf("%%%c needs selected entries or one under the cursor", p.placeholder)
			}
			values := make([]string, len(ctx.targets))
			for i, f := range ctx.targets {
				if p.placeholder == 's' {
					values[i] = menuName(f.Name)
				} else {
					values[i] = f.Path
				}
			}
			add(values...)
		case 'd':
			add(ctx.dir)
		case 'D':
			add(ctx.otherDir)
		}
	}
	for _, v := range args {
		if strings.IndexByte(v, 0) >= 0 {
			return "", nil, errors.New("a name or path has a NUL byte, which no command can be given")
		}
	}
	return b.String(), args, nil
}

// checkMenu reports the [[menu]] entries that could never run, naming each by its place in
// the file: menu[1] is the first.
func checkMenu(entries []menuEntry) error {
	var errs []error
	keys := make(map[string]int)
	for i, e := range entries {
		where := fmt.Sprintf("menu[%d]", i+1)
		if strings.TrimSpace(e.Title) == "" {
			errs = append(errs, fmt.Errorf("%s: title is empty; write what the command does, like \"Compress\"", where))
		}
		if e.Key != "" {
			r, size := utf8.DecodeRuneInString(e.Key)
			switch {
			case size != len(e.Key) || r == utf8.RuneError || !unicode.IsPrint(r) || unicode.IsSpace(r):
				errs = append(errs, fmt.Errorf("%s: key %q is not one character; write one like \"c\"", where, e.Key))
			case keys[e.Key] > 0:
				errs = append(errs, fmt.Errorf("%s: key %q is menu[%d]'s already", where, e.Key, keys[e.Key]))
			default:
				keys[e.Key] = i + 1
			}
		}
		if strings.TrimSpace(e.Command) == "" {
			errs = append(errs, fmt.Errorf("%s: command is empty; write a shell command, like \"tar czf %%f.tar.gz %%s\"", where))
		} else if _, err := parseMenuCommand(e.Command); err != nil {
			errs = append(errs, fmt.Errorf("%s: command: %w", where, err))
		}
		if err := checkWhen(e.When); err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", where, err))
		}
	}
	return errors.Join(errs...)
}

// checkWhen reports a when of a [[menu]] entry or a [[plugin]] that is none of its words
// and no pattern.
func checkWhen(when string) error {
	switch when {
	case "", whenFile, whenDir, whenSelection:
		return nil
	}
	if strings.Contains(when, "/") {
		return fmt.Errorf("when %q has a \"/\"; it is matched against the name under the cursor only", when)
	}
	if _, err := filepath.Match(when, ""); err != nil {
		return fmt.Errorf("when %q is not %q, %q, %q or a pattern: %w", when, whenFile, whenDir, whenSelection, err)
	}
	return nil
}

// menuApplies reports whether entry e can run on pane p now: its when holds, and its
// placeholders have something to stand for. ".." is never a file for either.
func menuApplies(e menuEntry, p *pane) bool {
	parts, err := parseMenuCommand(e.Command)
	if err != nil {
		return false
	}
	f, onEntry := p.cursorFile()
	onEntry = onEntry && !f.IsParent
	if usesPlaceholder(parts, "fF") && !onEntry {
		return false
	}
	if usesPlaceholder(parts, "sS") && len(p.selectedFiles()) == 0 && p.hiddenSelected() > 0 {
		return true // Every selected entry is hidden: for runMenuEntry to explain, whatever when says
	}
	if usesPlaceholder(parts, "sS") && len(p.targets()) == 0 {
		return false
	}
	switch e.When {
	case "":
		return true
	case whenFile:
		return onEntry && !f.IsDir
	case whenDir:
		return onEntry && f.IsDir
	case whenSelection:
		return len(p.selectedFiles()) > 0
	}
	// A pattern: the entry under the cursor must match it, and with %s or %S, every entry
	// they give.
	matches := func(name string) bool {
		ok, _ := filepath.Match(strings.ToLower(e.When), strings.ToLower(name))
		return ok
	}
	if usesPlaceholder(parts, "sS") {
		for _, t := range p.targets() {
			if !matches(t.Name) {
				return false
			}
		}
		if !usesPlaceholder(parts, "fF") && len(p.selectedFiles()) > 0 {
			return true // The selection is what the command acts on, wherever the cursor is
		}
	}
	return onEntry && matches(f.Name)
}

// menuConfigured reports whether entries, the config's, still have e as it is.
func menuConfigured(entries []menuEntry, e menuEntry) bool {
	return slices.ContainsFunc(entries, func(c menuEntry) bool {
		return c.Title == e.Title && c.Key == e.Key && c.Command == e.Command && c.Confirm == e.Confirm &&
			c.When == e.When && c.pauses() == e.pauses()
	})
}

// openUserMenu opens the user menu on the active pane, which must be on the local
// filesystem: its commands are given paths.
func (m *model) openUserMenu() tea.Cmd {
	if cmd, held := m.pluginHeld(); held { // A plugin just moved what it would act on
		return cmd
	}
	if err := localOnly(menuAction, m.activePane().source); err != nil {
		return m.reportError(err)
	}
	m.openModal(newMenuModal(m))
	return nil
}

// runMenuEntry runs entry e on the active pane: after asking, if it says to confirm. The
// values of its placeholders are taken now.
func (m *model) runMenuEntry(e menuEntry) tea.Cmd {
	if cmd, held := m.pluginHeld(); held {
		return cmd
	}
	what := fmt.Sprintf("%s %s", menuAction, e.Title)
	p, other := m.activePane(), m.inactivePane()
	if err := localOnly(menuAction, p.source); err != nil {
		return m.reportError(err)
	}
	if !menuConfigured(m.cfg.Menu, e) {
		return m.reportError(fmt.Errorf("%s: the config changed; open the menu again", what))
	}
	parts, err := parseMenuCommand(e.Command)
	if err != nil {
		return m.reportError(fmt.Errorf("%s: %w", what, err))
	}
	if usesPlaceholder(parts, "sS") {
		if err := p.checkSelection(what); err != nil {
			return m.reportError(err)
		}
	}
	if !menuApplies(e, p) {
		return m.reportError(fmt.Errorf("%s: it does not apply to the entry under the cursor or the selection now", what))
	}
	if usesPlaceholder(parts, "D") {
		if err := localOnly(what+" (%D, the other pane)", other.source); err != nil {
			return m.reportError(err)
		}
	}
	ctx := menuContext{dir: p.path, dirID: p.dirID, otherDir: other.path, otherID: other.dirID}
	if f, ok := p.cursorFile(); ok && !f.IsParent {
		ctx.cursor, ctx.hasCursor = f, true
	}
	if usesPlaceholder(parts, "sS") {
		ctx.targets = p.targets()
	}
	run := func(m *model) tea.Cmd {
		if !menuConfigured(m.cfg.Menu, e) { // While the question was asked
			return m.reportError(fmt.Errorf("%s: the config changed; open the menu again", what))
		}
		var note tea.Cmd
		if usesPlaceholder(parts, "sS") {
			note = m.leftOutNote(what)
		}
		return tea.Batch(note, menuRunCmd(what, parts, ctx, e.pauses()))
	}
	if e.Confirm {
		// Armed: the entry's key, pressed twice or held, must not answer it (y is a key).
		c := newConfirmModal(menuQuestion(e.Title, parts, ctx), run)
		c.arm(m)
		m.openModal(c)
		return nil
	}
	return run(m)
}

// menuQuestion asks whether to run the entry called title on what its placeholders name.
func menuQuestion(title string, parts []menuPart, ctx menuContext) string {
	switch {
	case usesPlaceholder(parts, "sS") && len(ctx.targets) == 1:
		return fmt.Sprintf("Run %s on %s?", title, ctx.targets[0].Name)
	case usesPlaceholder(parts, "sS"):
		return fmt.Sprintf("Run %s on %d items?", title, len(ctx.targets))
	case usesPlaceholder(parts, "fF"):
		return fmt.Sprintf("Run %s on %s?", title, ctx.cursor.Name)
	}
	return fmt.Sprintf("Run %s?", title)
}

// menuPauseScript runs the command ($1) with the values (the rest) as its arguments, in a
// shell of its own, then waits for Enter (a Ctrl+C that stops the command does not skip
// that: the trap catches it, and ":" is a trap, not an ignored signal, which the command
// would inherit), so that its output stays on the screen, and exits
// with its status. It is a constant: the command and the values are its arguments.
const menuPauseScript = `trap : INT; cmd=$1; shift; /bin/sh -c "$cmd" twin-menu "$@"; s=$?; if [ "$s" -eq 0 ]; then printf '\nPress Enter to return to Twin '; else printf '\nExit status %d. Press Enter to return to Twin ' "$s"; fi; read -r _; exit "$s"`

// menuArgv is the program that runs the expanded command with the values as its positional
// parameters ($0 is "twin-menu"): sh -c, under the pause script if pause. The command and
// each value are arguments of their own, never pasted into another.
func menuArgv(command string, values []string, pause bool) []string {
	if pause {
		return append([]string{"/bin/sh", "-c", menuPauseScript, "twin-menu", command}, values...)
	}
	return append([]string{"/bin/sh", "-c", command, "twin-menu"}, values...)
}

// menuRunCmd checks that the folder, the other pane's if the command names it, and the files
// it is given are still the ones listed, expands
// it and runs it in Twin's terminal, in ctx.dir; both panes are read again after it.
func menuRunCmd(what string, parts []menuPart, ctx menuContext, pause bool) tea.Cmd {
	return func() tea.Msg {
		if err := checkAbsolute(what, ctx.dir); err != nil {
			return programExitedMsg{err: err}
		}
		var check []file
		if usesPlaceholder(parts, "fF") {
			check = append(check, ctx.cursor)
		}
		if usesPlaceholder(parts, "sS") {
			check = append(check, ctx.targets...)
		}
		// The command gets the folders of %d and %D by their paths.
		recheck := func() error {
			if ctx.dirID.known() && !ctx.dirID.same(localID(ctx.dir, true)) {
				return fmt.Errorf("the folder %s changed since it was listed; reload it and try again", ctx.dir)
			}
			if usesPlaceholder(parts, "D") && ctx.otherID.known() && !ctx.otherID.same(localID(ctx.otherDir, true)) {
				return fmt.Errorf("the other pane's folder %s changed since it was listed; reload it and try again", ctx.otherDir)
			}
			for _, f := range check {
				if err := unchanged(f); err != nil {
					return err
				}
			}
			return nil
		}
		if err := recheck(); err != nil {
			return programExitedMsg{err: fmt.Errorf("%s: %w", what, err)}
		}
		command, values, err := expandMenuCommand(parts, ctx)
		if err != nil {
			return programExitedMsg{err: fmt.Errorf("%s: %w", what, err)}
		}
		return runWith(what, menuArgv(command, values, pause), ctx.dir, noPane, "", runOptions{
			env: menuEnv(), shown: pause, tooBig: "too many or too long names for one command; select fewer", recheck: recheck,
		})
	}
}
